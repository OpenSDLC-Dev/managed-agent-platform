package acceptance

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/queue"
	"github.com/anthropics/anthropic-sdk-go"
)

// Drive one real queue claim at a time. A second HTTP attempt before the
// first block is still the same model turn. After a block starts there
// must be no second attempt, even if a complete tool block was received.
func TestFullTopologyBrainStreamRecovery(t *testing.T) {
	success := sseTurn{text: "recovered", stop: "end_turn"}
	opening := sseTurn{fault: openingError, text: "discard", stop: "end_turn"}
	for _, tc := range []struct {
		name          string
		turns         []sseTurn
		attempts      int
		diagnostic    string
		gatewayStatus []int
	}{
		{name: "opening-retry", turns: []sseTurn{opening, success}, attempts: 2},
		{name: "opening-exhausted", turns: []sseTurn{opening, opening, success}, attempts: 2, diagnostic: "injected stream failure"},
		{
			// A delegated model call can only settle once. The adapter retries,
			// but the gateway refuses a new quote for the same settled claim.
			name: "settled-claim", turns: []sseTurn{opening, success}, attempts: 1,
			gatewayStatus: []int{http.StatusOK, http.StatusBadRequest}, diagnostic: "Session budget reached",
		},
		{
			name: "after-text", turns: []sseTurn{{fault: afterText, text: "partial", stop: "end_turn"}, success},
			attempts: 1, gatewayStatus: []int{http.StatusOK}, diagnostic: "injected stream failure",
		},
		{
			name: "cut-after-tool", turns: []sseTurn{{fault: cutAfterTool, toolName: "bash", toolID: "toolu_eof", toolInput: `{"command":"echo unexpected"}`, stop: "tool_use"}, success},
			attempts: 1, gatewayStatus: []int{http.StatusOK}, diagnostic: "before message_stop",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			route := directRoute
			if len(tc.gatewayStatus) != 0 {
				route = delegatedRoute
			}
			f := newBYOCTopology(t, route, tc.turns)
			f.send(t, "Begin.")
			f.runTurn(t)
			f.checkSettled(t)
			calls := f.upstream.recordedCalls()
			if len(calls) != tc.attempts {
				t.Fatalf("upstream attempts = %d, want %d", len(calls), tc.attempts)
			}
			if len(calls) == 2 && calls[0].Body != calls[1].Body {
				t.Fatal("opening retry changed the Messages request")
			}
			if len(tc.gatewayStatus) != 0 {
				ctx, cancel := context.WithTimeout(f.ctx, 10*time.Second)
				defer cancel()
				var statuses []int
				for _, row := range waitUsageRows(ctx, t, f.usage, f.id, len(tc.gatewayStatus)) {
					statuses = append(statuses, row.Status)
				}
				slices.Sort(statuses)
				if !slices.Equal(statuses, tc.gatewayStatus) {
					t.Fatalf("gateway status codes = %v, want %v", statuses, tc.gatewayStatus)
				}
				var charges int
				if err := f.pool.QueryRow(f.ctx, "SELECT count(*) FROM session_cost_entries WHERE session_id=$1 AND kind='model' AND settled", f.id).Scan(&charges); err != nil || charges != 1 {
					t.Fatalf("settled model charges = %d, %v", charges, err)
				}
			}
			if tc.diagnostic != "" {
				if got := requireTerminalModelFailure(t, f.history(t)); !strings.Contains(got, tc.diagnostic) {
					t.Fatalf("failure diagnostic = %q, want %q", got, tc.diagnostic)
				}
				return
			}
			f.requireAnswer(t, []string{"session.status_running", "session.thread_status_running", "user.message"}, success.text)
		})
	}
}

// Release a fully formed tool call while another Brain holds the same
// model work item. A check for a live expiry alone would accept it.
func TestFullTopologyBrainLeaseTakeover(t *testing.T) {
	ready, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	resume := sync.OnceFunc(func() { close(release) })
	f := newBYOCTopology(t, delegatedRoute, []sseTurn{
		{toolID: "toolu_stale", toolName: "bash", toolInput: `{"command":"echo stale"}`, stop: "tool_use", afterBlock: func() {
			close(ready)
			<-release
		}},
		{text: "replacement", stop: "end_turn", afterBlock: func() {
			resume()
			<-done
		}},
	})
	f.send(t, "One turn.")
	var oldErr error
	go func() {
		defer close(done)
		_, oldErr = f.newBrain().RunOnce(f.ctx)
	}()
	defer func() { resume(); <-done }()
	select {
	case <-ready:
	case <-done:
		t.Fatalf("first Brain exited before streaming: %v", oldErr)
	case <-f.ctx.Done():
		t.Fatal(f.ctx.Err())
	}
	var workID string
	var generation int64
	if err := f.pool.QueryRow(f.ctx, `UPDATE work_items SET lease_expires_at=clock_timestamp()-interval '1 second'
		WHERE session_id=$1 AND kind='model_turn' AND state='active' AND lease_expires_at>clock_timestamp()
		RETURNING id,claim_generation`, f.id).Scan(&workID, &generation); err != nil {
		t.Fatalf("expire first Brain's lease: %v", err)
	}
	f.runTurn(t)
	select {
	case <-release:
	default:
		t.Fatal("replacement never reached the streaming barrier")
	}
	<-done
	if !errors.Is(oldErr, queue.ErrLeaseLost) {
		t.Fatalf("stale Brain: %v, want lost lease", oldErr)
	}
	f.checkSettled(t)
	var replacement bool
	if err := f.pool.QueryRow(f.ctx, `SELECT claim_generation > $2 AND state='stopped' FROM work_items WHERE id=$1`, workID, generation).Scan(&replacement); err != nil || !replacement {
		t.Fatalf("replacement did not settle the original work item: %v", err)
	}
	if n := len(f.upstream.recordedCalls()); n != 2 {
		t.Fatalf("upstream attempts = %d, want two", n)
	}
	// The first span remains open. Only the replacement may publish a
	// message, close its own span, or finish the session.
	f.requireAnswer(t, []string{
		"session.status_running", "session.thread_status_running", "user.message", "span.model_request_start",
		"session.thread_status_rescheduled", "session.status_rescheduled",
		"session.status_running", "session.thread_status_running",
	}, "replacement")
}

func (f *byocTopology) send(t *testing.T, text string) {
	t.Helper()
	if _, err := f.client.Beta.Sessions.Events.Send(f.ctx, f.id, anthropic.BetaSessionEventSendParams{
		Events: []anthropic.BetaManagedAgentsEventParamsUnion{message(text)},
	}); err != nil {
		t.Fatal(err)
	}
}

func (f *byocTopology) runTurn(t *testing.T) {
	t.Helper()
	if found, err := f.newBrain().RunOnce(f.ctx); err != nil || !found {
		t.Fatalf("run model turn: found=%v err=%v", found, err)
	}
}

func (f *byocTopology) history(t *testing.T) []anthropic.BetaManagedAgentsSessionEventUnion {
	t.Helper()
	page, err := f.client.Beta.Sessions.Events.List(f.ctx, f.id, anthropic.BetaSessionEventListParams{Limit: anthropic.Int(100)})
	if err != nil {
		t.Fatal(err)
	}
	if page.NextPage != "" {
		t.Fatal("unexpected second page of session events")
	}
	return page.Data
}

func (f *byocTopology) requireAnswer(t *testing.T, prefix []string, text string) {
	t.Helper()
	history := f.history(t)
	var types []string
	for _, event := range history {
		types = append(types, event.Type)
	}
	want := append(prefix, "span.model_request_start", "agent.message", "span.model_request_end",
		"session.thread_status_idle", "session.usage", "session.status_idle")
	if !slices.Equal(types, want) {
		t.Fatalf("stored events = %v, want %v", types, want)
	}
	turn := history[len(prefix):]
	if blocks := turn[1].AsAgentMessage().Content; len(blocks) != 1 || blocks[0].Text != text {
		t.Fatalf("response: %s, want %q", turn[1].RawJSON(), text)
	}
	end := turn[2].AsSpanModelRequestEnd()
	if end.IsError || end.ModelRequestStartID != turn[0].ID || turn[5].AsSessionStatusIdle().StopReason.Type != "end_turn" {
		t.Fatalf("model settlement: %s %s", end.RawJSON(), turn[5].RawJSON())
	}
}

func (f *byocTopology) checkSettled(t *testing.T) {
	t.Helper()
	var pending int
	if err := f.pool.QueryRow(f.ctx, "SELECT count(*) FROM work_items WHERE session_id=$1 AND state <> 'stopped'", f.id).Scan(&pending); err != nil || pending != 0 {
		t.Fatalf("unfinished work = %d, %v", pending, err)
	}
}
