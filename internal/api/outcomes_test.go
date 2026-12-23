package api_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/events"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/provider"
)

// --- user.define_outcome over POST /v1/sessions/{id}/events (plan 21 slice 2) ---

func defineOutcome(description string, extra map[string]any) map[string]any {
	ev := map[string]any{
		"type":        "user.define_outcome",
		"description": description,
		"rubric":      map[string]any{"type": "text", "content": "# Rubric\n- complete"},
	}
	for k, v := range extra {
		ev[k] = v
	}
	return ev
}

func sessionOutcomes(t *testing.T, s *tserver, sid string) []map[string]any {
	t.Helper()
	status, res := s.do(http.MethodGet, "/v1/sessions/"+sid, nil)
	if status != http.StatusOK {
		t.Fatalf("get session: status %d body %v", status, res)
	}
	raw, ok := res["outcome_evaluations"].([]any)
	if !ok {
		t.Fatalf("outcome_evaluations missing or not an array: %v", res["outcome_evaluations"])
	}
	out := make([]map[string]any, 0, len(raw))
	for _, e := range raw {
		out = append(out, e.(map[string]any))
	}
	return out
}

func TestDefineOutcomeEchoShape(t *testing.T) {
	s := newTestServer(t)
	sid := eventsFixture(t, s)

	echo := sendEvents(t, s, sid, defineOutcome("Build a DCF model", nil))
	if len(echo) != 1 {
		t.Fatalf("echoed %d events, want 1", len(echo))
	}
	ev := echo[0]
	// The persisted event's wire shape, field for field
	// (checked against anthropic-sdk-go v1.66.0 — betasessionevent.go
	// BetaManagedAgentsUserDefineOutcomeEvent).
	wantExactKeys(t, ev, "id", "type", "description", "rubric", "max_iterations",
		"outcome_id", "processed_at")
	if !strings.HasPrefix(ev["id"].(string), "sevt_") {
		t.Errorf("id = %v, want sevt_ prefix", ev["id"])
	}
	if !strings.HasPrefix(ev["outcome_id"].(string), "outc_") {
		t.Errorf("outcome_id = %v, want outc_ prefix", ev["outcome_id"])
	}
	if ev["max_iterations"] != float64(3) {
		t.Errorf("max_iterations = %v, want default 3", ev["max_iterations"])
	}
	// Echoed null, as a queued input: it is stamped when the request that
	// consumes it starts (#793).
	if ev["processed_at"] != nil {
		t.Errorf("processed_at = %v, want null on echo", ev["processed_at"])
	}
	rubric := ev["rubric"].(map[string]any)
	wantExactKeys(t, rubric, "type", "content")

	// The session projection: one entry, born pending, completed_at null.
	outs := sessionOutcomes(t, s, sid)
	if len(outs) != 1 {
		t.Fatalf("outcome_evaluations has %d entries, want 1", len(outs))
	}
	entry := outs[0]
	wantExactKeys(t, entry, "type", "outcome_id", "description", "explanation",
		"iteration", "result", "completed_at")
	if entry["type"] != "outcome_evaluation" || entry["result"] != "pending" {
		t.Errorf("entry = %v, want type outcome_evaluation result pending", entry)
	}
	if entry["outcome_id"] != ev["outcome_id"] {
		t.Errorf("entry outcome_id %v != echoed %v", entry["outcome_id"], ev["outcome_id"])
	}
	if entry["completed_at"] != nil {
		t.Errorf("completed_at = %v, want null before a terminal result", entry["completed_at"])
	}

	// The define_outcome wakes the idle session: running + a queued turn.
	status, res := s.do(http.MethodGet, "/v1/sessions/"+sid, nil)
	if status != http.StatusOK || res["status"] != "running" {
		t.Errorf("session status = %v, want running (the agent begins work on receipt)", res["status"])
	}
	var queued int
	if err := s.pool.QueryRow(context.Background(),
		`SELECT count(*) FROM work_items WHERE session_id = $1 AND kind = 'model_turn'`, sid).Scan(&queued); err != nil {
		t.Fatalf("count work items: %v", err)
	}
	if queued != 1 {
		t.Errorf("model_turn work items = %d, want 1", queued)
	}
}

func TestDefineOutcomeSingleActive(t *testing.T) {
	s := newTestServer(t)
	sid := eventsFixture(t, s)

	sendEvents(t, s, sid, defineOutcome("first", nil))

	// A second define_outcome while the first is non-terminal is the
	// documented one-at-a-time rejection (shape ours, INFERRED).
	status, res := s.do(http.MethodPost, "/v1/sessions/"+sid+"/events",
		map[string]any{"events": []any{defineOutcome("second", nil)}})
	wantErr(t, status, res, http.StatusBadRequest, "invalid_request_error")
	if msg, _ := res["error"].(map[string]any)["message"].(string); !strings.Contains(msg, "is still pending") {
		t.Errorf("stored-entry message = %q, want the still-pending wording (the stored branch, not the batch one)", msg)
	}

	// Two in one batch, on a FRESH session so the batch rule itself is pinned
	// (not shadowed by the stored-entry rule the case above exercises).
	sid2 := eventsFixture(t, s)
	status, res = s.do(http.MethodPost, "/v1/sessions/"+sid2+"/events",
		map[string]any{"events": []any{defineOutcome("a", nil), defineOutcome("b", nil)}})
	wantErr(t, status, res, http.StatusBadRequest, "invalid_request_error")
	if msg, _ := res["error"].(map[string]any)["message"].(string); !strings.Contains(msg, "send the next user.define_outcome") {
		t.Errorf("batch-rule message = %q, want the chaining guidance (the batch branch, not the stored-entry one)", msg)
	}
}

func TestDefineOutcomeTextRubricCap(t *testing.T) {
	s := newTestServer(t)
	sid := eventsFixture(t, s)

	status, res := s.do(http.MethodPost, "/v1/sessions/"+sid+"/events",
		map[string]any{"events": []any{defineOutcome("d", map[string]any{
			"rubric": map[string]any{"type": "text", "content": strings.Repeat("x", 262145)},
		})}})
	wantErr(t, status, res, http.StatusBadRequest, "invalid_request_error")

	// Exactly at the cap (rune-counted) is accepted.
	sendEvents(t, s, sid, defineOutcome("d", map[string]any{
		"rubric": map[string]any{"type": "text", "content": strings.Repeat("界", 262144)},
	}))
}

func TestOutcomeEvaluationsOnListEndpoint(t *testing.T) {
	s := newTestServer(t)
	sid := eventsFixture(t, s)
	sendEvents(t, s, sid, defineOutcome("listed", nil))

	status, res := s.do(http.MethodGet, "/v1/sessions", nil)
	if status != http.StatusOK {
		t.Fatalf("list sessions: %d", status)
	}
	for _, sess := range listData(t, res) {
		if sess["id"] != sid {
			continue
		}
		outs, ok := sess["outcome_evaluations"].([]any)
		if !ok || len(outs) != 1 {
			t.Fatalf("list rendering outcome_evaluations = %v, want the one pending entry", sess["outcome_evaluations"])
		}
		return
	}
	t.Fatalf("session %s not in list", sid)
}

// The final agent response, grading call and acknowledgment use the counters
// at indices 82, 84 and 89 in 2026-09-02/batch2.json (sessT.events.after-outcome).
// This session starts from zero and counts only these three calls.
func TestSatisfiedOutcomeSessionUsage(t *testing.T) {
	s := newTestServer(t)
	sid := selfHostedSession(t, s)
	const description = "Prepare a report"
	echo := sendEvents(t, s, sid, defineOutcome(description, map[string]any{"max_iterations": 1}))
	if len(echo) != 1 {
		t.Fatalf("expected one definition, got %v", echo)
	}
	id, _ := echo[0]["outcome_id"].(string)
	if id == "" {
		t.Fatal("missing outcome ID")
	}
	run := func(text string, input, output, read, written int64) {
		t.Helper()
		b := newScriptedBrain(t, s.pool, []provider.Chunk{
			{Kind: provider.KindTextDelta, Text: text},
			{Kind: provider.KindDone, StopReason: "end_turn", Usage: &domain.ModelUsage{
				InputTokens: input, OutputTokens: output,
				CacheReadInputTokens: read, CacheCreationInputTokens: written,
			}},
		})
		if found, err := b.RunOnce(t.Context()); err != nil || !found {
			t.Fatalf("%s: found=%v err=%v", text, found, err)
		}
	}
	run("Finished the report.", 57, 43, 17147, 107)
	run("All criteria met.\nVERDICT: satisfied", 22, 432, 9960, 5193)

	graded := createGetSession(t, s, sid)
	wantModelOnlyUsage(t, "after grading", graded, 79, 475, 27107, 5300)
	evaluations, _ := graded["outcome_evaluations"].([]any)
	if graded["status"] != "running" || len(evaluations) != 1 {
		t.Fatalf("after grading: status %v, evaluations %v", graded["status"], evaluations)
	}
	entry, _ := evaluations[0].(map[string]any)
	want := map[string]any{
		"type": "outcome_evaluation", "outcome_id": id, "iteration": 0.0, "description": description,
		"result": "satisfied", "explanation": "All criteria met.", "completed_at": entry["completed_at"],
	}
	if !reflect.DeepEqual(entry, want) || stamp(t, entry["completed_at"]).IsZero() {
		t.Fatalf("wrong evaluation: %v", entry)
	}

	run("The report is complete.", 10, 140, 17254, 136)
	idle := createGetSession(t, s, sid)
	if idle["status"] != "idle" || !reflect.DeepEqual(graded["outcome_evaluations"], idle["outcome_evaluations"]) {
		t.Fatalf("acknowledgment: status %v, evaluations %v", idle["status"], idle["outcome_evaluations"])
	}
	wantModelOnlyUsage(t, "after acknowledgment", idle, 89, 615, 44361, 5436)
	wantModelOnlyUsage(t, "last snapshot", lastEventOfType(t, s, sid, "session.usage"), 89, 615, 44361, 5436)

	var spans []map[string]any
	var order []string
	for _, ev := range eventList(t, s, sid) {
		typ, _ := ev["type"].(string)
		switch typ {
		case "span.model_request_start", "span.model_request_end",
			"span.outcome_evaluation_start", "span.outcome_evaluation_end":
			spans = append(spans, ev)
			order = append(order, typ)
		}
	}
	if !sameStrings(order, []string{
		"span.model_request_start", "span.model_request_end",
		"span.outcome_evaluation_start", "span.outcome_evaluation_end",
		"span.model_request_start", "span.model_request_end",
	}) {
		t.Fatalf("expected a response, one grading cycle and an acknowledgment, got %v", order)
	}

	checkUsage := func(label string, raw any, input, output, read, written float64) {
		t.Helper()
		usage, _ := raw.(map[string]any)
		if usage["input_tokens"] != input || usage["output_tokens"] != output ||
			usage["cache_read_input_tokens"] != read || usage["cache_creation_input_tokens"] != written {
			t.Errorf("%s usage = %v, want %v input, %v output, %v read, %v written", label, raw, input, output, read, written)
		}
	}
	if reflect.DeepEqual(spans[0]["id"], spans[4]["id"]) {
		t.Error("the report and acknowledgment share a request ID")
	}
	for _, i := range []int{0, 4} {
		requestID, _ := spans[i]["id"].(string)
		if requestID == "" || spans[i+1]["model_request_start_id"] != requestID {
			t.Errorf("unlinked model request at span %d: %v / %v", i, spans[i], spans[i+1])
		}
	}
	checkUsage("report", spans[1]["model_usage"], 57, 43, 17147, 107)
	checkUsage("grade", spans[3]["usage"], 22, 432, 9960, 5193)
	checkUsage("acknowledgment", spans[5]["model_usage"], 10, 140, 17254, 136)

	start, end := spans[2], spans[3]
	wantExactKeys(t, start, "type", "id", "processed_at", "outcome_id", "iteration")
	wantExactKeys(t, end, "type", "id", "processed_at", "outcome_id", "iteration", "outcome_evaluation_start_id", "explanation", "result", "usage")
	startID, _ := start["id"].(string)
	endID, _ := end["id"].(string)
	if startID == "" || endID == "" || startID == endID || start["outcome_id"] != id || start["iteration"] != 0.0 ||
		end["outcome_evaluation_start_id"] != startID || stamp(t, start["processed_at"]).IsZero() || stamp(t, end["processed_at"]).IsZero() {
		t.Fatalf("unlinked evaluation spans: %v / %v", start, end)
	}
	for _, key := range []string{"outcome_id", "iteration", "result", "explanation"} {
		if !reflect.DeepEqual(end[key], entry[key]) {
			t.Errorf("end %s = %v, want %v", key, end[key], entry[key])
		}
	}
}

func TestInterruptSettlesOutcomeAndAllowsChaining(t *testing.T) {
	s := newTestServer(t)
	sid := eventsFixture(t, s)
	first := sendEvents(t, s, sid, defineOutcome("first", nil))[0]

	// The interrupt marks the active outcome interrupted — "even if
	// evaluation hadn't started yet" — with an empty start id, and the same
	// batch may chain the next outcome (the documented pattern).
	echo := sendEvents(t, s, sid,
		map[string]any{"type": "user.interrupt"},
		defineOutcome("second", nil))
	if len(echo) != 2 {
		t.Fatalf("echoed %d events, want 2", len(echo))
	}

	outs := sessionOutcomes(t, s, sid)
	if len(outs) != 2 {
		t.Fatalf("outcome_evaluations has %d entries, want 2", len(outs))
	}
	if outs[0]["result"] != "interrupted" {
		t.Errorf("first outcome result = %v, want interrupted", outs[0]["result"])
	}
	if outs[0]["completed_at"] == nil {
		t.Errorf("interrupted outcome completed_at is null, want a timestamp")
	}
	if outs[1]["result"] != "pending" {
		t.Errorf("chained outcome result = %v, want pending", outs[1]["result"])
	}

	// The log carries the terminal end event, referencing the outcome with an
	// empty outcome_evaluation_start_id (no evaluation cycle had started).
	status, res := s.do(http.MethodGet,
		"/v1/sessions/"+sid+"/events?types[]=span.outcome_evaluation_end", nil)
	if status != http.StatusOK {
		t.Fatalf("list events: %d %v", status, res)
	}
	ends := listData(t, res)
	if len(ends) != 1 {
		t.Fatalf("span.outcome_evaluation_end events = %d, want 1", len(ends))
	}
	end := ends[0]
	if end["outcome_id"] != first["outcome_id"] {
		t.Errorf("end outcome_id = %v, want %v", end["outcome_id"], first["outcome_id"])
	}
	if end["outcome_evaluation_start_id"] != "" {
		t.Errorf("outcome_evaluation_start_id = %v, want empty string", end["outcome_evaluation_start_id"])
	}
	if end["result"] != "interrupted" {
		t.Errorf("end result = %v, want interrupted", end["result"])
	}
	if _, ok := end["usage"].(map[string]any); !ok {
		t.Errorf("end usage missing: %v", end)
	}
}

func TestInterruptMidGradingReferencesStart(t *testing.T) {
	s := newTestServer(t)
	sid := eventsFixture(t, s)
	echo := sendEvents(t, s, sid, defineOutcome("graded", nil))
	outcomeID := echo[0]["outcome_id"].(string)

	// Put the session mid-grading exactly as the brain's settleEndTurn
	// commits it: the span.outcome_evaluation_start and the entry's flip to
	// evaluating, one transaction.
	log := events.NewLog(s.pool)
	startEv, err := events.NewOutcomeStartEvent(domain.ID(outcomeID), 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := log.AppendWith(context.Background(), domain.ID(sid), []events.NewEvent{startEv},
		events.AppendOptions{
			MutateOutcomes: func(evals []domain.OutcomeEvaluation) ([]domain.OutcomeEvaluation, error) {
				for i := range evals {
					if evals[i].OutcomeID == domain.ID(outcomeID) {
						evals[i].Result = domain.OutcomeResultEvaluating
					}
				}
				return evals, nil
			},
		}); err != nil {
		t.Fatalf("stage mid-grading state: %v", err)
	}

	sendEvents(t, s, sid, map[string]any{"type": "user.interrupt"})

	// The interrupt's terminal end event references the committed start —
	// empty is only for a cycle that never started.
	status, res := s.do(http.MethodGet,
		"/v1/sessions/"+sid+"/events?types[]=span.outcome_evaluation_end", nil)
	if status != http.StatusOK {
		t.Fatalf("list events: %d %v", status, res)
	}
	ends := listData(t, res)
	if len(ends) != 1 {
		t.Fatalf("span.outcome_evaluation_end events = %d, want 1", len(ends))
	}
	if got := ends[0]["outcome_evaluation_start_id"]; got != startEv.ID.String() {
		t.Errorf("outcome_evaluation_start_id = %v, want %s", got, startEv.ID)
	}
	if ends[0]["result"] != "interrupted" {
		t.Errorf("end result = %v, want interrupted", ends[0]["result"])
	}
	outs := sessionOutcomes(t, s, sid)
	if outs[0]["result"] != "interrupted" {
		t.Errorf("entry result = %v, want interrupted", outs[0]["result"])
	}
}

func TestDefineOutcomeFileRubric(t *testing.T) {
	s := newTestServer(t)
	sid := eventsFixture(t, s)

	up := s.uploadFile(t, "rubric.md", nil, "# DCF Rubric\n- five years")
	fileID := up["id"].(string)

	echo := sendEvents(t, s, sid, defineOutcome("Build it", map[string]any{
		"rubric": map[string]any{"type": "file", "file_id": fileID},
	}))
	outcomeID := echo[0]["outcome_id"].(string)

	// The rubric bytes are snapshotted to the outcome-owned key at
	// acceptance: deleting the source file cannot break replay or grading.
	rc, _, err := s.blobs.Get(context.Background(), events.RubricSnapshotKey(domain.ID(outcomeID)))
	if err != nil {
		t.Fatalf("rubric snapshot missing: %v", err)
	}
	snap, _ := io.ReadAll(rc)
	rc.Close()
	if string(snap) != "# DCF Rubric\n- five years" {
		t.Errorf("snapshot = %q, want the uploaded rubric bytes", snap)
	}
}

func TestDefineOutcomeFileRubricRejections(t *testing.T) {
	s := newTestServer(t)
	sid := eventsFixture(t, s)

	// Missing file.
	status, res := s.do(http.MethodPost, "/v1/sessions/"+sid+"/events",
		map[string]any{"events": []any{defineOutcome("d", map[string]any{
			"rubric": map[string]any{"type": "file", "file_id": "file_0123456789abcdefghjkmnpq"},
		})}})
	wantErr(t, status, res, http.StatusBadRequest, "invalid_request_error")

	// Oversized rubric file (past the 256 KiB cap).
	up := s.uploadFile(t, "big.md", nil, strings.Repeat("x", 256*1024+1))
	status, res = s.do(http.MethodPost, "/v1/sessions/"+sid+"/events",
		map[string]any{"events": []any{defineOutcome("d", map[string]any{
			"rubric": map[string]any{"type": "file", "file_id": up["id"].(string)},
		})}})
	wantErr(t, status, res, http.StatusBadRequest, "invalid_request_error")

	// Exactly at the byte cap is accepted.
	atCap := s.uploadFile(t, "cap.md", nil, strings.Repeat("x", 256*1024))
	sendEvents(t, s, sid, defineOutcome("d", map[string]any{
		"rubric": map[string]any{"type": "file", "file_id": atCap["id"].(string)},
	}))

	// An expired file is not a rubric source: the snapshot taken at acceptance
	// would copy bytes the content route already refuses to serve (#655). The
	// rubric lane would otherwise be the one way left to read them, since the
	// file can be neither downloaded nor mounted.
	expired := s.uploadFile(t, "stale.md", nil, "rubric text")
	expire(t, s, expired["id"].(string))
	status, res = s.do(http.MethodPost, "/v1/sessions/"+sid+"/events",
		map[string]any{"events": []any{defineOutcome("d", map[string]any{
			"rubric": map[string]any{"type": "file", "file_id": expired["id"].(string)},
		})}})
	wantErr(t, status, res, http.StatusBadRequest, "invalid_request_error")
}

// A create's and a send's define_outcomes are parsed once and checked in one
// fixed order, each refusal answering ahead of the next. On a create the
// resources answer first, then the initial events' shapes, then the outcome
// checks, the rubric file's existence before its size; a second
// define_outcome is refused as the body is read, ahead of all of them. On a
// send the batch's count answers first, then a live stored outcome, then the
// rubric file. A payload that does not parse cannot be posted, the normalizer
// writing every payload it admits; events'
// TestDefineOutcomesRefusesAPayloadThatDoesNotParse holds how it is refused.
func TestDefineOutcomeRefusalsKeepTheirOrder(t *testing.T) {
	s := newTestServer(t)
	agentID, envID := fixture(t, s)
	const missing = "file_0123456789abcdefghjkmnpq"
	big := s.uploadFile(t, "big.md", nil, strings.Repeat("x", 256*1024+1))["id"].(string)
	rubric := func(fileID string) map[string]any {
		return map[string]any{"rubric": map[string]any{"type": "file", "file_id": fileID}}
	}
	create := func(resources, initial []any) (int, map[string]any) {
		body := map[string]any{"agent": agentID, "environment_id": envID, "initial_events": initial}
		if resources != nil {
			body["resources"] = resources
		}
		return s.do(http.MethodPost, "/v1/sessions", body)
	}
	mountMissing := []any{map[string]any{"type": "file", "file_id": missing}}
	notFound := "One or more files not found. Check that each `file_id` exists and is accessible: " + missing
	noRubric := map[string]any{"type": "user.define_outcome", "description": "d"}

	status, res := create(mountMissing, []any{noRubric})
	wantErrMsg(t, status, res, http.StatusNotFound, "not_found_error", notFound)
	status, res = create(mountMissing, []any{defineOutcome("a", rubric(missing))})
	wantErrMsg(t, status, res, http.StatusNotFound, "not_found_error", notFound)
	status, res = create(mountMissing, []any{defineOutcome("a", rubric(missing)), defineOutcome("b", nil)})
	wantErrMsg(t, status, res, http.StatusBadRequest, "invalid_request_error",
		"initial_events supports at most one user.define_outcome event")
	status, res = create(nil, []any{noRubric})
	wantErrMsg(t, status, res, http.StatusBadRequest, "invalid_request_error",
		"initial_events: events[0]: rubric is required")
	status, res = create(nil, []any{defineOutcome("a", rubric(missing))})
	wantErrMsg(t, status, res, http.StatusBadRequest, "invalid_request_error",
		"initial_events: rubric file "+missing+" not found")
	status, res = create(nil, []any{defineOutcome("a", rubric(big))})
	wantErrMsg(t, status, res, http.StatusBadRequest, "invalid_request_error",
		"initial_events: rubric file "+big+" is 262145 bytes; the rubric cap is 262144 bytes")

	send := func(sid string, evs ...any) (int, map[string]any) {
		return s.do(http.MethodPost, "/v1/sessions/"+sid+"/events", map[string]any{"events": evs})
	}
	const oneAtATime = "only one outcome is supported at a time: send the next user.define_outcome " +
		"after the previous outcome's terminal span.outcome_evaluation_end"
	live := eventsFixture(t, s)
	first := sendEvents(t, s, live, defineOutcome("first", nil))[0]["outcome_id"].(string)
	status, res = send(live, defineOutcome("a", rubric(missing)), defineOutcome("b", rubric(missing)))
	wantErrMsg(t, status, res, http.StatusBadRequest, "invalid_request_error", oneAtATime)
	status, res = send(live, defineOutcome("second", rubric(missing)))
	wantErrMsg(t, status, res, http.StatusBadRequest, "invalid_request_error",
		"only one outcome is supported at a time: outcome "+first+" is still pending")
	status, res = send(eventsFixture(t, s), defineOutcome("a", rubric(missing)))
	wantErrMsg(t, status, res, http.StatusBadRequest, "invalid_request_error", "rubric file "+missing+" not found")
}

// --- initial_events on POST /v1/sessions (absorbing #161) ---

func TestCreateSessionInitialEvents(t *testing.T) {
	s := newTestServer(t)
	agentID, envID := fixture(t, s)

	res := createSession(t, s, map[string]any{
		"agent": agentID, "environment_id": envID,
		"initial_events": []any{
			userMessage("context first"),
			defineOutcome("Build a DCF model", map[string]any{"max_iterations": 5}),
		},
	})
	sid := res["id"].(string)

	// Born running with the turn already queued.
	if res["status"] != "running" {
		t.Errorf("created status = %v, want running", res["status"])
	}
	var queued int
	if err := s.pool.QueryRow(context.Background(),
		`SELECT count(*) FROM work_items WHERE session_id = $1 AND kind = 'model_turn'`, sid).Scan(&queued); err != nil {
		t.Fatalf("count work items: %v", err)
	}
	if queued != 1 {
		t.Errorf("model_turn work items = %d, want 1", queued)
	}
	// The create response already carries the pending outcome entry.
	outs, _ := res["outcome_evaluations"].([]any)
	if len(outs) != 1 {
		t.Fatalf("create response outcome_evaluations = %v, want one entry", res["outcome_evaluations"])
	}
	entry := outs[0].(map[string]any)
	if entry["result"] != "pending" {
		t.Errorf("entry result = %v, want pending", entry["result"])
	}

	// The log holds the born-into status, then the initial events in order:
	// the first turn consumes them, so they follow its running pair, as a
	// recorded deployment run's initial message does (#793).
	status, list := s.do(http.MethodGet, "/v1/sessions/"+sid+"/events", nil)
	if status != http.StatusOK {
		t.Fatalf("list events: %d", status)
	}
	evs := listData(t, list)
	if len(evs) != 4 {
		t.Fatalf("log has %d events, want 4 (status_running, thread_status_running, message, define_outcome)", len(evs))
	}
	for i, wantType := range []string{"session.status_running", "session.thread_status_running", "user.message", "user.define_outcome"} {
		if evs[i]["type"] != wantType {
			t.Errorf("log[%d].type = %v, want %s", i, evs[i]["type"], wantType)
		}
	}
	if evs[3]["max_iterations"] != float64(5) {
		t.Errorf("define_outcome max_iterations = %v, want 5", evs[3]["max_iterations"])
	}
}

func TestCreateSessionInitialEventsRejections(t *testing.T) {
	s := newTestServer(t)
	agentID, envID := fixture(t, s)
	base := map[string]any{"agent": agentID, "environment_id": envID}
	create := func(initial []any) (int, map[string]any) {
		body := map[string]any{"initial_events": initial}
		for k, v := range base {
			body[k] = v
		}
		return s.do(http.MethodPost, "/v1/sessions", body)
	}

	// Only the two documented types are accepted; another is refused in the
	// reference's words (2026-09-02 batch2
	// `sessI.create.initial_events.interrupt-rejected`, #540), at its index.
	status, res := create([]any{map[string]any{"type": "user.interrupt"}})
	wantErrMsg(t, status, res, http.StatusBadRequest, "invalid_request_error",
		`Failed to parse request: initial_events[0].type: "user.interrupt" is not a valid value`)
	status, res = create([]any{userMessage("m"), map[string]any{"type": "system.message",
		"content": []any{map[string]any{"type": "text", "text": "s"}}}})
	wantErrMsg(t, status, res, http.StatusBadRequest, "invalid_request_error",
		`Failed to parse request: initial_events[1].type: "system.message" is not a valid value`)

	// More than one define_outcome.
	status, res = create([]any{defineOutcome("a", nil), defineOutcome("b", nil)})
	wantErr(t, status, res, http.StatusBadRequest, "invalid_request_error")

	// A define_outcome without a rubric.
	status, res = create([]any{map[string]any{"type": "user.define_outcome", "description": "d"}})
	wantErr(t, status, res, http.StatusBadRequest, "invalid_request_error")

	// More than 50 events.
	many := make([]any, 51)
	for i := range many {
		many[i] = userMessage("m")
	}
	status, res = create(many)
	wantErr(t, status, res, http.StatusBadRequest, "invalid_request_error")

	// More than 100 file-sourced document blocks across the list.
	blocks := make([]any, 101)
	for i := range blocks {
		blocks[i] = map[string]any{"type": "document",
			"source": map[string]any{"type": "file", "file_id": "file_0123456789abcdefghjkmnpq"}}
	}
	status, res = create([]any{map[string]any{"type": "user.message", "content": blocks}})
	wantErr(t, status, res, http.StatusBadRequest, "invalid_request_error")

	// An empty list creates an ordinary idle session with no events.
	status, res = create([]any{})
	if status != http.StatusOK || res["status"] != "idle" {
		t.Fatalf("empty initial_events: status %d session status %v, want 200/idle", status, res["status"])
	}

	// The SDK content union's plain-string form is accepted and echoed.
	status, res = create([]any{map[string]any{"type": "user.message", "content": "plain string"}})
	if status != http.StatusOK || res["status"] != "running" {
		t.Fatalf("string-content initial event: status %d session %v, want 200/running", status, res["status"])
	}
}

// Archiving a session parked on a custom-tool wait while it pursues an outcome
// ends the outcome with the turn: the archive closes the outstanding call as an
// interrupt would, and writes the outcome's span.outcome_evaluation_end with
// result interrupted — so the projection must say interrupted too, not leave
// GET reporting an outcome still live on a session that can no longer work.
func TestArchivingASessionParkedMidOutcomeInterruptsTheOutcome(t *testing.T) {
	s := newTestServer(t)
	a := createAgent(t, s, map[string]any{"name": "outcome-custom", "model": "claude-opus-4-8", "tools": []any{customTool("decide")}})
	e := createEnvironment(t, s, map[string]any{"name": "outcome-env", "config": map[string]any{"type": "self_hosted"}})
	sid := createSession(t, s, map[string]any{"agent": a["id"], "environment_id": e["id"]})["id"].(string)
	sendEvents(t, s, sid, defineOutcome("decide something", nil))
	if found, err := newScriptedBrain(t, s.pool, []provider.Chunk{
		{Kind: provider.KindToolUse, ToolUse: &provider.ToolUse{ID: "toolu_decide", Name: "decide", Input: json.RawMessage(`{}`)}},
		{Kind: provider.KindDone, StopReason: "tool_use", Usage: &domain.ModelUsage{InputTokens: 1, OutputTokens: 1}},
	}).RunOnce(context.Background()); err != nil || !found {
		t.Fatalf("brain: found=%v err=%v", found, err)
	}
	if got := s.sessionStatus(sid); got != "idle" {
		t.Fatalf("session = %q, want idle on the custom-tool wait", got)
	}

	if status, res := s.do(http.MethodPost, "/v1/sessions/"+sid+"/archive", nil); status != http.StatusOK {
		t.Fatalf("archive: %d %v", status, res)
	}

	end := lastEventOfType(t, s, sid, "span.outcome_evaluation_end")
	if end["result"] != "interrupted" {
		t.Fatalf("outcome end = %v, want interrupted", end)
	}
	outs := sessionOutcomes(t, s, sid)
	if len(outs) != 1 || outs[0]["result"] != "interrupted" || outs[0]["completed_at"] == nil {
		t.Errorf("outcome_evaluations = %v, want the one entry interrupted, with its completed_at", outs)
	}
}

// Archiving ends a live outcome whatever the primary is parked on, not only
// when the archive has a call of the primary's to settle. Here the primary is a
// coordinator parked by wait_for_agents (idle, end_turn) on a child that is
// itself parked on a confirmation: the archive ends the child, and the outcome
// the coordinator was pursuing ends with the session.
func TestArchivingACoordinatorWaitingOnAGatedChildInterruptsTheOutcome(t *testing.T) {
	s := newTestServer(t)
	sid := eventsFixture(t, s)
	sendEvents(t, s, sid, defineOutcome("coordinate something", nil))
	setThread(t, s, domain.PrimaryThreadID(domain.ID(sid)).String(), "idle", `{"type":"end_turn"}`)
	child := gatedChild(t, s, sid)
	idleSession(t, s, sid)

	archiveEndsTheOutcome(t, s, sid)
	if got := s.threadStatus(t, child); got != "terminated" {
		t.Errorf("child = %q, want terminated by the archive", got)
	}
}

// A session idle on retries_exhausted has no call outstanding, yet its outcome
// is still live until something ends it; archiving is that something.
func TestArchivingASessionIdleOnRetriesExhaustedInterruptsTheOutcome(t *testing.T) {
	s := newTestServer(t)
	sid := eventsFixture(t, s)
	sendEvents(t, s, sid, defineOutcome("try something", nil))
	setThread(t, s, domain.PrimaryThreadID(domain.ID(sid)).String(), "idle", `{"type":"retries_exhausted"}`)
	idleSession(t, s, sid)

	archiveEndsTheOutcome(t, s, sid)
}

// The primary parked on a confirmation mid-outcome: the archive closes the
// gated call as an interrupt would, and the outcome ends with it.
func TestArchivingASessionParkedOnAConfirmationMidOutcomeInterruptsTheOutcome(t *testing.T) {
	s := newTestServer(t)
	sid := eventsFixture(t, s)
	sendEvents(t, s, sid, defineOutcome("ask first", nil))
	askID := appendOn(t, s, sid, "", false, domain.EventAgentToolUse, askBashCall)
	setThread(t, s, domain.PrimaryThreadID(domain.ID(sid)).String(), "idle",
		`{"type":"requires_action","event_ids":["`+askID+`"]}`)
	idleSession(t, s, sid)

	archiveEndsTheOutcome(t, s, sid)
	if got := lastEventOfType(t, s, sid, "agent.tool_result")["tool_use_id"]; got != askID {
		t.Errorf("last result answers %v, want the gated call %s closed by the archive", got, askID)
	}
}

// idleSession moves the session column to idle under whatever threads the
// caller parked idle — the fold the platform's own transitions would leave.
func idleSession(t *testing.T, s *tserver, sid string) {
	t.Helper()
	if _, err := s.pool.Exec(context.Background(), `UPDATE sessions SET status = 'idle' WHERE id = $1`, sid); err != nil {
		t.Fatal(err)
	}
}

// archiveEndsTheOutcome archives the session and requires its one outcome
// ended as an interrupt ends it: a span.outcome_evaluation_end with result
// interrupted on the log, and the projection GET reads flipped to match.
func archiveEndsTheOutcome(t *testing.T, s *tserver, sid string) {
	t.Helper()
	if status, res := s.do(http.MethodPost, "/v1/sessions/"+sid+"/archive", nil); status != http.StatusOK {
		t.Fatalf("archive: %d %v", status, res)
	}
	end := lastEventOfType(t, s, sid, "span.outcome_evaluation_end")
	if end["result"] != "interrupted" {
		t.Fatalf("outcome end = %v, want interrupted", end)
	}
	outs := sessionOutcomes(t, s, sid)
	if len(outs) != 1 || outs[0]["result"] != "interrupted" || outs[0]["completed_at"] == nil {
		t.Errorf("outcome_evaluations = %v, want the one entry interrupted, with its completed_at", outs)
	}
}
