package api_test

import (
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
	for _, mode := range []string{"worker-first", "mcp-first", "mcp-first-stock", "mcp-first-unsent"} {
		t.Run(mode, func(t *testing.T) {
			l := dispatchFixture(t)
			ctx := workspace.WithID(t.Context(), workspace.Default)
			sid := domain.ID(l.sid)
			mcp := appendAskMCPToolUse(t, l.s, l.sid, "srv", "save")
			write := l.add(t, allowBashCall)
			l.reserve(t)
			if mode == "mcp-first-stock" {
				l.ack(t, "")
			} else {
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
				if err := tx.Commit(ctx); err != nil {
					t.Fatal(err)
				}
				wantStopped(t, l.s, l.path(), l.key, map[string]any{"force": true})
			}
			for _, id := range []string{write, mcp} {
				var body string
				err := l.s.pool.QueryRow(ctx, `SELECT payload::text FROM events WHERE session_id=$1 AND
       COALESCE(payload->>'tool_use_id',payload->>'mcp_tool_use_id')=$2 AND type IN ('user.tool_result','agent.mcp_tool_result') AND payload->>'is_error'='true'`, sid, id).Scan(&body)
				wantUnknown := id == mcp || mode != "mcp-first-unsent"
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
	use := l.add(t, allowBashCall)
	l.reserve(t)
	l.ack(t, "")
	l.expire(t)
	other := pgtest.NewSessionInEnv(t, l.s.pool, domain.ID(l.env))
	enqueueOn(t, l.s, l.env, other.String())
	// Refuse just the pause notice. The tool error and lease replacement
	// must roll back together and the unrelated item must remain reachable.
	if _, err := l.s.pool.Exec(ctx, `
 CREATE FUNCTION refuse_pause() RETURNS trigger LANGUAGE plpgsql AS $$
 BEGIN RAISE EXCEPTION 'injected pause failure'; END $$;
 CREATE TRIGGER refuse_pause BEFORE INSERT ON events FOR EACH ROW
 WHEN (NEW.type='session.error') EXECUTE FUNCTION refuse_pause()`); err != nil {
		t.Fatal(err)
	}
	l.poll(t, other.String())
	if res, _ := l.s.poll(t, l.env, asBearer(l.key)); res.StatusCode != 500 {
		t.Fatalf("recovery failure hidden: %d", res.StatusCode)
	}
	if countEventType(t, l.s, l.sid, "user.tool_result") != 0 {
		t.Fatal("partially settled a failed recovery")
	}
	if _, err := l.s.pool.Exec(ctx, `DROP TRIGGER refuse_pause ON events`); err != nil {
		t.Fatal(err)
	}
	l.poll(t, "")
	l.checkLost(t, use)
}
