package store_test

import (
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/pgtest"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/store"
	"github.com/jackc/pgx/v5/pgxpool"
	"strings"
	"testing"
)

func TestWorkloadIdentityUpgrade(t *testing.T) {
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, pgtest.FreshDB(t))
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if err = store.MigrateThrough(ctx, pool, "0088_outcome_webhooks.sql"); err != nil {
		t.Fatal(err)
	}
	_, env := pgtest.NewSession(t, pool, "self_hosted")
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	// An older control plane has no rule ID when issuing a key.
	legacy := func(id string) {
		t.Helper()
		exec(`INSERT INTO environment_keys(id,key_hash,environment_id,name,expires_at)
 VALUES ($1,$1,$2,'manual',statement_timestamp()+interval '1 year')`, id, env)
	}
	legacy("before")
	// Cause a late DDL failure after ALTER TABLE on the existing keys.
	exec(`CREATE FUNCTION revoke_fleet_keys() RETURNS trigger LANGUAGE plpgsql AS $$
 BEGIN RETURN NULL; END $$`)
	const migration = "0089_workload_identity.sql"
	if err = store.MigrateThrough(ctx, pool, migration); err == nil || !strings.Contains(err.Error(), "revoke_fleet_keys") {
		t.Fatalf("expected name collision: %v", err)
	}
	var clean bool
	if err = pool.QueryRow(ctx, `SELECT to_regclass('federation_tokens') IS NULL
 AND NOT EXISTS (SELECT FROM pg_attribute WHERE attrelid='environment_keys'::regclass AND attname='federation_rule_id')
 AND (SELECT count(*) FROM schema_migrations)=88`).Scan(&clean); err != nil || !clean {
		t.Fatalf("upgrade failed to roll back: %v", err)
	}
	legacy("after_rollback")
	exec(`DROP FUNCTION revoke_fleet_keys()`)
	for range 2 {
		if err = store.MigrateThrough(ctx, pool, migration); err != nil {
			t.Fatal(err)
		}
	}
	legacy("after")
	exec(`UPDATE environments SET archived_at=statement_timestamp() WHERE id=$1`, env)
	var n int
	if err = pool.QueryRow(ctx, `SELECT count(*) FROM environment_keys WHERE environment_id=$1
 AND federation_rule_id IS NULL AND revoked_at IS NULL AND expires_at>clock_timestamp()`, env).Scan(&n); err != nil || n != 3 {
		t.Fatalf("manual keys after migration: %d, %v", n, err)
	}
}
