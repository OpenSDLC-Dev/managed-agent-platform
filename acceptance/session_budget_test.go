package acceptance

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/api"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/api/apitest"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/blob"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/blob/blobtest"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/brain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/pgtest"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/provider"
	provideranthropic "github.com/OpenSDLC-Dev/managed-agent-platform/internal/provider/anthropic"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/secrets/local"
)

// The first call crosses the shared limit and requests a custom tool. Its
// answer drains without a second upstream request. A new brain then resumes
// the saved continuation using the updated budget and the second tariff.
func TestBudgetedGatewayPauseAndResume(t *testing.T) {
	testBudgetedGateway(t, budgetPause)
}

func TestRaisingBudgetWhileGatewayRefusalIsInFlight(t *testing.T) {
	testBudgetedGateway(t, budgetRaiseInFlight)
}

func TestBudgetedGatewayResumesWithUnpricedFallback(t *testing.T) {
	testBudgetedGateway(t, budgetLoseFallback)
}

type budgetScenario int

const (
	budgetPause budgetScenario = iota
	budgetRaiseInFlight
	budgetLoseFallback
)

func sessionLimit(s string) any {
	return map[string]any{"type": "limit", "max_list_cost": map[string]any{"amount": s, "currency": "CNY"}}
}

func budgetMessage(s string) any {
	return map[string]any{"type": "user.message", "content": []any{map[string]any{"type": "text", "text": s}}}
}

type budgetPlatform struct {
	pool   *pgxpool.Pool
	blobs  blob.Store
	key    string
	cp, gw *httptest.Server
	up     *scriptedAnthropicUpstream
	call   func(method, path string, body any, want int) map[string]any
}

func newBudgetPlatform(t *testing.T, turns []sseTurn) budgetPlatform {
	t.Helper()
	ctx := t.Context()
	pool := pgtest.NewPool(t)
	blobs := blobtest.Mem()
	cipher, err := local.New(local.Config{KeyID: "budget-test", Key: bytes.Repeat([]byte{7}, 32)})
	if err != nil {
		t.Fatal(err)
	}
	cp := httptest.NewServer(api.NewHandler(pool, blobs, cipher, nil, apitest.PasswordLogin(pool)))
	t.Cleanup(cp.Close)
	key := apitest.SetupKey(t, pool, cp.URL)
	up := newScriptedAnthropicUpstream(t, turns)
	gw, _ := startGateway(t, ctx, pool, cipher, up.srv.URL)
	if _, err = pool.Exec(ctx, `INSERT INTO session_billing_routes(routes) VALUES ('{"*":""}'); UPDATE modelgateway.deployments SET price_currency='CNY',price_input=1000,price_output=0,price_cache_read=0,price_cache_write=0;
	  INSERT INTO modelgateway.session_tariffs(runtime_per_hour) VALUES(0)`); err != nil {
		t.Fatal(err)
	}
	call := func(method, path string, body any, want int) map[string]any {
		t.Helper()
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		req, err := http.NewRequestWithContext(ctx, method, cp.URL+path, bytes.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("x-api-key", key)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("anthropic-version", "2023-06-01")
		req.Header.Set("anthropic-beta", "managed-agents-2026-04-01")
		res, err := cp.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var v map[string]any
		if err = json.NewDecoder(res.Body).Decode(&v); err != nil {
			t.Fatal(err)
		}
		if res.StatusCode != want {
			t.Fatalf("%s %s = %d %v", method, path, res.StatusCode, v)
		}
		return v
	}
	return budgetPlatform{pool: pool, blobs: blobs, key: key, cp: cp, gw: gw, up: up, call: call}
}

func testBudgetedGateway(t *testing.T, scenario budgetScenario) {
	raceRaise := scenario == budgetRaiseInFlight
	ctx := t.Context()
	f := newBudgetPlatform(t, []sseTurn{{toolID: "toolu_budget", toolName: "receipt", toolInput: "{}", stop: "tool_use"}, {text: "settled", stop: "end_turn"}})
	pool, up, call := f.pool, f.up, f.call
	gatewayURL := f.gw.URL
	beforeGateway, admit := make(chan struct{}), make(chan struct{})
	denied, release := make(chan int, 1), make(chan struct{})
	if raceRaise {
		var requests atomic.Int32
		proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if requests.Add(1) != 1 {
				f.gw.Config.Handler.ServeHTTP(w, r)
				return
			}
			close(beforeGateway)
			select {
			case <-admit:
			case <-r.Context().Done():
				return
			}
			recorded := httptest.NewRecorder()
			f.gw.Config.Handler.ServeHTTP(recorded, r)
			denied <- recorded.Code
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
			for k, vs := range recorded.Header() {
				w.Header()[k] = vs
			}
			w.WriteHeader(recorded.Code)
			_, _ = w.Write(recorded.Body.Bytes())
		}))
		t.Cleanup(proxy.Close)
		gatewayURL = proxy.URL
	}
	reg, err := provider.NewRegistry([]provider.Route{{Model: "*", Config: provider.Config{Protocol: "anthropic", BaseURL: gatewayURL, DelegatedInference: true}}}, map[string]provider.Factory{"anthropic": provideranthropic.New})
	if err != nil {
		t.Fatal(err)
	}
	if scenario == budgetLoseFallback {
		// Both targets qualify at creation. The next turn will have just one.
		if _, err := pool.Exec(ctx, `INSERT INTO modelgateway.spend_limits(org_id,limit_minor)
				SELECT DISTINCT org_id,1000 FROM workspaces;
			INSERT INTO modelgateway.deployments(id,provider_id,upstream_model,kind,price_input,price_output,price_cache_read,price_cache_write,price_currency)
				SELECT 'standby',provider_id,'standby','chat',1000,0,0,0,'CNY' FROM modelgateway.deployments;
			INSERT INTO modelgateway.alias_targets(alias,deployment_id,priority)
				SELECT alias,'standby',1 FROM modelgateway.alias_targets`); err != nil {
			t.Fatal(err)
		}
	}
	env := call("POST", "/v1/environments", map[string]any{"name": "budget-env", "config": map[string]any{"type": "self_hosted"}}, 200)
	agent := call("POST", "/v1/agents", map[string]any{"name": "budget-agent", "model": topologyModelAlias, "tools": []any{map[string]any{"type": "custom", "name": "receipt", "description": "Read a receipt", "input_schema": map[string]any{"type": "object"}}}}, 200)
	session := call("POST", "/v1/sessions", map[string]any{"agent": agent["id"], "environment_id": env["id"], "budget": sessionLimit("1"), "initial_events": []any{budgetMessage("read receipt")}}, 200)
	id := session["id"].(string)
	path := "/v1/sessions/" + id
	step := func(want bool) {
		t.Helper()
		b := brain.New(pool, reg, f.blobs, brain.Config{LeaseTTL: time.Minute})
		found, err := b.RunOnce(ctx)
		if err != nil || found != want {
			t.Fatalf("brain step = %v %v, want %v", found, err, want)
		}
	}
	latest := func() (string, []any) {
		t.Helper()
		log := call("GET", path+"/events?limit=100", nil, 200)["data"].([]any)
		var reason string
		for i, row := range log {
			ev := row.(map[string]any)
			if ev["type"] == "session.status_idle" {
				reason = ev["stop_reason"].(map[string]any)["type"].(string)
				if i == 0 || log[i-1].(map[string]any)["type"] != "session.usage" {
					t.Fatalf("usage missing before idle: %v", ev)
				}
			}
		}
		return reason, log
	}
	if raceRaise {
		handled := make(chan error, 1)
		go func() {
			b := brain.New(pool, reg, f.blobs, brain.Config{LeaseTTL: time.Minute})
			_, err := b.RunOnce(ctx)
			handled <- err
		}()
		timer := time.NewTimer(15 * time.Second)
		defer timer.Stop()
		defer func() {
			select {
			case <-admit:
			default:
				close(admit)
			}
			select {
			case <-release:
			default:
				close(release)
			}
		}()
		select {
		case <-beforeGateway:
		case <-timer.C:
			t.Fatal("brain did not reach gateway")
		}
		// Another thread has just settled one cent between the brain's check
		// and final admission at the gateway.
		if _, err := pool.Exec(ctx, `INSERT INTO session_cost_entries(workspace_id,session_id,kind,source_id,rates,quantities,units,settled)
			SELECT workspace_id,id,'model','sibling','{}','{}',36000000,true FROM sessions WHERE id=$1`, id); err != nil {
			t.Fatal(err)
		}
		close(admit)
		select {
		case code := <-denied:
			if code != 400 {
				t.Fatalf("gateway at cap = %d", code)
			}
		case <-timer.C:
			t.Fatal("no gateway refusal")
		}
		call("POST", path, map[string]any{"budget": sessionLimit("10")}, 200)
		close(release)
		select {
		case err := <-handled:
			if err != nil {
				t.Fatal(err)
			}
		case <-timer.C:
			t.Fatal("brain failed to handle refusal")
		}
		step(true)
		step(false)
		reason, log := latest()
		for _, raw := range log {
			if raw.(map[string]any)["type"] == "session.error" {
				t.Fatal("budget refusal became a model error")
			}
		}
		if reason != "requires_action" || len(up.recordedCalls()) != 1 {
			t.Fatalf("same turn retry: %s, %d upstream calls", reason, len(up.recordedCalls()))
		}
		return
	}
	step(true)
	reason, log := latest()
	if reason != "requires_action" {
		t.Fatalf("first idle = %s", reason)
	}
	var tool string
	for _, row := range log {
		ev := row.(map[string]any)
		if ev["type"] == "agent.custom_tool_use" {
			tool = ev["id"].(string)
		}
	}
	if tool == "" {
		t.Fatal("no pending tool")
	}
	post := func(event any, status int) {
		call("POST", path+"/events", map[string]any{"events": []any{event}}, status)
	}
	post(budgetMessage("must not be replayed"), 400)
	post(map[string]any{"type": "user.custom_tool_result", "custom_tool_use_id": tool, "content": []any{map[string]any{"type": "text", "text": "done"}}}, 200)
	step(true)
	reason, _ = latest()
	client := anthropic.NewClient(option.WithAPIKey(f.key), option.WithBaseURL(f.cp.URL))
	paused, err := client.Beta.Sessions.Get(ctx, id, anthropic.BetaSessionGetParams{})
	if err != nil {
		t.Fatal(err)
	}
	if reason != "budget_reached" || len(up.recordedCalls()) != 1 ||
		paused.Usage.ListCost.Amount != "2" || paused.Usage.ListCost.Currency != "CNY" ||
		paused.Budget.MaxListCost.Amount != "1" || paused.Budget.MaxListCost.Currency != "CNY" {
		t.Fatalf("paused %s, calls %d, usage %+v, budget %+v", reason, len(up.recordedCalls()), paused.Usage, paused.Budget)
	}
	post(map[string]any{"type": "user.interrupt"}, 200)
	_, log = latest()
	for _, row := range log {
		if row.(map[string]any)["type"] == "user.interrupt" {
			t.Fatal("idle interrupt was persisted")
		}
	}
	if scenario == budgetLoseFallback {
		if _, err := pool.Exec(ctx, `UPDATE modelgateway.deployments SET price_cache_write=NULL WHERE id='standby'`); err != nil {
			t.Fatal(err)
		}
	}
	call("POST", path, map[string]any{"budget": sessionLimit("1")}, 400)
	if _, err = pool.Exec(ctx, `UPDATE modelgateway.deployments SET price_input=2000`); err != nil {
		t.Fatal(err)
	}
	call("POST", path, map[string]any{"budget": sessionLimit("10")}, 200)
	call("POST", path, map[string]any{"budget": sessionLimit("10")}, 200)
	step(true)
	step(false)
	reason, _ = latest()
	final, err := client.Beta.Sessions.Get(ctx, id, anthropic.BetaSessionGetParams{})
	if err != nil {
		t.Fatal(err)
	}
	if reason != "end_turn" || len(up.recordedCalls()) != 2 || final.Usage.ListCost.Amount != "5" {
		t.Fatalf("resumed %s, calls %d, cost %+v", reason, len(up.recordedCalls()), final.Usage.ListCost)
	}
	if scenario == budgetLoseFallback {
		// The terminal frame can precede the deferred ledger commit. Drain
		// both handlers before reading the final organization total.
		f.gw.Close()
		var ok bool
		if err := pool.QueryRow(ctx, `SELECT NOT s.budget_price_unknown AND m.cost_cny=0.045
			FROM sessions s JOIN workspaces w ON w.id=s.workspace_id
			JOIN modelgateway.monthly_spend m ON m.org_id=w.org_id WHERE s.id=$1`, id).Scan(&ok); err != nil || !ok {
			t.Fatalf("session and organization did not settle both calls: %v %v", ok, err)
		}
	}
}

// The streaming terminal can arrive before the gateway posts its charge.
// The next turn tests a settled balance or an interrupted report, so wait
// for that specific state before changing prices or the limit.
func (f budgetPlatform) waitForCharge(t *testing.T, id string, pending bool) {
	t.Helper()
	query := `SELECT EXISTS (SELECT FROM modelgateway.usage WHERE session_id=$1 AND cost_currency='CNY' AND cost>0)`
	if pending {
		query = `SELECT EXISTS (SELECT FROM modelgateway.pending_usage WHERE session_id=$1)`
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	tick := time.NewTicker(25 * time.Millisecond)
	defer tick.Stop()
	for {
		var saved bool
		if err := f.pool.QueryRow(ctx, query, id).Scan(&saved); err != nil {
			t.Fatal(err)
		}
		if saved {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("missing model charge, pending=%v", pending)
		case <-tick.C:
		}
	}
}

// A refusal before dispatch must leave the thread recoverable without
// inventing a model charge or producing a grading verdict.
func TestOrganizationSpendPause(t *testing.T) {
	const mixed = `INSERT INTO modelgateway.deployments(id,provider_id,upstream_model,kind,price_output,price_cache_read,price_cache_write,price_currency)
		SELECT 'standby',provider_id,'standby','chat',0,0,0,'CNY' FROM modelgateway.deployments;
		INSERT INTO modelgateway.alias_targets(alias,deployment_id,priority)
		SELECT alias,'standby',1 FROM modelgateway.alias_targets`
	const disable = "UPDATE modelgateway.spend_limits SET limit_minor=NULL"
	const enable = "UPDATE modelgateway.spend_limits SET limit_minor=100"
	const reprice = "UPDATE modelgateway.deployments SET price_input=1000,price_currency='CNY'"
	const outage = "ALTER TABLE modelgateway.usage ADD CONSTRAINT no_usage CHECK(false) NOT VALID"
	const restore = "ALTER TABLE modelgateway.usage DROP CONSTRAINT no_usage"
	for _, tc := range []struct {
		name                         string
		grade, budget, queued        bool
		before, stop, repair, reason string
	}{
		{name: "zero", stop: "UPDATE modelgateway.spend_limits SET limit_minor=0", repair: enable, reason: "zero spending limit"},
		{name: "queued while grading", grade: true, queued: true, stop: "UPDATE modelgateway.spend_limits SET limit_minor=0", repair: enable, reason: "zero spending limit"},
		{name: "record error", stop: "ALTER TABLE work_items ADD CONSTRAINT no_refusal CHECK (NOT (metadata ? 'spend_refusal_generation')); UPDATE modelgateway.spend_limits SET limit_minor=0", repair: enable, reason: "zero spending limit"},
		{name: "settled", grade: true, budget: true, stop: "UPDATE modelgateway.spend_limits SET limit_minor=1", repair: enable, reason: "usage limits"},
		{name: "no price", budget: true, stop: "UPDATE modelgateway.deployments SET price_input=NULL", repair: reprice, reason: "complete CNY price"},
		{name: "grading without price", grade: true, budget: true, stop: "UPDATE modelgateway.deployments SET price_currency='USD'", repair: reprice, reason: "complete CNY price"},
		{name: "disable and reprice", budget: true, before: mixed, stop: disable, repair: reprice, reason: "every eligible deployment"},
		{name: "disable and reenable", grade: true, budget: true, before: mixed, stop: disable, repair: enable, reason: "every eligible deployment"},
		{name: "pending settlement", budget: true, before: outage, repair: restore, reason: "pending settlement"},
		{name: "grading during settlement outage", grade: true, before: outage, repair: restore, reason: "pending settlement"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			turn := sseTurn{text: "work", stop: "end_turn"}
			f := newBudgetPlatform(t, []sseTurn{turn, turn, {text: "Complete.\nVERDICT: satisfied", stop: "end_turn"}})
			exec := func(sql string) {
				t.Helper()
				if _, err := f.pool.Exec(ctx, sql); err != nil {
					t.Fatal(err)
				}
			}
			exec(`INSERT INTO modelgateway.spend_limits(org_id,limit_minor) SELECT DISTINCT org_id,100 FROM workspaces`)
			if tc.before != "" {
				exec(tc.before)
			}
			reg, err := provider.NewRegistry([]provider.Route{{Model: "*", Config: provider.Config{Protocol: "anthropic", BaseURL: f.gw.URL, DelegatedInference: true}}}, map[string]provider.Factory{"anthropic": provideranthropic.New})
			if err != nil {
				t.Fatal(err)
			}
			step := func(want bool) {
				t.Helper()
				found, err := brain.New(f.pool, reg, f.blobs, brain.Config{}).RunOnce(ctx)
				if err != nil || found != want {
					t.Fatalf("brain step = %v %v, want %v", found, err, want)
				}
			}
			env := f.call("POST", "/v1/environments", map[string]any{"name": "meter", "config": map[string]any{"type": "self_hosted"}}, 200)
			agent := f.call("POST", "/v1/agents", map[string]any{"name": "meter", "model": topologyModelAlias}, 200)
			setup := map[string]any{"agent": agent["id"], "environment_id": env["id"]}
			if tc.budget {
				setup["budget"] = sessionLimit("30")
			}
			id := f.call("POST", "/v1/sessions", setup, 200)["id"].(string)
			path := "/v1/sessions/" + id
			send := func(event any) {
				t.Helper()
				f.call("POST", path+"/events", map[string]any{"events": []any{event}}, 200)
			}
			if tc.grade {
				send(map[string]any{"type": "user.define_outcome", "description": "Complete", "rubric": map[string]string{"type": "text", "content": "Complete the task."}, "max_iterations": 2})
			} else {
				send(budgetMessage("begin"))
			}
			step(true)
			f.waitForCharge(t, id, tc.before == outage)
			if tc.queued {
				send(budgetMessage("add a chart"))
			}
			if tc.stop != "" {
				exec(tc.stop)
			}
			if !tc.grade {
				send(budgetMessage("second"))
			}
			step(true)
			step(false)
			client := anthropic.NewClient(option.WithAPIKey(f.key), option.WithBaseURL(f.cp.URL))
			list := func() []anthropic.BetaManagedAgentsSessionEventUnion {
				t.Helper()
				page, err := client.Beta.Sessions.Events.List(ctx, id, anthropic.BetaSessionEventListParams{Limit: anthropic.Int(100)})
				if err != nil {
					t.Fatal(err)
				}
				return page.Data
			}
			var notices int
			var pausedStart string
			for _, ev := range list() {
				switch ev.Type {
				case "session.error":
					notice := ev.AsSessionError().Error
					if notice.Type != "model_request_failed_error" || notice.RetryStatus.Type != "exhausted" || !strings.Contains(notice.Message, tc.reason) {
						t.Fatalf("wrong refusal: %s", ev.RawJSON())
					}
					if tc.grade && strings.Contains(notice.Message, "will process it with your next message") != tc.queued {
						t.Fatalf("queued=%v, notice=%s", tc.queued, notice.Message)
					}
					notices++
				case "span.outcome_evaluation_start":
					pausedStart = ev.ID
				case "span.outcome_evaluation_end", "session.status_terminated":
					t.Fatalf("premature settlement: %s", ev.RawJSON())
				}
			}
			view := f.call("GET", path, nil, 200)
			if view["status"] != "idle" || notices != 1 || len(f.up.recordedCalls()) != 1 {
				t.Fatalf("status=%v notices=%d calls=%d", view["status"], notices, len(f.up.recordedCalls()))
			}
			var clean bool
			if err := f.pool.QueryRow(ctx, `SELECT NOT s.budget_price_unknown AND t.awaiting_tool_message
					AND (NOT $2 OR s.budget_minor='30')
					AND t.stop_reason->>'type'='budget_reached'
					AND (SELECT count(*)=1 AND bool_and(settled AND units IS NOT NULL) FROM session_cost_entries WHERE session_id=s.id AND kind='model')
					FROM sessions s JOIN session_threads t ON t.session_id=s.id WHERE s.id=$1`, id, tc.budget).Scan(&clean); err != nil || !clean {
				t.Fatalf("waiting thread and one known charge = %v %v", clean, err)
			}
			outcome := func(v map[string]any) any { return v["outcome_evaluations"].([]any)[0].(map[string]any)["result"] }
			if tc.grade && (pausedStart == "" || outcome(view) != "running") {
				t.Fatalf("blocked grading: %v", view["outcome_evaluations"])
			}
			exec(tc.repair)
			if tc.budget && tc.before == "" {
				f.call("POST", path, map[string]any{"budget": sessionLimit("60")}, 200)
			}
			step(false)
			send(budgetMessage("continue the report"))
			step(true)
			want := 2
			if tc.grade {
				step(true)
				want++
				if v := f.call("GET", path, nil, 200); outcome(v) != "satisfied" {
					t.Fatalf("grading after recovery: %v", v["outcome_evaluations"])
				}
				var starts, ends int
				var resumedStart string
				for _, ev := range list() {
					switch ev.Type {
					case "span.outcome_evaluation_start":
						starts++
						if ev.ID != pausedStart {
							resumedStart = ev.ID
						}
					case "span.outcome_evaluation_end":
						ends++
						end := ev.AsSpanOutcomeEvaluationEnd()
						if resumedStart == "" || end.OutcomeEvaluationStartID != resumedStart || end.Result != "satisfied" {
							t.Fatalf("unexpected verdict: %s", ev.RawJSON())
						}
					}
				}
				if starts != 2 || ends != 1 {
					t.Fatalf("grading spans after recovery: starts=%d ends=%d", starts, ends)
				}
			}
			step(false)
			if tc.before == mixed {
				var intact bool
				if err := f.pool.QueryRow(ctx, `SELECT budget_minor='30' AND NOT budget_price_unknown FROM sessions WHERE id=$1`, id).Scan(&intact); err != nil || !intact {
					t.Fatalf("session budget after recovery: %v %v", intact, err)
				}
			}
			calls := f.up.recordedCalls()
			if len(calls) != want {
				t.Fatalf("calls after recovery=%d, want %d", len(calls), want)
			}
			if tc.queued {
				body := calls[1].Body
				if strings.Count(body, "add a chart") != 1 || strings.Count(body, "continue the report") != 1 ||
					strings.Index(body, "add a chart") > strings.Index(body, "continue the report") {
					t.Fatal("expected both messages once, in order, on the resumed turn")
				}
			}
		})
	}
}
