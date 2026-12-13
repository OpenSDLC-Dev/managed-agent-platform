package executor

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/api"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/api/apitest"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/mcp/mcptest"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/queue"
)

func (h *harness) checkLostMCP(t *testing.T, id string) {
	t.Helper()
	if h.liveOf(t, queue.ModelTurn) != 0 || h.liveOf(t, queue.MCPExec) != 0 {
		t.Fatal("queued a replay or model turn after a lost MCP reply")
	}
	var paused bool
	if err := h.pool.QueryRow(t.Context(), `SELECT awaiting_tool_message FROM session_threads WHERE session_id=$1 AND parent_thread_id IS NULL AND status='idle'`, h.sid).Scan(&paused); err != nil || !paused {
		t.Fatalf("paused=%v, %v", paused, err)
	}

	// Exercise both unions through the same API and SDK a caller uses to
	// decide whether the server answered, and what can be resumed.
	server := httptest.NewServer(api.NewHandler(h.pool, h.blobs, h.cipher, nil))
	defer server.Close()
	client := anthropic.NewClient(option.WithoutEnvironmentDefaults(), option.WithBaseURL(server.URL), option.WithAPIKey(apitest.OwnedKey(t, h.pool)))
	page, err := client.Beta.Sessions.Events.List(t.Context(), h.sid.String(), anthropic.BetaSessionEventListParams{Limit: anthropic.Int(100)})
	if err != nil {
		t.Fatal(err)
	}
	var notices, answers int
	for _, ev := range page.Data {
		switch ev.Type {
		case "session.error":
			notices++
			notice := ev.AsSessionError().Error.AsMCPConnectionFailedError()
			if notice.Type != "mcp_connection_failed_error" || notice.MCPServerName != "docs" || notice.RetryStatus.Type != "terminal" || !strings.Contains(notice.Message, id) || !strings.Contains(notice.Message, "new message") {
				t.Fatalf("notice=%s", ev.RawJSON())
			}
		case "agent.mcp_tool_result":
			result := ev.AsAgentMCPToolResult()
			if result.MCPToolUseID != id {
				continue
			}
			answers++
			if !result.IsError || result.ProcessedAt.IsZero() || len(result.Content) != 1 || !strings.Contains(result.Content[0].Text, "unknown") || strings.Contains(result.Content[0].Text, "gateway-detail") {
				t.Fatalf("lost result=%s", ev.RawJSON())
			}
		}
	}
	if notices != 1 || answers != 1 {
		t.Fatalf("notices=%d answers=%d", notices, answers)
	}

}

// The upstream server actually performs the action. Only its reply is
// replaced by the gateway, after the upstream handler finishes.
func TestMCPLostReplyKeepsPrefixAndStopsTheTurn(t *testing.T) {
	for _, tc := range []struct {
		name string
		lose func(http.ResponseWriter, json.RawMessage)
	}{
		{"gateway failure", func(w http.ResponseWriter, _ json.RawMessage) { http.Error(w, "gateway-detail", http.StatusBadGateway) }},
		{"rate limited", func(w http.ResponseWriter, _ json.RawMessage) {
			http.Error(w, "gateway-detail", http.StatusTooManyRequests)
		}},
		{"missing outcome", func(w http.ResponseWriter, id json.RawMessage) {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":null}`, id)
		}},
		{"gateway error without a protocol error", func(w http.ResponseWriter, id json.RawMessage) {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"error":{"status":504,"detail":"gateway-detail"}}`, id)
		}},
		{"null error fields", func(w http.ResponseWriter, id json.RawMessage) {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, "data: "+`{"jsonrpc":"2.0","id":%s,"error":{"code":null,"message":null}}`+"\n\n", id)
		}},
		{"wrong case in error", func(w http.ResponseWriter, id json.RawMessage) {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"error":{"Code":504,"message":"gateway-detail"}}`, id)
		}},
		{"wrong case in result", func(w http.ResponseWriter, id json.RawMessage) {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, "data: "+`{"jsonrpc":"2.0","id":%s,"result":{"Content":[]}}`+"\n\n", id)
		}},
		{"ambiguous input request", func(w http.ResponseWriter, id json.RawMessage) {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"resultType":"complete","inputRequests":{}}}`, id)
		}},
		{"invalid stream outcome", func(w http.ResponseWriter, id json.RawMessage) {
			w.Header().Set("Content-Type", "text/event-stream")
			// Non-message events cannot confirm the outcome, even with a matching ID.
			fmt.Fprintf(w, "event: progress\r\ndata: "+`{"jsonrpc":"2.0","id":%s,"result":{"content":[]}}`+"\r\n\r\n", id)
			fmt.Fprintf(w, "data: "+`{"jsonrpc":"2.0","id":%s,"result":{"gateway":"gateway-detail"}}`+"\n\n", id)
		}},
		{"connection lost", func(http.ResponseWriter, json.RawMessage) { panic(http.ErrAbortHandler) }},
		{"incomplete response", func(w http.ResponseWriter, _ json.RawMessage) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, "{")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) { checkLostReply(t, tc.lose) })
	}
}

func checkLostReply(t *testing.T, lose func(http.ResponseWriter, json.RawMessage)) {
	var effects, after atomic.Int32
	upstream := mcptest.Server(t, mcptest.Tool{Name: "first", Result: "saved"},
		mcptest.Tool{Name: "apply", Result: "done", While: func() { effects.Add(1) }},
		mcptest.Tool{Name: "later", Result: "deferred", While: func() { after.Add(1) }})
	target, err := url.Parse(upstream)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("body: %v", err)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		var in struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				Name string `json:"name"`
			} `json:"params"`
		}
		if json.Unmarshal(body, &in) == nil && in.Method == "tools/call" && in.Params.Name == "apply" {
			upstreamReply := httptest.NewRecorder()
			proxy.ServeHTTP(upstreamReply, r)
			if upstreamReply.Code != 200 {
				t.Errorf("upstream: %d", upstreamReply.Code)
			}
			lose(w, in.ID)
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(gateway.Close)
	h := mcpHarness(t)
	h.declareListedMCPServers(t, [2]string{"docs", gateway.URL})
	first := h.appendMCPToolUse(t, "docs", "first", `{}`)
	lost := h.appendMCPToolUse(t, "docs", "apply", `{}`)
	last := h.appendMCPToolUse(t, "docs", "later", `{}`)
	h.enqueueMCP(t)
	h.stepOnce(t)
	if effects.Load() != 1 || after.Load() != 0 {
		t.Fatalf("effects=%d later=%d", effects.Load(), after.Load())
	}
	h.checkLostMCP(t, lost)
	results := h.mcpResults(t)
	if len(results) != 3 || results[0]["mcp_tool_use_id"] != first || results[0]["is_error"] == true || blocksOf(t, results[0])[0]["text"] != "saved" || results[2]["mcp_tool_use_id"] != last || results[2]["is_error"] != true {
		t.Fatalf("answers: %v", results)
	}
}

func TestMCPReclaimClosesStartedCallWithoutDiallingAgain(t *testing.T) {
	var started atomic.Int32
	svc := mcptest.Server(t, mcptest.Tool{Name: "apply", Result: "changed", While: func() { started.Add(1) }})
	h := mcpHarness(t)
	h.declareListedMCPServers(t, [2]string{"docs", svc})
	id := h.appendMCPToolUse(t, "docs", "apply", `{}`)
	h.enqueueMCP(t)
	item, err := h.queue.Claim(t.Context(), queue.MCPExec, time.Minute)
	if err != nil || item == nil {
		t.Fatalf("claim: %v, %v", item, err)
	}
	if err := h.queue.StartTool(t.Context(), item, domain.ID(id)); err != nil {
		t.Fatal(err)
	}
	if err := h.exec.processMCP(t.Context(), h.forceReclaim(t, item)); err != nil {
		t.Fatal(err)
	}
	if started.Load() != 0 {
		t.Fatalf("calls: %d", started.Load())
	}
	h.checkLostMCP(t, id)
}

func TestMCPReclaimLeavesSiblingRunnable(t *testing.T) {
	var repeated, other atomic.Int32
	svc := mcptest.Server(t,
		mcptest.Tool{Name: "apply", Result: "changed", While: func() { repeated.Add(1) }},
		mcptest.Tool{Name: "lookup", Result: "found", While: func() { other.Add(1) }})
	h := mcpHarness(t)
	a, b := h.lookupChild(t, svc), h.lookupChild(t, svc)
	h.setThread(t, a, "running", "")
	h.setThread(t, b, "running", "")
	const write = `{"name":"apply","mcp_server_name":"down","input":{},"evaluated_permission":"allow","session_thread_id":null}`
	lost := h.appendOn(t, a, domain.EventAgentMCPToolUse, write)
	tail := h.appendOn(t, a, domain.EventAgentMCPToolUse, write)
	sibling := h.appendOn(t, b, domain.EventAgentMCPToolUse, strings.Replace(write, "apply", "lookup", 1))
	h.enqueueMCP(t)
	item, err := h.queue.Claim(t.Context(), queue.MCPExec, time.Minute)
	if err != nil || item == nil {
		t.Fatalf("claim: %v %v", item, err)
	}
	if err := h.queue.StartTool(t.Context(), item, lost); err != nil {
		t.Fatal(err)
	}
	if err := h.exec.processMCP(t.Context(), h.forceReclaim(t, item)); err != nil {
		t.Fatal(err)
	}
	if h.liveOf(t, queue.MCPExec) != 1 || other.Load() != 0 {
		t.Fatal("did not requeue the sibling alone")
	}
	h.stepOnce(t)
	turns := h.liveTurnThreads(t)
	if repeated.Load() != 0 || other.Load() != 1 || slices.Contains(turns, a.String()) || !slices.Contains(turns, b.String()) {
		t.Fatalf("effects=%d/%d turns=%v", repeated.Load(), other.Load(), turns)
	}
	notices := h.sessionErrors(t)
	if len(notices) != 1 || notices[0].ThreadID != a || !strings.Contains(string(notices[0].Body), lost.String()) || !strings.Contains(string(notices[0].Body), a.String()) {
		t.Fatalf("notices: %+v", notices)
	}
	answers := h.mcpResults(t)
	if len(answers) != 3 {
		t.Fatalf("answers: %+v", answers)
	}
	for i, id := range []domain.ID{lost, tail, sibling} {
		if answers[i]["mcp_tool_use_id"] != id.String() || (answers[i]["is_error"] == true) != (i != 2) {
			t.Fatalf("answer %d: %+v", i, answers[i])
		}
	}
	// The normal inbox still targets the primary. Only a fresh message
	// addressed to the paused child starts another turn for that child.
	h.sendLookupEvent(t, `{"type":"user.message","content":[{"type":"text","text":"For the coordinator."}]}`)
	if turns := h.liveTurnThreads(t); slices.Contains(turns, a.String()) || !slices.Contains(turns, b.String()) {
		t.Fatalf("ordinary message resumed the wrong thread: %v", turns)
	}
	h.sendLookupEvent(t, `{"type":"user.message","session_thread_id":"`+a.String()+`","content":[{"type":"text","text":"Already applied. Check the outcome."}]}`)
	turns = h.liveTurnThreads(t)
	if !slices.Contains(turns, a.String()) || !slices.Contains(turns, b.String()) ||
		h.liveOf(t, queue.MCPExec) != 0 || len(h.mcpResults(t)) != 3 || repeated.Load() != 0 || other.Load() != 1 {
		t.Fatalf("resume: turns=%v, effects=%d/%d", turns, repeated.Load(), other.Load())
	}
}

// Reclaim may be the first thing that sees an older, newly approved
// call. Recovering that thread must leave other lookup budgets intact.
func TestMCPReclaimPreservesSiblingLookup(t *testing.T) {
	for _, op := range []string{"discovery", "call"} {
		t.Run(op, func(t *testing.T) {
			h := mcpHarness(t)
			var effects atomic.Int32
			url := mcptest.Server(t, mcptest.Tool{Name: "apply", Result: "done", While: func() { effects.Add(1) }})
			h.attachVaultWithMCPCredential(t, url, "unused")
			h.declareMCPServers(t, [2]string{"down", url})
			child := h.lookupChild(t, url)
			use := h.appendOn(t, child, domain.EventAgentMCPToolUse, withPerm(`{"name":"apply","mcp_server_name":"down","input":{}}`, "ask"))
			h.setThread(t, child, "idle", `{"type":"requires_action","event_ids":["`+use.String()+`"]}`)
			operation := discoveryLookup
			if op == "call" {
				h.listMCPServer(t, "down", url)
				operation = h.appendMCPToolUse(t, "down", "ask", `{}`)
			}
			h.enqueueMCP(t)
			if _, err := h.pool.Exec(t.Context(), "ALTER TABLE vault_credentials RENAME TO unavailable_during_test"); err != nil {
				t.Fatal(err)
			}
			h.failLookupTwice(t, operation)
			h.sendLookupEvent(t, `{"type":"user.tool_confirmation","result":"allow","tool_use_id":"`+use.String()+`"}`)
			item, err := h.queue.Claim(t.Context(), queue.MCPExec, time.Minute)
			if err != nil || item == nil {
				t.Fatalf("claim: %v %v", item, err)
			}
			if _, err := h.pool.Exec(t.Context(), "ALTER TABLE unavailable_during_test RENAME TO vault_credentials"); err != nil {
				t.Fatal(err)
			}
			// Dispatch for real, then lose the process before it can commit the answer.
			sess, live, err := h.exec.sessionForRun(t.Context(), item)
			if err != nil || !live {
				t.Fatalf("session: %v %v", live, err)
			}
			calls, err := h.exec.runnableMCPToolUses(t.Context(), item.SessionID)
			if err != nil || len(calls) == 0 || calls[0].id != use {
				t.Fatalf("calls=%v err=%v", calls, err)
			}
			res, _, err := h.exec.runMCPTool(t.Context(), sess.envConfig, sess.vaultIDs, url, calls[0], item)
			if err != nil || res.isError || effects.Load() != 1 {
				t.Fatalf("dispatch: %v error=%v count=%d", err, res.isError, effects.Load())
			}
			if err := h.exec.processMCP(t.Context(), h.forceReclaim(t, item)); err != nil {
				t.Fatal(err)
			}
			h.breakTheCredentialQuery(t)
			if err := h.runMCPAttempt(t); err != nil {
				t.Fatalf("primary third attempt: %v", err)
			}
			if effects.Load() != 1 {
				t.Fatalf("effects: %d", effects.Load())
			}
			if h.liveOf(t, queue.MCPExec) != 0 || h.liveOf(t, queue.ModelTurn) != 1 || slices.Contains(h.liveTurnThreads(t), child.String()) {
				t.Fatalf("turns %v", h.liveTurnThreads(t))
			}
			notices := h.sessionErrors(t)
			if len(notices) != 2 || notices[0].ThreadID != child || notices[1].ThreadID != "" || !strings.Contains(string(notices[0].Body), use.String()) {
				t.Fatalf("notices %v", notices)
			}
			got := h.mcpResults(t)
			if len(got) == 0 || got[0]["mcp_tool_use_id"] != use.String() || got[0]["is_error"] != true {
				t.Fatalf("answers %v", got)
			}
			if op == "call" && (len(got) != 2 || got[1]["mcp_tool_use_id"] != operation || got[1]["is_error"] != true) {
				t.Fatalf("primary answer %v", got)
			}
			if op == "discovery" && h.catalog(t)["down"].status != "failed" {
				t.Fatal("primary discovery did not settle")
			}
		})
	}
}

// The interrupt commits after the answered check and before StartTool,
// too soon for the watcher's first tick. No lease expiry should be needed.
func TestMCPInterruptDuringConnectionKeepsSiblingRunnable(t *testing.T) {
	var cancelled, sibling atomic.Int32
	endpoint := mcptest.Server(t,
		mcptest.Tool{Name: "apply", While: func() { cancelled.Add(1) }},
		mcptest.Tool{Name: "lookup", Result: "ok", While: func() { sibling.Add(1) }})
	h := mcpHarnessWith(t, Config{LeaseTTL: time.Minute})
	h.declareListedMCPServers(t, [2]string{"docs", endpoint})
	child := h.lookupChild(t, endpoint)
	h.setThread(t, child, "running", "")
	lost := h.appendOn(t, child, domain.EventAgentMCPToolUse, withPerm(`{"name":"apply","mcp_server_name":"down","input":{}}`, "allow"))
	next := h.appendMCPToolUse(t, "docs", "lookup", `{}`)
	h.enqueueMCP(t)
	h.exec.mcpHTTP = &http.Client{Transport: &roundTripAfter{
		base:  h.exec.mcpHTTP.Transport,
		after: func() { h.sendLookupEvent(t, `{"type":"user.interrupt","session_thread_id":"`+child.String()+`"}`) },
	}}
	h.stepOnce(t)
	results := h.mcpResults(t)
	if cancelled.Load() != 0 || sibling.Load() != 1 || h.liveOf(t, queue.MCPExec) != 0 || len(h.sessionErrors(t)) != 0 {
		t.Fatalf("interrupted calls=%d sibling calls=%d results=%v", cancelled.Load(), sibling.Load(), results)
	}
	if len(results) != 2 || results[0]["mcp_tool_use_id"] != lost.String() || results[0]["is_error"] != true || results[1]["mcp_tool_use_id"] != next || results[1]["is_error"] == true {
		t.Fatalf("results=%v", results)
	}
}
