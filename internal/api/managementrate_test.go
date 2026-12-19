package api_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	sdk "github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/api"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/blob"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/pgtest"
	"github.com/jackc/pgx/v5/pgconn"
)

// Give each case a fresh window with a known number of requests.
func seedQuota(t *testing.T, s *tserver, bucket string, used int) {
	t.Helper()
	if _, err := s.pool.Exec(t.Context(), `INSERT INTO management_rate_windows(org_id,bucket,window_start,requests)
        VALUES ('default',$1,clock_timestamp(),$2) ON CONFLICT(org_id,bucket) DO UPDATE
        SET window_start=excluded.window_start,requests=excluded.requests`, bucket, used); err != nil {
		t.Fatal(err)
	}
}

func TestManagementQuotasAcrossWorkspaces(t *testing.T) {
	first := newTestServer(t)
	second := secondWorkspace(t, first)
	_, sid, worker := selfHostedWorker(t, first, "quota-worker")
	roundTrip := func(s *tserver, method, path string, body any, want, limit, left int) {
		t.Helper()
		r := s.doRaw(method, path, body, map[string]string{"x-api-key": s.managementKey()})
		status, result := s.decode(r)
		if status != want {
			t.Fatalf("%s %s: %d, want %d, body %v", method, path, status, want, result)
		}
		if r.Header.Get("anthropic-ratelimit-requests-limit") != strconv.Itoa(limit) || r.Header.Get("anthropic-ratelimit-requests-remaining") != strconv.Itoa(left) {
			t.Fatalf("unexpected limits for %s: %v", path, r.Header)
		}
		if _, err := time.Parse(time.RFC3339, r.Header.Get("anthropic-ratelimit-requests-reset")); err != nil {
			t.Fatal(err)
		}
		if status == http.StatusTooManyRequests {
			wantErr(t, status, result, http.StatusTooManyRequests, "rate_limit_error")
			wait, err := strconv.Atoi(r.Header.Get("Retry-After"))
			if err != nil || wait < 1 || wait > 60 || result["type"] != "error" || r.Header.Get("request-id") == "" {
				t.Fatalf("bad 429 envelope or headers: %v %v", result, r.Header)
			}
		} else if r.Header.Get("Retry-After") != "" {
			t.Error("retry header on accepted request")
		}
	}
	seedQuota(t, first, "create", 299)
	roundTrip(first, "POST", "/v1/environments", map[string]any{"name": "last"}, 200, 300, 0)
	roundTrip(second, "POST", "/%761/%61gents", nil, 429, 300, 0)
	roundTrip(first, "POST", "/v1/sessions", nil, 429, 300, 0)
	seedQuota(t, first, "other", 1199)
	roundTrip(second, "GET", "/v1/agents", nil, 200, 1200, 0)
	roundTrip(first, "POST", "/v1/agents/agent_missing/archive", nil, 429, 1200, 0)
	roundTrip(first, "GET", "/v1/sessions/"+sid+"/events", nil, 429, 1200, 0)
	roundTrip(first, "GET", "/v1/sessions/"+sid+"/events/stream", nil, 429, 1200, 0)
	if code, _ := first.decode(first.doRaw("GET", "/v1/sessions/"+sid+"/events", nil, map[string]string{"Authorization": "Bearer " + worker})); code != 200 {
		t.Fatalf("worker consumed management quota: %d", code)
	}
	if code, _ := first.decode(first.doRaw("GET", "/v1/agents", nil, nil)); code != 401 {
		t.Fatalf("unauthenticated response %d", code)
	}
	seedQuota(t, first, "memory", 29999)
	roundTrip(first, "GET", "/v1/memory_stores", nil, 200, 30000, 0)
	roundTrip(second, "POST", "/v1/memory_stores", nil, 429, 30000, 0)
	roundTrip(first, "GET", "/v1/memory_stores/mem_missing/memories", nil, 429, 30000, 0)
	client := sdk.NewClient(option.WithoutEnvironmentDefaults(), option.WithBaseURL(second.url), option.WithAPIKey(second.managementKey()), option.WithMaxRetries(0))
	_, err := client.Beta.Agents.List(t.Context(), sdk.BetaAgentListParams{})
	var refused *sdk.Error
	if !errors.As(err, &refused) || refused.StatusCode != 429 || refused.Response.Header.Get("Retry-After") == "" {
		t.Fatalf("SDK refusal: %v", err)
	}
	if _, err := first.pool.Exec(t.Context(), `UPDATE management_rate_windows SET window_start=clock_timestamp()-interval '2 minutes' WHERE bucket='other'`); err != nil {
		t.Fatal(err)
	}
	roundTrip(first, "GET", "/v1/agents", nil, 200, 1200, 1199)
	roundTrip(second, "GET", "/v1/memory_stores", nil, 429, 30000, 0)
}

func TestManagementQuotaConcurrentLastSlot(t *testing.T) {
	s := newTestServer(t)
	seedQuota(t, s, "other", 1199)
	pgtest.DefaultRepeatableRead(t, s.pool)
	const clients = 12
	start := make(chan struct{})
	done := make(chan int, clients)
	h := map[string]string{"x-api-key": s.managementKey()}
	for range clients {
		go func() {
			<-start
			r, err := s.roundTrip(t.Context(), "GET", "/v1/agents", nil, h)
			if err != nil {
				done <- 0
				return
			}
			r.Body.Close()
			done <- r.StatusCode
		}()
	}
	close(start)
	results := map[int]int{}
	for range clients {
		results[<-done]++
	}
	if results[200] != 1 || results[429] != clients-1 {
		t.Errorf("concurrent responses: %v", results)
	}
}

func TestDeploymentRunsShareCreationQuota(t *testing.T) {
	s := newTestServer(t)
	agent, env := fixture(t, s)
	id := createDeployment(t, s, scheduledBody(agent, env, "* * * * *", "UTC"))["id"].(string)
	at := time.Date(2026, 3, 12, 12, 0, 0, 0, time.UTC)
	setResumedAt(t, s, id, at.Add(-time.Minute))
	seedQuota(t, s, "create", 299)
	if run := runDeployment(t, s, id); run["session_id"] == nil {
		t.Fatalf("last slot denied: %v", run)
	}
	if status, res := s.do("POST", "/v1/sessions", map[string]any{"agent": agent, "environment_id": env}); status != 429 {
		t.Fatalf("direct create after manual: %d %v", status, res)
	}
	before := sessionCount(t, s)
	rejected := runDeployment(t, s, id)
	detail, _ := rejected["error"].(map[string]any)
	if rejected["session_id"] != nil || detail["type"] != "session_rate_limited_error" {
		t.Fatalf("manual refusal %v", rejected)
	}
	tick := func(when time.Time) {
		t.Helper()
		if err := api.SchedulerTick(t.Context(), s.pool, when); err != nil {
			t.Fatal(err)
		}
	}
	tick(at)
	tick(at.Add(time.Second))
	runs := scheduledRuns(t, s, id)
	if len(runs) != 1 || runs[0].errType == nil || *runs[0].errType != "session_rate_limited_error" || runs[0].sessionID != nil || sessionCount(t, s) != before {
		t.Fatalf("rate-limited tick: %+v", runs)
	}
	seedQuota(t, s, "create", 298)
	// An abandoned transaction must leave both slots for the retry and manual run.
	restore := api.SetDeploymentFireHookInFireForTest(func() error { return errors.New("transient fire failure") })
	err := api.SchedulerTick(t.Context(), s.pool, at.Add(time.Minute))
	restore()
	if err == nil || len(scheduledRuns(t, s, id)) != 1 {
		t.Fatalf("abandoned attempt: %v", err)
	}
	tick(at.Add(time.Minute))
	tick(at.Add(time.Minute + time.Second))
	runs = scheduledRuns(t, s, id)
	if len(runs) != 2 || runs[1].sessionID == nil || runs[1].errType != nil || sessionCount(t, s) != before+1 {
		t.Fatalf("next scheduled tick: %+v", runs)
	}
	if run := runDeployment(t, s, id); run["session_id"] == nil {
		t.Fatalf("double charged: %v", run)
	}
	if status, _ := s.do("POST", "/v1/agents", nil); status != 429 {
		t.Fatalf("missing charge, got %d", status)
	}
}

func TestManagementQuotaCallerLanes(t *testing.T) {
	s := newTestServer(t)
	gateway := cliGatewayFixture(t, s)
	token := issueCLITokens(t, s, "user:profile user:inference user:developer org:admin")["access_token"].(string)
	seedQuota(t, s, "other", 1199)
	headers := map[string]string{"Authorization": "Bearer " + token}
	if code, body := s.decode(s.doRaw("GET", "/v1/organizations/workspaces", nil, headers)); code != 200 {
		t.Fatalf("CLI last slot: %d %v", code, body)
	}
	if code, body := s.do("GET", "/v1/files", nil); code != 429 {
		t.Fatalf("API key did not share CLI quota: %d %v", code, body)
	}
	if code, body := s.decode(s.doRaw("GET", "/v1/sessions", nil, headers)); code != 429 {
		t.Fatalf("CLI: %d %v", code, body)
	}
	if code, body := cliGatewayCall(t, gateway, "GET", "/v1/models", "", token); code != 200 {
		t.Fatalf("inference gateway: %d %v", code, body)
	}

	ui := newPrivateServer(t)
	seedQuota(t, ui.tserver, "other", 1199)
	for _, want := range []int{200, 429} {
		r, body := ui.request("GET", privateProxy+"/agents", "", nativeHeaders(ui.cookie, ""))
		if r.StatusCode != want || r.Header.Get("anthropic-ratelimit-requests-remaining") != "0" {
			t.Fatalf("private proxy: %d, want %d, remaining %q body %s", r.StatusCode, want, r.Header.Get("anthropic-ratelimit-requests-remaining"), body)
		}
	}
}

func TestManagementQuotaFirstRequestOpensWindow(t *testing.T) {
	s := newTestServer(t)
	clock := func() time.Time {
		t.Helper()
		var now time.Time
		if err := s.pool.QueryRow(t.Context(), "SELECT clock_timestamp()").Scan(&now); err != nil {
			t.Fatal(err)
		}
		return now
	}
	fetch := func(left int) time.Time {
		t.Helper()
		r := s.doRaw("GET", "/v1/agents", nil, map[string]string{"x-api-key": s.managementKey()})
		status, _ := s.decode(r)
		reset, err := time.Parse(time.RFC3339, r.Header.Get("anthropic-ratelimit-requests-reset"))
		if err != nil || status != 200 || r.Header.Get("anthropic-ratelimit-requests-remaining") != strconv.Itoa(left) {
			t.Fatalf("GET /v1/agents returned %d, remaining %s, reset %v (%v)", status, r.Header.Get("anthropic-ratelimit-requests-remaining"), reset, err)
		}
		return reset
	}
	before := clock()
	reset := fetch(1199)
	after := clock()
	var opened time.Time
	if err := s.pool.QueryRow(t.Context(), `SELECT window_start FROM management_rate_windows WHERE org_id='default' AND bucket='other'`).Scan(&opened); err != nil {
		t.Fatal(err)
	}
	end := opened.Add(time.Minute)
	if opened.Before(before) || opened.After(after) || reset.Before(end) || reset.Sub(end) >= time.Second {
		t.Fatalf("window %v to %v, first request between %v and %v", opened, reset, before, after)
	}
	if !fetch(1198).Equal(reset) {
		t.Fatal("second request extended the window")
	}
}

func TestManagementQuotaResetsAfterWaiting(t *testing.T) {
	checkQuotaWait(t, false)
}

func TestManagementQuotaRepeatableRead(t *testing.T) {
	checkQuotaWait(t, true)
}

func checkQuotaWait(t *testing.T, strict bool) {
	t.Helper()
	ctx := t.Context()
	s := newTestServer(t)
	seedQuota(t, s, "other", 1200)
	if strict {
		pgtest.DefaultRepeatableRead(t, s.pool)
	}
	holder, err := s.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Rollback(ctx) //nolint:errcheck // no-op after commit
	if _, err := holder.Exec(ctx, `SELECT 1 FROM management_rate_windows
  WHERE org_id='default' AND bucket='other' FOR UPDATE`); err != nil {
		t.Fatal(err)
	}
	done := s.sendAsync("GET", "/v1/agents", nil, map[string]string{"x-api-key": s.managementKey()})
	waitUntilBlockedOnALock(t, s.pool, int(holder.Conn().PgConn().PID()), done)

	// End the full window while the request is queued. Transaction and
	// statement time both precede the expiry the waiter will see.
	var expired time.Time
	if err := holder.QueryRow(ctx, `UPDATE management_rate_windows SET window_start=clock_timestamp()-interval '60 seconds'
  WHERE org_id='default' AND bucket='other' RETURNING window_start+interval '60 seconds'`).Scan(&expired); err != nil {
		t.Fatal(err)
	}
	if err := holder.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if got := awaitReply(t, done); got.err != nil || got.code != http.StatusOK {
		t.Fatalf("queued request: %d %s (%v)", got.code, got.body, got.err)
	}
	var opened time.Time
	var used int
	if err := s.pool.QueryRow(ctx, `SELECT window_start,requests FROM management_rate_windows
  WHERE org_id='default' AND bucket='other'`).Scan(&opened, &used); err != nil || opened.Before(expired) || used != 1 {
		t.Fatalf("after expiry %v, start %v, used %d: %v", expired, opened, used, err)
	}
}

func TestManagementQuotaRouteMatrix(t *testing.T) {
	s := newTestServer(t)
	seedQuota(t, s, "create", 300)
	seedQuota(t, s, "other", 1200)
	seedQuota(t, s, "memory", 30000)
	for _, route := range roleMatrix() {
		t.Run(route.pattern(), func(t *testing.T) {
			r := s.doRaw(route.method, route.request(), nil, map[string]string{"x-api-key": s.managementKey()})
			status, result := s.decode(r)
			if route.pattern() == "POST /v1/deployments/{id}/run" {
				// A missing deployment never fires. Real runs charge the create counter on settlement.
				if status != http.StatusNotFound || r.Header.Get("Retry-After") != "" {
					t.Fatalf("missing deployment: %d, %v", status, result)
				}
				return
			}
			wantErr(t, status, result, http.StatusTooManyRequests, "rate_limit_error")
			want := "1200"
			switch {
			case strings.HasPrefix(route.path, "/v1/memory_stores"):
				want = "30000"
			case route.method == http.MethodPost && (strings.Count(route.path, "/") == 2 ||
				strings.HasSuffix(route.path, "/resources") || strings.HasSuffix(route.path, "/credentials") || strings.HasSuffix(route.path, "/versions")):
				want = "300"
			}
			if limit := r.Header.Get("anthropic-ratelimit-requests-limit"); limit != want {
				t.Fatalf("limit = %q, want %q", limit, want)
			}
		})
	}
}

func TestManagementQuotaRequiresAdminConsent(t *testing.T) {
	s := newTestServer(t)
	token := issueCLITokens(t, s, "org:admin")["access_token"].(string)
	seedQuota(t, s, "other", 1199)
	for _, remaining := range []int{1, 0} {
		for _, path := range []string{"/v1/organizations/workspaces", auditKeysPath, auditKeysPath + "/missing", "/v1/%6frganizations/api_keys"} {
			r := s.doRaw("GET", path, nil, map[string]string{"x-api-key": s.managementKey()})
			status, body := s.decode(r)
			if status != 403 || r.Header.Get("anthropic-ratelimit-requests-limit") != "" || r.Header.Get("Retry-After") != "" {
				t.Errorf("unauthorized %s: status=%d remaining=%d, body=%v", path, status, remaining, body)
			}
		}
		r := s.doRaw("GET", auditKeysPath, nil, asBearer(token))
		status, body := s.decode(r)
		want := 200
		if remaining == 0 {
			want = 429
		}
		if status != want || r.Header.Get("anthropic-ratelimit-requests-remaining") != "0" {
			t.Errorf("consented read: got %d, want %d, body=%v", status, want, body)
		}
	}
}

// Hold a resource the deployment needs while another session uses a
// different environment. Only the final slot is shared by both requests.
func TestDeploymentQuotaDoesNotBlockOtherCreates(t *testing.T) {
	for _, trigger := range []string{"manual", "scheduled"} {
		for _, left := range []int{1, 2} {
			t.Run(trigger+"/"+strconv.Itoa(left), func(t *testing.T) {
				checkDeploymentQuotaWait(t, trigger, left)
			})
		}
	}
}

func checkDeploymentQuotaWait(t *testing.T, trigger string, left int) {
	t.Helper()
	s := newTestServer(t)
	agent, env := fixture(t, s)
	otherAgent, otherEnv := fixture(t, s)
	body := scheduledBody(agent, env, "0 12 * * *", "UTC")
	if trigger == "manual" {
		file := s.uploadFile(t, "rubric.md", nil, "check the answer")
		body["initial_events"] = []any{defineOutcome("answer", map[string]any{"rubric": map[string]any{"type": "file", "file_id": file["id"]}})}
	}
	id := createDeployment(t, s, body)["id"].(string)
	at := time.Date(2026, 3, 12, 12, 0, 0, 0, time.UTC)
	setResumedAt(t, s, id, at.Add(-time.Hour))
	seedQuota(t, s, "create", 300-left)
	before := sessionCount(t, s)
	ctx := t.Context()
	key := map[string]string{"x-api-key": s.managementKey()}
	block, err := s.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer block.Rollback(ctx)
	if _, err := block.Exec(ctx, `SELECT id FROM environments WHERE id=$1 FOR UPDATE`, env); err != nil {
		t.Fatal(err)
	}

	var run <-chan reply
	var tick chan error
	if trigger == "manual" {
		run = s.sendAsync("POST", "/v1/deployments/"+id+"/run", nil, key)
	} else {
		tick = make(chan error, 1)
		go func() { tick <- api.SchedulerTick(ctx, s.pool, at.Add(time.Second)) }()
	}
	waitForWorkspaceLock(t, s.pool, int(block.Conn().PgConn().PID()))
	direct := s.sendAsync("POST", "/v1/sessions", map[string]any{"agent": otherAgent, "environment_id": otherEnv}, key)
	select {
	case got := <-direct:
		if got.err != nil || got.code != http.StatusOK {
			t.Errorf("direct: %d %s %v", got.code, got.body, got.err)
		}
	case <-time.After(3 * time.Second):
		t.Error("unrelated session create stalled behind the deployment")
	}
	if err := block.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	if run != nil {
		if got := awaitReply(t, run); got.err != nil || got.code != http.StatusOK {
			t.Fatalf("manual: %d %s %v", got.code, got.body, got.err)
		}
	} else if err := <-tick; err != nil {
		t.Fatal(err)
	}
	var accepted, limited, queued int
	if err := s.pool.QueryRow(ctx, `SELECT count(session_id), count(*) FILTER (WHERE error_type='session_rate_limited_error'),
    (SELECT count(*) FROM work_items WHERE environment_id=$2)
    FROM deployment_runs WHERE deployment_id=$1`, id, env).Scan(&accepted, &limited, &queued); err != nil {
		t.Fatal(err)
	}
	if accepted != left-1 || limited != 2-left || queued != accepted || sessionCount(t, s) != before+left {
		t.Errorf("slots=%d accepted=%d limited=%d queued=%d sessions=%d", left, accepted, limited, queued, sessionCount(t, s)-before)
	}
	if code, _ := s.do("POST", "/v1/agents", nil); code != http.StatusTooManyRequests {
		t.Errorf("missing charge: %d", code)
	}
	if trigger == "manual" {
		keys := pendingKeys(t, s.pool)
		if len(keys) != limited || len(keys) > 0 && (!strings.HasPrefix(keys[0], "outcomes/") || !strings.HasSuffix(keys[0], "/rubric")) {
			t.Fatalf("pending snapshots %v, refused runs %d", keys, limited)
		}
		startSweeper(t, s, s.blobs)
		awaitDrained(t, s.pool, "rejected rubric")
		if n := s.blobs.Len(); n != 1+accepted {
			t.Errorf("got %d objects, want upload plus %d accepted snapshots", n, accepted)
		}
	}
}

func TestDeploymentQuotaRefusesBeforeSessionWork(t *testing.T) {
	s := newTestServer(t)
	agent, env := fixture(t, s)
	id := createDeployment(t, s, scheduledBody(agent, env, "0 12 * * *", "UTC"))["id"].(string)
	at := time.Date(2026, 3, 12, 12, 0, 0, 0, time.UTC)
	setResumedAt(t, s, id, at.Add(-time.Hour))
	seedQuota(t, s, "create", 300)
	restore := api.SetDeploymentFireHookInFireForTest(func() error { return errors.New("full window attempted session work") })
	defer restore()
	if err := api.SchedulerTick(t.Context(), s.pool, at.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if runs := scheduledRuns(t, s, id); len(runs) != 1 || runs[0].errType == nil || *runs[0].errType != "session_rate_limited_error" {
		t.Fatalf("unexpected runs %+v", runs)
	}
}

// The in-memory store normally ignores cancellation. Exercise a backend
// that respects deadlines for the direct fallback after a queue timeout.
type deadlineRubricStore struct{ blob.Store }

type lostRubricReply struct{ blob.Store }

func (s lostRubricReply) Put(ctx context.Context, key string, src io.Reader, size int64, contentType string) error {
	if err := s.Store.Put(ctx, key, src, size, contentType); err != nil {
		return err
	}
	return io.ErrUnexpectedEOF
}

func (s deadlineRubricStore) Delete(ctx context.Context, key string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.Store.Delete(ctx, key)
}

type rubricFailure struct {
	name                                          string
	manual, interrupt, blockQueue, loseWriteReply bool
}

func TestDeploymentRubricQuotaRollback(t *testing.T) {
	for _, tc := range []rubricFailure{
		{name: "scheduled_lock_timeout"},
		{name: "manual_settlement_failure", manual: true},
		{name: "cancelled", interrupt: true},
		{name: "queue_timeout", blockQueue: true},
		{name: "cancelled_queue_timeout", interrupt: true, blockQueue: true},
		{name: "lost_write_reply", loseWriteReply: true},
	} {
		t.Run(tc.name, func(t *testing.T) { checkDeploymentRubricRollback(t, tc) })
	}
}

func checkDeploymentRubricRollback(t *testing.T, tc rubricFailure) {
	t.Helper()
	s := newTestServer(t)
	agent, env := fixture(t, s)
	body := scheduledBody(agent, env, "0 12 * * *", "UTC")
	file := s.uploadFile(t, "rubric.md", nil, "original rubric")
	body["initial_events"] = []any{defineOutcome("answer", map[string]any{"rubric": map[string]any{"type": "file", "file_id": file["id"]}})}
	id := createDeployment(t, s, body)["id"].(string)
	at := time.Date(2026, 3, 12, 12, 0, 0, 0, time.UTC)
	setResumedAt(t, s, id, at.Add(-time.Hour))
	seedQuota(t, s, "create", 299)
	before := sessionCount(t, s)
	ctx := t.Context()
	if tc.loseWriteReply {
		err := api.SchedulerTickWithBlobs(ctx, s.pool, at.Add(time.Second), lostRubricReply{s.blobs})
		if !errors.Is(err, io.ErrUnexpectedEOF) || s.blobs.Len() != 2 {
			t.Fatalf("expected lost write response after snapshot: %v", err)
		}
	} else if tc.manual {
		// Fail the settlement after the session and its charge have succeeded.
		if _, err := s.pool.Exec(ctx, `ALTER TABLE deployment_runs ADD CONSTRAINT reject_settlement CHECK (session_id IS NULL)`); err != nil {
			t.Fatal(err)
		}
		if code, _ := s.do("POST", "/v1/deployments/"+id+"/run", nil); code != http.StatusInternalServerError {
			t.Fatalf("settlement: %d", code)
		}
		if _, err := s.pool.Exec(ctx, `ALTER TABLE deployment_runs DROP CONSTRAINT reject_settlement`); err != nil {
			t.Fatal(err)
		}
	} else {
		wait := 200 * time.Millisecond
		if tc.interrupt {
			wait = 5 * time.Second
		}
		t.Cleanup(api.SetDeploymentLockWaitForTest(wait))
		block, err := s.pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer block.Rollback(ctx)
		if _, err := block.Exec(ctx, `SELECT 1 FROM management_rate_windows WHERE org_id='default' AND bucket='create' FOR UPDATE`); err != nil {
			t.Fatal(err)
		}
		if tc.blockQueue {
			t.Cleanup(api.SetObjectDeleteCallBudgetForTest(400 * time.Millisecond))
			if _, err := block.Exec(ctx, "LOCK TABLE pending_object_deletes IN ACCESS EXCLUSIVE MODE"); err != nil {
				t.Fatal(err)
			}
		}
		tick := func(call context.Context) error {
			return api.SchedulerTickWithBlobs(call, s.pool, at.Add(time.Second), deadlineRubricStore{s.blobs})
		}
		if tc.interrupt {
			fire, cancel := context.WithCancel(ctx)
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- tick(fire) }()
			waitForWorkspaceLock(t, s.pool, int(block.Conn().PgConn().PID()))
			if s.blobs.Len() != 2 {
				t.Error("quota wait did not follow the file write")
			}
			cancel()
			if err := <-done; !errors.Is(err, context.Canceled) {
				t.Fatalf("cancelled fire: %v", err)
			}
		} else {
			var pgErr *pgconn.PgError
			if err := tick(ctx); !errors.As(err, &pgErr) || pgErr.Code != "55P03" {
				t.Fatalf("quota lock error: %v", err)
			}
		}
		if err := block.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
	}
	var runs, used int
	if err := s.pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM deployment_runs WHERE deployment_id=$1),requests FROM management_rate_windows WHERE org_id='default' AND bucket='create'`, id).Scan(&runs, &used); err != nil {
		t.Fatal(err)
	}
	if runs != 0 || used != 299 || sessionCount(t, s) != before {
		t.Fatalf("failed attempt left %d runs, %d charges and %d sessions", runs, used, sessionCount(t, s)-before)
	}
	keys := pendingKeys(t, s.pool)
	if tc.blockQueue {
		if len(keys) != 0 || s.blobs.Len() != 1 {
			t.Errorf("failed direct cleanup: %d objects, %d pending", s.blobs.Len(), len(keys))
		}
	} else if len(keys) != 1 || !strings.HasPrefix(keys[0], "outcomes/") || !strings.HasSuffix(keys[0], "/rubric") {
		t.Errorf("untracked rollback: %d objects, %d pending", s.blobs.Len(), len(keys))
	}
	startSweeper(t, s, s.blobs)
	awaitDrained(t, s.pool, "uncommitted rubric")
	if n := s.blobs.Len(); n != 1 {
		t.Errorf("leaked uncommitted rubric: got %d objects, want just the upload", n)
	}
	if tc.manual {
		if run := runDeployment(t, s, id); run["session_id"] == nil {
			t.Fatalf("retry: %v", run)
		}
	} else if err := api.SchedulerTickWithBlobs(ctx, s.pool, at.Add(15*time.Second), s.blobs); err != nil {
		t.Fatal(err)
	}
	if sessionCount(t, s) != before+1 || s.blobs.Len() != 2 || len(pendingKeys(t, s.pool)) != 0 {
		t.Errorf("retry: sessions=%d objects=%d pending=%d", sessionCount(t, s)-before, s.blobs.Len(), len(pendingKeys(t, s.pool)))
	}
}
