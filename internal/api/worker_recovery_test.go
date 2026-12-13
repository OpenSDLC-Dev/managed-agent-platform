package api_test

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/events"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/pgtest"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/queue"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/workspace"
)

// A result on the same turn can queue another item while a worker is
// winding down. Its unanswered command still belongs to the first lease.
func TestWorkerDispatchWaitsForWindDown(t *testing.T) {
	for _, mode := range []string{"stock", "negotiated"} {
		t.Run(mode, func(t *testing.T) {
			l := dispatchFixture(t)
			custom := appendOn(t, l.s, l.sid, "", false, domain.EventAgentCustomToolUse, `{"name":"decision","input":{}}`)
			write := l.add(t, allowBashCall)
			pgtest.SetSessionStatus(t, l.s.pool, domain.ID(l.sid), "idle")
			l.reserve(t)
			if mode == "stock" {
				l.ack(t, "")
			} else {
				l.ack(t, domain.WorkDispatchVersion)
				l.start(t, write, 200)
			}
			wantStopped(t, l.s, l.path(), l.key, map[string]any{})
			sendEvents(t, l.s, l.sid, map[string]any{"type": "user.custom_tool_result", "custom_tool_use_id": custom, "content": []any{map[string]any{"type": "text", "text": "ok"}}})
			other := pgtest.NewSessionInEnv(t, l.s.pool, domain.ID(l.env))
			enqueueOn(t, l.s, l.env, other.String())
			l.poll(t, other.String())
			l.poll(t, "")
			if mode == "stock" {
				wantStopped(t, l.s, l.path(), l.key, map[string]any{"force": true})
			} else {
				l.expire(t)
			}
			l.poll(t, "")
			l.checkLost(t, write)
			if l.s.liveWork(l.sid, queue.ToolExec) != 0 || l.s.liveWork(l.sid, queue.ModelTurn) != 0 {
				t.Fatal("wind-down reissued a closed call")
			}
		})
	}
}

func TestWorkerDispatchIsBoundToHandout(t *testing.T) {
	l := dispatchFixture(t)
	lost := l.add(t, allowBashCall)
	l.reserve(t)
	l.ack(t, domain.WorkDispatchVersion)
	l.expire(t)
	// An older replica rotates the ID and acknowledges a stock client
	// without writing columns introduced by migration 0081.
	next := domain.NewID("work").String()
	tag, err := l.s.pool.Exec(t.Context(), `UPDATE work_items SET id=$2, state='starting', acknowledged_at=now(),
     lease_expires_at=clock_timestamp()+interval '1 minute' WHERE id=$1`, l.id, next)
	if err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("replace lease: %v %v", tag, err)
	}
	l.id = next
	l.start(t, lost, 409)
	l.expire(t)
	l.poll(t, "")
	l.checkLost(t, lost)
}

// An approved worker write and a later confirmation of MCP may both
// have reached their destinations before either driver reports a result.
func TestWorkerDispatchMixedCalls(t *testing.T) {
	for _, mode := range []string{"worker-first", "mcp-first", "mcp-first-stock", "mcp-first-unsent", "mcp-before-ack"} {
		t.Run(mode, func(t *testing.T) {
			l := dispatchFixture(t)
			ctx := workspace.WithID(t.Context(), workspace.Default)
			sid := domain.ID(l.sid)
			mcp := appendAskMCPToolUse(t, l.s, l.sid, "srv", "save")
			write := l.add(t, allowBashCall)
			l.reserve(t)
			if mode == "mcp-first-stock" {
				l.ack(t, "")
			} else if mode != "mcp-before-ack" {
				l.ack(t, domain.WorkDispatchVersion)
				if mode != "mcp-first-unsent" {
					l.start(t, write, 200)
				}
			}
			sendEvents(t, l.s, l.sid, confirm(mcp, "allow", nil))
			q := queue.New(l.s.pool)
			item, err := q.Claim(ctx, queue.MCPExec, time.Minute)
			if err != nil || item == nil {
				t.Fatalf("MCP claim: %v %v", item, err)
			}
			if err := q.StartTool(ctx, item, domain.ID(mcp)); err != nil {
				t.Fatal(err)
			}
			if mode == "worker-first" {
				wantStopped(t, l.s, l.path(), l.key, map[string]any{"force": true})
			} else {
				tx, err := l.s.pool.Begin(ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = tx.Rollback(ctx) }()
				if _, err := tx.Exec(ctx, `SELECT 1 FROM sessions WHERE id=$1 FOR UPDATE`, sid); err != nil {
					t.Fatal(err)
				}
				if paused, err := events.NewLog(l.s.pool).PauseDispatched(ctx, tx, sid, domain.EventAgentMCPToolUse, events.UnknownTool{}); err != nil || !paused {
					t.Fatalf("MCP pause: %v %v", paused, err)
				}
				if mode == "mcp-first-stock" {
					// The worker can still serve other threads while MCP
					// settles this one. Heartbeats must not wait on it.
					beatCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
					defer cancel()
					beat, err := q.Heartbeat(beatCtx, domain.ID(l.env), domain.ID(l.id), queue.NoHeartbeat, 30)
					if err != nil || !beat.LeaseExtended {
						t.Fatalf("heartbeat during MCP pause: %v %v", beat, err)
					}
				}
				var ack <-chan reply
				var beforeCommit time.Time
				if mode == "mcp-before-ack" {
					// A stock worker can act on the event list as soon
					// as ack returns. The pause must be visible by then.
					ack = l.s.sendAsync(http.MethodPost, l.path()+"/ack", nil, asBearer(l.key))
					waitUntilBlockedOnALock(t, l.s.pool, int(tx.Conn().PgConn().PID()), ack)
					if err := tx.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&beforeCommit); err != nil {
						t.Fatal(err)
					}
				}
				if err := tx.Commit(ctx); err != nil {
					t.Fatal(err)
				}
				if ack != nil {
					if r := awaitReply(t, ack); r.err != nil || r.code != http.StatusOK {
						t.Fatalf("ack: %d %v", r.code, r.err)
					}
					var timely bool
					if err := l.s.pool.QueryRow(ctx, `SELECT acknowledged_at >= $2 AND lease_expires_at > acknowledged_at FROM work_items WHERE id=$1`, l.id, beforeCommit).Scan(&timely); err != nil || !timely {
						t.Fatalf("startup lease predates pause settlement: %v %v", timely, err)
					}
				}
				wantStopped(t, l.s, l.path(), l.key, map[string]any{"force": true})
			}
			for _, id := range []string{write, mcp} {
				var body string
				err := l.s.pool.QueryRow(ctx, `SELECT payload::text FROM events WHERE session_id=$1 AND
       COALESCE(payload->>'tool_use_id',payload->>'mcp_tool_use_id')=$2 AND type IN ('user.tool_result','agent.mcp_tool_result') AND payload->>'is_error'='true'`, sid, id).Scan(&body)
				wantUnknown := id == mcp || (mode != "mcp-first-unsent" && mode != "mcp-before-ack")
				if err != nil || strings.Contains(body, "may have taken effect") != wantUnknown {
					t.Errorf("unknown=%v for %s, got %s %v", wantUnknown, id, body, err)
				}
			}
			if countEventType(t, l.s, l.sid, "session.error") != 1 || l.s.liveWork(l.sid, queue.ModelTurn) != 0 {
				t.Fatal("expected one pause and no model work")
			}
		})
	}
}

func TestWorkerDispatchRecoveryFailureDoesNotBlockOtherSessions(t *testing.T) {
	l := dispatchFixture(t)
	ctx := t.Context()
	pgtest.SetSessionStatus(t, l.s.pool, domain.ID(l.sid), "running")
	collect := collectMetrics(t)
	before := statusCounts(t, collect())
	use := l.add(t, allowBashCall)
	l.reserve(t)
	l.ack(t, "")
	l.expire(t)
	other := pgtest.NewSessionInEnv(t, l.s.pool, domain.ID(l.env))
	enqueueOn(t, l.s, l.env, other.String())
	// Refuse just the pause notice. The tool error and lease replacement
	// must roll back together and the unrelated item must remain reachable.
	refusePause(t, l)
	l.poll(t, other.String())
	waitForRotation(t, l)
	if res, _ := l.pollResponse(t); res.StatusCode != 500 {
		t.Fatalf("recovery failure hidden: %d", res.StatusCode)
	}
	if countEventType(t, l.s, l.sid, "user.tool_result") != 0 {
		t.Fatal("partially settled a failed recovery")
	}
	wantStatusDeltas(t, before, statusCounts(t, collect()), nil)
	var yielded bool
	if err := l.s.pool.QueryRow(ctx, `SELECT recovery_deferred_at IS NOT NULL AND acknowledged_at IS NOT NULL
        AND lease_expires_at < now() AND state='starting' FROM work_items WHERE id=$1`, l.id).Scan(&yielded); err != nil || !yielded {
		t.Fatalf("failed handout changed or did not yield: %v %v", yielded, err)
	}
	if _, err := l.s.pool.Exec(ctx, `DROP TRIGGER refuse_pause ON events`); err != nil {
		t.Fatal(err)
	}
	l.poll(t, "")
	l.checkLost(t, use)
	wantStatusDeltas(t, before, statusCounts(t, collect()), map[string]int64{"idle": 1})
}

func TestWorkerDispatchPollPassesFailedBacklog(t *testing.T) {
	for _, tc := range []struct{ name, state, hold string }{
		{"claim failure", "starting", ""},
		{"stop failure", "stopping", ""},
		{"busy sessions", "stopping", `SELECT id FROM sessions WHERE environment_id=$1 AND id<>$2 AND id<>$3 FOR UPDATE`},
		{"busy handouts", "stopping", `SELECT id FROM work_items WHERE environment_id=$1 AND session_id<>$2 AND session_id<>$3 AND state='stopping' FOR UPDATE`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := tc.state
			l := dispatchFixture(t)
			ctx, pool, env := t.Context(), l.s.pool, domain.ID(l.env)
			const backlog = 64
			for range backlog {
				sid := pgtest.NewSessionInEnv(t, pool, env)
				appendOn(t, l.s, sid.String(), "", false, domain.EventAgentToolUse, allowBashCall)
				enqueueOn(t, l.s, l.env, sid.String())
			}
			// A read can be reclaimed even if writing any pause notice fails.
			read := pgtest.NewSessionInEnv(t, pool, env)
			appendOn(t, l.s, read.String(), "", false, domain.EventAgentToolUse, strings.Replace(allowBashCall, "bash", "read", 1))
			enqueueOn(t, l.s, l.env, read.String())
			tag, err := pool.Exec(ctx, `UPDATE work_items SET state=$2, acknowledged_at=now()-interval '3 minutes',
        stop_requested_at=CASE WHEN $2='stopping' THEN now()-interval '2 minutes' END,
        lease_expires_at=now()-interval '10 seconds' WHERE environment_id=$1`, env, state)
			if err != nil || tag.RowsAffected() != backlog+1 {
				t.Fatalf("expire: %v %v", tag, err)
			}
			enqueueOn(t, l.s, l.env, l.sid)
			if state == "stopping" {
				// An independent trigger may already have queued the next handout.
				// It cannot be delivered until this session's old stop settles.
				enqueueOn(t, l.s, l.env, read.String())
			}
			if tc.hold == "" {
				refusePause(t, l)
			} else {
				tx, err := pool.Begin(ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = tx.Rollback(ctx) }()
				tag, err := tx.Exec(ctx, tc.hold, env, read.String(), l.sid)
				if err != nil || tag.RowsAffected() != backlog {
					t.Fatalf("hold: %v %v", tag, err)
				}
			}
			l.poll(t, l.sid)
			for range 2 {
				res, raw := l.pollResponse(t)
				if (tc.hold == "" && res.StatusCode == http.StatusInternalServerError) ||
					(state == "stopping" && res.StatusCode == http.StatusOK && strings.TrimSpace(raw) == "null") {
					continue
				}
				if res.StatusCode != http.StatusOK || !strings.Contains(raw, read.String()) {
					t.Fatalf("wrong handout: %d %s", res.StatusCode, raw)
				}
				return
			}
			t.Fatal("failed recoveries starved a reclaimable read")
		})
	}
}

func refusePause(t *testing.T, l workerLease) {
	t.Helper()
	if _, err := l.s.pool.Exec(t.Context(), `
 CREATE FUNCTION refuse_pause() RETURNS trigger LANGUAGE plpgsql AS $$
 BEGIN RAISE EXCEPTION 'injected pause failure'; END $$;
 CREATE TRIGGER refuse_pause BEFORE INSERT ON events FOR EACH ROW
 WHEN (NEW.type='session.error') EXECUTE FUNCTION refuse_pause()`); err != nil {
		t.Fatal(err)
	}
}

func TestWorkerDispatchLeaseStartsAfterLock(t *testing.T) {
	for _, mode := range []string{"first heartbeat", "extension", "graceful stop", "force stop"} {
		t.Run(mode, func(t *testing.T) {
			l := dispatchFixture(t)
			l.add(t, allowBashCall)
			l.reserve(t)
			l.ack(t, "")
			ctx := t.Context()
			var body any
			path := l.path() + "/stop"
			stop := strings.HasSuffix(mode, "stop")
			if stop {
				body = map[string]any{"force": mode == "force stop"}
			} else {
				expected := queue.NoHeartbeat
				if mode == "extension" {
					r, err := queue.New(l.s.pool).Heartbeat(ctx, domain.ID(l.env), domain.ID(l.id), queue.NoHeartbeat, 30)
					if err != nil || r.LastHeartbeat == nil {
						t.Fatalf("first heartbeat: %v %v", r, err)
					}
					expected = r.LastHeartbeat.UTC().Format(time.RFC3339Nano)
				}
				path = l.path() + "/heartbeat?expected_last_heartbeat=" + expected + "&desired_ttl_seconds=1"
			}
			tx, err := l.s.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(ctx) }()
			if _, err := tx.Exec(ctx, `SELECT 1 FROM work_items WHERE id=$1 FOR UPDATE`, l.id); err != nil {
				t.Fatal(err)
			}
			req := l.s.sendAsync(http.MethodPost, path, body, asBearer(l.key))
			waitUntilBlockedOnALock(t, l.s.pool, int(tx.Conn().PgConn().PID()), req)
			var before time.Time
			if err := tx.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&before); err != nil {
				t.Fatal(err)
			}
			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			if r := awaitReply(t, req); r.err != nil || r.code != http.StatusOK {
				t.Fatalf("%s: %d %v", mode, r.code, r.err)
			}
			var timely bool
			if err := l.s.pool.QueryRow(ctx, `SELECT CASE WHEN $2 THEN stop_requested_at>=$3
     ELSE last_heartbeat>=$3 AND lease_expires_at=last_heartbeat+interval '1 second' END
     FROM work_items WHERE id=$1`, l.id, stop, before).Scan(&timely); err != nil || !timely {
				t.Fatalf("%s timestamp predates row lock: %v %v", mode, timely, err)
			}
		})
	}
}

func TestWorkerDispatchReservationAfterRecovery(t *testing.T) {
	for _, mode := range []string{"pause", "memory token"} {
		t.Run(mode, func(t *testing.T) {
			l := dispatchFixture(t)
			ctx := t.Context()
			hold := "LOCK TABLE events IN SHARE MODE"
			if mode == "pause" {
				l.add(t, allowBashCall)
				child := insertChild(t, l.s, l.sid, "running")
				appendOn(t, l.s, l.sid, domain.ID(child), true, domain.EventAgentToolUse, strings.Replace(allowBashCall, "bash", "read", 1))
				l.reserve(t)
				l.ack(t, "")
				l.expire(t)
			} else {
				attachStoreBySeam(t, l.s, l.sid, "Notes")
				enqueueOn(t, l.s, l.env, l.sid)
				hold = "LOCK TABLE work_session_tokens IN SHARE MODE"
			}
			blocker, err := l.s.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = blocker.Rollback(ctx) }()
			if _, err := blocker.Exec(ctx, hold); err != nil {
				t.Fatal(err)
			}
			done := l.s.sendAsync(http.MethodGet, "/v1/environments/"+l.env+"/work/poll?reclaim_older_than_ms=1500", nil, asBearer(l.key))
			waitUntilBlockedOnALock(t, l.s.pool, int(blocker.Conn().PgConn().PID()), done)
			var before time.Time
			if err := blocker.QueryRow(ctx, "SELECT clock_timestamp()").Scan(&before); err != nil {
				t.Fatal(err)
			}
			if err := blocker.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			if r := awaitReply(t, done); r.err != nil || r.code != http.StatusOK || !strings.Contains(r.body, l.sid) {
				t.Fatalf("poll: %d %v", r.code, r.err)
			}
			var until time.Time
			if err := l.s.pool.QueryRow(ctx, `SELECT lease_expires_at FROM work_items
        WHERE session_id=$1 AND state='queued' AND kind='tool_exec'`, l.sid).Scan(&until); err != nil || until.Before(before.Add(1500*time.Millisecond)) {
				t.Fatalf("reservation consumed by %s: %v after release, %v", mode, until.Sub(before), err)
			}
		})
	}
}

func TestWorkerDispatchOfferDoesNotWaitForRotation(t *testing.T) {
	l := dispatchFixture(t)
	ctx, pool := t.Context(), l.s.pool
	l.add(t, allowBashCall)
	l.reserve(t)
	l.ack(t, "")
	l.expire(t)
	other := pgtest.NewSessionInEnv(t, pool, domain.ID(l.env))
	enqueueOn(t, l.s, l.env, other.String())
	refusePause(t, l)
	if _, err := pool.Exec(ctx, `CREATE FUNCTION hold_rotation() RETURNS trigger LANGUAGE plpgsql AS $$
 BEGIN PERFORM pg_advisory_xact_lock(1143); RETURN NEW; END $$;
 CREATE TRIGGER hold_rotation BEFORE UPDATE OF recovery_deferred_at ON work_items FOR EACH ROW
 WHEN (NEW.recovery_deferred_at IS NOT NULL) EXECUTE FUNCTION hold_rotation()`); err != nil {
		t.Fatal(err)
	}
	blocker, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = blocker.Rollback(ctx) }()
	if _, err := blocker.Exec(ctx, "SELECT pg_advisory_xact_lock(1143)"); err != nil {
		t.Fatal(err)
	}
	done := l.s.sendAsync(http.MethodGet, "/v1/environments/"+l.env+"/work/poll", nil, asBearer(l.key))
	// The handout can arrive before rotation even starts.
	waiter := waitUntilBlockedOnALock(t, pool, int(blocker.Conn().PgConn().PID()), nil)
	select {
	case r := <-done:
		if r.err != nil || r.code != http.StatusOK || !strings.Contains(r.body, other.String()) {
			t.Fatalf("fresh poll: %d %v", r.code, r.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("handout waited on rotation")
	}
	var waiting bool
	if err := blocker.QueryRow(ctx, "SELECT pg_backend_pid()=ANY(pg_blocking_pids($1))", waiter).Scan(&waiting); err != nil || !waiting {
		t.Fatalf("rotation already ended before response: %v %v", waiting, err)
	}
	if err := blocker.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	waitForRotation(t, l)
}

func waitForRotation(t *testing.T, l workerLease) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	for ctx.Err() == nil {
		var rotated bool
		if err := l.s.pool.QueryRow(ctx, `SELECT recovery_deferred_at IS NOT NULL FROM work_items WHERE id=$1`, l.id).Scan(&rotated); err != nil {
			t.Fatal(err)
		}
		if rotated {
			return
		}
		select {
		case <-ctx.Done():
		case <-time.After(10 * time.Millisecond):
		}
	}
	t.Fatal("failed handout never rotated")
}

// A sibling read makes recovery issue a replacement. A failed token,
// reservation or deferred write must roll back the entire candidate.
func TestWorkerDispatchClaimRollback(t *testing.T) {
	const atCommit = `CREATE CONSTRAINT TRIGGER reject_offer AFTER INSERT ON events
    DEFERRABLE INITIALLY DEFERRED FOR EACH ROW WHEN (NEW.type='session.error')`
	for _, tc := range []struct{ name, trigger, table, code string }{
		{"token", "CREATE TRIGGER reject_offer BEFORE INSERT ON work_session_tokens FOR EACH ROW", "work_session_tokens", "P0001"},
		{"reserve", "CREATE TRIGGER reject_offer BEFORE UPDATE ON work_items FOR EACH ROW WHEN (OLD.state='starting' AND NEW.state='queued')", "work_items", "P0001"},
		{"deferred", atCommit, "events", "P0001"},
		{"unknown statement", atCommit, "events", "40003"},
		{"unknown transaction", atCommit, "events", "08007"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := dispatchFixture(t)
			ctx, pool := t.Context(), l.s.pool
			attachStoreBySeam(t, l.s, l.sid, "Notes")
			write := l.add(t, allowBashCall)
			child := insertChild(t, l.s, l.sid, "running")
			appendOn(t, l.s, l.sid, domain.ID(child), true, domain.EventAgentToolUse, retryableReadCall)
			l.reserve(t)
			l.ack(t, "")
			l.expire(t)
			other := pgtest.NewSessionInEnv(t, pool, domain.ID(l.env))
			enqueueOn(t, l.s, l.env, other.String())
			if _, err := pool.Exec(ctx, `CREATE FUNCTION reject_offer() RETURNS trigger LANGUAGE plpgsql AS $$
 BEGIN RAISE EXCEPTION 'rejected offer' USING ERRCODE='`+tc.code+`'; END $$; `+tc.trigger+" EXECUTE FUNCTION reject_offer()"); err != nil {
				t.Fatal(err)
			}
			unknown := tc.code != "P0001"
			if unknown {
				if r, _ := l.pollResponse(t); r.StatusCode != http.StatusInternalServerError {
					t.Fatalf("ambiguous commit returned %d", r.StatusCode)
				}
			} else {
				l.poll(t, other.String())
				waitForRotation(t, l)
			}
			var intact bool
			if err := pool.QueryRow(ctx, `SELECT state='starting' AND lease_expires_at<now()
       AND (recovery_deferred_at IS NULL)=$3
       AND (SELECT count(*) FROM work_session_tokens WHERE session_id=$2)=1
       FROM work_items WHERE id=$1`, l.id, l.sid, unknown).Scan(&intact); err != nil || !intact ||
				countEventType(t, l.s, l.sid, "user.tool_result") != 0 || countEventType(t, l.s, l.sid, "session.error") != 0 {
				t.Fatalf("failed claim changed handout, token or results: %v", err)
			}
			if _, err := pool.Exec(ctx, "DROP TRIGGER reject_offer ON "+tc.table); err != nil {
				t.Fatal(err)
			}
			l.poll(t, l.sid)
			l.checkLost(t, write)
			if unknown {
				l.poll(t, other.String())
			}
			l.poll(t, "")
		})
	}
}

func TestWorkerDispatchQueuedFailuresYield(t *testing.T) {
	l := dispatchFixture(t)
	ctx, pool, env := t.Context(), l.s.pool, domain.ID(l.env)
	attachStoreBySeam(t, l.s, l.sid, "Notes")
	// More than one page of queued items. Include both new work and
	// expired, unacknowledged offers. Neither may starve an expired read.
	for i := range 51 {
		id := pgtest.NewSessionInEnv(t, pool, env)
		if _, err := pool.Exec(ctx, "UPDATE sessions SET resources=(SELECT resources FROM sessions WHERE id=$1) WHERE id=$2", l.sid, id); err != nil {
			t.Fatal(err)
		}
		enqueueOn(t, l.s, l.env, id.String())
		if i%2 == 1 {
			if _, err := pool.Exec(ctx, "UPDATE work_items SET lease_expires_at=now()-interval '1 minute' WHERE session_id=$1", id); err != nil {
				t.Fatal(err)
			}
		}
	}
	other := pgtest.NewSessionInEnv(t, pool, env)
	appendOn(t, l.s, other.String(), "", false, domain.EventAgentToolUse, retryableReadCall)
	enqueueOn(t, l.s, l.env, other.String())
	if _, err := pool.Exec(ctx, `UPDATE work_items SET state='starting', acknowledged_at=now()-interval '2 minutes',
         lease_expires_at=now()-interval '1 minute' WHERE session_id=$1`, other); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `CREATE FUNCTION refuse_token() RETURNS trigger LANGUAGE plpgsql AS $$
 BEGIN RAISE EXCEPTION 'token unavailable'; END $$;
 CREATE TRIGGER refuse_token BEFORE INSERT ON work_session_tokens FOR EACH ROW EXECUTE FUNCTION refuse_token()`); err != nil {
		t.Fatal(err)
	}
	if res, _ := l.pollResponse(t); res.StatusCode != http.StatusInternalServerError {
		t.Fatalf("first page: %d", res.StatusCode)
	}
	var fresh, expired int
	if err := pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE lease_expires_at IS NULL),
        count(*) FILTER (WHERE lease_expires_at < now())
      FROM work_items WHERE environment_id=$1 AND state='queued' AND recovery_deferred_at IS NOT NULL`, env).Scan(&fresh, &expired); err != nil || fresh == 0 || expired == 0 || fresh+expired != 50 {
		t.Fatalf("yielded fresh=%d expired=%d: %v", fresh, expired, err)
	}
	// The last candidate fails in the second poll. Wait for its
	// background rotation before closing the test pool.
	if err := pool.QueryRow(ctx, `SELECT id FROM work_items WHERE environment_id=$1
      AND state='queued' AND recovery_deferred_at IS NULL`, env).Scan(&l.id); err != nil {
		t.Fatal(err)
	}
	l.poll(t, other.String())
	waitForRotation(t, l)
}

func TestWorkerDispatchBusyFollowup(t *testing.T) {
	l := dispatchFixture(t)
	ctx, pool := t.Context(), l.s.pool
	write := l.add(t, allowBashCall)
	l.reserve(t)
	l.ack(t, "")
	wantStopped(t, l.s, l.path(), l.key, map[string]any{})
	enqueueOn(t, l.s, l.env, l.sid)
	l.expire(t)
	other := pgtest.NewSessionInEnv(t, pool, domain.ID(l.env))
	enqueueOn(t, l.s, l.env, other.String())
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var follow string
	if err := tx.QueryRow(ctx, `SELECT id FROM work_items WHERE session_id=$1 AND state='queued' FOR UPDATE`, l.sid).Scan(&follow); err != nil {
		t.Fatal(err)
	}
	l.poll(t, other.String())
	waitForRotation(t, l)
	if countEventType(t, l.s, l.sid, "user.tool_result") != 0 {
		t.Fatal("partially settled a busy wind-down")
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	l.poll(t, "")
	l.checkLost(t, write)
	var retired bool
	if err := pool.QueryRow(ctx, "SELECT state='stopped' FROM work_items WHERE id=$1", follow).Scan(&retired); err != nil || !retired {
		t.Fatalf("follow-up left live: %v", err)
	}
}
