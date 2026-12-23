package store

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/workspace"
)

// SpendLimit reports exact settled charges. A nil limit disables enforcement,
// zero pauses all model calls. The integer limit is in fen, never rounded yuan.
type SpendLimit struct {
	Currency   string    `json:"currency"`
	LimitMinor *int64    `json:"limit_minor"`
	SettledCNY string    `json:"settled_cny"`
	Reached    bool      `json:"reached"`
	ResetsAt   time.Time `json:"resets_at"`
}

func spendLimit(ctx context.Context, q querier, space string) (SpendLimit, error) {
	v := SpendLimit{Currency: "CNY"}
	err := q.QueryRow(ctx, `
  WITH period AS (SELECT date_trunc('month',clock_timestamp() AT TIME ZONE 'UTC') AS start_utc)
  SELECT l.limit_minor, trim_scale(coalesce(m.cost_cny,0))::text,
         coalesce(coalesce(m.cost_cny,0)*100 >= l.limit_minor, false),
         (p.start_utc + interval '1 month') AT TIME ZONE 'UTC'
    FROM workspaces w CROSS JOIN period p
    LEFT JOIN modelgateway.spend_limits l ON l.org_id=w.org_id
    LEFT JOIN modelgateway.monthly_spend m ON m.org_id=w.org_id AND m.month_start=p.start_utc::date
   WHERE w.id=$1`, space).Scan(&v.LimitMinor, &v.SettledCNY, &v.Reached, &v.ResetsAt)
	v.ResetsAt = v.ResetsAt.UTC()
	return v, err
}

// SpendLimit reads the organization that owns the selected workspace.
func (s *Store) SpendLimit(ctx context.Context, space string) (SpendLimit, error) {
	return spendLimit(ctx, s.pool, space)
}

// SetSpendLimit replaces only the limit. Disabling it does not erase spend.
func (s *Store) SetSpendLimit(ctx context.Context, minor *int64, authorize func(pgx.Tx) error) (SpendLimit, error) {
	if minor != nil && *minor < 0 {
		return SpendLimit{}, fail(ErrInvalid, "limit_minor must be a nonnegative integer or null")
	}
	var v SpendLimit
	err := pgx.BeginTxFunc(ctx, s.pool, readCommitted, func(tx pgx.Tx) error {
		if authorize != nil {
			if err := authorize(tx); err != nil {
				return err
			}
		}
		_, err := tx.Exec(ctx, `INSERT INTO modelgateway.spend_limits(org_id,limit_minor)
    SELECT org_id,$2 FROM workspaces WHERE id=$1
    ON CONFLICT (org_id) DO UPDATE SET limit_minor=EXCLUDED.limit_minor`, workspace.Default, minor)
		if err != nil {
			return err
		}
		v, err = spendLimit(ctx, tx, workspace.Default)
		if err != nil {
			return err
		}
		if authorize != nil {
			return authorize(tx)
		}
		return nil
	})
	return v, err
}

// PricedDeployments reads the current price table even if the routing
// catalogue has not refreshed. Zero is a price, an absent rate is not.
func (s *Store) PricedDeployments(ctx context.Context, ids []string) (map[string]bool, error) {
	rows, err := s.pool.Query(ctx, `SELECT id FROM modelgateway.deployments
 WHERE id=ANY($1) AND price_currency='CNY'
 AND price_input<'Infinity'::numeric AND price_output<'Infinity'::numeric
 AND price_cache_write<'Infinity'::numeric AND price_cache_read<'Infinity'::numeric`, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	priced := make(map[string]bool)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		priced[id] = true
	}
	return priced, rows.Err()
}
