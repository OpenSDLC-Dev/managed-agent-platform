package mcp_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/mcp"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"go.opentelemetry.io/otel/trace"
)

// serveTool starts a server with one real SDK-hosted tool named "echo", whose
// handler is the test's. Its schema declares a required "q" so a call that
// reaches the server is one the server itself agreed to run.
func serveTool(t *testing.T, handle sdk.ToolHandler) string {
	t.Helper()
	server := sdk.NewServer(&sdk.Implementation{Name: "call-server", Version: "1"}, nil)
	server.AddTool(tool("echo", "echoes its input", "q"), handle)
	handler := sdk.NewStreamableHTTPHandler(func(*http.Request) *sdk.Server { return server }, nil)
	ts := httptest.NewServer(handler)
	t.Cleanup(ts.Close)
	return ts.URL
}

// serveToolCall starts a server whose handshake is a real SDK server's but
// whose tools/call result is written by hand, and records the params of the
// last call it answered.
//
// The suite runs against SDK servers wherever it can, for the reason serveMCP
// gives; this is the same deliberate exception serveToolsList is. What these
// tests are about is what a server that is not this SDK can put in a result —
// an input-required answer, a structured-only answer, a block type a tool
// result has no business carrying — and an SDK server produces none of it.
func serveToolCall(t *testing.T, result func(params json.RawMessage) map[string]any) (url string, seen *atomic.Pointer[json.RawMessage]) {
	t.Helper()
	url, seen, _ = serveToolCallWithHeaders(t, result)
	return url, seen
}

// serveToolCallWithHeaders is serveToolCall plus the traceparent header of every
// request the fixture saw, keyed by JSON-RPC method — the handshake's included,
// which is the half no `_meta` can speak for.
func serveToolCallWithHeaders(t *testing.T, result func(params json.RawMessage) map[string]any) (
	url string, seen *atomic.Pointer[json.RawMessage], headers func() map[string]string) {
	t.Helper()
	return serveCallReply(t, func(w http.ResponseWriter, id, params json.RawMessage) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0",
			"id":      id,
			"result":  result(params),
		})
	})
}

func serveCallReply(t *testing.T, reply func(http.ResponseWriter, json.RawMessage, json.RawMessage)) (
	url string, seen *atomic.Pointer[json.RawMessage], headers func() map[string]string) {
	t.Helper()
	seen = &atomic.Pointer[json.RawMessage]{}
	var mu sync.Mutex
	seenHeaders := map[string]string{}
	inner := sdk.NewStreamableHTTPHandler(func(*http.Request) *sdk.Server {
		return sdk.NewServer(&sdk.Implementation{Name: "raw-call-server", Version: "1"}, nil)
	}, nil)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "read", http.StatusInternalServerError)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if json.Unmarshal(body, &req) != nil || req.Method != "tools/call" {
			if req.Method != "" {
				mu.Lock()
				seenHeaders[req.Method] = r.Header.Get("traceparent")
				mu.Unlock()
			}
			inner.ServeHTTP(w, r)
			return
		}
		params := req.Params
		mu.Lock()
		seenHeaders[req.Method] = r.Header.Get("traceparent")
		mu.Unlock()
		seen.Store(&params)
		reply(w, req.ID, params)
	}))
	t.Cleanup(ts.Close)
	return ts.URL, seen, func() map[string]string {
		mu.Lock()
		defer mu.Unlock()
		out := make(map[string]string, len(seenHeaders))
		for k, v := range seenHeaders {
			out[k] = v
		}
		return out
	}
}

func connect(t *testing.T, url string) *mcp.Conn {
	t.Helper()
	conn, err := mcp.Connect(context.Background(), mcp.Config{URL: url, HTTPClient: loopbackClient()})
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// TestCallToolCarriesEveryBlockKindAToolResultAdmits pins the translation from
// the SDK's content interface to this package's flat block. All five types the
// protocol admits in a tool result are here, including both embedded-resource
// shapes, because each fills a different subset of the struct and a converter
// that dropped one field would still pass a test carrying only text.
func TestCallToolCarriesEveryBlockKindAToolResultAdmits(t *testing.T) {
	t.Parallel()
	url := serveTool(t, func(context.Context, *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
		return &sdk.CallToolResult{Content: []sdk.Content{
			&sdk.TextContent{Text: "the answer"},
			&sdk.ImageContent{Data: []byte{0x89, 'P', 'N', 'G'}, MIMEType: "image/png"},
			&sdk.AudioContent{Data: []byte{'R', 'I', 'F', 'F'}, MIMEType: "audio/wav"},
			&sdk.EmbeddedResource{Resource: &sdk.ResourceContents{
				URI: "file:///notes.txt", MIMEType: "text/plain", Text: "a text resource",
			}},
			&sdk.EmbeddedResource{Resource: &sdk.ResourceContents{
				URI: "file:///blob.bin", MIMEType: "application/octet-stream", Blob: []byte{0x00, 0xff},
			}},
			&sdk.ResourceLink{URI: "https://example.test/doc", MIMEType: "text/html"},
		}}, nil
	})

	res, err := connect(t, url).CallTool(context.Background(), "echo", json.RawMessage(`{"q":"x"}`))
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	if res.IsError {
		t.Error("IsError set on a result the server did not mark as one")
	}
	want := []mcp.Content{
		{Type: "text", Text: "the answer"},
		{Type: "image", Data: []byte{0x89, 'P', 'N', 'G'}, MIMEType: "image/png"},
		{Type: "audio", Data: []byte{'R', 'I', 'F', 'F'}, MIMEType: "audio/wav"},
		{Type: "resource", URI: "file:///notes.txt", MIMEType: "text/plain", Text: "a text resource"},
		{Type: "resource", URI: "file:///blob.bin", MIMEType: "application/octet-stream", Data: []byte{0x00, 0xff}},
		{Type: "resource_link", URI: "https://example.test/doc", MIMEType: "text/html"},
	}
	if len(res.Content) != len(want) {
		t.Fatalf("content = %+v, want %d blocks", res.Content, len(want))
	}
	for i, w := range want {
		if got := res.Content[i]; got.Type != w.Type || got.Text != w.Text ||
			got.MIMEType != w.MIMEType || got.URI != w.URI || !bytes.Equal(got.Data, w.Data) {
			t.Errorf("block %d = %+v, want %+v", i, got, w)
		}
	}
}

// TestCallToolReportsAFailedToolAsAResultNotAnError pins the line MCP draws and
// this package keeps: a tool that ran and failed is the model's to read and
// retry, so it comes back as a result with IsError, never as a Go error. The
// error text rides the content, which is where the model can see it.
func TestCallToolReportsAFailedToolAsAResultNotAnError(t *testing.T) {
	t.Parallel()
	url := serveTool(t, func(context.Context, *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
		return &sdk.CallToolResult{
			IsError: true,
			Content: []sdk.Content{&sdk.TextContent{Text: "the repository does not exist"}},
		}, nil
	})

	res, err := connect(t, url).CallTool(context.Background(), "echo", json.RawMessage(`{"q":"x"}`))
	if err != nil {
		t.Fatalf("CallTool turned a failed tool into a transport failure: %v", err)
	}
	if !res.IsError {
		t.Error("IsError not set on a result the server marked as an error")
	}
	if len(res.Content) != 1 || res.Content[0].Text != "the repository does not exist" {
		t.Errorf("content = %+v, want the tool's error text", res.Content)
	}
}

// TestCallToolReportsAProtocolFailureAsAnError is the other half of that line.
// A tool the server does not have is not a tool that failed — nothing ran — so
// the server answers with a JSON-RPC error and the platform, not the model, is
// the one told.
func TestCallToolReportsAProtocolFailureAsAnError(t *testing.T) {
	t.Parallel()
	url := serveTool(t, func(context.Context, *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
		return &sdk.CallToolResult{}, nil
	})

	res, err := connect(t, url).CallTool(context.Background(), "no_such_tool", json.RawMessage(`{"q":"x"}`))
	if err == nil {
		t.Fatalf("CallTool reported success for a tool the server does not offer: %+v", res)
	}
	if !strings.Contains(err.Error(), "no_such_tool") {
		t.Errorf("error %q does not name the tool", err)
	}
	// And it is marked as the server's own answer. A caller that reports
	// unreachable servers — the work driver does, as mcp_connection_failed_error
	// — cannot tell this from a dead endpoint by reading the message, and would
	// otherwise tell an operator to heal a connection that worked.
	if !errors.Is(err, mcp.ErrServerAnswered) {
		t.Errorf("error %q is not marked ErrServerAnswered; the connection was fine", err)
	}
}

// TestCallToolLeavesATransportFailureUnmarked is that mark's other side: a
// server that cannot be reached at all must NOT look like one that answered, or
// the distinction buys nothing.
func TestCallToolLeavesATransportFailureUnmarked(t *testing.T) {
	t.Parallel()
	url := serveTool(t, func(context.Context, *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
		return &sdk.CallToolResult{}, nil
	})
	conn := connect(t, url)
	// Cancelled before the call: the request never reaches a server, which is
	// the shape of every transport failure this driver reports.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := conn.CallTool(ctx, "echo", json.RawMessage(`{}`))
	if err == nil {
		t.Fatal("CallTool reported success on a cancelled context")
	}
	if errors.Is(err, mcp.ErrServerAnswered) {
		t.Errorf("error %q is marked as the server's answer; nothing reached a server", err)
	}
}

// TestCallToolSendsTheModelsArgumentBytesUnaltered pins that the arguments
// reach the server as written. A map round trip would sort the keys and render
// 1e3 as 1000 — both legal JSON and neither what the model sent.
func TestCallToolSendsTheModelsArgumentBytesUnaltered(t *testing.T) {
	t.Parallel()
	url, seen := serveToolCall(t, func(json.RawMessage) map[string]any {
		return map[string]any{"content": []any{}}
	})

	const args = `{"zebra":1e3,"alpha":"a"}`
	if _, err := connect(t, url).CallTool(context.Background(), "echo", json.RawMessage(args)); err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	params := seen.Load()
	if params == nil {
		t.Fatal("the server was never asked to run the tool")
	}
	var got struct {
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(*params, &got); err != nil {
		t.Fatalf("params %s: %v", *params, err)
	}
	if string(got.Arguments) != args {
		t.Errorf("arguments on the wire = %s, want %s", got.Arguments, args)
	}
}

// TestCallToolIsBoundedAgainstAServerThatKeepsAskingForInput pins what a
// multi round-trip answer costs and how it ends (MCP 2026-07-28, SEP-2322).
//
// A server may answer `resultType: "input_required"` rather than run the tool,
// asking for input to be supplied and the call retried. The go-sdk answers
// those requests in its own client middleware and re-sends the call (checked
// against go-sdk v1.7.0 — mcp/mrtr.go clientMultiRoundTripMiddleware), so a
// server that never stops asking is a loop the caller cannot see — and the two
// things worth pinning are that it terminates, and that it terminates as a
// failure. An empty answer instead would reach the model as a tool that
// returned nothing, with nothing to say why.
//
// The request is a `roots/list`, one of the three methods the SDK decodes (with
// `elicitation/create` and `sampling/createMessage`); it refuses any other while
// decoding, which is a fine outcome but a different one, and a fixture built on
// an invented method would be testing that refusal instead of this bound.
func TestCallToolIsBoundedAgainstAServerThatKeepsAskingForInput(t *testing.T) {
	t.Parallel()
	asked := &atomic.Int32{}
	url, _ := serveToolCall(t, func(json.RawMessage) map[string]any {
		asked.Add(1)
		return map[string]any{
			"content":    []any{},
			"resultType": "input_required",
			"inputRequests": map[string]any{
				"r1": map[string]any{"method": "roots/list", "params": map[string]any{}},
			},
			"requestState": "opaque",
		}
	})

	res, err := connect(t, url).CallTool(context.Background(), "echo", json.RawMessage(`{"q":"x"}`))
	if err == nil {
		t.Fatalf("CallTool read an input-required answer as a completed call: %+v", res)
	}
	// The bound is the SDK's (maxMultiRoundTripRetries, 10). Asserting a
	// ceiling rather than the number keeps this a test of "it stops" — but a
	// ceiling alone would also pass if the call never retried at all, so the
	// floor is here too.
	if got := asked.Load(); got < 2 || got > 10 {
		t.Errorf("the server was asked %d times, want a bounded retry between 2 and 10", got)
	}
}

// TestCallToolFallsBackToTheStructuredAnswer covers the server that takes the
// spec at its word: structuredContent is what a tool with an outputSchema
// returns, and duplicating it as text is only a SHOULD. Without the fallback the
// model receives a result with no content at all.
func TestCallToolFallsBackToTheStructuredAnswer(t *testing.T) {
	t.Parallel()
	url, _ := serveToolCall(t, func(json.RawMessage) map[string]any {
		return map[string]any{
			"content":           []any{},
			"structuredContent": map[string]any{"stars": 42},
		}
	})

	res, err := connect(t, url).CallTool(context.Background(), "echo", json.RawMessage(`{"q":"x"}`))
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	if len(res.Content) != 1 || res.Content[0].Type != "text" || res.Content[0].Text != `{"stars":42}` {
		t.Errorf("content = %+v, want the structured answer as one text block", res.Content)
	}
}

// TestCallToolKeepsTheServersOwnTextOverTheStructuredAnswer is the other side of
// that fallback: a server that follows the recommendation sends both, and
// appending the structured value as well would show the model the same answer
// twice.
//
// The server's text deliberately is not the structured value's JSON. The
// recommendation is that a server send both, not that the text be a rendering
// of the structure — and with the two identical, a fallback that fired
// unconditionally and *replaced* the text would be indistinguishable from one
// that never fired at all.
func TestCallToolKeepsTheServersOwnTextOverTheStructuredAnswer(t *testing.T) {
	t.Parallel()
	url, _ := serveToolCall(t, func(json.RawMessage) map[string]any {
		return map[string]any{
			"content":           []any{map[string]any{"type": "text", "text": "42 stars"}},
			"structuredContent": map[string]any{"stars": 42},
		}
	})

	res, err := connect(t, url).CallTool(context.Background(), "echo", json.RawMessage(`{"q":"x"}`))
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	if len(res.Content) != 1 {
		t.Fatalf("content = %+v, want the server's one block and no duplicate", res.Content)
	}
	if got := res.Content[0]; got.Type != "text" || got.Text != "42 stars" {
		t.Errorf("content = %+v, want the server's own text rather than the structured value", got)
	}
}

// TestCallToolDropsBlocksAToolResultCannotCarry covers the two content types the
// SDK's decoder accepts here but the protocol admits only in sampling messages.
// They reach the client because CallToolResult decodes its content with no
// allow-list at all — it hands contentsFromWire a nil one (checked against
// go-sdk v1.7.0 — mcp/protocol.go CallToolResult.UnmarshalJSON); this platform
// has nowhere to put them, and a block guessed into a text answer would be a
// fabrication. The blocks around them must survive.
func TestCallToolDropsBlocksAToolResultCannotCarry(t *testing.T) {
	t.Parallel()
	url, _ := serveToolCall(t, func(json.RawMessage) map[string]any {
		return map[string]any{"content": []any{
			map[string]any{"type": "text", "text": "before"},
			map[string]any{"type": "tool_use", "id": "t1", "name": "nested"},
			// An embedded resource with no resource: the block is the
			// resource, so there is nothing to carry on.
			map[string]any{"type": "resource"},
			map[string]any{"type": "text", "text": "after"},
		}}
	})

	res, err := connect(t, url).CallTool(context.Background(), "echo", json.RawMessage(`{"q":"x"}`))
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	if len(res.Content) != 2 || res.Content[0].Text != "before" || res.Content[1].Text != "after" {
		t.Errorf("content = %+v, want the two text blocks alone", res.Content)
	}
}

// TestCallToolFailsWhenEveryBlockOfTheAnswerIsDropped is the case dropping
// blocks quietly cannot cover: with nothing left, the caller cannot tell an
// answer this platform could not read from a tool that legitimately returned
// nothing, and only one of those two is something the model should act on.
func TestCallToolFailsWhenEveryBlockOfTheAnswerIsDropped(t *testing.T) {
	t.Parallel()
	url, _ := serveToolCall(t, func(json.RawMessage) map[string]any {
		return map[string]any{"content": []any{
			map[string]any{"type": "tool_use", "id": "t1", "name": "nested"},
			map[string]any{"type": "resource"},
		}}
	})

	res, err := connect(t, url).CallTool(context.Background(), "echo", json.RawMessage(`{"q":"x"}`))
	if err == nil {
		t.Fatalf("CallTool reported success for an answer it could not read: %+v", res)
	}
	if !strings.Contains(err.Error(), "cannot carry") {
		t.Errorf("error %q does not say the blocks were untranslatable", err)
	}
	// It is the server's answer, not a connection that failed: the call reached
	// the server, the tool ran, and the answer arrived — it just could not be
	// read. A caller reporting connection failures must not report this one.
	if !errors.Is(err, mcp.ErrServerAnswered) {
		t.Errorf("error %q is not marked ErrServerAnswered; the call reached the server", err)
	}
}

// TestCallToolStillSucceedsWhenATrulyEmptyAnswerComesBack is the other side of
// that line, and the reason the check counts the server's blocks rather than
// this package's: a tool is allowed to return nothing, and a call that failed
// whenever Content came back empty would fail every one of those.
func TestCallToolStillSucceedsWhenATrulyEmptyAnswerComesBack(t *testing.T) {
	t.Parallel()
	url, _ := serveToolCall(t, func(json.RawMessage) map[string]any {
		return map[string]any{"content": []any{}}
	})

	res, err := connect(t, url).CallTool(context.Background(), "echo", json.RawMessage(`{"q":"x"}`))
	if err != nil {
		t.Fatalf("CallTool failed a tool that returned nothing: %v", err)
	}
	if len(res.Content) != 0 || res.IsError {
		t.Errorf("result = %+v, want an empty successful answer", res)
	}
}

// TestCallToolContainsAPanicInsideTheClientLibrary is the call side of the
// containment the listing already has, for a second and unrelated nil
// dereference in the same SDK.
//
// `"inputRequests": {"x": null}` is legal JSON. InputRequestMap.UnmarshalJSON
// decodes it into a map[string]*raw, checks only that the map itself is
// non-nil, and then reads a field off every value (checked against go-sdk
// v1.7.0 — mcp/protocol.go InputRequestMap.UnmarshalJSON) — so the nil value is
// dereferenced *during* the result decode, on the calling goroutine. The
// endpoint is customer-supplied and the eventual caller is an executor shared
// by every session on the host, where a Go panic is not confined to the
// goroutine that raised it.
//
// If a later SDK release nil-checks the element, this test goes red rather than
// quietly green — the assertion wants an error, and a clean empty result is not
// one. That is the notice to rewrite it, where silence would let the recover
// outlive the bug it exists for. What it must never do is crash.
func TestCallToolContainsAPanicInsideTheClientLibrary(t *testing.T) {
	t.Parallel()
	url, _ := serveToolCall(t, func(json.RawMessage) map[string]any {
		return map[string]any{
			"content":       []any{map[string]any{"type": "text", "text": "hi"}},
			"inputRequests": map[string]any{"x": nil},
		}
	})

	// Reaching the next line at all is most of the assertion: an uncontained
	// panic ends the test binary rather than failing this test.
	res, err := connect(t, url).CallTool(context.Background(), "echo", json.RawMessage(`{"q":"x"}`))
	if err == nil {
		t.Fatalf("CallTool reported success on a response the client library cannot parse: %+v", res)
	}
	if !strings.Contains(err.Error(), "panicked") {
		t.Errorf("error %q does not say the client library panicked", err)
	}
}

// TestCallToolRefusesAnInputRequiredAnswerItCannotFulfil pins the one multi
// round-trip shape that reaches this package. The SDK's client middleware
// drives its retry loop off a non-nil `inputRequests` map (checked against
// go-sdk v1.7.0 — mcp/mrtr.go clientMultiRoundTripMiddleware), so an answer
// that omits the key entirely is handed back untouched — carrying no output,
// from a tool that never ran. Left alone it is a successful empty result, which
// is the one reading of it the model can neither detect nor recover from.
func TestCallToolRefusesAnInputRequiredAnswerItCannotFulfil(t *testing.T) {
	t.Parallel()
	url, _ := serveToolCall(t, func(json.RawMessage) map[string]any {
		return map[string]any{
			"content":      []any{},
			"resultType":   "input_required",
			"requestState": "opaque",
		}
	})

	res, err := connect(t, url).CallTool(context.Background(), "echo", json.RawMessage(`{"q":"x"}`))
	if err == nil {
		t.Fatalf("CallTool reported success for a tool that never ran: %+v", res)
	}
	if !strings.Contains(err.Error(), "further input") {
		t.Errorf("error %q does not say why the call could not complete", err)
	}
}

// A request for input this platform cannot supply fails the call with no
// exchange of its own after the 200 that asked: the SDK's middleware tries to
// fulfil it locally, and with no elicitation handler the client refuses with a
// *jsonrpc.Error (checked against go-sdk v1.7.0 — mcp/mrtr.go
// clientMultiRoundTripMiddleware and fulfillInputRequests; checked against
// go-sdk v1.7.0 — mcp/client.go Client.elicit). That is still the server's
// answer — ErrServerAnswered names
// exactly this case — so a rule that judged the error by its lack of an
// exchange rather than by the status would lose it.
func TestCallToolMarksAnInputRequestItCannotFulfilAsAnswered(t *testing.T) {
	t.Parallel()
	url, _ := serveToolCall(t, func(json.RawMessage) map[string]any {
		return map[string]any{
			"content":    []any{},
			"resultType": "input_required",
			"inputRequests": map[string]any{
				"e1": map[string]any{"method": "elicitation/create", "params": map[string]any{
					"message":         "which repository?",
					"requestedSchema": map[string]any{"type": "object", "properties": map[string]any{}},
				}},
			},
			"requestState": "opaque",
		}
	})

	_, err := connect(t, url).CallTool(context.Background(), "echo", json.RawMessage(`{"q":"x"}`))
	if err == nil {
		t.Fatal("CallTool reported success for a call waiting on input")
	}
	if !strings.Contains(err.Error(), "elicitation") {
		t.Fatalf("the call did not fail on the elicitation, so this proves nothing: %v", err)
	}
	if !errors.Is(err, mcp.ErrServerAnswered) {
		t.Errorf("a request for input the platform cannot supply = %v, want ErrServerAnswered", err)
	}
}

// TestCallToolOnAConnectionThatWasNeverOpened pins that this package's own
// misuse is reported as such rather than as a nil dereference in an executor
// shared by every session on the host.
func TestCallToolOnAConnectionThatWasNeverOpened(t *testing.T) {
	t.Parallel()
	var conn *mcp.Conn
	if _, err := conn.CallTool(context.Background(), "echo", nil); err == nil {
		t.Fatal("CallTool on a nil connection reported success")
	}
	if _, err := new(mcp.Conn).CallTool(context.Background(), "echo", nil); err == nil {
		t.Fatal("CallTool on an unopened connection reported success")
	}
}

// TestConnectFailureRedactsCredentialsInTheURL pins what this package writes
// about a failed connection, and — just as deliberately — what it does not.
//
// What it writes is scheme and host, nothing else. url.URL.Redacted is not
// enough for that and reads as though it were: it masks the password alone,
// leaving a token-as-username (`https://ghp_...@host`, a common MCP convention)
// and an `?api_key=` query in full. The expectation is spelled out here rather
// than derived from a url.URL method, so a change to how this package redacts
// has to be written twice — once as behaviour, once as the sentence an operator
// reads.
//
// What it does not write is a guarantee about the whole message. The wrapped
// transport error is net/http's, and net/http names the URL it dialled with
// only the password masked, so the username and query survive inside it and no
// wrapper here can reach them without discarding the cause. The assertion below
// is therefore on this package's own prefix, up to the wrapped error, and the
// guarantee for text that gets *stored* belongs to the consumer that stores it:
// the executor's storableReason redacts by value before any of this reaches a
// column. Asserting the whole string were clean would be asserting something
// this package cannot deliver, and would go green only by accident of which
// fields the fixture URL happened to carry.
func TestConnectFailureRedactsCredentialsInTheURL(t *testing.T) {
	t.Parallel()
	// Port 1 on loopback: nothing listens, so the connection is refused and the
	// error is the one a discovery pass would record.
	const raw = "http://ghp_alice:s3cr3t-token@127.0.0.1:1/mcp?api_key=QUERYSECRET"
	_, err := mcp.Connect(context.Background(), mcp.Config{URL: raw, HTTPClient: loopbackClient()})
	if err == nil {
		t.Fatal("Connect reported success against a port nothing listens on")
	}
	// Exact, and that exactness is the whole assertion: this package's half of the
	// message ends at the space before the wrapped error, so anything the
	// redaction let through — the userinfo, the path, the query — lands inside
	// the compared span and fails the match. A loop checking the same literal
	// against a list of secrets would only compare the literal with itself; this
	// is the version that can go red.
	const prefix = "mcp: connect to http://127.0.0.1:1: "
	if !strings.HasPrefix(err.Error(), prefix) {
		t.Fatalf("error %q does not open by naming the endpoint it failed to reach (%q)", err, prefix)
	}
	// The password is the one secret absent from the *whole* message, because
	// net/http masks it in its own half too. The username and query are not, by
	// design — see the doc comment — so asserting their absence here would assert
	// something this package does not deliver.
	if strings.Contains(err.Error(), "s3cr3t-token") {
		t.Errorf("error carries the URL's password: %v", err)
	}
	for _, leaked := range []string{"ghp_alice", "QUERYSECRET", "api_key", "/mcp"} {
		if strings.Contains(prefix, leaked) {
			t.Fatalf("the expected prefix %q was written to include %q, so this test "+
				"no longer pins the redaction", prefix, leaked)
		}
	}
}

// TestConnectRefusesAnUnparseableURLWithoutQuotingIt is the sibling path, and
// the one with no parsed URL to redact from: url.Parse fails, so the only
// rendering available is the configured string itself, and url.Error would put
// it into the message through %q. The cause travels and the string does not.
func TestConnectRefusesAnUnparseableURLWithoutQuotingIt(t *testing.T) {
	t.Parallel()
	// A raw control character is a byte url.Parse rejects outright.
	const raw = "http://ghp_alice:s3cr3t-token@mcp.example/mcp?api_key=QUERYSECRET\x7f"
	_, err := mcp.Connect(context.Background(), mcp.Config{URL: raw})
	if err == nil {
		t.Fatal("Connect accepted a url net/url cannot parse")
	}
	for _, secret := range []string{"s3cr3t-token", "ghp_alice", "QUERYSECRET", "mcp.example"} {
		if strings.Contains(err.Error(), secret) {
			t.Errorf("error carries %q from the unparseable url: %v", secret, err)
		}
	}
	// The reason survives, or the message says nothing an operator can act on.
	if !strings.Contains(err.Error(), "could not be parsed") {
		t.Errorf("error %q does not say the url could not be parsed", err)
	}
}

// TestRequestsCarryW3CTraceContext pins the propagation MCP 2026-07-28
// documents (SEP-414): the trace context rides `_meta` under the bare W3C key
// names, not the protocol's namespaced ones, so a trace that starts in this
// platform continues inside the server. Both request kinds carry it — a listing
// that lost it would break the discovery half of the same trace.
//
// It also pins where that route stops and what covers the rest, which is the
// reason to connect here under the traced context rather than through the shared
// helper. `_meta` reaches the two requests this package issues and no further:
// the handshake is the SDK's to build and takes no caller metadata. The HTTP
// header does reach it, because the transport is this package's — so the trace
// covers a connection from its first packet after all, and the case that needs
// it most is a connection that fails and never issues a request at all. Both are
// asserted, in both directions: the header on every request the server saw, and
// the continued absence of `_meta` on the handshake, so an SDK that later grows
// the hook surfaces here as a failing test rather than as a quietly better wire.
func TestRequestsCarryW3CTraceContext(t *testing.T) {
	t.Parallel()
	sc := trace.NewSpanContext(trace.SpanContextConfig{
		TraceID:    trace.TraceID{0x80, 0x81, 0x82, 0x83, 0x84, 0x85, 0x86, 0x87, 0x88, 0x89, 0x8a, 0x8b, 0x8c, 0x8d, 0x8e, 0x8f},
		SpanID:     trace.SpanID{0x91, 0x92, 0x93, 0x94, 0x95, 0x96, 0x97, 0x98},
		TraceFlags: trace.FlagsSampled,
	})
	want := fmt.Sprintf("00-%s-%s-01", sc.TraceID(), sc.SpanID())

	listed, called := &atomic.Pointer[json.RawMessage]{}, &atomic.Pointer[json.RawMessage]{}
	var handshakeMu sync.Mutex
	handshake := map[string]json.RawMessage{}
	// The traceparent HTTP header per method, which is the route that reaches
	// the handshake. Guarded by the same mutex: the handshake and the two
	// requests below are separate connections' worth of goroutines.
	headers := map[string]string{}
	inner := sdk.NewStreamableHTTPHandler(func(*http.Request) *sdk.Server {
		return sdk.NewServer(&sdk.Implementation{Name: "meta-server", Version: "1"}, nil)
	}, nil)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "read", http.StatusInternalServerError)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if json.Unmarshal(body, &req) != nil {
			inner.ServeHTTP(w, r)
			return
		}
		params := req.Params
		if req.Method != "" {
			handshakeMu.Lock()
			headers[req.Method] = r.Header.Get("traceparent")
			handshakeMu.Unlock()
		}
		var result map[string]any
		switch req.Method {
		case "tools/list":
			listed.Store(&params)
			result = map[string]any{"tools": []any{}}
		case "tools/call":
			called.Store(&params)
			result = map[string]any{"content": []any{}}
		default:
			if req.Method != "" {
				handshakeMu.Lock()
				handshake[req.Method] = params
				handshakeMu.Unlock()
			}
			inner.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
	}))
	t.Cleanup(ts.Close)

	ctx := trace.ContextWithSpanContext(context.Background(), sc)
	conn, err := mcp.Connect(ctx, mcp.Config{URL: ts.URL, HTTPClient: loopbackClient()})
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if _, err := conn.ListTools(ctx); err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	if _, err := conn.CallTool(ctx, "echo", json.RawMessage(`{"q":"x"}`)); err != nil {
		t.Fatalf("CallTool: %v", err)
	}

	for name, got := range map[string]*atomic.Pointer[json.RawMessage]{"tools/list": listed, "tools/call": called} {
		params := got.Load()
		if params == nil {
			t.Fatalf("%s never reached the server", name)
		}
		var decoded struct {
			Meta map[string]any `json:"_meta"`
		}
		if err := json.Unmarshal(*params, &decoded); err != nil {
			t.Fatalf("%s params %s: %v", name, *params, err)
		}
		if decoded.Meta["traceparent"] != want {
			t.Errorf("%s _meta.traceparent = %v, want %q (in %s)", name, decoded.Meta["traceparent"], want, *params)
		}
	}

	handshakeMu.Lock()
	defer handshakeMu.Unlock()
	if len(handshake) == 0 {
		t.Fatal("no handshake request reached the server, so the gap this asserts was never exercised")
	}
	// Every request, the handshake's included, carries the header — that is the
	// route the SDK cannot withhold, since the transport is this package's. The
	// assertion is over what the server actually saw rather than over a list
	// written here, so a negotiation that grows or loses a request stays covered.
	for method, got := range headers {
		if got != want {
			t.Errorf("%s traceparent header = %q, want %q", method, got, want)
		}
	}
	for method := range handshake {
		if _, seen := headers[method]; !seen {
			t.Errorf("handshake request %s was recorded with no header entry", method)
		}
	}
	for method, params := range handshake {
		var decoded struct {
			Meta map[string]any `json:"_meta"`
		}
		if len(params) > 0 && json.Unmarshal(params, &decoded) != nil {
			continue // a handshake params shape this test does not model
		}
		if _, ok := decoded.Meta["traceparent"]; ok {
			t.Errorf("%s now carries a traceparent (%s) — the SDK grew the hook this package works around; "+
				"drop the caveat from the docs and pass the context through", method, params)
		}
	}
}

// TestRequestsWithoutATraceCarryNoTraceparent pins the other direction: with no
// span in the context, nothing is invented to fill the field with. What it does
// not pin is the shape of the `_meta` that goes out — the field is `omitempty`,
// so an empty map and a nil one put identical bytes on the wire.
func TestRequestsWithoutATraceCarryNoTraceparent(t *testing.T) {
	t.Parallel()
	url, seen, headers := serveToolCallWithHeaders(t, func(json.RawMessage) map[string]any {
		return map[string]any{"content": []any{}}
	})

	if _, err := connect(t, url).CallTool(context.Background(), "echo", json.RawMessage(`{"q":"x"}`)); err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	var decoded struct {
		Meta map[string]any `json:"_meta"`
	}
	if err := json.Unmarshal(*seen.Load(), &decoded); err != nil {
		t.Fatal(err)
	}
	if _, ok := decoded.Meta["traceparent"]; ok {
		t.Errorf("_meta carries a traceparent with no active span: %v", decoded.Meta)
	}
	// Both carriers, or the assertion covers the one route and leaves the other
	// free to invent a header out of an empty carrier.
	got := headers()
	if len(got) == 0 {
		t.Fatal("no request reached the server, so nothing was asserted")
	}
	for method, header := range got {
		if header != "" {
			t.Errorf("%s carries a traceparent header %q with no active span", method, header)
		}
	}
}

// Empty success, a structured answer and an explicit failure all carry a
// verdict. A proxy substituting a null or unrelated object does not.
func TestCallToolRequiresAnOutcome(t *testing.T) {
	for _, tc := range []struct {
		name    string
		result  map[string]any
		unknown bool
	}{
		{"null", nil, true},
		{"empty object", map[string]any{}, true},
		{"null content", map[string]any{"content": nil}, true},
		{"unrelated", map[string]any{"status": "upstream unavailable"}, true},
		{"empty content", map[string]any{"content": []any{}}, false},
		{"structured", map[string]any{"structuredContent": map[string]any{"saved": true}}, false},
		{"failure", map[string]any{"isError": true}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			url, _ := serveToolCall(t, func(json.RawMessage) map[string]any { return tc.result })
			res, err := connect(t, url).CallTool(t.Context(), "echo", nil)
			if tc.unknown {
				if err == nil || errors.Is(err, mcp.ErrServerAnswered) || res != nil {
					t.Fatalf("want unconfirmed result, got %+v err=%v", res, err)
				}
			} else if err != nil || res == nil || res.IsError != (tc.result["isError"] == true) {
				t.Fatalf("answer=%+v err=%v", res, err)
			}
		})
	}
}

func TestCallToolMatchesEmptyResultsByIDValue(t *testing.T) {
	for _, suffix := range []string{".0", "e0", "00E-2", ".75"} {
		t.Run(suffix, func(t *testing.T) {
			url, _, _ := serveCallReply(t, func(w http.ResponseWriter, id, _ json.RawMessage) {
				w.Header().Set("Content-Type", "text/event-stream")
				// A string ID with the same spelling belongs to a different call.
				fmt.Fprintf(w, "data: "+`{"jsonrpc":"2.0","id":"%s","result":{"content":[]}}`+"\n\n", id)
				fmt.Fprintf(w, `event: message
data: {"jsonrpc":"2.0","id":%s%s,
data: "result":{"content":[]}}

`, id, suffix)
			})
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			result, err := connect(t, url).CallTool(ctx, "echo", nil)
			if suffix == ".75" {
				if err == nil || errors.Is(err, mcp.ErrServerAnswered) || result != nil {
					t.Fatalf("fractional ID accepted: %+v %v", result, err)
				}
			} else if err != nil || result == nil || result.IsError || len(result.Content) > 0 {
				t.Fatalf("empty result: %+v %v", result, err)
			}
		})
	}
}

// The SDK takes the first frame whose numeric ID converts to the request's
// integer. A later frame must never validate a different result it consumed.
func TestCallToolConfirmsTheReplyTheSDKUsed(t *testing.T) {
	for _, tc := range []struct {
		name, suffix, body string
	}{
		{"rounded empty", ".000000000000000001", `"result":{"content":[]}`},
		{"text", ".75", `"result":{"content":[{"type":"text","text":"other call"}]}`},
		{"structured", ".75", `"result":{"structuredContent":{"ok":true}}`},
		{"failure", ".75", `"result":{"isError":true}`},
		{"mixed case code", "", `"error":{"Code":504,"message":"lost"}`},
		{"mixed case message", "", `"error":{"code":0,"Message":"lost"}`},
		{"mixed case content", "", `"result":{"Content":[]}`},
		{"mixed case result", "", `"Result":{"content":[]}`},
		{"other ID spelling", "", `"ID":99,"result":{}`},
		{"other method spelling", "", `"Method":"update","error":{}`},
		{"trailing object", "", `"result":{}} {"other":null`},
		{"unmarked input", "", `"result":{"inputRequests":{}}`},
		{"completed input", "", `"result":{"resultType":"complete","inputRequests":{},"content":[]}`},
		{"ambiguous input", "", `"result":{"resultType":"input_required","inputRequests":{},"content":[{"type":"text","text":"saved"}]}`},
		{"empty error", "", `"error":{}`},
		{"missing code", "", `"error":{"message":"lost"}`},
		{"missing message", "", `"error":{"code":-32601}`},
		{"irrelevant result beside error", "", `"result":1,"error":{"code":-32601,"message":"lost"}`},
		{"both outcomes", "", `"result":{"content":[]},"error":{"code":-32601,"message":"lost"}`},
		{"rpc error", ".75", `"error":{"code":-32601,"message":"other method"}`},
		{"input", ".75", `"result":{"resultType":"input_required","inputRequests":{}}`},
	} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%v", tc.name, stream), func(t *testing.T) {
				var calls atomic.Int32
				url, _, _ := serveCallReply(t, func(w http.ResponseWriter, id, _ json.RawMessage) {
					calls.Add(1)
					wrong := fmt.Sprintf(`{"jsonrpc":"2.0","id":%s%s,%s}`, id, tc.suffix, tc.body)
					if !stream {
						w.Header().Set("Content-Type", "application/json")
						fmt.Fprint(w, wrong)
						return
					}
					w.Header().Set("Content-Type", "text/event-stream")
					fmt.Fprintf(w, "data: %s\n\ndata: "+`{"jsonrpc":"2.0","id":%s,"result":{"content":[]}}`+"\n\n", wrong, id)
				})
				ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
				defer cancel()
				result, err := connect(t, url).CallTool(ctx, "echo", nil)
				if err == nil || errors.Is(err, mcp.ErrServerAnswered) || result != nil || calls.Load() != 1 {
					t.Fatalf("calls=%d answer=%+v err=%v", calls.Load(), result, err)
				}
			})
		}
	}
}

// Both fields are present, even when their values are the Go zero values.
func TestCallToolAcceptsZeroValuedRPCError(t *testing.T) {
	url, _, _ := serveCallReply(t, func(w http.ResponseWriter, id, _ json.RawMessage) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"error":{"code":0,"message":""}}`, id)
	})
	if result, err := connect(t, url).CallTool(t.Context(), "echo", nil); result != nil || !errors.Is(err, mcp.ErrServerAnswered) {
		t.Fatalf("zero-valued error: %+v %v", result, err)
	}
}

// An extension with a lookalike field name must not replace a real field.
func TestCallToolIgnoresDifferentlyCasedExtensions(t *testing.T) {
	url, _, _ := serveCallReply(t, func(w http.ResponseWriter, id, _ json.RawMessage) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"ID":99,"Method":"extension","result":{"content":[],"Content":null},"Error":{"message":"unused"}}`, id)
	})
	if result, err := connect(t, url).CallTool(t.Context(), "echo", nil); err != nil || result == nil || len(result.Content) != 0 || result.IsError {
		t.Fatalf("empty result: %+v %v", result, err)
	}
}
