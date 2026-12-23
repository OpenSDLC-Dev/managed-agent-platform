package store

import (
	"context"
	"errors"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sessioncost"
	"github.com/jackc/pgx/v5"
)

type SessionCall struct {
	Workspace, Session, Thread, Work string
	Generation                       int64
}

// AdmitSessionAttempt serializes model admission against sibling settlements
// and cap writes. A nil quote means admission was denied. Only the
// authenticated claim supplies these identifiers.
func (s *Store) AdmitSessionAttempt(ctx context.Context, c SessionCall, request, dep string, requireCNY bool) (*PriceQuote, error) {
	var quote *PriceQuote
	err := pgx.BeginTxFunc(ctx, s.pool, readCommitted, func(tx pgx.Tx) error {
		var cap *string
		var currency string
		err := tx.QueryRow(ctx, `SELECT budget_minor,billing_currency FROM sessions WHERE workspace_id=$1 AND id=$2 FOR UPDATE`, c.Workspace, c.Session).Scan(&cap, &currency)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		// A session settlement can hold the first lock past this claim's lease.
		// Read and lock its work item with a fresh snapshot before taking a quote.
		var expires time.Time
		err = tx.QueryRow(ctx, `SELECT lease_expires_at FROM work_items WHERE id=$1 AND session_id=$2
			AND inference_generation=$3 AND workspace_id=$4 AND state='active' FOR UPDATE`, c.Work, c.Session, c.Generation, c.Workspace).Scan(&expires)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		var live bool
		if err = tx.QueryRow(ctx, `SELECT $1::timestamptz>clock_timestamp()`, expires).Scan(&live); err != nil || !live {
			return err
		}
		if cap != nil {
			sum, err := sessioncost.Current(ctx, tx, c.Session, cap)
			if err != nil {
				return err
			}
			if sum.Blocked {
				return c.recordBudgetRefusal(ctx, tx)
			}
		}
		rates, err := sessioncost.Quote(ctx, tx, c.Workspace, c.Session, sessioncost.Thread(c.Session, c.Thread), sessioncost.CallID(c.Work, c.Generation), request, dep)
		switch {
		case errors.Is(err, sessioncost.ErrDeploymentGone):
			if requireCNY || cap != nil && currency == domain.SessionCurrency {
				return ErrUnpriced
			}
			return nil
		case errors.Is(err, sessioncost.ErrBudgetPrice):
			// With both caps in CNY this target lost its quote. Skip it
			// without marking the session as permanently unpriceable.
			if requireCNY && currency == "CNY" {
				return ErrUnpriced
			}
			// Before the first attempt a missing CNY quote is recoverable.
			// Keep the existing budget block for legacy sessions and for
			// actual calls that already hold a reservation.
			tag, err := tx.Exec(ctx, `UPDATE sessions SET budget_price_unknown=true
				WHERE id=$1 AND workspace_id=$2 AND (billing_currency <> 'CNY' OR EXISTS (
					SELECT FROM session_cost_entries WHERE session_id=$1 AND workspace_id=$2
					AND kind='model' AND source_id=$3))`, c.Session, c.Workspace, sessioncost.CallID(c.Work, c.Generation))
			if err != nil {
				return err
			}
			if tag.RowsAffected() == 0 {
				return ErrUnpriced
			}
			return c.recordBudgetRefusal(ctx, tx)
		case err != nil || rates == nil:
			return err
		}
		// Roll back an ineligible organization quote without disturbing
		// the previous attempt's reservation.
		quote, err = priceQuote(dep, *rates, requireCNY)
		return err
	})
	return quote, err
}

// RecordSpendRefusal ties a gateway decision to the authenticated turn.
// A reclaimed item carries a new inference generation.
func (s *Store) RecordSpendRefusal(ctx context.Context, c SessionCall, message string) error {
	// A WHERE predicate on UPDATE alone can run before a row lock wait.
	tag, err := s.pool.Exec(ctx, `WITH claim AS MATERIALIZED (
			SELECT id,lease_expires_at FROM work_items WHERE id=$1 AND session_id=$2
				AND inference_generation=$3 AND workspace_id=$4 AND kind='model_turn' AND state='active'
			FOR UPDATE
		) UPDATE work_items w SET metadata=w.metadata || jsonb_build_object(
			'spend_refusal_generation',w.inference_generation,'spend_refusal_message',$5::text)
		FROM claim WHERE w.id=claim.id AND claim.lease_expires_at>clock_timestamp()`,
		c.Work, c.Session, c.Generation, c.Workspace, message)
	if err == nil && tag.RowsAffected() == 0 {
		return pgx.ErrNoRows
	}
	return err
}

// Persist the reason with this generation before replying. A cap edit can
// otherwise erase the reason between the HTTP response and its consumer.
func (c SessionCall) recordBudgetRefusal(ctx context.Context, tx pgx.Tx) error {
	_, err := tx.Exec(ctx, `UPDATE work_items SET metadata=jsonb_set(metadata,'{budget_refusal_generation}',to_jsonb(inference_generation))
		WHERE id=$1 AND session_id=$2 AND inference_generation=$3 AND workspace_id=$4`, c.Work, c.Session, c.Generation, c.Workspace)
	return err
}

func (s *Store) FinishSessionCall(ctx context.Context, c SessionCall, tokens *Tokens, complete bool) error {
	var u *domain.ModelUsage
	if tokens != nil {
		u = &domain.ModelUsage{InputTokens: tokens.Input, OutputTokens: tokens.Output, CacheReadInputTokens: tokens.CacheRead, CacheCreationInputTokens: tokens.CacheWrite, CacheWrite1h: tokens.CacheWrite1h, Incomplete: !complete || tokens.InputMissing || tokens.OutputMissing}
	}
	return pgx.BeginTxFunc(ctx, s.pool, readCommitted, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT 1 FROM sessions WHERE id=$1 AND workspace_id=$2 FOR UPDATE`, c.Session, c.Workspace); err != nil {
			return err
		}
		thread := sessioncost.Thread(c.Session, c.Thread)
		if err := sessioncost.FinishModel(ctx, tx, c.Session, thread, sessioncost.CallID(c.Work, c.Generation), u); err != nil {
			return err
		}
		return sessioncost.Refresh(ctx, tx, c.Session, thread)
	})
}

type SessionTariff struct {
	EffectiveAt *time.Time `json:"effective_at"`
	Runtime     *string    `json:"runtime_cny_per_hour"`
	Search      *string    `json:"search_cny_per_request"`
}

func (s *Store) SessionTariff(ctx context.Context) (SessionTariff, error) {
	var t SessionTariff
	err := s.pool.QueryRow(ctx, `SELECT effective_at,runtime_per_hour::text,search_per_request::text
	    FROM modelgateway.session_tariffs WHERE currency='CNY' AND effective_at<=clock_timestamp() ORDER BY effective_at DESC LIMIT 1`).Scan(&t.EffectiveAt, &t.Runtime, &t.Search)
	if errors.Is(err, pgx.ErrNoRows) {
		err = nil
	}
	return t, err
}

func (s *Store) SetSessionTariff(ctx context.Context, runtime, search *string, authorize func(pgx.Tx) error) (SessionTariff, error) {
	var t SessionTariff
	err := pgx.BeginTxFunc(ctx, s.pool, readCommitted, func(tx pgx.Tx) error {
		if err := authorize(tx); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `INSERT INTO modelgateway.session_tariffs(runtime_per_hour,search_per_request)
			VALUES ($1::numeric,$2::numeric) RETURNING effective_at,runtime_per_hour::text,search_per_request::text`, runtime, search).Scan(&t.EffectiveAt, &t.Runtime, &t.Search)
	})
	return t, err
}
