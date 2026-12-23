//go:build clientcompat

package acceptance

import (
	"context"
	"maps"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/api"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/api/apitest"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/blob/blobtest"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/pgtest"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/queue"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/workspace"
)

// Run the unmodified worker on an acknowledged item with no pending tools.
func checkWorkerLease(t *testing.T, bin string, supportsHandoff bool) {
	for _, mode := range []string{"claim", "handoff", "stale"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			runWorkerLease(t, bin, mode, supportsHandoff)
		})
	}
}

func runWorkerLease(t *testing.T, bin, mode string, supportsHandoff bool) {
	ctx := workspace.WithID(t.Context(), workspace.Default)
	pool := pgtest.NewPool(t)
	sid, eid := pgtest.NewSession(t, pool, "self_hosted")
	key, err := api.IssueEnvironmentKey(ctx, pool, eid.String(), "worker")
	if err != nil {
		t.Fatal(err)
	}
	q := queue.New(pool)
	if _, err := q.Enqueue(ctx, pool, eid, sid, queue.ToolExec); err != nil {
		t.Fatal(err)
	}
	item, err := q.Poll(ctx, eid, time.Minute)
	if err != nil || item == nil {
		t.Fatalf("poll: item=%v err=%v", item, err)
	}
	if _, err := q.Ack(ctx, eid, item.ID); err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	run, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	cmd := exec.CommandContext(run, bin, "beta:worker", "run", "--workdir", dir, "--max-idle", "2m")
	cmd.Dir = dir
	cmd.Env = []string{
		"HOME=" + dir, "TMPDIR=" + dir,
		"ANTHROPIC_SESSION_ID=" + sid.String(),
		"ANTHROPIC_ENVIRONMENT_ID=" + eid.String(),
		"ANTHROPIC_WORK_ID=" + item.ID.String(),
		"ANTHROPIC_ENVIRONMENT_KEY=" + key,
	}

	first := queue.NoHeartbeat
	var prior string
	if mode != "claim" {
		claim, err := q.Heartbeat(ctx, eid, item.ID, queue.NoHeartbeat, 30)
		if err != nil {
			t.Fatal(err)
		}
		if !claim.LeaseExtended || claim.LastHeartbeat == nil {
			t.Fatal("initial owner failed to claim work")
		}
		prior = claim.LastHeartbeat.UTC().Format(time.RFC3339Nano)
		token := prior
		if mode == "stale" {
			token = claim.LastHeartbeat.UTC().Add(-time.Second).Format(time.RFC3339Nano)
		}
		cmd.Env = append(cmd.Env, "ANTHROPIC_WORK_LAST_HEARTBEAT="+token)
		if supportsHandoff {
			first = token
		}
	}
	rejected := mode == "stale" || mode == "handoff" && !supportsHandoff

	expiry := func() time.Time {
		t.Helper()
		var until time.Time
		if err := pool.QueryRow(ctx, "SELECT lease_expires_at FROM work_items WHERE id = $1", item.ID).Scan(&until); err != nil {
			t.Fatal(err)
		}
		return until
	}
	var priorExpiry time.Time
	if rejected {
		priorExpiry = expiry()
	}

	path := "/v1/environments/" + eid.String() + "/work/" + item.ID.String()
	h := api.NewHandler(pool, blobtest.Mem(), nil, nil, apitest.PasswordLogin(pool))
	var mu sync.Mutex
	var beats []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if rejected && r.URL.Path == path+"/stop" {
			t.Error("rejected worker tried to stop the current owner")
		}
		if r.URL.Path != path+"/heartbeat" {
			h.ServeHTTP(w, r)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		values := r.URL.Query()["expected_last_heartbeat"]
		if len(values) != 1 {
			t.Errorf("expected exactly one heartbeat precondition, got %d", len(values))
		}
		beats = append(beats, values...)
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, r)
		want := http.StatusOK
		if rejected {
			want = http.StatusPreconditionFailed
		}
		if rr.Code != want {
			t.Errorf("heartbeat HTTP %d, want %d", rr.Code, want)
		}
		// Ask for a graceful stop once the first beat has committed. The worker
		// must echo that beat on its next request to see the stop.
		if !rejected && rr.Code == http.StatusOK && len(beats) == 1 {
			if _, moved, err := q.Stop(ctx, eid, item.ID, false); err != nil || !moved {
				t.Errorf("stop: moved=%v err=%v", moved, err)
			}
		}
		maps.Copy(w.Header(), rr.Header())
		w.WriteHeader(rr.Code)
		_, _ = w.Write(rr.Body.Bytes())
	}))

	cmd.Env = append(cmd.Env, "ANTHROPIC_BASE_URL="+srv.URL)
	err = cmd.Run()
	srv.Close()
	// The worker can exit with either 0 or 1 after a 412.
	refusalExit := rejected && cmd.ProcessState != nil && cmd.ProcessState.ExitCode() == 1
	if run.Err() != nil || err != nil && !refusalExit {
		t.Fatalf("worker: %v (%v)", err, run.Err())
	}
	got, err := q.GetWork(ctx, eid, item.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.LastHeartbeat == nil {
		t.Fatal("missing heartbeat")
	}
	last := got.LastHeartbeat.UTC().Format(time.RFC3339Nano)
	if rejected {
		if !slices.Equal(beats, []string{first}) || got.State != "active" || last != prior {
			t.Fatalf("expected %q and unchanged active lease %q, got %v and %s %s", first, prior, beats, got.State, last)
		}
		if after := expiry(); !after.Equal(priorExpiry) {
			t.Errorf("rejected heartbeat changed the lease expiry from %v to %v", priorExpiry, after)
		}
		return
	}
	if !slices.Equal(beats, []string{first, last}) || got.State != "stopped" || last == prior {
		t.Fatalf("expected %q followed by %q and stop, got %v and %s", first, last, beats, got.State)
	}
}
