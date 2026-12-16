package sandboxtest

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sandbox"
)

// SessionProvider serves a distinct sandbox for each test session.
type SessionProvider struct {
	sandbox.Provider
	Sandboxes map[domain.ID]sandbox.Sandbox
}

func (p SessionProvider) Provision(_ context.Context, s sandbox.Spec) (sandbox.Sandbox, error) {
	sb := p.Sandboxes[s.SessionID]
	if sb == nil {
		return nil, sandbox.ErrNotFound
	}
	return sb, nil
}

// Hold the writer even if its caller has cancelled it. The owner of the
// test always releases it before waiting for Run to exit.
type HeldWrite struct {
	sandbox.Sandbox
	Entered chan context.Context
	release chan struct{}
}

func (h *HeldWrite) WriteFile(ctx context.Context, path string, data []byte) error {
	select {
	case h.Entered <- ctx:
	default:
	}
	<-h.release
	if err := ctx.Err(); err != nil {
		return err
	}
	return h.Sandbox.WriteFile(ctx, path, data)
}

func (h *HeldWrite) Wait(t *testing.T) context.Context {
	t.Helper()
	select {
	case ctx := <-h.Entered:
		return ctx
	case <-time.After(5 * time.Second):
		t.Fatal("write did not start")
		return nil
	}
}

func HoldWrite(sb sandbox.Sandbox) *HeldWrite {
	return &HeldWrite{Sandbox: sb, Entered: make(chan context.Context, 1), release: make(chan struct{})}
}

func (h *HeldWrite) Resume() {
	select {
	case <-h.release:
	default:
		close(h.release)
	}
}

// CheckDrain holds both sessions past cancellation. Run must cancel both
// writes and wait for the last one before the caller can close the provider.
func CheckDrain(t *testing.T, cancel context.CancelFunc, done <-chan error, a, b *HeldWrite) {
	t.Helper()
	defer func() {
		cancel()
		a.Resume()
		b.Resume()
		if done == nil {
			return
		}
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(5 * time.Second):
			t.Error("Run did not drain after the last write returned")
		}
	}()
	first, second := a.Wait(t), b.Wait(t)
	cancel()
	for _, ctx := range []context.Context{first, second} {
		select {
		case <-ctx.Done():
		case <-time.After(5 * time.Second):
			t.Fatal("write was not cancelled")
		}
	}
	a.Resume()
	select {
	case err := <-done:
		done = nil
		t.Fatalf("Run exited before the last write returned: %v", err)
	case <-time.After(150 * time.Millisecond):
	}
}

// ReapSessions uses the same provider that created the fixtures. A session
// that never ran a tool has nothing to reap. Report failures after trying all.
func ReapSessions(p sandbox.Provider, sessions []string) error {
	var failures error
	for _, id := range sessions {
		sid := domain.ID(id)
		if !sid.Valid() || !sid.HasPrefix(domain.PrefixSession) {
			failures = errors.Join(failures, fmt.Errorf("refusing to reap invalid session %q", id))
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		err := p.Reap(ctx, sid)
		cancel()
		if err != nil {
			failures = errors.Join(failures, fmt.Errorf("reap test session %s: %w", sid, err))
		}
	}
	return failures
}
