package worker

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/platformclient"
	"go.opentelemetry.io/otel/codes"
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
			// A fresh poll must settle the unknown outcome before a
			// second worker can receive a lease for this call.
			item, _, err := h.client.Poll(t.Context(), h.envID.String(), "probe", 0)
			if err != nil || item != nil && item.ID != "" {
				t.Fatalf("reissued work: %+v %v", item, err)
			}
			h.wantUnknownWrite(t)
		})
	}
}

// Unlike a worker crash, a short response lets the lease loop decide what
// to do. Even a complete JSON receipt is uncertain until the HTTP body ends.
func TestWorkerCommittedResultWithShortReceipt(t *testing.T) {
	var posts atomic.Int32
	wrap := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/events") {
				next.ServeHTTP(w, r)
				return
			}
			posts.Add(1)
			rr := httptest.NewRecorder()
			next.ServeHTTP(rr, r)
			if rr.Code != http.StatusOK || !json.Valid(rr.Body.Bytes()) {
				t.Errorf("result receipt: HTTP %d %s", rr.Code, rr.Body)
			}
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Length", strconv.Itoa(rr.Body.Len()+1))
			writeResponse(t, w, rr.Body.String())
		})
	}
	h := newHarnessWrapped(t, &fakeSandbox{}, wrap)
	uses := h.suspend(t, writeUse("saved.txt", "once"))
	h.enqueueWork(t)
	w, done := h.newWorker(Config{})
	cancel, errc := runWorker(w)
	defer cancel()
	waitDone(t, done)
	waitExit(t, cancel, errc)
	if got := h.results(t); len(got) != 1 || got[0].IsError || got[0].ToolUseID != uses[0].ID.String() || h.liveModelTurns(t) != 1 {
		t.Fatalf("committed result: %+v", got)
	}
	if state := h.workState(t); posts.Load() != 1 || (state != "active" && state != "starting") {
		t.Fatalf("posts=%d state=%s, want a single submission left for recovery", posts.Load(), state)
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
	for _, mode := range []string{"before-claim", "after-claim", "active", "lost-lease", "gone", "unavailable", "accepted", "redirect", "id", "environment_id", "session_id", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			ended := recordSpans(t)
			var logChecked sync.Once
			var starts, beats, reads, stops atomic.Int32
			claimed := make(chan struct{})
			checked := make(chan struct{})
			holdClaim := mode == "before-claim" || mode == "lost-lease"
			stop := mode == "before-claim" || mode == "after-claim"
			unconfirmed := mode == "accepted" || mode == "redirect"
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
						if !stop && !unconfirmed {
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
						if !strings.HasSuffix(path, "/stop-status") || r.URL.Query().Get("session_id") == "" {
							t.Error("a worker cannot read a work item to confirm a stop")
							http.Error(w, "management only", http.StatusForbidden)
							return
						}
						reads.Add(1)
						switch mode {
						case "accepted", "redirect":
							// Keep the matching IDs and stop flag from the real response.
							rec := httptest.NewRecorder()
							next.ServeHTTP(rec, r)
							if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"stopping":true`) {
								t.Errorf("expected a pending stop: %d %s", rec.Code, rec.Body.String())
							}
							rec.Code = http.StatusAccepted
							if mode == "redirect" {
								rec.Code = http.StatusFound
							}
							relay(w, rec)
							return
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
						case "id", "environment_id", "session_id":
							rec := httptest.NewRecorder()
							next.ServeHTTP(rec, r)
							var body map[string]any
							if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || rec.Code != 200 {
								t.Errorf("work lookup: %d %s", rec.Code, rec.Body.String())
								return
							}
							body["stopping"] = true
							body[mode] = "different"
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
			wantCode := codes.Error
			if stop || mode == "lost-lease" || mode == "cancel" {
				wantCode = codes.Unset
			}
			if got := toolExecSpan(t, ended()).Status().Code; got != wantCode {
				t.Errorf("dispatch conflict span = %v, want %v", got, wantCode)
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
			} else if unconfirmed {
				wantState = "stopping"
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

// Exercise the worker's heartbeat retry path on a virtual clock. A 503 can
// arrive before or after we learn that a start was disputed.
func TestWorkerHeartbeatDispatchRetry(t *testing.T) {
	type beat struct {
		status         int
		body           string
		after, afterMS string
		block          bool
	}
	active := func(ttl string) beat {
		return beat{status: 200, body: `{"state":"active","lease_extended":true,"ttl_seconds":` + ttl + `,"last_heartbeat":"2026-01-01T00:00:00Z"}`}
	}
	stop := beat{status: 200, body: `{"state":"stopping","lease_extended":false}`}
	transient := beat{status: 503}
	hung := beat{block: true}
	for _, tc := range []struct {
		name                                string
		beats                               []beat
		legacy, extended, disputed, expired bool
		signalAfter                         time.Duration
		minTime, maxTime                    time.Duration
	}{
		{name: "claim", beats: []beat{transient, transient, stop}, minTime: 750 * time.Millisecond, maxTime: 2 * time.Second},
		{name: "legacy", beats: []beat{transient, transient, stop}, legacy: true, minTime: time.Second, maxTime: 2 * time.Second},
		{name: "renew", beats: []beat{active("2"), transient, stop}, extended: true, minTime: 1250 * time.Millisecond, maxTime: 1500 * time.Millisecond},
		// Only an explicit false can decline an active lease. An incomplete
		// reply must allow another beat before the worker decides to stop.
		{name: "missing-extension", beats: []beat{active("2"), {status: 200, body: `{"state":"active","last_heartbeat":"next","ttl_seconds":2}`}, stop}, extended: true, minTime: 1250 * time.Millisecond, maxTime: 1500 * time.Millisecond},
		{name: "null-extension", beats: []beat{active("2"), {status: 200, body: `{"state":"active","lease_extended":null,"last_heartbeat":"next","ttl_seconds":2}`}, stop}, extended: true, minTime: 1250 * time.Millisecond, maxTime: 1500 * time.Millisecond},
		{name: "recovered", beats: []beat{transient, transient, active("6"), transient, transient, stop}, extended: true, minTime: 4500 * time.Millisecond, maxTime: 6 * time.Second},
		{name: "retry-after", beats: []beat{{status: 503, after: "2"}, stop}, minTime: 2 * time.Second, maxTime: 2 * time.Second},
		{name: "backing-off", beats: []beat{{status: 503, after: "20"}}, disputed: true, signalAfter: time.Second, minTime: time.Second, maxTime: time.Second},
		{name: "disputed", beats: []beat{transient}, disputed: true},
		{name: "expiry", beats: []beat{{status: 503, after: "60"}}, expired: true, minTime: heartbeatCap, maxTime: heartbeatCap},
		{name: "claim-timeout", beats: []beat{{status: 503, after: "29"}, hung}, expired: true, minTime: heartbeatCap, maxTime: heartbeatCap},
		{name: "renew-timeout", beats: []beat{active("2"), {status: 503, afterMS: "750"}, hung}, extended: true, expired: true, minTime: 2 * time.Second, maxTime: 2 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), 65*time.Second)
				defer cancel()
				var signal chan struct{}
				if !tc.legacy {
					signal = make(chan struct{})
				}
				work := &workerClaim{Work: &platformclient.Work{ID: "work_a", Data: platformclient.WorkData{ID: "session_a"}}, reportsDispatch: !tc.legacy}
				start := time.Now()
				beats, reads := 0, 0
				client := platformclient.New("http://worker.invalid/", "synthetic-key", roundTripFunc(func(r *http.Request) (*http.Response, error) {
					h := http.Header{"Content-Type": {"application/json"}}
					response := func(status int, body string) (*http.Response, error) {
						return &http.Response{Request: r, StatusCode: status, Header: h, Body: io.NopCloser(strings.NewReader(body))}, nil
					}
					switch r.Method + " " + r.URL.Path {
					case "GET /v1/environments/env_a/work/work_a/stop-status":
						if r.URL.RawQuery != "session_id=session_a" {
							t.Fatalf("wrong stop query %q", r.URL.RawQuery)
						}
						reads++
						return response(200, `{"id":"work_a","environment_id":"env_a","stopping":true,"session_id":"session_a"}`)
					case "POST /v1/environments/env_a/work/work_a/heartbeat":
						if beats == len(tc.beats) {
							t.Fatalf("unexpected heartbeat %d after %s", beats+1, time.Since(start))
						}
						b := tc.beats[beats]
						beats++
						if tc.disputed {
							if tc.signalAfter == 0 {
								close(signal)
							} else {
								time.AfterFunc(tc.signalAfter, func() { close(signal) })
							}
						}
						if b.block {
							<-r.Context().Done()
							return nil, r.Context().Err()
						}
						if b.after != "" {
							h.Set("Retry-After", b.after)
						}
						if b.afterMS != "" {
							h.Set("Retry-After-Ms", b.afterMS)
						}
						if b.status == 503 {
							return response(503, "{}")
						}
						return response(b.status, b.body)
					default:
						t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
						return nil, context.Canceled
					}
				}))
				w := NewWorker(client, nil, Config{WorkerID: "probe", EnvironmentID: "env_a"})
				exit, extended := w.heartbeat(ctx, cancel, work, newProgress(), signal)
				elapsed := time.Since(start)
				wantExit, wantReads := hbExitStopRequested, 0
				if tc.expired {
					wantExit = hbExitLeaseLost
				}
				if tc.disputed {
					wantReads = 1
				}
				if exit != wantExit || extended != tc.extended || beats != len(tc.beats) || reads != wantReads || elapsed < tc.minTime || elapsed > tc.maxTime {
					t.Errorf("exit %v extended %v, %d beats and %d reads after %s, want %v %v, %d beats and %d reads in [%s, %s]", exit, extended, beats, reads, elapsed, wantExit, tc.extended, len(tc.beats), wantReads, tc.minTime, tc.maxTime)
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
		err := &platformclient.Error{Header: h}
		if got := heartbeatRetryWait(err, heartbeatCap, tc.attempt); got != tc.want {
			t.Errorf("%s=%s, failure %d: got %s want %s", tc.header, tc.value, tc.attempt, got, tc.want)
		}
	}
}
