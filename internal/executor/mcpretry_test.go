package executor

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/api"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/api/apitest"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/mcp/mcptest"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/pgtest"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/queue"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/workspace"
	"github.com/jackc/pgx/v5"
)

// Give every claim to a new executor. No timer or process-local counter can
// make a persistent lookup outage visible across this handoff.
func (h *harness) runMCPAttempt(t *testing.T) error {
	t.Helper()
	q := queue.New(h.pool)
	item, err := q.Claim(t.Context(), queue.MCPExec, time.Minute)
	if err != nil || item == nil {
		t.Fatalf("claim: %v %v", item, err)
	}
	e := New(h.pool, h.log, q, h.prov, h.blobs, h.cipher, Config{})
	e.mcpHTTP = mcptest.Client()
	return e.processMCP(workspace.WithID(t.Context(), item.WorkspaceID), item)
}

func (h *harness) expireMCPAttempt(t *testing.T) {
	t.Helper()
	tag, err := h.pool.Exec(t.Context(), `UPDATE work_items SET lease_expires_at=now()-interval '1 second'
		WHERE session_id=$1 AND kind='mcp_exec' AND state='queued' AND lease_expires_at IS NOT NULL`, h.sid.String())
	if err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("failed to expire the claim: %v %v", tag, err)
	}
}

func TestMCPLookupOutageIsBoundedAcrossExecutors(t *testing.T) {
	for _, tc := range []struct {
		name          string
		call, recover bool
	}{
		{"discovery", false, false}, {"call", true, false},
		{"discovery recovery", false, true}, {"call recovery", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := mcpHarness(t)
			url, seen := serveRequiringBearer(t, "only-for-local-server", mcptest.Tool{Name: "ask", Blocks: []mcptest.Block{{Type: "text", Text: "ok"}}})
			h.attachVaultWithMCPCredential(t, url, "only-for-local-server")
			var id string
			if tc.call {
				h.declareListedMCPServers(t, [2]string{"docs", url})
				id = h.appendMCPToolUse(t, "docs", "ask", `{}`)
			} else {
				h.declareMCPServers(t, [2]string{"docs", url})
			}
			h.enqueueMCP(t)
			if _, err := h.pool.Exec(t.Context(), `ALTER TABLE vault_credentials RENAME TO unavailable_during_test`); err != nil {
				t.Fatal(err)
			}
			for attempt := 1; attempt < 3; attempt++ {
				if err := h.runMCPAttempt(t); err == nil || !strings.Contains(err.Error(), "mcp credential") {
					t.Fatalf("attempt %d: %v", attempt, err)
				}
				if len(h.sessionErrors(t)) != 0 || len(h.mcpResults(t)) != 0 || (!tc.call && len(h.catalog(t)) != 0) || h.liveOf(t, queue.ModelTurn) != 0 {
					t.Fatalf("settled early on attempt %d", attempt)
				}
				h.checkLookupDelay(t, attempt)
				h.expireMCPAttempt(t)
			}
			if tc.recover {
				if _, err := h.pool.Exec(t.Context(), `ALTER TABLE unavailable_during_test RENAME TO vault_credentials`); err != nil {
					t.Fatal(err)
				}
			}
			if err := h.runMCPAttempt(t); err != nil {
				t.Fatalf("the third attempt must settle: %v", err)
			}
			if h.liveOf(t, queue.MCPExec) != 0 || h.liveOf(t, queue.ModelTurn) != 1 {
				t.Fatal("the suspended turn did not resume exactly once")
			}
			if _, reached := seen(); reached != tc.recover {
				t.Fatalf("reached=%v, recovered=%v", reached, tc.recover)
			}
			if tc.call {
				results := h.mcpResults(t)
				if len(results) != 1 || results[0]["mcp_tool_use_id"] != id || (results[0]["is_error"] == true) == tc.recover {
					t.Fatalf("answers: %+v", results)
				}
			} else if row := h.catalog(t)["docs"]; tc.recover && row.status != "ready" || !tc.recover && (row.status != "failed" || !strings.Contains(row.reason, "unavailable")) {
				t.Fatalf("catalog: %+v", row)
			}
			if tc.recover {
				if len(h.sessionErrors(t)) != 0 {
					t.Fatal("transient outage announced")
				}
				return
			}
			if got := mcpErrorType(t, h); got != "mcp_connection_failed_error" {
				t.Fatalf("error type: %s", got)
			}
			body := string(h.sessionErrors(t)[0].Body)
			if !strings.Contains(body, "unavailable") || strings.Contains(body, "vault_credentials") || strings.Contains(body, "only-for-local-server") {
				t.Fatalf("session error: %s", body)
			}
		})
	}
}

const lookupThreadAgent = `{"type":"agent","id":"agent_worker","version":1,"name":"worker","model":{"id":"fixture-model"},"system":"","description":"","tools":[],"skills":[],"mcp_servers":[{"type":"url","name":"down","url":"http://127.0.0.1:1/mcp"}]}`

// Both threads suspend on one discovery item. A failed pass owes each
// affected thread its own incident. Existing good listings stay available.
func TestMCPLookupOutageAnnouncesEachWaitingThread(t *testing.T) {
	h := mcpHarness(t)
	const url = "http://127.0.0.1:1/mcp"
	h.attachVaultWithMCPCredential(t, url, "unused")
	h.declareListedMCPServers(t, [2]string{"ready", "http://127.0.0.1:2/mcp"})
	a := pgtest.NewChildThreadWithAgent(t, h.pool, h.sid, lookupThreadAgent)
	b := pgtest.NewChildThreadWithAgent(t, h.pool, h.sid, lookupThreadAgent)
	h.setThread(t, a, "running", "")
	h.setThread(t, b, "running", "")
	h.enqueueMCP(t)
	h.breakTheCredentialQuery(t)
	for range 2 {
		if err := h.runMCPAttempt(t); err == nil {
			t.Fatal("expected a retry")
		}
		h.expireMCPAttempt(t)
	}
	if err := h.runMCPAttempt(t); err != nil {
		t.Fatal(err)
	}
	told := map[string]int{}
	for _, ev := range h.sessionErrors(t) {
		told[ev.ThreadID.String()]++
	}
	if told[a.String()] != 1 || told[b.String()] != 1 || len(told) != 2 {
		t.Fatalf("announcements: %v", told)
	}
	for _, tid := range []domain.ID{a, b} {
		if row := h.threadCatalog(t, tid)["down"]; row.reason != mcpLookupUnavailable {
			t.Fatalf("thread %s: %+v", tid, row)
		}
	}
	if got := h.catalog(t)["ready"]; got.status != "ready" {
		t.Fatalf("unaffected listing: %+v", got)
	}
}

func TestMCPLookupBudgetDoesNotFollowADifferentCall(t *testing.T) {
	h := mcpHarness(t)
	const url = "http://127.0.0.1:1/mcp"
	h.attachVaultWithMCPCredential(t, url, "unused")
	h.declareMCPServers(t, [2]string{"docs", url})
	h.enqueueMCP(t)
	h.breakTheCredentialQuery(t)
	for range 2 {
		if err := h.runMCPAttempt(t); err == nil {
			t.Fatal("expected a discovery retry")
		}
		h.expireMCPAttempt(t)
	}
	// A runnable call appears before the next attempt. Priority switches
	// from discovery to this call, whose own first failure is retryable.
	h.listMCPServer(t, "docs", url)
	first := h.appendMCPToolUse(t, "docs", "ask", `{}`)
	second := h.appendMCPToolUse(t, "docs", "ask", `{}`)
	for n, id := range []string{first, second} {
		// The second lookup has already been attempted in the pass that
		// settled the first call. Committing that result must keep its count.
		if n == 1 {
			h.expireMCPAttempt(t)
		}
		for range 2 - n {
			if err := h.runMCPAttempt(t); err == nil {
				t.Fatalf("expected call %d to get a fresh lookup budget", n)
			}
			if len(h.mcpResults(t)) != n {
				t.Fatal("changed the completed prefix")
			}
			h.expireMCPAttempt(t)
		}
		if err := h.runMCPAttempt(t); err != nil {
			t.Fatal(err)
		}
		results := h.mcpResults(t)
		if len(results) != n+1 || results[n]["mcp_tool_use_id"] != id || results[n]["is_error"] != true {
			t.Fatalf("results: %v", results)
		}
	}
}

// The pass clock can run out while resolving a credential, before a socket
// is even opened. The remaining threads still need rows, and a wakeup.
func TestMCPLookupPassDeadlineSettlesRemainingThreads(t *testing.T) {
	h := mcpHarnessWith(t, Config{MCPPassTimeout: 250 * time.Millisecond})
	const url = "http://127.0.0.1:1/mcp"
	h.attachVaultWithMCPCredential(t, url, "unused")
	h.declareMCPServers(t, [2]string{"docs", url})
	tid := pgtest.NewChildThreadWithAgent(t, h.pool, h.sid, lookupThreadAgent)
	h.setThread(t, tid, "running", "")
	h.enqueueMCP(t)

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	tx, err := h.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(t.Context()) }()
	if _, err := tx.Exec(ctx, "LOCK TABLE vault_credentials IN ACCESS EXCLUSIVE MODE"); err != nil {
		t.Fatal(err)
	}
	if worked, err := h.exec.step(ctx); !worked || err != nil {
		t.Fatalf("deadline: worked=%v err=%v", worked, err)
	}
	var count int
	err = h.pool.QueryRow(ctx, `SELECT count(*) FROM mcp_catalogs WHERE session_id=$1 AND status='failed' AND error=$2`, h.sid.String(), passRanOutOfTime).Scan(&count)
	if err != nil || count != 2 || h.liveOf(t, queue.MCPExec) != 0 || h.liveOf(t, queue.ModelTurn) != 2 || len(h.sessionErrors(t)) != 0 {
		t.Fatalf("pass deadline should wake both threads without blaming the endpoints: %d rows, err=%v, wakes=%d", count, err, h.liveOf(t, queue.ModelTurn))
	}
}

// A catalog read held by another transaction must finish on the pass
// deadline, without waiting for the caller or the stall watchdog.
func TestMCPLookupPassDeadlineBoundsCatalog(t *testing.T) {
	h := mcpHarnessWith(t, Config{MCPPassTimeout: 250 * time.Millisecond})
	h.declareMCPServers(t, [2]string{"docs", "http://127.0.0.1:1/mcp"})
	h.enqueueMCP(t)
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	tx, err := h.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(t.Context()) }()
	if _, err := tx.Exec(ctx, "LOCK TABLE mcp_catalogs IN ACCESS EXCLUSIVE MODE"); err != nil {
		t.Fatal(err)
	}
	item, err := h.queue.Claim(ctx, queue.MCPExec, time.Minute)
	if err != nil || item == nil {
		t.Fatalf("claim: %v %v", item, err)
	}
	err = h.exec.processMCP(workspace.WithID(ctx, item.WorkspaceID), item)
	if ctx.Err() != nil || !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "read mcp catalog") {
		t.Fatalf("catalog deadline: %v, caller: %v", err, ctx.Err())
	}
	if h.liveOf(t, queue.MCPExec) != 1 || h.liveOf(t, queue.ModelTurn) != 0 || len(h.sessionErrors(t)) != 0 {
		t.Fatal("failed catalog read settled discovery or reported an endpoint error")
	}
}

// A confirmation can put an older use in front of a call that is
// already on its last attempt. Neither that use's lookup failure nor
// an ordinary pass boundary may give the original call more attempts.
func TestMCPLookupOlderApproval(t *testing.T) {
	for _, earlier := range []string{"lookup outage", "ordinary requeue"} {
		t.Run(earlier, func(t *testing.T) {
			h := mcpHarness(t)
			url := serveInterceptingCalls(t, mcptest.Tool{Name: "ask", Blocks: []mcptest.Block{{Type: "text", Text: "ok"}}}, func() {
				if _, err := h.pool.Exec(t.Context(), "ALTER TABLE vault_credentials RENAME TO unavailable_during_test"); err != nil {
					t.Error(err)
				}
			})
			h.attachVaultWithMCPCredential(t, url, "unused")
			h.declareListedMCPServers(t, [2]string{"down", url})
			child := h.lookupChild(t, url)
			use := h.appendOn(t, child, domain.EventAgentMCPToolUse, withPerm(`{"name":"ask","mcp_server_name":"down","input":{}}`, "ask"))
			h.setThread(t, child, "idle", `{"type":"requires_action","event_ids":["`+use.String()+`"]}`)
			primary := h.appendMCPToolUse(t, "down", "ask", `{}`)
			h.enqueueMCP(t)
			if _, err := h.pool.Exec(t.Context(), "ALTER TABLE vault_credentials RENAME TO unavailable_during_test"); err != nil {
				t.Fatal(err)
			}
			h.failLookupTwice(t, primary)
			h.sendLookupEvent(t, `{"type":"user.tool_confirmation","result":"allow","tool_use_id":"`+use.String()+`"}`)
			if earlier == "lookup outage" {
				h.failLookupTwice(t, use.String())
			} else {
				if _, err := h.pool.Exec(t.Context(), "ALTER TABLE unavailable_during_test RENAME TO vault_credentials"); err != nil {
					t.Fatal(err)
				}
				h.exec.cfg.MCPPassTimeout = time.Nanosecond
				h.stepOnce(t)
				if got := h.mcpResults(t); len(got) != 1 || got[0]["mcp_tool_use_id"] != use.String() || got[0]["is_error"] == true {
					t.Fatalf("earlier answer: %v", got)
				}
			}
			if err := h.runMCPAttempt(t); err != nil {
				t.Fatalf("last attempt: %v", err)
			}
			got := h.mcpResults(t)
			if len(got) != 2 || got[0]["mcp_tool_use_id"] != use.String() || got[1]["mcp_tool_use_id"] != primary || got[1]["is_error"] != true || h.liveOf(t, queue.MCPExec) != 0 {
				t.Fatalf("expected two answers without another retry, got %v", got)
			}
		})
	}
}

// A ready sibling can start a call while the primary is waiting for
// discovery. The third discovery attempt is still the last one.
func TestMCPLookupDiscoverySurvivesSibling(t *testing.T) {
	for _, outcome := range []string{"interrupt", "settle"} {
		t.Run(outcome, func(t *testing.T) {
			h := mcpHarness(t)
			const url = "http://127.0.0.1:1/mcp"
			h.attachVaultWithMCPCredential(t, url, "unused")
			h.declareMCPServers(t, [2]string{"docs", url})
			child := h.lookupChild(t, url)
			h.setThread(t, child, "running", "")
			h.enqueueMCP(t)
			h.breakTheCredentialQuery(t)
			h.failLookupTwice(t, discoveryLookup)
			use := h.appendOn(t, child, domain.EventAgentMCPToolUse, withPerm(`{"name":"ask","mcp_server_name":"down","input":{}}`, "allow"))
			h.failLookupTwice(t, use.String())
			if outcome == "interrupt" {
				h.sendLookupEvent(t, `{"type":"user.interrupt","session_thread_id":"`+child.String()+`"}`)
			} else if err := h.runMCPAttempt(t); err != nil {
				t.Fatalf("settle sibling: %v", err)
			}
			if err := h.runMCPAttempt(t); err != nil {
				t.Fatalf("last discovery attempt: %v", err)
			}
			if row := h.catalog(t)["docs"]; row.status != "failed" || h.liveOf(t, queue.MCPExec) != 0 {
				t.Fatalf("discovery did not settle: %+v", row)
			}
		})
	}
}

func (h *harness) lookupChild(t *testing.T, url string) domain.ID {
	t.Helper()
	child := pgtest.NewChildThreadWithAgent(t, h.pool, h.sid, strings.ReplaceAll(lookupThreadAgent, "http://127.0.0.1:1/mcp", url))
	if _, err := h.pool.Exec(t.Context(), `INSERT INTO mcp_catalogs (session_id,thread_id,server_name,url,status) VALUES ($1,$2,'down',$3,'ready')`, h.sid, child, url); err != nil {
		t.Fatal(err)
	}
	return child
}

func (h *harness) failLookupTwice(t *testing.T, operation string) {
	t.Helper()
	for attempt := 1; attempt <= 2; attempt++ {
		var fault *mcpLookupFault
		if err := h.runMCPAttempt(t); !errors.As(err, &fault) || fault.operation != operation {
			t.Fatalf("lookup %s: %v", operation, err)
		}
		h.checkLookupDelay(t, attempt)
		h.expireMCPAttempt(t)
	}
}

func (h *harness) sendLookupEvent(t *testing.T, event string) {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/sessions/"+h.sid.String()+"/events", strings.NewReader(`{"events":[`+event+`]}`))
	req.Header.Set("x-api-key", apitest.OwnedKey(t, h.pool))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	api.NewHandler(h.pool, h.blobs, h.cipher, nil).ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("send event: %d %s", rec.Code, rec.Body.String())
	}
}

func (h *harness) checkLookupDelay(t *testing.T, attempt int) {
	t.Helper()
	var stamp, next time.Time
	if err := h.pool.QueryRow(t.Context(), `SELECT updated_at,lease_expires_at FROM work_items
   WHERE session_id=$1 AND kind='mcp_exec' AND state='queued'`, h.sid).Scan(&stamp, &next); err != nil {
		t.Fatal(err)
	}
	if want := time.Duration(2*attempt) * time.Second; next.Sub(stamp) != want {
		t.Fatalf("lookup %d scheduled after %v, want %v", attempt, next.Sub(stamp), want)
	}
}

func TestMCPLookupRedirectStartsFreshDiscovery(t *testing.T) {
	h := mcpHarness(t)
	const url = "http://127.0.0.1:1/mcp"
	h.attachVaultWithMCPCredential(t, url, "unused")
	h.declareMCPServers(t, [2]string{"down", url})
	// The session-keyed item stays live for this sibling during a primary redirect.
	child := pgtest.NewChildThreadWithAgent(t, h.pool, h.sid, lookupThreadAgent)
	h.setThread(t, child, "running", "")
	h.enqueueMCP(t)
	h.breakTheCredentialQuery(t)
	h.failLookupTwice(t, discoveryLookup)
	primary := domain.PrimaryThreadID(h.sid)
	h.sendLookupEvent(t, `{"type":"user.interrupt","session_thread_id":"`+primary.String()+`"},{"type":"user.message","content":[{"type":"text","text":"Try again."}]}`)
	var generation int
	if err := h.pool.QueryRow(t.Context(), "SELECT mcp_discovery_generation FROM session_threads WHERE id=$1", primary).Scan(&generation); err != nil || generation == 0 || h.liveOf(t, queue.MCPExec) != 1 {
		t.Fatalf("redirect: generation %d, %v", generation, err)
	}
	h.failLookupTwice(t, discoveryLookup)
	if err := h.runMCPAttempt(t); err != nil {
		t.Fatal(err)
	}
	if h.catalog(t)["down"].status != "failed" || h.threadCatalog(t, child)["down"].status != "failed" ||
		len(h.sessionErrors(t)) != 2 || h.liveOf(t, queue.MCPExec) != 0 {
		t.Fatal("new work cycle did not settle once")
	}
}

func TestMCPLookupWatchdog(t *testing.T) {
	for _, mode := range []string{"discovery", "call"} {
		t.Run(mode, func(t *testing.T) {
			h := mcpHarnessWith(t, Config{StallTimeout: 250 * time.Millisecond, MCPPassTimeout: 8 * time.Second, LeaseTTL: time.Minute})
			url, seen := serveRequiringBearer(t, "local", mcptest.Tool{Name: "ask", Result: "reply"})
			h.attachVaultWithMCPCredential(t, url, "local")
			h.declareMCPServers(t, [2]string{"down", url})
			if mode == "call" {
				h.listMCPServer(t, "down", url)
				h.appendMCPToolUse(t, "down", "ask", `{}`)
			}
			h.enqueueMCP(t)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			tx, err := h.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(t.Context())
			if _, err := tx.Exec(ctx, "LOCK TABLE vault_credentials IN ACCESS EXCLUSIVE MODE"); err != nil {
				t.Fatal(err)
			}
			for n := 1; n <= 3; n++ {
				item, err := h.queue.Claim(ctx, queue.MCPExec, time.Minute)
				if err != nil || item == nil {
					t.Fatalf("claim %d: %v %v", n, item, err)
				}
				err = h.exec.processMCP(workspace.WithID(ctx, item.WorkspaceID), item)
				if !errors.Is(err, queue.ErrWorkStalled) || ctx.Err() != nil {
					t.Fatalf("watchdog %d: %v caller: %v", n, err, ctx.Err())
				}
				if n < 3 {
					h.checkLookupDelay(t, n)
					h.expireMCPAttempt(t)
				}
			}
			if _, sent := seen(); sent || h.liveOf(t, queue.MCPExec) != 0 || h.liveOf(t, queue.ModelTurn) != 1 || len(h.sessionErrors(t)) != 1 {
				t.Fatalf("sent=%v errors=%v", sent, h.sessionErrors(t))
			}
			if mode == "discovery" && h.catalog(t)["down"].reason != mcpLookupUnavailable {
				t.Fatal("missing lookup failure")
			}
			if mode == "call" {
				if got := h.mcpResults(t); len(got) != 1 || got[0]["is_error"] != true || !strings.Contains(blocksOf(t, got[0])[0]["text"].(string), "was not called") {
					t.Fatalf("result %v", got)
				}
			}
		})
	}
}

// Run a claim until the lookup blocks on tx, change the session, then
// let the lookup finish before the executor can settle.
func (h *harness) blockedLookup(t *testing.T, ctx context.Context, tx pgx.Tx, change func()) error {
	t.Helper()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	pid := int(tx.Conn().PgConn().PID())
	item, err := h.queue.Claim(ctx, queue.MCPExec, time.Minute)
	if err != nil || item == nil {
		t.Fatalf("claim %v %v", item, err)
	}
	done := make(chan error, 1)
	stopped := make(chan struct{})
	go func() { defer close(stopped); done <- h.exec.processMCP(workspace.WithID(ctx, item.WorkspaceID), item) }()
	defer func() { cancel(); <-stopped }()
	for {
		var blocked bool
		if err := h.pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE $1=ANY(pg_blocking_pids(pid)))`, pid).Scan(&blocked); err != nil {
			t.Fatal(err)
		}
		if blocked {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("not blocked: %v", err)
		case <-time.After(10 * time.Millisecond):
		}
	}
	change()
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	return <-done
}

// A thread-scoped interrupt can answer the failed use between the last
// watcher tick and the session lock. Another thread is ready immediately.
func TestMCPLookupInterruptedUseDoesNotDelaySibling(t *testing.T) {
	for _, tc := range []struct {
		name    string
		prefix  bool
		answers int
	}{
		{"first", false, 1}, {"after prefix", true, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := mcpHarnessWith(t, Config{LeaseTTL: time.Minute})
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			tx, err := h.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(t.Context())
			block := func() {
				if _, err := tx.Exec(ctx, "ALTER TABLE vault_credentials RENAME TO unavailable_during_test"); err != nil {
					t.Error(err)
				}
			}
			url := serveInterceptingCalls(t, mcptest.Tool{Name: "ask", Result: "ok"}, block)
			h.attachVaultWithMCPCredential(t, url, "local")
			h.declareListedMCPServers(t, [2]string{"down", url})
			child := h.lookupChild(t, url)
			h.setThread(t, child, "running", "")
			if tc.prefix {
				h.appendMCPToolUse(t, "down", "ask", `{}`)
			} else {
				block()
			}
			use := h.appendOn(t, child, domain.EventAgentMCPToolUse, withPerm(`{"name":"ask","mcp_server_name":"down","input":{}}`, "allow"))
			h.appendMCPToolUse(t, "down", "ask", `{}`)
			h.enqueueMCP(t)
			err = h.blockedLookup(t, ctx, tx, func() {
				h.sendLookupEvent(t, `{"type":"user.interrupt","session_thread_id":"`+child.String()+`"}`)
			})
			if err != nil {
				var f *mcpLookupFault
				if !errors.As(err, &f) || f.operation != use.String() {
					t.Fatal(err)
				}
			}
			next, err := h.queue.Claim(ctx, queue.MCPExec, time.Minute)
			if err != nil || next == nil || len(next.MCPLookup) != 0 {
				t.Fatalf("sibling was delayed: %v %v", next, err)
			}
			if got := h.mcpResults(t); len(got) != tc.answers {
				t.Fatalf("lost answers: %v", got)
			}
		})
	}
}

func TestMCPLookupChildWakeKeepsPrimaryBudget(t *testing.T) {
	h := mcpHarness(t)
	const url = "http://127.0.0.1:1/mcp"
	h.attachVaultWithMCPCredential(t, url, "unused")
	h.declareMCPServers(t, [2]string{"down", url})
	child := pgtest.NewChildThreadWithAgent(t, h.pool, h.sid, lookupThreadAgent)
	h.setThread(t, child, "running", "")
	h.enqueueMCP(t)
	h.breakTheCredentialQuery(t)
	h.failLookupTwice(t, discoveryLookup)
	// A child awaiting the user's next message restarts only its own cycle.
	h.setThread(t, child, "idle", `{"type":"end_turn"}`)
	if _, err := h.pool.Exec(t.Context(), "UPDATE session_threads SET awaiting_tool_message=true WHERE id=$1", child.String()); err != nil {
		t.Fatal(err)
	}
	h.sendLookupEvent(t, `{"type":"user.message","session_thread_id":"`+child.String()+`","content":[{"type":"text","text":"Try again."}]}`)
	if err := h.runMCPAttempt(t); err != nil {
		t.Fatal(err)
	}
	if events := h.sessionErrors(t); len(events) != 1 || events[0].ThreadID == child || h.liveOf(t, queue.MCPExec) != 1 {
		t.Fatalf("only the primary should have spent three attempts: %v", events)
	}
	h.failLookupTwice(t, discoveryLookup)
	if err := h.runMCPAttempt(t); err != nil {
		t.Fatal(err)
	}
	if events := h.sessionErrors(t); len(events) != 2 || events[1].ThreadID != child || h.liveOf(t, queue.MCPExec) != 0 {
		t.Fatalf("the child must settle separately: %v", events)
	}
}

// Keep the original test data across a temporary lookup outage.
func (h *harness) setLookupAvailable(t *testing.T, available bool) {
	t.Helper()
	query := "ALTER TABLE vault_credentials RENAME TO unavailable_during_test"
	if available {
		query = "ALTER TABLE unavailable_during_test RENAME TO vault_credentials"
	}
	if _, err := h.pool.Exec(t.Context(), query); err != nil {
		t.Fatal(err)
	}
}

func TestMCPLookupInterruptDuringBackoff(t *testing.T) {
	for _, tc := range []struct {
		name      string
		attempts  int
		unrelated bool
	}{
		{"first", 1, false}, {"second", 2, false}, {"unrelated", 2, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := mcpHarness(t)
			url, seen := serveRequiringBearer(t, "local", mcptest.Tool{Name: "ask", Result: "done"})
			h.attachVaultWithMCPCredential(t, url, "local")
			h.declareListedMCPServers(t, [2]string{"down", url})
			child := h.lookupChild(t, url)
			h.setThread(t, child, "running", "")
			if tc.unrelated {
				h.appendMCPToolUse(t, "down", "ask", `{}`)
			}
			id := h.appendOn(t, child, domain.EventAgentMCPToolUse, withPerm(`{"name":"ask","mcp_server_name":"down","input":{}}`, "allow"))
			if !tc.unrelated {
				h.appendMCPToolUse(t, "down", "ask", `{}`)
			}
			h.enqueueMCP(t)
			h.setLookupAvailable(t, false)
			for i := 1; i <= tc.attempts; i++ {
				var fault *mcpLookupFault
				if err := h.runMCPAttempt(t); !errors.As(err, &fault) || (fault.operation == id.String()) == tc.unrelated {
					t.Fatalf("attempt %d: %v", i, err)
				}
				h.checkLookupDelay(t, i)
				if i < tc.attempts {
					h.expireMCPAttempt(t)
				}
			}
			h.sendLookupEvent(t, `{"type":"user.interrupt","session_thread_id":"`+child.String()+`"}`)
			if tc.unrelated {
				// The primary's own backoff is still in force.
				h.checkLookupDelay(t, tc.attempts)
				h.expireMCPAttempt(t)
			}
			h.setLookupAvailable(t, true)
			if err := h.runMCPAttempt(t); err != nil {
				t.Fatal(err)
			}
			got := h.mcpResults(t)
			if _, sent := seen(); !sent || len(got) != 2 || got[0]["mcp_tool_use_id"] != id.String() || got[0]["is_error"] != true || got[1]["is_error"] == true || h.liveOf(t, queue.MCPExec) != 0 {
				t.Fatalf("sent=%v results=%v", sent, got)
			}
		})
	}
}

// Discovery finishes its third attempt while a child adds work to the same
// item. Even if that work disappears before the next claim, the failed
// listing cannot get a fourth attempt in the same generation.
func TestMCPLookupCompletedDiscoveryStaysSettled(t *testing.T) {
	h := mcpHarnessWith(t, Config{LeaseTTL: time.Minute})
	url, seen := serveRequiringBearer(t, "local", mcptest.Tool{Name: "ask", Result: "done"})
	h.attachVaultWithMCPCredential(t, url, "local")
	h.declareMCPServers(t, [2]string{"down", url})
	child := h.lookupChild(t, url)
	h.setThread(t, child, "running", "")
	h.enqueueMCP(t)
	h.setLookupAvailable(t, false)
	h.failLookupTwice(t, discoveryLookup)
	h.setLookupAvailable(t, true)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	tx, err := h.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(t.Context())
	if _, err := tx.Exec(ctx, "ALTER TABLE vault_credentials RENAME TO unavailable_during_test"); err != nil {
		t.Fatal(err)
	}
	if err := h.blockedLookup(t, ctx, tx, func() {
		h.appendOn(t, child, domain.EventAgentMCPToolUse, withPerm(`{"name":"ask","mcp_server_name":"down","input":{}}`, "allow"))
	}); err != nil {
		t.Fatal(err)
	}
	if h.liveOf(t, queue.MCPExec) != 1 {
		t.Fatal("missing pending sibling")
	}
	assertListings := func() {
		t.Helper()
		primary := h.catalog(t)["down"]
		ready := h.threadCatalog(t, child)["down"]
		if primary.reason != mcpLookupUnavailable || ready.status != "ready" {
			t.Fatalf("primary=%+v child=%+v", primary, ready)
		}
	}
	assertListings()
	h.sendLookupEvent(t, `{"type":"user.interrupt","session_thread_id":"`+child.String()+`"}`)
	h.setLookupAvailable(t, true)
	if err := h.runMCPAttempt(t); err != nil {
		t.Fatal(err)
	}
	assertListings()
	if _, sent := seen(); sent || len(h.sessionErrors(t)) != 1 || h.liveOf(t, queue.MCPExec) != 0 {
		t.Fatalf("settled discovery ran again: contacted=%v", sent)
	}
}
