package modelgateway_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/openai/openai-go/v3"
	oaoption "github.com/openai/openai-go/v3/option"
)

func TestChatCompletionsOnMessagesCredential(t *testing.T) {
	e := newEnv(t)
	f := newFake(t, message("Jupiter"))
	p := e.provider(f.URL)
	e.credential(p, "messages-key", 1)
	e.alias("public", target(e.deployment(p, "private-model"), 0))
	key := e.key()
	e.start()
	client := e.oaClient(key, "/openai/v1")
	params := openai.ChatCompletionNewParams{Model: "public", Messages: []openai.ChatCompletionMessageParamUnion{
		openai.SystemMessage("Be brief"), openai.UserMessage("Largest planet?"),
	}}
	var whole, streamed *http.Response
	got, err := client.Chat.Completions.New(e.ctx, params, oaoption.WithResponseInto(&whole))
	if err != nil {
		t.Fatal(err)
	}
	if got.Model != "public" || len(got.Choices) != 1 || got.Choices[0].Message.Content != "Jupiter" || got.Choices[0].FinishReason != "stop" || got.Usage.TotalTokens != 7 {
		t.Fatal(got.RawJSON())
	}
	params.StreamOptions.IncludeUsage = openai.Bool(true)
	stream := client.Chat.Completions.NewStreaming(e.ctx, params, oaoption.WithResponseInto(&streamed))
	defer stream.Close()
	var acc openai.ChatCompletionAccumulator
	var usage openai.CompletionUsage
	for stream.Next() {
		ch := stream.Current()
		if ch.Model != "public" || !acc.AddChunk(ch) {
			t.Fatal(ch.RawJSON())
		}
		if len(ch.Choices) == 0 {
			usage = ch.Usage
		}
	}
	if stream.Err() != nil || len(acc.Choices) != 1 || acc.Choices[0].Message.Content != "Jupiter" || acc.Choices[0].FinishReason != "stop" || usage.TotalTokens != 7 {
		t.Fatalf("stream: %+v, total %d, error %v", acc, usage.TotalTokens, stream.Err())
	}
	for _, c := range f.recorded() {
		if c.Path != "/v1/messages" || c.Model != "private-model" || c.Key != "messages-key" || c.Header.Get("anthropic-version") == "" || c.Header.Get("Authorization") != "" || string(c.Body["system"]) != `"Be brief"` || string(c.Body["max_tokens"]) != "8192" || c.Body["stream_options"] != nil {
			t.Fatalf("upstream headers %v, body %s", c.Header, c.Raw)
		}
	}
	liveLedger(t, e, whole, got.Usage)
	liveLedger(t, e, streamed, usage)
}

func TestChatMessagesToolRoundTrip(t *testing.T) {
	e := newEnv(t)
	f := newFake(t, func(w http.ResponseWriter, r *http.Request, c fakeCall) {
		if string(c.Body["thinking"]) != `{"type":"disabled"}` {
			writeBody(w, 400, `{"error":{"type":"invalid_request_error","message":"tool continuation would require signed thinking"}}`)
			return
		}
		if strings.Contains(string(c.Body["messages"]), "tool_result") {
			message("noon")(w, r, c)
			return
		}
		writeBody(w, 200, `{"content":[{"type":"tool_use","id":"toolu_1","name":"get_time","input":{"tz":"UTC"}}],"stop_reason":"tool_use","usage":{"input_tokens":8,"output_tokens":4}}`)
	})
	e.alias("tools", target(e.deployment(onProfile(e, "anthropic-generic", f.URL), "private"), 0))
	key := e.key()
	e.start()
	client := e.oaClient(key, "/v1")
	params := openai.ChatCompletionNewParams{Model: "tools", Messages: []openai.ChatCompletionMessageParamUnion{openai.UserMessage("When?")}, Tools: []openai.ChatCompletionToolUnionParam{liveChatTool}}
	first, err := client.Chat.Completions.New(e.ctx, params)
	if err != nil {
		t.Fatal(err)
	}
	if len(first.Choices) != 1 || first.Choices[0].FinishReason != "tool_calls" {
		t.Fatal(first.RawJSON())
	}
	msg := first.Choices[0].Message
	if len(msg.ToolCalls) != 1 || msg.ToolCalls[0].Function.Name != "get_time" || msg.ToolCalls[0].Function.Arguments != `{"tz":"UTC"}` {
		t.Fatal(msg.RawJSON())
	}
	params.Messages = append(params.Messages, msg.ToParam(), openai.ToolMessage("12:00", msg.ToolCalls[0].ID))
	next, err := client.Chat.Completions.New(e.ctx, params)
	if err != nil {
		t.Fatal(err)
	}
	if len(next.Choices) != 1 || next.Choices[0].Message.Content != "noon" {
		t.Fatal(next.RawJSON())
	}
	body := f.recorded()[1].Body
	for _, fragment := range []string{`"type":"tool_use"`, `"input":{"tz":"UTC"}`, `"type":"tool_result"`, `"tool_use_id":"toolu_1"`, `"text":"12:00"`} {
		if !strings.Contains(string(body["messages"]), fragment) {
			t.Fatalf("missing %s in %s", fragment, body["messages"])
		}
	}
	if !strings.Contains(string(body["tools"]), `"input_schema"`) || strings.Contains(string(body["messages"]), "thinking") {
		t.Fatal(string(f.recorded()[1].Raw))
	}
}

func TestChatMessagesRefusalsAndFallback(t *testing.T) {
	e := newEnv(t)
	native := newFake(t, chatAnswer("native", deepseekStyle))
	messages := newFake(t, message("converted"))
	anth := e.deployment(onProfile(e, "minimax", messages.URL), "MiniMax-M3")
	oa := e.deployment(onOpenAI(e, "openai-generic", native.URL), "openai")
	e.alias("mixed", target(anth, 0), target(oa, 1))
	e.alias("anth", target(anth, 0))
	early := newFake(t, func(w http.ResponseWriter, _ *http.Request, _ fakeCall) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "event: ping\ndata: {}\n\nevent: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"busy sk-anthropic-generic-key1\"}}\n\n")
	})
	d := e.deployment(onProfile(e, "anthropic-generic", early.URL), "busy")
	e.alias("retry", target(d, 0), target(oa, 1))
	e.alias("busy", target(d, 0))
	key := e.key()
	e.start()
	ask := func(model, fields string) (int, string) {
		top := map[string]json.RawMessage{"messages": json.RawMessage(`[{"role":"user","content":"hi"}]`)}
		e.must(json.Unmarshal([]byte("{"+fields+"}"), &top))
		top["model"], _ = json.Marshal(model)
		raw, err := json.Marshal(top)
		e.must(err)
		r, b := e.do("POST", "/v1/chat/completions", string(raw), map[string]string{"Authorization": "Bearer " + key})
		return r.StatusCode, string(b)
	}
	cases := []struct{ fields, field string }{
		{`"n":2`, "n:"},
		{`"temperature":1.5`, "temperature:"},
		{`"response_format":{"type":"json_schema","json_schema":{"name":"price","strict":false,"schema":{"type":"object"}}}`, "response_format.json_schema.strict"},
		{`"response_format":{"type":"json_schema","json_schema":{"name":"price","schema":{"type":"object"}}}`, "response_format.json_schema.strict"},
		{`"stop":"END"`, "stop:"},
		{`"tools":[{"type":"function","function":{"name":"get_time"}}],"reasoning_effort":"high"`, "reasoning_effort:"},
		{`"response_format":{"type":"json_schema","json_schema":{"description":"Report cents","schema":{"type":"object","description":"A price"}}}`, "response_format.json_schema.description"},
		{`"messages":[{"role":"user","content":"Give an example"},{"role":"assistant","content":"One example is"}]`, "messages[1].role"},
	}
	for _, tc := range cases {
		code, body := ask("anth", tc.fields)
		if code != 400 || !strings.Contains(body, tc.field) {
			t.Fatalf("%d %s", code, body)
		}
		code, body = ask("mixed", tc.fields)
		if code != 200 || !strings.Contains(body, "native") {
			t.Fatalf("%d %s", code, body)
		}
	}
	if len(messages.recorded()) != 0 || len(e.ledger()) != len(cases) {
		t.Fatalf("refused conversion was admitted: %+v", messages.recorded())
	}
	if code, b := ask("busy", `"stream":true`); code != 529 || strings.Contains(b, "sk-anthropic-generic-key1") || strings.Contains(b, `"type":"error"`) || !strings.Contains(b, "overloaded_error") {
		t.Fatalf("%d %s", code, b)
	}
	if code, b := ask("retry", `"stream":true`); code != 200 || !strings.Contains(b, "[DONE]") || strings.Contains(b, "busy") {
		t.Fatalf("%d %s", code, b)
	}
	if len(early.recorded()) != 2 || len(native.recorded()) != len(cases)+1 {
		t.Fatal("unexpected retry count")
	}
}

func TestChatMessagesLateErrorRetainsUsage(t *testing.T) {
	e := newEnv(t)
	f := newFake(t, func(w http.ResponseWriter, _ *http.Request, c fakeCall) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, events(c.Model, "hello")[0], "event: content_block_start\ndata: {\"index\":0,\"content_block\":{\"type\":\"server_tool_use\"}}\n\n",
			"event: message_delta\ndata: {\"usage\":{\"output_tokens\":9}}\n\nevent: message_stop\ndata: {}\n\n")
	})
	next := newFake(t, chatAnswer("fallback", deepseekStyle))
	e.alias("m", target(e.deployment(onProfile(e, "anthropic-generic", f.URL), "up"), 0), target(e.deployment(onOpenAI(e, "openai-generic", next.URL), "up"), 1))
	key := e.key()
	e.start()
	resp, b := e.do("POST", "/v1/chat/completions", `{"model":"m","stream":true,"messages":[{"role":"user","content":"hi"}]}`, map[string]string{"Authorization": "Bearer " + key})
	lines := dataLines(b)
	if resp.StatusCode != 200 || len(lines) != 2 || !strings.Contains(lines[1], `"type":"api_error"`) || strings.Contains(string(b), "[DONE]") || len(next.recorded()) != 0 {
		t.Fatalf("%d %s", resp.StatusCode, b)
	}
	rows := e.ledger()
	if len(rows) != 1 || rows[0].ErrorType != "api_error" || rows[0].Tokens == nil || rows[0].Tokens.Input != 5 || rows[0].Tokens.Output != 9 {
		t.Fatal(rows)
	}
}
