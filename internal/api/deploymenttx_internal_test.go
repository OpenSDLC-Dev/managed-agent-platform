package api

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/blob/blobtest"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/pgtest"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/store"
)

// Simulate losing only the server's reply. PostgreSQL really commits.
type lostDeploymentReply struct{ store.ObjectDeleteTx }

func (tx lostDeploymentReply) Commit(ctx context.Context) error {
	if err := tx.ObjectDeleteTx.Commit(ctx); err != nil {
		return err
	}
	return io.ErrUnexpectedEOF
}

func TestDeploymentSnapshotAfterLostCommit(t *testing.T) {
	ctx := t.Context()
	pool := pgtest.NewPool(t)
	blobs := blobtest.Mem()
	s := newServer(pool, blobs, nil)
	tx, err := s.beginDeployment(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	const key = "outcomes/commit-reply/rubric"
	if err := blobs.Put(ctx, key, strings.NewReader("proof"), 5, "text/plain"); err != nil {
		t.Fatal(err)
	}
	tx.unpublished = []string{key}
	tx.ObjectDeleteTx = lostDeploymentReply{tx.ObjectDeleteTx}
	if err := tx.Commit(ctx); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("commit: %v", err)
	}
	s.rollbackDeployment(ctx, tx)
	var pending int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM pending_object_deletes WHERE object_key=$1", key).Scan(&pending); err != nil {
		t.Fatal(err)
	}
	if blobs.Len() != 1 || pending != 0 {
		t.Fatalf("cleaned a possibly committed snapshot: objects=%d pending=%d", blobs.Len(), pending)
	}
}

func TestDeploymentCommitReportsRollback(t *testing.T) {
	ctx := t.Context()
	pool := pgtest.NewPool(t)
	s := newServer(pool, blobtest.Mem(), nil)
	tx, err := s.beginDeployment(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	const key = "outcomes/aborted/rubric"
	tx.unpublished = []string{key}
	if _, err := tx.Exec(ctx, "SELECT 1/0"); err == nil {
		t.Fatal("expected statement failure")
	}
	if err := tx.Commit(ctx); !errors.Is(err, pgx.ErrTxCommitRollback) {
		t.Fatalf("commit: %v", err)
	}
	s.rollbackDeployment(ctx, tx)
	var pending int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM pending_object_deletes WHERE object_key=$1", key).Scan(&pending); err != nil {
		t.Fatal(err)
	}
	if pending != 1 {
		t.Fatalf("explicit rollback left %d queued snapshots", pending)
	}
}
