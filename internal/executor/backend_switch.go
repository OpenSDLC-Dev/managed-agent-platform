package executor

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/gatetoken"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/store"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// The two-integer key space is separate from the bigint session and migration
// locks. The relation OID scopes the lock to the installation's schema.
const backendLock = `('executor_backend'::regclass::oid::int, 0)`

var (
	errBackendLockLost = errors.New("lost sandbox backend lock")
	errSwitching       = errors.New("sandbox backend switch in progress")
	errExecutorsActive = errors.New("stop all Cloud executors before switching the sandbox backend")
	errUnbound         = errors.New("no sandbox backend is bound yet")
)

// Keep a shared lock from before binding through the last worker and reap.
// Use a dedicated session so an idle replica neither pins a pool slot nor
// holds a transaction open. Losing that session must stop the executor.
func (e *Executor) holdBackend(ctx context.Context, stop context.CancelCauseFunc) (func(), error) {
	start, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	pooled, err := e.pool.Acquire(start)
	if err != nil {
		return nil, err
	}
	conn := pooled.Hijack()
	var locked bool
	closeConn := func() {
		end, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if locked {
			// Close can return while PostgreSQL still holds the session lock.
			// Wait for release on a healthy connection. A broken connection
			// still drops its lock when the server observes the disconnect.
			if _, err := conn.Exec(end, `SELECT pg_advisory_unlock_shared`+backendLock); err != nil {
				// On timeout pgx can defer the disconnect until its separate
				// cancellation request finishes, even after Close returns.
				_ = conn.PgConn().Conn().Close()
			}
		}
		_ = conn.Close(end)
	}
	if err := conn.QueryRow(start, `SELECT pg_try_advisory_lock_shared`+backendLock).Scan(&locked); err != nil {
		closeConn()
		return nil, fmt.Errorf("lock sandbox backend: %w", err)
	}
	if !locked {
		closeConn()
		return nil, errSwitching
	}
	watch, finish := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		for watch.Err() == nil {
			if _, err := conn.WaitForNotification(watch); err != nil {
				if watch.Err() == nil {
					stop(fmt.Errorf("%w: %w", errBackendLockLost, err))
				}
				return
			}
		}
	}()
	return func() {
		finish()
		<-done
		closeConn()
	}, nil
}

// BackendTarget exposes only the operations needed before switching. The
// maintenance command never claims, provisions or removes a sandbox.
type BackendTarget interface {
	BackendID(context.Context) (string, error)
	CheckEmpty(context.Context) error
}

// CurrentBackend reads a migrated installation without claiming it.
func CurrentBackend(ctx context.Context, pool *pgxpool.Pool) (string, error) {
	var current string
	err := pgx.BeginTxFunc(ctx, pool, pgx.TxOptions{IsoLevel: pgx.ReadCommitted, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		if err := store.CheckExistingBinding(ctx, tx); err != nil {
			return err
		}
		err := tx.QueryRow(ctx, `SELECT backend_id FROM executor_backend WHERE singleton`).Scan(&current)
		if errors.Is(err, pgx.ErrNoRows) {
			return errUnbound
		}
		return err
	})
	return current, err
}

// SwitchBackend is an offline compare-and-swap. Keep ready checkpoints and
// published downloads. Instance IDs only establish continuity on one backend.
func SwitchBackend(ctx context.Context, pool *pgxpool.Pool, target BackendTarget, from, to string) (int64, error) {
	if strings.TrimSpace(from) == "" || strings.TrimSpace(to) == "" || from == to {
		return 0, errors.New("switch requires two distinct sandbox backend IDs")
	}
	verifyTarget := func() error {
		id, err := target.BackendID(ctx)
		if err != nil {
			return fmt.Errorf("identify target sandbox backend: %w", err)
		}
		if id != to {
			return errors.New("target sandbox backend differs from --to")
		}
		return nil
	}
	var revoked int64
	err := pgx.BeginTxFunc(ctx, pool, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		if err := store.CheckExistingBinding(ctx, tx); err != nil {
			return err
		}
		var exclusive bool
		if err := tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock`+backendLock).Scan(&exclusive); err != nil {
			return err
		}
		if !exclusive {
			return errExecutorsActive
		}
		if err := verifyTarget(); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `UPDATE executor_backend SET backend_id=$2 WHERE singleton AND backend_id=$1`, from, to)
		if err != nil {
			return fmt.Errorf("replace sandbox backend: %w", err)
		}
		if tag.RowsAffected() != 1 {
			return errors.New("current sandbox backend differs from --from or is unbound")
		}
		// A legacy row may have no ID. Only a ready checkpoint can bridge
		// backends. A missing layer already reported by grading (needs_tool
		// with no instance) needs no second notice.
		if _, err := tx.Exec(ctx, `UPDATE session_sandbox_instances i
            SET instance_id=NULL, reset_pending=true
            FROM sessions s JOIN environments e ON e.workspace_id=s.workspace_id AND e.id=s.environment_id
            WHERE i.workspace_id=s.workspace_id AND i.session_id=s.id AND e.kind='cloud'
              AND s.archived_at IS NULL AND s.status <> 'terminated'
              AND (i.instance_id IS NOT NULL OR i.output_state <> 'needs_tool')
              AND NOT EXISTS (SELECT 1 FROM session_checkpoints c WHERE c.session_id=s.id AND c.state='ready')`); err != nil {
			return fmt.Errorf("invalidate old sandbox instances: %w", err)
		}
		revoked, err = gatetoken.RevokeCloud(ctx, tx)
		if err != nil {
			return fmt.Errorf("revoke old Cloud gate tokens: %w", err)
		}
		if err := target.CheckEmpty(ctx); err != nil {
			return fmt.Errorf("verify empty sandbox backend: %w", err)
		}
		// A namespace can be recreated under its original name during the scan.
		return verifyTarget()
	})
	if err != nil {
		return 0, err
	}
	return revoked, nil
}
