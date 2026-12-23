package brain

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/events"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/provider"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/queue"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sessioncost"
	"github.com/jackc/pgx/v5"
)

func (b *Brain) commitPauseIfBlocked(ctx context.Context, tx pgx.Tx, item *queue.Item, raw []byte, cap *string) (bool, error) {
	sum, err := sessioncost.Current(ctx, tx, item.SessionID.String(), cap)
	if err != nil {
		return false, err
	}
	if sum.Blocked {
		return true, b.commitBudgetPause(ctx, tx, item)
	}
	var agent domain.ResolvedAgent
	if err := json.Unmarshal(raw, &agent); err != nil {
		return false, err
	}
	desc, route := b.registry.Describe(agent.Model.ID)
	prices := sessioncost.MissingPrice
	if route && desc.Delegated {
		prices, err = sessioncost.CheckPrices(ctx, tx, agent, sum.Currency)
		if err != nil {
			return false, err
		}
	}
	switch prices {
	case sessioncost.PricesReady:
		return false, nil
	case sessioncost.IncompleteModelPrices:
		return true, b.commitSpendPause(ctx, tx, item, "The session budget requires a complete CNY price for every eligible deployment.")
	case sessioncost.NoPricedTarget:
		return true, b.commitSpendPause(ctx, tx, item, "A required model has no eligible deployment with a complete CNY price.")
	default:
		if _, err := tx.Exec(ctx, `UPDATE sessions SET budget_price_unknown=true WHERE id=$1 AND workspace_id=$2`, item.SessionID.String(), item.WorkspaceID); err != nil {
			return false, err
		}
		return true, b.commitBudgetPause(ctx, tx, item)
	}
}

func (b *Brain) commitBudgetPause(ctx context.Context, tx pgx.Tx, item *queue.Item) error {
	pair, moved, err := events.TransitionThread(ctx, tx, item.SessionID, events.ThreadTransition{
		ThreadID: item.ThreadID, Status: domain.SessionIdle, Stop: &domain.StopReason{Type: domain.StopBudgetReached}})
	if err != nil {
		return err
	}
	if _, err = b.log.AppendInTx(ctx, tx, item.SessionID, pair, events.AppendOptions{}); err != nil {
		return err
	}
	return b.finishPause(ctx, tx, item, moved)
}

func (b *Brain) commitSpendPause(ctx context.Context, tx pgx.Tx, item *queue.Item, message string) error {
	moved, err := b.log.PauseForSpend(ctx, tx, item.SessionID, item.ThreadID, message)
	if err != nil {
		return err
	}
	return b.finishPause(ctx, tx, item, moved)
}

func (b *Brain) finishPause(ctx context.Context, tx pgx.Tx, item *queue.Item, moved *domain.SessionStatus) error {
	if err := b.queue.Complete(ctx, tx, item); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	if moved != nil {
		events.RecordSessionStatus(ctx, *moved)
	}
	return nil
}

// A sibling or price edit can close admission after the brain's check. The
// gateway's refusal is classified from durable session state under the lock.
func (b *Brain) pauseAfterRefusal(ctx context.Context, item *queue.Item, span *events.ModelRequest, cause error) (bool, error) {
	tx, err := b.pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx)
	var cap *string
	var denied bool
	var spend *string
	err = tx.QueryRow(ctx, `SELECT s.budget_minor, coalesce(w.metadata->>'budget_refusal_generation'=$3::bigint::text,false),
			CASE WHEN w.metadata->>'spend_refusal_generation'=$3::bigint::text THEN w.metadata->>'spend_refusal_message' END
		FROM sessions s JOIN work_items w ON w.session_id=s.id AND w.workspace_id=s.workspace_id
			AND w.id=$2 AND w.inference_generation=$3
		WHERE s.id=$1 AND s.workspace_id=$4 FOR UPDATE OF s`,
		item.SessionID.String(), item.ID.String(), item.InferenceGeneration, item.WorkspaceID).Scan(&cap, &denied, &spend)
	if err != nil {
		return false, err
	}
	id := sessioncost.CallID(item.ID.String(), item.InferenceGeneration)
	var fallback *provider.SpendRefusal
	if spend == nil && errors.As(cause, &fallback) && fallback.CallID == id {
		spend = &fallback.Message
	}
	if !denied && spend == nil {
		return false, nil
	}
	if err = b.queue.Assert(ctx, tx, item); err != nil {
		return false, err
	}
	if spend != nil {
		// Take a fresh snapshot after the session lock. An admitted attempt
		// takes precedence even if its usage is unknown.
		var admitted, live bool
		err = tx.QueryRow(ctx, `SELECT EXISTS (SELECT FROM session_cost_entries
			WHERE workspace_id=$1 AND session_id=$2 AND kind='model' AND source_id=$3),
			$4::timestamptz > clock_timestamp()`,
			item.WorkspaceID, item.SessionID.String(), id, item.Lease).Scan(&admitted, &live)
		if err != nil || admitted {
			return false, err
		}
		if !live {
			return false, queue.ErrLeaseLost
		}
	}
	if span != nil {
		end, err := span.EndEvent(true, domain.ModelUsage{})
		if err != nil {
			return false, err
		}
		end.ThreadID = item.ThreadID
		if _, err = b.log.AppendInTx(ctx, tx, item.SessionID, []events.NewEvent{end}, events.AppendOptions{}); err != nil {
			return false, err
		}
	}
	if spend != nil {
		return true, b.commitSpendPause(ctx, tx, item, *spend)
	}
	sum, err := sessioncost.Current(ctx, tx, item.SessionID.String(), cap)
	if err != nil {
		return false, err
	}
	if sum.Blocked {
		return true, b.commitBudgetPause(ctx, tx, item)
	}
	// The administrator reopened admission before this response arrived.
	// Retain the current user input under its existing work item.
	if err = b.queue.Requeue(ctx, tx, item); err != nil {
		return false, err
	}
	return true, tx.Commit(ctx)
}
