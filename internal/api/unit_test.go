package api

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/events"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sandbox"
)

// TestRepoMountRootIsTheSandboxRepositoryRoot: create roots every repository
// where the executor keeps a writable, checkpointed directory (#922), so the
// two constants must name one directory.
func TestRepoMountRootIsTheSandboxRepositoryRoot(t *testing.T) {
	if want := sandbox.RepositoryRoot + "/"; defaultRepoMountRoot != want {
		t.Errorf("defaultRepoMountRoot = %q, want %q", defaultRepoMountRoot, want)
	}
}

func TestCursorRoundTrip(t *testing.T) {
	ts := time.Date(2026, 7, 10, 1, 2, 3, 456789000, time.UTC)
	for _, dir := range []string{dirNext, dirPrev} {
		c, err := decodeCursor(encodeTimeCursor("default", cursorSessions, dir, ts, "sesn_abc"))
		if err != nil || c.list != cursorSessions || c.dir != dir || !c.t.Equal(ts) || c.id != "sesn_abc" || c.versioned {
			t.Errorf("time cursor round-trip (%s): %+v, err %v", dir, c, err)
		}
	}
	agent := string(domain.NewID(domain.PrefixAgent))
	c, err := decodeCursor(encodeVersionCursor("default", agent, 7, ts, time.Time{}))
	if err != nil || c.list != cursorAgentVersions || !c.versioned || c.version != 7 || c.dir != dirNext || c.id != agent || !c.t.Equal(ts) || !c.versionBefore.IsZero() {
		t.Errorf("version cursor round-trip: %+v, err %v", c, err)
	}
	before := ts.Add(time.Microsecond)
	c, err = decodeCursor(encodeVersionCursor("default", agent, 7, ts, before))
	if err != nil || !c.versionBefore.Equal(before) || !c.t.Equal(ts) || c.version != 7 || c.id != agent {
		t.Errorf("transferred version cursor: %+v, err %v", c, err)
	}
	// The path cursor keys the memories list at depth=1. Its key rides
	// base64url'd INSIDE the token, which is what lets a path carry the
	// grammar's own separator.
	path := `/a|b/c\d é`
	c, err = decodeCursor(encodePathCursor("default", path))
	if err != nil || c.list != cursorMemories || !c.pathKeyed || c.path != path || c.dir != dirNext {
		t.Errorf("path cursor round-trip: %+v, err %v", c, err)
	}
	ev := domain.Event{ID: "sevt_abc", Seq: 42}
	c, err = decodeCursor(encodeSeqCursor("default", cursorThreadEvents, "sthr_abc", false, ev))
	if err != nil || c.list != cursorThreadEvents || !c.seqKeyed || c.seq != ev.Seq || c.seqDesc ||
		c.threadID != "sthr_abc" || c.eventID != ev.ID {
		t.Errorf("event cursor round-trip: %+v, err %v", c, err)
	}

	inner := base64.RawURLEncoding.EncodeToString([]byte("/a"))
	for name, cursor := range map[string]string{
		"not base64":           "@@@",
		"wrong prefix":         base64.RawURLEncoding.EncodeToString([]byte("x9|agents|n|t|5|id")),
		"old format":           base64.RawURLEncoding.EncodeToString([]byte("k1|n|t|5|id")),
		"missing list":         base64.RawURLEncoding.EncodeToString([]byte("k3|default||n|t|5|id")),
		"unknown list":         base64.RawURLEncoding.EncodeToString([]byte("k3|default|unknown|n|t|5|id")),
		"bad direction":        base64.RawURLEncoding.EncodeToString([]byte("k3|default|agents|x|t|5|id")),
		"bad kind":             base64.RawURLEncoding.EncodeToString([]byte("k3|default|agents|n|z|5")),
		"missing time field":   base64.RawURLEncoding.EncodeToString([]byte("k3|default|agents|n|t|5")),
		"extra time parts":     base64.RawURLEncoding.EncodeToString([]byte("k3|default|agents|n|t|5|id|extra")),
		"missing id":           base64.RawURLEncoding.EncodeToString([]byte("k3|default|agents|n|t|5|")),
		"non-numeric time":     base64.RawURLEncoding.EncodeToString([]byte("k3|default|agents|n|t|abc|id")),
		"version overflow":     base64.RawURLEncoding.EncodeToString([]byte("k3|default|agent_versions|n|v|2147483648")),
		"cutoff malformed":     base64.RawURLEncoding.EncodeToString([]byte("k3|default|agent_versions|n|v|3|42|" + agent + "|bad")),
		"cutoff at version":    base64.RawURLEncoding.EncodeToString([]byte("k3|default|agent_versions|n|v|3|42|" + agent + "|42")),
		"earlier cutoff":       base64.RawURLEncoding.EncodeToString([]byte("k3|default|agent_versions|n|v|3|42|" + agent + "|41")),
		"version time":         base64.RawURLEncoding.EncodeToString([]byte("k3|default|agent_versions|n|v|3|bad|" + agent)),
		"version agent":        base64.RawURLEncoding.EncodeToString([]byte("k3|default|agent_versions|n|v|3|42|bad")),
		"version list":         base64.RawURLEncoding.EncodeToString([]byte("k3|default|agents|n|v|3|42|" + agent)),
		"zero version":         base64.RawURLEncoding.EncodeToString([]byte("k3|default|agent_versions|n|v|0")),
		"extra version parts":  base64.RawURLEncoding.EncodeToString([]byte("k3|default|agent_versions|n|v|5|junk")),
		"path not base64":      base64.RawURLEncoding.EncodeToString([]byte("k3|default|memories|n|m|!!!")),
		"empty path":           base64.RawURLEncoding.EncodeToString([]byte("k3|default|memories|n|m|")),
		"extra path parts":     base64.RawURLEncoding.EncodeToString([]byte("k3|default|memories|n|m|" + inner + "|junk")),
		"unstorable path":      base64.RawURLEncoding.EncodeToString([]byte("k3|default|memories|n|m|" + base64.RawURLEncoding.EncodeToString([]byte("/a\x00")))),
		"invalid UTF-8 path":   base64.RawURLEncoding.EncodeToString([]byte("k3|default|memories|n|m|" + base64.RawURLEncoding.EncodeToString([]byte("/a\xff")))),
		"missing event field":  base64.RawURLEncoding.EncodeToString([]byte("k3|default|session_events|n|s|a|1|sthr_abc")),
		"invalid event order":  base64.RawURLEncoding.EncodeToString([]byte("k3|default|session_events|n|s|x|1|sthr_abc|sevt_abc")),
		"event without thread": base64.RawURLEncoding.EncodeToString([]byte("k3|default|session_events|n|s|a|1||sevt_abc")),
		"invalid event ID":     base64.RawURLEncoding.EncodeToString([]byte("k3|default|session_events|n|s|a|1|sthr_abc|invalid")),
	} {
		if got, err := decodeCursor(cursor); got != nil || !errors.Is(err, errPageDecode) || !errors.Is(err, errPageCursor) {
			t.Errorf("%s: decodeCursor returned %+v, %v, want a wrapped decode error", name, got, err)
		}
	}
}

func TestKeysetClause(t *testing.T) {
	ts := time.Now()
	for _, tc := range []struct {
		sort, dir    string
		wantCmp      string
		wantOrder    string
		wantReversed bool
	}{
		{"DESC", dirNext, "<", "DESC", false},
		{"DESC", dirPrev, ">", "ASC", true},
		{"ASC", dirNext, ">", "ASC", false},
		{"ASC", dirPrev, "<", "DESC", true},
	} {
		clause, order, reversed := keysetClause(tc.sort, &cursor{dir: tc.dir, t: ts, id: "x"}, 0)
		if order != tc.wantOrder || reversed != tc.wantReversed {
			t.Errorf("%s/%s: order %s reversed %v", tc.sort, tc.dir, order, reversed)
		}
		wantFragment := "(created_at, id) " + tc.wantCmp + " ($1, $2)"
		if clause != " AND "+wantFragment {
			t.Errorf("%s/%s: clause %q, want …%q", tc.sort, tc.dir, clause, wantFragment)
		}
	}
	if clause, order, reversed := keysetClause("DESC", nil, 0); clause != "" || order != "DESC" || reversed {
		t.Errorf("nil cursor: %q %s %v", clause, order, reversed)
	}
}

// TestResolveMountPath pins the documented rooting rule: every supplied
// mount_path resolves under /mnt/session/uploads, whether or not it starts with
// "/" (managed-agents/files, "File paths"), a path already under that root is
// left alone, "uploads/<name>" names a file in that root and a bare "uploads"
// the root itself, which places the file where an omitted mount_path does
// (#848), and one that climbs above the root — or names it by its full path —
// is rejected rather than mounted outside.
func TestResolveMountPath(t *testing.T) {
	const root = "/mnt/session/uploads"
	const fileID = "file_x"
	// The root's own name must be compared as a directory, not a string prefix:
	// /mnt/session/uploadsX is a different directory and gets rooted like any
	// other path. A weaker HasPrefix(resolved, root) would mount it outside.
	for name, tc := range map[string]struct{ in, want string }{
		// Every recorded file mount that supplied a mount_path, with the path
		// the reference answered.
		// 2026-09-02 batch2 idx 389 sessF.create.file-mount.rooted-path.
		"recorded: rooted under uploads": {"/tmp/elsewhere.txt", root + "/tmp/elsewhere.txt"},
		// 2026-09-02 batch2 idx 388 sessF.create.file-mount, read back at idx 397.
		"recorded: already rooted": {root + "/custom/notes.txt", root + "/custom/notes.txt"},
		// 2026-09-12-console-141 api-fixtures idx 13 (session create), and the
		// deployment of api-fixtures idx 15 fired as ui-network idx 266 (its
		// session read at idx 268).
		"recorded: uploads alias, create": {"/uploads/rec141-input.txt", root + "/rec141-input.txt"},
		// 2026-09-12-console-141 ui-network idx 288 (POST …/resources).
		"recorded: uploads alias, add": {"/uploads/rec141-extra.txt", root + "/rec141-extra.txt"},
		// The alias past the recordings: nested, dirty, reached through "..",
		// and applied once, to the cleaned path — never a second time.
		"uploads alias, nested":            {"/uploads/a/b.txt", root + "/a/b.txt"},
		"uploads alias, dirty":             {"//uploads/./a//b.txt", root + "/a/b.txt"},
		"uploads alias, reached by dotdot": {"/x/../uploads/y", root + "/y"},
		"uploads alias, left by dotdot":    {"/uploads/../../etc/passwd", root + "/etc/passwd"},
		"uploads alias to the full root":   {"/uploads/../mnt/session/uploads/x", root + "/x"},
		"uploads alias, doubled":           {"/uploads/uploads/x", root + "/uploads/x"},
		"uploads alias over the full root": {"/uploads/mnt/session/uploads/x", root + "/mnt/session/uploads/x"},
		// A leading "/" is style, so the relative spelling is the same alias.
		"uploads alias, relative":         {"uploads/x", root + "/x"},
		"uploads alias, relative, dirty":  {"./uploads//x/", root + "/x"},
		"uploads alias, relative doubled": {"uploads/uploads/x", root + "/uploads/x"},
		// The alias alone is the uploads directory itself: the file lands where
		// an omitted mount_path puts it, as the pre-#848 rooting accepted it.
		"the uploads directory":                   {"/uploads", root + "/" + fileID},
		"the uploads directory, trailing slash":   {"/uploads/", root + "/" + fileID},
		"the uploads directory, dotted":           {"/uploads/.", root + "/" + fileID},
		"the uploads directory, relative":         {"uploads", root + "/" + fileID},
		"the uploads directory, relative, dotted": {"./uploads/", root + "/" + fileID},
		// Compared as a directory too: /uploadsx is not /uploads.
		"uploads-prefixed sibling": {"/uploadsx/y", root + "/uploadsx/y"},
		"uploads alias at the byte bound": {"/uploads/" + strings.Repeat("a", maxMountPathBytes-len(root)-1),
			root + "/" + strings.Repeat("a", maxMountPathBytes-len(root)-1)},

		"bare filename":         {"app.log", root + "/app.log"},
		"documented example":    {"/data.csv", root + "/data.csv"},
		"absolute nested":       {"/src/main.py", root + "/src/main.py"},
		"relative nested":       {"rel/path", root + "/rel/path"},
		"outside the root":      {"/workspace/in.txt", root + "/workspace/in.txt"},
		"root-prefixed sibling": {"/mnt/session/uploadsX/f", root + "/mnt/session/uploadsX/f"},
		"already rooted":        {root + "/orders.csv", root + "/orders.csv"},
		"already rooted, dirty": {root + "//a/./b.txt", root + "/a/b.txt"},
		// Shell metacharacters stay legal (only NUL and invalid UTF-8 are barred);
		// the presence probe quotes them (internal/executor/files.go shellQuote).
		"shell metacharacters": {"a b;c'd$e.txt", root + "/a b;c'd$e.txt"},
		// An absolute path is cleaned before rooting, so its ".." resolves away
		// entirely rather than eating a duplicated root. These three clean to
		// /etc/passwd and must therefore land at one and the same place.
		"absolute dotdot":        {"/../../etc/passwd", root + "/etc/passwd"},
		"dotdot through root":    {root + "/a/../../../../etc/passwd", root + "/etc/passwd"},
		"dotdot, single":         {"/../etc/passwd", root + "/etc/passwd"},
		"dotdot inside the root": {root + "/../x", root + "/mnt/session/x"},
		// The bound is on the resolved path, so this is the longest acceptable one.
		"at the byte bound": {root + "/" + strings.Repeat("a", maxMountPathBytes-len(root)-1),
			root + "/" + strings.Repeat("a", maxMountPathBytes-len(root)-1)},
		// Storability is judged on the resolved path too: an unstorable byte in a
		// segment that cleaning removes never reaches the jsonb column, so it is
		// not a rejection. Bounding the caller's spelling instead would refuse it.
		"unstorable byte cleaned away": {"\xff/../b.txt", root + "/b.txt"},
	} {
		got, err := resolveMountPath(tc.in, fileID)
		if err != nil || got != tc.want {
			t.Errorf("%s: resolveMountPath(%q) = %q, %v; want %q", name, tc.in, got, err, tc.want)
		}
		if len(got) > maxMountPathBytes {
			t.Errorf("%s: resolved to %d bytes, over the %d bound", name, len(got), maxMountPathBytes)
		}
	}

	for name, in := range map[string]string{
		"the root itself":         "/",
		"the root, spelled":       root,
		"dot":                     ".",
		"relative escape":         "../etc/passwd",
		"deep relative escape":    "a/../../../etc/passwd",
		"one byte over the bound": root + "/" + strings.Repeat("a", maxMountPathBytes-len(root)),
		// Under the bound as spelled, over it once rooted — the bound is on what
		// gets stored, so this must be refused.
		"relative, over the bound only once rooted": strings.Repeat("a", maxMountPathBytes-10),
		"NUL byte":            "/a\x00b",
		"invalid utf-8":       "/a\xffb",
		"empty (never valid)": "",
		// The alias opens no way past the bounds or out of the root (#848).
		"the alias, above itself":    "/uploads/..",
		"the alias, one byte over":   "/uploads/" + strings.Repeat("a", maxMountPathBytes-len(root)),
		"the alias, NUL byte":        "/uploads/a\x00b",
		"relative uploads, escaping": "uploads/../../x",
	} {
		if got, err := resolveMountPath(in, fileID); err == nil {
			t.Errorf("%s: resolveMountPath(%q) = %q, want an error", name, in, got)
		}
	}
}

// TestMountPathTakenCleansStoredPaths pins the upgrade edge: a session created
// before #323 can hold a non-canonical literal that names the same file as a
// freshly resolved path, and must still count as taken.
func TestMountPathTakenCleansStoredPaths(t *testing.T) {
	const stored = `[{"type":"file","file_id":"file_x","mount_path":"/mnt/session/uploads//report.csv"}]`
	var resources []json.RawMessage
	if err := json.Unmarshal([]byte(stored), &resources); err != nil {
		t.Fatalf("seed: %v", err)
	}
	resolved, err := resolveMountPath("/report.csv", "file_y")
	if err != nil {
		t.Fatalf("resolveMountPath: %v", err)
	}
	if !mountPathTaken(resources, resolved) {
		t.Errorf("mountPathTaken(legacy %q, %q) = false; the two name one file",
			"/mnt/session/uploads//report.csv", resolved)
	}
	if mountPathTaken(resources, "/mnt/session/uploads/other.csv") {
		t.Error("mountPathTaken matched an unrelated path")
	}
}

func TestParsePageRejectsBadLimits(t *testing.T) {
	for _, q := range []string{"limit=abc", "limit=-1", "limit=0", "limit=101"} {
		vals, _ := url.ParseQuery(q)
		if _, err := parsePage("default", vals); err == nil {
			t.Errorf("parsePage accepted %q", q)
		}
	}
	vals, _ := url.ParseQuery("")
	p, err := parsePage("default", vals)
	if err != nil || p.limit != defaultLimit || p.cur != nil {
		t.Errorf("defaults = %+v (%v)", p, err)
	}
}

func TestAPIErrorMessage(t *testing.T) {
	e := errInvalid("bad %s", "field")
	if e.Error() != "bad field" {
		t.Errorf("Error() = %q", e.Error())
	}
}

func TestRenderAgentDefaultsNilCollections(t *testing.T) {
	out := renderAgent("agent_x", "n", 1, agentSpec{}, nil, time.Time{}, time.Time{}, nil)
	if out.Metadata == nil || out.Tools == nil || out.MCPServers == nil || out.Skills == nil {
		t.Errorf("renderAgent left nil collections: %+v", out)
	}
}

func TestRenderEnvironmentDefaultsNilMetadata(t *testing.T) {
	out := renderEnvironment("env_x", "n", "", nil, nil, time.Time{}, time.Time{}, nil)
	if out.Metadata == nil {
		t.Error("renderEnvironment left nil metadata")
	}
}

// TestRenderSessionDefaultsNilCollections covers stored rows that predate a
// field (jsonb null / missing keys): rendering must still emit the full
// required wire surface.
func TestRenderSessionDefaultsNilCollections(t *testing.T) {
	out, err := renderSession(sessionRow{
		id: "sesn_x", agentJSON: []byte(`{}`), metaJSON: []byte(`{}`),
		usageJSON: []byte(`{}`), resourcesJSON: []byte(`null`),
	})
	if err != nil {
		t.Fatalf("renderSession: %v", err)
	}
	if out.Agent.Tools == nil || out.Agent.MCPServers == nil || out.Agent.Skills == nil {
		t.Errorf("agent collections nil: %+v", out.Agent)
	}
	if out.Resources == nil || out.VaultIDs == nil || out.OutcomeEvaluations == nil {
		t.Errorf("session collections nil: %+v", out)
	}
}

// The session's running time is the stored sum plus, while the stored status
// is running, the open interval up to the read's database time (plan 68
// decision 6) — exact arithmetic on fixed stamps, which the HTTP test cannot
// pin against its own timing.
func TestRenderSessionActiveSecondsAddsTheOpenInterval(t *testing.T) {
	since := time.Date(2026, 10, 17, 1, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		name, status string
		runningSince *time.Time
		readAt       time.Time
		want         float64
	}{
		{"running", "running", &since, since.Add(10*time.Second + 250*time.Millisecond), 14.5},
		{"idle with an interval open", "idle", &since, since.Add(10 * time.Second), 4.25},
		{"rescheduling with an interval open", "rescheduling", &since, since.Add(10 * time.Second), 4.25},
		{"rescheduling after a closed interval", "rescheduling", nil, since.Add(10 * time.Second), 4.25},
		{"a read before the stamp", "running", &since, since.Add(-time.Second), 4.25},
	} {
		out, err := renderSession(sessionRow{
			id: "sesn_x", agentJSON: []byte(`{}`), metaJSON: []byte(`{}`),
			usageJSON: []byte(`{}`), resourcesJSON: []byte(`[]`), status: c.status,
			activeSeconds: 4.2504, runningSince: c.runningSince, readAt: c.readAt,
		})
		if err != nil {
			t.Fatalf("%s: renderSession: %v", c.name, err)
		}
		if out.Usage.ActiveSeconds != c.want {
			t.Errorf("%s: active_seconds = %v, want %v", c.name, out.Usage.ActiveSeconds, c.want)
		}
	}
}

// The idle keepLastSessionIdle keeps is restated only when every idle it
// merges was: an interrupt whose first thread's end closed the running
// interval must still close it with the idle it keeps (plan 68).
func TestKeepLastSessionIdleRestatesOnlyWhenEveryIdleWas(t *testing.T) {
	for _, c := range []struct {
		restated []bool
		want     bool
	}{
		{[]bool{false, true}, false},
		{[]bool{true, false}, false},
		{[]bool{true, true}, true},
		{[]bool{false}, false},
	} {
		var batch []events.NewEvent
		for _, r := range c.restated {
			batch = append(batch, events.NewEvent{Type: domain.EventSessionStatusIdle, Restated: r},
				events.NewEvent{Type: domain.EventSessionThreadStatusIdle})
		}
		got := keepLastSessionIdle(batch)
		var idles []events.NewEvent
		for _, ev := range got {
			if ev.Type == domain.EventSessionStatusIdle {
				idles = append(idles, ev)
			}
		}
		if len(idles) != 1 || idles[0].Restated != c.want {
			t.Errorf("restated %v: kept %+v, want one idle restated=%v", c.restated, idles, c.want)
		}
	}
}

// TestTracingMiddlewareContinuesRemoteTrace: the server span must join the
// caller's W3C trace context rather than start a fresh trace.
func TestTracingMiddlewareContinuesRemoteTrace(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	t.Cleanup(func() { otel.SetTracerProvider(prev) })

	var inner trace.SpanContext
	h := withTracing(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		inner = trace.SpanContextFromContext(r.Context())
	}))
	req := httptest.NewRequest(http.MethodGet, "/v1/agents", nil)
	const traceID = "0af7651916cd43dd8448eb211c80319c"
	req.Header.Set("traceparent", "00-"+traceID+"-b7ad6b7169203331-01")
	h.ServeHTTP(httptest.NewRecorder(), req)

	if inner.TraceID().String() != traceID {
		t.Errorf("handler trace id = %s, want %s (remote context not continued)", inner.TraceID(), traceID)
	}
	spans := recorder.Ended()
	if len(spans) != 1 {
		t.Fatalf("recorded %d spans, want 1", len(spans))
	}
	span := spans[0]
	if span.SpanKind() != trace.SpanKindServer {
		t.Errorf("span kind = %v, want server", span.SpanKind())
	}
	if span.Parent().TraceID().String() != traceID || !span.Parent().IsRemote() {
		t.Errorf("span parent = %+v, want remote parent in trace %s", span.Parent(), traceID)
	}
	if span.Name() != "GET /v1/agents" {
		t.Errorf("span name = %q", span.Name())
	}
}

func TestWebFetchPublicUsageForOldSessionsAndEvents(t *testing.T) {
	const stored = `{"server_tool_use":{"web_fetch_requests":2,"web_search_requests":3,"future":9007199254740993},"other":123456789123456789}`
	u, err := readUsage([]byte(stored))
	if err != nil || u.ServerToolUse.WebFetchRequests != 0 || u.ServerToolUse.WebSearchRequests != 3 {
		t.Fatalf("session usage %+v, %v", u, err)
	}
	payload := `{"usage":` + stored + `}`
	ev := domain.Event{Type: domain.EventSessionUsage, Body: json.RawMessage(payload)}
	wire, err := eventWire(ev, events.ScopeSession)
	if err != nil {
		t.Fatal(err)
	}
	for _, part := range []string{`"web_fetch_requests":0`, `"web_search_requests":3`, `"future":9007199254740993`, `"other":123456789123456789`} {
		if !strings.Contains(string(wire), part) {
			t.Errorf("missing %s in %s", part, wire)
		}
	}
	if string(ev.Body) != payload {
		t.Error("changed stored event")
	}
	empty, err := eventWire(domain.Event{Type: domain.EventSessionUsage, Body: json.RawMessage(`{"usage":{"output_tokens":20}}`)}, events.ScopeSession)
	if err != nil || !strings.Contains(string(empty), `"web_fetch_requests":0`) || !strings.Contains(string(empty), `"web_search_requests":0`) {
		t.Errorf("zero usage: %s, %v", empty, err)
	}
	ev.Type = domain.EventUserMessage
	wire, err = eventWire(ev, events.ScopeSession)
	if err != nil || !strings.Contains(string(wire), `"web_fetch_requests":2`) {
		t.Errorf("non-usage event: %s, %v", wire, err)
	}
}

func TestMaterializeAgentModel(t *testing.T) {
	for _, tc := range []struct{ input, want string }{
		{`"example"`, `{"id":"example","speed":"standard"}`},
		{`{"id":"example","extra":9007199254740993}`, `{"extra":9007199254740993,"id":"example","speed":"standard"}`},
		{`{"id":"example","speed":"fast"}`, `{"id":"example","speed":"fast"}`},
		{`{"extra":"value"}`, `{"extra":"value"}`},
		{`null`, `null`},
		{`17`, `17`},
	} {
		agent := map[string]json.RawMessage{"model": json.RawMessage(tc.input)}
		materializeAgentModel(agent)
		if string(agent["model"]) != tc.want {
			t.Errorf("model %s rendered as %s, want %s", tc.input, agent["model"], tc.want)
		}
	}
}
