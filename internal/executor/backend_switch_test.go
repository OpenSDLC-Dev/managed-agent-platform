package executor

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/gatetoken"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/pgtest"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/queue"
)

type switchTarget struct {
	id        string
	lookupErr error
	inspect   func() error
}

func (p *switchTarget) BackendID(context.Context) (string, error) { return p.id, p.lookupErr }
func (p *switchTarget) CheckEmpty(context.Context) error {
	if p.inspect != nil {
		return p.inspect()
	}
	return nil
}

func boundHarness(t *testing.T) (*harness, string) {
	t.Helper()
	h := newHarness(t, &fakeSandbox{})
	from, err := h.exec.bindBackend(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return h, from
}

func (h *harness) checkBinding(t *testing.T, want string) {
	t.Helper()
	got, err := CurrentBackend(t.Context(), h.pool)
	if err != nil || got != want {
		t.Fatalf("current backend %q, want %q: %v", got, want, err)
	}
}

func (h *harness) mintGate(t *testing.T, sid domain.ID) string {
	t.Helper()
	token := gatetoken.Mint()
	if err := gatetoken.Ensure(t.Context(), h.pool, sid.String(), token); err != nil {
		t.Fatal(err)
	}
	h.checkGate(t, token, sid)
	return token
}

func (h *harness) checkGate(t *testing.T, token string, want domain.ID) {
	t.Helper()
	got, err := gatetoken.Authenticate(t.Context(), h.pool, token)
	if err != nil || got != want.String() {
		t.Fatalf("gate authenticated session %q, want %q: %v", got, want, err)
	}
}

func TestBackendMaintenanceNeverBinds(t *testing.T) {
	pool := pgtest.NewPool(t)
	ctx := t.Context()
	if _, err := CurrentBackend(ctx, pool); !errors.Is(err, errUnbound) {
		t.Fatalf("status: %v", err)
	}
	target := &switchTarget{id: "docker:new"}
	if _, err := SwitchBackend(ctx, pool, target, "docker:old", target.id); err == nil {
		t.Fatal("switch claimed an empty database")
	}
	if _, err := CurrentBackend(ctx, pool); !errors.Is(err, errUnbound) {
		t.Fatalf("status after switch: %v", err)
	}
}

func TestSwitchBackendRefusalsRollBack(t *testing.T) {
	h, from := boundHarness(t)
	token := h.mintGate(t, h.sid)
	if err := observeInstance(fixtureWorkspace(t.Context()), h.pool, h.sid, "original"); err != nil {
		t.Fatal(err)
	}
	checkOriginal := func(t *testing.T) {
		t.Helper()
		h.checkBinding(t, from)
		h.checkGate(t, token, h.sid)
		var intact bool
		if err := h.pool.QueryRow(t.Context(), `SELECT instance_id='original' AND NOT reset_pending FROM session_sandbox_instances WHERE session_id=$1`, h.sid).Scan(&intact); err != nil || !intact {
			t.Fatalf("changed workspace: %v", err)
		}
	}
	const to = "k8s:boxes:new"
	unavailable := errors.New("inventory unavailable")
	for _, tc := range []struct {
		name, old, next string
		target          switchTarget
		want            string
	}{
		{"missing", "", to, switchTarget{id: to}, "distinct"},
		{"unchanged", from, from, switchTarget{id: from}, "distinct"},
		{"stale", "docker:elsewhere", to, switchTarget{id: to}, "--from"},
		{"unconfirmed", from, to, switchTarget{id: "k8s:boxes:changed"}, "--to"},
		{"unreachable", from, to, switchTarget{lookupErr: unavailable}, "identify target"},
		{"occupied", from, to, switchTarget{id: to, inspect: func() error { return errors.New("has sandboxes") }}, "has sandboxes"},
		{"unknown", from, to, switchTarget{id: to, inspect: func() error { return unavailable }}, "inventory unavailable"},
		{"recreated", from, to, switchTarget{id: to}, "--to"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "recreated" {
				tc.target.inspect = func() error { tc.target.id = "k8s:boxes:recreated"; return nil }
			}
			n, err := SwitchBackend(t.Context(), h.pool, &tc.target, tc.old, tc.next)
			if n != 0 || err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("switch returned %d, %v", n, err)
			}
			checkOriginal(t)
		})
	}
	if _, err := h.pool.Exec(t.Context(), `ALTER TABLE session_gate_tokens ADD CHECK (revoked_at IS NULL)`); err != nil {
		t.Fatal(err)
	}
	if _, err := SwitchBackend(t.Context(), h.pool, &switchTarget{id: to}, from, to); err == nil || !strings.Contains(err.Error(), "revoke") {
		t.Fatalf("gate failure: %v", err)
	}
	checkOriginal(t)
}

func TestSwitchBackendRetiresOnlyCloudGates(t *testing.T) {
	h, from := boundHarness(t)
	another, _ := pgtest.NewSession(t, h.pool, "cloud")
	byoc, _ := pgtest.NewSession(t, h.pool, "self_hosted")
	a, b, worker := h.mintGate(t, h.sid), h.mintGate(t, another), h.mintGate(t, byoc)
	target := &switchTarget{id: "docker:new"}
	ctx := t.Context()
	n, err := SwitchBackend(ctx, h.pool, target, from, target.id)
	if err != nil || n != 2 {
		t.Fatalf("retired %d: %v", n, err)
	}
	h.checkBinding(t, target.id)
	h.checkGate(t, a, "")
	h.checkGate(t, b, "")
	h.checkGate(t, worker, byoc)
	if _, err := h.exec.bindBackend(ctx); !errors.Is(err, errDifferentBackend) {
		t.Fatalf("old executor: %v", err)
	}
	h.exec.provider = namedBackend{Provider: h.prov, key: target.id}
	if _, err := h.exec.bindBackend(ctx); err != nil {
		t.Fatal(err)
	}
	next := h.mintGate(t, h.sid)
	if _, err := SwitchBackend(ctx, h.pool, target, from, target.id); err == nil {
		t.Fatal("repeated stale switch")
	}
	h.checkGate(t, next, h.sid)
}

func TestSwitchBackendExcludesReplicas(t *testing.T) {
	h := newHarness(t, &fakeSandbox{})
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	first, stop := context.WithCancel(ctx)
	defer stop()
	done := make(chan error, 1)
	go func() { done <- h.exec.Run(first) }()
	waitFor(t, func() bool { _, err := CurrentBackend(ctx, h.pool); return err == nil })
	from, _ := h.prov.BackendID(ctx)
	target := &switchTarget{id: "docker:new"}
	if _, err := SwitchBackend(ctx, h.pool, target, from, target.id); !errors.Is(err, errExecutorsActive) {
		t.Fatalf("switched while live: %v", err)
	}
	stop()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	target.inspect = func() error {
		if err := h.exec.Run(ctx); !errors.Is(err, errSwitching) {
			return errors.New("replica admitted during cutover")
		}
		if _, err := SwitchBackend(ctx, h.pool, target, from, target.id); !errors.Is(err, errExecutorsActive) {
			return errors.New("concurrent switch admitted")
		}
		return nil
	}
	if _, err := SwitchBackend(ctx, h.pool, target, from, target.id); err != nil {
		t.Fatal(err)
	}
	h.checkBinding(t, target.id)
}

func disconnectBackendLock(t *testing.T, ctx context.Context, h *harness) {
	t.Helper()
	var killed bool
	if err := h.pool.QueryRow(ctx, `SELECT pg_terminate_backend(pid) FROM pg_locks
        WHERE locktype='advisory' AND database=(SELECT oid FROM pg_database WHERE datname=current_database())
        AND classid='executor_backend'::regclass::oid AND objid=0 AND objsubid=2
        AND mode='ShareLock' AND granted`).Scan(&killed); err != nil || !killed {
		t.Fatalf("disconnect lock holder: %v %v", killed, err)
	}
}

func TestBackendLockLossStopsRun(t *testing.T) {
	h := newHarness(t, &fakeSandbox{})
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- h.exec.Run(ctx) }()
	waitFor(t, func() bool { _, err := CurrentBackend(ctx, h.pool); return err == nil })
	disconnectBackendLock(t, ctx, h)
	if err := <-done; err == nil || !strings.Contains(err.Error(), "lost sandbox backend lock") {
		t.Fatalf("lock loss: %v", err)
	}
}

func TestSwitchBackendWorkspaceContinuity(t *testing.T) {
	for _, ready := range []bool{true, false} {
		name := "lost"
		if ready {
			name = "checkpoint"
		}
		t.Run(name, func(t *testing.T) {
			ctx := fixtureWorkspace(t.Context())
			h, from := boundHarness(t)
			h.prov.sb.files = map[string]string{outputsDir + "/kept.txt": "last download"}
			h.prov.markRunning(h.sid)
			if err := observeInstance(ctx, h.pool, h.sid, h.prov.sb.InstanceID()); err != nil {
				t.Fatal(err)
			}
			h.enqueueIdleHarvest(t)
			h.stepOnce(t)
			files := h.fileRows(t)
			if len(files) != 1 || !files[0].downloadable {
				t.Fatalf("download fixture: %v", files)
			}
			if ready {
				setMarker(t, h, "ready", checkpointBlob(t, h, map[string]string{"workspace/recent": "latest"}))
			}
			pgtest.SetSessionStatus(t, h.pool, h.sid, "running")
			use := h.suspend(t, writeUse("after", "new"))[0]
			target := &switchTarget{id: "docker:new"}
			if _, err := SwitchBackend(ctx, h.pool, target, from, target.id); err != nil {
				t.Fatal(err)
			}
			if ready && checkpointMembers(t, h)["workspace/recent"] != "latest" {
				t.Fatal("lost checkpoint")
			}
			// Backend-local IDs can coincide. Only a restored checkpoint
			// establishes continuity after switching to an empty backend.
			sb := &fakeSandbox{}
			h.exec.provider = namedBackend{Provider: &fakeProvider{sb: sb}, key: target.id}
			if _, err := h.exec.bindBackend(ctx); err != nil {
				t.Fatal(err)
			}
			h.stepOnce(t)
			if ready {
				if state, _ := markerState(t, h); state != "consumed" || sb.files["/workspace/after"] != "new" {
					t.Fatalf("restore state=%s files=%v", state, sb.files)
				}
				return
			}
			h.checkToolPause(t, "", use.ID, "exhausted")
			result := h.toolResults(t)
			if len(result) != 1 || !result[0].IsError || !strings.Contains(resultText(result[0]), "workspace was reset") || sb.writes != 0 {
				t.Fatalf("old work ran: %+v, writes=%d", result, sb.writes)
			}
			if h.liveOf(t, queue.ToolExec) != 0 || h.liveOf(t, queue.ModelTurn) != 0 {
				t.Fatal("reset scheduled replay")
			}
			if rows := h.fileRows(t); len(rows) != 1 || rows[0].id != files[0].id || h.blobBytes(t, rows[0].id) != "last download" {
				t.Fatalf("download changed: %v", rows)
			}
		})
	}
}
