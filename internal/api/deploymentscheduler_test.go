package api_test

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/api"
)

// scheduledBody is deploymentBody plus a schedule, the shape every scheduler
// test starts from.
func scheduledBody(agentID, envID, expr, tz string) map[string]any {
	body := deploymentBody(agentID, envID)
	body["schedule"] = map[string]any{"type": "cron", "expression": expr, "timezone": tz}
	return body
}

// setResumedAt rewinds schedule_resumed_at by direct SQL — the column is
// stamped from the database clock at create, so a test that drives fixed
// instants has to move the floor under them.
func setResumedAt(t *testing.T, s *tserver, deplID string, at time.Time) {
	t.Helper()
	if _, err := s.pool.Exec(t.Context(),
		`UPDATE deployments SET schedule_resumed_at = $1 WHERE id = $2`, at, deplID); err != nil {
		t.Fatal(err)
	}
}

// waitForStop bounds the wait for a loop goroutine to return, so a loop that
// misses its ctx.Done arm fails its own test rather than hanging the package
// until the binary's timeout takes every test's attribution with it.
func waitForStop(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Error("the loop did not stop with its context")
	}
}

// makeDue rewinds the schedule floor against the database's own clock, which
// is what a wall-clock loop test needs and setResumedAt above cannot give: that
// one takes an instant from the test host, and the loop compares against
// Postgres's now().
func makeDue(t *testing.T, s *tserver, deplID string) {
	t.Helper()
	if _, err := s.pool.Exec(t.Context(),
		`UPDATE deployments SET schedule_resumed_at = now() - interval '2 minutes' WHERE id = $1`, deplID); err != nil {
		t.Fatal(err)
	}
}

type schedRun struct {
	id          string
	scheduledAt time.Time
	sessionID   *string
	errType     *string
	succeededAt *time.Time
	createdAt   time.Time
}

// scheduledRuns reads a deployment's scheduled runs, oldest occurrence first.
func scheduledRuns(t *testing.T, s *tserver, deplID string) []schedRun {
	t.Helper()
	rows, err := s.pool.Query(t.Context(),
		`SELECT id, scheduled_at, session_id, error_type, succeeded_at, created_at
		   FROM deployment_runs
		  WHERE deployment_id = $1 AND trigger_type = 'schedule'
		  ORDER BY scheduled_at`, deplID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []schedRun
	for rows.Next() {
		var r schedRun
		if err := rows.Scan(&r.id, &r.scheduledAt, &r.sessionID, &r.errType, &r.succeededAt, &r.createdAt); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// fireCount reads the deployment.fires counter for one outcome (and, when
// non-empty, one error.type).
func fireCount(t *testing.T, rm metricdata.ResourceMetrics, outcome, errType string) int64 {
	t.Helper()
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != api.MetricDeploymentFires {
				continue
			}
			s, ok := m.Data.(metricdata.Sum[int64])
			if !ok {
				t.Fatalf("%s is %T, want an int64 sum", api.MetricDeploymentFires, m.Data)
			}
			for _, dp := range s.DataPoints {
				got := map[string]string{}
				for _, kv := range dp.Attributes.ToSlice() {
					got[string(kv.Key)] = kv.Value.String()
				}
				if got["outcome"] == outcome && (errType == "" || got["error.type"] == errType) {
					return dp.Value
				}
			}
		}
	}
	return 0
}

func skippedCount(t *testing.T, rm metricdata.ResourceMetrics) int64 {
	t.Helper()
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != api.MetricDeploymentOccurrencesSkipped {
				continue
			}
			s, ok := m.Data.(metricdata.Sum[int64])
			if !ok {
				t.Fatalf("%s is %T, want an int64 sum", api.MetricDeploymentOccurrencesSkipped, m.Data)
			}
			var total int64
			for _, dp := range s.DataPoints {
				total += dp.Value
			}
			return total
		}
	}
	return 0
}

// The happy path: a tick fires the single most recent due occurrence, the
// collapse of the older backlog is counted, the watermark stops a re-fire,
// and the session is the schedule's — deployment-linked and unattributed
// (plan §9's NULL created_by is the schedule's own; a manual run's caller is
// authenticated, a ticker is nobody).
func TestSchedulerFiresTheMostRecentDueOccurrence(t *testing.T) {
	collect := collectMetrics(t)
	s := newTestServer(t)
	agentID, envID := fixture(t, s)
	deplID := createDeployment(t, s, scheduledBody(agentID, envID, "0 9 * * *", "UTC"))["id"].(string)
	// Renamed before the tick, so the title check below tells the name the
	// deployment carries at the fire from the one it was created with (#678).
	const firedName = "Renamed order report"
	if code, res := s.do(http.MethodPost, "/v1/deployments/"+deplID,
		map[string]any{"name": firedName}); code != http.StatusOK {
		t.Fatalf("rename deployment: status %d, body %v", code, res)
	}
	setResumedAt(t, s, deplID, time.Date(2026, 3, 10, 0, 0, 0, 0, time.UTC))

	// Three occurrences are due (03-10, 03-11, 03-12, each 09:00); only the
	// most recent is inside the hour window, and it alone fires.
	now := time.Date(2026, 3, 12, 9, 0, 30, 0, time.UTC)
	if err := api.SchedulerTick(t.Context(), s.pool, now); err != nil {
		t.Fatalf("tick: %v", err)
	}

	runs := scheduledRuns(t, s, deplID)
	if len(runs) != 1 {
		t.Fatalf("got %d scheduled runs, want 1 (the most recent due occurrence only)", len(runs))
	}
	run := runs[0]
	if want := time.Date(2026, 3, 12, 9, 0, 0, 0, time.UTC); !run.scheduledAt.Equal(want) {
		t.Errorf("scheduled_at = %s, want the exact cron instant %s", run.scheduledAt, want)
	}
	if run.sessionID == nil || run.succeededAt == nil || run.errType != nil {
		t.Fatalf("run settled as session=%v succeeded=%v err=%v, want the success arm", run.sessionID, run.succeededAt, run.errType)
	}

	// The fired session: linked, titled with the deployment's name (#678),
	// running (initial events start the loop), and unattributed.
	var (
		sessDeplID, status *string
		createdBy          *string
		title              string
	)
	if err := s.pool.QueryRow(t.Context(),
		`SELECT deployment_id, status, created_by, title FROM sessions WHERE id = $1`, *run.sessionID).
		Scan(&sessDeplID, &status, &createdBy, &title); err != nil {
		t.Fatal(err)
	}
	if sessDeplID == nil || *sessDeplID != deplID {
		t.Errorf("session.deployment_id = %v, want %s", sessDeplID, deplID)
	}
	if title != firedName {
		t.Errorf("session.title = %q, want the deployment's name at the fire %q", title, firedName)
	}
	if status == nil || *status != "running" {
		t.Errorf("session.status = %v, want running", status)
	}
	if createdBy != nil {
		t.Errorf("session.created_by = %q, want NULL — the ticker has no principal", *createdBy)
	}

	// last_run_at is the run's created_at, live on the wire already.
	code, d := s.do(http.MethodGet, "/v1/deployments/"+deplID, nil)
	if code != http.StatusOK {
		t.Fatalf("get: %d %v", code, d)
	}
	lastRaw, _ := d["schedule"].(map[string]any)["last_run_at"].(string)
	last, err := time.Parse(time.RFC3339, lastRaw)
	if err != nil || !last.Equal(run.createdAt) {
		t.Errorf("last_run_at = %q (%v), want the run's created_at %s", lastRaw, err, run.createdAt)
	}

	// A later tick with no newer occurrence finds the watermark and fires
	// nothing.
	if err := api.SchedulerTick(t.Context(), s.pool, now.Add(30*time.Second)); err != nil {
		t.Fatalf("second tick: %v", err)
	}
	if runs := scheduledRuns(t, s, deplID); len(runs) != 1 {
		t.Fatalf("second tick grew the run list to %d; the watermark must stop a re-fire", len(runs))
	}

	rm := collect()
	if got := fireCount(t, rm, "created", ""); got != 1 {
		t.Errorf("fires{outcome=created} = %d, want 1", got)
	}
	if got := skippedCount(t, rm); got != 2 {
		t.Errorf("occurrences.skipped = %d, want 2 (03-10 and 03-11 collapsed)", got)
	}
}

// The catch-up window is what bounds a backlog: an occurrence older than it
// never fires, one inside it does.
func TestSchedulerCatchupWindowBoundsTheFire(t *testing.T) {
	restore := api.SetDeploymentCatchupWindowForTest(10 * time.Minute)
	defer restore()
	s := newTestServer(t)
	agentID, envID := fixture(t, s)
	deplID := createDeployment(t, s, scheduledBody(agentID, envID, "0 9 * * *", "UTC"))["id"].(string)
	setResumedAt(t, s, deplID, time.Date(2026, 3, 12, 0, 0, 0, 0, time.UTC))

	// 09:00 fell due 30 minutes ago against a 10-minute window: aged out,
	// never selected.
	if err := api.SchedulerTick(t.Context(), s.pool, time.Date(2026, 3, 12, 9, 30, 0, 0, time.UTC)); err != nil {
		t.Fatalf("tick: %v", err)
	}
	if runs := scheduledRuns(t, s, deplID); len(runs) != 0 {
		t.Fatalf("an occurrence outside the window fired: %v", runs)
	}

	// The same occurrence 5 minutes after its instant is inside the window.
	if err := api.SchedulerTick(t.Context(), s.pool, time.Date(2026, 3, 12, 9, 5, 0, 0, time.UTC)); err != nil {
		t.Fatalf("tick: %v", err)
	}
	runs := scheduledRuns(t, s, deplID)
	if len(runs) != 1 {
		t.Fatalf("got %d runs, want 1", len(runs))
	}
}

// Paused and archived deployments are not candidates, and an unpause resumes
// from the next occurrence: the one that fell due during the pause is behind
// the resume floor and never backfilled.
func TestSchedulerHonorsPauseArchiveAndTheResumeFloor(t *testing.T) {
	s := newTestServer(t)
	agentID, envID := fixture(t, s)
	deplID := createDeployment(t, s, scheduledBody(agentID, envID, "0 9 * * *", "UTC"))["id"].(string)
	setResumedAt(t, s, deplID, time.Date(2026, 3, 12, 0, 0, 0, 0, time.UTC))

	if code, res := s.do(http.MethodPost, "/v1/deployments/"+deplID+"/pause", nil); code != http.StatusOK {
		t.Fatalf("pause: %d %v", code, res)
	}
	if err := api.SchedulerTick(t.Context(), s.pool, time.Date(2026, 3, 12, 9, 0, 30, 0, time.UTC)); err != nil {
		t.Fatalf("tick: %v", err)
	}
	if runs := scheduledRuns(t, s, deplID); len(runs) != 0 {
		t.Fatalf("a paused deployment fired: %v", runs)
	}

	// Unpause stamps the resume floor from the database clock; pin it to a
	// fixed instant after the missed occurrence so the tick's math is
	// deterministic.
	if code, res := s.do(http.MethodPost, "/v1/deployments/"+deplID+"/unpause", nil); code != http.StatusOK {
		t.Fatalf("unpause: %d %v", code, res)
	}
	setResumedAt(t, s, deplID, time.Date(2026, 3, 12, 10, 0, 0, 0, time.UTC))
	if err := api.SchedulerTick(t.Context(), s.pool, time.Date(2026, 3, 12, 10, 30, 0, 0, time.UTC)); err != nil {
		t.Fatalf("tick: %v", err)
	}
	if runs := scheduledRuns(t, s, deplID); len(runs) != 0 {
		t.Fatalf("the occurrence missed during the pause was backfilled: %v", runs)
	}
	// The next occurrence after the resume floor fires normally.
	if err := api.SchedulerTick(t.Context(), s.pool, time.Date(2026, 3, 13, 9, 0, 30, 0, time.UTC)); err != nil {
		t.Fatalf("tick: %v", err)
	}
	runs := scheduledRuns(t, s, deplID)
	if len(runs) != 1 || !runs[0].scheduledAt.Equal(time.Date(2026, 3, 13, 9, 0, 0, 0, time.UTC)) {
		t.Fatalf("runs = %v, want exactly the 03-13 09:00 occurrence", runs)
	}

	// An archived deployment is no candidate at all.
	archID := createDeployment(t, s, scheduledBody(agentID, envID, "0 9 * * *", "UTC"))["id"].(string)
	setResumedAt(t, s, archID, time.Date(2026, 3, 12, 0, 0, 0, 0, time.UTC))
	if code, res := s.do(http.MethodPost, "/v1/deployments/"+archID+"/archive", nil); code != http.StatusOK {
		t.Fatalf("archive: %d %v", code, res)
	}
	if err := api.SchedulerTick(t.Context(), s.pool, time.Date(2026, 3, 12, 9, 0, 30, 0, time.UTC)); err != nil {
		t.Fatalf("tick: %v", err)
	}
	if runs := scheduledRuns(t, s, archID); len(runs) != 0 {
		t.Fatalf("an archived deployment fired: %v", runs)
	}
}

// Replicas do not share a tick: each drives its own instant. What keeps the
// fleet honest is that scheduled_at derives from the cron expression, never
// from the observing clock — three ticks at three instants, one run, and its
// scheduled_at is the exact cron instant none of the three clocks read.
func TestSchedulerClaimsAreExactlyOnceAcrossReplicas(t *testing.T) {
	s := newTestServer(t)
	agentID, envID := fixture(t, s)
	deplID := createDeployment(t, s, scheduledBody(agentID, envID, "0 12 * * *", "UTC"))["id"].(string)
	occurrence := time.Date(2026, 3, 12, 12, 0, 0, 0, time.UTC)
	setResumedAt(t, s, deplID, occurrence.Add(-time.Hour))

	for _, at := range []time.Time{
		occurrence.Add(-time.Second),     // not yet due
		occurrence.Add(2 * time.Second),  // fires
		occurrence.Add(59 * time.Second), // watermark holds
	} {
		if err := api.SchedulerTick(t.Context(), s.pool, at); err != nil {
			t.Fatalf("tick at %s: %v", at, err)
		}
	}
	runs := scheduledRuns(t, s, deplID)
	if len(runs) != 1 {
		t.Fatalf("got %d runs across three replica ticks, want exactly 1", len(runs))
	}
	if !runs[0].scheduledAt.Equal(occurrence) {
		t.Errorf("scheduled_at = %s, want the cron instant %s — never the observing clock's",
			runs[0].scheduledAt, occurrence)
	}
}

// A caller whose tick begins before the winner's transaction commits blocks
// on the uncommitted claim, times out, and reads that as a lost claim — a
// clean nil, never a unique violation escaping as an error.
func TestSchedulerConcurrentClaimLosesCleanly(t *testing.T) {
	restoreWait := api.SetDeploymentLockWaitForTest(300 * time.Millisecond)
	defer restoreWait()
	s := newTestServer(t)
	agentID, envID := fixture(t, s)
	deplID := createDeployment(t, s, scheduledBody(agentID, envID, "0 12 * * *", "UTC"))["id"].(string)
	occurrence := time.Date(2026, 3, 12, 12, 0, 0, 0, time.UTC)
	setResumedAt(t, s, deplID, occurrence.Add(-time.Hour))

	entered := make(chan struct{})
	release := make(chan struct{})
	var once bool
	restoreHook := api.SetDeploymentFireHookInFireForTest(func() error {
		// Only the first caller to win the claim reaches the savepoint; hold
		// it there so the second caller's whole fire runs against an
		// uncommitted claim.
		if !once {
			once = true
			close(entered)
			<-release
		}
		return nil
	})
	defer restoreHook()

	winnerErr := make(chan error, 1)
	go func() {
		winnerErr <- api.SchedulerTick(context.Background(), s.pool, occurrence.Add(2*time.Second))
	}()
	<-entered
	if err := api.SchedulerTick(t.Context(), s.pool, occurrence.Add(3*time.Second)); err != nil {
		t.Fatalf("the losing tick returned %v, want nil — a lost claim is not an error", err)
	}
	close(release)
	if err := <-winnerErr; err != nil {
		t.Fatalf("the winning tick returned %v", err)
	}

	runs := scheduledRuns(t, s, deplID)
	if len(runs) != 1 || runs[0].sessionID == nil {
		t.Fatalf("runs = %+v, want one settled success", runs)
	}
}

// A classified failure settles the run on its error arm and auto-pauses the
// deployment in the same commit — while last_run_at stays null, because the
// run never "actually started" a session (§8.1 entry 13's inferred half),
// and the savepoint rollback leaves no half-made session behind.
func TestSchedulerFireFailureSettlesAndPauses(t *testing.T) {
	collect := collectMetrics(t)
	s := newTestServer(t)
	agentID, envID := fixture(t, s)
	deplID := createDeployment(t, s, scheduledBody(agentID, envID, "0 9 * * *", "UTC"))["id"].(string)
	setResumedAt(t, s, deplID, time.Date(2026, 3, 10, 0, 0, 0, 0, time.UTC))
	if code, res := s.do(http.MethodPost, "/v1/environments/"+envID+"/archive", nil); code != http.StatusOK {
		t.Fatalf("archive environment: %d %v", code, res)
	}

	if err := api.SchedulerTick(t.Context(), s.pool, time.Date(2026, 3, 12, 9, 0, 10, 0, time.UTC)); err != nil {
		t.Fatalf("tick: %v", err)
	}

	runs := scheduledRuns(t, s, deplID)
	if len(runs) != 1 {
		t.Fatalf("got %d runs, want 1 — the claim is the committed row", len(runs))
	}
	run := runs[0]
	if run.sessionID != nil || run.succeededAt != nil {
		t.Errorf("a failed fire settled its success columns: session=%v succeeded=%v", run.sessionID, run.succeededAt)
	}
	if run.errType == nil || *run.errType != "environment_archived_error" {
		t.Fatalf("error_type = %v, want environment_archived_error", run.errType)
	}

	code, d := s.do(http.MethodGet, "/v1/deployments/"+deplID, nil)
	if code != http.StatusOK {
		t.Fatalf("get: %d %v", code, d)
	}
	if d["status"] != "paused" {
		t.Errorf("status = %v, want paused — a scheduled fire's classified failure auto-pauses", d["status"])
	}
	reason, _ := d["paused_reason"].(map[string]any)
	if reason["type"] != "error" {
		t.Errorf("paused_reason.type = %v, want error", reason["type"])
	}
	if inner, ok := reason["error"].(map[string]any); !ok || inner["type"] != "environment_archived_error" {
		t.Errorf("paused_reason.error = %v, want the run's own type", reason["error"])
	}
	if last := d["schedule"].(map[string]any)["last_run_at"]; last != nil {
		t.Errorf("last_run_at = %v, want null — the failed fire never started a session", last)
	}

	var sessions int
	if err := s.pool.QueryRow(t.Context(),
		`SELECT count(*) FROM sessions WHERE deployment_id = $1`, deplID).Scan(&sessions); err != nil {
		t.Fatal(err)
	}
	if sessions != 0 {
		t.Errorf("%d sessions survived the savepoint rollback, want 0", sessions)
	}

	rm := collect()
	if got := fireCount(t, rm, "failed", "environment_archived_error"); got != 1 {
		t.Errorf("fires{outcome=failed,error.type=environment_archived_error} = %d, want 1", got)
	}
}

// A deployment whose memory store was deleted after it was created fails each
// fire as classified, not as the 404 a session create answers the same store
// with (#668): the classified wrap around that 404 is what makes a manual run
// record session_resource_not_found_error on a 200, and a scheduled fire pause
// the deployment on it, as for every other classified type.
func TestDeletedMemoryStoreFailsAFireAsClassified(t *testing.T) {
	s := newTestServer(t)
	agentID, envID := fixture(t, s)
	storeID := createMemoryStore(t, s, "fire-store")
	body := scheduledBody(agentID, envID, "0 9 * * *", "UTC")
	body["resources"] = []any{map[string]any{"type": "memory_store", "memory_store_id": storeID}}
	deplID := createDeployment(t, s, body)["id"].(string)
	setResumedAt(t, s, deplID, time.Date(2026, 3, 10, 0, 0, 0, 0, time.UTC))
	if code, res := s.do(http.MethodDelete, "/v1/memory_stores/"+storeID, nil); code != http.StatusOK {
		t.Fatalf("delete store: %d %v", code, res)
	}

	run := runDeployment(t, s, deplID)
	re, _ := run["error"].(map[string]any)
	if run["session_id"] != nil || re["type"] != "session_resource_not_found_error" {
		t.Errorf("manual run = session %v, error %v; want no session and session_resource_not_found_error", run["session_id"], re)
	}
	// The run's own sentence, as the reference settled the same run
	// (2026-09-03 batch1 idx 116 `deployment.run.store-deleted`, #540) — not
	// the session create's 404, whose words a POST /v1/sessions keeps.
	if msg, _ := re["message"].(string); msg != "session creation rejected: a referenced resource was not found; check deployment configuration" {
		t.Errorf("error.message = %q, want the reference's run sentence", msg)
	}
	if code, d := s.do(http.MethodGet, "/v1/deployments/"+deplID, nil); code != http.StatusOK || d["status"] != "active" {
		t.Fatalf("after the manual run: %d %v, want active — only a scheduled fire pauses", code, d["status"])
	}

	if err := api.SchedulerTick(t.Context(), s.pool, time.Date(2026, 3, 12, 9, 0, 10, 0, time.UTC)); err != nil {
		t.Fatalf("tick: %v", err)
	}
	runs := scheduledRuns(t, s, deplID)
	if len(runs) != 1 || runs[0].errType == nil || *runs[0].errType != "session_resource_not_found_error" {
		t.Fatalf("scheduled runs = %+v, want one settled on session_resource_not_found_error", runs)
	}
	code, d := s.do(http.MethodGet, "/v1/deployments/"+deplID, nil)
	if code != http.StatusOK {
		t.Fatalf("get: %d %v", code, d)
	}
	reason, _ := d["paused_reason"].(map[string]any)
	inner, _ := reason["error"].(map[string]any)
	if d["status"] != "paused" || reason["type"] != "error" || inner["type"] != "session_resource_not_found_error" {
		t.Errorf("deployment = status %v, paused_reason %v; want paused on session_resource_not_found_error", d["status"], reason)
	}
}

// An unclassified failure rolls the whole transaction back: no run row, no
// pause, nothing in any list — the claim is released and the next tick fires
// the same occurrence. The pair with the classified case above is what pins
// the savepoint boundary: one rollback keeps the claim, the other releases it.
func TestSchedulerUnclassifiedFailureLeavesNoTrace(t *testing.T) {
	collect := collectMetrics(t)
	s := newTestServer(t)
	agentID, envID := fixture(t, s)
	deplID := createDeployment(t, s, scheduledBody(agentID, envID, "0 9 * * *", "UTC"))["id"].(string)
	setResumedAt(t, s, deplID, time.Date(2026, 3, 12, 0, 0, 0, 0, time.UTC))

	restore := api.SetDeploymentFireHookInFireForTest(func() error {
		return errors.New("the database blipped")
	})
	// Cleanup as well as the explicit restore below: a t.Fatal between the
	// two would otherwise leak the package-level hook into later tests.
	t.Cleanup(restore)
	now := time.Date(2026, 3, 12, 9, 0, 10, 0, time.UTC)
	if err := api.SchedulerTick(t.Context(), s.pool, now); err == nil {
		t.Fatal("tick returned nil; an abandoned fire must surface as the tick's error")
	}
	restore()

	if runs := scheduledRuns(t, s, deplID); len(runs) != 0 {
		t.Fatalf("an abandoned fire left a run row: %v", runs)
	}
	if code, d := s.do(http.MethodGet, "/v1/deployments/"+deplID, nil); code != http.StatusOK || d["status"] != "active" {
		t.Fatalf("deployment = %d %v, want active — unknown_error is deliberately never recorded", code, d["status"])
	}

	// The occurrence is still the most recent due one, so the next tick
	// retries it — the recovery the rollback bought.
	if err := api.SchedulerTick(t.Context(), s.pool, now.Add(30*time.Second)); err != nil {
		t.Fatalf("retry tick: %v", err)
	}
	runs := scheduledRuns(t, s, deplID)
	if len(runs) != 1 || runs[0].sessionID == nil {
		t.Fatalf("runs = %+v, want the retried occurrence settled as a success", runs)
	}

	rm := collect()
	if got := fireCount(t, rm, "abandoned", ""); got != 1 {
		t.Errorf("fires{outcome=abandoned} = %d, want 1", got)
	}
	if got := fireCount(t, rm, "created", ""); got != 1 {
		t.Errorf("fires{outcome=created} = %d, want 1 (the retry)", got)
	}
}

// The candidate scan and the fire are separate statements: an archive
// committed between them must stop the fire at the transaction's re-read —
// archive is terminal, and a session created after its 200 would break that.
func TestSchedulerArchiveBetweenScanAndFire(t *testing.T) {
	s := newTestServer(t)
	agentID, envID := fixture(t, s)
	deplID := createDeployment(t, s, scheduledBody(agentID, envID, "0 9 * * *", "UTC"))["id"].(string)
	setResumedAt(t, s, deplID, time.Date(2026, 3, 12, 0, 0, 0, 0, time.UTC))

	restore := api.SetDeploymentFireHookAfterBeginForTest(func() {
		if _, err := s.pool.Exec(context.Background(),
			`UPDATE deployments SET archived_at = now() WHERE id = $1`, deplID); err != nil {
			t.Errorf("archive in the window: %v", err)
		}
	})
	defer restore()

	if err := api.SchedulerTick(t.Context(), s.pool, time.Date(2026, 3, 12, 9, 0, 10, 0, time.UTC)); err != nil {
		t.Fatalf("tick: %v", err)
	}
	if runs := scheduledRuns(t, s, deplID); len(runs) != 0 {
		t.Fatalf("a fire outran the archive: %v", runs)
	}
	var sessions int
	if err := s.pool.QueryRow(t.Context(),
		`SELECT count(*) FROM sessions WHERE deployment_id = $1`, deplID).Scan(&sessions); err != nil {
		t.Fatal(err)
	}
	if sessions != 0 {
		t.Errorf("%d sessions exist for a deployment archived before its fire, want 0", sessions)
	}
}

// DST, both directions the arithmetic can go wrong. On a fall-back day a
// wall clock repeats: both instants are real occurrences with different
// scheduled_at values — which also exercises the timestamptz column, though
// only the catalog check in internal/store pins the DDL. Lord Howe's
// half-hour offset catches arithmetic that assumes whole hours.
func TestSchedulerDST(t *testing.T) {
	s := newTestServer(t)
	agentID, envID := fixture(t, s)

	// America/New_York falls back 2026-11-01: 01:30 EDT is 05:30Z, and the
	// repeated 01:30 EST an hour later is 06:30Z.
	nyID := createDeployment(t, s, scheduledBody(agentID, envID, "30 1 * * *", "America/New_York"))["id"].(string)
	setResumedAt(t, s, nyID, time.Date(2026, 11, 1, 4, 0, 0, 0, time.UTC))
	first := time.Date(2026, 11, 1, 5, 30, 0, 0, time.UTC)
	second := time.Date(2026, 11, 1, 6, 30, 0, 0, time.UTC)
	for _, at := range []time.Time{first.Add(30 * time.Second), second.Add(30 * time.Second)} {
		if err := api.SchedulerTick(t.Context(), s.pool, at); err != nil {
			t.Fatalf("tick at %s: %v", at, err)
		}
	}
	runs := scheduledRuns(t, s, nyID)
	if len(runs) != 2 {
		t.Fatalf("got %d runs on the fall-back day, want 2 — the repeated wall clock is two occurrences", len(runs))
	}
	if !runs[0].scheduledAt.Equal(first) || !runs[1].scheduledAt.Equal(second) {
		t.Errorf("scheduled_at = %s, %s; want %s, %s", runs[0].scheduledAt, runs[1].scheduledAt, first, second)
	}

	// Lord Howe summer time is +11:00 (its DST shift is itself half an
	// hour): 08:00 on 2026-01-15 is 21:00Z the previous day.
	lhID := createDeployment(t, s, scheduledBody(agentID, envID, "0 8 * * *", "Australia/Lord_Howe"))["id"].(string)
	occurrence := time.Date(2026, 1, 14, 21, 0, 0, 0, time.UTC)
	setResumedAt(t, s, lhID, occurrence.Add(-time.Hour))
	if err := api.SchedulerTick(t.Context(), s.pool, occurrence.Add(30*time.Second)); err != nil {
		t.Fatalf("tick: %v", err)
	}
	lhRuns := scheduledRuns(t, s, lhID)
	if len(lhRuns) != 1 || !lhRuns[0].scheduledAt.Equal(occurrence) {
		t.Fatalf("Lord Howe runs = %v, want one at exactly %s", lhRuns, occurrence)
	}
}

// The wall-clock test for the ticker: the production loop — ticker, database
// clock, candidate scan — fires on a tick. Everything else drives a fixed now.
//
// It takes two deployments to show that. The loop passes once before its first
// wait (#699), so a deployment due at startup proves only that the loop ran;
// with one subject a loop that passed at boot and then never consumed its
// ticker again would pass this test. The second is made due once the first has
// fired, after the startup pass has scanned, so only a tick can reach it.
func TestSchedulerTickerRuns(t *testing.T) {
	restore := api.SetDeploymentTickIntervalForTest(20 * time.Millisecond)
	defer restore()
	s := newTestServer(t)
	agentID, envID := fixture(t, s)
	waitForRun := func(id, what string) {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for len(scheduledRuns(t, s, id)) == 0 {
			if time.Now().After(deadline) {
				t.Fatalf("%s: no run row", what)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}

	deplID := createDeployment(t, s, scheduledBody(agentID, envID, "* * * * *", "UTC"))["id"].(string)
	makeDue(t, s, deplID)

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); api.StartDeploymentScheduler(ctx, s.pool, nil, nil, nil) }()
	defer func() { cancel(); waitForStop(t, done) }()

	waitForRun(deplID, "the loop never fired the occurrence that was due when it started")

	second := createDeployment(t, s, scheduledBody(agentID, envID, "* * * * *", "UTC"))["id"].(string)
	makeDue(t, s, second)
	waitForRun(second, "the ticker never fired an occurrence that fell due after the startup pass, so the loop passes once and then sleeps")
}

// TestSchedulerPassesBeforeItsFirstTick: the pass runs before the wait, not
// after it. The interval here is an hour, so an occurrence that fires inside
// this test can only have come from a pass taken at startup — and a ticker does
// not fire when it is created, so without that pass every restart costs the
// deployments a tick. Thirty seconds of latency is the documented design, but
// the fire lookup is clamped to now-deploymentCatchupWindow and cron.Due's
// lower bound is exclusive, so an occurrence that was inside the window when
// the process booted can be outside it one tick later: not late, not fired, and
// recorded nowhere (#699).
func TestSchedulerPassesBeforeItsFirstTick(t *testing.T) {
	restore := api.SetDeploymentTickIntervalForTest(time.Hour)
	defer restore()
	s := newTestServer(t)
	agentID, envID := fixture(t, s)
	deplID := createDeployment(t, s, scheduledBody(agentID, envID, "* * * * *", "UTC"))["id"].(string)
	makeDue(t, s, deplID)

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); api.StartDeploymentScheduler(ctx, s.pool, nil, nil, nil) }()
	defer func() { cancel(); waitForStop(t, done) }()

	deadline := time.Now().Add(15 * time.Second)
	for len(scheduledRuns(t, s, deplID)) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the loop is waiting out a first tick an hour away: a control plane that restarts more often than the catch-up window loses the occurrence it was restarting through")
		}
		time.Sleep(20 * time.Millisecond)
	}

	// And then it waits. A second deployment, made due only now, must sit until
	// the tick an hour away — a loop that passed without ever waiting would fire
	// it too and look identical from the runs above.
	other := createDeployment(t, s, scheduledBody(agentID, envID, "* * * * *", "UTC"))["id"].(string)
	makeDue(t, s, other)
	time.Sleep(500 * time.Millisecond)
	if runs := scheduledRuns(t, s, other); len(runs) != 0 {
		t.Errorf("a deployment made due after the startup pass fired %d run(s) within the interval: the loop is not waiting between passes", len(runs))
	}
}

// The pausing mapping is asserted on a property that can fail — every type
// the Go map would write is admitted by the migration's CHECK — rather than
// against a literal copy of itself. The reachable-path property is the arm
// tests': each classified arm asserts the recorded type. The two run-error
// types the pausing union omits must not be in the map: a pause carrying
// either is unrepresentable on the wire.
func TestSchedulerPausingTypesMatchTheMigrationCheck(t *testing.T) {
	s := newTestServer(t)
	var def string
	if err := s.pool.QueryRow(t.Context(), `
		SELECT pg_get_constraintdef(oid) FROM pg_constraint
		 WHERE conname = 'deployments_paused_error_type'`).Scan(&def); err != nil {
		t.Fatal(err)
	}
	types := api.DeploymentPausingErrorTypesForTest()
	if len(types) != 14 {
		t.Fatalf("the pausing map holds %d types, want the union's 14", len(types))
	}
	for _, typ := range types {
		if !strings.Contains(def, "'"+typ+"'") {
			t.Errorf("map type %q is not admitted by the CHECK: %s", typ, def)
		}
	}
	for _, omitted := range []string{"session_rate_limited_error", "session_creation_rejected_error"} {
		for _, typ := range types {
			if typ == omitted {
				t.Errorf("%s is in the pausing map; the paused-reason union omits it", omitted)
			}
		}
	}
}

func TestSchedulerAutoPauseSerializesClaimants(t *testing.T) {
	checkAutoPauseClaim(t, false)
}

func TestManualRunDuringScheduledAutoPause(t *testing.T) {
	checkAutoPauseClaim(t, true)
}

// A competing scheduler must wait without blocking the first one's
// auto-pause. A manual run may complete before that pause.
func checkAutoPauseClaim(t *testing.T, manual bool) {
	t.Helper()
	s := newTestServer(t)
	agent, env := fixture(t, s)
	id := createDeployment(t, s, scheduledBody(agent, env, "0 12 * * *", "UTC"))["id"].(string)
	at := time.Date(2026, 3, 12, 12, 0, 0, 0, time.UTC)
	setResumedAt(t, s, id, at.Add(-time.Hour))
	if code, body := s.do("POST", "/v1/environments/"+env+"/archive", nil); code != http.StatusOK {
		t.Fatalf("archive: %d %v", code, body)
	}
	seedQuota(t, s, "create", 298)
	key := s.managementKey()
	entered, release := make(chan struct{}), make(chan struct{})
	restore := api.SetDeploymentFireHookInFireForTest(func() error {
		select {
		case <-entered:
		default:
			close(entered)
		}
		<-release
		return nil
	})
	defer restore()
	tick := func(offset time.Duration) <-chan error {
		done := make(chan error, 1)
		go func() { done <- api.SchedulerTick(t.Context(), s.pool, at.Add(offset)) }()
		return done
	}
	first := tick(time.Second)
	select {
	case <-entered:
	case err := <-first:
		t.Fatalf("schedule quit early: %v", err)
	case <-time.After(10 * time.Second):
		close(release)
		<-first
		t.Fatal("scheduler did not start")
	}

	wantUsed := 299
	if manual {
		wantUsed++
		req := s.sendAsync("POST", "/v1/deployments/"+id+"/run", nil, map[string]string{"x-api-key": key})
		var got reply
		select {
		case got = <-req:
			close(release)
		case <-time.After(3 * time.Second):
			close(release)
			t.Error("manual run waited for a scheduled fire")
			got = awaitReply(t, req)
		}
		if got.err != nil || got.code != http.StatusOK || !strings.Contains(got.body, "environment_archived_error") {
			t.Errorf("manual: %d %s (%v)", got.code, got.body, got.err)
		}
	} else {
		other := tick(2 * time.Second)
		var waiting string
		var waitErr error
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
			waitErr = s.pool.QueryRow(t.Context(), `SELECT coalesce((SELECT query FROM pg_stat_activity
                WHERE datname=current_database() AND wait_event_type='Lock'
                AND (query LIKE '%take_management_request%' OR query LIKE '%FROM deployments%' OR query LIKE '%INSERT INTO deployment_runs%') LIMIT 1),'')`).Scan(&waiting)
			if waitErr != nil || waiting != "" {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		close(release)
		if waitErr != nil || !strings.Contains(waiting, "FROM deployments") {
			t.Errorf("expected deployment lock, saw %q (%v)", waiting, waitErr)
		}
		if err := <-other; err != nil {
			t.Error(err)
		}
	}
	if err := <-first; err != nil {
		t.Error(err)
	}
	if runs := scheduledRuns(t, s, id); len(runs) != 1 || runs[0].errType == nil || *runs[0].errType != "environment_archived_error" {
		t.Errorf("scheduled: %+v", runs)
	}
	if code, d := s.do("GET", "/v1/deployments/"+id, nil); code != http.StatusOK || d["status"] != "paused" {
		t.Errorf("expected paused, got %d %v", code, d["status"])
	}
	var used int
	if err := s.pool.QueryRow(t.Context(), `SELECT requests FROM management_rate_windows WHERE org_id='default' AND bucket='create'`).Scan(&used); err != nil || used != wantUsed {
		t.Fatalf("charged %d, want %d: %v", used, wantUsed, err)
	}
}

// The fire's re-read covers the scheduling state, not only archive/pause: an
// occurrence computed from a schedule that an update has since replaced, or
// one behind a resume floor a pause/unpause round-trip restamped, is stale —
// "missed triggers are not backfilled" — and the fire lets it go.
func TestSchedulerSchedulingStateChangeBetweenScanAndFire(t *testing.T) {
	s := newTestServer(t)
	agentID, envID := fixture(t, s)

	// A replaced expression: the tick computed 09:00 from the old schedule;
	// the fire finds a different one and stands down.
	exprID := createDeployment(t, s, scheduledBody(agentID, envID, "0 9 * * *", "UTC"))["id"].(string)
	setResumedAt(t, s, exprID, time.Date(2026, 3, 12, 0, 0, 0, 0, time.UTC))
	restore := api.SetDeploymentFireHookAfterBeginForTest(func() {
		if _, err := s.pool.Exec(context.Background(),
			`UPDATE deployments SET schedule_expression = '30 4 * * *' WHERE id = $1`, exprID); err != nil {
			t.Errorf("swap expression: %v", err)
		}
	})
	// Cleanup as well as the explicit restores in this test's sequence: a
	// t.Fatal between an install and its restore would otherwise leak the
	// package-level hook into later tests.
	t.Cleanup(restore)
	if err := api.SchedulerTick(t.Context(), s.pool, time.Date(2026, 3, 12, 9, 0, 30, 0, time.UTC)); err != nil {
		t.Fatalf("tick: %v", err)
	}
	restore()
	if runs := scheduledRuns(t, s, exprID); len(runs) != 0 {
		t.Fatalf("a fire ran an occurrence of a replaced schedule: %v", runs)
	}

	// A restamped resume floor: the occurrence fell behind it in the window
	// between the scan and the fire.
	floorID := createDeployment(t, s, scheduledBody(agentID, envID, "0 9 * * *", "UTC"))["id"].(string)
	setResumedAt(t, s, floorID, time.Date(2026, 3, 13, 0, 0, 0, 0, time.UTC))
	restore = api.SetDeploymentFireHookAfterBeginForTest(func() {
		// t.Errorf, not the t.Fatal-ing helper: the hook runs on a fire
		// goroutine, where Fatal's Goexit is documented misuse.
		if _, err := s.pool.Exec(context.Background(),
			`UPDATE deployments SET schedule_resumed_at = $1 WHERE id = $2`,
			time.Date(2026, 3, 13, 9, 30, 0, 0, time.UTC), floorID); err != nil {
			t.Errorf("restamp resume floor: %v", err)
		}
	})
	defer restore()
	if err := api.SchedulerTick(t.Context(), s.pool, time.Date(2026, 3, 13, 9, 0, 30, 0, time.UTC)); err != nil {
		t.Fatalf("tick: %v", err)
	}
	if runs := scheduledRuns(t, s, floorID); len(runs) != 0 {
		t.Fatalf("a fire ran an occurrence behind the restamped resume floor: %v", runs)
	}
	restore()

	// A replaced timezone alone — the same wall-clock expression names a
	// different instant under it, so the occurrence is equally stale.
	tzID := createDeployment(t, s, scheduledBody(agentID, envID, "0 9 * * *", "UTC"))["id"].(string)
	setResumedAt(t, s, tzID, time.Date(2026, 3, 14, 0, 0, 0, 0, time.UTC))
	restore = api.SetDeploymentFireHookAfterBeginForTest(func() {
		if _, err := s.pool.Exec(context.Background(),
			`UPDATE deployments SET schedule_timezone = 'America/New_York' WHERE id = $1`, tzID); err != nil {
			t.Errorf("swap timezone: %v", err)
		}
	})
	defer restore()
	if err := api.SchedulerTick(t.Context(), s.pool, time.Date(2026, 3, 14, 9, 0, 30, 0, time.UTC)); err != nil {
		t.Fatalf("tick: %v", err)
	}
	if runs := scheduledRuns(t, s, tzID); len(runs) != 0 {
		t.Fatalf("a fire ran an occurrence of a replaced timezone: %v", runs)
	}
}

// The two lost-race codes part ways past the claim phase, and each half is
// pinned: a synthetic 40P01 from inside the fire is the quiet retry a
// deadlock victim earns (its transaction committed nothing), while a 55P03
// there is a diagnosable contention fault and must surface as a counted
// abandonment — swallowing it would make a wedged environment row
// indistinguishable from "nothing was due".
func TestSchedulerLostRaceShapesPastTheClaim(t *testing.T) {
	collect := collectMetrics(t)
	s := newTestServer(t)
	agentID, envID := fixture(t, s)
	deplID := createDeployment(t, s, scheduledBody(agentID, envID, "0 9 * * *", "UTC"))["id"].(string)
	setResumedAt(t, s, deplID, time.Date(2026, 3, 12, 0, 0, 0, 0, time.UTC))
	now := time.Date(2026, 3, 12, 9, 0, 10, 0, time.UTC)

	restore := api.SetDeploymentFireHookInFireForTest(func() error {
		return &pgconn.PgError{Code: "40P01", Message: "deadlock detected"}
	})
	// Cleanup as well as the explicit restores between phases: a t.Fatal in
	// either phase would otherwise leak the package-level hook.
	t.Cleanup(restore)
	if err := api.SchedulerTick(t.Context(), s.pool, now); err != nil {
		t.Errorf("a deadlock victim surfaced as the tick's error: %v", err)
	}
	restore()
	if runs := scheduledRuns(t, s, deplID); len(runs) != 0 {
		t.Fatalf("a deadlock victim left a run row: %v", runs)
	}

	restore = api.SetDeploymentFireHookInFireForTest(func() error {
		return &pgconn.PgError{Code: "55P03", Message: "lock timeout"}
	})
	t.Cleanup(restore)
	if err := api.SchedulerTick(t.Context(), s.pool, now.Add(30*time.Second)); err == nil {
		t.Error("a deep lock timeout returned nil; it must surface as a counted abandonment")
	}
	restore()
	if runs := scheduledRuns(t, s, deplID); len(runs) != 0 {
		t.Fatalf("an abandoned fire left a run row: %v", runs)
	}
	if got := fireCount(t, collect(), "abandoned", ""); got != 1 {
		t.Errorf("fires{outcome=abandoned} = %d, want 1 (the 55P03, not the 40P01)", got)
	}
}

// The uncapped skipped branch — a floor already inside the window — computes
// the exact count from the due list, no saturating walk involved.
func TestSchedulerSteadyStateSkippedCountIsExact(t *testing.T) {
	collect := collectMetrics(t)
	s := newTestServer(t)
	agentID, envID := fixture(t, s)
	deplID := createDeployment(t, s, scheduledBody(agentID, envID, "*/10 * * * *", "UTC"))["id"].(string)
	setResumedAt(t, s, deplID, time.Date(2026, 3, 12, 9, 0, 0, 0, time.UTC))

	// The floor (09:00) is 35 minutes old against a one-hour window, so the
	// clamp never engages; 09:10 and 09:20 collapse under the 09:30 fire.
	if err := api.SchedulerTick(t.Context(), s.pool, time.Date(2026, 3, 12, 9, 35, 30, 0, time.UTC)); err != nil {
		t.Fatalf("tick: %v", err)
	}
	runs := scheduledRuns(t, s, deplID)
	if len(runs) != 1 || !runs[0].scheduledAt.Equal(time.Date(2026, 3, 12, 9, 30, 0, 0, time.UTC)) {
		t.Fatalf("runs = %v, want exactly the 09:30 occurrence", runs)
	}
	if got := skippedCount(t, collect()); got != 2 {
		t.Errorf("occurrences.skipped = %d, want the exact 2", got)
	}
}

// An idle sweep exports no span at all — 2,880 empty root traces a day per
// replica would bury the fires an operator looks for — while a firing sweep
// roots deployment.tick with its deployment.fire child.
func TestSchedulerIdleTickExportsNoSpan(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder)))
	t.Cleanup(func() { otel.SetTracerProvider(prev) })

	s := newTestServer(t)
	agentID, envID := fixture(t, s)
	deplID := createDeployment(t, s, scheduledBody(agentID, envID, "0 9 * * *", "UTC"))["id"].(string)

	// Nothing is due: the resume floor (stamped at create, "now") is not
	// before this past instant, so the candidate contributes no fire.
	if err := api.SchedulerTick(t.Context(), s.pool, time.Date(2026, 3, 12, 9, 0, 30, 0, time.UTC)); err != nil {
		t.Fatalf("idle tick: %v", err)
	}
	names := map[string]int{}
	for _, sp := range recorder.Ended() {
		names[sp.Name()]++
	}
	if names["deployment.tick"] != 0 || names["deployment.fire"] != 0 {
		t.Fatalf("an idle sweep exported scheduler spans: %v", names)
	}

	setResumedAt(t, s, deplID, time.Date(2026, 3, 12, 0, 0, 0, 0, time.UTC))
	if err := api.SchedulerTick(t.Context(), s.pool, time.Date(2026, 3, 12, 9, 0, 30, 0, time.UTC)); err != nil {
		t.Fatalf("firing tick: %v", err)
	}
	names = map[string]int{}
	for _, sp := range recorder.Ended() {
		names[sp.Name()]++
	}
	if names["deployment.tick"] != 1 || names["deployment.fire"] != 1 {
		t.Fatalf("a firing sweep exported %v, want one deployment.tick and one deployment.fire", names)
	}
}

// One poisoned schedule costs its own deployment its fires, never the
// fleet's: a stored timezone the walk cannot load (a tzdata bump, a
// hand-written migration — create and update refuse it, so only SQL can
// plant it) surfaces as the tick's error while every healthy deployment
// still fires.
func TestSchedulerOnePoisonedScheduleDoesNotStopTheSweep(t *testing.T) {
	s := newTestServer(t)
	agentID, envID := fixture(t, s)
	healthyID := createDeployment(t, s, scheduledBody(agentID, envID, "0 9 * * *", "UTC"))["id"].(string)
	setResumedAt(t, s, healthyID, time.Date(2026, 3, 12, 0, 0, 0, 0, time.UTC))
	poisonedID := createDeployment(t, s, scheduledBody(agentID, envID, "0 9 * * *", "UTC"))["id"].(string)
	setResumedAt(t, s, poisonedID, time.Date(2026, 3, 12, 0, 0, 0, 0, time.UTC))
	if _, err := s.pool.Exec(t.Context(),
		`UPDATE deployments SET schedule_timezone = 'Not/AZone' WHERE id = $1`, poisonedID); err != nil {
		t.Fatal(err)
	}

	err := api.SchedulerTick(t.Context(), s.pool, time.Date(2026, 3, 12, 9, 0, 30, 0, time.UTC))
	if err == nil {
		t.Error("tick returned nil; the poisoned row must surface, not vanish")
	}
	if runs := scheduledRuns(t, s, healthyID); len(runs) != 1 {
		t.Fatalf("the healthy deployment got %d runs, want 1 — a poisoned sibling must not stop the sweep", len(runs))
	}
	if runs := scheduledRuns(t, s, poisonedID); len(runs) != 0 {
		t.Fatalf("the poisoned deployment fired: %v", runs)
	}
}

// A cold backlog is bounded twice over: the fire lookup is clamped to the
// catch-up window (a months-old */1 schedule must not walk every minute since
// its creation on every tick), and the skipped count saturates at the scan
// cap rather than enumerating the backlog exactly.
func TestSchedulerColdStartBacklogIsBoundedAndSaturates(t *testing.T) {
	collect := collectMetrics(t)
	s := newTestServer(t)
	agentID, envID := fixture(t, s)
	deplID := createDeployment(t, s, scheduledBody(agentID, envID, "* * * * *", "UTC"))["id"].(string)
	setResumedAt(t, s, deplID, time.Date(2026, 1, 26, 0, 0, 0, 0, time.UTC))

	start := time.Now()
	if err := api.SchedulerTick(t.Context(), s.pool, time.Date(2026, 3, 12, 9, 0, 30, 0, time.UTC)); err != nil {
		t.Fatalf("tick: %v", err)
	}
	if took := time.Since(start); took > 30*time.Second {
		t.Errorf("tick over a 45-day backlog took %s; the clamp exists so it never walks the backlog", took)
	}
	runs := scheduledRuns(t, s, deplID)
	if len(runs) != 1 || !runs[0].scheduledAt.Equal(time.Date(2026, 3, 12, 9, 0, 0, 0, time.UTC)) {
		t.Fatalf("runs = %v, want exactly the most recent occurrence", runs)
	}
	if got := skippedCount(t, collect()); got != int64(api.DeploymentSkipScanCapForTest()) {
		t.Errorf("occurrences.skipped = %d, want the saturated cap %d", got, api.DeploymentSkipScanCapForTest())
	}
}

func TestSchedulerQuotaLockError(t *testing.T) {
	restore := api.SetDeploymentLockWaitForTest(120 * time.Millisecond)
	defer restore()
	s := newTestServer(t)
	agent, env := fixture(t, s)
	id := createDeployment(t, s, scheduledBody(agent, env, "0 12 * * *", "UTC"))["id"].(string)
	at := time.Date(2026, 3, 12, 12, 0, 0, 0, time.UTC)
	setResumedAt(t, s, id, at.Add(-time.Hour))
	seedQuota(t, s, "create", 299)
	ctx := t.Context()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `SELECT 1 FROM management_rate_windows WHERE org_id='default' AND bucket='create' FOR UPDATE`); err != nil {
		t.Fatal(err)
	}
	tickCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	err = api.SchedulerTick(tickCtx, s.pool, at.Add(time.Second))
	var dbErr *pgconn.PgError
	if !errors.As(err, &dbErr) || dbErr.Code != "55P03" {
		t.Errorf("quota lock error: %v, want 55P03", err)
	}
	if runs := scheduledRuns(t, s, id); len(runs) != 0 {
		t.Fatalf("failed tick wrote a run: %+v", runs)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if err := api.SchedulerTick(ctx, s.pool, at.Add(15*time.Second)); err != nil {
		t.Fatal(err)
	}
	if runs := scheduledRuns(t, s, id); len(runs) != 1 || runs[0].sessionID == nil {
		t.Fatalf("lost quota or claim on retry: %+v", runs)
	}
}

// Stall the manual run just after it locks the deployment. A scheduled
// fire can use the same configuration, but archive must wait for both.
func TestSchedulerSharesDeploymentWithManualRun(t *testing.T) {
	restore := api.SetDeploymentLockWaitForTest(1200 * time.Millisecond)
	defer restore()
	s := newTestServer(t)
	agent, env := fixture(t, s)
	id := createDeployment(t, s, scheduledBody(agent, env, "0 12 * * *", "UTC"))["id"].(string)
	at := time.Date(2026, 3, 12, 12, 0, 0, 0, time.UTC)
	setResumedAt(t, s, id, at.Add(-time.Hour))
	seedQuota(t, s, "create", 298)
	before := sessionCount(t, s)
	ctx := t.Context()
	if _, err := s.pool.Exec(ctx, `
       CREATE FUNCTION wait_manual_run() RETURNS trigger LANGUAGE plpgsql AS $$
       BEGIN
          PERFORM pg_advisory_xact_lock(912, 46);
          RETURN NEW;
       END $$;
       CREATE TRIGGER hold_manual BEFORE INSERT ON deployment_runs
       FOR EACH ROW WHEN (NEW.trigger_type = 'manual') EXECUTE FUNCTION wait_manual_run()`); err != nil {
		t.Fatal(err)
	}
	block, err := s.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer block.Rollback(ctx)
	if _, err := block.Exec(ctx, `SELECT pg_advisory_xact_lock(912, 46)`); err != nil {
		t.Fatal(err)
	}
	key := map[string]string{"x-api-key": s.managementKey()}
	path := "/v1/deployments/" + id
	req := s.sendAsync("POST", path+"/run", nil, key)
	manualPID := waitUntilBlockedOnALock(t, s.pool, int(block.Conn().PgConn().PID()), req)
	if err := api.SchedulerTick(ctx, s.pool, at.Add(time.Second)); err != nil {
		t.Error(err)
	}
	if runs := scheduledRuns(t, s, id); len(runs) != 1 || runs[0].sessionID == nil || runs[0].errType != nil {
		t.Errorf("manual run prevented scheduled fire: %+v", runs)
	}
	archive := s.sendAsync("POST", path+"/archive", nil, key)
	waitUntilBlockedOnALock(t, s.pool, manualPID, archive)
	if err := block.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if got := awaitReply(t, req); got.err != nil || got.code != http.StatusOK || !strings.Contains(got.body, "sesn_") {
		t.Errorf("manual run: %d %s %v", got.code, got.body, got.err)
	}
	if got := awaitReply(t, archive); got.err != nil || got.code != http.StatusOK {
		t.Errorf("archive: %d %s %v", got.code, got.body, got.err)
	}
	if n := sessionCount(t, s); n != before+2 {
		t.Errorf("got %d new sessions, want 2", n-before)
	}
	var used int
	if err := s.pool.QueryRow(ctx, `SELECT requests FROM management_rate_windows WHERE org_id='default' AND bucket='create'`).Scan(&used); err != nil || used != 300 {
		t.Errorf("usage %d, want 300: %v", used, err)
	}
	code, body := s.do("POST", path+"/run", nil)
	wantErrMsg(t, code, body, http.StatusBadRequest, "invalid_request_error", "Cannot modify archived deployment")
}

func TestSchedulerRevokedQuota(t *testing.T) {
	for _, tc := range []struct {
		name         string
		used, want   int
		lock, reject bool
	}{
		{name: "available", used: 298, want: 299},
		{name: "full and locked", used: 300, want: 300, lock: true},
		{name: "counter timeout", used: 298, want: 298, lock: true},
		{name: "other counter error", used: 298, want: 298, reject: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wait := 120 * time.Millisecond
			// An already-full window must settle without waiting for the row or its timeout.
			if tc.used == 300 {
				wait = 10 * time.Second
			}
			t.Cleanup(api.SetDeploymentLockWaitForTest(wait))
			ctx := t.Context()
			s := newTestServer(t)
			agent, env := fixture(t, s)
			id := createDeployment(t, s, scheduledBody(agent, env, "* * * * *", "UTC"))["id"].(string)
			at := time.Date(2026, 3, 12, 12, 0, 0, 0, time.UTC)
			setResumedAt(t, s, id, at.Add(-time.Minute))
			if _, err := s.pool.Exec(ctx, `UPDATE deployments SET initiator_principal_id=NULL, created_by=NULL WHERE id=$1`, id); err != nil {
				t.Fatal(err)
			}
			seedQuota(t, s, "create", tc.used)
			before := sessionCount(t, s)
			if tc.reject {
				if _, err := s.pool.Exec(ctx, `ALTER TABLE management_rate_windows ADD CONSTRAINT reject_charge CHECK (bucket <> 'create' OR requests <= 298)`); err != nil {
					t.Fatal(err)
				}
			}
			if tc.lock {
				block, err := s.pool.Begin(ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer block.Rollback(ctx)
				if _, err := block.Exec(ctx, `SELECT 1 FROM management_rate_windows WHERE org_id='default' AND bucket='create' FOR UPDATE`); err != nil {
					t.Fatal(err)
				}
			}
			tickCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			defer cancel()
			err := api.SchedulerTick(tickCtx, s.pool, at.Add(time.Second))
			var used int
			var paused bool
			var reason *string
			if dbErr := s.pool.QueryRow(ctx, `SELECT requests,paused_at IS NOT NULL,paused_error_type
    FROM deployments d JOIN management_rate_windows w ON w.org_id=d.org_id
    WHERE d.id=$1 AND w.org_id='default' AND w.bucket='create'`, id).Scan(&used, &paused, &reason); dbErr != nil {
				t.Fatal(dbErr)
			}
			if used != tc.want || sessionCount(t, s) != before {
				t.Fatalf("used=%d want %d, sessions created=%d", used, tc.want, sessionCount(t, s)-before)
			}
			runs := scheduledRuns(t, s, id)
			if tc.reject {
				pgErr, ok := errors.AsType[*pgconn.PgError](err)
				if !ok || pgErr.Code != "23514" || pgErr.ConstraintName != "reject_charge" || len(runs) != 0 || paused {
					t.Fatalf("counter error=%v runs=%d paused=%t", err, len(runs), paused)
				}
				return
			}
			if err != nil || !paused || reason == nil || *reason != "unknown_error" || len(runs) != 1 {
				t.Fatalf("withdrawal: tick=%v paused=%t reason=%v runs=%d", err, paused, reason, len(runs))
			}
			r := runs[0]
			if !r.scheduledAt.Equal(at) || r.errType == nil || *r.errType != "unknown_error" || r.sessionID != nil || r.succeededAt != nil {
				t.Fatalf("withdrawal run: %+v", r)
			}
			if err := api.SchedulerTick(tickCtx, s.pool, at.Add(time.Minute+time.Second)); err != nil || len(scheduledRuns(t, s, id)) != 1 {
				t.Fatalf("paused deployment fired again: %v", err)
			}
		})
	}
}
