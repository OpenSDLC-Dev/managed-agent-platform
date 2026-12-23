package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/events"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/workspace"
	sdk "github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
)

type reconnectTool struct {
	name  string
	calls atomic.Int32
}

func (p *reconnectTool) Name() string      { return p.name }
func (*reconnectTool) Description() string { return "Count dispatches after reconnect." }
func (*reconnectTool) InputSchema() sdk.BetaToolInputSchemaParam {
	return sdk.BetaToolInputSchemaParam{}
}
func (p *reconnectTool) Execute(context.Context, json.RawMessage) ([]sdk.BetaToolResultBlockParamContentUnion, error) {
	p.calls.Add(1)
	return nil, nil
}

func TestSDKReconnectSkipsInterruptedSelfHostedCall(t *testing.T) {
	s := newTestServer(t)
	sid := selfHostedSession(t, s)
	id := suspendedOnTool(t, s, sid, domain.EventAgentToolUse)
	sendEvents(t, s, sid, map[string]any{"type": "user.interrupt"})
	wantClosedOnReconnect(t, s, sid, id, "lookup")
}

// An MCP call can be followed by a worker tool in the same turn. Closing
// that turn must leave the worker nothing to run, even on a fresh attach.
func TestSDKReconnectSkipsTailOfUnknownMCP(t *testing.T) {
	for _, scope := range []string{"primary", "child", "cloud"} {
		t.Run(scope, func(t *testing.T) {
			s := newTestServer(t)
			var sid string
			if scope == "cloud" {
				sid = eventsFixture(t, s)
			} else {
				sid = selfHostedSession(t, s)
			}
			var tid domain.ID
			if scope == "child" {
				tid = domain.ID(insertChild(t, s, sid, "running"))
			} else {
				setThread(t, s, domain.PrimaryThreadID(domain.ID(sid)).String(), "running", "")
			}
			lost := appendOn(t, s, sid, tid, tid != "", domain.EventAgentMCPToolUse, `{"name":"apply","mcp_server_name":"docs","input":{},"evaluated_permission":"allow","session_thread_id":null}`)
			id := appendOn(t, s, sid, tid, tid != "", domain.EventAgentToolUse, allowBashCall)
			ctx := workspace.WithID(t.Context(), workspace.Default)
			tx, err := s.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(ctx) }()
			if _, err := tx.Exec(ctx, `SELECT 1 FROM sessions WHERE id=$1 FOR UPDATE`, sid); err != nil {
				t.Fatal(err)
			}
			if err := events.StartTool(ctx, tx, domain.ID(sid), domain.ID(lost), domain.EventAgentMCPToolUse); err != nil {
				t.Fatal(err)
			}
			if paused, err := events.NewLog(s.pool).PauseDispatched(ctx, tx, domain.ID(sid), domain.EventAgentMCPToolUse, events.UnknownTool{}); err != nil || !paused {
				t.Fatalf("pause: %t %v", paused, err)
			}
			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			wantOneAnswer(t, s, sid, lost, "agent.mcp_tool_result")
			if scope == "cloud" {
				wantOneAnswer(t, s, sid, id, "agent.tool_result")
				return
			}
			wantOnlyFreshOnReconnect(t, s, sid, tid, id)
		})
	}
}

// A pause with retries_exhausted does not start the SDK idle timer.
// Only a fresh call with the same name should execute and post an answer.
func wantOnlyFreshOnReconnect(t *testing.T, s *tserver, sid string, tid domain.ID, id string) {
	t.Helper()
	msg := userMessage("I checked the outcome. Continue.")
	if tid != "" {
		msg["session_thread_id"] = tid.String()
	}
	sendEvents(t, s, sid, msg)
	fresh := appendOn(t, s, sid, tid, tid != "", domain.EventAgentToolUse, allowBashCall)
	client := sdk.NewClient(option.WithoutEnvironmentDefaults(), option.WithBaseURL(s.url), option.WithAuthToken(issueKey(t, s.pool, s.environmentID(sid), "worker")), option.WithMaxRetries(0))
	probe := &reconnectTool{name: "bash"}
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
	defer cancel()
	runner := client.Beta.Sessions.Events.NewToolRunner(ctx, sid, sdk.SessionToolRunnerOptions{Tools: []sdk.BetaTool{probe}})
	called := runner.Next()
	result := runner.Current()
	if err := runner.Close(); err != nil {
		t.Fatal(err)
	}
	if !called || result.ToolUseID != fresh || !result.Posted || probe.calls.Load() != 1 {
		t.Fatalf("reconnect: calls=%d use=%s want=%s posted=%t err=%v", probe.calls.Load(), result.ToolUseID, fresh, result.Posted, runner.Err())
	}
	wantOneAnswer(t, s, sid, id, "user.tool_result")
	wantOneAnswer(t, s, sid, fresh, "user.tool_result")
}

// A fresh SDK runner reconciles from the public log. Its idle result proves
// the complete history was read and left no dispatch outstanding.
func wantClosedOnReconnect(t *testing.T, s *tserver, sid, id, name string) {
	t.Helper()
	client := sdk.NewClient(option.WithoutEnvironmentDefaults(), option.WithBaseURL(s.url), option.WithAPIKey(testKey), option.WithMaxRetries(0))
	probe := &reconnectTool{name: name}
	idle := 80 * time.Millisecond
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
	defer cancel()
	for i := 0; i < 2; i++ {
		runner := client.Beta.Sessions.Events.NewToolRunner(ctx, sid, sdk.SessionToolRunnerOptions{Tools: []sdk.BetaTool{probe}, MaxIdle: &idle})
		called := runner.Next()
		err := runner.Err()
		if e := runner.Close(); e != nil {
			t.Fatal(e)
		}
		if called || probe.calls.Load() != 0 || !errors.Is(err, sdk.ErrIdleTimeout) {
			t.Fatalf("attach %d to closed call %s: executed=%d event=%v err=%v", i, id, probe.calls.Load(), called, err)
		}
	}
	wantOneAnswer(t, s, sid, id, "user.tool_result")
}

func TestSelfHostedChildClosesBuiltinsOnBothViews(t *testing.T) {
	for _, tc := range []struct{ name, call string }{
		{"archive", allowBashCall},
		{"interrupt", allowBashCall},
		{"interrupt after approval", askBashCall},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestServer(t)
			sid := selfHostedSession(t, s)
			tid := insertChild(t, s, sid, "idle")
			id := appendOn(t, s, sid, domain.ID(tid), true, domain.EventAgentToolUse, tc.call)
			if tc.call == askBashCall {
				setThread(t, s, tid, "idle", `{"type":"requires_action","event_ids":["`+id+`"]}`)
				sendEvents(t, s, sid, confirm(id, "allow", nil))
				if ev := lastEventOfType(t, s, sid, "user.tool_confirmation"); ev["tool_use_id"] != id || ev["result"] != "allow" || ev["session_thread_id"] != tid {
					t.Fatalf("missing approval on session: %v", ev)
				}
			}
			if tc.name != "archive" {
				sendEvents(t, s, sid, map[string]any{"type": "user.interrupt", "session_thread_id": tid})
				// Late results omit the thread ID in 2026-10-31-selfhost-sdk-v2-comparison, worker-wire 32 and 35.
				sendIsANoOp(t, s, workerAuth(t, s, sid), sid, map[string]any{"type": "user.tool_result", "tool_use_id": id, "is_error": true,
					"content": []any{map[string]any{"type": "text", "text": `tool "bash" timed out after 5s`}}})
				if got := s.threadStatus(t, tid); got != "idle" {
					t.Fatalf("interrupted child = %q, want idle", got)
				}
			} else if status, body := s.do(http.MethodPost, "/v1/sessions/"+sid+"/threads/"+tid+"/archive", nil); status != http.StatusOK {
				t.Fatalf("archive: %d %v", status, body)
			}
			ev := lastEventOfType(t, s, sid, "user.tool_result")
			if ev["tool_use_id"] != id || ev["processed_at"] == nil || ev["is_error"] != true || ev["session_thread_id"] != tid {
				t.Fatalf("child result on session: %v", ev)
			}
			abandonedText(t, ev)
			status, res := s.do(http.MethodGet, "/v1/sessions/"+sid+"/threads/"+tid+"/events", nil)
			if status != http.StatusOK {
				t.Fatalf("child events: %d %v", status, res)
			}
			for _, own := range listData(t, res) {
				if own["id"] != ev["id"] {
					continue
				}
				if _, named := own["session_thread_id"]; named || own["type"] != "user.tool_result" || own["tool_use_id"] != id {
					t.Fatalf("child view: %v", own)
				}
				// The primary can still issue a fresh call after the child stops.
				wantOnlyFreshOnReconnect(t, s, sid, "", id)
				return
			}
			t.Fatal("missing closed call result on child view")
		})
	}
}

func TestSessionArchiveClosesPrimaryBuiltinsForEnvironment(t *testing.T) {
	for _, tc := range []struct {
		name    string
		session func(*testing.T, *tserver) string
		want    string
	}{
		{"worker", selfHostedSession, "user.tool_result"},
		{"awaiting confirmation", nil, "user.tool_result"},
		{"cloud", eventsFixture, "agent.tool_result"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestServer(t)
			var sid, id string
			if tc.session == nil {
				sid, id = suspendViaBrain(t, s)
			} else {
				sid = tc.session(t, s)
				id = appendOn(t, s, sid, "", false, domain.EventAgentToolUse, allowBashCall)
			}
			client := sdk.NewClient(option.WithoutEnvironmentDefaults(), option.WithBaseURL(s.url), option.WithAPIKey(testKey), option.WithMaxRetries(0))
			if _, err := client.Beta.Sessions.Archive(t.Context(), sid, sdk.BetaSessionArchiveParams{}); err != nil {
				t.Fatal(err)
			}
			if tc.want == "user.tool_result" {
				wantClosedOnReconnect(t, s, sid, id, "bash")
			} else {
				wantOneAnswer(t, s, sid, id, tc.want)
			}
			result := lastEventOfType(t, s, sid, tc.want)
			if result["tool_use_id"] != id || result["processed_at"] == nil || result["is_error"] != true {
				t.Fatalf("result=%v", result)
			}
		})
	}
}
