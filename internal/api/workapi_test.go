package api_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel/trace"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/queue"
)

// selfHostedWorker provisions a self-hosted environment with a session and a
// live worker (Bearer) key, returning the environment id, the session id, and
// the key value the worker authenticates with. name labels the key; the secret
// itself is the platform's to generate, so callers take it from here rather than
// choosing one.
func selfHostedWorker(t *testing.T, s *tserver, name string) (envID, sessionID, key string) {
	t.Helper()
	agent := createAgent(t, s, map[string]any{"name": "w", "model": "claude-opus-4-8"})
	env := createEnvironment(t, s, map[string]any{"name": "wh", "config": map[string]any{"type": "self_hosted"}})
	envID = env["id"].(string)
	sess := createSession(t, s, map[string]any{"agent": agent["id"], "environment_id": envID})
	sessionID = sess["id"].(string)
	return envID, sessionID, issueKey(t, s.pool, envID, name)
}

func (s *tserver) poll(t *testing.T, envID string, headers map[string]string) (*http.Response, string) {
	t.Helper()
	return s.pollQuery(t, envID, "", headers)
}

// pollQuery polls with an explicit query string (e.g. "?block_ms=999").
func (s *tserver) pollQuery(t *testing.T, envID, query string, headers map[string]string) (*http.Response, string) {
	t.Helper()
	res := s.doRaw(http.MethodGet, "/v1/environments/"+envID+"/work/poll"+query, nil, headers)
	raw, _ := io.ReadAll(res.Body)
	res.Body.Close()
	return res, string(raw)
}

// TestWorkPollRequiresEnvironmentKey checks that poll requires a Bearer
// environment key bound to the requested environment.
func TestWorkPollRequiresEnvironmentKey(t *testing.T) {
	s := newTestServer(t)
	envID, _, key := selfHostedWorker(t, s, "ek-worker-1")
	otherEnv, _, _ := selfHostedWorker(t, s, "ek-worker-2")

	cases := map[string]struct {
		env     string
		headers map[string]string
	}{
		"missing Authorization": {envID, map[string]string{}},
		"management key only":   {envID, map[string]string{"x-api-key": testKey}},
		"invalid bearer":        {envID, map[string]string{"Authorization": "Bearer nope"}},
		"empty bearer":          {envID, map[string]string{"Authorization": "Bearer "}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			res, raw := s.poll(t, tc.env, tc.headers)
			var body map[string]any
			_ = json.Unmarshal([]byte(raw), &body)
			wantErr(t, res.StatusCode, body, http.StatusUnauthorized, "authentication_error")
			if res.Header.Get("request-id") == "" {
				t.Error("work-API error responses must carry a request-id header")
			}
		})
	}

	// A key that authenticates but names another environment is a scope failure,
	// not an authentication failure: the reference answers 403 permission_error
	// "Token not authorized for this environment" (recorded 2026-09-02, #78 — and
	// an unknown environment id answers the same way, not 404).
	t.Run("key for other env", func(t *testing.T) {
		// The message is the reference's own, so it is pinned verbatim rather
		// than left to wantErr's status-and-type check: an unknown environment
		// id must be indistinguishable from a real one the key does not cover,
		// which only a message comparison can hold.
		for _, env := range []string{otherEnv, "env_01UnknownEnvIdXXXXXXXXXXXX"} {
			res, raw := s.poll(t, env, map[string]string{"Authorization": "Bearer " + key})
			var body map[string]any
			_ = json.Unmarshal([]byte(raw), &body)
			wantErr(t, res.StatusCode, body, http.StatusForbidden, "permission_error")
			inner, _ := body["error"].(map[string]any)
			if msg, _ := inner["message"].(string); msg != "Token not authorized for this environment" {
				t.Errorf("%s: message = %q, want the reference's recorded wording", env, msg)
			}
			if res.Header.Get("request-id") == "" {
				t.Error("work-API error responses must carry a request-id header")
			}
		}
	})
}

// TestWorkPollEmptyQueueReturnsNull pins the empty-poll shape: an authenticated
// poll of an idle queue is 200 with a null body, which the reference client
// reads as "no work" and spaces with its own jitter sleep.
func TestWorkPollEmptyQueueReturnsNull(t *testing.T) {
	s := newTestServer(t)
	envID, _, key := selfHostedWorker(t, s, "ek-empty")

	res, raw := s.poll(t, envID, map[string]string{"Authorization": "Bearer " + key})
	if res.StatusCode != http.StatusOK {
		t.Fatalf("empty poll status = %d, want 200 (body %q)", res.StatusCode, raw)
	}
	if strings.TrimSpace(raw) != "null" {
		t.Fatalf("empty poll body = %q, want null", raw)
	}
}

// workKeys is the recorded work object's key set: the typed BetaSelfHostedWork's
// 13 and `actor`, which every recorded body carries as null and the schema
// lacks (#680).
var workKeys = []string{
	"id", "acknowledged_at", "actor", "created_at", "data", "environment_id",
	"latest_heartbeat_at", "metadata", "secret", "started_at", "state",
	"stop_requested_at", "stopped_at", "type"}

// wantWorkKeys asserts a work object carries exactly workKeys, `actor` null.
func wantWorkKeys(t *testing.T, body map[string]any) {
	t.Helper()
	wantFields(t, body, workKeys...)
	if len(body) != len(workKeys) {
		t.Errorf("work object has %d keys, want the recorded %d: %v", len(body), len(workKeys), body)
	}
	if v := body["actor"]; v != nil {
		t.Errorf("actor = %v, want null", v)
	}
}

// TestWorkPollReturnsWireShape pins the BetaSelfHostedWork response: a queued
// tool_exec item is handed out with every required field present, its data a
// reference to the session the worker attaches to, and its state still queued
// (ack, not poll, transitions it).
func TestWorkPollReturnsWireShape(t *testing.T) {
	s := newTestServer(t)
	envID, sessionID, key := selfHostedWorker(t, s, "ek-shape")

	q := queue.New(s.pool)
	if _, err := q.Enqueue(context.Background(), s.pool, domain.ID(envID), domain.ID(sessionID), queue.ToolExec); err != nil {
		t.Fatalf("enqueue tool_exec: %v", err)
	}

	res, raw := s.poll(t, envID, map[string]string{"Authorization": "Bearer " + key})
	if res.StatusCode != http.StatusOK {
		t.Fatalf("poll status = %d, want 200", res.StatusCode)
	}
	var body map[string]any
	if err := json.Unmarshal([]byte(raw), &body); err != nil {
		t.Fatalf("decode work: %v", err)
	}
	wantWorkKeys(t, body)

	if id, _ := body["id"].(string); !domain.ID(id).HasPrefix("work") {
		t.Errorf("work id = %v, want work_-prefixed", body["id"])
	}
	if body["environment_id"] != envID {
		t.Errorf("environment_id = %v, want %s", body["environment_id"], envID)
	}
	if body["type"] != "work" {
		t.Errorf("type = %v, want work", body["type"])
	}
	if body["state"] != "queued" {
		t.Errorf("state = %v, want queued (ack transitions it)", body["state"])
	}
	// This session has no memory stores. TestPollMintsASessionsTokenForAStoreSession
	// covers both poll responses.
	if body["secret"] != nil {
		t.Error("expected a null secret for a session without stores")
	}
	// A still-queued item has reached none of the lifecycle timestamps — except
	// started_at, which the reference stamps at enqueue and renders on a queued
	// item (#542).
	for _, k := range []string{"acknowledged_at", "stop_requested_at", "stopped_at", "latest_heartbeat_at"} {
		if body[k] != nil {
			t.Errorf("%s = %v, want null for a queued item", k, body[k])
		}
	}
	started, _ := body["started_at"].(string)
	created, _ := body["created_at"].(string)
	if s, err := time.Parse(time.RFC3339Nano, started); err != nil {
		t.Errorf("started_at = %v, want a timestamp on a queued item", body["started_at"])
	} else if c, err := time.Parse(time.RFC3339Nano, created); err != nil || s.Before(c) {
		t.Errorf("started_at %s precedes created_at %s", started, created)
	}
	wantWorkSession(t, body["data"], sessionID)
}

func wantWorkSession(t *testing.T, payload any, sessionID string) {
	t.Helper()
	data, ok := payload.(map[string]any)
	if !ok {
		t.Fatal("data missing or not an object")
	}
	wantExactFields(t, data, "type", "id")
	if data["id"] != sessionID {
		t.Errorf("data.id = %v, want the session id %s", data["id"], sessionID)
	}
	if data["type"] != "session" {
		t.Errorf("data.type = %v, want session", data["type"])
	}
}

// TestWorkPollEmitsTraceContextHeader pins the enqueue→poll→worker tracing leg:
// an item enqueued under an active span is handed out with that span's W3C trace
// context in the response headers, so the worker can parent its tool-execution
// spans on the enqueuing turn. The wire body stays clean — the trace context
// rides a header and never leaks into the client-facing metadata namespace.
func TestWorkPollEmitsTraceContextHeader(t *testing.T) {
	s := newTestServer(t)
	envID, sessionID, key := selfHostedWorker(t, s, "ek-trace")

	sc := trace.NewSpanContext(trace.SpanContextConfig{
		TraceID:    trace.TraceID{0x0a, 0x0b, 0x0c, 0x0d, 0x0e, 0x0f, 0x10, 0x11, 0x12, 0x13, 0x14, 0x15, 0x16, 0x17, 0x18, 0x19},
		SpanID:     trace.SpanID{0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08},
		TraceFlags: trace.FlagsSampled,
	})
	ctx := trace.ContextWithSpanContext(context.Background(), sc)
	q := queue.New(s.pool)
	if _, err := q.Enqueue(ctx, s.pool, domain.ID(envID), domain.ID(sessionID), queue.ToolExec); err != nil {
		t.Fatalf("enqueue under span: %v", err)
	}

	res, raw := s.poll(t, envID, map[string]string{"Authorization": "Bearer " + key})
	if res.StatusCode != http.StatusOK {
		t.Fatalf("poll status = %d, want 200 (body %q)", res.StatusCode, raw)
	}
	want := fmt.Sprintf("00-%s-%s-01", sc.TraceID(), sc.SpanID())
	if got := res.Header.Get("traceparent"); got != want {
		t.Errorf("poll response traceparent = %q, want %q", got, want)
	}
	// The trace context must not surface in the wire body: neither a leaked
	// trace_context field nor a polluted metadata namespace.
	var body map[string]any
	if err := json.Unmarshal([]byte(raw), &body); err != nil {
		t.Fatalf("decode work: %v (body %q)", err, raw)
	}
	if _, ok := body["trace_context"]; ok {
		t.Error("trace_context leaked into the wire work body")
	}
	if meta, _ := body["metadata"].(map[string]any); len(meta) != 0 {
		t.Errorf("metadata = %v, want empty (trace context must not pollute it)", meta)
	}
}

// POST matches the developer metadata update. PUT has no handler and
// reaches the method refusal only with worker authentication.
func TestWorkPollRejectsWrongMethodAndPath(t *testing.T) {
	s := newTestServer(t)
	envID, _, key := selfHostedWorker(t, s, "ek-route")
	auth := map[string]string{"Authorization": "Bearer " + key}
	call := func(method, path string, body any) (int, map[string]any) {
		t.Helper()
		res := s.doRaw(method, path, body, auth)
		raw, _ := io.ReadAll(res.Body)
		res.Body.Close()
		var obj map[string]any
		_ = json.Unmarshal(raw, &obj)
		return res.StatusCode, obj
	}
	work := "/v1/environments/" + envID + "/work/"

	// The 405 in the reference's words (#540): 2026-09-12 batch1 idx 60
	// `rec91.work.poll.put`.
	status, body := call(http.MethodPut, work+"poll", nil)
	wantErrMsg(t, status, body, http.StatusMethodNotAllowed, "invalid_request_error", "Method Not Allowed")

	status, body = s.do(http.MethodPut, work+"poll", nil)
	wantErr(t, status, body, http.StatusUnauthorized, "authentication_error")

	for _, patch := range []any{map[string]any{}, map[string]any{"metadata": map[string]string{"key": "value"}}} {
		status, body = call(http.MethodPost, work+"poll", patch)
		wantErrMsg(t, status, body, http.StatusForbidden, "permission_error", recordedWorkScopeRefusal)
	}

	status, body = call(http.MethodGet, work+"work_"+strings.Repeat("0", 24)+"/bogus", nil)
	wantErr(t, status, body, http.StatusNotFound, "not_found_error")

	// POST .../work/poll with a valid metadata body refuses "poll" as a work
	// id, as the reference does (2026-09-12 batch1 idx 59
	// `rec91.work.poll.post-metadata`, #841).
	status, body = s.do(http.MethodPost, work+"poll", map[string]any{"metadata": map[string]any{"probe": "rec91"}})
	wantErrMsg(t, status, body, http.StatusBadRequest, "invalid_request_error",
		`Invalid work ID format: expected session_*, cse_*, or work_* prefix, got "poll".`)

	// POST .../work/poll with an empty body is a 400 for the body, not the id:
	// validation runs first. Worded as the reference words it (2026-09-12
	// batch1 idx 58 `rec91.work.poll.post-empty-retry`).
	status, body = s.do(http.MethodPost, work+"poll", nil)
	wantErrMsg(t, status, body, http.StatusBadRequest, "invalid_request_error", "metadata: Field required")
}

// Every {work_id} route refuses an id carrying none of the prefixes the
// reference accepts with its recorded sentence, recorded on the update alone
// (inferred on other routes, docs/DIVERGENCES.md, #841). The accepted
// prefixes are the sentence's three and sesn_, the reference's own work ids,
// and an id carrying one answers the 404 an unknown item gets — reached two
// ways, since this platform mints only work_ ids: a work_, sesn_ or session_
// id in its alphabet is looked up and missed, while a cse_ id and a
// reference-format sesn_ one fail domain.Valid and are refused without a
// lookup.
func TestWorkIDFormatIsAnsweredAsTheReferenceAnswersIt(t *testing.T) {
	s := newTestServer(t)
	envID, sid, key := selfHostedWorker(t, s, "ek-workid")
	work := "/v1/environments/" + envID + "/work/"
	routes := func(id string) map[string]struct {
		method, path string
		body         any
	} {
		return map[string]struct {
			method, path string
			body         any
		}{
			"get":         {http.MethodGet, work + id, nil},
			"update":      {http.MethodPost, work + id, map[string]any{"metadata": map[string]any{"a": "1"}}},
			"ack":         {http.MethodPost, work + id + "/ack", nil},
			"tool-start":  {http.MethodPost, work + id + "/tool-start", nil},
			"stop-status": {http.MethodGet, work + id + "/stop-status?session_id=" + sid, nil},
			"heartbeat":   {http.MethodPost, work + id + "/heartbeat?expected_last_heartbeat=NO_HEARTBEAT", nil},
			"stop":        {http.MethodPost, work + id + "/stop", nil},
		}
	}
	for _, id := range []string{"bogus", "vlt_" + strings.Repeat("0", 24), "Work_" + strings.Repeat("0", 24)} {
		for name, tc := range routes(id) {
			auth := asBearer(key)
			if tc.path == work+id {
				auth = map[string]string{"x-api-key": s.managementKey()}
			}
			res, body, raw := s.workReqAs(t, tc.method, tc.path, auth, tc.body)
			if res.StatusCode != http.StatusBadRequest {
				t.Errorf("%s %s: status %d, want 400 (%s)", name, id, res.StatusCode, raw)
				continue
			}
			wantErrMsg(t, res.StatusCode, body, http.StatusBadRequest, "invalid_request_error",
				`Invalid work ID format: expected session_*, cse_*, or work_* prefix, got "`+id+`".`)
		}
	}
	for _, id := range []string{
		"work_" + strings.Repeat("0", 24), "sesn_01TGr5xKiwgZXyte66gofce6",
		"session_" + strings.Repeat("0", 24), "cse_" + strings.Repeat("0", 24),
	} {
		for name, tc := range routes(id) {
			auth := asBearer(key)
			if tc.path == work+id {
				auth = map[string]string{"x-api-key": s.managementKey()}
			}
			res, body, raw := s.workReqAs(t, tc.method, tc.path, auth, tc.body)
			if res.StatusCode != http.StatusNotFound {
				t.Errorf("%s %s: status %d, want 404 (%s)", name, id, res.StatusCode, raw)
				continue
			}
			wantErrMsg(t, res.StatusCode, body, http.StatusNotFound, "not_found_error", "work item not found")
		}
	}
}

// TestWorkUpdateMetadata pins the metadata patch endpoint (POST .../work/{work_id}):
// a string value upserts, an explicit null deletes, the response is the updated
// BetaSelfHostedWork, and the endpoint is scoped, authed, and validated like the
// rest of the work API.
func TestWorkUpdateMetadata(t *testing.T) {
	s := newTestServer(t)
	envID, sessionID, key := selfHostedWorker(t, s, "ek-meta")
	workID := s.enqueueAndPoll(t, envID, sessionID, key)
	path := "/v1/environments/" + envID + "/work/" + workID

	// Upsert two keys; the response is the updated work object with the metadata.
	res, body, raw := s.managedWorkReq(t, http.MethodPost, path, map[string]any{
		"metadata": map[string]any{"a": "1", "b": "2"},
	})
	if res.StatusCode != http.StatusOK {
		t.Fatalf("update status = %d, want 200 (body %q)", res.StatusCode, raw)
	}
	// Ours, not recorded: the recordings hold this route only as 403s, so the
	// recorded keys here follow from the work item renderer.
	wantWorkKeys(t, body)
	if body["type"] != "work" || body["id"] != workID {
		t.Errorf("update returned %v, want the work object", body)
	}
	md, _ := body["metadata"].(map[string]any)
	if md["a"] != "1" || md["b"] != "2" {
		t.Errorf("metadata after upsert = %v, want a=1 b=2", md)
	}

	// A mixed patch: upsert a, delete b (explicit null), add c.
	_, body, _ = s.managedWorkReq(t, http.MethodPost, path, map[string]any{
		"metadata": map[string]any{"a": "9", "b": nil, "c": "3"},
	})
	md, _ = body["metadata"].(map[string]any)
	if len(md) != 2 || md["a"] != "9" || md["c"] != "3" {
		t.Errorf("metadata after mixed patch = %v, want a=9 c=3 (b deleted)", md)
	}

	// An empty-string value is a LITERAL upsert, NOT a delete — the work rule is
	// emptyDeletes=false (unlike the environment rule, where "" also deletes). This
	// pins the semantic so a future flip of the flag can't silently start dropping
	// keys whose value is "".
	_, body, _ = s.managedWorkReq(t, http.MethodPost, path, map[string]any{
		"metadata": map[string]any{"c": ""},
	})
	md, _ = body["metadata"].(map[string]any)
	if len(md) != 2 || md["a"] != "9" {
		t.Errorf("metadata after empty-string patch = %v, want a=9 kept", md)
	}
	if v, ok := md["c"]; !ok || v != "" {
		t.Errorf("empty-string value: c = %v (present=%v), want stored as \"\" (literal, not deleted)", v, ok)
	}

	// Validation: a body with no metadata field is 400 (the wire marks it required).
	res, body, _ = s.managedWorkReq(t, http.MethodPost, path, map[string]any{})
	wantErr(t, res.StatusCode, body, http.StatusBadRequest, "invalid_request_error")

	// An unknown top-level field is rejected, matching the reference's strict
	// parameter validation and every other update endpoint here — a typo'd field
	// must not vanish into accepted-but-ignored input.
	res, body, _ = s.managedWorkReq(t, http.MethodPost, path, map[string]any{
		"metadata": map[string]any{"a": "1"}, "metadate": map[string]any{"b": "2"},
	})
	wantErr(t, res.StatusCode, body, http.StatusBadRequest, "invalid_request_error")

	// A non-string, non-null metadata value is 400.
	res, body, _ = s.managedWorkReq(t, http.MethodPost, path, map[string]any{"metadata": map[string]any{"a": 5}})
	wantErr(t, res.StatusCode, body, http.StatusBadRequest, "invalid_request_error")

	// Scoping: an unknown work id is 404.
	res, body, _ = s.managedWorkReq(t, http.MethodPost, "/v1/environments/"+envID+"/work/work_nope", map[string]any{
		"metadata": map[string]any{"a": "1"},
	})
	wantErr(t, res.StatusCode, body, http.StatusNotFound, "not_found_error")

	// A worker cannot patch an item, even with a valid body.
	res, body, _ = s.workReq(t, http.MethodPost, path, key, map[string]any{"metadata": map[string]any{"a": "refused"}})
	wantErr(t, res.StatusCode, body, http.StatusForbidden, "permission_error")
}

// TestWorkPollClampsHugeReclaim pins that an over-large reclaim_older_than_ms is
// clamped rather than overflowing time.Duration into a past reservation: after
// a poll hands out the item, an immediate second poll must still see it reserved
// (null), not re-hand it out. A value past any machine integer is clamped too,
// not refused as unparseable: pydantic's integers have no such bound.
func TestWorkPollClampsHugeReclaim(t *testing.T) {
	for _, huge := range []string{"9223372036854775807", "99999999999999999999999"} {
		t.Run(huge, func(t *testing.T) {
			s := newTestServer(t)
			envID, sessionID, key := selfHostedWorker(t, s, "ek-clamp")
			q := queue.New(s.pool)
			if _, err := q.Enqueue(context.Background(), s.pool, domain.ID(envID), domain.ID(sessionID), queue.ToolExec); err != nil {
				t.Fatalf("enqueue: %v", err)
			}

			auth := map[string]string{"Authorization": "Bearer " + key}
			res, raw := s.pollQuery(t, envID, "?reclaim_older_than_ms="+huge, auth)
			if res.StatusCode != http.StatusOK || !strings.Contains(raw, `"id":"work_`) {
				t.Fatalf("first poll = %d %s, want 200 and the item", res.StatusCode, raw)
			}
			// If the huge value had overflowed into a negative lease, the reservation
			// would already be in the past and this poll would re-hand-out the item.
			res2, raw2 := s.poll(t, envID, auth)
			if res2.StatusCode != http.StatusOK {
				t.Fatalf("second poll status = %d, want 200", res2.StatusCode)
			}
			if strings.TrimSpace(raw2) != "null" {
				t.Fatalf("second poll re-handed-out a reserved item (reclaim overflow not clamped): %q", raw2)
			}
		})
	}
}

// TestWorkPollRefusesAReclaimWindowUnderOne pins reclaim_older_than_ms to the
// reference's validation: a 0 was recorded refused, block_ms beside it valid
// (2026-09-02 batch2 #352 `work.poll.requeued-item`), and a negative fails the
// same bound; an unparseable value takes the validator's other sentence, which
// that recording does not reach. Each refusal comes before the poll is
// recorded or anything is handed out, and an absent or empty value is still
// the default window, which hands the item out.
func TestWorkPollRefusesAReclaimWindowUnderOne(t *testing.T) {
	s := newTestServer(t)
	envID, sessionID, key := selfHostedWorker(t, s, "ek-reclaim")
	auth := map[string]string{"Authorization": "Bearer " + key, "Anthropic-Worker-ID": "rec-worker"}
	if _, err := queue.New(s.pool).Enqueue(context.Background(), s.pool, domain.ID(envID), domain.ID(sessionID), queue.ToolExec); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	for q, want := range map[string]string{
		"?block_ms=900&reclaim_older_than_ms=0":             "reclaim_older_than_ms: Input should be greater than or equal to 1",
		"?reclaim_older_than_ms=-5":                         "reclaim_older_than_ms: Input should be greater than or equal to 1",
		"?reclaim_older_than_ms=-99999999999999999999":      "reclaim_older_than_ms: Input should be greater than or equal to 1",
		"?reclaim_older_than_ms=99999999999999999999999abc": "reclaim_older_than_ms: Input should be a valid integer, unable to parse string as an integer",
		"?reclaim_older_than_ms=99999999999999999999999.5":  "reclaim_older_than_ms: Input should be a valid integer, unable to parse string as an integer",
		"?reclaim_older_than_ms=-99999999999999999999x":     "reclaim_older_than_ms: Input should be a valid integer, unable to parse string as an integer",
		"?reclaim_older_than_ms=soon":                       "reclaim_older_than_ms: Input should be a valid integer, unable to parse string as an integer",
		"?reclaim_older_than_ms=&reclaim_older_than_ms=0":   "reclaim_older_than_ms must be given at most once",
	} {
		res, raw := s.pollQuery(t, envID, q, auth)
		var body map[string]any
		_ = json.Unmarshal([]byte(raw), &body)
		wantErrMsg(t, res.StatusCode, body, http.StatusBadRequest, "invalid_request_error", want)
	}
	var polled int
	if err := s.pool.QueryRow(context.Background(),
		`SELECT count(*) FROM worker_polls WHERE environment_id = $1`, envID).Scan(&polled); err != nil {
		t.Fatalf("count pollers: %v", err)
	}
	if polled != 0 {
		t.Errorf("a refused poll was recorded as a worker's: %d poller rows", polled)
	}
	res, raw := s.pollQuery(t, envID, "?reclaim_older_than_ms=", auth)
	if res.StatusCode != http.StatusOK || !strings.Contains(raw, `"id":"work_`) {
		t.Errorf("an empty reclaim_older_than_ms = %d %s, want the item under the default window", res.StatusCode, raw)
	}
	// Surrounding whitespace is stripped, as pydantic's lax integers strip it
	// (inferred) — so a `+5`, which a query decodes to " 5", is the window 5.
	if res, raw := s.pollQuery(t, envID, "?reclaim_older_than_ms=+5", auth); res.StatusCode != http.StatusOK {
		t.Errorf("reclaim_older_than_ms=+5 = %d %s, want 200", res.StatusCode, raw)
	}
}

// TestWorkPollBlockMsWakesOnMidWaitEnqueue pins the long poll (#74): a poll
// carrying block_ms holds an empty queue's request open and returns the item
// as soon as a mid-wait enqueue commits — well before the window lapses, which
// is what distinguishes the NOTIFY wake from the deadline's final re-poll —
// with the enqueue-time trace context on the response headers, exactly as an
// immediate hit carries it.
func TestWorkPollBlockMsWakesOnMidWaitEnqueue(t *testing.T) {
	s := newTestServer(t)
	envID, sessionID, key := selfHostedWorker(t, s, "ek-block-wake")

	sc := trace.NewSpanContext(trace.SpanContextConfig{
		TraceID:    trace.TraceID{0xaa, 0x0b, 0x0c, 0x0d, 0x0e, 0x0f, 0x10, 0x11, 0x12, 0x13, 0x14, 0x15, 0x16, 0x17, 0x18, 0x19},
		SpanID:     trace.SpanID{0x0a, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08},
		TraceFlags: trace.FlagsSampled,
	})
	enqueued := make(chan error, 1)
	go func() {
		time.Sleep(100 * time.Millisecond)
		_, err := queue.New(s.pool).Enqueue(
			trace.ContextWithSpanContext(context.Background(), sc),
			s.pool, domain.ID(envID), domain.ID(sessionID), queue.ToolExec)
		enqueued <- err
	}()

	start := time.Now()
	res, raw := s.pollQuery(t, envID, "?block_ms=999", map[string]string{"Authorization": "Bearer " + key})
	elapsed := time.Since(start)
	if err := <-enqueued; err != nil {
		t.Fatalf("mid-wait enqueue: %v", err)
	}
	if res.StatusCode != http.StatusOK {
		t.Fatalf("poll status = %d, want 200 (body %q)", res.StatusCode, raw)
	}
	var body map[string]any
	if err := json.Unmarshal([]byte(raw), &body); err != nil {
		t.Fatalf("decode work: %v (body %q)", err, raw)
	}
	if id, _ := body["id"].(string); !domain.ID(id).HasPrefix("work") {
		t.Fatalf("long poll returned %q, want the mid-wait enqueued work item", raw)
	}
	// A deadline return would land at ~999ms or later; the wake lands right
	// after the ~100ms enqueue. The wide margin keeps a loaded CI honest.
	if elapsed >= 900*time.Millisecond {
		t.Errorf("long poll took %v, want an early NOTIFY wake well under the 999ms window", elapsed)
	}
	if want := fmt.Sprintf("00-%s-%s-01", sc.TraceID(), sc.SpanID()); res.Header.Get("traceparent") != want {
		t.Errorf("woken poll traceparent = %q, want %q (the wake path must emit headers like an immediate hit)",
			res.Header.Get("traceparent"), want)
	}
}

// TestWorkPollBlockMsExpiresToNull pins the deadline half of the long poll: an
// idle queue's poll is held the full block_ms and then answers the same 200 +
// null an immediate empty poll does, and an over-cap block_ms is clamped to
// the reference server's 999ms ceiling rather than holding the request for
// minutes.
func TestWorkPollBlockMsExpiresToNull(t *testing.T) {
	s := newTestServer(t)
	envID, _, key := selfHostedWorker(t, s, "ek-block-idle")
	auth := map[string]string{"Authorization": "Bearer " + key}

	// maxWait pins each case against the wrong window, not just against no
	// window: the in-range bound sits below the 999ms ceiling so a server that
	// ignores the requested value and always waits the cap fails, and the
	// over-cap bound catches a clamp landing seconds over the ceiling — with
	// runner slack in the same range the wake test's <900ms bound assumes.
	cases := map[string]struct {
		query   string
		minWait time.Duration
		maxWait time.Duration
	}{
		"in-range window held":      {"?block_ms=300", 300 * time.Millisecond, 900 * time.Millisecond},
		"over-cap clamped to 999ms": {"?block_ms=600000", 999 * time.Millisecond, 3 * time.Second},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			start := time.Now()
			res, raw := s.pollQuery(t, envID, tc.query, auth)
			elapsed := time.Since(start)
			if res.StatusCode != http.StatusOK {
				t.Fatalf("status = %d, want 200 (body %q)", res.StatusCode, raw)
			}
			if strings.TrimSpace(raw) != "null" {
				t.Fatalf("body = %q, want null on an idle queue", raw)
			}
			if elapsed < tc.minWait {
				t.Errorf("returned after %v, want the request held at least %v", elapsed, tc.minWait)
			}
			if elapsed > tc.maxWait {
				t.Errorf("returned after %v — the window was not honoured/clamped (max %v)", elapsed, tc.maxWait)
			}
		})
	}
}

// TestWorkPollBlockMsRejectsNonPositive pins the validation edge the SDK
// records: non-blocking is expressed by omitting block_ms, and the reference
// server rejects an explicit 0 (checked against anthropic-sdk-go v1.70.1 —
// poller.go WorkPollerOptions.BlockMs). Zero, negative, present-but-empty,
// unparseable, and repeated values are all 400 here, in this platform's words:
// no recording holds the reference's for block_ms.
func TestWorkPollBlockMsRejectsNonPositive(t *testing.T) {
	s := newTestServer(t)
	envID, _, key := selfHostedWorker(t, s, "ek-block-bad")
	auth := map[string]string{"Authorization": "Bearer " + key}

	for _, q := range []string{
		"?block_ms=0",
		"?block_ms=-5",
		"?block_ms=abc",
		"?block_ms=", // present but empty — not omission
		"?block_ms=300&block_ms=abc",
		"?block_ms=abc&block_ms=300", // repeated, either order — first-value-wins would mask one
	} {
		res, raw := s.pollQuery(t, envID, q, auth)
		var body map[string]any
		_ = json.Unmarshal([]byte(raw), &body)
		wantErr(t, res.StatusCode, body, http.StatusBadRequest, "invalid_request_error")
	}
}

// enqueueAndPoll enqueues a tool_exec item for the session and polls it out over
// HTTP as the worker would, returning its work id.
func (s *tserver) enqueueAndPoll(t *testing.T, envID, sessionID, key string) string {
	t.Helper()
	q := queue.New(s.pool)
	if _, err := q.Enqueue(context.Background(), s.pool, domain.ID(envID), domain.ID(sessionID), queue.ToolExec); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	res, raw := s.poll(t, envID, map[string]string{"Authorization": "Bearer " + key})
	if res.StatusCode != http.StatusOK {
		t.Fatalf("poll status = %d (body %q)", res.StatusCode, raw)
	}
	var body map[string]any
	if err := json.Unmarshal([]byte(raw), &body); err != nil {
		t.Fatalf("decode poll: %v (body %q)", err, raw)
	}
	id, _ := body["id"].(string)
	if id == "" {
		t.Fatalf("poll returned no work id: %q", raw)
	}
	return id
}

// workReq issues an authenticated work-API request and returns the response, the
// decoded JSON object (nil when the body is not a JSON object, e.g. a 204), and
// the raw body.
func (s *tserver) workReq(t *testing.T, method, path, key string, body any) (*http.Response, map[string]any, string) {
	t.Helper()
	return s.workReqAs(t, method, path, asBearer(key), body)
}

func (s *tserver) managedWorkReq(t *testing.T, method, path string, body any) (*http.Response, map[string]any, string) {
	t.Helper()
	return s.workReqAs(t, method, path, map[string]string{"x-api-key": s.managementKey()}, body)
}

func (s *tserver) workReqAs(t *testing.T, method, path string, auth map[string]string, body any) (*http.Response, map[string]any, string) {
	t.Helper()
	res := s.doRaw(method, path, body, auth)
	raw, _ := io.ReadAll(res.Body)
	res.Body.Close()
	var obj map[string]any
	_ = json.Unmarshal(raw, &obj)
	return res, obj, string(raw)
}

// TestWorkGetReturnsItem pins GET .../work/{work_id}: it returns the full
// BetaSelfHostedWork wire shape for a polled (still-queued) item, and 404 for an
// unknown id.
func TestWorkGetReturnsItem(t *testing.T) {
	s := newTestServer(t)
	envID, sessionID, key := selfHostedWorker(t, s, "ek-get")
	workID := s.enqueueAndPoll(t, envID, sessionID, key)

	res, body, raw := s.managedWorkReq(t, http.MethodGet, "/v1/environments/"+envID+"/work/"+workID, nil)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("get status = %d, want 200 (body %q)", res.StatusCode, raw)
	}
	wantWorkKeys(t, body)
	if body["secret"] != nil {
		t.Errorf("secret = %v, want null on a non-poll retrieval path", body["secret"])
	}
	if body["id"] != workID || body["state"] != "queued" || body["type"] != "work" {
		t.Errorf("get = %v, want id %s / queued / work", body, workID)
	}

	res, body, _ = s.managedWorkReq(t, http.MethodGet, "/v1/environments/"+envID+"/work/"+domain.NewID("work").String(), nil)
	wantErr(t, res.StatusCode, body, http.StatusNotFound, "not_found_error")
}

// TestWorkAckTransitionsToStarting pins POST .../work/{work_id}/ack: it advances
// a polled item queued → starting, stamps acknowledged_at, and echoes the wire
// item.
func TestWorkAckTransitionsToStarting(t *testing.T) {
	s := newTestServer(t)
	envID, sessionID, key := selfHostedWorker(t, s, "ek-ack")
	workID := s.enqueueAndPoll(t, envID, sessionID, key)

	res, body, raw := s.workReq(t, http.MethodPost, "/v1/environments/"+envID+"/work/"+workID+"/ack", key, nil)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("ack status = %d, want 200 (body %q)", res.StatusCode, raw)
	}
	wantWorkKeys(t, body)
	if body["state"] != "starting" {
		t.Errorf("state after ack = %v, want starting", body["state"])
	}
	if body["acknowledged_at"] == nil {
		t.Error("acknowledged_at not set after ack")
	}
	if body["type"] != "work" {
		t.Errorf("type = %v, want work", body["type"])
	}
}

// A lost ACK response can make a stock client retry. Only the first
// acknowledgement starts the lease. An active worker must still be able
// to renew with its original heartbeat after a late duplicate (#541).
func TestWorkAckRetryKeepsLease(t *testing.T) {
	l := dispatchFixture(t)
	l.reserve(t)
	ack := func() map[string]any {
		t.Helper()
		res, item, _ := l.s.workReq(t, http.MethodPost, l.path()+"/ack", l.key, nil)
		if res.StatusCode != http.StatusOK || item["id"] != l.id {
			t.Fatalf("ack: %d %v", res.StatusCode, item)
		}
		return item
	}
	expiry := func() time.Time {
		t.Helper()
		var when time.Time
		if err := l.s.pool.QueryRow(t.Context(), `SELECT lease_expires_at FROM work_items WHERE id = $1`, l.id).Scan(&when); err != nil {
			t.Fatal(err)
		}
		return when
	}
	retry := func(want map[string]any) {
		t.Helper()
		before := expiry()
		if got := ack(); !reflect.DeepEqual(got, want) {
			t.Fatalf("retry: %v, want %v", got, want)
		}
		if after := expiry(); !after.Equal(before) {
			t.Fatalf("%v ack moved lease expiry from %v to %v", want["state"], before, after)
		}
	}
	item := ack()
	retry(item)
	heartbeat := func(previous string) string {
		t.Helper()
		res, body, _ := l.s.workReq(t, http.MethodPost, l.path()+"/heartbeat?expected_last_heartbeat="+url.QueryEscape(previous), l.key, nil)
		stamp, _ := body["last_heartbeat"].(string)
		if res.StatusCode != http.StatusOK || body["state"] != "active" || body["lease_extended"] != true || stamp == "" {
			t.Fatalf("heartbeat: %d %v", res.StatusCode, body)
		}
		return stamp
	}
	last := heartbeat("NO_HEARTBEAT")
	item["state"], item["latest_heartbeat_at"] = "active", last
	retry(item)
	heartbeat(last)
}

// TestWorkHeartbeatClaimsLeaseAndExtends pins POST .../work/{work_id}/heartbeat:
// the wire heartbeat response shape, the NO_HEARTBEAT claim (→ active), the
// echo-to-extend round trip with desired_ttl_seconds clamping, a missing
// precondition (400), and a mismatch (412).
func TestWorkHeartbeatClaimsLeaseAndExtends(t *testing.T) {
	s := newTestServer(t)
	envID, sessionID, key := selfHostedWorker(t, s, "ek-hb")
	workID := s.enqueueAndPoll(t, envID, sessionID, key)
	base := "/v1/environments/" + envID + "/work/" + workID + "/heartbeat"
	if _, _, raw := s.workReq(t, http.MethodPost, "/v1/environments/"+envID+"/work/"+workID+"/ack", key, nil); raw == "" {
		t.Fatal("ack returned empty body")
	}

	// First heartbeat claims the lease: starting → active, full wire shape.
	res, body, raw := s.workReq(t, http.MethodPost, base+"?expected_last_heartbeat=NO_HEARTBEAT", key, nil)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("claim heartbeat status = %d, want 200 (body %q)", res.StatusCode, raw)
	}
	if got := res.Header.Values("X-Should-Retry"); len(got) != 0 {
		t.Errorf("a successful claim returned X-Should-Retry: %q", got)
	}
	wantFields(t, body, "last_heartbeat", "lease_extended", "state", "ttl_seconds", "type")
	if body["state"] != "active" || body["lease_extended"] != true || body["type"] != "work_heartbeat" {
		t.Errorf("claim heartbeat = %v, want active/extended/work_heartbeat", body)
	}
	if body["ttl_seconds"].(float64) != 30 {
		t.Errorf("ttl_seconds = %v, want 30 (default)", body["ttl_seconds"])
	}
	prev, _ := body["last_heartbeat"].(string)
	if prev == "" {
		t.Fatal("claim heartbeat returned no last_heartbeat to echo")
	}
	// The value is the row's, rendered byte for byte as encoding/json renders a
	// UTC time.Time, which is what the field carried when it was typed as one.
	var beat time.Time
	if err := s.pool.QueryRow(context.Background(),
		`SELECT last_heartbeat FROM work_items WHERE id = $1`, workID).Scan(&beat); err != nil {
		t.Fatal(err)
	}
	if want, _ := json.Marshal(beat.UTC()); `"`+prev+`"` != string(want) || !strings.Contains(raw, `"last_heartbeat":`+string(want)) {
		t.Errorf("last_heartbeat = %q in %s, want the row's %s as time.Time's JSON", prev, raw, want)
	}

	// Echo the server's value to extend; an over-large TTL is clamped to the max.
	res, body, raw = s.workReq(t, http.MethodPost, base+"?expected_last_heartbeat="+url.QueryEscape(prev)+"&desired_ttl_seconds=100000", key, nil)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("extend heartbeat status = %d, want 200 (body %q)", res.StatusCode, raw)
	}
	if body["lease_extended"] != true || body["ttl_seconds"].(float64) != 300 {
		t.Errorf("extend heartbeat = %v, want extended with ttl clamped to 300", body)
	}

	// A missing precondition is a 400; the superseded value is now a 412.
	res, body, _ = s.workReq(t, http.MethodPost, base, key, nil)
	wantErr(t, res.StatusCode, body, http.StatusBadRequest, "invalid_request_error")
	if got := res.Header.Values("X-Should-Retry"); len(got) != 0 {
		t.Errorf("missing precondition returned X-Should-Retry: %q", got)
	}
	res, body, _ = s.workReq(t, http.MethodPost, base+"?expected_last_heartbeat="+url.QueryEscape(prev), key, nil)
	wantErr(t, res.StatusCode, body, http.StatusPreconditionFailed, "invalid_request_error")
}

// TestWorkHeartbeatRefusalReportsTheItem pins the 412's details as recorded
// for a second claim and a wrong echo on active work (2026-09-02 batch2
// `work.heartbeat.NO_HEARTBEAT`, `work.heartbeat.wrong-expected`; #664):
// current_state is the item as the refused beat found it — the heartbeat
// response's members less its type, never extended, plus lease_updated_at,
// which the recording shows equal to the item's started_at once a beat has
// claimed it.
func TestWorkHeartbeatRefusalReportsTheItem(t *testing.T) {
	s := newTestServer(t)
	envID, sessionID, key := selfHostedWorker(t, s, "ek-hb-412")
	workID := s.enqueueAndPoll(t, envID, sessionID, key)
	item := "/v1/environments/" + envID + "/work/" + workID
	_, polled, _ := s.managedWorkReq(t, http.MethodGet, item, nil)
	startedAt, _ := polled["started_at"].(string)
	if startedAt == "" {
		t.Fatalf("polled item has no started_at: %v", polled)
	}
	// The sentence (#540) names the precondition as the beat sent it, then the
	// item's last heartbeat — recorded as "Heartbeat precondition failed:
	// expected NO_HEARTBEAT, actual was 2026-09-02T00:08:33.477978Z" (batch2
	// idx 259) and "… expected 2020-01-01T00:00:00Z, actual was …" (idx 260) —
	// or "NULL" when it holds none, as the SDK's leaseLostBody fixture renders
	// that case.
	refused := func(t *testing.T, query string, want map[string]any, msg string) {
		t.Helper()
		res, body, _ := s.workReq(t, http.MethodPost, item+"/heartbeat?"+query, key, nil)
		wantErrMsg(t, res.StatusCode, body, http.StatusPreconditionFailed, "invalid_request_error", msg)
		if got := res.Header.Values("X-Should-Retry"); len(got) != 1 || got[0] != "false" {
			t.Errorf("refused heartbeat X-Should-Retry = %q, want false", got)
		}
		wantDetails(t, body, map[string]any{
			"current_state":    want,
			"error_visibility": "user_facing",
			"error_code":       "heartbeat_precondition_failed",
		})
	}

	// A claim before the ack, on work no beat has reached. No recording holds a
	// 412 on such an item; the pinned SDK's own fixture for one renders both
	// last_heartbeat and lease_updated_at null (checked against anthropic-sdk-go
	// v1.70.1 — lib/environments/worker_test.go leaseLostBody).
	refused(t, "expected_last_heartbeat=NO_HEARTBEAT", map[string]any{
		"lease_extended": false, "state": "queued", "last_heartbeat": nil,
		"ttl_seconds": float64(30), "lease_updated_at": nil,
	}, "Heartbeat precondition failed: expected NO_HEARTBEAT, actual was NULL")

	if res, _, raw := s.workReq(t, http.MethodPost, item+"/ack", key, nil); res.StatusCode != http.StatusOK {
		t.Fatalf("ack status = %d (body %q)", res.StatusCode, raw)
	}
	res, claim, raw := s.workReq(t, http.MethodPost, item+"/heartbeat?expected_last_heartbeat=NO_HEARTBEAT", key, nil)
	if res.StatusCode != http.StatusOK || claim["last_heartbeat"] == nil {
		t.Fatalf("claim = %d (body %q), want 200 with a last_heartbeat", res.StatusCode, raw)
	}
	// The claim stamped now(); the stored beat is set to a fixed one so each
	// sentence below is a literal — the recorded beat first, six fractional
	// digits, then a whole second, which drops them.
	setBeat := func(t *testing.T, beat string) {
		t.Helper()
		if _, err := s.pool.Exec(context.Background(),
			`UPDATE work_items SET last_heartbeat = $2::timestamptz WHERE id = $1`, workID, beat); err != nil {
			t.Fatalf("set last_heartbeat: %v", err)
		}
	}
	active := func(last string, ttl float64) map[string]any {
		return map[string]any{
			"lease_extended": false, "state": "active", "last_heartbeat": last,
			"ttl_seconds": ttl, "lease_updated_at": startedAt,
		}
	}
	setBeat(t, "2026-09-02T00:08:33.477978Z")
	for name, tc := range map[string]struct {
		query, msg string
		ttl        float64
	}{
		"a second claim": {"expected_last_heartbeat=NO_HEARTBEAT",
			"Heartbeat precondition failed: expected NO_HEARTBEAT, actual was 2026-09-02T00:08:33.477978Z", 30},
		"a wrong echo": {"expected_last_heartbeat=2020-01-01T00:00:00Z",
			"Heartbeat precondition failed: expected 2020-01-01T00:00:00Z, actual was 2026-09-02T00:08:33.477978Z", 30},
		"a malformed echo": {"expected_last_heartbeat=not-a-timestamp",
			"Heartbeat precondition failed: expected not-a-timestamp, actual was 2026-09-02T00:08:33.477978Z", 30},
		// ttl_seconds is the refused beat's effective TTL, as every beat here
		// that extends nothing reports it (docs/DIVERGENCES.md).
		"a TTL of its own": {"expected_last_heartbeat=NO_HEARTBEAT&desired_ttl_seconds=120",
			"Heartbeat precondition failed: expected NO_HEARTBEAT, actual was 2026-09-02T00:08:33.477978Z", 120},
	} {
		t.Run(name, func(t *testing.T) { refused(t, tc.query, active("2026-09-02T00:08:33.477978Z", tc.ttl), tc.msg) })
	}
	setBeat(t, "2026-09-02T00:08:33Z")
	refused(t, "expected_last_heartbeat=NO_HEARTBEAT", active("2026-09-02T00:08:33Z", 30),
		"Heartbeat precondition failed: expected NO_HEARTBEAT, actual was 2026-09-02T00:08:33Z")
}

// TestWorkStopAnswersTheWorkObject pins POST .../work/{work_id}/stop: success
// is 200 with the BetaSelfHostedWork after the transition, rendered exactly as
// GET .../work/{work_id} renders it — the recorded service's answer to all 27
// of its recorded stops (2026-09-02 batch2 and the four 2026-09-19 self-hosted
// sets, #804). A stop of work already at or past the requested transition is
// not refused: every recorded repeat stop is a 200 carrying the current object
// with its stop_requested_at and stopped_at untouched, and this platform
// answers a graceful stop of stopping work — the one repeat the recordings do
// not reach — the same way. force escalates stopping to stopped and keeps the
// first stop_requested_at, as recorded (custom-mixed-tools #23 then #47).
func TestWorkStopAnswersTheWorkObject(t *testing.T) {
	s := newTestServer(t)
	envID, sessionID, key := selfHostedWorker(t, s, "ek-stop")
	workID := s.enqueueAndPoll(t, envID, sessionID, key)
	get := "/v1/environments/" + envID + "/work/" + workID

	// Ack and claim the lease first, so the wind-down below is one a beating
	// worker is asked for. A graceful stop of acked work its worker has not
	// claimed yet goes stopping too, and its claim is how that worker learns
	// of it: TestWorkGracefulStopOfStartingWorkWindsDownThroughTheClaim.
	if res, _, raw := s.workReq(t, http.MethodPost, get+"/ack", key, nil); res.StatusCode != http.StatusOK {
		t.Fatalf("ack status = %d, want 200 (body %q)", res.StatusCode, raw)
	}
	res, body, raw := s.workReq(t, http.MethodPost, get+"/heartbeat?expected_last_heartbeat=NO_HEARTBEAT", key, nil)
	if res.StatusCode != http.StatusOK || body["state"] != "active" {
		t.Fatalf("claim heartbeat = %d %v (body %q), want 200 with state active", res.StatusCode, body, raw)
	}

	body = wantStopped(t, s, get, key, nil)
	if body["state"] != "stopping" || body["stop_requested_at"] == nil || body["stopped_at"] != nil {
		t.Errorf("graceful stop = %v, want stopping with stop_requested_at and no stopped_at", body)
	}
	requested := body["stop_requested_at"]

	// A graceful stop of stopping work is the current object again, unchanged.
	if again := wantStopped(t, s, get, key, nil); !reflect.DeepEqual(again, body) {
		t.Errorf("graceful stop of stopping work = %v, want the unchanged %v", again, body)
	}

	// force escalates stopping → stopped, keeping the first stop request.
	body = wantStopped(t, s, get, key, map[string]any{"force": true})
	if body["state"] != "stopped" || body["stopped_at"] == nil || body["stop_requested_at"] != requested {
		t.Errorf("force stop of stopping work = %v, want stopped with stopped_at and stop_requested_at %v", body, requested)
	}

	// Stopping stopped work, forced or not, is the current object, unchanged.
	for _, req := range []map[string]any{{"force": true}, nil, {"force": false}} {
		if again := wantStopped(t, s, get, key, req); !reflect.DeepEqual(again, body) {
			t.Errorf("stop %v of stopped work = %v, want the unchanged %v", req, again, body)
		}
	}
}

// wantStopped posts a stop to the work item at get and asserts the wire's
// success shape: 200, a JSON Content-Type, the full BetaSelfHostedWork field
// set, and a body identical to what GET answers for the item straight after —
// the one renderer both routes share. It returns the decoded body.
func wantStopped(t *testing.T, s *tserver, get, key string, reqBody map[string]any) map[string]any {
	t.Helper()
	res, body, raw := s.workReq(t, http.MethodPost, get+"/stop", key, reqBody)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("stop status = %d, want 200 (body %q)", res.StatusCode, raw)
	}
	if ct := res.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Errorf("stop Content-Type = %q, want application/json", ct)
	}
	wantWorkKeys(t, body)
	if _, got, _ := s.managedWorkReq(t, http.MethodGet, get, nil); !reflect.DeepEqual(body, got) {
		t.Errorf("stop answered %v, GET answers %v; want the same rendering", body, got)
	}
	return body
}

// TestWorkGracefulStopOfStartingWorkWindsDownThroughTheClaim replays one
// recorded item's whole wind-down (2026-09-19 custom-mixed-tools #22, #23, #44
// and #47): acked, then stopped gracefully before any beat, then claimed, then
// force-stopped by the worker the claim told. The claim is the recorded
// answer's field for field but ttl_seconds, which echoes this platform's TTL
// where the recording shows 120 (docs/DIVERGENCES.md registers the
// difference).
func TestWorkGracefulStopOfStartingWorkWindsDownThroughTheClaim(t *testing.T) {
	s := newTestServer(t)
	envID, sessionID, key := selfHostedWorker(t, s, "ek-stop-starting")
	workID := s.enqueueAndPoll(t, envID, sessionID, key)
	get := "/v1/environments/" + envID + "/work/" + workID

	// #22: the ack — starting, acknowledged, no beat.
	res, acked, raw := s.workReq(t, http.MethodPost, get+"/ack", key, nil)
	if res.StatusCode != http.StatusOK || acked["state"] != "starting" || acked["acknowledged_at"] == nil || acked["latest_heartbeat_at"] != nil {
		t.Fatalf("ack = %d %s, want 200 starting with acknowledged_at and no heartbeat", res.StatusCode, raw)
	}
	unmoved := func(step string, body map[string]any) {
		t.Helper()
		for _, k := range []string{"acknowledged_at", "started_at", "created_at"} {
			if body[k] != acked[k] {
				t.Errorf("%s moved %s: %v, want the ack's %v", step, k, body[k], acked[k])
			}
		}
	}

	// #23: the graceful stop, sent as recorded with the body {} — stopping,
	// stop_requested_at stamped, stopped_at and latest_heartbeat_at null.
	stopping := wantStopped(t, s, get, key, map[string]any{})
	if stopping["state"] != "stopping" || stopping["stop_requested_at"] == nil || stopping["stopped_at"] != nil || stopping["latest_heartbeat_at"] != nil {
		t.Errorf("graceful stop of starting work = %v, want stopping with stop_requested_at, no stopped_at, no heartbeat", stopping)
	}
	unmoved("the graceful stop", stopping)

	// #44: the claim — 200, not extended, stopping, and last_heartbeat the empty
	// string: neither null nor absent.
	res, beat, raw := s.workReq(t, http.MethodPost, get+"/heartbeat?expected_last_heartbeat=NO_HEARTBEAT", key, nil)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("claim on never-claimed stopping work = %d %s, want 200", res.StatusCode, raw)
	}
	if !strings.Contains(raw, `"last_heartbeat":""`) {
		t.Errorf("claim answered %s, want the literal \"last_heartbeat\":\"\"", raw)
	}
	wantFields(t, beat, "last_heartbeat", "lease_extended", "state", "ttl_seconds", "type")
	if beat["type"] != "work_heartbeat" || beat["lease_extended"] != false || beat["state"] != "stopping" || beat["ttl_seconds"] != float64(30) {
		t.Errorf("claim = %v, want work_heartbeat, lease_extended false, stopping, ttl_seconds 30", beat)
	}
	// The claim wrote nothing: the item reads as the stop left it.
	if _, got, _ := s.managedWorkReq(t, http.MethodGet, get, nil); !reflect.DeepEqual(got, stopping) {
		t.Errorf("after the claim the item reads %v, want the stop's %v", got, stopping)
	}

	// #47: the worker's force stop — stopped, stopped_at stamped, the first
	// stop_requested_at kept, latest_heartbeat_at still null.
	stopped := wantStopped(t, s, get, key, map[string]any{"force": true})
	if stopped["state"] != "stopped" || stopped["stopped_at"] == nil || stopped["stop_requested_at"] != stopping["stop_requested_at"] || stopped["latest_heartbeat_at"] != nil {
		t.Errorf("force stop after the claim = %v, want stopped with stopped_at, stop_requested_at %v, no heartbeat",
			stopped, stopping["stop_requested_at"])
	}
	unmoved("the force stop", stopped)
}

// TestWorkLifecycleRoutesScopeAndMethod pins that the new lifecycle routes share
// the work-API auth boundary — a key scoped to another environment is rejected
// (403 permission_error, the reference's own answer) — and that a known route
// reached with the wrong method is the wire 405.
func TestWorkLifecycleRoutesScopeAndMethod(t *testing.T) {
	s := newTestServer(t)
	envID, sessionID, key := selfHostedWorker(t, s, "ek-scope")
	// A *live* key for a second environment — the point is that a valid
	// credential is refused for someone else's work item, which an unknown token
	// would not prove.
	_, _, otherKey := selfHostedWorker(t, s, "ek-scope-other")
	workID := s.enqueueAndPoll(t, envID, sessionID, key)
	base := "/v1/environments/" + envID + "/work/" + workID

	// A key valid only for the other environment cannot act on envID's work item.
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, base},
		{http.MethodPost, base + "/ack"},
		{http.MethodPost, base + "/heartbeat?expected_last_heartbeat=NO_HEARTBEAT"},
		{http.MethodPost, base + "/stop"},
		{http.MethodGet, base + "/stop-status?session_id=" + sessionID},
	} {
		res, body, _ := s.workReq(t, tc.method, tc.path, otherKey, nil)
		wantErr(t, res.StatusCode, body, http.StatusForbidden, "permission_error")
	}

	// Wrong method on a known lifecycle route is the wire 405, not a 404.
	for _, tc := range []struct{ method, path string }{
		{http.MethodDelete, base},
		{http.MethodGet, base + "/ack"},
		{http.MethodGet, base + "/heartbeat"},
		{http.MethodGet, base + "/stop"},
		{http.MethodPost, base + "/stop-status?session_id=" + sessionID},
	} {
		res, body, _ := s.workReq(t, tc.method, tc.path, key, nil)
		wantErr(t, res.StatusCode, body, http.StatusMethodNotAllowed, "invalid_request_error")
	}
}

// TestUnauthenticatedRequestsAreNotRedirectedBeforeAuth pins that auth runs
// before any ServeMux redirect: an unauthenticated request to a subtree-root or
// a path-cleanable URL gets the 401 wire envelope, never a bare 3xx redirect.
func TestUnauthenticatedRequestsAreNotRedirectedBeforeAuth(t *testing.T) {
	s := newTestServer(t)
	noFollow := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	for _, path := range []string{
		"/v1/environments/env_x/work", // work subtree root, no trailing slash
		"/v1//agents",                 // path-cleaning redirect candidate
	} {
		req, err := http.NewRequest(http.MethodGet, s.url+path, nil)
		if err != nil {
			t.Fatalf("new request %s: %v", path, err)
		}
		res, err := noFollow.Do(req)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusUnauthorized {
			t.Errorf("unauthenticated %s: status %d, want 401 (auth must precede any redirect)", path, res.StatusCode)
		}
	}
}

// TestWorkStats pins the work-queue stats endpoint (GET .../work/stats): the wire
// shape (BetaSelfHostedWorkQueueStats), the depth→pending transition a reserving
// poll drives, and the workers_polling integration — a poll carrying an
// Anthropic-Worker-ID is counted, a header-less poll is not. Scoped and authed
// like the rest of the work API.
func TestWorkStats(t *testing.T) {
	s := newTestServer(t)
	envID, sessionID, key := selfHostedWorker(t, s, "ek-stats")
	auth := map[string]string{"Authorization": "Bearer " + key}
	statsPath := "/v1/environments/" + envID + "/work/stats"

	getStats := func() map[string]any {
		t.Helper()
		res := s.doRaw(http.MethodGet, statsPath, nil, auth)
		raw, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if res.StatusCode != http.StatusOK {
			t.Fatalf("stats status = %d (body %q)", res.StatusCode, raw)
		}
		var body map[string]any
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Fatalf("decode stats: %v (body %q)", err, raw)
		}
		return body
	}

	// Empty queue: full wire shape, all counts zero, oldest null.
	body := getStats()
	wantFields(t, body, "depth", "oldest_queued_at", "pending", "type", "workers_polling")
	if body["type"] != "work_queue_stats" {
		t.Errorf("type = %v, want work_queue_stats", body["type"])
	}
	if body["depth"] != float64(0) || body["pending"] != float64(0) || body["workers_polling"] != float64(0) {
		t.Errorf("empty stats = %v, want zeros", body)
	}
	if body["oldest_queued_at"] != nil {
		t.Errorf("oldest_queued_at = %v, want null on an empty queue", body["oldest_queued_at"])
	}

	// Enqueue a tool_exec item → depth 1, oldest set.
	q := queue.New(s.pool)
	if _, err := q.Enqueue(context.Background(), s.pool, domain.ID(envID), domain.ID(sessionID), queue.ToolExec); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	body = getStats()
	if body["depth"] != float64(1) || body["pending"] != float64(0) {
		t.Errorf("after enqueue = depth %v pending %v, want 1/0", body["depth"], body["pending"])
	}
	if body["oldest_queued_at"] == nil {
		t.Error("oldest_queued_at is null, want the queued item's timestamp")
	}

	// Poll carrying a worker id → the item is reserved (depth→pending) and the
	// worker is counted.
	res, _ := s.poll(t, envID, map[string]string{"Authorization": "Bearer " + key, "Anthropic-Worker-ID": "worker-1"})
	if res.StatusCode != http.StatusOK {
		t.Fatalf("poll status = %d", res.StatusCode)
	}
	body = getStats()
	if body["depth"] != float64(0) || body["pending"] != float64(1) {
		t.Errorf("after reserving poll = depth %v pending %v, want 0/1", body["depth"], body["pending"])
	}
	if body["workers_polling"] != float64(1) {
		t.Errorf("workers_polling = %v, want 1 (worker-1 polled)", body["workers_polling"])
	}

	// A poll without the Anthropic-Worker-ID header is not attributed to a worker.
	if r, _ := s.poll(t, envID, auth); r.StatusCode != http.StatusOK {
		t.Fatalf("header-less poll status = %d", r.StatusCode)
	}
	if body := getStats(); body["workers_polling"] != float64(1) {
		t.Errorf("workers_polling after a header-less poll = %v, want still 1", body["workers_polling"])
	}

	// Both lanes see the same stats. Only management consumes the read quota.
	if status, stats := s.do(http.MethodGet, statsPath, nil); status != 200 || !reflect.DeepEqual(stats, getStats()) {
		t.Fatalf("management stats: %d %v", status, stats)
	}

	// Scoping: a key for another environment cannot read this one's stats. A
	// scope failure, so 403 — see TestWorkPollRequiresEnvironmentKey.
	otherEnv, _, _ := selfHostedWorker(t, s, "ek-stats-other")
	status, body := readJSON(t, s.doRaw(http.MethodGet, "/v1/environments/"+otherEnv+"/work/stats", nil, auth))
	// The error type as well as the status: a 403 carrying authentication_error
	// would satisfy the status alone, and the pair is what workScope promises.
	wantErr(t, status, body, http.StatusForbidden, "permission_error")
}
