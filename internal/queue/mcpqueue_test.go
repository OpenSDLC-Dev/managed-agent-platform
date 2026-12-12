package queue_test

import (
	"context"
	"errors"
	"maps"
	"testing"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/events"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/pgtest"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/queue"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/workspace"
)

func TestMCPLookupFaultBelongsToTheClaimAndOperation(t *testing.T) {
	ctx := t.Context()
	pool := pgtest.NewPool(t)
	sid, envID := pgtest.NewSession(t, pool, "cloud")
	q := queue.New(pool)
	if _, err := q.Enqueue(ctx, pool, envID, sid, queue.MCPExec); err != nil {
		t.Fatal(err)
	}
	claim := func(want queue.MCPLookupRetry) *queue.Item {
		t.Helper()
		item, err := q.Claim(ctx, queue.MCPExec, time.Minute)
		if err != nil || item == nil {
			t.Fatalf("claim: %+v %v", item, err)
		}
		if got := item.MCPLookup; !maps.Equal(got, want) {
			t.Fatalf("lookup: %+v, want %+v", got, want)
		}
		return item
	}
	first := claim(nil)
	other := *first
	other.WorkspaceID = "different"
	if err := q.RequeueMCPLookup(ctx, pool, &other, "wrong-workspace", time.Minute); !errors.Is(err, queue.ErrLeaseLost) {
		t.Fatalf("requeue into another workspace: %v", err)
	}
	if err := q.RequeueMCPLookup(ctx, pool, first, "first", time.Minute); err != nil {
		t.Fatal(err)
	}
	if early, err := q.Claim(ctx, queue.MCPExec, time.Minute); err != nil || early != nil {
		t.Fatalf("bypassed retry delay: %v %v", early, err)
	}
	lapseLease(t, pool, first.ID)
	second := claim(queue.MCPLookupRetry{"first": 1})
	// Even matching the new expiry must not let the old generation write.
	first.Lease = second.Lease
	if err := q.RequeueMCPLookup(ctx, pool, first, "stale", time.Minute); !errors.Is(err, queue.ErrLeaseLost) {
		t.Fatalf("stale writer: %v", err)
	}
	if err := q.RequeueMCPLookup(ctx, pool, second, "second", time.Minute); err != nil {
		t.Fatal(err)
	}
	lapseLease(t, pool, second.ID)
	third := claim(queue.MCPLookupRetry{"first": 1, "second": 1})
	delete(third.MCPLookup, "second")
	if err := q.Requeue(ctx, pool, third); err != nil {
		t.Fatal(err)
	}
	fourth := claim(queue.MCPLookupRetry{"first": 1})
	delete(fourth.MCPLookup, "first")
	if err := q.Requeue(ctx, pool, fourth); err != nil {
		t.Fatal(err)
	}
	claim(nil)
}

// A lookup retry may settle behind another writer. The backoff must
// start once we can update the work, even inside an older transaction.
func TestMCPLookupDelayStartsAfterLock(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	pool := pgtest.NewPool(t)
	sid, envID := pgtest.NewSession(t, pool, "cloud")
	q := queue.New(pool)
	if _, err := q.Enqueue(ctx, pool, envID, sid, queue.MCPExec); err != nil {
		t.Fatal(err)
	}
	item, err := q.Claim(ctx, queue.MCPExec, time.Minute)
	if err != nil || item == nil {
		t.Fatalf("claim: %v %v", item, err)
	}
	lock, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Rollback(context.Background())
	var pid int
	if err := lock.QueryRow(ctx, `SELECT pg_backend_pid() FROM work_items WHERE id=$1 FOR UPDATE`, item.ID).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	const delay = 2 * time.Second
	go func() { done <- q.RequeueMCPLookup(ctx, pool, item, "discovery", delay) }()
	var held time.Time
	for {
		var blocked bool
		if err := pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE $1=ANY(pg_blocking_pids(pid))),clock_timestamp()`, pid).Scan(&blocked, &held); err != nil {
			t.Fatal(err)
		}
		if blocked {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("finished before unlock: %v", err)
		case <-time.After(10 * time.Millisecond):
		}
	}
	if err := lock.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	var stamp, retry time.Time
	if err := pool.QueryRow(ctx, `SELECT updated_at, lease_expires_at FROM work_items WHERE id=$1`, item.ID).Scan(&stamp, &retry); err != nil {
		t.Fatal(err)
	}
	if retry.Sub(stamp) != delay {
		t.Fatalf("retry interval = %v, want %v", retry.Sub(stamp), delay)
	}
	if retry.Before(held.Add(delay)) {
		t.Fatalf("backoff while still locked: %v left, want at least %v", retry.Sub(held), delay)
	}
}

// A queued delay belongs to one call even when the item remembers two.
// Closing an earlier use must not shorten the later one's wait, and
// closing a use on an active item must not alter the current claim.
func TestMCPLookupReleaseIsScopedToTheDelayedUse(t *testing.T) {
	ctx := t.Context()
	pool := pgtest.NewPool(t)
	sid, env := pgtest.NewSession(t, pool, "cloud")
	q := queue.New(pool)
	if _, err := q.Enqueue(ctx, pool, env, sid, queue.MCPExec); err != nil {
		t.Fatal(err)
	}
	claim := func() *queue.Item {
		t.Helper()
		item, err := q.Claim(ctx, queue.MCPExec, time.Minute)
		if err != nil || item == nil {
			t.Fatalf("claim: %v, %v", item, err)
		}
		return item
	}
	item := claim()
	release := func(workspaceID, id string) {
		t.Helper()
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		closed := []events.ToolUseRef{{Type: domain.EventAgentMCPToolUse, ID: id}}
		if err := queue.ReleaseMCPLookup(workspace.WithID(ctx, workspaceID), tx, sid, closed); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
	}
	item.MCPLookup = queue.MCPLookupRetry{"first": 1}
	if err := q.RequeueMCPLookup(ctx, pool, item, "second", time.Minute); err != nil {
		t.Fatal(err)
	}
	release("other", "second")
	release(item.WorkspaceID, "first")
	if early, err := q.Claim(ctx, queue.MCPExec, time.Minute); err != nil || early != nil {
		t.Fatalf("unrelated release: %v %v", early, err)
	}
	release(item.WorkspaceID, "second")
	item = claim()
	if !maps.Equal(item.MCPLookup, queue.MCPLookupRetry{"first": 1}) {
		t.Fatalf("lookup: %v", item.MCPLookup)
	}
	if err := q.RequeueMCPLookup(ctx, pool, item, "first", time.Minute); err != nil {
		t.Fatal(err)
	}
	lapseLease(t, pool, item.ID)
	item = claim()
	release(item.WorkspaceID, "first")
	if err := q.Assert(ctx, pool, item); err != nil {
		t.Fatalf("active lease changed: %v", err)
	}
}
