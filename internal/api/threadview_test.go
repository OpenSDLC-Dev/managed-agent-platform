package api_test

import (
	"encoding/json"
	"maps"
	"net/http"
	"reflect"
	"testing"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
)

// The self_hosted view rule (plan 35 decision 13 i): a BYOC worker reads the
// session view and nothing else, so on a self_hosted session that view also
// carries every child thread's tool call and the results answering it. Cloud
// sessions keep the condensed view.

// childToolCalls plants, on one child thread of sid, the allow-policy call a
// worker must run, the worker's answer, the platform's synthesized answer,
// and an MCP call no worker ever runs.
func childToolCalls(t *testing.T, s *tserver, sid string) (child, use, workerRes, agentRes, mcpUse string) {
	t.Helper()
	child = insertChild(t, s, sid, "running")
	tid := domain.ID(child)
	use = appendOn(t, s, sid, tid, false, domain.EventAgentToolUse, allowBashCall)
	workerRes = appendOn(t, s, sid, tid, false, domain.EventUserToolResult,
		`{"tool_use_id":"`+use+`","content":[{"type":"text","text":"ok"}],"is_error":false,"session_thread_id":null}`)
	agentRes = appendOn(t, s, sid, tid, false, domain.EventAgentToolResult,
		`{"tool_use_id":"`+use+`","content":[{"type":"text","text":"interrupted"}],"is_error":true}`)
	mcpUse = appendOn(t, s, sid, tid, false, domain.EventAgentMCPToolUse,
		`{"name":"mcp__docs__search","input":{},"session_thread_id":null}`)
	return child, use, workerRes, agentRes, mcpUse
}

// eventsByID reads an events list and keys it by event id.
func eventsByID(t *testing.T, s *tserver, path string) map[string]map[string]any {
	t.Helper()
	status, res := s.do(http.MethodGet, path, nil)
	if status != http.StatusOK {
		t.Fatalf("GET %s: %d %v", path, status, res)
	}
	out := map[string]map[string]any{}
	for _, ev := range listData(t, res) {
		id, _ := ev["id"].(string)
		out[id] = ev
	}
	return out
}

func TestSelfHostedSessionViewCarriesChildToolCalls(t *testing.T) {
	s := newTestServer(t)
	sid := selfHostedSession(t, s)
	primary := domain.PrimaryThreadID(domain.ID(sid)).String()
	st := s.stream(t, "/v1/sessions/"+sid+"/events/stream")
	child, use, workerRes, agentRes, mcpUse := childToolCalls(t, s, sid)

	// The session view and the primary thread's are the same surface.
	for _, path := range []string{"/v1/sessions/" + sid + "/events", "/v1/sessions/" + sid + "/threads/" + primary + "/events"} {
		view := eventsByID(t, s, path)
		if ev := view[use]; ev == nil || ev["session_thread_id"] != child {
			t.Errorf("%s: the child's call = %v, want it carrying session_thread_id %s", path, ev, child)
		}
		if ev := view[workerRes]; ev == nil || ev["session_thread_id"] != child {
			t.Errorf("%s: the worker's result = %v, want it carrying session_thread_id %s", path, ev, child)
		}
		// agent.tool_result has no session_thread_id on the wire (absent at
		// anthropic-sdk-go v1.70.1 — betasessionevent.go
		// BetaManagedAgentsAgentToolResultEvent.SessionThreadID), so it is
		// rendered without one.
		ev := view[agentRes]
		if ev == nil {
			t.Errorf("%s: the platform's result is missing from the view", path)
		} else if _, ok := ev["session_thread_id"]; ok {
			t.Errorf("%s: the platform's result renders session_thread_id: %v", path, ev)
		}
		if _, ok := view[mcpUse]; ok {
			t.Errorf("%s: the child's MCP call reached the session view", path)
		}
	}

	// The child's own surface is unchanged: its rows, the stored null omitted
	// as the reference omits it (#674).
	own := eventsByID(t, s, "/v1/sessions/"+sid+"/threads/"+child+"/events")
	if len(own) != 4 {
		t.Errorf("the child's own view holds %d events, want its four", len(own))
	}
	if ev := own[use]; ev == nil {
		t.Errorf("the child's call is missing from its own view")
	} else if _, ok := ev["session_thread_id"]; ok {
		t.Errorf("the child's call on its own view = %v, want no session_thread_id", ev)
	}

	// The stream widens with the list — it rebuilds its own query per wake.
	for _, want := range []struct{ id, typ string }{
		{use, "agent.tool_use"}, {workerRes, "user.tool_result"}, {agentRes, "agent.tool_result"},
	} {
		f := st.next(t)
		if f.name != want.typ || f.data["id"] != want.id {
			t.Fatalf("stream frame = %q %v, want %s %s", f.name, f.data, want.typ, want.id)
		}
	}
}

func TestCloudSessionViewOmitsChildToolCalls(t *testing.T) {
	s := newTestServer(t)
	sid := eventsFixture(t, s)
	st := s.stream(t, "/v1/sessions/"+sid+"/events/stream")
	_, use, workerRes, agentRes, mcpUse := childToolCalls(t, s, sid)

	base := "/v1/sessions/" + sid
	primary := domain.PrimaryThreadID(domain.ID(sid)).String()
	for _, path := range []string{base + "/events", base + "/threads/" + primary + "/events"} {
		view := eventsByID(t, s, path)
		for _, id := range []string{use, workerRes, agentRes, mcpUse} {
			if ev, ok := view[id]; ok {
				t.Errorf("%s carries the child row %v", path, ev)
			}
		}
	}

	// A row the view does keep is the barrier: the stream reaches it without
	// having emitted any of the child's.
	marker := appendOn(t, s, sid, "", false, domain.EventAgentMessage, `{"content":[{"type":"text","text":"done"}]}`)
	if f := st.next(t); f.data["id"] != marker {
		t.Errorf("the cloud stream's first frame = %q %v, want the primary's message", f.name, f.data)
	}
}

// Session and primary pages agree even for replies to a child's calls.
// Match the child's reply by its call ID. Its event ID and the timestamps
// can differ across views in the recordings (2026-09-19-custom-mixed-tools).
func checkChildReplyViews(t *testing.T, s *tserver, sid, child, callBody string, sent map[string]any, echo []map[string]any) {
	t.Helper()
	if len(echo) != 1 || echo[0]["session_thread_id"] != child {
		t.Fatalf("expected one reply for %s, got %v", child, echo)
	}
	thread := func(id string) []map[string]any {
		t.Helper()
		code, body := s.do(http.MethodGet, "/v1/sessions/"+sid+"/threads/"+id+"/events?limit=1000", nil)
		if code != http.StatusOK {
			t.Fatalf("thread %s: %d %v", id, code, body)
		}
		return listData(t, body)
	}
	session := eventList(t, s, sid)
	primary := thread(domain.PrimaryThreadID(domain.ID(sid)).String())
	if !reflect.DeepEqual(primary, session) {
		t.Fatalf("primary list %v differs from session %v", primary, session)
	}

	// Build expectations from the fixture and request. All the HTTP
	// responses use eventWire and could otherwise agree on a wrong value.
	link, use := "tool_use_id", "agent.tool_use"
	if sent["type"] == "user.custom_tool_result" {
		link, use = "custom_tool_use_id", "agent.custom_tool_use"
	}
	callID := sent[link].(string)
	var call map[string]any
	if err := json.Unmarshal([]byte(callBody), &call); err != nil {
		t.Fatal(err)
	}
	call["id"], call["type"] = callID, use
	delete(call, "session_thread_id")
	reply := maps.Clone(sent)
	if sent["type"] != "user.tool_confirmation" {
		// Both fixture results omit is_error, which renders as null.
		reply["is_error"] = nil
	}
	pair := func(rows []map[string]any) []map[string]any {
		t.Helper()
		var found []map[string]any
		for _, ev := range rows {
			if ev["id"] == callID || (ev["type"] == sent["type"] && ev[link] == callID) {
				if stamp(t, ev["processed_at"]).IsZero() {
					t.Fatalf("zero processing time for %v", ev)
				}
				item := maps.Clone(ev)
				delete(item, "processed_at")
				found = append(found, item)
			}
		}
		if len(found) != 2 || found[0]["type"] != use || found[1]["type"] != sent["type"] {
			t.Fatalf("expected call %s followed by its reply, got %v", callID, found)
		}
		id, _ := found[1]["id"].(string)
		if !domain.WellFormedID(id, domain.PrefixEvent) || id == callID {
			t.Fatalf("invalid reply ID %q for call %s", id, callID)
		}
		return found
	}
	shared, own := pair(session), pair(thread(child))
	// These fixtures consume the reply immediately. Our POST stamps it
	// even on confirmations, where the recordings omitted processed_at.
	posted := maps.Clone(echo[0])
	if stamp(t, posted["processed_at"]).IsZero() {
		t.Fatalf("zero processing time for posted reply %v", posted)
	}
	delete(posted, "processed_at")
	if !reflect.DeepEqual(posted, shared[1]) {
		t.Fatalf("echo %v does not match listed reply %v", posted, shared[1])
	}
	delete(shared[1], "id")
	delete(own[1], "id")
	for i, want := range []map[string]any{call, reply} {
		if !reflect.DeepEqual(own[i], want) {
			t.Errorf("child row = %v, want %v", own[i], want)
		}
		want["session_thread_id"] = child
		if !reflect.DeepEqual(shared[i], want) {
			t.Errorf("session row = %v, want %v", shared[i], want)
		}
	}
}

func TestChildWorkerReplyViews(t *testing.T) {
	s := newTestServer(t)
	sid := selfHostedSession(t, s)
	child := insertChild(t, s, sid, "idle")
	call := appendOn(t, s, sid, domain.ID(child), false, domain.EventAgentToolUse, allowBashCall)
	setThread(t, s, child, "idle", `{"type":"requires_action","event_ids":["`+call+`"]}`)
	reply := map[string]any{
		"type": "user.tool_result", "tool_use_id": call, "content": []any{map[string]any{"type": "text", "text": "done"}},
	}
	echo := sendEventsAs(t, s, workerAuth(t, s, sid), sid, reply)
	checkChildReplyViews(t, s, sid, child, allowBashCall, reply, echo)
}
