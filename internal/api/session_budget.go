package api

import (
	"context"
	"encoding/json"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/queue"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sessioncost"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/workspace"
	"github.com/jackc/pgx/v5"
)

func parseBudget(raw json.RawMessage) (*string, error) {
	if len(raw) == 0 || isNull(raw) {
		return nil, nil
	}
	if err := rejectUnknownNested(raw, "type", "max_list_cost"); err != nil {
		return nil, errInvalid("budget: %s", err)
	}
	var b struct {
		Type string          `json:"type"`
		Max  json.RawMessage `json:"max_list_cost"`
	}
	if err := json.Unmarshal(raw, &b); err != nil || b.Type != "limit" {
		return nil, errInvalid("budget.type must be limit")
	}
	if err := rejectUnknownNested(b.Max, "amount", "currency"); err != nil {
		return nil, errInvalid("budget.max_list_cost: %s", err)
	}
	var m domain.MonetaryAmount
	if err := json.Unmarshal(b.Max, &m); err != nil || m.Currency != domain.SessionCurrency || !wholeCents.MatchString(m.Amount) || m.Amount == "0" {
		return nil, errInvalid("budget.max_list_cost must be a positive whole number of CNY fen in a canonical decimal string")
	}
	return &m.Amount, nil
}

func checkBudgetPrices(ctx context.Context, tx pgx.Tx, agent domain.ResolvedAgent) error {
	prices, err := sessioncost.CheckPrices(ctx, tx, agent, domain.SessionCurrency)
	if err != nil {
		return err
	}
	if prices != sessioncost.PricesReady {
		return errInvalid("Cannot set a budget: a required model, runtime, or search price is unavailable")
	}
	return nil
}

func changeBudget(ctx context.Context, tx pgx.Tx, row *sessionRow, raw json.RawMessage) (bool, error) {
	next, err := parseBudget(raw)
	if err != nil {
		return false, err
	}
	if row.budgetMinor == nil {
		if next != nil {
			return false, errInvalid("Cannot add a budget to a session created without one")
		}
		return false, nil
	}
	if next != nil {
		if row.billingCurrency != domain.SessionCurrency {
			return false, errInvalid("Cannot apply a CNY budget to a session settled in %s", row.billingCurrency)
		}
		sum, err := sessioncost.Current(ctx, tx, row.id, next)
		if err != nil {
			return false, err
		}
		if sum.Blocked {
			return false, errInvalid("`budget.max_list_cost` must be greater than the session's consumed list cost and its price must be known")
		}
		if *next == *row.budgetMinor {
			return false, nil
		}
	}
	_, err = tx.Exec(ctx, `UPDATE sessions SET budget_minor=$2,budget_price_unknown=false WHERE id=$1`, row.id, next)
	if err != nil {
		return false, err
	}
	row.budgetMinor = next
	return true, nil
}

// Queue only threads with a saved budget continuation. The session lock and
// the queue's live-item uniqueness fence concurrent updates, retries and restarts.
func (s *server) resumeBudget(ctx context.Context, tx pgx.Tx, row sessionRow) error {
	rows, err := tx.Query(ctx, `SELECT id FROM session_threads WHERE session_id=$1 AND workspace_id=$2 AND archived_at IS NULL
	    AND status='idle' AND NOT awaiting_tool_message AND stop_reason->>'type'='budget_reached' ORDER BY id`, row.id, workspace.ID(ctx))
	if err != nil {
		return err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	for _, id := range ids {
		thread := domain.ID(id)
		sid := domain.ID(row.id)
		if thread == domain.PrimaryThreadID(sid) {
			thread = ""
		}
		// The durable queue item is the asynchronous resume. Its claimant
		// publishes running under the same lock before it starts inference.
		if _, err := s.queue.EnqueueThread(ctx, tx, domain.ID(row.environmentID), sid, thread, queue.ModelTurn); err != nil {
			return err
		}
	}
	return nil
}

func budgetAdmits(event domain.EventType) bool {
	switch event {
	case domain.EventUserCustomToolRes, domain.EventUserToolResult, domain.EventUserToolConfirm, domain.EventUserInterrupt:
		return true
	}
	return false
}

func budgetRefusal(sum sessioncost.Snapshot, event domain.EventType, index int) error {
	const allowed = "only `user.tool_confirmation`, `user.tool_result`, `user.custom_tool_result`, and `user.interrupt` are accepted"
	reason, until := "session budget reached: consumed list cost has met `budget.max_list_cost`", "the budget is raised"
	if sum.Unknown {
		reason, until = "cannot verify the remaining session budget", "costs are known"
	}
	return uncachedError(errInvalid("%s; %s until %s (rejected `%s` at events[%d])", reason, allowed, until, event, index))
}
