package store_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/pgtest"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/store"
)

func TestMain(m *testing.M) {
	os.Exit(pgtest.Main(m))
}

const (
	pgUniqueViolation     = "23505"
	pgCheckViolation      = "23514"
	pgForeignKeyViolation = "23503"
	pgNotNullViolation    = "23502"
)

// wantMigrations tracks the number of embedded migration files; bump it when
// a migration is added.
const wantMigrations = 92

func TestSessionNetworkingUpgrade(t *testing.T) {
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, pgtest.FreshDB(t))
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if err := store.MigrateThrough(ctx, pool, "0082_deployment_description.sql"); err != nil {
		t.Fatal(err)
	}
	seedSessionChain(t, pool)
	exec := func(q string) {
		t.Helper()
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	exec(`UPDATE environments SET config='{"type":"cloud","networking":{"type":"limited","allowed_hosts":["old.example"],"allow_package_managers":true}}'
          WHERE id='env_1'`)
	if err := store.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	exec(`UPDATE environments SET config='{"type":"cloud","networking":{"type":"unrestricted"}}' WHERE id='env_1'`)
	// An older writer names no snapshot column.
	exec(`INSERT INTO sessions(id, agent_id, agent_version, resolved_agent, environment_id)
          VALUES ('sesn_2','agent_1',1,'{}','env_1')`)
	exec(`UPDATE environments SET config='{"type":"cloud","packages":{"pip":["attrs"]},"networking":{"type":"limited","allowed_hosts":[]}}'
          WHERE id='env_1'`)
	if err := store.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	for sid, want := range map[string]string{
		"sesn_1": `{"type":"limited","allowed_hosts":["old.example"],"allow_package_managers":true}`,
		"sesn_2": `{"type":"unrestricted"}`,
	} {
		var ok bool
		if err := pool.QueryRow(ctx, `SELECT s.networking=$2::jsonb AND
            session_environment_config(e.config,s.networking)=jsonb_set(e.config,'{networking}',$2::jsonb)
            FROM sessions s JOIN environments e ON s.environment_id=e.id WHERE s.id=$1`, sid, want).Scan(&ok); err != nil || !ok {
			t.Errorf("%s: want networking %s and live packages, got match %v, err %v", sid, want, ok, err)
		}
	}
}

// An insert by a pre-upgrade API process has no networking column. Its
// trigger must see the winning edit, even when the insert started earlier.
func TestSessionNetworkingWaitsForEnvironmentEdit(t *testing.T) {
	ctx := t.Context()
	pool := pgtest.NewPool(t)
	seedSessionChain(t, pool)
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `UPDATE environments SET config='{"type":"cloud","networking":{"type":"limited"}}' WHERE id='env_1'`); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := pool.Exec(ctx, `INSERT INTO sessions(id,agent_id,agent_version,resolved_agent,environment_id)
            VALUES ('sesn_new','agent_1',1,'{}','env_1')`)
		done <- err
	}()
	awaitLockWaiters(t, pool, 1, done)
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	var got string
	if err := pool.QueryRow(ctx, `SELECT networking->>'type' FROM sessions WHERE id='sesn_new'`).Scan(&got); err != nil || got != "limited" {
		t.Fatalf("captured policy %q, err %v", got, err)
	}
}

func TestDeploymentDescriptionUpgrade(t *testing.T) {
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, pgtest.FreshDB(t))
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if err := store.MigrateThrough(ctx, pool, "0081_worker_dispatch.sql"); err != nil {
		t.Fatal(err)
	}
	seedSessionChain(t, pool)
	if _, err := pool.Exec(ctx, `INSERT INTO deployments(id,name,description,agent_id,agent_version,environment_id)
  VALUES ('depl_unset','one','','agent_1',1,'env_1'), ('depl_text','two','kept','agent_1',1,'env_1')`); err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]string{"depl_unset": "", "depl_text": "kept"} {
		var description string
		var empty bool
		if err := pool.QueryRow(ctx, `SELECT description,description_explicitly_empty FROM deployments WHERE id=$1`, id).Scan(&description, &empty); err != nil {
			t.Fatal(err)
		}
		if description != want || empty {
			t.Errorf("legacy %s: description %q, explicit empty %t", id, description, empty)
		}
	}
}

func TestSessionBudgetUpgradePreservesExistingSessions(t *testing.T) {
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, pgtest.FreshDB(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if err := store.MigrateThrough(ctx, pool, "0074_workspace_lifecycle.sql"); err != nil {
		t.Fatal(err)
	}
	seedSessionChain(t, pool)
	if _, err := pool.Exec(ctx, `UPDATE sessions SET usage='{"input_tokens":17}' WHERE id='sesn_1'`); err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	var cap *string
	var tokens int
	if err := pool.QueryRow(ctx, `SELECT budget_minor, (usage->>'input_tokens')::int FROM sessions WHERE id='sesn_1'`).Scan(&cap, &tokens); err != nil {
		t.Fatal(err)
	}
	if cap != nil || tokens != 17 {
		t.Fatalf("migrated cap = %v, tokens = %d", cap, tokens)
	}
}

func TestSessionCurrencyUpgradeKeepsDollarHistory(t *testing.T) {
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, pgtest.FreshDB(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if err := store.MigrateThrough(ctx, pool, "0076_session_settlement.sql"); err != nil {
		t.Fatal(err)
	}
	seedSessionChain(t, pool)
	if _, err := pool.Exec(ctx, `
		UPDATE sessions SET budget_usd_cents='1' WHERE id='sesn_1';
		INSERT INTO session_cost_entries(workspace_id,session_id,kind,source_id,rates,quantities,units,settled)
		    VALUES ('default','sesn_1','model','paid','{"currency":"USD","input":20,"output":100}',
		            '{"input_tokens":129,"output_tokens":512}',193608000,true);
		INSERT INTO deployments(id,name,agent_id,agent_version,environment_id,budget_usd_cents)
		    VALUES ('depl_1','legacy','agent_1',1,'env_1','3');
		INSERT INTO sessions(id,agent_id,agent_version,resolved_agent,environment_id)
		    VALUES ('sesn_unused','agent_1',1,'{}','env_1');
		INSERT INTO sessions(id,agent_id,agent_version,resolved_agent,environment_id)
		    SELECT id,'agent_1',1,'{}','env_1' FROM unnest(ARRAY['hist_cap','hist_open','hist_projection','hist_receipt','hist_thread']) AS id;
		UPDATE sessions SET budget_usd_cents='1' WHERE id='hist_cap';
		UPDATE sessions SET status='running',running_since=clock_timestamp() WHERE id='hist_open';
		UPDATE sessions SET usage='{"list_cost":{"currency":"USD","amount":"0"}}' WHERE id='hist_projection';
		INSERT INTO session_cost_entries(workspace_id,session_id,kind,source_id,rates,units,settled)
		    VALUES ('default','hist_receipt','web_search','search','{"usd_per_request":0.01}',36000000,true);
		INSERT INTO session_threads(id,session_id,agent_name,status,usage)
		    VALUES ('thread_history','hist_thread','archived agent','idle','{"list_cost":{"currency":"USD","amount":"3"}}');
		INSERT INTO modelgateway.session_tariffs(runtime_usd_per_hour,search_usd_per_request)
		    VALUES (1.8,0.01)`); err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	var historic []string
	if err := pool.QueryRow(ctx, `SELECT array_agg(id ORDER BY id) FROM sessions WHERE left(id,5)='hist_' AND billing_currency='USD'`).Scan(&historic); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(historic, []string{"hist_cap", "hist_open", "hist_projection", "hist_receipt", "hist_thread"}) {
		t.Fatalf("sessions retaining USD from a single historical observation: %v", historic)
	}
	var oldCurrency, cap, costCurrency, amount, templateCurrency, templateCap, unusedCurrency string
	var newTariffs, oldTariffs int
	err = pool.QueryRow(ctx, `SELECT s.billing_currency,s.budget_minor,
	        cost->>'currency',cost->>'amount',d.budget_currency,d.budget_minor,u.billing_currency,
	        (SELECT count(*) FROM modelgateway.session_tariffs WHERE currency='CNY'),
	        (SELECT count(*) FROM modelgateway.session_tariffs WHERE currency='USD' AND runtime_per_hour=1.8 AND search_per_request=0.01)
	    FROM sessions s CROSS JOIN deployments d CROSS JOIN sessions u
	    CROSS JOIN LATERAL (SELECT session_cost_usage(s.usage,s.id,'',NULL)->'list_cost' AS cost) money
	    WHERE s.id='sesn_1' AND d.id='depl_1' AND u.id='sesn_unused'`).
		Scan(&oldCurrency, &cap, &costCurrency, &amount, &templateCurrency, &templateCap, &unusedCurrency, &newTariffs, &oldTariffs)
	if err != nil || oldCurrency != "USD" || cap != "1" || costCurrency != "USD" || amount != "5" ||
		templateCurrency != "USD" || templateCap != "3" || unusedCurrency != "CNY" || newTariffs != 0 || oldTariffs != 1 {
		t.Fatalf("upgraded session %s %s, cost %s %s, template %s %s, unused %s, tariff counts %d/%d: %v",
			oldCurrency, cap, costCurrency, amount, templateCurrency, templateCap, unusedCurrency, newTariffs, oldTariffs, err)
	}
}

func open(t *testing.T, dsn string) *pgxpool.Pool {
	t.Helper()
	pool, err := store.Open(context.Background(), dsn)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// seedSessionChain inserts the minimal FK chain (agent -> version snapshot ->
// environment -> session) so tests can exercise child tables.
func seedSessionChain(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	ctx := context.Background()
	for _, q := range []string{
		`INSERT INTO agents (id, name, spec) VALUES ('agent_1', 'a', '{}')`,
		`INSERT INTO agent_versions (agent_id, version, name, spec) VALUES ('agent_1', 1, 'a', '{}')`,
		`INSERT INTO environments (id, name, kind, config) VALUES ('env_1', 'e', 'cloud', '{"type":"cloud"}')`,
		`INSERT INTO sessions (id, agent_id, agent_version, resolved_agent, environment_id)
		 VALUES ('sesn_1', 'agent_1', 1, '{}', 'env_1')`,
	} {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatalf("seed %q: %v", q, err)
		}
	}
}

func TestOpenMigratesFreshDatabase(t *testing.T) {
	pool := open(t, pgtest.FreshDB(t))
	ctx := context.Background()

	rows, err := pool.Query(ctx,
		`SELECT table_name FROM information_schema.tables WHERE table_schema = 'public'`)
	if err != nil {
		t.Fatalf("query tables: %v", err)
	}
	var tables []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatalf("scan: %v", err)
		}
		tables = append(tables, name)
	}
	for _, want := range []string{
		"schema_migrations", "agents", "agent_versions", "environments",
		"sessions", "events", "work_items", "api_keys", "environment_keys",
		"skills", "skill_versions", "files", "vaults", "vault_credentials",
		"session_gate_tokens", "principals", "mcp_catalogs", "session_threads",
		"session_package_images",
		"session_package_image_intents",
	} {
		if !slices.Contains(tables, want) {
			t.Errorf("table %q missing after migration; have %v", want, tables)
		}
	}

	var applied int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM schema_migrations`).Scan(&applied); err != nil {
		t.Fatalf("count migrations: %v", err)
	}
	if applied != wantMigrations {
		t.Errorf("schema_migrations rows = %d, want %d", applied, wantMigrations)
	}
}

// A wall-clock column would round-trip the DST fall-back's two instants
// without colliding, so internal/api's behavioral two-rows assertion cannot
// pin the DDL alone — only the catalog type can (plan 37 §7).
func TestDeploymentRunScheduledAtIsTimestamptz(t *testing.T) {
	pool := open(t, pgtest.FreshDB(t))
	var typ string
	if err := pool.QueryRow(context.Background(), `
		SELECT data_type FROM information_schema.columns
		 WHERE table_name = 'deployment_runs' AND column_name = 'scheduled_at'`).Scan(&typ); err != nil {
		t.Fatal(err)
	}
	if typ != "timestamp with time zone" {
		t.Fatalf("deployment_runs.scheduled_at is %q, want timestamp with time zone", typ)
	}
}

// A run keeps the id of the session it created after that session is deleted,
// as the reference's run does (#663). Asserted by behavior rather than by
// reading pg_constraint, because every foreign key shape fails it differently:
// SET NULL rewrites the id, CASCADE deletes the run, and NO ACTION refuses the
// session delete outright.
func TestDeploymentRunKeepsItsSessionIDPastTheSession(t *testing.T) {
	pool := open(t, pgtest.FreshDB(t))
	ctx := context.Background()
	seedSessionChain(t, pool)
	for _, q := range []string{
		`INSERT INTO deployments (id, name, agent_id, agent_version, environment_id)
		 VALUES ('depl_1', 'd', 'agent_1', 1, 'env_1')`,
		`INSERT INTO deployment_runs (id, deployment_id, trigger_type, agent_id, agent_version, session_id, succeeded_at)
		 VALUES ('drun_1', 'depl_1', 'manual', 'agent_1', 1, 'sesn_1', now())`,
		`DELETE FROM sessions WHERE id = 'sesn_1'`,
	} {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatalf("%q: %v", q, err)
		}
	}
	var sessionID *string
	if err := pool.QueryRow(ctx,
		`SELECT session_id FROM deployment_runs WHERE id = 'drun_1'`).Scan(&sessionID); err != nil {
		t.Fatalf("read the run back: %v", err)
	}
	if sessionID == nil || *sessionID != "sesn_1" {
		t.Errorf("session_id = %v after its session was deleted, want sesn_1 kept verbatim", sessionID)
	}
}

func TestMigrateIsIdempotent(t *testing.T) {
	pool := open(t, pgtest.FreshDB(t))
	ctx := context.Background()

	if err := store.Migrate(ctx, pool); err != nil {
		t.Fatalf("second Migrate: %v", err)
	}
	var applied int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM schema_migrations`).Scan(&applied); err != nil {
		t.Fatalf("count migrations: %v", err)
	}
	if applied != wantMigrations {
		t.Errorf("schema_migrations rows after re-run = %d, want %d", applied, wantMigrations)
	}
}

// TestMigrateNamesTheDatabaseItChanges: every binary migrates whatever database
// it connects to, so one pointed at the wrong Postgres upgrades it without a
// word — which is how a second compose stack, resolving `postgres` to a running
// stack's container, once migrated that stack's database (#438). Applying
// anything must therefore name the database first, and each version as it lands.
// The connection's password must not ride along into the log.
func TestMigrateNamesTheDatabaseItChanges(t *testing.T) {
	dsn := pgtest.FreshDB(t)
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("parse dsn: %v", err)
	}

	var buf bytes.Buffer
	prev := slog.Default()
	// The stdlib-log save/restore is not optional, for the reason
	// internal/api's captureWarnings documents: slog.SetDefault reroutes the
	// standard log package too, and restoring only slog.Default() leaves it
	// pointing at this finished test's buffer.
	prevOut, prevFlags := log.Writer(), log.Flags()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	defer func() {
		slog.SetDefault(prev)
		log.SetOutput(prevOut)
		log.SetFlags(prevFlags)
	}()

	pool := open(t, dsn)
	logged := buf.String()
	// The configured host is what could not tell two stacks apart, so the log
	// has to carry the address that actually answered beside it.
	for _, want := range []string{
		"database=" + cfg.ConnConfig.Database,
		"server_addr=",
		"server_port=",
		"configured_host=" + cfg.ConnConfig.Host,
	} {
		if !strings.Contains(logged, want) {
			t.Errorf("migration log does not carry %q: %q", want, logged)
		}
	}
	// Every version, not just the first: the incident was a pair of migrations
	// in the twenties, and a log that named only the earliest would have shown
	// nothing about it.
	if got := strings.Count(logged, "store: applying migration"); got != wantMigrations {
		t.Errorf("migration log names %d versions, want %d: %q", got, wantMigrations, logged)
	}
	// Exactly one identity line, however many versions follow it — the guard
	// that announces once is the whole point, and a run that repeated it per
	// migration would satisfy every assertion above.
	if got := strings.Count(logged, "store: migrating database"); got != 1 {
		t.Errorf("migration log identifies the database %d times, want once: %q", got, logged)
	}
	// The address that answered is the half the configured one could not supply:
	// under pgtest the client dials 127.0.0.1 and the server reports its own
	// container address, so a line repeating the configured host in both fields
	// would be back to naming something that cannot tell two stacks apart.
	if strings.Contains(logged, "server_addr="+cfg.ConnConfig.Host+" ") {
		t.Errorf("server_addr merely repeats the configured host: %q", logged)
	}
	// The password rides in the DSN, so the ways it escapes are a whole
	// connection string reaching the log, or a password field logged beside the
	// rest. (Testing for the value itself is no test here: pgtest's is `test`,
	// a substring of the database name it would be checked against.)
	for _, forbidden := range []string{"://", "assword"} {
		if strings.Contains(logged, forbidden) {
			t.Errorf("migration log carries %q, not just the connection's public parts: %q", forbidden, logged)
		}
	}

	// The common case is a process finding nothing to do, and it must stay
	// silent — a line every binary prints on every restart is one nobody reads.
	buf.Reset()
	if err := store.Migrate(context.Background(), pool); err != nil {
		t.Fatalf("second Migrate: %v", err)
	}
	// Named messages rather than an empty buffer: this handler is process-wide,
	// so asserting total silence would one day fail on somebody else's line and
	// blame migrations for it.
	for _, quiet := range []string{"store: migrating database", "store: applying migration"} {
		if strings.Contains(buf.String(), quiet) {
			t.Errorf("a migration run with nothing to apply logged %q: %q", quiet, buf.String())
		}
	}
}

func TestConcurrentMigratorsDoNotConflict(t *testing.T) {
	// Several binaries (controlplane, brain, executor) may Open the same
	// database at startup simultaneously; the advisory lock must serialize
	// them onto one successful migration run.
	dsn := pgtest.FreshDB(t)
	const n = 4
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			pool, err := store.Open(context.Background(), dsn)
			if err == nil {
				pool.Close()
			}
			errs[i] = err
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Errorf("concurrent Open %d: %v", i, err)
		}
	}
}

func TestEventSeqUniquePerSession(t *testing.T) {
	pool := open(t, pgtest.FreshDB(t))
	ctx := context.Background()
	seedSessionChain(t, pool)

	insert := `INSERT INTO events (id, session_id, seq, type, payload)
	           VALUES ($1, 'sesn_1', $2, 'user.message', '{}')`
	if _, err := pool.Exec(ctx, insert, "sevt_1", 1); err != nil {
		t.Fatalf("first event: %v", err)
	}
	_, err := pool.Exec(ctx, insert, "sevt_2", 1)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != pgUniqueViolation {
		t.Errorf("duplicate (session_id, seq) => %v, want unique violation %s", err, pgUniqueViolation)
	}
	// The same seq in a different session must be fine.
	if _, err := pool.Exec(ctx,
		`INSERT INTO sessions (id, agent_id, agent_version, resolved_agent, environment_id)
		 VALUES ('sesn_2', 'agent_1', 1, '{}', 'env_1')`); err != nil {
		t.Fatalf("second session: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO events (id, session_id, seq, type, payload)
	                             VALUES ('sevt_3', 'sesn_2', 1, 'user.message', '{}')`); err != nil {
		t.Errorf("same seq in another session: %v", err)
	}
}

func TestEnumCheckConstraints(t *testing.T) {
	pool := open(t, pgtest.FreshDB(t))
	ctx := context.Background()
	seedSessionChain(t, pool)

	cases := []struct {
		name string
		q    string
	}{
		{"session status", `INSERT INTO sessions (id, agent_id, agent_version, resolved_agent, environment_id, status)
		                    VALUES ('sesn_bad', 'agent_1', 1, '{}', 'env_1', 'paused')`},
		{"environment kind", `INSERT INTO environments (id, name, kind, config) VALUES ('env_bad', 'e', 'hybrid', '{"type":"hybrid"}')`},
		{"environment kind/config disagreement", `INSERT INTO environments (id, name, kind, config)
		                                          VALUES ('env_bad2', 'e', 'self_hosted', '{"type":"cloud"}')`},
		{"environment config missing type", `INSERT INTO environments (id, name, kind, config)
		                                     VALUES ('env_bad3', 'e', 'cloud', '{}')`},
		{"work kind", `INSERT INTO work_items (id, environment_id, session_id, kind)
		               VALUES ('work_bad', 'env_1', 'sesn_1', 'shell_exec')`},
		{"work state", `INSERT INTO work_items (id, environment_id, session_id, kind, state)
		                VALUES ('work_bad2', 'env_1', 'sesn_1', 'tool_exec', 'running')`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := pool.Exec(ctx, tc.q)
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) || pgErr.Code != pgCheckViolation {
				t.Errorf("invalid %s => %v, want check violation %s", tc.name, err, pgCheckViolation)
			}
		})
	}

	// Every legitimate enum value must be accepted — a typo in a CHECK list
	// for a value the suite never inserts would otherwise ship green.
	var valid []string
	for i, status := range []string{"idle", "running", "rescheduling", "terminated"} {
		valid = append(valid, fmt.Sprintf(
			`INSERT INTO sessions (id, agent_id, agent_version, resolved_agent, environment_id, status)
			 VALUES ('sesn_s%d', 'agent_1', 1, '{}', 'env_1', '%s')`, i, status))
	}
	// Distinct sessions per live state: only one queued/starting/active item
	// may exist per (session, kind) since 0003_work_dedup.
	for i, state := range []string{"queued", "starting", "active", "stopping", "stopped"} {
		valid = append(valid, fmt.Sprintf(
			`INSERT INTO work_items (id, environment_id, session_id, kind, state)
			 VALUES ('work_s%d', 'env_1', 'sesn_s%d', 'tool_exec', '%s')`, i, i%4, state))
	}
	valid = append(valid,
		`INSERT INTO work_items (id, environment_id, session_id, kind) VALUES ('work_mt', 'env_1', 'sesn_1', 'model_turn')`,
		`INSERT INTO work_items (id, environment_id, session_id, kind) VALUES ('work_oh', 'env_1', 'sesn_1', 'outputs_harvest')`,
		`INSERT INTO environments (id, name, kind, config) VALUES ('env_sh', 'e2', 'self_hosted', '{"type":"self_hosted"}')`,
	)
	for _, q := range valid {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Errorf("valid insert rejected: %q: %v", q, err)
		}
	}
}

// TestFileScopePairAgrees pins 0036's constraint: a files row carries both
// scope columns or neither. Before it either could stand alone, and scope_id
// alone was the damaging shape — the argument for why is the migration's, and
// is not repeated here (#659). No writer could produce such a row; the schema
// simply allowed it.
func TestFileScopePairAgrees(t *testing.T) {
	pool := open(t, pgtest.FreshDB(t))
	ctx := context.Background()

	half := []struct {
		name string
		q    string
	}{
		{"scope_id without scope_type", `INSERT INTO files (id, filename, mime_type, size_bytes, scope_id)
		                                 VALUES ('file_h1', 'a.txt', 'text/plain', 1, 'sesn_1')`},
		{"scope_type without scope_id", `INSERT INTO files (id, filename, mime_type, size_bytes, scope_type)
		                                 VALUES ('file_h2', 'b.txt', 'text/plain', 1, 'session')`},
	}
	for _, tc := range half {
		t.Run(tc.name, func(t *testing.T) {
			_, err := pool.Exec(ctx, tc.q)
			var pgErr *pgconn.PgError
			// The constraint by name, not just the SQLSTATE class: any future
			// CHECK on this table would satisfy the code alone, and then this
			// test would keep passing with the pairing invariant gone.
			if !errors.As(err, &pgErr) || pgErr.Code != pgCheckViolation || pgErr.ConstraintName != "files_scope_pair_agrees" {
				t.Errorf("half-set pair (%s) => %v, want %s from files_scope_pair_agrees", tc.name, err, pgCheckViolation)
			}
		})
	}

	// Both shapes a writer actually produces must still go in. A constraint
	// that rejected the harvest's rows would fail loudly at runtime rather
	// than here, and one that rejected plain uploads would break every upload.
	for _, q := range []string{
		`INSERT INTO files (id, filename, mime_type, size_bytes) VALUES ('file_u1', 'up.txt', 'text/plain', 1)`,
		`INSERT INTO files (id, filename, mime_type, size_bytes, scope_type, scope_id)
		 VALUES ('file_s1', 'out.txt', 'text/plain', 1, 'session', 'sesn_1')`,
	} {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Errorf("valid insert rejected: %q: %v", q, err)
		}
	}
}

// TestFileScopePairValidatesExistingRows pins what a fresh database cannot show:
// 0036 refuses to apply over a row that already violates it. A CHECK landed
// NOT VALID still rejects new inserts, so TestFileScopePairAgrees would pass
// just the same if the migration stopped validating history — and validating it
// is the whole of that migration's argument for the lock it takes (#659).
func TestFileScopePairValidatesExistingRows(t *testing.T) {
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, pgtest.FreshDB(t))
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if err := store.MigrateThrough(ctx, pool, "0035_deployments_agent_live_idx.sql"); err != nil {
		t.Fatalf("migrate through 0035: %v", err)
	}
	// Writable only under the schema before 0036, which is the point.
	if _, err := pool.Exec(ctx,
		`INSERT INTO files (id, filename, mime_type, size_bytes, scope_id)
		 VALUES ('file_legacy', 'a.txt', 'text/plain', 1, 'sesn_1')`); err != nil {
		t.Fatalf("seed a half-set row under 0035: %v", err)
	}
	err = store.Migrate(ctx, pool)
	if err == nil {
		t.Fatal("0036 applied over a violating row, want it to refuse")
	}
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != pgCheckViolation {
		t.Errorf("migrate over a violating row => %v, want check violation %s", err, pgCheckViolation)
	}
	// All or nothing: the failed transaction must leave 0036 unrecorded.
	var applied int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM schema_migrations WHERE version = '0036_files_scope_pair.sql'`).Scan(&applied); err != nil {
		t.Fatalf("read schema_migrations: %v", err)
	}
	if applied != 0 {
		t.Errorf("0036 recorded as applied after it failed")
	}
	// ...and once the row it refuses is gone, it applies.
	if _, err := pool.Exec(ctx, `DELETE FROM files WHERE id = 'file_legacy'`); err != nil {
		t.Fatalf("remove the violating row: %v", err)
	}
	if err := store.Migrate(ctx, pool); err != nil {
		t.Errorf("0036 over clean data: %v", err)
	}
}

// TestFilesExpiresAtNoBackfill pins 0037's one claim that a fresh database
// cannot show: a row that predates it reads as "never expires" rather than
// being given an instant. The API suite only ever reads rows it just created,
// so a later migration adding a DEFAULT or a backfill to this column would
// expire every legacy upload with nothing to catch it (#655).
func TestFilesExpiresAtNoBackfill(t *testing.T) {
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, pgtest.FreshDB(t))
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if err := store.MigrateThrough(ctx, pool, "0036_files_scope_pair.sql"); err != nil {
		t.Fatalf("migrate through 0036: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO files (id, filename, mime_type, size_bytes)
		 VALUES ('file_legacy', 'a.txt', 'text/plain', 1)`); err != nil {
		t.Fatalf("seed a row under 0036: %v", err)
	}
	if err := store.Migrate(ctx, pool); err != nil {
		t.Fatalf("apply 0037: %v", err)
	}
	var expiresAt *time.Time
	if err := pool.QueryRow(ctx,
		`SELECT expires_at FROM files WHERE id = 'file_legacy'`).Scan(&expiresAt); err != nil {
		t.Fatalf("read expires_at: %v", err)
	}
	if expiresAt != nil {
		t.Errorf("a pre-0037 row got expires_at = %v, want null (no backfill, no default)", *expiresAt)
	}
	// And a fresh insert that names no expiry gets none either — the column
	// carries no DEFAULT.
	if _, err := pool.Exec(ctx,
		`INSERT INTO files (id, filename, mime_type, size_bytes)
		 VALUES ('file_fresh', 'b.txt', 'text/plain', 1)`); err != nil {
		t.Fatalf("insert under 0037: %v", err)
	}
	if err := pool.QueryRow(ctx,
		`SELECT expires_at FROM files WHERE id = 'file_fresh'`).Scan(&expiresAt); err != nil {
		t.Fatalf("read expires_at: %v", err)
	}
	if expiresAt != nil {
		t.Errorf("a fresh row with no expiry got %v, want null", *expiresAt)
	}
}

// TestHarvestedFilePathUniquePerScope pins the snapshot key the deliverables
// harvest relies on (0017): one files row per (scope_id, filename), so a
// re-harvest replaces per path instead of accumulating. The index is partial —
// plain uploads carry no scope and stay free to repeat a name.
func TestHarvestedFilePathUniquePerScope(t *testing.T) {
	pool := open(t, pgtest.FreshDB(t))
	ctx := context.Background()

	insert := `INSERT INTO files (id, filename, mime_type, size_bytes, downloadable, scope_type, scope_id)
	           VALUES ($1, $2, 'text/plain', 1, true, 'session', $3)`
	if _, err := pool.Exec(ctx, insert, "file_1", "reports/dcf.md", "sesn_1"); err != nil {
		t.Fatalf("first scoped row: %v", err)
	}
	_, err := pool.Exec(ctx, insert, "file_2", "reports/dcf.md", "sesn_1")
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != pgUniqueViolation {
		t.Errorf("duplicate (scope_id, filename) => %v, want unique violation %s", err, pgUniqueViolation)
	}
	// The same path under another session's scope is fine.
	if _, err := pool.Exec(ctx, insert, "file_3", "reports/dcf.md", "sesn_2"); err != nil {
		t.Errorf("same path in another scope: %v", err)
	}
	// Unscoped uploads may repeat a filename freely.
	upload := `INSERT INTO files (id, filename, mime_type, size_bytes) VALUES ($1, 'dup.txt', 'text/plain', 1)`
	for _, id := range []string{"file_u1", "file_u2"} {
		if _, err := pool.Exec(ctx, upload, id); err != nil {
			t.Errorf("unscoped duplicate filename rejected: %v", err)
		}
	}
}

func TestEnvironmentConfigIsRequired(t *testing.T) {
	pool := open(t, pgtest.FreshDB(t))
	// The wire's environment config union always carries a type; a row
	// without a config cannot round-trip, so the column has no default.
	_, err := pool.Exec(context.Background(),
		`INSERT INTO environments (id, name, kind) VALUES ('env_nc', 'e', 'cloud')`)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != pgNotNullViolation {
		t.Errorf("environment without config => %v, want not-null violation %s", err, pgNotNullViolation)
	}
}

func TestSessionRequiresAgentVersionSnapshot(t *testing.T) {
	pool := open(t, pgtest.FreshDB(t))
	ctx := context.Background()
	seedSessionChain(t, pool)

	// (agent_id, agent_version) must point at a real immutable snapshot;
	// a dangling version would silently lose the audit trail.
	_, err := pool.Exec(ctx,
		`INSERT INTO sessions (id, agent_id, agent_version, resolved_agent, environment_id)
		 VALUES ('sesn_dangling', 'agent_1', 2, '{}', 'env_1')`)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != pgForeignKeyViolation {
		t.Errorf("session with dangling agent_version => %v, want FK violation %s", err, pgForeignKeyViolation)
	}
}

func TestWireRequiredTextColumnsNeverNull(t *testing.T) {
	pool := open(t, pgtest.FreshDB(t))
	ctx := context.Background()
	seedSessionChain(t, pool)

	// session.title and environment.description are required plain strings
	// on the wire and non-pointer strings in the domain; rows created
	// without them must read back as '', never NULL.
	var title, description string
	if err := pool.QueryRow(ctx, `SELECT title FROM sessions WHERE id = 'sesn_1'`).Scan(&title); err != nil {
		t.Errorf("scan sessions.title into string: %v", err)
	}
	if err := pool.QueryRow(ctx, `SELECT description FROM environments WHERE id = 'env_1'`).Scan(&description); err != nil {
		t.Errorf("scan environments.description into string: %v", err)
	}
}

func TestWorkItemsSessionIndexExists(t *testing.T) {
	pool := open(t, pgtest.FreshDB(t))
	// work_items.session_id cascades on session delete; without an index
	// every session delete seq-scans the queue.
	var exists bool
	if err := pool.QueryRow(context.Background(),
		`SELECT EXISTS (SELECT 1 FROM pg_indexes WHERE tablename = 'work_items' AND indexdef LIKE '%(session_id)%')`).Scan(&exists); err != nil {
		t.Fatalf("query pg_indexes: %v", err)
	}
	if !exists {
		t.Errorf("no index on work_items(session_id)")
	}
}

// TestEnvironmentKeysEnvironmentIndexExists: environment_keys.environment_id
// cascades on environment delete and filters every per-environment key listing.
// 0001 created no index for it and 0013's partial unique index had been serving
// both; 0021 dropped that one, so its plain replacement is load-bearing rather
// than incidental — without this pin a later migration could drop it silently.
//
// It matches on the index's NAME, not on `indexdef LIKE '%(environment_id)%'`.
// The dropped environment_keys_one_live satisfied that pattern too
// (`… USING btree (environment_id) WHERE (revoked_at IS NULL)`), so a database
// where 0021 created nothing and dropped nothing still passed it — the one state
// this pin exists to catch.
//
// The name alone is not enough either, so the shape is read out of the catalog
// rather than pattern-matched out of pg_get_indexdef, and every clause below
// names a way the pin would otherwise pass over an index that breaks something:
//
//   - `indisunique = false` — a plain UNIQUE index on (environment_id) is not
//     partial and carries the right name and column, yet admits one row per
//     environment at all, live or revoked. That is stricter than the constraint
//     0021 retired and would make per-host keys impossible.
//   - `indpred IS NULL` — a **partial** index is the subtler variant. It imposes
//     no cardinality limit of its own (that took 0013's UNIQUE), so nothing
//     would break at insert time; it simply fails to cover the rows it excludes.
//     One carrying `WHERE revoked_at IS NULL` serves the live-key listing but
//     not the cascade, so deleting an environment would still scan its revoked
//     history — the load this index is here to carry.
//   - `indisvalid AND indisready` — a `CREATE INDEX CONCURRENTLY` that fails
//     partway leaves a catalog row with the right name, columns and predicate
//     that the planner will not use. An unusable index is the no-index case
//     wearing the right label.
//   - `indnatts = 1 AND indnkeyatts = 1`, and indkey[0] resolved through
//     pg_attribute — exactly one column, a real column rather than an expression
//     (an expression has attnum 0 and matches nothing), and that column is
//     environment_id. This is what rejects `(name) INCLUDE (environment_id)`,
//     where environment_id is payload the cascade cannot seek on.
//   - `indrelid = to_regclass('environment_keys')` resolves the table through
//     search_path, so a same-named table in another schema cannot stand in.
//
// The list is not exhaustive, and does not try to be. `USING hash
// (environment_id)` satisfies every clause above and is accepted on purpose: a
// hash index still serves the equality seeks this index exists for. What the
// clauses enumerate is the shapes that carry the right name while failing the
// job, not every shape the DDL could take.
func TestEnvironmentKeysEnvironmentIndexExists(t *testing.T) {
	pool := open(t, pgtest.FreshDB(t))
	var exists bool
	if err := pool.QueryRow(context.Background(),
		`SELECT EXISTS (
		   SELECT 1 FROM pg_index i
		     JOIN pg_class c ON c.oid = i.indexrelid
		    WHERE i.indrelid = to_regclass('environment_keys')
		      AND c.relname = 'environment_keys_environment_idx'
		      AND i.indisunique = false
		      AND i.indisvalid AND i.indisready
		      AND i.indpred IS NULL
		      AND i.indnatts = 1
		      AND i.indnkeyatts = 1
		      AND i.indkey[0] = (SELECT a.attnum FROM pg_attribute a
		                          WHERE a.attrelid = i.indrelid AND a.attname = 'environment_id'))`).Scan(&exists); err != nil {
		t.Fatalf("query pg_index: %v", err)
	}
	if !exists {
		t.Errorf("no valid, non-unique, single-column environment_keys_environment_idx on environment_keys(environment_id)")
	}
	// And the invariant it replaced is gone: several live keys per environment is
	// the model now, so a database still carrying 0013's partial unique index
	// would reject the second host's key at insert time.
	var oneLive bool
	if err := pool.QueryRow(context.Background(),
		`SELECT EXISTS (SELECT 1 FROM pg_indexes
		    WHERE tablename = 'environment_keys' AND indexname = 'environment_keys_one_live')`).Scan(&oneLive); err != nil {
		t.Fatalf("query pg_indexes: %v", err)
	}
	if oneLive {
		t.Errorf("environment_keys_one_live survived 0021; per-host keys cannot exist under it")
	}
}

// TestDeploymentsAgentLiveIndexExists: the agent-archive refusal reads
// `agent_id = $1 AND archived_at IS NULL ORDER BY created_at, id`, and 0035
// exists so that one index carries the seek, the predicate and the ordering
// together (#523). Read out of the catalog rather than pattern-matched, for the
// reason the environment_keys pin above argues at length; the clauses here name
// the ways an index could carry this name and still leave the sort in place:
//
//   - `indpred IS NOT NULL` and the predicate itself — a non-partial index over
//     the same three columns serves the query, but every archived deployment of
//     the agent is then in it, which is the history this one exists to skip. A
//     different predicate is the subtler miss: `WHERE archived_at IS NOT NULL`
//     is the exact complement and covers none of the rows read here.
//   - `indnkeyatts = 3` with the three resolved **in order** — agent_id must
//     lead or there is no seek, and created_at then id must follow it or the
//     sort survives, which is the whole finding.
//   - `indisvalid AND indisready` — a half-built index wears the right name and
//     the planner will not use it.
//   - `am = btree` — ordering is half the job here, and a hash index cannot
//     serve any of it. (The environment_keys pin accepts one on purpose; it
//     exists for equality seeks alone.)
//   - `indoption` in (0, 3) on the two **ordering** columns — direction, where
//     "a btree reads backwards as happily" stops holding. `(agent_id,
//     created_at DESC, id)` passes every other clause and the planner emits an
//     Incremental Sort: `created_at` presorted on the backward scan, `id`
//     re-sorted within its ties. Uniformity is not the rule either, because
//     indoption packs two bits — DESC (1) and NULLS FIRST (2) — and a uniform 1
//     or a uniform 2 sorts just as surely. Only 0 (ASC NULLS LAST) and 3 (DESC
//     NULLS FIRST) match this ORDER BY's own null placement, forwards and
//     backwards. That all three columns are NOT NULL does not make the null bit
//     moot, which is worth stating because it reads as though it should: the
//     planner compares pathkeys rather than reasoning from the constraint, and
//     an ASC NULLS FIRST spelling was measured leaving the sort in place.
//   - `indclass` and `indcollation` per column — the same hole spelled two more
//     ways. `text_pattern_ops` on the two text columns, or a `COLLATE "C"` on
//     `id`, orders rows differently from the query's default, so the index is
//     usable and the sort survives anyway.
//
// `agent_id` is exempted from the direction clause, and an INCLUDE payload from
// the column count, because neither can cost this query its ordering: the
// leading column is pinned to one value by the WHERE, and payload is not sorted
// on either way. Both were built and measured sort-free rather than reasoned
// about. Every other shape named above was built too, and each passed the clause
// list as it stood before it.
func TestDeploymentsAgentLiveIndexExists(t *testing.T) {
	pool := open(t, pgtest.FreshDB(t))
	var exists bool
	if err := pool.QueryRow(context.Background(),
		`SELECT EXISTS (
		   SELECT 1 FROM pg_index i
		     JOIN pg_class c ON c.oid = i.indexrelid
		    WHERE i.indrelid = to_regclass('deployments')
		      AND c.relname = 'deployments_agent_live_idx'
		      AND c.relam = (SELECT oid FROM pg_am WHERE amname = 'btree')
		      AND i.indisvalid AND i.indisready
		      AND i.indnkeyatts = 3
		      AND pg_get_expr(i.indpred, i.indrelid) = '(archived_at IS NULL)'
		      AND (SELECT bool_and(ok) FROM (
		             SELECT i.indkey[k] = a.attnum
		                AND (k = 0 OR i.indoption[k] IN (0, 3))
		                AND i.indclass[k] = t.opcdefault
		                AND i.indcollation[k] = a.attcollation AS ok
		               FROM unnest(ARRAY['agent_id', 'created_at', 'id']) WITH ORDINALITY AS want(name, ord)
		               JOIN pg_attribute a
		                 ON a.attrelid = i.indrelid AND a.attname = want.name
		               CROSS JOIN LATERAL (SELECT opc.oid AS opcdefault FROM pg_opclass opc
		                                    WHERE opc.opcmethod = c.relam AND opc.opcintype = a.atttypid
		                                      AND opc.opcdefault) t,
		                    LATERAL (SELECT (want.ord - 1)::int AS k) pos) chk)
		   )`).Scan(&exists); err != nil {
		t.Fatalf("query pg_index: %v", err)
	}
	if !exists {
		var got string
		if err := pool.QueryRow(context.Background(),
			`SELECT COALESCE((SELECT format('am=%s natts=%s/%s pred=%L opts=%s def=%s',
			     (SELECT amname FROM pg_am WHERE oid = c.relam), i.indnatts, i.indnkeyatts,
			     pg_get_expr(i.indpred, i.indrelid), i.indoption::text,
			     pg_get_indexdef(i.indexrelid))
			   FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid
			  WHERE i.indrelid = to_regclass('deployments')
			    AND c.relname = 'deployments_agent_live_idx'), 'no index of that name')`).Scan(&got); err != nil {
			got = "and reading it back failed: " + err.Error()
		}
		t.Errorf("deployments_agent_live_idx does not serve "+
			"(agent_id, created_at, id) WHERE archived_at IS NULL as this query orders it; found: %s", got)
	}
	// 0031's plain index stays, for the one caller the partial index cannot
	// serve: GET /v1/deployments?agent_id=<id>&include_archived=true drops the
	// archived_at predicate, and a partial index cannot answer a query over the
	// rows it excludes. The default listing keeps the predicate and is served by
	// the index above.
	//
	// Asserted with the same rigour rather than by name, which would be a check
	// only good for absence: a later migration could drop this one and give the
	// name to an index on another column, or leave a failed build's catalog row
	// behind, and the listing would fall to a sequential scan under a green test.
	// Not asserted: partial-ness beyond "there is no predicate", since any
	// predicate at all excludes rows this caller reads.
	var plain bool
	if err := pool.QueryRow(context.Background(),
		`SELECT EXISTS (
		   SELECT 1 FROM pg_index i
		     JOIN pg_class c ON c.oid = i.indexrelid
		    WHERE i.indrelid = to_regclass('deployments')
		      AND c.relname = 'deployments_agent_idx'
		      AND c.relam = (SELECT oid FROM pg_am WHERE amname = 'btree')
		      AND i.indisvalid AND i.indisready
		      AND i.indpred IS NULL
		      AND i.indkey[0] = (SELECT a.attnum FROM pg_attribute a
		                          WHERE a.attrelid = i.indrelid AND a.attname = 'agent_id'))`).Scan(&plain); err != nil {
		t.Fatalf("query pg_index: %v", err)
	}
	if !plain {
		t.Errorf("no valid non-partial btree leading on deployments(agent_id); " +
			"the agent-filtered include_archived listing has nothing to seek on")
	}
}

func TestAgentVersionCursorIndex(t *testing.T) {
	ctx := t.Context()
	pool := open(t, pgtest.FreshDB(t))
	// Use full-length Agent IDs and nontrivial specs. On tiny rows the
	// planner can prefer the primary key and filter after fetching specs.
	// The first page returns version 3000. Only 3 and 1 remain eligible.
	if _, err := pool.Exec(ctx, `
		WITH owners AS (
			INSERT INTO agents (id, name, spec, version)
			SELECT 'agent_' || lpad(i::text, 24, '0'), i::text,
			       jsonb_build_object('model', 'm1', 'system', repeat('x', 1024)), 4000
			FROM generate_series(1, 2) i
			RETURNING id, name, spec, version
		)
		INSERT INTO agent_versions (agent_id, version, name, spec, created_at)
		SELECT id, n, name, spec,
		       CASE WHEN name = '2' OR n IN (1, 3, 3000)
		            THEN '2025-01-01'::timestamptz ELSE '2025-01-03'::timestamptz END
		FROM owners CROSS JOIN generate_series(1, version) n
		ORDER BY n, id;
		ANALYZE agent_versions`); err != nil {
		t.Fatal(err)
	}

	// listAgentVersions uses a time bound alone on transfer and both
	// bounds on subsequent pages. Check that the index rejects snapshots
	// before fetching their specs and preserves the requested order.
	for _, continuation := range []string{"", " AND version < 3000"} {
		var plan string
		err := pool.QueryRow(ctx, `EXPLAIN (FORMAT JSON)
			SELECT version, name, spec, created_at FROM agent_versions
			WHERE agent_id = 'agent_000000000000000000000001' AND created_at < '2025-01-02'`+
			continuation+` ORDER BY version DESC LIMIT 2`).Scan(&plan)
		if err != nil {
			t.Fatal(err)
		}
		var indexed bool
		for line := range strings.Lines(plan) {
			if strings.Contains(line, `"Index Cond":`) && strings.Contains(line, "created_at") {
				indexed = true
			}
		}
		if !indexed || strings.Contains(plan, `"Sort Key":`) {
			t.Errorf("expected an ordered index scan with the timestamp in the index condition:\n%s", plan)
		}
	}
}

// TestDeploymentsAgentLiveIndexLeavesNoSort asserts the property the catalog pin
// above only approximates. That pin enumerates shapes which would leave a sort
// in place, and an enumeration is answerable only for the shapes someone thought
// of: four were built against an earlier revision of it and all four passed it
// while the planner still sorted. This asks the planner instead, which needs no
// list.
//
// It is a plan assertion, so it is only as stable as the planner's choice. Two
// things keep it honest rather than tautological. It asserts the *absence* of a
// sort node and not which scan was chosen, so a plan that reaches the same
// answer another way still passes; and it seeds a distribution where the
// agent's live deployments are a small share of the table, which is the shape
// the index exists for. What it must never do is force the answer — no
// enable_* switch is set, because turning off the alternatives would prove
// nothing about which one the planner prefers.
func TestDeploymentsAgentLiveIndexLeavesNoSort(t *testing.T) {
	pool := open(t, pgtest.FreshDB(t))
	ctx := context.Background()
	seedSessionChain(t, pool)
	// The distribution is the test. Spread 6,000 deployments over 200 agents so
	// that the target's live rows are a small share of the table: that is when
	// walking deployments_created_idx backwards and filtering — sort-free too,
	// and the plan chosen when one agent owns most of the table — stops being
	// worth it, and the question "does this index serve the ORDER BY" has a
	// visible answer. (agent_id, agent_version) is a foreign key, so the other
	// agents need version rows of their own.
	for _, q := range []string{
		`INSERT INTO agents (id, name, spec)
		 SELECT 'agent_bulk_' || g, 'a', '{}' FROM generate_series(1, 200) g`,
		`INSERT INTO agent_versions (agent_id, version, name, spec)
		 SELECT 'agent_bulk_' || g, 1, 'a', '{}' FROM generate_series(1, 200) g`,
		// The archived modulus must be coprime with the agent modulus, or it is
		// constant within an agent and every agent comes out wholly live or
		// wholly archived — which is not this index's case, and was the fixture's
		// bug before 3 replaced 4 here.
		//
		// created_at is spread a second apart because the column default, now(),
		// is transaction-constant, and one shared timestamp is a statistic no
		// production table has (#649). The verdict does not rest on it — the
		// planner never drops a sort key on statistics, so a transposed
		// (agent_id, id, created_at) sorts under either seed, measured both ways —
		// but its costs do: under one timestamp an (agent_id, created_at) index
		// drew a full Sort where the spread draws an Incremental Sort.
		`INSERT INTO deployments (id, name, agent_id, agent_version, environment_id, archived_at, created_at)
		 SELECT 'depl_' || g, 'd', 'agent_bulk_' || (g % 200 + 1), 1, 'env_1',
		        CASE WHEN g % 3 = 0 THEN now() ELSE NULL END,
		        now() - (g || ' seconds')::interval
		   FROM generate_series(1, 6000) g`,
	} {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatalf("seed %q: %v", q, err)
		}
	}
	// Asserted rather than assumed: a fixture whose target agent has no live
	// deployments measures the planner against an empty result, and every claim
	// below would still pass.
	var live, archived int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FILTER (WHERE archived_at IS NULL),
		        count(*) FILTER (WHERE archived_at IS NOT NULL)
		   FROM deployments WHERE agent_id = 'agent_bulk_1'`).Scan(&live, &archived); err != nil {
		t.Fatalf("count the target agent's rows: %v", err)
	}
	if live == 0 || archived == 0 {
		t.Fatalf("agent_bulk_1 has %d live and %d archived deployments; the fixture has to "+
			"carry both for the partial index to be the question", live, archived)
	}
	if _, err := pool.Exec(ctx, `ANALYZE deployments`); err != nil {
		t.Fatalf("analyze: %v", err)
	}

	// refuseDeploymentsPinningAgent's query, verbatim but for the literals: a
	// bind parameter would risk a generic plan, which is not what the endpoint
	// gets for a value this selective.
	var plan string
	if err := pool.QueryRow(ctx,
		`EXPLAIN (FORMAT JSON) SELECT id, count(*) OVER () FROM deployments
		  WHERE agent_id = 'agent_bulk_1' AND archived_at IS NULL
		  ORDER BY created_at, id LIMIT 5`).Scan(&plan); err != nil {
		t.Fatalf("explain: %v", err)
	}
	// Both halves are needed, and neither alone would be worth asserting. A
	// sort-free plan that reads the table is the pre-0035 alternative rather than
	// this index working, and an index this query sorts on top of has not served
	// the ORDER BY at all.
	if strings.Contains(plan, `"Node Type": "Sort"`) ||
		strings.Contains(plan, `"Node Type": "Incremental Sort"`) {
		t.Errorf("the archive refusal still sorts, so deployments_agent_live_idx does not "+
			"serve its ORDER BY as written. Plan:\n%s", plan)
	}
	if !strings.Contains(plan, "deployments_agent_live_idx") {
		t.Errorf("the planner did not reach for deployments_agent_live_idx on the query it "+
			"exists for. Plan:\n%s", plan)
	}
}

// TestKeyRotationMigrationRepairsExistingDuplicates: 0013's one-live indexes
// land on databases where the concurrent-mint race (#72) has already left a name
// or an environment holding several live credentials. Migrate runs every pending
// migration inside one transaction, so an unrepaired duplicate would fail the
// whole startup migration and take the deployment down rather than just skipping
// the index — 0013 must collapse the duplicates first, keeping the newest live
// row per slot and leaving other slots alone.
func TestKeyRotationMigrationRepairsExistingDuplicates(t *testing.T) {
	ctx := context.Background()
	pool := rawPool(t, pgtest.FreshDB(t))
	// Start at the real old schema. Dropping columns from today's schema can
	// silently remove later guards while leaving their migrations recorded.
	if err := store.MigrateThrough(ctx, pool, "0012_session_gate_tokens.sql"); err != nil {
		t.Fatal(err)
	}
	seedSessionChain(t, pool)
	if _, err := pool.Exec(ctx,
		`INSERT INTO environments (id, name, kind, config) VALUES ('env_2', 'e2', 'cloud', '{"type":"cloud"}')`); err != nil {
		t.Fatalf("second environment: %v", err)
	}

	// Stage the race's duplicates before 0013; run every pending migration below.
	for i := 0; i < 3; i++ {
		created := fmt.Sprintf("2026-01-0%d", i+1)
		if _, err := pool.Exec(ctx,
			`INSERT INTO api_keys (id, name, key_hash, created_at) VALUES ($1, 'boot', $2, $3)`,
			fmt.Sprintf("apikey_dup%d", i), fmt.Sprintf("ak_hash_%d", i), created); err != nil {
			t.Fatalf("stage api_keys duplicate: %v", err)
		}
		if _, err := pool.Exec(ctx,
			`INSERT INTO environment_keys (id, environment_id, key_hash, created_at) VALUES ($1, 'env_1', $2, $3)`,
			fmt.Sprintf("envkey_dup%d", i), fmt.Sprintf("ek_hash_%d", i), created); err != nil {
			t.Fatalf("stage environment_keys duplicate: %v", err)
		}
	}
	// Untouched neighbours: the repair is per slot, not a global revoke.
	if _, err := pool.Exec(ctx,
		`INSERT INTO api_keys (id, name, key_hash) VALUES ('apikey_other', 'other', 'ak_other')`); err != nil {
		t.Fatalf("stage other name: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO environment_keys (id, environment_id, key_hash) VALUES ('envkey_other', 'env_2', 'ek_other')`); err != nil {
		t.Fatalf("stage other environment: %v", err)
	}

	if err := store.Migrate(ctx, pool); err != nil {
		t.Fatalf("upgrading past 0013 over existing duplicates must repair them, not fail: %v", err)
	}

	// One live row per slot, and the survivor is the newest — the row a mint
	// would have left live had the race not happened.
	for _, tc := range []struct{ what, query, want string }{
		{"api_keys/boot", `SELECT id FROM api_keys WHERE name = 'boot' AND status = 'active'`, "apikey_dup2"},
		{"environment_keys/env_1", `SELECT id FROM environment_keys WHERE environment_id = 'env_1' AND revoked_at IS NULL`, "envkey_dup2"},
		{"api_keys/other", `SELECT id FROM api_keys WHERE name = 'other' AND status = 'active'`, "apikey_other"},
		{"environment_keys/env_2", `SELECT id FROM environment_keys WHERE environment_id = 'env_2' AND revoked_at IS NULL`, "envkey_other"},
	} {
		rows, err := pool.Query(ctx, tc.query)
		if err != nil {
			t.Fatalf("%s: %v", tc.what, err)
		}
		var ids []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				t.Fatalf("%s scan: %v", tc.what, err)
			}
			ids = append(ids, id)
		}
		if len(ids) != 1 || ids[0] != tc.want {
			t.Errorf("%s live rows = %v, want exactly [%s]", tc.what, ids, tc.want)
		}
	}

	// The losers were retired, not deleted. Without this the assertions above pass
	// just as happily on a repair that DELETEd the duplicates — and deleting them
	// would erase the evidence an operator needs to see that a second credential
	// once existed under this name. 0013 revokes, 0024 maps that to archived.
	var archived []string
	rows, err := pool.Query(ctx,
		`SELECT id FROM api_keys WHERE name = 'boot' AND status = 'archived' ORDER BY id`)
	if err != nil {
		t.Fatalf("archived duplicates: %v", err)
	}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatalf("archived scan: %v", err)
		}
		archived = append(archived, id)
	}
	if want := []string{"apikey_dup0", "apikey_dup1"}; !slices.Equal(archived, want) {
		t.Errorf("archived rows under 'boot' = %v, want %v", archived, want)
	}

	// 0021 removes 0013's environment-key index in the real upgrade order.
	var oneLive bool
	if err := pool.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM pg_indexes WHERE indexname = 'environment_keys_one_live')`).
		Scan(&oneLive); err != nil {
		t.Fatalf("query pg_indexes: %v", err)
	}
	if oneLive {
		t.Error("environment_keys_one_live is back: the upgrade did not run 0021 after 0013")
	}
	// End on the shipping schema, not a partial rewind that lost a constraint.
	requireOwnedKeyColumns(t, pool)
	var shape bool
	if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_constraint
		WHERE conrelid='api_keys'::regclass AND conname='api_keys_credential_shape' AND convalidated)`).Scan(&shape); err != nil || !shape {
		t.Fatalf("shipping credential CHECK retained = %t, err %v", shape, err)
	}
	for _, guard := range []struct{ table, name string }{
		{"api_keys", "api_keys_credential_immutable"},
		{"principals", "principals_archive_owned_keys"},
	} {
		var enabled bool
		if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_trigger
			WHERE tgrelid=$1::regclass AND tgname=$2 AND tgenabled='O')`, guard.table, guard.name).Scan(&enabled); err != nil || !enabled {
			t.Errorf("shipping trigger %s retained = %t, err %v", guard.name, enabled, err)
		}
	}
	var retired bool
	if err := pool.QueryRow(ctx, `SELECT to_regclass('modelgateway.key_policies') IS NULL
		AND to_regclass('modelgateway.rate_windows') IS NULL`).Scan(&retired); err != nil || !retired {
		t.Fatalf("obsolete policy tables remain: %t, %v", retired, err)
	}
	_, err = pool.Exec(ctx, `INSERT INTO api_keys (id,name) VALUES ('apikey_malformed','malformed')`)
	requireKeyPGError(t, err, pgCheckViolation, "api_keys_credential_shape")
	_, err = pool.Exec(ctx, `UPDATE api_keys SET key_hash='rewritten' WHERE id='apikey_other'`)
	requireKeyPGError(t, err, pgCheckViolation, "api_keys_credential_immutable")
}

func TestTenancyColumnsHaveSingleTenantDefaults(t *testing.T) {
	pool := open(t, pgtest.FreshDB(t))
	ctx := context.Background()
	seedSessionChain(t, pool)

	for _, table := range []string{"agents", "environments", "sessions"} {
		var org, wksp, proj string
		q := `SELECT org_id, workspace_id, project_id FROM ` + table + ` LIMIT 1`
		if err := pool.QueryRow(ctx, q).Scan(&org, &wksp, &proj); err != nil {
			t.Fatalf("%s tenancy columns: %v", table, err)
		}
		if org != "default" || wksp != "default" || proj != "default" {
			t.Errorf("%s tenancy defaults = (%s,%s,%s), want (default,default,default)", table, org, wksp, proj)
		}
	}
}

// rawPool connects without running migrations, for corrupting a database
// before pointing Migrate/Open at it.
func rawPool(t *testing.T, dsn string) *pgxpool.Pool {
	t.Helper()
	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatalf("pgxpool.New: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func TestMigrateSurfacesFailures(t *testing.T) {
	ctx := context.Background()

	t.Run("canceled context", func(t *testing.T) {
		pool := open(t, pgtest.FreshDB(t))
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		if err := store.Migrate(canceled, pool); err == nil {
			t.Errorf("Migrate with canceled context must fail")
		}
	})

	t.Run("broken schema_migrations table", func(t *testing.T) {
		pool := rawPool(t, pgtest.FreshDB(t))
		if _, err := pool.Exec(ctx, `CREATE TABLE schema_migrations (wrong text)`); err != nil {
			t.Fatalf("corrupt table: %v", err)
		}
		if err := store.Migrate(ctx, pool); err == nil {
			t.Errorf("Migrate over a schema_migrations table without a version column must fail")
		}
	})

	t.Run("conflicting object rolls back atomically", func(t *testing.T) {
		dsn := pgtest.FreshDB(t)
		pool := rawPool(t, dsn)
		if _, err := pool.Exec(ctx, `CREATE TABLE agents (id integer)`); err != nil {
			t.Fatalf("conflicting table: %v", err)
		}
		// Through Open, so its migration-error propagation is covered too.
		_, err := store.Open(ctx, dsn)
		if err == nil {
			t.Fatalf("Open over a conflicting agents table must fail")
		}
		if !strings.Contains(err.Error(), "0001_init.sql") {
			t.Errorf("error %q does not name the failing migration", err)
		}
		// Single-transaction guarantee: nothing else from the failed
		// migration may survive.
		var exists bool
		if err := pool.QueryRow(ctx,
			`SELECT EXISTS (SELECT 1 FROM information_schema.tables WHERE table_name = 'environments')`).Scan(&exists); err != nil {
			t.Fatalf("check tables: %v", err)
		}
		if exists {
			t.Errorf("environments table exists after failed migration; run was not atomic")
		}
	})

	t.Run("recording failure rolls back", func(t *testing.T) {
		pool := rawPool(t, pgtest.FreshDB(t))
		// version column present, but the insert violates applied_at's
		// NOT NULL because this variant has no default.
		if _, err := pool.Exec(ctx,
			`CREATE TABLE schema_migrations (version text PRIMARY KEY, applied_at timestamptz NOT NULL)`); err != nil {
			t.Fatalf("variant table: %v", err)
		}
		if err := store.Migrate(ctx, pool); err == nil {
			t.Errorf("Migrate must fail when recording the version fails")
		}
		var exists bool
		if err := pool.QueryRow(ctx,
			`SELECT EXISTS (SELECT 1 FROM information_schema.tables WHERE table_name = 'agents')`).Scan(&exists); err != nil {
			t.Fatalf("check tables: %v", err)
		}
		if exists {
			t.Errorf("agents table exists after failed recording; run was not atomic")
		}
	})
}

// TestStrandedStopMigrationFinalizesExistingWindDowns: 0014 repairs the rows the
// pre-#25 state machine stranded. A graceful stop used to park a queued, starting
// or active item in stopping with nothing able to finish it, and the new code
// cannot rescue all of them on its own — a never-polled queued item carries no
// lease, so the poll's lapsed-lease finalizer never matches it. Every stopping
// row predating the migration is therefore finalized, and rows in other states
// are left exactly as they are.
func TestStrandedStopMigrationFinalizesExistingWindDowns(t *testing.T) {
	ctx := context.Background()
	pool := open(t, pgtest.FreshDB(t))
	seedSessionChain(t, pool)

	if _, err := pool.Exec(ctx,
		`DELETE FROM schema_migrations WHERE version = '0014_finalize_stranded_stops.sql'`); err != nil {
		t.Fatalf("rewind 0014: %v", err)
	}
	// The two shapes the old state machine left behind — one with the lease its
	// holder claimed, one with none at all (a never-polled queued item) — plus a
	// live neighbour the repair must not touch.
	for _, q := range []string{
		`INSERT INTO work_items (id, environment_id, session_id, kind, state, stop_requested_at, lease_expires_at)
		 VALUES ('work_leased', 'env_1', 'sesn_1', 'tool_exec', 'stopping', now(), now() + interval '1 hour')`,
		`INSERT INTO work_items (id, environment_id, session_id, kind, state, stop_requested_at)
		 VALUES ('work_leaseless', 'env_1', 'sesn_1', 'tool_exec', 'stopping', now())`,
		`INSERT INTO work_items (id, environment_id, session_id, kind, state, lease_expires_at)
		 VALUES ('work_live', 'env_1', 'sesn_1', 'tool_exec', 'active', now() + interval '1 hour')`,
	} {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatalf("stage %q: %v", q, err)
		}
	}

	if err := store.Migrate(ctx, pool); err != nil {
		t.Fatalf("re-applying 0014 over stranded rows must repair them, not fail: %v", err)
	}

	for _, tc := range []struct {
		id, wantState string
		wantStopped   bool
		wantLease     bool
	}{
		{"work_leased", "stopped", true, false},
		{"work_leaseless", "stopped", true, false},
		{"work_live", "active", false, true}, // untouched: the repair is scoped to stopping
	} {
		var state string
		var stoppedAt, lease *time.Time
		if err := pool.QueryRow(ctx,
			`SELECT state, stopped_at, lease_expires_at FROM work_items WHERE id = $1`, tc.id).
			Scan(&state, &stoppedAt, &lease); err != nil {
			t.Fatalf("%s: %v", tc.id, err)
		}
		if state != tc.wantState || (stoppedAt != nil) != tc.wantStopped || (lease != nil) != tc.wantLease {
			t.Errorf("%s = state %q stopped_at set %v lease set %v, want %q / %v / %v",
				tc.id, state, stoppedAt != nil, lease != nil, tc.wantState, tc.wantStopped, tc.wantLease)
		}
	}
}

func TestOpenRejectsUnreachableDatabase(t *testing.T) {
	if _, err := store.Open(context.Background(), "postgres://nobody:x@127.0.0.1:1/nope?connect_timeout=1"); err == nil {
		t.Errorf("Open against a closed port must fail")
	}
	if _, err := store.Open(context.Background(), ":::not a dsn"); err == nil {
		t.Errorf("Open with a malformed DSN must fail")
	}
}

// TestMigrateRetriesALockConflict: a migration that cannot take a lock live
// traffic holds gives up at its own lock_timeout, which bounds how long every
// reader of the table queues behind it, and Migrate retries the whole
// transaction instead of failing the startup (#643). 0043 is such a migration
// — it takes work_session_tokens and sessions ACCESS EXCLUSIVE — so a
// transaction holding the tokens table is the traffic here. The holder lets go
// only once Migrate has said it is retrying, so the test does not depend on
// how long either side takes.
func TestMigrateRetriesALockConflict(t *testing.T) {
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, pgtest.FreshDB(t))
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if err := store.MigrateThrough(ctx, pool, "0042_deployment_runs_session_link.sql"); err != nil {
		t.Fatalf("migrate through 0042: %v", err)
	}
	holder, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Rollback(ctx) }()
	if _, err := holder.Exec(ctx, `LOCK TABLE work_session_tokens IN ACCESS SHARE MODE`); err != nil {
		t.Fatal(err)
	}

	logs := &syncBuffer{}
	prev := slog.Default()
	prevOut, prevFlags := log.Writer(), log.Flags() // TestMigrateNamesTheDatabaseItChanges says why
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, nil)))
	defer func() {
		slog.SetDefault(prev)
		log.SetOutput(prevOut)
		log.SetFlags(prevFlags)
	}()

	migrated := make(chan error, 1)
	go func() { migrated <- store.Migrate(ctx, pool) }()
	for deadline := time.Now().Add(15 * time.Second); !strings.Contains(logs.String(), "retrying"); {
		select {
		case err := <-migrated:
			t.Fatalf("Migrate returned %v before retrying the migration the held lock stopped; log: %s", err, logs.String())
		case <-time.After(20 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			t.Fatalf("Migrate neither retried nor returned within 15s — it is waiting on the held lock; log: %s", logs.String())
		}
	}
	if err := holder.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-migrated:
		if err != nil {
			t.Fatalf("Migrate after the holder let go = %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("Migrate did not finish within 30s of the holder letting go")
	}
	var applied bool
	if err := pool.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM schema_migrations WHERE version = '0043_work_session_tokens_unkeyed.sql')`).Scan(&applied); err != nil || !applied {
		t.Errorf("0043 applied = %v (%v), want true", applied, err)
	}
}

// TestMigrateRetriesADeadlock: 0043 holds work_session_tokens while it waits
// for sessions, so live traffic holding sessions that then wants the tokens
// table closes a cycle. The migration's own deadlock check has to run before
// its lock_timeout does: that check is what makes the migration the victim
// (40P01), and it is also what cancels an autovacuum holding the table, which
// a lock_timeout firing first would wait out through every retry. Migrate
// retries the deadlock, and the traffic's lock goes through. The holder's own
// deadlock_timeout is a minute, so only the migration's check can break the
// cycle and the test does not race the two timers.
func TestMigrateRetriesADeadlock(t *testing.T) {
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, pgtest.FreshDB(t))
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if err := store.MigrateThrough(ctx, pool, "0042_deployment_runs_session_link.sql"); err != nil {
		t.Fatalf("migrate through 0042: %v", err)
	}
	holder, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Rollback(ctx) }()
	for _, q := range []string{
		`SET LOCAL deadlock_timeout = '1min'`,
		`LOCK TABLE sessions IN ACCESS SHARE MODE`,
	} {
		if _, err := holder.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}

	logs := &syncBuffer{}
	prev := slog.Default()
	prevOut, prevFlags := log.Writer(), log.Flags() // TestMigrateNamesTheDatabaseItChanges says why
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, nil)))
	defer func() {
		slog.SetDefault(prev)
		log.SetOutput(prevOut)
		log.SetFlags(prevFlags)
	}()

	migrated := make(chan error, 1)
	go func() { migrated <- store.Migrate(ctx, pool) }()
	for deadline := time.Now().Add(15 * time.Second); ; {
		var waiting bool
		if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_locks
			WHERE relation = 'sessions'::regclass AND mode = 'AccessExclusiveLock' AND NOT granted)`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("0043 never waited for sessions within 15s; log: %s", logs.String())
		}
		time.Sleep(10 * time.Millisecond)
	}

	closed := make(chan error, 1)
	go func() {
		_, err := holder.Exec(ctx, `LOCK TABLE work_session_tokens IN ACCESS SHARE MODE`)
		closed <- err
	}()
	select {
	case err := <-closed:
		if err != nil {
			t.Fatalf("the traffic closing the cycle = %v, want its lock once the migration gives up", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatalf("the traffic's lock did not go through within 15s; log: %s", logs.String())
	}
	for deadline := time.Now().Add(5 * time.Second); !strings.Contains(logs.String(), "retrying"); {
		select {
		case err := <-migrated:
			t.Fatalf("Migrate returned %v instead of retrying; log: %s", err, logs.String())
		case <-time.After(10 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			t.Fatalf("Migrate neither retried nor returned within 5s of the migration giving up; log: %s", logs.String())
		}
	}
	if !strings.Contains(logs.String(), "40P01") {
		t.Fatalf("the migration gave up without its deadlock check having run — its lock_timeout fired first; log: %s", logs.String())
	}
	if err := holder.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-migrated:
		if err != nil {
			t.Fatalf("Migrate after the holder let go = %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("Migrate did not finish within 30s of the holder letting go")
	}
	var applied bool
	if err := pool.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM schema_migrations WHERE version = '0043_work_session_tokens_unkeyed.sql')`).Scan(&applied); err != nil || !applied {
		t.Errorf("0043 applied = %v (%v), want true", applied, err)
	}
}

// TestMigrateGivesUpAfterItsAttempts: a lock conflict that outlasts every
// attempt fails the run with the conflict itself after exactly the configured
// number of attempts — neither on the first nor never (#643). A holder keeps
// work_session_tokens for the whole run, so every attempt's 0043 gives up at
// its lock_timeout (55P03). The schedule is shortened to three attempts 10ms
// apart; each attempt still waits out 0043's own 2s bound.
func TestMigrateGivesUpAfterItsAttempts(t *testing.T) {
	const attempts = 3
	defer store.SetMigrateRetryForTest(attempts, 10*time.Millisecond)()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	pool, err := pgxpool.New(ctx, pgtest.FreshDB(t))
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if err := store.MigrateThrough(ctx, pool, "0042_deployment_runs_session_link.sql"); err != nil {
		t.Fatalf("migrate through 0042: %v", err)
	}
	holder, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Rollback(ctx) }()
	if _, err := holder.Exec(ctx, `LOCK TABLE work_session_tokens IN ACCESS SHARE MODE`); err != nil {
		t.Fatal(err)
	}

	logs := &syncBuffer{}
	prev := slog.Default()
	prevOut, prevFlags := log.Writer(), log.Flags() // TestMigrateNamesTheDatabaseItChanges says why
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, nil)))
	defer func() {
		slog.SetDefault(prev)
		log.SetOutput(prevOut)
		log.SetFlags(prevFlags)
	}()

	// Each attempt logs this line before it runs 0043.
	const attempt0043 = "version=0043_work_session_tokens_unkeyed.sql"
	migrated := make(chan error, 1)
	go func() { migrated <- store.Migrate(ctx, pool) }()
	deadline := time.Now().Add(30 * time.Second)
	for done := false; !done; {
		select {
		case err = <-migrated:
			done = true
		case <-time.After(20 * time.Millisecond):
			if n := strings.Count(logs.String(), attempt0043); n > attempts || time.Now().After(deadline) {
				cancel()
				<-migrated // the goroutine reads the schedule the deferred restore writes
				t.Fatalf("Migrate still running after %d attempts at 0043, configured for %d; log: %s",
					n, attempts, logs.String())
			}
		}
	}
	if n := strings.Count(logs.String(), attempt0043); n != attempts {
		t.Errorf("Migrate gave up after %d attempts at 0043, want %d; log: %s", n, attempts, logs.String())
	}
	if n := strings.Count(logs.String(), "retrying"); n != attempts-1 {
		t.Errorf("Migrate logged %d retries, want %d; log: %s", n, attempts-1, logs.String())
	}
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "55P03" {
		t.Errorf("Migrate = %v, want the last attempt's lock timeout (55P03)", err)
	}
	var applied bool
	if err := pool.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM schema_migrations WHERE version = '0043_work_session_tokens_unkeyed.sql')`).Scan(&applied); err != nil || applied {
		t.Errorf("0043 applied = %v (%v), want false", applied, err)
	}
}

// TestMigrateBoundsEveryMigrationsLockWait: a migration that sets no
// lock_timeout of its own still gives up a lock it cannot have, and Migrate
// retries it, instead of waiting on it — and queueing every later reader of
// the table behind it — for as long as live traffic holds the table (#872).
// 0041 and 0042 set none. 0044 sets none either, and runs after 0043, which
// resets its own to the connection's default, unbounded here, so the bound
// has to be laid again before each migration, not once per run. Each case
// runs with the production bound.
func TestMigrateBoundsEveryMigrationsLockWait(t *testing.T) {
	for _, tc := range []struct {
		name, from, through, hold string
	}{
		{"0041", "0040_primary_thread_unarchived.sql", "0041_primary_thread_unarchived_check.sql",
			`LOCK TABLE session_threads IN ACCESS SHARE MODE`},
		{"0042", "0041_primary_thread_unarchived_check.sql", "0042_deployment_runs_session_link.sql",
			`LOCK TABLE deployment_runs IN ACCESS SHARE MODE`},
		{"0044 after 0043", "0042_deployment_runs_session_link.sql", "0044_memory_stores_archived_updated_at.sql",
			`LOCK TABLE memory_stores IN SHARE MODE`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			migrateBehindAHolder(t, tc.from, tc.through, tc.hold)
		})
	}
}

// migrateBehindAHolder migrates a fresh database through from, then has a
// transaction take the lock hold names and runs the migrations after from
// through through. The holder lets go only once Migrate has said it is
// retrying, so a Migrate waiting on the holder instead fails the test.
func migrateBehindAHolder(t *testing.T, from, through, hold string) {
	t.Helper()
	defer store.SetMigrateRetryForTest(5, 10*time.Millisecond)()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	pool, err := pgxpool.New(ctx, pgtest.FreshDB(t))
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if err := store.MigrateThrough(ctx, pool, from); err != nil {
		t.Fatalf("migrate through %s: %v", from, err)
	}
	holder, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Rollback(context.Background()) }()
	if _, err := holder.Exec(ctx, hold); err != nil {
		t.Fatal(err)
	}

	logs := &syncBuffer{}
	prev := slog.Default()
	prevOut, prevFlags := log.Writer(), log.Flags() // TestMigrateNamesTheDatabaseItChanges says why
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, nil)))
	defer func() {
		slog.SetDefault(prev)
		log.SetOutput(prevOut)
		log.SetFlags(prevFlags)
	}()

	migrated := make(chan error, 1)
	go func() { migrated <- store.MigrateThrough(ctx, pool, through) }()
	for deadline := time.Now().Add(10 * time.Second); !strings.Contains(logs.String(), "retrying"); {
		select {
		case err := <-migrated:
			t.Fatalf("Migrate returned %v before retrying the migration the held lock stopped; log: %s", err, logs.String())
		case <-time.After(20 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			cancel()
			<-migrated // the goroutine reads the schedule the deferred restore writes
			t.Fatalf("Migrate neither retried nor returned within 10s — it is waiting on the held lock; log: %s", logs.String())
		}
	}
	if err := holder.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-migrated:
		if err != nil {
			t.Fatalf("Migrate after the holder let go = %v", err)
		}
	case <-time.After(30 * time.Second):
		cancel()
		<-migrated
		t.Fatal("Migrate did not finish within 30s of the holder letting go")
	}
	var applied bool
	if err := pool.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM schema_migrations WHERE version = $1)`, through).Scan(&applied); err != nil || !applied {
		t.Errorf("%s applied = %v (%v), want true", through, applied, err)
	}
}

// TestMigrateKeepsAMigrationsOwnLockTimeout: the default bound comes before a
// migration's body, so a migration that sets its own keeps it (#872). 0043
// sets 2s; with the default shortened far below that, a holder of 0043's
// first table that lets go after half a second must not fail the only
// attempt.
func TestMigrateKeepsAMigrationsOwnLockTimeout(t *testing.T) {
	defer store.SetMigrateRetryForTest(1, 10*time.Millisecond)()
	defer store.SetMigrateLockWaitForTest(50 * time.Millisecond)()
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, pgtest.FreshDB(t))
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if err := store.MigrateThrough(ctx, pool, "0042_deployment_runs_session_link.sql"); err != nil {
		t.Fatalf("migrate through 0042: %v", err)
	}
	released := holdBriefly(t, pool, `LOCK TABLE work_session_tokens IN ACCESS SHARE MODE`)
	if err := store.MigrateThrough(ctx, pool, "0043_work_session_tokens_unkeyed.sql"); err != nil {
		t.Errorf("Migrate = %v; 0043's own 2s bound outlasts a half-second hold", err)
	}
	if err := <-released; err != nil {
		t.Fatal(err)
	}
}

// TestMigrateWaitsOutAnotherMigrator: the bound is laid after the advisory
// lock, so a binary starting while another migrates waits for it as long as
// that run takes instead of giving up at the bound (#872). The holder keeps
// the migration lock ten times the bound, and the one attempt must succeed.
func TestMigrateWaitsOutAnotherMigrator(t *testing.T) {
	defer store.SetMigrateRetryForTest(1, 10*time.Millisecond)()
	defer store.SetMigrateLockWaitForTest(50 * time.Millisecond)()
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, pgtest.FreshDB(t))
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	released := holdBriefly(t, pool, fmt.Sprintf(`SELECT pg_advisory_xact_lock(%d)`, store.MigrateLockID))
	if err := store.Migrate(ctx, pool); err != nil {
		t.Errorf("Migrate = %v; it must wait for another migrator however long that takes", err)
	}
	if err := <-released; err != nil {
		t.Fatal(err)
	}
}

// TestMigrateLeavesThePoolsLockTimeoutAlone: the bound ends with the
// migration transaction (#872). Open migrates on the pool it hands the
// application, so a bound left on the connection would give every later
// statement the migrator's lock_timeout.
func TestMigrateLeavesThePoolsLockTimeoutAlone(t *testing.T) {
	ctx := context.Background()
	cfg, err := pgxpool.ParseConfig(pgtest.FreshDB(t))
	if err != nil {
		t.Fatal(err)
	}
	cfg.MaxConns = 1 // the connection Migrate used is the one asked afterwards
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	var before, after string
	if err := pool.QueryRow(ctx, `SHOW lock_timeout`).Scan(&before); err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SHOW lock_timeout`).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if after != before {
		t.Errorf("lock_timeout after Migrate = %q, want the %q it was before", after, before)
	}
}

// holdBriefly runs hold in a transaction of its own and rolls it back half a
// second later, reporting the rollback's error on the channel it returns.
func holdBriefly(t *testing.T, pool *pgxpool.Pool, hold string) <-chan error {
	t.Helper()
	ctx := context.Background()
	holder, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := holder.Exec(ctx, hold); err != nil {
		_ = holder.Rollback(ctx)
		t.Fatal(err)
	}
	released := make(chan error, 1)
	go func() {
		time.Sleep(500 * time.Millisecond)
		released <- holder.Rollback(ctx)
	}()
	return released
}

// syncBuffer is a bytes.Buffer safe for a log handler writing from one
// goroutine while the test reads from another.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func TestToolDispatchUpgradePreservesPendingUses(t *testing.T) {
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, pgtest.FreshDB(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if err := store.MigrateThrough(ctx, pool, "0079_claim_generation.sql"); err != nil {
		t.Fatal(err)
	}
	sid, _ := pgtest.NewSession(t, pool, "cloud")
	if _, err := pool.Exec(ctx, `INSERT INTO events (id,session_id,seq,type,payload)
  VALUES ('sevt_before_dispatch',$1,1,'agent.tool_use','{"name":"write"}')`, sid); err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	var dispatched, paused bool
	var generation int64
	var name string
	if err := pool.QueryRow(ctx, `SELECT ev.tool_dispatched, th.awaiting_tool_message, th.mcp_discovery_generation, ev.payload->>'name'
  FROM events ev JOIN session_threads th ON th.session_id=ev.session_id
  WHERE ev.id='sevt_before_dispatch'`).Scan(&dispatched, &paused, &generation, &name); err != nil {
		t.Fatal(err)
	}
	if dispatched || paused || generation != 0 || name != "write" {
		t.Fatalf("migrated use: %v %v %d %q", dispatched, paused, generation, name)
	}
	if _, err := pool.Exec(ctx, `UPDATE session_threads SET status='running',awaiting_tool_message=true WHERE session_id=$1`, sid); err == nil || !strings.Contains(err.Error(), "awaiting_tool_message_is_idle") {
		t.Fatalf("running while paused: %v", err)
	}
}

func TestWorkerDispatchUpgradePreservesActiveLease(t *testing.T) {
	ctx := t.Context()
	db, err := pgxpool.New(ctx, pgtest.FreshDB(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	if err := store.MigrateThrough(ctx, db, "0080_tool_dispatch.sql"); err != nil {
		t.Fatal(err)
	}
	sid, env := pgtest.NewSession(t, db, "self_hosted")
	var expiry time.Time
	if err := db.QueryRow(ctx, `INSERT INTO work_items(id,environment_id,session_id,kind,state,acknowledged_at,lease_expires_at)
        VALUES('work_pre_dispatch',$1,$2,'tool_exec','active',now(),now()+interval '1 minute') RETURNING lease_expires_at`, env, sid).Scan(&expiry); err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	var stock bool
	if err := db.QueryRow(ctx, `SELECT state='active' AND acknowledged_at IS NOT NULL AND dispatch_work_id IS NULL AND recovery_deferred_at IS NULL AND lease_expires_at IS NOT DISTINCT FROM $1
        FROM work_items WHERE id='work_pre_dispatch'`, expiry).Scan(&stock); err != nil || !stock {
		t.Fatalf("legacy work: %v %v", stock, err)
	}
}

func TestLegacyWorkspaceMigration(t *testing.T) {
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, pgtest.FreshDB(t))
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if err := store.MigrateThrough(ctx, pool, "0079_claim_generation.sql"); err != nil {
		t.Fatal(err)
	}
	seedSessionChain(t, pool)
	// Before 0080 even a nonzero exit with plausible shell output cannot
	// establish dispatch. Never infer it from the result text.
	if _, err := pool.Exec(ctx, `INSERT INTO events(id,session_id,seq,type,payload) VALUES
		('legacy-call','sesn_1',1,'agent.tool_use','{"name":"bash"}'),
		('legacy-result','sesn_1',2,'agent.tool_result',
		 '{"tool_use_id":"legacy-call","is_error":true,"content":[{"type":"text","text":"exit code: 1"}]}')`); err != nil {
		t.Fatal(err)
	}
	if err := store.MigrateThrough(ctx, pool, "0085_executor_backend.sql"); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
 INSERT INTO environments(id,name,kind,config) VALUES ('local','local','self_hosted','{"type":"self_hosted"}');
 INSERT INTO sessions(id,agent_id,agent_version,resolved_agent,environment_id)
 SELECT id,'agent_1',1,'{}',CASE WHEN id='worker' THEN 'local' ELSE 'env_1' END
 FROM unnest(ARRAY['read','started','failed','web','worker','pending','denied','saved']) id;
 INSERT INTO events(id,session_id,seq,type,payload,tool_dispatched)
 SELECT 'call-'||id,id,1,'agent.tool_use',jsonb_build_object('name',
        CASE id WHEN 'read' THEN 'read' WHEN 'web' THEN 'web_fetch' WHEN 'failed' THEN 'bash' ELSE 'write' END),
        id IN ('worker','started','failed')
 FROM sessions WHERE id NOT IN ('sesn_1','saved');
 INSERT INTO events(id,session_id,seq,type,payload)
 SELECT 'result-'||id,id,2,'agent.tool_result',jsonb_build_object('tool_use_id','call-'||id,'is_error',id IN ('denied','failed'))
 FROM sessions WHERE id IN ('read','web','denied','failed');
 INSERT INTO session_checkpoints(session_id,blob_key,state) VALUES('saved','workspace','ready')`); err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	var ids []string
	var unknown bool
	if err := pool.QueryRow(ctx, `SELECT array_agg(session_id ORDER BY session_id),
 bool_and(instance_id IS NULL AND NOT reset_pending AND output_state='current') FROM session_sandbox_instances`).Scan(&ids, &unknown); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(ids, []string{"failed", "read", "saved", "started"}) || !unknown {
		t.Fatalf("workspaces %v unknown %v", ids, unknown)
	}
}
