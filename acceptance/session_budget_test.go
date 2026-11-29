package acceptance

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/api"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/api/apitest"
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
	up := newScriptedAnthropicUpstream(t, []sseTurn{{toolID: "toolu_budget", toolName: "receipt", toolInput: "{}", stop: "tool_use"}, {text: "settled", stop: "end_turn"}})
	gw, _ := startGateway(t, ctx, pool, cipher, up.srv.URL)
	reg, err := provider.NewRegistry([]provider.Route{{Model: "*", Config: provider.Config{Protocol: "anthropic", BaseURL: gw.URL, DelegatedInference: true}}}, map[string]provider.Factory{"anthropic": provideranthropic.New})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, `INSERT INTO session_billing_routes(routes) VALUES ('{"*":""}'); UPDATE modelgateway.deployments SET price_currency='USD',price_input=1000,price_output=0,price_cache_read=0,price_cache_write=0;
	  INSERT INTO modelgateway.session_tariffs(runtime_usd_per_hour) VALUES(0)`); err != nil {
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
	env := call("POST", "/v1/environments", map[string]any{"name": "budget-env", "config": map[string]any{"type": "self_hosted"}}, 200)
	agent := call("POST", "/v1/agents", map[string]any{"name": "budget-agent", "model": topologyModelAlias, "tools": []any{map[string]any{"type": "custom", "name": "receipt", "description": "Read a receipt", "input_schema": map[string]any{"type": "object"}}}}, 200)
	limit := func(s string) any {
		return map[string]any{"type": "limit", "max_list_cost": map[string]any{"amount": s, "currency": "USD"}}
	}
	text := func(s string) any {
		return map[string]any{"type": "user.message", "content": []any{map[string]any{"type": "text", "text": s}}}
	}
	session := call("POST", "/v1/sessions", map[string]any{"agent": agent["id"], "environment_id": env["id"], "budget": limit("1"), "initial_events": []any{text("read receipt")}}, 200)
	id := session["id"].(string)
	path := "/v1/sessions/" + id
	step := func(want bool) {
		t.Helper()
		b := brain.New(pool, reg, blobs, brain.Config{LeaseTTL: time.Minute})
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
	post(text("must not be replayed"), 400)
	post(map[string]any{"type": "user.custom_tool_result", "custom_tool_use_id": tool, "content": []any{map[string]any{"type": "text", "text": "done"}}}, 200)
	step(true)
	reason, _ = latest()
	client := anthropic.NewClient(option.WithAPIKey(key), option.WithBaseURL(cp.URL))
	paused, err := client.Beta.Sessions.Get(ctx, id, anthropic.BetaSessionGetParams{})
	if err != nil {
		t.Fatal(err)
	}
	if reason != "budget_reached" || len(up.recordedCalls()) != 1 || paused.Usage.ListCost.Amount != "2" || paused.Budget.MaxListCost.Amount != "1" {
		t.Fatalf("paused %s, calls %d, usage %+v, budget %+v", reason, len(up.recordedCalls()), paused.Usage, paused.Budget)
	}
	post(map[string]any{"type": "user.interrupt"}, 200)
	_, log = latest()
	for _, row := range log {
		if row.(map[string]any)["type"] == "user.interrupt" {
			t.Fatal("idle interrupt was persisted")
		}
	}
	call("POST", path, map[string]any{"budget": limit("1")}, 400)
	if _, err = pool.Exec(ctx, `UPDATE modelgateway.deployments SET price_input=2000`); err != nil {
		t.Fatal(err)
	}
	call("POST", path, map[string]any{"budget": limit("10")}, 200)
	call("POST", path, map[string]any{"budget": limit("10")}, 200)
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
}
