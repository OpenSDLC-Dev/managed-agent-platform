package brain

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/pgtest"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/provider"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/queue"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sessioncost"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/workspace"
)

// A refusal may have crossed an admission or a lease handoff. Only the
// current holder of an unadmitted call can tell the user no request ran.
func TestSpendRefusalRequiresUnadmittedClaim(t *testing.T) {
	for _, source := range []string{"metadata", "response"} {
		for _, state := range []string{"refused", "other-generation", "expired", "pending", "unmetered", "settled"} {
			t.Run(source+"/"+state, func(t *testing.T) {
				pool := pgtest.NewPool(t)
				sid, eid := pgtest.NewSession(t, pool, "cloud")
				b := New(pool, nil, nil, Config{})
				ctx := workspace.WithID(t.Context(), workspace.Default)
				exec := func(sql string, args ...any) {
					t.Helper()
					if _, err := pool.Exec(ctx, sql, args...); err != nil {
						t.Fatal(err)
					}
				}
				exec("UPDATE sessions SET status='running' WHERE id=$1", sid)
				exec("UPDATE session_threads SET status='running' WHERE session_id=$1", sid)
				if _, err := b.queue.Enqueue(ctx, pool, eid, sid, queue.ModelTurn); err != nil {
					t.Fatal(err)
				}
				item, err := b.queue.Claim(ctx, queue.ModelTurn, time.Minute)
				if err != nil || item == nil {
					t.Fatalf("claim: %v", err)
				}

				gen := item.InferenceGeneration
				if state == "other-generation" {
					gen--
				}
				cause := errors.New("limit reached")
				if source == "metadata" {
					exec(`UPDATE work_items SET metadata=metadata || jsonb_build_object(
        'spend_refusal_generation',$2::bigint,'spend_refusal_message','limit reached')
        WHERE id=$1`, item.ID, gen)
				} else {
					cause = fmt.Errorf("stream failed: %w", &provider.SpendRefusal{
						CallID: sessioncost.CallID(item.ID.String(), gen), Message: cause.Error(),
					})
				}

				var wantEntries int
				switch state {
				case "pending", "unmetered", "settled":
					wantEntries = 1
					exec(`INSERT INTO session_cost_entries(workspace_id,session_id,kind,source_id,gateway_request,rates,settled,units)
       VALUES($1,$2,'model',$3,'req','{}',$4,CASE WHEN $5 THEN 42 END)`,
						item.WorkspaceID, sid, sessioncost.CallID(item.ID.String(), gen), state != "pending", state == "settled")
				case "expired":
					err := pool.QueryRow(ctx, `UPDATE work_items SET lease_expires_at=clock_timestamp()-interval '1 second'
      WHERE id=$1 RETURNING lease_expires_at`, item.ID).Scan(&item.Lease)
					if err != nil {
						t.Fatal(err)
					}
				}
				paused, err := b.pauseAfterRefusal(ctx, item, nil, cause)
				if state == "expired" {
					if !errors.Is(err, queue.ErrLeaseLost) {
						t.Fatalf("lease error: %v", err)
					}
				} else if err != nil {
					t.Fatal(err)
				}
				var awaiting, active bool
				var entries int
				err = pool.QueryRow(ctx, `SELECT t.awaiting_tool_message,w.state='active',
      (SELECT count(*) FROM session_cost_entries WHERE session_id=t.session_id AND settled=$2
        AND units IS NOT DISTINCT FROM CASE WHEN $3 THEN 42 END)
      FROM session_threads t JOIN work_items w ON w.session_id=t.session_id WHERE w.id=$1`,
					item.ID, state != "pending", state == "settled").Scan(&awaiting, &active, &entries)
				if err != nil {
					t.Fatal(err)
				}
				if paused != (state == "refused") || awaiting != paused || active == paused || entries != wantEntries {
					t.Fatalf("paused=%v awaiting=%v active=%v intact entries=%d, want %d", paused, awaiting, active, entries, wantEntries)
				}
			})
		}
	}
}
