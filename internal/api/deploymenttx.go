package api

import (
	"context"
	"log/slog"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/store"
)

// A deployment prepares its session and file rubric before reserving a slot.
// A session can own its new keys once COMMIT is sent. A discarded
// session can never own them, even if the failed run commits.
type deploymentTx struct {
	store.ObjectDeleteTx
	unpublished []string
	queued      bool
	deletes     *ObjectDeleteQueue
}

func (s *server) beginDeployment(ctx context.Context) (*deploymentTx, error) {
	tx, err := store.BeginObjectDelete(ctx, s.pool)
	if err != nil {
		return nil, err
	}
	return &deploymentTx{ObjectDeleteTx: tx, deletes: s.objectDeletes}, nil
}

// Roll back the provisional rows before retiring any new snapshots. Even a
// committed run can no longer publish those keys after this savepoint rollback.
func (tx *deploymentTx) discardSession(ctx context.Context) error {
	if _, err := tx.Exec(ctx, "ROLLBACK TO SAVEPOINT fire"); err != nil {
		return err
	}
	if len(tx.unpublished) == 0 {
		return nil
	}
	if err := store.EnqueueObjectDeletes(ctx, tx, tx.unpublished); err != nil {
		return err
	}
	tx.queued = true
	return nil
}

func (tx *deploymentTx) Commit(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	pending := tx.unpublished
	tx.unpublished = nil
	err := tx.ObjectDeleteTx.Commit(ctx)
	switch {
	case err == nil:
		if tx.queued {
			tx.deletes.Wake()
		}
	case tx.queued || pgconn.SafeToRetry(err) || commitRejected(err):
		// With the session discarded only the queue write is ambiguous.
		// Enqueuing that key twice is safe. For a live session we need proof
		// that COMMIT was never sent or the server rejected it.
		tx.unpublished = pending
	}
	return err
}

func (s *server) rollbackDeployment(ctx context.Context, tx *deploymentTx) {
	if len(tx.unpublished) == 0 {
		_ = tx.Rollback(ctx)
		return
	}
	// Canceling a blocked statement may close the connection before
	// Rollback. Without a COMMIT there is still no possible published row.
	// Release the old connection before asking the pool for a new one.
	ctx = context.WithoutCancel(ctx)
	dbCtx, cancel := context.WithTimeout(ctx, objectDeleteCallBudget/2)
	_ = tx.Rollback(dbCtx)
	err := s.enqueueUnpublishedRubrics(dbCtx, tx.unpublished)
	cancel()
	if err == nil {
		s.objectDeletes.Wake()
		return
	}
	// A stalled queue must leave time for an independent storage call.
	slog.WarnContext(ctx, "could not enqueue rolled-back rubric snapshots", "err", err)
	fallback, stop := context.WithTimeout(ctx, objectDeleteCallBudget/2)
	defer stop()
	for _, key := range tx.unpublished {
		s.discardUncommittedObject(fallback, key)
	}
}

func (s *server) enqueueUnpublishedRubrics(ctx context.Context, keys []string) error {
	cleanup, err := store.BeginObjectDelete(ctx, s.pool)
	if err != nil {
		return err
	}
	defer func() { _ = cleanup.Rollback(ctx) }()
	if err := store.EnqueueObjectDeletes(ctx, cleanup, keys); err != nil {
		return err
	}
	return cleanup.Commit(ctx)
}
