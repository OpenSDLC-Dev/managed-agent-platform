package api

import (
	"context"
	"errors"
	"log/slog"

	"github.com/jackc/pgx/v5"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/store"
)

// A deployment prepares its session and file rubric before reserving a slot.
// The new keys are ours to discard until we send COMMIT. A lost reply can
// mean the session now owns them.
type deploymentTx struct {
	store.ObjectDeleteTx
	unpublished []string
}

func (s *server) beginDeployment(ctx context.Context) (*deploymentTx, error) {
	tx, err := store.BeginObjectDelete(ctx, s.pool)
	if err != nil {
		return nil, err
	}
	return &deploymentTx{ObjectDeleteTx: tx}, nil
}

func (tx *deploymentTx) Commit(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	pending := tx.unpublished
	tx.unpublished = nil
	err := tx.ObjectDeleteTx.Commit(ctx)
	if errors.Is(err, pgx.ErrTxCommitRollback) {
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
