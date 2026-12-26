package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/events"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/provider"
)

// The session-thread resource (plan 35 slice 2, decisions 1, 2, 12): every
// session has a primary thread, derived id and read-through agent; its events
// are the session's; every session.status_* comes with the primary thread's
// own status event in front of it; child threads (rows this slice only reads)
// have their own view and cross-post into the session's.

// threadRows counts a session's session_threads rows.
func threadRows(t *testing.T, s *tserver, sid string) int {
	t.Helper()
	var n int
	if err := s.pool.QueryRow(context.Background(), `SELECT count(*) FROM session_threads WHERE session_id = $1`, sid).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func listThreads(t *testing.T, s *tserver, sid string) []map[string]any {
	t.Helper()
	status, res := s.do(http.MethodGet, "/v1/sessions/"+sid+"/threads", nil)
	if status != http.StatusOK {
		t.Fatalf("list threads: %d %v", status, res)
	}
	return listData(t, res)
}

// insertChild writes a child thread row directly — slice 3 spawns them; this
// slice reads, archives and filters by them.
func insertChild(t *testing.T, s *tserver, sid, status string) string {
	t.Helper()
	id := domain.NewID(domain.PrefixSessionThread).String()
	primary := domain.PrimaryThreadID(domain.ID(sid)).String()
	if _, err := s.pool.Exec(context.Background(),
		`INSERT INTO session_threads (id, session_id, parent_thread_id, agent, agent_name, status)
		 VALUES ($1, $2, $3, $4, 'worker', $5)`,
		id, sid, primary, `{"id":"agent_x","type":"agent","version":1,"name":"worker","description":"",`+
			`"model":{"id":"claude-opus-4-8"},"system":"","tools":[],"mcp_servers":[],"skills":[]}`, status); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestThreadsPrimaryOnEverySession(t *testing.T) {
	s := newTestServer(t)
	sid := eventsFixture(t, s)
	primary := domain.PrimaryThreadID(domain.ID(sid)).String()

	threads := listThreads(t, s, sid)
	if len(threads) != 1 {
		t.Fatalf("threads = %v, want the one primary", threads)
	}
	th := threads[0]
	wantFields(t, th, "id", "type", "session_id", "parent_thread_id", "agent", "status", "usage", "stats",
		"created_at", "updated_at", "archived_at")
	if len(th) != 11 {
		t.Errorf("thread carries %d keys, want the SDK's 11: %v", len(th), keysOf(th))
	}
	if th["id"] != primary || th["type"] != "session_thread" || th["session_id"] != sid ||
		th["parent_thread_id"] != nil || th["status"] != "idle" || th["archived_at"] != nil {
		t.Errorf("primary thread = %v", th)
	}
	// A thread that has never moved has nothing to report yet
	// (TestThreadStatsAndUsageAreNullUntilTheFirstTransition).
	if th["stats"] != nil || th["usage"] != nil {
		t.Errorf("stats = %v, usage = %v on a fresh primary, want both null", th["stats"], th["usage"])
	}
	// The agent is the session's resolved agent minus the roster — the
	// SessionThreadAgent shape, tools materialized.
	agent, _ := th["agent"].(map[string]any)
	fields := []string{"id", "type", "version", "name", "description", "model", "system", "tools", "mcp_servers", "skills"}
	wantFields(t, agent, fields...)
	if len(agent) != len(fields) || agent["type"] != "agent" || agent["name"] != "task-agent" || agent["system"] != "base system" {
		t.Errorf("primary agent = %v, want the session's agent as a SessionThreadAgent", agent)
	}
	// GET one; the session_ spelling derives the same id; unknown → 404.
	status, one := s.do(http.MethodGet, "/v1/sessions/"+sid+"/threads/"+primary, nil)
	if status != http.StatusOK || one["id"] != primary {
		t.Errorf("get thread: %d %v", status, one)
	}
	alt := "session_" + strings.TrimPrefix(sid, "sesn_")
	if status, one := s.do(http.MethodGet, "/v1/sessions/"+alt+"/threads/"+primary, nil); status != http.StatusOK || one["id"] != primary {
		t.Errorf("get thread via session_ spelling: %d %v", status, one)
	}
	status, body := s.do(http.MethodGet, "/v1/sessions/"+sid+"/threads/sthr_0000000000000000000000000", nil)
	wantErrMsg(t, status, body, http.StatusNotFound, "not_found_error", "thread sthr_0000000000000000000000000 not found")
	// A {tid} that is not a thread id at all is the reference's 400, in its
	// words (2026-09-02 batch2 #337 `sessK2.threads.get.sth_-prefix`, #841),
	// recorded on the get with an `sth_` prefix; the other three thread routes,
	// another prefix and a token domain.WellFormedID refuses — the I the
	// reference refused in a thread id (#331), a NUL — share it (INFERRED).
	for _, tid := range []string{"sth_" + strings.TrimPrefix(primary, "sthr_"), "bogus", "sthr_01UnknownThreadIdXXXXXXXXX", "sthr_%00"} {
		for _, r := range []struct{ method, suffix string }{
			{http.MethodGet, ""}, {http.MethodPost, "/archive"}, {http.MethodGet, "/events"}, {http.MethodGet, "/stream"},
		} {
			status, body := s.do(r.method, "/v1/sessions/"+sid+"/threads/"+tid+r.suffix, nil)
			if status != http.StatusBadRequest {
				t.Errorf("%s …/threads/%s%s: status %d, want 400 (%v)", r.method, tid, r.suffix, status, body)
				continue
			}
			want := "Invalid thread ID: " + strings.ReplaceAll(tid, "%00", "\x00")
			wantErrMsg(t, status, body, http.StatusBadRequest, "invalid_request_error", want)
		}
	}
	// A reference-format id is well-formed — batch2 #333 read
	// `sthr_01DdMGc4KudV1Z22t2L7Y9QH` as one — so absent it is the 404.
	status, body = s.do(http.MethodGet, "/v1/sessions/"+sid+"/threads/sthr_01DdMGc4KudV1Z22t2L7Y9QH", nil)
	wantErrMsg(t, status, body, http.StatusNotFound, "not_found_error", "thread sthr_01DdMGc4KudV1Z22t2L7Y9QH not found")
	// Another session's primary is not this session's — and the schema
	// refuses a child hung off another session's thread.
	other := eventsFixture(t, s)
	status, body = s.do(http.MethodGet, "/v1/sessions/"+other+"/threads/"+primary, nil)
	wantErr(t, status, body, http.StatusNotFound, "not_found_error")
	if _, err := s.pool.Exec(context.Background(),
		`INSERT INTO session_threads (id, session_id, parent_thread_id, agent, agent_name, status)
		 VALUES ($1, $2, $3, '{"type":"agent"}', 'x', 'idle')`,
		domain.NewID(domain.PrefixSessionThread).String(), other, primary); err == nil {
		t.Error("a child in one session accepted a parent from another")
	}
	// List validation: the documented default, 1000, is also our cap; page is forward-only.
	status, body = s.do(http.MethodGet, "/v1/sessions/"+sid+"/threads?limit=1001", nil)
	wantErr(t, status, body, http.StatusBadRequest, "invalid_request_error")
	status, body = s.do(http.MethodGet, "/v1/sessions/sesn_0000000000000000000000000/threads", nil)
	wantErr(t, status, body, http.StatusNotFound, "not_found_error")

	// A coordinator session's primary agent carries no roster either.
	a := createAgent(t, s, map[string]any{"name": "worker", "model": "claude-opus-4-8"})["id"].(string)
	coord := createAgent(t, s, map[string]any{"name": "coordinator", "model": "claude-opus-4-8",
		"multiagent": map[string]any{"type": "coordinator", "agents": []any{a}}})["id"].(string)
	envID := createEnvironment(t, s, map[string]any{"name": "env"})["id"].(string)
	csid := createSession(t, s, map[string]any{"agent": coord, "environment_id": envID})["id"].(string)
	cagent, _ := listThreads(t, s, csid)[0]["agent"].(map[string]any)
	if _, ok := cagent["multiagent"]; ok || cagent["name"] != "coordinator" {
		t.Errorf("coordinator primary agent = %v, want no multiagent key", cagent)
	}
}

// transitioned reads a thread's transitioned flag (migration 0045).
func transitioned(t *testing.T, s *tserver, tid string) bool {
	t.Helper()
	var flagged bool
	if err := s.pool.QueryRow(context.Background(),
		`SELECT transitioned FROM session_threads WHERE id = $1`, tid).Scan(&flagged); err != nil {
		t.Fatal(err)
	}
	return flagged
}

// threadStatsKeys are the three keys the recorded reference renders in a
// thread's stats once it has moved (2026-09-02 batch2.json, sessK.threads.list).
var threadStatsKeys = []string{"active_seconds", "duration_seconds", "startup_seconds"}

// wantEmptyThreadStats fails unless stats is exactly the empty shape: the
// reference's three keys, every one zero.
func wantEmptyThreadStats(t *testing.T, where string, stats any) {
	t.Helper()
	st, ok := stats.(map[string]any)
	if !ok || len(st) != len(threadStatsKeys) {
		t.Errorf("stats %s = %v, want an object of %v", where, stats, threadStatsKeys)
		return
	}
	for _, k := range threadStatsKeys {
		if st[k] != float64(0) {
			t.Errorf("stats %s: %s = %v, want 0", where, k, st[k])
		}
	}
}

// The first transition exposes both fields (#674). Interrupting before
// the first model result must leave them present even with zero usage.
func TestThreadStatsAndUsageAreNullUntilTheFirstTransition(t *testing.T) {
	s := newTestServer(t)
	sid := eventsFixture(t, s)
	primary := domain.PrimaryThreadID(domain.ID(sid)).String()
	get := func() map[string]any {
		t.Helper()
		status, th := s.do(http.MethodGet, "/v1/sessions/"+sid+"/threads/"+primary, nil)
		if status != http.StatusOK {
			t.Fatalf("get thread: %d %v", status, th)
		}
		return th
	}

	for surface, th := range map[string]map[string]any{"list": listThreads(t, s, sid)[0], "get": get()} {
		wantFields(t, th, "stats", "usage")
		if len(th) != 11 || th["stats"] != nil || th["usage"] != nil {
			t.Errorf("fresh thread on %s = %v, want the 11 keys with stats and usage null", surface, th)
		}
	}
	if transitioned(t, s, primary) {
		t.Fatal("a fresh thread is flagged transitioned")
	}

	// Its first transition, idle to running: both are objects, stats exactly
	// the reference's three keys at zero.
	sendEvents(t, s, sid, userMessage("go"))
	for surface, th := range map[string]map[string]any{"list": listThreads(t, s, sid)[0], "get": get()} {
		wantEmptyThreadStats(t, "on "+surface+" after the first transition", th["stats"])
		if _, ok := th["usage"].(map[string]any); !ok {
			t.Errorf("usage on %s after the first transition = %v, want an object", surface, th["usage"])
		}
	}
	if !transitioned(t, s, primary) {
		t.Fatal("the thread moved and is not flagged transitioned")
	}

	// Idle again, with no usage written: only the flag can say it ran, and it
	// does.
	sendEvents(t, s, sid, map[string]any{"type": "user.interrupt"})
	if th := get(); th["status"] != "idle" || th["usage"] == nil {
		t.Errorf("thread idle again = %v, want idle with stats and usage objects", th)
	} else {
		wantEmptyThreadStats(t, "idle again", th["stats"])
	}
}

func wantModelOnlyUsage(t *testing.T, label string, obj map[string]any, input, output, read, written float64) {
	t.Helper()
	usage, _ := obj["usage"].(map[string]any)
	created, _ := usage["cache_creation"].(map[string]any)
	tools, _ := usage["server_tool_use"].(map[string]any)
	if usage["input_tokens"] != input || usage["output_tokens"] != output ||
		usage["cache_read_input_tokens"] != read || created["ephemeral_5m_input_tokens"] != written ||
		created["ephemeral_1h_input_tokens"] != 0.0 || tools["web_search_requests"] != 0.0 || tools["web_fetch_requests"] != 0.0 {
		t.Errorf("%s usage = %v, want %v input, %v output, %v cache reads, %v 5m writes and zero tool requests or 1h writes",
			label, usage, input, output, read, written)
	}
}

// The primary already reports counters on its first running read. Its two
// model calls and one child's usage reconcile to the session totals in
// 2026-10-18-running-child-archive/setup.json, run.threads.1 through run.threads.2.
func TestRunningPrimaryAndChildUsage(t *testing.T) {
	s := newTestServer(t)
	sid := rosterSession(t, s, "cloud")
	sendEvents(t, s, sid, userMessage("ask the worker"))
	first := listThreads(t, s, sid)
	if len(first) != 1 || first[0]["parent_thread_id"] != nil || first[0]["status"] != "running" {
		t.Fatalf("expected only a running primary, got %v", first)
	}
	primary := first[0]["id"].(string)
	if _, ok := first[0]["stats"].(map[string]any); !ok {
		t.Errorf("running stats = %v, want an object", first[0]["stats"])
	}
	wantModelOnlyUsage(t, "primary before usage", first[0], 0, 0, 0, 0)

	// Park on the child to make the worker's turn precede the coordinator's reply.
	run := func(chunks ...provider.Chunk) {
		t.Helper()
		if found, err := newScriptedBrain(t, s.pool, chunks).RunOnce(t.Context()); err != nil || !found {
			t.Fatalf("model turn: found=%v err=%v", found, err)
		}
	}
	run(
		provider.Chunk{Kind: provider.KindToolUse, ToolUse: &provider.ToolUse{
			ID: "toolu_spawn", Name: "create_agent", Input: json.RawMessage(`{"agent_name":"worker","message":"inspect"}`),
		}},
		provider.Chunk{Kind: provider.KindToolUse, ToolUse: &provider.ToolUse{
			ID: "toolu_wait", Name: "wait_for_agents", Input: json.RawMessage(`{}`),
		}},
		provider.Chunk{Kind: provider.KindDone, StopReason: "tool_use", Usage: &domain.ModelUsage{
			InputTokens: 10, OutputTokens: 355, CacheCreationInputTokens: 4097,
		}},
	)
	run(
		provider.Chunk{Kind: provider.KindTextDelta, Text: "checked"},
		provider.Chunk{Kind: provider.KindDone, StopReason: "end_turn", Usage: &domain.ModelUsage{
			InputTokens: 2226, OutputTokens: 249,
		}},
	)
	run(
		provider.Chunk{Kind: provider.KindTextDelta, Text: "finished"},
		provider.Chunk{Kind: provider.KindDone, StopReason: "end_turn", Usage: &domain.ModelUsage{
			InputTokens: 5, OutputTokens: 25, CacheReadInputTokens: 4097, CacheCreationInputTokens: 462,
		}},
	)
	threads := listThreads(t, s, sid)
	if len(threads) != 2 {
		t.Fatalf("got %d threads, want two", len(threads))
	}
	parent, child := threads[0], threads[1]
	if child["id"] == primary {
		parent, child = child, parent
	}
	if parent["id"] != primary || child["parent_thread_id"] != primary || parent["status"] != "idle" || child["status"] != "idle" {
		t.Fatalf("expected the idle primary and its child, got %v", threads)
	}
	wantModelOnlyUsage(t, "primary", parent, 15, 380, 4097, 4559)
	wantModelOnlyUsage(t, "child", child, 2226, 249, 0, 0)
	wantModelOnlyUsage(t, "session", createGetSession(t, s, sid), 2241, 629, 4097, 4559)
	wantModelOnlyUsage(t, "last snapshot", lastEventOfType(t, s, sid, "session.usage"), 2241, 629, 4097, 4559)
}

// A thread born running has transitioned at birth: a session created with
// initial_events, whose primary starts running in the create's own commit
// (the recorded deployment run's list opens with the running pair). Its
// status says so while it runs, and its move to idle sets the flag that says
// so afterwards.
func TestAThreadBornRunningRendersItsStats(t *testing.T) {
	s := newTestServer(t)
	agentID, envID := fixture(t, s)
	sid := createSession(t, s, map[string]any{
		"agent": agentID, "environment_id": envID,
		"initial_events": []any{userMessage("go")},
	})["id"].(string)
	th := listThreads(t, s, sid)[0]
	if th["status"] != "running" || th["stats"] == nil || th["usage"] == nil {
		t.Errorf("primary born running = %v, want running with stats and usage objects", th)
	}
	sendEvents(t, s, sid, map[string]any{"type": "user.interrupt"})
	th = listThreads(t, s, sid)[0]
	if th["status"] != "idle" || th["stats"] == nil || th["usage"] == nil {
		t.Errorf("primary born running, now idle = %v, want stats and usage objects", th)
	}
}

// The row shows a move for every thread but an idle primary, so a thread a
// replica on an earlier build wrote or moved, which never sets the flag,
// renders objects all the same: a child (born running), a primary in any
// status but idle, and an idle primary with nonzero usage. Only an idle
// primary with none of these is null.
func TestAnUnflaggedThreadThatTheRowShowsMovedRendersItsStats(t *testing.T) {
	s := newTestServer(t)
	sid := eventsFixture(t, s)
	primary := domain.PrimaryThreadID(domain.ID(sid)).String()
	child := insertChild(t, s, sid, "idle")
	render := func(tid string) map[string]any {
		t.Helper()
		status, th := s.do(http.MethodGet, "/v1/sessions/"+sid+"/threads/"+tid, nil)
		if status != http.StatusOK {
			t.Fatalf("get thread %s: %d %v", tid, status, th)
		}
		return th
	}
	exec := func(q string) {
		t.Helper()
		if _, err := s.pool.Exec(context.Background(), q, primary); err != nil {
			t.Fatal(err)
		}
	}

	if transitioned(t, s, child) {
		t.Fatal("the fixture child is flagged; this test needs it unflagged")
	}
	if th := render(child); th["status"] != "idle" || th["usage"] == nil {
		t.Errorf("unflagged idle child = %v, want stats and usage objects", th)
	} else {
		wantEmptyThreadStats(t, "on an unflagged child", th["stats"])
	}

	exec(`UPDATE session_threads SET status = 'running' WHERE id = $1`)
	if th := render(primary); th["stats"] == nil || th["usage"] == nil {
		t.Errorf("unflagged running primary = %v, want stats and usage objects", th)
	}

	exec(`UPDATE session_threads SET status = 'idle', usage = '{"input_tokens": 3}' WHERE id = $1`)
	th := render(primary)
	if u, _ := th["usage"].(map[string]any); u["input_tokens"] != float64(3) || th["stats"] == nil {
		t.Errorf("unflagged idle primary with usage = %v, want its usage and stats", th)
	}

	exec(`UPDATE session_threads SET usage = '{}' WHERE id = $1`)
	if th := render(primary); th["stats"] != nil || th["usage"] != nil {
		t.Errorf("unflagged idle primary without usage = %v, want stats and usage null", th)
	}
	if transitioned(t, s, primary) {
		t.Error("the direct updates flagged the primary; the rendering above proved nothing about the flag")
	}
}

// On a single-agent session every session.status_* comes paired, in the same
// batch, with the primary thread's session.thread_status_* naming the thread
// and the agent — right after it when running, right before it otherwise, the
// order the reference records for the primary (#674), with the session's
// usage between the two idles (plan 68) — and no thread status event stands
// outside a pair; the thread row's status follows the session's.
func TestStatusEventsComeInPrimaryThreadPairs(t *testing.T) {
	s := newTestServer(t)
	sid := eventsFixture(t, s)
	primary := domain.PrimaryThreadID(domain.ID(sid)).String()
	sendEvents(t, s, sid, userMessage("go"))
	if th := listThreads(t, s, sid)[0]; th["status"] != "running" {
		t.Errorf("thread status after wake = %v, want running", th["status"])
	}
	sendEvents(t, s, sid, map[string]any{"type": "user.interrupt"})
	if th := listThreads(t, s, sid)[0]; th["status"] != "idle" {
		t.Errorf("thread status after interrupt = %v, want idle", th["status"])
	}

	_, res := s.do(http.MethodGet, "/v1/sessions/"+sid+"/events", nil)
	evs := listData(t, res)
	isThreadStatus := func(k int) bool {
		return k >= 0 && k < len(evs) && strings.HasPrefix(evs[k]["type"].(string), "session.thread_status_")
	}
	pairs := 0
	paired := map[int]bool{}
	for i, ev := range evs {
		typ := ev["type"].(string)
		if !strings.HasPrefix(typ, "session.status_") {
			continue
		}
		pairs++
		j, other, where := i-1, i+1, "preceded"
		if typ == "session.status_running" {
			j, other, where = i+1, i-1, "followed"
		}
		if typ == "session.status_idle" {
			if j < 0 || evs[j]["type"] != "session.usage" {
				t.Fatalf("session.status_idle at %d does not follow a session.usage", i)
			}
			j--
		}
		if j < 0 || j >= len(evs) {
			t.Fatalf("%s at an end of the log, not %s by its thread event", typ, where)
		}
		// The other neighbour is never a thread status event: a doubled or
		// leftover one — the pair written in both orders, say — would sit there.
		if isThreadStatus(other) {
			t.Errorf("%s has a thread status event on both sides: %v and %v", typ, evs[j]["type"], evs[other]["type"])
		}
		paired[j] = true
		th := evs[j]
		if th["type"] != "session.thread_status_"+strings.TrimPrefix(typ, "session.status_") {
			t.Errorf("%s %s by %v, want the primary thread's event", typ, where, th["type"])
			continue
		}
		if th["session_thread_id"] != primary || th["agent_name"] != "task-agent" {
			t.Errorf("thread event = %v, want session_thread_id %s and agent_name task-agent", th, primary)
		}
		if typ == "session.status_idle" {
			ps, _ := th["stop_reason"].(map[string]any)
			ss, _ := ev["stop_reason"].(map[string]any)
			if ps["type"] != ss["type"] || ps["type"] != "end_turn" {
				t.Errorf("stop reasons: thread %v, session %v, want end_turn on both", th["stop_reason"], ev["stop_reason"])
			}
		}
	}
	if pairs != 2 {
		t.Errorf("saw %d session status events, want running + idle", pairs)
	}
	for k := range evs {
		if isThreadStatus(k) && !paired[k] {
			t.Errorf("%s at %d stands outside every pair", evs[k]["type"], k)
		}
	}
}

// A child's archive that changes an idle session's stop reason re-idles it
// payload-only, and that idle is restated (plan 68): an interval left open on
// the row — by a close a binary from before migration 0055 wrote — is
// dropped, not closed across the hour since.
func TestAChildArchiveReIdleDropsAStaleInterval(t *testing.T) {
	s := newTestServer(t)
	sid := eventsFixture(t, s)
	child := insertChild(t, s, sid, "idle")
	ctx := context.Background()
	for _, q := range []struct{ sql, id string }{
		{`UPDATE session_threads SET stop_reason = '{"type":"retries_exhausted"}' WHERE id = $1`, child},
		{`UPDATE sessions SET active_seconds = 1.5, running_since = now() - interval '1 hour' WHERE id = $1`, sid},
	} {
		if _, err := s.pool.Exec(ctx, q.sql, q.id); err != nil {
			t.Fatal(err)
		}
	}
	if status, res := s.do(http.MethodPost, "/v1/sessions/"+sid+"/threads/"+child+"/archive", nil); status != http.StatusOK {
		t.Fatalf("archive: %d %v", status, res)
	}
	types := s.eventTypes(sid)
	if n := len(types); n < 2 || types[n-2] != "session.usage" || types[n-1] != "session.status_idle" {
		t.Fatalf("session view after the archive = %v, want it to end in the re-idle", types)
	}
	var (
		active float64
		open   bool
	)
	if err := s.pool.QueryRow(ctx, `SELECT active_seconds, running_since IS NOT NULL FROM sessions WHERE id = $1`, sid).
		Scan(&active, &open); err != nil {
		t.Fatal(err)
	}
	if active != 1.5 || open {
		t.Errorf("stored = %v with an interval open %v, want 1.5 and nothing open", active, open)
	}
}

// Receipt sequence is stable even if a queued message gets a later
// processed_at than the end of the request that was already in flight.
func TestThreadEventsWhileAPendingInputIsConsumed(t *testing.T) {
	s := newTestServer(t)
	id := eventsFixture(t, s)
	sid := domain.ID(id)
	path := "/v1/sessions/" + id + "/threads/" + domain.PrimaryThreadID(sid).String() + "/events"
	sendEvents(t, s, id, userMessage("first"))
	log := events.NewLog(s.pool)
	ctx, req, err := log.StartModelRequest(t.Context(), sid, events.Backend{})
	if err != nil {
		t.Fatal(err)
	}
	pending := sendEvents(t, s, id, userMessage("during request"))[0]
	end, err := req.EndEvent(false, domain.ModelUsage{})
	if err != nil {
		t.Fatal(err)
	}
	appended, err := log.Append(ctx, sid, []events.NewEvent{end})
	req.Finish(ctx, false, err)
	if err != nil {
		t.Fatal(err)
	}

	list := func(query string) map[string]any {
		t.Helper()
		status, body := s.do(http.MethodGet, path+query, nil)
		if status != http.StatusOK {
			t.Fatalf("thread history: %d %v", status, body)
		}
		return body
	}
	n := len(listData(t, list(""))) - 1
	if n < 1 {
		t.Fatal("pending input and request end missing")
	}
	first := list("?order=asc&limit=" + strconv.Itoa(n))
	page := wantCursor(t, first)
	if got := listData(t, first); len(got) != n || !reflect.DeepEqual(got[n-1], pending) {
		t.Fatalf("first page did not end with the pending input: %v", got)
	}
	checkPrimaryInputStamp(t, s, id, pending)
	rest := list("?page=" + page)
	rows := listData(t, rest)
	if len(rows) != 2 || rows[0]["id"] != appended[0].ID.String() || rows[1]["type"] != "span.model_request_start" || nextPage(t, rest) != "" {
		t.Fatalf("continuation after processing: %v", rest)
	}
	full := listData(t, list("?order=asc"))
	if len(full) != n+2 || full[n-1]["id"] != pending["id"] || full[n-1]["processed_at"] == nil || !reflect.DeepEqual(full[n:], rows) {
		t.Fatal("the pending input moved across the cursor when consumed")
	}
}

// The primary thread's events are the session's: the same rows, the same
// ids, on the list and on the stream; the thread list carries no filters.
func TestPrimaryThreadEventsAreTheSessionView(t *testing.T) {
	s := newTestServer(t)
	sid := eventsFixture(t, s)
	primary := domain.PrimaryThreadID(domain.ID(sid)).String()
	tpath := "/v1/sessions/" + sid + "/threads/" + primary
	sendEvents(t, s, sid, userMessage("m0"))
	sendEvents(t, s, sid, map[string]any{"type": "user.interrupt"})

	_, sess := s.do(http.MethodGet, "/v1/sessions/"+sid+"/events", nil)
	status, thr := s.do(http.MethodGet, tpath+"/events", nil)
	if status != http.StatusOK {
		t.Fatalf("thread events: %d %v", status, thr)
	}
	sd, td := listData(t, sess), listData(t, thr)
	if len(sd) != len(td) || len(sd) != 7 {
		t.Fatalf("session view %d events, thread view %d, want 7 each", len(sd), len(td))
	}
	for i := range sd {
		if sd[i]["id"] != td[i]["id"] {
			t.Errorf("event %d: session %v, thread %v", i, sd[i]["id"], td[i]["id"])
		}
	}
	// Paging with the seq cursor, ascending only.
	_, p1 := s.do(http.MethodGet, tpath+"/events?limit=4", nil)
	for _, order := range []string{"", "&order=asc"} {
		status, p2 := s.do(http.MethodGet, tpath+"/events?limit=4&page="+wantCursor(t, p1)+order, nil)
		if status != http.StatusOK || !reflect.DeepEqual(listData(t, p2), td[4:]) || nextPage(t, p2) != "" {
			t.Errorf("second page (%q) = %d %v, want the last 3", order, status, p2)
		}
	}
	for _, qs := range []string{
		"?order=desc", "?order=", "?order=ASC", "?order=asc&order=desc", "?order=desc&order=asc", "?order=asc&order=asc",
		"?types[]=user.message", "?created_at[gt]=2020-01-01T00:00:00Z", "?order=asc&types=user.message",
		"?order=asc&created_at[lte]=2020-01-01T00:00:00Z",
	} {
		status, body := s.do(http.MethodGet, tpath+"/events"+qs, nil)
		wantErr(t, status, body, http.StatusBadRequest, "invalid_request_error")
		if msg := errMessage(body); !strings.Contains(msg, "not supported on a thread's events") {
			t.Errorf("%s: message = %q", qs, msg)
		}
	}
	// A descending cursor minted by the session list is foreign here: it
	// would walk backwards past the order refusal.
	_, desc := s.do(http.MethodGet, "/v1/sessions/"+sid+"/events?order=desc&limit=2", nil)
	for _, order := range []string{"", "&order=asc"} {
		status, body := s.do(http.MethodGet, tpath+"/events?page="+wantCursor(t, desc)+order, nil)
		wantErr(t, status, body, http.StatusBadRequest, "invalid_request_error")
	}
	status, body := s.do(http.MethodGet, "/v1/sessions/"+sid+"/threads/sthr_0000000000000000000000000/events", nil)
	wantErr(t, status, body, http.StatusNotFound, "not_found_error")
	// A missing session is named as such on every thread route, and a bad
	// parameter on it is still the 400 every list answers first.
	gone := "/v1/sessions/sesn_0000000000000000000000000/threads/" + primary
	for _, p := range []string{"", "/events", "/stream"} {
		status, body = s.do(http.MethodGet, gone+p, nil)
		wantErr(t, status, body, http.StatusNotFound, "not_found_error")
		if msg := errMessage(body); !strings.Contains(msg, "session sesn_0000000000000000000000000 not found") {
			t.Errorf("%s on a missing session: message = %q", p, msg)
		}
	}
	status, body = s.do(http.MethodPost, gone+"/archive", nil)
	wantErr(t, status, body, http.StatusNotFound, "not_found_error")
	status, body = s.do(http.MethodGet, gone+"/events?limit=0", nil)
	wantErr(t, status, body, http.StatusBadRequest, "invalid_request_error")
	status, body = s.do(http.MethodGet, "/v1/sessions/sesn_0000000000000000000000000/events?limit=0", nil)
	wantErr(t, status, body, http.StatusBadRequest, "invalid_request_error")
	status, body = s.do(http.MethodGet, gone+"/stream?event_deltas[]=bogus", nil)
	wantErr(t, status, body, http.StatusBadRequest, "invalid_request_error")

	// The stream: the same frames as the session's, from connect time — the
	// wake's running pair, then the message it consumes (#793).
	st := s.stream(t, tpath+"/stream")
	echo := sendEvents(t, s, sid, userMessage("m1"))
	for _, want := range []string{"session.status_running", "session.thread_status_running", "user.message"} {
		if f := st.next(t); f.name != want {
			t.Errorf("thread stream frame = %q, want %q", f.name, want)
		} else if want == "user.message" && f.data["id"] != echo[0]["id"] {
			t.Errorf("streamed id %v, want %v", f.data["id"], echo[0]["id"])
		}
	}
	st.expectNone(t)
	status, res := s.do(http.MethodGet, tpath+"/stream?event_deltas[]=bogus", nil)
	wantErr(t, status, res, http.StatusBadRequest, "invalid_request_error")
}

// A child's rows are its own view; only what it cross-posts reaches the
// session view, named there by session_thread_id and unnamed on its own.
func TestChildThreadViewAndCrossPosts(t *testing.T) {
	s := newTestServer(t)
	sid := eventsFixture(t, s)
	child := insertChild(t, s, sid, "idle")
	primary := domain.PrimaryThreadID(domain.ID(sid)).String()
	sendEvents(t, s, sid, userMessage("m0"))

	log := events.NewLog(s.pool)
	appended, err := log.Append(context.Background(), domain.ID(sid), []events.NewEvent{
		{Type: domain.EventAgentMessage, ThreadID: domain.ID(child),
			Payload: []byte(`{"content":[{"type":"text","text":"private"}]}`)},
		{Type: domain.EventAgentToolUse, ThreadID: domain.ID(child), CrossPosted: true,
			Payload: []byte(`{"tool_use_id":"toolu_1","name":"bash","input":{},"session_thread_id":null}`)},
		{Type: domain.EventSessionThreadStatusIdle, ThreadID: domain.ID(child), CrossPosted: true,
			Payload: []byte(`{"session_thread_id":"` + child + `","agent_name":"worker","stop_reason":{"type":"end_turn"}}`)},
	})
	if err != nil {
		t.Fatal(err)
	}
	byID := func(evs []map[string]any, id string) map[string]any {
		for _, ev := range evs {
			if ev["id"] == id {
				return ev
			}
		}
		return nil
	}
	// Session view: the cross-posts, not the private message; the tool use
	// names its thread; the primary's view is the same.
	_, res := s.do(http.MethodGet, "/v1/sessions/"+sid+"/events", nil)
	sess := listData(t, res)
	if byID(sess, appended[0].ID.String()) != nil {
		t.Errorf("session view carries the child's private agent.message")
	}
	if tu := byID(sess, appended[1].ID.String()); tu == nil || tu["session_thread_id"] != child {
		t.Errorf("session view tool_use = %v, want it named with session_thread_id %s", tu, child)
	}
	if idle := byID(sess, appended[2].ID.String()); idle == nil || idle["session_thread_id"] != child {
		t.Errorf("session view child idle = %v, want it cross-posted", idle)
	}
	_, pres := s.do(http.MethodGet, "/v1/sessions/"+sid+"/threads/"+primary+"/events", nil)
	if prim := listData(t, pres); len(prim) != len(sess) {
		t.Errorf("primary view has %d events, session view %d", len(prim), len(sess))
	}
	// The child's own view: all three, the tool use unnamed.
	status, cres := s.do(http.MethodGet, "/v1/sessions/"+sid+"/threads/"+child+"/events", nil)
	if status != http.StatusOK {
		t.Fatalf("child events: %d %v", status, cres)
	}
	wantExplicitChildHistory(t, s, "/v1/sessions/"+sid+"/threads/"+child+"/events", cres)
	own := listData(t, cres)
	if len(own) != 3 {
		t.Fatalf("child view = %v, want its three rows only", own)
	}
	// Unnamed means the key is omitted, not null: the reference never renders
	// it as a present null (#674).
	if tu := byID(own, appended[1].ID.String()); tu == nil {
		t.Errorf("child's own view is missing its tool_use")
	} else if _, ok := tu["session_thread_id"]; ok {
		t.Errorf("child's own tool_use = %v, want no session_thread_id", tu)
	}
	// The child's stream tails its own rows, rendered as its list renders them.
	st := s.stream(t, "/v1/sessions/"+sid+"/threads/"+child+"/stream")
	if _, err := log.Append(context.Background(), domain.ID(sid), []events.NewEvent{
		{Type: domain.EventAgentMessage, Payload: []byte(`{"content":[]}`)},
		{Type: domain.EventAgentToolUse, ThreadID: domain.ID(child),
			Payload: []byte(`{"name":"bash","input":{},"session_thread_id":null}`)},
	}); err != nil {
		t.Fatal(err)
	}
	if f := st.next(t); f.name != "agent.tool_use" {
		t.Errorf("child stream frame = %q", f.name)
	} else if _, ok := f.data["session_thread_id"]; ok {
		t.Errorf("child stream tool_use = %v, want no session_thread_id", f.data)
	}
	st.expectNone(t)
}

// The 2026-11-01 controls refused a running child, then archived it
// after a targeted interrupt. Its sibling must not receive that interrupt.
func TestArchiveThreadAfterTargetedInterrupt(t *testing.T) {
	s := newTestServer(t)
	sid := eventsFixture(t, s)
	child := insertChild(t, s, sid, "running")
	peer := insertChild(t, s, sid, "running")
	if _, err := s.pool.Exec(t.Context(), `UPDATE sessions SET status = 'running' WHERE id = $1`, sid); err != nil {
		t.Fatal(err)
	}
	call := appendOn(t, s, sid, domain.ID(child), true, domain.EventAgentToolUse, allowBashCall)
	path := "/v1/sessions/" + sid + "/threads/"
	check := func(id, state string, archived bool) {
		t.Helper()
		status, th := s.do(http.MethodGet, path+id, nil)
		if status != http.StatusOK || th["id"] != id || th["status"] != state || (th["archived_at"] != nil) != archived {
			t.Fatalf("thread %s: %d, status %v, archived_at %v", id, status, th["status"], th["archived_at"])
		}
	}
	check(child, "running", false)
	status, body := s.uncachedSessionRefusal(http.MethodPost, path+child+"/archive", nil)
	wantErrMsg(t, status, body, http.StatusBadRequest, "invalid_request_error",
		"Thread "+child+` cannot be archived while its status is "running". Send user.interrupt with session_thread_id set to bring it to idle first.`)
	check(child, "running", false)
	if got := s.eventTypes(sid); !sameStrings(got, []string{"agent.tool_use"}) {
		t.Fatalf("refusal changed event history: %v", got)
	}
	sendEvents(t, s, sid, map[string]any{"type": "user.interrupt", "session_thread_id": child})
	check(child, "idle", false)
	if result := lastEventOfType(t, s, sid, "agent.tool_result"); result["tool_use_id"] != call || result["is_error"] != true {
		t.Fatalf("interrupted result: %v", result)
	}
	status, body = s.do(http.MethodPost, path+child+"/archive", nil)
	if status != http.StatusOK || body["id"] != child || body["status"] != "terminated" || body["archived_at"] == nil {
		t.Fatalf("after interrupt: %d %v", status, body)
	}
	check(child, "terminated", true)
	check(peer, "running", false)
	wantOneAnswer(t, s, sid, call, "agent.tool_result")
}

// The five explicit-order Console requests include one after child archival.
func wantExplicitChildHistory(t *testing.T, s *tserver, path string, want map[string]any) {
	t.Helper()
	history := path + "?beta=true&limit=1000&order=asc"
	if status, got := s.do(http.MethodGet, history, nil); status != http.StatusOK || !reflect.DeepEqual(got, want) {
		t.Errorf("explicit child order changed the API view: %d %v", status, got)
	}
	if status, got := s.doCookie(http.MethodGet, "/api/organizations/default/proxy"+history, nil); status != http.StatusOK || !reflect.DeepEqual(got, want) {
		t.Errorf("explicit child order changed the Console view: %d %v", status, got)
	}

	rows := listData(t, want)
	if len(rows) < 2 {
		t.Fatal("child history must span pages")
	}
	status, first := s.do(http.MethodGet, path+"?limit=1&order=asc", nil)
	if status != http.StatusOK || !reflect.DeepEqual(listData(t, first), rows[:1]) {
		t.Fatalf("first child page: %d %v", status, first)
	}
	status, rest := s.do(http.MethodGet, path+"?order=asc&page="+wantCursor(t, first), nil)
	if status != http.StatusOK || !reflect.DeepEqual(listData(t, rest), rows[1:]) || nextPage(t, rest) != "" {
		t.Errorf("child continuation: %d %v", status, rest)
	}
}

// Refuse a primary archive, archive an idle child once, then archive
// the session with its remaining child and leave the primary alone.
func TestThreadArchive(t *testing.T) {
	s := newTestServer(t)
	sid := eventsFixture(t, s)
	primary := domain.PrimaryThreadID(domain.ID(sid)).String()
	path := "/v1/sessions/" + sid + "/threads/"

	// The reference's own sentence (recorded, #674): ours carried nothing it
	// withholds, so nothing was lost adopting it.
	status, body := s.do(http.MethodPost, path+primary+"/archive", nil)
	wantErr(t, status, body, http.StatusBadRequest, "invalid_request_error")
	if msg := errMessage(body); msg != "The primary thread cannot be archived; archive the session instead." {
		t.Errorf("message = %q", msg)
	}
	status, body = s.do(http.MethodPost, path+"sthr_0000000000000000000000000/archive", nil)
	wantErr(t, status, body, http.StatusNotFound, "not_found_error")
	sibling := insertChild(t, s, sid, "idle")

	// An idle child holding an unanswered ask (its row carries no stop reason,
	// so it is not a child the ending wake counts as busy): its cross-posted
	// ask and a private custom-tool call are closed with error results on the
	// surfaces each was on, then the thread terminates.
	idle := insertChild(t, s, sid, "idle")
	parked, err := events.NewLog(s.pool).Append(context.Background(), domain.ID(sid), []events.NewEvent{
		{Type: domain.EventAgentToolUse, ThreadID: domain.ID(idle), CrossPosted: true,
			Payload: []byte(`{"tool_use_id":"toolu_a","name":"bash","input":{},"evaluated_permission":"ask","session_thread_id":null}`)},
		{Type: domain.EventAgentCustomToolUse, ThreadID: domain.ID(idle),
			Payload: []byte(`{"custom_tool_use_id":"toolu_b","name":"lookup","input":{},"session_thread_id":null}`)},
	})
	if err != nil {
		t.Fatal(err)
	}
	status, res := s.do(http.MethodPost, path+idle+"/archive", nil)
	if status != http.StatusOK || res["status"] != "terminated" || res["archived_at"] == nil {
		t.Fatalf("archive idle child: %d %v", status, res)
	}
	// A child has moved by birth, so the archive's own response renders both.
	if res["usage"] == nil {
		t.Errorf("archive response usage = null, want an object")
	}
	wantEmptyThreadStats(t, "in the archive response", res["stats"])
	archivedAt := res["archived_at"]
	status, again := s.do(http.MethodPost, path+idle+"/archive", nil)
	if status != http.StatusOK || again["archived_at"] != archivedAt {
		t.Errorf("second archive: %d %v, want the same archived_at", status, again)
	}
	// The coordinator's notice comes first: it carries the wake that a child
	// still worth waiting for would need, and that wake has to land before the
	// child's own ending or the session folds idle between the two (this child
	// is not one, so nothing woke here — the order is the same either way).
	types := s.eventTypes(sid)
	if !sameStrings(types, []string{"agent.tool_use", "agent.thread_message_received", "agent.tool_result",
		"session.thread_status_terminated"}) {
		t.Errorf("session view after child archive = %v, want the ask, the coordinator's notice, the "+
			"closing result and the terminated event", types)
	}
	_, cres := s.do(http.MethodGet, path+idle+"/events", nil)
	wantExplicitChildHistory(t, s, path+idle+"/events", cres)
	own := listData(t, cres)
	ownTypes := make([]string, 0, len(own))
	for _, ev := range own {
		ownTypes = append(ownTypes, ev["type"].(string))
	}
	if !sameStrings(ownTypes, []string{"agent.tool_use", "agent.custom_tool_use", "agent.tool_result",
		"user.custom_tool_result", "session.thread_status_terminated"}) {
		t.Fatalf("child's own view = %v, want both calls answered before the terminated event", ownTypes)
	}
	if own[2]["tool_use_id"] != parked[0].ID.String() || own[2]["is_error"] != true ||
		own[3]["custom_tool_use_id"] != parked[1].ID.String() || own[3]["is_error"] != true ||
		own[3]["processed_at"] == nil {
		t.Errorf("closing results = %v / %v, want error results answering the parked calls, stamped processed", own[2], own[3])
	}
	if own[4]["session_thread_id"] != idle || own[4]["agent_name"] != "worker" {
		t.Errorf("terminated event = %v", own[4])
	}
	if thr := listThreads(t, s, sid); len(thr) != 3 {
		t.Errorf("threads = %d, want primary + 2 children", len(thr))
	}
	// Creation order is what the cursor walks, and these three were written
	// 4 to 6 ms apart by three separate settlements — less than the clock step
	// #411 recorded — so it is assigned rather than left to the clock (#561).
	stampCreatedAt(t, s, "session_threads", primary, sibling, idle)

	// The list pages in creation order on a forward-only cursor: primary,
	// sibling, idle; a cursor from another list shape is refused.
	var walked []string
	page := ""
	for range 4 {
		_, res := s.do(http.MethodGet, "/v1/sessions/"+sid+"/threads?limit=1"+page, nil)
		for _, th := range listData(t, res) {
			walked = append(walked, th["id"].(string))
		}
		if np := nextPage(t, res); np != "" {
			page = "&page=" + np
			continue
		}
		break
	}
	if !sameStrings(walked, []string{primary, sibling, idle}) {
		t.Errorf("cursor walk = %v, want [%s %s %s]", walked, primary, sibling, idle)
	}
	_, evres := s.do(http.MethodGet, "/v1/sessions/"+sid+"/events?limit=1", nil)
	status, body = s.do(http.MethodGet, "/v1/sessions/"+sid+"/threads?page="+wantCursor(t, evres), nil)
	wantErr(t, status, body, http.StatusBadRequest, "invalid_request_error")

	// The session's archive: the sibling is terminated and archived with
	// it, the primary is left exactly where it was. The reference leaves its
	// archived session's primary `idle`, `archived_at` null and `updated_at`
	// untouched (#713, recorded 2026-09-12), and only the session row moves.
	var primaryBefore map[string]any
	for _, th := range listThreads(t, s, sid) {
		if th["id"] == primary {
			primaryBefore = th
		}
	}
	if primaryBefore == nil {
		t.Fatalf("no primary thread before the session's archive")
	}
	if status, res := s.do(http.MethodPost, "/v1/sessions/"+sid+"/archive", nil); status != http.StatusOK {
		t.Fatalf("archive session: %d %v", status, res)
	}
	primarySeen := false
	for _, th := range listThreads(t, s, sid) {
		if th["id"] == primary {
			primarySeen = true
			if th["archived_at"] != nil {
				t.Errorf("the primary carries archived_at %v after the session's archive; the reference leaves it null", th["archived_at"])
			}
			if th["status"] != "idle" {
				t.Errorf("the primary's status = %v after the session's archive, want idle", th["status"])
			}
			if th["updated_at"] != primaryBefore["updated_at"] {
				t.Errorf("the primary's updated_at moved to %v on the session's archive, want the %v it already had",
					th["updated_at"], primaryBefore["updated_at"])
			}
			continue
		}
		if th["archived_at"] == nil {
			t.Errorf("child %v not archived with its session", th["id"])
		}
		if th["status"] != "terminated" {
			t.Errorf("child %v status = %v after the session's archive, want terminated", th["id"], th["status"])
		}
	}
	if !primarySeen {
		// Every assertion above is inside the primary's arm, so a primary
		// missing from the listing would pass them all by never running them.
		t.Error("the primary is not in the threads listing after the session's archive")
	}
	_, cres = s.do(http.MethodGet, path+sibling+"/events", nil)
	if own := listData(t, cres); len(own) != 1 || own[0]["type"] != "session.thread_status_terminated" {
		t.Errorf("sibling's view after session archive = %v", own)
	}

	// Delete takes the rows with the session.
	if n := threadRows(t, s, sid); n != 3 {
		t.Fatalf("thread rows before delete = %d", n)
	}
	if status, res := s.do(http.MethodDelete, "/v1/sessions/"+sid, nil); status != http.StatusOK {
		t.Fatalf("delete session: %d %v", status, res)
	}
	if n := threadRows(t, s, sid); n != 0 {
		t.Errorf("thread rows after delete = %d, want 0", n)
	}
}

// A child's custom call is cross-posted, because the session view is where the
// client or the SDK's SessionToolRunner that answers it reads. When the child's
// archive closes the call, the answer must be on that view too, and be a
// user.custom_tool_result: the runner reads no agent.* result as an answer, so
// it would run the abandoned tool again on its next attach (docs/DIVERGENCES.md,
// "user.interrupt — an abandoned custom call is answered with a
// `user.custom_tool_result`").
func TestAChildArchiveAnswersItsCustomCallOnTheSessionView(t *testing.T) {
	s := newTestServer(t)
	sid := eventsFixture(t, s)
	idle := insertChild(t, s, sid, "idle")
	parked, err := events.NewLog(s.pool).Append(context.Background(), domain.ID(sid), []events.NewEvent{
		{Type: domain.EventAgentCustomToolUse, ThreadID: domain.ID(idle), CrossPosted: true,
			Payload: []byte(`{"name":"lookup","input":{},"session_thread_id":null}`)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if status, res := s.do(http.MethodPost, "/v1/sessions/"+sid+"/threads/"+idle+"/archive", nil); status != http.StatusOK {
		t.Fatalf("archive child: %d %v", status, res)
	}
	callID := parked[0].ID.String()
	var answers []map[string]any
	for _, ev := range eventList(t, s, sid) {
		if ev["custom_tool_use_id"] == callID || ev["tool_use_id"] == callID {
			answers = append(answers, ev)
		}
	}
	if len(answers) != 1 || answers[0]["type"] != "user.custom_tool_result" || answers[0]["is_error"] != true {
		t.Fatalf("session view's answers to the child's custom call = %v, want one errored user.custom_tool_result", answers)
	}
	if answers[0]["session_thread_id"] != idle {
		t.Errorf("answer's session_thread_id = %v, want the child %s", answers[0]["session_thread_id"], idle)
	}
	abandonedText(t, answers[0])
}

// A rescheduling child is refused its own archive, which is idle only, yet
// ended by its session's, which refuses only running (docs/DIVERGENCES.md,
// session threads; #730).
func TestAReschedulingThreadEndsOnlyWithItsSession(t *testing.T) {
	s := newTestServer(t)
	sid := eventsFixture(t, s)
	resch := insertChild(t, s, sid, "rescheduling")
	thread := "/v1/sessions/" + sid + "/threads/" + resch

	status, body := s.do(http.MethodPost, thread+"/archive", nil)
	wantErr(t, status, body, http.StatusBadRequest, "invalid_request_error")
	if msg := errMessage(body); !strings.Contains(msg, "is rescheduling; only an idle thread can be archived") {
		t.Errorf("message = %q", msg)
	}
	if status, th := s.do(http.MethodGet, thread, nil); status != http.StatusOK ||
		th["status"] != "rescheduling" || th["archived_at"] != nil {
		t.Errorf("refused child = %d %v, want still rescheduling and unarchived", status, th)
	}

	// The session folds rescheduling over it, which requireNotRunning admits.
	if _, err := s.pool.Exec(context.Background(),
		`UPDATE sessions SET status = 'rescheduling' WHERE id = $1`, sid); err != nil {
		t.Fatal(err)
	}
	if status, res := s.do(http.MethodPost, "/v1/sessions/"+sid+"/archive", nil); status != http.StatusOK {
		t.Fatalf("archive session: %d %v", status, res)
	}
	if status, th := s.do(http.MethodGet, thread, nil); status != http.StatusOK ||
		th["status"] != "terminated" || th["archived_at"] == nil {
		t.Errorf("child after the session's archive = %d %v, want terminated and archived", status, th)
	}
}

// Deleting a session ends its live children too (decision 12) — the rows go
// with the session, so the termination is broadcast to the open streams, the
// child's own and the session's, ahead of session.deleted.
// Dropping the archive's mirror (#713) put an archived session's primary back
// inside foldSession's live set — `archived_at IS NULL AND status <> 'terminated'`.
// Nothing folds it, and that is an invariant rather than an accident: a fold
// commits only through an event append, and an archived session refuses every
// append. This pins the half that is not the rendering, so a future path that
// admits an append to an archived session fails here rather than silently
// moving a status the wire says is settled.
func TestAnArchivedSessionsPrimaryIsLiveButNothingFoldsIt(t *testing.T) {
	s := newTestServer(t)
	sid := eventsFixture(t, s)
	if status, res := s.do(http.MethodPost, "/v1/sessions/"+sid+"/archive", nil); status != http.StatusOK {
		t.Fatalf("archive: %d %v", status, res)
	}
	_, before := s.do(http.MethodGet, "/v1/sessions/"+sid, nil)

	// Live by the fold's own predicate: the archive left the row alone.
	var primary map[string]any
	for _, th := range listThreads(t, s, sid) {
		if th["parent_thread_id"] == nil {
			primary = th
		}
	}
	if primary == nil {
		t.Fatal("no primary thread after the archive")
	}
	if primary["archived_at"] != nil || primary["status"] == "terminated" {
		t.Fatalf("the primary is outside the fold's live set: %v", primary)
	}

	// The append that would carry a fold is refused, so the fold never stands.
	status, res := s.do(http.MethodPost, "/v1/sessions/"+sid+"/events", map[string]any{
		"events": []any{map[string]any{"type": "user.message",
			"content": []any{map[string]any{"type": "text", "text": "after the archive"}}}}})
	wantErr(t, status, res, http.StatusBadRequest, "invalid_request_error")
	inner, _ := res["error"].(map[string]any)
	if msg, _ := inner["message"].(string); !strings.Contains(msg, "archived") {
		t.Errorf("message %q must say the session is archived", msg)
	}

	_, after := s.do(http.MethodGet, "/v1/sessions/"+sid, nil)
	if after["status"] != before["status"] || after["updated_at"] != before["updated_at"] {
		t.Errorf("the refused append moved the session: %v/%v then %v/%v",
			before["status"], before["updated_at"], after["status"], after["updated_at"])
	}
}

func TestSessionDeleteEndsLiveChildren(t *testing.T) {
	s := newTestServer(t)
	sid := eventsFixture(t, s)
	child := insertChild(t, s, sid, "idle")
	// A model failure can end a child without archiving it. Its terminal event
	// has already been delivered and must not be broadcast again at deletion.
	insertChild(t, s, sid, "terminated")
	done := insertChild(t, s, sid, "idle")
	if status, res := s.do(http.MethodPost, "/v1/sessions/"+sid+"/threads/"+done+"/archive", nil); status != http.StatusOK {
		t.Fatalf("archive: %d %v", status, res)
	}
	// A rescheduling child ends too: the session folds rescheduling over it,
	// which requireNotRunning admits (docs/DIVERGENCES.md, session threads; #730).
	resch := insertChild(t, s, sid, "rescheduling")
	if _, err := s.pool.Exec(context.Background(),
		`UPDATE sessions SET status = 'rescheduling' WHERE id = $1`, sid); err != nil {
		t.Fatal(err)
	}
	childStream := s.stream(t, "/v1/sessions/"+sid+"/threads/"+child+"/stream")
	reschStream := s.stream(t, "/v1/sessions/"+sid+"/threads/"+resch+"/stream")
	sessionStream := s.stream(t, "/v1/sessions/"+sid+"/events/stream")
	if status, res := s.do(http.MethodDelete, "/v1/sessions/"+sid, nil); status != http.StatusOK {
		t.Fatalf("delete: %d %v", status, res)
	}
	// Each stream announces the live children it carries, in whichever order
	// their creation stamps put them, and then the deletion.
	for name, c := range map[string]struct {
		st   *sseStream
		want []string
	}{"child": {childStream, []string{child}}, "rescheduling": {reschStream, []string{resch}},
		"session": {sessionStream, []string{child, resch}}} {
		got := map[any]bool{}
		for range c.want {
			f := c.st.next(t)
			if f.name != "session.thread_status_terminated" || f.data["agent_name"] != "worker" {
				t.Errorf("%s stream frame = %s %v, want a live child's termination", name, f.name, f.data)
			}
			got[f.data["session_thread_id"]] = true
		}
		for _, id := range c.want {
			if !got[id] {
				t.Errorf("%s stream did not announce %s's termination", name, id)
			}
		}
		if f := c.st.next(t); f.name != "session.deleted" {
			t.Errorf("%s stream frame after the terminations = %s, want session.deleted", name, f.name)
		}
	}
	if n := threadRows(t, s, sid); n != 0 {
		t.Errorf("thread rows after delete = %d, want 0", n)
	}
}

// A session update that rewrites the resolved agent reaches the primary's
// thread agent on the next read — no second write, nothing to go stale.
func TestPrimaryThreadAgentReadsThrough(t *testing.T) {
	s := newTestServer(t)
	sid := eventsFixture(t, s)
	primary := domain.PrimaryThreadID(domain.ID(sid)).String()
	status, upd := s.do(http.MethodPost, "/v1/sessions/"+sid, map[string]any{
		"agent": map[string]any{"tools": []any{map[string]any{"type": "agent_toolset_20260401"}}},
	})
	if status != http.StatusOK {
		t.Fatalf("update: %d %v", status, upd)
	}
	_, th := s.do(http.MethodGet, "/v1/sessions/"+sid+"/threads/"+primary, nil)
	agent, _ := th["agent"].(map[string]any)
	tools, _ := agent["tools"].([]any)
	if len(tools) != 1 {
		t.Fatalf("thread agent tools = %v, want the patched toolset", agent["tools"])
	}
	if ts, _ := tools[0].(map[string]any); ts["default_config"] == nil {
		t.Errorf("thread agent toolset = %v, want it materialized", tools[0])
	}
	var raw json.RawMessage
	if err := s.pool.QueryRow(context.Background(), `SELECT agent FROM session_threads WHERE id = $1`, primary).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if raw != nil {
		t.Errorf("primary thread row stores an agent: %s", raw)
	}
	// A child's snapshot renders the SDK's required arrays as [] even when the
	// stored document omits them; the schema refuses a child without one.
	bare := domain.NewID(domain.PrefixSessionThread).String()
	if _, err := s.pool.Exec(context.Background(),
		`INSERT INTO session_threads (id, session_id, parent_thread_id, agent, agent_name, status)
		 VALUES ($1, $2, $3, '{"id":"agent_y","type":"agent","version":1,"name":"bare","model":{"id":"m"}}', 'bare', 'idle')`,
		bare, sid, primary); err != nil {
		t.Fatal(err)
	}
	_, bth := s.do(http.MethodGet, "/v1/sessions/"+sid+"/threads/"+bare, nil)
	bagent, _ := bth["agent"].(map[string]any)
	for _, k := range []string{"tools", "mcp_servers", "skills"} {
		if arr, ok := bagent[k].([]any); !ok || len(arr) != 0 {
			t.Errorf("child agent %s = %v, want []", k, bagent[k])
		}
	}
	if _, err := s.pool.Exec(context.Background(),
		`INSERT INTO session_threads (id, session_id, parent_thread_id, agent_name, status) VALUES ($1, $2, $3, 'x', 'idle')`,
		domain.NewID(domain.PrefixSessionThread).String(), sid, primary); err == nil {
		t.Error("a child row without an agent snapshot was accepted")
	}
}
