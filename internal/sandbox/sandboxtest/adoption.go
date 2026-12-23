package sandboxtest

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sandbox"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sandbox/internal/execgroup"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sandbox/shell"
)

// Reattach while a command still owns the workspace. No cancellation
// reaches the first invocation, just as when its client disappears.
func waitForIdleSandbox(t *testing.T, sb sandbox.Sandbox, h Harness, sid domain.ID) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		// Wait for two CheckIdle groups (bash -p -c script map-idle)
		// before finishing the write. Each probe forks a subshell, so count
		// only its group leader. Check both again just before publishing.
		// Otherwise one early success can hide behind a slower observer.
		// A release sent by a separate exec can outlast the probes.
		res, err := sb.Exec(context.WithoutCancel(ctx), sandbox.ExecRequest{Command: `
printf started > /workspace/state
idle_probe() {
  local info group
  local -a args
  IFS= read -r info < "$1/stat" || return 1
  read -r _ _ group _ <<< "${info##*) }"
  [[ $1 == "/proc/$group" ]] || return 1
  mapfile -d '' -t args < "$1/cmdline" || return 1
  [[ ${args[4]-} == map-idle ]]
}
while :; do
  probes=()
  for proc in /proc/[0-9]*; do
    if idle_probe "$proc" 2>/dev/null; then probes+=("$proc"); fi
  done
  if (( ${#probes[@]} == 2 )); then
    sleep 0.1
    if idle_probe "${probes[0]}" 2>/dev/null && idle_probe "${probes[1]}" 2>/dev/null; then break; fi
  fi
  sleep 0.02
done
printf done > /workspace/state`, Timeout: 20 * time.Second})
		if err == nil && (res.ExitCode != 0 || res.TimedOut) {
			err = errors.New("previous command did not finish normally")
		}
		done <- err
	}()
	for {
		if b, err := sb.ReadFile(ctx, "/workspace/state"); err == nil && string(b) == "started" {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("previous command ended too soon: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(50 * time.Millisecond):
		}
	}
	peer, err := h.Provider.Attach(ctx, sid)
	if err != nil {
		t.Fatal(err)
	}
	if err := peer.WaitIdle(ctx); !errors.Is(err, sandbox.ErrSandboxBusy) {
		t.Fatalf("adopted while busy: %v", err)
	}
	if b, err := peer.ReadFile(ctx, "/workspace/state"); err != nil || string(b) != "started" {
		t.Fatalf("workspace changed: %q %v", b, err)
	}
	// Both observers must see the command finish while they wait.
	observed := make(chan error, 2)
	for _, observer := range []sandbox.Sandbox{sb, peer} {
		go func() {
			// One probe can expire before the other observer starts.
			// Keep both looking for the overlap, bounded by the test context.
			for {
				err := observer.WaitIdle(ctx)
				if !errors.Is(err, sandbox.ErrSandboxBusy) || ctx.Err() != nil {
					observed <- err
					return
				}
			}
		}()
	}
	for range 2 {
		if err := <-observed; err != nil {
			t.Errorf("concurrent idle check: %v", err)
		}
	}
	if b, err := peer.ReadFile(ctx, "/workspace/state"); err != nil || string(b) != "done" {
		t.Fatalf("adopted before the write finished: %q %v", b, err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := peer.WaitIdle(ctx); err != nil {
		t.Fatalf("idle after adoption: %v", err)
	}

	checkBackgroundAdoption(t, ctx, peer, sid)
}

// A bash tool can leave a background service running. A successful
// foreground call acknowledges only that invocation's surviving jobs.
func checkBackgroundAdoption(t *testing.T, ctx context.Context, sb sandbox.Sandbox, sid domain.ID) {
	t.Helper()
	const job = "sleep 60 </dev/null >/dev/null 2>&1 & echo $! >/tmp/job"
	const nested = "bash -c '" + job + "'"
	for _, command := range []string{job, nested, "(" + job + ")", job + "; disown", "set -f; " + nested, "GLOBIGNORE=\"*\"; " + nested} {
		start := shell.Request{Command: command, Timeout: 10 * time.Second}
		res, err := shell.Run(ctx, sb, sid, domain.NewID("sevt"), start)
		if err != nil || res.ExitCode != 0 || res.TimedOut {
			t.Fatalf("background job %q: %+v %v", command, res, err)
		}
		if err := sb.WaitIdle(ctx); err != nil {
			t.Fatalf("a confirmed bash job %q blocked the next call: %v", command, err)
		}
		check := shell.Request{Restart: true, Command: "kill -0 $(cat /tmp/job)", Timeout: 10 * time.Second}
		res, err = shell.Run(ctx, sb, sid, domain.NewID("sevt"), check)
		if err != nil || res.ExitCode != 0 || res.TimedOut {
			t.Fatalf("the job %q did not survive: %+v %v", command, res, err)
		}
	}
	if err := sb.WaitIdle(ctx); err != nil {
		t.Fatalf("a shell reset lost the confirmation: %v", err)
	}
	start := shell.Request{Command: nested, Timeout: 10 * time.Second}
	// The foreground result and snapshot have already been confirmed
	// when the background receipt is published. Lose only its reply.
	pending := &lostReceiptReply{Sandbox: sb}
	res, err := shell.Run(ctx, pending, sid, domain.NewID("sevt"), start)
	if err != nil || res.ExitCode != 0 || res.TimedOut || !pending.lost {
		t.Fatalf("lost receipt changed the completed command: %+v %v lost=%v", res, err, pending.lost)
	}
	if err := sb.WaitIdle(ctx); err != nil {
		t.Fatalf("landed receipt blocked adoption: %v", err)
	}

	lost := errors.New("missing shell reply")
	if _, err := shell.Run(ctx, lostShellReply{sb, lost}, sid, domain.NewID("sevt"), start); !errors.Is(err, lost) {
		t.Fatalf("did not lose a completed command's reply: %v", err)
	}
	if err := sb.WaitIdle(ctx); !errors.Is(err, sandbox.ErrSandboxBusy) {
		t.Fatalf("an unconfirmed group was treated as a known background job: %v", err)
	}
}

type lostReceiptReply struct {
	sandbox.Sandbox
	lost bool
}

func (s *lostReceiptReply) WriteFile(ctx context.Context, path string, data []byte) error {
	if err := s.Sandbox.WriteFile(ctx, path, data); err != nil {
		return err
	}
	if strings.Contains(path, "/"+execgroup.BackgroundPrefix) {
		s.lost = true
		return errors.New("lost receipt reply")
	}
	return nil
}

type lostShellReply struct {
	sandbox.Sandbox
	lost error
}

func (s lostShellReply) Exec(ctx context.Context, req sandbox.ExecRequest) (sandbox.ExecResult, error) {
	res, err := s.Sandbox.Exec(ctx, req)
	if err == nil && res.ExitCode == 0 && !res.TimedOut {
		return sandbox.ExecResult{}, s.lost
	}
	return res, err
}

// A write may have no cancellation signal. Its process still owns the
// workspace until the last byte arrives and the file has been replaced.
func waitForStreamingWrite(t *testing.T, sb sandbox.Sandbox) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	const path = "/workspace/stream"
	if err := sb.WriteFile(ctx, path, []byte("old")); err != nil {
		t.Fatal(err)
	}
	r, w := io.Pipe()
	defer r.Close()
	defer w.Close()
	done := make(chan error, 1)
	go func() {
		done <- sb.WriteFileStream(context.WithoutCancel(ctx), path, io.MultiReader(strings.NewReader("par"), r), 4)
	}()
	for {
		probe, err := sb.Exec(ctx, sandbox.ExecRequest{Command: "test -s /workspace/" + sandbox.TempPrefix + "*", Timeout: 3 * time.Second})
		if err != nil {
			t.Fatal(err)
		}
		if probe.ExitCode == 0 {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("write ended before final byte: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(25 * time.Millisecond):
		}
	}
	if err := sb.WaitIdle(ctx); !errors.Is(err, sandbox.ErrSandboxBusy) {
		t.Fatalf("adopted during file transfer: %v", err)
	}
	if b, err := sb.ReadFile(ctx, path); err != nil || string(b) != "old" {
		t.Fatalf("partial file: %q %v", b, err)
	}
	go func() { _, err := io.WriteString(w, "t"); w.CloseWithError(err) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if err := sb.WaitIdle(ctx); err != nil {
		t.Fatal(err)
	}
	if b, err := sb.ReadFile(ctx, path); err != nil || string(b) != "part" {
		t.Fatalf("completed file: %q %v", b, err)
	}
}
