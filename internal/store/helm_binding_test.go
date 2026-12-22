package store_test

import (
	"strings"
	"testing"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/pgtest"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/store"
)

func helmRelease(t *testing.T, release, shared string) {
	t.Helper()
	t.Setenv("DATABASE_HELM_RELEASE", release)
	t.Setenv("DATABASE_HELM_SHARED_ID", shared)
}

func refuseDatabase(t *testing.T, dsn string, want string) {
	t.Helper()
	p, err := store.Open(t.Context(), dsn)
	if err == nil {
		p.Close()
		t.Fatalf("unexpected startup, want %s", want)
	}
	if !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), dsn) {
		t.Fatalf("startup error %v, want %s without a DSN", err, want)
	}
}

func TestHelmDatabaseOwnershipBeforeMigrations(t *testing.T) {
	ctx := t.Context()
	dsn := pgtest.FreshDB(t)
	pool := rawPool(t, dsn)
	helmRelease(t, "", "")
	if err := store.MigrateThrough(ctx, pool, "0001_init.sql"); err != nil {
		t.Fatal(err)
	}
	var claimed bool
	if err := pool.QueryRow(ctx, `SELECT to_regclass('public.map_helm_binding') IS NOT NULL`).Scan(&claimed); err != nil || claimed {
		t.Fatalf("non-Helm binding %v: %v", claimed, err)
	}

	// The first upgraded owner claims an existing database. Leave real work
	// pending so a later binary cannot migrate first and check identity after.
	helmRelease(t, "one/app", "")
	if err := store.MigrateThrough(ctx, pool, "0001_init.sql"); err != nil {
		t.Fatal(err)
	}
	for _, other := range []string{"two/app", "one/other", ""} {
		helmRelease(t, other, "")
		refuseDatabase(t, dsn, "bound to Helm release")
	}
	// A different default schema cannot create a second binding in this database.
	if _, err := pool.Exec(ctx, "CREATE SCHEMA another"); err != nil {
		t.Fatal(err)
	}
	helmRelease(t, "two/app", "")
	refuseDatabase(t, dsn+"?search_path=another", "bound to Helm release")
	var pristine bool
	if err := pool.QueryRow(ctx, `SELECT to_regclass('another.schema_migrations') IS NULL
   AND to_regclass('another.map_helm_binding') IS NULL`).Scan(&pristine); err != nil || !pristine {
		t.Fatalf("different search path wrote before ownership check: %v %v", pristine, err)
	}
	helmRelease(t, "two/app", "one/app")
	refuseDatabase(t, dsn, "invalid DATABASE_HELM_SHARED_ID")
	helmRelease(t, "two/app", "group")
	refuseDatabase(t, dsn, "bound to Helm release")
	var count int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM schema_migrations`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("applied %d migrations after refusals: %v", count, err)
	}
	helmRelease(t, "one/app", "")
	open(t, dsn)
	open(t, dsn)
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM schema_migrations`).Scan(&count); err != nil || count != wantMigrations {
		t.Fatalf("owner upgrade applied %d migrations: %v", count, err)
	}
	helmRelease(t, "two/app", "")
	refuseDatabase(t, dsn, "bound to Helm release")
}

func TestHelmDatabasePrivateSchema(t *testing.T) {
	ctx := t.Context()
	dsn := pgtest.FreshDB(t)
	admin := rawPool(t, dsn)
	// Use an existing non-superuser role in this disposable database.
	if _, err := admin.Exec(ctx, `CREATE SCHEMA isolated;
		GRANT USAGE, CREATE ON SCHEMA isolated TO pg_monitor;
		REVOKE USAGE ON SCHEMA public FROM PUBLIC`); err != nil {
		t.Fatal(err)
	}
	private := rawPool(t, dsn+"?role=pg_monitor&search_path=isolated")
	helmRelease(t, "", "")
	if err := store.MigrateThrough(ctx, private, "0001_init.sql"); err != nil {
		t.Fatalf("unbound private schema: %v", err)
	}

	helmRelease(t, "one/app", "")
	if err := store.MigrateThrough(ctx, admin, "0001_init.sql"); err != nil {
		t.Fatal(err)
	}
	helmRelease(t, "", "")
	if err := store.MigrateThrough(ctx, private, "0002_session_archive.sql"); err == nil || !strings.Contains(err.Error(), "check database binding") {
		t.Fatalf("expected an unreadable binding to stop migration: %v", err)
	}
	var count int
	if err := admin.QueryRow(ctx, `SELECT count(*) FROM isolated.schema_migrations`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("private migrations after binding: %d, %v", count, err)
	}
}

func TestHelmDatabaseSharedID(t *testing.T) {
	for _, initial := range []string{"", "common.1"} {
		t.Run("initial-"+initial, func(t *testing.T) {
			dsn := pgtest.FreshDB(t)
			helmRelease(t, "one/app", initial)
			open(t, dsn)
			helmRelease(t, "one/app", "common.1")
			open(t, dsn)
			helmRelease(t, "two/other", "common.1")
			open(t, dsn)
			for _, release := range []string{"one/app", "two/other"} {
				for _, group := range []string{"", "Common.1", "different"} {
					helmRelease(t, release, group)
					refuseDatabase(t, dsn, "externalDatabase.sharedId")
				}
			}
			// A rollback can restore the owner's old values. Reapplying the
			// committed ID must recover both releases without any SQL repair.
			helmRelease(t, "one/app", "")
			refuseDatabase(t, dsn, "redeploy with the ID used to enable sharing")
			for _, release := range []string{"one/app", "two/other"} {
				helmRelease(t, release, "common.1")
				open(t, dsn)
			}
			helmRelease(t, "", "common.1")
			refuseDatabase(t, dsn, "missing DATABASE_HELM_RELEASE")
		})
	}
}

func TestHelmDatabaseBindingRollsBack(t *testing.T) {
	ctx := t.Context()
	dsn := pgtest.FreshDB(t)
	pool := rawPool(t, dsn)
	if _, err := pool.Exec(ctx, `CREATE TABLE agents (id integer)`); err != nil {
		t.Fatal(err)
	}
	helmRelease(t, "one/app", "")
	refuseDatabase(t, dsn, "0001_init.sql")
	var present bool
	if err := pool.QueryRow(ctx, `SELECT to_regclass('public.map_helm_binding') IS NOT NULL`).Scan(&present); err != nil || present {
		t.Fatalf("failed claim survived: %v, %v", present, err)
	}
	if _, err := pool.Exec(ctx, `DROP TABLE agents`); err != nil {
		t.Fatal(err)
	}
	helmRelease(t, "two/app", "")
	open(t, dsn)
	helmRelease(t, "one/app", "")
	refuseDatabase(t, dsn, "bound to Helm release")
}

func TestHelmDatabaseWaitsForOwner(t *testing.T) {
	ctx := t.Context()
	dsn := pgtest.FreshDB(t)
	helmRelease(t, "one/app", "")
	pool := open(t, dsn)
	holder, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Rollback(ctx) //nolint:errcheck // no-op after commit
	if _, err := holder.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", store.MigrateLockID); err != nil {
		t.Fatal(err)
	}
	if _, err := holder.Exec(ctx, `UPDATE public.map_helm_binding SET shared_id='common'`); err != nil {
		t.Fatal(err)
	}

	// The next process must see the owner's committed opt-in even if the
	// database default would take its snapshot on the advisory lock statement.
	helmRelease(t, "two/app", "common")
	waiter := rawPool(t, dsn+"?default_transaction_isolation=repeatable%20read")
	result := make(chan error, 1)
	go func() { result <- store.Migrate(ctx, waiter) }()
	// Observe the actual blocker from the owner's connection. A different
	// advisory lock in this database cannot satisfy the test.
	poll := time.NewTicker(10 * time.Millisecond)
	defer poll.Stop()
	deadline := time.After(10 * time.Second)
	var waiting bool
	for !waiting {
		select {
		case err := <-result:
			t.Fatalf("finished before owner committed: %v", err)
		case <-deadline:
			t.Fatal("second migrator did not wait on owner")
		case <-poll.C:
			if err := holder.QueryRow(ctx, `SELECT EXISTS (SELECT FROM pg_locks
    WHERE locktype='advisory' AND NOT granted AND pg_backend_pid()=ANY(pg_blocking_pids(pid)))`).Scan(&waiting); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := holder.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-result; err != nil {
		t.Fatalf("failed after owner enabled sharing: %v", err)
	}
	var isolation string
	if err := waiter.QueryRow(ctx, "SHOW transaction_isolation").Scan(&isolation); err != nil || isolation != "repeatable read" {
		t.Fatalf("pool isolation %s: %v", isolation, err)
	}
}
