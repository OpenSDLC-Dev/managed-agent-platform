package evals

import (
	"encoding/json"
	"testing"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/events"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/pgtest"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/transcript"
)

// TestMain starts Postgres for this tier. Exercise the real event log and
// transcript format without asking the model to reproduce a specific fault.
func checkDreamReadEvents(t *testing.T) {
	s := &stack{pool: pgtest.NewPool(t)}
	log := events.NewLog(s.pool)
	appendEvent := func(session, thread domain.ID, kind domain.EventType, payload any) domain.ID {
		t.Helper()
		body, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		appended, err := log.Append(t.Context(), session, []events.NewEvent{{Type: kind, Payload: body, ThreadID: thread}})
		if err != nil {
			t.Fatal(err)
		}
		return appended[0].ID
	}
	message := func(session domain.ID, text string) {
		appendEvent(session, "", domain.EventUserMessage, map[string]any{"content": []map[string]string{{"type": "text", "text": text}}})
	}
	const seed = "Remember for later: module 1's build id is BLD-1-cafe."
	input, _ := pgtest.NewSession(t, s.pool, "cloud")
	message(input, seed)
	rendered, err := transcript.RenderDream(t.Context(), log, input.String())
	if err != nil {
		t.Fatal(err)
	}
	session, _ := pgtest.NewSession(t, s.pool, "cloud")
	child := pgtest.NewChildThread(t, s.pool, session)
	pair := func(caller, result domain.ID, name string, failed any) {
		use := appendEvent(session, caller, domain.EventAgentToolUse, map[string]string{"name": name})
		appendEvent(session, result, domain.EventAgentToolResult, map[string]any{
			"tool_use_id": use.String(), "is_error": failed,
			"content": []map[string]string{{"type": "text", "text": string(rendered.Text)}},
		})
	}
	check := func(count int, child bool) {
		t.Helper()
		reads := newDreamReads(map[string]string{input.String(): seed})
		if err := s.observeDreamReads(t.Context(), session.String(), reads); err != nil {
			t.Fatal(err)
		}
		want := dreamRead{message: seed, returns: count, child: child}
		if got := *reads[input.String()]; got != want {
			t.Errorf("got %+v, want %+v", got, want)
		}
	}
	message(session, "Stage 1")
	pair("", "", "read", false)
	message(session, "Stage 2")
	pair(child, child, "read", true)
	pair(child, child, "read", nil)
	pair(child, child, "write", false)
	pair(child, "", "bash", false)
	check(0, false)
	pair(child, child, "read", false)
	check(1, true)
	message(session, "Stage 3")
	pair("", "", "bash", false)
	check(2, true)
}
