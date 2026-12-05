package anthropic_test

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/provider"
)

const nightlyStreamError = `{"type":"error","error":{"type":"api_error","message":"Internal server error. Please retry your request. (500)"}}`

func TestOpeningStreamError(t *testing.T) {
	const transient = nightlyStreamError
	const overloaded = `{"type":"error","error":{"type":"overloaded_error","message":"try again later"}}`
	const invalid = `{"type":"error","error":{"type":"invalid_request_error","message":"bad input"}}`
	for _, tc := range []struct {
		name      string
		first     []string
		veto      bool
		repeat    bool
		wantCalls int32
		wantError string
	}{
		{name: "nightly error", first: []string{transient}, wantCalls: 2},
		{name: "overloaded endpoint", first: []string{overloaded}, wantCalls: 2},
		{name: "after message start", first: []string{endTurn[0], transient}, wantCalls: 2},
		{name: "persistent", first: []string{transient}, repeat: true, wantCalls: 2, wantError: "Internal server error"},
		{name: "invalid request", first: []string{invalid}, wantCalls: 1, wantError: "bad input"},
		{name: "retry veto", first: []string{transient}, veto: true, wantCalls: 1, wantError: "Internal server error"},
		{name: "after text", first: append(append([]string{}, endTurn[:3]...), transient), wantCalls: 1, wantError: "Internal server error"},
		{name: "open tool block", first: append(append([]string{}, openToolHead...), transient), wantCalls: 1, wantError: "Internal server error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			var requestBody atomic.Value
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := calls.Add(1)
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)
				}
				if n == 1 {
					requestBody.Store(string(body))
				} else if string(body) != requestBody.Load() {
					t.Error("retry changed the request body")
				}
				w.Header().Set("Content-Type", "text/event-stream")
				w.Header().Set("Retry-After-Ms", "1")
				frames := endTurn
				if n == 1 || tc.repeat {
					w.Header().Set(provider.ThinkingPrefixHeader, "unchecked")
					if tc.veto {
						w.Header().Set("X-Should-Retry", "false")
					}
					frames = tc.first
				}
				for _, frame := range frames {
					writeAnthropicFrame(w, frame)
				}
			}))
			t.Cleanup(srv.Close)
			done, err := generateDone(newAnthropicProvider(t, srv, 0), "read the manifest")
			if tc.wantError == "" {
				if err != nil || done.ThinkingAnyPrefix || done.Usage == nil || done.Usage.OutputTokens != 2 {
					t.Errorf("retry returned %+v, %v", done, err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.wantError) {
				t.Errorf("error = %v, want %q", err, tc.wantError)
			}
			if got := calls.Load(); got != tc.wantCalls {
				t.Errorf("upstream requests = %d, want %d", got, tc.wantCalls)
			}
		})
	}
}

func TestOpeningStreamErrorSharesTheHTTPRetryBudget(t *testing.T) {
	for _, firstHTTP := range []bool{true, false} {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Retry-After-Ms", "1")
			if first := calls.Add(1) == 1; first == firstHTTP {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = io.WriteString(w, `{"type":"error","error":{"type":"api_error","message":"unavailable"}}`)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			writeAnthropicFrame(w, nightlyStreamError)
		}))
		t.Cleanup(srv.Close)
		err := generateErr(t, newAnthropicProvider(t, srv, 0))
		if err == nil || calls.Load() != 2 {
			t.Fatalf("HTTP first = %v: %d requests, err = %v", firstHTTP, calls.Load(), err)
		}
		if !firstHTTP {
			var public interface{ SessionMessage() string }
			if !errors.As(err, &public) || public.SessionMessage() != "unavailable" {
				t.Errorf("missing endpoint diagnostic on HTTP refusal after replay: %v", err)
			}
		}
	}
}

func TestOpeningStreamErrorBackoffUsesTurnGuard(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Retry-After", "10")
		w.Header().Set("Content-Type", "text/event-stream")
		writeAnthropicFrame(w, nightlyStreamError)
	}))
	t.Cleanup(srv.Close)
	err := generateErr(t, newAnthropicProvider(t, srv, 250*time.Millisecond))
	if !errors.Is(err, provider.ErrStalled) || calls.Load() != 1 {
		t.Errorf("backoff under stall guard: %d requests, err = %v", calls.Load(), err)
	}
}
