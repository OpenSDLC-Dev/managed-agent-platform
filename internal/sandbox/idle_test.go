package sandbox_test

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sandbox"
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

func TestSandboxActivityBoundsAStuckCheck(t *testing.T) {
	err := sandbox.CheckIdle(t.Context(), nil, func(ctx context.Context, _ []string, _ io.Reader, _ string) (sandbox.ExecResult, error) {
		<-ctx.Done()
		return sandbox.ExecResult{}, ctx.Err()
	})
	if !errors.Is(err, sandbox.ErrSandboxBusy) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("wait exhausted: %v", err)
	}
}
