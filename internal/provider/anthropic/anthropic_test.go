package anthropic_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/provider"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/provider/anthropic"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/toolset"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

// fakeServer speaks just enough Anthropic Messages protocol to prove the
// adapter sends the right request and translates the stream faithfully.
type fakeServer struct {
	t       *testing.T
	sse     []string // data payloads, event name = payload's type field
	gotBody map[string]any
	gotHead http.Header
	status  int
	// echoKey makes the error body quote the request's x-api-key header back,
	// the way some gateways do (see TestGenerateUpstreamErrorNeverQuotes...).
	echoKey bool
	// header is set on the streamed answer.
	header http.Header
}

// testAPIKey is the credential start() configures the adapter with, so a test
// can assert an error never quotes it.
const testAPIKey = "test-key-123"

func (f *fakeServer) handler(w http.ResponseWriter, r *http.Request) {
	f.t.Helper()
	if r.URL.Path != "/v1/messages" || r.Method != http.MethodPost {
		f.t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
	}
	f.gotHead = r.Header.Clone()
	if err := json.NewDecoder(r.Body).Decode(&f.gotBody); err != nil {
		f.t.Errorf("decode request body: %v", err)
	}
	if f.status != 0 {
		msg := "bad key"
		if f.echoKey {
			// Both auth headers are echoed: userinfo in base_url reaches the
			// endpoint as Authorization: Basic, not as x-api-key.
			key := strings.TrimSpace(r.Header.Get("x-api-key") + " " + r.Header.Get("Authorization"))
			if key == "" {
				// Without this the handler would echo "", the body would carry
				// no credential, and a leak assertion would pass vacuously.
				f.t.Fatal("echoKey: request carried no credential header to echo")
			}
			// The body must stay valid JSON: the SDK only keeps a response body
			// it could parse, so an HTML echo would never reach the error text
			// and the assertion would pass for the wrong reason.
			msg = "rejected credential " + key
		}
		w.Header().Set("content-type", "application/json")
		w.WriteHeader(f.status)
		fmt.Fprintf(w, `{"type":"error","error":{"type":"authentication_error","message":%q}}`, msg)
		return
	}
	for k, vs := range f.header {
		w.Header()[k] = vs
	}
	w.Header().Set("content-type", "text/event-stream")
	for _, data := range f.sse {
		var m struct {
			Type string `json:"type"`
		}
		_ = json.Unmarshal([]byte(data), &m)
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", m.Type, data)
	}
}

func start(t *testing.T, f *fakeServer) provider.Provider {
	t.Helper()
	f.t = t
	srv := httptest.NewServer(http.HandlerFunc(f.handler))
	t.Cleanup(srv.Close)
	p, err := anthropic.New(provider.Config{
		Protocol: "anthropic",
		Model:    "upstream-model",
		BaseURL:  srv.URL,
		APIKey:   testAPIKey,
		Headers:  map[string]string{"x-gateway-route": "llm-pool-7"},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return p
}

func collect(t *testing.T, s provider.Stream) []provider.Chunk {
	t.Helper()
	var chunks []provider.Chunk
	for s.Next() {
		chunks = append(chunks, s.Chunk())
	}
	if err := s.Err(); err != nil {
		t.Fatalf("stream error: %v", err)
	}
	return chunks
}

func closeStream(t *testing.T, s provider.Stream) {
	t.Helper()
	if err := s.Close(); err != nil {
		t.Errorf("close stream: %v", err)
	}
}

func TestGenerateFullTurn(t *testing.T) {
	f := &fakeServer{sse: []string{
		`{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"upstream-model","content":[],"stop_reason":null,"usage":{"input_tokens":25,"output_tokens":1,"cache_creation_input_tokens":2,"cache_read_input_tokens":3}}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"pondering"}}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`,
		`{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"Hel"}}`,
		`{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"lo"}}`,
		`{"type":"content_block_stop","index":1}`,
		`{"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"toolu_9","name":"bash","input":{}}}`,
		`{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{\"command\":"}}`,
		`{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"\"ls\"}"}}`,
		`{"type":"content_block_stop","index":2}`,
		`{"type":"message_delta","delta":{"stop_reason":"tool_use","stop_sequence":null},"usage":{"output_tokens":17}}`,
		`{"type":"message_stop"}`,
	}}
	p := start(t, f)

	stream, err := p.Generate(context.Background(), provider.Request{
		System: "be terse",
		Messages: []provider.Message{
			{Role: "user", Content: json.RawMessage(`[{"type":"text","text":"run ls"}]`)},
		},
		Tools: []json.RawMessage{
			json.RawMessage(`{"name":"bash","description":"run a command","input_schema":{"type":"object","properties":{"command":{"type":"string"}}}}`),
		},
		MaxTokens: 512,
	})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	chunks := collect(t, stream)

	// The request that actually left the adapter.
	if f.gotHead.Get("x-api-key") != "test-key-123" {
		t.Errorf("x-api-key = %q", f.gotHead.Get("x-api-key"))
	}
	if got := f.gotHead.Values("anthropic-version"); !reflect.DeepEqual(got, []string{"2023-06-01"}) {
		t.Errorf("anthropic-version = %q, want the configured gateway default", got)
	}
	if len(f.gotHead.Values("Authorization")) != 0 {
		t.Error("configured API key must travel only in X-Api-Key")
	}
	if f.gotHead.Get("x-gateway-route") != "llm-pool-7" {
		t.Errorf("extra header lost: %q", f.gotHead.Get("x-gateway-route"))
	}
	if f.gotBody["model"] != "upstream-model" {
		t.Errorf("model = %v", f.gotBody["model"])
	}
	if f.gotBody["max_tokens"] != float64(512) {
		t.Errorf("max_tokens = %v", f.gotBody["max_tokens"])
	}
	if f.gotBody["stream"] != true {
		t.Errorf("stream = %v", f.gotBody["stream"])
	}
	system := f.gotBody["system"].([]any)[0].(map[string]any)
	if system["text"] != "be terse" || system["type"] != "text" {
		t.Errorf("system = %v", system)
	}
	msg := f.gotBody["messages"].([]any)[0].(map[string]any)
	if msg["role"] != "user" {
		t.Errorf("message role = %v", msg["role"])
	}
	if msg["content"].([]any)[0].(map[string]any)["text"] != "run ls" {
		t.Errorf("message content did not round-trip: %v", msg["content"])
	}
	tool := f.gotBody["tools"].([]any)[0].(map[string]any)
	if tool["name"] != "bash" || tool["input_schema"].(map[string]any)["type"] != "object" {
		t.Errorf("tool definition did not round-trip: %v", tool)
	}

	// The chunk translation.
	want := []struct {
		kind provider.ChunkKind
		text string
	}{
		{provider.KindThinkingDelta, "pondering"},
		{provider.KindTextDelta, "Hel"},
		{provider.KindTextDelta, "lo"},
		{provider.KindToolUse, ""},
		{provider.KindDone, ""},
	}
	if len(chunks) != len(want) {
		t.Fatalf("got %d chunks (%+v), want %d", len(chunks), chunks, len(want))
	}
	for i, w := range want {
		if chunks[i].Kind != w.kind {
			t.Errorf("chunk %d kind = %s, want %s", i, chunks[i].Kind, w.kind)
		}
		if w.text != "" && chunks[i].Text != w.text {
			t.Errorf("chunk %d text = %q, want %q", i, chunks[i].Text, w.text)
		}
	}
	if chunks[1].Index != 1 || chunks[0].Index != 0 {
		t.Errorf("delta indexes = %d,%d", chunks[0].Index, chunks[1].Index)
	}

	tu := chunks[3].ToolUse
	if tu == nil || tu.ID != "toolu_9" || tu.Name != "bash" {
		t.Fatalf("tool use = %+v", tu)
	}
	var input map[string]any
	if err := json.Unmarshal(tu.Input, &input); err != nil || input["command"] != "ls" {
		t.Errorf("accumulated tool input = %s (%v)", tu.Input, err)
	}

	done := chunks[4]
	if done.StopReason != "tool_use" {
		t.Errorf("stop reason = %q", done.StopReason)
	}
	u := done.Usage
	if u == nil || u.InputTokens != 25 || u.OutputTokens != 17 ||
		u.CacheCreationInputTokens != 2 || u.CacheReadInputTokens != 3 {
		t.Errorf("usage = %+v", u)
	}
}

// TestGenerateThinkingSignaturesAndRedactedBlocks pins the three shapes a
// thinking block reaches the adapter in (#67): the omitted display Claude 5
// models default to — an empty thinking_delta, then the signature — a
// redacted_thinking block, which carries its whole opaque payload on its start
// and streams no delta, and a thinking block an endpoint sends whole on its
// start, as some send a tool input. Each must reach the brain with its
// signature or data, since a block replayed without them is refused.
func TestGenerateThinkingSignaturesAndRedactedBlocks(t *testing.T) {
	f := &fakeServer{sse: []string{
		`{"type":"message_start","message":{"id":"msg_t","type":"message","role":"assistant","model":"m","content":[],"stop_reason":null,"usage":{"input_tokens":5,"output_tokens":1}}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":""}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig-omitted"}}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"content_block_start","index":1,"content_block":{"type":"redacted_thinking","data":"ENCRYPTED=="}}`,
		`{"type":"content_block_stop","index":1}`,
		`{"type":"content_block_start","index":2,"content_block":{"type":"thinking","thinking":"all at once","signature":"sig-whole"}}`,
		`{"type":"content_block_stop","index":2}`,
		`{"type":"content_block_start","index":3,"content_block":{"type":"text","text":""}}`,
		`{"type":"content_block_delta","index":3,"delta":{"type":"text_delta","text":"done"}}`,
		`{"type":"content_block_stop","index":3}`,
		`{"type":"content_block_start","index":4,"content_block":{"type":"text","text":"sent whole"}}`,
		`{"type":"content_block_stop","index":4}`,
		`{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":9}}`,
		`{"type":"message_stop"}`,
	}}
	stream, err := start(t, f).Generate(context.Background(), provider.Request{
		Messages: []provider.Message{{Role: "user", Content: json.RawMessage(`"hi"`)}},
	})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	got := collect(t, stream)
	want := []provider.Chunk{
		{Kind: provider.KindThinkingDelta, Index: 0, Text: ""},
		{Kind: provider.KindThinkingSignature, Index: 0, Signature: "sig-omitted"},
		{Kind: provider.KindRedactedThinking, Index: 1, Data: "ENCRYPTED=="},
		{Kind: provider.KindThinkingDelta, Index: 2, Text: "all at once"},
		{Kind: provider.KindThinkingSignature, Index: 2, Signature: "sig-whole"},
		{Kind: provider.KindTextDelta, Index: 3, Text: "done"},
		{Kind: provider.KindTextDelta, Index: 4, Text: "sent whole"},
	}
	if len(got) != len(want)+1 {
		t.Fatalf("got %d chunks %+v, want %d then done", len(got), got, len(want))
	}
	for i, w := range want {
		g := got[i]
		if g.Kind != w.Kind || g.Index != w.Index || g.Text != w.Text || g.Signature != w.Signature || g.Data != w.Data {
			t.Errorf("chunk %d = %+v, want %+v", i, g, w)
		}
	}
	if done := got[len(got)-1]; done.Kind != provider.KindDone || done.StopReason != "end_turn" {
		t.Errorf("last chunk = %+v, want done/end_turn", done)
	}
}

func TestGenerateEmptyToolInputAndStringContent(t *testing.T) {
	f := &fakeServer{sse: []string{
		`{"type":"message_start","message":{"id":"msg_2","type":"message","role":"assistant","model":"m","content":[],"stop_reason":null,"usage":{"input_tokens":5,"output_tokens":1,"cache_creation_input_tokens":0,"cache_read_input_tokens":0}}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_0","name":"noop","input":{}}}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"message_delta","delta":{"stop_reason":"tool_use","stop_sequence":null},"usage":{"output_tokens":2}}`,
		`{"type":"message_stop"}`,
	}}
	p := start(t, f)

	// String-form content is valid Anthropic shorthand and passes through
	// verbatim — the adapter never rewrites it.
	stream, err := p.Generate(context.Background(), provider.Request{
		Messages: []provider.Message{{Role: "user", Content: json.RawMessage(`"do nothing"`)}},
	})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	chunks := collect(t, stream)
	if len(chunks) != 2 || chunks[0].Kind != provider.KindToolUse {
		t.Fatalf("chunks = %+v", chunks)
	}
	if string(chunks[0].ToolUse.Input) != "{}" {
		t.Errorf("empty tool input = %s, want {}", chunks[0].ToolUse.Input)
	}
	// Default max_tokens applied (the wire field is required).
	if f.gotBody["max_tokens"] == nil || f.gotBody["max_tokens"] == float64(0) {
		t.Errorf("max_tokens defaulted to %v", f.gotBody["max_tokens"])
	}
	content := f.gotBody["messages"].([]any)[0].(map[string]any)["content"]
	if content != "do nothing" {
		t.Errorf("string content should pass through verbatim, got %v", content)
	}
}

// A request with tool history and no tools leaves `tools` and `tool_choice` off
// the wire, as the brain sends one after an agent's tools are cleared
// (docs/DIVERGENCES.md, the session update entry).
func TestGenerateSendsNoToolsKeyWhenNoneIsOffered(t *testing.T) {
	f := &fakeServer{sse: []string{
		`{"type":"message_start","message":{"id":"msg_3","type":"message","role":"assistant","model":"m","content":[],"stop_reason":null,"usage":{"input_tokens":5,"output_tokens":1,"cache_creation_input_tokens":0,"cache_read_input_tokens":0}}}`,
		`{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":1}}`,
		`{"type":"message_stop"}`,
	}}
	p := start(t, f)
	stream, err := p.Generate(context.Background(), provider.Request{
		Messages: []provider.Message{
			{Role: "user", Content: json.RawMessage(`[{"type":"text","text":"run ls"}]`)},
			{Role: "assistant", Content: json.RawMessage(`[{"type":"tool_use","id":"toolu_1","name":"bash","input":{"command":"ls"}}]`)},
			{Role: "user", Content: json.RawMessage(`[{"type":"tool_result","tool_use_id":"toolu_1","content":"a.txt"},{"type":"text","text":"thanks"}]`)},
		},
	})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	collect(t, stream)
	for _, key := range []string{"tools", "tool_choice"} {
		if v, ok := f.gotBody[key]; ok {
			t.Errorf("%s = %v, want the key absent", key, v)
		}
	}
	if n := len(f.gotBody["messages"].([]any)); n != 3 {
		t.Errorf("messages = %d, want 3", n)
	}
}

func TestGeneratePassthroughPreservesFields(t *testing.T) {
	// Fields and tool types unknown to the pinned SDK version must survive
	// to the wire value-preserved (the SDK marshaler may compact and
	// HTML-escape, so JSON-equivalent, not byte-equal): round-tripping
	// through the SDK's typed variants would silently drop anything the
	// SDK doesn't model yet.
	f := &fakeServer{sse: []string{
		`{"type":"message_start","message":{"id":"msg_7","type":"message","role":"assistant","model":"m","content":[],"stop_reason":null,"usage":{"input_tokens":5,"output_tokens":1,"cache_creation_input_tokens":0,"cache_read_input_tokens":0}}}`,
		`{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":2}}`,
		`{"type":"message_stop"}`,
	}}
	p := start(t, f)

	stream, err := p.Generate(context.Background(), provider.Request{
		Messages: []provider.Message{
			{Role: "user", Content: json.RawMessage(`[{"type":"text","text":"hi","future_block_field":{"nested":1}}]`)},
		},
		Tools: []json.RawMessage{
			json.RawMessage(`{"name":"bash","input_schema":{"type":"object"},"future_tool_field":"kept"}`),
			json.RawMessage(`{"type":"web_search_20990101","name":"search","max_uses":3}`),
		},
	})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	collect(t, stream)

	block := f.gotBody["messages"].([]any)[0].(map[string]any)["content"].([]any)[0].(map[string]any)
	if nested, _ := block["future_block_field"].(map[string]any); nested == nil || nested["nested"] != float64(1) {
		t.Errorf("unknown content-block field dropped: %v", block)
	}
	tools := f.gotBody["tools"].([]any)
	if tools[0].(map[string]any)["future_tool_field"] != "kept" {
		t.Errorf("unknown tool field dropped: %v", tools[0])
	}
	if tools[1].(map[string]any)["type"] != "web_search_20990101" || tools[1].(map[string]any)["max_uses"] != float64(3) {
		t.Errorf("unknown tool type mangled: %v", tools[1])
	}
}

// The built-in tools' JSON Schema constraints — the web tools' format,
// minLength and additionalProperties (#682), the sandbox tools'
// additionalProperties and edit's minLength (#822) — reach the endpoint
// untouched: the adapter hands each tool definition to the SDK as raw JSON, so
// input_schema arrives value-for-value as the toolset rendered it. The request
// marks every one as a built-in, as the brain does: that marking licenses the
// openai adapter's strip, and this adapter ignores it.
func TestGenerateBuiltinToolSchemaConstraintsReachTheWire(t *testing.T) {
	f := &fakeServer{sse: []string{
		`{"type":"message_start","message":{"id":"msg_8","type":"message","role":"assistant","model":"m","content":[],"stop_reason":null,"usage":{"input_tokens":5,"output_tokens":1,"cache_creation_input_tokens":0,"cache_read_input_tokens":0}}}`,
		`{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":2}}`,
		`{"type":"message_stop"}`,
	}}
	p := start(t, f)
	defs, err := toolset.Tools(json.RawMessage(`{"type":"agent_toolset_20260401"}`), time.Now())
	if err != nil {
		t.Fatalf("Tools: %v", err)
	}
	builtins := map[string]bool{}
	for _, def := range defs {
		var d struct {
			Name string `json:"name"`
		}
		if err := json.Unmarshal(def, &d); err != nil {
			t.Fatalf("definition: %v", err)
		}
		builtins[d.Name] = true
	}
	if len(builtins) != 8 {
		t.Fatalf("built-ins = %v, want all eight enabled", builtins)
	}

	stream, err := p.Generate(context.Background(), provider.Request{
		Messages:     []provider.Message{{Role: "user", Content: json.RawMessage(`"hi"`)}},
		Tools:        defs,
		BuiltinTools: builtins,
	})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	collect(t, stream)

	// Both sides are indexed by name, so no assertion leans on list order.
	sent := map[string]map[string]any{}
	tools, _ := f.gotBody["tools"].([]any)
	for _, raw := range tools {
		tool := raw.(map[string]any)
		name, _ := tool["name"].(string)
		schema, _ := tool["input_schema"].(map[string]any)
		sent[name] = schema
	}
	if len(sent) != len(defs) {
		t.Fatalf("tools sent = %d, want %d", len(sent), len(defs))
	}
	for i, def := range defs {
		var want struct {
			Name        string         `json:"name"`
			InputSchema map[string]any `json:"input_schema"`
		}
		if err := json.Unmarshal(def, &want); err != nil {
			t.Fatalf("definition %d: %v", i, err)
		}
		if got := sent[want.Name]; !reflect.DeepEqual(got, want.InputSchema) {
			t.Errorf("%s input_schema = %v, want the definition's %v verbatim", want.Name, got, want.InputSchema)
		}
	}
	for name, schema := range sent {
		if schema["additionalProperties"] != false {
			t.Errorf("%s input_schema.additionalProperties = %v, want false", name, schema["additionalProperties"])
		}
	}
	for _, tc := range []struct{ tool, prop, key string }{
		{"web_fetch", "url", "format"},
		{"web_search", "query", "minLength"},
		{"edit", "old_string", "minLength"},
	} {
		schema, ok := sent[tc.tool]
		if !ok {
			t.Fatalf("no %s tool was sent", tc.tool)
		}
		prop, _ := schema["properties"].(map[string]any)[tc.prop].(map[string]any)
		if _, ok := prop[tc.key]; !ok {
			t.Errorf("%s input_schema.properties.%s = %v, want it to carry %s", tc.tool, tc.prop, prop, tc.key)
		}
	}
}

func TestGenerateToolInputOnStartBlock(t *testing.T) {
	// Non-Anthropic gateways may deliver the complete tool input on the
	// start block with no input_json_delta frames at all.
	f := &fakeServer{sse: []string{
		`{"type":"message_start","message":{"id":"msg_3","type":"message","role":"assistant","model":"m","content":[],"stop_reason":null,"usage":{"input_tokens":5,"output_tokens":1,"cache_creation_input_tokens":0,"cache_read_input_tokens":0}}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_5","name":"read","input":{"path":"/tmp/x"}}}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"message_delta","delta":{"stop_reason":"tool_use","stop_sequence":null},"usage":{"output_tokens":3}}`,
		`{"type":"message_stop"}`,
	}}
	p := start(t, f)
	stream, err := p.Generate(context.Background(), provider.Request{
		Messages: []provider.Message{{Role: "user", Content: json.RawMessage(`"read it"`)}},
	})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	chunks := collect(t, stream)
	if len(chunks) != 2 || chunks[0].Kind != provider.KindToolUse {
		t.Fatalf("chunks = %+v", chunks)
	}
	var input map[string]any
	if err := json.Unmarshal(chunks[0].ToolUse.Input, &input); err != nil || input["path"] != "/tmp/x" {
		t.Errorf("start-block tool input dropped: %s", chunks[0].ToolUse.Input)
	}
}

func TestGenerateUpstreamError(t *testing.T) {
	f := &fakeServer{status: http.StatusUnauthorized}
	p := start(t, f)
	stream, err := p.Generate(context.Background(), provider.Request{
		Messages: []provider.Message{{Role: "user", Content: json.RawMessage(`"hi"`)}},
	})
	if err == nil {
		// Some SDK versions defer the error to the first stream read.
		if stream.Next() {
			t.Fatal("stream yielded a chunk from a 401 response")
		}
		err = stream.Err()
	}
	if err == nil {
		t.Fatal("401 upstream produced no error")
	}
}

// generateErr runs one turn and returns whichever error surfaced — the SDK may
// report an upstream failure from Generate or defer it to the first read.
func generateErr(t *testing.T, p provider.Provider) error {
	t.Helper()
	stream, err := p.Generate(context.Background(), provider.Request{
		Messages: []provider.Message{{Role: "user", Content: json.RawMessage(`"hi"`)}},
	})
	if err != nil {
		return err
	}
	defer stream.Close()
	for stream.Next() {
	}
	return stream.Err()
}

// A gateway that echoes the request's x-api-key into its own diagnostic body
// must not get the credential into the returned error: that error becomes a
// session.error event, which is append-only in Postgres and re-served to API
// clients on every read. The rest of the body must survive — it is what makes
// a misconfiguration diagnosable.
func TestGenerateUpstreamErrorNeverQuotesTheCredential(t *testing.T) {
	p := start(t, &fakeServer{status: http.StatusUnauthorized, echoKey: true})
	err := generateErr(t, p)
	if err == nil {
		t.Fatal("401 upstream produced no error")
	}
	if strings.Contains(err.Error(), testAPIKey) {
		t.Errorf("error quotes the credential back: %q", err)
	}
	if !strings.Contains(err.Error(), "rejected credential") {
		t.Errorf("redaction destroyed the diagnostic: %q", err)
	}
	var public interface{ SessionMessage() string }
	if !errors.As(err, &public) || public.SessionMessage() != "rejected credential [redacted]" {
		t.Error("session error did not retain the endpoint's redacted explanation")
	}
}

// The same leak arrives under HTTP 200 through a mid-stream error event. It
// surfaces from Err() after Next(), not from Generate, so a fix applied only
// where Generate returns would leave this path live.
func TestStreamErrorEventNeverQuotesTheCredential(t *testing.T) {
	p := start(t, &fakeServer{sse: []string{
		`{"type":"error","error":{"type":"overloaded_error","message":"key ` + testAPIKey + ` exhausted in pool llm-pool-7"}}`,
	}})
	err := generateErr(t, p)
	if err == nil {
		t.Fatal("an error event should fail the stream")
	}
	if strings.Contains(err.Error(), testAPIKey) {
		t.Errorf("stream error quotes the credential back: %q", err)
	}
	if !strings.Contains(err.Error(), "llm-pool-7") {
		t.Errorf("redaction destroyed the diagnostic: %q", err)
	}
}

// An operator can still identify a gateway account when inspecting an
// upstream error. Neither rendering of the password belongs in the diagnostic.
//
// The passwords are chosen for how they *render*, which is the whole
// difficulty: url.Parse stores a password decoded while String() re-encodes it,
// so a password made only of URL-safe characters is the one case where the two
// forms coincide — testing just that would pass while every password needing an
// escape leaked.
func TestErrorNeverQuotesBaseURLCredentials(t *testing.T) {
	passwords := []struct {
		name     string
		password string
	}{
		{"url-safe, renders unchanged", "pw-secret-456"},
		{"needs escaping, renders encoded", "p@ss-w0rd"},
		{"partly escaped, renders in a third form", "a/b+c=d"},
	}
	for _, tc := range passwords {
		f := &fakeServer{t: t, status: http.StatusInternalServerError}
		srv := httptest.NewServer(http.HandlerFunc(f.handler))
		u, err := url.Parse(srv.URL)
		if err != nil {
			t.Fatalf("%s: parse server URL: %v", tc.name, err)
		}
		u.User = url.UserPassword("gateway-user", tc.password)

		p, err := anthropic.New(provider.Config{
			Protocol: "anthropic",
			Model:    "upstream-model",
			BaseURL:  u.String(),
			APIKey:   testAPIKey,
		})
		if err != nil {
			t.Fatalf("%s: New: %v", tc.name, err)
		}
		err = generateErr(t, p)
		if err == nil {
			t.Fatalf("%s: 500 upstream produced no error", tc.name)
		}
		// Check both the URL-encoded password and its decoded value.
		if strings.Contains(err.Error(), tc.password) {
			t.Errorf("%s: error quotes the base_url credential back: %q", tc.name, err)
		}
		if encoded := strings.TrimPrefix(u.User.String(), "gateway-user:"); strings.Contains(err.Error(), encoded) {
			t.Errorf("%s: error quotes the encoded base_url credential back: %q", tc.name, err)
		}
		if !strings.Contains(err.Error(), "gateway-user") {
			t.Errorf("%s: redaction destroyed the diagnostic: %q", tc.name, err)
		}
		srv.Close()
	}
}

// net/http derives an Authorization: Basic header from base_url's userinfo
// whenever the request carries none — always here, since the Anthropic protocol
// authenticates with x-api-key. So an endpoint that echoes its auth header back
// quotes the credential base64-encoded, in none of the forms the URL renders.
func TestErrorNeverQuotesBaseURLCredentialsAsBasicAuth(t *testing.T) {
	const user, password = "gw-user", "pw-secret-999"
	f := &fakeServer{t: t, status: http.StatusUnauthorized, echoKey: true}
	srv := httptest.NewServer(http.HandlerFunc(f.handler))
	t.Cleanup(srv.Close)
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parse server URL: %v", err)
	}
	u.User = url.UserPassword(user, password)

	p, err := anthropic.New(provider.Config{
		Protocol: "anthropic",
		Model:    "upstream-model",
		BaseURL:  u.String(),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	err = generateErr(t, p)
	if err == nil {
		t.Fatal("401 upstream produced no error")
	}
	basic := base64.StdEncoding.EncodeToString([]byte(user + ":" + password))
	if !strings.Contains(f.gotHead.Get("Authorization"), basic) {
		t.Fatalf("precondition: request did not carry basic auth, got %q", f.gotHead.Get("Authorization"))
	}
	if strings.Contains(err.Error(), basic) {
		t.Errorf("error quotes the base64 credential back: %q", err)
	}
	if strings.Contains(err.Error(), password) {
		t.Errorf("error quotes the credential back: %q", err)
	}
}

func TestGenerateRejectsInvalidRequestJSON(t *testing.T) {
	// The passthrough still fails fast on structurally invalid JSON —
	// with the index in the error, before anything reaches the endpoint.
	p := start(t, &fakeServer{})

	_, err := p.Generate(context.Background(), provider.Request{
		Messages: []provider.Message{{Role: "user", Content: json.RawMessage(`{broken`)}},
	})
	if err == nil || !strings.Contains(err.Error(), "messages[0]") {
		t.Errorf("invalid message content error = %v, want messages[0] context", err)
	}

	_, err = p.Generate(context.Background(), provider.Request{
		Messages: []provider.Message{{Role: "user", Content: json.RawMessage(`"hi"`)}},
		Tools:    []json.RawMessage{json.RawMessage(`{"name":"ok","input_schema":{}}`), json.RawMessage(`{broken`)},
	})
	if err == nil || !strings.Contains(err.Error(), "tools[1]") {
		t.Errorf("invalid tool error = %v, want tools[1] context", err)
	}
}

func TestGenerateParallelToolUseInputsStayIntact(t *testing.T) {
	// Two tool_use blocks in one turn (parallel tool use): the first
	// emitted ToolUse.Input must survive the second block's accumulation —
	// the accumulator's backing array is reused between blocks.
	f := &fakeServer{sse: []string{
		`{"type":"message_start","message":{"id":"msg_5","type":"message","role":"assistant","model":"m","content":[],"stop_reason":null,"usage":{"input_tokens":5,"output_tokens":1,"cache_creation_input_tokens":0,"cache_read_input_tokens":0}}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_a","name":"bash","input":{}}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"command\":\"ls -la\"}"}}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"toolu_b","name":"bash","input":{}}}`,
		`{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"command\":\"pwd\"}"}}`,
		`{"type":"content_block_stop","index":1}`,
		`{"type":"message_delta","delta":{"stop_reason":"tool_use","stop_sequence":null},"usage":{"output_tokens":9}}`,
		`{"type":"message_stop"}`,
	}}
	p := start(t, f)
	stream, err := p.Generate(context.Background(), provider.Request{
		Messages: []provider.Message{{Role: "user", Content: json.RawMessage(`"go"`)}},
	})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	chunks := collect(t, stream) // full drain BEFORE inspecting inputs
	if len(chunks) != 3 {
		t.Fatalf("chunks = %+v", chunks)
	}
	if got := string(chunks[0].ToolUse.Input); got != `{"command":"ls -la"}` {
		t.Errorf("first tool input corrupted after drain: %s", got)
	}
	if got := string(chunks[1].ToolUse.Input); got != `{"command":"pwd"}` {
		t.Errorf("second tool input = %s", got)
	}
}

// A gateway can select its Messages version and supply a separate
// authorization header. SDK defaults must not compete with either choice.
func TestGenerateExplicitGatewayHeaders(t *testing.T) {
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "ambient-token")
	t.Setenv("ANTHROPIC_API_KEY", "ambient-key")
	f := &fakeServer{t: t, status: http.StatusBadRequest}
	srv := httptest.NewServer(http.HandlerFunc(f.handler))
	defer srv.Close()
	p, err := anthropic.New(provider.Config{
		Protocol: "anthropic", Model: "upstream-model", BaseURL: srv.URL, APIKey: testAPIKey,
		Headers: map[string]string{
			"anthropic-version": "2026-10-21",
			"authorization":     "Bearer route-token",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := generateErr(t, p); err == nil {
		t.Fatal("expected gateway error")
	}
	for k, want := range map[string]string{
		"Anthropic-Version": "2026-10-21", "Authorization": "Bearer route-token", "X-Api-Key": testAPIKey,
	} {
		if got := f.gotHead.Values(k); !reflect.DeepEqual(got, []string{want}) {
			t.Errorf("expected exactly one configured %s header", k)
		}
	}
}

// The platform owns trace propagation and redaction. SDK spans can replace
// the parent and export content or a credential echoed as error metadata.
func TestGenerateUsesOnlyPlatformTracing(t *testing.T) {
	t.Setenv("ANTHROPIC_OPEN_TELEMETRY", "true")
	t.Setenv("ANTHROPIC_OPEN_TELEMETRY_TRACES_CONTENT_MODE", "content")
	recorder := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	defer func() {
		if err := tp.Shutdown(context.Background()); err != nil {
			t.Errorf("shut down tracer provider: %v", err)
		}
	}()
	defer otel.SetTracerProvider(otel.GetTracerProvider())
	defer otel.SetTextMapPropagator(otel.GetTextMapPropagator())
	otel.SetTracerProvider(tp)
	otel.SetTextMapPropagator(propagation.TraceContext{})

	ctx, turn := tp.Tracer("platform").Start(t.Context(), "model_turn")
	defer turn.End()
	checkTraceParent := func(parent context.Context) {
		t.Helper()
		f := &fakeServer{sse: endTurn}
		req := provider.Request{System: "private instructions", Messages: []provider.Message{
			{Role: "user", Content: json.RawMessage(`"private input"`)},
		}}
		s, err := start(t, f).Generate(parent, req)
		if err != nil {
			t.Fatal(err)
		}
		defer closeStream(t, s)
		collect(t, s)
		if got, want := f.gotHead.Get("Traceparent"), provider.CallHeaders(parent, req)["traceparent"]; got != want {
			t.Errorf("traceparent = %q, want caller's %q", got, want)
		}
	}
	checkTraceParent(t.Context())
	checkTraceParent(ctx)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.Header.Get("X-Api-Key")
		if key != testAPIKey {
			t.Error("missing expected gateway credential to echo")
			return
		}
		w.Header().Set("Request-Id", key)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		body := fmt.Sprintf(`{"type":"error","error":{"type":%q,"message":%q}}`, key, key)
		if n, err := io.WriteString(w, body); err != nil || n != len(body) {
			t.Errorf("write gateway error: wrote %d of %d bytes: %v", n, len(body), err)
		}
	}))
	defer srv.Close()
	var public interface{ SessionMessage() string }
	err := generateErr(t, newAnthropicProvider(t, srv, 0))
	if !errors.As(err, &public) || public.SessionMessage() != "[redacted]" || strings.Contains(err.Error(), testAPIKey) {
		t.Fatal("expected redacted gateway failure")
	}
	if spans := recorder.Started(); len(spans) != 1 || spans[0].Name() != "model_turn" {
		t.Errorf("got %d spans, want only the platform turn", len(spans))
	}
}

// A base URL can carry a token in the username slot without a password.
// It must not be surfaced as a gateway identifier.
func TestErrorOmitsTokenOnlyUserinfo(t *testing.T) {
	const token = "private-gateway-token"
	for _, tc := range []struct {
		name string
		user *url.Userinfo
	}{
		{"no-password", url.User(token)},
		{"empty-password", url.UserPassword(token, "")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeServer{t: t, status: http.StatusBadRequest, echoKey: true}
			srv := httptest.NewServer(http.HandlerFunc(f.handler))
			defer srv.Close()
			u, err := url.Parse(srv.URL)
			if err != nil {
				t.Fatal(err)
			}
			u.User = tc.user
			p, err := anthropic.New(provider.Config{Protocol: "anthropic", Model: "upstream-model", BaseURL: u.String(), APIKey: testAPIKey})
			if err != nil {
				t.Fatal(err)
			}
			err = generateErr(t, p)
			basic := base64.StdEncoding.EncodeToString([]byte(token + ":"))
			if f.gotHead.Get("Authorization") != "Basic "+basic {
				t.Fatal("expected gateway Basic auth")
			}
			var public interface{ SessionMessage() string }
			if !errors.As(err, &public) {
				t.Fatal("missing public error")
			}
			for _, msg := range []string{err.Error(), public.SessionMessage()} {
				if strings.Contains(msg, token) || strings.Contains(msg, basic) {
					t.Error("gateway token exposed in error")
				}
			}
		})
	}
}

func TestGenerateNeverSendsAmbientCredentials(t *testing.T) {
	// The SDK autoloads ANTHROPIC_* env credentials by default; a provider
	// pointed at a third-party gateway must never forward the operator's
	// real Anthropic token.
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "ambient-secret-never-send")
	t.Setenv("ANTHROPIC_API_KEY", "ambient-key-never-send")

	f := &fakeServer{sse: []string{
		`{"type":"message_start","message":{"id":"msg_6","type":"message","role":"assistant","model":"m","content":[],"stop_reason":null,"usage":{"input_tokens":1,"output_tokens":1,"cache_creation_input_tokens":0,"cache_read_input_tokens":0}}}`,
		`{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":1}}`,
		`{"type":"message_stop"}`,
	}}
	p := start(t, f)
	stream, err := p.Generate(context.Background(), provider.Request{
		Messages: []provider.Message{{Role: "user", Content: json.RawMessage(`"hi"`)}},
	})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	collect(t, stream)

	if got := f.gotHead.Get("authorization"); got != "" {
		t.Errorf("ambient bearer token leaked to the endpoint: %q", got)
	}
	if got := f.gotHead.Get("x-api-key"); got != "test-key-123" {
		t.Errorf("x-api-key = %q, want only the configured key", got)
	}
}

func TestGenerateMalformedStreams(t *testing.T) {
	base := `{"type":"message_start","message":{"id":"msg_7","type":"message","role":"assistant","model":"m","content":[],"stop_reason":null,"usage":{"input_tokens":1,"output_tokens":1,"cache_creation_input_tokens":0,"cache_read_input_tokens":0}}}`
	cases := []struct {
		name string
		sse  []string
	}{
		{"overlapping tool blocks", []string{base,
			`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_a","name":"bash","input":{}}}`,
			`{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"toolu_b","name":"bash","input":{}}}`,
		}},
		{"tool block never closed", []string{base,
			`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_a","name":"bash","input":{}}}`,
			`{"type":"message_delta","delta":{"stop_reason":"tool_use","stop_sequence":null},"usage":{"output_tokens":2}}`,
			`{"type":"message_stop"}`,
		}},
		{"missing message_delta", []string{base,
			`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hi"}}`,
			`{"type":"content_block_stop","index":0}`,
			`{"type":"message_stop"}`,
		}},
	}
	for _, tc := range cases {
		f := &fakeServer{sse: tc.sse}
		p := start(t, f)
		stream, err := p.Generate(context.Background(), provider.Request{
			Messages: []provider.Message{{Role: "user", Content: json.RawMessage(`"go"`)}},
		})
		if err != nil {
			t.Fatalf("%s: Generate: %v", tc.name, err)
		}
		var sawDone bool
		for stream.Next() {
			if stream.Chunk().Kind == provider.KindDone {
				sawDone = true
			}
		}
		if sawDone || stream.Err() == nil {
			t.Errorf("%s: done=%v err=%v — malformed streams must fail loudly", tc.name, sawDone, stream.Err())
		}
	}
}

func TestGenerateUsageSurvivesSparseDeltas(t *testing.T) {
	// A second message_delta without a usage object must not zero the
	// counters an earlier frame reported.
	f := &fakeServer{sse: []string{
		`{"type":"message_start","message":{"id":"msg_8","type":"message","role":"assistant","model":"m","content":[],"stop_reason":null,"usage":{"input_tokens":11,"output_tokens":1,"cache_creation_input_tokens":0,"cache_read_input_tokens":0}}}`,
		`{"type":"message_delta","delta":{"stop_reason":null,"stop_sequence":null},"usage":{"output_tokens":42,"cache_read_input_tokens":9}}`,
		`{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{}}`,
		`{"type":"message_stop"}`,
	}}
	p := start(t, f)
	stream, err := p.Generate(context.Background(), provider.Request{
		Messages: []provider.Message{{Role: "user", Content: json.RawMessage(`"hi"`)}},
	})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	chunks := collect(t, stream)
	done := chunks[len(chunks)-1]
	if done.Kind != provider.KindDone || done.StopReason != "end_turn" {
		t.Fatalf("done = %+v", done)
	}
	if done.Usage.OutputTokens != 42 || done.Usage.CacheReadInputTokens != 9 || done.Usage.InputTokens != 11 {
		t.Errorf("usage zeroed by sparse delta: %+v", done.Usage)
	}
}

func TestGenerateKeepsOutputTokensReportedOnlyOnMessageStart(t *testing.T) {
	// The official Messages API puts a partial output count on message_start
	// and supersedes it from message_delta, but design principle 4 obliges
	// this adapter to work against any endpoint speaking Messages. A gateway
	// that reports its whole reading up front and then closes with a
	// stop-reason-only message_delta must keep its output count: dropping it
	// reports a real reading as zero, not as no reading (#128).
	f := &fakeServer{sse: []string{
		`{"type":"message_start","message":{"id":"msg_10","type":"message","role":"assistant","model":"m","content":[],"stop_reason":null,"usage":{"input_tokens":31,"output_tokens":64,"cache_creation_input_tokens":2,"cache_read_input_tokens":3}}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hi"}}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null}}`,
		`{"type":"message_stop"}`,
	}}
	p := start(t, f)
	stream, err := p.Generate(context.Background(), provider.Request{
		Messages: []provider.Message{{Role: "user", Content: json.RawMessage(`"hi"`)}},
	})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	chunks := collect(t, stream)
	done := chunks[len(chunks)-1]
	if done.Kind != provider.KindDone || done.StopReason != "end_turn" {
		t.Fatalf("done = %+v", done)
	}
	if done.Usage == nil {
		t.Fatal("done carried no usage, but message_start reported one")
	}
	u := done.Usage
	if u.InputTokens != 31 || u.OutputTokens != 64 || u.CacheCreationInputTokens != 2 || u.CacheReadInputTokens != 3 {
		t.Errorf("usage = %+v, want the whole message_start reading carried through (in 31 / out 64 / create 2 / read 3)", *u)
	}
}

func TestGenerateStartBlockInputPreservesBigIntegers(t *testing.T) {
	// The start-block seed passes through as raw bytes: re-encoding a
	// decoded value would round 9007199254740993 through float64.
	f := &fakeServer{sse: []string{
		`{"type":"message_start","message":{"id":"msg_9","type":"message","role":"assistant","model":"m","content":[],"stop_reason":null,"usage":{"input_tokens":1,"output_tokens":1,"cache_creation_input_tokens":0,"cache_read_input_tokens":0}}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_c","name":"close_issue","input":{"issue_id":9007199254740993}}}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"message_delta","delta":{"stop_reason":"tool_use","stop_sequence":null},"usage":{"output_tokens":2}}`,
		`{"type":"message_stop"}`,
	}}
	p := start(t, f)
	stream, err := p.Generate(context.Background(), provider.Request{
		Messages: []provider.Message{{Role: "user", Content: json.RawMessage(`"close it"`)}},
	})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	chunks := collect(t, stream)
	if !strings.Contains(string(chunks[0].ToolUse.Input), "9007199254740993") {
		t.Errorf("big integer mangled in seed passthrough: %s", chunks[0].ToolUse.Input)
	}
}

func TestGenerateTruncatedStream(t *testing.T) {
	// A stream that drains without message_stop is a truncated turn and
	// must surface as an error, never as a quiet success.
	f := &fakeServer{sse: []string{
		`{"type":"message_start","message":{"id":"msg_4","type":"message","role":"assistant","model":"m","content":[],"stop_reason":null,"usage":{"input_tokens":5,"output_tokens":1,"cache_creation_input_tokens":0,"cache_read_input_tokens":0}}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"cut o"}}`,
	}}
	p := start(t, f)
	stream, err := p.Generate(context.Background(), provider.Request{
		Messages: []provider.Message{{Role: "user", Content: json.RawMessage(`"hi"`)}},
	})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	var sawDone bool
	for stream.Next() {
		if stream.Chunk().Kind == provider.KindDone {
			sawDone = true
		}
	}
	if sawDone {
		t.Error("truncated stream produced a done chunk")
	}
	if stream.Err() == nil {
		t.Error("truncated stream must surface an error")
	}
}

// openToolHead is a stream that opens a tool block and sends part of its input:
// what an endpoint has sent when its output cap cuts the call off.
var openToolHead = []string{
	`{"type":"message_start","message":{"id":"msg_5","type":"message","role":"assistant","model":"m","content":[],"stop_reason":null,"usage":{"input_tokens":5,"output_tokens":1}}}`,
	`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_1","name":"create_agent","input":{}}}`,
	`{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"agent_name\":\"dre"}}`,
}

// An endpoint that stops at its output cap mid-input can skip the cut block's
// content_block_stop (#951). Under a stop reason that says the turn was cut
// off, message_stop ends the block as surely, so the block is emitted as it
// stands, ahead of the done chunk, and the brain reads its unfinished input as
// a cut one.
func TestGenerateEndsAToolBlockOpenAtMessageStop(t *testing.T) {
	for _, reason := range []string{"max_tokens", "model_context_window_exceeded"} {
		t.Run(reason, func(t *testing.T) {
			p := start(t, &fakeServer{sse: append(append([]string(nil), openToolHead...),
				`{"type":"message_delta","delta":{"stop_reason":"`+reason+`","stop_sequence":null},"usage":{"output_tokens":8192}}`,
				`{"type":"message_stop"}`,
			)})
			stream, err := p.Generate(context.Background(), provider.Request{
				Messages: []provider.Message{{Role: "user", Content: json.RawMessage(`"spawn them"`)}},
			})
			if err != nil {
				t.Fatalf("Generate: %v", err)
			}
			got := collect(t, stream)
			if len(got) != 2 || got[0].Kind != provider.KindToolUse || got[1].Kind != provider.KindDone {
				t.Fatalf("chunks = %+v, want the tool block, then done", got)
			}
			if tu := got[0].ToolUse; got[0].Index != 0 || tu.ID != "toolu_1" || tu.Name != "create_agent" ||
				string(tu.Input) != `{"agent_name":"dre` {
				t.Errorf("tool chunk = index %d, %+v, want block 0 with its input as sent", got[0].Index, tu)
			}
			if d := got[1]; d.StopReason != reason || d.Usage == nil || d.Usage.OutputTokens != 8192 {
				t.Errorf("done chunk = %+v, want %s with 8192 output tokens", d, reason)
			}
		})
	}
}

// Blocks may interleave: the SDK accumulates deltas and stops by index
// (messageutil.go checkContentBlockIndex). A tool block is emitted when it
// closes, after the text that streamed beside it, so the brain reads what came
// after the call as what the model generated after its block closed (#951).
func TestGenerateInterleavedBlocks(t *testing.T) {
	head := []string{
		`{"type":"message_start","message":{"id":"msg_6","type":"message","role":"assistant","model":"m","content":[],"stop_reason":null,"usage":{"input_tokens":5,"output_tokens":1}}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Hello"}}`,
		`{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"toolu_id","name":"get_weather","input":{}}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":" world"}}`,
		`{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"city\": "}}`,
	}
	for name, tc := range map[string]struct {
		tail  []string
		input string
		stop  string
	}{
		// The SDK's own interleaved fixture, ended with a stop reason.
		"whole": {
			[]string{
				`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"!"}}`,
				`{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"\"Los Angeles\"}"}}`,
				`{"type":"content_block_stop","index":0}`,
				`{"type":"content_block_stop","index":1}`,
				`{"type":"message_delta","delta":{"stop_reason":"tool_use","stop_sequence":null},"usage":{"output_tokens":30}}`,
				`{"type":"message_stop"}`,
			},
			`{"city": "Los Angeles"}`, "tool_use",
		},
		"cut with the text": {
			[]string{
				`{"type":"message_delta","delta":{"stop_reason":"max_tokens","stop_sequence":null},"usage":{"output_tokens":8192}}`,
				`{"type":"message_stop"}`,
			},
			`{"city": `, "max_tokens",
		},
	} {
		t.Run(name, func(t *testing.T) {
			p := start(t, &fakeServer{sse: append(append([]string(nil), head...), tc.tail...)})
			stream, err := p.Generate(context.Background(), provider.Request{
				Messages: []provider.Message{{Role: "user", Content: json.RawMessage(`"weather?"`)}},
			})
			if err != nil {
				t.Fatalf("Generate: %v", err)
			}
			got := collect(t, stream)
			n := len(got)
			if n < 3 || got[n-2].Kind != provider.KindToolUse || got[n-1].Kind != provider.KindDone {
				t.Fatalf("chunks = %+v, want the text, then the tool block, then done", got)
			}
			var text string
			for _, c := range got[:n-2] {
				if c.Kind != provider.KindTextDelta || c.Index != 0 {
					t.Fatalf("chunk %+v before the tool block, want text of block 0", c)
				}
				text += c.Text
			}
			if want := map[bool]string{true: "Hello world!", false: "Hello world"}[tc.stop == "tool_use"]; text != want {
				t.Errorf("text = %q, want %q", text, want)
			}
			if tu := got[n-2].ToolUse; got[n-2].Index != 1 || string(tu.Input) != tc.input {
				t.Errorf("tool chunk = index %d, %+v, want block 1 with input %s", got[n-2].Index, tu, tc.input)
			}
			if got[n-1].StopReason != tc.stop {
				t.Errorf("stop = %q, want %q", got[n-1].StopReason, tc.stop)
			}
		})
	}
}

// A block may also begin inside an open tool block. Its text goes out as it
// streams; the tool block, still open at a cut-off message_stop, goes out after
// it, so the brain answers the call as one the cap cut (#951).
func TestGenerateABlockBegunInsideAnOpenToolBlock(t *testing.T) {
	p := start(t, &fakeServer{sse: append(append([]string(nil), openToolHead...),
		`{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`,
		`{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"beside it"}}`,
		`{"type":"message_delta","delta":{"stop_reason":"max_tokens","stop_sequence":null},"usage":{"output_tokens":8192}}`,
		`{"type":"message_stop"}`,
	)})
	stream, err := p.Generate(context.Background(), provider.Request{
		Messages: []provider.Message{{Role: "user", Content: json.RawMessage(`"spawn them"`)}},
	})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	got := collect(t, stream)
	if len(got) != 3 || got[0].Kind != provider.KindTextDelta || got[0].Text != "beside it" ||
		got[1].Kind != provider.KindToolUse || string(got[1].ToolUse.Input) != `{"agent_name":"dre` ||
		got[2].Kind != provider.KindDone || got[2].StopReason != "max_tokens" {
		t.Fatalf("chunks = %+v, want the text, then the open tool block as it stands, then done", got)
	}
}

// A stream that ends with a tool block open, and without what message_stop
// would have settled, fails. The error says how far the stream got: the stop
// reason and the output count, when message_delta sent them (#951).
func TestGenerateOpenToolBlockNamesHowTheStreamEnded(t *testing.T) {
	for name, tc := range map[string]struct {
		tail []string
		want []string
	}{
		"without message_delta": {
			[]string{`{"type":"message_stop"}`},
			[]string{"message_stop with tool_use block 0 still open (no stop reason)"},
		},
		// No cut explains a block left open under any other stop reason.
		"stopped for tool_use": {
			[]string{
				`{"type":"message_delta","delta":{"stop_reason":"tool_use","stop_sequence":null},"usage":{"output_tokens":50}}`,
				`{"type":"message_stop"}`,
			},
			[]string{"message_stop with tool_use block 0 still open (stop_reason tool_use, 50 output tokens)"},
		},
		"stopped at end_turn": {
			[]string{
				`{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":50}}`,
				`{"type":"message_stop"}`,
			},
			[]string{"message_stop with tool_use block 0 still open (stop_reason end_turn, 50 output tokens)"},
		},
		// A stream that drops before message_stop says how far it got,
		// whether it ends cleanly or on an error.
		"without message_stop": {
			[]string{`{"type":"message_delta","delta":{"stop_reason":"max_tokens","stop_sequence":null},"usage":{"output_tokens":8192}}`},
			[]string{"model stream ended before message_stop (stop_reason max_tokens, 8192 output tokens)"},
		},
		"error after message_delta": {
			[]string{
				`{"type":"message_delta","delta":{"stop_reason":"max_tokens","stop_sequence":null},"usage":{"output_tokens":8192}}`,
				`{"type":"error","error":{"type":"api_error","message":"connection reset upstream"}}`,
			},
			[]string{"connection reset upstream", " (stop_reason max_tokens, 8192 output tokens)"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			p := start(t, &fakeServer{sse: append(append([]string(nil), openToolHead...), tc.tail...)})
			stream, err := p.Generate(context.Background(), provider.Request{
				Messages: []provider.Message{{Role: "user", Content: json.RawMessage(`"spawn them"`)}},
			})
			if err != nil {
				t.Fatalf("Generate: %v", err)
			}
			for stream.Next() {
				if stream.Chunk().Kind == provider.KindDone {
					t.Error("a stream with an open tool block produced a done chunk")
				}
			}
			err = stream.Err()
			if err == nil {
				t.Fatal("the stream ended without an error")
			}
			for _, want := range tc.want {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("stream error = %v, want it to contain %q", err, want)
				}
			}
		})
	}
}

// An endpoint that reports no usage at all must be distinguishable from one
// that reports zeroes: the done chunk carries no usage rather than a zeroed
// one, so the token metric records nothing instead of a free turn (#90).
func TestGenerateReportsNoUsageWhenTheEndpointSentNone(t *testing.T) {
	f := &fakeServer{sse: []string{
		`{"type":"message_start","message":{"id":"msg_9","type":"message","role":"assistant","model":"m","content":[],"stop_reason":null}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hi"}}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null}}`,
		`{"type":"message_stop"}`,
	}}
	p := start(t, f)
	stream, err := p.Generate(context.Background(), provider.Request{
		Messages: []provider.Message{{Role: "user", Content: json.RawMessage(`"hi"`)}},
	})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	chunks := collect(t, stream)
	done := chunks[len(chunks)-1]
	if done.Kind != provider.KindDone || done.StopReason != "end_turn" {
		t.Fatalf("done = %+v", done)
	}
	if done.Usage != nil {
		t.Errorf("usage = %+v, want nil: the endpoint reported none", done.Usage)
	}
}

// A usage object that is present but empty is still a report — the endpoint
// spoke, and the zeroes are its answer. Only silence yields nil.
func TestGenerateReportsAnEmptyUsageObjectAsAReading(t *testing.T) {
	f := &fakeServer{sse: []string{
		`{"type":"message_start","message":{"id":"msg_10","type":"message","role":"assistant","model":"m","content":[],"stop_reason":null,"usage":{}}}`,
		`{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null}}`,
		`{"type":"message_stop"}`,
	}}
	p := start(t, f)
	stream, err := p.Generate(context.Background(), provider.Request{
		Messages: []provider.Message{{Role: "user", Content: json.RawMessage(`"hi"`)}},
	})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	chunks := collect(t, stream)
	done := chunks[len(chunks)-1]
	if done.Usage == nil {
		t.Fatal("usage = nil, want a zeroed reading: the endpoint sent a usage object")
	}
	if done.Usage.InputTokens != 0 || done.Usage.OutputTokens != 0 {
		t.Errorf("usage = %+v, want zeroes", done.Usage)
	}
}

// Usage reported only on message_delta is still a reading: an endpoint may
// omit it from message_start and send the totals at the end. This is the case
// that exercises the delta-side presence check on its own.
func TestGenerateAcceptsUsageReportedOnlyOnTheDelta(t *testing.T) {
	f := &fakeServer{sse: []string{
		`{"type":"message_start","message":{"id":"msg_12","type":"message","role":"assistant","model":"m","content":[],"stop_reason":null}}`,
		`{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"input_tokens":13,"output_tokens":5}}`,
		`{"type":"message_stop"}`,
	}}
	p := start(t, f)
	stream, err := p.Generate(context.Background(), provider.Request{
		Messages: []provider.Message{{Role: "user", Content: json.RawMessage(`"hi"`)}},
	})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	chunks := collect(t, stream)
	done := chunks[len(chunks)-1]
	if done.Usage == nil {
		t.Fatal("usage = nil, want a reading: message_delta carried one")
	}
	if done.Usage.InputTokens != 13 || done.Usage.OutputTokens != 5 {
		t.Errorf("usage = %+v, want input=13 output=5", done.Usage)
	}
}

// A usage field that is not an object is not a reading. The SDK decoder marks
// any present, parseable field valid whatever its JSON kind, so without a kind
// check these would each land as a zeroed reading — the same false zero as #90
// itself, reached by a different malformed endpoint.
func TestGenerateRejectsAUsageFieldThatIsNotAnObject(t *testing.T) {
	for _, tc := range []struct{ name, usage string }{
		{"string", `"bad"`},
		{"array", `[]`},
		{"number", `0`},
		{"null", `null`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeServer{sse: []string{
				`{"type":"message_start","message":{"id":"msg_11","type":"message","role":"assistant","model":"m","content":[],"stop_reason":null,"usage":` + tc.usage + `}}`,
				`{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":` + tc.usage + `}`,
				`{"type":"message_stop"}`,
			}}
			p := start(t, f)
			stream, err := p.Generate(context.Background(), provider.Request{
				Messages: []provider.Message{{Role: "user", Content: json.RawMessage(`"hi"`)}},
			})
			if err != nil {
				t.Fatalf("Generate: %v", err)
			}
			chunks := collect(t, stream)
			done := chunks[len(chunks)-1]
			if done.Usage != nil {
				t.Errorf("usage = %+v, want nil: %s is not a usage object", done.Usage, tc.usage)
			}
		})
	}
}

func TestConfigValidation(t *testing.T) {
	if _, err := anthropic.New(provider.Config{Model: "m"}); err == nil {
		t.Error("missing base_url should error — no silent api.anthropic.com fallback")
	}
	if _, err := anthropic.New(provider.Config{BaseURL: "http://x"}); err == nil {
		t.Error("missing model should error")
	}
}

// The route config's max_tokens is the default output cap for this endpoint:
// applied when the request sets none, overridden by a request that does.
func TestGenerateConfigMaxTokens(t *testing.T) {
	for _, tc := range []struct {
		name string
		req  int64
		want float64
	}{
		{"request unset takes the config cap", 0, 4096},
		{"request wins over the config cap", 512, 512},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeServer{t: t, sse: []string{
				`{"type":"message_start","message":{"id":"msg_11","type":"message","role":"assistant","model":"m","content":[],"stop_reason":null,"usage":{"input_tokens":3}}}`,
				`{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":2}}`,
				`{"type":"message_stop"}`,
			}}
			srv := httptest.NewServer(http.HandlerFunc(f.handler))
			t.Cleanup(srv.Close)
			p, err := anthropic.New(provider.Config{
				Protocol:  "anthropic",
				Model:     "upstream-model",
				BaseURL:   srv.URL,
				APIKey:    testAPIKey,
				MaxTokens: 4096,
			})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			stream, err := p.Generate(context.Background(), provider.Request{
				Messages:  []provider.Message{{Role: "user", Content: json.RawMessage(`"hi"`)}},
				MaxTokens: tc.req,
			})
			if err != nil {
				t.Fatalf("Generate: %v", err)
			}
			collect(t, stream)
			if got := f.gotBody["max_tokens"]; got != tc.want {
				t.Errorf("max_tokens = %v, want %v", got, tc.want)
			}
		})
	}
}
