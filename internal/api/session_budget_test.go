package api_test

import (
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/events"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sessioncost"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/workspace"
)

func budgetLimit(cents string) map[string]any {
	return map[string]any{"type": "limit", "max_list_cost": map[string]any{"currency": "CNY", "amount": cents}}
}

func TestSessionBudgetRefusesMissingTariff(t *testing.T) {
	s := newTestServer(t)
	agent, env := fixture(t, s)
	status, body := s.do("POST", "/v1/sessions", map[string]any{"agent": agent, "environment_id": env, "budget": budgetLimit("1")})
	if status != 400 || !strings.Contains(body["error"].(map[string]any)["message"].(string), "price") {
		t.Fatalf("budget admission with no prices = %d %v", status, body)
	}
	if _, body := s.do("GET", "/v1/sessions", nil); len(listData(t, body)) != 0 {
		t.Fatal("a refused budget created a session")
	}
}

func TestHistoricalBudgetsKeepTheirDenomination(t *testing.T) {
	s := newTestServer(t)
	agent, env := fixture(t, s)
	priceBudgetFixture(t, s)
	session := createSession(t, s, map[string]any{"agent": agent, "environment_id": env, "budget": budgetLimit("1")})
	sid := session["id"].(string)
	template := createDeployment(t, s, deploymentBody(agent, env))
	did := template["id"].(string)
	if _, err := s.pool.Exec(t.Context(), `UPDATE sessions SET billing_currency='USD' WHERE id=$1`, sid); err != nil {
		t.Fatal(err)
	}
	if _, err := s.pool.Exec(t.Context(), `UPDATE deployments SET budget_minor='1',budget_currency='USD' WHERE id=$1`, did); err != nil {
		t.Fatal(err)
	}
	sessions, templates := "/v1/sessions/"+sid, "/v1/deployments/"+did
	checkCap := func(path, currency, amount string) {
		t.Helper()
		status, obj := s.do("GET", path, nil)
		want := map[string]any{"type": "limit", "max_list_cost": map[string]any{"currency": currency, "amount": amount}}
		if status != 200 || !reflect.DeepEqual(obj["budget"], want) {
			t.Fatalf("GET %s budget = %d %v", path, status, obj)
		}
	}
	if status, _ := s.do("POST", sessions, map[string]any{"budget": budgetLimit("2")}); status != 400 {
		t.Fatalf("re-denominated historical session: %d", status)
	}
	checkCap(sessions, "USD", "1")
	if status, _ := s.do("POST", templates, map[string]any{"name": "renamed"}); status != 200 {
		t.Fatalf("rename template: %d", status)
	}
	checkCap(templates, "USD", "1")
	if status, run := s.do("POST", templates+"/run", nil); status != 200 || run["session_id"] != nil || run["error"] == nil {
		t.Fatalf("legacy deployment fire = %d %v", status, run)
	}
	if status, _ := s.do("POST", templates, map[string]any{"budget": budgetLimit("2")}); status != 200 {
		t.Fatalf("replace template cap: %d", status)
	}
	status, run := s.do("POST", templates+"/run", nil)
	if status != 200 || run["session_id"] == nil {
		t.Fatalf("re-priced deployment fire = %d %v", status, run)
	}
	checkCap("/v1/sessions/"+run["session_id"].(string), "CNY", "2")
	if status, obj := s.do("POST", sessions, map[string]any{"budget": nil}); status != 200 || obj["budget"] != nil {
		t.Fatalf("clear historical cap = %d %v", status, obj)
	}
}

func TestForeignQuoteCannotBecomeYuanAtSettlement(t *testing.T) {
	s := newTestServer(t)
	sid := eventsFixture(t, s)
	priceBudgetFixture(t, s)
	ctx := t.Context()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `UPDATE modelgateway.deployments SET price_currency='USD' WHERE id='serving'`); err != nil {
		t.Fatal(err)
	}
	thread := sessioncost.Thread(sid, "")
	rates, err := sessioncost.Quote(ctx, tx, "default", sid, thread, "foreign", "req", "serving")
	if rates == nil || err != nil {
		t.Fatalf("uncapped quote: %v %v", rates, err)
	}
	if _, err := tx.Exec(ctx, `UPDATE modelgateway.deployments SET price_currency='CNY' WHERE id='serving'`); err != nil {
		t.Fatal(err)
	}
	if err := sessioncost.FinishModel(ctx, tx, sid, thread, "foreign", &domain.ModelUsage{InputTokens: 1_000_000}); err != nil {
		t.Fatal(err)
	}
	for _, scope := range []string{"", thread} {
		sum, err := sessioncost.Read(ctx, tx, sid, scope, nil, time.Now(), nil)
		if err != nil || !sum.Unknown || sum.Minor != nil || sum.Currency != "CNY" {
			t.Fatalf("foreign model priced on %q: %+v %v", scope, sum, err)
		}
	}
}

// Configure actual gateway catalog rows so budget admission uses the same
// eligible targets as a delegated Messages request.
func priceBudgetFixture(t *testing.T, s *tserver) {
	t.Helper()
	_, err := s.pool.Exec(t.Context(), `
		INSERT INTO session_billing_routes(routes) VALUES ('{"*":""}');
		INSERT INTO modelgateway.providers(id,name,profile,anthropic_base_url) VALUES ('provider','pricing','anthropic-generic','https://test.invalid');
		INSERT INTO modelgateway.credentials(id,provider_id,ciphertext,key_id,last_four,protocols)
		   VALUES ('cred','provider','x','k','0000',ARRAY['anthropic']);
		INSERT INTO modelgateway.deployments(id,provider_id,upstream_model,kind,price_input,price_output,price_cache_read,price_cache_write,price_currency)
		    VALUES ('serving','provider','custom','chat',3,15,0,0,'CNY');
		INSERT INTO modelgateway.aliases(name,kind) VALUES ('claude-opus-4-8','chat');
		INSERT INTO modelgateway.alias_targets(alias,deployment_id) VALUES ('claude-opus-4-8','serving');
		INSERT INTO modelgateway.session_tariffs(runtime_per_hour,search_per_request) VALUES (0,NULL)`)
	if err != nil {
		t.Fatal(err)
	}
}

func TestBudgetLifecycleAndExactAdmission(t *testing.T) {
	s := newTestServer(t)
	agent, env := fixture(t, s)
	priceBudgetFixture(t, s)
	created := createSession(t, s, map[string]any{"agent": agent, "environment_id": env, "budget": budgetLimit("30")})
	sid := created["id"].(string)
	path := "/v1/sessions/" + sid
	if !reflect.DeepEqual(created["budget"], budgetLimit("30")) {
		t.Fatalf("create = %v", created)
	}
	// ¥0.296 and ¥0.304 both display as thirty fen. Only the first admits
	// another input under a thirty-fen cap.
	modelCharge := func(key string, tokens int64) {
		t.Helper()
		tx, err := s.pool.Begin(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(t.Context())
		thread := sessioncost.Thread(sid, "")
		rates, err := sessioncost.Quote(t.Context(), tx, "default", sid, thread, key, key, "serving")
		if err != nil || rates == nil {
			t.Fatalf("quote %v %v", rates, err)
		}
		u := &domain.ModelUsage{InputTokens: tokens}
		for range 2 {
			if err := sessioncost.FinishModel(t.Context(), tx, sid, thread, key, u); err != nil {
				t.Fatal(err)
			}
		}
		if err := sessioncost.Refresh(t.Context(), tx, sid, thread); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.pool.Exec(t.Context(), `UPDATE modelgateway.deployments SET price_input=1 WHERE id='serving'`); err != nil {
		t.Fatal(err)
	}
	modelCharge("first", 296000)
	post := func(body any, want int) {
		t.Helper()
		status, v := s.do("POST", path, body)
		if status != want {
			t.Fatalf("update %v = %d %v", body, status, v)
		}
	}
	post(map[string]any{"budget": budgetLimit("30")}, 200)
	modelCharge("second", 8000)
	post(map[string]any{"budget": budgetLimit("30"), "title": "must roll back"}, 400)
	status, read := s.do("GET", path, nil)
	if status != 200 || read["title"] == "must roll back" || read["usage"].(map[string]any)["list_cost"].(map[string]any)["amount"] != "30" {
		t.Fatalf("after refused write: %v", read)
	}
	// The budget check precedes any side effect, including an interrupt.
	before := s.eventTypes(sid)
	for _, tc := range []struct {
		batch  []any
		suffix string
	}{
		{[]any{userMessage("not admitted")}, "(rejected `user.message` at events[0])"},
		{[]any{map[string]any{"type": "user.interrupt"}, userMessage("not admitted")}, "(rejected `user.message` at events[1])"},
	} {
		status, body := s.uncachedSessionRefusal("POST", path+"/events", map[string]any{"events": tc.batch})
		wantErrMsg(t, status, body, 400, "invalid_request_error", "session budget reached: consumed list cost has met `budget.max_list_cost`; "+
			"only `user.tool_confirmation`, `user.tool_result`, `user.custom_tool_result`, and `user.interrupt` are accepted until the budget is raised "+tc.suffix)
	}
	if !slices.Equal(s.eventTypes(sid), before) {
		t.Fatal("rejected budget batch changed the event log")
	}
	post(map[string]any{"budget": budgetLimit("31")}, 200)
	post(map[string]any{"budget": nil}, 200)
	post(map[string]any{"budget": budgetLimit("40")}, 400)
}

func TestBudgetValidatesEveryEligiblePrice(t *testing.T) {
	s := newTestServer(t)
	agent, env := fixture(t, s)
	priceBudgetFixture(t, s)
	create := func(a string, want int) {
		t.Helper()
		status, b := s.do("POST", "/v1/sessions", map[string]any{"agent": a, "environment_id": env, "budget": budgetLimit("1")})
		if status != want {
			t.Fatalf("create %d %v", status, b)
		}
	}
	_, err := s.pool.Exec(t.Context(), `INSERT INTO modelgateway.deployments(id,provider_id,upstream_model,kind,price_input,price_output,price_cache_read,price_cache_write,price_currency)
		    VALUES ('fallback','provider','second','chat',0,0,0,0,'USD');
		INSERT INTO modelgateway.alias_targets(alias,deployment_id,priority) VALUES ('claude-opus-4-8','fallback',1)`)
	if err != nil {
		t.Fatal(err)
	}
	create(agent, 400)
	if _, err = s.pool.Exec(t.Context(), `UPDATE modelgateway.deployments SET enabled=false WHERE id='fallback'`); err != nil {
		t.Fatal(err)
	}
	create(agent, 200)
	search := createAgent(t, s, map[string]any{"name": "search", "model": "claude-opus-4-8", "tools": []any{map[string]any{"type": "agent_toolset_20260401"}}})
	create(search["id"].(string), 400)
	if _, err = s.pool.Exec(t.Context(), `INSERT INTO modelgateway.session_tariffs(runtime_per_hour,search_per_request) VALUES (0,0)`); err != nil {
		t.Fatal(err)
	}
	create(search["id"].(string), 200)
	for _, cap := range []any{budgetLimit("0"), budgetLimit("01"), budgetLimit("1.0"), map[string]any{"type": "limit", "max_list_cost": map[string]any{"amount": "10", "currency": "USD"}}, map[string]any{"type": "limit", "max_list_cost": map[string]any{"amount": 10, "currency": "CNY"}}} {
		if status, b := s.do("POST", "/v1/sessions", map[string]any{"agent": agent, "environment_id": env, "budget": cap}); status != 400 {
			t.Fatalf("accepted %v: %v", cap, b)
		}
	}
}

func TestBudgetWithOrganizationLimitNeedsOnePricePerModel(t *testing.T) {
	s := newTestServer(t)
	agent, env := fixture(t, s)
	priceBudgetFixture(t, s)
	check := func(sql string, want int) {
		t.Helper()
		if _, err := s.pool.Exec(t.Context(), sql); err != nil {
			t.Fatal(err)
		}
		status, v := s.do("POST", "/v1/sessions", map[string]any{"agent": agent, "environment_id": env, "budget": budgetLimit("9")})
		if status != want {
			t.Fatalf("create after %s = %d %v, want %d", sql, status, v, want)
		}
	}
	check(`INSERT INTO modelgateway.deployments(id,provider_id,upstream_model,kind,price_currency)
		    VALUES ('fallback','provider','second','chat','CNY');
		INSERT INTO modelgateway.alias_targets(alias,deployment_id,priority) VALUES ('claude-opus-4-8','fallback',1);
		INSERT INTO modelgateway.spend_limits(org_id,limit_minor) VALUES ('other',900)`, 400)
	check(`INSERT INTO modelgateway.spend_limits(org_id,limit_minor) SELECT org_id,900 FROM workspaces WHERE id='default'`, 200)
	check(`UPDATE modelgateway.deployments SET price_cache_read=NULL WHERE id='serving'`, 400)
	check(`UPDATE modelgateway.deployments SET price_input=0,price_output=0,price_cache_read=0,price_cache_write=0 WHERE id='fallback'`, 200)
	check(`UPDATE modelgateway.deployments SET price_currency='USD' WHERE id='serving'`, 200)
	check(`UPDATE modelgateway.spend_limits SET limit_minor=NULL`, 400)
}

func TestSettledPricesAndRuntimeTariffBoundaries(t *testing.T) {
	s := newTestServer(t)
	sid := eventsFixture(t, s)
	child := insertChild(t, s, sid, "idle")
	priceBudgetFixture(t, s)
	ctx := t.Context()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	base := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	// A single session interval spans two prices. A late replay of the
	// closed interval cannot charge twice, and neither child owns its time.
	for i, price := range []string{"1.8", "3.6"} {
		if _, err := tx.Exec(ctx, `INSERT INTO modelgateway.session_tariffs(effective_at,runtime_per_hour,search_per_request) VALUES ($1,$2,0.01)`, base.Add(time.Duration(i)*time.Second), price); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		if err := sessioncost.CloseRuntime(ctx, tx, sid, base, base.Add(2*time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE modelgateway.deployments SET price_input=1,price_output=2,price_cache_read=0.25,price_cache_write=5`); err != nil {
		t.Fatal(err)
	}
	rates, err := sessioncost.Quote(ctx, tx, "default", sid, child, "frozen", "request", "serving")
	if rates == nil || err != nil {
		t.Fatal(rates, err)
	}
	if _, err := tx.Exec(ctx, `UPDATE modelgateway.deployments SET price_input=900,price_currency='USD'`); err != nil {
		t.Fatal(err)
	}
	u := &domain.ModelUsage{InputTokens: 2500, OutputTokens: 1000, CacheReadInputTokens: 4000, CacheCreationInputTokens: 1000, CacheWrite1h: 712}
	if err := sessioncost.FinishModel(ctx, tx, sid, child, "frozen", u); err != nil {
		t.Fatal(err)
	}
	var short, long int
	if err := tx.QueryRow(ctx, `SELECT (quantities#>>'{cache_creation,ephemeral_5m_input_tokens}')::int,
		(quantities#>>'{cache_creation,ephemeral_1h_input_tokens}')::int FROM session_cost_entries WHERE session_id=$1 AND source_id='frozen'`, sid).Scan(&short, &long); err != nil || short != 288 || long != 712 {
		t.Fatalf("recorded cache writes = %d / %d: %v", short, long, err)
	}
	sum, err := sessioncost.Read(ctx, tx, sid, child, nil, base, nil)
	if err != nil || sum.Minor == nil || *sum.Minor != "1" {
		t.Fatalf("frozen child %+v %v", sum, err)
	}
	// Search prices are also frozen before the backend answers. Explicit zero
	// is distinct from the initial missing search tariff.
	if _, err := tx.Exec(ctx, `INSERT INTO modelgateway.session_tariffs(runtime_per_hour,search_per_request) VALUES(0,0.01)`); err != nil {
		t.Fatal(err)
	}
	if err := sessioncost.QuoteSearch(ctx, tx, sid, child, "search"); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO modelgateway.session_tariffs(runtime_per_hour,search_per_request) VALUES(0,NULL)`); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := sessioncost.SettleWebTool(ctx, tx, sid, child, "web_search", "search"); err != nil {
			t.Fatal(err)
		}
	}
	var units string
	if err := tx.QueryRow(ctx, `SELECT trim_scale(units)::text FROM session_cost_totals WHERE session_id=$1 AND scope_thread=''`, sid).Scan(&units); err != nil || units != "79200000" {
		t.Fatalf("session exact units = %s, %v", units, err)
	}
	if err := sessioncost.FinishModel(ctx, tx, sid, child, "unobserved", nil); err != nil {
		t.Fatal(err)
	}
	sum, err = sessioncost.Read(ctx, tx, sid, "", nil, base, nil)
	if err != nil || sum.Minor != nil || !sum.Unknown || sum.Searches != 1 {
		t.Fatalf("partially priced session = %+v %v", sum, err)
	}
}

func TestBudgetUsesActualFallbackAndDetectsLostObservation(t *testing.T) {
	s := newTestServer(t)
	agent, env := fixture(t, s)
	priceBudgetFixture(t, s)
	ctx := t.Context()
	create := func(want int) map[string]any {
		t.Helper()
		status, v := s.do("POST", "/v1/sessions", map[string]any{"agent": agent, "environment_id": env, "budget": budgetLimit("9")})
		if status != want {
			t.Fatalf("budget create = %d %v, want %d", status, v, want)
		}
		return v
	}
	if _, err := s.pool.Exec(ctx, `UPDATE session_billing_routes SET routes='{"*":"","claude-opus-4-8":null}'`); err != nil {
		t.Fatal(err)
	}
	create(400)
	if _, err := s.pool.Exec(ctx, `UPDATE session_billing_routes SET routes='{"claude-opus-4-8":"custom-public"}';
		INSERT INTO modelgateway.aliases(name,kind) VALUES('custom-public','chat');
		INSERT INTO modelgateway.alias_targets(alias,deployment_id) VALUES('custom-public','serving');
		INSERT INTO modelgateway.deployments(id,provider_id,upstream_model,kind,price_input,price_output,price_cache_read,price_cache_write,price_currency)
		VALUES('fallback','provider','fallback-model','chat',120,0,0,0,'CNY')`); err != nil {
		t.Fatal(err)
	}
	sid := create(200)["id"].(string)
	thread := sessioncost.Thread(sid, "")
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	quote := func(request, deployment string, want bool) {
		t.Helper()
		rates, err := sessioncost.Quote(ctx, tx, "default", sid, thread, "orphan/1", request, deployment)
		if err != nil || (rates != nil) != want {
			t.Fatalf("%s %s = %t %v, want %t", request, deployment, rates != nil, err, want)
		}
	}
	quote("original", "serving", true)
	quote("other concurrent request", "fallback", false)
	quote("original", "fallback", true)
	if err = tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	// A claimed work item no longer backs this upstream request. The read
	// paths and cap edits immediately reflect its missing observation.
	if _, err = s.pool.Exec(ctx, `UPDATE sessions SET usage=usage||'{"list_cost":{"amount":"1","currency":"CNY"}}' WHERE id=$1`, sid); err != nil {
		t.Fatal(err)
	}
	status, v := s.do("GET", "/v1/sessions/"+sid, nil)
	if status != 200 || v["usage"].(map[string]any)["list_cost"] != nil {
		t.Fatalf("orphan read = %d %v", status, v)
	}
	status, v = s.uncachedSessionRefusal("POST", "/v1/sessions/"+sid+"/events", map[string]any{"events": []any{userMessage("not admitted")}})
	if status != 400 || !strings.Contains(errMessage(v), "cannot verify") || strings.Contains(errMessage(v), "budget reached") {
		t.Fatalf("unknown cost reported as exhausted: %d %v", status, v)
	}
	if status, v = s.do("POST", "/v1/sessions/"+sid, map[string]any{"budget": budgetLimit("12")}); status != 400 {
		t.Fatalf("orphan cap = %d %v", status, v)
	}
	tx, err = s.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	for range 2 {
		if err = sessioncost.FinishModel(ctx, tx, sid, thread, "orphan/1", &domain.ModelUsage{InputTokens: 1000}); err != nil {
			t.Fatal(err)
		}
	}
	if err = sessioncost.Refresh(ctx, tx, sid, thread); err != nil {
		t.Fatal(err)
	}
	cap := "9"
	after, err := sessioncost.Current(ctx, tx, sid, &cap)
	if err != nil || after.Unknown || !after.Blocked || after.Minor == nil || *after.Minor != "12" {
		t.Fatalf("fallback receipt = %+v %v", after, err)
	}
	if err = tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if status, v = s.do("POST", "/v1/sessions/"+sid, map[string]any{"budget": budgetLimit("13")}); status != 200 {
		t.Fatalf("reconciled cap = %d %v", status, v)
	}
}

func TestAuthoritativeReceiptWinsBothCompletionOrders(t *testing.T) {
	s := newTestServer(t)
	sid := eventsFixture(t, s)
	priceBudgetFixture(t, s)
	ctx := t.Context()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	thread := sessioncost.Thread(sid, "")
	for _, first := range []string{"brain", "gateway"} {
		rates, err := sessioncost.Quote(ctx, tx, "default", sid, thread, first, first, "serving")
		if err != nil || rates == nil {
			t.Fatal(rates, err)
		}
		brain := func() {
			t.Helper()
			if err := sessioncost.RecordBrainUsage(ctx, tx, sid, thread, first, &domain.ModelUsage{}); err != nil {
				t.Fatal(err)
			}
		}
		gateway := func() {
			t.Helper()
			if err := sessioncost.FinishModel(ctx, tx, sid, thread, first, &domain.ModelUsage{InputTokens: 10, Incomplete: true}); err != nil {
				t.Fatal(err)
			}
		}
		if first == "brain" {
			brain()
			gateway()
		} else {
			gateway()
			brain()
		}
		var unknown bool
		if err := tx.QueryRow(ctx, `SELECT units IS NULL AND settled AND quantities->>'input_tokens'='10' FROM session_cost_entries WHERE session_id=$1 AND source_id=$2`, sid, first).Scan(&unknown); err != nil || !unknown {
			t.Fatalf("%s finished first: unknown=%t, %v", first, unknown, err)
		}
	}
}

func TestSpendPausedChildNeedsItsOwnMessage(t *testing.T) {
	s := newTestServer(t)
	sid := eventsFixture(t, s)
	child, sibling := insertChild(t, s, sid, "idle"), insertChild(t, s, sid, "idle")
	ctx := workspace.WithID(t.Context(), workspace.Default)
	log := events.NewLog(s.pool)
	if _, err := log.AppendTransition(ctx, domain.ID(sid), nil, []events.ThreadTransition{
		{ThreadID: domain.ID(child), Status: domain.SessionRunning},
		{ThreadID: domain.ID(sibling), Status: domain.SessionRunning},
	}, events.AppendOptions{}); err != nil {
		t.Fatal(err)
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `SELECT 1 FROM sessions WHERE id=$1 FOR UPDATE`, sid); err != nil {
		t.Fatal(err)
	}
	if moved, err := log.PauseForSpend(ctx, tx, domain.ID(sid), domain.ID(child), "Limit reached."); err != nil || moved != nil {
		t.Fatalf("child pause with a running sibling: moved=%v err=%v", moved, err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	var notices int
	if err := s.pool.QueryRow(ctx, `SELECT count(*) FROM events WHERE session_id=$1 AND thread_id=$2 AND type='session.error'
		AND payload#>>'{error,type}'='model_request_failed_error' AND payload#>>'{error,retry_status,type}'='exhausted'
		AND cross_posted AND payload->'error'->>'message' LIKE 'Limit reached.%session_thread_id ' || $2 || ' %'`, sid, child).Scan(&notices); err != nil || notices != 1 {
		t.Fatalf("child refusal notice=%d %v", notices, err)
	}
	sendEvents(t, s, sid, userMessage("continue the coordinator"))
	if s.threadStatus(t, child) != "idle" || s.threadStatus(t, sibling) != "running" || !slices.Equal(s.liveTurns(t, sid), []string{""}) {
		t.Fatalf("unrelated message changed the child: %v", s.liveTurns(t, sid))
	}
	resume := userMessage("resume this thread")
	resume["session_thread_id"] = child
	sendEvents(t, s, sid, resume)
	if s.threadStatus(t, child) != "running" || !slices.Equal(s.liveTurns(t, sid), []string{"", child}) {
		t.Fatalf("missing child turn: %v", s.liveTurns(t, sid))
	}
}

func TestBothCapsRequireEveryCallableModel(t *testing.T) {
	s := newTestServer(t)
	priceBudgetFixture(t, s)
	ctx := workspace.WithID(t.Context(), workspace.Default)
	var agent domain.ResolvedAgent
	agent.Model.ID = "claude-opus-4-8"
	agent.Multiagent = []byte(`{"agents":[{"model":"research"}]}`)
	check := func(sql string, want sessioncost.PriceStatus) {
		t.Helper()
		if _, err := s.pool.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
		got, err := sessioncost.CheckPrices(ctx, s.pool, agent, domain.SessionCurrency)
		if err != nil || got != want {
			t.Fatalf("after %s eligibility = %v %v want %v", sql, got, err, want)
		}
	}
	check(`INSERT INTO modelgateway.spend_limits(org_id,limit_minor) SELECT DISTINCT org_id,100 FROM workspaces;
		INSERT INTO modelgateway.aliases(name,kind) VALUES ('*','chat'),('research','chat');
		INSERT INTO modelgateway.alias_targets(alias,deployment_id) VALUES ('*','serving')`, sessioncost.NoPricedTarget)
	check(`INSERT INTO modelgateway.alias_targets(alias,deployment_id) VALUES ('research','serving')`, sessioncost.PricesReady)
	agent.Multiagent = []byte(`{"agents":[{"model":"research","tools":[{"type":"agent_toolset_20260401"}]}]}`)
	check(`DELETE FROM modelgateway.alias_targets WHERE alias='*'`, sessioncost.MissingPrice)
	check(`INSERT INTO modelgateway.session_tariffs(runtime_per_hour,search_per_request) VALUES (0,0)`, sessioncost.PricesReady)
}
