package mcp

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The SDK drains a completed SSE stream while the next round can already
// be reading its result. Order the reads explicitly, without relying on timing.
func TestCallToolIgnoresDrainedInputRound(t *testing.T) {
	const first = `data: {"jsonrpc":"2.0","id":1,"result":{"resultType":"input_required","inputRequests":{}}}` + "\n\n"
	const last = `{"jsonrpc":"2.0","id":2,"result":{"content":[]}}`
	for _, kind := range []string{"application/json", "text/event-stream"} {
		t.Run(kind, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/1" {
					w.Header().Set("Content-Type", "text/event-stream")
					fmt.Fprint(w, first, ": keep-alive\n\n")
					return
				}
				w.Header().Set("Content-Type", kind)
				if kind == "text/event-stream" {
					fmt.Fprint(w, "data: ")
				}
				fmt.Fprint(w, last, "\n\n")
			}))
			t.Cleanup(server.Close)
			replies := &toolReplies{base: server.Client().Transport}
			send := func(id int) io.ReadCloser {
				t.Helper()
				payload := fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call"}`, id)
				req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, fmt.Sprintf("%s/%d", server.URL, id), strings.NewReader(payload))
				if err != nil {
					t.Fatal(err)
				}
				res, err := replies.RoundTrip(req)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { res.Body.Close() })
				return res.Body
			}
			old := send(1)
			if _, err := io.CopyN(io.Discard, old, int64(len(first))); err != nil {
				t.Fatal(err)
			}
			current := send(2)
			if _, err := io.CopyN(io.Discard, current, int64(len(last)/2)); err != nil {
				t.Fatal(err)
			}
			if n, err := io.Copy(io.Discard, old); err != nil || n == 0 {
				t.Fatalf("old stream: %d bytes, %v", n, err)
			}
			if _, err := io.Copy(io.Discard, current); err != nil {
				t.Fatal(err)
			}
			if replies.outcome() != toolEmpty {
				t.Fatal("draining the old stream lost the current reply")
			}
		})
	}
}
