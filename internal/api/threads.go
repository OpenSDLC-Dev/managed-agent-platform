package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/events"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/queue"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/toolset"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/workspace"
	"github.com/jackc/pgx/v5"
)

// The session-thread resource (plan 35 decisions 1, 2, 12). Every session has
// a primary thread whose id derives from the session's (domain.PrimaryThreadID)
// and whose row stores no agent of its own — it renders from
// sessions.resolved_agent minus the roster, so a session update never leaves a
// stale duplicate; child threads (slice 3) hold their spawn-time snapshot. The
// primary's events are the session's: its list and stream serve the session
// view; a child's serve that child's own rows. Thread stats and usage render
// null until the thread's first status transition (#674), then stats the
// empty shape, the precedent session stats set (docs/DIVERGENCES.md).

// threadJSON is BetaManagedAgentsSessionThread.
type threadJSON struct {
	ID             string           `json:"id"`
	Type           string           `json:"type"` // "session_thread"
	SessionID      string           `json:"session_id"`
	ParentThreadID *string          `json:"parent_thread_id"`
	Agent          threadAgentJSON  `json:"agent"`
	Status         string           `json:"status"`
	Usage          *usageJSON       `json:"usage"`
	Stats          *threadStatsJSON `json:"stats"`
	CreatedAt      time.Time        `json:"created_at"`
	UpdatedAt      time.Time        `json:"updated_at"`
	ArchivedAt     *time.Time       `json:"archived_at"`
}

type threadStatsJSON struct {
	ActiveSeconds   float64 `json:"active_seconds"`
	DurationSeconds float64 `json:"duration_seconds"`
	StartupSeconds  float64 `json:"startup_seconds"`
}

// threadRow carries one session_threads row, joined to its session's resolved
// agent for the primary's render.
type threadRow struct {
	id, sessionID        string
	parent               *string
	agentJSON            []byte // NULL on the primary
	agentName, status    string
	usageJSON            []byte
	createdAt, updatedAt time.Time
	archivedAt           *time.Time
	transitioned         bool // set by the thread's first status transition (migration 0045)
	resolvedAgent        []byte
}

const threadColumns = `t.id, t.session_id, t.parent_thread_id, t.agent, t.agent_name, t.status,
    CASE WHEN session_cost_has_orphan(t.session_id,t.id) THEN t.usage-'list_cost' ELSE t.usage END,
	t.created_at, t.updated_at, t.archived_at, t.transitioned, s.resolved_agent`

func scanThread(row pgx.Row) (threadRow, error) {
	var r threadRow
	err := row.Scan(&r.id, &r.sessionID, &r.parent, &r.agentJSON, &r.agentName, &r.status, &r.usageJSON,
		&r.createdAt, &r.updatedAt, &r.archivedAt, &r.transitioned, &r.resolvedAgent)
	return r, err
}

// renderThread renders one row. parent_thread_id is the one discriminator
// (the migration's CHECK ties the stored agent to it): the primary reads the
// session's resolved agent through; a child renders its spawn-time snapshot.
func renderThread(r threadRow) (threadJSON, error) {
	var agent threadAgentJSON
	if r.parent == nil {
		var resolved sessionAgentJSON
		if err := json.Unmarshal(r.resolvedAgent, &resolved); err != nil {
			return threadJSON{}, fmt.Errorf("decode stored resolved agent: %w", err)
		}
		agent = selfMember(resolved)
	} else {
		if err := json.Unmarshal(r.agentJSON, &agent); err != nil {
			return threadJSON{}, fmt.Errorf("decode stored thread agent: %w", err)
		}
		for _, arr := range []*[]json.RawMessage{&agent.MCPServers, &agent.Skills} {
			if *arr == nil {
				*arr = []json.RawMessage{}
			}
		}
	}
	// The same echo rule as every agent surface: toolset configuration
	// resolved for the response.
	agent.Tools = toolset.MaterializeTools(agent.Tools)
	if agent.Tools == nil {
		agent.Tools = []json.RawMessage{}
	}
	out := threadJSON{
		ID: r.id, Type: "session_thread", SessionID: r.sessionID, ParentThreadID: r.parent,
		Agent: agent, Status: r.status,
		CreatedAt: r.createdAt.UTC(), UpdatedAt: r.updatedAt.UTC(), ArchivedAt: utcPtr(r.archivedAt),
	}
	// Both null until the thread's first status transition. The spec holds
	// usage back to the first idle; every recording shows the two null or
	// present together, a running child's usage included, and this follows
	// the recordings (docs/DIVERGENCES.md, the session threads entry).
	usage, err := readUsage(r.usageJSON)
	if err != nil {
		return threadJSON{}, fmt.Errorf("decode stored thread usage: %w", err)
	}
	if r.moved(usage.Usage) {
		out.Usage, out.Stats = &usage, &threadStatsJSON{}
	}
	return out, nil
}

// moved reports whether the thread has made its first status transition. The
// row shows it for every thread but an idle primary: a child is born running,
// a status other than idle is itself a move, and nonzero usage means a model
// request ran. Only an idle primary needs the transitioned flag (migration
// 0045), and reading the row first keeps the threads a replica on an earlier
// build wrote or moved, unflagged, from rendering null, but for the one kind
// the migration's comment names.
func (r threadRow) moved(usage domain.Usage) bool {
	return r.transitioned || r.parent != nil || r.status != string(domain.SessionIdle) ||
		usage != (domain.Usage{})
}

// threadMaxLimit is the threads list's cap and default: the list param
// documents "Defaults to 1000" and no maximum; the bound is ours, as the
// session-events list's is.
const threadMaxLimit = 1000

// listThreads implements GET /v1/sessions/{id}/threads: creation order, the
// PageCursor envelope, forward-only (the param says so; a prev cursor is
// refused rather than honored).
func (s *server) listThreads(r *http.Request) (any, error) {
	ctx := r.Context()
	id := normalizeSessionID(r.PathValue("id"))
	if err := checkID(id, "session"); err != nil {
		return nil, err
	}
	page, err := parsePageWith(workspace.ID(r.Context()), r.URL.Query(), threadMaxLimit, threadMaxLimit)
	if err != nil {
		return nil, err
	}
	if page.cur != nil && (page.cur.foreignToTime(cursorThreads) || page.cur.dir != dirNext) {
		return nil, errInvalid("invalid page cursor")
	}
	if err := s.sessionExists(ctx, id); err != nil {
		return nil, err
	}
	query := `SELECT ` + threadColumns + ` FROM session_threads t JOIN sessions s ON s.id = t.session_id
	 WHERE t.session_id = $1`
	args := []any{id}
	if page.cur != nil {
		args = append(args, page.cur.t, page.cur.id)
		query += ` AND (t.created_at, t.id) > ($2, $3)`
	}
	args = append(args, page.limit+1)
	query += fmt.Sprintf(` ORDER BY t.created_at ASC, t.id ASC LIMIT $%d`, len(args))
	rows, err := s.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	data := []any{}
	var last threadRow
	more := false
	for rows.Next() {
		row, err := scanThread(rows)
		if err != nil {
			return nil, err
		}
		if len(data) == page.limit {
			more = true
			break
		}
		rendered, err := renderThread(row)
		if err != nil {
			return nil, err
		}
		data = append(data, rendered)
		last = row
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var next *string
	if more {
		c := encodeTimeCursor(page.space, cursorThreads, dirNext, last.createdAt, last.id)
		next = &c
	}
	return pageJSON{Data: data, NextPage: next}, nil
}

// loadThread reads one thread of a session; a missing session and a missing
// or foreign thread are each their own 404. forUpdate locks the row (and,
// through the join, nothing else).
func loadThread(ctx context.Context, db querier, sessionID, threadID string, forUpdate bool) (threadRow, error) {
	q := `SELECT ` + threadColumns + ` FROM session_threads t JOIN sessions s ON s.id = t.session_id
	 WHERE t.session_id = $1 AND t.id = $2 AND s.workspace_id = $3`
	if forUpdate {
		q += ` FOR UPDATE OF t`
	}
	row, err := scanThread(db.QueryRow(ctx, q, sessionID, threadID, workspace.ID(ctx)))
	if errors.Is(err, pgx.ErrNoRows) {
		var n int
		if err := db.QueryRow(ctx, `SELECT 1 FROM sessions WHERE sessions.workspace_id = $2 AND id = $1`, sessionID, workspace.ID(ctx)).Scan(&n); errors.Is(err, pgx.ErrNoRows) {
			return threadRow{}, errNotFound("session %s not found", sessionID)
		} else if err != nil {
			return threadRow{}, err
		}
		return threadRow{}, errNotFound("thread %s not found", threadID)
	}
	return row, err
}

// threadIDs reads and validates the {id}/{tid} path pair. A {tid} that is not
// a thread id at all is the reference's 400, in its words (2026-09-02 batch2
// #337 `sessK2.threads.get.sth_-prefix`; #841), on all four thread routes
// though only the get was recorded. Malformed is domain.WellFormedID's, the
// shape an interrupt's session_thread_id is held to (internal/events
// threadClaim) — a reference-format id included, which goes on to the lookup
// (INFERRED, docs/DIVERGENCES.md). A well-formed id that names no thread of
// the session stays loadThread's 404.
func threadIDs(r *http.Request) (sessionID, threadID string, err error) {
	sessionID = normalizeSessionID(r.PathValue("id"))
	if err := checkID(sessionID, "session"); err != nil {
		return "", "", err
	}
	threadID = r.PathValue("tid")
	if !domain.WellFormedID(threadID, domain.PrefixSessionThread) {
		return "", "", errInvalid("Invalid thread ID: %s", threadID)
	}
	return sessionID, threadID, nil
}

func (s *server) getThread(r *http.Request) (any, error) {
	sessionID, threadID, err := threadIDs(r)
	if err != nil {
		return nil, err
	}
	row, err := loadThread(r.Context(), s.pool, sessionID, threadID, false)
	if err != nil {
		return nil, err
	}
	return renderThread(row)
}

// archiveThread implements POST /v1/sessions/{id}/threads/{tid}/archive: an
// idle child thread is archived and terminated, with its
// session.thread_status_terminated on its own stream and the primary's
// (decision 12); archiving the primary — the session's own life — or a thread
// that is still running or rescheduling is refused (400 like the session's own
// archive-while-running; the reference documents "Archive only succeeds if the
// thread is `idle`" but no status code). Archiving an archived thread is
// idempotent. Idle only, not requireNotRunning's running only:
// docs/DIVERGENCES.md's session threads entry says why, and that the
// reference's answer at rescheduling is inferred (#730).
func (s *server) archiveThread(r *http.Request) (any, error) {
	ctx := r.Context()
	sessionID, threadID, err := threadIDs(r)
	if err != nil {
		return nil, err
	}
	tx, err := s.beginResourceWrite(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// Session row first, thread row second — the order the session's own
	// archive takes, so the two cannot deadlock.
	sessionStatus, err := s.lockSession(ctx, tx, sessionID)
	if err != nil {
		return nil, err
	}
	if err := requireNotDreamOwned(ctx, tx, sessionID); err != nil {
		return nil, err
	}
	row, err := loadThread(ctx, tx, sessionID, threadID, true)
	if err != nil {
		return nil, err
	}
	if row.parent == nil {
		return nil, errInvalid("The primary thread cannot be archived; archive the session instead.")
	}
	var woke, ended *domain.SessionStatus
	if row.archivedAt == nil {
		if sessionStatus == domain.SessionTerminated {
			return nil, errInvalid("Cannot archive a thread of terminated session: %s", sessionID)
		}
		if row.status != string(domain.SessionIdle) {
			return nil, errInvalid("thread %s is %s; only an idle thread can be archived", threadID, row.status)
		}
		// Wake and notice first, the child's own ending second — the order a
		// report takes (delegate.report) and for its reason: a session whose
		// last live child is this one never folds idle between the two, so no
		// client sees an idle it never rested at.
		if woke, err = s.notifyThreadArchived(ctx, tx, row); err != nil {
			return nil, err
		}
		if row, ended, err = terminateThread(ctx, tx, s.log, row); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	for _, moved := range []*domain.SessionStatus{woke, ended} {
		if moved != nil {
			events.RecordSessionStatus(ctx, *moved)
		}
	}
	return renderThread(row)
}

// notifyThreadArchived tells the coordinator that one of its children is gone
// (plan 35 decision 7): archiving frees the slot, but it also ends a thread
// the coordinator may still be waiting on, and only a message on the primary's
// log says so. It is a second append in the archive's own transaction rather
// than part of terminateThread, which the session's own archive shares — a
// notice per child there would be noise on a session about to be frozen.
//
// It also wakes a coordinator this archive has left with nothing coming — the
// rule events.DeliverThreadEnded applies, argued where it is defined:
// archiving a child parked on requires_action, with no other child still
// working, takes away the last thing a wait_for_agents could have parked on.
// Archiving a child nothing was waiting on stays what it looks like,
// housekeeping. It returns the session status the wake moved to, for the
// caller to count after the commit.
func (s *server) notifyThreadArchived(ctx context.Context, tx pgx.Tx, row threadRow) (*domain.SessionStatus, error) {
	sid := domain.ID(row.sessionID)
	notice, err := events.ThreadEnded(sid, domain.ID(row.id), row.agentName,
		fmt.Sprintf("[agent %s was archived]\n\nIts thread is closed and its slot is free; "+
			"spawn a replacement if its work is unfinished.", row.agentName))
	if err != nil {
		return nil, err
	}
	told, err := events.DeliverThreadEnded(ctx, tx, sid, domain.ID(row.id), notice)
	if err != nil {
		return nil, err
	}
	opts := events.AppendOptions{SetStatus: told.Moved}
	if told.Woke() {
		opts.Then = func(ctx context.Context, tx pgx.Tx) error {
			var envID string
			if err := tx.QueryRow(ctx,
				`SELECT environment_id FROM sessions WHERE sessions.workspace_id = $2 AND id = $1`, sid.String(), workspace.ID(ctx)).Scan(&envID); err != nil {
				return err
			}
			_, err := s.queue.Enqueue(ctx, tx, domain.ID(envID), sid, queue.ModelTurn)
			return err
		}
	}
	_, err = s.log.AppendInTx(ctx, tx, sid, told.Events(), opts)
	return told.Moved, err
}

// lockSession takes the session row lock (404 when the session is gone).
func (s *server) lockSession(ctx context.Context, tx pgx.Tx, id string) (domain.SessionStatus, error) {
	var status domain.SessionStatus
	err := tx.QueryRow(ctx, `SELECT status FROM sessions WHERE sessions.workspace_id = $2 AND id = $1 FOR UPDATE`, id, workspace.ID(ctx)).Scan(&status)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", errNotFound("session %s not found", id)
	}
	return status, err
}

// terminateThread ends a live child thread: its unanswered tool calls — an idle
// thread parked on requires_action has them — are closed with error results the
// way an interrupt closes them, each on the surfaces its call was on; then
// status moves to terminated — a terminated thread counts for nothing in the
// fold (decision 4), and the session's status moves whenever the fold over the
// threads left differs from the status stored: never for an idle child under a
// live primary, but the last thread holding the session at rescheduling leaves
// it idle — archived_at is set, and the event goes on the child's stream
// cross-posted to the primary's. Any such move is returned for the caller to
// count after its commit (#731). The caller holds the session row lock and the
// thread row.
func terminateThread(ctx context.Context, tx pgx.Tx, log *events.Log, row threadRow) (threadRow, *domain.SessionStatus, error) {
	uses, err := events.UnansweredThreadToolUses(ctx, tx, domain.ID(row.sessionID), domain.ID(row.id), nil)
	if err != nil {
		return row, nil, err
	}
	var env domain.EnvironmentKind
	if len(uses) > 0 {
		env, err = events.SessionEnvironmentKind(ctx, tx, domain.ID(row.sessionID))
		if err != nil {
			return row, nil, err
		}
	}
	batch, err := events.InterruptResults(uses, env)
	if err != nil {
		return row, nil, err
	}
	// As an interrupt does: an answer held behind one of those calls is
	// consumed here, since no walk of the ended thread reaches it again.
	if len(batch) > 0 {
		if err := events.StampSupersededAnswers(ctx, tx, domain.ID(row.sessionID), uses, *batch[0].ProcessedAt); err != nil {
			return row, nil, err
		}
		if err := queue.ReleaseMCPLookup(ctx, tx, domain.ID(row.sessionID), uses); err != nil {
			return row, nil, err
		}
	}
	// The session's idle stop reason is a pick over its idle threads'
	// (decision 4), this child's among them — its asks in the union, or its
	// retries_exhausted outranking a sibling's end_turn. What the session
	// advertised before the child left and what the fold says after are
	// compared, and a difference is re-advertised payload-only; an idle
	// session is the only one with a stop reason to keep current, and the
	// column itself moves only on a real fold change.
	var before, after *domain.StopReason
	var stopJSON []byte
	if err := tx.QueryRow(ctx, `SELECT stop_reason FROM session_threads WHERE id = $1`, row.id).
		Scan(&stopJSON); err != nil {
		return row, nil, err
	}
	if row.status == string(domain.SessionIdle) {
		var own *domain.StopReason
		if len(stopJSON) > 0 {
			own = new(domain.StopReason)
			if err := json.Unmarshal(stopJSON, own); err != nil {
				return row, nil, fmt.Errorf("thread %s stop_reason: %w", row.id, err)
			}
		}
		var folded domain.SessionStatus
		folded, before, err = events.PreviewTransition(ctx, tx, domain.ID(row.sessionID), events.ThreadTransition{
			ThreadID: domain.ID(row.id), Status: domain.SessionIdle, Stop: own})
		if err != nil {
			return row, nil, err
		}
		if folded != domain.SessionIdle {
			before = nil
		}
	}
	pair, moved, err := events.TransitionThread(ctx, tx, domain.ID(row.sessionID), events.ThreadTransition{
		ThreadID: domain.ID(row.id), Status: domain.SessionTerminated})
	if err != nil {
		return row, nil, err
	}
	batch = append(batch, pair...)
	if before != nil && moved == nil {
		folded, stop, err := events.PreviewTransition(ctx, tx, domain.ID(row.sessionID), events.ThreadTransition{
			ThreadID: domain.ID(row.id), Status: domain.SessionTerminated})
		if err != nil {
			return row, nil, err
		}
		after = stop
		if folded == domain.SessionIdle && !sameStop(before, after) {
			payload := map[string]any{}
			if after != nil {
				payload["stop_reason"] = after
			}
			raw := mustJSON(payload)
			// The session was idle and stays so: a restated close.
			batch = append(batch, events.NewEvent{Type: domain.EventSessionStatusIdle, Payload: raw, Restated: true})
		}
	}
	if err := tx.QueryRow(ctx,
		`UPDATE session_threads SET archived_at = now(), updated_at = now()
		  WHERE id = $1 RETURNING status, archived_at, updated_at`, row.id).
		Scan(&row.status, &row.archivedAt, &row.updatedAt); err != nil {
		return row, nil, err
	}
	switch _, err = log.AppendInTx(ctx, tx, domain.ID(row.sessionID), batch, events.AppendOptions{SetStatus: moved, Then: func(ctx context.Context, tx pgx.Tx) error {
		_, err := log.AdvanceThreadTools(ctx, tx, domain.ID(row.sessionID), domain.ID(row.id), platformExecuted)
		return err
	}}); {
	case errors.Is(err, events.ErrSessionArchived):
		// A live child under an archived session: unreachable while the
		// session's archive ends its children first, and a 400 if it ever is.
		return row, nil, errInvalid("session %s is archived", row.sessionID)
	case errors.Is(err, events.ErrSessionNotFound):
		return row, nil, errNotFound("session %s not found", row.sessionID)
	}
	if err != nil {
		return row, nil, err
	}
	return row, moved, nil
}

// sameStop compares two idle stop reasons by their wire shape.
func sameStop(a, b *domain.StopReason) bool {
	if (a == nil) != (b == nil) {
		return false
	}
	if a == nil {
		return true
	}
	ja, _ := json.Marshal(a)
	jb, _ := json.Marshal(b)
	return string(ja) == string(jb)
}

// terminateLiveChildren ends every live child of a session being archived
// (decision 12: a child terminates on the session's own end). Runs in the
// caller's transaction before the session is marked archived (the log refuses
// appends afterwards). Deletion has no rows to keep — deleteSession broadcasts
// the same event ephemerally instead. It returns the session status moves the
// endings made, in order, for the caller to count after its commit.
func terminateLiveChildren(ctx context.Context, tx pgx.Tx, log *events.Log, sessionID string) ([]domain.SessionStatus, error) {
	children, err := liveChildThreads(ctx, tx, sessionID)
	if err != nil {
		return nil, err
	}
	var moves []domain.SessionStatus
	for _, child := range children {
		_, moved, err := terminateThread(ctx, tx, log, child)
		if err != nil {
			return nil, err
		}
		if moved != nil {
			moves = append(moves, *moved)
		}
	}
	return moves, nil
}

// liveChildThreads locks and returns a session's live child threads in
// creation order. The session row is the caller's to lock first.
func liveChildThreads(ctx context.Context, tx pgx.Tx, sessionID string) ([]threadRow, error) {
	rows, err := tx.Query(ctx, `SELECT `+threadColumns+` FROM session_threads t JOIN sessions s ON s.id = t.session_id
	 WHERE t.session_id = $1 AND s.workspace_id = $2 AND t.parent_thread_id IS NOT NULL AND t.archived_at IS NULL AND t.status <> 'terminated'
	 ORDER BY t.created_at, t.id FOR UPDATE OF t`, sessionID, workspace.ID(ctx))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var children []threadRow
	for rows.Next() {
		row, err := scanThread(rows)
		if err != nil {
			return nil, err
		}
		children = append(children, row)
	}
	return children, rows.Err()
}

// threadScope is the events surface a thread serves (decision 2): the
// primary's is the session view; a child's is its own rows.
func threadScope(sessionID, threadID string) events.ListQuery {
	if domain.PrimaryThreadID(domain.ID(sessionID)).String() == threadID {
		return events.ListQuery{Scope: events.ScopeSession}
	}
	return events.ListQuery{Scope: events.ScopeThread, ThreadID: domain.ID(threadID)}
}

// listThreadEvents implements GET /v1/sessions/{id}/threads/{tid}/events:
// the thread's own view, ascending by seq, limit/page only — the params carry
// no order, types[] or created_at filters, so sending one is a 400 rather
// than a silent default.
func (s *server) listThreadEvents(r *http.Request) (any, error) {
	sessionID, threadID, err := threadIDs(r)
	if err != nil {
		return nil, err
	}
	scope := threadScope(sessionID, threadID)
	return s.listEvents(r, sessionID, scope, false, s.resolveThreadEvents(sessionID, threadID, scope))
}

// streamThreadEvents implements GET /v1/sessions/{id}/threads/{tid}/stream.
func (s *server) streamThreadEvents(w http.ResponseWriter, r *http.Request) {
	sessionID, threadID, err := threadIDs(r)
	if err != nil {
		writeError(w, r, err)
		return
	}
	scope := threadScope(sessionID, threadID)
	s.streamEvents(w, r, sessionID, scope, s.resolveThreadEvents(sessionID, threadID, scope))
}

// resolveThreadEvents settles a thread events request for the two handlers
// above: the thread's own 404, then its view. The primary's is the session's.
// A child's is never widened, its surface being its own rows rather than the
// session view the rule widens (plan 35 decision 13 i), and its filter is read
// off the snapshot the thread row was loaded with: a child is only ever
// spawned from a roster, but the row is at hand, so it is read, not assumed.
func (s *server) resolveThreadEvents(sessionID, threadID string, scope events.ListQuery) func(context.Context) (eventsView, error) {
	return func(ctx context.Context) (eventsView, error) {
		row, err := loadThread(ctx, s.pool, sessionID, threadID, false)
		if err != nil {
			return eventsView{}, err
		}
		if scope.Scope != events.ScopeSession {
			var snap struct {
				Multiagent json.RawMessage `json:"multiagent"`
			}
			// An unreadable snapshot is no roster, as hasRoster reads one.
			_ = json.Unmarshal(row.resolvedAgent, &snap)
			return eventsView{delegates: hasRoster(snap.Multiagent)}, nil
		}
		return s.sessionView(ctx, sessionID)
	}
}
