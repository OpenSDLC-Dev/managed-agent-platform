package api

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/blob/blobtest"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/pgtest"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/store"
)

// Lose the reply to the last statement. The server may have committed
// or closed the transaction without publishing it.
type lostDeploymentReply struct {
	store.ObjectDeleteTx
	rollback bool
	reply    error
}

func (tx lostDeploymentReply) Commit(ctx context.Context) error {
	finish := tx.ObjectDeleteTx.Commit
	if tx.rollback {
		finish = tx.ObjectDeleteTx.Rollback
	}
	if err := finish(ctx); err != nil {
		return err
	}
	return tx.reply
}

// Cancel after deploymentTx's context check, before pgx can send COMMIT.
type canceledDeploymentCommit struct{ store.ObjectDeleteTx }

func (tx canceledDeploymentCommit) Commit(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	cancel()
	return tx.ObjectDeleteTx.Commit(ctx)
}

func TestDeploymentCommitNotSent(t *testing.T) {
	for _, failure := range []string{"closed connection", "late cancellation"} {
		t.Run(failure, func(t *testing.T) {
			checkDeploymentCommit(t, 1, func(tx *deploymentTx) {
				ctx := t.Context()
				if failure == "closed connection" {
					if err := tx.Conn().Close(ctx); err != nil {
						t.Fatal(err)
					}
				} else {
					tx.ObjectDeleteTx = canceledDeploymentCommit{tx.ObjectDeleteTx}
				}
				if err := tx.Commit(ctx); !pgconn.SafeToRetry(err) {
					t.Fatalf("commit: %v, want failure before send", err)
				}
			})
		})
	}
}

func TestDeploymentSnapshotAfterLostCommit(t *testing.T) {
	for _, reply := range []error{io.ErrUnexpectedEOF,
		&pgconn.PgError{SeverityUnlocalized: "ERROR", Code: "08007"},
		&pgconn.PgError{SeverityUnlocalized: "ERROR", Code: "40003"},
		&pgconn.PgError{SeverityUnlocalized: "FATAL", Code: "57P01"},
	} {
		t.Run(reply.Error(), func(t *testing.T) {
			checkDeploymentCommit(t, 0, func(tx *deploymentTx) {
				tx.ObjectDeleteTx = lostDeploymentReply{ObjectDeleteTx: tx.ObjectDeleteTx, reply: reply}
				if err := tx.Commit(t.Context()); !errors.Is(err, reply) {
					t.Fatalf("commit: %v", err)
				}
			})
		})
	}
}

func TestDeploymentCommitRejected(t *testing.T) {
	checkDeploymentCommit(t, 1, func(tx *deploymentTx) {
		ctx := t.Context()
		if _, err := tx.Exec(ctx, `CREATE TEMP TABLE conflict (id int UNIQUE DEFERRABLE INITIALLY DEFERRED) ON COMMIT DROP;
     INSERT INTO conflict VALUES (1), (1)`); err != nil {
			t.Fatal(err)
		}
		err := tx.Commit(ctx)
		if pgErr, ok := errors.AsType[*pgconn.PgError](err); !ok || pgErr.Code != "23505" {
			t.Fatalf("deferred constraint: %v", err)
		}
	})
}

func TestDeploymentDiscardedSnapshot(t *testing.T) {
	for _, outcome := range []string{"committed", "lost reply", "lost commit"} {
		t.Run(outcome, func(t *testing.T) {
			checkDeploymentCommit(t, 1, func(tx *deploymentTx) {
				ctx := t.Context()
				if _, err := tx.Exec(ctx, `SAVEPOINT fire`); err != nil {
					t.Fatal(err)
				}
				if err := tx.discardSession(ctx); err != nil {
					t.Fatal(err)
				}
				var want error
				if outcome != "committed" {
					want = io.ErrUnexpectedEOF
					tx.ObjectDeleteTx = lostDeploymentReply{ObjectDeleteTx: tx.ObjectDeleteTx, rollback: outcome == "lost commit", reply: want}
				}
				if err := tx.Commit(ctx); !errors.Is(err, want) {
					t.Fatalf("commit: %v", err)
				}
			})
		})
	}
}

func TestDeploymentCommitReportsRollback(t *testing.T) {
	checkDeploymentCommit(t, 1, func(tx *deploymentTx) {
		if _, err := tx.Exec(t.Context(), "SELECT 1/0"); err == nil {
			t.Fatal("expected statement failure")
		}
		if err := tx.Commit(t.Context()); !errors.Is(err, pgx.ErrTxCommitRollback) {
			t.Fatalf("commit: %v", err)
		}
	})
}

func checkDeploymentCommit(t *testing.T, wantPending int, commit func(*deploymentTx)) {
	t.Helper()
	ctx := t.Context()
	pool := pgtest.NewPool(t)
	blobs := blobtest.Mem()
	s := newServer(pool, blobs, nil)
	s.objectDeletes = NewObjectDeleteQueue()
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
	commit(tx)
	s.rollbackDeployment(ctx, tx)
	var pending int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM pending_object_deletes WHERE object_key=$1", key).Scan(&pending); err != nil {
		t.Fatal(err)
	}
	if len(s.objectDeletes.wake) != wantPending {
		t.Errorf("cleanup wakes=%d want %d", len(s.objectDeletes.wake), wantPending)
	}
	if blobs.Len() != 1 || pending != wantPending {
		t.Fatalf("after commit attempt: objects=%d pending=%d, want 1 object and %d pending", blobs.Len(), pending, wantPending)
	}
}
