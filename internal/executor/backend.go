package executor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sandbox"
	"github.com/jackc/pgx/v5"
)

var errDifferentBackend = errors.New("this database is bound to another sandbox backend; all Cloud executors must share one Docker engine or one Kubernetes namespace")

// Bind before the reaper, listener or any claim. Restarts never replace the binding.
func (e *Executor) bindBackend(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	key, err := e.provider.BackendID(ctx)
	if err != nil {
		return "", fmt.Errorf("identify sandbox backend: %w", err)
	}
	if strings.TrimSpace(key) == "" {
		return "", errors.New("empty sandbox backend ID")
	}
	// READ COMMITTED lets the conflict check wait for a concurrent startup
	// and the next statement see its committed binding. A stricter database
	// default can instead abort even a matching replica with SQLSTATE 40001.
	err = pgx.BeginTxFunc(ctx, e.pool, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO executor_backend (backend_id) VALUES ($1) ON CONFLICT (singleton) DO NOTHING`, key); err != nil {
			return fmt.Errorf("bind sandbox backend: %w", err)
		}
		var matches bool
		if err := tx.QueryRow(ctx, `SELECT backend_id=$1 FROM executor_backend WHERE singleton`, key).Scan(&matches); err != nil {
			return fmt.Errorf("verify sandbox backend: %w", err)
		}
		if !matches {
			return errDifferentBackend
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	return key, nil
}

// A namespace or a daemon can be replaced at the same address while Run
// is waiting for a claim or a session lock. Validate before each poll and
// again before every operation that obtains or removes sandbox state.
type boundBackend struct {
	target sandbox.Provider
	id     string
	stop   context.CancelCauseFunc
}

func (b *boundBackend) BackendID(ctx context.Context) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	lookup, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	current, err := b.target.BackendID(lookup)
	if err != nil {
		err = fmt.Errorf("verify sandbox backend identity: %w", err)
	} else if current != b.id {
		err = errDifferentBackend
	}
	if err != nil {
		// Cancellation of a single work item must not stop other sessions.
		if ctx.Err() == nil {
			b.stop(err)
		}
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	return current, nil
}

func (b *boundBackend) Owned(ctx context.Context) ([]domain.ID, error) {
	if _, err := b.BackendID(ctx); err != nil {
		return nil, err
	}
	return b.target.Owned(ctx)
}

func (b *boundBackend) ExistingInstanceID(ctx context.Context, sid domain.ID) (string, error) {
	if _, err := b.BackendID(ctx); err != nil {
		return "", err
	}
	return b.target.ExistingInstanceID(ctx, sid)
}

func (b *boundBackend) Attach(ctx context.Context, sid domain.ID) (sandbox.Sandbox, error) {
	if _, err := b.BackendID(ctx); err != nil {
		return nil, err
	}
	return b.target.Attach(ctx, sid)
}

func (b *boundBackend) AttachLocal(ctx context.Context, sid domain.ID) (sandbox.Sandbox, error) {
	if _, err := b.BackendID(ctx); err != nil {
		return nil, err
	}
	return b.target.AttachLocal(ctx, sid)
}

func (b *boundBackend) Reap(ctx context.Context, sid domain.ID) error {
	if _, err := b.BackendID(ctx); err != nil {
		return err
	}
	return b.target.Reap(ctx, sid)
}

func (b *boundBackend) ReapLocked(ctx context.Context, sid domain.ID, guard sandbox.ReapGuard) error {
	if _, err := b.BackendID(ctx); err != nil {
		return err
	}
	return b.target.ReapLocked(ctx, sid, guard)
}

func (b *boundBackend) Export(ctx context.Context, sid domain.ID, instanceID, root string) (io.ReadCloser, error) {
	if _, err := b.BackendID(ctx); err != nil {
		return nil, err
	}
	return b.target.Export(ctx, sid, instanceID, root)
}

func (b *boundBackend) Provision(ctx context.Context, spec sandbox.Spec) (sandbox.Sandbox, error) {
	if _, err := b.BackendID(ctx); err != nil {
		return nil, err
	}
	return b.target.Provision(ctx, spec)
}
