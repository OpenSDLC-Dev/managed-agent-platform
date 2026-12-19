package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/workspace"
)

// runError tags an apiError with the run-error type a deployment run records
// when that failure settles a fire (plan 37 §5.2) — typed at the source so the
// settlement never classifies by matching message strings. Transparent
// everywhere else: writeError unwraps to the apiError beneath, so
// POST /v1/sessions answers exactly as it did before the tag existed.
type runError struct {
	typ string
	err error
}

func (e *runError) Error() string { return e.err.Error() }
func (e *runError) Unwrap() error { return e.err }

// runWording is the message a settled run's error carries: the reference's run
// sentence for a memory store gone or archived, which names no store
// (2026-09-03 batch1 `deployment.run.store-deleted` and
// `deployment.run.store-archived`; #540), and err's own otherwise.
func runWording(re *runError) string {
	var r *createRefusal
	if errors.As(re.err, &r) {
		switch r.what {
		case refusedStoreGone:
			return "session creation rejected: a referenced resource was not found; check deployment configuration"
		case refusedStoreArchived:
			return "session creation rejected: a referenced memory store is archived; check deployment resources"
		}
	}
	return re.err.Error()
}

// classified wraps err with the run-error type a deployment fire records for
// it. An error nothing wraps is unclassified: the fire rolls the whole
// transaction back instead of settling a run (§5.2's last row).
func classified(typ string, err error) error { return &runError{typ: typ, err: err} }

// runDeployment is POST /v1/deployments/{id}/run — the reference's manual
// trigger: "the run was started manually by creating a session directly
// against the deployment". One transaction inserts the run row, creates the
// session under a savepoint, and settles exactly one of session_id and error:
//
//   - success: the session commits, the run carries session_id, and
//     succeeded_at is stamped as the durable marker (#520 — the session link
//     may dangle once its session is deleted; the marker never changes).
//   - a classified failure (§5.2): the savepoint rollback discards the
//     half-made session, the run settles on its error arm, and the response
//     is still a 200 — the endpoint's only success shape is the run object,
//     and its error member is where failure lives. A manual run never pauses:
//     "only a scheduled fire auto-pauses".
//   - anything unclassified: the whole transaction rolls back, no run row is
//     recorded, and the request answers with the underlying HTTP error
//     (§8.1 entry 14's shape).
func (s *server) runDeployment(r *http.Request) (any, error) {
	ctx := r.Context()
	id := r.PathValue("id")
	if err := checkID(id, "deployment"); err != nil {
		return nil, err
	}
	// The request body is neither read nor refused: the reference declares no
	// requestBody on any deployment action (§5.1).

	tx, err := s.beginResourceWrite(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// One FOR SHARE read of exactly what the fire consumes — the raw
	// resources column included, because scanDeployment's stored form is the
	// credential-free echo, and the fire copies ciphertext (§5.1): the cipher
	// is never dialed here. FOR SHARE, not loadDeployment's FOR UPDATE:
	// manual runs have no occurrence to claim, so two may fire concurrently,
	// while a concurrent archive (FOR UPDATE on this row) still cannot slip
	// between this read and the settlement. Paused is deliberately not
	// checked: "manual runs through the run endpoint are still allowed while
	// paused" (§8.1 entry 11).
	var (
		name, envID, agentID  string
		cap                   *string
		currency              string
		agentVersion          int
		vaultIDs              []string
		initial, rawResources []byte
		archivedAt            *time.Time
	)
	err = tx.QueryRow(ctx,
		`SELECT name, environment_id, agent_id, agent_version, vault_ids, initial_events, resources, archived_at,budget_minor,budget_currency
		   FROM deployments WHERE deployments.workspace_id = $2 AND id = $1 FOR SHARE`, id, workspace.ID(ctx)).
		Scan(&name, &envID, &agentID, &agentVersion, &vaultIDs, &initial, &rawResources, &archivedAt, &cap, &currency)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errNotFound("deployment %s not found", id)
	}
	if err != nil {
		return nil, err
	}
	if archivedAt != nil {
		// loadDeployment's refusal, in the reference's sentence (2026-09-02
		// batch2 `deployment.run.on-archived`, #540).
		return nil, errInvalid("Cannot modify archived deployment")
	}

	run := domain.DeploymentRun{
		ID:             domain.NewID(domain.PrefixDeploymentRun),
		DeploymentID:   domain.ID(id),
		TriggerContext: domain.TriggerContext{Type: "manual"},
		Agent:          domain.AgentReference{Type: "agent", ID: domain.ID(agentID), Version: agentVersion},
	}
	if err := tx.QueryRow(ctx,
		`INSERT INTO deployment_runs (id, deployment_id, trigger_type, agent_id, agent_version)
		 VALUES ($1, $2, 'manual', $3, $4)
		 RETURNING created_at`,
		run.ID, id, agentID, agentVersion).Scan(&run.CreatedAt); err != nil {
		return nil, err
	}

	in, err := deploymentSessionIn(id, name, envID, agentID, agentVersion, vaultIDs, initial, rawResources, cap, currency)
	if err != nil {
		return nil, err
	}
	var created createdSession
	fireErr := beginDeploymentFire(ctx, tx)
	if fireErr == nil {
		created, fireErr = s.createSessionInTx(ctx, tx, in)
	}
	if fireErr != nil {
		var re *runError
		if !errors.As(fireErr, &re) {
			return nil, fireErr
		}
		if _, err := tx.Exec(ctx, `ROLLBACK TO SAVEPOINT fire`); err != nil {
			return nil, err
		}
		// The run row survives the savepoint rollback — it was inserted
		// before the savepoint.
		run.Error = &domain.RunError{Type: re.typ, Message: runWording(re)}
		if err := settleRun(ctx, tx,
			`UPDATE deployment_runs SET error_type = $1, error_message = $2 WHERE id = $3`,
			re.typ, runWording(re), run.ID); err != nil {
			return nil, err
		}
	} else {
		sid := domain.ID(created.row.id)
		run.SessionID = &sid
		if err := settleRun(ctx, tx,
			`UPDATE deployment_runs SET session_id = $1, succeeded_at = now() WHERE id = $2`,
			created.row.id, run.ID); err != nil {
			return nil, err
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	if fireErr == nil {
		created.recordCreated(ctx)
	}
	return run, nil
}

// settleRun runs one settlement UPDATE and holds it to plan §4.1's rule: the
// settlement must affect exactly one row, because zero would commit a run
// with neither arm set — the shape the reference forbids. Unreachable here,
// where the row was inserted before the savepoint in this same transaction,
// and checked anyway: slice 4's scheduler settles an ON CONFLICT-claimed row,
// where zero is a real outcome, and its settlement must not drift from this
// one.
func settleRun(ctx context.Context, tx pgx.Tx, sql string, args ...any) error {
	tag, err := tx.Exec(ctx, sql, args...)
	if err != nil {
		return err
	}
	if n := tag.RowsAffected(); n != 1 {
		return fmt.Errorf("run settlement affected %d rows, want exactly 1", n)
	}
	return nil
}

// deploymentSessionIn hydrates a session create from the deployment's stored
// columns: the fire validates exactly what POST /v1/sessions validates and no
// more, the parse stage having run at deployment create/update. The metadata
// bag is deliberately empty — session metadata is the application layer's
// hook, not the deployment's (§8.1 entry 24) — and the reference sends it
// empty too. The title is the deployment's name as it stands at the fire,
// which is what the reference sets (#678; the docs/DIVERGENCES.md entry "A
// fired session is titled with the deployment's name"). Entry 24 also left
// the title unset; that half of it no longer holds. created_by
// is left to createSessionInTx's ctx read: a manual run therefore attributes
// the session to the caller who fired it — the request is authenticated, and
// created_by is the audit answer to who caused a row to exist — while a
// scheduled fire, whose ticker ctx carries no principal, creates
// unattributed (plan §9's NULL is the schedule's, not this path's).
func deploymentSessionIn(deplID, name, envID, agentID string, agentVersion int,
	vaultIDs []string, initial, rawResources []byte, cap *string, currency string) (createSessionIn, error) {
	var stored []deploymentResource
	if err := json.Unmarshal(rawResources, &stored); err != nil {
		return createSessionIn{}, err
	}
	inputs, sealed, err := sessionInputsFrom(stored)
	if err != nil {
		return createSessionIn{}, err
	}
	var rawInitial []json.RawMessage
	if err := json.Unmarshal(initial, &rawInitial); err != nil {
		return createSessionIn{}, err
	}
	return createSessionIn{
		envID: envID,
		agentRaw: mustJSON(map[string]any{
			"type": "agent", "id": agentID, "version": agentVersion,
		}),
		title:          name,
		metadata:       map[string]string{},
		resourceInputs: inputs,
		sealedTokens:   sealed,
		vaultIDs:       vaultIDs,
		rawInitial:     rawInitial,
		deploymentID:   &deplID, budgetMinor: cap, budgetCurrency: currency,
	}, nil
}

// runColumns is the stored run row in scanRun's order.
const runColumns = `id, deployment_id, trigger_type, scheduled_at, session_id,
	error_type, error_message, agent_id, agent_version, created_at`

// scanRun renders a stored run row. A successful run whose session was later
// deleted keeps its session_id, dangling, as the reference's does (#663,
// migration 0042) — except one whose session was deleted before 0042, when the
// link was ON DELETE SET NULL: it comes back with session_id null AND error
// null, because the id it held is recorded nowhere. Either way the run stays a
// legible success (a null error is the success arm's signature). Durable
// success lives in succeeded_at, which the wire object does not carry (#520).
func scanRun(row pgx.Row) (domain.DeploymentRun, error) {
	var (
		run             domain.DeploymentRun
		sessionID       *string
		errType, errMsg *string
		agentID         string
		agentVersion    int
	)
	if err := row.Scan(&run.ID, &run.DeploymentID, &run.TriggerContext.Type,
		&run.TriggerContext.ScheduledAt, &sessionID, &errType, &errMsg,
		&agentID, &agentVersion, &run.CreatedAt); err != nil {
		return run, err
	}
	// scheduled_at is non-null exactly when trigger_type is 'schedule' (0031's
	// CHECK), which is exactly when the wire's schedule context requires it.
	if sessionID != nil {
		sid := domain.ID(*sessionID)
		run.SessionID = &sid
	}
	if errType != nil {
		run.Error = &domain.RunError{Type: *errType, Message: *errMsg}
	}
	run.Agent = domain.AgentReference{Type: "agent", ID: domain.ID(agentID), Version: agentVersion}
	return run, nil
}

func (s *server) getDeploymentRun(r *http.Request) (any, error) {
	ctx := r.Context()
	id := r.PathValue("id")
	if err := checkID(id, "deployment run"); err != nil {
		return nil, err
	}
	run, err := scanRun(s.pool.QueryRow(ctx,
		`SELECT `+runColumns+` FROM deployment_runs WHERE id = $1 AND EXISTS (SELECT 1 FROM deployments d WHERE d.id = deployment_id AND d.workspace_id = $2)`, id, workspace.ID(ctx)))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errNotFound("deployment run %s not found", id)
	}
	if err != nil {
		return nil, err
	}
	return run, nil
}

// listDeploymentRuns is GET /v1/deployment_runs: newest-first over
// deployment_runs_created_idx, or deployment_runs_deployment_created_idx when
// the deployment_id filter is present, keyset-paged like the deployments list.
func (s *server) listDeploymentRuns(r *http.Request) (any, error) {
	ctx := r.Context()
	q, err := queryValues(r)
	if err != nil {
		return nil, err
	}
	// The one list whose published cap is 1000, not maxLimit (§2.6).
	page, err := parsePageMax(workspace.ID(r.Context()), q, maxRunLimit)
	if err != nil {
		return nil, err
	}

	query := `SELECT ` + runColumns + ` FROM deployment_runs WHERE EXISTS (SELECT 1 FROM deployments d WHERE d.id = deployment_id AND d.workspace_id = $1)`
	args := []any{workspace.ID(ctx)}
	if deplID := q.Get("deployment_id"); deplID != "" {
		// Shape first, as the sessions list does: a malformed id can never
		// name a stored deployment, and rejecting it keeps an unstorable byte
		// from reaching the bind parameter as a 500 (#135). A well-formed but
		// absent one is the published rule: "Filtering by a non-existent
		// deployment_id returns 200 with empty data." The refusal is the
		// reference's sentence (2026-09-02 batch2
		// `deployment_runs.list.unknown-deployment`, #540).
		if !domain.ID(deplID).Valid() {
			return nil, errInvalid("Invalid deployment ID.")
		}
		args = append(args, deplID)
		query += fmt.Sprintf(` AND deployment_id = $%d`, len(args))
	}
	if tt := q.Get("trigger_type"); tt != "" {
		if tt != "schedule" && tt != "manual" {
			return nil, errInvalid(`trigger_type must be "schedule" or "manual"`)
		}
		args = append(args, tt)
		query += fmt.Sprintf(` AND trigger_type = $%d`, len(args))
	}
	// Hand-parsed rather than parseBoolParam, which cannot tell an absent
	// key from false — and absent means no filter at all. The refusal is the
	// reference's sentence for this parameter (2026-09-05 batch3
	// `rec84.runs.list.has_error.bogus`, #540); parseBoolParam's own, for
	// parameters no recording covers, stays ours.
	if he := q.Get("has_error"); he != "" {
		v, err := strconv.ParseBool(he)
		if err != nil {
			return nil, errInvalid("Failed to parse request body: invalid value for bool field has_error: %q", he)
		}
		// Published as "true for runs with non-null error, false for runs
		// with non-null session_id" — but the false arm keys off succeeded_at,
		// the durable success marker, never the session link: a success whose
		// session was deleted before migration 0042 has a null session_id and
		// must not fall out of the success set (#520, #663). On every other
		// row the two predicates agree.
		if v {
			query += ` AND error_type IS NOT NULL`
		} else {
			query += ` AND succeeded_at IS NOT NULL`
		}
	}
	// All four comparators, the session-events precedent; a fixed order so the
	// SQL text is deterministic.
	for _, f := range []struct{ key, op string }{
		{"created_at[gte]", ">="}, {"created_at[lte]", "<="},
		{"created_at[gt]", ">"}, {"created_at[lt]", "<"},
	} {
		t, err := parseTimeParam(q, f.key)
		if err != nil {
			return nil, err
		}
		if t != nil {
			args = append(args, *t)
			query += fmt.Sprintf(` AND created_at %s $%d`, f.op, len(args))
		}
	}
	if page.cur != nil {
		if page.cur.foreignToTime(cursorDeploymentRuns) || page.cur.dir != dirNext {
			return nil, errInvalid("invalid page cursor")
		}
		args = append(args, page.cur.t, page.cur.id)
		query += fmt.Sprintf(` AND (created_at, id) < ($%d, $%d)`, len(args)-1, len(args))
	}
	args = append(args, page.limit+1)
	query += fmt.Sprintf(` ORDER BY created_at DESC, id DESC LIMIT $%d`, len(args))

	rows, err := s.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := pageJSON{Data: []any{}}
	var lastT time.Time
	var lastID string
	fetched := 0
	for rows.Next() {
		fetched++
		if fetched > page.limit {
			break
		}
		run, err := scanRun(rows)
		if err != nil {
			return nil, err
		}
		out.Data = append(out.Data, run)
		lastT, lastID = run.CreatedAt, string(run.ID)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if fetched > page.limit {
		c := encodeTimeCursor(page.space, cursorDeploymentRuns, dirNext, lastT, lastID)
		out.NextPage = &c
	}
	return out, nil
}
