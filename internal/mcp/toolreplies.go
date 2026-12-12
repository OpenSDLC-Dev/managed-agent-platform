package mcp

import (
	"bytes"
	"encoding/json"
	"io"
	"math"
	"mime"
	"net/http"
	"sync"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
)

// The SDK decodes null, {}, and {"content":[]} identically
// (checked against go-sdk v1.7.0 — mcp/protocol.go CallToolResult.UnmarshalJSON).
// Only the last confirms an empty success. Keep the current call's bounded
// response bytes until CallTool can tell whether it needs that distinction.
// Wrapping the SDK connection itself would break sessionUpdated (see Connect).
type toolReplies struct {
	base   http.RoundTripper
	mu     sync.Mutex // a legacy SSE reader can outlive several sequential calls
	id     jsonrpc.ID
	body   []byte
	source *replyBody
}

// Compare JSON-RPC IDs by value, preserving the difference between
// numbers and strings. The SDK converts numbers to int64, so reject
// a fractional ID before it can be truncated to the current call.
func toolCallID(raw any) jsonrpc.ID {
	if n, ok := raw.(float64); ok && n != math.Trunc(n) {
		return jsonrpc.ID{}
	}
	id, err := jsonrpc.MakeID(raw)
	if err != nil {
		return jsonrpc.ID{}
	}
	return id
}

func (w *toolReplies) clear() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.id = jsonrpc.ID{}
	w.body = nil
	w.source = nil
}

func (w *toolReplies) RoundTrip(req *http.Request) (*http.Response, error) {
	// Both SDK transports POST from a bytes.Reader. Leave the real request
	// untouched and correlate each round of an input request separately.
	if req.Method == http.MethodPost && req.GetBody != nil {
		if body, err := req.GetBody(); err == nil {
			var call struct {
				Method string
				ID     any
			}
			err = json.NewDecoder(body).Decode(&call)
			body.Close()
			if err == nil && call.Method == "tools/call" {
				w.mu.Lock()
				w.id = toolCallID(call.ID)
				w.body = nil
				w.mu.Unlock()
			}
		}
	}
	resp, err := w.base.RoundTrip(req)
	if err == nil && resp.StatusCode >= 200 && resp.StatusCode < 300 && resp.Body != nil {
		typ, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
		if typ == "application/json" || typ == "text/event-stream" {
			resp.Body = &replyBody{resp.Body, w, typ == "text/event-stream"}
		}
	}
	return resp, err
}

type replyBody struct {
	io.ReadCloser
	replies *toolReplies
	stream  bool
}

func (b *replyBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if n > 0 {
		w := b.replies
		w.mu.Lock()
		if w.id.IsValid() {
			// A resumed SSE response starts a new event stream.
			if w.source != b {
				w.body = nil
				w.source = b
			}
			w.body = append(w.body, p[:n]...)
		}
		w.mu.Unlock()
	}
	return n, err
}

// Decode only the ambiguous case, after the SDK has seen the reply. Waiting
// for EOF here would block on an open stream.
func (w *toolReplies) confirmedEmpty() bool {
	if w == nil {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	check := func(data []byte) (matches, empty bool) {
		var response struct {
			ID     any
			Method string
			Result struct {
				Content []json.RawMessage `json:"content"`
			} `json:"result"`
		}
		if json.Unmarshal(data, &response) != nil || response.Method != "" || !w.id.IsValid() || toolCallID(response.ID) != w.id {
			return false, false
		}
		content := response.Result.Content
		return true, content != nil && len(content) == 0
	}
	if w.source == nil {
		return false
	}
	if !w.source.stream {
		_, ok := check(w.body)
		return ok
	}
	var data []byte
	var event string
	for line := range bytes.Lines(w.body) {
		line = bytes.TrimRight(line, "\r\n")
		switch {
		case len(line) == 0:
			if len(data) > 0 && (event == "" || event == "message") {
				if match, ok := check(data); match {
					return ok
				}
			}
			data = data[:0]
			event = ""
		case bytes.HasPrefix(line, []byte("data:")):
			data = append(data, bytes.TrimSpace(line[5:])...)
			data = append(data, '\n')
		case bytes.HasPrefix(line, []byte("event:")):
			event = string(bytes.TrimSpace(line[6:]))
		}
	}
	_, ok := check(data)
	return ok && (event == "" || event == "message")
}
