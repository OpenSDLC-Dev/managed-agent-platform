package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/events"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/queue"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/unknownkey"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/workspace"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/worktoken"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// defaultReclaimMs is the wire default for reclaim_older_than_ms: a work item
// handed to a worker but not acknowledged within this window becomes pollable
// again, so a worker that dies between poll and ack never strands its item.
const defaultReclaimMs = 5000

// maxReclaimMs caps reclaim_older_than_ms. Beyond a sane bound the value is
// meaningless (no worker waits ten minutes to ack), and a caller-supplied
// int large enough to overflow time.Duration would wrap negative — a past
// reservation that defeats the soft handout. Clamping closes both.
const maxReclaimMs = 600_000 // 10 minutes

// maxBlockMs caps block_ms at the reference server's ceiling: the SDK's own
// work poller documents that "the server caps this at 999" and sends exactly
// 999 (checked against anthropic-sdk-go v1.70.1 — poller.go pollBlockMillis).
const maxBlockMs = 999

// workData is a work item's payload. For every self-hosted work item it is a
// reference to the session the worker attaches to — the tool_use events the
// worker runs live on that session's event log, and it posts results back
// there (there is no result endpoint on the work API).
type workData struct {
	ID   string `json:"id"`
	Type string `json:"type"` // always "session"
}

// workWire is the BetaSelfHostedWork response shape, field for field, plus
// the `actor` key every recorded work body carries and the schema lacks
// (#680). Every field is required on the wire, including the lifecycle
// timestamps that a still-queued item has not reached — those render as null
// (a queued item has not been acknowledged or stopped; its started_at is the
// enqueue stamp, see toWire).
type workWire struct {
	ID                string            `json:"id"`
	AcknowledgedAt    *time.Time        `json:"acknowledged_at"`
	Actor             *struct{}         `json:"actor"` // always null: no recording holds another value
	CreatedAt         time.Time         `json:"created_at"`
	Data              workData          `json:"data"`
	EnvironmentID     string            `json:"environment_id"`
	LatestHeartbeatAt *time.Time        `json:"latest_heartbeat_at"`
	Metadata          map[string]string `json:"metadata"`
	// Secret is the reference's credential payload for the worker to execute the
	// item with: on the poll response of an item whose session attaches a
	// memory store, the sessions token in the envelope the reference worker
	// decodes (internal/worktoken); null on every other retrieval path, and for
	// every other item (plan 36 decision 15). #165's vault-credential bundle
	// would be a second key in the same envelope.
	Secret          *string    `json:"secret"`
	StartedAt       *time.Time `json:"started_at"`
	State           string     `json:"state"`
	StopRequestedAt *time.Time `json:"stop_requested_at"`
	StoppedAt       *time.Time `json:"stopped_at"`
	Type            string     `json:"type"` // always "work"
}

// toWire maps a queue row onto the wire work item. Lifecycle timestamps a work
// item has not reached are null; the state-transition endpoints populate them.
// started_at is the exception: enqueue stamps it, so a queued item carries one
// (queue.Work.StartedAt).
func toWire(w *queue.Work) workWire {
	meta := w.Metadata
	if meta == nil {
		meta = map[string]string{}
	}
	return workWire{
		ID:                w.ID.String(),
		AcknowledgedAt:    utcPtr(w.AcknowledgedAt),
		CreatedAt:         w.CreatedAt.UTC(),
		Data:              workData{ID: w.SessionID.String(), Type: "session"},
		EnvironmentID:     w.EnvironmentID.String(),
		LatestHeartbeatAt: utcPtr(w.LastHeartbeat),
		Metadata:          meta,
		StartedAt:         utcPtr(w.StartedAt),
		State:             w.State,
		StopRequestedAt:   utcPtr(w.StopRequestedAt),
		StoppedAt:         utcPtr(w.StoppedAt),
		Type:              "work",
	}
}

// Keep the handout, any previous lease recovery and the memory token
// atomic. A busy recovery or a settled item need not end this poll.
func (s *server) claimWork(ctx context.Context, envID domain.ID, reclaim time.Duration) (*queue.Work, *string, error) {
	// Limit work per poll. After a failed recovery, try a different
	// session. If none can be delivered, report the first failure.
	var failed []string
	var handedOut bool
	defer func() {
		if len(failed) > 0 {
			s.rotateFailedClaims(ctx, envID, failed, handedOut)
		}
	}()
	var firstErr error
	for range 50 {
		var item *queue.Work
		var claim *queue.WorkerClaim
		var secret *string
		var offer bool
		var pause events.ToolPause
		rolledBack, err := s.runWorkerClaim(ctx, func(tx pgx.Tx) error {
			var err error
			claim, err = s.queue.PollOn(ctx, tx, envID, failed...)
			if err != nil || claim == nil {
				return err
			}
			offer, pause, err = s.recoverPolledWork(ctx, tx, claim, reclaim)
			if err != nil || !offer {
				return err
			}

			var withStore bool
			if err := tx.QueryRow(ctx, `SELECT resources @> '[{"type":"memory_store"}]'::jsonb
                FROM sessions WHERE id=$1 AND workspace_id=$2`, claim.SessionID, workspace.ID(ctx)).Scan(&withStore); err != nil {
				return err
			}
			if withStore {
				token, err := worktoken.Mint(ctx, tx, claim.ID.String(), claim.SessionID.String())
				if err != nil {
					return err
				}
				rendered := worktoken.Secret(token)
				secret = &rendered
			}
			item, err = claim.Reserve(ctx, reclaim)
			return err
		})
		if err != nil {
			if claim == nil || !rolledBack || ctx.Err() != nil {
				return nil, nil, err
			}
			if firstErr == nil {
				firstErr = err
			}
			slog.WarnContext(ctx, "worker claim rolled back", "session", claim.SessionID, "error", err)
			failed = append(failed, claim.OriginalID.String())
			continue
		}
		if claim == nil {
			break
		}
		pause.RecordMoves(ctx)
		if offer {
			handedOut = true
			return item, secret, nil
		}
	}
	return nil, nil, firstErr
}

// runWorkerClaim reports whether it is safe to move on to a different
// candidate. BeginFunc does not report whether a rollback succeeded.
// Never infer failure to commit from a lost connection or an ambiguous reply.
func (s *server) runWorkerClaim(ctx context.Context, claim func(pgx.Tx) error) (rolledBack bool, err error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err = claim(tx); err != nil {
		return tx.Rollback(ctx) == nil, err
	}
	err = tx.Commit(ctx)
	return commitRejected(err), err
}

// commitRejected recognizes a definitive server refusal. A transport
// failure alone cannot tell us whether PostgreSQL committed.
func commitRejected(err error) bool {
	if errors.Is(err, pgx.ErrTxCommitRollback) {
		return true
	}
	// Deferred constraints can reject COMMIT. Exclude connection exceptions
	// (class 08) and statement_completion_unknown, even on a server reply.
	pgErr, ok := errors.AsType[*pgconn.PgError](err)
	return ok && pgErr.SeverityUnlocalized == "ERROR" &&
		!strings.HasPrefix(pgErr.Code, "08") && pgErr.Code != "40003"
}

// An empty poll rotates failed claims before the next attempt. A committed
// offer must not wait for another pool connection. Only queue order is at
// stake, so coalesce overlapping background work for the same environment.
func (s *server) rotateFailedClaims(ctx context.Context, envID domain.ID, failed []string, handedOut bool) {
	rotate := func(ctx context.Context) {
		if err := s.queue.YieldRecoveries(ctx, envID, failed); err != nil {
			slog.WarnContext(ctx, "could not rotate failed recoveries", "environment", envID, "error", err)
		}
	}
	if !handedOut {
		rotate(ctx)
		return
	}
	if _, busy := s.rotating.LoadOrStore(envID, struct{}{}); busy {
		return
	}
	go func() {
		defer s.rotating.Delete(envID)
		rotate(context.WithoutCancel(ctx))
	}()
}

// PollOn has already locked the session for acknowledged work.
func (s *server) recoverPolledWork(ctx context.Context, tx pgx.Tx, claim *queue.WorkerClaim, reclaim time.Duration) (bool, events.ToolPause, error) {
	if !claim.Acknowledged {
		return true, events.ToolPause{}, nil
	}
	pause, err := s.recoverWorker(ctx, tx, claim.EnvironmentID, claim.SessionID, claim.ReportsDispatch)
	if err != nil {
		return false, pause, err
	}
	if !pause.Paused {
		return true, pause, nil
	}
	kind, err := execKindFor(ctx, tx, claim.SessionID, nil, nil)
	if err != nil {
		return false, pause, err
	}
	if kind == queue.ToolExec {
		return true, pause, nil
	}
	// Invalidate the previous handout and its token even when no
	// worker call remains. Recovery already holds the session lock.
	if _, err = claim.Reserve(ctx, reclaim); err != nil {
		return false, pause, err
	}
	if _, _, err = s.queue.StopWith(ctx, tx, claim.EnvironmentID, claim.ID, true); err != nil {
		return false, pause, err
	}
	if kind != "" {
		_, err = s.queue.Enqueue(ctx, tx, claim.EnvironmentID, claim.SessionID, kind)
	}
	return false, pause, err
}

// pollWork is the wire work API's long poll (GET .../work/poll). It hands the
// oldest queued tool_exec item for this environment to a BYOC worker, or 200 +
// null when the queue is empty.
//
// Unlike the other work endpoints it is a full http.HandlerFunc rather than a
// typed handler: on a hit it emits the item's enqueue-time W3C trace context as
// response headers (traceparent/tracestate) so the worker can parent its
// tool-execution spans on the turn that produced the work — one trace across the
// control-plane→worker boundary. The trace context rides a header, never the
// wire body: toWire deliberately omits it (it lives in a dedicated column, out
// of the client-facing metadata namespace).
//
// block_ms (validated in blockWindow) holds an empty poll open: the handler
// subscribes to the broker keyed by the environment id before the first poll —
// so an enqueue committed once coverage is active can never slip between poll
// and wait — then loops poll → wait until a work-items NOTIFY (fired by
// queue.Enqueue), the window's deadline, or the client disconnecting ends it.
// The deadline arm polls once more before answering null, because a wake can
// race the timer. Availability that arrives without an enqueue (a lapsed
// reservation or lease reclaim) has no NOTIFY and is found by the next poll —
// the window is capped at 999ms, so that discovery is at most one window late,
// and the reference client spaces its empty polls with a jitter sleep besides.
// The broker's listener is only held while subscribers exist, so a lone idle
// worker cycles the LISTEN connection once per poll — accepted: any concurrent
// subscriber (another poll, an SSE stream) keeps it alive.
func (s *server) pollWork(w http.ResponseWriter, r *http.Request) {
	envID, _, err := s.workScope(r) // poll has no work_id path value; ignore it
	if err != nil {
		writeError(w, r, err)
		return
	}
	// A cloud environment's work is the platform executor's, and its key's poll
	// is refused before anything is recorded or reserved — the reference's
	// answer, archived or not (2026-09-05 batch2
	// `rec83.active-key.work.poll.beta`, `rec83.archived-key.work.poll.beta`).
	// The queue would hand such a poll nothing anyway (queue.Poll serves
	// self_hosted items alone); this says so instead of answering null.
	// Archival is not consulted, so an archived self_hosted environment's
	// worker drains what is left in its queue. The kind is the one the key's
	// own lookup read (authenticateEnvironmentKey), not a second query.
	if !selfHostedKeyFrom(r.Context()) {
		// The reference's sentence, which names the kind as its own
		// environment model spells it (#540).
		writeError(w, r, noRetry(errInvalid("Only BYOC and bridge environments support work polling. Environment %s is anthropic_cloud.", envID)))
		return
	}
	block, err := blockWindow(r)
	if err != nil {
		writeError(w, r, err)
		return
	}
	reclaim, err := reclaimWindow(r)
	if err != nil {
		writeError(w, r, err)
		return
	}
	// Record the worker's poll for the workers_polling stat before handing out
	// work. It is a second round-trip on the poll path, but a single cheap upsert;
	// a poll without the Anthropic-Worker-ID header is simply not attributed to a
	// worker, and a tracking failure is best-effort — it must not fail the poll.
	if wid := r.Header.Get("Anthropic-Worker-ID"); wid != "" {
		if err := s.queue.RecordPoll(r.Context(), envID, wid); err != nil {
			slog.WarnContext(r.Context(), "record worker poll", "environment", envID, "error", err)
		}
	}
	deadline := time.Now().Add(block)
	var sub *events.Subscription
	if block > 0 {
		sub = s.broker.Subscribe(envID)
		defer sub.Close()
		// Wait for LISTEN coverage before the first poll, bounded by the
		// window: a broker that cannot establish coverage degrades this to a
		// plain timed wait instead of holding the request past its window.
		readyCtx, cancel := context.WithDeadline(r.Context(), deadline)
		_ = s.broker.Ready(readyCtx)
		cancel()
	}
	for {
		// Abandoned wind-downs first: a stopping tool_exec whose worker never
		// finished is finalized and its session re-armed (plan 35 decision
		// 13 iii), so the poll below hands the fresh item out. Opportunistic
		// cleanup: a transient finalize failure must not fail work delivery —
		// the rows stay stopping and the next poll retries.
		if err := s.finalizeAbandoned(r.Context(), envID); err != nil {
			slog.WarnContext(r.Context(), "finalize abandoned wind-downs", "environment", envID, "error", err)
		}
		item, secret, err := s.claimWork(r.Context(), envID, reclaim)
		if err != nil {
			writeError(w, r, err)
			return
		}
		if item != nil {
			// TraceContext holds only the W3C keys telemetry.Inject wrote
			// (traceparent, optional tracestate); Set canonicalises them, and
			// the worker's Header.Get canonicalises to match.
			for k, v := range item.TraceContext {
				w.Header().Set(k, v)
			}
			w.Header().Set(domain.WorkDispatchHeader, domain.WorkDispatchVersion)
			wire := toWire(item)
			wire.Secret = secret
			writeJSON(w, http.StatusOK, wire)
			return
		}
		remaining := time.Until(deadline)
		if sub == nil || remaining <= 0 {
			writeJSON(w, http.StatusOK, nil) // empty queue → 200 with a null body
			return
		}
		timer := time.NewTimer(remaining)
		select {
		case <-r.Context().Done():
			timer.Stop()
			writeJSON(w, http.StatusOK, nil) // client gone; the write is moot
			return
		case <-timer.C:
			// Deadline: loop for one final poll (a wake can race the timer),
			// which the remaining <= 0 branch then answers.
		case <-sub.Wake():
			timer.Stop()
		}
	}
}

// blockWindow reads block_ms — how long an empty poll is held open before
// answering null. Absent means non-blocking (the wire default). The SDK
// records that the reference rejects an explicit 0 (non-blocking is expressed
// by omission, checked against anthropic-sdk-go v1.70.1 — poller.go
// WorkPollerOptions.BlockMs), so zero, negative, empty (present-but-valueless,
// which is not omission), unparseable, and repeated values are 400; an
// over-cap value is clamped to the server ceiling the same source documents.
// The refusal keeps this platform's words: no recording holds the reference's
// for block_ms, whose sibling reclaim_older_than_ms answers in pydantic's
// (reclaimWindow).
func blockWindow(r *http.Request) (time.Duration, error) {
	vs, ok := r.URL.Query()["block_ms"]
	if !ok {
		return 0, nil
	}
	if len(vs) != 1 {
		return 0, errInvalid("block_ms must be given at most once")
	}
	n, err := strconv.Atoi(vs[0])
	if err != nil || n < 1 {
		return 0, errInvalid("block_ms must be an integer between 1 and %d", maxBlockMs)
	}
	if n > maxBlockMs {
		n = maxBlockMs
	}
	return time.Duration(n) * time.Millisecond, nil
}

// listWork lists the environment's work items (GET .../work), newest first, in
// the {data, next_page} envelope. It is scoped like the rest of the work API to
// self_hosted tool_exec items, so a worker sees only the queue it can act on —
// never the brain's model_turn rows or another environment's work.
func (s *server) listWork(r *http.Request) (any, error) {
	envID, _, err := s.workScope(r) // list has no work_id path value; ignore it
	if err != nil {
		return nil, err
	}
	// A cloud environment has no worker's queue to list: the reference's 404,
	// archived or not (2026-09-05 batch2 `rec83.active-key.work.list.beta`,
	// `rec83.archived-key.work.list.beta`), with its `x-should-retry: false`.
	if !selfHostedKeyFrom(r.Context()) {
		return nil, noRetry(errNotFound("Environment `%s` not found, or does not support work listing. The work API is only available for self-hosted environments.", envID))
	}
	page, err := parsePage(workspace.ID(r.Context()), r.URL.Query())
	if err != nil {
		return nil, err
	}
	after := false
	var afterT time.Time
	var afterID string
	if page.cur != nil {
		// Unidirectional list: only a forward time cursor is valid here.
		if page.cur.foreignToTime(cursorWork) || page.cur.dir != dirNext {
			return nil, errInvalid("invalid page cursor")
		}
		after, afterT, afterID = true, page.cur.t, page.cur.id
	}

	items, err := s.queue.ListWork(r.Context(), envID, after, afterT, afterID, page.limit+1)
	if err != nil {
		return nil, err
	}
	out := nullPageJSON{Data: []any{}}
	for i, w := range items {
		if i >= page.limit {
			break
		}
		out.Data = append(out.Data, toWire(w))
	}
	if len(items) > page.limit {
		last := items[page.limit-1]
		c := encodeTimeCursor(page.space, cursorWork, dirNext, last.CreatedAt, last.ID.String())
		out.NextPage = &c
	}
	return out, nil
}

// workStatsWire is the BetaSelfHostedWorkQueueStats response shape. oldest_queued_at
// is an RFC3339 timestamp or null (an empty queue); the other counts are always
// present, and workers_polling is null on a cloud environment, as recorded.
type workStatsWire struct {
	Depth          int64      `json:"depth"`
	OldestQueuedAt *time.Time `json:"oldest_queued_at"`
	Pending        int64      `json:"pending"`
	Type           string     `json:"type"` // always "work_queue_stats"
	WorkersPolling *int64     `json:"workers_polling"`
}

// statsWork reports work-queue statistics (GET .../work/stats): the queue depth
// (items waiting to be picked up), the pending count (polled but not acked), the
// oldest queued item's timestamp, and the number of workers that have polled in
// the last 30s. Developers see queues in their workspace. A worker sees
// only its own environment's self_hosted queue. A cloud environment's stats are
// served, as the reference serves them: zero counts and a null
// workers_polling, the reference's values there (2026-09-05 batch2
// `rec83.active-key.work.stats.beta`, `rec83.archived-key.work.stats.beta`,
// `rec83.orphan.stats.before-delete`). They are answered without asking the
// queue, which counts the worker's queue alone and so has nothing to count.
func (s *server) statsWork(r *http.Request) (any, error) {
	envID, _, selfHosted, err := s.managedWorkScope(r)
	if err != nil {
		return nil, err
	}
	if !selfHosted {
		return workStatsWire{Type: "work_queue_stats"}, nil
	}
	st, err := s.queue.Stats(r.Context(), envID)
	if err != nil {
		return nil, err
	}
	return workStatsWire{
		Depth:          st.Depth,
		OldestQueuedAt: utcPtr(st.OldestQueuedAt),
		Pending:        st.Pending,
		Type:           "work_queue_stats",
		WorkersPolling: &st.WorkersPolling,
	}, nil
}

// The reference uses the same named scope on work.get and work.update
// (2026-09-02 batch2). The platform's equivalent is the developer role.
const workScopeRefusal = "OAuth token does not meet scope requirement any_of(org:sessions:claude_code, user:developer, user:sessions:claude_code, workspace:developer)"

// Work statistics are shared. The other two management routes require a
// developer credential. Check the key's environment before its route scope.
func (s *server) managedWorkScope(r *http.Request) (domain.ID, domain.ID, bool, error) {
	ctx := r.Context()
	if environmentFrom(ctx) != "" {
		env, item, err := s.workScope(r)
		if err == nil && item != "" {
			err = errForbidden(workScopeRefusal)
		}
		return env, item, selfHostedKeyFrom(ctx), err
	}
	id := r.PathValue("id")
	if err := checkEnvironmentID(id); err != nil {
		return "", "", false, err
	}
	var selfHosted bool
	err := s.pool.QueryRow(ctx, `SELECT kind='self_hosted' FROM environments
 WHERE id=$1 AND workspace_id=$2`+notInternal, id, workspace.ID(ctx)).Scan(&selfHosted)
	if errors.Is(err, pgx.ErrNoRows) {
		err = errEnvironmentNotFound(id)
	}
	return domain.ID(id), domain.ID(r.PathValue("work_id")), selfHosted, err
}

// heartbeatWire is the BetaSelfHostedWorkHeartbeatResponse shape. The SDK
// types last_heartbeat as a string, and the reference answers the empty
// string, neither null nor absent, for an item no beat has reached
// (2026-09-19 custom-mixed-tools #44).
type heartbeatWire struct {
	LastHeartbeat string `json:"last_heartbeat"`
	LeaseExtended bool   `json:"lease_extended"`
	State         string `json:"state"`
	TTLSeconds    int64  `json:"ttl_seconds"`
	Type          string `json:"type"` // always "work_heartbeat"
}

const (
	defaultHeartbeatTTLSeconds = 30
	maxHeartbeatTTLSeconds     = 300
)

// workScope resolves the path environment, asserts the Bearer key authorises it
// (a key is scoped to one environment), and returns the environment and work ids.
func (s *server) workScope(r *http.Request) (envID, workID domain.ID, err error) {
	e := r.PathValue("id")
	if environmentFrom(r.Context()) != e {
		// A key that authenticated but names another environment is a scope
		// failure, not an authentication one. The reference answers 403
		// permission_error with this message, and answers an unknown environment
		// id the same way rather than 404 (recorded 2026-09-02, #78), with
		// `x-should-retry: false` (2026-09-05 batch2
		// `rec83.archived-key.work.poll.other-env`; #842).
		return "", "", noRetry(errForbidden("Token not authorized for this environment"))
	}
	return domain.ID(e), domain.ID(r.PathValue("work_id")), nil
}

// mapWorkErr maps a queue state-machine error onto its wire status: a missing
// item is 404, a heartbeat precondition failure is 412, carrying the details
// the reference's 412 does (2026-09-02 batch2 `work.heartbeat.NO_HEARTBEAT`,
// `work.heartbeat.wrong-expected`; #664) and its sentence (#540): the
// precondition the beat sent and the last heartbeat the item holds, "NULL" for
// none, as in the pinned SDK's fixture for such a 412 (checked against
// anthropic-sdk-go v1.70.1 — lib/environments/worker_test.go leaseLostBody),
// with the six fractional digits the recorded timestamp carries — and, on a
// whole second, none: the reference renders it as Python's isoformat does,
// which drops an all-zero fraction (INFERRED, docs/DIVERGENCES.md; no
// recording holds one). Anything else is an internal fault.
func mapWorkErr(err error) error {
	var mismatch *queue.HeartbeatMismatchError
	switch {
	case errors.Is(err, queue.ErrWorkNotFound):
		return errNotFound("work item not found")
	case errors.As(err, &mismatch):
		actual := "NULL"
		if lh := mismatch.Item.LastHeartbeat; lh != nil {
			layout := "2006-01-02T15:04:05.000000Z07:00"
			if lh.Nanosecond()/int(time.Microsecond) == 0 {
				layout = "2006-01-02T15:04:05Z07:00"
			}
			actual = lh.UTC().Format(layout)
		}
		// A second claim on active work carried x-should-retry: false
		// (2026-10-31-selfhost-midwork-reconnect/worker-wire/0019.json).
		return noRetry(withDetails(&apiError{http.StatusPreconditionFailed, errTypeInvalidRequest,
			fmt.Sprintf("Heartbeat precondition failed: expected %s, actual was %s", mismatch.Expected, actual)},
			errorDetails{
				CurrentState:    refusedBeatState(mismatch),
				ErrorVisibility: visibilityUserFacing,
				ErrorCode:       "heartbeat_precondition_failed",
			}))
	case errors.Is(err, queue.ErrHeartbeatMismatch):
		// The sentinel without the item the queue's refusals carry: still the
		// 412, with nothing to report as current_state.
		return &apiError{http.StatusPreconditionFailed, errTypeInvalidRequest,
			"expected_last_heartbeat does not match the current lease"}
	default:
		return err
	}
}

// refusedBeatStateWire is a 412's details.current_state: the heartbeat
// response's members less its type, in the order the reference lists them,
// plus lease_updated_at. Its ttl_seconds is the refused beat's own, as every
// beat here that extends nothing reports it. Once a beat has claimed the item,
// lease_updated_at is its started_at: the only recorded value equals it to the
// microsecond, and the reference's started_at, like ours, stamps the item's
// entry to the queue. Until one has — never claimed, or re-queued, which
// clears last_heartbeat — both timestamps are null, as in the pinned SDK's own
// fixture for such a 412 (checked against anthropic-sdk-go v1.70.1 —
// lib/environments/worker_test.go leaseLostBody).
type refusedBeatStateWire struct {
	LeaseExtended  bool       `json:"lease_extended"`
	State          string     `json:"state"`
	LastHeartbeat  *time.Time `json:"last_heartbeat"`
	TTLSeconds     int64      `json:"ttl_seconds"`
	LeaseUpdatedAt *time.Time `json:"lease_updated_at"`
}

func refusedBeatState(m *queue.HeartbeatMismatchError) refusedBeatStateWire {
	out := refusedBeatStateWire{
		LeaseExtended: false,
		State:         m.Item.State,
		LastHeartbeat: utcPtr(m.Item.LastHeartbeat),
		TTLSeconds:    m.TTLSeconds,
	}
	if out.LastHeartbeat != nil {
		out.LeaseUpdatedAt = utcPtr(m.Item.StartedAt)
	}
	return out
}

// getWork returns one work item (GET .../work/{work_id}).
func (s *server) getWork(r *http.Request) (any, error) {
	envID, workID, _, err := s.managedWorkScope(r)
	if err != nil {
		return nil, err
	}
	if err := checkWorkID(workID); err != nil {
		return nil, err
	}
	w, err := s.queue.GetWork(r.Context(), envID, workID)
	if err != nil {
		return nil, mapWorkErr(err)
	}
	return toWire(w), nil
}

// updateWork applies a metadata patch to a work item (POST .../work/{work_id})
// and returns the updated BetaSelfHostedWork. The body is {"metadata": {...}}: a
// string value upserts a key, an explicit null deletes it, and omitted keys are
// preserved — the same patch semantics as session/agent metadata. The patch is
// orthogonal to lifecycle state; any item the work API can see is patchable.
func (s *server) updateWork(r *http.Request) (any, error) {
	envID, workID, _, err := s.managedWorkScope(r)
	if err != nil {
		return nil, err
	}
	obj, err := decodeObject(r)
	if err != nil {
		return nil, err
	}
	// The work API is a pydantic surface on the reference, so its unknown-key
	// sentence is not the strict decoder's rejectUnknownKeys reproduces; none
	// was recorded, so ours stands.
	if key, ok := unknownkey.Least(obj, "metadata"); ok {
		return nil, errInvalid("unknown field %q", key)
	}
	// 2026-09-12 batch1 `rec91.work.poll.post-empty-retry` (#540); an
	// explicit null, never recorded, keeps ours.
	if err := fieldRequired(obj, "metadata", "metadata"); err != nil {
		return nil, err
	}
	raw := obj["metadata"]
	if isNull(raw) {
		return nil, errInvalid("metadata is required")
	}
	// The work wire deletes only on an explicit null; an empty string is a
	// literal value (unlike the environment rule), hence emptyDeletes=false.
	upserts, deletes, err := splitMetadataPatch(raw, false)
	if err != nil {
		return nil, err
	}
	// After the body is validated, the order the reference was recorded taking:
	// on …/work/poll an empty body is refused for the body, a valid one for the
	// work id (2026-09-12 batch1 #58 and #59).
	if err := checkWorkID(workID); err != nil {
		return nil, err
	}
	ctx := r.Context()
	tx, err := s.beginResourceWrite(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	w, err := queue.UpdateMetadata(ctx, tx, envID, workID, upserts, deletes)
	if err != nil {
		return nil, mapWorkErr(err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return toWire(w), nil
}

// ackWork acknowledges a polled item (POST .../work/{work_id}/ack), moving it
// queued → starting.
func (s *server) ackWork(r *http.Request) (any, error) {
	envID, workID, err := s.workScope(r)
	if err != nil {
		return nil, err
	}
	if err := checkWorkID(workID); err != nil {
		return nil, err
	}
	w, err := s.queue.AckWorker(r.Context(), envID, workID, r.Header.Get(domain.WorkDispatchHeader) == domain.WorkDispatchVersion)
	if err != nil {
		return nil, mapWorkErr(err)
	}
	return toWire(w), nil
}

// heartbeatWork applies the optimistic-concurrency heartbeat (POST
// .../work/{work_id}/heartbeat).
func (s *server) heartbeatWork(r *http.Request) (any, error) {
	envID, workID, err := s.workScope(r)
	if err != nil {
		return nil, err
	}
	if err := checkWorkID(workID); err != nil {
		return nil, err
	}
	expected := r.URL.Query().Get("expected_last_heartbeat")
	if expected == "" {
		return nil, errInvalid("expected_last_heartbeat is required")
	}
	res, err := s.queue.Heartbeat(r.Context(), envID, workID, expected, heartbeatTTL(r))
	if err != nil {
		return nil, mapWorkErr(err)
	}
	// Byte for byte what encoding/json renders a UTC time.Time as — the form
	// this field had before it could be empty, and the one the worker echoes
	// back for Heartbeat to parse as its next precondition.
	last := ""
	if res.LastHeartbeat != nil {
		last = res.LastHeartbeat.UTC().Format(time.RFC3339Nano)
	}
	return heartbeatWire{
		LastHeartbeat: last,
		LeaseExtended: res.LeaseExtended,
		State:         res.State,
		TTLSeconds:    res.TTLSeconds,
		Type:          "work_heartbeat",
	}, nil
}

// stopWork stops a work item (POST .../work/{work_id}/stop) and answers 200
// with the BetaSelfHostedWork after the transition, rendered as GET
// .../work/{work_id} renders it — the recorded service's answer to every one of
// its recorded stops, and the spec's declared return (#804). A stop of an item
// already at or past the requested transition — any stop of a stopped item, a
// graceful stop of a stopping one — changes nothing and answers the item as it
// stands, as every recorded repeat stop does, rather than the 409 this route
// once gave.
func (s *server) stopWork(r *http.Request) (any, error) {
	envID, workID, err := s.workScope(r)
	if err != nil {
		return nil, err
	}
	if err := checkWorkID(workID); err != nil {
		return nil, err
	}
	force, err := parseStopForce(r)
	if err != nil {
		return nil, err
	}
	ctx := r.Context()
	// stopped is terminal: no statement moves a stopped row to another state.
	// So a stop of a stopped item moves nothing and owes nothing, and is
	// answered as it stands without the lock below. It is the routine repeat,
	// not an edge: the reference worker follows each force stop with a graceful
	// one.
	cur, err := s.queue.GetWork(ctx, envID, workID)
	if err != nil {
		return nil, mapWorkErr(err)
	}
	if cur.State == "stopped" {
		return toWire(cur), nil
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// The session row lock first (plan 35 decision 13 iii): a one-pass worker
	// that stops its item after its found set may leave calls a sibling
	// thread committed under the live item, and the re-arm below must be
	// serialized with every settlement and trigger that appends calls or
	// enqueues — not rest on ON CONFLICT's wait-and-recheck.
	if _, err := tx.Exec(ctx, `SELECT 1 FROM sessions WHERE id = $1 AND workspace_id=$2 FOR UPDATE`, cur.SessionID, workspace.ID(ctx)); err != nil {
		return nil, err
	}
	w, moved, err := s.queue.StopWith(ctx, tx, envID, workID, force)
	if err != nil {
		return nil, mapWorkErr(err)
	}
	// A tool_exec (the only kind the work API serves) that the stop moved to
	// stopped is re-armed. A stop that moved nothing owes nothing: the
	// transition that stopped the item already re-armed its session, and a
	// second re-arm would hand the same calls out again for every repeated
	// stop. A graceful stop that parked the item stopping — starting or
	// active, whether or not a beat ever reached it — is not yet stopped and
	// owes nothing yet: the calls are still its worker's. The re-arm is owed
	// once, by whichever path finishes the wind-down: the worker's own stop,
	// which lands here again once its heartbeat or its claim has told it, or,
	// for a wind-down nobody finishes, the poll that finalizes it past its
	// lease and WindDown (finalizeAbandoned), in the same transaction.
	var pause events.ToolPause
	if moved && w.State == "stopped" {
		if pause, err = s.rearm(ctx, tx, envID, cur.SessionID, workID); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	pause.RecordMoves(ctx)
	return toWire(w), nil
}

// rearm queues a fresh exec item for the session's runnable platform calls
// after its tool_exec reached stopped (plan 35 decision 13 iii): the kind the
// send trigger would pick — mcp_exec first, the only driver that can answer
// one; the runnable set, so an ask-gated sibling call never loops stop →
// re-arm → nothing runnable → stop. Under the session row lock the caller
// holds, serialized with every settlement and trigger that appends calls.
func (s *server) rearm(ctx context.Context, tx pgx.Tx, envID, sessionID, workID domain.ID) (events.ToolPause, error) {
	var pause events.ToolPause
	var acked, reports bool
	if err := tx.QueryRow(ctx, `SELECT acknowledged_at IS NOT NULL, dispatch_work_id IS NOT DISTINCT FROM id FROM work_items
        WHERE id=$1 AND session_id=$2 AND environment_id=$3 AND workspace_id=$4`, workID, sessionID, envID, workspace.ID(ctx)).Scan(&acked, &reports); err != nil {
		return pause, err
	}
	if acked {
		var err error
		if pause, err = s.recoverWorker(ctx, tx, envID, sessionID, reports); err != nil {
			return pause, err
		}
	}
	kind, err := execKindFor(ctx, tx, sessionID, nil, nil)
	if err != nil {
		return pause, err
	}
	if kind == "" {
		if acked {
			return pause, s.queue.RetirePendingWorker(ctx, tx, envID, sessionID)
		}
		return pause, nil
	}
	_, err = s.queue.Enqueue(ctx, tx, envID, sessionID, kind)
	return pause, err
}

// finalizeAbandoned finalizes the environment's abandoned wind-downs, each
// with the re-arm it owes in the same transaction, under the session row
// lock stopWork shares: committed together, a crash between them cannot
// strand the session's runnable calls behind a row already stopped — one
// still stopping is retried by the next poll. The guarded flip re-checks the
// candidate under the lock, so racing polls settle and re-arm each session
// exactly once. The lock is taken SKIP LOCKED: a session a settlement or a
// send holds is left for the next poll rather than blocking this one past
// its window.
func (s *server) finalizeAbandoned(ctx context.Context, envID domain.ID) error {
	items, err := s.queue.ListAbandoned(ctx, envID)
	if err != nil {
		return err
	}
	var failures error
	var deferred []string
	for _, it := range items {
		tx, err := s.pool.Begin(ctx)
		if err != nil {
			return err
		}
		err = func() error {
			defer func() { _ = tx.Rollback(ctx) }()
			var one int
			err := tx.QueryRow(ctx, `SELECT 1 FROM sessions WHERE id = $1 AND workspace_id=$2 FOR UPDATE SKIP LOCKED`,
				it.SessionID.String(), workspace.ID(ctx)).Scan(&one)
			if errors.Is(err, pgx.ErrNoRows) {
				// The session lock is busy. Let the next poll reach
				// work beyond this batch instead of trying it again.
				deferred = append(deferred, it.ID.String())
				return nil
			}
			if err != nil {
				return err
			}
			done, err := s.queue.FinalizeAbandoned(ctx, tx, envID, it.ID)
			if err != nil {
				return err
			}
			if !done {
				return nil
			}
			// Retirement may need the unreserved follow-up queued during
			// wind-down. A concurrent metadata update must not stall this poll.
			// If busy, roll back both the stop and its settlement and yield.
			if _, err := tx.Exec(ctx, `SELECT id FROM work_items
       WHERE environment_id=$1 AND session_id=$2 AND workspace_id=$3 AND kind='tool_exec'
         AND state='queued' AND lease_expires_at IS NULL FOR UPDATE NOWAIT`, envID, it.SessionID, workspace.ID(ctx)); err != nil {
				if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok && pgErr.Code == "55P03" {
					deferred = append(deferred, it.ID.String())
					return nil
				}
				return err
			}
			pause, err := s.rearm(ctx, tx, envID, it.SessionID, it.ID)
			if err != nil {
				return err
			}
			if err := tx.Commit(ctx); err != nil {
				return err
			}
			pause.RecordMoves(ctx)
			return nil
		}()
		if err != nil {
			deferred = append(deferred, it.ID.String())
			failures = errors.Join(failures, err)
			if ctx.Err() != nil {
				break
			}
		}
	}
	if len(deferred) > 0 {
		failures = errors.Join(failures, s.queue.YieldRecoveries(ctx, envID, deferred))
	}
	return failures
}

// heartbeatTTL reads desired_ttl_seconds (default 30, clamped to
// maxHeartbeatTTLSeconds). A non-positive or unparseable value falls back to the
// default.
func heartbeatTTL(r *http.Request) int64 {
	ttl := int64(defaultHeartbeatTTLSeconds)
	if v := r.URL.Query().Get("desired_ttl_seconds"); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil && n > 0 {
			ttl = n
		}
	}
	if ttl > maxHeartbeatTTLSeconds {
		ttl = maxHeartbeatTTLSeconds
	}
	return ttl
}

// parseStopForce reads the optional {force?:bool} stop body; an empty body means
// a graceful stop (force false).
func parseStopForce(r *http.Request) (bool, error) {
	var req struct {
		Force bool `json:"force"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil && err != io.EOF {
		return false, errInvalid("invalid stop request body: %v", err)
	}
	return req.Force, nil
}

// reclaimWindow reads reclaim_older_than_ms (default 5000). The reference
// validates it as pydantic does a bounded integer: a 0 was recorded refused
// with `reclaim_older_than_ms: Input should be greater than or equal to 1`
// (2026-09-02 batch2 #352 `work.poll.requeued-item`), so it is read by
// pydanticInt, whose other sentence the same validator was recorded giving
// the console's limit (2026-09-05 batch2 `rec83.edge5.list.limit.abc`) and
// this parameter never was. Absent or empty is the default. A value over
// maxReclaimMs is clamped to it, ours — one past any machine integer
// included, which pydanticInt saturates — so it can never overflow
// time.Duration into a past (negative) reservation.
func reclaimWindow(r *http.Request) (time.Duration, error) {
	vs, ok := r.URL.Query()["reclaim_older_than_ms"]
	if !ok {
		return defaultReclaimMs * time.Millisecond, nil
	}
	// Repeated, it is refused as block_ms is, rather than read by its first
	// value with the rest silently ignored (unrecorded, so in our words).
	if len(vs) != 1 {
		return 0, errInvalid("reclaim_older_than_ms must be given at most once")
	}
	if vs[0] == "" {
		return defaultReclaimMs * time.Millisecond, nil
	}
	n, err := pydanticInt("reclaim_older_than_ms", vs[0], 1)
	if err != nil {
		return 0, err
	}
	return time.Duration(min(n, maxReclaimMs)) * time.Millisecond, nil
}
