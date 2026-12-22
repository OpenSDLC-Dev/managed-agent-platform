package api_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/pgtest"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/queue"
)

type workerLease struct {
	s                 *tserver
	env, sid, key, id string
}

func dispatchFixture(t *testing.T) workerLease {
	t.Helper()
	s := newTestServer(t)
	env, sid, key := selfHostedWorker(t, s, "dispatch")
	return workerLease{s: s, env: env, sid: sid, key: key}
}

func (l *workerLease) reserve(t *testing.T) {
	t.Helper()
	l.id = l.s.enqueueAndPoll(t, l.env, l.sid, l.key)
}

func (l workerLease) path() string { return "/v1/environments/" + l.env + "/work/" + l.id }

func (l workerLease) ack(t *testing.T, version string) {
	t.Helper()
	auth := asBearer(l.key)
	if version != "" {
		auth[domain.WorkDispatchHeader] = version
	}
	status, body := readJSON(t, l.s.doRaw(http.MethodPost, l.path()+"/ack", nil, auth))
	if status != 200 || body["id"] != l.id {
		t.Fatalf("ack: %d, %v", status, body)
	}
	wantWorkKeys(t, body)
}

func (l workerLease) start(t *testing.T, id string, want int) {
	t.Helper()
	res, body, raw := l.s.workReq(t, http.MethodPost, l.path()+"/tool-start", l.key, map[string]any{"tool_use_id": id})
	if res.StatusCode != want || want == 200 && (body["tool_use_id"] != id || len(body) != 1) {
		t.Fatalf("start %s: %d %s, want %d", id, res.StatusCode, raw, want)
	}
}

func (l workerLease) expire(t *testing.T) {
	t.Helper()
	tag, err := l.s.pool.Exec(t.Context(), `UPDATE work_items SET lease_expires_at=clock_timestamp()-interval '1 second',
    stop_requested_at=CASE WHEN state='stopping' THEN clock_timestamp()-interval '2 minutes' ELSE stop_requested_at END WHERE id=$1`, l.id)
	if err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("expire: %v %v", tag, err)
	}
}

func (l workerLease) pollResponse(t *testing.T) (*http.Response, string) {
	t.Helper()
	// A test may hold the very lock that the poll must skip.
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	res, err := l.s.roundTrip(ctx, http.MethodGet, "/v1/environments/"+l.env+"/work/poll", nil, asBearer(l.key))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	return res, string(raw)
}

func (l workerLease) poll(t *testing.T, wantSession string) string {
	t.Helper()
	res, raw := l.pollResponse(t)
	if res.StatusCode != 200 {
		t.Fatalf("poll: %d %s", res.StatusCode, raw)
	}
	if wantSession == "" {
		if strings.TrimSpace(raw) != "null" {
			t.Fatalf("unexpected reissue: %s", raw)
		}
		return ""
	}
	var item struct {
		ID   string
		Data struct{ ID string }
	}
	if err := json.Unmarshal([]byte(raw), &item); err != nil || item.ID == "" || item.ID == l.id || item.Data.ID != wantSession ||
		res.Header.Get(domain.WorkDispatchHeader) != domain.WorkDispatchVersion || strings.Contains(raw, "dispatch_work_id") {
		t.Fatalf("replacement: %s (%v)", raw, err)
	}
	return item.ID
}

func (l workerLease) add(t *testing.T, payload string) string {
	t.Helper()
	return appendOn(t, l.s, l.sid, "", false, domain.EventAgentToolUse, payload)
}

func (l workerLease) checkLost(t *testing.T, id string) {
	t.Helper()
	var body string
	if err := l.s.pool.QueryRow(t.Context(), `SELECT payload::text FROM events WHERE session_id=$1 AND type='user.tool_result'
         AND payload->>'tool_use_id'=$2 AND payload->>'is_error'='true'`, l.sid, id).Scan(&body); err != nil ||
		!strings.Contains(body, "unknown") || countEventType(t, l.s, l.sid, "session.error") != 1 {
		t.Fatalf("lost call %s: %s, %v", id, body, err)
	}
}

func workerAnswer(id string) map[string]any {
	return map[string]any{"type": "user.tool_result", "tool_use_id": id, "content": []any{map[string]any{"type": "text", "text": "confirmed"}}}
}

func TestWorkerDispatchLostStockClaim(t *testing.T) {
	for _, mode := range []string{"starting", "active", "force", "wind-down", "unrecognized-version"} {
		t.Run(mode, func(t *testing.T) {
			l := dispatchFixture(t)
			first := l.add(t, allowBashCall)
			use := l.add(t, strings.Replace(allowBashCall, "bash", "edit", 1))
			l.reserve(t)
			version := ""
			if mode == "unrecognized-version" {
				version = "future"
			}
			l.ack(t, version)
			l.ack(t, domain.WorkDispatchVersion) // Retrying ack cannot retroactively opt in.
			l.start(t, use, 409)
			if mode == "active" {
				if res, _, raw := l.s.workReq(t, http.MethodPost, l.path()+"/heartbeat?expected_last_heartbeat=NO_HEARTBEAT", l.key, nil); res.StatusCode != 200 {
					t.Fatalf("claim: %d %s", res.StatusCode, raw)
				}
			}
			sendEventsAs(t, l.s, asBearer(l.key), l.sid, workerAnswer(first))
			pgtest.SetSessionStatus(t, l.s.pool, domain.ID(l.sid), "running")
			collect := collectMetrics(t)
			before := statusCounts(t, collect())
			if mode == "force" || mode == "wind-down" {
				wantStopped(t, l.s, l.path(), l.key, map[string]any{"force": mode == "force"})
			}
			if mode != "force" {
				l.expire(t)
			}
			l.poll(t, "")
			l.poll(t, "")
			l.checkLost(t, use)
			wantStatusDeltas(t, before, statusCounts(t, collect()), map[string]int64{"idle": 1})
			if l.s.liveWork(l.sid, queue.ToolExec) != 0 || l.s.liveWork(l.sid, queue.ModelTurn) != 0 || l.s.sessionStatus(l.sid) != "idle" || countEventType(t, l.s, l.sid, "user.tool_result") != 2 {
				t.Fatalf("unexpected recovery: %v", l.s.eventTypes(l.sid))
			}
			sendIsANoOp(t, l.s, asBearer(l.key), l.sid, workerAnswer(use))
			sendEvents(t, l.s, l.sid, userMessage("I checked the file."))
			if l.s.liveWork(l.sid, queue.ModelTurn) != 1 || l.s.liveWork(l.sid, queue.ToolExec) != 0 {
				t.Fatal("a new message should schedule only a model turn")
			}
		})
	}
}

func TestWorkerDispatchNoEffectCanBeReissued(t *testing.T) {
	for _, mode := range []string{"no-ack", "no-start", "read"} {
		t.Run(mode, func(t *testing.T) {
			l := dispatchFixture(t)
			payload := allowBashCall
			if mode == "read" {
				payload = retryableReadCall
			}
			use := l.add(t, payload)
			l.reserve(t)
			l.start(t, use, 409)
			switch mode {
			case "no-start":
				l.ack(t, domain.WorkDispatchVersion)
			case "read":
				l.ack(t, "")
			}
			l.expire(t)
			l.start(t, use, 409)
			newID := l.poll(t, l.sid)
			l.start(t, use, 404)
			if countEventType(t, l.s, l.sid, "session.error") != 0 || countEventType(t, l.s, l.sid, "user.tool_result") != 0 {
				t.Fatal("paused an unstarted call or a read")
			}
			l.id = newID
			l.ack(t, "")
			l.start(t, use, 409)
			if mode == "no-start" {
				// The fresh lease did not inherit the previous dispatch mode.
				l.expire(t)
				l.poll(t, "")
				l.checkLost(t, use)
			}
		})
	}
}

func TestWorkerDispatchOnlyStartedThreadPauses(t *testing.T) {
	l := dispatchFixture(t)
	a := insertChild(t, l.s, l.sid, "running")
	b := insertChild(t, l.s, l.sid, "running")
	add := func(thread, payload string) string {
		return appendOn(t, l.s, l.sid, domain.ID(thread), true, domain.EventAgentToolUse, payload)
	}
	lost := add(a, allowBashCall)
	tail := add(a, allowBashCall)
	other := add(b, strings.Replace(allowBashCall, "bash", "write", 1))
	gated := l.add(t, askBashCall)
	l.reserve(t)
	l.ack(t, domain.WorkDispatchVersion)
	l.ack(t, "")
	l.start(t, "invalid", 400)
	l.start(t, domain.NewID(domain.PrefixEvent).String(), 409)
	if res, _, _ := l.s.workReq(t, http.MethodPost, l.path()+"/tool-start", l.key, map[string]any{"tool_use_id": lost, "unexpected": true}); res.StatusCode != 400 {
		t.Fatalf("extra field: %d", res.StatusCode)
	}
	l.start(t, gated, 409)
	l.start(t, lost, 200)
	l.start(t, lost, 409)
	l.expire(t)
	next := l.poll(t, l.sid)
	l.checkLost(t, lost)
	if l.s.threadStatus(t, a) != "idle" || l.s.threadStatus(t, b) != "running" || countEventType(t, l.s, l.sid, "user.tool_result") != 2 {
		t.Fatalf("unexpected sibling state: %v", l.s.eventTypes(l.sid))
	}
	var text string
	if err := l.s.pool.QueryRow(t.Context(), `SELECT payload::text FROM events WHERE session_id=$1 AND type='user.tool_result'
        AND payload->>'tool_use_id'=$2`, l.sid, tail).Scan(&text); err != nil || !strings.Contains(text, "another call") {
		t.Fatalf("tail: %q %v", text, err)
	}
	l.id = next
	l.ack(t, domain.WorkDispatchVersion)
	l.start(t, lost, 409)
	l.start(t, tail, 409)
	l.start(t, gated, 409)
	l.start(t, other, 200)
	sendEventsAs(t, l.s, asBearer(l.key), l.sid, workerAnswer(other))
	wantStopped(t, l.s, l.path(), l.key, map[string]any{"force": true})
	if turns := l.s.liveTurns(t, l.sid); len(turns) != 1 || turns[0] != b {
		t.Fatalf("turns: %v", turns)
	}
}

func TestWorkerDispatchConcurrentRecoverySkipsBusySession(t *testing.T) {
	l := dispatchFixture(t)
	lost := l.add(t, allowBashCall)
	l.reserve(t)
	l.ack(t, "")
	l.expire(t)
	sid := pgtest.NewSessionInEnv(t, l.s.pool, domain.ID(l.env))
	if _, err := queue.New(l.s.pool).Enqueue(t.Context(), l.s.pool, domain.ID(l.env), sid, queue.ToolExec); err != nil {
		t.Fatal(err)
	}
	tx, err := l.s.pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(t.Context()) }()
	if _, err := tx.Exec(t.Context(), `SELECT 1 FROM sessions WHERE id=$1 FOR UPDATE`, l.sid); err != nil {
		t.Fatal(err)
	}
	l.poll(t, sid.String())
	if err := tx.Rollback(t.Context()); err != nil {
		t.Fatal(err)
	}
	l.poll(t, "")
	l.checkLost(t, lost)
}

func TestWorkerDispatchPollPassesBusyBacklog(t *testing.T) {
	l := dispatchFixture(t)
	ctx, pool, env := t.Context(), l.s.pool, domain.ID(l.env)
	q := queue.New(pool)
	// Previously a poll repeatedly skipped the same 50 locked sessions.
	const busy = 50
	for range busy {
		sid := pgtest.NewSessionInEnv(t, pool, env)
		if _, err := q.Enqueue(ctx, pool, env, sid, queue.ToolExec); err != nil {
			t.Fatal(err)
		}
	}
	tag, err := pool.Exec(ctx, `UPDATE work_items SET state='starting', acknowledged_at=now()-interval '20 seconds',
        lease_expires_at=now()-interval '10 seconds' WHERE environment_id=$1`, env)
	if err != nil || tag.RowsAffected() != busy {
		t.Fatalf("expire backlog: %v %v", tag, err)
	}
	if _, err := q.Enqueue(ctx, pool, env, domain.ID(l.sid), queue.ToolExec); err != nil {
		t.Fatal(err)
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT 1 FROM sessions WHERE environment_id=$1 AND id<>$2 FOR UPDATE`, env, l.sid); err != nil {
		t.Fatal(err)
	}
	l.poll(t, l.sid)
}

func TestWorkerDispatchWakesParkedCoordinator(t *testing.T) {
	for _, mode := range []string{"expired-stock", "expired-v1", "forced"} {
		t.Run(mode, func(t *testing.T) {
			l := dispatchFixture(t)
			primary := domain.PrimaryThreadID(domain.ID(l.sid)).String()
			setThread(t, l.s, primary, "idle", `{"type":"end_turn"}`)
			child := insertChild(t, l.s, l.sid, "running")
			lost := appendOn(t, l.s, l.sid, domain.ID(child), true, domain.EventAgentToolUse, allowBashCall)
			l.reserve(t)
			if mode == "expired-v1" {
				l.ack(t, domain.WorkDispatchVersion)
				l.start(t, lost, 200)
			} else {
				l.ack(t, "")
			}
			collect := collectMetrics(t)
			before := statusCounts(t, collect())
			if mode == "forced" {
				wantStopped(t, l.s, l.path(), l.key, map[string]any{"force": true})
			} else {
				l.expire(t)
			}
			l.poll(t, "")
			l.checkLost(t, lost)
			wantStatusDeltas(t, before, statusCounts(t, collect()), map[string]int64{"running": 1})
			turns := l.s.liveTurns(t, l.sid)
			if len(turns) != 1 || turns[0] != "" || l.s.threadStatus(t, child) != "idle" || countEventType(t, l.s, l.sid, "agent.thread_message_received") != 1 {
				t.Fatalf("turns=%q events=%v", turns, l.s.eventTypes(l.sid))
			}
		})
	}
}

func TestWorkerDispatchStopStatusCannotRenewAnExpiredLease(t *testing.T) {
	l := dispatchFixture(t)
	l.add(t, allowBashCall)
	l.reserve(t)
	l.ack(t, domain.WorkDispatchVersion)
	l.expire(t)
	path := l.path() + "/stop-status?session_id=" + l.sid
	check := func(want int) {
		t.Helper()
		res, body, raw := l.s.workReq(t, http.MethodGet, path, l.key, nil)
		if res.StatusCode != want || want == 200 && body["stopping"] != false {
			t.Fatalf("expired stop check: %d %s, want %d", res.StatusCode, raw, want)
		}
	}
	check(200)
	l.id = l.poll(t, l.sid)
	l.ack(t, domain.WorkDispatchVersion)
	check(404)
}

func TestWorkerDispatchStopStatus(t *testing.T) {
	for _, version := range []string{"", domain.WorkDispatchVersion} {
		name := "legacy"
		if version != "" {
			name = version
		}
		t.Run(name, func(t *testing.T) {
			l := dispatchFixture(t)
			l.reserve(t)
			read := func(query string, want int, stopping bool) {
				t.Helper()
				res, body, raw := l.s.workReq(t, http.MethodGet, l.path()+"/stop-status"+query, l.key, nil)
				if res.StatusCode != want {
					t.Fatalf("stop status: %d %s, want %d", res.StatusCode, raw, want)
				}
				if res.Header.Get("Cache-Control") != "no-store" {
					t.Fatalf("stop checks must not be cached: %q", res.Header.Get("Cache-Control"))
				}
				if want == 200 && (len(body) != 4 || body["id"] != l.id || body["environment_id"] != l.env || body["session_id"] != l.sid || body["stopping"] != stopping) {
					t.Fatalf("stop response: %s, want only the supplied ids and stopping=%v", raw, stopping)
				}
			}
			q := "?session_id=" + l.sid
			read(q, 404, false)
			l.ack(t, version)
			if version == "" {
				read(q, 404, false)
				return
			}
			read("", 400, false)
			read(q+"&session_id="+l.sid, 400, false)
			read(q+"&session_id=%zz", 400, false)
			read(q+"&extra=unexpected", 400, false)
			read("?session_id="+domain.NewID(domain.PrefixSession).String(), 404, false)
			read(q, 200, false)
			for _, force := range []bool{false, true} {
				res, _, raw := l.s.workReq(t, http.MethodPost, l.path()+"/stop", l.key, map[string]any{"force": force})
				if res.StatusCode != 200 {
					t.Fatalf("stop: %d %s", res.StatusCode, raw)
				}
				read(q, 200, !force)
			}
		})
	}
}
