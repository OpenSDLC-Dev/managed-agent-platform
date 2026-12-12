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
	if id <= 0 || (w.id != 0 && !w.confirmedLocked(false)) {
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

func (w *toolReplies) confirmed(requireEmpty bool) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.confirmedLocked(requireEmpty)
}

// Stop at the first response the SDK would consume, even if a later frame
// has the right ID. An open event stream need not have reached EOF.
func (w *toolReplies) confirmedLocked(requireEmpty bool) bool {
	if w.source == nil || w.id == 0 {
		return false
	}
	want := strconv.FormatInt(w.id, 10)
	check := func(data []byte) (consumed, confirmed bool) {
		var response struct {
			ID, Method json.RawMessage
			Result     *struct{}
			Error      *struct {
				Code    *int64
				Message *string
			}
		}
		decodeErr := json.Unmarshal(data, &response)
		if response.Method != nil || len(response.ID) == 0 {
			return false, false
		}
		raw := string(response.ID)
		n, err := strconv.ParseFloat(raw, 64)
		if err != nil || int64(n) != w.id {
			return false, false
		}
		// A type error can leave the ID intact. It must still stop the scan.
		if decodeErr != nil || !sameToolID(raw, want) {
			return true, false
		}
		// Gateway errors may have an ID but no JSON-RPC error fields.
		// Pointers distinguish missing or null fields from valid zero values.
		if problem := response.Error; problem != nil {
			return true, !requireEmpty && response.Result == nil && problem.Code != nil && problem.Message != nil
		}
		if response.Result == nil {
			return true, false
		}
		if !requireEmpty {
			return true, true
		}
		var reply struct {
			Result struct{ Content []json.RawMessage }
		}
		return true, json.Unmarshal(data, &reply) == nil && reply.Result.Content != nil && len(reply.Result.Content) == 0
	}
	if !w.source.stream {
		_, ok := check(w.body)
		return ok
	}
	var data []byte
	var event string
	allowed := func() bool { return w.legacy || event == "" || event == "message" }
	for line := range bytes.Lines(w.body) {
		line = bytes.TrimRight(line, "\r\n")
		switch {
		case len(line) == 0:
			if len(data) > 0 && allowed() {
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
	return ok && allowed()
}
