package store_test

import (
	"errors"
	"testing"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/pgtest"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/queue"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/store"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Replay the old producer, claim predicate and tool fence against the upgraded
// schema. A crash after claiming must preserve the same protection as first
// enqueue, even if every executor still polling is an old binary.
func TestIdleHarvestRollingUpgrade(t *testing.T) {
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, pgtest.FreshDB(t))
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if err := store.MigrateThrough(ctx, pool, "0077_session_currency.sql"); err != nil {
		t.Fatal(err)
	}
	sid, env := pgtest.NewSession(t, pool, "cloud")
	q := queue.New(pool)
	legacyEnqueue := func(grading bool) bool {
		t.Helper()
		tag, err := pool.Exec(ctx, `INSERT INTO work_items(id, environment_id, session_id, kind, metadata)
			VALUES (gen_random_uuid()::text, $1, $2, 'outputs_harvest', jsonb_build_object('chain_grading', $3::bool))
			ON CONFLICT (session_id, thread_id, kind) WHERE state IN ('queued','starting','active') DO NOTHING`,
			env, sid, grading)
		if err != nil {
			t.Fatal(err)
		}
		return tag.RowsAffected() == 1
	}
	legacyView := func(wantClaimable, wantToolFence bool) {
		t.Helper()
		var claimable, fence bool
		err := pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM work_items WHERE session_id=$1
			AND kind='outputs_harvest' AND (state='queued' OR (state='active' AND lease_expires_at < now()))),
			EXISTS(SELECT 1 FROM work_items WHERE session_id=$1
			AND kind='outputs_harvest' AND state IN ('starting','active'))`, sid).Scan(&claimable, &fence)
		if err != nil || claimable != wantClaimable || fence != wantToolFence {
			t.Fatalf("legacy claimable/tool fence = %v/%v, want %v/%v: %v", claimable, fence, wantClaimable, wantToolFence, err)
		}
	}

	// A different legacy executor already holds a lease when the migration
	// begins. It must lose its permission to settle but keep its retry deadline.
	inFlight := pgtest.NewSessionInEnv(t, pool, env)
	var deadline time.Time
	err = pool.QueryRow(ctx, `INSERT INTO work_items(id,environment_id,session_id,kind,metadata,state,lease_expires_at)
		VALUES('work_inflight',$1,$2,'outputs_harvest','{"chain_grading":false}','active',now()+interval '1 hour')
		RETURNING lease_expires_at`, env, inFlight).Scan(&deadline)
	if err != nil {
		t.Fatal(err)
	}
	legacyEnqueue(false)
	legacyView(true, false)
	if err := store.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	var protected bool
	if err := pool.QueryRow(ctx, `SELECT state='starting' AND kind='outputs_harvest' AND lease_expires_at=$1
		FROM work_items WHERE id='work_inflight'`, deadline).Scan(&protected); err != nil || !protected {
		t.Fatalf("pre-upgrade lease protection = %v: %v", protected, err)
	}
	legacyView(false, false)
	if legacyEnqueue(true) {
		t.Fatal("legacy producer created a second live harvest")
	}
	// An expired initial lease makes reclaim deterministic without a sleep.
	first, err := q.Claim(ctx, queue.IdleOutputsHarvest, -time.Second)
	if err != nil || first == nil || first.Reclaimed {
		t.Fatalf("first claim: %+v, %v", first, err)
	}
	legacyView(false, true)
	second, err := q.Claim(ctx, queue.IdleOutputsHarvest, time.Minute)
	if err != nil || second == nil || !second.Reclaimed || second.ID != first.ID {
		t.Fatalf("reclaim: %+v, %v", second, err)
	}
	if err := q.Complete(ctx, pool, first); !errors.Is(err, queue.ErrLeaseLost) {
		t.Fatalf("complete with superseded lease: %v", err)
	}
	if err := q.Extend(ctx, second, time.Minute); err != nil {
		t.Fatal(err)
	}
	if err := q.RequeueAsGrading(ctx, pool, second); err != nil {
		t.Fatal(err)
	}
	legacyView(true, false)
	grading, err := q.Claim(ctx, queue.OutputsHarvest, time.Minute)
	if err != nil || grading == nil || grading.ID != first.ID || !grading.ChainGrading {
		t.Fatalf("promoted grading claim: %+v, %v", grading, err)
	}
	if err := q.Complete(ctx, pool, grading); err != nil {
		t.Fatal(err)
	}
	if !legacyEnqueue(false) {
		t.Fatal("completed harvest still holds the slot")
	}
	legacyView(false, false)
}
