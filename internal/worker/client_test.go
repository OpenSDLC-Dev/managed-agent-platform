package worker

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/platformclient"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/toolset"
)

func writeResponse(t *testing.T, w http.ResponseWriter, body string) {
	t.Helper()
	if n, err := io.WriteString(w, body); err != nil || n != len(body) {
		t.Errorf("write test response: wrote %d of %d bytes: %v", n, len(body), err)
	}
}

// A lost acknowledgement cannot tell the worker whether a write committed.
// The control plane can pause a write. On redelivery the worker re-reads the log.
func TestWorkerDoesNotReplayResult(t *testing.T) {
	for _, mode := range []string{"unavailable", "redirect", "truncated"} {
		t.Run(mode, func(t *testing.T) {
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if requests.Add(1) > 1 {
					writeResponse(t, w, "{}")
					return
				}
				if r.Method != "POST" || r.URL.Path != "/proxy/v1/sessions/sesn_test/events" || r.Header.Get("Authorization") != "Bearer synthetic-env" || r.Header.Get("x-api-key") != "" {
					t.Errorf("unexpected result request %s %s", r.Method, r.URL.Path)
				}
				w.Header().Set("Content-Type", "application/json")
				switch mode {
				case "unavailable":
					w.WriteHeader(http.StatusServiceUnavailable)
					writeResponse(t, w, `{"error":{"message":"synthetic-env"}}`)
				case "redirect":
					http.Redirect(w, r, "/another", http.StatusTemporaryRedirect)
				case "truncated":
					w.Header().Set("Content-Length", "100")
					writeResponse(t, w, `{"data":[`)
				}
			}))
			defer server.Close()
			t.Setenv("ANTHROPIC_API_KEY", "ambient")
			client := NewClient(server.URL+"/proxy", "synthetic-env")
			err := postToolResult(t.Context(), client, "sesn_test", domain.ID("evt_test"), toolset.Result{Content: "done"})
			if err == nil || strings.Contains(err.Error(), "synthetic-env") || requests.Load() != 1 {
				t.Fatalf("want one submission and a safe error, got %d submissions, error %v", requests.Load(), err)
			}
			var status *platformclient.Error
			switch mode {
			case "unavailable":
				if !errors.As(err, &status) || status.StatusCode != http.StatusServiceUnavailable || status.Message != "synthetic-env" {
					t.Error("expected a 503 with the echoed credential confined to the parsed message")
				}
			case "redirect":
				if !errors.As(err, &status) || status.StatusCode != http.StatusTemporaryRedirect {
					t.Errorf("expected rejected redirect, got %v", err)
				}
			case "truncated":
				if !errors.Is(err, io.ErrUnexpectedEOF) {
					t.Errorf("expected truncated receipt, got %v", err)
				}
			}
		})
	}
}

// A legacy coordinator scans again after a successful submission. Accepting
// a bogus echo as success lets it execute the same pending write twice.
func TestWorkerRejectsUnrelatedResultReceipt(t *testing.T) {
	for _, tc := range []struct{ name, data string }{
		{"null event", `null`},
		{"missing fields", `{}`},
		{"wrong call", `{"type":"user.tool_result","id":"sevt_answer","tool_use_id":"sevt_other"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var posts atomic.Int32
			sb := &fakeSandbox{entered: make(chan struct{}, 2), gate: make(chan struct{}), gatePath: "effect.txt"}
			close(sb.gate)
			h := newHarnessWrapped(t, sb, func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/events") {
						if posts.Add(1) == 1 {
							writeResponse(t, w, `{"data":[`+tc.data+`]}`)
						} else {
							http.Error(w, "repeated submission", http.StatusServiceUnavailable)
						}
						return
					}
					next.ServeHTTP(w, r)
				})
			})
			h.suspend(t, writeUse("effect.txt", "once"))
			if err := h.runMode(true); err == nil || !strings.Contains(err.Error(), "mismatched tool result receipt") || len(sb.entered) != 1 || posts.Load() != 1 {
				t.Fatalf("writes=%d posts=%d err=%v", len(sb.entered), posts.Load(), err)
			}
		})
	}
}

// A partial or unfamiliar session response must never cause a force-stop.
func TestSessionLiveRequiresKnownStatus(t *testing.T) {
	for _, body := range []string{"null", "{}", `{"status":"unknown"}`} {
		t.Run(body, func(t *testing.T) {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				writeResponse(t, w, body)
			}))
			defer s.Close()
			w := NewWorker(NewClient(s.URL, "env"), nil, Config{})
			want := "missing or unknown session status"
			if body == "null" {
				want = "empty session response"
			}
			if live, coordinator, err := w.sessionLive(t.Context(), "s"); err == nil || !strings.Contains(err.Error(), want) || live || coordinator {
				t.Errorf("incomplete state interpreted as live=%t coordinator=%t err=%v", live, coordinator, err)
			}
		})
	}
}
