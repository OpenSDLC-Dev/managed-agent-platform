package modelgateway_test

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/modelgateway/profile"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/modelgateway/store"
)

// Kimi reports a cache write inside Chat's prompt total and separately
// from Messages input. Both lifetimes use the deployment's one write price.
func TestCacheWriteAccounting(t *testing.T) {
	e := newEnv(t)
	f := newFake(t, func(w http.ResponseWriter, r *http.Request, c fakeCall) {
		if strings.HasSuffix(c.Path, "/chat/completions") {
			writeBody(w, 200, `{"id":"chatcmpl-local","model":"kimi-k3","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":130,"completion_tokens":4,"prompt_tokens_details":{"cached_tokens":20,"cache_write_tokens":100}}}`)
			return
		}
		one, five := 0, 100
		if strings.Contains(string(c.Body["cache_control"]), "1h") {
			one, five = 100, 0
		}
		writeBody(w, 200, fmt.Sprintf(`{"id":"msg_local","model":"kimi-k3","type":"message","role":"assistant","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":10,"cache_read_input_tokens":20,"cache_creation_input_tokens":100,"cache_creation":{"ephemeral_1h_input_tokens":%d,"ephemeral_5m_input_tokens":%d},"output_tokens":4}}`, one, five))
	})
	p := onBoth(e, "moonshot", f.URL)
	d := e.deployment(p, "kimi-k3", func(d *store.Deployment) {
		d.PriceCurrency = "CNY"
		d.Prices = store.Prices{Input: priced(10), Output: priced(30), CacheWrite: priced(20), CacheRead: priced(1)}
	})
	e.alias("fast", target(d, 0))
	key := e.key()
	// The ninth request crosses two fen only if the writes count once.
	limit := int64(2)
	_, err := e.s.SetSpendLimit(e.ctx, &limit, nil)
	e.must(err)
	e.start()
	for _, tc := range []struct{ path, input string }{
		{"/v1/messages", `"messages":[{"role":"user","content":"hello"}],"max_tokens":64`},
		{"/v1/chat/completions", `"messages":[{"role":"user","content":"hello"}]`},
		{"/v1/responses", `"input":"hello"`},
	} {
		for _, ttl := range []string{"", "5m", "1h"} {
			hdr := map[string]string{"Authorization": "Bearer " + key}
			opts := ""
			if ttl != "" {
				opts = `,"prompt_cache_options":{"mode":"implicit","ttl":"` + ttl + `"}`
			}
			if tc.path == "/v1/messages" {
				hdr = map[string]string{"x-api-key": key}
				if ttl != "" {
					opts = `,"cache_control":{"type":"ephemeral","ttl":"` + ttl + `"}`
				}
			}
			n := len(f.recorded())
			res, b := e.do("POST", tc.path, `{"model":"fast",`+tc.input+opts+"}", hdr)
			if res.StatusCode != 200 || len(f.recorded()) != n+1 {
				t.Fatalf("%s ttl=%q: %d %s", tc.path, ttl, res.StatusCode, b)
			}
			checkCacheTTL(t, f.recorded()[n], ttl, tc.path == "/v1/chat/completions")
			row := e.row(res.Header.Get("request-id"))
			if row.Tokens == nil || *row.Tokens != (store.Tokens{Input: 10, Output: 4, CacheWrite: 100, CacheRead: 20}) || row.Cost == nil || math.Abs(*row.Cost-0.00224) > 1e-10 {
				t.Errorf("%s ttl=%q: usage %+v, want 10 input, 4 output, 100 writes, 20 reads costing CNY 0.00224", tc.path, ttl, row)
			}
		}
	}
	v, err := e.s.SpendLimit(e.ctx, "default")
	e.must(err)
	if v.SettledCNY != "0.02016" || !v.Reached {
		t.Fatalf("wrong total for nine requests: %+v", v)
	}
	res, _ := e.do("POST", "/v1/responses", `{"model":"fast","input":"hello","prompt_cache_options":{"ttl":"1h"}}`, map[string]string{"Authorization": "Bearer " + key})
	if res.StatusCode != 400 || len(f.recorded()) != 9 || len(e.ledger()) != 9 {
		t.Fatal("expected spend limit refusal before the next dispatch")
	}
}

func checkCacheTTL(t *testing.T, c fakeCall, ttl string, chat bool) {
	t.Helper()
	field, other := "cache_control", "prompt_cache_options"
	want := map[string]string{"type": "ephemeral", "ttl": ttl}
	if chat {
		field, other = other, field
		want = map[string]string{"mode": "implicit", "ttl": ttl}
	}
	if strings.HasSuffix(c.Path, "/chat/completions") != chat || c.Body[other] != nil {
		t.Errorf("%s unexpected cache request: %s", c.Path, c.Raw)
	}
	var got map[string]string
	if ttl == "" {
		if c.Body[field] != nil {
			t.Errorf("%s injected %s=%s", c.Path, field, c.Body[field])
		}
	} else if json.Unmarshal(c.Body[field], &got) != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("%s %s=%s, want %v", c.Path, field, c.Body[field], want)
	}
}

func TestResponsesCacheRouting(t *testing.T) {
	for _, proto := range []profile.Protocol{profile.Anthropic, profile.OpenAI} {
		t.Run(string(proto), func(t *testing.T) {
			e := newEnv(t)
			f := newFake(t, func(w http.ResponseWriter, r *http.Request, c fakeCall) {
				if c.Model == "kimi-k3" {
					writeBody(w, 503, `{"error":{"type":"api_error","message":"busy"}}`)
					return
				}
				either("ok")(w, r, c)
			})
			p := onBoth(e, "moonshot", f.URL, proto)
			other := newFake(t, either("wrong profile"))
			imposter := e.deployment(onBoth(e, "deepseek", other.URL), "kimi-k3")
			old := e.deployment(p, "kimi-k2.5")
			busy := e.deployment(p, "kimi-k3")
			fast := e.deployment(p, "kimi-k3.1-pro-highspeed")
			pro := e.deployment(p, "kimi-k3.1-pro")
			e.alias("mixed", target(imposter, 0), target(old, 1), target(busy, 2), target(fast, 3))
			e.alias("unsupported", target(imposter, 0), target(old, 1), target(e.deployment(p, "kimi-k3-unknown"), 2))
			e.alias("pro", target(pro, 0))
			e.alias("exhausted", target(busy, 0), target(imposter, 1))
			second := profile.Anthropic
			if proto == profile.Anthropic {
				second = profile.OpenAI
			}
			alternate := e.provider(f.URL, func(p *store.Provider) {
				p.Name, p.Profile = "alternate", "moonshot"
				p.Endpoints = map[profile.Protocol]string{second: f.URL}
			})
			e.credential(alternate, "sk-test-alternate", 1)
			fallback := e.deployment(alternate, "kimi-k3.1-pro")
			e.alias("switch", target(busy, 0), target(imposter, 1), target(fallback, 2))
			hdr := map[string]string{"Authorization": "Bearer " + e.key()}
			e.start()
			for _, tc := range []struct{ model, options, field string }{
				{"unsupported", `{"ttl":"1h"}`, "prompt_cache_options.ttl:"},
				{"pro", `{"ttl":"30m"}`, "prompt_cache_options.ttl:"},
				{"pro", `{"ttl":"1h","mode":"explicit"}`, "prompt_cache_options.mode:"},
				{"pro", `{"ttl":60}`, "prompt_cache_options.ttl:"},
				{"pro", `{"ttl":"5m","ttl":"1h"}`, "prompt_cache_options: must be an object with unique keys"},
			} {
				res, b := e.do("POST", "/v1/responses", `{"model":"`+tc.model+`","input":"hello","prompt_cache_options":`+tc.options+"}", hdr)
				if res.StatusCode != 400 || !strings.Contains(string(b), tc.field) || !strings.Contains(string(b), "invalid_request_error") {
					t.Errorf("%s: %d %s", tc.options, res.StatusCode, b)
				}
			}
			for _, policy := range []string{"24h", "in_memory"} {
				body := fmt.Sprintf(`{"model":"pro","input":"hello","prompt_cache_retention":%q,"prompt_cache_options":{"ttl":"1h"}}`, policy)
				res, b := e.do("POST", "/openai/v1/responses", body, hdr)
				if res.StatusCode != 400 || !strings.Contains(string(b), "prompt_cache_retention") {
					t.Errorf("retention %q: %d %s", policy, res.StatusCode, b)
				}
			}
			for _, fields := range []string{
				`"prompt_cache_retention":"24h","prompt_cache_retention":null`,
				`"prompt_cache_retention":"in_memory","prompt_cache_\u0072etention":null`,
				`"prompt_cache_options":{"ttl":"1h"},"prompt_cache_options":null`,
				`"prompt_cache_options":{"ttl":"5m"},"\u0070rompt_cache_options":{"ttl":"1h"}`,
			} {
				for _, path := range []string{"/v1/responses", "/openai/v1/responses", "/v1/responses/input_tokens", "/openai/v1/responses/input_tokens"} {
					res, b := e.do("POST", path, `{"model":"pro","input":"hello",`+fields+"}", hdr)
					if res.StatusCode != 400 || !strings.Contains(string(b), "prompt_cache_") || !strings.Contains(string(b), "invalid_request_error") {
						t.Errorf("%s ambiguous cache settings %s: %d %s", path, fields, res.StatusCode, b)
					}
				}
			}
			if len(other.recorded())+len(f.recorded())+len(e.ledger()) != 0 {
				t.Fatal("rejected cache request reached an upstream or the ledger")
			}
			for _, tc := range []struct {
				model, options, ttl string
				stream              bool
				status              int
				models              []string
			}{
				{"pro", `{"ttl":"5m"}`, "5m", false, 200, []string{"kimi-k3.1-pro"}},
				{"mixed", `{"mode":"implicit","ttl":"1h"}`, "1h", true, 200, []string{"kimi-k3", "kimi-k3.1-pro-highspeed"}},
				{"exhausted", `{"ttl":"1h"}`, "1h", false, 503, []string{"kimi-k3"}},
				{"switch", `{"ttl":"5m"}`, "5m", false, 200, []string{"kimi-k3", "kimi-k3.1-pro"}},
				{"switch", `{"ttl":"1h"}`, "1h", true, 200, []string{"kimi-k3", "kimi-k3.1-pro"}},
			} {
				n, before := len(f.recorded()), len(e.ledger())
				res, b := e.do("POST", "/openai/v1/responses", fmt.Sprintf(`{"model":%q,"input":"hello","metadata":{"prompt_cache_options":"label"},"stream":%t,"prompt_cache_options":%s}`, tc.model, tc.stream, tc.options), hdr)
				calls := f.recorded()[n:]
				if res.StatusCode != tc.status || len(calls) != len(tc.models) || len(other.recorded()) != 0 || tc.stream && !strings.Contains(string(b), "response.completed") {
					t.Fatalf("%s: %d, attempts %d: %s", tc.model, res.StatusCode, len(calls), b)
				}
				for i, c := range calls {
					if c.Model != tc.models[i] {
						t.Errorf("attempt %d: %s, want %s", i, c.Model, tc.models[i])
					}
					want := proto
					if tc.model == "switch" && i == 1 {
						want = second
						if row := e.row(res.Header.Get("request-id")); row.DeploymentID != fallback.ID || len(e.ledger()) != before+1 {
							t.Error("expected one usage record for the successful retry")
						}
					}
					checkCacheTTL(t, c, tc.ttl, want == profile.OpenAI)
				}
			}
			res, b := e.do("POST", "/v1/responses", `{"model":"mixed","input":"hello","prompt_cache_options":{"mode":"implicit","ttl":null}}`, hdr)
			if res.StatusCode != 200 || len(other.recorded()) != 1 {
				t.Fatalf("no TTL changed routing: %d %s", res.StatusCode, b)
			}
			checkCacheTTL(t, other.recorded()[0], "", false)
		})
	}
}

// Neither a priced model without TTL support nor a compatible model
// missing the write price can serve a capped organization's request.
func TestResponsesCacheWritePrice(t *testing.T) {
	e := newEnv(t)
	f := newFake(t, either("ok"))
	p := onBoth(e, "moonshot", f.URL)
	wrong := e.deployment(p, "kimi-k2.5", monthlyPrice)
	partial := e.deployment(p, "kimi-k3", monthlyPrice, func(d *store.Deployment) { d.Prices.CacheWrite = nil })
	complete := e.deployment(p, "kimi-k3.1-pro", monthlyPrice)
	e.alias("blocked", target(wrong, 0), target(partial, 1))
	e.alias("eligible", target(wrong, 0), target(partial, 1), target(complete, 2))
	h := map[string]string{"Authorization": "Bearer " + e.key()}
	limit := int64(100)
	_, err := e.s.SetSpendLimit(e.ctx, &limit, nil)
	e.must(err)
	e.start()
	req := `{"model":"blocked","input":"hello","prompt_cache_options":{"ttl":"1h"}}`
	res, b := e.do("POST", "/v1/responses", req, h)
	if res.StatusCode != 400 || !strings.Contains(string(b), "complete CNY price") || len(f.recorded()) != 0 || len(e.ledger()) != 0 {
		t.Fatalf("unavailable write price: %d %s", res.StatusCode, b)
	}
	res, b = e.do("POST", "/v1/responses", strings.Replace(req, "blocked", "eligible", 1), h)
	calls := f.recorded()
	if res.StatusCode != 200 || len(calls) != 1 || calls[0].Model != "kimi-k3.1-pro" {
		t.Fatalf("priced route: %d %s, got %d attempts", res.StatusCode, b, len(calls))
	}
	checkCacheTTL(t, calls[0], "1h", false)
}

// A counter's vendor usage is an estimate even if it names a cache write.
// A reporting outage cannot charge it now or leave a receipt to charge later.
func TestCacheWriteOnACountIsFree(t *testing.T) {
	e := newEnv(t)
	f := newFake(t, status(200, `{"input_tokens":130,"usage":{"input_tokens":10,"cache_creation_input_tokens":100,"cache_read_input_tokens":20}}`))
	p := e.provider(f.URL)
	e.credential(p, "sk-counter", 1)
	e.alias("fast", target(e.deployment(p, "counter", monthlyPrice), 0))
	limit := int64(1)
	_, err := e.s.SetSpendLimit(e.ctx, &limit, nil)
	e.must(err)
	auth := map[string]string{"Authorization": "Bearer " + e.key()}
	e.start()
	count := func(path string) string {
		t.Helper()
		res, b := e.do(http.MethodPost, path, `{"model":"fast","input":"hello"}`, auth)
		if res.StatusCode != http.StatusOK || !strings.Contains(string(b), `"input_tokens":130`) || strings.Contains(string(b), "usage") {
			t.Fatalf("%s: %d %s", path, res.StatusCode, b)
		}
		return res.Header.Get("request-id")
	}
	_, err = e.pool.Exec(e.ctx, `ALTER TABLE modelgateway.usage ADD CONSTRAINT reject_count CHECK (endpoint <> 'count_tokens')`)
	e.must(err)
	count("/v1/responses/input_tokens")
	_, err = e.pool.Exec(e.ctx, `ALTER TABLE modelgateway.usage DROP CONSTRAINT reject_count`)
	e.must(err)
	e.must(e.s.SettlePendingUsage(e.ctx, "default"))
	id := count("/openai/v1/responses/input_tokens")
	v, err := e.s.SpendLimit(e.ctx, "default")
	e.must(err)
	row := e.row(id)
	if v.SettledCNY != "0" || row.Tokens != nil || row.Cost != nil || len(e.ledger()) != 1 || len(f.recorded()) != 2 {
		t.Fatal("a count was billed, replayed or backfilled after a reporting failure")
	}
}
