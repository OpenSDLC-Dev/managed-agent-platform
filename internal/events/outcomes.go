package events

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/store"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/workspace"
	"github.com/jackc/pgx/v5"
)

// maxRubricFileBytes caps a file rubric's stored size, mirroring the text
// rubric's 262144-character bound (ours, INFERRED — docs/DIVERGENCES.md).
const maxRubricFileBytes = 256 * 1024

// DefineOutcome is the normalized payload of a user.define_outcome event, as
// normalizeDefineOutcome stored it.
type DefineOutcome struct {
	OutcomeID     domain.ID
	Description   string
	MaxIterations int64
	RubricType    string // "text" | "file"
	RubricContent string // text rubric
	RubricFileID  string // file rubric
}

// ParseDefineOutcome decodes a normalized user.define_outcome payload.
func ParseDefineOutcome(payload json.RawMessage) (DefineOutcome, error) {
	var p struct {
		OutcomeID     string `json:"outcome_id"`
		Description   string `json:"description"`
		MaxIterations int64  `json:"max_iterations"`
		Rubric        struct {
			Type    string `json:"type"`
			Content string `json:"content"`
			FileID  string `json:"file_id"`
		} `json:"rubric"`
	}
	if err := json.Unmarshal(payload, &p); err != nil {
		return DefineOutcome{}, err
	}
	return DefineOutcome{
		OutcomeID:     domain.ID(p.OutcomeID),
		Description:   p.Description,
		MaxIterations: p.MaxIterations,
		RubricType:    p.Rubric.Type,
		RubricContent: p.Rubric.Content,
		RubricFileID:  p.Rubric.FileID,
	}, nil
}

// DefineOutcomes returns the batch's define_outcome payloads in order, parsed
// once for every check and write a send or a create makes of them. A payload
// that does not parse is refused (a *Refusal), as the client's batch, and a
// caller answers that refusal where it calls ValidateDefineOutcomes, ahead of
// that function's checks. The normalizer writes every payload it admits, so
// this is a backstop.
func DefineOutcomes(evs []NewEvent) ([]DefineOutcome, error) {
	var out []DefineOutcome
	for _, ev := range evs {
		if ev.Type != domain.EventUserDefineOutcome {
			continue
		}
		d, err := ParseDefineOutcome(ev.Payload)
		if err != nil {
			return nil, refuse("%v", err)
		}
		out = append(out, d)
	}
	return out, nil
}

// ValidateDefineOutcomes enforces the DB-backed halves of accepting a batch's
// user.define_outcomes, defs as DefineOutcomes parsed them, under the send
// transaction's session row lock:
//
//   - one active outcome at a time — the reference documents chaining only
//     "after the terminal span.outcome_evaluation_end event of the previous
//     outcome", so a batch with more than one, or one arriving while a stored
//     entry is non-terminal, is rejected (the 400's shape is ours, INFERRED);
//   - a file rubric's file_id must name a stored file within the org scope
//     (v1's single-tenant boundary — the registry itself) whose size fits the
//     rubric cap. The row is taken FOR SHARE so a concurrent DELETE /v1/files
//     cannot remove the row and object between this check and the snapshot —
//     the deleter blocks until this transaction commits. It is one row, a
//     batch with two outcomes being refused first, so it owes no lock order
//     of its own; a session create, which also holds the files it mounts, has
//     taken it with them in id order already (internal/api's lockFileRows).
//
// batchInterrupts reports a user.interrupt in the same batch: the interrupt
// settles the active outcome as `interrupted` in the same transaction — the
// documented way to chain outcomes in one send — so it clears the
// stored-entry half of the check.
func ValidateDefineOutcomes(ctx context.Context, tx pgx.Tx, sessionID domain.ID, defs []DefineOutcome, batchInterrupts bool) error {
	if len(defs) == 0 {
		return nil
	}
	if len(defs) > 1 {
		return refuse("only one outcome is supported at a time: send the next user.define_outcome after the previous outcome's terminal span.outcome_evaluation_end")
	}
	if !batchInterrupts {
		var raw []byte
		if err := tx.QueryRow(ctx,
			`SELECT outcome_evaluations FROM sessions WHERE id = $1`, sessionID.String()).Scan(&raw); err != nil {
			return err
		}
		var evals []domain.OutcomeEvaluation
		if err := json.Unmarshal(raw, &evals); err != nil {
			return fmt.Errorf("decode stored outcome_evaluations: %w", err)
		}
		for _, e := range evals {
			if !domain.OutcomeResultTerminal(e.Result) {
				return refuse("only one outcome is supported at a time: outcome %s is still %s", e.OutcomeID, e.Result)
			}
		}
	}
	return ValidateRubricFile(ctx, tx, defs[0])
}

// ValidateRubricFile pins a live, same-workspace file while the caller records
// a template or snapshots the rubric for a session.
func ValidateRubricFile(ctx context.Context, tx pgx.Tx, d DefineOutcome) error {
	if d.RubricType != "file" {
		return nil
	}
	var size int64
	err := tx.QueryRow(ctx, `SELECT size_bytes FROM files WHERE id=$1 AND workspace_id=$2 AND `+store.FileLiveSQL+` FOR SHARE`,
		d.RubricFileID, workspace.ID(ctx)).Scan(&size)
	if errors.Is(err, pgx.ErrNoRows) {
		return refuse("rubric file %s not found", d.RubricFileID)
	}
	if err != nil {
		return err
	}
	if size > maxRubricFileBytes {
		return refuse("rubric file %s is %d bytes; the rubric cap is %d bytes", d.RubricFileID, size, maxRubricFileBytes)
	}
	return nil
}

// NewOutcomeEntry is the outcome_evaluations entry a freshly accepted
// define_outcome writes: born pending ("pending before the agent begins
// work"), completed_at null until a terminal result (ours, INFERRED).
func NewOutcomeEntry(d DefineOutcome) domain.OutcomeEvaluation {
	return domain.OutcomeEvaluation{
		Type:        "outcome_evaluation",
		OutcomeID:   d.OutcomeID,
		Description: d.Description,
		Result:      domain.OutcomeResultPending,
	}
}

// RubricSnapshotKey is the outcome-owned blob key a file rubric's bytes are
// copied to at acceptance, so deleting the source file mid-outcome cannot
// break replay or grading.
func RubricSnapshotKey(outcomeID domain.ID) string {
	return "outcomes/" + outcomeID.String() + "/rubric"
}

// The session lock separates messages already accepted from the new message
// that can wake the thread. Leave consumption to the next model request.
func pauseForMessage(ctx context.Context, tx pgx.Tx, sid, tid domain.ID, instruction string) (string, error) {
	if err := setToolPause(ctx, tx, sid, tid, true); err != nil {
		return "", err
	}
	var pending bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT FROM events
		WHERE workspace_id=$1 AND session_id=$2 AND thread_id IS NOT DISTINCT FROM $3
		  AND type='user.message' AND processed_at IS NULL)`,
		workspace.ID(ctx), sid, nullableID(tid)).Scan(&pending); err != nil {
		return "", err
	}
	if pending {
		instruction = "We received your input and will process it with your next message. " + instruction
	}
	return instruction, nil
}

// PauseGradingAfterReset leaves the outcome open without a verdict, as
// for a failed grading call. Only a new message can wake the primary.
// The caller holds the session lock and settles the harvest in this tx.
func (l *Log) PauseGradingAfterReset(ctx context.Context, tx pgx.Tx, sid, outcomeID domain.ID) (*domain.SessionStatus, error) {
	status, moved, err := TransitionThread(ctx, tx, sid, ThreadTransition{
		Status: domain.SessionIdle, Stop: &domain.StopReason{Type: domain.StopRetriesExhausted},
	})
	if err != nil {
		return nil, err
	}
	instruction, err := pauseForMessage(ctx, tx, sid, "", "Send a new message to continue.")
	if err != nil {
		return nil, err
	}
	notice := NewEvent{Type: domain.EventSessionError, Payload: mustJSON(map[string]any{"error": map[string]any{
		"type": "unknown_error", "retry_status": map[string]string{"type": "exhausted"},
		"message": "The sandbox workspace was reset. Grading is paused until a fresh output snapshot is available. Earlier downloads may be out of date. " + instruction,
	}})}
	_, err = l.AppendInTx(ctx, tx, sid, append([]NewEvent{notice}, status...), AppendOptions{
		SetStatus: moved,
		MutateOutcomes: func(evals []domain.OutcomeEvaluation) ([]domain.OutcomeEvaluation, error) {
			for i := range evals {
				if evals[i].OutcomeID == outcomeID && evals[i].Result == domain.OutcomeResultEvaluating {
					evals[i].Result = domain.OutcomeResultRunning
					return evals, nil
				}
			}
			return nil, errors.New("grading state changed during workspace reset")
		},
	})
	return moved, err
}

// InterruptedExplanation is the verdict text an interrupt writes into the
// outcome entry and its terminal end event (ours, INFERRED — the reference
// documents the interrupted result, not its explanation).
const InterruptedExplanation = "The outcome was interrupted by a user.interrupt before evaluation completed."

// InterruptOutcomes builds the terminal span.outcome_evaluation_end for every
// non-terminal outcome entry — the docs: an interrupt marks the result
// interrupted "even if evaluation hadn't started yet", with
// outcome_evaluation_start_id an empty string when no start fired. An
// evaluating entry is the exception: its cycle's start committed with the
// flip, so the end references it (the latest start is the live one; earlier
// dangling starts are crash-window residue). Returns the end events and
// whether any entry needs flipping (the caller composes the matching
// MutateOutcomes under the same lock).
func InterruptOutcomes(ctx context.Context, tx pgx.Tx, sessionID domain.ID, explanation string) ([]NewEvent, bool, error) {
	var raw []byte
	if err := tx.QueryRow(ctx,
		`SELECT outcome_evaluations FROM sessions WHERE id = $1`, sessionID.String()).Scan(&raw); err != nil {
		return nil, false, err
	}
	var evals []domain.OutcomeEvaluation
	if err := json.Unmarshal(raw, &evals); err != nil {
		return nil, false, fmt.Errorf("decode stored outcome_evaluations: %w", err)
	}
	var out []NewEvent
	for _, e := range evals {
		if domain.OutcomeResultTerminal(e.Result) {
			continue
		}
		startID := ""
		if e.Result == domain.OutcomeResultEvaluating {
			err := tx.QueryRow(ctx,
				`SELECT id FROM events
				  WHERE session_id = $1 AND type = $2 AND payload->>'outcome_id' = $3
				  ORDER BY seq DESC LIMIT 1`,
				sessionID.String(), string(domain.EventSpanOutcomeEvalStart), e.OutcomeID.String(),
			).Scan(&startID)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return nil, false, err
			}
		}
		payload, err := json.Marshal(map[string]any{
			"outcome_id":                  e.OutcomeID,
			"outcome_evaluation_start_id": startID,
			"iteration":                   e.Iteration,
			"result":                      domain.OutcomeResultInterrupted,
			"explanation":                 explanation,
			"usage":                       domain.ModelUsage{},
		})
		if err != nil {
			return nil, false, err
		}
		out = append(out, NewEvent{Type: domain.EventSpanOutcomeEvalEnd, Payload: payload})
	}
	return out, len(out) > 0, nil
}

// FlipNonTerminalOutcomes is the MutateOutcomes half of an interrupt: every
// non-terminal entry goes terminal as interrupted, completed_at stamped now.
func FlipNonTerminalOutcomes(now time.Time, explanation string) func([]domain.OutcomeEvaluation) ([]domain.OutcomeEvaluation, error) {
	now = now.UTC() // completed_at is wire-visible; never render a local offset
	return func(evals []domain.OutcomeEvaluation) ([]domain.OutcomeEvaluation, error) {
		for i := range evals {
			if !domain.OutcomeResultTerminal(evals[i].Result) {
				evals[i].Result = domain.OutcomeResultInterrupted
				evals[i].Explanation = explanation
				t := now
				evals[i].CompletedAt = &t
			}
		}
		return evals, nil
	}
}

// BeginOutcomeWork flips every pending outcome entry to running, inside the
// caller's transaction and under the session row lock it holds: the primary's
// model request start calls it, because that request is the one that reads
// each pending entry's user.define_outcome — the entry and its event commit
// together, so every entry pending at the start has its event below it
// (#793). Entry state only, as no wire event exists for the flip.
//
// One guarded statement rather than the read-modify-write MutateOutcomes
// runs: it runs on every primary start, and on all but the one that begins an
// outcome there is nothing pending, so the guard leaves the row — updated_at
// included — untouched, with nothing decoded.
func BeginOutcomeWork(ctx context.Context, tx pgx.Tx, sessionID domain.ID) error {
	_, err := tx.Exec(ctx,
		`UPDATE sessions SET updated_at = now(), outcome_evaluations = (
		   SELECT jsonb_agg(CASE WHEN e->>'result' = $2 THEN jsonb_set(e, '{result}', to_jsonb($3::text)) ELSE e END ORDER BY i)
		     FROM jsonb_array_elements(outcome_evaluations) WITH ORDINALITY AS entry(e, i))
		 WHERE id = $1 AND outcome_evaluations @> jsonb_build_array(jsonb_build_object('result', $2::text))`,
		sessionID.String(), domain.OutcomeResultPending, domain.OutcomeResultRunning)
	return err
}

// ActiveOutcome returns the first non-terminal outcome entry, if any. The
// reference allows one active outcome at a time, so first is only.
func ActiveOutcome(evals []domain.OutcomeEvaluation) (domain.OutcomeEvaluation, bool) {
	for _, e := range evals {
		if !domain.OutcomeResultTerminal(e.Result) {
			return e, true
		}
	}
	return domain.OutcomeEvaluation{}, false
}

// FindDefineOutcome scans a session's history for the user.define_outcome
// event that minted outcomeID and returns its normalized payload.
func FindDefineOutcome(history []domain.Event, outcomeID domain.ID) (DefineOutcome, bool) {
	for _, ev := range history {
		if ev.Type != domain.EventUserDefineOutcome {
			continue
		}
		d, err := ParseDefineOutcome(ev.Body)
		if err != nil || d.OutcomeID != outcomeID {
			continue
		}
		return d, true
	}
	return DefineOutcome{}, false
}

// LatestOutcomeStart returns the most recent span.outcome_evaluation_start
// for outcomeID among evs, or the zero event when there is none — the start
// the cycle's end event references, and the row whose seq bounds what the
// cycle grades. A reclaimed cycle re-grades under a fresh start, so the latest
// is the live one; earlier dangling starts are the recorded crash-window
// residue.
func LatestOutcomeStart(evs []domain.Event, outcomeID domain.ID) domain.Event {
	var start domain.Event
	for _, ev := range evs {
		if ev.Type != domain.EventSpanOutcomeEvalStart {
			continue
		}
		var p struct {
			OutcomeID string `json:"outcome_id"`
		}
		if json.Unmarshal(ev.Body, &p) == nil && p.OutcomeID == outcomeID.String() {
			start = ev
		}
	}
	return start
}

// NewOutcomeStartEvent renders a span.outcome_evaluation_start with a
// pre-minted id, for the settlement that schedules a grading cycle to commit
// atomically with the entry flip.
func NewOutcomeStartEvent(outcomeID domain.ID, iteration int64) (NewEvent, error) {
	payload, err := json.Marshal(map[string]any{
		"outcome_id": outcomeID, "iteration": iteration,
	})
	if err != nil {
		return NewEvent{}, err
	}
	now := time.Now().UTC()
	return NewEvent{
		ID: domain.NewID(domain.PrefixEvent), Type: domain.EventSpanOutcomeEvalStart,
		Payload: payload, ProcessedAt: &now,
	}, nil
}
