package mcp

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"sync"

	rpcjson "github.com/segmentio/encoding/json"
)

// The SDK converts response IDs through float64 to int64 (checked against
// go-sdk v1.7.0 — internal/jsonrpc2/messages.go MakeID). It also decodes
// null, {}, and {"content":[]} identically (checked against go-sdk v1.7.0 —
// mcp/protocol.go CallToolResult.UnmarshalJSON).
// Retain only the current call's bounded reply so we can confirm its ID
// and distinguish an explicit empty success. Substituting a connection
// would break sessionUpdated (see Connect).
type toolReplies struct {
	base   http.RoundTripper
	legacy bool
	mu     sync.Mutex // a legacy SSE reader can outlive several sequential calls
	id     int64
	body   []byte
	source *replyBody
}

func (w *toolReplies) clear() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.id = 0
	w.body = nil
	w.source = nil
}

// Both transports POST from a bytes.Reader. Leave the real body untouched.
func (w *toolReplies) observeCall(req *http.Request) (int64, error) {
	// A resumed stream belongs to the active round. The legacy GET opens
	// before the first call and spans the entire session.
	if req.Method == http.MethodGet {
		w.mu.Lock()
		defer w.mu.Unlock()
		return w.id, nil
	}

	if req.Method != http.MethodPost || req.GetBody == nil {
		return 0, nil
	}
	body, err := req.GetBody()
	if err != nil {
		return 0, err
	}
	defer body.Close()
	var call struct {
		Method string
		ID     json.RawMessage
	}
	if err := json.NewDecoder(body).Decode(&call); err != nil {
		return 0, err
	}
	if call.Method != "tools/call" {
		return 0, nil
	}

	// The SDK issues positive integer IDs (checked against go-sdk v1.7.0 —
	// internal/jsonrpc2/conn.go Connection.Call). Each further round for the
	// same call needs a response to the previous one before it may leave.
	var id int64
	if err := json.Unmarshal(call.ID, &id); err != nil {
		return 0, err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if id <= 0 || (w.id != 0 && w.outcomeLocked() != toolInput) {
		return 0, errors.New("mcp: unconfirmed tool reply before input round")
	}
	w.id = id
	w.body = nil
	w.source = nil
	return id, nil
}

func (w *toolReplies) RoundTrip(req *http.Request) (*http.Response, error) {
	id, err := w.observeCall(req)
	if err != nil {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, err
	}
	resp, err := w.base.RoundTrip(req)
	watch := req.Method == http.MethodGet || (id != 0 && !w.legacy)
	if watch && err == nil && resp.StatusCode >= 200 && resp.StatusCode < 300 && resp.Body != nil {
		typ, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
		stream := req.Method == http.MethodGet || typ == "text/event-stream"
		if stream || typ == "application/json" {
			resp.Body = &replyBody{resp.Body, w, stream, id}
		}
	}
	return resp, err
}

type replyBody struct {
	io.ReadCloser
	replies *toolReplies
	stream  bool
	id      int64
}

func (b *replyBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if n > 0 {
		w := b.replies
		w.mu.Lock()
		// The SDK drains a completed stream asynchronously. Late bytes
		// from an earlier input round cannot replace a newer partial reply.
		if w.id != 0 && (b.id == w.id || w.legacy) {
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

// Compare an already parsed JSON number with a positive decimal integer
// without rounding or expanding the exponent. For example, 0.30e1, 3 and
// 300e-2 have the same significant digits and decimal point position.
func sameToolID(number, want string) bool {
	if number == want {
		return true
	}
	exp := 0
	if i := strings.IndexAny(number, "eE"); i >= 0 {
		n, err := strconv.Atoi(number[i+1:])
		if err != nil {
			return false
		}
		exp = n
		number = number[:i]
	}
	whole, frac, _ := strings.Cut(number, ".")
	digits := strings.TrimLeft(whole+frac, "0")
	return exp == len(want)+len(frac)-len(digits) && strings.TrimRight(digits, "0") == strings.TrimRight(want, "0")
}

type toolOutcome uint8

const (
	toolUnknown toolOutcome = iota
	toolRPCError
	toolInput
	toolEmpty
	toolResult
)

// Match the SDK's case-sensitive field names (checked against go-sdk v1.7.0 —
// internal/json/json.go NewDecoder). Raw fields stay within the locked buffer.
const replyFlags = rpcjson.DontMatchCaseInsensitiveStructFields | rpcjson.DontCopyRawMessage

type rpcReply struct {
	ID     json.RawMessage `json:"id"`
	Method json.RawMessage `json:"method"`
	Result json.RawMessage `json:"result"`
	Error  json.RawMessage `json:"error"`
}

func present(raw json.RawMessage) bool {
	return len(raw) > 0 && !bytes.Equal(raw, []byte("null"))
}

func (r rpcReply) outcome() toolOutcome {
	if present(r.Error) {
		// Zero and the empty string are valid. Missing or null fields are not.
		var problem struct {
			Code    *int64  `json:"code"`
			Message *string `json:"message"`
		}
		if _, err := rpcjson.Parse(r.Error, &problem, replyFlags); err != nil || len(r.Result) != 0 || problem.Code == nil || problem.Message == nil {
			return toolUnknown
		}
		return toolRPCError
	}
	var result struct {
		Content    []struct{}      `json:"content"`
		Structured json.RawMessage `json:"structuredContent"`
		Failed     bool            `json:"isError"`
		Type       string          `json:"resultType"`
		Requests   json.RawMessage `json:"inputRequests"`
	}
	if _, err := rpcjson.Parse(r.Result, &result, replyFlags); err != nil {
		return toolUnknown
	}
	output := len(result.Content) > 0 || present(result.Structured) || result.Failed
	// Any non-nil inputRequests can cause a retry (checked against go-sdk v1.7.0 —
	// mcp/mrtr.go clientMultiRoundTripMiddleware). Require an
	// explicit request for input with no conflicting output before a new POST.
	if result.Type == "input_required" || present(result.Requests) {
		if result.Type != "input_required" || output {
			return toolUnknown
		}
		return toolInput
	}
	if output {
		return toolResult
	}
	if result.Content != nil {
		return toolEmpty
	}
	return toolUnknown
}

func (w *toolReplies) outcome() toolOutcome {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.outcomeLocked()
}

// Stop at the first response the SDK would consume, even if a later frame
// has the right ID. An open event stream need not have reached EOF.
func (w *toolReplies) outcomeLocked() toolOutcome {
	if w.source == nil || w.id == 0 {
		return toolUnknown
	}
	want := strconv.FormatInt(w.id, 10)
	check := func(data []byte) (bool, toolOutcome) {
		var response rpcReply
		rest, err := rpcjson.Parse(data, &response, replyFlags)
		if err != nil || response.Method != nil || len(response.ID) == 0 {
			return false, toolUnknown
		}
		raw := string(response.ID)
		n, err := strconv.ParseFloat(raw, 64)
		if err != nil || int64(n) != w.id {
			return false, toolUnknown
		}
		// The decoder can consume the first object of a malformed frame.
		// A later event must never confirm that object on its behalf.
		if len(rest) > 0 || !sameToolID(raw, want) {
			return true, toolUnknown
		}
		return true, response.outcome()
	}
	if !w.source.stream {
		_, outcome := check(w.body)
		return outcome
	}
	var data []byte
	var event string
	allowed := func() bool { return w.legacy || event == "" || event == "message" }
	for line := range bytes.Lines(w.body) {
		line = bytes.TrimRight(line, "\r\n")
		switch {
		case len(line) == 0:
			if len(data) > 0 && allowed() {
				if match, outcome := check(data); match {
					return outcome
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
	if !allowed() {
		return toolUnknown
	}
	_, outcome := check(data)
	return outcome
}
