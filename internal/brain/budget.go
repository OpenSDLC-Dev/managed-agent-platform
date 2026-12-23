package brain

import (
	"context"
	"encoding/json"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/events"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/queue"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sessioncost"
	"github.com/jackc/pgx/v5"
)

func (b *Brain) pauseIfBlocked(ctx context.Context, tx pgx.Tx, item *queue.Item, raw []byte, cap *string) (bool, error) {
	sum, err := sessioncost.Current(ctx, tx, item.SessionID.String(), cap)
	if err != nil {
		return false, err
	}
	if sum.Blocked {
		return true, b.pauseBudget(ctx, tx, item)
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
	case sessioncost.NoPricedTarget:
		return true, b.pauseForSpend(ctx, tx, item, "A required model has no eligible deployment with a complete CNY price.")
	default:
		if _, err := tx.Exec(ctx, `UPDATE sessions SET budget_price_unknown=true WHERE id=$1 AND workspace_id=$2`, item.SessionID.String(), item.WorkspaceID); err != nil {
			return false, err
		}
		return true, b.pauseBudget(ctx, tx, item)
	}
}

func (b *Brain) pauseBudget(ctx context.Context, tx pgx.Tx, item *queue.Item) error {
	pair, _, err := events.TransitionThread(ctx, tx, item.SessionID, events.ThreadTransition{
		ThreadID: item.ThreadID, Status: domain.SessionIdle, Stop: &domain.StopReason{Type: domain.StopBudgetReached}})
	if err != nil {
		return err
	}
	if _, err = b.log.AppendInTx(ctx, tx, item.SessionID, pair, events.AppendOptions{}); err != nil {
		return err
	}
	return b.queue.Complete(ctx, tx, item)
}

func (b *Brain) pauseForSpend(ctx context.Context, tx pgx.Tx, item *queue.Item, message string) error {
	if err := b.log.PauseForSpend(ctx, tx, item.SessionID, item.ThreadID, message); err != nil {
		return err
	}
	return b.queue.Complete(ctx, tx, item)
}

// A sibling or price edit can close admission after the brain's check. The
// gateway's refusal is classified from durable session state under the lock.
func (b *Brain) pauseAfterRefusal(ctx context.Context, item *queue.Item, span *events.ModelRequest) (bool, error) {
	tx, err := b.pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx)
	var cap *string
	var denied bool
	var spend *string
	// A real reservation takes precedence over a refusal on the same claim.
	// An admitted attempt with unavailable usage must remain unpriced.
	err = tx.QueryRow(ctx, `SELECT s.budget_minor, coalesce(w.metadata->>'budget_refusal_generation'=$3::bigint::text,false),
			CASE WHEN w.metadata->>'spend_refusal_generation'=$3::bigint::text AND NOT EXISTS (
				SELECT FROM session_cost_entries x WHERE x.workspace_id=s.workspace_id AND x.session_id=s.id
				AND x.kind='model' AND x.source_id=$5) THEN w.metadata->>'spend_refusal_message' END
		FROM sessions s LEFT JOIN work_items w ON w.session_id=s.id AND w.workspace_id=s.workspace_id
			AND w.id=$2 AND w.inference_generation=$3
		WHERE s.id=$1 AND s.workspace_id=$4 FOR UPDATE OF s`,
		item.SessionID.String(), item.ID.String(), item.InferenceGeneration, item.WorkspaceID,
		sessioncost.CallID(item.ID.String(), item.InferenceGeneration)).Scan(&cap, &denied, &spend)
	if err != nil || !denied && spend == nil {
		return false, err
	}
	if err = b.queue.Assert(ctx, tx, item); err != nil {
		return false, err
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
		if err = b.pauseForSpend(ctx, tx, item, *spend); err != nil {
			return false, err
		}
		return true, tx.Commit(ctx)
	}
	sum, err := sessioncost.Current(ctx, tx, item.SessionID.String(), cap)
	if err != nil {
		return false, err
	}
	if sum.Blocked {
		err = b.pauseBudget(ctx, tx, item)
	} else {
		// The administrator reopened admission before this response arrived.
		// Retain the current user input under its existing work item.
		err = b.queue.Requeue(ctx, tx, item)
	}
	if err != nil {
		return false, err
	}
	return true, tx.Commit(ctx)
}
