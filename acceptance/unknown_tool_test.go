package acceptance

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/provider"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sandbox"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sandbox/docker"
)

// Lose the first shell response only after a real Docker command has
// appended its byte. Any replay would be visible in the file.
type lostReplyProvider struct {
	sandbox.Provider
	lost atomic.Bool
}
type lostReplySandbox struct {
	sandbox.Sandbox
	owner *lostReplyProvider
}

func (p *lostReplyProvider) Provision(ctx context.Context, spec sandbox.Spec) (sandbox.Sandbox, error) {
	sb, err := p.Provider.Provision(ctx, spec)
	if err != nil {
		return nil, err
	}
	return &lostReplySandbox{sb, p}, nil
}
func (s *lostReplySandbox) Exec(ctx context.Context, req sandbox.ExecRequest) (sandbox.ExecResult, error) {
	res, err := s.Sandbox.Exec(ctx, req)
	if err == nil && res.ExitCode == 0 && strings.Contains(req.Command, sandbox.ShellStateRoot) && s.owner.lost.CompareAndSwap(false, true) {
		return sandbox.ExecResult{}, errors.New("reply lost after the write")
	}
	return res, err
}

func TestSDKUnknownToolWaitsForNewInput(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	dp, err := docker.New(docker.Config{})
	if err != nil {
		t.Fatal(err)
	}
	backend := &lostReplyProvider{Provider: dp}
	stack := newStackWithProvider(t, [][]provider.Chunk{
		{toolUseChunk("toolu_effect_01", "bash", `{"command":"printf x >> /tmp/side-effect"}`), doneChunk("tool_use", 8)},
		{textChunk(0, "I will check the result."), doneChunk("end_turn", 6)},
	}, backend)
	client := anthropic.NewClient(option.WithoutEnvironmentDefaults(), option.WithBaseURL(stack.url), option.WithAPIKey(stack.key))
	env, err := client.Beta.Environments.New(ctx, anthropic.BetaEnvironmentNewParams{Name: "lost-reply"})
	if err != nil {
		t.Fatal(err)
	}
	agent, err := client.Beta.Agents.New(ctx, anthropic.BetaAgentNewParams{Name: "test", Model: anthropic.BetaManagedAgentsModelConfigParams{ID: "test-model"},
		Tools: []anthropic.BetaAgentNewParamsToolUnion{{OfAgentToolset20260401: &anthropic.BetaManagedAgentsAgentToolset20260401Params{Type: anthropic.BetaManagedAgentsAgentToolset20260401ParamsTypeAgentToolset20260401}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	session, err := client.Beta.Sessions.New(ctx, anthropic.BetaSessionNewParams{Agent: anthropic.BetaSessionNewParamsAgentUnion{OfString: anthropic.String(agent.ID)}, EnvironmentID: env.ID})
	if err != nil {
		t.Fatal(err)
	}
	send := func(text string) {
		t.Helper()
		if _, err := client.Beta.Sessions.Events.Send(ctx, session.ID, anthropic.BetaSessionEventSendParams{Events: []anthropic.BetaManagedAgentsEventParamsUnion{{OfUserMessage: &anthropic.BetaManagedAgentsUserMessageEventParams{
			Type:    anthropic.BetaManagedAgentsUserMessageEventParamsTypeUserMessage,
			Content: []anthropic.BetaManagedAgentsUserMessageEventParamsContentUnion{{OfText: &anthropic.BetaManagedAgentsTextBlockParam{Type: anthropic.BetaManagedAgentsTextBlockTypeText, Text: text}}},
		}}}}); err != nil {
			t.Fatal(err)
		}
	}
	var useID string
	wait := func(turns int, stop string) {
		t.Helper()
		for {
			page, err := client.Beta.Sessions.Events.List(ctx, session.ID, anthropic.BetaSessionEventListParams{Limit: anthropic.Int(100)})
			if err != nil {
				t.Fatal(err)
			}
			var inputs, requests, uses, answers, notices, idles int
			var reason string
			for _, ev := range page.Data {
				switch ev.Type {
				case "user.message":
					inputs++
				case "span.model_request_start":
					requests++
					if requests > inputs {
						t.Fatal("model resumed without new user input")
					}
				case "agent.tool_use":
					uses++
					useID = ev.ID
				case "agent.tool_result":
					answers++
					result := ev.AsAgentToolResult()
					if result.ToolUseID != useID || !result.IsError || len(result.Content) != 1 || !strings.Contains(result.Content[0].Text, "unknown") {
						t.Fatalf("tool result: %s", ev.RawJSON())
					}
				case "session.error":
					notices++
					notice := ev.AsSessionError().Error
					if notice.Type != "unknown_error" || !strings.Contains(notice.Message, "new message") {
						t.Fatalf("session notice: %s", ev.RawJSON())
					}
				case "session.status_idle":
					idles++
					reason = string(ev.AsSessionStatusIdle().StopReason.Type)
				}
			}
			if idles >= turns {
				if idles != turns || reason != stop || requests != turns || inputs != turns || uses != 1 || answers != 1 || notices != 1 {
					t.Fatalf("idles=%d stop=%s requests=%d messages=%d uses=%d results=%d errors=%d", idles, reason, requests, inputs, uses, answers, notices)
				}
				return
			}
			select {
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			case <-time.After(50 * time.Millisecond):
			}
		}
	}
	send("Run the command once.")
	wait(1, "retries_exhausted")
	// No pending approval remains. A confirmation must never reclaim a
	// possibly executed call, even if it names the correct use.
	_, err = client.Beta.Sessions.Events.Send(ctx, session.ID, anthropic.BetaSessionEventSendParams{Events: []anthropic.BetaManagedAgentsEventParamsUnion{{OfUserToolConfirmation: &anthropic.BetaManagedAgentsUserToolConfirmationEventParams{
		ToolUseID: useID, Type: "user.tool_confirmation", Result: "allow",
	}}}})
	var rejected *anthropic.Error
	if !errors.As(err, &rejected) || rejected.StatusCode != 400 {
		t.Fatalf("confirmation: %v", err)
	}
	send("The write landed. Continue without repeating it.")
	wait(2, "end_turn")
	sb, err := dp.Attach(ctx, domain.ID(session.ID))
	if err != nil {
		t.Fatal(err)
	}
	data, err := sb.ReadFile(ctx, "/tmp/side-effect")
	if err != nil || string(data) != "x" || !backend.lost.Load() {
		t.Fatalf("side effect=%q, lost=%v, err=%v", data, backend.lost.Load(), err)
	}
}

func TestSDKWorkspaceResetWaitsForInput(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Second)
	defer cancel()
	dp, err := docker.New(docker.Config{})
	if err != nil {
		t.Fatal(err)
	}
	stack := newStackWithProvider(t, [][]provider.Chunk{
		{toolUseChunk("toolu_write_original", "bash", `{"command":"printf old > /tmp/workspace-before"}`), doneChunk("tool_use", 8)},
		{textChunk(0, "Saved."), doneChunk("end_turn", 3)},
		{toolUseChunk("toolu_unstarted", "bash", `{"command":"printf bad > /tmp/unstarted"}`), doneChunk("tool_use", 8)},
		{textChunk(0, "Continuing after reset."), doneChunk("end_turn", 7)},
	}, dp)
	c := anthropic.NewClient(option.WithoutEnvironmentDefaults(), option.WithBaseURL(stack.url), option.WithAPIKey(stack.key), option.WithMaxRetries(0))
	env, err := c.Beta.Environments.New(ctx, anthropic.BetaEnvironmentNewParams{Name: "workspace-reset"})
	if err != nil {
		t.Fatal(err)
	}
	sc := scenario{t: t, ctx: ctx, client: c, envID: env.ID, scripted: stack.scripted}
	session := sc.start(sc.toolAgent("workspace-reset"))
	if got := session.turn(message("Save the file."), "end_turn").answer; got != "Saved." {
		t.Fatalf("first turn: %q", got)
	}
	attach := func() sandbox.Sandbox {
		sb, err := dp.Attach(ctx, domain.ID(session.id))
		if err != nil {
			t.Fatal(err)
		}
		return sb
	}
	first := attach()
	if body, err := first.ReadFile(ctx, "/tmp/workspace-before"); err != nil || string(body) != "old" {
		t.Fatalf("initial workspace %q, %v", body, err)
	}
	if err := first.Destroy(ctx); err != nil {
		t.Fatal(err)
	}
	if err := session.send(message("Write another file.")); err != nil {
		t.Fatal(err)
	}
	var use string
	var requests, results, notices int
	paused := false
	for !paused && session.stream.Next() {
		e := session.stream.Current()
		switch e.Type {
		case "span.model_request_start":
			requests++
		case "agent.tool_use":
			use = e.ID
		case "agent.tool_result":
			results++
			r := e.AsAgentToolResult()
			if use == "" || r.ToolUseID != use || !r.IsError || len(r.Content) != 1 || !strings.Contains(r.Content[0].Text, "did not run") {
				t.Fatalf("tool error: %s", e.RawJSON())
			}
		case "session.error":
			notices++
			n := e.AsSessionError().Error
			if n.Type != "unknown_error" || !strings.Contains(n.Message, "workspace was reset") || !strings.Contains(n.Message, "new message") {
				t.Fatalf("reset notice: %s", e.RawJSON())
			}
		case "session.status_idle":
			paused = true
			if reason := e.AsSessionStatusIdle().StopReason.Type; reason != "retries_exhausted" {
				t.Fatalf("stop reason %s", reason)
			}
		}
	}
	if !paused || requests != 1 || results != 1 || notices != 1 {
		t.Fatalf("paused=%v requests=%d results=%d notices=%d: %v", paused, requests, results, notices, session.stream.Err())
	}
	if got := session.turn(message("Continue with the new workspace."), "end_turn"); got.answer != "Continuing after reset." {
		t.Fatalf("resume: %q", got.answer)
	}
	if _, err := attach().ReadFile(ctx, "/tmp/unstarted"); !errors.Is(err, sandbox.ErrFileNotExist) {
		t.Fatalf("call executed or replayed: %v", err)
	}
}
