package worker

import (
	"testing"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/pgtest"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sandbox"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sandbox/sandboxtest"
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

func TestWorkerSeparatesBusySessions(t *testing.T) {
	a, b, c := newHeldWrite(t), newHeldWrite(t), newHeldWrite(t)
	h := newHarness(t, &fakeSandbox{})
	second, third := otherSession(t, h), otherSession(t, h)
	h.suspend(t, writeUse("a", "one"))
	h.enqueueWork(t)
	w, done := h.newWorker(Config{})
	w.provider = sandboxtest.SessionProvider{Provider: h.prov, Sandboxes: map[domain.ID]sandbox.Sandbox{h.sid: a, second.sid: b, third.sid: c}}
	cancel, errs := runWorker(w)
	defer func() { a.Resume(); b.Resume(); c.Resume(); waitExit(t, cancel, errs) }()
	a.Wait(t)
	second.suspend(t, writeUse("b", "two"))
	second.enqueueWork(t)
	b.Wait(t)
	third.suspend(t, writeUse("c", "three"))
	third.enqueueWork(t)
	select {
	case <-c.Entered:
		t.Fatal("exceeded the two-session bound")
	case <-time.After(150 * time.Millisecond):
	}
	b.Resume()
	waitDone(t, done)
	c.Wait(t)
	c.Resume()
	waitDone(t, done)
	if len(h.results(t)) != 0 || second.liveModelTurns(t) != 1 || third.liveModelTurns(t) != 1 {
		t.Fatal("unrelated sessions did not finish before the blocked call")
	}
	a.Resume()
	waitDone(t, done)
	for _, s := range []*harness{h, second, third} {
		if got := s.results(t); len(got) != 1 || got[0].IsError {
			t.Fatalf("session %s: %+v", s.sid, got)
		}
	}
}

func TestWorkerDoesNotAcknowledgeOverlappingRecovery(t *testing.T) {
	a, b := newHeldWrite(t), newHeldWrite(t)
	h := newHarness(t, &fakeSandbox{})
	second := otherSession(t, h)
	// Staging blocks before dispatch. A replacement can run the tool
	// after this process releases the first sandbox, never while it is held.
	h.suspend(t, `{"name":"bash","input":{"command":"true"}}`)
	h.enqueueWork(t)
	w, done := h.newWorker(Config{})
	w.provider = sandboxtest.SessionProvider{Provider: h.prov, Sandboxes: map[domain.ID]sandbox.Sandbox{h.sid: a, second.sid: b}}
	cancel, errs := runWorker(w)
	defer func() { cancel(); a.Resume(); b.Resume(); waitExit(t, cancel, errs) }()
	old := a.Wait(t)
	w.forceStop(h.workID(t), h.sid.String())
	second.suspend(t, writeUse("b", "independent"))
	second.enqueueWork(t)
	b.Wait(t)
	var reserved bool
	if err := h.pool.QueryRow(t.Context(), `SELECT state='queued' AND acknowledged_at IS NULL AND lease_expires_at IS NOT NULL
        FROM work_items WHERE session_id=$1 AND kind='tool_exec' AND state<>'stopped'`, h.sid).Scan(&reserved); err != nil || !reserved {
		t.Fatalf("expected a reserved, unacknowledged replacement: %v %v", reserved, err)
	}
	select {
	case <-a.Entered:
		t.Fatal("second write entered the same sandbox")
	default:
	}
	b.Resume()
	waitDone(t, done)
	if second.liveModelTurns(t) != 1 {
		t.Fatal("second session was blocked")
	}

	// The first call must relinquish the sandbox before the worker can
	// accept another offer. Expire only the unacknowledged reservation.
	select {
	case <-old.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("first call did not observe lease loss")
	}
	a.Resume()
	waitDone(t, done)
	if _, err := h.pool.Exec(t.Context(), `UPDATE work_items SET lease_expires_at=clock_timestamp()-interval '1 second'
        WHERE session_id=$1 AND kind='tool_exec' AND state='queued'`, h.sid); err != nil {
		t.Fatal(err)
	}
	waitDone(t, done)
	if got := h.results(t); len(got) != 1 || got[0].IsError || h.liveModelTurns(t) != 1 {
		t.Fatalf("replacement did not finish once: %+v", got)
	}
}

func TestWorkerDrainsBothSessionsOnCancel(t *testing.T) {
	a, b := newHeldWrite(t), newHeldWrite(t)
	h := newHarness(t, &fakeSandbox{})
	other := otherSession(t, h)
	w, _ := h.newWorker(Config{})
	w.provider = sandboxtest.SessionProvider{Provider: h.prov, Sandboxes: map[domain.ID]sandbox.Sandbox{h.sid: a, other.sid: b}}
	for _, session := range []*harness{h, other} {
		session.suspend(t, writeUse("file", "data"))
		session.enqueueWork(t)
	}
	cancel, done := runWorker(w)
	sandboxtest.CheckDrain(t, cancel, done, a, b)
}
