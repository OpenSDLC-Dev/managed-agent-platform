package sandboxtest

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sandbox"
)

type recordingReaper struct {
	sandbox.Provider
	seen     []domain.ID
	failures map[domain.ID]error
}

func (p *recordingReaper) Reap(ctx context.Context, id domain.ID) error {
	deadline, ok := ctx.Deadline()
	if !ok || time.Until(deadline) > 30*time.Second || ctx.Err() != nil {
		return errors.New("expected a live bounded cleanup context")
	}
	p.seen = append(p.seen, id)
	return p.failures[id]
}

func TestReapSessionsReportsErrorsAndContinues(t *testing.T) {
	a, b, c := domain.NewID(domain.PrefixSession), domain.NewID(domain.PrefixSession), domain.NewID(domain.PrefixSession)
	denied, unavailable := errors.New("denied"), errors.New("unavailable")
	p := &recordingReaper{failures: map[domain.ID]error{a: denied, b: unavailable}}
	err := ReapSessions(p, []string{a.String(), domain.NewID(domain.PrefixAgent).String(), "", b.String(), c.String()})
	if !errors.Is(err, denied) || !errors.Is(err, unavailable) || !strings.Contains(err.Error(), a.String()) || !strings.Contains(err.Error(), b.String()) || !strings.Contains(err.Error(), "invalid session") {
		t.Fatalf("missing cleanup errors: %v", err)
	}
	if !slices.Equal(p.seen, []domain.ID{a, b, c}) {
		t.Fatalf("reaped %v", p.seen)
	}
	if err := ReapSessions(p, []string{c.String()}); err != nil {
		t.Fatalf("repeat cleanup: %v", err)
	}
}
