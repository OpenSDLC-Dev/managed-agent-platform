package events

import (
	"context"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/jackc/pgx/v5"
)

// PauseForSpend holds the affected thread for an addressed user message.
// An organization setting or price edit must never replay a rejected turn.
// The caller holds the session lock and settles the claim in this transaction.
func (l *Log) PauseForSpend(ctx context.Context, tx pgx.Tx, sid, tid domain.ID, reason string) (*domain.SessionStatus, error) {
	status, moved, err := TransitionThread(ctx, tx, sid, ThreadTransition{
		ThreadID: tid, Status: domain.SessionIdle, Stop: &domain.StopReason{Type: domain.StopBudgetReached},
	})
	if err != nil {
		return nil, err
	}
	instruction := "Send a new message to this thread to continue."
	if tid != "" {
		instruction = "Send a new message with session_thread_id " + tid.String() + " to continue."
	}
	instruction, err = pauseForMessage(ctx, tx, sid, tid, instruction)
	if err != nil {
		return nil, err
	}
	notice := NewEvent{Type: domain.EventSessionError, ThreadID: tid, CrossPosted: tid != "", Payload: mustJSON(map[string]any{"error": map[string]any{
		"type": "model_request_failed_error", "retry_status": map[string]string{"type": "exhausted"},
		"message": reason + " No model request was sent upstream. " + instruction,
	}})}
	opts := AppendOptions{SetStatus: moved}
	if tid == "" {
		opts.MutateOutcomes = func(evals []domain.OutcomeEvaluation) ([]domain.OutcomeEvaluation, error) {
			for i := range evals {
				if evals[i].Result == domain.OutcomeResultEvaluating {
					evals[i].Result = domain.OutcomeResultRunning
				}
			}
			return evals, nil
		}
	}
	_, err = l.AppendInTx(ctx, tx, sid, append([]NewEvent{notice}, status...), opts)
	return moved, err
}
