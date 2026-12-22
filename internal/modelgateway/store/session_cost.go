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
		err := tx.QueryRow(ctx, `SELECT budget_minor FROM sessions WHERE workspace_id=$1 AND id=$2 FOR UPDATE`, c.Workspace, c.Session).Scan(&cap)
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
			AND inference_generation=$3 AND state='active' FOR UPDATE`, c.Work, c.Session, c.Generation).Scan(&expires)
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
		if err != nil {
			return err
		}
		if rates != nil {
			// Reject an incomplete required quote in the same transaction that
			// reserved the session price. The previous attempt stays intact.
			quote, err = priceQuote(dep, *rates, requireCNY)
			return err
		}
		if cap != nil {
			tag, updateErr := tx.Exec(ctx, `UPDATE sessions SET budget_price_unknown=true WHERE id=$1 AND EXISTS
			    (SELECT FROM modelgateway.deployments WHERE id=$2 AND
			    (price_currency<>sessions.billing_currency OR num_nonnulls(price_input,price_output,price_cache_read,price_cache_write)<4))`, c.Session, dep)
			if updateErr != nil {
				return updateErr
			}
			if tag.RowsAffected() > 0 {
				return c.recordBudgetRefusal(ctx, tx)
			}
		}
		return err
	})
	return quote, err
}

// Persist the reason with this generation before replying. A cap edit can
// otherwise erase the reason between the HTTP response and its consumer.
func (c SessionCall) recordBudgetRefusal(ctx context.Context, tx pgx.Tx) error {
	_, err := tx.Exec(ctx, `UPDATE work_items SET metadata=jsonb_set(metadata,'{budget_refusal_generation}',to_jsonb(inference_generation))
		WHERE id=$1 AND session_id=$2 AND inference_generation=$3`, c.Work, c.Session, c.Generation)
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
