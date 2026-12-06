package queue_test

import (
	"context"
	"errors"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/pgtest"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/queue"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Lose one response on the keeper's connection. The request still reaches
// Postgres and commits. pgx's context deadline interrupts the blocked Read.
type lostReplyConn struct {
	net.Conn
	armed    *atomic.Bool
	timedOut chan struct{}
}

func (c *lostReplyConn) Read(b []byte) (int, error) {
	if !c.armed.Swap(false) {
		return c.Conn.Read(b)
	}
	for {
		if _, err := c.Conn.Read(b); err != nil {
			close(c.timedOut)
			return 0, err
		}
	}
}

func loseNextReply(t *testing.T, pool *pgxpool.Pool, slowReconnect bool) (*queue.Queue, <-chan struct{}) {
	t.Helper()
	var armed atomic.Bool
	timedOut := make(chan struct{})
	cfg := pool.Config()
	// Preconnect and send the UPDATE in one round trip so that the withheld
	// reply belongs to execution, after authentication and without a prepare.
	cfg.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeExec
	cfg.ShouldPing = func(context.Context, pgxpool.ShouldPingParams) bool { return false }
	if slowReconnect {
		cfg.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
			select {
			case <-timedOut:
				// The response timed out with about a second left on the renewed
				// lease. Spend most of that waiting for the replacement connection.
				_, err := conn.Exec(ctx, "SELECT pg_sleep(0.65)")
				return err
			default:
				return nil
			}
		}
	}
	dial := cfg.ConnConfig.DialFunc
	cfg.ConnConfig.DialFunc = func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := dial(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		return &lostReplyConn{Conn: conn, armed: &armed, timedOut: timedOut}, nil
	}
	keeperPool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(keeperPool.Close)
	if err := keeperPool.Ping(t.Context()); err != nil {
		t.Fatal(err)
	}
	armed.Store(true)
	return queue.New(keeperPool), timedOut
}

func TestKeeperRecoversOnlyItsOwnCommittedExtend(t *testing.T) {
	for _, tc := range []struct {
		name          string
		kind          queue.Kind
		reclaim       bool
		slowReconnect bool
	}{
		{"brain can settle", queue.ModelTurn, false, false},
		{"slow recovery connection", queue.ToolExec, false, true},
		{"executor loses to reclaim", queue.ToolExec, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			pool := pgtest.NewPool(t)
			sid, env := pgtest.NewSession(t, pool, "cloud")
			q := queue.New(pool)
			if _, err := q.Enqueue(ctx, pool, env, sid, tc.kind); err != nil {
				t.Fatal(err)
			}
			const ttl = 3 * time.Second
			keeperQueue, timedOut := loseNextReply(t, pool, tc.slowReconnect)
			item, err := q.Claim(ctx, tc.kind, ttl)
			if err != nil || item == nil {
				t.Fatalf("claim: %v, %v", item, err)
			}
			original := item.Lease
			work, keeper := keeperQueue.KeepLease(ctx, item, ttl, 0)
			// Observe the commit from an independent connection while Scan
			// is still waiting. An UPDATE that just blocked would fail here.
			waitForLease(t, func() bool { return currentLease(t, pool, item.ID).After(original) })

			committed := currentLease(t, pool, item.ID)
			var rival *queue.Item
			if tc.reclaim {
				lapseLease(t, pool, item.ID)
				rival, err = q.Claim(ctx, tc.kind, time.Minute)
				if err != nil || rival == nil || rival.ID != item.ID || !rival.Reclaimed {
					t.Fatalf("reclaim: %v, %v", rival, err)
				}
			}
			select {
			case <-timedOut:
				t.Fatal("client timed out before the test established row ownership")
			default:
			}
			select {
			case <-timedOut:
			case <-time.After(2 * ttl):
				t.Fatal("keeper did not time out reading the committed renewal")
			}
			if rival == nil {
				// Wait for another keeper renewal before closing. This requires
				// the holder to keep working with the recovered timestamp.
				waitForLease(t, func() bool {
					return work.Err() != nil || currentLease(t, pool, item.ID).After(committed)
				})
				if err := keeper.Close(); err != nil {
					t.Fatalf("discarded a committed renewal: %v", err)
				}
				if err := q.Complete(ctx, pool, item); err != nil {
					t.Fatalf("settle recovered item: %v", err)
				}
				return
			}
			select {
			case <-work.Done():
			case <-time.After(ttl):
				t.Fatal("superseded holder continued working")
			}
			if err := keeper.Close(); !errors.Is(err, queue.ErrLeaseLost) {
				t.Fatalf("superseded keeper: %v", err)
			}
			if !item.Lease.Equal(original) {
				t.Fatalf("superseded keeper adopted %v, originally held %v", item.Lease, original)
			}
			if err := q.Complete(ctx, pool, rival); err != nil {
				t.Fatalf("settle replacement claim: %v", err)
			}
		})
	}
}

// An older executor's reclaim knows nothing about generations. Give its
// predecessor the exact expiry it wrote to isolate the generation fence.
func TestLegacyReclaimFencesHolderWithMatchingExpiry(t *testing.T) {
	ctx := t.Context()
	pool := pgtest.NewPool(t)
	q := queue.New(pool)
	sid, env := pgtest.NewSession(t, pool, "cloud")
	if _, err := q.EnqueueOutputsHarvest(ctx, pool, env, sid, false); err != nil {
		t.Fatal(err)
	}
	stale, err := q.Claim(ctx, queue.IdleOutputsHarvest, -time.Second)
	if err != nil || stale == nil {
		t.Fatalf("claim: %v, %v", stale, err)
	}
	// A protected harvest re-enters starting even on a same-ID reclaim.
	err = pool.QueryRow(ctx, `UPDATE work_items SET state='starting',
		lease_expires_at=now()+interval '1 minute', updated_at=now()
		WHERE id=$1 AND state='starting' AND lease_expires_at < now()
		RETURNING lease_expires_at`, stale.ID).Scan(&stale.Lease)
	if err != nil {
		t.Fatal(err)
	}
	_, keeper := q.KeepLease(ctx, stale, time.Hour, 0)
	defer keeper.Close()
	for _, op := range []struct {
		name string
		run  func() error
	}{
		{"Extend", func() error { return q.Extend(ctx, stale, time.Minute) }},
		{"Renew", func() error { return keeper.Renew(ctx) }},
		{"Assert", func() error { return q.Assert(ctx, pool, stale) }},
		{"Requeue", func() error { return q.Requeue(ctx, pool, stale) }},
		{"RequeueAsGrading", func() error { return q.RequeueAsGrading(ctx, pool, stale) }},
		{"Complete", func() error { return q.Complete(ctx, pool, stale) }},
	} {
		if err := op.run(); !errors.Is(err, queue.ErrLeaseLost) {
			t.Fatalf("%s with the previous generation: %v", op.name, err)
		}
	}
}
