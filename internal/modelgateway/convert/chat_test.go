package convert_test

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/modelgateway/convert"
	"github.com/openai/openai-go/v3"
)

func TestChatRequestToMessages(t *testing.T) {
	const body = `{"model":"m","max_completion_tokens":73,"stop":"END","temperature":0,"top_p":0.5,
	"reasoning_effort":"none","response_format":{"type":"json_schema","json_schema":{"strict":true,"schema":{"type":"object","additionalProperties":false,"description":"inner"}}},
	"stream":true,"stream_options":{"include_usage":true},"n":1,"store":false,"logprobs":false,
	"tools":[{"type":"function","function":{"name":"get","strict":true,"description":"get it","parameters":{"properties":{}}}}],
	"tool_choice":{"type":"function","function":{"name":"get"}},"parallel_tool_calls":false,
	"messages":[{"role":"system","content":[{"type":"text","text":"one"}]},{"role":"developer","content":"two"},
	{"role":"user","content":[{"type":"text","text":"look"},{"type":"image_url","image_url":{"url":"data:image/png;base64,YQ==","detail":"auto"}}]},
	{"role":"assistant","content":null,"tool_calls":[
	{"type":"function","id":"a","function":{"name":"get","arguments":"{\"n\":9007199254740993}"}},
	{"type":"function","id":"b","function":{"name":"get","arguments":"{}"}}]},
	{"role":"tool","tool_call_id":"a","content":"first"},{"role":"tool","tool_call_id":"b","content":[{"type":"text","text":"second"}]}]}`
	var top map[string]json.RawMessage
	if err := json.Unmarshal([]byte(body), &top); err != nil {
		t.Fatal(err)
	}
	out, err := convert.ChatRequest(top, 11)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"model":"m","max_tokens":73,"stop_sequences":["END"],"temperature":0,"top_p":0.5,"thinking":{"type":"disabled"},"output_config":{"format":{"type":"json_schema","schema":{"type":"object","additionalProperties":false,"description":"inner"}}},"stream":true,"system":"one\n\ntwo",
	"tools":[{"name":"get","strict":true,"description":"get it","input_schema":{"type":"object","properties":{}}}],
	"tool_choice":{"type":"tool","name":"get","disable_parallel_tool_use":true},
	"messages":[{"role":"user","content":[{"type":"text","text":"look"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"YQ=="}}]},
	{"role":"assistant","content":[{"type":"tool_use","id":"a","name":"get","input":{"n":9007199254740993}},{"type":"tool_use","id":"b","name":"get","input":{}}]},
	{"role":"user","content":[{"type":"tool_result","tool_use_id":"a","content":[{"type":"text","text":"first"}]},{"type":"tool_result","tool_use_id":"b","content":[{"type":"text","text":"second"}]}]}]}`
	if got := string(mustJSON(t, out)); !reflect.DeepEqual(decoded(t, got), decoded(t, want)) || !strings.Contains(got, "9007199254740993") {
		t.Fatal(got)
	}
}

func TestChatRequestRefusesUnrepresentableInput(t *testing.T) {
	for _, tc := range []struct{ fields, path string }{
		{`"seed":1`, "seed"}, {`"n":2`, "n"}, {`"logprobs":true`, "logprobs"}, {`"stop":2`, "stop"},
		{`"max_tokens":0`, "max_tokens"}, {`"max_tokens":2,"max_completion_tokens":3`, "max_tokens"},
		{`"parallel_tool_calls":"false"`, "parallel_tool_calls"}, {`"stream_options":{"include_usage":1}`, "stream_options.include_usage"},
		{`"tools":[{"type":"custom"}]`, "tools[0].type"}, {`"tools":[{"type":"function","function":{}}]`, "tools[0].function.name"},
		{`"tool_choice":{"type":"custom"}`, "tool_choice"}, {`"tool_choice":"bad"`, "tool_choice"},
		{`"response_format":{"type":"json_schema","json_schema":{"description":"Report cents","schema":{"type":"object","description":"A price"}}}`, "response_format.json_schema.description"},
		{`"response_format":{"type":"json_object"}`, "response_format"}, {`"reasoning_effort":"other"`, "reasoning_effort"},
		{`"messages":[{"role":"assistant","reasoning_content":"hmm","tool_calls":[{"type":"function","id":"a","function":{"name":"f","arguments":"{}"}}]},{"role":"tool","tool_call_id":"a","content":"ok"}]`, "messages[0].reasoning_content"},
		{`"messages":[]`, "messages"}, {`"messages":[{"role":"function","content":"x"}]`, "messages[0].role"},
		{`"messages":[{"role":"tool","content":"x"}]`, "messages[0].tool_call_id"},
		{`"messages":[{"role":"user","content":"x","name":"y"}]`, "messages[0].name"},
		{`"messages":[{"role":"user","content":[{"type":"input_audio"}]}]`, "messages[0].content[0].type"},
		{`"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"x","detail":"high"}}]}]`, "messages[0].content[0].image_url.detail"},
		{`"messages":[{"role":"assistant","tool_calls":[{"type":"function","id":"x","function":{"name":"f","arguments":"[]"}}]}]`, "messages[0].tool_calls[0]"},
		{`"messages":[{"role":"user","content":"x"},{"role":"system","content":"y"}]`, "messages[1].role"},
	} {
		top := map[string]json.RawMessage{"messages": json.RawMessage(`[{"role":"user","content":"hi"}]`)}
		if err := json.Unmarshal([]byte("{"+tc.fields+"}"), &top); err != nil {
			t.Fatal(err)
		}
		if _, err := convert.ChatRequest(top, 12); err == nil || !strings.Contains(err.Error(), tc.path) {
			t.Errorf("%s: %v", tc.fields, err)
		}
	}
}

func TestChatStreamToolCallsAndCacheUsage(t *testing.T) {
	s := convert.ChatStream{Meta: convert.ChatMeta{Model: "alias", ID: "chatcmpl-test", Created: 11}, IncludeUsage: true}
	var acc openai.ChatCompletionAccumulator
	var wire strings.Builder
	event := func(name, raw string) {
		t.Helper()
		b, err := s.Event(name, []byte(raw))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		wire.Write(b)
		for _, line := range strings.Split(string(b), "\n") {
			if data, ok := strings.CutPrefix(line, "data: "); ok && data != "[DONE]" {
				var ch openai.ChatCompletionChunk
				if err := json.Unmarshal([]byte(data), &ch); err != nil || ch.Model != "alias" || !acc.AddChunk(ch) {
					t.Fatal(line, err)
				}
			}
		}
	}
	event("message_start", `{"message":{"usage":{"input_tokens":2,"output_tokens":1,"cache_read_input_tokens":3,"cache_creation_input_tokens":4}}}`)
	event("content_block_start", `{"index":0,"content_block":{"type":"text","text":"calling"}}`)
	event("content_block_delta", `{"index":0,"delta":{"type":"text_delta","text":"..."}}`)
	event("content_block_stop", `{"index":0}`)
	event("content_block_start", `{"index":1,"content_block":{"type":"tool_use","id":"a","name":"get","input":{}}}`)
	event("content_block_delta", `{"index":1,"delta":{"type":"input_json_delta","partial_json":"{\"n\":"}}`)
	event("content_block_delta", `{"index":1,"delta":{"type":"input_json_delta","partial_json":"1}"}}`)
	event("content_block_stop", `{"index":1}`)
	event("content_block_start", `{"index":2,"content_block":{"type":"tool_use","id":"b","name":"run","input":{}}}`)
	event("content_block_stop", `{"index":2}`)
	event("message_delta", `{"delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":5}}`)
	event("message_stop", `{}`)
	if len(acc.Choices) != 1 || acc.Choices[0].FinishReason != "tool_calls" || len(acc.Choices[0].Message.ToolCalls) != 2 {
		t.Fatalf("%+v", acc.Choices)
	}
	calls := acc.Choices[0].Message.ToolCalls
	if calls[0].ID != "a" || calls[0].Function.Arguments != `{"n":1}` || calls[1].ID != "b" || calls[1].Function.Arguments != "{}" {
		t.Fatal(calls)
	}
	if acc.Usage.PromptTokens != 9 || acc.Usage.TotalTokens != 14 || acc.Usage.PromptTokensDetails.CachedTokens != 3 || strings.Contains(wire.String(), "SECRET") || !strings.HasSuffix(wire.String(), "data: [DONE]\n\n") {
		t.Fatal(wire.String())
	}
}

func TestChatAnswerFinishAndUsage(t *testing.T) {
	meta := convert.ChatMeta{Model: "m", ID: "chatcmpl-test", Created: 5}
	for stop, want := range map[string]string{"end_turn": "stop", "stop_sequence": "stop", "max_tokens": "length", "model_context_window_exceeded": "length", "refusal": "content_filter"} {
		b, err := convert.ChatAnswer([]byte(`{"content":[{"type":"redacted_thinking","data":"SECRET"},{"type":"thinking","thinking":"why","signature":"SECRET"},{"type":"text","text":"A"},{"type":"text","text":"B"}],"usage":{"input_tokens":3,"output_tokens":5,"cache_read_input_tokens":2,"cache_creation_input_tokens":1},"stop_reason":"`+stop+`"}`), meta)
		var c openai.ChatCompletion
		if err != nil || json.Unmarshal(b, &c) != nil || len(c.Choices) != 1 || c.Choices[0].FinishReason != want || string(c.Choices[0].JSON.Logprobs.Raw()) != "null" || (stop != "refusal" && c.Choices[0].Message.JSON.Refusal.Raw() != "null") || c.Choices[0].Message.Content != "AB" || c.Usage.TotalTokens != 11 || c.Usage.PromptTokensDetails.CachedTokens != 2 || strings.Contains(string(b), "SECRET") {
			t.Errorf("%s: %s %v", stop, b, err)
		}
	}
	for _, tc := range []struct{ body, err string }{
		{`{}`, "expected a Messages content array"},
		{`{"content":null}`, "expected a Messages content array"},
		{`{"content":[],"stop_reason":"pause_turn"}`, "unsupported Messages stop_reason"},
		{`{"content":[{"type":"server_tool_use"}],"stop_reason":"end_turn"}`, "unsupported Messages block"},
		{`{"content":[{"type":"tool_use","name":"f","id":"x","input":null}],"stop_reason":"tool_use"}`, "object input"},
	} {
		if _, err := convert.ChatAnswer([]byte(tc.body), meta); err == nil || !strings.Contains(err.Error(), tc.err) {
			t.Fatalf("%s: %v", tc.body, err)
		}
	}
}

func TestChatBlocksThinkingToolAnswers(t *testing.T) {
	for _, blk := range []string{`{"type":"thinking","thinking":"","signature":"private"}`, `{"type":"redacted_thinking","data":"private"}`} {
		const call = `{"type":"tool_use","id":"a","name":"get","input":{}}`
		if _, err := convert.ChatAnswer([]byte(`{"stop_reason":"tool_use","content":[`+blk+","+call+`]}`), convert.ChatMeta{}); err == nil {
			t.Fatal("tool call after thinking")
		}
		s := convert.ChatStream{}
		for _, event := range [][2]string{{"message_start", `{"message":{}}`}, {"content_block_start", `{"index":0,"content_block":` + blk + `}`}, {"content_block_stop", `{"index":0}`}} {
			out, err := s.Event(event[0], []byte(event[1]))
			if err != nil || strings.Contains(string(out), "private") {
				t.Fatal(string(out), err)
			}
		}
		if _, err := s.Event("content_block_start", []byte(`{"index":1,"content_block":`+call+`}`)); err == nil {
			t.Fatal("stream exposed a tool call after thinking")
		}
	}
}

func TestChatThinkingWithAndWithoutAToolContinuation(t *testing.T) {
	top := map[string]json.RawMessage{"reasoning_effort": json.RawMessage(`"minimal"`), "messages": json.RawMessage(`[{"role":"user","content":"hello"}]`)}
	out, err := convert.ChatRequest(top, 42)
	if err != nil || string(out["thinking"]) != `{"type":"adaptive"}` || string(out["output_config"]) != `{"effort":"low"}` {
		t.Fatal(out, err)
	}
	top["messages"] = json.RawMessage(`[{"role":"assistant","tool_calls":[{"id":"a","type":"function","function":{"name":"get","arguments":"{}"}}]},{"role":"tool","tool_call_id":"a","content":"ok"}]`)
	if _, err := convert.ChatRequest(top, 42); err == nil || !strings.Contains(err.Error(), "reasoning_effort") {
		t.Fatal(err)
	}
	delete(top, "reasoning_effort")
	out, err = convert.ChatRequest(top, 42)
	if err != nil || string(out["thinking"]) != `{"type":"disabled"}` {
		t.Fatal(out, err)
	}
}

func TestChatRefusalExplanation(t *testing.T) {
	for _, tc := range []struct{ details, want string }{
		{`{"type":"refusal","explanation":"Cannot complete this request."}`, "Cannot complete this request."},
		{`null`, "The model declined the request."},
	} {
		stop := `"stop_reason":"refusal","stop_details":` + tc.details
		b, err := convert.ChatAnswer([]byte(`{"content":[],`+stop+"}"), convert.ChatMeta{})
		var c openai.ChatCompletion
		if err != nil || json.Unmarshal(b, &c) != nil || len(c.Choices) != 1 || c.Choices[0].Message.Refusal != tc.want || c.Choices[0].FinishReason != "content_filter" {
			t.Fatalf("whole refusal: %s, %v", b, err)
		}
		s := convert.ChatStream{Meta: convert.ChatMeta{ID: "chatcmpl-test"}, IncludeUsage: true}
		if _, err = s.Event("message_start", []byte(`{"message":{}}`)); err != nil {
			t.Fatal(err)
		}
		delta, err := s.Event("message_delta", []byte(`{"usage":{"output_tokens":1},"delta":{`+stop+`}}`))
		var ch openai.ChatCompletionChunk
		if err != nil || json.Unmarshal([]byte(strings.TrimSpace(strings.TrimPrefix(string(delta), "data: "))), &ch) != nil || len(ch.Choices) != 1 || ch.Choices[0].Delta.Refusal != tc.want || ch.Choices[0].FinishReason != "" {
			t.Fatalf("refusal delta: %s, %v", delta, err)
		}
		end, err := s.Event("message_stop", []byte(`{}`))
		if err != nil || !strings.Contains(string(end), `"finish_reason":"content_filter"`) || !strings.Contains(string(end), `"choices":[]`) || !strings.HasSuffix(string(end), "data: [DONE]\n\n") {
			t.Fatalf("finish: %s, %v", end, err)
		}
	}
}

func TestChatStrictToolWithoutParameters(t *testing.T) {
	top := map[string]json.RawMessage{"messages": json.RawMessage(`[{"role":"user","content":"call f"}]`), "tools": json.RawMessage(`[{"type":"function","function":{"name":"f","strict":true}}]`)}
	out, err := convert.ChatRequest(top, 16)
	want := `[{"name":"f","strict":true,"input_schema":{"type":"object","properties":{},"additionalProperties":false}}]`
	if err != nil || !reflect.DeepEqual(decoded(t, string(out["tools"])), decoded(t, want)) {
		t.Fatal(string(out["tools"]), err)
	}
}
