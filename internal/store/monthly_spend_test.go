package store_test

import (
	"errors"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/pgtest"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/store"
)

const beforeSpendMigration = "0086_sandbox_instances.sql"

func TestMonthlySpendUpgradeRetriesActiveWriter(t *testing.T) {
	// The receipt foreign key needs a lock after the ledger has already
	// been altered. A retry must start from the original schema.
	migrateBehindAHolder(t, beforeSpendMigration, "0087_gateway_monthly_spend.sql",
		`LOCK TABLE workspaces IN ROW EXCLUSIVE MODE`)
}

func TestMonthlySpendUpgradeAndUTC(t *testing.T) {
	ctx := t.Context()
	pool := rawPool(t, pgtest.FreshDB(t))
	if err := store.MigrateThrough(ctx, pool, beforeSpendMigration); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
 INSERT INTO modelgateway.usage(request_id,api_key_id,model,alias,deployment_id,credential_id,
   protocol,endpoint,status,cost,latency_us)
 VALUES ('old','key','model','alias','dep','cred','anthropic','messages',200,900,1)`); err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	// The constraint skips the existing ledger scan but still checks
	// every write, including updates to a pre-upgrade row.
	var invalid *pgconn.PgError
	if _, err := pool.Exec(ctx, `UPDATE modelgateway.usage SET cost_currency='cny' WHERE request_id='old'`); !errors.As(err, &invalid) || invalid.Code != "23514" || invalid.ConstraintName != "usage_cost_currency" {
		t.Fatalf("invalid currency after upgrade: %v", err)
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // local test data
	if _, err := tx.Exec(ctx, `
 SET LOCAL TIME ZONE 'Pacific/Kiritimati';
 INSERT INTO modelgateway.usage(request_id,api_key_id,model,alias,deployment_id,credential_id,
    protocol,endpoint,status,cost,latency_us,cost_currency,created_at)
 SELECT id,'key','model','alias','dep','cred','anthropic',ep,200,cost,1,currency,stamp::timestamptz
 FROM (VALUES
    ('before', 'messages', 0.00000001,'CNY','2026-12-31 23:59:59.999999+00'),
    ('after','messages',2.15,'CNY','2027-01-01 00:00+00'),
    ('foreign','messages',50,'USD','2027-01-01 00:00+00'),
    ('count','count_tokens',10,'CNY','2027-01-01 00:00+00'),
    ('legacy','messages',20,NULL,'2027-01-01 00:00+00')
 ) v(id,ep,cost,currency,stamp);
 DELETE FROM modelgateway.usage WHERE request_id<>'old'`); err != nil {
		t.Fatal(err)
	}
	var ok bool
	if err := tx.QueryRow(ctx, `SELECT
 (SELECT cost_currency IS NULL AND cost=900 FROM modelgateway.usage WHERE request_id='old')
 AND count(*)=2 AND bool_and(org_id='default' AND
  ((month_start='2026-12-01' AND cost_cny=0.00000001) OR
   (month_start='2027-01-01' AND cost_cny=2.15))) FROM modelgateway.monthly_spend`).Scan(&ok); err != nil || !ok {
		t.Fatalf("legacy or UTC settlement mismatch %v, %v", ok, err)
	}
}
