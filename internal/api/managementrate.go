package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/identity"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/store"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/workspace"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type requestQuota struct {
	bucket    string
	perMinute int
}

var createQuota = requestQuota{"create", 300}

// Classify the ServeMux registration, so escaped paths share a counter.
// Both kinds of deployment run reserve their slot when recording the run.
func managementQuota(pattern string) requestQuota {
	_, path, _ := strings.Cut(pattern, " ")
	if !strings.HasPrefix(path, "/v1/") || pattern == "POST /v1/deployments/{id}/run" {
		return requestQuota{}
	}
	if path == "/v1/memory_stores" || strings.HasPrefix(path, "/v1/memory_stores/") {
		return requestQuota{"memory", 30000}
	}
	switch pattern {
	case "POST /v1/agents", "POST /v1/environments", "POST /v1/deployments",
		"POST /v1/sessions", "POST /v1/sessions/{id}/resources",
		"POST /v1/vaults", "POST /v1/vaults/{id}/credentials",
		"POST /v1/skills", "POST /v1/skills/{id}/versions",
		"POST /v1/files", "POST /v1/dreams":
		return createQuota
	}
	return requestQuota{"other", 1200}
}

type quotaResult struct {
	remaining  int
	resetsAt   time.Time
	retryAfter int
}

func (q requestQuota) take(ctx context.Context, db pgx.Tx) (quotaResult, error) {
	var result quotaResult
	err := db.QueryRow(ctx, `SELECT remaining,resets_at,retry_after FROM take_management_request(
        (SELECT org_id FROM workspaces WHERE id=$1),$2,$3)`, workspace.ID(ctx), q.bucket, q.perMinute).
		Scan(&result.remaining, &result.resetsAt, &result.retryAfter)
	return result, err
}

// A queued request needs to see the winning update, even on installations
// whose default isolation level would report a serialization failure.
func (q requestQuota) admit(ctx context.Context, pool *pgxpool.Pool) (quotaResult, error) {
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return quotaResult{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	result, err := q.take(ctx, tx)
	if err != nil {
		return quotaResult{}, err
	}
	return result, tx.Commit(ctx)
}

// Account after authorization, before the handler reads a body or opens a
// stream. A worker on a shared resource route uses its own machine lane.
func (s *server) resourceHandler(min identity.Role, h http.HandlerFunc) http.HandlerFunc {
	return roleGate(min, func(w http.ResponseWriter, r *http.Request) {
		_, key := ownedKeyFrom(r.Context())
		_, human := identityFrom(r.Context())
		q := managementQuota(r.Pattern)
		if (key || human) && q.perMinute > 0 {
			result, err := q.admit(r.Context(), s.pool)
			if err != nil {
				writeError(w, r, err)
				return
			}
			w.Header().Set("anthropic-ratelimit-requests-limit", strconv.Itoa(q.perMinute))
			w.Header().Set("anthropic-ratelimit-requests-remaining", strconv.Itoa(result.remaining))
			// The reset header uses whole seconds. Round up so a client waiting
			// until that instant cannot arrive before the bucket reopens.
			reset := result.resetsAt.Add(time.Second - time.Nanosecond)
			w.Header().Set("anthropic-ratelimit-requests-reset", reset.UTC().Format(time.RFC3339))
			if result.retryAfter > 0 {
				w.Header().Set("Retry-After", strconv.Itoa(result.retryAfter))
				writeError(w, r, &apiError{http.StatusTooManyRequests, "rate_limit_error", "The organization has reached its management API request limit. Retry after the indicated delay."})
				return
			}
		}
		h(w, r)
	})
}

// A committed full window can refuse a fire immediately. A positive
// admission always comes from take, in the transaction that settles the run.
func (q requestQuota) exhausted(ctx context.Context, tx pgx.Tx) (bool, error) {
	var full bool
	err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT FROM management_rate_windows
      WHERE org_id=(SELECT org_id FROM workspaces WHERE id=$1) AND bucket=$2
        AND requests >= $3 AND window_start + interval '1 minute' > clock_timestamp())`,
		workspace.ID(ctx), q.bucket, q.perMinute).Scan(&full)
	return full, err
}

func deploymentRateLimit() error {
	return classified("session_rate_limited_error", errors.New("Session creation was rejected due to rate limiting."))
}

// Stage the session before locking the organization's counter. A fire can
// wait for environment and file locks or blob storage. Only its settlement
// should serialize with other creates. A claimed failure still costs a slot.
func (s *server) createDeploymentSession(ctx context.Context, tx store.ObjectDeleteTx, in createSessionIn, beforeCreate func() error) (createdSession, error) {
	full, err := createQuota.exhausted(ctx, tx)
	if err != nil {
		return createdSession{}, err
	}
	if full {
		return createdSession{}, deploymentRateLimit()
	}
	if _, err := tx.Exec(ctx, "SAVEPOINT fire"); err != nil {
		return createdSession{}, err
	}
	var created createdSession
	if beforeCreate != nil {
		err = beforeCreate()
	}
	if err == nil {
		created, err = s.createSessionInTx(ctx, tx, in)
	}
	if err != nil {
		var refusal *runError
		if !errors.As(err, &refusal) {
			return createdSession{}, err
		}
		// Discard a partial session before counting the failed run.
		if _, rollbackErr := tx.Exec(ctx, `ROLLBACK TO SAVEPOINT fire`); rollbackErr != nil {
			return created, rollbackErr
		}
	}
	result, takeErr := createQuota.take(ctx, tx)
	if takeErr != nil {
		return created, takeErr
	}
	if result.retryAfter > 0 {
		if err == nil {
			// Another request won the last slot. Roll back all session rows,
			// including the queued turn, and retire only newly minted snapshots.
			if _, rollbackErr := tx.Exec(ctx, `ROLLBACK TO SAVEPOINT fire`); rollbackErr != nil {
				return created, rollbackErr
			}
			if cleanupErr := store.EnqueueObjectDeletes(ctx, tx, created.rubricSnapshots); cleanupErr != nil {
				return created, cleanupErr
			}
		}
		return created, deploymentRateLimit()
	}
	return created, err
}

// Roll back before acquiring another connection. Only a confirmed rollback
// proves these new snapshots have no owner. pgx closes the transaction on
// every commit attempt, including a lost reply, so Rollback then fails.
func (s *server) rollbackDeployment(ctx context.Context, tx pgx.Tx, created *createdSession) {
	if len(created.rubricSnapshots) == 0 {
		_ = tx.Rollback(ctx)
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), objectDeleteCallBudget)
	defer cancel()
	if err := tx.Rollback(ctx); err != nil {
		return
	}
	// The run transaction is gone. Record cleanup in a new transaction
	// so a temporary storage outage cannot strand each retry's snapshot.
	cleanup, err := store.BeginObjectDelete(ctx, s.pool)
	if err == nil {
		if err = store.EnqueueObjectDeletes(ctx, cleanup, created.rubricSnapshots); err != nil {
			_ = cleanup.Rollback(ctx)
		} else {
			err = cleanup.Commit(ctx)
		}
	}
	if err == nil {
		s.objectDeletes.Wake()
		return
	}
	slog.WarnContext(ctx, "could not enqueue rolled-back rubric snapshots", "err", err)
	for _, key := range created.rubricSnapshots {
		s.discardUncommittedObject(ctx, key)
	}
}
