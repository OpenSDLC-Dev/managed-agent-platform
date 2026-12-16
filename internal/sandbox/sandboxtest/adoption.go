package sandboxtest

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sandbox"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sandbox/shell"
)

// Reattach while a command still owns the workspace. No cancellation
// reaches the first invocation, just as when its client disappears.
func waitForIdleSandbox(t *testing.T, sb sandbox.Sandbox, h Harness, sid domain.ID) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		res, err := sb.Exec(ctx, sandbox.ExecRequest{Command: `
printf started > /workspace/state
while [ ! -e /tmp/release ]; do sleep 0.05; done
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
	// When the write finishes within the grace period, both observers
	// must see the workspace become idle without waiting for one another.
	observed := make(chan error, 2)
	for _, observer := range []sandbox.Sandbox{sb, peer} {
		go func() { observed <- observer.WaitIdle(ctx) }()
	}
	released := make(chan error, 1)
	timer := time.AfterFunc(200*time.Millisecond, func() { released <- sb.WriteFile(ctx, "/tmp/release", []byte("ok")) })
	defer timer.Stop()
	for range 2 {
		if err := <-observed; err != nil {
			t.Errorf("concurrent idle check: %v", err)
		}
	}
	if b, err := peer.ReadFile(ctx, "/workspace/state"); err != nil || string(b) != "done" {
		t.Fatalf("adopted before the write finished: %q %v", b, err)
	}
	if err := <-released; err != nil {
		t.Fatal(err)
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
	start := shell.Request{Command: "sleep 60 </dev/null >/dev/null 2>&1 & echo $! >/tmp/job", Timeout: 10 * time.Second}
	res, err := shell.Run(ctx, sb, sid, domain.NewID("sevt"), start)
	if err != nil || res.ExitCode != 0 || res.TimedOut {
		t.Fatalf("background job: %+v %v", res, err)
	}
	if err := sb.WaitIdle(ctx); err != nil {
		t.Fatalf("a confirmed bash job blocked the next call: %v", err)
	}
	check := shell.Request{Restart: true, Command: "kill -0 $(cat /tmp/job)", Timeout: 10 * time.Second}
	res, err = shell.Run(ctx, sb, sid, domain.NewID("sevt"), check)
	if err != nil || res.ExitCode != 0 || res.TimedOut {
		t.Fatalf("the job did not survive: %+v %v", res, err)
	}
	if err := sb.WaitIdle(ctx); err != nil {
		t.Fatalf("a shell reset lost the confirmation: %v", err)
	}
	lost := errors.New("missing shell reply")
	if _, err := shell.Run(ctx, lostShellReply{sb, lost}, sid, domain.NewID("sevt"), start); !errors.Is(err, lost) {
		t.Fatalf("did not lose a completed command's reply: %v", err)
	}
	if err := sb.WaitIdle(ctx); !errors.Is(err, sandbox.ErrSandboxBusy) {
		t.Fatalf("an unconfirmed group was treated as a known background job: %v", err)
	}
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
