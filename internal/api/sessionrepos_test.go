package api_test

// Unit W of plan 25 (docs/plan/25_git-repo-mounting.md, "Verification"): the
// wire surface of github_repository session resources, driven through a real
// handler over a real Postgres. Each test names the matrix rows it implements;
// rows marked 🔍 in the plan are the adversarial probes.

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/secrets/local"
)

// mustUnmarshal decodes raw JSON or fails the test.
func mustUnmarshal(t *testing.T, raw []byte, v any) {
	t.Helper()
	if err := json.Unmarshal(raw, v); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
}

// errMessage pulls the message out of an Anthropic error envelope.
func errMessage(body map[string]any) string {
	e, _ := body["error"].(map[string]any)
	m, _ := e["message"].(string)
	return m
}

const repoTestURL = "https://github.com/example-org/example-repo"

// repoBody builds a github_repository create-resource object.
func repoBody(token string, extra map[string]any) map[string]any {
	obj := map[string]any{"type": "github_repository", "url": repoTestURL, "authorization_token": token}
	for k, v := range extra {
		obj[k] = v
	}
	return obj
}

// createRepoSession creates a session mounting the given resources.
func createRepoSession(t *testing.T, s *tserver, resources ...any) map[string]any {
	t.Helper()
	agentID, envID := fixture(t, s)
	return createSession(t, s, map[string]any{
		"agent": agentID, "environment_id": envID, "resources": resources})
}

// wantRepoResourceFields asserts the rendered github_repository wire shape —
// {id, created_at, mount_path, type, updated_at, url}, a checkout only when one
// was given, and NEVER an authorization_token (checked against
// anthropic-sdk-go v1.70.1 — betasessionresource.go
// BetaManagedAgentsGitHubRepositoryResource).
func wantRepoResourceFields(t *testing.T, res map[string]any) {
	t.Helper()
	wantFields(t, res, "id", "created_at", "mount_path", "type", "updated_at", "url")
	if id, _ := res["id"].(string); !strings.HasPrefix(id, "sesrsc_") {
		t.Errorf("resource id = %q, want a sesrsc_ id", res["id"])
	}
	if res["type"] != "github_repository" {
		t.Errorf("resource type = %v, want github_repository", res["type"])
	}
}

// TestSessionRepoCreateRendersWireShape is w-create-minimal, w-create-full,
// w-create-commit, and w-multi: the rendered union shape, the defaulted mount
// path, checkout echoed as given (no key when omitted, as the reference
// renders it: 2026-10-15 repo-followups setup[3]).
func TestSessionRepoCreateRendersWireShape(t *testing.T) {
	s := newTestServer(t)

	// w-create-minimal: defaults resolved and rendered at create.
	sess := createRepoSession(t, s, repoBody("ghp_minimal", nil))
	res := resourcesOf(t, sess)[0]
	wantRepoResourceFields(t, res)
	if res["mount_path"] != "/workspace/example-repo" {
		t.Errorf("default mount_path = %v, want /workspace/example-repo", res["mount_path"])
	}
	wantNoFields(t, res, "checkout")
	// A session stored while an omitted checkout rendered null keeps its null:
	// resources are echoed as stored.
	if _, err := s.pool.Exec(t.Context(),
		`UPDATE sessions SET resources = jsonb_set(resources, '{0,checkout}', 'null') WHERE id = $1`, sess["id"]); err != nil {
		t.Fatal(err)
	}
	status, stored := s.do(http.MethodGet, "/v1/sessions/"+sess["id"].(string), nil)
	if co, present := resourcesOf(t, stored)[0]["checkout"]; status != http.StatusOK || !present || co != nil {
		t.Errorf("a stored null checkout renders %v (present=%v, status %d), want the null kept", co, present, status)
	}
	if res["created_at"] != res["updated_at"] {
		t.Errorf("created_at %v != updated_at %v on create", res["created_at"], res["updated_at"])
	}

	// w-create-full: everything as given, .git stripped only for the default,
	// and the mount_path rooted under /workspace (#922).
	sess = createRepoSession(t, s, repoBody("ghp_full", map[string]any{
		"url":        repoTestURL + ".git",
		"mount_path": "/srv/checkout",
		"checkout":   map[string]any{"type": "branch", "name": "feature/x"},
	}))
	res = resourcesOf(t, sess)[0]
	wantRepoResourceFields(t, res)
	if res["url"] != repoTestURL+".git" {
		t.Errorf("url = %v, want the .git form echoed as given", res["url"])
	}
	if res["mount_path"] != "/workspace/srv/checkout" {
		t.Errorf("mount_path = %v, want /workspace/srv/checkout", res["mount_path"])
	}
	co, _ := res["checkout"].(map[string]any)
	if co["type"] != "branch" || co["name"] != "feature/x" {
		t.Errorf("checkout = %v, want the branch object echoed", res["checkout"])
	}

	// w-create-commit: the sha preserved verbatim.
	sha := strings.Repeat("0123456789abcdef", 2) + "01234567"
	sess = createRepoSession(t, s, repoBody("ghp_commit", map[string]any{
		"checkout": map[string]any{"type": "commit", "sha": sha},
	}))
	res = resourcesOf(t, sess)[0]
	co, _ = res["checkout"].(map[string]any)
	if co["type"] != "commit" || co["sha"] != sha {
		t.Errorf("checkout = %v, want the commit object echoed", res["checkout"])
	}

	// w-create-minimal continued: ".git" strips for the derived name only —
	// the stored url keeps it.
	sess = createRepoSession(t, s, repoBody("ghp_git", map[string]any{
		"url": "https://github.com/example-org/tool.git"}))
	res = resourcesOf(t, sess)[0]
	if res["mount_path"] != "/workspace/tool" {
		t.Errorf("mount_path = %v, want /workspace/tool (.git stripped)", res["mount_path"])
	}
	if res["url"] != "https://github.com/example-org/tool.git" {
		t.Errorf("url = %v, want the .git suffix kept", res["url"])
	}

	// w-multi: two repos + one file, all rendered, paths distinct. A file
	// roots under the uploads directory (#323) and a repository under
	// /workspace (#922), so the same spelling lands in two places.
	fileID := uploadOneFile(t, s, "overlay.txt")
	sess = createRepoSession(t, s,
		repoBody("ghp_a", nil),
		repoBody("ghp_b", map[string]any{"url": "https://github.com/example-org/other", "mount_path": "/proj"}),
		map[string]any{"type": "file", "file_id": fileID, "mount_path": "/proj/config.json"},
	)
	all := resourcesOf(t, sess)
	if len(all) != 3 {
		t.Fatalf("rendered %d resources, want 3", len(all))
	}
	types := map[string]int{}
	mounts := map[string]bool{}
	for _, r := range all {
		types[r["type"].(string)]++
		mounts[r["mount_path"].(string)] = true
	}
	if types["github_repository"] != 2 || types["file"] != 1 {
		t.Errorf("resource types = %v, want 2 repos + 1 file", types)
	}
	if !mounts["/workspace/proj"] || !mounts["/mnt/session/uploads/proj/config.json"] {
		t.Errorf("mounts = %v, want the repository under /workspace and the file under the uploads root", mounts)
	}
}

// TestSessionRepoMountPathRootsUnderWorkspace 🔍: a mount_path is rooted under
// /workspace as the reference roots it (#922, plan 64), echoed on create and on
// the resource list alike. Each recorded row cites its probe; the rest are
// ours, the rule carried on past what was recorded.
func TestSessionRepoMountPathRootsUnderWorkspace(t *testing.T) {
	s := newTestServer(t)
	const def = "/workspace/example-repo"
	for _, tc := range []struct{ sent, want string }{
		{"/tmp", "/workspace/tmp"},                         // 2026-09-03 batch1 idx 94
		{"/mnt/memory", "/workspace/mnt/memory"},           // batch1 idx 93
		{"/", def},                                         // batch1 idx 95
		{"/workspace/x/../y", "/workspace/y"},              // batch1 idx 96
		{"workspace/rel", "/workspace/rel"},                // batch1 idx 97
		{"/workspace", def},                                // 2026-10-13 setup[2]
		{"/workspace/", def},                               // setup[4]
		{"workspace", "/workspace/workspace"},              // setup[6]
		{"/workspaceX/repo", "/workspace/workspaceX/repo"}, // setup[8]
		{"/opt/repo", "/workspace/opt/repo"},               // setup[10]
		{"/workspace/../etc", "/workspace/etc"},            // setup[12]
		{"/workspace/sdk", "/workspace/sdk"},               // kept, as setup[18] kept /workspace/skills
		{"workspace/..", def},                              // 2026-10-15 setup[3]
		{"workspace/../x", "/workspace/x"},                 // setup[5]
		{"workspace/", "/workspace/workspace"},             // setup[7]
		{".", def},                                         // setup[10]
		{"opt/repo", "/workspace/opt/repo"},
		{"/workspace/./r", "/workspace/r"},
		{"/workspace//r/", "/workspace/r"},
		{"/mnt/session/uploads/r", "/workspace/mnt/session/uploads/r"},
		// A name that only starts with two dots climbs nowhere.
		{"..x", "/workspace/..x"},
		{"/workspace/..hidden", "/workspace/..hidden"},
	} {
		sess := createRepoSession(t, s, repoBody("g", map[string]any{"mount_path": tc.sent}))
		if got := resourcesOf(t, sess)[0]["mount_path"]; got != tc.want {
			t.Errorf("mount_path %q: echoed %v, want %q", tc.sent, got, tc.want)
		}
		status, list := s.do(http.MethodGet, "/v1/sessions/"+sess["id"].(string)+"/resources", nil)
		if data, _ := list["data"].([]any); status != http.StatusOK || len(data) != 1 ||
			data[0].(map[string]any)["mount_path"] != tc.want {
			t.Errorf("mount_path %q: listed %d %v, want %q", tc.sent, status, list["data"], tc.want)
		}
	}

	// A null one takes the default as an omitted one does (ours: the
	// reference's answer to a null is unrecorded).
	null := createRepoSession(t, s, repoBody("g", map[string]any{"mount_path": nil}))
	if got := resourcesOf(t, null)[0]["mount_path"]; got != def {
		t.Errorf("null mount_path: echoed %v, want %q", got, def)
	}

	agentID, envID := fixture(t, s)
	overlap := func(a, b string) string {
		return "Invalid `github_repository` resource: `mount_path` overlaps another resource: " + a + " and " + b + "; set distinct `mount_path` values"
	}
	other := "https://github.com/example-org/other"
	for name, tc := range map[string]struct {
		resources []any
		want      string
	}{
		// 2026-10-13 setup[14].
		"a relative climb": {[]any{repoBody("g", map[string]any{"mount_path": "../x"})},
			"Invalid `github_repository` resource: mount path \"../x\" escapes /workspace/"},
		"a deeper climb": {[]any{repoBody("g", map[string]any{"mount_path": "workspace/../../x"})},
			"Invalid `github_repository` resource: mount path \"workspace/../../x\" escapes /workspace/"},
		// The recorded sentence quotes the path; one too long to quote takes ours.
		"a climb too long to quote": {[]any{repoBody("g", map[string]any{"mount_path": "../" + strings.Repeat("x", 1024)})},
			"mount_path must resolve to a path under /workspace"},
		// setup[15] and [16]: judged on the rooted paths.
		"one path after rooting": {[]any{
			repoBody("g", map[string]any{"mount_path": "/tmp"}),
			repoBody("g", map[string]any{"url": other, "mount_path": "/workspace/tmp"})},
			overlap("/workspace/tmp", "/workspace/tmp")},
		"nested after rooting": {[]any{
			repoBody("g", map[string]any{"mount_path": "/tmp"}),
			repoBody("g", map[string]any{"url": other, "mount_path": "/workspace/tmp/sub"})},
			overlap("/workspace/tmp", "/workspace/tmp/sub")},
		"the default twice by two spellings": {[]any{
			repoBody("g", map[string]any{"mount_path": "/"}),
			repoBody("g", map[string]any{"mount_path": "/workspace"})},
			overlap(def, def)},
	} {
		t.Run(name, func(t *testing.T) {
			status, body := s.do(http.MethodPost, "/v1/sessions", map[string]any{
				"agent": agentID, "environment_id": envID, "resources": tc.resources})
			wantErrMsg(t, status, body, http.StatusBadRequest, "invalid_request_error", tc.want)
		})
	}
}

// TestSessionRepoTokenSweep is w-token-sweep 🔍: every surface a token could
// reach — the create body itself, rotation, session GET, resource GET, LIST,
// events, and the server's captured slog output — swept for both token values
// and the authorization_token key. Zero hits; any hit anywhere is a failure.
// (The SSE stream is a live tail from connect time with no history replay, so
// the events list endpoint is the stored-event surface.)
func TestSessionRepoTokenSweep(t *testing.T) {
	s := newTestServer(t)
	agentID, envID := fixture(t, s)
	const tok1 = "SWEEP-TOKEN-ONE-8f3b2c"
	const tok2 = "SWEEP-TOKEN-TWO-a91d4e"

	var logBuf syncBuf
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	sweep := func(surface string, raw []byte) {
		t.Helper()
		for _, needle := range []string{tok1, tok2, "authorization_token"} {
			if bytes.Contains(raw, []byte(needle)) {
				t.Errorf("%s leaks %q", surface, needle)
			}
		}
	}
	get := func(path string) []byte {
		t.Helper()
		res := s.doRaw(http.MethodGet, path, nil, map[string]string{"x-api-key": testKey})
		defer res.Body.Close()
		raw, err := io.ReadAll(res.Body)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		return raw
	}

	// The create 201 response body itself (the mutating response a rendering
	// defect leaks through).
	res := s.doRaw(http.MethodPost, "/v1/sessions", map[string]any{
		"agent": agentID, "environment_id": envID,
		"resources": []any{repoBody(tok1, nil)}}, map[string]string{"x-api-key": testKey})
	createRaw, err := io.ReadAll(res.Body)
	res.Body.Close()
	if err != nil || res.StatusCode != http.StatusOK {
		t.Fatalf("create: status %d, err %v", res.StatusCode, err)
	}
	sweep("create response", createRaw)

	var sess map[string]any
	mustUnmarshal(t, createRaw, &sess)
	sid := sess["id"].(string)
	rid := resourcesOf(t, sess)[0]["id"].(string)

	// The rotation 200 response body, carrying the new token's resource.
	res = s.doRaw(http.MethodPost, "/v1/sessions/"+sid+"/resources/"+rid,
		map[string]any{"authorization_token": tok2}, map[string]string{"x-api-key": testKey})
	rotRaw, err := io.ReadAll(res.Body)
	res.Body.Close()
	if err != nil || res.StatusCode != http.StatusOK {
		t.Fatalf("rotate: status %d, err %v", res.StatusCode, err)
	}
	sweep("rotation response", rotRaw)

	sweep("session GET", get("/v1/sessions/"+sid))
	sweep("resource GET", get("/v1/sessions/"+sid+"/resources/"+rid))
	sweep("resources LIST", get("/v1/sessions/"+sid+"/resources"))
	sweep("events GET", get("/v1/sessions/"+sid+"/events"))
	sweep("captured slog output", logBuf.Bytes())
}

// syncBuf is a mutex-guarded buffer for capturing slog output written from
// the handler goroutines.
type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (sb *syncBuf) Write(p []byte) (int, error) {
	sb.mu.Lock()
	defer sb.mu.Unlock()
	return sb.b.Write(p)
}

func (sb *syncBuf) Bytes() []byte {
	sb.mu.Lock()
	defer sb.mu.Unlock()
	return append([]byte(nil), sb.b.Bytes()...)
}

// TestSessionRepoCreateValidation is w-no-token, w-bad-url, w-bad-checkout,
// w-mount-climb, w-mount-bounds, w-mount-collision, w-nesting, and
// w-repo-cap 🔍: the create-time rejections, INFERRED strictness (plan 25
// decision 3) save where a recording is cited. A relative, unclean or
// reserved-looking mount_path is rooted rather than refused (#922,
// TestSessionRepoMountPathRootsUnderWorkspace).
func TestSessionRepoCreateValidation(t *testing.T) {
	s := newTestServer(t)
	agentID, envID := fixture(t, s)
	sha := strings.Repeat("ab", 20)
	tokenAtLimit := strings.Repeat("é", 4096) // 8192 bytes in UTF-8

	nineRepos := make([]any, 9)
	for i := range nineRepos {
		nineRepos[i] = repoBody("ghp_cap", map[string]any{
			"mount_path": "/workspace/r" + strings.Repeat("x", i+1)})
	}

	for name, resources := range map[string][]any{
		// w-no-token (the absent and empty token are below, in the
		// reference's words)
		"token above 8KiB":           {repoBody(strings.Repeat("t", 8193), nil)},
		"multibyte token above 8KiB": {repoBody(tokenAtLimit+"t", nil)},
		// w-bad-url
		"http scheme":            {repoBody("g", map[string]any{"url": "http://github.com/o/r"})},
		"non-github host":        {repoBody("g", map[string]any{"url": "https://gitlab.com/o/r"})},
		"owner only":             {repoBody("g", map[string]any{"url": "https://github.com/onlyowner"})},
		"garbage url":            {repoBody("g", map[string]any{"url": "not a url"})},
		"fragment url":           {repoBody("g", map[string]any{"url": repoTestURL + "#frag"})},
		"double trailing slash":  {repoBody("g", map[string]any{"url": repoTestURL + "//"})},
		"encoded trailing slash": {repoBody("g", map[string]any{"url": repoTestURL + "%2F"})},
		"slash after query":      {repoBody("g", map[string]any{"url": repoTestURL + "?/"})},
		"slash after fragment":   {repoBody("g", map[string]any{"url": repoTestURL + "#/"})},
		"slash after empty name": {repoBody("g", map[string]any{"url": "https://github.com/example-org//"})},
		"long sha":               {repoBody("g", map[string]any{"checkout": map[string]any{"type": "commit", "sha": sha + "a"}})},
		// The derived default mount is /workspace/<repo-name>; a repo segment
		// that would make it unclean, unstorable, or oversized must be
		// refused at the URL grammar, not stored (verifier findings, 2026-08-07:
		// acme/.. stored mount_path /workspace/.. — the reserved "/" in
		// disguise — and %00 reached the jsonb bind as a 500).
		"bare query url":      {repoBody("g", map[string]any{"url": repoTestURL + "?"})},
		"bare fragment url":   {repoBody("g", map[string]any{"url": repoTestURL + "#"})},
		"dotdot repo url":     {repoBody("g", map[string]any{"url": "https://github.com/acme/.."})},
		"dot repo url":        {repoBody("g", map[string]any{"url": "https://github.com/acme/."})},
		"nul repo url":        {repoBody("g", map[string]any{"url": "https://github.com/acme/%00repo"})},
		"space repo url":      {repoBody("g", map[string]any{"url": "https://github.com/acme/re%20po"})},
		"oversized repo name": {repoBody("g", map[string]any{"url": "https://github.com/acme/" + strings.Repeat("r", 1200)})},
		// w-bad-checkout
		"tag checkout":      {repoBody("g", map[string]any{"checkout": map[string]any{"type": "tag", "name": "v1"}})},
		"branch no name":    {repoBody("g", map[string]any{"checkout": map[string]any{"type": "branch"}})},
		"short sha":         {repoBody("g", map[string]any{"checkout": map[string]any{"type": "commit", "sha": "abc123"}})},
		"non-hex sha":       {repoBody("g", map[string]any{"checkout": map[string]any{"type": "commit", "sha": strings.Repeat("g", 40)}})},
		"checkout bad keys": {repoBody("g", map[string]any{"checkout": map[string]any{"type": "branch", "name": "m", "sha": sha}})},
		"unknown repo key":  {repoBody("g", map[string]any{"depth": 1})},
		// w-mount-climb: a cleaned relative path still led by ".." (its
		// recorded words are in TestSessionRepoMountPathRootsUnderWorkspace).
		"parent-climb mount": {repoBody("g", map[string]any{"mount_path": "../mnt/session/uploads/x"})},
		// w-mount-bounds: the supplied path's own length and storability. The
		// URL cases above reach the length guard through the derived default;
		// "oversized mount" drives resolveRepoMountPath directly, which is the
		// arm a caller controls. "unstorable mount" lands one layer earlier —
		// rejectNUL walks the whole decoded body (wire.go), so a NUL never
		// reaches resolveRepoMountPath's storableText — and what it pins is the
		// outcome that matters: a 400, never the #135 500 at the jsonb bind.
		// There is no invalid-UTF-8 case because JSON cannot carry one; the
		// marshaller substitutes U+FFFD before the request leaves the client.
		"oversized mount":  {repoBody("g", map[string]any{"mount_path": "/workspace/" + strings.Repeat("x", 1024)})},
		"unstorable mount": {repoBody("g", map[string]any{"mount_path": "/workspace/\x00r"})},
		// w-mount-collision and w-nesting are below, with their messages.
		// w-repo-cap
		"nine repos": nineRepos,
	} {
		status, body := s.do(http.MethodPost, "/v1/sessions", map[string]any{
			"agent": agentID, "environment_id": envID, "resources": resources})
		if status != http.StatusBadRequest {
			t.Errorf("%s: status %d, want 400 (%v)", name, status, body)
			continue
		}
		wantErr(t, status, body, http.StatusBadRequest, "invalid_request_error")
	}

	// The refusals the reference was recorded wording, in its words whole
	// (#540); where the later of two colliding elements is a file, which no
	// recording holds, the message stays ours.
	other := "https://github.com/example-org/other"
	badURL := "Invalid `github_repository` resource: invalid github_repository url: must be https://github.com/{owner}/{repo} with no .git suffix"
	overlap := func(a, b string) string {
		return "Invalid `github_repository` resource: `mount_path` overlaps another resource: " + a + " and " + b + "; set distinct `mount_path` values"
	}
	for name, tc := range map[string]struct {
		resources []any
		want      string
	}{
		// 2026-09-03 batch1 `session.create.repo-token-absent` and
		// `session.create.repo-token-empty`.
		"missing token": {[]any{map[string]any{"type": "github_repository", "url": repoTestURL}},
			"resources.0.github_repository.authorization_token: value is required"},
		"empty token": {[]any{repoBody("g", map[string]any{"url": other}), repoBody("", nil)},
			"resources.1.github_repository.authorization_token: value is required"},
		// 2026-10-15 repo-followups setup[9].
		"empty mount path": {[]any{repoBody("g", map[string]any{"url": other}), repoBody("g", map[string]any{"mount_path": ""})},
			"resources.1.github_repository.mount_path: must be at least 1 character"},
		// 2026-09-03 batch1 `session.create.repo-userinfo`, `repo-explicit-port`,
		// `repo-query-string` and `repo-tree-path`. The same session's
		// `repo-dot-git` is refused there too, and accepted here.
		"userinfo url":   {[]any{repoBody("g", map[string]any{"url": "https://TOKEN@github.com/o/r"})}, badURL},
		"explicit port":  {[]any{repoBody("g", map[string]any{"url": "https://github.com:443/o/r"})}, badURL},
		"query url":      {[]any{repoBody("g", map[string]any{"url": repoTestURL + "?token=x"})}, badURL},
		"extra segments": {[]any{repoBody("g", map[string]any{"url": repoTestURL + "/tree/main"})}, badURL},
		// w-mount-collision: 2026-09-03 batch1 `session.create.repo-same-mount-twice` and
		// `session.create.repo-same-repo-twice`.
		"repo/repo collision": {[]any{
			repoBody("g", map[string]any{"mount_path": "/workspace/same"}),
			repoBody("g", map[string]any{"url": other, "mount_path": "/workspace/same"})},
			overlap("/workspace/same", "/workspace/same")},
		"same repo twice": {[]any{repoBody("g", nil), repoBody("g", nil)},
			overlap("/workspace/example-repo", "/workspace/example-repo")},
		// w-nesting: 2026-09-03 batch1 `session.create.repo-nested-mounts`,
		// the ancestor named first.
		"nested repos": {[]any{
			repoBody("g", map[string]any{"mount_path": "/workspace/outer"}),
			repoBody("g", map[string]any{"url": other, "mount_path": "/workspace/outer/inner"})},
			overlap("/workspace/outer", "/workspace/outer/inner")},
		"nested repos, the ancestor later": {[]any{
			repoBody("g", map[string]any{"url": other, "mount_path": "/workspace/outer/inner"}),
			repoBody("g", map[string]any{"mount_path": "/workspace/outer"})},
			overlap("/workspace/outer", "/workspace/outer/inner")},
	} {
		status, body := s.do(http.MethodPost, "/v1/sessions", map[string]any{
			"agent": agentID, "environment_id": envID, "resources": tc.resources})
		if status != http.StatusBadRequest {
			t.Errorf("%s: status %d, want 400 (%v)", name, status, body)
			continue
		}
		wantErrMsg(t, status, body, http.StatusBadRequest, "invalid_request_error", tc.want)
	}

	// The caps are inclusive at the limit: a token of exactly 8 KiB and
	// exactly eight repos are accepted.
	for _, token := range []string{strings.Repeat("t", 8192), tokenAtLimit} {
		status, body := s.do(http.MethodPost, "/v1/sessions", map[string]any{
			"agent": agentID, "environment_id": envID,
			"resources": []any{repoBody(token, nil)}})
		if status != http.StatusOK {
			t.Errorf("token at 8 KiB: status %d, want 200 (%v)", status, body)
		}
	}
	status, body := s.do(http.MethodPost, "/v1/sessions", map[string]any{
		"agent": agentID, "environment_id": envID, "resources": nineRepos[:8]})
	if status != http.StatusOK {
		t.Errorf("eight repos: status %d, want 200 (%v)", status, body)
	}
}

// TestSessionRepoAcceptedGeometry is w-geometry-ok 🔍: two cross-arm
// geometries that must be ACCEPTED. Both are traps for an implementation that
// compares supplied mount_path spellings rather than stored ones — a file's
// stored path is its resolveMountPath output (#323), a repo's its
// resolveRepoMountPath output (#922) — so a 400 here is the mirror image of
// the w-nesting rejections and would go unnoticed by a matrix that only ever
// asserts refusals.
func TestSessionRepoAcceptedGeometry(t *testing.T) {
	s := newTestServer(t)
	agentID, envID := fixture(t, s)
	overlayFile := uploadOneFile(t, s, "overlay.txt")
	disjointFile := uploadOneFile(t, s, "disjoint.txt")

	for name, resources := range map[string][]any{
		// Reads as a file inside the repository's tree, but is not: the
		// repository roots at /workspace/mnt/session/uploads/r.
		"apparent overlay is disjoint": {
			repoBody("g", map[string]any{"mount_path": "/mnt/session/uploads/r"}),
			map[string]any{"type": "file", "file_id": overlayFile, "mount_path": "r/src/x"}},
		// Reads as a file sitting at an ancestor of the repo, but is not: the
		// file is stored at /mnt/session/uploads/workspace/repo, so the pair is
		// disjoint and no nesting rule applies.
		"apparent nesting is disjoint": {
			map[string]any{"type": "file", "file_id": disjointFile, "mount_path": "/workspace/repo"},
			repoBody("g", map[string]any{"mount_path": "/workspace/repo/src"})},
	} {
		status, body := s.do(http.MethodPost, "/v1/sessions", map[string]any{
			"agent": agentID, "environment_id": envID, "resources": resources})
		if status != http.StatusOK {
			t.Errorf("%s: status %d, want 200 — a rejection means a rule compared supplied spellings, not stored paths (%v)",
				name, status, body)
		}
	}
}

// TestSessionRepoRotation is w-rotate, w-rotate-bad 🔍, and w-archived-gate 🔍:
// the happy rotation (rendered resource back, updated_at bumped, ciphertext
// replaced and decryptable) and every rejection around it.
func TestSessionRepoRotation(t *testing.T) {
	s := newTestServer(t)
	fileID := uploadOneFile(t, s, "f.txt")
	sess := createRepoSession(t, s,
		repoBody("ghp_original", nil),
		map[string]any{"type": "file", "file_id": fileID})
	sid := sess["id"].(string)
	var repoRID, fileRID string
	for _, r := range resourcesOf(t, sess) {
		if r["type"] == "github_repository" {
			repoRID = r["id"].(string)
		} else {
			fileRID = r["id"].(string)
		}
	}

	rotated := strings.Repeat("é", 4096)
	status, res := s.do(http.MethodPost, "/v1/sessions/"+sid+"/resources/"+repoRID,
		map[string]any{"authorization_token": rotated})
	if status != http.StatusOK {
		t.Fatalf("rotate: status %d (%v)", status, res)
	}
	wantRepoResourceFields(t, res)
	if res["updated_at"] == res["created_at"] {
		t.Errorf("rotation did not bump updated_at (%v)", res["updated_at"])
	}

	// Storage: the ciphertext decrypts to the NEW token under the test cipher.
	var ct []byte
	var keyID string
	err := s.pool.QueryRow(context.Background(),
		`SELECT token_ciphertext, token_key_id FROM session_resource_credentials
		  WHERE resource_id = $1 AND session_id = $2`, repoRID, sid).Scan(&ct, &keyID)
	if err != nil {
		t.Fatalf("credential row: %v", err)
	}
	cipher, err := local.New(local.Config{KeyID: "test-1", Key: bytes.Repeat([]byte{7}, 32)})
	if err != nil {
		t.Fatalf("local.New: %v", err)
	}
	plain, err := cipher.Decrypt(context.Background(), ct, keyID)
	if err != nil {
		t.Fatalf("decrypt rotated token: %v", err)
	}
	if string(plain) != rotated {
		t.Error("rotated token did not round-trip at the 8 KiB limit")
	}

	// w-rotate-bad: unknown body key / empty token / a file resource's rid
	// (the established message) / unknown rid.
	for name, tc := range map[string]struct {
		rid        string
		body       any
		wantStatus int
	}{
		"unknown body key":          {repoRID, map[string]any{"authorization_token": "t", "bogus": 1}, 400},
		"empty token":               {repoRID, map[string]any{"authorization_token": ""}, 400},
		"oversized token":           {repoRID, map[string]any{"authorization_token": strings.Repeat("t", 8193)}, 400},
		"oversized multibyte token": {repoRID, map[string]any{"authorization_token": rotated + "t"}, 400},
		"file resource":             {fileRID, map[string]any{"authorization_token": "t"}, 400},
		"unknown rid":               {"sesrsc_0000000000000000000000gk", map[string]any{"authorization_token": "t"}, 404},
	} {
		status, body := s.do(http.MethodPost, "/v1/sessions/"+sid+"/resources/"+tc.rid, tc.body)
		wantType := "invalid_request_error"
		if tc.wantStatus == 404 {
			wantType = "not_found_error"
		}
		if status != tc.wantStatus {
			t.Errorf("%s: status %d, want %d (%v)", name, status, tc.wantStatus, body)
			continue
		}
		wantErr(t, status, body, tc.wantStatus, wantType)
	}

	// w-archived-gate: rotation and delete on an archived session are the
	// established archived-session error.
	if status, body := s.do(http.MethodPost, "/v1/sessions/"+sid+"/archive", nil); status != http.StatusOK {
		t.Fatalf("archive: status %d (%v)", status, body)
	}
	status, body := s.do(http.MethodPost, "/v1/sessions/"+sid+"/resources/"+repoRID,
		map[string]any{"authorization_token": "t"})
	wantErr(t, status, body, http.StatusBadRequest, "invalid_request_error")
	status, body = s.do(http.MethodDelete, "/v1/sessions/"+sid+"/resources/"+fileRID, nil)
	wantErr(t, status, body, http.StatusBadRequest, "invalid_request_error")
}

// TestSessionRepoDeleteRejected is w-delete-rejected 🔍: a repository cannot be
// removed post-create (attached-for-lifetime, INFERRED) while a file in the
// same session keeps its landed delete; the credential row survives the
// rejection and dies with the session (the cascade).
func TestSessionRepoDeleteRejected(t *testing.T) {
	s := newTestServer(t)
	fileID := uploadOneFile(t, s, "f.txt")
	sess := createRepoSession(t, s,
		repoBody("ghp_del", nil),
		map[string]any{"type": "file", "file_id": fileID})
	sid := sess["id"].(string)
	var repoRID, fileRID string
	for _, r := range resourcesOf(t, sess) {
		if r["type"] == "github_repository" {
			repoRID = r["id"].(string)
		} else {
			fileRID = r["id"].(string)
		}
	}

	status, body := s.do(http.MethodDelete, "/v1/sessions/"+sid+"/resources/"+repoRID, nil)
	wantErr(t, status, body, http.StatusBadRequest, "invalid_request_error")

	status, body = s.do(http.MethodDelete, "/v1/sessions/"+sid+"/resources/"+fileRID, nil)
	if status != http.StatusOK || body["type"] != "session_resource_deleted" {
		t.Fatalf("file delete: status %d (%v), want the deletion envelope", status, body)
	}

	credRows := func() int {
		var n int
		if err := s.pool.QueryRow(context.Background(),
			`SELECT count(*) FROM session_resource_credentials WHERE session_id = $1`, sid).Scan(&n); err != nil {
			t.Fatalf("count credentials: %v", err)
		}
		return n
	}
	if n := credRows(); n != 1 {
		t.Fatalf("credential rows after rejected delete = %d, want 1", n)
	}
	if status, body := s.do(http.MethodDelete, "/v1/sessions/"+sid, nil); status != http.StatusOK {
		t.Fatalf("session delete: status %d (%v)", status, body)
	}
	if n := credRows(); n != 0 {
		t.Errorf("credential rows after session delete = %d, want 0 (ON DELETE CASCADE)", n)
	}
}

// TestSessionRepoAddPostCreateRejected is w-add-post-create 🔍: the add
// endpoint stays file-only (the SDK types Add's body and response as the file
// variant), even for a fully valid repository object — and the file it does
// accept obeys the same ancestor rule create enforces: a post-create add must
// not land a resource above a repository's mount.
func TestSessionRepoAddPostCreateRejected(t *testing.T) {
	s := newTestServer(t)
	agentID, envID := readableFixture(t, s)
	sess := createSession(t, s, map[string]any{"agent": agentID, "environment_id": envID, "resources": []any{
		repoBody("ghp_seed", nil),
		repoBody("ghp_up", map[string]any{"url": "https://github.com/example-org/other"})}})
	sid := sess["id"].(string)
	// Create roots a repository under /workspace (#922), out of a file's
	// reach; a session stored before that holds the literal path, the one
	// this add rule still guards.
	if _, err := s.pool.Exec(t.Context(),
		`UPDATE sessions SET resources = jsonb_set(resources, '{1,mount_path}', '"/mnt/session/uploads/repo/src"') WHERE id = $1`,
		sid); err != nil {
		t.Fatal(err)
	}

	// Refused on its type before the variant is read, in the words the
	// reference refuses a memory_store with there (2026-09-02 batch2
	// `session.resources.post.memory_store`, #540).
	status, body := s.do(http.MethodPost, "/v1/sessions/"+sid+"/resources",
		repoBody("ghp_new", map[string]any{"mount_path": "/workspace/added"}))
	wantErrMsg(t, status, body, http.StatusBadRequest, "invalid_request_error",
		`Failed to parse request: type: "github_repository" is not a valid value`)

	// A file added at /mnt/session/uploads/repo (the resolved form of "repo")
	// would sit above the repo mounted at .../repo/src — the direction create
	// rejects, so add rejects it too. A file *inside* the repo's tree stays
	// the legal overlay.
	fileID := uploadOneFile(t, s, "above.txt")
	status, body = s.do(http.MethodPost, "/v1/sessions/"+sid+"/resources",
		map[string]any{"type": "file", "file_id": fileID, "mount_path": "repo"})
	wantErr(t, status, body, http.StatusBadRequest, "invalid_request_error")
	status, body = s.do(http.MethodPost, "/v1/sessions/"+sid+"/resources",
		map[string]any{"type": "file", "file_id": fileID, "mount_path": "repo/src/inside.txt"})
	if status != http.StatusOK {
		t.Errorf("overlay add: status %d, want 200 (%v)", status, body)
	}
}

// TestDeploymentRepoResourceWording: a deployment's resources run through the
// same parser as a session create's, but the reference words its refusals
// there differently (#540), on create and on update alike. Each recorded one
// is pinned whole; a refusal no recording holds keeps ours, however session
// create words it — a null or empty field among them.
func TestDeploymentRepoResourceWording(t *testing.T) {
	s := newTestServer(t)
	agentID, envID := fixture(t, s)
	deplID := createDeployment(t, s, deploymentBody(agentID, envID))["id"].(string)

	for name, tc := range map[string]struct {
		resource map[string]any
		want     string
	}{
		// 2026-09-05 batch3 `rec84.repo.bare-type`: url and token both
		// absent, the url named first.
		"bare type": {map[string]any{"type": "github_repository"}, "resources.1.url: Field required"},
		// 2026-09-05 batch3 `rec84.repo.with-url`.
		"absent token": {map[string]any{"type": "github_repository", "url": repoTestURL},
			"resources.1.authorization_token: Field required"},
		// 2026-09-05 batch3 `rec84.repo.bad-url`.
		"trailing slash": {repoBody("g", map[string]any{"url": repoTestURL + "/"}),
			"validate deployment resources: invalid GitHub repository URL: repo URL must be https://github.com/{owner}/{repo}"},
		"bad url": {repoBody("g", map[string]any{"url": "not-a-url"}),
			"validate deployment resources: invalid GitHub repository URL: repo URL must be https://github.com/{owner}/{repo}"},
		"empty token": {repoBody("", nil), "authorization_token is required"},
		"null url":    {map[string]any{"type": "github_repository", "url": nil, "authorization_token": "g"}, "url is required"},
	} {
		t.Run(name, func(t *testing.T) {
			// The refused element sits at index 1, behind a valid one.
			resources := []any{repoBody("g", map[string]any{"url": "https://github.com/example-org/other"}), tc.resource}
			body := deploymentBody(agentID, envID)
			body["resources"] = resources
			status, res := s.do(http.MethodPost, "/v1/deployments", body)
			wantErrMsg(t, status, res, http.StatusBadRequest, "invalid_request_error", tc.want)
			status, res = s.do(http.MethodPost, "/v1/deployments/"+deplID, map[string]any{"resources": resources})
			wantErrMsg(t, status, res, http.StatusBadRequest, "invalid_request_error", tc.want)
		})
	}
}

// TestAnEmptyMountPathIsRefusedOnEveryRoute: the spec bounds a resource's
// mount_path to at least 1 character on every route that takes one (checked
// against anthropic-sdk-go v1.70.1 — spec
// components.schemas.BetaManagedAgentsGitHubRepositoryResourceParams.properties.mount_path,
// checked against anthropic-sdk-go v1.70.1 — spec
// components.schemas.BetaManagedAgentsFileResourceParams.properties.mount_path).
// Session create's refusal of a
// repository's is the reference's recorded sentence
// (TestSessionRepoCreateValidation); every other route and arm takes ours, as
// no recording holds theirs.
func TestAnEmptyMountPathIsRefusedOnEveryRoute(t *testing.T) {
	s := newTestServer(t)
	agentID, envID := fixture(t, s)
	const want = "mount_path must be at least 1 character"
	file := map[string]any{"type": "file", "file_id": uploadOneFile(t, s, "f.txt"), "mount_path": ""}
	repo := repoBody("g", map[string]any{"mount_path": ""})
	deplID := createDeployment(t, s, deploymentBody(agentID, envID))["id"].(string)
	sess := createSession(t, s, map[string]any{"agent": agentID, "environment_id": envID})

	for name, resource := range map[string]map[string]any{"a repository": repo, "a file": file} {
		t.Run("deployment, "+name, func(t *testing.T) {
			body := deploymentBody(agentID, envID)
			body["resources"] = []any{resource}
			status, res := s.do(http.MethodPost, "/v1/deployments", body)
			wantErrMsg(t, status, res, http.StatusBadRequest, "invalid_request_error", want)
			status, res = s.do(http.MethodPost, "/v1/deployments/"+deplID, map[string]any{"resources": []any{resource}})
			wantErrMsg(t, status, res, http.StatusBadRequest, "invalid_request_error", want)
		})
	}
	status, res := s.do(http.MethodPost, "/v1/sessions", map[string]any{
		"agent": agentID, "environment_id": envID, "resources": []any{file}})
	wantErrMsg(t, status, res, http.StatusBadRequest, "invalid_request_error", want)
	status, res = s.do(http.MethodPost, "/v1/sessions/"+sess["id"].(string)+"/resources", file)
	wantErrMsg(t, status, res, http.StatusBadRequest, "invalid_request_error", want)
}

// TestSessionRepoCreateWithoutCipher is w-no-cipher 🔍: a deployment with no
// secrets cipher refuses a repo-bearing create — nothing is stored, encrypted
// or otherwise. Files keep working on the same server.
func TestSessionRepoCreateWithoutCipher(t *testing.T) {
	s := newTestServerWithCipher(t, nil)
	agentID, envID := fixture(t, s)

	status, body := s.do(http.MethodPost, "/v1/sessions", map[string]any{
		"agent": agentID, "environment_id": envID,
		"resources": []any{repoBody("ghp_x", nil)}})
	wantErr(t, status, body, http.StatusInternalServerError, "api_error")

	var sessions int
	if err := s.pool.QueryRow(context.Background(),
		`SELECT count(*) FROM sessions`).Scan(&sessions); err != nil {
		t.Fatalf("count sessions: %v", err)
	}
	if sessions != 0 {
		t.Errorf("sessions after refused create = %d, want 0", sessions)
	}

	fileID := uploadOneFile(t, s, "still-works.txt")
	sess := createSession(t, s, map[string]any{
		"agent": agentID, "environment_id": envID,
		"resources": []any{map[string]any{"type": "file", "file_id": fileID}}})
	if sess["id"] == nil {
		t.Fatalf("file-only create failed on the cipher-less server: %v", sess)
	}
}

// 2026-09-03 batch1 #80 accepted the trailing slash. Keep the local
// .git spelling in the stored URL and drop it only for the default mount.
func TestSessionRepoTrailingSlash(t *testing.T) {
	s := newTestServer(t)
	for name, suffix := range map[string]string{"plain": "", "git": ".git"} {
		t.Run(name, func(t *testing.T) {
			url := repoTestURL + suffix
			session := createRepoSession(t, s, repoBody("write-only", map[string]any{"url": url + "/"}))
			path := "/v1/sessions/" + session["id"].(string)
			status, read := s.do(http.MethodGet, path, nil)
			if status != http.StatusOK {
				t.Fatalf("read session: %d", status)
			}
			status, list := s.do(http.MethodGet, path+"/resources", nil)
			if status != http.StatusOK {
				t.Fatalf("list mounts: %d", status)
			}
			for _, rows := range [][]map[string]any{resourcesOf(t, session), resourcesOf(t, read), listData(t, list)} {
				if len(rows) != 1 {
					t.Fatalf("got %d mounts, want one", len(rows))
				}
				r := rows[0]
				wantRepoResourceFields(t, r)
				wantNoFields(t, r, "authorization_token")
				if r["url"] != url || r["mount_path"] != "/workspace/example-repo" {
					t.Errorf("mount %v URL %v, want %s", r["mount_path"], r["url"], url)
				}
			}
		})
	}
}
