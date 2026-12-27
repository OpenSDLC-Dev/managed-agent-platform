package store_test

import (
	"slices"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/blob"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/pgtest"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/store"
)

func TestCheckpointVersionsUpgrade(t *testing.T) {
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, pgtest.FreshDB(t))
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if err := store.MigrateThrough(ctx, pool, "0089_workload_identity.sql"); err != nil {
		t.Fatal(err)
	}
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	sid, _ := pgtest.NewSession(t, pool, "cloud")
	legacy := blob.SessionCheckpointKey(sid.String())
	first, second := blob.NewSessionCheckpointKey(sid.String()), blob.NewSessionCheckpointKey(sid.String())
	exec(`INSERT INTO session_checkpoints(session_id,blob_key,state) VALUES($1,$2,'ready')`, sid, legacy)
	if err := store.MigrateThrough(ctx, pool, "0090_checkpoint_versions.sql"); err != nil {
		t.Fatal(err)
	}
	var got string
	if err := pool.QueryRow(ctx, `SELECT blob_key FROM session_checkpoints WHERE session_id=$1 AND state='ready'`, sid).Scan(&got); err != nil || got != legacy {
		t.Fatalf("legacy marker = %q, %v", got, err)
	}
	debt := func(want ...string) {
		t.Helper()
		rows, err := pool.Query(ctx, `SELECT object_key FROM pending_object_deletes ORDER BY object_key COLLATE "C"`)
		if err != nil {
			t.Fatal(err)
		}
		got, err := pgx.CollectRows(rows, pgx.RowTo[string])
		slices.Sort(want)
		if err != nil || !slices.Equal(got, want) {
			t.Fatalf("owed %v, want %v: %v", got, want, err)
		}
	}
	const replace = `UPDATE session_checkpoints SET blob_key=$2, state='ready' WHERE session_id=$1`
	exec(replace, sid, first)
	exec(`UPDATE session_checkpoints SET state='consumed',blob_key=blob_key WHERE session_id=$1`, sid)
	debt()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err = tx.Exec(ctx, replace, sid, second); err != nil {
		t.Fatal(err)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	debt()
	exec(replace, sid, second)
	debt(first)
	// The old binary knows how to remove a row, but not its version key.
	exec(`DELETE FROM session_checkpoints WHERE session_id=$1`, sid)
	debt(first, second)
}
