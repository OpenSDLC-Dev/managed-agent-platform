// Package events implements the append-only session event log — the single
// source of truth for session state — plus its live fan-out: per-session seq
// allocation, list queries, a Postgres LISTEN/NOTIFY broker for SSE
// subscribers, ephemeral event_start/event_delta preview frames, and the
// span.* events emitted from the same instrumentation point as OTel spans.
package events

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sessioncost"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Notification channels shared by every control-plane replica. Payloads carry
// the subscription key — the session id, or for work items the environment id
// (and for frames the frame itself); LISTEN is server-wide, so one listening
// connection per process serves every subscriber.
const (
	channelEvents = "map_session_events"
	channelFrames = "map_session_frames"
	channelWork   = "map_work_items"
	// ChannelReapKick is the executor's, not the broker's: the reaper holds
	// its own LISTEN outside the pool, so the name is exported for it rather
	// than dispatched here (plan 48).
	ChannelReapKick = "map_sandbox_reap"
)

// Execer is the single pgx method the NOTIFY producers below need, satisfied
// by a pool and a transaction alike, so the NOTIFY can join the caller's
// commit.
type Execer interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// NotifyWorkEnqueued fires the work-items wake for one environment — the
// producer half of the work API's long poll (#74), which subscribes to the
// broker keyed by the environment id. It runs on the caller's db handle:
// inside a transaction Postgres delivers the NOTIFY only on commit, so a
// subscriber never wakes for a row its re-poll cannot yet see. The payload is
// just a pointer, like the events channel's — the woken poll re-reads the
// queue.
func NotifyWorkEnqueued(ctx context.Context, db Execer, envID domain.ID) error {
	payload, err := json.Marshal(struct {
		EnvironmentID domain.ID `json:"environment_id"`
	}{envID})
	if err != nil {
		return err
	}
	_, err = db.Exec(ctx, `SELECT pg_notify($1, $2)`, channelWork, string(payload))
	return err
}

// NotifyReapKick wakes whichever executors are listening to sweep their owned
// sandboxes now rather than at their next interval — the producer half of the
// session-end kick (#354, plan 48). It carries no payload on purpose. The
// durable statement of what is owed is the row the ending transaction wrote —
// the deleted_sessions tombstone for a delete, archived_at for an archive —
// which every reaper re-reads and re-classifies under its session lock; a
// session id here would be a fact the
// consumer must not trust anyway, since the wake reaches executors that own
// nothing of that session. So this only ever says look again, never what to do,
// and losing it costs one interval rather than a sandbox.
//
// Like NotifyWorkEnqueued it runs on the caller's db handle and is meant to
// ride the ending transaction: Postgres delivers a NOTIFY only on commit, so
// the wake cannot reach a reaper before the row it is owed to, and an
// ending that rolls back wakes nobody. Riding the commit is also what keeps
// the kick off the response path — a session's end publishes it as one more
// statement in a transaction it was already running, rather than as post-commit
// work with a budget, a failure to report, and a window where the commit lands
// and the process dies before the wake goes out.
func NotifyReapKick(ctx context.Context, db Execer) error {
	_, err := db.Exec(ctx, `SELECT pg_notify($1, '')`, ChannelReapKick)
	return err
}

// Sentinel errors the API layer maps onto wire error envelopes.
var (
	ErrSessionNotFound   = errors.New("session not found")
	ErrSessionArchived   = errors.New("session is archived")
	ErrSessionTerminated = errors.New("session is terminated")
)

// NewEvent is one event to append. Payload holds the normalized type-specific
// wire fields only — never id/type/processed_at, which live on the envelope.
type NewEvent struct {
	WebTool, WebToolCall string    // successful backend call, internal only
	ID                   domain.ID // optional; generated when empty (previews pre-allocate)
	Type                 domain.EventType
	Payload              json.RawMessage
	ProcessedAt          *time.Time // nil = queued, awaiting in-order processing
	// ThreadID is the emitting child thread; zero means the primary thread
	// (plan 35 decision 2). CrossPosted marks a child's event the session
	// view — the primary thread's own — also surfaces: a child's status
	// events, an ask-gated call and the answer to it. Stored once; each
	// surface filters (ListQuery.Scope).
	ThreadID    domain.ID
	CrossPosted bool
	// Restated marks a session-level close (idle, rescheduled, terminated)
	// emitted while the session's stored status was not running: a re-idle,
	// or a move between two statuses neither of which runs. It closes no
	// running interval, and drops one still open (plan 68, usage.go step).
	// TransitionThread sets it, as does any emitter that builds such an
	// event itself.
	Restated bool
}

// Log is the append-only event store over the shared pool.
type Log struct {
	pool *pgxpool.Pool
}

func NewLog(pool *pgxpool.Pool) *Log { return &Log{pool: pool} }

// AppendOptions are same-transaction side effects of an append: the session
// state machine's invariant is that the sessions row (status, usage) and the
// event log can never disagree, so both change under the one session row lock
// the append already holds.
type AppendOptions struct {
	// ThreadID is the thread the append settles for — the turn's thread, empty
	// for the primary (plan 35 decision 5): AddUsage folds into its row and
	// MarkProcessedThrough stamps its own events alone, never a sibling's
	// queued input.
	ThreadID domain.ID
	// SetStatus flips sessions.status alongside the append. The batch should
	// carry the matching session.status_* event; this option only moves the
	// resource column. TransitionThread, which derives the status from the
	// threads', writes the column itself — callers hand it the status it
	// moved to, so the self-committing wrappers count the transition.
	SetStatus *domain.SessionStatus
	// AddUsage folds one model turn's usage into sessions.usage and the
	// thread's.
	AddUsage      *domain.ModelUsage
	CostCall      string
	ReportedUsage *domain.ModelUsage
	// MarkProcessedThrough stamps processed_at on the thread's
	// still-unprocessed request inputs (RequestInputTypes) at seq <= the
	// watermark. Zero means no stamping. A request's start stamps what it
	// consumes (Consume); this is left for the one failure no request
	// follows, the brain's unrouted model.
	MarkProcessedThrough int64
	// Consume stamps the thread's still-unprocessed request inputs below this
	// batch's first row, the ones the model request that row opens consumes
	// (#793). The row's processed_at is taken from this process's clock once
	// the session row lock is held, and the inputs are stamped 1 µs before it,
	// as the reference stamps them. After the lock, so an input that committed
	// while this append waited on it is never dated before the start was free
	// to run; this process's clock, because the brain stamps the request's
	// agent.thinking, agent.message and span.model_request_end on it too, so
	// the request's inputs and outputs read in order whatever the database's
	// clock says. A stamp another process writes — created_at, from the
	// database, or an answer's processed_at, from whichever process took it —
	// can still skew against these by the difference between the two hosts'
	// clocks, as it could before #793, and created_at also by what is left of
	// a backwards step of its clock (the INSERT's floor, #411). Only a
	// span.model_request_start leading the batch may set it; AppendInTx
	// refuses any other batch.
	Consume bool
	// MutateOutcomes read-modify-writes sessions.outcome_evaluations under the
	// same row lock (the AddUsage pattern): the projection changes atomically
	// with the events that change it, so log and resource can never disagree.
	MutateOutcomes func([]domain.OutcomeEvaluation) ([]domain.OutcomeEvaluation, error)
	// Thinking keeps the settled turn's thinking blocks for replay (#67), written
	// by this transaction after the batch, so a turn that does not commit keeps
	// none. Each names an agent.thinking event appended earlier in the turn.
	Thinking []ThinkingBlock
	// Then runs inside the same transaction after the insert (work enqueue,
	// counters). An error aborts the whole append.
	Then func(ctx context.Context, tx pgx.Tx) error
}

// Append durably appends events to one session's log in order, allocating
// the per-session seq under the session row lock (concurrent appends to the
// same session serialize; different sessions don't contend), and notifies
// stream subscribers on commit.
func (l *Log) Append(ctx context.Context, sessionID domain.ID, evs []NewEvent) ([]domain.Event, error) {
	return l.AppendWith(ctx, sessionID, evs, AppendOptions{})
}

// AppendWith is Append plus atomic session-state side effects.
func (l *Log) AppendWith(ctx context.Context, sessionID domain.ID, evs []NewEvent, opts AppendOptions) ([]domain.Event, error) {
	tx, err := l.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	out, err := l.AppendInTx(ctx, tx, sessionID, evs, opts)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	// After the commit, never before: a status change that rolled back did not
	// happen. AppendInTx writes the column but the caller commits it, so the
	// count belongs here, at the self-committing wrapper's own commit.
	if opts.SetStatus != nil {
		RecordSessionStatus(ctx, *opts.SetStatus)
	}
	return out, nil
}

// AppendInTx is AppendWith inside a caller-owned transaction, for callers
// that must decide the batch under the session row lock (the API's state
// machine reads the current status FOR UPDATE, builds the batch, and appends
// — all one commit). The NOTIFY still fires only on the caller's commit.
//
// It places a session.usage immediately before each session.status_idle in
// evs (plan 68), so the events it returns can outnumber evs: match them to
// the batch by ID, never by index.
func (l *Log) AppendInTx(ctx context.Context, tx pgx.Tx, sessionID domain.ID, evs []NewEvent, opts AppendOptions) ([]domain.Event, error) {
	// An empty batch is allowed when the options carry side effects (a turn
	// that suspends on tool use changes state without saying anything new).
	if len(evs) == 0 && opts.SetStatus == nil && opts.AddUsage == nil &&
		opts.MarkProcessedThrough == 0 && opts.MutateOutcomes == nil && opts.Then == nil {
		return nil, errors.New("append requires at least one event")
	}
	// A request's start is the only row that consumes (the option's comment):
	// any other would date inputs processed that no request read.
	if opts.Consume && (len(evs) == 0 || evs[0].Type != domain.EventSpanModelRequestStart) {
		return nil, errors.New("consume requires a span.model_request_start first")
	}
	for _, ev := range evs {
		if !ev.Type.Persisted() {
			return nil, fmt.Errorf("event type %q is stream-only and cannot be persisted", ev.Type)
		}
	}

	var (
		archivedAt  *time.Time
		status      domain.SessionStatus
		workspaceID string
		agentName   *string
		storedUsage []byte
		stored      sessionClock
		cap         *string
	)
	err := tx.QueryRow(ctx,
		`SELECT archived_at, status, resolved_agent->>'name', usage, active_seconds, running_since, workspace_id,budget_minor
		   FROM sessions WHERE id = $1 FOR UPDATE`,
		sessionID.String()).Scan(&archivedAt, &status, &agentName, &storedUsage, &stored.active, &stored.since, &workspaceID, &cap)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrSessionNotFound
	}
	if err != nil {
		return nil, err
	}
	if archivedAt != nil {
		return nil, ErrSessionArchived
	}
	// TransitionThread has already written the column for the closing batch.
	// A later worker holding stale input may never append past that batch.
	if status == domain.SessionTerminated && (opts.SetStatus == nil || *opts.SetStatus != domain.SessionTerminated) {
		return nil, ErrSessionTerminated
	}
	if agentName == nil {
		agentName = new(string)
	}

	sid := sessionID.String()
	for _, ev := range evs {
		if ev.WebToolCall != "" {
			if err := sessioncost.SettleWebTool(ctx, tx, sid, ev.ThreadID.String(), ev.WebTool, ev.WebToolCall); err != nil {
				return nil, err
			}
		}
	}
	if opts.CostCall != "" {
		if err := sessioncost.RecordBrainUsage(ctx, tx, sid, sessioncost.Thread(sid, opts.ThreadID.String()), opts.CostCall, opts.ReportedUsage); err != nil {
			return nil, err
		}
	}
	// A session.usage before each session idle, and the session's running
	// time from its status events (plan 68, usage.go) — both from the row read
	// under the lock above, so the stamps they take and read are this append's.
	evs = withUsageSnapshots(evs)
	var (
		clock     *sessionClock
		snapUsage domain.Usage
	)
	if slices.ContainsFunc(evs, func(ev NewEvent) bool { return sessionStatusTypes[ev.Type] || ev.Type == domain.EventSessionUsage }) {
		clock = &stored
	}
	if slices.ContainsFunc(evs, func(ev NewEvent) bool { return ev.Type == domain.EventSessionUsage }) {
		if snapUsage, err = usageAfter(storedUsage, opts.AddUsage); err != nil {
			return nil, err
		}
	}

	// The session's last row, read under the lock: the batch continues its
	// seq and is stamped past its created_at (the INSERT below).
	var (
		seq         int64
		lastCreated *time.Time
	)
	if err := tx.QueryRow(ctx, `SELECT seq, created_at FROM events WHERE session_id = $1 ORDER BY seq DESC LIMIT 1`,
		sessionID.String()).Scan(&seq, &lastCreated); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	// Under the lock, on this process's clock (the option's comment).
	var consumedAt time.Time
	if opts.Consume {
		consumedAt = time.Now().UTC().Truncate(time.Microsecond)
	}

	// One multi-row INSERT: the session row lock is held for a single round
	// trip however large the batch. created_at is statement_timestamp() —
	// the INSERT's own start, real time AFTER the lock was acquired — never
	// the column default now(), which Postgres freezes at BEGIN and so would
	// date a transaction that waited on the lock before the wait. It is one
	// reading for the whole batch, so the batch's rows share a stamp and a
	// clock step inside the statement cannot reorder them, as per-row
	// clock_timestamp() readings could. It is floored a microsecond past the
	// session's last row, which a healthy clock is already past, so created_at
	// never falls back along seq whatever the database clock does (#411):
	// every created_at bound the list filters take cuts the log at one seq,
	// and once a row is past a created_at[gt] bound every later append is
	// too. While a clock that stepped backwards is behind — a forward jump
	// the clock later corrects is such a step, however long — each append
	// advances a microsecond, and created_at runs ahead of the clock by what
	// is left of the step, so a reader subtracting it from the clock reads
	// short: the reason ClearedApprovalWait drops a negative wait. Past the
	// last row rather than at it, so no two appends share a stamp, and a
	// bound taken off one append's last row lists every later append. The
	// floor reads the last row by seq, as the (session_id, seq) index serves
	// it: where a row an older binary wrote, before or during a rolling
	// deploy, sits below the row before it, a new append can still sit below
	// that earlier row until the clock passes it.
	var (
		sb        strings.Builder
		args      = []any{lastCreated, workspaceID}
		out       = make([]domain.Event, 0, len(evs))
		lastStamp time.Time
	)
	sb.WriteString(`INSERT INTO events (id, session_id, seq, type, payload, processed_at, created_at, thread_id, cross_posted, workspace_id) VALUES `)
	for i, ev := range evs {
		seq++
		id := ev.ID
		if id == "" {
			id = domain.NewID("sevt")
		}
		payload := ev.Payload
		if len(payload) == 0 {
			payload = json.RawMessage("{}")
		}
		// The primary thread's own lifecycle events name the session's agent:
		// completed here, under the lock that already read it, so no emitter
		// carries the name around (TransitionThread builds the pair without it).
		if ev.ThreadID == "" && primaryStatusEvents[ev.Type] {
			payload, err = withAgentName(payload, *agentName)
			if err != nil {
				return nil, err
			}
		}
		// The row a Consume opens is processed at the stamp taken above.
		if i == 0 && opts.Consume {
			ev.ProcessedAt = &consumedAt
		}
		// Platform-emitted events carry a required processed_at on the wire
		// (only client events are nullable while queued): emission is
		// processing, so default it rather than stream a malformed shape. The
		// exception is the input the platform delivers,
		// agent.thread_message_received: it is processed when a request
		// consumes it, as the reference stamps it, so it stays null until
		// then — a present null the SDK types as required (#78).
		if ev.ProcessedAt == nil && !ev.Type.StampedOnConsumption() {
			now := time.Now().UTC()
			ev.ProcessedAt = &now
		}
		// A batch is laid out in processing order (#793), so its stamps may
		// not run backwards through it: an event stamped before the one
		// listed ahead of it takes that one's stamp. That holds for every
		// append, so every commit's stamps agree with its order — an ordinary
		// turn's span.model_request_end, stamped when it was built and listed
		// after the agent.* rows stamped here, takes theirs, as do a later
		// interrupt's results, synthesized before an earlier interrupt's idle
		// pair, and a grading start, built before the wake it follows. Only
		// the values move: no reader compares two stamps, they key on
		// processed_at being null or not. A pending event (nil) stays pending.
		if ev.ProcessedAt != nil {
			if ev.ProcessedAt.Before(lastStamp) {
				stamp := lastStamp
				ev.ProcessedAt = &stamp
			}
			lastStamp = *ev.ProcessedAt
		}
		// A usage and the idle after it share one stamp, so the snapshot
		// reads exactly the running time the idle leaves stored.
		if ev.Type == domain.EventSessionUsage && i+1 < len(evs) && evs[i+1].Type == domain.EventSessionStatusIdle && evs[i+1].ProcessedAt == nil {
			stamp := *ev.ProcessedAt
			evs[i+1].ProcessedAt = &stamp
		}
		// At its settled stamp: a usage reports the running time through it,
		// and a status event moves that time.
		if clock != nil && ev.ProcessedAt != nil {
			if ev.Type == domain.EventSessionUsage {
				active := ActiveSecondsAt(clock.active, clock.since, *ev.ProcessedAt)
				if ev.Restated {
					active = clock.active // its idle drops the open interval
				}
				since := clock.since
				if ev.Restated {
					since = nil
				}
				sum, readErr := sessioncost.Read(ctx, tx, sid, "", since, *ev.ProcessedAt, cap)
				if readErr != nil {
					return nil, readErr
				}
				if sum.Blocked && i+1 < len(evs) && evs[i+1].Type == domain.EventSessionStatusIdle {
					var idle struct {
						Stop *domain.StopReason `json:"stop_reason"`
					}
					if err := json.Unmarshal(evs[i+1].Payload, &idle); err != nil {
						return nil, err
					}
					if idle.Stop != nil && idle.Stop.Type == domain.StopEndTurn {
						idle.Stop = &domain.StopReason{Type: domain.StopBudgetReached}
						evs[i+1].Payload = mustJSON(idle)
					}
				}
				if payload, err = pricedSnapshot(snapUsage, active, sum, cap); err != nil {
					return nil, err
				}
			}
			if clock.since != nil && !ev.Restated && sessionStatusTypes[ev.Type] && ev.Type != domain.EventSessionStatusRunning {
				if err := sessioncost.CloseRuntime(ctx, tx, sid, *clock.since, *ev.ProcessedAt); err != nil {
					return nil, err
				}
			}
			clock.step(ev.Type, *ev.ProcessedAt, ev.Restated)
		}
		if i > 0 {
			sb.WriteString(", ")
		}
		n := len(args)
		fmt.Fprintf(&sb, "($%d, $%d, $%d, $%d, $%d, $%d, GREATEST(statement_timestamp(), $1::timestamptz + interval '1 microsecond'), $%d, $%d, $2)",
			n+1, n+2, n+3, n+4, n+5, n+6, n+7, n+8)
		args = append(args, id.String(), sessionID.String(), seq, string(ev.Type), payload, utcOrNil(ev.ProcessedAt),
			nullableID(ev.ThreadID), ev.CrossPosted)
		out = append(out, domain.Event{
			ID:          id,
			SessionID:   sessionID,
			ThreadID:    ev.ThreadID,
			Seq:         seq,
			Type:        ev.Type,
			Body:        payload,
			ProcessedAt: utcOrNil(ev.ProcessedAt),
		})
	}
	if len(evs) > 0 {
		sb.WriteString(` RETURNING created_at`)
		rows, err := tx.Query(ctx, sb.String(), args...)
		if err != nil {
			return nil, err
		}
		for i := 0; rows.Next(); i++ {
			var createdAt time.Time
			if err := rows.Scan(&createdAt); err != nil {
				rows.Close()
				return nil, err
			}
			out[i].CreatedAt = createdAt.UTC()
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	if err := insertThinking(ctx, tx, sessionID, opts.Thinking); err != nil {
		return nil, err
	}
	// Before Then, whose nested append reads the running time this one moved.
	if err := writeSessionClock(ctx, tx, sessionID, clock); err != nil {
		return nil, err
	}

	// The session delegation bound's reset (#447): somebody outside the session
	// asking it for something new returns its autonomy budget. It rides the
	// batch and the session row lock this function already holds, so every path
	// that appends an inbound event resets — the API's send, a worker's tool
	// result, the deployment trigger — and no caller has to remember to.
	//
	// Which types count is domain.EventType.StartsNewWork, and it is narrower
	// than Inbound on purpose: a tool result answers a call the session itself
	// made, and on a self_hosted environment every tool call arrives as one.
	resetDelegation := false
	for _, ev := range evs {
		if ev.Type.StartsNewWork() {
			resetDelegation = true
			break
		}
	}
	if resetDelegation {
		// Guarded on > 0 so the overwhelmingly common append — to a session
		// that has never delegated — does not write the row at all.
		if _, err := tx.Exec(ctx,
			`UPDATE sessions SET delegation_turns = 0, updated_at = now()
			  WHERE id = $1 AND delegation_turns > 0`,
			sessionID.String()); err != nil {
			return nil, err
		}
	}

	if opts.SetStatus != nil {
		if _, err := tx.Exec(ctx,
			`UPDATE sessions SET status = $2, updated_at = now() WHERE id = $1`,
			sessionID.String(), string(*opts.SetStatus)); err != nil {
			return nil, err
		}
	}
	if opts.AddUsage != nil {
		// Read-modify-write is race-free here: the session row lock is held,
		// and the usage was read under it at the top.
		usage, err := usageAfter(storedUsage, opts.AddUsage)
		if err != nil {
			return nil, err
		}
		if _, err := tx.Exec(ctx,
			`UPDATE sessions SET usage = usage || $2::jsonb, updated_at = now() WHERE id = $1`,
			sessionID.String(), usage); err != nil {
			return nil, err
		}
		// The thread's own usage, under the same lock: the turn's thread
		// accumulates what its turns spent, the session the sum over all.
		tid := opts.ThreadID
		if tid == "" {
			tid = domain.PrimaryThreadID(sessionID)
		}
		var threadRaw []byte
		err = tx.QueryRow(ctx,
			`SELECT usage FROM session_threads WHERE id = $1 AND session_id = $2`,
			tid.String(), sessionID.String()).Scan(&threadRaw)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
		if err == nil {
			var threadUsage domain.Usage
			if err := json.Unmarshal(threadRaw, &threadUsage); err != nil {
				return nil, fmt.Errorf("decode stored thread usage: %w", err)
			}
			threadUsage.Add(*opts.AddUsage)
			if _, err := tx.Exec(ctx,
				`UPDATE session_threads SET usage = usage || $2::jsonb, updated_at = now() WHERE id = $1`,
				tid.String(), threadUsage); err != nil {
				return nil, err
			}
		}
	}
	if opts.CostCall != "" || (clock != nil && clock.changed && clock.since == nil) {
		if err := sessioncost.Refresh(ctx, tx, sid, sessioncost.Thread(sid, opts.ThreadID.String())); err != nil {
			return nil, err
		}
	}
	if opts.MutateOutcomes != nil {
		// Read-modify-write is race-free here: the session row lock is held.
		var raw []byte
		if err := tx.QueryRow(ctx,
			`SELECT outcome_evaluations FROM sessions WHERE id = $1`, sessionID.String()).Scan(&raw); err != nil {
			return nil, err
		}
		var evals []domain.OutcomeEvaluation
		if err := json.Unmarshal(raw, &evals); err != nil {
			return nil, fmt.Errorf("decode stored outcome_evaluations: %w", err)
		}
		evals, err := opts.MutateOutcomes(evals)
		if err != nil {
			return nil, err
		}
		if evals == nil {
			evals = []domain.OutcomeEvaluation{}
		}
		buf, err := json.Marshal(evals)
		if err != nil {
			return nil, err
		}
		if _, err := tx.Exec(ctx,
			`UPDATE sessions SET outcome_evaluations = $2, updated_at = now() WHERE id = $1`,
			sessionID.String(), buf); err != nil {
			return nil, err
		}
	}
	if opts.MarkProcessedThrough > 0 {
		// The thread's own rows: a session-wide stamp would mark a sibling's
		// queued input processed before any turn of its read it (decision 5).
		if _, err := tx.Exec(ctx,
			`UPDATE events SET processed_at = clock_timestamp()
			 WHERE session_id = $1 AND seq <= $2 AND processed_at IS NULL
			   AND thread_id IS NOT DISTINCT FROM $3 AND type = ANY($4)`,
			sessionID.String(), opts.MarkProcessedThrough, nullableID(opts.ThreadID), RequestInputTypes); err != nil {
			return nil, err
		}
	}
	if opts.Consume {
		// Every earlier request stamped what it consumed in its own start's
		// commit, so the thread's unstamped request inputs below this one are
		// exactly the ones it consumes. Nothing else of this build's: an answer
		// is its ordered processor's to stamp, and an interrupt its own send's,
		// on receipt.
		//
		// The same statement repairs what a build before #793 left to its
		// settle-time stamp, which stamped everything a turn left unprocessed
		// and is gone: a user.interrupt it wrote unstamped for "the primary's
		// next turn" (an old API replica still does, during a rolling deploy),
		// and an answer an interrupt superseded. An interrupt is always
		// processed on receipt, and an answer whose call already has a
		// processed result has nothing left to wait for, so either is stamped
		// here, with the inputs; an answer to a call still open is left to the
		// walk.
		if _, err := tx.Exec(ctx,
			`UPDATE events e SET processed_at = $4
			 WHERE e.session_id = $1 AND e.seq < $2 AND e.processed_at IS NULL
			   AND e.thread_id IS NOT DISTINCT FROM $3
			   AND (e.type = ANY($5) OR e.type = $6
			     OR (e.type = ANY($7) AND EXISTS (
			          SELECT 1 FROM events r
			           WHERE r.session_id = $1 AND r.seq < $2 AND r.processed_at IS NOT NULL AND r.type = ANY($8)
			             AND COALESCE(r.payload->>'tool_use_id', r.payload->>'custom_tool_use_id', r.payload->>'mcp_tool_use_id')
			               = COALESCE(e.payload->>'tool_use_id', e.payload->>'custom_tool_use_id', e.payload->>'mcp_tool_use_id'))))`,
			sessionID.String(), out[0].Seq, nullableID(opts.ThreadID),
			consumedAt.Add(-time.Microsecond), RequestInputTypes, string(domain.EventUserInterrupt),
			answerTypes, toolResultTypes); err != nil {
			return nil, err
		}
	}
	if opts.Then != nil {
		if err := opts.Then(ctx, tx); err != nil {
			return nil, err
		}
	}

	// NOTIFY fires on commit, so subscribers only ever wake for committed
	// rows. The payload is just a pointer — subscribers re-read the log.
	// An events-free append changed only session state, nothing to re-read.
	if len(evs) > 0 {
		if _, err := tx.Exec(ctx, `SELECT pg_notify($1, $2)`,
			channelEvents, `{"session_id":"`+sessionID.String()+`"}`); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// ListQuery narrows and pages a session's event log. AfterSeq is a keyset
// position (exclusive) in the direction of the sort; created_at never falls
// back along seq because appends serialize per session and each is stamped
// past the last, one stamp per append (AppendInTx, which also names the rows
// an older binary can have left out of order).
type ListQuery struct {
	Types                                        []string
	CreatedGT, CreatedGTE, CreatedLT, CreatedLTE *time.Time
	AfterSeq                                     *int64
	// BeforeSeq keeps the rows below it (seq < BeforeSeq) whatever the sort:
	// the log as it stood under a known row — a request's own span start.
	BeforeSeq *int64
	Desc      bool
	Limit     int // 0 = unlimited
	// Scope narrows the rows to one surface (plan 35 decision 2). ScopeAll,
	// the zero value, reads the whole log — what every internal reader does.
	Scope    Scope
	ThreadID domain.ID // the thread ScopeThread reads; empty is the primary
	// ThreadToolCalls widens the session view with the child threads' tool
	// calls and the results answering them — the rows a BYOC worker must run
	// and answer, and the only ones it can ever see (plan 35 decision 13 i).
	// Read only under ScopeSession; the other scopes already carry them.
	ThreadToolCalls bool
	// HideTools names agent.tool_use calls a surface omits, together with the
	// agent.tool_result answering each, under any scope. The key is the call's
	// type and name alone, never its evaluated_permission or the answer's
	// is_error; which names, on which sessions, is the caller's to decide
	// (internal/api's eventsView, #675). The rows stay in the log, and a
	// thread's replay, which never sets this, reads them.
	HideTools []string
}

// threadToolCallTypes are the child-thread rows a self_hosted session's view
// carries on top of the condensed set: the call the worker must run, its own
// answer, and the platform's synthesized one. The MCP and custom kinds stay
// out — only the platform's own driver can answer an MCP call, and a custom
// call is the client's, already cross-posted when a human must release it.
var threadToolCallTypes = []string{
	string(domain.EventAgentToolUse),
	string(domain.EventUserToolResult),
	string(domain.EventAgentToolResult),
}

// Scope is the surface a list serves. Events are stored once: a child
// thread's rows carry its thread_id, the primary thread's carry none, and a
// child's row the session view also surfaces is cross_posted.
type Scope int

const (
	ScopeAll     Scope = iota // the whole log
	ScopeSession              // the session view — also the primary thread's own
	ScopeThread               // one thread's own rows: a child's, or with no ThreadID the primary's (what its turn replays)
)

// List returns events for one session in seq order. It does not check that
// the session exists — callers that need 404 semantics check first.
func (l *Log) List(ctx context.Context, sessionID domain.ID, q ListQuery) ([]domain.Event, error) {
	var sb strings.Builder
	sb.WriteString(`SELECT id, seq, type, payload, processed_at, created_at, thread_id FROM events WHERE session_id = $1`)
	args := []any{sessionID.String()}
	add := func(clause string, v any) {
		args = append(args, v)
		sb.WriteString(" AND " + clause + "$" + strconv.Itoa(len(args)))
	}
	switch q.Scope {
	case ScopeSession:
		if q.ThreadToolCalls {
			add("(thread_id IS NULL OR cross_posted OR type = ANY(", threadToolCallTypes)
			sb.WriteString("))")
		} else {
			sb.WriteString(" AND (thread_id IS NULL OR cross_posted)")
		}
	case ScopeThread:
		if q.ThreadID == "" {
			sb.WriteString(" AND thread_id IS NULL")
		} else {
			add("thread_id = ", q.ThreadID.String())
		}
	}
	if len(q.HideTools) > 0 {
		// Here rather than over the result, so a limit counts the rows a
		// surface shows. A result names only its tool_use_id, so the call's
		// name is read through the primary key; inside that subquery the
		// alias hides the inner table's name, so `events` is the outer row.
		args = append(args, q.HideTools)
		n := "$" + strconv.Itoa(len(args))
		sb.WriteString(` AND NOT (type = 'agent.tool_use' AND COALESCE(payload->>'name', '') = ANY(` + n + `))` +
			` AND NOT (type = 'agent.tool_result' AND EXISTS (SELECT 1 FROM events tu` +
			` WHERE tu.id = events.payload->>'tool_use_id' AND tu.session_id = events.session_id` +
			` AND tu.type = 'agent.tool_use' AND tu.payload->>'name' = ANY(` + n + `)))`)
	}
	if len(q.Types) > 0 {
		add("type = ANY(", q.Types)
		sb.WriteString(")")
	}
	if q.CreatedGT != nil {
		add("created_at > ", *q.CreatedGT)
	}
	if q.CreatedGTE != nil {
		add("created_at >= ", *q.CreatedGTE)
	}
	if q.CreatedLT != nil {
		add("created_at < ", *q.CreatedLT)
	}
	if q.CreatedLTE != nil {
		add("created_at <= ", *q.CreatedLTE)
	}
	if q.AfterSeq != nil {
		if q.Desc {
			add("seq < ", *q.AfterSeq)
		} else {
			add("seq > ", *q.AfterSeq)
		}
	}
	if q.BeforeSeq != nil {
		add("seq < ", *q.BeforeSeq)
	}
	if q.Desc {
		sb.WriteString(" ORDER BY seq DESC")
	} else {
		sb.WriteString(" ORDER BY seq ASC")
	}
	if q.Limit > 0 {
		args = append(args, q.Limit)
		sb.WriteString(" LIMIT $" + strconv.Itoa(len(args)))
	}

	rows, err := l.pool.Query(ctx, sb.String(), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []domain.Event
	for rows.Next() {
		var (
			ev          domain.Event
			id, typ     string
			threadID    *string
			processedAt *time.Time
		)
		if err := rows.Scan(&id, &ev.Seq, &typ, &ev.Body, &processedAt, &ev.CreatedAt, &threadID); err != nil {
			return nil, err
		}
		ev.ID = domain.ID(id)
		ev.SessionID = sessionID
		if threadID != nil {
			ev.ThreadID = domain.ID(*threadID)
		}
		ev.Type = domain.EventType(typ)
		ev.ProcessedAt = utcOrNil(processedAt)
		ev.CreatedAt = ev.CreatedAt.UTC()
		out = append(out, ev)
	}
	return out, rows.Err()
}

// publishFrame broadcasts an ephemeral frame (previews, session.deleted) to
// live stream subscribers. Frames are never persisted and never replayed.
func (l *Log) publishFrame(ctx context.Context, sessionID, threadID domain.ID, frame any) error {
	raw, err := json.Marshal(frame)
	if err != nil {
		return err
	}
	env := map[string]json.RawMessage{
		"session_id": json.RawMessage(`"` + sessionID.String() + `"`),
		"frame":      raw,
	}
	// The emitting thread rides the envelope (decision 2): the broker hands a
	// frame only to the subscribers of that thread's surface — the session
	// stream previews primary-thread turns, a child's stream its own.
	if threadID != "" {
		env["thread_id"] = json.RawMessage(`"` + threadID.String() + `"`)
	}
	envelope, err := json.Marshal(env)
	if err != nil {
		return err
	}
	_, err = l.pool.Exec(ctx, `SELECT pg_notify($1, $2)`, channelFrames, string(envelope))
	return err
}

// PublishEventFrame broadcasts a fully-rendered wire event object (e.g. the
// session.deleted event, whose row cannot outlive the session) to live
// stream subscribers without persisting it.
func (l *Log) PublishEventFrame(ctx context.Context, sessionID domain.ID, event map[string]any) error {
	return l.publishFrame(ctx, sessionID, "", event)
}

// PublishThreadEventFrame is PublishEventFrame onto one child thread's own
// stream (decision 2) — the session stream does not receive it; a caller
// that wants it on both surfaces publishes twice.
func (l *Log) PublishThreadEventFrame(ctx context.Context, sessionID, threadID domain.ID, event map[string]any) error {
	return l.publishFrame(ctx, sessionID, threadID, event)
}

func utcOrNil(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC()
	return &u
}
