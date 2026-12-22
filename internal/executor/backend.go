package executor

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

var errDifferentBackend = errors.New("this database is bound to another sandbox backend; all Cloud executors must share one Docker engine or one Kubernetes namespace")

// Bind before the reaper, listener or any claim. Restarts never replace the binding.
func (e *Executor) bindBackend(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	key, err := e.provider.BackendID(ctx)
	if err != nil {
		return fmt.Errorf("identify sandbox backend: %w", err)
	}
	if strings.TrimSpace(key) == "" {
		return errors.New("empty sandbox backend ID")
	}
	// READ COMMITTED lets the conflict check wait for a concurrent startup
	// and the next statement see its committed binding. A stricter database
	// default can instead abort even a matching replica with SQLSTATE 40001.
	return pgx.BeginTxFunc(ctx, e.pool, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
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
}
