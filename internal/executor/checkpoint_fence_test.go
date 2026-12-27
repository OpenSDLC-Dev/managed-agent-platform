package executor

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/blob"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/gatetoken"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sandbox"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/workspace"
)

type interruptedReap struct {
	sandbox.Provider
	before func()
}

func (p *interruptedReap) ReapLocked(ctx context.Context, sid domain.ID, guard sandbox.ReapGuard) error {
	if f := p.before; f != nil {
		p.before = nil
		f()
	}
	return p.Provider.ReapLocked(ctx, sid, guard)
}

type interruptedUpload struct {
	blob.Store
	before func(string)
}

func (b *interruptedUpload) Put(ctx context.Context, key string, r io.Reader, n int64, kind string) error {
	if f := b.before; f != nil {
		b.before = nil
		f(key)
	}
	return b.Store.Put(ctx, key, r, n, kind)
}

// Pause one holder at each external side effect. Its successor restores and
// consumes a checkpoint before the interrupted operation returns. The fake
// keeps the same instance ID so identity checks alone cannot pass this test.
func TestGateMigrationFencesLostLock(t *testing.T) {
	for _, stage := range []string{"upload", "reap"} {
		t.Run(stage, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(fixtureWorkspace(t.Context()), 20*time.Second)
			defer cancel()
			h := newHarness(t, &fakeSandbox{})
			h.exec.cfg.GateImage = "gate:1"
			h.exec.cfg.ControlplaneURL = "http://cp"
			p := &interruptedReap{Provider: h.prov}
			b := &interruptedUpload{Store: h.blobs}
			h.exec.provider, h.exec.blobs = p, b
			h.prov.owned = []domain.ID{h.sid}
			export := func(text string) {
				h.prov.exports = map[string][]byte{"/workspace": exportTar(t, map[string]string{"workspace/file": text}, nil)}
			}
			export("old")
			var lock *pgxpool.Conn
			var token, winner, late string
			h.prov.provisionHook = func(spec sandbox.Spec) (sandbox.Sandbox, error) {
				minter := spec.Gate.TokenMinter.(gateTokenMinter)
				if len(h.prov.reapedSnapshot()) == 0 {
					if lock == nil {
						lock = minter.locked
					}
					return nil, sandbox.ErrGateShapeMismatch
				}
				if token == "" {
					token = minter.Generate()
					if err := minter.Persist(ctx, h.sid, token); err != nil {
						return nil, err
					}
				}
				return h.prov.sb, nil
			}
			provision := func() (sandbox.Sandbox, error) {
				return h.exec.provisionSandbox(ctx, h.sid, sessionRun{networking: domain.Networking{Type: domain.NetUnrestricted}}, func() {})
			}
			takeover := func() {
				t.Helper()
				if err := lock.Conn().Close(ctx); err != nil {
					t.Fatal(err)
				}
				export("winner")
				sb, err := provision()
				if err != nil {
					t.Fatal(err)
				}
				state, key := markerState(t, h)
				if state != "consumed" {
					t.Fatalf("successor marker = %q", state)
				}
				winner = key
				if err := sb.WriteFile(ctx, "/workspace/file", []byte("new")); err != nil {
					t.Fatal(err)
				}
			}
			if stage == "upload" {
				b.before = func(key string) { late = key; takeover() }
			} else {
				p.before = takeover
			}
			if sb, err := provision(); err == nil || sb != nil || winner == "" || ctx.Err() != nil {
				t.Fatalf("stale provision returned a handle or missed the handoff: %v", err)
			}
			if state, key := markerState(t, h); state != "consumed" || key != winner {
				t.Fatalf("late publication changed marker: %q, %q", state, key)
			}
			if stage == "upload" {
				if late == winner || checkpointMembers(t, h)["workspace/file"] != "winner" {
					t.Fatal("late upload overwrote the successor checkpoint")
				}
				assertCheckpointDebt(t, h, late, true)
			}
			assertCheckpointDebt(t, h, winner, false)
			if id, err := gatetoken.Authenticate(ctx, h.pool, token); err != nil || id != h.sid.String() {
				t.Fatalf("successor gate lost: %v", err)
			}
			if _, err := provision(); err != nil {
				t.Fatal(err)
			}
			if len(h.prov.reapedSnapshot()) != 1 || h.prov.sb.files["/workspace/file"] != "new" {
				t.Fatal("delayed reap removed or rewound the replacement")
			}
		})
	}
}

func assertCheckpointDebt(t *testing.T, h *harness, key string, want bool) {
	t.Helper()
	var owed bool
	err := h.pool.QueryRow(t.Context(), `SELECT EXISTS(SELECT 1 FROM pending_object_deletes WHERE object_key=$1)`, key).Scan(&owed)
	if err != nil || owed != want {
		t.Fatalf("checkpoint %q owed=%t, want %t: %v", key, owed, want, err)
	}
}

func TestCheckpointPublicationConditions(t *testing.T) {
	for _, tc := range []string{"expired", "claimed", "moved", "reset", "ready", "foreign", "unbound"} {
		t.Run(tc, func(t *testing.T) {
			h := newHarness(t, &fakeSandbox{})
			sid := h.sid
			ctx := fixtureWorkspace(t.Context())
			exec := func(stmt string, args ...any) {
				t.Helper()
				tag, err := h.pool.Exec(ctx, stmt, args...)
				if err != nil || tag.RowsAffected() != 1 {
					t.Fatalf("prepare %s: %v %v", tc, tag, err)
				}
			}
			if tc == "ready" {
				setMarker(t, h, "ready", blob.SessionCheckpointKey(sid.String()))
			}
			if tc == "foreign" {
				ctx = workspace.WithID(ctx, "another")
			}
			if tc == "unbound" {
				ctx = t.Context()
			}
			before, keyBefore := markerState(t, h)
			conn, err := h.exec.lockSandbox(ctx, sid)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Release()
			defer unlockSession(conn, sid)
			key := blob.NewSessionCheckpointKey(sid.String())
			hold := time.Hour
			if tc == "expired" {
				hold = -time.Second
			}
			due, err := reserveCheckpoint(ctx, conn, key, hold)
			if err != nil {
				t.Fatal(err)
			}
			switch tc {
			case "claimed":
				// The sweeper reschedules a key before calling the store.
				exec(`UPDATE pending_object_deletes SET next_attempt_at=next_attempt_at+interval '1 minute' WHERE object_key=$1`, key)
			case "moved", "reset":
				id := "original"
				if tc == "moved" {
					id = "successor"
				}
				exec(`INSERT INTO session_sandbox_instances(workspace_id,session_id,instance_id,reset_pending) VALUES($1,$2,$3,$4)`, workspace.Default, sid, id, tc == "reset")
			}
			err = publishCheckpoint(ctx, conn, sid, "original", key, due)
			if err == nil || errors.Is(err, errCaptureSessionDeleted) {
				t.Fatalf("unsafe publication result: %v", err)
			}
			if after, keyAfter := markerState(t, h); after != before || keyBefore != keyAfter {
				t.Fatalf("changed checkpoint: %s %q", after, keyAfter)
			}
			assertCheckpointDebt(t, h, key, true)
		})
	}
}
