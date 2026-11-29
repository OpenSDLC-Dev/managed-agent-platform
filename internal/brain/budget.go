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

func (b *Brain) budgetBlocks(ctx context.Context, tx pgx.Tx, item *queue.Item, raw []byte, cap *string) (bool, error) {
	sum, err := sessioncost.Current(ctx, tx, item.SessionID.String(), cap)
	if err != nil || sum.Blocked {
		return sum.Blocked, err
	}
	var agent domain.ResolvedAgent
	if err := json.Unmarshal(raw, &agent); err != nil {
		return false, err
	}
	desc, route := b.registry.Describe(agent.Model.ID)
	ok := false
	if route && desc.Delegated {
		ok, err = sessioncost.Priceable(ctx, tx, agent)
		if err != nil {
			return false, err
		}
	}
	if !ok {
		_, err = tx.Exec(ctx, `UPDATE sessions SET budget_price_unknown=true WHERE id=$1`, item.SessionID.String())
	}
	return !ok, err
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
	if err = tx.QueryRow(ctx, `SELECT s.budget_usd_cents, EXISTS (SELECT FROM work_items w WHERE w.session_id=s.id AND w.id=$2
		AND w.metadata->>'budget_refusal_generation'=$3::bigint::text) FROM sessions s WHERE s.id=$1 FOR UPDATE OF s`,
		item.SessionID.String(), item.ID.String(), item.InferenceGeneration).Scan(&cap, &denied); err != nil || !denied {
		return false, err
	}
	sum, err := sessioncost.Current(ctx, tx, item.SessionID.String(), cap)
	if err != nil {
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
