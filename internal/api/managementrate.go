package api

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/identity"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/workspace"
	"github.com/jackc/pgx/v5"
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

func (q requestQuota) take(ctx context.Context, db querier) (quotaResult, error) {
	var result quotaResult
	err := db.QueryRow(ctx, `SELECT remaining,resets_at,retry_after FROM take_management_request(
        (SELECT org_id FROM workspaces WHERE id=$1),$2,$3)`, workspace.ID(ctx), q.bucket, q.perMinute).
		Scan(&result.remaining, &result.resetsAt, &result.retryAfter)
	return result, err
}

// Account after authorization, before the handler reads a body or opens a
// stream. A worker on a shared resource route uses its own machine lane.
func (s *server) resourceHandler(min identity.Role, h http.HandlerFunc) http.HandlerFunc {
	return roleGate(min, func(w http.ResponseWriter, r *http.Request) {
		_, key := ownedKeyFrom(r.Context())
		_, human := identityFrom(r.Context())
		q := managementQuota(r.Pattern)
		if (key || human) && q.perMinute > 0 {
			result, err := q.take(r.Context(), s.pool)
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

// The run already exists. Keep the charge with it when a classified
// creation failure rolls back the session savepoint.
func beginDeploymentFire(ctx context.Context, tx pgx.Tx) error {
	result, err := createQuota.take(ctx, tx)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, "SAVEPOINT fire"); err != nil {
		return err
	}
	if result.retryAfter > 0 {
		return classified("session_rate_limited_error", errors.New("Session creation was rejected due to rate limiting."))
	}
	return nil
}
