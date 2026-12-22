// Package sessioncost settles managed-session consumption using the serving
// deployment's recorded tariff. The gateway ledger uses the same model quote.
package sessioncost

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
)

type DB interface {
	QueryRow(context.Context, string, ...any) pgx.Row
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
}

func CallID(work string, generation int64) string { return fmt.Sprintf("%s/%d", work, generation) }

// Snapshot includes the open session interval through 'at'. Only closed
// intervals are in totals. Thread totals exclude the session clock.
type Snapshot struct {
	Minor             *string
	Currency          string
	Blocked           bool
	Unknown           bool
	Searches, Fetches int64
}

func Read(ctx context.Context, db DB, sid, thread string, since *time.Time, at time.Time, cap *string) (Snapshot, error) {
	var s Snapshot
	err := db.QueryRow(ctx, `
		SELECT CASE WHEN observed AND NOT unknown THEN div(units+18000000,36000000)::text END,
            $5::text IS NOT NULL AND (unknown OR price_unknown OR CASE WHEN length($5::text)>131072 THEN false
                ELSE div(units,36000000)>=$5::numeric END),
            unknown OR price_unknown, searches, fetches, currency
        FROM session_cost_snapshot($1,$2,$3,$4)`,
		sid, thread, since, at, cap).Scan(&s.Minor, &s.Blocked, &s.Unknown, &s.Searches, &s.Fetches, &s.Currency)
	return s, err
}

func Current(ctx context.Context, db DB, sid string, cap *string) (Snapshot, error) {
	var since *time.Time
	var at time.Time
	if err := db.QueryRow(ctx, `SELECT running_since, clock_timestamp() FROM sessions WHERE id=$1 FOR UPDATE`, sid).Scan(&since, &at); err != nil {
		return Snapshot{}, err
	}
	return Read(ctx, db, sid, "", since, at, cap)
}

func (s Snapshot) Fields() map[string]any {
	fields := map[string]any{}
	if s.Minor != nil {
		fields["list_cost"] = domain.MonetaryAmount{Amount: *s.Minor, Currency: s.Currency}
	}
	if s.Searches+s.Fetches > 0 {
		fields["server_tool_use"] = domain.ServerToolUse{WebSearchRequests: s.Searches, WebFetchRequests: s.Fetches}
	}
	return fields
}

// Refresh uses the same transaction as the observations. In particular a late
// gateway completion after a brain crash remains visible to clients.
func Refresh(ctx context.Context, tx pgx.Tx, sid, thread string) error {
	if _, err := tx.Exec(ctx, `SELECT 1 FROM sessions WHERE id=$1 FOR UPDATE`, sid); err != nil {
		return err
	}
	var since *time.Time
	var at time.Time
	if err := tx.QueryRow(ctx, `SELECT running_since,clock_timestamp() FROM sessions WHERE id=$1`, sid).Scan(&since, &at); err != nil {
		return err
	}
	sum, err := Read(ctx, tx, sid, "", since, at, nil)
	if err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `UPDATE sessions SET usage=(usage-'list_cost'-'server_tool_use')||$2::jsonb WHERE id=$1`, sid, sum.Fields()); err != nil {
		return err
	}
	if thread != "" {
		part, err := Read(ctx, tx, sid, thread, nil, at, nil)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE session_threads SET usage=(usage-'list_cost'-'server_tool_use')||$3::jsonb WHERE session_id=$1 AND id=$2`, sid, thread, part.Fields())
		return err
	}
	return nil
}

func CloseRuntime(ctx context.Context, tx pgx.Tx, sid string, since, at time.Time) error {
	_, err := tx.Exec(ctx, `INSERT INTO session_cost_entries(workspace_id,session_id,kind,source_id,rates,quantities,units,settled)
		SELECT s.workspace_id,s.id,'runtime',extract(epoch FROM p.starts)::text,
		       jsonb_build_object(lower(s.billing_currency)||'_per_hour',p.price),jsonb_build_object('from',p.starts,'to',p.ends),
		       extract(epoch FROM p.ends-p.starts)*1000000*p.price,true
		FROM sessions s CROSS JOIN session_runtime_parts($2,$3,s.billing_currency) p WHERE s.id=$1
		ON CONFLICT DO NOTHING`, sid, since, at)
	return err
}

// ModelRates keeps the serving deployment's exact numeric values. A missing
// price is different from a zero rate, including for cache reads and writes.
type ModelRates struct {
	Currency                             string
	Input, Output, CacheWrite, CacheRead pgtype.Numeric
}

// ReadModelRates accepts the same column order for new and pinned rates.
func ReadModelRates(row pgx.Row) (ModelRates, error) {
	var r ModelRates
	err := row.Scan(&r.Currency, &r.Input, &r.Output, &r.CacheWrite, &r.CacheRead)
	return r, err
}

// Quote writes the actual upstream's exact decimal prices before the request.
// An upstream refusal may reroute the still-unsettled call to another deployment.
// A nil quote means the attempt is not admitted.
func Quote(ctx context.Context, tx pgx.Tx, space, sid, thread, call, request, dep string) (*ModelRates, error) {
	row := tx.QueryRow(ctx, `WITH rate AS (
	  SELECT jsonb_build_object('currency',price_currency,'input',price_input,'output',price_output,
	         'cache_read',price_cache_read,'cache_write',price_cache_write,'deployment',id,
	         'provider',provider_id,'model',upstream_model,'effective_at',updated_at) AS terms,
	         price_currency, num_nonnulls(price_input,price_output,price_cache_read,price_cache_write)=4 AS complete
	  FROM modelgateway.deployments WHERE id=$5
	), quoted AS (
	  INSERT INTO session_cost_entries(workspace_id,session_id,thread_id,kind,source_id,rates,gateway_request)
	  SELECT s.workspace_id,s.id,$3,'model',$4,r.terms,$6 FROM sessions s CROSS JOIN rate r
	  WHERE s.workspace_id=$1 AND s.id=$2 AND (s.budget_minor IS NULL OR (r.complete AND r.price_currency=s.billing_currency))
	  ON CONFLICT (session_id,kind,source_id) DO UPDATE SET rates=EXCLUDED.rates
	    WHERE NOT session_cost_entries.settled AND session_cost_entries.gateway_request=EXCLUDED.gateway_request RETURNING rates
 ) SELECT rates->>'currency', (rates->>'input')::numeric, (rates->>'output')::numeric,
          (rates->>'cache_write')::numeric, (rates->>'cache_read')::numeric FROM quoted`, space, sid, thread, call, dep, request)
	rates, err := ReadModelRates(row)
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &rates, nil
}

// FinishModel records the actual serving gateway's observation. An event
// fold can only settle an unquoted direct provider call: a protocol adapter
// may synthesize counts to make its caller's response schema valid.
func FinishModel(ctx context.Context, tx pgx.Tx, sid, thread, call string, u *domain.ModelUsage) error {
	return finishModel(ctx, tx, sid, thread, call, u, true)
}
func RecordBrainUsage(ctx context.Context, tx pgx.Tx, sid, thread, call string, u *domain.ModelUsage) error {
	return finishModel(ctx, tx, sid, thread, call, u, false)
}
func finishModel(ctx context.Context, tx pgx.Tx, sid, thread, call string, u *domain.ModelUsage, gateway bool) error {
	var q json.RawMessage
	if u != nil {
		q, _ = json.Marshal(struct {
			*domain.ModelUsage
			CacheCreation domain.CacheCreation `json:"cache_creation"`
			Incomplete    bool                 `json:"incomplete,omitempty"`
		}{u, u.CacheWrites(), u.Incomplete})
	}
	_, err := tx.Exec(ctx, `INSERT INTO session_cost_entries(workspace_id,session_id,thread_id,kind,source_id,rates,quantities,units,settled)
		SELECT workspace_id,id,$2,'model',$3,'{}',$4::jsonb,NULL,true FROM sessions WHERE id=$1
		ON CONFLICT (session_id,kind,source_id) DO UPDATE SET quantities=EXCLUDED.quantities,
		    units=token_cost_units(EXCLUDED.quantities,session_cost_entries.rates,(SELECT billing_currency FROM sessions WHERE id=$1)),settled=true
		    WHERE NOT session_cost_entries.settled AND ($5 OR session_cost_entries.gateway_request IS NULL)`, sid, thread, call, q, gateway)
	return err
}

func Thread(sid, thread string) string {
	if thread == "" {
		return domain.PrimaryThreadID(domain.ID(sid)).String()
	}
	return thread
}
