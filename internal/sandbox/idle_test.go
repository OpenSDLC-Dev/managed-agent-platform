package sandbox_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os/exec"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sandbox"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sandbox/internal/execgroup"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sandbox/sandboxtest"
)

func TestSandboxActivityNeedsACompleteAnswer(t *testing.T) {
	for _, tc := range []struct {
		name   string
		result sandbox.ExecResult
		bare   bool
	}{
		{"no frame", sandbox.ExecResult{Stdout: "idle"}, true},
		{"cut short", sandbox.ExecResult{Stdout: "idle", StdoutTruncated: true}, false},
		{"failed", sandbox.ExecResult{Stdout: "idle", ExitCode: 1}, false},
		{"timed out", sandbox.ExecResult{Stdout: "idle", TimedOut: true}, false},
		{"absent", sandbox.ExecResult{}, false},
		{"unexpected", sandbox.ExecResult{Stdout: "busyidle"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := sandbox.CheckIdle(t.Context(), nil, func(ctx context.Context, argv []string, _ io.Reader, _ string) (sandbox.ExecResult, error) {
				deadline, ok := ctx.Deadline()
				if !ok || time.Until(deadline) > 2*time.Second || len(argv) != 5 || argv[1] != "-p" {
					t.Fatal("unbounded or unguarded check")
				}
				if tc.bare {
					return tc.result, nil
				}
				_, f, ok := sandboxtest.Unwrap(argv[3])
				if !ok {
					t.Fatal("unframed check")
				}
				return sandboxtest.Framed(f, tc.result), nil
			})
			if err == nil || errors.Is(err, sandbox.ErrSandboxBusy) {
				t.Fatalf("inconclusive check returned %v", err)
			}
		})
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	err := sandbox.CheckIdle(ctx, nil, func(_ context.Context, argv []string, _ io.Reader, _ string) (sandbox.ExecResult, error) {
		cancel()
		_, f, _ := sandboxtest.Unwrap(argv[3])
		return sandboxtest.Framed(f, sandbox.ExecResult{Stdout: "idle"}), nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("late reply after cancellation: %v", err)
	}
}

// A process may fork after the shell expands its /proc glob and die
// before its stat is read. A FIFO lets the child appear at exactly that
// point. Use a private proc tree so the schedule is reproducible.
func TestSandboxActivityNeedsAStableScan(t *testing.T) {
	const setup = `set -e
mkdir -p proc/{self,200000}
: >proc/self/stat
: >proc/self/environ
`
	for _, tc := range []struct {
		name, script string
		busy         bool
	}{
		{"unrelated", `echo '200000 (other) S 1 200000 200000 0' >proc/200000/stat
printf 'LANG=C\0' >proc/200000/environ
`, false},
		{"unreadable", `echo '200000 (worker) S 1 200000 200000 0' >proc/200000/stat
`, true},
		{"handoff", `mkfifo proc/200000/stat
(
 exec 3>proc/200000/stat
 mkdir proc/200001
 echo '200001 (child) S 1 200000 200000 0' >proc/200001/stat
 printf '__map_exec_group=/tmp/.map-exec-0123456789abcdef:200000\0' >proc/200001/environ
 echo '200000 (parent) Z 1 200000 200000 0' >proc/dead
 mv proc/dead proc/200000/stat
 cat proc/200000/stat >&3
) &
`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := sandbox.CheckIdle(t.Context(), nil, func(ctx context.Context, argv []string, _ io.Reader, _ string) (sandbox.ExecResult, error) {
				script := setup + tc.script + strings.ReplaceAll(argv[3], "/proc/", "proc/")
				cmd := exec.CommandContext(ctx, "/bin/bash", "-p", "-c", script)
				cmd.Dir = t.TempDir()
				var stderr bytes.Buffer
				cmd.Stderr = &stderr
				out, err := cmd.Output()
				if err != nil {
					t.Fatalf("probe exited: %v %s", err, stderr.String())
				}
				return sandbox.ExecResult{Stdout: string(out), Stderr: stderr.String()}, nil
			})
			var want error
			if tc.busy {
				want = sandbox.ErrSandboxBusy
			}
			if !errors.Is(err, want) || errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("busy=%v: %v", tc.busy, err)
			}
		})
	}
}

func TestSandboxActivityIncludesCleanup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		var cleaned bool
		err := sandbox.CheckIdle(t.Context(), nil, func(ctx context.Context, _ []string, _ io.Reader, state string) (sandbox.ExecResult, error) {
			<-ctx.Done()
			execgroup.Cancel(ctx, state, func(clean context.Context, _ []string) {
				if clean.Err() != nil {
					t.Fatal("no budget for cleanup")
				}
				cleaned = true
				<-clean.Done()
			})
			return sandbox.ExecResult{}, ctx.Err()
		})
		if !errors.Is(err, sandbox.ErrSandboxBusy) || !errors.Is(err, context.DeadlineExceeded) || !cleaned || time.Since(start) > 2*time.Second {
			t.Fatalf("cleanup=%v elapsed=%v err=%v", cleaned, time.Since(start), err)
		}
	})
}
