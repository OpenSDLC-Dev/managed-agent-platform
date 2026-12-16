package worker

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	sdk "github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
)

func TestWorkerDispatchNegotiation(t *testing.T) {
	for _, mode := range []string{"unchanged-server", "unsupported-offer", "conflict", "lost-start", "wrong-receipt", "lost-result", "confirmed"} {
		t.Run(mode, func(t *testing.T) {
			var opted atomic.Bool
			var starts atomic.Int32
			legacy := mode == "unchanged-server" || mode == "unsupported-offer"
			wrapper := func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch {
					case isWorkLookup(r) && mode != "conflict":
						t.Error("unexpected stop check without a start conflict")
					case legacy && strings.HasSuffix(r.URL.Path, "/work/poll"):
						rr := httptest.NewRecorder()
						next.ServeHTTP(rr, r)
						rr.Header().Del(domain.WorkDispatchHeader)
						if mode == "unsupported-offer" {
							rr.Header().Set(domain.WorkDispatchHeader, "v2")
						}
						for k, v := range rr.Header() {
							w.Header()[k] = v
						}
						w.WriteHeader(rr.Code)
						_, _ = w.Write(rr.Body.Bytes())
						return
					case strings.HasSuffix(r.URL.Path, "/ack"):
						opted.Store(r.Header.Get(domain.WorkDispatchHeader) == domain.WorkDispatchVersion)
					case strings.HasSuffix(r.URL.Path, "/tool-start"):
						starts.Add(1)
						if mode == "conflict" || mode == "lost-start" || mode == "wrong-receipt" {
							rr := httptest.NewRecorder()
							next.ServeHTTP(rr, r)
							if rr.Code != 200 {
								t.Errorf("start: %d %s", rr.Code, rr.Body.String())
							}
							if mode == "conflict" {
								http.Error(w, "lost start reply", http.StatusConflict)
								return
							}
							if mode == "lost-start" {
								http.Error(w, "receipt unavailable", 502)
								return
							}
							w.Header().Set("Content-Type", "application/json")
							_, _ = w.Write([]byte(`{"tool_use_id":"different"}`))
							return
						}
					case mode == "lost-result" && r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/events"):
						http.Error(w, "no result delivered", 409)
						return
					}
					next.ServeHTTP(w, r)
				})
			}
			sb := &fakeSandbox{}
			h := newHarnessWrapped(t, sb, wrapper)
			h.suspend(t, writeUse("out.txt", "once"))
			h.enqueueWork(t)
			w, done := h.newWorker(Config{})
			cancel, errc := runWorker(w)
			defer cancel()
			waitDone(t, done)
			waitExit(t, cancel, errc)
			if opted.Load() == legacy || legacy && starts.Load() != 0 || !legacy && starts.Load() != 1 {
				t.Fatalf("opted=%v starts=%d", opted.Load(), starts.Load())
			}
			want := "once"
			if mode == "conflict" || mode == "lost-start" || mode == "wrong-receipt" {
				want = ""
			}
			if got := sb.files["/workspace/out.txt"]; got != want {
				t.Fatalf("write: %q, want %q", got, want)
			}
			if legacy || mode == "confirmed" {
				if got := h.results(t); len(got) != 1 || got[0].IsError || h.liveModelTurns(t) != 1 {
					t.Fatalf("results: %+v", got)
				}
				return
			}
			if len(h.results(t)) != 0 {
				t.Fatal("unexpected answer before reclaim")
			}
			if _, err := h.pool.Exec(t.Context(), `UPDATE work_items SET lease_expires_at=clock_timestamp()-interval '1 second' WHERE id=$1`, h.workID(t)); err != nil {
				t.Fatal(err)
			}
			// A fresh SDK poll must settle the unknown outcome before a
			// second worker can receive a lease for this call.
			item, err := h.client.Beta.Environments.Work.Poll(t.Context(), h.envID.String(), sdk.BetaEnvironmentWorkPollParams{})
			if err != nil || item != nil && item.ID != "" {
				t.Fatalf("reissued work: %+v %v", item, err)
			}
			h.wantUnknownWrite(t)
		})
	}
}

// The log can close one use between the pre-run read and the start POST.
// No lease expiry should be necessary to complete the next runnable use.
func TestWorkerDispatchLateAnswerLeavesSiblingRunnable(t *testing.T) {
	var starts atomic.Int32
	answer := make(chan func(context.Context) error, 1)
	wrap := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if isWorkLookup(r) {
				t.Error("a confirmed answer should not trigger a stop check")
			}
			if strings.HasSuffix(r.URL.Path, "/tool-start") && starts.Add(1) == 1 {
				if err := (<-answer)(r.Context()); err != nil {
					t.Errorf("closing first use: %v", err)
					http.Error(w, "failed answer", 500)
					return
				}
			}
			next.ServeHTTP(w, r)
		})
	}
	sb := &fakeSandbox{}
	h := newHarnessWrapped(t, sb, wrap)
	uses := h.suspend(t, writeUse("before.txt", "closed"), writeUse("after.txt", "once"))
	answer <- func(ctx context.Context) error { return h.answerAsPlatformErr(ctx, uses[0].ID) }
	h.enqueueWork(t)
	w, done := h.newWorker(Config{})
	cancel, errc := runWorker(w)
	defer cancel()
	waitDone(t, done)
	waitExit(t, cancel, errc)
	got := h.results(t)
	if starts.Load() != 2 || len(got) != 1 || got[0].ToolUseID != uses[1].ID.String() || got[0].IsError || sb.files["/workspace/before.txt"] != "" || sb.files["/workspace/after.txt"] != "once" || h.liveModelTurns(t) != 1 {
		t.Fatalf("starts=%d work=%s files=%v results=%v", starts.Load(), h.workState(t), sb.files, got)
	}
}

func isWorkLookup(r *http.Request) bool {
	return r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/work/") && !strings.HasSuffix(r.URL.Path, "/work/poll")
}

// A start can lose to a graceful stop on either side of the claim. Order the
// two requests explicitly, without relying on a particular scheduler.
func TestWorkerDispatchConflict(t *testing.T) {
	for _, mode := range []string{"before-claim", "after-claim", "active", "lost-lease", "gone", "unavailable", "id", "environment_id", "data", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			var logChecked sync.Once
			var starts, beats, reads, stops atomic.Int32
			claimed := make(chan struct{})
			checked := make(chan struct{})
			holdClaim := mode == "before-claim" || mode == "lost-lease"
			stop := mode == "before-claim" || mode == "after-claim"
			await := func(r *http.Request, ready <-chan struct{}) bool {
				t.Helper()
				select {
				case <-ready:
					return true
				case <-r.Context().Done():
				case <-time.After(5 * time.Second):
					t.Errorf("timed out at %s", r.URL.Path)
				}
				return false
			}
			wrap := func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					path := r.URL.Path
					switch {
					case strings.HasSuffix(path, "/heartbeat"):
						if beats.Add(1) != 1 {
							http.Error(w, "unexpected renewal", 412)
							return
						}
						if holdClaim {
							if !await(r, checked) {
								return
							}
							if mode == "lost-lease" {
								http.Error(w, "lost lease", 412)
								return
							}
						}
						next.ServeHTTP(w, r)
						close(claimed)
						return
					case strings.HasSuffix(path, "/tool-start"):
						starts.Add(1)
						if !holdClaim && !await(r, claimed) {
							return
						}
						if !stop {
							http.Error(w, "conflict", http.StatusConflict)
							return
						}
						req := httptest.NewRequest(http.MethodPost, strings.TrimSuffix(path, "/tool-start")+"/stop", strings.NewReader("{}"))
						req.Header = r.Header.Clone()
						rec := httptest.NewRecorder()
						next.ServeHTTP(rec, req)
						if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"state":"stopping"`) {
							t.Errorf("graceful stop: %d %s", rec.Code, rec.Body.String())
						}
						rec = httptest.NewRecorder()
						next.ServeHTTP(rec, r)
						if rec.Code != http.StatusConflict {
							t.Errorf("start: %d %s", rec.Code, rec.Body.String())
						}
						relay(w, rec)
						return
					case r.Method == http.MethodGet && strings.HasSuffix(path, "/events") && starts.Load() > 0:
						logChecked.Do(func() { close(checked) })
					case isWorkLookup(r):
						reads.Add(1)
						switch mode {
						case "gone":
							http.Error(w, "gone", 404)
							return
						case "unavailable":
							http.Error(w, "unavailable", 503)
							return
						case "cancel":
							cancel()
							select {
							case <-r.Context().Done():
							case <-time.After(5 * time.Second):
								t.Error("work lookup outlived worker cancellation")
							}
							return
						case "id", "environment_id", "data":
							rec := httptest.NewRecorder()
							next.ServeHTTP(rec, r)
							var body map[string]any
							if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || rec.Code != 200 {
								t.Errorf("work lookup: %d %s", rec.Code, rec.Body.String())
								return
							}
							body["state"] = "stopping"
							if mode == "data" {
								body[mode] = map[string]string{"id": "different", "type": "session"}
							} else {
								body[mode] = "different"
							}
							w.Header().Set("Content-Type", "application/json")
							_ = json.NewEncoder(w).Encode(body)
							return
						}
					case strings.HasSuffix(path, "/stop"):
						stops.Add(1)
					}
					next.ServeHTTP(w, r)
				})
			}
			sb := &fakeSandbox{}
			h := newHarnessWrapped(t, sb, wrap)
			h.suspend(t, writeUse("out.txt", "once"))
			h.enqueueWork(t)
			w, _ := h.newWorker(Config{HeartbeatInterval: time.Minute})
			work, parent, err := w.pollAck(ctx, func(string) bool { return true })
			if err != nil || work == nil || !work.reportsDispatch {
				t.Fatalf("expected a negotiated handout: %v", err)
			}
			if w.handleItem(ctx, work, parent) {
				t.Fatal("unexpected backoff for a dispatch conflict")
			}
			if (ctx.Err() != nil) != (mode == "cancel") {
				t.Fatalf("worker cancellation: %v", ctx.Err())
			}
			if starts.Load() != 1 || beats.Load() != 1 || len(h.results(t)) != 0 {
				t.Fatalf("starts=%d beats=%d results=%d", starts.Load(), beats.Load(), len(h.results(t)))
			}
			if _, ran := sb.files["/workspace/out.txt"]; ran {
				t.Fatal("ran the tool after a refused start")
			}
			wantReads := int32(1)
			if holdClaim {
				wantReads = 0
			}
			if reads.Load() != wantReads {
				t.Errorf("work lookups=%d, want %d", reads.Load(), wantReads)
			}
			wantState, wantStops := "active", int32(0)
			if stop {
				wantState, wantStops = "stopped", 1
			} else if mode == "lost-lease" {
				wantState = "starting"
			}
			var queued int32
			if err := h.pool.QueryRow(t.Context(), "SELECT count(*) FROM work_items WHERE session_id=$1 AND kind='tool_exec' AND state='queued'", h.sid.String()).Scan(&queued); err != nil || queued != wantStops {
				t.Errorf("rearmed items=%d want %d: %v", queued, wantStops, err)
			}
			if state := h.workState(t); stops.Load() != wantStops || state != wantState {
				t.Fatalf("force stops=%d state=%s, want %d %s", stops.Load(), state, wantStops, wantState)
			}
		})
	}
}

// Exercise the SDK's actual retry path on a virtual clock. A 503 can
// arrive before or after we learn that a start was disputed.
func TestWorkerHeartbeatDispatchRetry(t *testing.T) {
	for _, mode := range []string{"claim", "renew", "retry-after", "backing-off", "disputed", "expiry", "legacy"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), 35*time.Second)
				defer cancel()
				signal := make(chan struct{})
				if mode == "legacy" {
					signal = nil
				}
				work := &workerClaim{BetaSelfHostedWork: &sdk.BetaSelfHostedWork{ID: "work_a", Data: sdk.BetaSessionWorkData{ID: "session_a"}}, reportsDispatch: signal != nil}
				start := time.Now()
				beats, reads := 0, 0
				client := sdk.NewClient(option.WithoutEnvironmentDefaults(), option.WithBaseURL("http://worker.invalid/"),
					option.WithMiddleware(func(r *http.Request, _ option.MiddlewareNext) (*http.Response, error) {
						h := http.Header{"Content-Type": {"application/json"}}
						reply := func(status int, body string) (*http.Response, error) {
							return &http.Response{Request: r, StatusCode: status, Header: h, Body: io.NopCloser(strings.NewReader(body))}, nil
						}
						switch r.Method + " " + r.URL.Path {
						case "GET /v1/environments/env_a/work/work_a":
							reads++
							return reply(200, `{"id":"work_a","environment_id":"env_a","state":"stopping","data":{"id":"session_a","type":"session"}}`)
						case "POST /v1/environments/env_a/work/work_a/heartbeat":
							beats++
							switch mode {
							case "disputed":
								if beats == 1 {
									close(signal)
									return reply(503, "{}")
								}
							case "backing-off":
								if beats == 1 {
									h.Set("Retry-After", "20")
									time.AfterFunc(time.Second, func() { close(signal) })
									return reply(503, "{}")
								}
							case "expiry":
								if beats == 1 {
									h.Set("Retry-After", "60")
									return reply(503, "{}")
								}
							case "renew":
								if beats == 1 {
									return reply(200, `{"state":"active","lease_extended":true,"ttl_seconds":2,"last_heartbeat":"2026-01-01T00:00:00Z"}`)
								}
								if beats == 2 {
									return reply(503, "{}")
								}
							case "retry-after":
								if beats == 1 {
									h.Set("Retry-After", "2")
									return reply(503, "{}")
								}
							case "claim", "legacy":
								if beats <= 2 {
									return reply(503, "{}")
								}
							}
							return reply(200, `{"state":"stopping","lease_extended":false}`)
						default:
							t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
							return nil, context.Canceled
						}
					}))
				w := NewWorker(client, nil, Config{WorkerID: "probe", EnvironmentID: "env_a"})
				exit, extended := w.heartbeat(ctx, cancel, work, newProgress(), signal)
				elapsed := time.Since(start)
				if mode == "expiry" {
					if exit != hbExitLeaseLost || extended || beats != 1 || reads != 0 || elapsed != heartbeatCap {
						t.Fatalf("expired lease: exit %v extended %v, %d beats and %d reads after %s", exit, extended, beats, reads, elapsed)
					}
					return
				}
				if exit != hbExitStopRequested || extended != (mode == "renew") {
					t.Fatalf("exit=%v extended=%v", exit, extended)
				}
				switch mode {
				case "disputed", "backing-off":
					if beats != 1 || reads != 1 || elapsed > time.Second {
						t.Fatalf("disputed start: %d beats and %d reads after %s", beats, reads, elapsed)
					}
				case "retry-after":
					if beats != 2 || reads != 0 || elapsed != 2*time.Second {
						t.Fatalf("server wait: %d beats and %d reads after %s", beats, reads, elapsed)
					}
				default:
					if beats != 3 || reads != 0 || elapsed <= 0 || elapsed >= 2*time.Second {
						t.Fatalf("recovery: %d beats and %d reads after %s", beats, reads, elapsed)
					}
				}
			})
		})
	}
}

func TestHeartbeatRetryWait(t *testing.T) {
	for _, tc := range []struct {
		header, value string
		attempt       int
		want          time.Duration
	}{
		{"Retry-After-Ms", "750", 1, 750 * time.Millisecond},
		{"X-Should-Retry", "false", 1, heartbeatCap},
		{"Retry-After", "1", 3, heartbeatCap},
	} {
		h := http.Header{}
		h.Set(tc.header, tc.value)
		err := &sdk.Error{Response: &http.Response{Header: h}}
		if got := heartbeatRetryWait(err, heartbeatCap, tc.attempt); got != tc.want {
			t.Errorf("%s=%s, failure %d: got %s want %s", tc.header, tc.value, tc.attempt, got, tc.want)
		}
	}
}
