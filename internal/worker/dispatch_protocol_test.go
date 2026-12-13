package worker

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	sdk "github.com/anthropics/anthropic-sdk-go"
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
