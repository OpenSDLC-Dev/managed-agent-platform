package docker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sandbox"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sandbox/sandboxtest"
)

func TestOnlyInitSessionNeedsCompleteEvidence(t *testing.T) {
	const inspect = `{"Id":"ours","State":{"Running":true,"Pid":12}}`
	const initOnly = `{"Titles":["PID","SID"],"Processes":[["23","12"],["12","12"]]}`
	for _, tc := range []struct {
		name, info, ps string
		idle           bool
	}{
		{"active init", inspect, initOnly, true},
		{"duplicate PID", inspect, `{"Titles":["PID","SID"],"Processes":[["12","12"],["12","12"]]}`, false},
		{"different container", strings.Replace(inspect, "ours", "other", 1), initOnly, false},
		{"stopped", strings.Replace(inspect, "true", "false", 1), initOnly, false},
		{"missing init PID", `{"Id":"ours","State":{"Running":true}}`, initOnly, false},
		{"active exec", `{"Id":"ours","State":{"Running":true,"Pid":12},"ExecIDs":["still-active"]}`, initOnly, false},
		{"outside session", inspect, `{"Titles":["PID","SID"],"Processes":[["12","12"],["24","24"]]}`, false},
		{"missing init row", inspect, `{"Titles":["PID","SID"],"Processes":[["23","12"]]}`, false},
		{"missing title", inspect, `{"Titles":["PID"],"Processes":[["12","12"]]}`, false},
		{"short row", inspect, `{"Titles":["PID","SID"],"Processes":[["12","12"],["23"]]}`, false},
		{"invalid PID", inspect, `{"Titles":["PID","SID"],"Processes":[["12","12"],["?","12"]]}`, false},
		{"truncated", inspect, initOnly[:len(initOnly)-1], false},
		{"unavailable", inspect, "refused", false},
		{"inspection unavailable", "refused", initOnly, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := fakeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
				var data string
				switch r.URL.Path {
				case "/containers/ours/json":
					data = tc.info
				case "/containers/ours/stats":
					data = `{"id":"ours","pids_stats":{"current":2}}`
				case "/containers/ours/top":
					if r.URL.Query().Get("ps_args") != "-eo pid,sid" {
						t.Error("unexpected process fields")
					}
					data = tc.ps
				default:
					t.Errorf("unexpected route %s", r.URL.Path)
				}
				if data == "refused" {
					http.Error(w, "no access", http.StatusForbidden)
					return
				}
				fmt.Fprint(w, data)
			})
			if got := p.attach("ours", "/workspace", "").onlyInitSession(t.Context()); got != tc.idle {
				t.Errorf("idle=%t, want %t", got, tc.idle)
			}
		})
	}
}

func TestOnlyInitSessionBoundsUnresponsiveDaemon(t *testing.T) {
	p := fakeDaemon(t, func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() })
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if p.attach("ours", "/workspace", "").onlyInitSession(ctx) || ctx.Err() != nil {
		t.Fatalf("did not leave time for the full check: %v", ctx.Err())
	}
}

func TestWaitIdleFallsBackWhenTopIsInconclusive(t *testing.T) {
	for _, tc := range []struct{ name, top string }{
		{"unavailable", ""},
		{"other session", `{"Titles":["PID","SID"],"Processes":[["12","12"],["13","13"]]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var checked atomic.Bool
			var reply atomic.Pointer[string]
			p := fakeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/containers/ours/json":
					fmt.Fprint(w, `{"Id":"ours","State":{"Running":true,"Pid":12}}`)
				case "/containers/ours/top":
					checked.Store(true)
					if tc.top == "" {
						http.Error(w, "not available", http.StatusForbidden)
						return
					}
					fmt.Fprint(w, tc.top)
				case "/containers/ours/exec":
					var cfg execConfig
					if err := json.NewDecoder(r.Body).Decode(&cfg); err != nil || len(cfg.Cmd) < 2 {
						t.Error("missing probe")
						http.Error(w, "invalid command", http.StatusBadRequest)
						return
					}
					_, f, ok := sandboxtest.Unwrap(cfg.Cmd[len(cfg.Cmd)-2])
					if !ok || !frameLabelled(f, "idle") {
						t.Error("expected framed idle check")
					}
					data := sandboxtest.Framed(f, sandbox.ExecResult{Stdout: "busy"}).Stdout
					reply.Store(&data)
					fmt.Fprint(w, `{"Id":"probe"}`)
				case "/exec/probe/start":
					if data := reply.Load(); data != nil {
						w.Write(frame(streamStdout, *data))
					} else {
						t.Error("no matching probe")
					}
				case "/exec/probe/json":
					fmt.Fprint(w, `{"Running":false,"ExitCode":0}`)
				default:
					t.Errorf("unexpected route %s", r.URL.Path)
				}
			})
			if err := p.attach("ours", "/workspace", "").WaitIdle(t.Context()); !errors.Is(err, sandbox.ErrSandboxBusy) {
				t.Fatalf("fallback missed the active writer: %v", err)
			}
			if !checked.Load() {
				t.Error("skipped the daemon check")
			}
		})
	}
}

func TestOnlyInitSessionChecksTheWholePopulation(t *testing.T) {
	const two = `{"id":"ours","pids_stats":{"current":2}}`
	const stable = `{"Titles":["PID","SID"],"Processes":[["12","12"],["23","12"]]}`
	for _, tc := range []struct {
		name, stats, second string
		idle                bool
	}{
		{"same PIDs in a different order", two, `{"Titles":["PID","SID"],"Processes":[["23","12"],["12","12"]]}`, true},
		{"one-shot without ID", `{"pids_stats":{"current":2}}`, stable, true},
		{"missing ID and count mismatch", `{"pids_stats":{"current":3}}`, stable, false},
		{"missing process", `{"id":"ours","pids_stats":{"current":3}}`, stable, false},
		{"unavailable count", `{"id":"ours"}`, stable, false},
		{"different ID", `{"id":"other","pids_stats":{"current":2}}`, stable, false},
		{"changed PIDs", two, `{"Titles":["PID","SID"],"Processes":[["12","12"],["24","12"]]}`, false},
		{"new session", two, `{"Titles":["PID","SID"],"Processes":[["12","12"],["23","23"]]}`, false},
		{"lost second response", two, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var scans atomic.Int32
			p := fakeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/containers/ours/json":
					fmt.Fprint(w, `{"Id":"ours","State":{"Running":true,"Pid":12}}`)
				case "/containers/ours/top":
					if scans.Add(1) == 1 {
						fmt.Fprint(w, stable)
					} else {
						fmt.Fprint(w, tc.second)
					}
				case "/containers/ours/stats":
					if scans.Load() != 1 || r.URL.Query().Get("one-shot") != "true" || r.URL.Query().Get("stream") != "false" {
						t.Error("expected a single count between snapshots")
					}
					fmt.Fprint(w, tc.stats)
				default:
					t.Errorf("unexpected route %s", r.URL.Path)
				}
			})
			if got := p.attach("ours", "/workspace", "").onlyInitSession(t.Context()); got != tc.idle {
				t.Errorf("idle=%v want %v", got, tc.idle)
			}
		})
	}
}
