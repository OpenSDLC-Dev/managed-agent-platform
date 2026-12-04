package brain_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/api"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/api/apitest"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/brain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/events"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/pgtest"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/provider"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/provider/anthropic"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/provider/openai"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/queue"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/telemetry"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

func TestMain(m *testing.M) {
	os.Exit(pgtest.Main(m))
}

// --- scripted provider ---

type fakeStream struct {
	chunks []provider.Chunk
	i      int
	err    error
}

func (s *fakeStream) Next() bool {
	if s.i >= len(s.chunks) {
		return false
	}
	s.i++
	return true
}
func (s *fakeStream) Chunk() provider.Chunk { return s.chunks[s.i-1] }
func (s *fakeStream) Err() error            { return s.err }
func (s *fakeStream) Close() error          { return nil }

type fakeProvider struct {
	mu      sync.Mutex
	model   string
	scripts [][]provider.Chunk
	errs    []error // parallel to scripts; non-nil = stream error after chunks
	calls   []provider.Request
	// onGenerate runs after the request is captured (i.e. after replay),
	// keyed by call index — the hook for mid-turn interleaving tests.
	onGenerate func(call int)
}

func (f *fakeProvider) Generate(_ context.Context, req provider.Request) (provider.Stream, error) {
	f.mu.Lock()
	n := len(f.calls)
	f.calls = append(f.calls, req)
	hook := f.onGenerate
	f.mu.Unlock()
	if hook != nil {
		hook(n)
	}
	if n >= len(f.scripts) {
		return nil, errors.New("fake provider: no script for call")
	}
	var serr error
	if n < len(f.errs) {
		serr = f.errs[n]
	}
	return &fakeStream{chunks: f.scripts[n], err: serr}, nil
}

func done(stop string, out int64) provider.Chunk {
	return provider.Chunk{Kind: provider.KindDone, StopReason: stop,
		Usage: &domain.ModelUsage{InputTokens: 10, OutputTokens: out}}
}

func textChunk(idx int64, s string) provider.Chunk {
	return provider.Chunk{Kind: provider.KindTextDelta, Index: idx, Text: s}
}

// harness bundles one session's world.
type harness struct {
	pool      *pgxpool.Pool
	log       *events.Log
	queue     *queue.Queue
	provider  *fakeProvider
	brain     *brain.Brain
	registry  *provider.Registry
	sessionID domain.ID
	envID     domain.ID
	// workerKey is postToolResult's environment key, issued on first use.
	workerKey string
}

func newHarness(t *testing.T, scripts [][]provider.Chunk, errs []error) *harness {
	return newHarnessEnv(t, "self_hosted", scripts, errs)
}

// newHarnessEnv is newHarness over an environment of the given kind. Grading's
// settlement routes on it: a cloud end_turn chains a deliverables harvest
// before the grading turn, while self_hosted grades directly (plan 21,
// Decision 8).
func newHarnessEnv(t *testing.T, envKind string, scripts [][]provider.Chunk, errs []error) *harness {
	t.Helper()
	pool := pgtest.NewPool(t)
	sid, envID := pgtest.NewSession(t, pool, envKind)
	fake := &fakeProvider{scripts: scripts, errs: errs}
	reg, err := provider.NewRegistry(
		[]provider.Route{{Model: "*", Config: provider.Config{Protocol: "fake", BaseURL: "http://fake"}}},
		map[string]provider.Factory{"fake": func(cfg provider.Config) (provider.Provider, error) {
			fake.model = cfg.Model
			return fake, nil
		}})
	if err != nil {
		t.Fatal(err)
	}
	return &harness{
		pool: pool, log: events.NewLog(pool), queue: queue.New(pool),
		provider: fake, brain: brain.New(pool, reg, nil, brain.Config{}),
		registry: reg, sessionID: sid, envID: envID,
	}
}

// wake mimics the control plane's user.message trigger: append + flip to
// running + enqueue, one transaction, the running pair ahead of the message as
// the trigger writes it (#793).
func (h *harness) wake(t *testing.T, text string) {
	t.Helper()
	payload, _ := json.Marshal(map[string]any{
		"content": []map[string]string{{"type": "text", "text": text}},
	})
	_, err := h.log.AppendTransition(context.Background(), h.sessionID,
		[]events.NewEvent{{Type: domain.EventUserMessage, Payload: payload}},
		[]events.ThreadTransition{{Status: domain.SessionRunning}},
		events.AppendOptions{
			Then: func(ctx context.Context, tx pgx.Tx) error {
				_, err := h.queue.Enqueue(ctx, tx, h.envID, h.sessionID, queue.ModelTurn)
				return err
			},
		})
	if err != nil {
		t.Fatalf("wake: %v", err)
	}
}

// postToolResult exercises the control plane's actual receipt and scheduling.
func (h *harness) postToolResult(t *testing.T, eventType domain.EventType, payload map[string]any) {
	t.Helper()
	key := apitest.OwnedKey(t, h.pool)
	payload["type"] = string(eventType)
	raw, err := json.Marshal(map[string]any{"events": []any{payload}})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/sessions/"+h.sessionID.String()+"/events", bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-api-key", key)
	if eventType == domain.EventUserToolResult {
		// A BYOC worker's event, admitted under its environment key alone (#662).
		if h.workerKey == "" {
			key, err := api.IssueEnvironmentKey(context.Background(), h.pool, h.envID.String(), "brain-test-worker")
			if err != nil {
				t.Fatal(err)
			}
			h.workerKey = key
		}
		req.Header.Del("x-api-key")
		req.Header.Set("Authorization", "Bearer "+h.workerKey)
	}
	rec := httptest.NewRecorder()
	api.NewHandler(h.pool, nil, nil, nil).ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("post result: %d %s", rec.Code, rec.Body.String())
	}
}

// liveWork counts the session's not-yet-finished model_turn items.
func (h *harness) liveWork(t *testing.T) int {
	t.Helper()
	var n int
	if err := h.pool.QueryRow(context.Background(),
		`SELECT count(*) FROM work_items WHERE session_id=$1 AND state != 'stopped'`,
		h.sessionID.String()).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// liveOf counts the session's not-yet-finished items of one kind.
func (h *harness) liveOf(t *testing.T, kind queue.Kind) int {
	t.Helper()
	var n int
	if err := h.pool.QueryRow(context.Background(),
		`SELECT count(*) FROM work_items WHERE session_id=$1 AND kind=$2 AND state != 'stopped'`,
		h.sessionID.String(), string(kind)).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// harvestChainGrading reads the trigger flag off the session's live
// outputs_harvest item — true for the grading cycle's own harvest, false for
// the one a session's idle asked for (docs/plan/38).
func (h *harness) harvestChainGrading(t *testing.T) bool {
	t.Helper()
	var v *bool
	if err := h.pool.QueryRow(context.Background(),
		`SELECT (metadata->>'chain_grading')::bool FROM work_items
		  WHERE session_id=$1 AND kind IN ('outputs_harvest','idle_outputs_harvest')
		    AND state IN ('queued', 'starting', 'active')`,
		h.sessionID.String()).Scan(&v); err != nil {
		t.Fatal(err)
	}
	if v == nil {
		t.Fatal("the live outputs_harvest item carries no chain_grading key")
	}
	return *v
}

// retryStatus reads the retry_status variant of the session's last
// session.error event.
func (h *harness) retryStatus(t *testing.T) string {
	t.Helper()
	evs, err := h.log.List(context.Background(), h.sessionID, events.ListQuery{Types: []string{"session.error"}})
	if err != nil || len(evs) == 0 {
		t.Fatalf("no session.error events: %v", err)
	}
	var p struct {
		Error struct {
			RetryStatus struct {
				Type string `json:"type"`
			} `json:"retry_status"`
		} `json:"error"`
	}
	if err := json.Unmarshal(evs[len(evs)-1].Body, &p); err != nil {
		t.Fatal(err)
	}
	return p.Error.RetryStatus.Type
}

func (h *harness) countType(t *testing.T, typ string) int {
	t.Helper()
	n := 0
	for _, got := range h.types(t) {
		if got == typ {
			n++
		}
	}
	return n
}

func toolUseChunk(id, name string) provider.Chunk {
	return provider.Chunk{Kind: provider.KindToolUse, ToolUse: &provider.ToolUse{
		ID: id, Name: name, Input: json.RawMessage(`{}`)}}
}

func (h *harness) runOnce(t *testing.T) {
	t.Helper()
	found, err := h.brain.RunOnce(context.Background())
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if !found {
		t.Fatal("RunOnce found no work")
	}
}

func (h *harness) types(t *testing.T) []string {
	t.Helper()
	evs, err := h.log.List(context.Background(), h.sessionID, events.ListQuery{})
	if err != nil {
		t.Fatal(err)
	}
	out := make([]string, len(evs))
	for i, ev := range evs {
		out[i] = string(ev.Type)
	}
	return out
}

func (h *harness) status(t *testing.T) string {
	t.Helper()
	var s string
	if err := h.pool.QueryRow(context.Background(),
		`SELECT status FROM sessions WHERE id = $1`, h.sessionID.String()).Scan(&s); err != nil {
		t.Fatal(err)
	}
	return s
}

func stopReasonType(t *testing.T, body []byte) string {
	t.Helper()
	var p struct {
		StopReason struct {
			Type string `json:"type"`
		} `json:"stop_reason"`
	}
	if err := json.Unmarshal(body, &p); err != nil {
		t.Fatalf("idle payload %s: %v", body, err)
	}
	return p.StopReason.Type
}

// typesEqual compares a log against the expected sequence written without
// the primary-thread events: every session.status_* is paired with its
// session.thread_status_* (plan 35 decision 12, one rule, pinned by
// TestStatusEventsComeInPrimaryThreadPairs), so the turn-shape assertions
// below state the session-level sequence and the pairing is applied here.
// withPrimaryThread inserts the primary thread's status event after
// session.status_running and before every other session status event, as the
// log records them (#674), and the session.usage the log puts between the
// thread's idle and the session's (plan 68).
func withPrimaryThread(types []string) []string {
	out := make([]string, 0, len(types)*2)
	for _, ty := range types {
		switch ty {
		case "session.status_running":
			out = append(out, ty, "session.thread_status_running")
			continue
		case "session.status_idle":
			out = append(out, "session.thread_status_idle", "session.usage")
		case "session.status_rescheduled":
			out = append(out, "session.thread_status_rescheduled")
		case "session.status_terminated":
			out = append(out, "session.thread_status_terminated")
		}
		out = append(out, ty)
	}
	return out
}

func typesEqual(got, want []string) bool {
	want = withPrimaryThread(want)
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

// --- tests ---

func TestSimpleTurn(t *testing.T) {
	h := newHarness(t, [][]provider.Chunk{{
		provider.Chunk{Kind: provider.KindThinkingDelta, Index: 0, Text: "hmm"},
		textChunk(1, "Hel"), textChunk(1, "lo"),
		done("end_turn", 7),
	}}, nil)
	h.wake(t, "hi")
	h.runOnce(t)

	want := []string{
		"session.status_running", "user.message",
		"span.model_request_start", "agent.thinking", "agent.message",
		"span.model_request_end", "session.status_idle",
	}
	if got := h.types(t); !typesEqual(got, want) {
		t.Errorf("event log:\n got %v\nwant %v", got, want)
	}
	if got := h.status(t); got != "idle" {
		t.Errorf("status = %q, want idle", got)
	}

	// The turn's request came from replay; the model string passed through.
	req := h.provider.calls[0]
	if h.provider.model != "fixture-model" {
		t.Errorf("provider model = %q", h.provider.model)
	}
	if len(req.Messages) != 1 || req.Messages[0].Role != "user" {
		t.Fatalf("request messages = %+v", req.Messages)
	}
	var blocks []map[string]any
	_ = json.Unmarshal(req.Messages[0].Content, &blocks)
	if len(blocks) != 1 || blocks[0]["type"] != "text" || blocks[0]["text"] != "hi" {
		t.Errorf("request content = %s", req.Messages[0].Content)
	}

	// agent.message carries the accumulated text; idle carries end_turn.
	evs, _ := h.log.List(context.Background(), h.sessionID, events.ListQuery{Types: []string{"agent.message"}})
	var msg struct {
		Content []domain.ContentBlock `json:"content"`
	}
	if err := json.Unmarshal(evs[0].Body, &msg); err != nil {
		t.Fatal(err)
	}
	if len(msg.Content) != 1 || msg.Content[0].Text != "Hello" {
		t.Errorf("agent.message content = %+v", msg.Content)
	}
	evs, _ = h.log.List(context.Background(), h.sessionID, events.ListQuery{Types: []string{"session.status_idle"}})
	if stop := stopReasonType(t, evs[0].Body); stop != "end_turn" {
		t.Errorf("idle stop_reason = %q, payload %s", stop, evs[0].Body)
	}

	// Usage folded into the session; consumed inbound stamped; work done.
	var usageRaw []byte
	_ = h.pool.QueryRow(context.Background(), `SELECT usage FROM sessions WHERE id=$1`, h.sessionID.String()).Scan(&usageRaw)
	var usage domain.Usage
	_ = json.Unmarshal(usageRaw, &usage)
	if usage.OutputTokens != 7 || usage.InputTokens != 10 {
		t.Errorf("session usage = %+v", usage)
	}
	evs, _ = h.log.List(context.Background(), h.sessionID, events.ListQuery{Types: []string{"user.message"}})
	if evs[0].ProcessedAt == nil {
		t.Error("consumed user.message not stamped processed")
	}
	var live int
	_ = h.pool.QueryRow(context.Background(),
		`SELECT count(*) FROM work_items WHERE session_id=$1 AND state != 'stopped'`, h.sessionID.String()).Scan(&live)
	if live != 0 {
		t.Errorf("%d work items still live after the turn", live)
	}
}

func TestToolUseSuspendsAndResumes(t *testing.T) {
	h := newHarness(t, [][]provider.Chunk{
		{
			provider.Chunk{Kind: provider.KindToolUse, ToolUse: &provider.ToolUse{
				ID: "toolu_provider_side", Name: "lookup", Input: json.RawMessage(`{"q":"go"}`)}},
			done("tool_use", 3),
		},
		{textChunk(0, "It is a language."), done("end_turn", 5)},
	}, nil)

	// The agent has one custom tool; its definition reaches the model. A custom
	// tool is client-executed, so this exercises the user.custom_tool_result
	// round-trip (no executor, no tool_exec item).
	agentJSON := fmt.Sprintf(`{"type":"agent","id":"agent_x","version":1,"name":"n",
		"model":{"id":"fixture-model"},"system":"answer tersely","description":"",
		"tools":[{"type":"custom","name":"lookup","description":"look things up","input_schema":{"type":"object"}}],
		"mcp_servers":[],"skills":[],"multiagent":null}`)
	if _, err := h.pool.Exec(context.Background(),
		`UPDATE sessions SET resolved_agent = $2 WHERE id = $1`, h.sessionID.String(), agentJSON); err != nil {
		t.Fatal(err)
	}

	h.wake(t, "what is go?")
	h.runOnce(t)

	// The custom call advertises its result wait to a cookbook client.
	want := []string{
		"session.status_running", "user.message",
		"span.model_request_start", "agent.custom_tool_use", "span.model_request_end", "session.status_idle",
	}
	if got := h.types(t); !typesEqual(got, want) {
		t.Fatalf("after tool turn:\n got %v\nwant %v", got, want)
	}
	if got := h.status(t); got != "idle" {
		t.Errorf("status while awaiting tool = %q, want idle", got)
	}
	req := h.provider.calls[0]
	if len(req.Tools) != 1 {
		t.Fatalf("model saw %d tools, want 1 (custom only): %s", len(req.Tools), req.Tools)
	}
	var tool map[string]any
	_ = json.Unmarshal(req.Tools[0], &tool)
	if tool["name"] != "lookup" || tool["type"] != nil {
		t.Errorf("tool def = %v", tool)
	}
	if req.System != "answer tersely" {
		t.Errorf("system = %q", req.System)
	}

	// A custom tool is client-executed: no tool_exec item is scheduled.
	if got := h.liveOf(t, queue.ToolExec); got != 0 {
		t.Errorf("client-executed custom tool enqueued %d tool_exec items, want 0", got)
	}

	// The result resumes the turn.
	evs, _ := h.log.List(context.Background(), h.sessionID, events.ListQuery{Types: []string{"agent.custom_tool_use"}})
	toolEventID := evs[0].ID.String()
	h.postToolResult(t, domain.EventUserCustomToolRes, map[string]any{
		"custom_tool_use_id": toolEventID,
		"content":            []map[string]string{{"type": "text", "text": "a programming language"}},
	})
	h.runOnce(t)

	if got := h.status(t); got != "idle" {
		t.Errorf("status after resume = %q, want idle", got)
	}
	// The resumed request rebuilt the conversation: assistant tool_use block
	// under the EVENT id, then the user tool_result referencing it.
	req = h.provider.calls[1]
	if len(req.Messages) != 3 {
		t.Fatalf("resumed request has %d messages: %+v", len(req.Messages), req.Messages)
	}
	var assistant []map[string]any
	_ = json.Unmarshal(req.Messages[1].Content, &assistant)
	if req.Messages[1].Role != "assistant" || assistant[0]["type"] != "tool_use" ||
		assistant[0]["id"] != toolEventID || assistant[0]["name"] != "lookup" {
		t.Errorf("assistant turn = %v", assistant)
	}
	var user []map[string]any
	_ = json.Unmarshal(req.Messages[2].Content, &user)
	if req.Messages[2].Role != "user" || user[0]["type"] != "tool_result" || user[0]["tool_use_id"] != toolEventID {
		t.Errorf("tool_result turn = %v", user)
	}
}

// A built-in toolset tool is platform-executed: its use is emitted as
// agent.tool_use (not custom) and a tool_exec item is enqueued in the same
// commit for an executor to pick up. The session stays running.
func TestBuiltinToolUseEnqueuesToolExec(t *testing.T) {
	h := newHarnessEnv(t, "cloud", [][]provider.Chunk{
		{
			provider.Chunk{Kind: provider.KindToolUse, ToolUse: &provider.ToolUse{
				ID: "toolu_provider_side", Name: "bash", Input: json.RawMessage(`{"command":"ls"}`)}},
			done("tool_use", 3),
		},
	}, nil)

	agentJSON := `{"type":"agent","id":"agent_x","version":1,"name":"n",
		"model":{"id":"fixture-model"},"system":"do the task","description":"",
		"tools":[{"type":"agent_toolset_20260401"}],
		"mcp_servers":[],"skills":[],"multiagent":null}`
	if _, err := h.pool.Exec(context.Background(),
		`UPDATE sessions SET resolved_agent = $2 WHERE id = $1`, h.sessionID.String(), agentJSON); err != nil {
		t.Fatal(err)
	}

	h.wake(t, "list the files")
	h.runOnce(t)

	// The intent is a platform tool_use, and the session is still running.
	want := []string{
		"session.status_running", "user.message",
		"span.model_request_start", "agent.tool_use", "span.model_request_end",
	}
	if got := h.types(t); !typesEqual(got, want) {
		t.Fatalf("after tool turn:\n got %v\nwant %v", got, want)
	}
	if got := h.status(t); got != "running" {
		t.Errorf("status while awaiting tool = %q, want running", got)
	}

	// The model was offered the eight built-in tools, no custom.
	if got := len(h.provider.calls[0].Tools); got != 8 {
		t.Errorf("model saw %d tools, want 8 built-in", got)
	}

	// A tool_exec item is queued for an executor; the model_turn item is done.
	if got := h.liveOf(t, queue.ToolExec); got != 1 {
		t.Errorf("tool_exec items = %d, want 1", got)
	}
	if got := h.liveOf(t, queue.ModelTurn); got != 0 {
		t.Errorf("model_turn items still live = %d, want 0 (completed on suspend)", got)
	}

	// The intent carries the name and input the executor will run.
	evs, _ := h.log.List(context.Background(), h.sessionID, events.ListQuery{Types: []string{"agent.tool_use"}})
	if len(evs) != 1 {
		t.Fatalf("agent.tool_use events = %d", len(evs))
	}
	var body struct {
		Name  string         `json:"name"`
		Input map[string]any `json:"input"`
	}
	_ = json.Unmarshal(evs[0].Body, &body)
	if body.Name != "bash" || body.Input["command"] != "ls" {
		t.Errorf("intent body = %+v", body)
	}
}

// A turn with a web tool enqueues web_exec INSTEAD of tool_exec — even when a
// sandbox tool rides the same turn. A tool_exec is visible to a BYOC worker,
// whose official toolset implements only the six sandbox tools and answers
// the whole unanswered set, so it must not see the log while a web call is
// outstanding; the executor's web driver answers the web calls and chains the
// tool_exec itself (docs/plan/15_web-tools.md).
func TestWebToolUseEnqueuesWebExecOnly(t *testing.T) {
	h := newHarness(t, [][]provider.Chunk{
		{
			provider.Chunk{Kind: provider.KindToolUse, ToolUse: &provider.ToolUse{
				ID: "toolu_web", Name: "web_search", Input: json.RawMessage(`{"query":"weather in taipei"}`)}},
			provider.Chunk{Kind: provider.KindToolUse, ToolUse: &provider.ToolUse{
				ID: "toolu_sand", Name: "bash", Input: json.RawMessage(`{"command":"ls"}`)}},
			done("tool_use", 3),
		},
	}, nil)

	agentJSON := `{"type":"agent","id":"agent_x","version":1,"name":"n",
		"model":{"id":"fixture-model"},"system":"do the task","description":"",
		"tools":[{"type":"agent_toolset_20260401"}],
		"mcp_servers":[],"skills":[],"multiagent":null}`
	if _, err := h.pool.Exec(context.Background(),
		`UPDATE sessions SET resolved_agent = $2 WHERE id = $1`, h.sessionID.String(), agentJSON); err != nil {
		t.Fatal(err)
	}

	h.wake(t, "look up the weather and list the files")
	h.runOnce(t)

	if got := h.liveOf(t, queue.WebExec); got != 1 {
		t.Errorf("web_exec items = %d, want 1", got)
	}
	if got := h.liveOf(t, queue.ToolExec); got != 0 {
		t.Errorf("tool_exec items = %d, want 0 — the web driver chains it", got)
	}
	if got := h.status(t); got != "running" {
		t.Errorf("status while awaiting tools = %q, want running", got)
	}
}

// TestToolExecEnqueueCapturesTurnTrace pins the brain half of cross-process
// tracing: when a turn suspends on a platform tool, the tool_exec item it
// enqueues carries the turn's model_request span as its trace context, so the
// executor or BYOC worker that runs it parents its tool spans on this turn.
func TestToolExecEnqueueCapturesTurnTrace(t *testing.T) {
	// A real (sampled) provider so StartModelRequest's span has a valid context
	// the enqueue can capture; the brain resolves it via the global provider.
	recorder := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	t.Cleanup(func() { otel.SetTracerProvider(prev) })

	h := newHarness(t, [][]provider.Chunk{
		{
			provider.Chunk{Kind: provider.KindToolUse, ToolUse: &provider.ToolUse{
				ID: "toolu_provider_side", Name: "bash", Input: json.RawMessage(`{"command":"ls"}`)}},
			done("tool_use", 3),
		},
	}, nil)
	agentJSON := `{"type":"agent","id":"agent_x","version":1,"name":"n",
		"model":{"id":"fixture-model"},"system":"do the task","description":"",
		"tools":[{"type":"agent_toolset_20260401"}],
		"mcp_servers":[],"skills":[],"multiagent":null}`
	if _, err := h.pool.Exec(context.Background(),
		`UPDATE sessions SET resolved_agent = $2 WHERE id = $1`, h.sessionID.String(), agentJSON); err != nil {
		t.Fatal(err)
	}

	h.wake(t, "list the files")
	h.runOnce(t)

	if got := h.liveOf(t, queue.ToolExec); got != 1 {
		t.Fatalf("tool_exec items = %d, want 1", got)
	}

	// The turn's model_request span is the trace the enqueue must have captured.
	var turnSpan sdktrace.ReadOnlySpan
	for _, s := range recorder.Ended() {
		if s.Name() == "model_request" {
			turnSpan = s
			break
		}
	}
	if turnSpan == nil {
		t.Fatal("no model_request span recorded")
	}

	var tp2 string
	if err := h.pool.QueryRow(context.Background(),
		`SELECT trace_context->>'traceparent' FROM work_items WHERE session_id=$1 AND kind='tool_exec'`,
		h.sessionID.String()).Scan(&tp2); err != nil {
		t.Fatalf("read tool_exec trace_context: %v", err)
	}
	sc := trace.SpanContextFromContext(telemetry.Extract(context.Background(), map[string]string{"traceparent": tp2}))
	if sc.TraceID() != turnSpan.SpanContext().TraceID() {
		t.Errorf("enqueued trace id = %s, want the turn's %s", sc.TraceID(), turnSpan.SpanContext().TraceID())
	}
	if sc.SpanID() != turnSpan.SpanContext().SpanID() {
		t.Errorf("enqueued parent span id = %s, want the turn span %s", sc.SpanID(), turnSpan.SpanContext().SpanID())
	}
}

// An always_ask built-in tool suspends the turn for human confirmation: the
// session idles with a requires_action stop_reason naming the tool_use event,
// the intent carries evaluated_permission "ask", and NO tool_exec is enqueued —
// every tool waits until a user.tool_confirmation resumes the session.
func TestAlwaysAskToolSuspendsWithRequiresAction(t *testing.T) {
	h := newHarness(t, [][]provider.Chunk{
		{
			provider.Chunk{Kind: provider.KindToolUse, ToolUse: &provider.ToolUse{
				ID: "toolu_side", Name: "bash", Input: json.RawMessage(`{"command":"ls"}`)}},
			done("tool_use", 3),
		},
	}, nil)

	agentJSON := `{"type":"agent","id":"agent_x","version":1,"name":"n",
		"model":{"id":"fixture-model"},"system":"do the task","description":"",
		"tools":[{"type":"agent_toolset_20260401","default_config":{"permission_policy":{"type":"always_ask"}}}],
		"mcp_servers":[],"skills":[],"multiagent":null}`
	if _, err := h.pool.Exec(context.Background(),
		`UPDATE sessions SET resolved_agent = $2 WHERE id = $1`, h.sessionID.String(), agentJSON); err != nil {
		t.Fatal(err)
	}

	h.wake(t, "list the files")
	h.runOnce(t)

	want := []string{
		"session.status_running", "user.message",
		"span.model_request_start", "agent.tool_use", "span.model_request_end",
		"session.status_idle",
	}
	if got := h.types(t); !typesEqual(got, want) {
		t.Fatalf("after ask turn:\n got %v\nwant %v", got, want)
	}
	if got := h.status(t); got != "idle" {
		t.Errorf("status awaiting confirmation = %q, want idle", got)
	}

	// No tool ran or was queued: everything waits on confirmation.
	if got := h.liveOf(t, queue.ToolExec); got != 0 {
		t.Errorf("tool_exec items = %d, want 0 (gated on confirmation)", got)
	}
	if got := h.liveOf(t, queue.ModelTurn); got != 0 {
		t.Errorf("model_turn live = %d, want 0 (completed on suspend)", got)
	}

	// The intent records that it paused for confirmation.
	useEvs, _ := h.log.List(context.Background(), h.sessionID, events.ListQuery{Types: []string{"agent.tool_use"}})
	if len(useEvs) != 1 {
		t.Fatalf("agent.tool_use events = %d, want 1", len(useEvs))
	}
	var use struct {
		EvaluatedPermission string `json:"evaluated_permission"`
	}
	_ = json.Unmarshal(useEvs[0].Body, &use)
	if use.EvaluatedPermission != "ask" {
		t.Errorf("evaluated_permission = %q, want ask", use.EvaluatedPermission)
	}

	// The idle event blocks on exactly that tool_use event.
	idleEvs, _ := h.log.List(context.Background(), h.sessionID, events.ListQuery{Types: []string{"session.status_idle"}})
	if len(idleEvs) != 1 {
		t.Fatalf("session.status_idle events = %d, want 1", len(idleEvs))
	}
	var idle struct {
		StopReason struct {
			Type     string   `json:"type"`
			EventIDs []string `json:"event_ids"`
		} `json:"stop_reason"`
	}
	_ = json.Unmarshal(idleEvs[0].Body, &idle)
	if idle.StopReason.Type != "requires_action" {
		t.Errorf("stop_reason type = %q, want requires_action", idle.StopReason.Type)
	}
	if len(idle.StopReason.EventIDs) != 1 || idle.StopReason.EventIDs[0] != useEvs[0].ID.String() {
		t.Errorf("event_ids = %v, want [%s]", idle.StopReason.EventIDs, useEvs[0].ID)
	}
}

// A turn mixing an always_ask tool with an always_allow tool gates the whole
// turn: requires_action names only the ask tool, nothing runs (no tool_exec)
// until confirmation, and each intent records its own evaluated_permission.
func TestMixedPolicyTurnGatesEverythingButNamesOnlyAsk(t *testing.T) {
	h := newHarnessEnv(t, "cloud", [][]provider.Chunk{
		{
			provider.Chunk{Kind: provider.KindToolUse, ToolUse: &provider.ToolUse{
				ID: "toolu_a", Name: "bash", Input: json.RawMessage(`{"command":"ls"}`)}},
			provider.Chunk{Kind: provider.KindToolUse, ToolUse: &provider.ToolUse{
				ID: "toolu_b", Name: "read", Input: json.RawMessage(`{"file_path":"x"}`)}},
			done("tool_use", 3),
		},
	}, nil)

	// Default always_allow, bash overridden to always_ask.
	agentJSON := `{"type":"agent","id":"agent_x","version":1,"name":"n",
		"model":{"id":"fixture-model"},"system":"s","description":"",
		"tools":[{"type":"agent_toolset_20260401","configs":[{"name":"bash","permission_policy":{"type":"always_ask"}}]}],
		"mcp_servers":[],"skills":[],"multiagent":null}`
	if _, err := h.pool.Exec(context.Background(),
		`UPDATE sessions SET resolved_agent = $2 WHERE id = $1`, h.sessionID.String(), agentJSON); err != nil {
		t.Fatal(err)
	}

	h.wake(t, "go")
	h.runOnce(t)

	if got := h.status(t); got != "idle" {
		t.Errorf("status = %q, want idle", got)
	}
	if got := h.liveOf(t, queue.ToolExec); got != 0 {
		t.Errorf("tool_exec = %d, want 0 (whole turn gated)", got)
	}

	useEvs, _ := h.log.List(context.Background(), h.sessionID, events.ListQuery{Types: []string{"agent.tool_use"}})
	if len(useEvs) != 2 {
		t.Fatalf("agent.tool_use events = %d, want 2", len(useEvs))
	}
	perm := map[string]string{}
	askID := ""
	for _, e := range useEvs {
		var b struct {
			Name                string `json:"name"`
			EvaluatedPermission string `json:"evaluated_permission"`
		}
		_ = json.Unmarshal(e.Body, &b)
		perm[b.Name] = b.EvaluatedPermission
		if b.Name == "bash" {
			askID = e.ID.String()
		}
	}
	if perm["bash"] != "ask" || perm["read"] != "allow" {
		t.Errorf("permissions = %v, want bash=ask read=allow", perm)
	}

	// requires_action names only the ask tool.
	idleEvs, _ := h.log.List(context.Background(), h.sessionID, events.ListQuery{Types: []string{"session.status_idle"}})
	if len(idleEvs) != 1 {
		t.Fatalf("session.status_idle events = %d, want 1", len(idleEvs))
	}
	var idle struct {
		StopReason struct {
			Type     string   `json:"type"`
			EventIDs []string `json:"event_ids"`
		} `json:"stop_reason"`
	}
	_ = json.Unmarshal(idleEvs[0].Body, &idle)
	if idle.StopReason.Type != "requires_action" ||
		len(idle.StopReason.EventIDs) != 1 || idle.StopReason.EventIDs[0] != askID {
		t.Errorf("stop_reason = %+v, want requires_action naming %s", idle.StopReason, askID)
	}
}

func TestMidTurnMessageChainsIntoNextTurn(t *testing.T) {
	h := newHarness(t, [][]provider.Chunk{
		{textChunk(0, "first answer"), done("end_turn", 2)},
		{textChunk(0, "second answer"), done("end_turn", 2)},
	}, nil)
	// The second message arrives after turn 1's replay (session already
	// running: the API would only append) — the settlement check must catch
	// it and chain a new turn instead of idling past it.
	h.provider.onGenerate = func(call int) {
		if call != 0 {
			return
		}
		// The input is processed when the request that consumes it starts,
		// not when its turn settles (#793): "one" is stamped already.
		if one := h.messages(t); len(one) != 1 || one[0].ProcessedAt == nil {
			t.Errorf("while request 1 runs, messages = %v, want \"one\" stamped", one)
		}
		payload, _ := json.Marshal(map[string]any{"content": "two"})
		if _, err := h.log.Append(context.Background(), h.sessionID, []events.NewEvent{
			{Type: domain.EventUserMessage, Payload: payload},
		}); err != nil {
			t.Errorf("mid-turn append: %v", err)
		}
	}
	h.wake(t, "one")
	h.runOnce(t)
	// Request 1 did not consume "two", so it is still queued: the request
	// that does has not started.
	if msgs := h.messages(t); len(msgs) != 2 || msgs[1].ProcessedAt != nil {
		t.Errorf("after turn 1, messages = %v, want \"two\" unprocessed", msgs)
	}

	// Turn 1 settled without idling: the pending message chained a turn.
	if got := h.status(t); got != "running" {
		t.Errorf("status between chained turns = %q, want running", got)
	}
	var idles int
	for _, typ := range h.types(t) {
		if typ == "session.status_idle" {
			idles++
		}
	}
	if idles != 0 {
		t.Errorf("session idled past a pending message (%d idle events)", idles)
	}

	h.runOnce(t)
	if got := h.status(t); got != "idle" {
		t.Errorf("status after chained turn = %q, want idle", got)
	}
	// One flip, one idle: the chain never re-announced running.
	var running int
	for _, typ := range h.types(t) {
		if typ == "session.status_running" {
			running++
		}
	}
	if running != 1 {
		t.Errorf("session.status_running count = %d, want 1", running)
	}
	// Turn 2's replay saw both messages. "two" is on the log ahead of the
	// first answer, where it was received, but request 1 never saw it:
	// request 2 consumed it, so it replays after the answer, as its own user
	// turn (#793 item 4). Replayed at its seq, it would merge into "one" and
	// leave the chained request ending on the assistant's reply — a prefill.
	req := h.provider.calls[1]
	if len(req.Messages) != 3 || req.Messages[0].Role != "user" ||
		req.Messages[1].Role != "assistant" || req.Messages[2].Role != "user" {
		t.Fatalf("chained request messages = %d: %+v", len(req.Messages), req.Messages)
	}
	for i, want := range map[int]string{0: "one", 1: "first answer", 2: "two"} {
		var blocks []map[string]any
		_ = json.Unmarshal(req.Messages[i].Content, &blocks)
		if len(blocks) != 1 || blocks[0]["text"] != want {
			t.Errorf("message %d = %v, want %q alone", i, blocks, want)
		}
	}
	// Each message is stamped 1 µs before the start of the request that
	// consumed it, as the reference stamps it: "one" by request 1, "two" by
	// request 2.
	starts, _ := h.log.List(context.Background(), h.sessionID, events.ListQuery{Types: []string{"span.model_request_start"}})
	msgs := h.messages(t)
	if len(starts) != 2 || len(msgs) != 2 {
		t.Fatalf("%d starts, %d messages", len(starts), len(msgs))
	}
	for i, m := range msgs {
		want := starts[i].ProcessedAt.Add(-time.Microsecond)
		if m.ProcessedAt == nil || !m.ProcessedAt.Equal(want) {
			t.Errorf("message %d processed_at = %v, want %v", i, m.ProcessedAt, want)
		}
	}
}

// messages lists the session's user.message rows in seq order.
func (h *harness) messages(t *testing.T) []domain.Event {
	t.Helper()
	evs, err := h.log.List(context.Background(), h.sessionID, events.ListQuery{Types: []string{"user.message"}})
	if err != nil {
		t.Fatal(err)
	}
	return evs
}

// A brain that dies after its span start leaves the start, and the stamps it
// wrote, on the log (docs/DIVERGENCES.md, the crash-window entry). The reclaim
// replays the message by its row — replay never reads processed_at — into the
// retried request, the settle does not chain on it (it is below the
// watermark), and its stamp stays the dead start's: that request is where
// the reference would say it was consumed.
func TestCrashAfterTheSpanStartKeepsTheStamp(t *testing.T) {
	h := newHarness(t, [][]provider.Chunk{
		{textChunk(0, "answered"), done("end_turn", 1)},
	}, nil)
	h.wake(t, "one")
	ctx := context.Background()
	if item, err := h.queue.Claim(ctx, queue.ModelTurn, 30*time.Millisecond); err != nil || item == nil {
		t.Fatalf("pre-claim: %+v %v", item, err)
	}
	if _, _, err := h.log.StartModelRequestOn(ctx, h.sessionID, "", events.Backend{}, nil); err != nil {
		t.Fatal(err)
	}
	stamped := h.messages(t)[0].ProcessedAt
	if stamped == nil {
		t.Fatal("the dead start did not stamp its input")
	}
	time.Sleep(40 * time.Millisecond)

	h.runOnce(t)
	if len(h.provider.calls) != 1 {
		t.Fatalf("provider calls = %d, want the one retried request", len(h.provider.calls))
	}
	req := h.provider.calls[0]
	if len(req.Messages) != 1 || req.Messages[0].Role != "user" || !strings.Contains(string(req.Messages[0].Content), "one") {
		t.Errorf("retried request = %+v, want the message", req.Messages)
	}
	if got := h.status(t); got != "idle" {
		t.Errorf("status = %q, want idle: nothing is pending", got)
	}
	if got := h.messages(t)[0].ProcessedAt; got == nil || !got.Equal(*stamped) {
		t.Errorf("processed_at = %v, want the dead start's %v", got, stamped)
	}
}

// A message and a user.define_outcome that land after the turn's claim and
// before its span start have seqs below the start, so that start consumes
// them: it stamps both (#793), and the request it opens must carry both,
// which it does because the turn reads its history once, after the start
// commits, bounded by it. The outcome begins work with the request that reads
// its definition, so it reads running for that whole cycle, not pending. The
// route's factory runs in exactly that gap — the provider is resolved after
// the claim and before the start — so the inputs land there.
func TestInputsLandingBeforeTheSpanStartJoinTheRequest(t *testing.T) {
	h := newHarness(t, [][]provider.Chunk{
		{textChunk(0, "answered both"), done("end_turn", 2)},
	}, nil)
	outcomeID := domain.NewID(domain.PrefixOutcome)
	landed := false
	reg, err := provider.NewRegistry(
		[]provider.Route{{Model: "*", Config: provider.Config{Protocol: "fake", BaseURL: "http://fake"}}},
		map[string]provider.Factory{"fake": func(provider.Config) (provider.Provider, error) {
			if !landed {
				landed = true
				msg, _ := json.Marshal(map[string]any{"content": "two"})
				goal, _ := json.Marshal(map[string]any{
					"description": "Build it", "rubric": map[string]any{"type": "text", "content": "# Rubric"},
					"max_iterations": 3, "outcome_id": outcomeID,
				})
				// As the API accepts a define_outcome: the event and its
				// pending entry in one commit.
				if _, err := h.log.AppendWith(context.Background(), h.sessionID, []events.NewEvent{
					{Type: domain.EventUserMessage, Payload: msg},
					{Type: domain.EventUserDefineOutcome, Payload: goal},
				}, events.AppendOptions{MutateOutcomes: func(evals []domain.OutcomeEvaluation) ([]domain.OutcomeEvaluation, error) {
					return append(evals, domain.OutcomeEvaluation{
						Type: "outcome_evaluation", OutcomeID: outcomeID,
						Description: "Build it", Result: domain.OutcomeResultPending,
					}), nil
				}}); err != nil {
					t.Errorf("append before the start: %v", err)
				}
			}
			return h.provider, nil
		}})
	if err != nil {
		t.Fatal(err)
	}
	h.brain, h.registry = brain.New(h.pool, reg, nil, brain.Config{}), reg
	var during []domain.OutcomeEvaluation
	h.provider.onGenerate = func(call int) {
		if call == 0 {
			during = h.outcomes(t)
		}
	}
	h.wake(t, "one")
	h.runOnce(t)

	if !landed || len(h.provider.calls) != 1 {
		t.Fatalf("landed %v, provider calls = %d; want the inputs landed and one request", landed, len(h.provider.calls))
	}
	req := h.provider.calls[0]
	var blocks []map[string]any
	if len(req.Messages) == 1 {
		_ = json.Unmarshal(req.Messages[0].Content, &blocks)
	}
	if len(req.Messages) != 1 || req.Messages[0].Role != "user" || len(blocks) != 3 ||
		blocks[0]["text"] != "one" || blocks[1]["text"] != "two" ||
		!strings.Contains(fmt.Sprint(blocks[2]["text"]), "Work toward this outcome: Build it") {
		t.Fatalf("request messages = %+v, want one user turn holding \"one\", \"two\" and the outcome", req.Messages)
	}
	if len(during) != 1 || during[0].OutcomeID != outcomeID || during[0].Result != domain.OutcomeResultRunning {
		t.Errorf("outcome during the request = %+v, want %s running", during, outcomeID)
	}
	// The one start consumed all three.
	starts, _ := h.log.List(context.Background(), h.sessionID, events.ListQuery{Types: []string{"span.model_request_start"}})
	inputs, _ := h.log.List(context.Background(), h.sessionID, events.ListQuery{
		Types: []string{"user.message", "user.define_outcome"}})
	if len(starts) != 1 || len(inputs) != 3 {
		t.Fatalf("%d starts, %d inputs", len(starts), len(inputs))
	}
	want := starts[0].ProcessedAt.Add(-time.Microsecond)
	for _, in := range inputs {
		if in.ProcessedAt == nil || !in.ProcessedAt.Equal(want) {
			t.Errorf("%s %s processed_at = %v, want %v", in.Type, in.ID, in.ProcessedAt, want)
		}
	}
}

// A message posted while a tool turn's request is in flight joins the user
// turn that answers the call, after the result, rather than the user turn
// ahead of a call it never prompted (#793 item 4; 2026-09-02 batch2 sessT
// idx 78 lists it after agent.tool_result, 58.8 ms before the next start).
func TestMidRequestMessageOnAToolTurnFollowsTheResult(t *testing.T) {
	h := newHarness(t, [][]provider.Chunk{
		{toolUseChunk("toolu_a", "lookup"), done("tool_use", 3)},
		{textChunk(0, "done"), done("end_turn", 2)},
	}, nil)
	h.customTool(t, "lookup")
	h.provider.onGenerate = func(call int) {
		if call != 0 {
			return
		}
		payload, _ := json.Marshal(map[string]any{"content": "two"})
		if _, err := h.log.Append(context.Background(), h.sessionID, []events.NewEvent{
			{Type: domain.EventUserMessage, Payload: payload},
		}); err != nil {
			t.Errorf("mid-request append: %v", err)
		}
	}
	h.wake(t, "one")
	h.runOnce(t)

	uses, _ := h.log.List(context.Background(), h.sessionID, events.ListQuery{Types: []string{"agent.custom_tool_use"}})
	if len(uses) != 1 {
		t.Fatalf("tool intents = %d, want 1", len(uses))
	}
	h.postToolResult(t, domain.EventUserCustomToolRes, map[string]any{
		"custom_tool_use_id": uses[0].ID.String(),
		"content":            []map[string]string{{"type": "text", "text": "found"}},
	})
	h.runOnce(t)

	req := h.provider.calls[1]
	if len(req.Messages) != 3 {
		t.Fatalf("resumed request messages = %d: %+v", len(req.Messages), req.Messages)
	}
	var first, call, answer []map[string]any
	_ = json.Unmarshal(req.Messages[0].Content, &first)
	_ = json.Unmarshal(req.Messages[1].Content, &call)
	_ = json.Unmarshal(req.Messages[2].Content, &answer)
	if len(first) != 1 || first[0]["text"] != "one" {
		t.Errorf("first user turn = %v, want \"one\" alone", first)
	}
	if req.Messages[1].Role != "assistant" || len(call) != 1 || call[0]["type"] != "tool_use" {
		t.Errorf("assistant turn = %v, want the tool call", call)
	}
	if req.Messages[2].Role != "user" || len(answer) != 2 ||
		answer[0]["type"] != "tool_result" || answer[1]["text"] != "two" {
		t.Errorf("answering user turn = %v, want the result, then \"two\"", answer)
	}
}

func TestParallelToolCallsResumeOnFullSet(t *testing.T) {
	// A turn with two parallel tool calls must not resume on the first
	// result: the model protocol requires every tool_use answered in the
	// next request, so a partial replay would 400 and wedge the session.
	h := newHarness(t, [][]provider.Chunk{
		{toolUseChunk("toolu_a", "lookup"), toolUseChunk("toolu_b", "lookup"), done("tool_use", 3)},
		{textChunk(0, "both done"), done("end_turn", 2)},
	}, nil)
	h.customTool(t, "lookup")
	h.wake(t, "do two things")
	h.runOnce(t)

	evs, _ := h.log.List(context.Background(), h.sessionID, events.ListQuery{Types: []string{"agent.custom_tool_use"}})
	if len(evs) != 2 {
		t.Fatalf("tool intents = %d, want 2", len(evs))
	}
	if h.liveWork(t) != 0 {
		t.Fatalf("suspended turn left live work")
	}

	// First result: set incomplete, nothing scheduled, still idle.
	h.postToolResult(t, domain.EventUserCustomToolRes, map[string]any{
		"custom_tool_use_id": evs[0].ID.String(),
		"content":            []map[string]string{{"type": "text", "text": "one"}},
	})
	if n := h.liveWork(t); n != 0 {
		t.Fatalf("partial result set scheduled a turn (%d live items)", n)
	}
	if got := h.status(t); got != "idle" {
		t.Errorf("status after partial results = %q, want idle", got)
	}

	// Completing result: the turn resumes with both pairs in the replay.
	h.postToolResult(t, domain.EventUserCustomToolRes, map[string]any{
		"custom_tool_use_id": evs[1].ID.String(),
		"content":            []map[string]string{{"type": "text", "text": "two"}},
	})
	if n := h.liveWork(t); n != 1 {
		t.Fatalf("completing result scheduled %d turns, want 1", n)
	}
	h.runOnce(t)
	if got := h.status(t); got != "idle" {
		t.Errorf("status after resume = %q, want idle", got)
	}
	req := h.provider.calls[1]
	if len(req.Messages) != 3 {
		t.Fatalf("resumed request has %d messages", len(req.Messages))
	}
	var assistant, user []map[string]any
	_ = json.Unmarshal(req.Messages[1].Content, &assistant)
	_ = json.Unmarshal(req.Messages[2].Content, &user)
	if len(assistant) != 2 || assistant[0]["type"] != "tool_use" || assistant[1]["type"] != "tool_use" {
		t.Errorf("assistant turn = %v", assistant)
	}
	if len(user) != 2 || user[0]["tool_use_id"] != assistant[0]["id"] || user[1]["tool_use_id"] != assistant[1]["id"] {
		t.Errorf("tool_result pairing = %v vs %v", user, assistant)
	}
}

func TestEndTurnSettleChainsUnconsumedToolResult(t *testing.T) {
	// A tool result appended while a turn is mid-flight (its enqueue
	// suppressed by the live item) must chain the next turn even when the
	// in-flight turn settles end_turn — the end_turn pending check covers
	// tool results, not just user messages.
	h := newHarness(t, [][]provider.Chunk{
		{textChunk(0, "ok"), done("end_turn", 2)},
		{textChunk(0, "consumed the result"), done("end_turn", 2)},
	}, nil)

	h.provider.onGenerate = func(call int) {
		if call != 0 {
			return
		}
		// Inject the durable call after replay to exercise the watermark race.
		evs, err := h.log.Append(context.Background(), h.sessionID, []events.NewEvent{{
			Type:    domain.EventAgentCustomToolUse,
			Payload: json.RawMessage(`{"name":"lookup","input":{},"session_thread_id":null}`),
		}})
		if err != nil {
			t.Fatal(err)
		}
		toolID := evs[0].ID.String()
		h.postToolResult(t, domain.EventUserCustomToolRes, map[string]any{"custom_tool_use_id": toolID, "content": []map[string]string{{"type": "text", "text": "late result"}}})
	}
	h.wake(t, "hi")
	h.runOnce(t)

	// Settled without idling: the unconsumed result chained a turn.
	if got := h.status(t); got != "running" {
		t.Errorf("status after settle = %q, want running (chained)", got)
	}
	if n := h.countType(t, "session.status_idle"); n != 0 {
		t.Errorf("session idled past an unconsumed tool result")
	}
	var queued int
	_ = h.pool.QueryRow(context.Background(),
		`SELECT count(*) FROM work_items WHERE session_id=$1 AND state='queued'`,
		h.sessionID.String()).Scan(&queued)
	if queued != 1 {
		t.Fatalf("queued items after settle = %d, want 1 (requeued)", queued)
	}

	h.runOnce(t)
	if got := h.status(t); got != "idle" {
		t.Errorf("status after chained turn = %q, want idle", got)
	}
	evs, _ := h.log.List(context.Background(), h.sessionID, events.ListQuery{Types: []string{"user.custom_tool_result"}})
	if len(evs) != 1 || evs[0].ProcessedAt == nil {
		t.Errorf("chained turn did not consume the result: %+v", evs)
	}
}

func TestFailedTurnChainsPendingMessage(t *testing.T) {
	// A message that arrives mid-turn must not be stranded by a failing
	// model request: the failure is recorded, but the session stays running
	// and the pending message gets its turn.
	h := newHarness(t, [][]provider.Chunk{
		{textChunk(0, "partial")},
		{textChunk(0, "answered"), done("end_turn", 2)},
	}, []error{errors.New("upstream 529")})
	h.provider.onGenerate = func(call int) {
		if call != 0 {
			return
		}
		payload, _ := json.Marshal(map[string]any{"content": "second"})
		if _, err := h.log.Append(context.Background(), h.sessionID, []events.NewEvent{
			{Type: domain.EventUserMessage, Payload: payload},
		}); err != nil {
			t.Errorf("mid-turn append: %v", err)
		}
	}
	h.wake(t, "first")
	h.runOnce(t)

	if n := h.countType(t, "session.error"); n != 1 {
		t.Fatalf("session.error count = %d, want 1", n)
	}
	if n := h.countType(t, "session.status_idle"); n != 0 {
		t.Errorf("failed turn idled past a pending message")
	}
	if got := h.status(t); got != "running" {
		t.Errorf("status = %q, want running (chained)", got)
	}
	// The session is about to retry, so the error must not claim its
	// retries are exhausted: "exhausted" is the terminal variant, and a
	// client that stops reading on it would miss the chained turn.
	if got := h.retryStatus(t); got != "retrying" {
		t.Errorf("chained session.error retry_status = %q, want retrying", got)
	}

	h.runOnce(t)
	if got := h.status(t); got != "idle" {
		t.Errorf("status after chained turn = %q, want idle", got)
	}
	// The chained turn saw both messages.
	req := h.provider.calls[1]
	var merged []map[string]any
	_ = json.Unmarshal(req.Messages[0].Content, &merged)
	if len(merged) != 2 || merged[0]["text"] != "first" || merged[1]["text"] != "second" {
		t.Errorf("chained request user turn = %v", merged)
	}
}

func TestLeaseLostTurnCommitsNothing(t *testing.T) {
	// The integrity half of atomic settlement: a brain that lost its claim
	// mid-turn must not commit any of the turn's output. A committed
	// half-turn (duplicate tool intents under fresh event ids) could never
	// be fully answered and would poison every future replay.
	h := newHarness(t, [][]provider.Chunk{
		{toolUseChunk("toolu_x", "lookup"), done("tool_use", 3)},
	}, nil)
	h.provider.onGenerate = func(call int) {
		// Mid-turn, the lease expires and another claimant takes the item.
		if _, err := h.pool.Exec(context.Background(),
			`UPDATE work_items SET lease_expires_at = now() - interval '1 second'
			 WHERE session_id = $1`, h.sessionID.String()); err != nil {
			t.Errorf("expire lease: %v", err)
		}
		item, err := h.queue.Claim(context.Background(), queue.ModelTurn, time.Minute)
		if err != nil || item == nil {
			t.Errorf("rival claim: %+v %v", item, err)
		}
	}
	h.wake(t, "hi")

	found, err := h.brain.RunOnce(context.Background())
	if !found || err == nil {
		t.Fatalf("RunOnce = (%v, %v), want found with a lease error", found, err)
	}

	want := []string{"session.status_running", "user.message", "span.model_request_start"}
	if got := h.types(t); !typesEqual(got, want) {
		t.Errorf("loser committed turn output:\n got %v\nwant %v", got, want)
	}
	if got := h.status(t); got != "running" {
		t.Errorf("status = %q, want running (turn still owed)", got)
	}
}

func TestLongTimeToFirstTokenKeepsLease(t *testing.T) {
	// The model may think past the whole lease before the first chunk; the
	// keeper must extend the lease while the stream is blocked, or a
	// healthy turn gets reclaimed and forked.
	pool := pgtest.NewPool(t)
	sid, envID := pgtest.NewSession(t, pool, "self_hosted")
	fake := &fakeProvider{scripts: [][]provider.Chunk{{textChunk(0, "slow but fine"), done("end_turn", 2)}}}
	reg, err := provider.NewRegistry(
		[]provider.Route{{Model: "*", Config: provider.Config{Protocol: "fake", BaseURL: "http://fake"}}},
		map[string]provider.Factory{"fake": func(cfg provider.Config) (provider.Provider, error) { return fake, nil }})
	if err != nil {
		t.Fatal(err)
	}
	// The lease is sized for a contended fixture Postgres, not for speed. Each
	// renewal's Extend is bounded by what the lease has left (keeper.go), so a
	// sub-second TTL — this was 250ms — let one slow UPDATE on a loaded runner
	// overrun the budget and abandon a healthy turn, the #483 flake. 1500ms
	// matches the keeper-budget tests, whose Extend tolerates more than a second
	// of contention; the sleeps below scale with it so the model still thinks
	// past the whole lease.
	h := &harness{pool: pool, log: events.NewLog(pool), queue: queue.New(pool),
		provider: fake, brain: brain.New(pool, reg, nil, brain.Config{LeaseTTL: 1500 * time.Millisecond}),
		sessionID: sid, envID: envID}
	fake.onGenerate = func(int) {
		// Well past the original lease, a rival brain must still find
		// nothing to claim: the keeper has been renewing it while the
		// model thinks. Without the keeper this claim succeeds and the
		// turn forks.
		time.Sleep(2 * time.Second)
		got, err := h.queue.Claim(context.Background(), queue.ModelTurn, time.Minute)
		if err != nil {
			t.Errorf("rival claim: %v", err)
		}
		if got != nil {
			t.Errorf("healthy long turn was reclaimable mid-stream: the lease was not extended")
		}
		time.Sleep(300 * time.Millisecond)
	}

	h.wake(t, "hi")
	h.runOnce(t)

	if got := h.status(t); got != "idle" {
		t.Errorf("status = %q, want idle", got)
	}
	if n := h.countType(t, "session.status_rescheduled"); n != 0 {
		t.Errorf("healthy long turn was reclaimed %d times", n)
	}
	if len(fake.calls) != 1 {
		t.Errorf("provider called %d times, want 1", len(fake.calls))
	}
}

func TestLostLeaseMidStreamAbandonsQuietly(t *testing.T) {
	// A lease the keeper cannot extend means another brain may own the
	// turn: no session.error, no settle — abandon and let the log stay
	// clean for the new owner.
	pool := pgtest.NewPool(t)
	sid, envID := pgtest.NewSession(t, pool, "self_hosted")
	fake := &fakeProvider{scripts: [][]provider.Chunk{{textChunk(0, "doomed"), done("end_turn", 2)}}}
	reg, err := provider.NewRegistry(
		[]provider.Route{{Model: "*", Config: provider.Config{Protocol: "fake", BaseURL: "http://fake"}}},
		map[string]provider.Factory{"fake": func(cfg provider.Config) (provider.Provider, error) { return fake, nil }})
	if err != nil {
		t.Fatal(err)
	}
	h := &harness{pool: pool, log: events.NewLog(pool), queue: queue.New(pool),
		provider: fake, brain: brain.New(pool, reg, nil, brain.Config{LeaseTTL: 250 * time.Millisecond}),
		sessionID: sid, envID: envID}
	fake.onGenerate = func(int) {
		// Another claimant moved the lease from under us; the keeper's next
		// extension fails while the stream is still open.
		if _, err := pool.Exec(context.Background(),
			`UPDATE work_items SET lease_expires_at = now() + interval '1 hour'
			 WHERE session_id = $1`, sid.String()); err != nil {
			t.Errorf("steal lease: %v", err)
		}
		time.Sleep(300 * time.Millisecond)
	}

	h.wake(t, "hi")
	found, err := h.brain.RunOnce(context.Background())
	if !found || err == nil {
		t.Fatalf("RunOnce = (%v, %v), want found with a lease error", found, err)
	}

	if n := h.countType(t, "session.error"); n != 0 {
		t.Errorf("lost lease was reported as a model failure on the wire")
	}
	if n := h.countType(t, "agent.message"); n != 0 {
		t.Errorf("lost lease committed turn output")
	}
	if got := h.status(t); got != "running" {
		t.Errorf("status = %q, want running", got)
	}
}

func TestEmptyTextBlockNotStored(t *testing.T) {
	// A text block whose deltas summed to nothing must not be stored:
	// {"type":"text"} without text is malformed on the wire, and replay
	// would feed it to the model on every future turn.
	h := newHarness(t, [][]provider.Chunk{
		{textChunk(0, ""), done("end_turn", 1)},
	}, nil)
	h.wake(t, "hi")
	h.runOnce(t)

	if n := h.countType(t, "agent.message"); n != 0 {
		t.Errorf("empty text turn stored an agent.message")
	}
	if got := h.status(t); got != "idle" {
		t.Errorf("status = %q, want idle", got)
	}
}

func TestEmptyLeadingBlockKeepsDeltaIndicesAligned(t *testing.T) {
	// A block that produces no text must not consume a content index: the
	// preview's delta indices address the buffered event's content array,
	// so an empty block 0 followed by a real block 1 would otherwise have
	// the stream say index 1 while the stored content puts the text at 0.
	h := newHarness(t, [][]provider.Chunk{
		{textChunk(0, ""), textChunk(1, "real text"), done("end_turn", 1)},
	}, nil)
	h.wake(t, "hi")
	h.runOnce(t)

	evs, _ := h.log.List(context.Background(), h.sessionID, events.ListQuery{Types: []string{"agent.message"}})
	if len(evs) != 1 {
		t.Fatalf("agent.message events = %d, want 1", len(evs))
	}
	var msg struct {
		Content []domain.ContentBlock `json:"content"`
	}
	if err := json.Unmarshal(evs[0].Body, &msg); err != nil {
		t.Fatal(err)
	}
	// One block, at index 0 — the index the preview's delta announced.
	if len(msg.Content) != 1 || msg.Content[0].Text != "real text" {
		t.Errorf("stored content = %+v, want one block \"real text\" at index 0", msg.Content)
	}
}

func TestMalformedToolInputFailsTurnVisibly(t *testing.T) {
	// A tool_use whose input is not a JSON object must never reach the log:
	// a valid non-object would replay into a request the model rejects,
	// wedging the session forever on an append-only log, and malformed JSON
	// would abort every settlement (a silent reclaim loop). An input the
	// output cap cut off is the one exception: it reaches the log as {},
	// answered rather than run (TestCutToolCallIsAnsweredNotRun). Under a
	// tool_use stop nothing was cut, so an unfinished input is malformed too.
	for _, bad := range []string{`"oops"`, `[1,2]`, `42`, `{"a" 1}`, `{"a":1}{`, `[1,`, `"oo`} {
		t.Run(bad, func(t *testing.T) {
			h := newHarness(t, [][]provider.Chunk{{
				provider.Chunk{Kind: provider.KindToolUse, ToolUse: &provider.ToolUse{
					ID: "toolu_x", Name: "lookup", Input: json.RawMessage(bad)}},
				done("tool_use", 3),
			}}, nil)
			h.customTool(t, "lookup")
			h.wake(t, "use the tool")
			h.runOnce(t)

			if n := h.countType(t, "agent.custom_tool_use") + h.countType(t, "agent.tool_use"); n != 0 {
				t.Errorf("malformed tool input %s reached the log", bad)
			}
			if n := h.countType(t, "session.error"); n != 1 {
				t.Errorf("session.error count = %d, want 1", n)
			}
			if got := h.status(t); got != "idle" {
				t.Errorf("status = %q, want idle", got)
			}
			if n := h.liveWork(t); n != 0 {
				t.Errorf("%d work items still live (reclaim loop)", n)
			}
		})
	}
}

// A tool call the output cap cut off is answered, not run: {} would be a
// broader call for a tool whose arguments are all optional, and a tool's own
// required-argument error would not tell the model what happened. The cap cuts
// what is still open when it is reached, so a cut call is the last call, with
// nothing generated after it, under a stop reason that says the turn was cut
// off, and with an input that is unfinished or empty. It
// commits as agent.tool_use with {} as its input, stamped deny, and the
// settlement answers it in the same commit with how the stream ended
// (docs/DIVERGENCES.md, turn classification; #951). A complete call ahead of it
// goes out as usual.
func TestCutToolCallIsAnsweredNotRun(t *testing.T) {
	call := func(id, input string) provider.Chunk {
		return provider.Chunk{Kind: provider.KindToolUse, ToolUse: &provider.ToolUse{
			ID: id, Name: "lookup", Input: json.RawMessage(input)}}
	}
	at := func(index int64, c provider.Chunk) provider.Chunk {
		c.Index = index
		return c
	}
	for name, tc := range map[string]struct {
		chunks []provider.Chunk
		asked  int    // custom tool calls the client is asked to run
		note   string // how the answer says the stream ended
	}{
		"cut at the cap": {
			[]provider.Chunk{call("toolu_x", `{"query":"batch 9`), done("max_tokens", 8192)}, 0,
			"(stop_reason max_tokens, 8192 output tokens)",
		},
		"cut at the context window": {
			[]provider.Chunk{call("toolu_x", `{"query":"batch 9`), done("model_context_window_exceeded", 4000)}, 0,
			"(stop_reason model_context_window_exceeded, 4000 output tokens)",
		},
		// Cut after nothing but whitespace, before the object began.
		"cut before the object": {
			[]provider.Chunk{call("toolu_x", "\n "), done("max_tokens", 8192)}, 0,
			"(stop_reason max_tokens, 8192 output tokens)",
		},
		// Cut before any input arrived: an adapter hands such a block on as
		// {}, and under a cut-off stop nothing tells it from a call the model
		// meant to make with no arguments.
		"cut before any input": {
			[]provider.Chunk{call("toolu_x", `{}`), done("max_tokens", 8192)}, 0,
			"(stop_reason max_tokens, 8192 output tokens)",
		},
		"a complete call before the cut": {
			[]provider.Chunk{call("toolu_a", `{"query":"batch 8"}`), call("toolu_x", `{"query":"batch 9`), done("max_tokens", 8192)}, 1,
			"(stop_reason max_tokens, 8192 output tokens)",
		},
		// A delta with no content after the call is no later block.
		"an empty delta after the cut": {
			[]provider.Chunk{call("toolu_x", `{"query":"batch 9`), textChunk(1, ""), done("max_tokens", 8192)}, 0,
			"(stop_reason max_tokens, 8192 output tokens)",
		},
		"a NUL-only delta after the cut": {
			[]provider.Chunk{call("toolu_x", `{"query":"batch 9`), textChunk(1, "\x00\x00"), done("max_tokens", 8192)}, 0,
			"(stop_reason max_tokens, 8192 output tokens)",
		},
		"an empty signature after the cut": {
			[]provider.Chunk{call("toolu_x", `{"query":"batch 9`), signatureChunk(1, ""), done("max_tokens", 8192)}, 0,
			"(stop_reason max_tokens, 8192 output tokens)",
		},
		"an empty thinking delta after the cut": {
			[]provider.Chunk{call("toolu_x", `{"query":"batch 9`), thinkingChunk(1, ""), done("max_tokens", 8192)}, 0,
			"(stop_reason max_tokens, 8192 output tokens)",
		},
		"an empty delta after a call cut before any input": {
			[]provider.Chunk{call("toolu_x", `{}`), textChunk(1, ""), done("max_tokens", 8192)}, 0,
			"(stop_reason max_tokens, 8192 output tokens)",
		},
		// A signature seals a thinking block the model wrote before the call;
		// it is not more of the response.
		"a signature for an earlier block after the cut": {
			[]provider.Chunk{thinkingChunk(1, "plan the batch"), at(2, call("toolu_x", `{"query":"batch 9`)),
				signatureChunk(1, "sig"), done("max_tokens", 8192)}, 0,
			"(stop_reason max_tokens, 8192 output tokens)",
		},
		"a signature after a call cut before any input": {
			[]provider.Chunk{thinkingChunk(0, "plan the batch"), at(1, call("toolu_x", `{}`)),
				signatureChunk(0, "sig"), done("max_tokens", 8192)}, 0,
			"(stop_reason max_tokens, 8192 output tokens)",
		},
		// Text after an earlier call does not count against the last one.
		"text between a complete call and the cut": {
			[]provider.Chunk{call("toolu_a", `{"query":"batch 8"}`), textChunk(1, "and the next batch"),
				call("toolu_x", `{"query":"batch 9`), done("max_tokens", 8192)}, 1,
			"(stop_reason max_tokens, 8192 output tokens)",
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, [][]provider.Chunk{tc.chunks}, nil)
			h.customTool(t, "lookup")
			h.wake(t, "use the tool")
			h.runOnce(t)

			if n := h.countType(t, "session.error"); n != 0 {
				t.Errorf("session.error events = %d, want 0: the cut call failed its turn", n)
			}
			if n := h.countType(t, "agent.custom_tool_use"); n != tc.asked {
				t.Errorf("agent.custom_tool_use events = %d, want %d: the client was asked to run the cut call", n, tc.asked)
			}
			evs, _ := h.log.List(context.Background(), h.sessionID, events.ListQuery{Types: []string{"agent.tool_use"}})
			if len(evs) != 1 {
				t.Fatalf("agent.tool_use events = %d, want 1: the cut call", len(evs))
			}
			var p struct {
				Name       string         `json:"name"`
				Input      map[string]any `json:"input"`
				Permission string         `json:"evaluated_permission"`
			}
			if err := json.Unmarshal(evs[0].Body, &p); err != nil {
				t.Fatal(err)
			}
			if p.Name != "lookup" || p.Input == nil || len(p.Input) != 0 || p.Permission != "deny" {
				t.Errorf("cut call = %s, want lookup with input {}, stamped deny", evs[0].Body)
			}
			got := h.answers(t)
			if len(got) != 1 || !got[0].isErr || !strings.Contains(got[0].text, "cut off") ||
				!strings.Contains(got[0].text, tc.note) {
				t.Errorf("answers = %+v, want one is_error saying the call was cut off %s", got, tc.note)
			}
		})
	}
}

// Only the last call, with nothing generated after it, can be the one the cap
// cut, so an empty call ahead of another call, or of text, is a call the model
// made with no arguments, and runs, whether or not the cap cut the last one.
func TestOnlyTheLastCallCanBeCut(t *testing.T) {
	call := func(id, input string) provider.Chunk {
		return provider.Chunk{Kind: provider.KindToolUse, ToolUse: &provider.ToolUse{
			ID: id, Name: "lookup", Input: json.RawMessage(input)}}
	}
	for name, tc := range map[string]struct {
		last     provider.Chunk
		answered int
	}{
		"the last call complete": {call("toolu_b", `{"query":"batch 8"}`), 0},
		"the last call cut":      {call("toolu_b", `{"query":"batch 9`), 1},
		"text after it":          {textChunk(1, "the cap cut this text"), 0},
		// A thinking block that sends no text is a block all the same.
		"a signature-only block after it": {signatureChunk(1, "sig"), 0},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, [][]provider.Chunk{{
				call("toolu_a", `{}`), tc.last, done("max_tokens", 8192),
			}}, nil)
			h.customTool(t, "lookup")
			h.wake(t, "use the tool")
			h.runOnce(t)

			calls := 1
			if tc.last.Kind == provider.KindToolUse {
				calls = 2
			}
			if n, want := h.countType(t, "agent.custom_tool_use"), calls-tc.answered; n != want {
				t.Errorf("agent.custom_tool_use events = %d, want %d: the empty call goes to the client", n, want)
			}
			if got := h.answers(t); len(got) != tc.answered {
				t.Errorf("answers = %+v, want %d", got, tc.answered)
			}
		})
	}
}

// A cut call to a name the model was not offered is answered as any call to
// it is: making it again, shorter, would meet the same unknown name.
func TestACutCallToAnUnofferedNameIsAnsweredUnknown(t *testing.T) {
	h := newHarness(t, [][]provider.Chunk{{
		provider.Chunk{Kind: provider.KindToolUse, ToolUse: &provider.ToolUse{
			ID: "toolu_x", Name: "edit", Input: json.RawMessage(`{"path":"a`)}},
		done("max_tokens", 8192),
	}}, nil)
	h.wake(t, "edit it")
	h.runOnce(t)

	got := h.answers(t)
	if len(got) != 1 || !got[0].isErr || !strings.Contains(got[0].text, `unknown tool "edit"`) {
		t.Errorf("answers = %+v, want the unknown-tool answer", got)
	}
}

// A cut call is answered whatever routing its tool would take: an ask-gated
// built-in asks nobody and queues no tool work.
func TestACutCallIsNeitherAskedNorQueued(t *testing.T) {
	h := newHarness(t, [][]provider.Chunk{{
		provider.Chunk{Kind: provider.KindToolUse, ToolUse: &provider.ToolUse{
			ID: "toolu_x", Name: "bash", Input: json.RawMessage(`{"command":"ls -la /tm`)}},
		done("max_tokens", 8192),
	}}, nil)
	agentJSON := `{"type":"agent","id":"agent_x","version":1,"name":"n",
		"model":{"id":"fixture-model"},"system":"do the task","description":"",
		"tools":[{"type":"agent_toolset_20260401","default_config":{"permission_policy":{"type":"always_ask"}}}],
		"mcp_servers":[],"skills":[],"multiagent":null}`
	if _, err := h.pool.Exec(context.Background(),
		`UPDATE sessions SET resolved_agent = $2 WHERE id = $1`, h.sessionID.String(), agentJSON); err != nil {
		t.Fatal(err)
	}
	h.wake(t, "list the files")
	h.runOnce(t)

	if n := h.countType(t, "session.error"); n != 0 {
		t.Errorf("session.error events = %d, want 0", n)
	}
	got := h.answers(t)
	if len(got) != 1 || !got[0].isErr || !strings.Contains(got[0].text, "(stop_reason max_tokens, 8192 output tokens)") {
		t.Errorf("answers = %+v, want one is_error naming the cut", got)
	}
	if s := h.status(t); s != "running" {
		t.Errorf("status = %q, want running with the next turn queued, not waiting on a confirmation", s)
	}
	if live, turns := h.liveWork(t), h.liveTurns(t, ""); live != 1 || turns != 1 {
		t.Errorf("live work = %d, model turns = %d, want only the next model turn", live, turns)
	}
}

// A tool input that stops before its JSON object is complete, where the output
// cap cannot have cut it, is the model's own malformation, and its turn fails
// saying how the stream ended (#951). The cap cuts what is still open when it
// is reached, under a stop reason that says so, so an unfinished input fails
// when the stream ends any other way or carries anything generated after it. Nothing the stream
// carries after the block is kept or broadcast, and what the call spent is
// recorded as for any turn. Any other bad input fails its turn at once.
func TestAnUnfinishedInputTheCapDidNotCutFailsTheTurn(t *testing.T) {
	cut := json.RawMessage(`{"query":"batch 9`)
	after := func(end ...provider.Chunk) []provider.Chunk {
		return append([]provider.Chunk{
			{Kind: provider.KindThinkingDelta, Index: 1, Text: "after the cut"},
			textChunk(2, "after the cut"),
		}, end...)
	}
	complete := provider.Chunk{Kind: provider.KindToolUse, ToolUse: &provider.ToolUse{
		ID: "toolu_a", Name: "lookup", Input: json.RawMessage(`{"query":"batch 8"}`)}}
	for name, tc := range map[string]struct {
		lead   []provider.Chunk // complete chunks ahead of the bad block
		input  json.RawMessage
		tail   []provider.Chunk
		err    error
		want   string
		output int64 // the output tokens the token metric records
	}{
		"under a tool_use stop": {
			nil, cut, []provider.Chunk{done("tool_use", 40)}, nil,
			`tool "lookup": input must be a JSON object: unexpected EOF (stop_reason tool_use, 40 output tokens)`,
			40,
		},
		// The turn fails whole: the complete call ahead of the bad one is
		// committed and dispatched no more than the bad one is.
		"a complete call before it": {
			[]provider.Chunk{complete}, cut, []provider.Chunk{done("tool_use", 40)}, nil,
			`tool "lookup": input must be a JSON object: unexpected EOF (stop_reason tool_use, 40 output tokens)`,
			40,
		},
		"with more after it": {
			nil, cut, after(done("max_tokens", 8192)), nil,
			`tool "lookup": input must be a JSON object: unexpected EOF (stop_reason max_tokens, 8192 output tokens; the response went on past it)`,
			8192,
		},
		"before another call": {
			nil, json.RawMessage("\n"), []provider.Chunk{
				{Kind: provider.KindToolUse, ToolUse: &provider.ToolUse{
					ID: "toolu_b", Name: "lookup", Input: json.RawMessage(`{"query":"batch 8"}`)}},
				done("max_tokens", 8192),
			}, nil,
			`tool "lookup": input must be a JSON object: EOF (stop_reason max_tokens, 8192 output tokens; the response went on past it)`,
			8192,
		},
		"no done chunk": {
			nil, cut, nil, nil,
			`tool "lookup": input must be a JSON object: unexpected EOF (no stop reason)`,
			0,
		},
		// The stream's own failure is part of how it ended, so it is named
		// beside the bad block rather than hidden behind it.
		"stream failed after it": {
			nil, cut, nil, fmt.Errorf("%w: no data for 10m0s", provider.ErrStalled),
			`tool "lookup": input must be a JSON object: unexpected EOF (no stop reason; model stream: model endpoint stalled: no data for 10m0s)`,
			0,
		},
		// A cut-off stop does not excuse a stream that failed after it.
		"stream failed after the cap stop": {
			nil, cut, []provider.Chunk{done("max_tokens", 8192)}, errors.New("connection reset"),
			`tool "lookup": input must be a JSON object: unexpected EOF (stop_reason max_tokens, 8192 output tokens; model stream: connection reset)`,
			8192,
		},
		"a redacted block after it": {
			nil, cut, []provider.Chunk{redactedChunk(1, "opaque"), done("max_tokens", 8192)}, nil,
			`tool "lookup": input must be a JSON object: unexpected EOF (stop_reason max_tokens, 8192 output tokens; the response went on past it)`,
			8192,
		},
		// A thinking block that sends no text is a block all the same.
		"a signature-only block after it": {
			nil, cut, []provider.Chunk{signatureChunk(1, "sig"), done("max_tokens", 8192)}, nil,
			`tool "lookup": input must be a JSON object: unexpected EOF (stop_reason max_tokens, 8192 output tokens; the response went on past it)`,
			8192,
		},
		// Only an object can be a cut one; the stream is still read to its
		// end for how it ended and what it spent.
		"not an object": {
			nil, json.RawMessage(`["a",`), []provider.Chunk{done("max_tokens", 8192)}, nil,
			`tool "lookup": input must be a JSON object: unexpected EOF (stop_reason max_tokens, 8192 output tokens)`,
			8192,
		},
		"malformed, not cut": {
			nil, json.RawMessage(`"oops"`), after(done("tool_use", 12)), nil,
			`tool "lookup": input must be a JSON object: json: cannot unmarshal string into Go value of type map[string]interface {}`,
			0,
		},
	} {
		t.Run(name, func(t *testing.T) {
			collect := collectBrainMetrics(t)
			h := newHarness(t, [][]provider.Chunk{
				append(append(append([]provider.Chunk(nil), tc.lead...), provider.Chunk{Kind: provider.KindToolUse,
					ToolUse: &provider.ToolUse{ID: "toolu_x", Name: "lookup", Input: tc.input}}), tc.tail...),
			}, []error{tc.err})
			h.customTool(t, "lookup")
			h.wake(t, "use the tool")
			frames := drainFrames(t, h)

			evs, _ := h.log.List(context.Background(), h.sessionID, events.ListQuery{Types: []string{"session.error"}})
			if len(evs) != 1 {
				t.Fatalf("session.error events = %d, want 1", len(evs))
			}
			var p struct {
				Error struct {
					Message string `json:"message"`
				} `json:"error"`
			}
			if err := json.Unmarshal(evs[0].Body, &p); err != nil {
				t.Fatal(err)
			}
			if p.Error.Message != tc.want {
				t.Errorf("session.error message = %q, want %q", p.Error.Message, tc.want)
			}
			if n := h.countType(t, "agent.thinking"); n != 0 {
				t.Errorf("agent.thinking events = %d, want 0: thinking after the bad block was kept", n)
			}
			for _, typ := range []string{"agent.tool_use", "agent.custom_tool_use", "agent.mcp_tool_use", "agent.tool_result"} {
				if n := h.countType(t, typ); n != 0 {
					t.Errorf("%s events = %d, want 0: a call of the failed turn was committed", typ, n)
				}
			}
			for _, f := range frames {
				if raw, _ := json.Marshal(f); strings.Contains(string(raw), "after the cut") {
					t.Errorf("frame %s: text after the bad block was broadcast", raw)
				}
			}
			if got := tokenSums(t, collect())["output"]; got != tc.output {
				t.Errorf("output tokens recorded = %d, want %d", got, tc.output)
			}
			if n := h.liveWork(t); n != 0 {
				t.Errorf("%d work items still live (reclaim loop)", n)
			}
		})
	}
}

func TestNullToolInputBecomesEmptyObject(t *testing.T) {
	// An absent or null input is legal and means "no arguments"; it lands
	// as {} so the emitted event carries a JSON object. Whitespace-padded
	// null counts: unmarshalling any JSON null into a map reports no error,
	// so a byte comparison against "null" would let ` null ` through and
	// emit a null input.
	for _, in := range []json.RawMessage{nil, json.RawMessage(""), json.RawMessage("null"), json.RawMessage(" null ")} {
		t.Run(fmt.Sprintf("%q", string(in)), func(t *testing.T) {
			h := newHarness(t, [][]provider.Chunk{
				{
					provider.Chunk{Kind: provider.KindToolUse, ToolUse: &provider.ToolUse{
						ID: "toolu_x", Name: "noop", Input: in}},
					done("tool_use", 1),
				},
			}, nil)
			h.customTool(t, "noop")
			h.wake(t, "call it")
			h.runOnce(t)

			evs, _ := h.log.List(context.Background(), h.sessionID, events.ListQuery{Types: []string{"agent.custom_tool_use"}})
			if len(evs) != 1 {
				t.Fatalf("tool intents = %d, want 1", len(evs))
			}
			// The stored input must be a JSON object, never null: the wire
			// type requires an object, and replay feeds it back verbatim.
			var p struct {
				Input map[string]any `json:"input"`
			}
			if err := json.Unmarshal(evs[0].Body, &p); err != nil {
				t.Fatalf("input is not an object: %v (%s)", err, evs[0].Body)
			}
			if p.Input == nil || len(p.Input) != 0 {
				t.Errorf("input = %v, want {} (payload %s)", p.Input, evs[0].Body)
			}
		})
	}
}

func TestCorruptAgentFailsVisibly(t *testing.T) {
	// A resolved_agent that cannot decode is deterministic: retrying via
	// lease expiry would reclaim-loop forever, growing the log with
	// recovery events and never telling anyone. It must fail the turn once,
	// visibly.
	h := newHarness(t, nil, nil) // provider must not be reached
	h.wake(t, "hi")
	if _, err := h.pool.Exec(context.Background(),
		`UPDATE sessions SET resolved_agent = '{"model": 42}' WHERE id = $1`,
		h.sessionID.String()); err != nil {
		t.Fatal(err)
	}

	h.runOnce(t)

	if n := h.countType(t, "session.error"); n != 1 {
		t.Errorf("session.error count = %d, want 1", n)
	}
	if got := h.status(t); got != "idle" {
		t.Errorf("status = %q, want idle", got)
	}
	if n := h.liveWork(t); n != 0 {
		t.Errorf("%d work items still live (reclaim loop)", n)
	}
}

func TestToolUseStopWithoutBlocksFails(t *testing.T) {
	// tool_use with no tool blocks has nothing to wait for and nothing to
	// chain: settling as a suspension would wedge the session running
	// forever, so it fails visibly instead.
	h := newHarness(t, [][]provider.Chunk{{done("tool_use", 1)}}, nil)
	h.wake(t, "hi")
	h.runOnce(t)

	if n := h.countType(t, "session.error"); n != 1 {
		t.Errorf("session.error count = %d, want 1", n)
	}
	if got := h.status(t); got != "idle" {
		t.Errorf("status = %q, want idle", got)
	}
	if n := h.liveWork(t); n != 0 {
		t.Errorf("%d work items still live", n)
	}
}

func TestNonToolUseStopWithToolBlocksRunsThem(t *testing.T) {
	// The converse direction of the guard above (#181): a stop reason other
	// than tool_use on a response carrying tool blocks. The blocks commit
	// either way — turnEvents emits one agent.tool_use per block — so
	// settling this as a finished turn would idle the session with a tool
	// call nothing will ever enqueue, and every later replay would carry a
	// tool_use no result answers. The turn is a tool turn: run them.
	for _, stop := range []string{"max_tokens", "stop_sequence", "end_turn"} {
		t.Run(stop, func(t *testing.T) {
			h := newHarnessEnv(t, "cloud", [][]provider.Chunk{{
				textChunk(0, "on it"),
				provider.Chunk{Kind: provider.KindToolUse, ToolUse: &provider.ToolUse{
					ID: "toolu_provider_side", Name: "bash", Input: json.RawMessage(`{"command":"ls"}`)}},
				done(stop, 3),
			}}, nil)

			agentJSON := `{"type":"agent","id":"agent_x","version":1,"name":"n",
				"model":{"id":"fixture-model"},"system":"do the task","description":"",
				"tools":[{"type":"agent_toolset_20260401"}],
				"mcp_servers":[],"skills":[],"multiagent":null}`
			if _, err := h.pool.Exec(context.Background(),
				`UPDATE sessions SET resolved_agent = $2 WHERE id = $1`, h.sessionID.String(), agentJSON); err != nil {
				t.Fatal(err)
			}

			h.wake(t, "list the files")
			h.runOnce(t)

			// Suspended exactly as a tool_use stop would have: no status_idle,
			// and the tool_exec an executor picks up.
			want := []string{
				"session.status_running", "user.message",
				"span.model_request_start", "agent.message", "agent.tool_use", "span.model_request_end",
			}
			if got := h.types(t); !typesEqual(got, want) {
				t.Fatalf("after %s turn carrying a tool block:\n got %v\nwant %v", stop, got, want)
			}
			if got := h.status(t); got != "running" {
				t.Errorf("status = %q, want running", got)
			}
			if n := h.liveOf(t, queue.ToolExec); n != 1 {
				t.Errorf("tool_exec items = %d, want 1", n)
			}
			if n := h.liveOf(t, queue.ModelTurn); n != 0 {
				t.Errorf("model_turn items still live = %d, want 0", n)
			}
		})
	}
}

func TestNonToolUseStopKeepsCustomAndAskRouting(t *testing.T) {
	// Classifying on the blocks decides only WHICH branch the turn takes; the
	// routing inside it is untouched. These are the two shapes a mislabelled
	// stop reason newly reaches: a client-executed custom tool (suspends with
	// nothing queued — the client answers it) and an ask-gated built-in (the
	// whole turn waits on confirmation).
	t.Run("custom tool suspends with nothing queued", func(t *testing.T) {
		h := newHarness(t, [][]provider.Chunk{{
			provider.Chunk{Kind: provider.KindToolUse, ToolUse: &provider.ToolUse{
				ID: "toolu_side", Name: "lookup", Input: json.RawMessage(`{"q":"go"}`)}},
			done("max_tokens", 3),
		}}, nil)

		agentJSON := `{"type":"agent","id":"agent_x","version":1,"name":"n",
			"model":{"id":"fixture-model"},"system":"answer tersely","description":"",
			"tools":[{"type":"custom","name":"lookup","description":"look things up","input_schema":{"type":"object"}}],
			"mcp_servers":[],"skills":[],"multiagent":null}`
		if _, err := h.pool.Exec(context.Background(),
			`UPDATE sessions SET resolved_agent = $2 WHERE id = $1`, h.sessionID.String(), agentJSON); err != nil {
			t.Fatal(err)
		}

		h.wake(t, "what is go?")
		h.runOnce(t)

		want := []string{
			"session.status_running", "user.message",
			"span.model_request_start", "agent.custom_tool_use", "span.model_request_end", "session.status_idle",
		}
		if got := h.types(t); !typesEqual(got, want) {
			t.Fatalf("after custom-tool turn:\n got %v\nwant %v", got, want)
		}
		if got := h.status(t); got != "idle" {
			t.Errorf("status = %q, want idle", got)
		}
		if n := h.liveWork(t); n != 0 {
			t.Errorf("%d work items still live, want 0 (the client answers a custom tool)", n)
		}
	})

	t.Run("ask-gated tool still gates", func(t *testing.T) {
		h := newHarness(t, [][]provider.Chunk{{
			provider.Chunk{Kind: provider.KindToolUse, ToolUse: &provider.ToolUse{
				ID: "toolu_side", Name: "bash", Input: json.RawMessage(`{"command":"ls"}`)}},
			done("max_tokens", 3),
		}}, nil)

		agentJSON := `{"type":"agent","id":"agent_x","version":1,"name":"n",
			"model":{"id":"fixture-model"},"system":"do the task","description":"",
			"tools":[{"type":"agent_toolset_20260401","default_config":{"permission_policy":{"type":"always_ask"}}}],
			"mcp_servers":[],"skills":[],"multiagent":null}`
		if _, err := h.pool.Exec(context.Background(),
			`UPDATE sessions SET resolved_agent = $2 WHERE id = $1`, h.sessionID.String(), agentJSON); err != nil {
			t.Fatal(err)
		}

		h.wake(t, "list the files")
		h.runOnce(t)

		want := []string{
			"session.status_running", "user.message",
			"span.model_request_start", "agent.tool_use", "span.model_request_end",
			"session.status_idle",
		}
		if got := h.types(t); !typesEqual(got, want) {
			t.Fatalf("after ask-gated turn:\n got %v\nwant %v", got, want)
		}
		if got := h.status(t); got != "idle" {
			t.Errorf("status = %q, want idle", got)
		}
		idle, _ := h.log.List(context.Background(), h.sessionID,
			events.ListQuery{Types: []string{"session.status_idle"}})
		if len(idle) != 1 {
			t.Fatalf("session.status_idle events = %d, want 1", len(idle))
		}
		if got := stopReasonType(t, idle[0].Body); got != "requires_action" {
			t.Errorf("stop_reason = %q, want requires_action", got)
		}
		if n := h.liveWork(t); n != 0 {
			t.Errorf("%d work items still live, want 0 (gated on confirmation)", n)
		}
	})
}

func TestRefusalDropsItsToolBlocks(t *testing.T) {
	// The one stop reason whose tool blocks are NOT run: a refusal is
	// terminal, and the SDK's own agentic loop returns before executing a
	// refused turn's calls (checked against anthropic-sdk-go v1.70.1 —
	// betatoolrunner.go determineNextStepFromStopReason). The blocks must not
	// reach the log either — an intent nothing may answer and nothing may run
	// wedges every later replay — so the turn settles on its text alone.
	h := newHarness(t, [][]provider.Chunk{{
		textChunk(0, "I can't help with that."),
		provider.Chunk{Kind: provider.KindToolUse, ToolUse: &provider.ToolUse{
			ID: "toolu_side", Name: "bash", Input: json.RawMessage(`{"command":"ls"}`)}},
		done("refusal", 3),
	}}, nil)

	agentJSON := `{"type":"agent","id":"agent_x","version":1,"name":"n",
		"model":{"id":"fixture-model"},"system":"do the task","description":"",
		"tools":[{"type":"agent_toolset_20260401"}],
		"mcp_servers":[],"skills":[],"multiagent":null}`
	if _, err := h.pool.Exec(context.Background(),
		`UPDATE sessions SET resolved_agent = $2 WHERE id = $1`, h.sessionID.String(), agentJSON); err != nil {
		t.Fatal(err)
	}

	h.wake(t, "do something")
	h.runOnce(t)

	want := []string{
		"session.status_running", "user.message",
		"span.model_request_start", "agent.message", "span.model_request_end",
		"session.status_idle",
	}
	if got := h.types(t); !typesEqual(got, want) {
		t.Fatalf("after refusal turn:\n got %v\nwant %v", got, want)
	}
	if got := h.status(t); got != "idle" {
		t.Errorf("status = %q, want idle", got)
	}
	if n := h.liveWork(t); n != 0 {
		t.Errorf("%d work items still live, want 0 (a refused call never runs)", n)
	}
}

// A document is valid public input but has no Chat Completions message part.
func TestRequestConversionFailureKeepsSessionRecoverable(t *testing.T) {
	h := newHarness(t, [][]provider.Chunk{agentReply("recovered")}, nil)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("local conversion made an HTTP request")
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer up.Close()
	reg, err := provider.NewRegistry([]provider.Route{{Model: "*", Config: provider.Config{
		Protocol: "openai", Model: "fixture-model", BaseURL: up.URL,
	}}}, map[string]provider.Factory{"openai": openai.New})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/sessions/"+h.sessionID.String()+"/events", strings.NewReader(
		`{"events":[{"type":"user.message","content":[{"type":"document","source":{"type":"text","media_type":"text/plain","data":"hello"}}]}]}`))
	req.Header.Set("x-api-key", apitest.OwnedKey(t, h.pool))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	api.NewHandler(h.pool, nil, nil, nil).ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("send valid document: %d %s", rec.Code, rec.Body.String())
	}
	b := brain.New(h.pool, reg, nil, brain.Config{})
	if found, err := b.RunOnce(t.Context()); !found || err != nil {
		t.Fatalf("run conversion: %v %v", found, err)
	}
	if h.status(t) != "idle" || h.retryStatus(t) != "exhausted" {
		t.Fatalf("local rejection = %s/%s", h.status(t), h.retryStatus(t))
	}
	// Once the route can represent the history, the same session can answer.
	h.wake(t, "continue")
	h.runOnce(t)
	if len(h.provider.calls) != 1 || h.countType(t, "agent.message") != 1 {
		t.Fatal("session could not resume on a compatible route")
	}
}

func TestProviderErrorFailsTurnVisibly(t *testing.T) {
	h := newHarness(t, [][]provider.Chunk{
		{textChunk(0, "partial")},
	}, []error{errors.New("upstream 529")})
	h.wake(t, "hi")
	h.runOnce(t)

	types := h.types(t)
	want := []string{
		"session.status_running", "user.message", "span.model_request_start",
		"span.model_request_end", "session.error", "session.status_terminated",
	}
	if !typesEqual(types, want) {
		t.Errorf("event log:\n got %v\nwant %v", types, want)
	}
	if got := h.status(t); got != "terminated" {
		t.Errorf("status = %q, want terminated", got)
	}

	evs, _ := h.log.List(context.Background(), h.sessionID, events.ListQuery{Types: []string{"session.error"}})
	var errPayload struct {
		Error struct {
			Type        string `json:"type"`
			Message     string `json:"message"`
			RetryStatus struct {
				Type string `json:"type"`
			} `json:"retry_status"`
		} `json:"error"`
	}
	if err := json.Unmarshal(evs[0].Body, &errPayload); err != nil {
		t.Fatal(err)
	}
	// Nothing pending: this failure really is the end of the turn.
	if errPayload.Error.Type != "unknown_error" || errPayload.Error.RetryStatus.Type != "terminal" {
		t.Errorf("session.error payload = %s", evs[0].Body)
	}
	// The span closed as an error before the failure was recorded.
	evs, _ = h.log.List(context.Background(), h.sessionID, events.ListQuery{Types: []string{"span.model_request_end"}})
	var span struct {
		IsError bool `json:"is_error"`
	}
	_ = json.Unmarshal(evs[0].Body, &span)
	if !span.IsError {
		t.Error("span end not marked is_error")
	}
	// The failed turn is finished work, not a retry loop.
	var live int
	_ = h.pool.QueryRow(context.Background(),
		`SELECT count(*) FROM work_items WHERE session_id=$1 AND state != 'stopped'`, h.sessionID.String()).Scan(&live)
	if live != 0 {
		t.Errorf("%d work items live after failed turn", live)
	}
}

// An endpoint that went silent (#121) is a model-side failure like any other:
// the adapter's stall guard ends the turn, and the brain settles it on the log
// as a session.error naming the stall. Classifying it as an infra fault instead
// would abandon the item to lease expiry, and the brain that reclaimed it would
// wait out the same wedged endpoint again, forever.
func TestStalledEndpointFailsTurnVisibly(t *testing.T) {
	// Shaped exactly as an adapter returns it — streamTurn adds the "model
	// stream:" prefix itself. What this pins is the brain's half: that the
	// sentinel is not mistaken for an infra fault, and that the adapter's own
	// wording survives onto the log instead of being replaced by a generic one.
	// That a real stall produces this error at all is TestWedgedEndpointEnds…'s
	// job, with no injection anywhere.
	h := newHarness(t, [][]provider.Chunk{{textChunk(0, "partial")}},
		[]error{fmt.Errorf("%w: no data for 10m0s", provider.ErrStalled)})
	h.wake(t, "hi")
	h.runOnce(t)

	if got := h.status(t); got != "terminated" {
		t.Errorf("status = %q, want terminated", got)
	}
	evs, _ := h.log.List(context.Background(), h.sessionID, events.ListQuery{Types: []string{"session.error"}})
	if len(evs) != 1 {
		t.Fatalf("session.error events = %d, want 1 — a stall must reach the log", len(evs))
	}
	var errPayload struct {
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(evs[0].Body, &errPayload); err != nil {
		t.Fatal(err)
	}
	if errPayload.Error.Type != "unknown_error" {
		t.Errorf("error type = %q, want unknown_error", errPayload.Error.Type)
	}
	// The message is what an operator reads to tell a wedged endpoint from any
	// other failed turn — including the budget that ran out.
	if !strings.Contains(errPayload.Error.Message, provider.ErrStalled.Error()) {
		t.Errorf("session.error message = %q, want it to name the stall", errPayload.Error.Message)
	}
	if n := h.liveWork(t); n != 0 {
		t.Errorf("%d work items live after a stalled turn, want 0: it must not be left to reclaim", n)
	}
}

// #121's acceptance, end to end with nothing faked in the model path: a real
// Anthropic-protocol adapter pointed at an endpoint that accepts the connection
// and then answers nothing at all must end the turn inside its stall budget and
// leave the failure on the event log — not hold the replica until someone
// restarts it.
func TestWedgedEndpointEndsTheTurnOnTheLog(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		// Drained so the server notices the client hanging up; then nothing —
		// no status line, no headers, no body.
		_, _ = io.Copy(io.Discard, r.Body)
		select {
		case <-r.Context().Done():
		case <-time.After(30 * time.Second):
		}
	}))
	defer srv.Close()

	pool := pgtest.NewPool(t)
	sid, envID := pgtest.NewSession(t, pool, "cloud")
	reg, err := provider.NewRegistry(
		[]provider.Route{{Model: "*", Config: provider.Config{
			Protocol: "anthropic", Model: "m", BaseURL: srv.URL, APIKey: "k",
			StallTimeout: 300 * time.Millisecond,
		}}},
		map[string]provider.Factory{"anthropic": anthropic.New})
	if err != nil {
		t.Fatal(err)
	}
	h := &harness{pool: pool, log: events.NewLog(pool), queue: queue.New(pool),
		brain: brain.New(pool, reg, nil, brain.Config{}), sessionID: sid, envID: envID}
	h.wake(t, "hi")

	// Run the turn off the test goroutine so an unbounded wait fails the test
	// rather than hanging it — the defect itself.
	type outcome struct {
		found bool
		err   error
	}
	res := make(chan outcome, 1)
	go func() {
		found, err := h.brain.RunOnce(context.Background())
		res <- outcome{found, err}
	}()
	select {
	case got := <-res:
		if !got.found {
			t.Fatal("RunOnce found no work")
		}
		if got.err != nil {
			t.Fatalf("RunOnce: %v", got.err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the turn had not ended after 20s — the wedged endpoint still holds the brain (#121)")
	}

	if got := h.status(t); got != "terminated" {
		t.Errorf("status = %q, want terminated", got)
	}
	evs, _ := h.log.List(context.Background(), sid, events.ListQuery{Types: []string{"session.error"}})
	if len(evs) != 1 {
		t.Fatalf("session.error events = %d, want 1", len(evs))
	}
	if !strings.Contains(string(evs[0].Body), provider.ErrStalled.Error()) {
		t.Errorf("session.error body = %s, want it to name the stall", evs[0].Body)
	}
	if n := h.liveWork(t); n != 0 {
		t.Errorf("%d items live after termination, want no retry or idle harvest", n)
	}
}

func TestUnroutedModelFailsTurn(t *testing.T) {
	pool := pgtest.NewPool(t)
	sid, envID := pgtest.NewSession(t, pool, "cloud")
	reg, err := provider.NewRegistry(
		[]provider.Route{{Model: "some-other-model", Config: provider.Config{Protocol: "fake", BaseURL: "http://x"}}},
		map[string]provider.Factory{"fake": func(provider.Config) (provider.Provider, error) {
			t.Fatal("factory must not be called")
			return nil, nil
		}})
	if err != nil {
		t.Fatal(err)
	}
	h := &harness{pool: pool, log: events.NewLog(pool), queue: queue.New(pool),
		brain: brain.New(pool, reg, nil, brain.Config{}), sessionID: sid, envID: envID}
	h.wake(t, "hi")
	h.runOnce(t)

	if got := h.status(t); got != "idle" {
		t.Errorf("status = %q, want idle", got)
	}
	evs, _ := h.log.List(context.Background(), sid, events.ListQuery{Types: []string{"session.error"}})
	if len(evs) != 1 {
		t.Fatalf("session.error events = %d", len(evs))
	}
	// No request started to stamp the message, so the failure does: nothing
	// else would, and an unstamped message would read as pending forever.
	if msgs := h.messages(t); len(msgs) != 1 || msgs[0].ProcessedAt == nil {
		t.Errorf("messages = %v, want the one message stamped", msgs)
	}
}

// A log the replay cannot read fails the turn with the span it started: the
// history is read after the start commits (#793), so the start is already on
// the log, and the failure closes it with an errored end rather than leaving
// it dangling. The provider is never called, and nothing chains, because the
// same log fails the same way on every retry.
func TestAReplayFailureFailsTheTurnWithItsSpan(t *testing.T) {
	h := newHarness(t, nil, nil) // no scripts: the provider must not be called
	if _, err := h.log.AppendTransition(context.Background(), h.sessionID,
		// Content that is neither a string nor a block array: unreplayable.
		[]events.NewEvent{{Type: domain.EventUserMessage, Payload: json.RawMessage(`{"content":5}`)}},
		[]events.ThreadTransition{{Status: domain.SessionRunning}},
		events.AppendOptions{Then: func(ctx context.Context, tx pgx.Tx) error {
			_, err := h.queue.Enqueue(ctx, tx, h.envID, h.sessionID, queue.ModelTurn)
			return err
		}}); err != nil {
		t.Fatal(err)
	}
	h.runOnce(t)

	if n := len(h.provider.calls); n != 0 {
		t.Errorf("provider called %d times on an unreplayable log", n)
	}
	want := []string{"span.model_request_start", "span.model_request_end", "session.error",
		"session.thread_status_idle", "session.usage", "session.status_idle"}
	if got := h.types(t); len(got) < len(want) || !slices.Equal(got[len(got)-len(want):], want) {
		t.Errorf("event log = %v, want it to end %v", got, want)
	}
	ends, _ := h.log.List(context.Background(), h.sessionID, events.ListQuery{Types: []string{"span.model_request_end"}})
	var end struct {
		IsError bool `json:"is_error"`
	}
	if len(ends) != 1 || json.Unmarshal(ends[0].Body, &end) != nil || !end.IsError {
		t.Errorf("span ends = %d, want one errored end", len(ends))
	}
	if got := h.status(t); got != "idle" {
		t.Errorf("status = %q, want idle", got)
	}
	if n := h.liveOf(t, queue.ModelTurn); n != 0 {
		t.Errorf("%d model_turn items live, want 0: the failure must not chain", n)
	}
}

func TestReclaimedTurnSurfacesRecovery(t *testing.T) {
	h := newHarness(t, [][]provider.Chunk{
		{textChunk(0, "recovered"), done("end_turn", 1)},
	}, nil)
	h.wake(t, "hi")

	// A previous brain claimed the turn and died: claim with a tiny lease
	// and let it expire.
	item, err := h.queue.Claim(context.Background(), queue.ModelTurn, 30*time.Millisecond)
	if err != nil || item == nil {
		t.Fatalf("pre-claim: %+v %v", item, err)
	}
	time.Sleep(40 * time.Millisecond)

	h.runOnce(t)

	types := h.types(t)
	want := []string{
		"session.status_running", "user.message",
		"session.status_rescheduled", "session.status_running",
		"span.model_request_start", "agent.message", "span.model_request_end",
		"session.status_idle",
	}
	if !typesEqual(types, want) {
		t.Errorf("event log:\n got %v\nwant %v", types, want)
	}
}

func TestArchivedSessionTurnIsDiscarded(t *testing.T) {
	// Archiving freezes the status column at running, so the brain must
	// check archived_at itself: without it, every append rejects with
	// ErrSessionArchived and the item reclaim-loops forever (Codex P2).
	h := newHarness(t, nil, nil) // no scripts: the provider must not be called
	h.wake(t, "hi")
	if _, err := h.pool.Exec(context.Background(),
		`UPDATE sessions SET archived_at = now() WHERE id = $1`, h.sessionID.String()); err != nil {
		t.Fatal(err)
	}

	h.runOnce(t) // must not error and must not touch the provider

	if n := len(h.provider.calls); n != 0 {
		t.Errorf("provider called %d times on an archived session", n)
	}
	var live int
	_ = h.pool.QueryRow(context.Background(),
		`SELECT count(*) FROM work_items WHERE session_id=$1 AND state != 'stopped'`, h.sessionID.String()).Scan(&live)
	if live != 0 {
		t.Errorf("%d work items still live for the archived session", live)
	}
}

func TestRunDrainsAndStops(t *testing.T) {
	h := newHarness(t, [][]provider.Chunk{
		{textChunk(0, "ok"), done("end_turn", 1)},
	}, nil)
	h.wake(t, "hi")

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	go func() {
		// Stop the loop once the session idles.
		for ctx.Err() == nil {
			if h.status(t) == "idle" {
				cancel()
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
	}()
	if err := h.brain.Run(ctx); !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Run returned %v", err)
	}
	if got := h.status(t); got != "idle" {
		t.Errorf("status after Run = %q", got)
	}
}

// The idle harvest fires from every settlement that folds a session idle, not
// only the one a successful turn takes (docs/plan/38 decision 4, #263): a turn
// that ran out of retries leaves deliverables an earlier turn wrote, and the
// docs' "after the session goes idle" language names no stop reason.
func TestRetriesExhaustedIdleEnqueuesOutputsHarvest(t *testing.T) {
	// A locally malformed tool stop still settles idle and harvests outputs.
	h := newHarnessEnv(t, "cloud", [][]provider.Chunk{{done("tool_use", 1)}}, nil)
	h.wake(t, "hi")
	h.runOnce(t)

	if got := h.status(t); got != "idle" {
		t.Fatalf("status = %q, want idle", got)
	}
	if n := h.liveOf(t, queue.IdleOutputsHarvest); n != 1 {
		t.Fatalf("live idle_outputs_harvest = %d, want 1 (the failed turn still idled the session)", n)
	}
	if h.harvestChainGrading(t) {
		t.Error("chain_grading = true; no outcome is grading this session")
	}
	if n := h.liveOf(t, queue.ModelTurn); n != 0 {
		t.Errorf("live model_turn = %d, want 0 (the turn is over)", n)
	}
}

// ...and only at the session's own quiescence: a child out of retries under a
// still-working sibling leaves the session running, so nothing is harvested
// yet (the rule plan 21 decision 15 set for grading, reused here).
func TestChildRetriesExhaustedUnderRunningSiblingSkipsHarvest(t *testing.T) {
	h := newHarnessEnv(t, "cloud", [][]provider.Chunk{
		{textChunk(0, "partial")},
	}, []error{errors.New("upstream 529")})
	h.childTurn(t, "find the papers")
	h.childTurn(t, "draft the summary")

	h.runOnce(t) // the older child's turn, which fails

	if got := h.status(t); got != "running" {
		t.Fatalf("session = %q, want running (a sibling is still working)", got)
	}
	if n := h.liveOf(t, queue.IdleOutputsHarvest); n != 0 {
		t.Errorf("live idle_outputs_harvest = %d, want 0 (the session has not idled)", n)
	}
}

// A permission ask idles the session too — requires_action, not end_turn — and
// the gate reads the fold, never the stop reason: whatever the agent wrote
// before it asked is a deliverable the caller can fetch while it waits.
func TestPermissionAskIdleEnqueuesOutputsHarvest(t *testing.T) {
	for _, tc := range []struct {
		envKind string
		want    int
	}{{"cloud", 1}, {"self_hosted", 0}} {
		t.Run(tc.envKind, func(t *testing.T) {
			h := newHarnessEnv(t, tc.envKind, [][]provider.Chunk{
				{
					provider.Chunk{Kind: provider.KindToolUse, ToolUse: &provider.ToolUse{
						ID: "toolu_side", Name: "bash", Input: json.RawMessage(`{"command":"ls"}`)}},
					done("tool_use", 3),
				},
			}, nil)
			agentJSON := `{"type":"agent","id":"agent_x","version":1,"name":"n",
				"model":{"id":"fixture-model"},"system":"do the task","description":"",
				"tools":[{"type":"agent_toolset_20260401","default_config":{"permission_policy":{"type":"always_ask"}}}],
				"mcp_servers":[],"skills":[],"multiagent":null}`
			if _, err := h.pool.Exec(context.Background(),
				`UPDATE sessions SET resolved_agent = $2 WHERE id = $1`, h.sessionID.String(), agentJSON); err != nil {
				t.Fatal(err)
			}
			h.wake(t, "list the files")
			h.runOnce(t)

			if got := h.status(t); got != "idle" {
				t.Fatalf("status = %q, want idle awaiting confirmation", got)
			}
			if n := h.liveOf(t, queue.IdleOutputsHarvest); n != tc.want {
				t.Fatalf("live idle_outputs_harvest = %d, want %d", n, tc.want)
			}
			if tc.want == 1 && h.harvestChainGrading(t) {
				t.Error("chain_grading = true; no outcome is grading this session")
			}
		})
	}
}

func TestStaleModelItemCannotRunPastTools(t *testing.T) {
	h := newHarness(t, [][]provider.Chunk{{textChunk(0, "done"), done("end_turn", 1)}}, nil)
	h.customTool(t, "lookup")
	uses, err := h.log.Append(context.Background(), h.sessionID, []events.NewEvent{{Type: domain.EventAgentCustomToolUse, Payload: json.RawMessage(`{"name":"lookup","input":{}}`)}})
	if err != nil {
		t.Fatal(err)
	}
	h.wake(t, "legacy running wait with a stray model item")
	h.runOnce(t)
	if len(h.provider.calls) != 0 || h.status(t) != "idle" || h.liveOf(t, queue.ModelTurn) != 0 {
		t.Fatal("stale model work bypassed the tool wait")
	}
	h.postToolResult(t, domain.EventUserCustomToolRes, map[string]any{"custom_tool_use_id": uses[0].ID.String(), "content": []map[string]string{{"type": "text", "text": "answered"}}})
	h.runOnce(t)
	if len(h.provider.calls) != 1 || h.status(t) != "idle" {
		t.Fatal("legacy wait did not resume exactly once")
	}
}
