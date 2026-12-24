package modelgateway_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/apikey"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/modelgateway/store"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/provider"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/queue"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sessioncost"
	"github.com/anthropics/anthropic-sdk-go"
)

func monthlyPrice(d *store.Deployment) {
	// The fake reports five input and two output tokens. One call costs one fen.
	in, zero := 2000.0, 0.0
	d.PriceCurrency = "CNY"
	d.Prices = store.Prices{Input: &in, Output: &zero, CacheWrite: &zero, CacheRead: &zero}
}

const monthlyMessage = `{"model":"meter","messages":[{"role":"user","content":"hi"}],"max_tokens":10}`

func TestMonthlySpendAcrossWorkspaces(t *testing.T) {
	e := newEnv(t)
	up := newFake(t, message("ok"))
	p := e.provider(up.URL)
	e.credential(p, "sk-upstream-1", 1)
	e.alias("meter", target(e.deployment(p, "m", monthlyPrice), 0))
	key := e.ownedKey("principal_meters", "user", "admin", "key_meter")
	_, err := e.pool.Exec(e.ctx, `INSERT INTO workspaces(id,public_id,name) VALUES('second','wrkspc_00000000000000000000000002','Second')`)
	e.must(err)
	const other = "sk-map-api01-owned-other"
	_, err = e.pool.Exec(e.ctx, `INSERT INTO api_keys(id,name,workspace_id,owner_principal_id,owned_key_hash,created_by)
 VALUES('key_second','Second','second','principal_meters',$1,'principal_meters')`, apikey.Hash(other))
	e.must(err)
	_, it := e.delegated("principal_pgtest")
	fen := int64(1)
	_, err = e.s.SetSpendLimit(e.ctx, &fen, nil)
	e.must(err)
	e.start()
	do := func(caller, path, body string, want int) {
		t.Helper()
		resp, b := e.do("POST", path, body, map[string]string{"x-api-key": caller})
		if resp.StatusCode != want {
			t.Fatalf("%s: %d want %d: %s", path, resp.StatusCode, want, b)
		}
		if want == 400 {
			first := time.Now().UTC()
			reset := time.Date(first.Year(), first.Month()+1, 1, 0, 0, 0, 0, time.UTC).Format("2006-01-02")
			if resp.Header.Get("Content-Type") != "application/json" || resp.Header.Get("x-should-retry") != "false" || !strings.Contains(string(b), `"type":"invalid_request_error"`) || !strings.Contains(string(b), "You will regain access on "+reset+" at 00:00 UTC.") {
				t.Fatalf("%s: %s %s", path, resp.Header, b)
			}
		}
	}
	do(key, "/v1/messages/count_tokens", monthlyMessage, 200)
	do(other, "/v1/messages", monthlyMessage, 200)
	for _, space := range []string{"default", "second"} {
		v, err := e.s.SpendLimit(e.ctx, space)
		e.must(err)
		if v.SettledCNY != "0.01" || !v.Reached {
			t.Fatalf("workspace %s: %+v", space, v)
		}
	}
	do(key, "/v1/messages", monthlyMessage, 400)
	do(other, "/anthropic/v1/messages", strings.Replace(monthlyMessage, "{", `{"stream":true,`, 1), 400)
	do(key, "/v1/messages/count_tokens", monthlyMessage, 400)
	do(it.InferenceToken, "/v1/messages", monthlyMessage, 400)
	do(key, "/openai/v1/chat/completions", monthlyMessage, 400)
	do(key, "/v1/responses", `{"model":"meter","input":"hi"}`, 400)
	if res, b := e.do("GET", "/v1/models", "", map[string]string{"x-api-key": key}); res.StatusCode != 200 {
		t.Fatalf("models %d %s", res.StatusCode, b)
	}
	if n := len(up.recorded()); n != 2 {
		t.Fatalf("%d calls reached the provider", n)
	}
	_, err = e.s.SetSpendLimit(e.ctx, nil, nil)
	e.must(err)
	do(key, "/v1/messages", monthlyMessage, 200)
	v, err := e.s.SetSpendLimit(e.ctx, &fen, nil)
	e.must(err)
	if v.SettledCNY != "0.02" || !v.Reached {
		t.Fatalf("after restoring limit: %+v", v)
	}
	do(key, "/v1/messages", monthlyMessage, 400)
}

// Each call reports five input tokens. The first cost rounds to one fen
// in float64. The second fills the exact gap in the numeric ledger.
func TestMonthlySpendExactThreshold(t *testing.T) {
	e := newEnv(t)
	up := newFake(t, message("ok"))
	p := e.provider(up.URL)
	e.credential(p, "sk-upstream-threshold", 1)
	d := e.deployment(p, "m", monthlyPrice)
	e.alias("meter", target(d, 0))
	key := e.key()
	fen := int64(1)
	_, err := e.s.SetSpendLimit(e.ctx, &fen, nil)
	e.must(err)
	e.start()
	for _, step := range []struct {
		rate, settled string
		reached       bool
		status        int
	}{
		{"1999.999999999999999999", "0.009999999999999999999995", false, 200},
		{"0.000000000000000001", "0.01", true, 200},
		{"2000", "0.01", true, 400},
	} {
		_, err := e.pool.Exec(e.ctx, `UPDATE modelgateway.deployments SET price_input=$2::text::numeric WHERE id=$1`, d.ID, step.rate)
		e.must(err)
		resp, _ := e.do("POST", "/v1/messages", monthlyMessage, map[string]string{"x-api-key": key})
		v, err := e.s.SpendLimit(e.ctx, "default")
		e.must(err)
		if resp.StatusCode != step.status || v.SettledCNY != step.settled || v.Reached != step.reached {
			t.Fatalf("rate %s: status %d, spend %+v, want %+v", step.rate, resp.StatusCode, v, step)
		}
	}
	if n := len(up.recorded()); n != 2 {
		t.Fatalf("%d calls reached the provider, want 2", n)
	}
}

func TestMonthlySpendRequiresCompleteCNY(t *testing.T) {
	e := newEnv(t)
	up := newFake(t, message("ok"))
	p := e.provider(up.URL)
	e.credential(p, "sk-upstream-mix", 1)
	foreign := e.deployment(p, "usd", monthlyPrice, func(d *store.Deployment) { d.PriceCurrency = "USD" })
	partial := e.deployment(p, "partial", monthlyPrice, func(d *store.Deployment) { d.Prices.CacheRead = nil })
	priced := e.deployment(p, "priced", monthlyPrice)
	e.alias("meter", target(foreign, 0), target(partial, 1), target(priced, 2))
	e.alias("unpriced", target(foreign, 0), target(partial, 1))
	key := e.key()
	fen := int64(100)
	_, err := e.s.SetSpendLimit(e.ctx, &fen, nil)
	e.must(err)
	e.start()
	do := func(alias string) int {
		resp, _ := e.do("POST", "/v1/messages", strings.Replace(monthlyMessage, "meter", alias, 1), map[string]string{"x-api-key": key})
		return resp.StatusCode
	}
	if got := do("unpriced"); got != 400 {
		t.Fatalf("unpriced status %d", got)
	}
	if got := do("meter"); got != 200 {
		t.Fatalf("mixed alias: %d", got)
	}
	if calls := up.recorded(); len(calls) != 1 || calls[0].Model != "priced" {
		t.Fatalf("selected targets: %v", calls)
	}
	_, err = e.s.SetSpendLimit(e.ctx, nil, nil)
	e.must(err)
	if got := do("unpriced"); got != 200 {
		t.Fatalf("disabled status %d", got)
	}
	v, err := e.s.SpendLimit(e.ctx, "default")
	e.must(err)
	if v.SettledCNY != "0.01" {
		t.Fatalf("counted other currency: %+v", v)
	}
}

func TestMonthlySpendConcurrentSettlement(t *testing.T) {
	e := newEnv(t)
	arrived := make(chan struct{}, 2)
	release := make(chan struct{})
	up := newFake(t, func(w http.ResponseWriter, r *http.Request, c fakeCall) {
		select {
		case arrived <- struct{}{}:
		case <-r.Context().Done():
			return
		}
		select {
		case <-release:
			message("ok")(w, r, c)
		case <-r.Context().Done():
		}
	})
	p := e.provider(up.URL)
	e.credential(p, "sk-upstream-parallel", 1)
	e.alias("meter", target(e.deployment(p, "m", monthlyPrice), 0))
	key := e.key()
	one := int64(1)
	_, err := e.s.SetSpendLimit(e.ctx, &one, nil)
	e.must(err)
	e.start()
	status := make(chan int, 2)
	for range 2 {
		req, err := http.NewRequestWithContext(t.Context(), "POST", "/v1/messages", strings.NewReader(monthlyMessage))
		e.must(err)
		req.Header.Set("x-api-key", key)
		go func() {
			w := httptest.NewRecorder()
			e.handler.ServeHTTP(w, req)
			status <- w.Code
		}()
	}
	for range 2 {
		select {
		case <-arrived:
		case s := <-status:
			close(release)
			t.Fatalf("early status %d", s)
		case <-time.After(10 * time.Second):
			close(release)
			t.Fatal("two in-flight calls never reached the vendor")
		}
	}
	close(release)
	for range 2 {
		if s := <-status; s != 200 {
			t.Fatalf("inflight status %d", s)
		}
	}
	v, err := e.s.SpendLimit(e.ctx, "default")
	e.must(err)
	if v.SettledCNY != "0.02" || !v.Reached {
		t.Fatalf("settled %+v", v)
	}
	res, _ := e.do("POST", "/v1/messages", monthlyMessage, map[string]string{"x-api-key": key})
	if res.StatusCode != 400 || len(up.recorded()) != 2 {
		t.Fatalf("new call got %d, %d upstream calls", res.StatusCode, len(up.recorded()))
	}
}

func TestMonthlySpendCoversDiagnosticsAndVectors(t *testing.T) {
	e := newEnv(t)
	up := newFake(t, message("ok"))
	p := e.provider(up.URL)
	e.credential(p, "sk-diagnostic", 1)
	d := e.deployment(p, "diag", monthlyPrice)
	vf := newFake(t, vectors)
	vp := onOpenAI(e, "gitee", vf.URL)
	e.alias("text", target(e.deployment(vp, "emb", monthlyPrice, func(d *store.Deployment) { d.Kind = store.KindEmbedding }), 0))
	e.alias("ranker", target(e.deployment(vp, "rank", monthlyPrice, func(d *store.Deployment) { d.Kind = store.KindRerank }), 0))
	key := e.key()
	e.startProbing()
	one := int64(1)
	_, err := e.s.SetSpendLimit(e.ctx, &one, nil)
	e.must(err)
	first, _ := e.test(d.ID, "")
	if len(first) != 1 || !first[0].OK {
		t.Fatalf("diagnostic: %v", first)
	}
	second, _ := e.test(d.ID, "")
	if len(second) != 1 || second[0].Error == nil || second[0].Error.Type != "invalid_request_error" || len(up.recorded()) != 1 {
		t.Fatalf("over limit: %v", second)
	}
	for path, body := range map[string]string{"/v1/embeddings": clientText, "/openai/v1/rerank": clientRerank} {
		resp, raw := e.do("POST", path, body, map[string]string{"Authorization": "Bearer " + key})
		if resp.StatusCode != 400 || !strings.Contains(string(raw), "00:00 UTC.") {
			t.Fatalf("%s: %d %s", path, resp.StatusCode, raw)
		}
	}
	if len(vf.recorded()) != 0 {
		t.Fatal("forwarded a vector request")
	}
}

func TestMonthlySpendZeroAndRecovery(t *testing.T) {
	e := newEnv(t)
	up := newFake(t, message("ok"))
	p := e.provider(up.URL)
	e.credential(p, "sk-zero-limit", 1)
	e.alias("meter", target(e.deployment(p, "priced", monthlyPrice), 0))
	key := e.key()
	zero := int64(0)
	_, err := e.s.SetSpendLimit(e.ctx, &zero, nil)
	e.must(err)
	e.start()
	for _, path := range []string{"/v1/messages", "/v1/messages/count_tokens"} {
		resp, b := e.do("POST", path, monthlyMessage, map[string]string{"x-api-key": key})
		if resp.StatusCode != 400 || resp.Header.Get("x-should-retry") != "false" ||
			!strings.Contains(string(b), "zero spending limit") || !strings.Contains(string(b), "00:00 UTC.") || strings.Contains(string(b), "regain access") {
			t.Fatalf("%s: %d %s", path, resp.StatusCode, b)
		}
	}
	if len(up.recorded()) != 0 {
		t.Fatal("zero limit allowed traffic")
	}
	_, err = e.s.SetSpendLimit(e.ctx, nil, nil)
	e.must(err)
	resp, b := e.do("POST", "/v1/messages", monthlyMessage, map[string]string{"x-api-key": key})
	if resp.StatusCode != 200 || len(up.recorded()) != 1 {
		t.Fatalf("after disabling %d %s", resp.StatusCode, b)
	}
}

func TestMonthlySpendChargesSessionOnce(t *testing.T) {
	e := newEnv(t)
	up := newFake(t, message("ok"))
	p := e.provider(up.URL)
	e.credential(p, "sk-upstream-meter", 1)
	d := e.deployment(p, "meter", monthlyPrice)
	e.alias("meter", target(d, 0))
	key := e.key()
	_, it := e.delegated("principal_pgtest")
	fen := int64(1)
	_, err := e.s.SetSpendLimit(e.ctx, &fen, nil)
	e.must(err)
	e.start()
	resp, b := e.do("POST", "/v1/messages", monthlyMessage, map[string]string{"x-api-key": it.InferenceToken})
	if resp.StatusCode != 200 {
		t.Fatalf("delegated status %d: %s", resp.StatusCode, b)
	}
	v, err := e.s.SpendLimit(e.ctx, "default")
	e.must(err)
	if !v.Reached || v.SettledCNY != "0.01" {
		t.Fatalf("session charge %+v", v)
	}
	resp, _ = e.do("POST", "/v1/messages", monthlyMessage, map[string]string{"x-api-key": key})
	if resp.StatusCode != 400 || len(up.recorded()) != 1 {
		t.Fatalf("direct after delegated %d, calls %d", resp.StatusCode, len(up.recorded()))
	}
}

func TestMonthlySpendCurrentRatesBeforeDispatch(t *testing.T) {
	e := newEnv(t)
	up := newFake(t, message("ok"))
	p := e.provider(up.URL)
	e.credential(p, "sk-upstream-catalog", 1)
	d := e.deployment(p, "meter", monthlyPrice)
	e.alias("meter", target(d, 0))
	key := e.key()
	fen := int64(1)
	_, err := e.s.SetSpendLimit(e.ctx, &fen, nil)
	e.must(err)
	e.start()
	for _, tc := range []struct {
		currency string
		rate     any
		want     int
	}{
		{"CNY", nil, 400}, {"USD", "0", 400}, {"CNY", "NaN", 400}, {"CNY", "Infinity", 400}, {"CNY", "0", 200},
	} {
		_, err := e.pool.Exec(e.ctx, `UPDATE modelgateway.deployments SET price_currency=$2,price_cache_write=$3::text::numeric WHERE id=$1`, d.ID, tc.currency, tc.rate)
		e.must(err)
		resp, b := e.do("POST", "/v1/messages", monthlyMessage, map[string]string{"x-api-key": key})
		if resp.StatusCode != tc.want {
			t.Fatalf("%+v: %d %s", tc, resp.StatusCode, b)
		}
	}
	if len(up.recorded()) != 1 {
		t.Fatalf("upstream called %d times", len(up.recorded()))
	}
}

// A stream must fail as a regular HTTP error before any SSE data is written.
// This also checks token counting against the official client.
func TestMonthlySpendSDK(t *testing.T) {
	e := newEnv(t)
	up := newFake(t, message("ok"))
	p := e.provider(up.URL)
	e.credential(p, "sk-test-upstream", 1)
	e.alias("meter", target(e.deployment(p, "m", monthlyPrice), 0))
	key := e.key()
	zero := int64(0)
	_, err := e.s.SetSpendLimit(e.ctx, &zero, nil)
	e.must(err)
	e.start()
	client := e.client(key)
	check := func(action string, err error) {
		t.Helper()
		var apiErr *anthropic.Error
		if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusBadRequest || apiErr.Response == nil ||
			apiErr.Response.Header.Get("x-should-retry") != "false" || !strings.Contains(apiErr.RawJSON(), "invalid_request_error") || !strings.Contains(apiErr.RawJSON(), "00:00 UTC.") {
			t.Fatalf("%s: %v", action, err)
		}
	}
	params := anthropic.MessageNewParams{Model: "meter", MaxTokens: 5, Messages: hello()}
	_, err = client.Messages.New(e.ctx, params)
	check("create", err)
	_, err = client.Messages.CountTokens(e.ctx, anthropic.MessageCountTokensParams{Model: "meter", Messages: hello()})
	check("count", err)
	stream := client.Messages.NewStreaming(e.ctx, params)
	defer stream.Close()
	if stream.Next() {
		t.Fatal("stream emitted data past its limit")
	}
	check("stream", stream.Err())
	if len(up.recorded()) != 0 {
		t.Fatal("unexpected upstream request")
	}
}

// Price changes happen after dispatch but before even the first response byte.
func TestMonthlySpendChargesTheDispatchQuote(t *testing.T) {
	for _, tc := range []struct{ source, edit string }{
		{"direct", "price_input=6000"},
		{"session", "price_currency='USD'"},
		{"diagnostic", "price_cache_read=NULL"},
	} {
		t.Run(tc.source, func(t *testing.T) {
			e := newEnv(t)
			var id string
			up := newFake(t, func(w http.ResponseWriter, r *http.Request, c fakeCall) {
				if tag, err := e.pool.Exec(r.Context(), "UPDATE modelgateway.deployments SET "+tc.edit+" WHERE id=$1", id); err != nil || tag.RowsAffected() != 1 {
					t.Errorf("edit during dispatch: %v %v", tag, err)
					w.WriteHeader(500)
					return
				}
				message("ok")(w, r, c)
			})
			p := e.provider(up.URL)
			e.credential(p, "sk-meter-quote", 1)
			d := e.deployment(p, "model", monthlyPrice)
			id = d.ID
			e.alias("meter", target(d, 0))
			fen := int64(1)
			_, err := e.s.SetSpendLimit(e.ctx, &fen, nil)
			e.must(err)
			if tc.source == "diagnostic" {
				e.startProbing()
				v, _ := e.test(id, "")
				if len(v) != 1 || !v[0].OK {
					t.Fatalf("diagnostic: %v", v)
				}
			} else {
				key := e.key()
				if tc.source == "session" {
					_, it := e.delegated("principal_pgtest")
					key = it.InferenceToken
				}
				e.start()
				resp, raw := e.do("POST", "/v1/messages", monthlyMessage, map[string]string{"x-api-key": key})
				if resp.StatusCode != 200 {
					t.Fatalf("message %d: %s", resp.StatusCode, raw)
				}
			}
			v, err := e.s.SpendLimit(e.ctx, "default")
			e.must(err)
			if !v.Reached || v.SettledCNY != "0.01" || len(up.recorded()) != 1 {
				t.Fatalf("settled %+v after %d calls", v, len(up.recorded()))
			}
		})
	}
}

// Route filtering precedes the first attempt. A retry must see the new
// prices at dispatch and skip a fallback that lost its complete quote.
func TestMonthlySpendRequotesOnFallback(t *testing.T) {
	for _, tc := range []struct {
		source, change string
	}{
		{"direct", "withdraw"}, {"session", "withdraw"}, {"budgeted", "withdraw"},
		{"direct", "currency"}, {"session", "currency"}, {"budgeted", "currency"},
		{"direct", "delete"}, {"session", "delete"}, {"budgeted", "delete"},
	} {
		t.Run(tc.source+"/"+tc.change, func(t *testing.T) {
			e := newEnv(t)
			up := newFake(t, func(w http.ResponseWriter, r *http.Request, c fakeCall) {
				if c.Model == "primary" {
					edit := `UPDATE modelgateway.deployments SET price_input=4000 WHERE upstream_model='backup';`
					switch tc.change {
					case "currency":
						edit += `UPDATE modelgateway.deployments SET price_currency='USD' WHERE upstream_model='withdrawn'`
					case "withdraw":
						edit += `UPDATE modelgateway.deployments SET price_cache_write=NULL WHERE upstream_model='withdrawn'`
					case "delete":
						edit += `DELETE FROM modelgateway.alias_targets
                           WHERE deployment_id IN (SELECT id FROM modelgateway.deployments WHERE upstream_model='withdrawn');
                          DELETE FROM modelgateway.deployments WHERE upstream_model='withdrawn'`
					default:
						t.Errorf("unexpected change %s", tc.change)
					}
					if tag, err := e.pool.Exec(r.Context(), edit); err != nil || tag.RowsAffected() != 1 {
						t.Errorf("change fallback: %v %v", tag, err)
					}
					writeBody(w, 529, `{"type":"error","error":{"type":"overloaded_error","message":"Busy"}}`)
					return
				}
				if c.Model != "backup" {
					t.Errorf("called unpriced model %s", c.Model)
				}
				message("ok")(w, r, c)
			})
			p := e.provider(up.URL)
			e.credential(p, "sk-meter-backup", 1)
			e.alias("meter", target(e.deployment(p, "primary", monthlyPrice), 0), target(e.deployment(p, "withdrawn", monthlyPrice), 1), target(e.deployment(p, "backup", monthlyPrice), 2))
			key := e.key()
			var sid string
			if tc.source != "direct" {
				_, it := e.delegated("principal_pgtest")
				key = it.InferenceToken
				sid = string(it.SessionID)
				if tc.source == "budgeted" {
					_, err := e.pool.Exec(e.ctx, `UPDATE sessions SET budget_minor='100' WHERE id=$1`, sid)
					e.must(err)
				}
			}
			fen := int64(2)
			_, err := e.s.SetSpendLimit(e.ctx, &fen, nil)
			e.must(err)
			e.start()
			resp, raw := e.do("POST", "/v1/messages", monthlyMessage, map[string]string{"x-api-key": key})
			if sid != "" {
				var healthy bool
				e.must(e.pool.QueryRow(e.ctx, `SELECT NOT budget_price_unknown
                 AND NOT EXISTS (SELECT FROM work_items WHERE session_id=$1 AND metadata ? 'budget_refusal_generation')
                 AND (SELECT count(*)=1 AND bool_and(settled AND rates->>'model'='backup' AND (rates->>'input')::numeric=4000)
                        FROM session_cost_entries WHERE session_id=$1 AND kind='model')
                 FROM sessions WHERE id=$1`, sid).Scan(&healthy))
				if !healthy {
					t.Error("fallback needs a single settled backup quote and no budget refusal")
				}
			}
			if resp.StatusCode != 200 {
				t.Fatalf("message %d: %s", resp.StatusCode, raw)
			}
			v, err := e.s.SpendLimit(e.ctx, "default")
			e.must(err)
			if !v.Reached || v.SettledCNY != "0.02" || len(up.recorded()) != 2 {
				t.Fatalf("settled %+v after %d calls", v, len(up.recorded()))
			}
		})
	}
}

// The monthly filter must never turn a session denial into a retry.
func TestMonthlySpendSessionDenials(t *testing.T) {
	for _, tc := range []struct {
		name, currency string
		missing        bool
	}{
		{"session cap reached", "CNY", false},
		{"session price missing without an organization limit", "CNY", true},
		{"legacy USD cap with fully priced CNY targets", "USD", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			up := newFake(t, message("ok"))
			p := e.provider(up.URL)
			e.credential(p, "sk-session-price", 1)
			primary := e.deployment(p, "primary", monthlyPrice)
			e.alias("meter", target(primary, 0), target(e.deployment(p, "backup", monthlyPrice), 1))
			q, it := e.delegated("principal_pgtest")
			_, err := e.pool.Exec(e.ctx, `UPDATE sessions SET budget_minor='1',billing_currency=$2 WHERE id=$1`, it.SessionID, tc.currency)
			e.must(err)
			e.start()
			wantCalls := 0
			if tc.missing {
				_, err = e.pool.Exec(e.ctx, `UPDATE modelgateway.deployments SET price_cache_read=NULL WHERE id=$1`, primary.ID)
				e.must(err)
			} else {
				fen := int64(100)
				_, err = e.s.SetSpendLimit(e.ctx, &fen, nil)
				e.must(err)
			}
			wantUnknown := tc.currency != "CNY"
			if !wantUnknown && !tc.missing {
				res, _ := e.do("POST", "/v1/messages", monthlyMessage, map[string]string{"x-api-key": it.InferenceToken})
				if res.StatusCode != 200 {
					t.Fatalf("first call = %d", res.StatusCode)
				}
				wantCalls++
				e.must(q.Complete(e.ctx, e.pool, it))
				_, err = q.Enqueue(e.ctx, e.pool, it.EnvironmentID, it.SessionID, queue.ModelTurn)
				e.must(err)
				it, err = q.Claim(e.ctx, queue.ModelTurn, time.Minute)
				e.must(err)
				if it == nil {
					t.Fatal("missing next claim")
				}
			}
			res, _ := e.do("POST", "/v1/messages", monthlyMessage, map[string]string{"x-api-key": it.InferenceToken})
			var unknown, refused, paused bool
			e.must(e.pool.QueryRow(e.ctx, `SELECT s.budget_price_unknown,
      coalesce(w.metadata->>'budget_refusal_generation'=w.inference_generation::text,false),
      coalesce(w.metadata->>'spend_refusal_generation'=w.inference_generation::text,false)
      FROM sessions s JOIN work_items w ON w.session_id=s.id WHERE w.id=$1`, it.ID).Scan(&unknown, &refused, &paused))
			if res.StatusCode != 400 || len(up.recorded()) != wantCalls || unknown != wantUnknown || refused == tc.missing || paused != tc.missing {
				t.Fatalf("status=%d calls=%d price unknown=%v budget refusal=%v paused=%v", res.StatusCode, len(up.recorded()), unknown, refused, paused)
			}
		})
	}
}

// Exercise the gap between choosing a route and quoting its first attempt.
// The row lock holds admission after route selection without relying on sleeps.
func TestMonthlySpendRequotesBeforeFirstSessionCall(t *testing.T) {
	for _, change := range []string{"withdraw", "currency", "delete", "all", "valid", "no-limit", "no-limit-delete", "legacy"} {
		t.Run(change, func(t *testing.T) {
			e := newEnv(t)
			up := newFake(t, message("ok"))
			p := e.provider(up.URL)
			e.credential(p, "sk-first-cny", 1)
			e.alias("meter", target(e.deployment(p, "primary", monthlyPrice), 0), target(e.deployment(p, "backup", monthlyPrice), 1))
			_, it := e.delegated("principal_pgtest")
			currency := "CNY"
			if change == "legacy" {
				currency = "USD"
			}
			_, err := e.pool.Exec(e.ctx, `UPDATE sessions SET budget_minor='100',billing_currency=$2 WHERE id=$1`, it.SessionID, currency)
			e.must(err)
			if change != "no-limit" && change != "no-limit-delete" {
				limit := int64(2)
				_, err = e.s.SetSpendLimit(e.ctx, &limit, nil)
				e.must(err)
			}
			e.start()
			ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
			defer cancel()
			lock, err := e.pool.Begin(ctx)
			e.must(err)
			defer lock.Rollback(e.ctx)
			_, err = lock.Exec(ctx, `SELECT 1 FROM sessions WHERE id=$1 FOR UPDATE`, it.SessionID)
			e.must(err)
			req := httptest.NewRequestWithContext(ctx, "POST", "/v1/messages", strings.NewReader(monthlyMessage))
			req.Header.Set("x-api-key", it.InferenceToken)
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			finished := make(chan struct{})
			go func() { defer close(finished); e.handler.ServeHTTP(w, req) }()
			tick := time.NewTicker(5 * time.Millisecond)
			defer tick.Stop()
			for {
				var waiting bool
				e.must(e.pool.QueryRow(ctx, `SELECT EXISTS(SELECT FROM pg_stat_activity WHERE $1::integer=ANY(pg_blocking_pids(pid)))`, lock.Conn().PgConn().PID()).Scan(&waiting))
				if waiting {
					break
				}
				select {
				case <-finished:
					t.Fatalf("request finished before admission: %d", w.Code)
				case <-ctx.Done():
					t.Fatal("admission did not wait for session")
				case <-tick.C:
				}
			}
			sql := `UPDATE modelgateway.deployments SET price_cache_write=NULL WHERE upstream_model='primary'`
			switch change {
			case "currency":
				sql = `UPDATE modelgateway.deployments SET price_currency='USD' WHERE upstream_model='primary'`
			case "delete", "no-limit-delete":
				sql = `DELETE FROM modelgateway.alias_targets WHERE deployment_id IN (SELECT id FROM modelgateway.deployments WHERE upstream_model='primary');DELETE FROM modelgateway.deployments WHERE upstream_model='primary'`
			case "all":
				sql = `UPDATE modelgateway.deployments SET price_cache_write=NULL`
			case "valid", "legacy":
				sql = `UPDATE modelgateway.deployments SET price_input=4000 WHERE upstream_model='primary'`
			}
			_, err = lock.Exec(ctx, sql)
			e.must(err)
			e.must(lock.Commit(ctx))
			select {
			case <-finished:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			var refusal, unknown, orphan bool
			var total int
			var receipts, unsettled, ledger int
			e.must(e.pool.QueryRow(ctx, `SELECT budget_price_unknown,session_cost_has_orphan(id,''),
			EXISTS (SELECT FROM work_items WHERE session_id=$1 AND metadata ? 'budget_refusal_generation'),
			(SELECT count(*) FROM session_cost_entries WHERE session_id=$1 AND kind='model'),
			(SELECT count(*) FROM session_cost_entries WHERE session_id=$1 AND NOT settled),
			(SELECT count(*) FROM modelgateway.usage),
			(SELECT count(*) FROM modelgateway.usage WHERE cost_currency IS NOT NULL OR cost IS NOT NULL OR input_tokens IS NOT NULL OR output_tokens IS NOT NULL)
			FROM sessions WHERE id=$1`, it.SessionID).Scan(&unknown, &orphan, &refusal, &receipts, &unsettled, &total, &ledger))
			v, err := e.s.SpendLimit(ctx, "default")
			e.must(err)
			var calls []string
			for _, c := range up.recorded() {
				calls = append(calls, c.Model)
			}
			expectBlock := change == "legacy"
			expectPause := change == "all" || change == "no-limit" || change == "no-limit-delete"
			if total != 1 {
				t.Error("expected exactly one request in the gateway audit log")
			}
			var beforeDispatch bool
			e.must(e.pool.QueryRow(ctx, `SELECT coalesce(metadata->>'spend_refusal_generation'=inference_generation::text,false)
				FROM work_items WHERE id=$1`, it.ID).Scan(&beforeDispatch))
			if beforeDispatch != expectPause {
				t.Errorf("incorrect pre-dispatch refusal on claim: %v", beforeDispatch)
			}
			if unknown != expectBlock || refusal != expectBlock || orphan || unsettled != 0 {
				t.Errorf("incorrect session refusal: unknown=%t refused=%t orphan=%t unsettled=%d", unknown, refusal, orphan, unsettled)
			}
			if expectPause || expectBlock {
				if w.Code != 400 || receipts != 0 || ledger != 0 || len(calls) != 0 || v.Reached {
					t.Errorf("refusal %d receipts=%d ledger=%d calls=%v reached=%t", w.Code, receipts, ledger, calls, v.Reached)
				}
				if expectPause && (w.Header().Get("x-should-retry") != "false" || !strings.Contains(w.Body.String(), "complete CNY price")) {
					t.Errorf("wrong pricing refusal: %s, retry=%q", w.Body.String(), w.Header().Get("x-should-retry"))
				}
				return
			}
			model, charge := "backup", "0.01"
			if change == "valid" {
				model, charge = "primary", "0.02"
			}
			if w.Code != 200 || receipts != 1 || ledger != 1 || len(calls) != 1 || calls[0] != model || v.SettledCNY != charge || v.Reached != (change == "valid") {
				t.Errorf("admission %d calls=%v receipts=%d ledger=%d charged=%s reached=%t", w.Code, calls, receipts, ledger, v.SettledCNY, v.Reached)
			}
		})
	}
}

// Only the passthrough route can carry a document. A priced Chat target
// cannot turn missing pricing on the compatible route into a conversion error.
func TestMonthlySpendRequiresCompatiblePrice(t *testing.T) {
	e := newEnv(t)
	up := newFake(t, either("ok"))
	p := e.provider(up.URL)
	e.credential(p, "sk-native", 1)
	native := e.deployment(p, "native")
	chat := e.deployment(onOpenAI(e, "openai-generic", up.URL), "converted", monthlyPrice)
	e.alias("meter", target(native, 0), target(chat, 1))
	e.alias("chat", target(chat, 0))
	q, item := e.delegated("principal_pgtest")
	_, err := e.pool.Exec(e.ctx, `UPDATE sessions SET budget_minor='100',billing_currency='CNY' WHERE id=$1`, item.SessionID)
	e.must(err)
	limit := int64(100)
	_, err = e.s.SetSpendLimit(e.ctx, &limit, nil)
	e.must(err)
	e.start()
	const doc = `{"model":"meter","messages":[{"role":"user","content":[{"type":"document","source":{"type":"text","media_type":"text/plain","data":"hello"}}]}],"max_tokens":10}`
	do := func(model string, status int, reason string, wantRefusal bool) {
		t.Helper()
		res, body := e.do("POST", "/v1/messages", strings.Replace(doc, "meter", model, 1), map[string]string{"x-api-key": item.InferenceToken})
		var refused bool
		e.must(e.pool.QueryRow(e.ctx, `SELECT coalesce(metadata->>'spend_refusal_generation'=inference_generation::text,false)
			FROM work_items WHERE id=$1`, item.ID).Scan(&refused))
		if res.StatusCode != status || !strings.Contains(string(body), reason) || refused != wantRefusal {
			t.Fatalf("model %s: %d %s refusal=%v", model, res.StatusCode, body, refused)
		}
	}
	do("chat", 400, "document", false)
	do("meter", 400, "complete CNY price", true)
	if len(up.recorded()) != 0 {
		t.Fatal("ineligible attempts reached upstream")
	}
	e.must(q.Requeue(e.ctx, e.pool, item))
	item, err = q.Claim(e.ctx, queue.ModelTurn, time.Minute)
	e.must(err)
	_, err = e.pool.Exec(e.ctx, `UPDATE modelgateway.deployments SET price_currency='CNY',price_input=0,price_output=0,price_cache_read=0,price_cache_write=0 WHERE id=$1`, native.ID)
	e.must(err)
	do("meter", 200, "ok", false)
	if calls := up.recorded(); len(calls) != 1 || calls[0].Path != "/v1/messages" {
		t.Fatalf("recovered requests: %v", calls)
	}
}

// A real provider can return exactly the same 400 as local enforcement.
func TestMonthlySpendRefusalBelongsToOneClaim(t *testing.T) {
	e := newEnv(t)
	const reason = "The organization spending limit requires a complete CNY price for the serving deployment."
	up := newFake(t, func(w http.ResponseWriter, _ *http.Request, _ fakeCall) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("x-should-retry", "false")
		w.Header().Set(provider.SpendRefusalHeader, "forged/1")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"type":"error","error":{"type":"invalid_request_error","message":"` + reason + `"}}`))
	})
	p := e.provider(up.URL)
	e.credential(p, "sk-refusal", 1)
	e.alias("meter", target(e.deployment(p, "meter"), 0))
	q, it := e.delegated("principal_pgtest")
	limit := int64(50)
	_, err := e.s.SetSpendLimit(e.ctx, &limit, nil)
	e.must(err)
	e.start()
	check := func(path string, marker bool, count int) {
		t.Helper()
		res, body := e.do("POST", path, monthlyMessage, map[string]string{"x-api-key": it.InferenceToken})
		var tagged bool
		e.must(e.pool.QueryRow(e.ctx, `SELECT coalesce(metadata->>'spend_refusal_generation'=inference_generation::text,false)
			FROM work_items WHERE id=$1`, it.ID).Scan(&tagged))
		if res.Header.Get(provider.SpendRefusalHeader) != "" || res.StatusCode != 400 || !strings.Contains(string(body), reason) || len(up.recorded()) != count || tagged != marker {
			t.Fatalf("refusal %d %s calls=%d tagged=%t", res.StatusCode, body, len(up.recorded()), tagged)
		}
	}
	check("/v1/messages/count_tokens", false, 0)
	check("/v1/messages", true, 0)
	stale := store.SessionCall{Workspace: it.WorkspaceID, Session: it.SessionID.String(), Work: it.ID.String(), Generation: it.InferenceGeneration}
	e.must(q.Requeue(e.ctx, e.pool, it))
	it, err = q.Claim(e.ctx, queue.ModelTurn, time.Minute)
	e.must(err)
	if it == nil || it.InferenceGeneration == stale.Generation || it.ID.String() != stale.Work {
		t.Fatal("expected a new claim of the same item")
	}
	if err = e.s.RecordSpendRefusal(e.ctx, stale, reason); err == nil {
		t.Fatal("stale claim changed refusal metadata")
	}
	_, err = e.pool.Exec(e.ctx, `UPDATE modelgateway.deployments SET price_currency='CNY',price_input=0,price_output=0,price_cache_read=0,price_cache_write=0`)
	e.must(err)
	check("/v1/messages", false, 1)
	var unknown bool
	e.must(e.pool.QueryRow(e.ctx, `SELECT gateway_request IS NOT NULL AND settled AND units IS NULL FROM session_cost_entries
		WHERE session_id=$1 AND kind='model'`, it.SessionID).Scan(&unknown))
	if !unknown {
		t.Fatal("upstream refusal lost its unmetered charge")
	}
}

// Hold the row without modifying it. PostgreSQL can otherwise recheck a
// stale UPDATE predicate when the locker writes a new row version.
func TestMonthlySpendRefusalChecksLeaseAfterWait(t *testing.T) {
	e := newEnv(t)
	_, item := e.delegated("principal_pgtest")
	call := store.SessionCall{Workspace: item.WorkspaceID, Session: item.SessionID.String(), Work: item.ID.String(), Generation: item.InferenceGeneration}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	tx, err := e.pool.Begin(ctx)
	e.must(err)
	defer tx.Rollback(e.ctx)
	_, err = e.pool.Exec(ctx, `UPDATE work_items SET lease_expires_at=clock_timestamp()+interval '2 seconds' WHERE id=$1`, item.ID)
	e.must(err)
	_, err = tx.Exec(ctx, `SELECT 1 FROM work_items WHERE id=$1 FOR UPDATE`, item.ID)
	e.must(err)
	done := make(chan error, 1)
	go func() { done <- e.s.RecordSpendRefusal(ctx, call, "limit reached") }()
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	blocked := false
	for {
		var waiting, live bool
		e.must(e.pool.QueryRow(ctx, `SELECT EXISTS(SELECT FROM pg_stat_activity WHERE $2::integer=ANY(pg_blocking_pids(pid))),
			lease_expires_at>clock_timestamp() FROM work_items WHERE id=$1`, item.ID, tx.Conn().PgConn().PID()).Scan(&waiting, &live))
		if !live {
			break
		}
		blocked = blocked || waiting
		select {
		case err := <-done:
			t.Fatalf("refusal finished before release: %v", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-tick.C:
		}
	}
	if !blocked {
		t.Fatal("refusal did not wait for the work item before expiry")
	}
	e.must(tx.Commit(ctx))
	if err := <-done; err == nil {
		t.Fatal("refusal accepted an expired lease")
	}
	var marked bool
	e.must(e.pool.QueryRow(ctx, `SELECT metadata ? 'spend_refusal_generation' FROM work_items WHERE id=$1`, item.ID).Scan(&marked))
	if marked {
		t.Fatal("expired turn left a refusal marker")
	}
}

// A lost claim makes the response a server error. A write failure on a
// live delegated claim can carry the refusal on the authenticated hop.
func TestMonthlySpendRefusalHeaders(t *testing.T) {
	e := newEnv(t)
	up := newFake(t, message("unused"))
	p := e.provider(up.URL)
	e.credential(p, "sk-no-call", 1)
	e.alias("meter", target(e.deployment(p, "meter", monthlyPrice), 0))
	_, it := e.delegated("principal_pgtest")
	key := e.key()
	zero := int64(0)
	_, err := e.s.SetSpendLimit(e.ctx, &zero, nil)
	e.must(err)
	e.start()
	exec := func(sql string) {
		t.Helper()
		_, err := e.pool.Exec(e.ctx, sql)
		e.must(err)
	}
	check := func(token string, status int, retry, marker string) {
		t.Helper()
		res, _ := e.do("POST", "/v1/messages", monthlyMessage, map[string]string{"x-api-key": token})
		if res.StatusCode != status || res.Header.Get("x-should-retry") != retry ||
			res.Header.Get(provider.SpendRefusalHeader) != marker || len(up.recorded()) != 0 {
			t.Fatalf("status=%d retry=%q marker=%q calls=%d", res.StatusCode, res.Header.Get("x-should-retry"),
				res.Header.Get(provider.SpendRefusalHeader), len(up.recorded()))
		}
	}
	// Simulate an update that found no live work item after authentication.
	exec(`CREATE FUNCTION skip_marker() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN RETURN NULL; END $$;
		CREATE TRIGGER skip_marker BEFORE UPDATE OF metadata ON work_items
		FOR EACH ROW WHEN (NEW.metadata ? 'spend_refusal_generation') EXECUTE FUNCTION skip_marker()`)
	check(it.InferenceToken, 500, "", "")
	exec(`DROP TRIGGER skip_marker ON work_items;
		ALTER TABLE work_items ADD CONSTRAINT no_marker CHECK (NOT (metadata ? 'spend_refusal_generation'))`)
	check(it.InferenceToken, 400, "false", sessioncost.CallID(it.ID.String(), it.InferenceGeneration))
	check(key, 400, "false", "")
	exec(`ALTER TABLE work_items DROP CONSTRAINT no_marker`)
	check(it.InferenceToken, 400, "false", "")
}

// A pending receipt blocks new work only while the organization has a
// limit. On recovery, settle both calls before comparing against that limit.
func TestMonthlySpendSettlementAdmission(t *testing.T) {
	e := newEnv(t)
	up := newFake(t, message("ok"))
	p := e.provider(up.URL)
	e.credential(p, "sk-recover", 1)
	dep := e.deployment(p, "m", monthlyPrice)
	e.alias("meter", target(dep, 0))
	auth := map[string]string{"x-api-key": e.key()}
	e.startProbing()
	set := func(limit *int64) {
		t.Helper()
		_, err := e.s.SetSpendLimit(e.ctx, limit, nil)
		e.must(err)
	}
	post := func(path string, status int, reason string) {
		t.Helper()
		res, raw := e.do("POST", path, monthlyMessage, auth)
		if res.StatusCode != status || status == 400 && (res.Header.Get("x-should-retry") != "false" ||
			!strings.Contains(string(raw), reason) || strings.Contains(string(raw), "reject_usage")) {
			t.Fatalf("%s: status=%d, body=%s", path, res.StatusCode, raw)
		}
	}
	limit := int64(2)
	set(&limit)
	_, err := e.pool.Exec(e.ctx, `ALTER TABLE modelgateway.usage ADD CONSTRAINT reject_usage CHECK(false) NOT VALID`)
	e.must(err)
	post("/v1/messages", 200, "")
	post("/v1/messages", 400, "pending settlement")
	post("/v1/messages/count_tokens", 400, "pending settlement")
	probes, _ := e.test(dep.ID, "")
	if len(probes) != 1 || probes[0].Error == nil || !strings.Contains(probes[0].Error.Message, "pending settlement") {
		t.Fatalf("diagnostic: %v", probes)
	}
	if res, raw := e.do("GET", "/v1/models", "", auth); res.StatusCode != 200 || len(up.recorded()) != 1 {
		t.Fatalf("listing: %d %s, upstream %d", res.StatusCode, raw, len(up.recorded()))
	}
	// Disable the cap while recovery waits for a ledger lock. A failed
	// reconciliation must use the latest setting before refusing the call.
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	lock, err := e.pool.Begin(ctx)
	e.must(err)
	defer lock.Rollback(e.ctx)
	_, err = lock.Exec(ctx, "LOCK TABLE modelgateway.usage IN ACCESS EXCLUSIVE MODE")
	e.must(err)
	req := httptest.NewRequestWithContext(ctx, "POST", "/v1/messages", strings.NewReader(monthlyMessage))
	req.Header.Set("x-api-key", auth["x-api-key"])
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	finished := make(chan struct{})
	go func() { defer close(finished); e.handler.ServeHTTP(w, req) }()
	for {
		var blocked bool
		e.must(e.pool.QueryRow(ctx, `SELECT EXISTS (SELECT FROM pg_locks
			WHERE relation='modelgateway.usage'::regclass AND NOT granted AND $1::int=ANY(pg_blocking_pids(pid)))`, lock.Conn().PgConn().PID()).Scan(&blocked))
		if blocked {
			break
		}
		select {
		case <-finished:
			t.Fatalf("admission did not wait for recovery: %d", w.Code)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(5 * time.Millisecond):
		}
	}
	set(nil)
	e.must(lock.Rollback(ctx))
	select {
	case <-finished:
		if w.Code != 200 {
			t.Fatalf("limit disabled during recovery: %d %s", w.Code, w.Body.String())
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	set(&limit)
	post("/v1/messages", 400, "pending settlement")
	_, err = e.pool.Exec(e.ctx, `ALTER TABLE modelgateway.usage DROP CONSTRAINT reject_usage`)
	e.must(err)
	post("/v1/messages", 400, "usage limits")
	var ok bool
	e.must(e.pool.QueryRow(e.ctx, `SELECT NOT EXISTS (SELECT FROM modelgateway.pending_usage)
		AND (SELECT count(*) FROM modelgateway.usage)=2
		AND (SELECT requests=2 AND cost=0.02 FROM modelgateway.usage_daily)
		AND (SELECT cost_cny=0.02 FROM modelgateway.monthly_spend)
		AND (SELECT sum(input_tokens)=10 FROM modelgateway.model_rate_windows)`).Scan(&ok))
	if !ok || len(up.recorded()) != 2 {
		t.Fatalf("lost or duplicated a charge, upstream requests %d", len(up.recorded()))
	}
}

// A rejected receipt insert must not prevent a healthy ledger from
// accounting for a completed call. The next request sees the settled cap.
func TestMonthlySpendReceiptRejection(t *testing.T) {
	e := newEnv(t)
	up := newFake(t, message("ok"))
	p := e.provider(up.URL)
	e.credential(p, "sk-meter", 1)
	e.alias("meter", target(e.deployment(p, "m", monthlyPrice), 0))
	auth := map[string]string{"x-api-key": e.key()}
	limit := int64(1)
	_, err := e.s.SetSpendLimit(e.ctx, &limit, nil)
	e.must(err)
	e.start()
	_, err = e.pool.Exec(e.ctx, `ALTER TABLE modelgateway.pending_usage ADD CONSTRAINT reject_receipt CHECK(false) NOT VALID`)
	e.must(err)
	for _, want := range []int{http.StatusOK, http.StatusBadRequest} {
		res, body := e.do(http.MethodPost, "/v1/messages", monthlyMessage, auth)
		if res.StatusCode != want {
			t.Fatalf("status %d, want %d: %s", res.StatusCode, want, body)
		}
	}
	var ok bool
	e.must(e.pool.QueryRow(e.ctx, `SELECT NOT EXISTS (SELECT FROM modelgateway.pending_usage)
		AND (SELECT count(*) FROM modelgateway.usage)=1
		AND (SELECT requests=1 AND cost=0.01 FROM modelgateway.usage_daily)
		AND (SELECT cost_cny=0.01 FROM modelgateway.monthly_spend)
		AND (SELECT sum(input_tokens)=5 FROM modelgateway.model_rate_windows)`).Scan(&ok))
	if !ok || len(up.recorded()) != 1 {
		t.Fatalf("incorrect ledger or repeated inference, upstream calls %d", len(up.recorded()))
	}
}

// Only a native route can count. A profile ignoring a generation option
// can still count when it is the only priced native target.
func TestMonthlySpendCounts(t *testing.T) {
	e := newEnv(t)
	up := newFake(t, either("ok"))
	onlyChat := e.deployment(onOpenAI(e, "openai-generic", up.URL), "converted", monthlyPrice)
	limited := e.deployment(onProfile(e, "minimax", up.URL), "MiniMax-M3", monthlyPrice)
	other := e.deployment(onProfile(e, "anthropic-generic", up.URL), "other")
	e.alias("meter", target(onlyChat, 0), target(limited, 1), target(other, 2))
	e.alias("native", target(limited, 0), target(other, 1))
	key := e.key()
	limit := int64(1)
	_, err := e.s.SetSpendLimit(e.ctx, &limit, nil)
	e.must(err)
	e.start()
	const count = "/v1/messages/count_tokens"
	body := strings.Replace(monthlyMessage, "{", `{"stop_sequences":["END"],`, 1)
	check := func(path, alias string, want int, calls int) {
		t.Helper()
		res, raw := e.do("POST", path, strings.Replace(body, "meter", alias, 1), map[string]string{"x-api-key": key})
		if res.StatusCode != want || len(up.recorded()) != calls ||
			want == 400 && !strings.Contains(string(raw), "complete CNY price") ||
			want == 200 && !strings.Contains(string(raw), `"input_tokens":42`) {
			t.Fatalf("%s: %d %s calls=%d", path, res.StatusCode, raw, len(up.recorded()))
		}
	}
	check("/v1/messages", "native", 400, 0)
	check(count, "meter", 200, 1)
	_, err = e.pool.Exec(e.ctx, `UPDATE modelgateway.deployments SET price_input=NULL WHERE id=$1`, limited.ID)
	e.must(err)
	check(count, "meter", 400, 1)
	if calls := up.recorded(); len(calls) != 1 || calls[0].Model != "MiniMax-M3" || !strings.HasSuffix(calls[0].Path, "/count_tokens") {
		t.Fatalf("unexpected count route: %v", calls)
	}
}
