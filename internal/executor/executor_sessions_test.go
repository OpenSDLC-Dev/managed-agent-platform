package executor

import (
	"context"
	"errors"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/events"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/pgtest"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/queue"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sandbox"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sandbox/sandboxtest"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/workspace"
	"github.com/jackc/pgx/v5/pgxpool"
)

func newHeldWrite(t *testing.T) *sandboxtest.HeldWrite {
	t.Helper()
	sb := &fakeSandbox{}
	t.Cleanup(func() { sb.unscripted.Report(t) })
	return sandboxtest.HoldWrite(sb)
}

func otherSession(t *testing.T, h *harness) *harness {
	t.Helper()
	other := *h
	other.sid = pgtest.NewSessionInEnv(t, h.pool, h.envID)
	pgtest.SetSessionStatus(t, h.pool, other.sid, "running")
	return &other
}

func TestExecutorSeparatesBusySessions(t *testing.T) {
	a, b, c := newHeldWrite(t), newHeldWrite(t), newHeldWrite(t)
	h := newHarnessWith(t, &fakeProvider{sb: &fakeSandbox{}}, Config{PollInterval: 5 * time.Millisecond})
	second, third := otherSession(t, h), otherSession(t, h)
	h.exec.provider = sandboxtest.SessionProvider{Provider: h.exec.provider, Sandboxes: map[domain.ID]sandbox.Sandbox{h.sid: a, second.sid: b, third.sid: c}}
	h.suspend(t, writeUse("a", "one"))
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- h.exec.Run(ctx) }()
	defer func() {
		cancel()
		a.Resume()
		b.Resume()
		c.Resume()
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(5 * time.Second):
			t.Error("executor did not drain")
		}
	}()
	a.Wait(t)
	if _, err := h.queue.Enqueue(ctx, h.pool, h.envID, h.sid, queue.WebExec); err != nil {
		t.Fatal(err)
	}
	second.suspend(t, writeUse("b", "two"))
	b.Wait(t)
	third.suspend(t, writeUse("c", "three"))
	select {
	case <-c.Entered:
		t.Fatal("exceeded the two-session bound")
	case <-time.After(150 * time.Millisecond):
	}
	b.Resume()
	c.Wait(t)
	c.Resume()
	waitFor(t, func() bool { return second.liveOf(t, queue.ModelTurn) == 1 && third.liveOf(t, queue.ModelTurn) == 1 })
	var state string
	if err := h.pool.QueryRow(ctx, `SELECT state FROM work_items WHERE session_id=$1 AND kind='web_exec'`, h.sid).Scan(&state); err != nil || state != "queued" {
		t.Fatalf("claimed another kind on the busy session: %s %v", state, err)
	}
	if len(h.toolResults(t)) != 0 {
		t.Fatal("blocked call completed early")
	}
	a.Resume()
	waitFor(t, func() bool { return h.liveOf(t, queue.ModelTurn) == 1 && h.liveOf(t, queue.WebExec) == 0 })
	for _, s := range []*harness{h, second, third} {
		if got := s.toolResults(t); len(got) != 1 || got[0].IsError {
			t.Fatalf("session %s: %+v", s.sid, got)
		}
	}
}

// If the reaper pins a second connection waiting for a busy store, the
// writer cannot renew its lease and its result transaction cannot commit.
func TestExecutorPoolSupportsReapingWhileSlotsAreBusy(t *testing.T) {
	h, sb := materialized(t, "read_write")
	sb.files[memMount+"/late.md"] = "pending"
	setStatus(t, h, "terminated")
	cfg := h.pool.Config()
	cfg.MaxConns = MinPoolConns
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	e := New(pool, events.NewLog(pool), queue.New(pool), h.prov, h.blobs, h.cipher, Config{})
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	writer := otherSession(t, h)
	writer.refMemory(t, memStoreID, memMount, "read_write")
	writer.suspend(t, writeUse(memMount+"/fast.md", "pending"))
	item, err := e.queue.Claim(ctx, queue.ToolExec, time.Minute)
	if err != nil || item == nil || item.SessionID != writer.sid {
		t.Fatalf("claim writer: %+v %v", item, err)
	}
	ctx = workspace.WithID(ctx, item.WorkspaceID)
	_, keeper := e.queue.KeepLease(ctx, item, time.Minute, 0)
	defer keeper.Close()

	var writerConn *pgxpool.Conn
	for _, sid := range []domain.ID{writer.sid, otherSession(t, h).sid} {
		conn, err := e.lockSandbox(ctx, sid)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Release()
		defer unlockSession(conn, sid)
		if sid == writer.sid {
			writerConn = conn
		}
	}
	tx, err := writerConn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var pid int
	if err := tx.QueryRow(ctx, `SELECT pg_backend_pid() FROM memory_stores WHERE id=$1 FOR UPDATE`, memStoreID).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	reaped := make(chan error, 1)
	go func() { reaped <- e.reapSession(ctx, h.sid) }()
	waitFor(t, func() bool {
		var waiting bool
		if err := h.pool.QueryRow(ctx, `SELECT EXISTS(
           SELECT FROM pg_stat_activity WHERE datname=current_database() AND $1=ANY(pg_blocking_pids(pid)))`, pid).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		return waiting
	})
	renewCtx, stop := context.WithTimeout(ctx, 2*time.Second)
	defer stop()
	if err := keeper.Renew(renewCtx); err != nil {
		t.Errorf("reaper blocked writer's renewal: %v", err)
	} else if err := keeper.AssertLive(ctx, tx); err != nil {
		t.Errorf("writer could not settle: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-reaped; err != nil {
		t.Fatal(err)
	}
	if got, _ := h.memoryContent(t, memStoreID, "/late.md"); got != "pending" || !slices.Contains(h.prov.reapedSnapshot(), h.sid) {
		t.Fatalf("memory=%q reaped=%v", got, h.prov.reapedSnapshot())
	}
}

func TestExecutorDrainsBothSessionsOnCancel(t *testing.T) {
	a, b := newHeldWrite(t), newHeldWrite(t)
	h := newHarnessWith(t, &fakeProvider{sb: &fakeSandbox{}}, Config{PollInterval: 5 * time.Millisecond})
	other := otherSession(t, h)
	h.exec.provider = sandboxtest.SessionProvider{Provider: h.exec.provider, Sandboxes: map[domain.ID]sandbox.Sandbox{h.sid: a, other.sid: b}}
	h.suspend(t, writeUse("a", "one"))
	other.suspend(t, writeUse("b", "two"))
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- h.exec.Run(ctx) }()
	sandboxtest.CheckDrain(t, cancel, done, a, b)
}

// A reclaimed idle snapshot is stored as a starting outputs_harvest.
// The local exclusion must cover that path as well as ordinary claims.
func TestExecutorRotatesKindsWhileSessionBusy(t *testing.T) {
	ctx := t.Context()
	h := newHarnessWith(t, &fakeProvider{sb: &fakeSandbox{}}, Config{LeaseTTL: time.Minute})
	enqueue := func(s *harness, k queue.Kind) {
		t.Helper()
		if ok, err := s.queue.Enqueue(ctx, s.pool, s.envID, s.sid, k); err != nil || !ok {
			t.Fatalf("enqueue %s: %v %v", k, ok, err)
		}
	}
	enqueue(h, queue.IdleOutputsHarvest)
	idle, err := h.queue.Claim(ctx, queue.IdleOutputsHarvest, time.Minute)
	if err != nil || idle == nil {
		t.Fatalf("claim idle: %v %v", idle, err)
	}
	if _, err := h.pool.Exec(ctx, `UPDATE work_items SET lease_expires_at=now()-interval '1 second' WHERE id=$1`, idle.ID); err != nil {
		t.Fatal(err)
	}

	kinds := []queue.Kind{queue.WebExec, queue.ToolExec, queue.OutputsHarvest, queue.MCPExec, queue.IdleOutputsHarvest}
	// Two rounds of ready work. Each kind must get one turn per round.
	var rounds [2]map[queue.Kind]domain.ID
	for i := range rounds {
		rounds[i] = make(map[queue.Kind]domain.ID)
		for _, k := range kinds {
			fresh := otherSession(t, h)
			enqueue(fresh, k)
			rounds[i][k] = fresh.sid
		}
	}
	for _, pending := range rounds {
		for range kinds {
			item, err := h.exec.claimNext(ctx, []string{h.sid.String()})
			if err != nil || item == nil || pending[item.Kind] != item.SessionID {
				t.Fatalf("claim %+v %v, expected one of %v", item, err, pending)
			}
			delete(pending, item.Kind)
		}
	}
	item, err := h.exec.claimNext(ctx, nil)
	if err != nil || item == nil || item.ID != idle.ID || item.Kind != queue.IdleOutputsHarvest {
		t.Fatalf("released idle snapshot: %+v %v", item, err)
	}
}

func TestBusyReapRetainsWorkspaceAndDefersSync(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		archive, deleteWhileBusy bool
	}{
		{"terminated", false, false},
		{"archived", true, false},
		{"terminated then deleted", false, true},
		{"archived then deleted", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, sb := materialized(t, "read_write")
			h.prov.owned = []domain.ID{h.sid}
			saved := map[string]string{"workspace/previous.txt": "before"}
			key := checkpointBlob(t, h, saved)
			setMarker(t, h, "consumed", key)
			checkSaved := func() {
				t.Helper()
				if state, got := markerState(t, h); state != "consumed" || got != key {
					t.Fatalf("checkpoint marker = (%q, %q), want consumed at %q", state, got, key)
				}
				if got := checkpointMembers(t, h); !maps.Equal(got, saved) {
					t.Fatalf("checkpoint = %v, want %v", got, saved)
				}
			}
			if tc.archive {
				archiveSession(t, h)
			} else {
				setStatus(t, h, "terminated")
			}

			const path = "/late.md"
			sb.files[memMount+path] = "partial"
			for _, blocked := range []error{errors.New("activity unknown"), sandbox.ErrSandboxBusy} {
				sb.idleErr = blocked
				if err := h.exec.reapPass(t.Context()); !errors.Is(err, blocked) {
					t.Fatalf("reap: %v, want %v", err, blocked)
				}
				if _, ok := h.memoryContent(t, memStoreID, path); ok || len(h.prov.reapedSnapshot()) != 0 {
					t.Fatal("stored a partial write or lost the sandbox")
				}
				checkSaved()
			}

			if tc.deleteWhileBusy {
				deleteSessionRow(t, h)
			} else {
				sb.files[memMount+path] = "done"
				sb.idleErr = nil
			}
			if err := h.exec.reapPass(t.Context()); err != nil {
				t.Fatal(err)
			}
			if got := h.prov.reapedSnapshot(); !slices.Equal(got, []domain.ID{h.sid}) {
				t.Fatalf("reaped %v, want only %s", got, h.sid)
			}
			if tc.deleteWhileBusy {
				if state, _ := markerState(t, h); state != "" || hasCheckpoint(t, h) {
					t.Error("kept a checkpoint after deletion")
				}
				if _, ok := h.memoryContent(t, memStoreID, path); ok {
					t.Error("stored an unfinished write after deletion")
				}
				return
			}
			checkSaved()
			if got, ok := h.memoryContent(t, memStoreID, path); !ok || got != "done" {
				t.Errorf("after release: %q, present = %t", got, ok)
			}
		})
	}
}
