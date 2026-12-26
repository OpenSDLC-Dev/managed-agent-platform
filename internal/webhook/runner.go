package webhook

import (
	"context"
	"errors"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"sync"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/egress"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/secrets"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type checkedTransport interface {
	RoundTripChecked(*http.Request, func() (func(), error)) (*http.Response, error)
}

type runner struct {
	pool      *pgxpool.Pool
	cipher    secrets.Cipher
	transport checkedTransport
	now       func() time.Time
}

type job struct {
	endpoint, event, session   string
	workspace, publicWorkspace string
	url, keyID                 string
	sealed                     []byte
	created, lease             time.Time
	previous                   int
}

// Run bounds concurrent requests and joins them on shutdown. A replica
// without a secrets backend must leave jobs for another replica.
func Run(ctx context.Context, pool *pgxpool.Pool, cipher secrets.Cipher) {
	if cipher == nil {
		return
	}
	r := runner{pool, cipher, transport(), time.Now}
	var workers sync.WaitGroup
	for range 4 {
		workers.Go(func() {
			for ctx.Err() == nil {
				more, err := r.step(ctx)
				if err != nil && ctx.Err() == nil {
					slog.ErrorContext(ctx, "webhook delivery worker failed", "error", err)
				}
				if more && err == nil {
					continue
				}
				select {
				case <-ctx.Done():
					return
				case <-time.After(time.Second):
				}
			}
		})
	}
	workers.Wait()
}

// Serialize the endpoint's failure window across replicas. Decrypting the
// signing key may fail locally. Only reserve a POST once it is ready to send.
func (r *runner) claim(ctx context.Context) (job, error) {
	var j job
	err := r.pool.QueryRow(ctx, `WITH due AS (
        SELECT e.id,d.event_id,d.attempts,w.public_id
          FROM webhook_deliveries d JOIN webhook_endpoints e ON e.id=d.endpoint_id
          JOIN workspaces w ON w.id=e.workspace_id
         WHERE d.ready_at<=statement_timestamp() AND e.state='enabled' AND w.archived_at IS NULL
           AND (e.lease_until IS NULL OR e.lease_until<=statement_timestamp())
         ORDER BY d.ready_at,d.endpoint_id,d.event_id LIMIT 1 FOR UPDATE OF e,d SKIP LOCKED
    ), claimed AS (
        UPDATE webhook_endpoints e SET lease_until=clock_timestamp()+interval '45 seconds'
          FROM due WHERE e.id=due.id
        RETURNING e.id,e.url,e.key_id,e.signing_secret,e.lease_until,e.workspace_id,due.event_id,due.attempts,due.public_id
    )
    UPDATE webhook_deliveries d SET ready_at=c.lease_until
      FROM claimed c WHERE (d.endpoint_id,d.event_id)=(c.id,c.event_id)
    RETURNING c.id,c.url,c.key_id,c.signing_secret,c.lease_until,c.event_id,c.attempts,c.workspace_id,c.public_id,
              d.session_id,d.created_at`).Scan(&j.endpoint, &j.url, &j.keyID, &j.sealed, &j.lease, &j.event, &j.previous, &j.workspace, &j.publicWorkspace, &j.session, &j.created)
	return j, err
}

func (r *runner) step(ctx context.Context) (bool, error) {
	j, err := r.claim(ctx)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var outcome result
	if j.previous < 3 {
		outcome, err = r.deliver(ctx, j)
		if err != nil {
			return false, err
		}
	}
	return true, r.settle(ctx, j, outcome)
}

func (r *runner) deliver(parent context.Context, j job) (result, error) {
	ctx, cancel := context.WithTimeout(parent, 15*time.Second)
	defer cancel()
	if !egress.ValidPublicHTTPSURL(j.url) {
		return result{disable: addressReason}, nil
	}
	secret, err := r.cipher.Decrypt(ctx, j.sealed, j.keyID)
	if err != nil {
		return result{}, errors.New("cannot open webhook signing key")
	}
	defer clear(secret)
	req, err := j.request(ctx, secret, r.now())
	if err != nil {
		return result{}, errors.New("cannot sign webhook request")
	}
	// Recheck after the potentially remote key read. Deletion, disable
	// and lease turnover all invalidate the reservation. Record it before
	// leaving PostgreSQL so a crash never produces a fourth POST.
	tag, err := r.pool.Exec(ctx, `WITH current_endpoint AS (
        SELECT id,lease_until FROM webhook_endpoints
         WHERE id=$1 AND workspace_id=$5 AND state='enabled' AND lease_until=$2
         FOR UPDATE
    )
    UPDATE webhook_deliveries d SET attempts=d.attempts+1 FROM current_endpoint e
     WHERE d.endpoint_id=e.id AND d.event_id=$3 AND d.attempts=$4 AND d.attempts<3
       AND d.ready_at=e.lease_until AND e.lease_until>clock_timestamp()`, j.endpoint, j.lease, j.event, j.previous, j.workspace)
	if err != nil || tag.RowsAffected() == 0 {
		req.Body.Close()
		return result{unreserved: true}, err
	}
	// net/http may return the request deadline in place of a concurrent
	// Write error. Keep local authorization failures separate from a receiver
	// that failed to respond after we sent the request.
	var mu sync.Mutex
	var finished, authorized bool
	var refusal error
	resp, err := r.transport.RoundTripChecked(req, func() (func(), error) {
		mu.Lock()
		defer mu.Unlock()
		if finished {
			return nil, context.Canceled
		}
		var release func()
		release, refusal = r.beginDispatch(ctx, j)
		authorized = refusal == nil
		return release, refusal
	})
	// Synchronize with the HTTP writer. Once returned, a late first write
	// must never be admitted after we give back the reservation.
	mu.Lock()
	finished = true
	failure := refusal
	if !authorized && failure == nil && err != nil {
		failure = parent.Err()
	}
	mu.Unlock()
	if failure != nil {
		if resp != nil {
			resp.Body.Close()
		}
		if errors.Is(failure, pgx.ErrNoRows) {
			return result{unreserved: true}, nil
		}
		// The socket guard refused the first byte. Restore only our own
		// attempt and leave its backoff in place. A lost lease is final.
		// Allow the database cleanup to outlive a graceful shutdown signal,
		// without extending the network request or blocking exit indefinitely.
		cleanup, stop := context.WithTimeout(context.WithoutCancel(parent), 2*time.Second)
		defer stop()
		_, restoreErr := r.pool.Exec(cleanup, `UPDATE webhook_deliveries d SET attempts=$4
            FROM webhook_endpoints e WHERE d.endpoint_id=e.id AND e.id=$1 AND e.workspace_id=$5
              AND e.lease_until=$2 AND d.ready_at=$2 AND d.event_id=$3 AND d.attempts=$4+1`,
			j.endpoint, j.lease, j.event, j.previous, j.workspace)
		return result{}, errors.Join(failure, restoreErr)
	}
	return deliveryResult(resp, err), nil
}

// Archive takes the workspace for update before retiring subscriptions.
// Lock in that order across the first socket write only. DNS, TLS and
// waiting for the response never hold these locks.
func (r *runner) beginDispatch(ctx context.Context, j job) (func(), error) {
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return nil, err
	}
	release := func() { _ = tx.Rollback(ctx) }
	err = tx.QueryRow(ctx, `SELECT 1
            FROM workspaces w JOIN webhook_endpoints e ON w.id=e.workspace_id
            JOIN webhook_deliveries d ON d.endpoint_id=e.id
            WHERE e.id=$1 AND e.lease_until=$2 AND e.workspace_id=$3 AND e.state='enabled'
              AND w.archived_at IS NULL AND d.event_id=$4 AND d.attempts=$5
              AND d.ready_at=e.lease_until AND e.lease_until>clock_timestamp()
            FOR SHARE OF w,e`,
		j.endpoint, j.lease, j.workspace, j.event, j.previous+1).Scan(nil)
	if err != nil {
		release()
		return nil, err
	}
	return release, nil
}

// Jitter the first retry between 5s and 60s and the next between 10s and 120s.
func retryDelay(previous int) time.Duration {
	return (5*time.Second + rand.N(55*time.Second)) * time.Duration(1<<previous)
}

func (r *runner) settle(ctx context.Context, j job, outcome result) error {
	// No reservation means no HTTP failure to record, even when the old
	// lease has expired and nobody has replaced it yet.
	if outcome.unreserved {
		return nil
	}
	return pgx.BeginTxFunc(ctx, r.pool, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		var expired bool
		err := tx.QueryRow(ctx, `SELECT coalesce(clock_timestamp()-failing_since>=interval '24 hours',false)
            FROM webhook_endpoints e JOIN webhook_deliveries d ON d.endpoint_id=e.id
            WHERE e.id=$1 AND e.workspace_id=$4 AND e.state='enabled' AND e.lease_until=$2 AND d.event_id=$3
              AND d.ready_at=e.lease_until FOR UPDATE OF e`, j.endpoint, j.lease, j.event, j.workspace).Scan(&expired)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		// A worker may have crashed after reserving the third POST. Its
		// outcome is unknown, so leave the failure clock unchanged.
		if expired && j.previous < 3 && !outcome.success && outcome.disable == "" {
			outcome.disable = sustainedReason
		}
		if outcome.disable != "" {
			_, err = tx.Exec(ctx, `UPDATE webhook_endpoints SET state='disabled',disabled_reason=$2,
                lease_until=NULL,updated_at=clock_timestamp() WHERE id=$1 AND workspace_id=$3`, j.endpoint, outcome.disable, j.workspace)
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE webhook_endpoints SET lease_until=NULL,
             failing_since=CASE WHEN $3 THEN failing_since
                  WHEN NOT $2::boolean THEN coalesce(failing_since,clock_timestamp()) END
             WHERE id=$1 AND workspace_id=$4`, j.endpoint, outcome.success, j.previous >= 3, j.workspace)
		if err != nil {
			return err
		}
		if outcome.success || j.previous >= 2 {
			_, err = tx.Exec(ctx, `DELETE FROM webhook_deliveries WHERE endpoint_id=$1 AND event_id=$2`, j.endpoint, j.event)
		} else {
			_, err = tx.Exec(ctx, `UPDATE webhook_deliveries SET ready_at=clock_timestamp()+$3::interval
                WHERE endpoint_id=$1 AND event_id=$2`, j.endpoint, j.event, retryDelay(j.previous))
		}
		return err
	})
}
