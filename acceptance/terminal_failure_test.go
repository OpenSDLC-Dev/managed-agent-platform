package acceptance

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/api"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/api/apitest"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/blob/blobtest"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/brain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/events"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/executor"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/pgtest"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/provider"
	provideranthropic "github.com/OpenSDLC-Dev/managed-agent-platform/internal/provider/anthropic"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/queue"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sandbox"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sandbox/docker"
)

// Replay the September 3 overflow input and the October 18 terminal event tail.
// Only the stored terminal state can reap the sandbox before archive.
func TestContextOverflowTerminatesAndReaps(t *testing.T) {
	ctx := t.Context()
	message := strings.Repeat("the quick brown fox jumps over the lazy dog. ", 30000)
	const diagnostic = "prompt is too long: 335390 tokens > 200000 maximum"
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		raw, err := io.ReadAll(r.Body)
		if err != nil || !strings.Contains(string(raw), message) || r.URL.Path != "/v1/messages" {
			t.Errorf("recorded input did not reach Messages (%d bytes, %s, %v)", len(raw), r.URL.Path, err)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"type":"error","error":{"type":"invalid_request_error","message":"`+diagnostic+`"}}`)
	}))
	t.Cleanup(upstream.Close)
	reg, err := provider.NewRegistry([]provider.Route{{Model: "*", Config: provider.Config{
		Protocol: "anthropic", Model: "recorded-model", BaseURL: upstream.URL, APIKey: "fixture-key",
	}}}, map[string]provider.Factory{"anthropic": provideranthropic.New})
	if err != nil {
		t.Fatal(err)
	}
	pool := pgtest.NewPool(t)
	blobs := blobtest.Mem()
	cp := httptest.NewServer(api.NewHandler(pool, blobs, nil, nil, apitest.PasswordLogin(pool)))
	t.Cleanup(cp.Close)
	client := anthropic.NewClient(option.WithAPIKey(apitest.SetupKey(t, pool, cp.URL)), option.WithBaseURL(cp.URL))
	env, err := client.Beta.Environments.New(ctx, anthropic.BetaEnvironmentNewParams{Name: "terminal-cloud"})
	if err != nil {
		t.Fatal(err)
	}
	agent, err := client.Beta.Agents.New(ctx, anthropic.BetaAgentNewParams{Name: "terminal", Model: anthropic.BetaManagedAgentsModelConfigParams{ID: "recorded-model"}})
	if err != nil {
		t.Fatal(err)
	}
	session, err := client.Beta.Sessions.New(ctx, anthropic.BetaSessionNewParams{
		Agent: anthropic.BetaSessionNewParamsAgentUnion{OfString: anthropic.String(agent.ID)}, EnvironmentID: env.ID,
	})
	if err != nil {
		t.Fatal(err)
	}
	id := session.ID
	sbx, err := docker.New(docker.Config{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := sbx.Reap(context.Background(), domain.ID(id)); err != nil {
			t.Errorf("clean up test sandbox: %v", err)
		}
	})
	if _, err := sbx.Provision(ctx, sandbox.Spec{SessionID: domain.ID(id), Image: sandboxImage}); err != nil {
		t.Fatal(err)
	}
	owned, err := sbx.Owned(ctx)
	if err != nil || !slices.Contains(owned, domain.ID(id)) {
		t.Fatalf("provisioned sandbox missing from Docker inventory: %v", err)
	}
	params := anthropic.BetaSessionEventSendParams{Events: []anthropic.BetaManagedAgentsEventParamsUnion{{
		OfUserMessage: &anthropic.BetaManagedAgentsUserMessageEventParams{
			Type: anthropic.BetaManagedAgentsUserMessageEventParamsTypeUserMessage,
			Content: []anthropic.BetaManagedAgentsUserMessageEventParamsContentUnion{{
				OfText: &anthropic.BetaManagedAgentsTextBlockParam{Type: anthropic.BetaManagedAgentsTextBlockTypeText, Text: message},
			}},
		},
	}}}
	if _, err := client.Beta.Sessions.Events.Send(ctx, id, params); err != nil {
		t.Fatal(err)
	}
	b := brain.New(pool, reg, blobs, brain.Config{LeaseTTL: time.Minute})
	if found, err := b.RunOnce(ctx); err != nil || !found {
		t.Fatalf("run model turn = %v, %v", found, err)
	}
	page, err := client.Beta.Sessions.Events.List(ctx, id, anthropic.BetaSessionEventListParams{})
	if err != nil {
		t.Fatal(err)
	}
	var types []string
	for _, ev := range page.Data {
		types = append(types, ev.Type)
	}
	want := []string{"session.status_running", "session.thread_status_running", "user.message", "span.model_request_start",
		"span.model_request_end", "session.error", "session.thread_status_terminated", "session.status_terminated"}
	if !slices.Equal(types, want) {
		t.Fatalf("events = %v, want %v", types, want)
	}
	end := page.Data[4].AsSpanModelRequestEnd()
	u := end.ModelUsage
	if !u.JSON.InputTokens.Valid() || !u.JSON.OutputTokens.Valid() || !u.JSON.CacheCreationInputTokens.Valid() || !u.JSON.CacheReadInputTokens.Valid() {
		t.Errorf("missing model usage fields: %s", u.RawJSON())
	}
	if !end.IsError || end.ModelRequestStartID != page.Data[3].ID || u.InputTokens != 0 || u.OutputTokens != 0 || u.CacheCreationInputTokens != 0 || u.CacheReadInputTokens != 0 {
		t.Errorf("errored span = %s", end.RawJSON())
	}
	failure := page.Data[5].AsSessionError().Error
	if failure.Type != "unknown_error" || failure.RetryStatus.Type != "terminal" || failure.Message != diagnostic {
		t.Errorf("session.error = %s", failure.RawJSON())
	}
	thread := page.Data[6].AsSessionThreadStatusTerminated()
	if thread.SessionThreadID != domain.PrimaryThreadID(domain.ID(id)).String() || thread.AgentName != agent.Name || len(thread.JSON.ExtraFields) != 0 {
		t.Errorf("primary thread termination = %s", thread.RawJSON())
	}
	terminal := page.Data[7]
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(terminal.RawJSON()), &fields); err != nil || len(fields) != 3 || fields["id"] == nil || fields["processed_at"] == nil || fields["type"] == nil {
		t.Errorf("terminal envelope = %s", terminal.RawJSON())
	}
	if found, err := b.RunOnce(ctx); err != nil || found || calls.Load() != 1 {
		t.Errorf("retry = %v, %v; upstream calls = %d", found, err, calls.Load())
	}
	var unarchivedTerminal bool
	if err := pool.QueryRow(ctx, `SELECT status='terminated' AND archived_at IS NULL FROM sessions WHERE id=$1`, id).Scan(&unarchivedTerminal); err != nil || !unarchivedTerminal {
		t.Fatalf("stored unarchived terminal = %v, %v", unarchivedTerminal, err)
	}
	// The executor's startup sweep runs with idle reaping disabled. Only the
	// stored terminated tier can remove the provisioned sandbox at this point.
	reaperCtx, stop := context.WithCancel(ctx)
	ex := executor.New(pool, events.NewLog(pool), queue.New(pool), sbx, blobs, nil, executor.Config{})
	done := runLoop(func() error { return ex.Run(reaperCtx) })
	defer func() { stop(); waitLoop(t, "executor", done) }()
	deadline, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	for {
		owned, err := sbx.Owned(deadline)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(owned, domain.ID(id)) {
			break
		}
		select {
		case <-deadline.Done():
			t.Fatal("terminal sandbox survived the executor sweep")
		case <-time.After(50 * time.Millisecond):
		}
	}
	archived, err := client.Beta.Sessions.Archive(ctx, id, anthropic.BetaSessionArchiveParams{})
	if err != nil {
		t.Fatal(err)
	}
	read, err := client.Beta.Sessions.Get(ctx, id, anthropic.BetaSessionGetParams{})
	if err != nil {
		t.Fatal(err)
	}
	for _, got := range []*anthropic.BetaManagedAgentsSession{archived, read} {
		if got.Status != "terminated" || got.JSON.ArchivedAt.Raw() != "null" {
			t.Errorf("archive/get = status %s, archived_at %q", got.Status, got.JSON.ArchivedAt.Raw())
		}
	}
	params.Events[0].OfUserMessage.Content[0].OfText.Text = "late input"
	_, err = client.Beta.Sessions.Events.Send(ctx, id, params)
	var refused *anthropic.Error
	if !errors.As(err, &refused) || refused.StatusCode != http.StatusBadRequest {
		t.Fatalf("send after termination = %v, want HTTP 400", err)
	}
	after, err := client.Beta.Sessions.Events.List(ctx, id, anthropic.BetaSessionEventListParams{})
	if err != nil || len(after.Data) != len(types) || after.Data[len(after.Data)-1].ID != terminal.ID {
		t.Fatalf("terminal event log changed after archive or late send: %v", err)
	}
}
