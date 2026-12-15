package executor

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/events"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/pgtest"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/queue"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sandbox"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sandbox/sandboxtest"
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

// Hold one advisory lock per execution slot. Reaping needs a third lock
// and a transient connection to commit the dirty store before teardown.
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
	for range sessionSlots {
		sid := otherSession(t, h).sid
		conn, err := e.lockSandbox(ctx, sid)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Release()
		defer unlockSession(conn, sid)
	}
	if err := e.reapSession(ctx, h.sid); err != nil {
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
