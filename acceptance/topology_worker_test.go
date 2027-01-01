package acceptance

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/platformclient"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sandbox"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/worker"
)

const (
	writePrompt  = "Append one byte, once."
	resumePrompt = "I checked the write. Continue without repeating it."
)

// The file, the public event log and the next Messages request are
// independent witnesses. A repeated command appends a second byte even
// when the control plane accepts just one answer for the call.
func TestFullTopologyBYOCRecovery(t *testing.T) {
	for _, tc := range []struct {
		name      string
		path      string
		commit    bool
		unknown   bool
		wantWrite bool
		wantPosts []string
	}{
		{name: "before-start", path: "/tool-start", wantWrite: true, wantPosts: []string{"ack", "tool-start", "events"}},
		{name: "after-start-commit", path: "/tool-start", commit: true, unknown: true},
		{name: "before-result-commit", path: "/events", unknown: true, wantWrite: true},
		{name: "after-result-commit", path: "/events", commit: true, wantWrite: true, wantPosts: []string{"ack"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newBYOCTopology(t, delegatedRoute, []sseTurn{
				{toolID: "toolu_once", toolName: "bash", toolInput: `{"command":"printf x >> /tmp/byoc-effect && cat /tmp/byoc-effect"}`, stop: "tool_use"},
				{text: "continued", stop: "end_turn"},
			})
			f.send(t, writePrompt)
			f.runTurn(t)
			oldID := f.loseWorker(t, tc.path, tc.commit)
			f.checkWrite(t, tc.path == "/events")
			f.raceWorkers(t, oldID, tc.wantPosts)

			var useID string
			for _, e := range f.history(t) {
				if e.Type == "agent.tool_use" {
					useID = e.ID
				}
			}
			if useID == "" {
				t.Fatal("no tool call")
			}
			// The old handout cannot start another effect. A late answer
			// for a closed use is a no-op, even after an unknown outcome.
			stale := worker.NewClient(f.control.URL, f.envKey)
			_, err := stale.ToolStart(f.ctx, f.envID, oldID, domain.ID(useID))
			var status *platformclient.Error
			if !errors.As(err, &status) || status.StatusCode != http.StatusNotFound {
				t.Fatalf("expired handout tool start: %v", err)
			}
			if err := stale.ToolResult(f.ctx, f.id, domain.ID(useID), "late answer", false); err != nil {
				t.Fatalf("post late answer: %v", err)
			}
			if tc.unknown {
				f.checkSettled(t)
				f.send(t, resumePrompt)
			}
			f.runTurn(t)
			f.checkSettled(t)
			f.checkContinuation(t, useID, tc.unknown)

			f.checkWrite(t, tc.wantWrite)
		})
	}
}

func (f *byocTopology) checkWrite(t *testing.T, wantWrite bool) {
	t.Helper()
	sb, err := f.sandbox.Attach(f.ctx, domain.ID(f.id))
	if err != nil {
		t.Fatal(err)
	}
	got, err := sb.ReadFile(f.ctx, "/tmp/byoc-effect")
	if !wantWrite {
		if !errors.Is(err, sandbox.ErrFileNotExist) {
			t.Fatalf("unexpected effect=%q, want no file: %v", got, err)
		}
		return
	}
	if err != nil || string(got) != "x" {
		t.Fatalf("side effect=%q, want exactly one byte: %v", got, err)
	}
}

func (f *byocTopology) loseWorker(t *testing.T, path string, commit bool) string {
	t.Helper()
	reached := make(chan struct{})
	release := make(chan struct{})
	defer close(release)
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, path) {
			f.control.Config.Handler.ServeHTTP(w, r)
			return
		}
		if hits.Add(1) != 1 {
			t.Errorf("worker repeated %s", path)
			http.Error(w, "unexpected repeat", http.StatusBadRequest)
			return
		}
		// Keep the reply off the wire until the original worker has
		// exited, optionally letting the real control plane commit first.
		if commit {
			rr := httptest.NewRecorder()
			f.control.Config.Handler.ServeHTTP(rr, r)
			if rr.Code != http.StatusOK {
				t.Errorf("commit %s: HTTP %d", path, rr.Code)
			}
		}
		close(reached)
		<-release
	}))
	t.Cleanup(srv.Close)
	stop := f.startWorker(t, srv.URL, "first")
	select {
	case <-reached:
	case <-f.ctx.Done():
		t.Fatalf("worker did not reach %s", path)
	}
	stop()

	var started bool
	var results, wantResults int
	if commit && path == "/events" {
		wantResults = 1
	}
	if err := f.pool.QueryRow(f.ctx, `SELECT
		(SELECT tool_dispatched FROM events WHERE session_id=$1 AND type='agent.tool_use'),
		count(*) FROM events WHERE session_id=$1 AND type='user.tool_result'`, f.id).Scan(&started, &results); err != nil {
		t.Fatal(err)
	}
	if started != (commit || path == "/events") || results != wantResults {
		t.Fatalf("after worker exit: tool dispatched=%v results=%d at %s (commit=%v)", started, results, path, commit)
	}
	var id string
	err := f.pool.QueryRow(f.ctx, `UPDATE work_items SET lease_expires_at=clock_timestamp()-interval '1 second'
		WHERE session_id=$1 AND kind='tool_exec' AND state IN ('starting','active')
		  AND dispatch_work_id=id AND lease_expires_at>clock_timestamp() RETURNING id`, f.id).Scan(&id)
	if err != nil {
		t.Fatalf("expire abandoned handout: %v", err)
	}
	return id
}

func (f *byocTopology) raceWorkers(t *testing.T, oldID string, wantPosts []string) {
	t.Helper()
	// Both pollers must be in flight before either can recover the lease.
	arrived := make(chan string, 2)
	release := make(chan struct{})
	var mu sync.Mutex
	var posts []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/work/poll") {
			select {
			case <-release:
			default:
				select {
				case arrived <- r.Header.Get("Anthropic-Worker-ID"):
				case <-r.Context().Done():
					return
				}
				select {
				case <-release:
				case <-r.Context().Done():
					return
				}
			}
		}
		// The API deduplicates answers. Count submissions before it does.
		if r.Method == http.MethodPost {
			switch op := path.Base(r.URL.Path); op {
			case "ack", "tool-start", "events":
				mu.Lock()
				posts = append(posts, op)
				mu.Unlock()
			}
		}
		f.control.Config.Handler.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	stopA := f.startWorker(t, srv.URL, "replacement-a")
	stopB := f.startWorker(t, srv.URL, "replacement-b")
	ctx, cancel := context.WithTimeout(f.ctx, 30*time.Second)
	defer cancel()
	seen := map[string]bool{}
	for range 2 {
		select {
		case name := <-arrived:
			seen[name] = true
		case <-ctx.Done():
			t.Fatalf("pollers not ready: %v", seen)
		}
	}
	close(release)
	if !seen["replacement-a"] || !seen["replacement-b"] {
		t.Fatalf("pollers: %v", seen)
	}

	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	var state, id string
	for {
		var count int
		if err := f.pool.QueryRow(ctx, `SELECT state,id,count(*) OVER () FROM work_items WHERE session_id=$1 AND kind='tool_exec'`, f.id).Scan(&state, &id, &count); err != nil {
			t.Fatal(err)
		}
		if count != 1 {
			t.Fatalf("tool work items=%d, want one", count)
		}
		if state == "stopped" {
			break
		}
		select {
		case <-tick.C:
		case <-ctx.Done():
			t.Fatalf("recovery stalled in %s", state)
		}
	}
	stopA()
	stopB()
	mu.Lock()
	defer mu.Unlock()
	if id == oldID || !slices.Equal(posts, wantPosts) {
		t.Fatalf("replacement handout=%s old=%s posts=%v want %v", id, oldID, posts, wantPosts)
	}
}

func (f *byocTopology) checkContinuation(t *testing.T, useID string, unknown bool) {
	t.Helper()
	var path []string
	wantTurn := replayedTurn{prompt: writePrompt, id: useID, isError: unknown}
	for _, e := range f.history(t) {
		switch e.Type {
		case "user.message":
			blocks := e.AsUserMessage().Content
			if len(blocks) != 1 || blocks[0].Type != "text" {
				t.Fatalf("unexpected user input: %s", e.RawJSON())
			}
			path = append(path, blocks[0].Text)
		case "span.model_request_start", "agent.tool_use", "span.model_request_end":
			path = append(path, e.Type)
		case "user.tool_result":
			path = append(path, e.Type)
			r := e.AsUserToolResult()
			if r.ToolUseID != useID || r.IsError != unknown || len(r.Content) != 1 {
				t.Fatalf("tool result: %s", e.RawJSON())
			}
			wantTurn.text = r.Content[0].Text
			if unknown && !strings.Contains(wantTurn.text, "may have taken effect") || !unknown && wantTurn.text != "x" {
				t.Fatalf("unexpected tool output: %q", wantTurn.text)
			}
		case "session.error":
			path = append(path, e.Type)
			n := e.AsSessionError().Error
			if n.Type != "unknown_error" || n.RetryStatus.Type != "terminal" ||
				!strings.Contains(n.Message, useID) || !strings.Contains(n.Message, "new message") {
				t.Fatalf("unexpected error: %s", e.RawJSON())
			}
		case "agent.message":
			path = append(path, e.Type)
			if blocks := e.AsAgentMessage().Content; len(blocks) != 1 || blocks[0].Text != "continued" {
				t.Fatalf("continued message: %s", e.RawJSON())
			}
		case "session.status_idle":
			path = append(path, string(e.AsSessionStatusIdle().StopReason.Type))
		case "session.status_terminated", "agent.tool_result":
			t.Fatalf("unexpected %s", e.Type)
		}
	}
	want := []string{writePrompt, "span.model_request_start", "agent.tool_use", "span.model_request_end", "requires_action", "user.tool_result"}
	if unknown {
		want = append(want, "session.error", "retries_exhausted", resumePrompt)
		wantTurn.followup = resumePrompt
	}
	want = append(want, "span.model_request_start", "agent.message", "span.model_request_end", "end_turn")
	if !slices.Equal(path, want) {
		t.Fatalf("session progression=%v, want %v", path, want)
	}
	calls := f.upstream.recordedCalls()
	if len(calls) != 2 || strings.Contains(calls[1].Body, "late answer") {
		t.Fatalf("invalid continuation after %d model requests", len(calls))
	}
	if replay := extractToolTurn(t, calls[1].Body, "bash"); replay != wantTurn {
		t.Fatalf("model replay=%+v, want %+v", replay, wantTurn)
	}
}
