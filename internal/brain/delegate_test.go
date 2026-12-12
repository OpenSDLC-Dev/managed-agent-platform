package brain_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/api"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/api/apitest"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/events"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/pgtest"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/provider"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/queue"
)

// Settlement-executed delegation (plan 35 slice 4, decisions 6, 7 and 8): the
// six tools are resolved inside the transaction that commits the turn calling
// them, every call is answered in that same commit, and the commit schedules
// whatever the turn left to do — a spawned child's turn, a woken parent's, or
// the caller's own next one.

// roster makes the fixture session a coordinator over the named agents. The
// members carry the SessionThreadAgent shape the API writes
// (internal/api/roster.go), because a spawn stores a member's bytes as they
// are.
func (h *harness) roster(t *testing.T, names ...string) {
	t.Helper()
	members := make([]string, len(names))
	for i, n := range names {
		members[i] = fmt.Sprintf(`{"id":"agent_%s","type":"agent","version":1,"name":%q,"description":"",`+
			`"model":{"id":"fixture-model"},"system":"","tools":[],"mcp_servers":[],"skills":[]}`, n, n)
	}
	if _, err := h.pool.Exec(context.Background(),
		`UPDATE sessions SET resolved_agent = jsonb_set(resolved_agent, '{multiagent}', $2::jsonb)
		  WHERE id = $1`,
		h.sessionID.String(), `{"type":"coordinator","agents":[`+strings.Join(members, ",")+`]}`); err != nil {
		t.Fatalf("roster fixture: %v", err)
	}
}

// The two answers wait_for_agents can give, spelled out. They are what the
// probe inside the call decides, and — because the settlement's terminal
// branch chains on the same input either way — the only thing about a wait
// that a test can see and the chain cannot also produce.
const (
	waitStartedAnswer      = `{"message":"Wait started. Reports arrive as messages; do not conclude yet.","timed_out":false}`
	nothingToWaitForAnswer = `{"message":"No agents are running and no reports are pending.","timed_out":true}`
)

// toolCall is toolUseChunk with an input of the caller's choosing.
func toolCall(id, name, input string) provider.Chunk {
	return provider.Chunk{Kind: provider.KindToolUse, ToolUse: &provider.ToolUse{
		ID: id, Name: name, Input: json.RawMessage(input)}}
}

// liveTurns counts one thread's not-yet-finished model_turn items; the empty
// id is the primary's.
func (h *harness) liveTurns(t *testing.T, tid domain.ID) int {
	t.Helper()
	var n int
	if err := h.pool.QueryRow(context.Background(),
		`SELECT count(*) FROM work_items WHERE session_id = $1 AND kind = 'model_turn'
		   AND thread_id IS NOT DISTINCT FROM $2 AND state <> 'stopped'`,
		h.sessionID.String(), events.NullableThread(tid)).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

type childRow struct {
	id     domain.ID
	name   string
	status string
}

// children lists the session's child thread rows in creation order.
func (h *harness) children(t *testing.T) []childRow {
	t.Helper()
	rows, err := h.pool.Query(context.Background(),
		`SELECT id, agent_name, status FROM session_threads
		  WHERE session_id = $1 AND parent_thread_id IS NOT NULL ORDER BY created_at, id`,
		h.sessionID.String())
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []childRow
	for rows.Next() {
		var c childRow
		var id string
		if err := rows.Scan(&id, &c.name, &c.status); err != nil {
			t.Fatal(err)
		}
		c.id = domain.ID(id)
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// builtins offers the fixture agent the built-in toolset, so a call it makes
// is the platform's to run rather than a client-executed custom one.
func (h *harness) builtins(t *testing.T) {
	t.Helper()
	if _, err := h.pool.Exec(context.Background(),
		`UPDATE sessions SET resolved_agent = jsonb_set(resolved_agent, '{tools}',
		   '[{"type":"agent_toolset_20260401"}]'::jsonb) WHERE id = $1`, h.sessionID.String()); err != nil {
		t.Fatalf("builtins fixture: %v", err)
	}
}

// customTool declares one custom tool by name on the fixture agent, so a call
// to it stays client-executed. Several tests use an arbitrary name purely as a
// stand-in for "some tool call the client answers" and need it declared to
// keep exercising that lane rather than falling into #567's unoffered-name one.
func (h *harness) customTool(t *testing.T, name string) {
	t.Helper()
	def, err := json.Marshal([]map[string]any{{
		"type": "custom", "name": name, "description": "d",
		"input_schema": map[string]any{"type": "object"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.pool.Exec(context.Background(),
		`UPDATE sessions SET resolved_agent = jsonb_set(resolved_agent, '{tools}', $2::jsonb) WHERE id = $1`,
		h.sessionID.String(), def); err != nil {
		t.Fatalf("custom tool fixture: %v", err)
	}
}

// runningChild plants a child thread already running — what gives a
// wait_for_agents something to wait for.
func (h *harness) runningChild(t *testing.T) domain.ID {
	t.Helper()
	child := pgtest.NewChildThread(t, h.pool, h.sessionID)
	if _, err := h.pool.Exec(context.Background(),
		`UPDATE session_threads SET status = 'running' WHERE id = $1`, child.String()); err != nil {
		t.Fatal(err)
	}
	return child
}

type toolAnswer struct {
	text  string
	isErr bool
}

// answers reads every agent.tool_result on the log in order — the settlement's
// own answers to the delegation calls.
func (h *harness) answers(t *testing.T) []toolAnswer {
	t.Helper()
	evs, err := h.log.List(context.Background(), h.sessionID,
		events.ListQuery{Types: []string{string(domain.EventAgentToolResult)}})
	if err != nil {
		t.Fatal(err)
	}
	out := make([]toolAnswer, 0, len(evs))
	for _, ev := range evs {
		var p struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
			IsError bool `json:"is_error"`
		}
		if err := json.Unmarshal(ev.Body, &p); err != nil {
			t.Fatalf("tool result %s: %v", ev.ID, err)
		}
		a := toolAnswer{isErr: p.IsError}
		if len(p.Content) > 0 {
			a.text = p.Content[0].Text
		}
		out = append(out, a)
	}
	return out
}

// threadTypes lists the event types stored on one thread's own rows.
func (h *harness) threadTypes(t *testing.T, tid domain.ID) []string {
	t.Helper()
	evs, err := h.log.List(context.Background(), h.sessionID,
		events.ListQuery{Scope: events.ScopeThread, ThreadID: tid})
	if err != nil {
		t.Fatal(err)
	}
	out := make([]string, len(evs))
	for i, ev := range evs {
		out[i] = string(ev.Type)
	}
	return out
}

// wakeThenDelivery asserts a thread's own list reads, among its running events
// and its received rows, exactly want: a delivery that wakes the thread is
// written after the thread's running event, in processing order (#793 item 3).
func (h *harness) wakeThenDelivery(t *testing.T, tid domain.ID, want ...string) {
	t.Helper()
	var got []string
	for _, ty := range h.threadTypes(t, tid) {
		if ty == "session.thread_status_running" || ty == "agent.thread_message_received" {
			got = append(got, ty)
		}
	}
	if !slicesEq(got, want) {
		t.Errorf("thread %q reads %v, want %v", tid, got, want)
	}
}

// receivedTexts reads the messages delivered to one thread.
func (h *harness) receivedTexts(t *testing.T, tid domain.ID) []string {
	t.Helper()
	evs, err := h.log.List(context.Background(), h.sessionID, events.ListQuery{
		Scope: events.ScopeThread, ThreadID: tid,
		Types: []string{string(domain.EventAgentThreadMessageReceived)}})
	if err != nil {
		t.Fatal(err)
	}
	out := make([]string, len(evs))
	for i, ev := range evs {
		var p struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		}
		if err := json.Unmarshal(ev.Body, &p); err != nil {
			t.Fatal(err)
		}
		if len(p.Content) > 0 {
			out[i] = p.Content[0].Text
		}
	}
	return out
}

// The plan's headline shape: one turn, one commit. Three spawns and a wait
// leave three running threads with three queued turns, the four projection
// events each spawn owes, four answers, a parked coordinator — and no work
// item for any driver, because no driver can run a delegation call.
func TestCoordinatorSpawnsThreeAgentsAndParksInOneCommit(t *testing.T) {
	h := newHarness(t, [][]provider.Chunk{{
		toolCall("t1", "create_agent", `{"agent_name":"researcher","message":"find the papers"}`),
		toolCall("t2", "create_agent", `{"agent_name":"writer","message":"draft the summary"}`),
		toolCall("t3", "create_agent", `{"agent_name":"reviewer","message":"review the draft"}`),
		toolCall("t4", "wait_for_agents", `{}`),
		done("tool_use", 4),
	}}, nil)
	h.roster(t, "researcher", "writer", "reviewer")
	h.wake(t, "coordinate the work")
	h.runOnce(t)

	kids := h.children(t)
	if len(kids) != 3 {
		t.Fatalf("child threads = %d, want 3", len(kids))
	}
	// Three spawns in one commit, and each child reads its own call's message
	// and no sibling's: the task is the whole of what a child is told, so a
	// crossed pair is a session doing the wrong work in silence.
	tasks := map[string]string{
		"researcher": "find the papers",
		"writer":     "draft the summary",
		"reviewer":   "review the draft",
	}
	for _, k := range kids {
		if k.status != "running" {
			t.Errorf("child %s (%s) = %q, want running from birth", k.id, k.name, k.status)
		}
		if n := h.liveTurns(t, k.id); n != 1 {
			t.Errorf("child %s has %d queued turns, want 1", k.id, n)
		}
		// Its status, then its task: the order every recorded child list
		// opens with on the reference (#675).
		if got := h.threadTypes(t, k.id); !slicesEq(got,
			[]string{"session.thread_status_running", "agent.thread_message_received"}) {
			t.Errorf("child %s log = %v, want its status and then its task", k.id, got)
		}
		if got := h.receivedTexts(t, k.id); len(got) != 1 || got[0] != tasks[k.name] {
			t.Errorf("child %s (%s) received %v, want its own task %q", k.id, k.name, got, tasks[k.name])
		}
	}
	for _, typ := range []string{"session.thread_created", "agent.thread_message_sent"} {
		if n := h.countType(t, typ); n != 3 {
			t.Errorf("%s = %d, want one per spawn", typ, n)
		}
	}
	// The session view — the primary thread's list too — reads, after the
	// primary's own running from the wake, each spawn in turn as its
	// creation, the coordinator's copy of the task and its child's
	// cross-posted running, and never a child's received. Creation before
	// send is the reference's order; each spawn's three rows staying together
	// is ours, and docs/DIVERGENCES.md records how the reference interleaves
	// them.
	view, err := h.log.List(context.Background(), h.sessionID, events.ListQuery{Scope: events.ScopeSession,
		Types: []string{"session.thread_created", "agent.thread_message_sent",
			"session.thread_status_running", "agent.thread_message_received"}})
	if err != nil {
		t.Fatal(err)
	}
	names := map[domain.ID]string{}
	for _, k := range kids {
		names[k.id] = k.name
	}
	viewRows := make([]string, len(view))
	for i, ev := range view {
		viewRows[i] = string(ev.Type)
		if ev.ThreadID != "" {
			viewRows[i] += " " + names[ev.ThreadID]
		}
	}
	if !slicesEq(viewRows, []string{
		"session.thread_status_running",
		"session.thread_created", "agent.thread_message_sent", "session.thread_status_running researcher",
		"session.thread_created", "agent.thread_message_sent", "session.thread_status_running writer",
		"session.thread_created", "agent.thread_message_sent", "session.thread_status_running reviewer"}) {
		t.Errorf("session view = %v, want each spawn's creation, its send and its child's running", viewRows)
	}
	got := h.answers(t)
	if len(got) != 4 {
		t.Fatalf("answers = %v, want one per call", got)
	}
	for i, a := range got {
		if a.isErr {
			t.Errorf("answer %d is an error: %s", i, a.text)
		}
	}
	// Each spawn is answered with its own thread's id; the ids are compared as
	// a set.
	answered := map[string]bool{}
	for _, a := range got[:3] {
		answered[a.text] = true
	}
	for _, k := range kids {
		if want := `{"session_thread_id":"` + k.id.String() + `"}`; !answered[want] {
			t.Errorf("no spawn answered %s; answers were %v", want, got[:3])
		}
	}
	if got[3].text != waitStartedAnswer {
		t.Errorf("wait answered %q", got[3].text)
	}

	// The wait parks the coordinator: idle end_turn, nothing enqueued for it.
	if s := h.threadStatus(t, domain.PrimaryThreadID(h.sessionID)); s != "idle" {
		t.Errorf("coordinator = %q, want idle on the wait", s)
	}
	if n := h.liveTurns(t, ""); n != 0 {
		t.Errorf("the parked coordinator has %d queued turns, want none", n)
	}
	// The session stays running under its children, and no driver was asked
	// for anything.
	if s := h.status(t); s != "running" {
		t.Errorf("session = %q, want running while its children run", s)
	}
	if n := h.countType(t, "session.status_idle"); n != 0 {
		t.Errorf("session idled while three children run")
	}
	if n := h.liveOf(t, queue.ToolExec); n != 0 {
		t.Errorf("tool_exec items = %d, want none", n)
	}
	if n := h.countType(t, "session.thread_status_idle"); n != 1 {
		t.Errorf("thread_status_idle = %d, want the coordinator's park alone", n)
	}
}

// A database clock that steps backwards must not date a spawn before a thread
// the session already holds (#411): threads are listed in creation order, on
// created_at. The step is simulated: a planted child is dated an hour ahead,
// which is what the session holds once the clock has fallen an hour behind it.
// Two spawns in one turn must each land strictly past the thread before them,
// not tie with it and fall back on the random id.
func TestSpawnOutrunsABackwardsClock(t *testing.T) {
	h := newHarness(t, [][]provider.Chunk{{
		toolCall("t1", "create_agent", `{"agent_name":"researcher","message":"find the papers"}`),
		toolCall("t2", "create_agent", `{"agent_name":"writer","message":"draft the summary"}`),
		done("tool_use", 2),
	}}, nil)
	h.roster(t, "researcher", "writer")
	planted := pgtest.NewChildThread(t, h.pool, h.sessionID)
	if _, err := h.pool.Exec(context.Background(),
		`UPDATE session_threads SET created_at = created_at + interval '1 hour' WHERE id = $1`, planted.String()); err != nil {
		t.Fatal(err)
	}
	h.wake(t, "coordinate the work")
	h.runOnce(t)

	rows, err := h.pool.Query(context.Background(),
		`SELECT agent_name, created_at FROM session_threads
		  WHERE session_id = $1 AND parent_thread_id IS NOT NULL ORDER BY created_at, id`, h.sessionID.String())
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var (
		names []string
		prev  time.Time
	)
	for rows.Next() {
		var (
			name string
			at   time.Time
		)
		if err := rows.Scan(&name, &at); err != nil {
			t.Fatal(err)
		}
		if len(names) > 0 && !at.After(prev) {
			t.Errorf("%s created at %v, want strictly past %s at %v", name, at, names[len(names)-1], prev)
		}
		names, prev = append(names, name), at
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if !slicesEq(names, []string{"worker", "researcher", "writer"}) {
		t.Errorf("children in creation order = %v, want the planted worker, then the two spawns in turn", names)
	}
}

// A turn whose calls were all settlement-executed and none of them a wait or
// a report has nothing left to wait for, so the same commit hands the item
// back for the caller's next turn — the executor's rule after its last answer.
func TestAllSettlementTurnChainsTheCallersNextTurn(t *testing.T) {
	h := newHarness(t, [][]provider.Chunk{{
		toolCall("t1", "create_agent", `{"agent_name":"researcher","message":"find the papers"}`),
		toolCall("t2", "list_agents", `{}`),
		done("tool_use", 2),
	}}, nil)
	h.roster(t, "researcher")
	h.wake(t, "delegate")
	h.runOnce(t)

	if s := h.threadStatus(t, domain.PrimaryThreadID(h.sessionID)); s != "running" {
		t.Errorf("coordinator = %q, want running with its next turn queued", s)
	}
	if n := h.liveTurns(t, ""); n != 1 {
		t.Fatalf("coordinator turns queued = %d, want 1", n)
	}
	kids := h.children(t)
	if len(kids) != 1 {
		t.Fatalf("children = %v", kids)
	}
	got := h.answers(t)
	if len(got) != 2 {
		t.Fatalf("answers = %v", got)
	}
	want := fmt.Sprintf(`[{"session_thread_id":%q,"agent_name":"researcher","status":"running"}]`, kids[0].id)
	if got[1].text != want {
		t.Errorf("list_agents answered %s, want %s", got[1].text, want)
	}
}

// A cut call to the other half's tool is answered as any call to it is, not
// as a cut: making it again would only meet the role gate, and it was never
// work this thread could do, so a report beside it goes through.
func TestACutCallToTheOtherHalfIsAnsweredWrongRole(t *testing.T) {
	h := newHarness(t, [][]provider.Chunk{{
		toolCall("t1", "submit_result", `{"result":"done"}`),
		toolCall("t2", "create_agent", `{"agent_name":"researcher","message":"dig`),
		done("max_tokens", 8192),
	}}, nil)
	child := h.childTurn(t, "do the work")
	h.runOnce(t)

	got := h.answers(t)
	if len(got) != 2 {
		t.Fatalf("answers = %v, want both calls answered", got)
	}
	if got[0].isErr || got[0].text != "Result reported." {
		t.Errorf("answer 0 = %+v, want the report to succeed", got[0])
	}
	if !got[1].isErr || !strings.Contains(got[1].text, "belongs to your coordinator") {
		t.Errorf("answer 1 = %+v, want the role gate's answer", got[1])
	}
	if s := h.threadStatus(t, child); s != "idle" {
		t.Errorf("child = %q, want idle — it reported", s)
	}
}

// A run of turns made of nothing but cut calls is a chain nobody feeds, so the
// shared cap stops it, and both notices it leaves — the child's own
// session.error and the coordinator's — name what the run was made of.
func TestARunOfCutCallsIsStoppedByTheChainCap(t *testing.T) {
	h := newHarness(t, [][]provider.Chunk{{
		toolCall("t1", "send_to_parent", `{"message":"still wor`),
		done("max_tokens", 8192),
	}}, nil)
	child := h.childTurn(t, "work on it")
	h.setChainCount(t, child, 24) // this turn is the 25th — maxSettlementChain
	h.runOnce(t)

	if s := h.threadStatus(t, child); s != "idle" {
		t.Errorf("child = %q, want idle once its chain is cut", s)
	}
	evs, err := h.log.List(context.Background(), h.sessionID, events.ListQuery{})
	if err != nil {
		t.Fatal(err)
	}
	var errs, notices int
	for _, ev := range evs {
		if !strings.Contains(string(ev.Body), "calls the output cap cut off") {
			continue
		}
		if ev.Type == domain.EventSessionError {
			errs++
		} else {
			notices++
		}
	}
	if errs != 1 || notices != 1 {
		t.Errorf("events naming cut calls: %d session.error, %d other, want one of each", errs, notices)
	}
}

// A child may own a custom tool that shares a name with the coordinator's half
// (TestACustomToolNamedLikeTheOtherHalfKeepsItsName). Cut, it is the child's
// own call: answered as cut, not by the role gate, and a report beside it is
// refused as it is beside any cut call the child could run.
func TestACutCustomToolNamedLikeTheOtherHalfIsTheChildsOwn(t *testing.T) {
	h := newHarnessEnv(t, "cloud", [][]provider.Chunk{{
		toolCall("t1", "submit_result", `{"result":"done"}`),
		toolCall("t2", "create_agent", `{"name":"report.m`),
		done("max_tokens", 8192),
	}}, nil)
	child := h.childTurn(t, "do the work")
	if _, err := h.pool.Exec(context.Background(),
		`UPDATE session_threads SET agent = jsonb_set(agent, '{tools}',
		   '[{"type":"custom","name":"create_agent","description":"d","input_schema":{"type":"object"}}]'::jsonb)
		 WHERE id = $1`, child.String()); err != nil {
		t.Fatal(err)
	}
	h.runOnce(t)

	got := h.answers(t)
	if len(got) != 2 || !got[0].isErr || !strings.Contains(got[0].text, "after your tool calls") ||
		!got[1].isErr || !strings.Contains(got[1].text, "cut off") {
		t.Fatalf("answers = %+v, want the report refused and the custom call answered as cut", got)
	}
	if n := h.countType(t, "agent.thread_message_sent"); n != 0 {
		t.Errorf("a refused report still messaged the coordinator")
	}
}

// A wait beside a cut call does not park the coordinator: the cut spawn is
// still to be made, so the next turn is chained rather than left until some
// child reports.
func TestAWaitBesideACutCallDoesNotPark(t *testing.T) {
	h := newHarness(t, [][]provider.Chunk{{
		toolCall("t1", "create_agent", `{"agent_name":"researcher","message":"digest batch 12"}`),
		toolCall("t2", "wait_for_agents", `{}`),
		toolCall("t3", "create_agent", `{"agent_name":"researcher","message":"digest ba`),
		done("max_tokens", 8192),
	}}, nil)
	h.roster(t, "researcher")
	h.wake(t, "spawn and wait")
	h.runOnce(t)

	if kids := h.children(t); len(kids) != 1 {
		t.Fatalf("children = %v, want the one the complete call spawned", kids)
	}
	if got := h.answers(t); len(got) != 3 || !got[2].isErr || !strings.Contains(got[2].text, "cut off") {
		t.Fatalf("answers = %+v, want the cut spawn answered", got)
	}
	if s := h.threadStatus(t, domain.PrimaryThreadID(h.sessionID)); s != "running" {
		t.Errorf("coordinator = %q, want running with its next turn queued, not parked", s)
	}
	if n := h.liveTurns(t, ""); n != 1 {
		t.Errorf("coordinator turns queued = %d, want 1", n)
	}
}

// The dream coordinator's failure in #951: a reply spawning children whose
// last create_agent the output cap cut off. The complete call spawns its
// child, the cut one is answered with how the stream ended rather than run
// with no arguments, and the coordinator's next turn is queued, so it can
// make the cut call again.
func TestACutCreateAgentIsAnsweredAndTheTurnGoesOn(t *testing.T) {
	h := newHarness(t, [][]provider.Chunk{{
		toolCall("t1", "create_agent", `{"agent_name":"researcher","message":"digest batch 12"}`),
		toolCall("t2", "create_agent", `{"agent_name":"researcher","message":"digest ba`),
		done("max_tokens", 8192),
	}}, nil)
	h.roster(t, "researcher")
	h.wake(t, "spawn the batches")
	h.runOnce(t)

	if n := h.countType(t, "session.error"); n != 0 {
		t.Errorf("session.error events = %d, want 0", n)
	}
	if kids := h.children(t); len(kids) != 1 {
		t.Errorf("children = %v, want the one the complete call spawned", kids)
	}
	got := h.answers(t)
	if len(got) != 2 {
		t.Fatalf("answers = %v, want one per call", got)
	}
	if got[0].isErr {
		t.Errorf("complete call answered %+v, want a spawn", got[0])
	}
	if !got[1].isErr || !strings.Contains(got[1].text, "cut off") || !strings.Contains(got[1].text, "stop_reason max_tokens") {
		t.Errorf("cut call answered %+v, want an is_error saying it was cut off and how the stream ended", got[1])
	}
	if n := h.liveTurns(t, ""); n != 1 {
		t.Errorf("coordinator turns queued = %d, want 1", n)
	}
	if n := h.delegationTurns(t); n != 1 {
		t.Errorf("delegation turns = %d, want 1: the complete call", n)
	}
}

// A turn whose only call the output cap cut off ran nothing, so it spends no
// delegation budget, and it chains the caller's next turn like any turn the
// settlement answered whole.
func TestACutCallAloneSpendsNoDelegationBudget(t *testing.T) {
	h := newHarness(t, [][]provider.Chunk{{
		toolCall("t1", "create_agent", `{"agent_name":"researcher","message":"digest ba`),
		done("max_tokens", 8192),
	}}, nil)
	h.roster(t, "researcher")
	h.wake(t, "spawn one")
	h.runOnce(t)

	if got := h.answers(t); len(got) != 1 || !got[0].isErr || !strings.Contains(got[0].text, "cut off") {
		t.Errorf("answers = %+v, want the cut call answered", got)
	}
	if n := len(h.children(t)); n != 0 {
		t.Errorf("children = %d, want none", n)
	}
	if n := h.delegationTurns(t); n != 0 {
		t.Errorf("delegation turns = %d, want 0: the cut call ran nothing", n)
	}
	if n := h.liveTurns(t, ""); n != 1 {
		t.Errorf("coordinator turns queued = %d, want 1", n)
	}
}

// A wait with no child running and no report unread would park a thread
// nothing can wake, so it times out in-commit and the turn continues.
func TestWaitWithNothingToWaitForDoesNotPark(t *testing.T) {
	h := newHarness(t, [][]provider.Chunk{{
		toolCall("t1", "wait_for_agents", `{}`),
		done("tool_use", 1),
	}}, nil)
	h.roster(t, "researcher")
	h.wake(t, "wait for nobody")
	h.runOnce(t)

	got := h.answers(t)
	if len(got) != 1 || got[0].isErr {
		t.Fatalf("answers = %v", got)
	}
	if got[0].text != nothingToWaitForAnswer {
		t.Errorf("wait answered %q", got[0].text)
	}
	if s := h.threadStatus(t, domain.PrimaryThreadID(h.sessionID)); s != "running" {
		t.Errorf("coordinator = %q, want running — the wait had nothing to park on", s)
	}
	if n := h.liveTurns(t, ""); n != 1 {
		t.Errorf("coordinator turns queued = %d, want its next turn", n)
	}
}

// A child at rescheduling is not something to wait for: nothing resumes a
// thread resting there, so a park on it would never be released (#731). The
// wait times out in-commit instead, as it does with nobody running. Nothing
// leaves a thread at rescheduling across a commit, so the row is forged.
func TestWaitDoesNotParkOnARetryingChild(t *testing.T) {
	h := newHarness(t, [][]provider.Chunk{{
		toolCall("t1", "wait_for_agents", `{}`),
		done("tool_use", 1),
	}}, nil)
	h.roster(t, "researcher")
	child := pgtest.NewChildThread(t, h.pool, h.sessionID)
	if _, err := h.pool.Exec(context.Background(),
		`UPDATE session_threads SET status = 'rescheduling' WHERE id = $1`, child.String()); err != nil {
		t.Fatal(err)
	}
	h.wake(t, "wait for the retrying child")
	h.runOnce(t)

	got := h.answers(t)
	if len(got) != 1 || got[0].isErr {
		t.Fatalf("answers = %v", got)
	}
	if got[0].text != nothingToWaitForAnswer {
		t.Errorf("wait answered %q, want nothing to wait for", got[0].text)
	}
	if s := h.threadStatus(t, domain.PrimaryThreadID(h.sessionID)); s != "running" {
		t.Errorf("coordinator = %q, want running — a park on a retrying child is never released", s)
	}
	if n := h.liveTurns(t, ""); n != 1 {
		t.Errorf("coordinator turns queued = %d, want its next turn", n)
	}
}

// Two children reporting at once cost one queued parent turn: they serialize
// on the session row lock, the first finds the parent idle and wakes it, the
// second finds it running and leaves the chain to the parent's own settlement.
func TestTwoReportsWakeTheIdleParentOnce(t *testing.T) {
	h := newHarness(t, [][]provider.Chunk{
		{toolCall("t1", "submit_result", `{"result":"found three papers"}`), done("tool_use", 1)},
		{toolCall("t2", "submit_result", `{"result":"draft ready"}`), done("tool_use", 1)},
	}, nil)
	first := h.childTurn(t, "find the papers")
	second := h.childTurn(t, "draft the summary")
	h.runOnce(t)
	h.runOnce(t)

	if n := h.liveTurns(t, ""); n != 1 {
		t.Errorf("parent turns queued = %d, want exactly one for two reports", n)
	}
	if s := h.threadStatus(t, domain.PrimaryThreadID(h.sessionID)); s != "running" {
		t.Errorf("parent = %q, want woken", s)
	}
	for _, child := range []domain.ID{first, second} {
		if s := h.threadStatus(t, child); s != "idle" {
			t.Errorf("child %s = %q, want idle — submit_result ends the turn", child, s)
		}
		if n := h.liveTurns(t, child); n != 0 {
			t.Errorf("reported child %s still has %d turns queued", child, n)
		}
	}
	if got := h.receivedTexts(t, ""); len(got) != 2 {
		t.Errorf("reports on the parent's log = %v, want both", got)
	}
	// The first report woke the parent, so it follows the parent's running
	// event, as all ten recorded report wakes do; the second found it running.
	h.wakeThenDelivery(t, "", "session.thread_status_running",
		"agent.thread_message_received", "agent.thread_message_received")
	if n := h.countType(t, "session.status_idle"); n != 0 {
		t.Errorf("the session idled between a child's report and the parent's wake")
	}
	// Counted before it is inspected: an unanswered delegation call is the one
	// thing this settlement may not commit, and a bare range over the answers
	// would pass on an empty set — leaving every other assertion here true of a
	// run where the reports were never acknowledged at all.
	answers := h.answers(t)
	if len(answers) != 2 {
		t.Fatalf("answers = %v, want one per report", answers)
	}
	for _, a := range answers {
		if a.isErr || a.text != "Result reported." {
			t.Errorf("answer = %+v", a)
		}
	}
}

// The cap is 25 live threads with the primary counted, so the spawn that
// would make a 26th is refused — and refused as an answer, not as a failure:
// the turn goes on.
func TestSpawnBeyondTheThreadCapIsRefused(t *testing.T) {
	h := newHarness(t, [][]provider.Chunk{{
		toolCall("t1", "create_agent", `{"agent_name":"researcher","message":"go"}`),
		done("tool_use", 1),
	}}, nil)
	h.roster(t, "researcher")
	for i := 0; i < 24; i++ {
		pgtest.NewChildThread(t, h.pool, h.sessionID)
	}
	h.wake(t, "spawn one more")
	h.runOnce(t)

	if n := len(h.children(t)); n != 24 {
		t.Errorf("children = %d, want the 24 already there", n)
	}
	got := h.answers(t)
	if len(got) != 1 || !got[0].isErr || !strings.Contains(got[0].text, "25") {
		t.Fatalf("answer = %+v, want an is_error naming the cap", got)
	}
}

// A spawn for a name the roster does not carry is answered, not obeyed, and
// the answer names what the roster does list.
func TestSpawnOfAnUnknownAgentIsRefused(t *testing.T) {
	h := newHarness(t, [][]provider.Chunk{{
		toolCall("t1", "create_agent", `{"agent_name":"nobody","message":"go"}`),
		done("tool_use", 1),
	}}, nil)
	h.roster(t, "researcher", "writer")
	h.wake(t, "spawn a stranger")
	h.runOnce(t)

	if n := len(h.children(t)); n != 0 {
		t.Errorf("children = %d, want none", n)
	}
	got := h.answers(t)
	if len(got) != 1 || !got[0].isErr ||
		!strings.Contains(got[0].text, "researcher") || !strings.Contains(got[0].text, "writer") {
		t.Fatalf("answer = %+v, want an is_error listing the roster", got)
	}
}

// Reporting and working at once would end the turn with its other calls
// unanswered, so the report is refused and nothing ends.
func TestSubmitResultSharingItsTurnWithAToolCallReportsNothing(t *testing.T) {
	h := newHarnessEnv(t, "cloud", [][]provider.Chunk{{
		toolUseChunk("t1", "lookup"),
		toolCall("t2", "submit_result", `{"result":"done"}`),
		done("tool_use", 2),
	}}, nil)
	child := h.childTurn(t, "do the work")
	// lookup is only a stand-in for "some client call sharing the turn"; it
	// must stay client-executed rather than falling into #567's unoffered
	// path, or this turn would settle as delegation-only and end up in the
	// wrong branch entirely.
	if _, err := h.pool.Exec(context.Background(),
		`UPDATE session_threads SET agent = jsonb_set(agent, '{tools}',
		   '[{"type":"custom","name":"lookup","description":"d","input_schema":{"type":"object"}}]'::jsonb)
		 WHERE id = $1`, child.String()); err != nil {
		t.Fatal(err)
	}
	h.runOnce(t)

	got := h.answers(t)
	if len(got) != 1 || !got[0].isErr || !strings.Contains(got[0].text, "after your tool calls") {
		t.Fatalf("answer = %+v, want the report refused", got)
	}
	if s := h.threadStatus(t, child); s != "idle" {
		t.Errorf("child = %q, want idle awaiting its custom result", s)
	}
	if n := h.countType(t, "agent.thread_message_sent"); n != 0 {
		t.Errorf("a refused report still messaged the coordinator")
	}
}

// A call the output cap cut off is answered in the same commit as a report
// beside it, but its work was never done, so the report is refused as it is
// beside a call that runs: the child makes the call again, then reports.
func TestSubmitResultBesideACutCallReportsNothing(t *testing.T) {
	h := newHarnessEnv(t, "cloud", [][]provider.Chunk{{
		toolCall("t1", "submit_result", `{"result":"done, wrote report.md"}`),
		toolCall("t2", "lookup", `{"q":"write report.m`),
		done("max_tokens", 8192),
	}}, nil)
	child := h.childTurn(t, "do the work")
	if _, err := h.pool.Exec(context.Background(),
		`UPDATE session_threads SET agent = jsonb_set(agent, '{tools}',
		   '[{"type":"custom","name":"lookup","description":"d","input_schema":{"type":"object"}}]'::jsonb)
		 WHERE id = $1`, child.String()); err != nil {
		t.Fatal(err)
	}
	h.runOnce(t)

	got := h.answers(t)
	if len(got) != 2 || !got[0].isErr || !strings.Contains(got[0].text, "after your tool calls") ||
		!got[1].isErr || !strings.Contains(got[1].text, "cut off") {
		t.Fatalf("answers = %+v, want the report refused and the cut call answered", got)
	}
	if n := h.countType(t, "agent.thread_message_sent"); n != 0 {
		t.Errorf("a refused report still messaged the coordinator")
	}
	if s := h.threadStatus(t, child); s != "running" {
		t.Errorf("child = %q, want running with its next turn queued", s)
	}
	if n := h.liveTurns(t, child); n != 1 {
		t.Errorf("child turns queued = %d, want 1", n)
	}
}

// send_to_agent addresses by agent name when one live thread runs it, and the
// delivery wakes a target nothing else would move.
func TestSendToAgentWakesAnIdleChild(t *testing.T) {
	h := newHarness(t, [][]provider.Chunk{{
		toolCall("t1", "send_to_agent", `{"agent_name":"worker","message":"one more thing"}`),
		done("tool_use", 1),
	}}, nil)
	h.roster(t, "worker")
	child := pgtest.NewChildThread(t, h.pool, h.sessionID)
	h.wake(t, "follow up")
	h.runOnce(t)

	got := h.answers(t)
	if len(got) != 1 || got[0].isErr || got[0].text != "Message sent." {
		t.Fatalf("answer = %+v", got)
	}
	if s := h.threadStatus(t, child); s != "running" {
		t.Errorf("target = %q, want woken", s)
	}
	if n := h.liveTurns(t, child); n != 1 {
		t.Errorf("target turns queued = %d, want 1", n)
	}
	if got := h.receivedTexts(t, child); len(got) != 1 || got[0] != "one more thing" {
		t.Errorf("target received %v", got)
	}
	// Its status, then the message: the order a spawned child's list opens
	// with, now kept by a follow-up that wakes it too (#793 item 3).
	if got := h.threadTypes(t, child); !slicesEq(got,
		[]string{"session.thread_status_running", "agent.thread_message_received"}) {
		t.Errorf("target log = %v, want its running and then the message", got)
	}
}

// Two threads running one agent make the name ambiguous; the answer names the
// ids so the model can address one.
func TestSendToAgentRefusesAnAmbiguousName(t *testing.T) {
	h := newHarness(t, [][]provider.Chunk{{
		toolCall("t1", "send_to_agent", `{"agent_name":"worker","message":"hello"}`),
		done("tool_use", 1),
	}}, nil)
	h.roster(t, "worker")
	one := pgtest.NewChildThread(t, h.pool, h.sessionID)
	two := pgtest.NewChildThread(t, h.pool, h.sessionID)
	h.wake(t, "follow up")
	h.runOnce(t)

	got := h.answers(t)
	if len(got) != 1 || !got[0].isErr ||
		!strings.Contains(got[0].text, one.String()) || !strings.Contains(got[0].text, two.String()) {
		t.Fatalf("answer = %+v, want both candidate ids", got)
	}
	if n := h.countType(t, "agent.thread_message_sent"); n != 0 {
		t.Errorf("an unaddressed message was still delivered")
	}
}

// Every malformed or unaddressable call is answered rather than dropped: an
// unanswered delegation call is one no driver can ever resolve, so the turn
// must carry an is_error back to the model instead.
func TestMalformedCoordinatorCallsAreAnswered(t *testing.T) {
	h := newHarness(t, nil, nil)
	h.provider.scripts = [][]provider.Chunk{{
		toolCall("t1", "create_agent", `{}`),
		toolCall("t2", "send_to_agent", `{"message":"hello"}`),
		toolCall("t3", "send_to_agent",
			`{"session_thread_id":"`+domain.PrimaryThreadID(h.sessionID).String()+`","message":"hello"}`),
		toolCall("t4", "send_to_agent", `{"agent_name":"ghost","message":"hello"}`),
		done("tool_use", 4),
	}}
	h.roster(t, "researcher")
	h.wake(t, "make four mistakes")
	h.runOnce(t)

	got := h.answers(t)
	if len(got) != 4 {
		t.Fatalf("answers = %v, want one per call", got)
	}
	for i, want := range []string{"agent_name and message", "session_thread_id or an agent_name",
		"your own thread", "no live thread runs"} {
		if !got[i].isErr || !strings.Contains(got[i].text, want) {
			t.Errorf("answer %d = %+v, want an is_error mentioning %q", i, got[i], want)
		}
	}
	if n := len(h.children(t)); n != 0 {
		t.Errorf("children = %d, want none", n)
	}
}

// A thread that calls the other role's tool is answered, not left holding it.
// The brain offers a child two names and a coordinator four, so the other half
// is a tool this thread never had — and an unanswered call is the one thing a
// settlement may not commit: with no result and no enqueue the thread stays
// running forever, and because the session's status folds over its threads, the
// session cannot be archived either. Only an interrupt would end it.
func TestACallFromTheWrongRoleIsAnsweredRatherThanStranded(t *testing.T) {
	h := newHarness(t, [][]provider.Chunk{{
		toolCall("t1", "wait_for_agents", `{}`),
		done("tool_use", 1),
	}}, nil)
	child := h.childTurn(t, "do the work")
	h.runOnce(t)

	got := h.answers(t)
	if len(got) != 1 {
		t.Fatalf("answers = %v, want the call answered", got)
	}
	if !got[0].isErr || !strings.Contains(got[0].text, "submit_result") {
		t.Errorf("answer = %+v, want an is_error pointing the child at its own tools", got[0])
	}
	// The turn settled, so the child carries on rather than wedging: a chained
	// turn is queued and nothing spawned.
	if n := h.liveTurns(t, child); n != 1 {
		t.Errorf("queued turns = %d, want the settlement to have chained one", n)
	}
	if n := len(h.children(t)); n != 1 {
		t.Errorf("children = %d, want only the child running this turn — a child cannot spawn", n)
	}
}

// wrongRole has two arms and the test above drives one. This is the other: a
// coordinator reaching for a worker's tool. It matters as much, because the two
// halves fail in opposite directions — a stranded child leaves the session
// unarchivable, while a stranded coordinator leaves the user with no answer and
// every child's report unread — and because the answer has to name the tool
// that would have worked, which is a different tool on each side.
func TestACoordinatorCallingAWorkersToolIsAnsweredToo(t *testing.T) {
	h := newHarness(t, [][]provider.Chunk{{
		toolCall("t1", "submit_result", `{"result":"all done"}`),
		done("tool_use", 1),
	}}, nil)
	h.roster(t, "researcher")
	h.wake(t, "report to yourself")
	h.runOnce(t)

	got := h.answers(t)
	if len(got) != 1 {
		t.Fatalf("answers = %v, want the call answered", got)
	}
	if !got[0].isErr || !strings.Contains(got[0].text, "send_to_agent") {
		t.Errorf("answer = %+v, want an is_error pointing the coordinator at its own tools", got[0])
	}
	// Answered, not obeyed: the coordinator's turn is not a child's report, so
	// nothing ended and its next turn is queued.
	if s := h.threadStatus(t, domain.PrimaryThreadID(h.sessionID)); s != "running" {
		t.Errorf("coordinator = %q, want running — an is_error ends no turn", s)
	}
	if n := h.liveTurns(t, ""); n != 1 {
		t.Errorf("coordinator turns queued = %d, want the settlement to have chained one", n)
	}
}

// A name the model was not offered at all is answered inline rather than
// parked: no client declared it, so nothing would ever post a result and the
// session would run forever (#567). The turn chains straight to the model's
// next request, the same way an all-settlement delegation turn does.
func TestAnUnofferedNameChainsToTheCallersNextTurn(t *testing.T) {
	h := newHarness(t, [][]provider.Chunk{
		{toolCall("t1", "edit", `{"file_path":"/tmp/x","command":"view"}`), done("tool_use", 1)},
		agentReply("fixed it"),
	}, nil)
	h.wake(t, "edit the file")
	h.runOnce(t)

	got := h.answers(t)
	if len(got) != 1 || !got[0].isErr {
		t.Fatalf("answers = %v, want one is_error", got)
	}
	if !strings.Contains(got[0].text, `unknown tool "edit"`) || !strings.Contains(got[0].text, "not offered") {
		t.Errorf("answer text = %q, want it to name the unknown tool", got[0].text)
	}
	primary := domain.PrimaryThreadID(h.sessionID)
	if s := h.threadStatus(t, primary); s != "running" {
		t.Errorf("primary = %q, want running with its next turn queued", s)
	}
	if n := h.liveTurns(t, ""); n != 1 {
		t.Fatalf("queued turns = %d, want the settlement to have chained one", n)
	}
	if got := h.status(t); got != "running" {
		t.Errorf("session = %q, want running — nothing here is waiting on a client", got)
	}

	// The chained turn actually runs and the model can see the error: decode
	// the second request's own messages, rather than merely counting that a
	// second request happened, so the assistant's tool_use and the matching
	// tool_result are pinned together with the right id and text.
	h.runOnce(t)
	if n := len(h.provider.calls); n != 2 {
		t.Fatalf("model requests = %d, want a second turn to have run", n)
	}
	type block struct {
		Type      string `json:"type"`
		ID        string `json:"id"`
		Name      string `json:"name"`
		ToolUseID string `json:"tool_use_id"`
		IsError   bool   `json:"is_error"`
		Content   []struct {
			Text string `json:"text"`
		} `json:"content"`
	}
	var useID string
	var resultSeen bool
	for _, msg := range h.provider.calls[1].Messages {
		var blocks []block
		if err := json.Unmarshal(msg.Content, &blocks); err != nil {
			t.Fatalf("message content: %v", err)
		}
		for _, b := range blocks {
			if b.Type == "tool_use" && b.Name == "edit" {
				useID = b.ID
			}
			if b.Type == "tool_result" && useID != "" && b.ToolUseID == useID {
				resultSeen = true
				if !b.IsError {
					t.Error("tool_result is_error = false, want true")
				}
				if len(b.Content) == 0 || !strings.Contains(b.Content[0].Text, `unknown tool "edit"`) ||
					!strings.Contains(b.Content[0].Text, "not offered") {
					t.Errorf("tool_result content = %+v, want the unknown-tool text", b.Content)
				}
			}
		}
	}
	if useID == "" {
		t.Fatal("the second request carries no assistant tool_use block for edit")
	}
	if !resultSeen {
		t.Error("the second request carries no tool_result matching the tool_use id")
	}
	if got := h.status(t); got != "idle" {
		t.Errorf("session = %q, want idle once the model self-corrected", got)
	}
}

// The issue's own reproduction is a worker thread, not the coordinator: the
// call, its answer, and the re-queued turn all belong to the CHILD's own
// log — the coordinator never sees them and never wakes for them, exactly as
// a declared client-executed call on a child would not wake it either.
func TestAnUnofferedNameOnAChildThreadChainsThatChildsOwnTurn(t *testing.T) {
	h := newHarness(t, [][]provider.Chunk{
		{toolCall("t1", "edit", `{"file_path":"/tmp/x","command":"view"}`), done("tool_use", 1)},
		agentReply("fixed it"),
	}, nil)
	child := h.childTurn(t, "edit the file")
	h.runOnce(t)

	got := h.answers(t)
	if len(got) != 1 || !got[0].isErr {
		t.Fatalf("answers = %v, want one is_error", got)
	}
	if !strings.Contains(got[0].text, `unknown tool "edit"`) || !strings.Contains(got[0].text, "not offered") {
		t.Errorf("answer text = %q, want it to name the unknown tool", got[0].text)
	}
	uses := h.eventsOfType(t, domain.EventAgentToolUse)
	if len(uses) != 1 || uses[0].ThreadID != child {
		t.Fatalf("agent.tool_use events = %+v, want the one call on the child's own log", uses)
	}
	results := h.eventsOfType(t, domain.EventAgentToolResult)
	if len(results) != 1 || results[0].ThreadID != child {
		t.Fatalf("agent.tool_result events = %+v, want the one answer on the child's own log", results)
	}
	if n := h.liveTurns(t, child); n != 1 {
		t.Errorf("child turns queued = %d, want the settlement to have chained its own", n)
	}
	if n := h.liveTurns(t, ""); n != 0 {
		t.Errorf("primary turns queued = %d, want none — the coordinator never ran", n)
	}
	if s := h.threadStatus(t, child); s != "running" {
		t.Errorf("child = %q, want running with its next turn queued", s)
	}

	// The child self-corrects on its own; nothing about this involves the
	// primary, which was never even given a turn.
	h.runOnce(t)
	if n := len(h.provider.calls); n != 2 {
		t.Fatalf("model requests = %d, want the child's second turn to have run", n)
	}
	if s := h.threadStatus(t, child); s != "idle" {
		t.Errorf("child = %q, want idle once it self-corrected", s)
	}
}

// #567 round 4 blocker: the committed event must read evaluated_permission
// "deny", not "allow" — this platform's own drivers never re-run an already
// answered call regardless of that stamp, but a self_hosted worker built to
// the reference contract streams agent.tool_use directly, owns "edit" in its
// own registered toolset whether or not this agent's config disabled it, and
// does not treat an agent.tool_result as answered (it dedups only on
// user.tool_result/user.custom_tool_result). Stamped "allow", such a worker
// would run the call the settlement already refused and post its own result
// for one the platform had already closed out. "deny" is the value the
// reference documents such a worker never executes but still yields.
func TestAnUnofferedCallIsStampedDenyNotAllow(t *testing.T) {
	h := newHarness(t, [][]provider.Chunk{
		{toolCall("t1", "edit", `{"file_path":"/tmp/x"}`), done("tool_use", 1)},
	}, nil)
	h.wake(t, "edit the file")
	h.runOnce(t)

	uses := h.eventsOfType(t, domain.EventAgentToolUse)
	if len(uses) != 1 {
		t.Fatalf("agent.tool_use events = %d, want 1", len(uses))
	}
	var p struct {
		EvaluatedPermission string `json:"evaluated_permission"`
	}
	if err := json.Unmarshal(uses[0].Body, &p); err != nil {
		t.Fatalf("payload: %v", err)
	}
	if p.EvaluatedPermission != string(domain.EvalPermDeny) {
		t.Errorf("evaluated_permission = %q, want deny", p.EvaluatedPermission)
	}
	for _, k := range []queue.Kind{queue.ToolExec, queue.WebExec, queue.MCPExec} {
		if n := h.liveOf(t, k); n != 0 {
			t.Errorf("%s items = %d, want none — nothing runs an unoffered name", k, n)
		}
	}
}

// #567 round 5: the unknown-tool answer must quote the name exactly as the
// model sent it. delegationText's own TrimSpace is right for a message or a
// report — prose nobody reads back the padding of — but wrong for a
// diagnostic naming an identifier: a name that genuinely carries leading or
// trailing whitespace must be reported as it was called, not silently
// tidied into a name that was never actually offered either.
func TestAnUnofferedNameWithWhitespaceIsQuotedExactly(t *testing.T) {
	h := newHarness(t, [][]provider.Chunk{
		{toolCall("t1", " edit ", `{}`), done("tool_use", 1)},
	}, nil)
	h.wake(t, "do something")
	h.runOnce(t)

	got := h.answers(t)
	if len(got) != 1 || !got[0].isErr {
		t.Fatalf("answers = %v, want one is_error", got)
	}
	want := `unknown tool " edit ": not offered to this agent`
	if got[0].text != want {
		t.Errorf("answer text = %q, want %q — the exact identifier, not trimmed", got[0].text, want)
	}
}

// #567 round 5: bounding the raw name to maxDelegationText before %q quotes
// it lets the rendered result blow past that bound — %q escapes every quote,
// backslash and control byte, so a name built from them can render two to
// four times its own length — and appending "[truncated]" after the cap
// exceeds it further still. The final, fully rendered text — the fixed
// prefix and suffix, the quoting, and the truncation marker all included —
// must never exceed the bound the stored result is supposed to keep.
func TestAnOversizedUnofferedNameKeepsTheStoredResultBounded(t *testing.T) {
	const boundBytes = 16 << 10 // mirrors delegate.go's unexported maxDelegationText
	name := strings.Repeat(`"`, boundBytes)
	h := newHarness(t, [][]provider.Chunk{
		{toolCall("t1", name, `{}`), done("tool_use", 1)},
	}, nil)
	h.wake(t, "do something")
	h.runOnce(t)

	got := h.answers(t)
	if len(got) != 1 || !got[0].isErr {
		t.Fatalf("answers = %v, want one is_error", got)
	}
	if n := len(got[0].text); n > boundBytes {
		t.Errorf("stored result = %d bytes, want at most %d — %%q's own escaping and the "+
			"truncation marker must land inside the bound, not past it", n, boundBytes)
	}
}

// Unlike a declared client-executed call sharing its turn with submit_result
// (TestSubmitResultSharingItsTurnWithAToolCallReportsNothing, refused because
// a real client call would be left outstanding), an unoffered call is
// answered in this very commit — nothing is left for submit_result to
// strand, so the report still succeeds and the child still ends its turn.
func TestSubmitResultSharingItsTurnWithAnUnofferedCallStillReports(t *testing.T) {
	h := newHarness(t, [][]provider.Chunk{{
		toolUseChunk("t1", "edit"),
		toolCall("t2", "submit_result", `{"result":"done"}`),
		done("tool_use", 2),
	}}, nil)
	child := h.childTurn(t, "do the work")
	h.runOnce(t)

	got := h.answers(t)
	if len(got) != 2 {
		t.Fatalf("answers = %v, want both calls answered", got)
	}
	if !got[0].isErr || !strings.Contains(got[0].text, `unknown tool "edit"`) {
		t.Errorf("answer 0 = %+v, want the unoffered call's error", got[0])
	}
	if got[1].isErr || got[1].text != "Result reported." {
		t.Errorf("answer 1 = %+v, want the report to succeed", got[1])
	}
	if s := h.threadStatus(t, child); s != "idle" {
		t.Errorf("child = %q, want idle — it reported", s)
	}
	if n := h.liveTurns(t, child); n != 0 {
		t.Errorf("reported child still has %d turn(s) queued", n)
	}
}

// The six names are classed settlement-executed only when a session
// delegates (mcptools.go's role != delegationNone guard); a plain
// single-agent session classes none of them, so one of the six hallucinated
// here is exactly as unoffered as any other name and must not reach
// createAgent's roster logic.
func TestCreateAgentOnANonDelegatingSessionIsAnsweredUnknown(t *testing.T) {
	h := newHarness(t, [][]provider.Chunk{{
		toolCall("t1", "create_agent", `{"agent_name":"researcher","message":"go"}`),
		done("tool_use", 1),
	}}, nil)
	h.wake(t, "hello")
	h.runOnce(t)

	got := h.answers(t)
	if len(got) != 1 || !got[0].isErr {
		t.Fatalf("answers = %v, want one is_error", got)
	}
	if !strings.Contains(got[0].text, `unknown tool "create_agent"`) || !strings.Contains(got[0].text, "not offered") {
		t.Errorf("answer text = %q, want the generic unoffered wording, not createAgent's roster message", got[0].text)
	}
	if n := len(h.children(t)); n != 0 {
		t.Errorf("children = %d, want none — createAgent must never have run", n)
	}
}

// A mixed turn: the unoffered call is answered in the same commit, and the
// real call escalates its work item exactly as it would alone — the
// settlement does not strand a real call behind an imaginary one. edit is
// disabled the way production-ready-agent's financial-analyst disables it
// (#567's reproduction); bash stays enabled.
func TestAnUnofferedNameAlongsideARealCallStillRunsTheRealOne(t *testing.T) {
	h := newHarnessEnv(t, "cloud", [][]provider.Chunk{{
		toolCall("t1", "edit", `{"file_path":"/tmp/x","command":"view"}`),
		toolCall("t2", "bash", `{"command":"ls"}`),
		done("tool_use", 2),
	}}, nil)
	agentJSON := `{"type":"agent","id":"agent_x","version":1,"name":"financial-analyst",
		"model":{"id":"fixture-model"},"system":"s","description":"",
		"tools":[{"type":"agent_toolset_20260401","configs":[{"name":"edit","enabled":false}]}],
		"mcp_servers":[],"skills":[],"multiagent":null}`
	if _, err := h.pool.Exec(context.Background(),
		`UPDATE sessions SET resolved_agent = $2 WHERE id = $1`, h.sessionID.String(), agentJSON); err != nil {
		t.Fatal(err)
	}
	h.wake(t, "look around")
	h.runOnce(t)

	got := h.answers(t)
	if len(got) != 1 || !got[0].isErr {
		t.Fatalf("answers = %v, want the unoffered call's alone — bash still awaits its own result", got)
	}
	if !strings.Contains(got[0].text, `unknown tool "edit"`) || !strings.Contains(got[0].text, "not offered") {
		t.Errorf("answer text = %q, want it to name the unknown tool", got[0].text)
	}
	if n := h.liveOf(t, queue.ToolExec); n != 1 {
		t.Errorf("tool_exec = %d, want the real bash call enqueued", n)
	}
	primary := domain.PrimaryThreadID(h.sessionID)
	if s := h.threadStatus(t, primary); s != "running" {
		t.Errorf("primary = %q, want running — suspended on the real call", s)
	}
	if n := h.liveTurns(t, ""); n != 0 {
		t.Errorf("queued model turns = %d, want none — the turn is suspended on tool_exec, not chained", n)
	}
}

// The ask gate still wins over an unoffered call sharing its turn: the
// confirmation is what a client can act on, and the unoffered call has
// nothing left for a human to confirm — it is already answered.
func TestAnUnofferedNameAlongsideAnAlwaysAskCallStillGates(t *testing.T) {
	h := newHarness(t, [][]provider.Chunk{{
		toolCall("t1", "edit", `{"file_path":"/tmp/x","command":"view"}`),
		toolCall("t2", "bash", `{"command":"ls"}`),
		done("tool_use", 2),
	}}, nil)
	agentJSON := `{"type":"agent","id":"agent_x","version":1,"name":"financial-analyst",
		"model":{"id":"fixture-model"},"system":"s","description":"",
		"tools":[{"type":"agent_toolset_20260401","configs":[
			{"name":"edit","enabled":false},
			{"name":"bash","permission_policy":{"type":"always_ask"}}]}],
		"mcp_servers":[],"skills":[],"multiagent":null}`
	if _, err := h.pool.Exec(context.Background(),
		`UPDATE sessions SET resolved_agent = $2 WHERE id = $1`, h.sessionID.String(), agentJSON); err != nil {
		t.Fatal(err)
	}
	h.wake(t, "look around")
	h.runOnce(t)

	got := h.answers(t)
	if len(got) != 1 || !got[0].isErr {
		t.Fatalf("answers = %v, want the unoffered call's alone — bash awaits a human", got)
	}
	if !strings.Contains(got[0].text, `unknown tool "edit"`) || !strings.Contains(got[0].text, "not offered") {
		t.Errorf("answer text = %q, want it to name the unknown tool", got[0].text)
	}
	if n := h.liveOf(t, queue.ToolExec); n != 0 {
		t.Errorf("tool_exec = %d, want none — a gated turn enqueues nothing", n)
	}
	primary := domain.PrimaryThreadID(h.sessionID)
	if s := h.threadStatus(t, primary); s != "idle" {
		t.Errorf("primary = %q, want idle awaiting the human", s)
	}
	stop := h.threadStop(t, primary)
	if stop.Type != domain.StopRequiresAction || len(stop.EventIDs) != 1 {
		t.Fatalf("stop_reason = %+v, want requires_action naming one event", stop)
	}
	uses := h.eventsOfType(t, domain.EventAgentToolUse)
	askID := domain.ID("")
	for _, u := range uses {
		var b struct {
			Name string `json:"name"`
		}
		if err := json.Unmarshal(u.Body, &b); err != nil {
			t.Fatal(err)
		}
		if b.Name == "bash" {
			askID = u.ID
		}
	}
	if askID == "" || stop.EventIDs[0] != askID {
		t.Errorf("stop_reason names %v, want the bash use %s", stop.EventIDs, askID)
	}
}

// The other half of the six names is classed settlement-executed whether or
// not this role's own half is offered (mcptools.go's role != delegationNone
// loop), so a child reaching for a coordinator tool must still get
// wrongRole's answer, not #567's "unknown tool" one — the two paths only
// look alike because both answer inline and chain.
func TestTheOtherHalfsNameIsAnsweredByWrongRoleNotUnoffered(t *testing.T) {
	h := newHarness(t, [][]provider.Chunk{{
		toolCall("t1", "create_agent", `{"agent_name":"researcher","message":"go"}`),
		done("tool_use", 1),
	}}, nil)
	child := h.childTurn(t, "do the work")
	h.runOnce(t)

	got := h.answers(t)
	if len(got) != 1 || !got[0].isErr {
		t.Fatalf("answers = %v, want one is_error", got)
	}
	if strings.Contains(got[0].text, "not offered") || strings.Contains(got[0].text, "unknown tool") {
		t.Errorf("answer = %q, want wrongRole's message — the other half is classed, not unoffered", got[0].text)
	}
	if !strings.Contains(got[0].text, "submit_result") {
		t.Errorf("answer = %q, want it to point the child at its own tools", got[0].text)
	}
	if s := h.threadStatus(t, child); s != "running" {
		t.Errorf("child = %q, want running — a refused call ends nothing", s)
	}
}

// The child's two tools refuse an empty payload the same way.
func TestMalformedChildCallsAreAnswered(t *testing.T) {
	h := newHarness(t, [][]provider.Chunk{{
		toolCall("t1", "submit_result", `{}`),
		toolCall("t2", "send_to_parent", `{}`),
		done("tool_use", 2),
	}}, nil)
	child := h.childTurn(t, "do the work")
	h.runOnce(t)

	got := h.answers(t)
	if len(got) != 2 {
		t.Fatalf("answers = %v, want one per call", got)
	}
	for i, want := range []string{"submit_result needs a result", "send_to_parent needs a message"} {
		if !got[i].isErr || !strings.Contains(got[i].text, want) {
			t.Errorf("answer %d = %+v, want an is_error mentioning %q", i, got[i], want)
		}
	}
	if s := h.threadStatus(t, child); s != "running" {
		t.Errorf("child = %q, want still running — a refused report ends nothing", s)
	}
	if n := h.countType(t, "agent.thread_message_sent"); n != 0 {
		t.Errorf("a refused call still messaged the coordinator")
	}
}

// send_to_parent reports progress without ending anything: the child's turn
// carries on, and the coordinator is woken to read the message.
func TestSendToParentLeavesTheChildsTurnRunning(t *testing.T) {
	h := newHarness(t, [][]provider.Chunk{{
		toolCall("t1", "send_to_parent", `{"message":"halfway there"}`),
		done("tool_use", 1),
	}}, nil)
	child := h.childTurn(t, "do the work")
	h.runOnce(t)

	got := h.answers(t)
	if len(got) != 1 || got[0].isErr || got[0].text != "Message sent." {
		t.Fatalf("answer = %+v", got)
	}
	if s := h.threadStatus(t, child); s != "running" {
		t.Errorf("child = %q, want still running — send_to_parent ends nothing", s)
	}
	if n := h.liveTurns(t, child); n != 1 {
		t.Errorf("child turns queued = %d, want its next turn", n)
	}
	if got := h.receivedTexts(t, ""); len(got) != 1 || got[0] != "halfway there" {
		t.Errorf("coordinator received %v", got)
	}
	if n := h.liveTurns(t, ""); n != 1 {
		t.Errorf("coordinator turns queued = %d, want 1", n)
	}
}

// The peer names a message carries, both directions, as the reference was
// recorded writing them (#675): every received row names its sender — the
// coordinator by its session agent's name — and a sent row names its target
// only when that target is a child, so a child's report has no to_agent_name
// key at all. The child's first request is pinned as well: replay names the
// coordinator by its role whatever the row now holds, so naming it on the wire
// moves no child's request prefix.
func TestThreadMessagesNameTheSenderAndOnlyAChildTarget(t *testing.T) {
	h := newHarness(t, [][]provider.Chunk{
		{
			toolCall("t1", "create_agent", `{"agent_name":"researcher","message":"find the papers"}`),
			toolCall("t2", "wait_for_agents", `{}`),
			done("tool_use", 2),
		},
		{toolCall("t3", "send_to_parent", `{"message":"halfway there"}`), done("tool_use", 1)},
	}, nil)
	h.roster(t, "researcher")
	h.wake(t, "coordinate the work")
	h.runOnce(t) // the spawn, and the wait parks the coordinator
	kids := h.children(t)
	if len(kids) != 1 {
		t.Fatalf("child threads = %d, want 1", len(kids))
	}
	child := kids[0].id
	h.runOnce(t) // the child's first turn, which reports

	primary := domain.PrimaryThreadID(h.sessionID).String()
	for _, tc := range []struct {
		name   string
		thread domain.ID
		typ    domain.EventType
		want   map[string]any
	}{
		{"the coordinator's send", "", domain.EventAgentThreadMessageSent,
			map[string]any{"to_session_thread_id": child.String(), "to_agent_name": "researcher"}},
		{"the child's task", child, domain.EventAgentThreadMessageReceived,
			map[string]any{"from_session_thread_id": primary, "from_agent_name": "fixture"}},
		{"the child's report", child, domain.EventAgentThreadMessageSent,
			map[string]any{"to_session_thread_id": primary}},
		{"the coordinator's copy", "", domain.EventAgentThreadMessageReceived,
			map[string]any{"from_session_thread_id": child.String(), "from_agent_name": "researcher"}},
	} {
		evs, err := h.log.List(context.Background(), h.sessionID, events.ListQuery{
			Scope: events.ScopeThread, ThreadID: tc.thread, Types: []string{string(tc.typ)}})
		if err != nil {
			t.Fatal(err)
		}
		if len(evs) != 1 {
			t.Fatalf("%s: %d rows, want 1", tc.name, len(evs))
		}
		var got map[string]any
		if err := json.Unmarshal(evs[0].Body, &got); err != nil {
			t.Fatal(err)
		}
		delete(got, "content")
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s = %v, want %v", tc.name, got, tc.want)
		}
	}

	calls := h.provider.calls
	if len(calls) != 2 {
		t.Fatalf("%d model calls, want the coordinator's and the child's", len(calls))
	}
	if msgs := calls[1].Messages; len(msgs) == 0 ||
		string(msgs[0].Content) != `[{"text":"[message from your coordinator]\n\nfind the papers","type":"text"}]` {
		t.Errorf("the child's request opens with %v, want its task from your coordinator", requestJSON(t, msgs))
	}
}

// Nothing re-enqueues a thread that exhausted its retries, so acknowledging a
// message to one would be a lie the coordinator acts on.
func TestSendToAgentRefusesAThreadOutOfRetries(t *testing.T) {
	h := newHarness(t, [][]provider.Chunk{{
		toolCall("t1", "send_to_agent", `{"agent_name":"worker","message":"try again"}`),
		done("tool_use", 1),
	}}, nil)
	h.roster(t, "worker")
	child := pgtest.NewChildThread(t, h.pool, h.sessionID)
	if _, err := h.pool.Exec(context.Background(),
		`UPDATE session_threads SET stop_reason = '{"type":"retries_exhausted"}'::jsonb WHERE id = $1`,
		child.String()); err != nil {
		t.Fatal(err)
	}
	h.wake(t, "nudge it")
	h.runOnce(t)

	got := h.answers(t)
	if len(got) != 1 || !got[0].isErr || !strings.Contains(got[0].text, "retries") {
		t.Fatalf("answer = %+v, want the stopped thread named", got)
	}
	if n := h.countType(t, "agent.thread_message_sent"); n != 0 {
		t.Errorf("a message was delivered to a thread nothing will wake")
	}
	if s := h.threadStatus(t, child); s != "idle" {
		t.Errorf("target = %q, want left alone", s)
	}
}

// A wait parks only on work still to come. A report already waiting above the
// turn's watermark is something to read, not something to wait for, so the
// turn chains instead — otherwise the coordinator would park on a message it
// already has. The answer is asserted whole: with a child still running the
// thread state below would look the same either way (the terminal branch
// chains on that same report), so the answer is the part of this that only
// the wait can produce.
func TestWaitDoesNotParkOnAnUnreadReport(t *testing.T) {
	h := newHarness(t, [][]provider.Chunk{{
		toolCall("t1", "wait_for_agents", `{}`),
		done("tool_use", 1),
	}}, nil)
	h.roster(t, "researcher")
	child := h.runningChild(t)
	h.wake(t, "coordinate")
	h.provider.onGenerate = func(callIndex int) {
		if callIndex != 0 {
			return
		}
		_, received, err := events.ThreadMessage(h.sessionID,
			events.ThreadPeer{ThreadID: child, AgentName: "worker"}, events.ThreadPeer{}, "found three papers")
		if err != nil {
			t.Errorf("build report: %v", err)
			return
		}
		if _, err := h.log.Append(context.Background(), h.sessionID, []events.NewEvent{received}); err != nil {
			t.Errorf("deliver report: %v", err)
		}
	}
	h.runOnce(t)

	got := h.answers(t)
	if len(got) != 1 || got[0].isErr || got[0].text != waitStartedAnswer {
		t.Fatalf("answer = %+v, want exactly %s", got, waitStartedAnswer)
	}
	if s := h.threadStatus(t, domain.PrimaryThreadID(h.sessionID)); s != "running" {
		t.Errorf("coordinator = %q, want chained on the report it already has", s)
	}
	if n := h.liveTurns(t, ""); n != 1 {
		t.Errorf("coordinator turns queued = %d, want the chained one", n)
	}
}

func TestCoordinatorRequestFailureEndsItsChildrenAndOutcome(t *testing.T) {
	h := newHarness(t, [][]provider.Chunk{{}}, []error{errors.New("request refused")})
	h.wakeOutcome(t, "finish the task", 2)
	child := h.runningChild(t)
	if _, err := h.queue.EnqueueThread(t.Context(), h.pool, h.envID, h.sessionID, child, queue.ModelTurn); err != nil {
		t.Fatal(err)
	}
	h.runOnce(t)
	if h.status(t) != "terminated" || h.threadStatus(t, child) != "terminated" || h.liveWork(t) != 0 {
		t.Fatal("coordinator failure left the session, child or queued work live")
	}
	if got := h.countType(t, "session.thread_status_terminated"); got != 2 {
		t.Errorf("thread termination events = %d, want child and primary", got)
	}
	outcomes := h.outcomes(t)
	if len(outcomes) != 1 || outcomes[0].Result != domain.OutcomeResultInterrupted || !strings.Contains(outcomes[0].Explanation, "model request failed") {
		t.Errorf("terminal outcomes = %+v", outcomes)
	}
	if got := h.countType(t, "span.outcome_evaluation_end"); got != 1 {
		t.Errorf("outcome end events = %d, want 1", got)
	}
	_, err := h.log.AppendTransition(t.Context(), h.sessionID, nil,
		[]events.ThreadTransition{{ThreadID: child, Status: domain.SessionRunning}}, events.AppendOptions{})
	if !errors.Is(err, events.ErrSessionTerminated) || h.threadStatus(t, child) != "terminated" {
		t.Errorf("late transition = %v, child = %s", err, h.threadStatus(t, child))
	}
}

// A child that runs out of retries stops for good, and only a message on the
// primary's log says so — with the primary woken to read it.
func TestChildTerminalFailureTellsTheCoordinator(t *testing.T) {
	h := newHarness(t, [][]provider.Chunk{{}}, []error{errors.New("the endpoint refused")})
	child := h.childTurn(t, "do the work")
	h.runOnce(t)

	if s := h.threadStatus(t, child); s != "idle" {
		t.Errorf("child = %q, want idle", s)
	}
	got := h.receivedTexts(t, "")
	if len(got) != 1 || !strings.Contains(got[0], "worker") || !strings.Contains(got[0], "retries") {
		t.Fatalf("coordinator was told %v, want the child's end named", got)
	}
	if s := h.threadStatus(t, domain.PrimaryThreadID(h.sessionID)); s != "running" {
		t.Errorf("coordinator = %q, want woken to read the notice", s)
	}
	if n := h.liveTurns(t, ""); n != 1 {
		t.Errorf("coordinator turns queued = %d, want 1", n)
	}
	h.wakeThenDelivery(t, "", "session.thread_status_running", "agent.thread_message_received")
	// The wake moved the session column and the child's own idle left it
	// there: the net is what the settlement must record, not the last move.
	if s := h.status(t); s != "running" {
		t.Errorf("session = %q, want running with its woken coordinator", s)
	}
}

// A report that lands while the coordinator's own turn is running is not
// pending input — an agent.* event is stamped processed at write — so the
// settlement finds it by seq and chains rather than idling past it.
func TestReportLandingMidTurnChainsTheCoordinator(t *testing.T) {
	h := newHarness(t, [][]provider.Chunk{
		agentReply("still thinking"),
		agentReply("read the report"),
	}, nil)
	h.roster(t, "researcher")
	h.wake(t, "coordinate")
	h.provider.onGenerate = func(callIndex int) {
		if callIndex != 0 {
			return
		}
		_, received, err := events.ThreadMessage(h.sessionID,
			events.ThreadPeer{ThreadID: "sthr_child", AgentName: "researcher"}, events.ThreadPeer{}, "found three papers")
		if err != nil {
			t.Errorf("build report: %v", err)
			return
		}
		if _, err := h.log.Append(context.Background(), h.sessionID, []events.NewEvent{received}); err != nil {
			t.Errorf("deliver report: %v", err)
		}
	}
	h.runOnce(t)

	if s := h.threadStatus(t, domain.PrimaryThreadID(h.sessionID)); s != "running" {
		t.Errorf("coordinator = %q, want chained on the unread report", s)
	}
	if n := h.liveTurns(t, ""); n != 1 {
		t.Errorf("coordinator turns queued = %d, want the chained one", n)
	}
	if n := h.countType(t, "session.status_idle"); n != 0 {
		t.Errorf("the coordinator idled past an unread report")
	}
}

// childReport writes what a child's report writes (delegate.report): its sent
// half on the child's own log, then the received half on the primary's. The
// child stays unarchived, so its message is a live child's; a child that
// reported with submit_result idles in the same commit, and its message is no
// less live for that.
func (h *harness) childReport(t *testing.T, child domain.ID, text string) {
	t.Helper()
	sent, received, err := events.ThreadMessage(h.sessionID,
		events.ThreadPeer{ThreadID: child, AgentName: "worker"}, events.ThreadPeer{}, text)
	if err != nil {
		t.Errorf("build report: %v", err)
		return
	}
	if _, err := h.log.Append(context.Background(), h.sessionID, []events.NewEvent{sent, received}); err != nil {
		t.Errorf("deliver report: %v", err)
	}
}

// archiveChild archives a child through the API, which delivers the
// coordinator the child's ending notice (notifyThreadArchived).
func (h *harness) archiveChild(t *testing.T, child domain.ID) {
	t.Helper()
	key := apitest.OwnedKey(t, h.pool)
	req := httptest.NewRequest(http.MethodPost,
		"/v1/sessions/"+h.sessionID.String()+"/threads/"+child.String()+"/archive", nil)
	req.Header.Set("x-api-key", key)
	rec := httptest.NewRecorder()
	api.NewHandler(h.pool, nil, nil, nil).ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Errorf("archive child: %d %s", rec.Code, rec.Body.String())
	}
}

// primaryReceived lists the agent.thread_message_received rows on the
// primary's own log.
func (h *harness) primaryReceived(t *testing.T) []domain.Event {
	t.Helper()
	recv, err := h.log.List(context.Background(), h.sessionID, events.ListQuery{
		Scope: events.ScopeThread, Types: []string{string(domain.EventAgentThreadMessageReceived)}})
	if err != nil {
		t.Fatal(err)
	}
	return recv
}

// A live child's message that lands around the primary's GRADING turn is an
// unread message, and a terminal settlement chains on it rather than idling
// past it — whether it landed during the grader's call, above the head the
// cycle read, or before the grading claim, below it (#801: the rule no longer
// depends on which). Grading consumes no input, so the received row is still
// unprocessed either way.
func TestReportLandingDuringGradingChainsThePrimary(t *testing.T) {
	for _, during := range []bool{false, true} {
		name := map[bool]string{false: "before the grading claim", true: "during the grader's call"}[during]
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, [][]provider.Chunk{
				agentReply("delegated"),
				graderReply("all criteria met", "satisfied"),
				agentReply("read the report"),
			}, nil)
			child := pgtest.NewChildThread(t, h.pool, h.sessionID)
			h.wakeOutcome(t, "Build a DCF model", 3)
			h.runOnce(t) // the agent's end_turn schedules the evaluation cycle
			if during {
				h.provider.onGenerate = func(callIndex int) {
					if callIndex == 1 { // the grader's own call
						h.childReport(t, child, "found three papers")
					}
				}
			} else {
				h.childReport(t, child, "found three papers")
			}
			h.runOnce(t) // the grading turn

			if s := h.status(t); s != "running" {
				t.Errorf("session after the verdict = %q, want chained on the live child's message", s)
			}
			if n := h.liveWork(t); n != 1 {
				t.Errorf("live items after the verdict = %d, want the chained turn", n)
			}
			if evals := h.outcomes(t); len(evals) != 1 || evals[0].Result != domain.OutcomeResultSatisfied {
				t.Errorf("outcomes = %+v, want the verdict settled all the same", evals)
			}
		})
	}
}

// After a terminal verdict or a failed grader call the primary never chains
// on an ending notice (#801, option 2): the platform's own received row about
// a child that stopped, which nothing sent. Before, the same archive notice
// idled the primary when it landed before the grading claim and chained a
// coordinator turn when it landed during the grader's call; now both idle, and
// the notice stays unprocessed (processed_at null) until the next request
// reads it. With budget left no acknowledgment turn follows, so none does yet.
func TestAnEndingNoticeAroundGradingNeverChainsThePrimary(t *testing.T) {
	for _, graderFails := range []bool{false, true} {
		for _, during := range []bool{false, true} {
			name := map[bool]string{false: "verdict", true: "failed grader call"}[graderFails] + "/" +
				map[bool]string{false: "archived before the claim", true: "archived during the call"}[during]
			t.Run(name, func(t *testing.T) {
				scripts := [][]provider.Chunk{agentReply("done"), graderReply("all criteria met", "satisfied")}
				var errs []error
				if graderFails {
					scripts[1] = nil
					errs = []error{nil, contextualError("model endpoint 500")}
				}
				h := newHarness(t, append(scripts, agentReply("read the notice")), errs)
				child := pgtest.NewChildThread(t, h.pool, h.sessionID)
				if _, err := h.pool.Exec(context.Background(),
					`UPDATE session_threads SET stop_reason = '{"type":"end_turn"}' WHERE id = $1`, child.String()); err != nil {
					t.Fatal(err)
				}
				h.wakeOutcome(t, "Build a DCF model", 3)
				h.runOnce(t) // the primary's end_turn is the quiescence: schedules the cycle
				if during {
					h.provider.onGenerate = func(callIndex int) {
						if callIndex == 1 { // the grader's own call
							h.archiveChild(t, child)
						}
					}
				} else {
					h.archiveChild(t, child)
				}
				h.runOnce(t) // the grading turn

				if s := h.status(t); s != "idle" {
					t.Errorf("session after the grading settlement = %q, want idle: an ending notice chains nothing", s)
				}
				if n := h.liveWork(t); n != 0 {
					t.Errorf("live items = %d, want none", n)
				}
				if found, err := h.brain.RunOnce(context.Background()); err != nil || found {
					t.Errorf("RunOnce after the settlement = %v, %v; want no coordinator turn", found, err)
				}
				if n := len(h.provider.calls); n != 2 {
					t.Errorf("provider calls = %d, want 2 (agent + grader)", n)
				}
				recv := h.primaryReceived(t)
				if len(recv) != 1 || !strings.Contains(string(recv[0].Body), "was archived") {
					t.Fatalf("primary's received rows = %+v, want the archive notice alone", recv)
				}
				if recv[0].ProcessedAt != nil {
					t.Errorf("notice processed_at = %v, want null: no request has read it", recv[0].ProcessedAt)
				}
			})
		}
	}
}

// "Live" is the sender's thread, not the message: a child's report that a
// client's archive then overtook is a message from a child that is gone, and
// the terminal settlement chains on neither it nor the archive's notice (#801).
func TestAReportFromAChildArchivedSinceDoesNotChainATerminalVerdict(t *testing.T) {
	h := newHarness(t, [][]provider.Chunk{
		agentReply("delegated"),
		graderReply("all criteria met", "satisfied"),
		agentReply("read the report"),
	}, nil)
	child := pgtest.NewChildThread(t, h.pool, h.sessionID)
	if _, err := h.pool.Exec(context.Background(),
		`UPDATE session_threads SET stop_reason = '{"type":"end_turn"}' WHERE id = $1`, child.String()); err != nil {
		t.Fatal(err)
	}
	h.wakeOutcome(t, "Build a DCF model", 3)
	h.runOnce(t) // the agent's end_turn schedules the evaluation cycle
	h.provider.onGenerate = func(callIndex int) {
		if callIndex == 1 { // the grader's own call
			h.childReport(t, child, "found three papers")
			h.archiveChild(t, child)
		}
	}
	h.runOnce(t) // the grading turn

	if s := h.status(t); s != "idle" {
		t.Errorf("session after the verdict = %q, want idle: the report's sender is archived", s)
	}
	if n := h.liveWork(t); n != 0 {
		t.Errorf("live items = %d, want none", n)
	}
}

// A notice is told from a message by the send that pairs with it, never by
// its text (#801): an ending notice that repeats, word for word, a message the
// child sent earlier — to the coordinator, whose own received row already
// answered that send, or to a sibling — has no send of its own, and a terminal
// settlement chains on neither.
func TestAnEndingNoticeRepeatingAMessageDoesNotChainATerminalVerdict(t *testing.T) {
	const text = "[agent worker ended its turn without reporting]"
	for _, toSibling := range []bool{false, true} {
		name := map[bool]string{false: "sent to the coordinator", true: "sent to a sibling"}[toSibling]
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, [][]provider.Chunk{
				agentReply("done"),
				graderReply("all criteria met", "satisfied"),
				agentReply("read the notice"),
			}, nil)
			child := pgtest.NewChildThread(t, h.pool, h.sessionID)
			if _, err := h.pool.Exec(context.Background(),
				`UPDATE session_threads SET stop_reason = '{"type":"end_turn"}' WHERE id = $1`, child.String()); err != nil {
				t.Fatal(err)
			}
			if toSibling {
				sibling := pgtest.NewChildThread(t, h.pool, h.sessionID)
				sent, received, err := events.ThreadMessage(h.sessionID,
					events.ThreadPeer{ThreadID: child, AgentName: "worker"},
					events.ThreadPeer{ThreadID: sibling, AgentName: "worker"}, text)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := h.log.Append(context.Background(), h.sessionID, []events.NewEvent{sent, received}); err != nil {
					t.Fatal(err)
				}
			}
			h.wakeOutcome(t, "Build a DCF model", 3)
			if !toSibling {
				h.childReport(t, child, text) // read by the agent's own turn
			}
			h.runOnce(t) // the primary's end_turn is the quiescence: schedules the cycle
			for _, r := range h.primaryReceived(t) {
				if r.ProcessedAt == nil {
					t.Fatalf("the earlier message is unread before grading: %+v", r)
				}
			}
			h.provider.onGenerate = func(callIndex int) {
				if callIndex == 1 { // the grader's own call
					notice, err := events.ThreadEnded(h.sessionID, child, "worker", text)
					if err != nil {
						t.Error(err)
						return
					}
					if _, err := h.log.Append(context.Background(), h.sessionID, []events.NewEvent{notice}); err != nil {
						t.Error(err)
					}
				}
			}
			h.runOnce(t) // the grading turn

			if s := h.status(t); s != "idle" {
				t.Errorf("session after the verdict = %q, want idle: the notice has no send of its own", s)
			}
			if n := h.liveWork(t); n != 0 {
				t.Errorf("live items = %d, want none", n)
			}
			if n := len(h.provider.calls); n != 2 {
				t.Errorf("provider calls = %d, want 2 (agent + grader)", n)
			}
		})
	}
}

// The grading cycle's other settlement makes the same check: a grader call
// that failed renders no verdict, but the live child's report that landed
// while it ran is still unread, so the failure chains the primary instead of
// idling it retries_exhausted with a message nothing would ever read.
func TestReportLandingDuringAFailedGradeChainsThePrimary(t *testing.T) {
	h := newHarness(t, [][]provider.Chunk{
		agentReply("delegated"),
		{}, // the grader's own call fails
	}, []error{nil, contextualError("model endpoint 500")})
	child := pgtest.NewChildThread(t, h.pool, h.sessionID)
	h.wakeOutcome(t, "Build a DCF model", 3)
	h.runOnce(t) // the agent's end_turn schedules the evaluation cycle
	h.provider.onGenerate = func(callIndex int) {
		if callIndex == 1 { // the grader's own call
			h.childReport(t, child, "found three papers")
		}
	}
	h.runOnce(t) // the grading turn, whose call fails

	if s := h.status(t); s != "running" {
		t.Errorf("session after the failed grade = %q, want chained on the report that landed mid-grade", s)
	}
	if n := h.liveWork(t); n != 1 {
		t.Errorf("live items = %d, want the chained turn", n)
	}
	// The chain is what the error event advertises, so the difference is
	// visible to a client as well as to the queue.
	if got := h.retryStatus(t); got != "retrying" {
		t.Errorf("retry_status = %q, want retrying — the turn is coming back", got)
	}
	if evals := h.outcomes(t); len(evals) != 1 || evals[0].Result != domain.OutcomeResultRunning {
		t.Errorf("outcomes = %+v, want the entry reverted to running", evals)
	}
}

// A wait parks nothing while a call this turn made is still outstanding: the
// turn suspends running like any tool turn and the driver's drain wakes it
// (decision 6). Parking would idle the thread with its call unanswered, and
// no drain, result trigger or message moves an idle thread.
func TestWaitSharingItsTurnWithAToolCallDoesNotPark(t *testing.T) {
	h := newHarnessEnv(t, "cloud", [][]provider.Chunk{{
		toolCall("t1", "bash", `{"command":"ls"}`),
		toolCall("t2", "wait_for_agents", `{}`),
		done("tool_use", 2),
	}}, nil)
	h.builtins(t)
	h.roster(t, "researcher")
	h.runningChild(t)
	h.wake(t, "coordinate")
	h.runOnce(t)

	if s := h.threadStatus(t, domain.PrimaryThreadID(h.sessionID)); s != "running" {
		t.Errorf("coordinator = %q, want running with its bash call outstanding", s)
	}
	if n := h.countType(t, "session.thread_status_idle"); n != 0 {
		t.Errorf("the coordinator parked while its own tool call was outstanding")
	}
	if n := h.liveOf(t, queue.ToolExec); n != 1 {
		t.Errorf("tool_exec items = %d, want the one the bash call needs", n)
	}
	if n := h.liveTurns(t, ""); n != 0 {
		t.Errorf("coordinator turns queued = %d, want none — the drain wakes it", n)
	}
	got := h.answers(t)
	if len(got) != 1 || got[0].isErr || !strings.Contains(got[0].text, `"timed_out":false`) {
		t.Fatalf("answers = %v, want the wait answered and the bash call left to its driver", got)
	}
}

// The same rule for the call a client answers: the thread stays running so
// the control plane's tool-result trigger — which fires only on a running
// thread — can resume it when the custom tool's result arrives.
func TestWaitSharingItsTurnWithAClientToolCallDoesNotPark(t *testing.T) {
	h := newHarness(t, [][]provider.Chunk{{
		toolCall("t1", "lookup", `{"q":"papers"}`),
		toolCall("t2", "wait_for_agents", `{}`),
		done("tool_use", 2),
	}}, nil)
	h.customTool(t, "lookup")
	h.roster(t, "researcher")
	h.runningChild(t)
	h.wake(t, "coordinate")
	h.runOnce(t)

	if s := h.threadStatus(t, domain.PrimaryThreadID(h.sessionID)); s != "idle" {
		t.Errorf("coordinator = %q, want requires_action with its custom call outstanding", s)
	}
	if n := h.liveWork(t); n != 0 {
		t.Errorf("live items = %d, want none — the client's result is what resumes this turn", n)
	}
	if n := h.countType(t, "session.thread_status_idle"); n != 1 {
		t.Errorf("the coordinator did not advertise the custom result wait")
	}
}

// A message delivered to a child that was running when it landed is read at
// that child's next settle, and its own submit_result is one: the report goes
// out, and the unread message chains the child's next turn instead of
// stranding on an idle thread nothing will wake.
func TestSubmitResultChainsOnAMessageDeliveredMidTurn(t *testing.T) {
	h := newHarness(t, [][]provider.Chunk{{
		toolCall("t1", "submit_result", `{"result":"found three papers"}`),
		done("tool_use", 1),
	}}, nil)
	child := h.childTurn(t, "find the papers")
	h.provider.onGenerate = func(callIndex int) {
		if callIndex != 0 {
			return
		}
		_, received, err := events.ThreadMessage(h.sessionID, events.ThreadPeer{},
			events.ThreadPeer{ThreadID: child, AgentName: "worker"}, "also check the citations")
		if err != nil {
			t.Errorf("build message: %v", err)
			return
		}
		if _, err := h.log.Append(context.Background(), h.sessionID, []events.NewEvent{received}); err != nil {
			t.Errorf("deliver message: %v", err)
		}
	}
	h.runOnce(t)

	if got := h.receivedTexts(t, ""); len(got) != 1 || got[0] != "found three papers" {
		t.Errorf("coordinator received %v, want the report", got)
	}
	if s := h.threadStatus(t, child); s != "running" {
		t.Errorf("child = %q, want chained on the message it has not read", s)
	}
	if n := h.liveTurns(t, child); n != 1 {
		t.Errorf("child turns queued = %d, want the chained one", n)
	}
}

// What that chain can end in, and the reason the ending notice is worded
// about the turn rather than the thread: the chained turn answers the
// coordinator's message in prose, calling no submit_result, so the
// coordinator is told its child yielded without answering — the only thing
// that says so — one message after the report it just read. The wording is
// asserted because it is the whole point: "it never reported" would
// contradict the report above it on the same log.
func TestAReportedChildThatYieldsIsToldOnForTheTurn(t *testing.T) {
	h := newHarness(t, [][]provider.Chunk{
		{toolCall("t1", "submit_result", `{"result":"found three papers"}`), done("tool_use", 1)},
		agentReply("nothing to add"),
	}, nil)
	// The coordinator runs throughout, so neither the report nor the notice
	// wakes it and the only queued turn is the child's own chain — which is
	// what makes the second claim below deterministic.
	if _, err := h.pool.Exec(context.Background(),
		`UPDATE session_threads SET status = 'running' WHERE id = $1`,
		domain.PrimaryThreadID(h.sessionID).String()); err != nil {
		t.Fatal(err)
	}
	child := h.childTurn(t, "find the papers")
	h.provider.onGenerate = func(callIndex int) {
		if callIndex != 0 {
			return
		}
		_, received, err := events.ThreadMessage(h.sessionID, events.ThreadPeer{},
			events.ThreadPeer{ThreadID: child, AgentName: "worker"}, "also check the citations")
		if err != nil {
			t.Errorf("build message: %v", err)
			return
		}
		if _, err := h.log.Append(context.Background(), h.sessionID, []events.NewEvent{received}); err != nil {
			t.Errorf("deliver message: %v", err)
		}
	}
	h.runOnce(t) // the report, chained on the message that landed mid-turn
	h.runOnce(t) // the chained turn, answered in prose

	got := h.receivedTexts(t, "")
	if len(got) != 2 || got[0] != "found three papers" {
		t.Fatalf("coordinator received %v, want the report then the notice", got)
	}
	if !strings.Contains(got[1], "without reporting") || !strings.Contains(got[1], "this turn") {
		t.Errorf("notice = %q, want the turn named rather than the thread's whole life", got[1])
	}
	if s := h.threadStatus(t, child); s != "idle" {
		t.Errorf("child = %q, want idle on its own end_turn", s)
	}
}

// A user.message that lands mid-turn enqueues nothing — the API's message arm
// needs an idle thread — so every settlement chains on it instead. A wait
// that parked on one would leave it unread with no trigger at all, so having
// something to read beats having something to wait for.
func TestWaitDoesNotParkOnAMessageDeliveredMidTurn(t *testing.T) {
	h := newHarness(t, [][]provider.Chunk{{
		toolCall("t1", "wait_for_agents", `{}`),
		done("tool_use", 1),
	}}, nil)
	h.roster(t, "researcher")
	h.runningChild(t)
	h.wake(t, "coordinate")
	h.provider.onGenerate = func(callIndex int) {
		if callIndex != 0 {
			return
		}
		payload, _ := json.Marshal(map[string]any{
			"content": []map[string]string{{"type": "text", "text": "one more thing"}},
		})
		if _, err := h.log.Append(context.Background(), h.sessionID,
			[]events.NewEvent{{Type: domain.EventUserMessage, Payload: payload}}); err != nil {
			t.Errorf("deliver message: %v", err)
		}
	}
	h.runOnce(t)

	got := h.answers(t)
	if len(got) != 1 || got[0].isErr || got[0].text != waitStartedAnswer {
		t.Fatalf("answer = %+v, want exactly %s", got, waitStartedAnswer)
	}
	if s := h.threadStatus(t, domain.PrimaryThreadID(h.sessionID)); s != "running" {
		t.Errorf("coordinator = %q, want chained on the message it has not read", s)
	}
	if n := h.liveTurns(t, ""); n != 1 {
		t.Errorf("coordinator turns queued = %d, want the chained one", n)
	}
}

// deliverMidRequest appends a child's report to the primary the way a
// delivery to a running coordinator does — the received row alone — from
// inside the coordinator's first request.
func (h *harness) deliverMidRequest(t *testing.T, text string) {
	h.provider.onGenerate = func(callIndex int) {
		if callIndex != 0 {
			return
		}
		_, received, err := events.ThreadMessage(h.sessionID,
			events.ThreadPeer{ThreadID: "sthr_child", AgentName: "researcher"}, events.ThreadPeer{}, text)
		if err != nil {
			t.Errorf("build report: %v", err)
			return
		}
		if _, err := h.log.Append(context.Background(), h.sessionID, []events.NewEvent{received}); err != nil {
			t.Errorf("deliver report: %v", err)
		}
	}
}

// threadRows lists one thread's rows of one type; the empty id is the primary.
func (h *harness) threadRows(t *testing.T, tid domain.ID, typ domain.EventType) []domain.Event {
	t.Helper()
	evs, err := h.log.List(context.Background(), h.sessionID, events.ListQuery{
		Scope: events.ScopeThread, ThreadID: tid, Types: []string{string(typ)}})
	if err != nil {
		t.Fatal(err)
	}
	return evs
}

// A report that lands while the coordinator's request is in flight is read by
// the chained request after the reply that never saw it (#793 item 4), so
// that request ends on the report rather than on the assistant's reply. The
// report is unprocessed until then — delivery is not consumption — and is
// stamped 1 µs before the start of the request that reads it.
func TestAReportLandingMidRequestReplaysAfterTheReply(t *testing.T) {
	h := newHarness(t, [][]provider.Chunk{
		agentReply("still thinking"),
		agentReply("read the report"),
	}, nil)
	h.roster(t, "researcher")
	h.wake(t, "coordinate")
	h.deliverMidRequest(t, "found three papers")
	h.runOnce(t)
	if got := h.threadRows(t, "", domain.EventAgentThreadMessageReceived); len(got) != 1 || got[0].ProcessedAt != nil {
		t.Fatalf("after the first turn, received = %v, want one unprocessed report", got)
	}
	h.runOnce(t)

	req := h.provider.calls[1]
	if len(req.Messages) != 3 || req.Messages[1].Role != "assistant" || req.Messages[2].Role != "user" ||
		!strings.Contains(string(req.Messages[2].Content), "found three papers") {
		t.Fatalf("chained request = %+v, want coordinate, the reply, then the report", req.Messages)
	}
	starts := h.threadRows(t, "", domain.EventSpanModelRequestStart)
	got := h.threadRows(t, "", domain.EventAgentThreadMessageReceived)
	if len(starts) != 2 || got[0].ProcessedAt == nil ||
		!got[0].ProcessedAt.Equal(starts[1].ProcessedAt.Add(-time.Microsecond)) {
		t.Errorf("report processed_at = %v, want 1 µs before the second start (%v)", got[0].ProcessedAt, starts)
	}
}

// The same report landing while the coordinator's wait_for_agents request is
// in flight: the wait does not park (it is unread), and the chained request
// reads it after the wait's answer, in the user turn that answers the call.
func TestAReportLandingDuringAWaitReplaysAfterTheWaitsAnswer(t *testing.T) {
	h := newHarness(t, [][]provider.Chunk{
		{toolCall("t1", "wait_for_agents", `{}`), done("tool_use", 1)},
		agentReply("read the report"),
	}, nil)
	h.roster(t, "researcher")
	h.runningChild(t)
	h.wake(t, "coordinate")
	h.deliverMidRequest(t, "found three papers")
	h.runOnce(t)
	if got := h.answers(t); len(got) != 1 || got[0].text != waitStartedAnswer {
		t.Fatalf("answer = %+v, want %s", got, waitStartedAnswer)
	}
	h.runOnce(t)

	req := h.provider.calls[1]
	if len(req.Messages) != 3 {
		t.Fatalf("chained request = %+v, want coordinate, the wait, its answer", req.Messages)
	}
	var answer []map[string]any
	_ = json.Unmarshal(req.Messages[2].Content, &answer)
	if len(answer) != 2 || answer[0]["type"] != "tool_result" ||
		!strings.Contains(fmt.Sprint(answer[1]["text"]), "found three papers") {
		t.Errorf("answering user turn = %v, want the wait's result, then the report", answer)
	}
}

// A delivery that wakes its target writes the received row unprocessed; the
// woken target's first request stamps it, 1 µs before its start.
func TestAWakingDeliveryIsProcessedWhenTheWokenRequestStarts(t *testing.T) {
	h := newHarness(t, [][]provider.Chunk{
		{toolCall("t1", "send_to_agent", `{"agent_name":"worker","message":"one more thing"}`), done("tool_use", 1)},
		agentReply("ok"),
		agentReply("ok"),
	}, nil)
	h.roster(t, "worker")
	child := pgtest.NewChildThread(t, h.pool, h.sessionID)
	h.wake(t, "follow up")
	h.runOnce(t)
	if got := h.threadRows(t, child, domain.EventAgentThreadMessageReceived); len(got) != 1 || got[0].ProcessedAt != nil {
		t.Fatalf("delivered = %v, want one unprocessed message", got)
	}
	// The coordinator's chained turn and the child's woken one, in the
	// queue's order.
	h.runOnce(t)
	h.runOnce(t)
	starts := h.threadRows(t, child, domain.EventSpanModelRequestStart)
	got := h.threadRows(t, child, domain.EventAgentThreadMessageReceived)
	if len(starts) != 1 || got[0].ProcessedAt == nil ||
		!got[0].ProcessedAt.Equal(starts[0].ProcessedAt.Add(-time.Microsecond)) {
		t.Errorf("delivered processed_at = %v, want 1 µs before the child's start (%v)", got[0].ProcessedAt, starts)
	}
}

// Nothing running and a report already waiting is the one combination where
// the wait's own answer is the whole of the difference: it must not say that
// no reports are pending — the coordinator has one, and would be told to
// conclude on a report it has not read — and it must not park either, because
// the turn chains to read it. Neither of the two tests above can catch this:
// with a child running the answer is the same whatever the probe decides.
func TestWaitWithNothingRunningStartsAWaitWhenAReportIsUnread(t *testing.T) {
	h := newHarness(t, [][]provider.Chunk{{
		toolCall("t1", "wait_for_agents", `{}`),
		done("tool_use", 1),
	}}, nil)
	h.roster(t, "researcher")
	// Idle on no reason at all: nothing to wait for — the child has finished.
	child := pgtest.NewChildThread(t, h.pool, h.sessionID)
	h.wake(t, "coordinate")
	h.provider.onGenerate = func(callIndex int) {
		if callIndex != 0 {
			return
		}
		_, received, err := events.ThreadMessage(h.sessionID,
			events.ThreadPeer{ThreadID: child, AgentName: "worker"}, events.ThreadPeer{}, "found three papers")
		if err != nil {
			t.Errorf("build report: %v", err)
			return
		}
		if _, err := h.log.Append(context.Background(), h.sessionID, []events.NewEvent{received}); err != nil {
			t.Errorf("deliver report: %v", err)
		}
	}
	h.runOnce(t)

	got := h.answers(t)
	if len(got) != 1 || got[0].isErr || got[0].text != waitStartedAnswer {
		t.Fatalf("answer = %+v, want exactly %s", got, waitStartedAnswer)
	}
	if s := h.threadStatus(t, domain.PrimaryThreadID(h.sessionID)); s != "running" {
		t.Errorf("coordinator = %q, want chained on the report it already has", s)
	}
	if n := h.liveTurns(t, ""); n != 1 {
		t.Errorf("coordinator turns queued = %d, want the chained one", n)
	}
	if n := h.countType(t, "session.thread_status_idle"); n != 0 {
		t.Errorf("the coordinator idled with a report unread")
	}
}

// A child whose turn simply ends — no submit_result, nothing to report — is
// the ending nothing else announces, and a coordinator parked on a wait has
// no other trigger. So it is delivered like every other ending, and woken
// like the one out of retries: both are endings with no client behind them.
func TestChildEndingWithoutReportingTellsTheCoordinator(t *testing.T) {
	h := newHarness(t, [][]provider.Chunk{agentReply("I looked, and found nothing")}, nil)
	child := h.childTurn(t, "find the papers")
	h.runOnce(t)

	if s := h.threadStatus(t, child); s != "idle" {
		t.Errorf("child = %q, want idle on its own end_turn", s)
	}
	got := h.receivedTexts(t, "")
	if len(got) != 1 || !strings.Contains(got[0], "worker") || !strings.Contains(got[0], "without reporting") {
		t.Fatalf("coordinator was told %v, want the child's ending named", got)
	}
	if s := h.threadStatus(t, domain.PrimaryThreadID(h.sessionID)); s != "running" {
		t.Errorf("coordinator = %q, want woken to read the notice", s)
	}
	if n := h.liveTurns(t, ""); n != 1 {
		t.Errorf("coordinator turns queued = %d, want 1", n)
	}
	if s := h.status(t); s != "running" {
		t.Errorf("session = %q, want running with its woken coordinator", s)
	}
}

// The request prefix is what a coordinator pays for on every turn: each turn
// must assemble the same tools and the same leading messages as the turn before
// it, or the cached prefix is lost each time. Three turns, because the first
// replays only its seeding message — it is the delegation tool_use and the
// tool_result answering it, event-id-keyed and composed inside the settlement,
// that a change would move.
func TestTwoCoordinatorTurnsShareARequestPrefix(t *testing.T) {
	h := newHarness(t, [][]provider.Chunk{
		{toolCall("t1", "create_agent", `{"agent_name":"researcher","message":"find the papers"}`), done("tool_use", 1)},
		{toolCall("t2", "list_agents", `{}`), done("tool_use", 1)},
		agentReply("delegated"),
	}, nil)
	h.roster(t, "researcher")
	h.wake(t, "coordinate")
	h.runOnce(t) // the spawn chains the coordinator's next turn
	h.runOnce(t) // so does the list — the child's own turn is younger work
	h.runOnce(t)

	calls := h.provider.calls
	if len(calls) != 3 {
		t.Fatalf("%d model calls, want three coordinator turns", len(calls))
	}
	// The compared prefix must hold what the settlement wrote, or this test
	// passes over a seeding message and proves nothing.
	second := requestJSON(t, calls[1].Messages)
	for _, want := range []string{`"type":"tool_use"`, `"type":"tool_result"`} {
		if !strings.Contains(strings.Join(second, "\n"), want) {
			t.Fatalf("the replayed prefix carries no %s block:\n%s", want, strings.Join(second, "\n"))
		}
	}
	for turn := 1; turn < len(calls); turn++ {
		prev, cur := calls[turn-1], calls[turn]
		if len(prev.Tools) != len(cur.Tools) {
			t.Fatalf("turn %d: tools = %d, want the %d of the turn before", turn, len(cur.Tools), len(prev.Tools))
		}
		for i := range prev.Tools {
			if string(prev.Tools[i]) != string(cur.Tools[i]) {
				t.Errorf("turn %d: tool %d moved:\n%s\n%s", turn, i, prev.Tools[i], cur.Tools[i])
			}
		}
		before, after := requestJSON(t, prev.Messages), requestJSON(t, cur.Messages)
		if len(after) <= len(before) {
			t.Fatalf("turn %d replayed %d messages, want more than the %d before it", turn, len(after), len(before))
		}
		for i := range before {
			if before[i] != after[i] {
				t.Errorf("turn %d: message %d moved:\n%s\n%s", turn, i, before[i], after[i])
			}
		}
	}
}

// requestJSON renders one request's replayed messages for comparison. A
// discarded marshal error would compare "" to "" and pass, which is the one
// way this comparison can lie.
func requestJSON(t *testing.T, msgs []provider.Message) []string {
	t.Helper()
	out := make([]string, len(msgs))
	for i, m := range msgs {
		raw, err := json.Marshal(m)
		if err != nil {
			t.Fatalf("message %d: %v", i, err)
		}
		out[i] = string(raw)
	}
	return out
}

// slicesEq compares two string slices.
func slicesEq(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// Bounding the settlement chain (#442). A turn whose calls were all
// settlement-executed hands its own model_turn straight back, so nothing
// outside the model's own choices ends the run — and every shape that reaches
// it is one a model repeats. The count rides on the item; maxSettlementChain
// is what reads it.

// chainCount reads the consecutive-settlement count off the primary's live
// model_turn item — queue.RequeueSettlement's own record of how long the
// current chain is.
func (h *harness) chainCount(t *testing.T, tid domain.ID) int {
	t.Helper()
	var n int
	if err := h.pool.QueryRow(context.Background(),
		`SELECT COALESCE((metadata->>'settlement_chain')::int, 0) FROM work_items
		  WHERE session_id = $1 AND kind = 'model_turn'
		    AND thread_id IS NOT DISTINCT FROM $2 AND state <> 'stopped'`,
		h.sessionID.String(), events.NullableThread(tid)).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// setChainCount puts the primary's live turn partway into a chain, so a test
// can reach the cap without paying for the turns that would get there.
func (h *harness) setChainCount(t *testing.T, tid domain.ID, n int) {
	t.Helper()
	tag, err := h.pool.Exec(context.Background(),
		`UPDATE work_items SET metadata = jsonb_set(metadata, '{settlement_chain}', to_jsonb($3::int), true)
		  WHERE session_id = $1 AND kind = 'model_turn'
		    AND thread_id IS NOT DISTINCT FROM $2 AND state <> 'stopped'`,
		h.sessionID.String(), events.NullableThread(tid), n)
	if err != nil {
		t.Fatal(err)
	}
	if tag.RowsAffected() != 1 {
		t.Fatalf("seed chain count: %d rows, want 1", tag.RowsAffected())
	}
}

func (h *harness) delegationTurns(t *testing.T) int {
	t.Helper()
	var n int
	if err := h.pool.QueryRow(context.Background(),
		`SELECT delegation_turns FROM sessions WHERE id = $1`, h.sessionID.String()).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// setDelegationTurns puts the session near its delegation budget, so a test can
// reach the bound without paying for the 625 turns that would get there.
func (h *harness) setDelegationTurns(t *testing.T, n int) {
	t.Helper()
	tag, err := h.pool.Exec(context.Background(),
		`UPDATE sessions SET delegation_turns = $2 WHERE id = $1`, h.sessionID.String(), n)
	if err != nil {
		t.Fatal(err)
	}
	if tag.RowsAffected() != 1 {
		t.Fatalf("seed delegation turns: %d rows, want 1", tag.RowsAffected())
	}
}

// threadStop reads a thread's stored stop_reason. The session's own fold can
// differ — a coordinator idling under a running child leaves the session
// running — so a thread-level settlement is asserted here, not on the session.
func (h *harness) threadStop(t *testing.T, tid domain.ID) domain.StopReason {
	t.Helper()
	var raw []byte
	if err := h.pool.QueryRow(context.Background(),
		`SELECT stop_reason FROM session_threads WHERE id = $1`, tid.String()).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var sr domain.StopReason
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &sr); err != nil {
			t.Fatal(err)
		}
	}
	return sr
}

// Each chained turn adds one to the count, and the item carries it across
// turns — it has to, because the next turn of a chain may be claimed by a
// different brain.
func TestSettlementChainCountsItsConsecutiveTurns(t *testing.T) {
	h := newHarness(t, [][]provider.Chunk{
		{toolCall("t1", "list_agents", `{}`), done("tool_use", 1)},
		{toolCall("t2", "list_agents", `{}`), done("tool_use", 1)},
	}, nil)
	h.roster(t, "researcher")
	h.wake(t, "delegate")

	h.runOnce(t)
	if n := h.chainCount(t, ""); n != 1 {
		t.Errorf("count after one chained turn = %d, want 1", n)
	}
	h.runOnce(t)
	if n := h.chainCount(t, ""); n != 2 {
		t.Errorf("count after two chained turns = %d, want 2", n)
	}
	if s := h.threadStatus(t, domain.PrimaryThreadID(h.sessionID)); s != "running" {
		t.Errorf("coordinator = %q, want running with its next turn queued", s)
	}
}

// One turn below the cap still chains: the boundary is the cap itself, not
// its neighbourhood.
func TestSettlementChainBelowTheCapStillChains(t *testing.T) {
	h := newHarness(t, [][]provider.Chunk{
		{toolCall("t1", "list_agents", `{}`), done("tool_use", 1)},
	}, nil)
	h.roster(t, "researcher")
	h.wake(t, "delegate")
	h.setChainCount(t, "", 23) // this turn is the 24th; the 25th is the cut

	h.runOnce(t)
	if s := h.threadStatus(t, domain.PrimaryThreadID(h.sessionID)); s != "running" {
		t.Errorf("coordinator = %q, want running one turn below the cap", s)
	}
	if n := h.chainCount(t, ""); n != 24 {
		t.Errorf("count = %d, want 24", n)
	}
	if n := h.countType(t, "session.error"); n != 0 {
		t.Errorf("session.error = %d, want none below the cap", n)
	}
}

// At the cap the chain is cut. The thread idles on end_turn — so the fold
// lets the session leave running, and archive and delete stop refusing — and
// a session.error says why, which an end_turn alone could not: it is
// indistinguishable from a coordinator that finished. The call is still
// answered: the turn is settled, not failed.
func TestSettlementChainIsCutAtTheCap(t *testing.T) {
	h := newHarness(t, [][]provider.Chunk{
		{toolCall("t1", "list_agents", `{}`), done("tool_use", 1)},
	}, nil)
	h.roster(t, "researcher")
	h.wake(t, "delegate")
	h.setChainCount(t, "", 24) // this turn is the 25th — maxSettlementChain

	h.runOnce(t)
	primary := domain.PrimaryThreadID(h.sessionID)
	if s := h.threadStatus(t, primary); s != "idle" {
		t.Errorf("coordinator = %q, want idle once the chain is cut", s)
	}
	if got := h.threadStop(t, primary).Type; got != domain.StopEndTurn {
		t.Errorf("stop_reason = %q, want end_turn", got)
	}
	if n := h.liveTurns(t, ""); n != 0 {
		t.Errorf("coordinator turns queued = %d, want none", n)
	}
	errs := h.eventsOfType(t, domain.EventSessionError)
	if len(errs) != 1 {
		t.Fatalf("session.error = %d, want the one naming the cut chain", len(errs))
	}
	var payload struct {
		Error struct {
			Type        string `json:"type"`
			Message     string `json:"message"`
			RetryStatus struct {
				Type string `json:"type"`
			} `json:"retry_status"`
		} `json:"error"`
	}
	if err := json.Unmarshal(errs[0].Body, &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Error.Type != "delegation_chain_exhausted_error" {
		t.Errorf("error type = %q, want delegation_chain_exhausted_error", payload.Error.Type)
	}
	if !strings.Contains(payload.Error.Message, "25") {
		t.Errorf("message = %q, want the count it actually ran", payload.Error.Message)
	}
	// #567 round 5: this run is 25 consecutive successful list_agents calls —
	// each one a real, settlement-owned tool call — so "ran no tool" would be
	// false of it specifically; the message must describe the condition that
	// actually holds (settlement-owned answers, nothing external to wait for)
	// rather than claim no tool ran at all.
	if strings.Contains(payload.Error.Message, "ran no tool") {
		t.Errorf("message = %q, want no claim that no tool ran — list_agents is a tool", payload.Error.Message)
	}
	// Required on every variant of the reference's error union, and carried
	// by every other session.error this platform writes.
	if payload.Error.RetryStatus.Type != "exhausted" {
		t.Errorf("retry_status = %q, want exhausted — nothing will retry on its own",
			payload.Error.RetryStatus.Type)
	}
	if got := h.answers(t); len(got) != 1 || got[0].isErr {
		t.Errorf("answers = %v, want list_agents answered as usual", got)
	}
}

// Input is progress, so it chains past the cap and resets the count: the
// bound exists for a thread nobody is feeding, not for a busy coordinator
// that has been working for a while.
func TestInputAtTheCapChainsAnywayAndResetsTheCount(t *testing.T) {
	h := newHarness(t, [][]provider.Chunk{
		{toolCall("t1", "list_agents", `{}`), done("tool_use", 1)},
	}, nil)
	h.roster(t, "researcher")
	h.provider.onGenerate = func(call int) {
		if call != 0 {
			return
		}
		payload, _ := json.Marshal(map[string]any{"content": "keep going"})
		if _, err := h.log.Append(context.Background(), h.sessionID, []events.NewEvent{
			{Type: domain.EventUserMessage, Payload: payload},
		}); err != nil {
			t.Errorf("mid-turn append: %v", err)
		}
	}
	h.wake(t, "delegate")
	h.setChainCount(t, "", 24) // this turn would otherwise be the cut

	h.runOnce(t)
	if s := h.threadStatus(t, domain.PrimaryThreadID(h.sessionID)); s != "running" {
		t.Errorf("coordinator = %q, want running: input chains past the cap", s)
	}
	if n := h.chainCount(t, ""); n != 0 {
		t.Errorf("count = %d, want 0 — the chain the input took is not the one being bounded", n)
	}
	if n := h.countType(t, "session.error"); n != 0 {
		t.Errorf("session.error = %d, want none: nothing was cut", n)
	}
}

// A chain of turns that answered nothing but an unoffered name is bounded by
// the same per-thread cap as a chain of genuine delegation calls — the run
// being bounded is "answered by this settlement with nothing feeding it",
// whichever kind of call that was (#567). One turn below the cap still
// chains, exactly as TestSettlementChainBelowTheCapStillChains does for a
// genuine delegation chain.
func TestUnofferedOnlyChainBelowTheCapStillChains(t *testing.T) {
	h := newHarness(t, [][]provider.Chunk{
		{toolCall("t1", "edit", `{"file_path":"/tmp/x"}`), done("tool_use", 1)},
	}, nil)
	h.wake(t, "edit the file")
	h.setChainCount(t, "", 23) // this turn is the 24th; the 25th is the cut

	h.runOnce(t)
	primary := domain.PrimaryThreadID(h.sessionID)
	if s := h.threadStatus(t, primary); s != "running" {
		t.Errorf("primary = %q, want running one turn below the cap", s)
	}
	if n := h.chainCount(t, ""); n != 24 {
		t.Errorf("count = %d, want 24", n)
	}
	if n := h.countType(t, "session.error"); n != 0 {
		t.Errorf("session.error = %d, want none below the cap", n)
	}
	if n := h.delegationTurns(t); n != 0 {
		t.Errorf("delegation_turns = %d, want 0 — no genuine delegation call was made", n)
	}
}

// At the cap, an unoffered-only chain is cut exactly as a genuine one is
// (TestSettlementChainIsCutAtTheCap): the same chainCapped session.error, the
// same idle end_turn, because the run being bounded is "answered by this
// settlement with nothing feeding it" regardless of which kind of call that
// was (#567 round 4) — only the delegation *budget* stays genuine-only
// (TestUnofferedOnlyChainBelowTheCapStillChains's sibling below-cap
// assertion). The message itself must not claim a kind that was not there:
// this chain is all unoffered names, so it must not read "delegation calls".
func TestUnofferedOnlyChainIsCutAtTheCap(t *testing.T) {
	h := newHarness(t, [][]provider.Chunk{
		{toolCall("t1", "edit", `{"file_path":"/tmp/x"}`), done("tool_use", 1)},
	}, nil)
	h.wake(t, "edit the file")
	h.setChainCount(t, "", 24) // this turn is the 25th — maxSettlementChain

	h.runOnce(t)
	primary := domain.PrimaryThreadID(h.sessionID)
	if s := h.threadStatus(t, primary); s != "idle" {
		t.Errorf("primary = %q, want idle once the chain is cut", s)
	}
	if got := h.threadStop(t, primary).Type; got != domain.StopEndTurn {
		t.Errorf("stop_reason = %q, want end_turn", got)
	}
	if n := h.liveTurns(t, ""); n != 0 {
		t.Errorf("primary turns queued = %d, want none", n)
	}
	errs := h.eventsOfType(t, domain.EventSessionError)
	if len(errs) != 1 {
		t.Fatalf("session.error = %d, want the one naming the cut chain", len(errs))
	}
	var payload struct {
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(errs[0].Body, &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Error.Type != "delegation_chain_exhausted_error" {
		t.Errorf("error type = %q, want delegation_chain_exhausted_error", payload.Error.Type)
	}
	if strings.Contains(payload.Error.Message, "answered only their own delegation calls") ||
		!strings.Contains(payload.Error.Message, "never offered") {
		t.Errorf("message = %q, want the kind-agnostic wording, not a claim this chain ran "+
			"delegation calls exclusively", payload.Error.Message)
	}
	got := h.answers(t)
	if len(got) != 1 || !got[0].isErr {
		t.Errorf("answers = %v, want the unoffered call answered as usual", got)
	}
	if n := h.delegationTurns(t); n != 0 {
		t.Errorf("delegation_turns = %d, want 0 — the budget was never spent", n)
	}
}

// The W1 wedge (#567 round 4 blocker): a child's chain can be capped by a
// turn of either kind regardless of what kind built the 24 turns before it,
// and the cap's own notice-and-wake must fire either way — a coordinator
// parked in a wait_for_agents (idle on end_turn, waiting on this very child)
// has nothing else that will ever wake it once the child stops. This is the
// case the bug actually shipped: 24 genuine delegation turns, then the 25th
// call is a name the agent was never offered — under the old
// "capped && genuine" gate, genuine described only this last turn, so this
// exact history idled the child with no notice and no parent wake.
func TestChainCapWakesTheParkedParentWhenTheCappingTurnIsUnoffered(t *testing.T) {
	h := newHarness(t, [][]provider.Chunk{{
		toolCall("t1", "edit", `{"file_path":"/tmp/x"}`),
		done("tool_use", 1),
	}}, nil)
	h.roster(t, "researcher")
	child := h.childTurn(t, "work on it")
	// The coordinator parked on a wait_for_agents for this very child: idle
	// on end_turn, with nothing else left to wake it once the child stops.
	if _, err := h.pool.Exec(context.Background(),
		`UPDATE session_threads SET stop_reason = '{"type":"end_turn"}'::jsonb WHERE id = $1`,
		domain.PrimaryThreadID(h.sessionID).String()); err != nil {
		t.Fatal(err)
	}
	// The 24 turns this represents were genuine delegation calls; the 25th,
	// run below, is not — only the capping turn's own kind decided the old
	// bug, so what actually built the count up to here does not need to run.
	h.setChainCount(t, child, 24)

	h.runOnce(t)

	if s := h.threadStatus(t, child); s != "idle" {
		t.Errorf("child = %q, want idle once its chain is cut", s)
	}
	errs := h.eventsOfType(t, domain.EventSessionError)
	if len(errs) != 1 || errs[0].ThreadID != child {
		t.Fatalf("session.error = %+v, want one on the child's own log", errs)
	}
	texts := h.receivedTexts(t, "")
	if len(texts) != 1 || !strings.Contains(texts[0], "stopped") {
		t.Fatalf("coordinator received %v, want the ending notice", texts)
	}
	if s := h.threadStatus(t, domain.PrimaryThreadID(h.sessionID)); s != "running" {
		t.Errorf("coordinator = %q, want woken by the ending", s)
	}
	if n := h.liveTurns(t, ""); n != 1 {
		t.Errorf("coordinator turns queued = %d, want 1 — a wake with no item is a wedge", n)
	}
	h.wakeThenDelivery(t, "", "session.thread_status_running", "agent.thread_message_received")
}

// The inverse history: 24 unoffered-only turns, then a genuine call caps the
// chain. Under the old "capped && genuine" gate this case did notice and
// wake — genuine described the capping turn alone, and it happened to be
// true — but the message it wrote claimed the whole chain "answered only
// their own delegation calls", which was false for 24 of its 25 turns. The
// fix's wording no longer names a kind at all, so it is accurate here too.
func TestChainCapNoticeIsAccurateWhenTheCappingTurnIsGenuineButTheHistoryWasNot(t *testing.T) {
	h := newHarness(t, [][]provider.Chunk{{
		toolCall("t1", "list_agents", `{}`),
		done("tool_use", 1),
	}}, nil)
	h.roster(t, "researcher")
	child := h.childTurn(t, "work on it")
	if _, err := h.pool.Exec(context.Background(),
		`UPDATE session_threads SET stop_reason = '{"type":"end_turn"}'::jsonb WHERE id = $1`,
		domain.PrimaryThreadID(h.sessionID).String()); err != nil {
		t.Fatal(err)
	}
	// The 24 turns this represents were unoffered names; the 25th, run below,
	// is a genuine delegation call — the inverse of the test above.
	h.setChainCount(t, child, 24)

	h.runOnce(t)

	errs := h.eventsOfType(t, domain.EventSessionError)
	if len(errs) != 1 || errs[0].ThreadID != child {
		t.Fatalf("session.error = %+v, want one on the child's own log", errs)
	}
	var payload struct {
		Error struct{ Message string } `json:"error"`
	}
	if err := json.Unmarshal(errs[0].Body, &payload); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(payload.Error.Message, "answered only their own delegation calls") ||
		!strings.Contains(payload.Error.Message, "never offered") {
		t.Errorf("message = %q, want the kind-agnostic wording, not a claim this chain ran "+
			"delegation calls exclusively — 24 of these 25 turns were unoffered names",
			payload.Error.Message)
	}
	if s := h.threadStatus(t, domain.PrimaryThreadID(h.sessionID)); s != "running" {
		t.Errorf("coordinator = %q, want woken by the ending", s)
	}
	if n := h.liveTurns(t, ""); n != 1 {
		t.Errorf("coordinator turns queued = %d, want 1 — a wake with no item is a wedge", n)
	}
	h.wakeThenDelivery(t, "", "session.thread_status_running", "agent.thread_message_received")
}

// The session delegation bound (#447). #442's cap counts on the work_items
// row, and a row's life is exactly one run of chained turns — so these cover
// the count that has to survive an idle, and the three routes by which two
// agents messaging each other escaped the thread-local one.

func TestADelegatedTurnSpendsFromTheSessionBudget(t *testing.T) {
	h := newHarness(t, [][]provider.Chunk{
		{toolCall("t1", "list_agents", `{}`), done("tool_use", 1)},
	}, nil)
	h.roster(t, "researcher")
	h.wake(t, "delegate")

	h.runOnce(t)
	if n := h.delegationTurns(t); n != 1 {
		t.Errorf("delegation_turns = %d, want 1 — a delegation turn is autonomous spend", n)
	}
}

// The counter must not be restricted to settlement-only turns: a model that
// puts one trivial tool call in the same turn as each delegation call would
// otherwise never move it, and that turn is exactly as much autonomous spend.
func TestAMixedDelegationAndToolTurnSpendsToo(t *testing.T) {
	h := newHarness(t, [][]provider.Chunk{
		{toolCall("t1", "list_agents", `{}`), toolCall("t2", "bash", `{"command":"true"}`),
			done("tool_use", 1)},
	}, nil)
	// builtins is what makes this turn mixed rather than a copy of the test
	// above: without it bash is a name the model was never offered, so it is
	// answered inline as unknown too (#567) and the turn settles
	// settlement-only with workKind "" — not the mixed shape this test is
	// named for.
	h.builtins(t)
	h.roster(t, "researcher")
	h.wake(t, "delegate")

	h.runOnce(t)
	// The mix is the point: a real sandbox call, so the settlement takes the
	// workKind branch rather than the chain branch, and the count must climb
	// there too.
	if n := h.liveOf(t, queue.ToolExec); n != 1 {
		t.Fatalf("tool_exec = %d, want the one bash call — without it this turn is not mixed", n)
	}
	if n := h.delegationTurns(t); n != 1 {
		t.Errorf("delegation_turns = %d, want 1 — a mixed turn spends like any other", n)
	}
}

// A turn that mixes an unoffered name with a genuine delegation call still
// spends exactly once (#567): the unoffered call contributes nothing extra
// to the count, and the real call is what makes this turn autonomous spend
// at all — same as TestADelegatedTurnSpendsFromTheSessionBudget, with a
// second, unrelated hallucination riding along.
func TestAMixedUnofferedAndDelegationTurnStillSpendsOnce(t *testing.T) {
	h := newHarness(t, [][]provider.Chunk{
		{toolCall("t1", "edit", `{"file_path":"/tmp/x"}`), toolCall("t2", "list_agents", `{}`),
			done("tool_use", 2)},
	}, nil)
	h.roster(t, "researcher")
	h.wake(t, "delegate")

	h.runOnce(t)
	if n := h.delegationTurns(t); n != 1 {
		t.Errorf("delegation_turns = %d, want 1 — the genuine call still spends, the unoffered one does not double it", n)
	}
}

// The budget bounds agent-to-agent activity specifically: a turn mixing an
// unoffered name with a real sandbox call is exactly as much "a session that
// never delegates" as one with no unoffered call at all, so it must never
// spend the budget — contrast TestAMixedDelegationAndToolTurnSpendsToo, where
// the same shape with a genuine delegation call in place of the unoffered
// name does spend.
func TestAnUnofferedNameAlongsideBashNeverSpendsTheSessionBudget(t *testing.T) {
	h := newHarness(t, [][]provider.Chunk{{
		toolCall("t1", "edit", `{"file_path":"/tmp/x"}`),
		toolCall("t2", "bash", `{"command":"ls"}`),
		done("tool_use", 2),
	}}, nil)
	// edit disabled and bash left enabled, as in
	// TestAnUnofferedNameAlongsideARealCallStillRunsTheRealOne: plain
	// h.builtins would offer edit too, and an offered edit is not this
	// test's point at all.
	agentJSON := `{"type":"agent","id":"agent_x","version":1,"name":"n",
		"model":{"id":"fixture-model"},"system":"s","description":"",
		"tools":[{"type":"agent_toolset_20260401","configs":[{"name":"edit","enabled":false}]}],
		"mcp_servers":[],"skills":[],"multiagent":null}`
	if _, err := h.pool.Exec(context.Background(),
		`UPDATE sessions SET resolved_agent = $2 WHERE id = $1`, h.sessionID.String(), agentJSON); err != nil {
		t.Fatal(err)
	}
	h.wake(t, "look around")

	h.runOnce(t)
	if n := h.liveOf(t, queue.ToolExec); n != 1 {
		t.Fatalf("tool_exec = %d, want the real bash call enqueued — without it this turn is not mixed", n)
	}
	if n := h.delegationTurns(t); n != 0 {
		t.Errorf("delegation_turns = %d, want 0 — no genuine delegation call was made", n)
	}
}

// #567 round 5: a wrong-role call is classed (resolveTools classes all six
// names on any delegating thread, offered or not) but was never actually
// offered to this role — !dc.unoffered alone cannot tell that apart from a
// genuine call, so the budget must check wrongRole too. A child reaching for
// its coordinator's create_agent, mixed with a real bash call every turn,
// must never spend the budget — the same shape as
// TestAnUnofferedNameAlongsideBashNeverSpendsTheSessionBudget, with a
// cross-half name standing in for an unclassed one.
func TestAChildCallingTheCoordinatorsToolAlongsideBashNeverSpendsTheSessionBudget(t *testing.T) {
	h := newHarness(t, [][]provider.Chunk{{
		toolCall("t1", "create_agent", `{"agent_name":"researcher","message":"go"}`),
		toolCall("t2", "bash", `{"command":"ls"}`),
		done("tool_use", 2),
	}}, nil)
	child := h.childTurn(t, "look around")
	agentJSON := `{"type":"agent","id":"agent_child","version":1,"name":"worker",
		"model":{"id":"fixture-model"},"system":"","description":"",
		"tools":[{"type":"agent_toolset_20260401"}],
		"mcp_servers":[],"skills":[]}`
	if _, err := h.pool.Exec(context.Background(),
		`UPDATE session_threads SET agent = $2 WHERE id = $1`, child.String(), agentJSON); err != nil {
		t.Fatal(err)
	}

	h.runOnce(t)
	if n := h.liveOf(t, queue.ToolExec); n != 1 {
		t.Fatalf("tool_exec = %d, want the real bash call enqueued — without it this turn is not mixed", n)
	}
	if n := h.delegationTurns(t); n != 0 {
		t.Errorf("delegation_turns = %d, want 0 — create_agent was never offered to this child", n)
	}
}

// The chain cap makes no such distinction (item.Chain counts a wrong-role
// call exactly as it counts an unoffered or a genuine one, #567 round 4), so
// a child spending its whole chain on nothing but create_agent hits the same
// shared cap TestUnofferedOnlyChainIsCutAtTheCap does — but the session-wide
// budget, which does distinguish, must stay at 0 throughout.
func TestAChildCallingTheCoordinatorsToolAloneHitsTheChainCapNeverTheSessionBudget(t *testing.T) {
	h := newHarness(t, [][]provider.Chunk{
		{toolCall("t1", "create_agent", `{"agent_name":"researcher","message":"go"}`), done("tool_use", 1)},
	}, nil)
	child := h.childTurn(t, "work on it")
	h.setChainCount(t, child, 24) // this turn is the 25th — maxSettlementChain

	h.runOnce(t)
	if s := h.threadStatus(t, child); s != "idle" {
		t.Errorf("child = %q, want idle once its chain is cut", s)
	}
	errs := h.eventsOfType(t, domain.EventSessionError)
	if len(errs) != 1 || errs[0].ThreadID != child {
		t.Fatalf("session.error = %+v, want one on the child's own log", errs)
	}
	if n := h.delegationTurns(t); n != 0 {
		t.Errorf("delegation_turns = %d, want 0 — create_agent was never offered to this child, "+
			"whatever the shared chain cap independently did", n)
	}
}

// A client asking for something new returns the budget. This is the remedy the
// refusal's own message promises, so it has to work from any inbound path.
func TestAClientMessageReturnsTheDelegationBudget(t *testing.T) {
	h := newHarness(t, nil, nil)
	h.setDelegationTurns(t, 400)

	payload, _ := json.Marshal(map[string]any{"content": "carry on"})
	if _, err := h.log.Append(context.Background(), h.sessionID, []events.NewEvent{
		{Type: domain.EventUserMessage, Payload: payload},
	}); err != nil {
		t.Fatal(err)
	}
	if n := h.delegationTurns(t); n != 0 {
		t.Errorf("delegation_turns = %d, want 0 — a client demand returns the budget", n)
	}
}

// The sharpest of the reset rules: on a self_hosted environment EVERY tool call
// comes back as a client POST, so resetting on one would zero the counter
// continuously and the bound would not exist. This is why domain's predicate is
// StartsNewWork and not Inbound.
func TestAToolResultDoesNotReturnTheDelegationBudget(t *testing.T) {
	h := newHarness(t, nil, nil)
	h.setDelegationTurns(t, 400)

	payload, _ := json.Marshal(map[string]any{"tool_use_id": "tu_1", "content": "ok"})
	if _, err := h.log.Append(context.Background(), h.sessionID, []events.NewEvent{
		{Type: domain.EventUserToolResult, Payload: payload},
	}); err != nil {
		t.Fatal(err)
	}
	if n := h.delegationTurns(t); n != 400 {
		t.Errorf("delegation_turns = %d, want it untouched at 400 — a tool result answers a "+
			"call the session itself made, and on self_hosted every one arrives this way", n)
	}
}

// The refusal itself, and the property that makes it free: no model request is
// issued at all.
func TestTheClaimIsRefusedAtTheDelegationBound(t *testing.T) {
	h := newHarness(t, [][]provider.Chunk{
		{toolCall("t1", "list_agents", `{}`), done("tool_use", 1)},
		{toolCall("t2", "list_agents", `{}`), done("tool_use", 1)},
	}, nil)
	h.roster(t, "researcher")
	h.wake(t, "delegate")

	// One turn runs first, for two reasons the bound depends on. The wake is a
	// user.message, so it resets the budget — seeding before it would be zeroed
	// by the very reset that makes this cut recoverable. And that message is
	// unprocessed until a turn replays it, which is pending input, and pending
	// input declines the refusal: the bound fires when nobody is asking, which
	// is only true once the asking has been answered.
	h.runOnce(t)
	spent := h.countType(t, "span.model_request_start")
	if spent == 0 {
		t.Fatal("the first turn should have run")
	}
	h.setDelegationTurns(t, 625) // maxSessionDelegationTurns

	h.runOnce(t)
	if n := h.countType(t, "span.model_request_start"); n != spent {
		t.Errorf("model requests = %d, want it unchanged at %d — a refused claim must "+
			"cost nothing, which is the whole point of refusing at the claim", n, spent)
	}
	primary := domain.PrimaryThreadID(h.sessionID)
	if s := h.threadStatus(t, primary); s != "idle" {
		t.Errorf("thread = %q, want idle once the session's budget is spent", s)
	}
	if got := h.threadStop(t, primary).Type; got != domain.StopEndTurn {
		t.Errorf("stop_reason = %q, want end_turn — budget_reached is the reference's name "+
			"for a monetary ceiling and is deliberately not claimed here", got)
	}
	if n := h.liveTurns(t, ""); n != 0 {
		t.Errorf("turns queued = %d, want none — the refused item is completed", n)
	}
	errs := h.eventsOfType(t, domain.EventSessionError)
	if len(errs) != 1 {
		t.Fatalf("session.error = %d, want the one naming the spent budget", len(errs))
	}
	var payload struct {
		Error struct {
			Type        string `json:"type"`
			Message     string `json:"message"`
			RetryStatus struct {
				Type string `json:"type"`
			} `json:"retry_status"`
		} `json:"error"`
	}
	if err := json.Unmarshal(errs[0].Body, &payload); err != nil {
		t.Fatal(err)
	}
	if payload.Error.Type != "session_delegation_exhausted_error" {
		t.Errorf("error type = %q, want session_delegation_exhausted_error", payload.Error.Type)
	}
	if payload.Error.RetryStatus.Type != "exhausted" {
		t.Errorf("retry_status = %q, want exhausted", payload.Error.RetryStatus.Type)
	}
	if !strings.Contains(payload.Error.Message, "625") {
		t.Errorf("message = %q, want the budget it actually spent", payload.Error.Message)
	}
}

// The delegation-bound refusal is the fifth brain settlement that folds a
// session idle (docs/plan/38 decision 4): on a cloud env it harvests the
// deliverables the exhausted run wrote, exactly as the other four folds do.
func TestDelegationBoundRefusalHarvestsOnCloud(t *testing.T) {
	h := newHarnessEnv(t, "cloud", [][]provider.Chunk{
		{toolCall("t1", "list_agents", `{}`), done("tool_use", 1)},
		{toolCall("t2", "list_agents", `{}`), done("tool_use", 1)},
	}, nil)
	h.roster(t, "researcher")
	h.wake(t, "delegate")
	h.runOnce(t) // one turn runs and is answered, so the next claim is the one refused
	h.setDelegationTurns(t, 625)

	h.runOnce(t)

	primary := domain.PrimaryThreadID(h.sessionID)
	if s := h.threadStatus(t, primary); s != "idle" {
		t.Fatalf("thread = %q, want idle once the budget is spent", s)
	}
	if s := h.status(t); s != "idle" {
		t.Fatalf("session = %q, want idle", s)
	}
	if n := h.liveOf(t, queue.IdleOutputsHarvest); n != 1 {
		t.Fatalf("live idle_outputs_harvest = %d, want 1 (the refusal folds the session idle)", n)
	}
	if h.harvestChainGrading(t) {
		t.Error("chain_grading = true; no outcome is grading this session")
	}
}

// Routes 1 and 2 together, on one real send_to_agent — the regression that
// fails against main. Waking a peer resets #442's cap twice over: the sender's
// own item is plain-Requeued, which clears its count (route 2), and the peer is
// handed a FRESH work_items row whose metadata takes DEFAULT '{}', so Claim
// reads Chain = 0 (route 1). Either alone would let a ping-ponging pair run
// forever, which is why the session counter has to live somewhere neither
// touches: it climbs through both.
func TestAPeerWakeClearsTheChainCountButNotTheSessionBudget(t *testing.T) {
	h := newHarness(t, [][]provider.Chunk{{
		toolCall("t1", "send_to_agent", `{"agent_name":"worker","message":"your turn"}`),
		done("tool_use", 1),
	}}, nil)
	h.roster(t, "worker")
	peer := pgtest.NewChildThread(t, h.pool, h.sessionID)
	h.wake(t, "delegate")
	h.setChainCount(t, "", 7)
	h.setDelegationTurns(t, 11)

	h.runOnce(t)
	// The premise of both routes: the peer really was woken.
	if s := h.threadStatus(t, peer); s != "running" {
		t.Fatalf("peer = %q, want woken — neither escape route exists without the wake", s)
	}
	// Route 2, on the sender's own row: 7 is gone, not 8.
	if n := h.chainCount(t, ""); n != 0 {
		t.Errorf("sender chain count = %d, want 0 — waking somebody counts as progress, "+
			"and plain Requeue clears the count", n)
	}
	// Route 1, on the peer's: a row that has never been chained.
	if n := h.chainCount(t, peer); n != 0 {
		t.Errorf("peer chain count = %d, want 0 — EnqueueThread omits metadata, so the row "+
			"takes DEFAULT '{}' and Claim reads Chain = 0", n)
	}
	// And the bound this change adds is on neither row.
	if n := h.delegationTurns(t); n != 12 {
		t.Errorf("delegation_turns = %d, want 12 — the session counter climbs through both "+
			"resets, which is the whole reason it lives on the sessions row", n)
	}
}

// Pending input runs the turn instead of refusing. A tool result is not a
// reset, so a thread holding one unprocessed would be stranded with no trigger
// left if the bound idled it — the chain-or-idle contract every other terminal
// settlement honours.
func TestPendingInputRunsTheTurnInsteadOfRefusing(t *testing.T) {
	h := newHarness(t, [][]provider.Chunk{
		{toolCall("t1", "bash", `{"command":"ls"}`), done("tool_use", 1)},
		{textChunk(1, "done"), done("end_turn", 1)},
	}, nil)
	h.builtins(t)
	h.wake(t, "run something")

	// The first turn is spent to consume the wake's own user.message, which is
	// pending input too. Without it this test passes whether or not
	// user.tool_result is one of pendingInputTypes — the message alone would
	// decline the refusal, and the assertion would prove nothing about the
	// type it is named for.
	h.runOnce(t)
	uses := h.eventsOfType(t, domain.EventAgentToolUse)
	if len(uses) != 1 {
		t.Fatalf("agent.tool_use = %d, want the one bash call", len(uses))
	}
	h.postToolResult(t, domain.EventUserToolResult, map[string]any{
		"tool_use_id": uses[0].ID.String(),
		"content":     []map[string]string{{"type": "text", "text": "ok"}},
	})
	// After the result lands, so the budget is genuinely spent at the claim:
	// a tool result deliberately does not return it.
	h.setDelegationTurns(t, 625) // maxSessionDelegationTurns
	spent := h.countType(t, "span.model_request_start")

	h.runOnce(t)
	if n := h.countType(t, "session.error"); n != 0 {
		t.Errorf("session.error = %d, want none — a pending tool result declines the refusal", n)
	}
	if n := h.countType(t, "span.model_request_start"); n != spent+1 {
		t.Errorf("model requests = %d, want %d — the turn must actually run rather than "+
			"idle a thread whose result nothing else would answer", n, spent+1)
	}
	if n := h.delegationTurns(t); n != 625 {
		t.Errorf("delegation_turns = %d, want it still 625 — running the turn does not "+
			"return the budget either, so the next claim with nothing pending is refused", n)
	}
}

// The refused child's cascade, end to end: a child at the bound owes its
// coordinator the ending notice every other ending owes it (the W1 wedge), the
// coordinator is woken and handed an item, and that item's own claim is refused
// in turn — two hops and no more, because events.ChildEndedNotice returns nil for the
// primary so there is no third. Nothing reaches the model at any point.
func TestARefusedChildTellsItsCoordinatorAndTheCascadeStops(t *testing.T) {
	h := newHarness(t, nil, nil) // no scripts at all: any model call panics
	child := h.runningChild(t)
	if _, err := h.pool.Exec(context.Background(),
		`UPDATE sessions SET status = 'running' WHERE id = $1`, h.sessionID.String()); err != nil {
		t.Fatal(err)
	}
	if _, err := h.queue.EnqueueThread(context.Background(), h.pool,
		h.envID, h.sessionID, child, queue.ModelTurn); err != nil {
		t.Fatal(err)
	}
	h.setDelegationTurns(t, 625) // maxSessionDelegationTurns

	// Hop one: the child is refused.
	h.runOnce(t)
	if s := h.threadStatus(t, child); s != "idle" {
		t.Errorf("child = %q, want idle once the session's budget is spent", s)
	}
	primary := domain.PrimaryThreadID(h.sessionID)
	if s := h.threadStatus(t, primary); s != "running" {
		t.Fatalf("coordinator = %q, want woken by its child's ending", s)
	}
	got := h.receivedTexts(t, "")
	if len(got) != 1 || !strings.Contains(got[0], "stopped") || !strings.Contains(got[0], "625") {
		t.Fatalf("coordinator received %v, want the notice naming the spent budget", got)
	}
	if n := h.liveTurns(t, ""); n != 1 {
		t.Fatalf("coordinator turns queued = %d, want the one its wake enqueued", n)
	}
	h.wakeThenDelivery(t, "", "session.thread_status_running", "agent.thread_message_received")

	// Hop two: the coordinator's own claim is refused too.
	h.runOnce(t)
	if s := h.threadStatus(t, primary); s != "idle" {
		t.Errorf("coordinator = %q, want idle — its claim is refused on the same budget", s)
	}
	if n := h.countType(t, "session.error"); n != 2 {
		t.Errorf("session.error = %d, want one per refused thread", n)
	}
	// And it stops there.
	if n := h.liveTurns(t, ""); n != 0 {
		t.Errorf("turns queued = %d, want none — the primary owes nobody a notice", n)
	}
	found, err := h.brain.RunOnce(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if found {
		t.Error("a third claim was available — the cascade must terminate in two hops")
	}
	if n := h.countType(t, "span.model_request_start"); n != 0 {
		t.Errorf("model requests = %d, want none anywhere in the cascade", n)
	}
	if got := h.status(t); got != "idle" {
		t.Errorf("session = %q, want idle once every thread is refused", got)
	}
}

// The ask-gated settlement branch (#442 item 3). An ask gate wins for the
// turn's exec calls, but the delegation calls execute anyway — they are the
// platform's own and no confirmation exists for them — and the child a gated
// turn spawned still gets its turn. That last one is the difference between a
// coordinator that pauses for a human and one that pauses forever.
func TestAskGatedDelegatedTurnGatesExecButStillRunsItsChild(t *testing.T) {
	h := newHarness(t, [][]provider.Chunk{{
		toolCall("t1", "create_agent", `{"agent_name":"researcher","message":"find the papers"}`),
		toolCall("t2", "bash", `{"command":"ls"}`),
		done("tool_use", 2),
	}}, nil)
	// Default always_allow, bash overridden to always_ask; roster added after,
	// since h.roster patches multiagent onto whatever spec is stored.
	agentJSON := `{"type":"agent","id":"agent_x","version":1,"name":"coordinator",
		"model":{"id":"fixture-model"},"system":"s","description":"",
		"tools":[{"type":"agent_toolset_20260401","configs":[{"name":"bash","permission_policy":{"type":"always_ask"}}]}],
		"mcp_servers":[],"skills":[],"multiagent":null}`
	if _, err := h.pool.Exec(context.Background(),
		`UPDATE sessions SET resolved_agent = $2 WHERE id = $1`, h.sessionID.String(), agentJSON); err != nil {
		t.Fatal(err)
	}
	h.roster(t, "researcher")
	h.wake(t, "delegate and look around")
	h.runOnce(t)

	// The delegation call ran in the settlement; the gated bash did not, and
	// nothing was enqueued for it.
	if got := h.answers(t); len(got) != 1 || got[0].isErr {
		t.Fatalf("answers = %v, want create_agent's alone", got)
	}
	if n := h.liveOf(t, queue.ToolExec); n != 0 {
		t.Errorf("tool_exec = %d, want none: a gated turn enqueues nothing", n)
	}

	// The coordinator suspends requires_action naming the bash call alone.
	primary := domain.PrimaryThreadID(h.sessionID)
	if s := h.threadStatus(t, primary); s != "idle" {
		t.Errorf("coordinator = %q, want idle awaiting the human", s)
	}
	stop := h.threadStop(t, primary)
	if stop.Type != domain.StopRequiresAction || len(stop.EventIDs) != 1 {
		t.Fatalf("stop_reason = %+v, want requires_action naming one event", stop)
	}
	uses := h.eventsOfType(t, domain.EventAgentToolUse)
	askID := domain.ID("")
	for _, u := range uses {
		var b struct {
			Name string `json:"name"`
		}
		if err := json.Unmarshal(u.Body, &b); err != nil {
			t.Fatal(err)
		}
		if b.Name == "bash" {
			askID = u.ID
		}
	}
	if askID == "" || stop.EventIDs[0] != askID {
		t.Errorf("stop_reason names %v, want the bash use %s", stop.EventIDs, askID)
	}

	// And the child it spawned actually runs.
	kids := h.children(t)
	if len(kids) != 1 {
		t.Fatalf("children = %v, want the spawned researcher", kids)
	}
	if n := h.liveTurns(t, kids[0].id); n != 1 {
		t.Errorf("child turns queued = %d, want 1 — a gated coordinator must not strand its child", n)
	}
	if n := h.liveTurns(t, ""); n != 0 {
		t.Errorf("coordinator turns queued = %d, want none while it waits", n)
	}
}

// A turn that wakes another thread scheduled somebody's work, so it is not
// part of the run being bounded. Without this a coordinator spawning one
// agent per turn walks straight into the cut: its own requeued item keeps its
// created_at, so it stays the oldest queued turn and no spawned child runs in
// between to break the run.
func TestASpawningTurnIsProgressAndResetsTheCount(t *testing.T) {
	h := newHarness(t, [][]provider.Chunk{{
		toolCall("t1", "create_agent", `{"agent_name":"researcher","message":"go"}`),
		done("tool_use", 1),
	}}, nil)
	h.roster(t, "researcher")
	h.wake(t, "spawn one")
	h.setChainCount(t, "", 24) // one short of the cut, were this not progress

	h.runOnce(t)
	if s := h.threadStatus(t, domain.PrimaryThreadID(h.sessionID)); s != "running" {
		t.Errorf("coordinator = %q, want running: a spawn is progress", s)
	}
	if n := h.chainCount(t, ""); n != 0 {
		t.Errorf("count = %d, want 0 — the spawn reset it", n)
	}
	if n := h.countType(t, "session.error"); n != 0 {
		t.Errorf("session.error = %d, want none", n)
	}
}

// A capped child owes its coordinator the notice every other ending owes it.
// Without one, a coordinator parked on a wait has nothing left to wake it —
// the W1 wedge — because a child merely going idle is not an ending anyone
// watches. The child's turn here is a coordinator-only tool, refused by role:
// an is_error that parks nothing, reports nothing and wakes nobody, so it
// chains, which is exactly the shape the cap exists for.
func TestACappedChildTellsItsCoordinatorAndWakesIt(t *testing.T) {
	h := newHarness(t, [][]provider.Chunk{{
		toolCall("t1", "list_agents", `{}`),
		done("tool_use", 1),
	}}, nil)
	h.roster(t, "researcher")
	child := h.childTurn(t, "work on it")
	// The exact W1 shape: the coordinator parked on a wait leaves an idle
	// thread stopped on end_turn, which is what the cut has to wake.
	if _, err := h.pool.Exec(context.Background(),
		`UPDATE session_threads SET stop_reason = '{"type":"end_turn"}'::jsonb WHERE id = $1`,
		domain.PrimaryThreadID(h.sessionID).String()); err != nil {
		t.Fatal(err)
	}
	h.setChainCount(t, child, 24) // this turn is the 25th

	h.runOnce(t)

	if s := h.threadStatus(t, child); s != "idle" {
		t.Errorf("child = %q, want idle once its chain is cut", s)
	}
	if got := h.threadStop(t, child).Type; got != domain.StopEndTurn {
		t.Errorf("child stop_reason = %q, want end_turn", got)
	}
	if n := h.liveTurns(t, child); n != 0 {
		t.Errorf("child turns queued = %d, want none", n)
	}

	// The error is the child's own event, so it reads on the child's stream.
	errs := h.eventsOfType(t, domain.EventSessionError)
	if len(errs) != 1 || errs[0].ThreadID != child {
		t.Fatalf("session.error = %+v, want one on the child's own log", errs)
	}

	// And the coordinator is told, and given a turn to act on it.
	texts := h.receivedTexts(t, "")
	if len(texts) != 1 || !strings.Contains(texts[0], "stopped") {
		t.Fatalf("coordinator received %v, want the ending notice", texts)
	}
	if s := h.threadStatus(t, domain.PrimaryThreadID(h.sessionID)); s != "running" {
		t.Errorf("coordinator = %q, want woken by the ending", s)
	}
	if n := h.liveTurns(t, ""); n != 1 {
		t.Errorf("coordinator turns queued = %d, want 1 — a wake with no item is a wedge", n)
	}
	h.wakeThenDelivery(t, "", "session.thread_status_running", "agent.thread_message_received")
}

// The idle harvest's third site (docs/plan/38 decision 4): a delegated turn
// settles through commitDelegatedTurn, and the cut chain is one of the folds it
// can end in. The coordinator idles, the session with it, and the deliverables
// it wrote before the cut are harvested like any other session's.
func TestCappedDelegationChainEnqueuesOutputsHarvest(t *testing.T) {
	h := newHarnessEnv(t, "cloud", [][]provider.Chunk{
		{toolCall("t1", "list_agents", `{}`), done("tool_use", 1)},
	}, nil)
	h.roster(t, "researcher")
	h.wake(t, "delegate")
	h.setChainCount(t, "", 24) // this turn is the 25th — maxSettlementChain

	h.runOnce(t)

	if s := h.status(t); s != "idle" {
		t.Fatalf("session = %q, want idle once the chain is cut", s)
	}
	if n := h.liveOf(t, queue.IdleOutputsHarvest); n != 1 {
		t.Fatalf("live idle_outputs_harvest = %d, want 1", n)
	}
	if h.harvestChainGrading(t) {
		t.Error("chain_grading = true; no outcome is grading this session")
	}
}

// ...and the same gate excludes a coordinator that parks while its children
// keep working: its own thread idles, the session does not, so there is no
// snapshot to take yet.
func TestParkedCoordinatorWithLiveChildrenSkipsHarvest(t *testing.T) {
	h := newHarnessEnv(t, "cloud", [][]provider.Chunk{{
		toolCall("t1", "create_agent", `{"agent_name":"researcher","message":"find the papers"}`),
		toolCall("t2", "wait_for_agents", `{}`),
		done("tool_use", 2),
	}}, nil)
	h.roster(t, "researcher")
	h.wake(t, "coordinate the work")

	h.runOnce(t)

	if s := h.threadStatus(t, domain.PrimaryThreadID(h.sessionID)); s != "idle" {
		t.Fatalf("coordinator = %q, want idle on the wait", s)
	}
	if s := h.status(t); s != "running" {
		t.Fatalf("session = %q, want running while its child runs", s)
	}
	if n := h.liveOf(t, queue.IdleOutputsHarvest); n != 0 {
		t.Errorf("live idle_outputs_harvest = %d, want 0 (the session has not idled)", n)
	}
}
