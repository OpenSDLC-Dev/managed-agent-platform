package modelgateway_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log"
	"log/slog"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/modelgateway/profile"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/modelgateway/store"
	"github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/responses"
	"go.opentelemetry.io/otel/trace"
)

func countParams(model string) responses.InputTokenCountParams {
	return responses.InputTokenCountParams{Model: openai.String(model), Instructions: openai.String("be brief"),
		Input: responses.InputTokenCountParamsInputUnion{OfString: openai.String("hello")}}
}

func TestResponsesCountFromSDK(t *testing.T) {
	e := newEnv(t)
	chat := newFake(t, chatAnswer("unexpected", deepseekStyle))
	native := newFake(t, status(200, `{"input_tokens":42,"model":"private","usage":{"input_tokens":84,"output_tokens":21},"debug":"private"}`))
	p := e.provider(native.URL)
	e.credential(p, "sk-test-upstream", 1)
	other := target(e.deployment(onOpenAI(e, "deepseek", chat.URL+"/v1"), "chat-only"), 0)
	e.alias("chat", other)
	e.alias("fast", other, target(e.deployment(p, "counter", monthlyPrice), 1))
	key := e.key()
	e.start()
	for _, prefix := range []string{"/v1", "/openai/v1"} {
		cl := e.oaClient(key, prefix)
		result, err := cl.Responses.InputTokens.Count(e.ctx, countParams("fast"))
		if err != nil {
			t.Fatal(err)
		}
		if result.InputTokens != 42 || result.Object != "response.input_tokens" || len(result.JSON.ExtraFields) > 0 || !result.JSON.InputTokens.Valid() || !result.JSON.Object.Valid() {
			t.Fatalf("count reply: %s", result.RawJSON())
		}
		_, err = cl.Responses.InputTokens.Count(e.ctx, countParams("chat"))
		if a := oaError(t, err); a.StatusCode != 404 || !strings.Contains(a.Message, "counts tokens") {
			t.Fatalf("chat-only count: %v", err)
		}
		params := countParams("fast")
		params.PreviousResponseID = openai.String("resp_fake")
		_, err = cl.Responses.InputTokens.Count(e.ctx, params)
		if a := oaError(t, err); a.StatusCode != 400 || !strings.Contains(a.Message, "previous_response_id") {
			t.Fatalf("stored state: %v", err)
		}
	}
	if len(chat.recorded()) != 0 || len(native.recorded()) != 2 {
		t.Fatalf("chat=%d native=%d", len(chat.recorded()), len(native.recorded()))
	}
	for _, call := range native.recorded() {
		var got map[string]any
		if err := json.Unmarshal(call.Raw, &got); err != nil {
			t.Fatal(err)
		}
		want := map[string]any{"model": "counter", "system": "be brief", "messages": []any{map[string]any{"role": "user", "content": []any{map[string]any{"type": "text", "text": "hello"}}}}}
		if call.Path != "/v1/messages/count_tokens" || call.Key != "sk-test-upstream" || !reflect.DeepEqual(got, want) {
			t.Fatalf("outgoing count %s %s", call.Path, call.Raw)
		}
	}
	rows := e.ledger()
	if len(rows) != 2 {
		t.Fatalf("usage rows %d", len(rows))
	}
	for _, row := range rows {
		if row.Protocol != string(profile.OpenAI) || row.Endpoint != "count_tokens" || row.Status != 200 || row.Tokens != nil || row.Cost != nil {
			t.Fatalf("usage: %+v", row)
		}
	}
}

func TestResponsesCountRefusals(t *testing.T) {
	e := newEnv(t)
	native := newFake(t, message("should not generate"))
	p := e.provider(native.URL)
	e.credential(p, "sk-test-upstream", 1)
	e.alias("fast", target(e.deployment(p, "counter", monthlyPrice), 0))
	key := e.key()
	e.start()
	const path = "/v1/responses/input_tokens"
	const body = `{"model":"fast","input":"hello"}`
	auth := map[string]string{"Authorization": "Bearer " + key}
	for _, tc := range []struct {
		method, path, body string
		headers            map[string]string
		want               int
	}{
		{"POST", path, body, nil, 401}, {"GET", path, "", auth, 405}, {"POST", "/anthropic" + path, body, auth, 404},
		{"POST", path + "/", body, auth, 404}, {"POST", path, `{"input":"hello"}`, auth, 400}, {"POST", path, `{"model":"fast"}`, auth, 400},
		{"POST", path, `{"model":"fast","input":[{"type":"item_reference","id":"msg_1"}]}`, auth, 400},
	} {
		res, b := e.do(tc.method, tc.path, tc.body, tc.headers)
		if res.StatusCode != tc.want {
			t.Errorf("%s %s: %d %s", tc.method, tc.path, res.StatusCode, b)
		}
	}
	for _, bad := range []string{
		`"stream":true`, `"store":true`, `"temperature":0`, `"max_output_tokens":16`,
		`"conversation":"conv_1"`, `"prompt":{"id":"p"}`, `"personality":"friendly"`, `"truncation":"auto"`, `"background":true`,
		`"prompt_cache_options":{"ttl":"1h"}`, `"prompt_cache_retention":"24h"`,
	} {
		res, b := e.do(http.MethodPost, path, strings.TrimSuffix(body, "}")+","+bad+"}", auth)
		if res.StatusCode != 400 || !strings.Contains(string(b), "invalid_request_error") {
			t.Errorf("field %s: %d %s", bad, res.StatusCode, b)
		}
	}
	zero := int64(0)
	_, err := e.s.SetSpendLimit(e.ctx, &zero, nil)
	e.must(err)
	cl := e.oaClient(key, "/v1")
	_, err = cl.Responses.InputTokens.Count(e.ctx, countParams("fast"))
	if a := oaError(t, err); a.StatusCode != 400 || !strings.Contains(a.Message, "00:00 UTC.") {
		t.Fatalf("spend refusal: %v", err)
	}
	if len(native.recorded()) != 0 || len(e.ledger()) != 0 {
		t.Fatal("rejected count reached an upstream or ledger")
	}
}

func TestResponsesCountLimitsAndTools(t *testing.T) {
	e := newEnv(t)
	f := newFake(t, status(200, `{"input_tokens":500,"usage":{"input_tokens":500,"output_tokens":1}}`))
	p := e.provider(f.URL)
	e.credential(p, "sk-test-upstream", 1)
	e.alias("fast", target(e.deployment(p, "counter", monthlyPrice), 0))
	rpm, tpm, cap := int64(2), int64(1), int64(1)
	_, err := e.s.PutModelLimit(e.ctx, store.ModelLimit{Model: "fast", RPM: &rpm, ITPM: &tpm, OTPM: &tpm}, nil)
	e.must(err)
	_, err = e.s.SetSpendLimit(e.ctx, &cap, nil)
	e.must(err)
	key := e.key()
	_, item := e.delegated("principal_pgtest")
	e.start()
	e.clearOfAMinute()
	const body = `{"model":"fast","input":[{"role":"user","content":"today?"}],"instructions":"use tools","tools":[{"type":"function","name":"date","parameters":{"type":"object"}}],"parallel_tool_calls":false,"tool_choice":{"type":"function","name":"date"},"reasoning":{"effort":"none"}}`
	for i, auth := range []string{item.InferenceToken, key, key} {
		res, b := e.do("POST", "/openai/v1/responses/input_tokens", body, map[string]string{"Authorization": "Bearer " + auth})
		if i == 2 {
			if res.StatusCode != 429 || res.Header.Get("Retry-After") == "" || !strings.Contains(string(b), "requests_per_minute") {
				t.Errorf("RPM: %d %s", res.StatusCode, b)
			}
			continue
		}
		if res.StatusCode != 200 || !strings.Contains(string(b), `"input_tokens":500`) {
			t.Errorf("input count %d: %d %s", i, res.StatusCode, b)
		}
	}
	limit, err := e.s.SpendLimit(e.ctx, "default")
	e.must(err)
	if limit.SettledCNY != "0" || limit.Reached {
		t.Errorf("charged an estimate: %+v", limit)
	}
	if len(f.recorded()) != 2 || len(e.ledger()) != 2 {
		t.Fatalf("calls=%d rows=%d", len(f.recorded()), len(e.ledger()))
	}
	for _, call := range f.recorded() {
		var input struct {
			System   string
			Thinking struct{ Type string }
			Tools    []struct {
				Name   string
				Schema map[string]any `json:"input_schema"`
			}
			Choice struct {
				Name, Type string
				Serial     bool `json:"disable_parallel_tool_use"`
			} `json:"tool_choice"`
		}
		e.must(json.Unmarshal(call.Raw, &input))
		if call.Path != "/v1/messages/count_tokens" || len(input.Tools) != 1 || input.Tools[0].Schema["type"] != "object" || input.Tools[0].Name != "date" || !input.Choice.Serial || input.Choice.Name != "date" || input.Choice.Type != "tool" || input.System != "use tools" || input.Thinking.Type != "disabled" || call.Body["max_tokens"] != nil {
			t.Errorf("count request: %s %s", call.Path, call.Raw)
		}
	}
}

func TestResponsesCountAnswers(t *testing.T) {
	e := newEnv(t)
	cases := []struct {
		status int
		body   string
		want   int
	}{
		{200, `{"input_tokens":0}`, 200},
		{200, `null`, 502}, {200, `{}`, 502}, {200, `{"input_tokens":null}`, 502},
		{200, `{"input_tokens":-1}`, 502}, {200, `{"input_tokens":"7"}`, 502},
		{200, `{"input_tokens":1.5}`, 502}, {200, `{"input_tokens":9223372036854775808}`, 502},
		{200, `{"input_tokens":1,"input_tokens":2}`, 502},
		{200, `{"input_tokens":1,"input_\u0074okens":1}`, 502},
		{200, `{"input_tokens":1}{}`, 502}, {200, `{"INPUT_TOKENS":1}`, 502},
		{200, `{"input_tokens":"sk-test-upstream"}`, 502},
		{400, `{"type":"error","error":{"type":"invalid_request_error","message":"denied sk-test-upstream"}}`, 400},
	}
	for i, c := range cases {
		f := newFake(t, status(c.status, c.body))
		p := e.provider(f.URL)
		e.credential(p, "sk-test-upstream", 1)
		e.alias(fmt.Sprintf("model-%d", i), target(e.deployment(p, "counter"), 0))
	}
	clkey := e.key()
	e.start()
	cl := e.oaClient(clkey, "/v1")
	for i, tc := range cases {
		result, err := cl.Responses.InputTokens.Count(e.ctx, countParams(fmt.Sprintf("model-%d", i)))
		if tc.want == 200 {
			if err != nil || result.InputTokens != 0 || !result.JSON.InputTokens.Valid() {
				t.Fatalf("zero count: %v", err)
			}
			continue
		}
		if err == nil {
			t.Errorf("reply %d: unexpectedly returned %s", i, result.RawJSON())
			continue
		}
		a := oaError(t, err)
		if a.StatusCode != tc.want || strings.Contains(a.RawJSON(), "sk-test-upstream") || tc.want == 400 && (!strings.Contains(a.Message, "denied") || a.Type != "invalid_request_error") {
			t.Errorf("reply %d: HTTP %d error=%s", i, a.StatusCode, a.RawJSON())
		}
	}
	if len(e.ledger()) != len(cases) {
		t.Fatalf("ledger rows %d", len(e.ledger()))
	}
}

func TestResponsesCountFallback(t *testing.T) {
	e := newEnv(t)
	first := newFake(t, status(503, `{"type":"error","error":{"type":"api_error","message":"overloaded"}}`))
	second := newFake(t, message("unexpected"))
	add := func(f *fake, id string, order int) store.Target {
		p := e.provider(f.URL)
		e.credential(p, "sk-"+id+"-upstream", 1)
		return target(e.deployment(p, id), order)
	}
	e.alias("fast", add(first, "first", 0), add(second, "second", 1))
	key := e.key()
	e.start()
	client := e.oaClient(key, "/v1")
	result, err := client.Responses.InputTokens.Count(e.ctx, countParams("fast"))
	if err != nil {
		t.Fatal(err)
	}
	if result.InputTokens != 42 || len(e.ledger()) != 1 {
		t.Fatalf("count=%d usage rows=%d", result.InputTokens, len(e.ledger()))
	}
	for _, f := range []*fake{first, second} {
		calls := f.recorded()
		if len(calls) != 1 || calls[0].Path != "/v1/messages/count_tokens" || calls[0].Body["max_tokens"] != nil {
			t.Fatalf("unexpected fallback route or call count (%d)", len(calls))
		}
	}
}

// A counter can echo the input even in an error's type and request ID.
// Check both a terminal failure and an earlier attempt before a fallback.
func TestResponsesCountFailurePrivacy(t *testing.T) {
	const marker = "count-input-private"
	var logs bytes.Buffer
	prev, w, flags := slog.Default(), log.Writer(), log.Flags()
	t.Cleanup(func() { slog.SetDefault(prev); log.SetOutput(w); log.SetFlags(flags) })
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	rec, _ := observed(t)
	e := newEnv(t)
	cases := []struct {
		name           string
		upstream, want int
		typ            string
	}{
		{"auth", 401, 502, "api_error"},
		{"balance", 402, 502, "api_error"},
		{"permission", 403, 502, "api_error"},
		{"opaque", 400, 400, "_OTHER"},
		{"known", 400, 400, "invalid_request_error"},
		{"recover", 503, 200, ""},
		{"rotate", 401, 200, ""},
	}
	next := newFake(t, status(200, `{"input_tokens":42}`))
	p := e.provider(next.URL)
	e.credential(p, "sk-fallback", 1)
	fallback := target(e.deployment(p, "fallback"), 1)
	for _, tc := range cases {
		typ := marker
		if tc.name == "known" {
			typ = tc.typ
		}
		reply := fmt.Sprintf(`{"type":"error","request_id":%q,"error":{"type":%q,"message":%q}}`, marker+"-id", typ, marker+"-message")
		f := newFake(t, func(w http.ResponseWriter, r *http.Request, c fakeCall) {
			if c.Path != "/v1/messages/count_tokens" || !bytes.Contains(c.Raw, []byte(marker)) {
				t.Error("counter did not receive the marked input")
			}
			writeBody(w, tc.upstream, reply)
		})
		p := e.provider(f.URL)
		e.credential(p, "sk-"+tc.name, 1)
		targets := []store.Target{target(e.deployment(p, "up-"+tc.name), 0)}
		if tc.want == 200 {
			targets = append(targets, fallback)
		}
		e.alias(tc.name, targets...)
	}
	key := e.key()
	e.start()
	for _, path := range []string{"/v1/responses/input_tokens", "/openai/v1/responses/input_tokens"} {
		for _, tc := range cases {
			input := fmt.Sprintf(`{"model":%q,"input":%q}`, tc.name, marker)
			res, b := e.do(http.MethodPost, path, input, map[string]string{"Authorization": "Bearer " + key})
			if res.StatusCode != tc.want {
				t.Fatalf("%s: HTTP %d, want %d", tc.name, res.StatusCode, tc.want)
			}
			if tc.want == 400 && !bytes.Contains(b, []byte(marker+"-message")) {
				t.Errorf("%s: missing client error message", tc.name)
			}
			if tc.want != 400 && bytes.Contains(b, []byte(marker)) {
				t.Errorf("%s: upstream diagnostics in reply", tc.name)
			}
			row := e.row(res.Header.Get("request-id"))
			if strings.Contains(row.ErrorType, marker) {
				t.Errorf("%s: input retained in ledger", tc.name)
			}
			if row.ErrorType != tc.typ || row.Tokens != nil || row.Cost != nil {
				t.Errorf("%s: unexpected error class or billable usage", tc.name)
			}
		}
	}
	if len(next.recorded()) != 4 || len(e.ledger()) != 2*len(cases) {
		t.Fatal("wrong number of fallbacks or ledger rows")
	}
	for _, kind := range []trace.SpanKind{trace.SpanKindClient, trace.SpanKindServer} {
		n := 2 * len(cases)
		if kind == trace.SpanKindClient {
			n += 4
		}
		spans := ended(t, rec, kind, n)
		if len(spans) != n {
			t.Fatalf("%s: got %d spans, want %d", kind, len(spans), n)
		}
		for _, span := range spans {
			if strings.Contains(fmt.Sprint(span.Attributes(), span.Status(), span.Events()), marker) {
				t.Errorf("input retained on %s span", kind)
			}
		}
	}
	if !strings.Contains(logs.String(), "upstream refused a credential") {
		t.Error("missing credential refusal diagnostic")
	}
	if strings.Contains(logs.String(), marker) {
		t.Error("input retained in gateway log")
	}
}
