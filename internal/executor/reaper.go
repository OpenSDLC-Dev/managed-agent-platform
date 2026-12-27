package executor

// The sandbox reaper (plan 24): the one owner of sandbox destruction. It lives
// in the executor because this is the only process holding both the sandbox
// provider and the pool, and it needs no coordination across replicas — Owned
// is endpoint-local and Reap is idempotent, so N executors reap concurrently.
// Endpoint-local shards cleanly on Docker, where it is one daemon's
// containers, and not on Kubernetes, where it is one namespace's pods and the
// chart puts every replica in the same namespace: those replicas see each
// other's sandboxes and race for them, which costs a redundant listing and
// nothing more, the per-session advisory lock serializing the one pair that
// must not interleave.
//
// Teardown is paced by the reap interval rather than delayed to it: a session's
// end publishes a wake this package listens for (reapkick.go, plan 48), so the
// interval is the worst case for teardown and no longer the usual one. A lost
// wake costs one interval, which is where teardown was before the kick existed.
// A wake is also work: every listening executor sweeps everything it owns, so
// the cost of the kick scales with the rate sessions end and, on Kubernetes,
// with the replica count sharing the namespace. What the wire sees is unchanged either way, which is nothing — no
// API surface exposes a sandbox's existence.

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/blob"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/events"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/gatetoken"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sandbox"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/workspace"
)

// MetricSessionsReaped counts reaped sessions by tier.
const MetricSessionsReaped = "sandbox.sessions.reaped"

// reapTier classifies why a session's sandbox may be destroyed. The zero value
// means it may not.
type reapTier string

const (
	tierNone reapTier = ""
	// tierDeleted: the session row is gone. The checkpoint blob goes too —
	// nothing will ever resume this session.
	tierDeleted reapTier = "deleted"
	// tierArchived / tierTerminated: the session record persists, so its
	// checkpoint blob stays until the row itself is deleted.
	tierArchived   reapTier = "archived"
	tierTerminated reapTier = "terminated"
	// tierIdle: the session is idle past the configured TTL with no work owed
	// and no unanswered ask — its workspace is checkpointed, then the sandbox
	// goes (plan 24 slice 5). A later user.message provisions fresh and
	// restores.
	tierIdle reapTier = "idle"
)

// sessionLockKey maps a session id onto the Postgres advisory-lock keyspace.
// One derivation shared by the reaper and provisionSandbox — the whole point
// of the lock is that both sides compute the same key. FNV-1a over the id: the
// keyspace is 64-bit and ids are random, so a collision merely serializes two
// unrelated sessions' provisions, costing latency, never correctness.
func sessionLockKey(id domain.ID) int64 {
	h := fnv.New64a()
	h.Write([]byte(id))
	return int64(h.Sum64())
}

// reapHookAfterClassify, when non-nil, runs between the pre-lock candidate
// classification and the lock acquisition. Test-only: it is the seam that
// proves the criteria are re-read under the lock (a session revived in that
// window must not be reaped on the stale answer). Always nil in production.
var reapHookAfterClassify func(domain.ID)

// reapLoop drives one reap pass at startup, then one per interval or sooner
// when a session's end kicks it (plan 48). Both wakes run the same pass as
// that first one: the kick says only that something ended somewhere, so what it
// triggers is the ordinary sweep, which re-reads this endpoint's own holding
// and classifies it under the session lock exactly as the ticker's pass does.
func (e *Executor) reapLoop(ctx context.Context) {
	t := time.NewTicker(e.cfg.ReapInterval)
	defer t.Stop()
	for {
		// The pass runs before the first wait, which is the order the five
		// control-plane sweeps take and for the same reason: a ticker does not
		// fire when it is created, so an executor restarting more often than
		// ReapInterval would never reap on its own. The kick listener's sweep
		// on every LISTEN establish looks like a boot pass and is not one this
		// loop may rely on — a listener whose target never admits a LISTEN
		// retries every reapKickBackoff forever without ever establishing, and
		// retrying is not arriving (#709).
		//
		// A pass at boot is safe on every endpoint at once for this loop's own
		// reason: it lists only its own holding and classifies each session
		// under the session lock, which is exactly what the kick-driven pass
		// already does at that moment today.
		if err := e.reapPass(ctx); err != nil && ctx.Err() == nil {
			slog.WarnContext(ctx, "reap pass incomplete; the next interval retries", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-e.kick:
		}
	}
}

// wake asks for one sweep, dropping the request when a sweep is already owed.
// Coalescing is what makes the kick affordable: a pass costs one endpoint
// listing plus a classification per owned sandbox, so a bulk delete of a
// hundred sessions must cost the sweep that sees all hundred, not a hundred
// sweeps.
func (e *Executor) wake() {
	select {
	case e.kick <- struct{}{}:
	default:
	}
}

// reapPass sweeps this endpoint's owned sessions once. Per-session failures
// are joined, not fatal to the pass — one wedged session must not shield the
// rest of the endpoint from teardown.
func (e *Executor) reapPass(ctx context.Context) error {
	owned, err := e.provider.Owned(ctx)
	if err != nil {
		return fmt.Errorf("list owned sessions: %w", err)
	}
	var errs error
	for _, sid := range owned {
		if err := e.reapSession(ctx, sid); err != nil {
			errs = errors.Join(errs, fmt.Errorf("session %s: %w", sid, err))
		}
	}
	return errs
}

// Even an ungated session needs the final round trip on the lock holder.
// A successor can both acquire the lock and finish restoring before a
// disconnected executor sees its next database error.
func (e *Executor) reapLocked(ctx context.Context, conn *pgxpool.Conn, sid domain.ID, instance string) error {
	return e.provider.ReapLocked(ctx, sid, sandbox.ReapGuard{
		InstanceID: instance,
		Retire: func(ctx context.Context) error {
			return gatetoken.Revoke(ctx, conn, sid.String())
		},
	})
}

// reapSession destroys one session's holding when its database lifecycle says
// so: candidate classification → per-session advisory try-lock → the
// authoritative re-classification under the lock (plan 24 D4 — the pre-lock
// answer is stale the moment it returns) → for the deleted tier, the
// checkpoint blob first (a failed blob delete aborts while the sandbox is
// still owned, keeping the retry trigger) → Reap.
func (e *Executor) reapSession(ctx context.Context, sid domain.ID) error {
	tier, _, err := e.classifyForReap(ctx, e.pool, sid)
	if err != nil || tier == tierNone {
		return err
	}
	if reapHookAfterClassify != nil {
		reapHookAfterClassify(sid)
	}

	// Try-lock, deliberately: a held lock is a provision in flight — the
	// session is in use, this pass skips it, the next one re-asks. Blocking
	// here would pin the reaper behind an image pull.
	conn, err := e.pool.Acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release()
	var locked bool
	if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, sessionLockKey(sid)).Scan(&locked); err != nil {
		return err
	}
	if !locked {
		return nil
	}
	defer unlockSession(conn, sid)

	// Re-classify on the connection already holding the lock — a second pool
	// acquisition here would deadlock a deliberately tiny pool.
	tier, workspaceID, err := e.classifyForReap(ctx, conn, sid)
	if err != nil || tier == tierNone {
		return err
	}
	// The deleted tier removes only the blob: the marker row died inside the
	// deleting transaction itself (internal/api deleteSession) — a tombstone
	// cannot exist without that transaction having run, and the reaper could
	// never own the row anyway, since a session whose sandbox was already
	// idle-reaped never reappears in Owned.
	if tier == tierDeleted && e.blobs != nil {
		if err := e.blobs.Delete(ctx, blob.SessionCheckpointKey(sid.String())); err != nil {
			return fmt.Errorf("delete checkpoint blob: %w", err)
		}
	}
	// Wait for writers even on an incomplete restore or replacement.
	// Only the recorded workspace can publish memory or a checkpoint.
	var instance, target string
	if tier != tierDeleted {
		ctx = workspace.WithID(ctx, workspaceID)
		sb, err := attachIdle(ctx, sid, e.provider.AttachLocal)
		if err != nil {
			return fmt.Errorf("check sandbox before reap: %w", err)
		}
		instance, err = e.publishableInstance(ctx, conn, sid, sb)
		if err != nil {
			return fmt.Errorf("check workspace before reap: %w", err)
		}
		target = instance
		if sb != nil {
			target = sb.InstanceID()
		}
		if sb != nil && instance != "" {
			if err := e.syncMemoryStandalone(ctx, conn, sb, sid); err != nil {
				return fmt.Errorf("memory sync: %w", err)
			}
		}
	}
	if tier == tierIdle && instance != "" {
		// D8, as the plan wrote it: only the two failures the agent's own
		// sandbox causes degrade to reap-without-checkpoint, loudly — a
		// workspace over the budget (an agent must not pin its sandbox
		// immortal by filling the disk) and a sandbox that cannot be read.
		// A failure outside the sandbox — the executor's spool disk, the
		// object store, the marker write — aborts instead: the sandbox stays
		// owned, the TTL is a floor not a deadline, and the next pass retries,
		// exactly like the deleted tier's failed blob delete. The capture
		// metric records the outcome; a failed capture writes no marker, so
		// the next provision starts fresh.
		switch err := e.captureCheckpoint(ctx, conn, sid, instance); {
		case err == nil:
		case errors.Is(err, errCaptureSessionDeleted):
			// A concurrent DELETE won the race past the re-classification;
			// the capture already withdrew its blob and wrote no marker.
			// Nothing is lost by proceeding — deletion wanted the data gone.
			slog.InfoContext(ctx, "session deleted during idle capture; reaping without a checkpoint",
				"session", sid, "error", err)
		case errors.Is(err, ErrCheckpointTooLarge), errors.Is(err, errCaptureDegradable):
			slog.WarnContext(ctx, "idle reap proceeds without a checkpoint",
				"session", sid, "error", err)
		default:
			return fmt.Errorf("capture checkpoint: %w", err)
		}
	}
	if err := e.reapLocked(ctx, conn, sid, target); err != nil {
		return err
	}
	recordSessionReaped(ctx, tier)
	return nil
}

// idleTTL is the idle tier's effective TTL: the configured value, or zero —
// tier off — when no object store exists to hold the checkpoints reaping
// would take (Run logs that disablement once at startup).
func (e *Executor) idleTTL() time.Duration {
	if e.blobs == nil {
		return 0
	}
	return e.cfg.SandboxIdleTTL
}

// classifyForReap reads the tier and workspace from the database — never
// from a caller's claim — and answers tierNone for anything that is not a
// **cloud** session: a self_hosted session's sandbox carries the same
// ownership label but belongs to the customer's BYOC worker, which never
// takes the advisory lock, so on a shared daemon it is not the platform's to
// destroy in any tier. The deleted tier requires the tombstone deleteSession
// writes (which records the kind, the row being gone), not merely a missing
// row: a missing row also describes a holding that was never this
// deployment's (a second deployment sharing the Docker daemon or K8s
// namespace labels sandboxes with ids this database never saw), and those are
// skipped. Archived beats terminated and waits for a pending archive harvest.
// The idle tier (plan 24 slice 5) takes what remains only when armed
// (idleTTL() > 0) and every predicate holds in the same snapshot: status
// idle, last activity older than the TTL, no queued/starting/active work
// item (a pending harvest or tool_exec must find the tree it was enqueued
// against), no work item stopped within the last lease TTL (an interrupt
// cancels the row immediately, but the physical claimant only notices at its
// next lease renewal — until the executor's own lease TTL has passed, the
// tool may still be running in the sandbox), and no unanswered tool call
// (external waiting is still mid-turn and must retain its sandbox; the tool read
// is ordered before the main query, see below). `user.interrupt` does not
// reap — an interrupted-then-abandoned session falls to the TTL like any
// other. Running and rescheduling stay untouchable: each has a turn in flight
// or being retried, and that turn needs the sandbox.
func (e *Executor) classifyForReap(ctx context.Context, q events.Querier, sid domain.ID) (reapTier, string, error) {
	// The idle tier's outstanding-tool exclusion is read BEFORE the main criteria query,
	// deliberately: the two reads are separate snapshots, and a result
	// batch answers a call, schedules the continuation and updates status
	// in ONE transaction. Tools-first means that transaction
	// either lands before both reads (the main query then sees running or the
	// live work item — ineligible) or after the tool read (the tool read still
	// saw the unanswered call — ineligible). Main-first would let the
	// transaction land between the reads and both come back permissive.
	toolBlocked := false
	if e.idleTTL() > 0 {
		blocked, err := events.HasUnansweredToolUse(ctx, q, sid, nil)
		if err != nil {
			return tierNone, "", err
		}
		toolBlocked = blocked
	}

	var status, kind, workspaceID string
	var archived, idlePastTTL, liveWork, archiveHarvest bool
	err := q.QueryRow(ctx,
		`SELECT s.status, s.archived_at IS NOT NULL, e.kind, s.workspace_id,
		        s.updated_at < now() - make_interval(secs => $2),
		        EXISTS (SELECT 1 FROM work_items w
		                WHERE w.session_id = s.id
		                  AND (w.state IN ('queued', 'starting', 'active')
		                       OR (w.state = 'stopped'
		                           AND w.stopped_at > now() - make_interval(secs => $3)))),
		        s.archived_at IS NOT NULL AND EXISTS (
		            SELECT 1 FROM work_items w WHERE w.session_id = s.id
		              AND w.kind = 'outputs_harvest' AND w.state IN ('queued', 'starting', 'active')
		              AND w.metadata @> '{"archive_harvest":true}')
		 FROM sessions s JOIN environments e ON e.id = s.environment_id
		 WHERE s.id = $1`, sid.String(), e.idleTTL().Seconds(), e.cfg.LeaseTTL.Seconds()).
		Scan(&status, &archived, &kind, &workspaceID, &idlePastTTL, &liveWork, &archiveHarvest)
	if errors.Is(err, pgx.ErrNoRows) {
		var deadKind string
		err := q.QueryRow(ctx,
			`SELECT environment_kind FROM deleted_sessions WHERE id = $1`, sid.String()).Scan(&deadKind)
		if errors.Is(err, pgx.ErrNoRows) {
			return tierNone, "", nil
		}
		if err != nil {
			return tierNone, "", err
		}
		if deadKind == string(domain.EnvCloud) {
			return tierDeleted, "", nil
		}
		return tierNone, "", nil
	}
	if err != nil {
		return tierNone, "", err
	}
	if kind != string(domain.EnvCloud) {
		return tierNone, "", nil
	}
	if archived {
		if archiveHarvest {
			return tierNone, "", nil
		}
		return tierArchived, workspaceID, nil
	}
	if status == string(domain.SessionTerminated) {
		return tierTerminated, workspaceID, nil
	}
	if e.idleTTL() > 0 && status == string(domain.SessionIdle) &&
		idlePastTTL && !liveWork && !toolBlocked {
		return tierIdle, workspaceID, nil
	}
	return tierNone, "", nil
}

// unlockSession releases a session's advisory lock on its own detached
// context — a cancelled reap must still unlock. A failed unlock must not
// return a healthy connection to the pool still holding the lock (session
// advisory locks survive a pool release), so the connection is closed
// instead: the server frees every lock a closing connection holds.
func unlockSession(conn *pgxpool.Conn, sid domain.ID) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(context.Background()), 5*time.Second)
	defer cancel()
	if _, err := conn.Exec(ctx, `SELECT pg_advisory_unlock($1)`, sessionLockKey(sid)); err != nil {
		_ = conn.Conn().Close(ctx)
		slog.Warn("advisory unlock failed; closing the connection so the server frees the lock",
			"session", sid, "error", err)
	}
}

// recordSessionReaped counts one reaped session by tier (bounded values).
func recordSessionReaped(ctx context.Context, tier reapTier) {
	counter, err := otel.GetMeterProvider().Meter(meterName).Int64Counter(
		MetricSessionsReaped,
		metric.WithDescription("Sandboxes destroyed by the reaper, by lifecycle tier."))
	if err != nil {
		return
	}
	counter.Add(ctx, 1, metric.WithAttributes(attribute.String("tier", string(tier))))
}
