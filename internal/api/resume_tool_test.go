package api_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/events"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/workspace"
	"github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
)

// Close a lost reply using the production log, including the private pause
// state. Tests go through the HTTP handler for every attempted wake.
func pauseToolThread(t *testing.T, s *tserver, session, thread string) string {
	t.Helper()
	ctx := workspace.WithID(t.Context(), workspace.Default)
	sid := domain.ID(session)
	use := appendOn(t, s, session, domain.ID(thread), thread != "", domain.EventAgentToolUse, allowBashCall)
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT 1 FROM sessions WHERE id=$1 FOR UPDATE`, session); err != nil {
		t.Fatal(err)
	}
	if err := events.StartTool(ctx, tx, sid, domain.ID(use), domain.EventAgentToolUse); err != nil {
		t.Fatal(err)
	}
	if paused, err := events.NewLog(s.pool).PauseDispatched(ctx, tx, sid, domain.EventAgentToolUse, events.UnknownTool{}); err != nil || !paused {
		t.Fatalf("pause: %v, %v", paused, err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	return use
}

func TestUnknownToolRequiresMessageToItsOwnThread(t *testing.T) {
	s := newTestServer(t)
	sid := eventsFixture(t, s)
	a, b := insertChild(t, s, sid, "running"), insertChild(t, s, sid, "running")
	use := pauseToolThread(t, s, sid, a)
	path := "/v1/sessions/" + sid + "/events"
	primary := domain.PrimaryThreadID(domain.ID(sid)).String()
	// An unrelated retries_exhausted is not a lost tool reply.
	exhausted := insertChild(t, s, sid, "idle")
	setThread(t, s, exhausted, "idle", `{"type":"retries_exhausted"}`)
	foreign := insertChild(t, s, eventsFixture(t, s), "idle")
	target := func(id string) map[string]any {
		ev := userMessage("Already applied. Check the file.")
		ev["session_thread_id"] = id
		return ev
	}
	reject := func(want int, evs ...map[string]any) {
		t.Helper()
		before := s.eventTypes(sid)
		status, body := s.do(http.MethodPost, path, map[string]any{"events": evs})
		if status != want || !slices.Equal(s.eventTypes(sid), before) {
			t.Fatalf("want atomic %d, got %d: %v", want, status, body)
		}
	}
	rejectRecovery := func(id string) {
		t.Helper()
		before := s.eventTypes(sid)
		checkPostRefusal(t, s, path, map[string]any{"events": []any{target(id)}}, "", "no-store")
		if !slices.Equal(s.eventTypes(sid), before) {
			t.Fatal("a rejected message changed the session")
		}
	}
	rejectRecovery(b)
	reject(400, target(primary))
	rejectRecovery(exhausted)
	reject(404, target(foreign))
	reject(400, confirm(use, "allow", nil))
	reject(400, target(a), target(b))
	echo := sendEvents(t, s, sid, userMessage("For the coordinator only."))[0]
	if _, named := echo["session_thread_id"]; named || s.threadOf(t, echo["id"].(string)) != "" || s.threadStatus(t, a) != "idle" || !slices.Equal(s.liveTurns(t, sid), []string{""}) {
		t.Fatalf("ordinary message routed incorrectly: %v, turns %v", echo, s.liveTurns(t, sid))
	}
	// Use the unmodified SDK's extra-fields escape hatch for this extension.
	client := anthropic.NewClient(option.WithoutEnvironmentDefaults(), option.WithBaseURL(s.url), option.WithAPIKey(testKey))
	msg := anthropic.BetaManagedAgentsUserMessageEventParams{Type: "user.message", Content: []anthropic.BetaManagedAgentsUserMessageEventParamsContentUnion{{OfText: &anthropic.BetaManagedAgentsTextBlockParam{Type: "text", Text: "Already applied. Check the file."}}}}
	msg.SetExtraFields(map[string]any{"session_thread_id": a})
	reply, err := client.Beta.Sessions.Events.Send(t.Context(), sid, anthropic.BetaSessionEventSendParams{Events: []anthropic.BetaManagedAgentsEventParamsUnion{{OfUserMessage: &msg}}})
	if err != nil {
		t.Fatal(err)
	}
	if len(reply.Data) != 1 || reply.Data[0].Type != "user.message" || s.threadOf(t, reply.Data[0].ID) != a || !strings.Contains(reply.Data[0].RawJSON(), a) {
		t.Fatalf("reply: %s", reply.RawJSON())
	}
	if s.threadStatus(t, a) != "running" || s.threadStatus(t, b) != "running" || !slices.Equal(s.liveTurns(t, sid), []string{"", a}) {
		t.Fatalf("turns %v", s.liveTurns(t, sid))
	}
	rejectRecovery(a)
	var raw []byte
	if err := s.pool.QueryRow(t.Context(), `SELECT payload FROM events WHERE session_id=$1 AND type='session.error' AND cross_posted AND thread_id=$2`, sid, a).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var notice struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &notice); err != nil || !strings.Contains(notice.Error.Message, a) || !strings.Contains(notice.Error.Message, use) {
		t.Fatalf("child notice: %s, %v", raw, err)
	}
}

func TestUnknownToolChildCanResumeWhilePrimaryAwaitsApproval(t *testing.T) {
	s := newTestServer(t)
	sid := eventsFixture(t, s)
	primary := domain.PrimaryThreadID(domain.ID(sid)).String()
	ask := appendOn(t, s, sid, "", false, domain.EventAgentToolUse, askBashCall)
	setThread(t, s, primary, "idle", `{"type":"requires_action","event_ids":["`+ask+`"]}`)
	child := insertChild(t, s, sid, "running")
	pauseToolThread(t, s, sid, child)
	msg := userMessage("Continue the child only.")
	msg["session_thread_id"] = child
	echo := sendEvents(t, s, sid, msg, map[string]any{"type": "system.message", "content": []any{map[string]any{"type": "text", "text": "Stay on this thread."}}})
	if len(echo) != 2 || s.threadOf(t, echo[1]["id"].(string)) != child {
		t.Fatalf("system message routed away from child: %v", echo)
	}
	if s.threadStatus(t, primary) != "idle" || !slices.Equal(s.liveTurns(t, sid), []string{child}) {
		t.Fatalf("turns %v", s.liveTurns(t, sid))
	}
}

func TestUnknownToolPrimaryRejectsOutcomeWithoutMessage(t *testing.T) {
	s := newTestServer(t)
	sid := eventsFixture(t, s)
	pauseToolThread(t, s, sid, "")
	outcome := defineOutcome("New outcome", nil)
	status, body := s.do(http.MethodPost, "/v1/sessions/"+sid+"/events", map[string]any{"events": []any{outcome}})
	if status != http.StatusBadRequest || !strings.Contains(fmt.Sprint(body), "user.message") || len(s.liveTurns(t, sid)) != 0 {
		t.Fatalf("outcome without input: %d %v", status, body)
	}
	sendEvents(t, s, sid, userMessage("I checked."), outcome)
	if !slices.Equal(s.liveTurns(t, sid), []string{""}) {
		t.Fatalf("turns %v", s.liveTurns(t, sid))
	}
}

func TestUnknownToolConcurrentMessagesResumeChildExactlyOnce(t *testing.T) {
	s := newTestServer(t)
	sid := eventsFixture(t, s)
	child := insertChild(t, s, sid, "running")
	pauseToolThread(t, s, sid, child)
	msg := userMessage("Check first.")
	msg["session_thread_id"] = child
	const n = 6
	status := make(chan int, n)
	start := make(chan struct{})
	for range n {
		go func() {
			<-start
			res, err := s.roundTrip(t.Context(), http.MethodPost, "/v1/sessions/"+sid+"/events", map[string]any{"events": []any{msg}}, map[string]string{"x-api-key": testKey})
			if err != nil {
				t.Errorf("post: %v", err)
				status <- 0
				return
			}
			res.Body.Close()
			status <- res.StatusCode
		}()
	}
	close(start)
	successes := 0
	for range n {
		switch code := <-status; code {
		case 200:
			successes++
		case 400:
		default:
			t.Errorf("submit: %d", code)
		}
	}
	var count int
	if err := s.pool.QueryRow(t.Context(), `SELECT count(*) FROM events WHERE session_id=$1 AND thread_id=$2 AND type='user.message'`, sid, child).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if successes != 1 || count != 1 || !slices.Equal(s.liveTurns(t, sid), []string{child}) {
		t.Fatalf("successes=%d, messages=%d, turns=%v", successes, count, s.liveTurns(t, sid))
	}
}

func TestUnknownToolInterruptDoesNotReleasePause(t *testing.T) {
	s := newTestServer(t)
	sid := eventsFixture(t, s)
	a, b := insertChild(t, s, sid, "running"), insertChild(t, s, sid, "running")
	pauseToolThread(t, s, sid, a)
	pauseToolThread(t, s, sid, b)
	interrupt := func(tid string) map[string]any {
		return map[string]any{"type": "user.interrupt", "session_thread_id": tid}
	}
	sendEvents(t, s, sid, interrupt(a))
	var stop string
	if err := s.pool.QueryRow(t.Context(), `SELECT stop_reason->>'type' FROM session_threads WHERE id=$1 AND awaiting_tool_message`, a).Scan(&stop); err != nil || stop != "retries_exhausted" || len(s.liveTurns(t, sid)) != 0 {
		t.Fatalf("stop=%q %v, turns=%v", stop, err, s.liveTurns(t, sid))
	}
	msg := userMessage("Check first.")
	msg["session_thread_id"] = b
	extra := map[string]any{"type": "system.message", "content": []any{map[string]any{"type": "text", "text": "Do not duplicate."}}}
	echo := sendEvents(t, s, sid, interrupt(b), msg, extra)
	if len(echo) != 3 || s.threadOf(t, echo[2]["id"].(string)) != b || s.threadStatus(t, a) != "idle" || !slices.Equal(s.liveTurns(t, sid), []string{b}) {
		t.Fatalf("echo=%v, turns=%v", echo, s.liveTurns(t, sid))
	}
	msg["session_thread_id"] = a
	sendEvents(t, s, sid, msg)
	if !slices.Equal(s.liveTurns(t, sid), []string{b, a}) {
		t.Fatalf("turns=%v", s.liveTurns(t, sid))
	}
}

func TestUnknownToolNewChildMessageRetriesFailedMCPListings(t *testing.T) {
	s := newTestServer(t)
	sid := eventsFixture(t, s)
	child := insertChild(t, s, sid, "running")
	pauseToolThread(t, s, sid, child)
	sibling := insertChild(t, s, sid, "running")
	if _, err := s.pool.Exec(t.Context(), `INSERT INTO mcp_catalogs(session_id,thread_id,server_name,url,tools,status)
        VALUES ($1,$2,'ok','https://mcp.example/ok','[]','ready'),
               ($1,$2,'down','https://mcp.example/down','[]','failed'),
               ($1,$3,'sibling','https://mcp.example/sibling','[]','failed'),
               ($1,NULL,'primary','https://mcp.example/primary','[]','failed')`, sid, child, sibling); err != nil {
		t.Fatal(err)
	}
	msg := userMessage("Check the result now.")
	msg["session_thread_id"] = child
	sendEvents(t, s, sid, msg)
	if rows := catalogRows(t, s, sid); !slices.Equal(rows, []string{"ok", "primary", "sibling"}) {
		t.Fatalf("catalog after child message: %v", rows)
	}
}
