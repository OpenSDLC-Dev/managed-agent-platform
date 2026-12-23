package api_test

import (
	"encoding/base64"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"

	sdk "github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
)

// listLabel turns a request path into a subtest name. "/" is testing's own
// subtest separator, so a path used verbatim reports as a nest several levels
// deep with a generated parent id inside it — which -run cannot address and a
// CI failure line cannot be read from.
func listLabel(path string) string {
	return strings.ReplaceAll(strings.TrimPrefix(path, "/v1/"), "/", "_")
}

// foreignKindCursors is dreams_test.go's foreignCursors without its one
// direction arm: a prev-direction time cursor is a foreign thing to a
// unidirectional list but a perfectly good cursor on the sessions list, the one
// list that paginates backwards. Derived rather than listed, so a kind added to
// the grammar later is covered here by having been added there.
var foreignKindCursors = func() map[string]string {
	m := maps.Clone(foreignCursors)
	delete(m, "prev time")
	return m
}()

// TestTimeKeyedListsRejectForeignCursors: a cursor belonging to one of the
// three lists ordered by something other than (created_at, id) is the
// reference's 400 on every list ordered by it, never a 200 page (#534).
//
// The failure it guards is quiet, which is why it is a case per list rather
// than one for the predicate. A foreign cursor decodes to a zero time and an
// empty id — a legal keyset position — so binding it answers 200 with a page
// that looks ordinary. The unidirectional lists compare `<` and report
// end-of-history; the sessions list compares `>` on its ascending arm and
// serves the whole first page as though no cursor had been sent. Two different
// wrong answers from one bug, neither recognisable from outside as a bug.
func TestTimeKeyedListsRejectForeignCursors(t *testing.T) {
	s := newTestServer(t)
	agentID, envID := fixture(t, s)
	sessionID := createSession(t, s, map[string]any{"agent": agentID, "environment_id": envID})["id"].(string)
	storeID := createMemoryStore(t, s, "cursor-store")
	vaultID := createVault(t, s, "cursor-vault")
	skillID := s.createSkill(t)["id"].(string)

	// Every unidirectional list whose keyset is (created_at, id), against all
	// four arms — the three foreign kinds and a backwards time cursor, which
	// these lists do not serve either. The memories list is one when it has no
	// depth; at depth=1 it pages by path (TestMemoryListPrefixAndDepth). The
	// nested ones carry a real parent because most of those handlers resolve
	// it before they reach the cursor, so a made-up id would answer 404 and
	// prove nothing about the guard. The threads list is the exception,
	// checking the cursor first; it takes a real session anyway rather than
	// making the table depend on which order a handler happens to use.
	for _, path := range []string{
		"/v1/agents",
		"/v1/environments",
		"/v1/files",
		"/v1/sessions/" + sessionID + "/threads",
		"/v1/deployments",
		"/v1/deployment_runs",
		"/v1/dreams",
		"/v1/memory_stores",
		"/v1/memory_stores/" + storeID + "/memories",
		"/v1/memory_stores/" + storeID + "/memory_versions",
		"/v1/skills",
		"/v1/skills/" + skillID + "/versions",
		"/v1/vaults",
		"/v1/vaults/" + vaultID + "/credentials",
	} {
		for name, cur := range foreignCursors {
			t.Run(listLabel(path)+"_"+name, func(t *testing.T) {
				status, res := s.do(http.MethodGet, path+"?page="+url.QueryEscape(cur), nil)
				wantErr(t, status, res, http.StatusBadRequest, "invalid_request_error")
			})
		}
	}

	// The memories list words all four as the reference words a cursor from
	// its other depth (#979). TestPageTokenRefusalWords pins the other lists
	// that have recorded words.
	for name, cur := range foreignCursors {
		t.Run("memories_words_"+name, func(t *testing.T) {
			status, res := s.do(http.MethodGet, "/v1/memory_stores/"+storeID+"/memories?page="+url.QueryEscape(cur), nil)
			wantErrMsg(t, status, res, http.StatusBadRequest, "invalid_request_error",
				"page token does not match this request's parameters or API version; restart pagination from the first page")
		})
	}

	// The sessions list takes ?order= and paginates both ways, so it gets the
	// three kinds on both arms and not the backwards cursor, which it serves.
	// Its ascending arm is the one that answered with a full first page rather
	// than an empty one, so a fix that only ever produced "no rows" would pass
	// everywhere above and fail here.
	for _, order := range []string{"asc", "desc"} {
		for name, cur := range foreignKindCursors {
			t.Run("sessions_order="+order+"_"+name, func(t *testing.T) {
				status, res := s.do(http.MethodGet,
					"/v1/sessions?order="+order+"&page="+url.QueryEscape(cur), nil)
				wantErr(t, status, res, http.StatusBadRequest, "invalid_request_error")
			})
		}
	}
}

// TestPageTokenRefusalWords pins the words the reference was recorded giving,
// list by list, for a page token the list cannot use (2026-10-24
// tool-name-page-tokens setup.json; #983). It words two cases apart: a token
// that does not decode, and a token another list minted. Real cross-list
// tokens and their recorded messages are covered by TestPageTokensBindToTheirList.
func TestPageTokenRefusalWords(t *testing.T) {
	s := newTestServer(t)
	agentID, envID := fixture(t, s)
	createAgent(t, s, map[string]any{"name": "second", "model": "claude-opus-4-8"})
	sessionID := createSession(t, s, map[string]any{"agent": agentID, "environment_id": envID})["id"].(string)
	storeID := createMemoryStore(t, s, "token-words")
	events := "/v1/sessions/" + sessionID + "/events"
	threadEvents := "/v1/sessions/" + sessionID + "/threads/" + domain.PrimaryThreadID(domain.ID(sessionID)).String() + "/events"
	memories := "/v1/memory_stores/" + storeID + "/memories"

	const (
		cursorWords   = "invalid page cursor"
		tokenWords    = "invalid page token"
		otherEndpoint = "page token is not valid for this endpoint"
		emptyCursor   = "page token contains empty cursor"
		mismatch      = "page token does not match this request's parameters or API version; restart pagination from the first page"
	)

	// A token that does not decode: idx 27–30 and 46–48, each `page=bogus`. A
	// bad limit beside it is still the limit's refusal, which tells the two
	// apart on the lists that reword the token's.
	const badLimit = "limit must be an integer between 1 and 100"
	for _, c := range []struct{ name, list, want string }{
		{"agents", "/v1/agents?", cursorWords},
		{"sessions", "/v1/sessions?", cursorWords},
		{"events", events + "?", cursorWords},
		{"memory_stores", "/v1/memory_stores?", tokenWords},
		{"memories", memories + "?", tokenWords},
		{"memories_depth", memories + "?depth=1&", tokenWords},
		{"skills", "/v1/skills?", "page is not a valid page token."},
		{"memory_stores_bad_limit", "/v1/memory_stores?limit=0&", badLimit},
		{"memories_bad_limit", memories + "?limit=0&", badLimit},
	} {
		t.Run("bogus_"+c.name, func(t *testing.T) {
			status, res := s.do(http.MethodGet, c.list+"page=bogus", nil)
			wantErrMsg(t, status, res, http.StatusBadRequest, "invalid_request_error", c.want)
		})
	}
	// A time cursor whose id no row could hold is refused while the page is
	// parsed too, so it takes the same words (#135).
	unstorable := url.QueryEscape(base64.RawURLEncoding.EncodeToString([]byte("k3|default|memory_stores|n|t|1|a\x00b")))
	for _, list := range []string{"/v1/memory_stores", memories} {
		status, res := s.do(http.MethodGet, list+"?page="+unstorable, nil)
		wantErrMsg(t, status, res, http.StatusBadRequest, "invalid_request_error", tokenWords)
	}
	// No list mints a backwards sequence cursor, so the events lists take one
	// as a token that does not decode.
	backwardsSeq := url.QueryEscape(base64.RawURLEncoding.EncodeToString([]byte("k3|default|session_events|p|s|a|1|sthr_abc|sevt_abc")))
	for _, list := range []string{events, threadEvents} {
		status, res := s.do(http.MethodGet, list+"?page="+backwardsSeq, nil)
		wantErrMsg(t, status, res, http.StatusBadRequest, "invalid_request_error", cursorWords)
	}

	// Another list's token. Idx 55 sent the agents list's forward token to a
	// session's events, which page by sequence, so here it is the recorded probe
	// itself.
	status, res := s.do(http.MethodGet, "/v1/agents?limit=1", nil)
	if status != http.StatusOK {
		t.Fatalf("agents list: status %d (%v)", status, res)
	}
	agentsToken := wantCursor(t, res)
	status, res = s.do(http.MethodGet, events+"?limit=1&page="+url.QueryEscape(agentsToken), nil)
	wantErrMsg(t, status, res, http.StatusBadRequest, "invalid_request_error", otherEndpoint)
	// The thread events list shares the handler but was not recorded, so it
	// keeps this platform's words.
	status, res = s.do(http.MethodGet, threadEvents+"?page="+url.QueryEscape(agentsToken), nil)
	wantErrMsg(t, status, res, http.StatusBadRequest, "invalid_request_error", cursorWords)

	// Keep the foreign-kind checks too. Recorded source/target pairs override
	// the existing fallback for a kind the target cannot use.
	for _, c := range []struct {
		name, list, want string
		curs             map[string]string
	}{
		{"agents", "/v1/agents?", emptyCursor, map[string]string{
			"prev time": foreignCursors["prev time"],
		}}, // idx 54
		{"agents_events_and_versions", "/v1/agents?", otherEndpoint, map[string]string{
			"seq": foreignCursors["seq"], "version": foreignCursors["version"],
		}},
		{"agents_memories", "/v1/agents?", "unsupported page token version 10", map[string]string{
			"path": foreignCursors["path"],
		}},
		{"memory_stores", "/v1/memory_stores?", mismatch, foreignCursors}, // idx 42
		{"sessions", "/v1/sessions?", otherEndpoint, foreignKindCursors},  // idx 41
		{"sessions_asc", "/v1/sessions?order=asc&", otherEndpoint, foreignKindCursors},
		{"events", events + "?", otherEndpoint, map[string]string{
			"version": foreignCursors["version"], "path": foreignCursors["path"], "prev time": foreignCursors["prev time"],
		}}, // idx 55
	} {
		for name, cur := range c.curs {
			t.Run("foreign_"+c.name+"_"+name, func(t *testing.T) {
				status, res := s.do(http.MethodGet, c.list+"page="+url.QueryEscape(cur), nil)
				wantErrMsg(t, status, res, http.StatusBadRequest, "invalid_request_error", c.want)
			})
		}
	}
}

// TestWorkListRejectsForeignCursors is the same guard on the one time-keyed
// list behind the worker wire, which authenticates with an environment key
// rather than the management key and so cannot ride the table above.
func TestWorkListRejectsForeignCursors(t *testing.T) {
	s := newTestServer(t)
	envID, _, key := selfHostedWorker(t, s, "ek-cursor")
	for name, cur := range foreignCursors {
		t.Run(name, func(t *testing.T) {
			res, body, _ := s.workReq(t, http.MethodGet,
				"/v1/environments/"+envID+"/work?page="+url.QueryEscape(cur), key, nil)
			wantErr(t, res.StatusCode, body, http.StatusBadRequest, "invalid_request_error")
		})
	}
}

// listEnvelope is what a list's last page carries besides data (#676).
type listEnvelope int

const (
	omitsNext    listEnvelope = iota // nothing: next_page appears only when a page follows
	nullNext                         // "next_page": null
	filesNext                        // filePageJSON's four keys, next_page null among them
	memoriesNext                     // omitsNext plus the recorded "prefixes": []
	adminKeyIDs                      // first_id, last_id and has_more
)

// listRoutes classifies every list route server.go registers, keyed by the
// pattern it registers. TestListRoutesAreClassified holds the two to each
// other, so a list added later fails until it is classified here.
var listRoutes = map[string]listEnvelope{
	auditKeysPath:                            adminKeyIDs,
	"/v1/agents":                             omitsNext,
	"/v1/agents/{id}/versions":               omitsNext,
	"/v1/environments":                       nullNext,
	"/v1/environments/{id}/work":             nullNext,
	"/v1/deployments":                        omitsNext,
	"/v1/deployment_runs":                    omitsNext,
	"/v1/sessions":                           omitsNext,
	"/v1/sessions/{id}/events":               omitsNext,
	"/v1/sessions/{id}/threads":              omitsNext,
	"/v1/sessions/{id}/threads/{tid}/events": omitsNext,
	"/v1/sessions/{id}/resources":            omitsNext,
	"/v1/vaults":                             omitsNext,
	"/v1/vaults/{id}/credentials":            omitsNext,
	"/v1/skills":                             nullNext,
	"/v1/skills/{id}/versions":               nullNext,
	"/v1/files":                              filesNext,
	"/v1/memory_stores":                      omitsNext,
	"/v1/memory_stores/{id}/memories":        memoriesNext,
	"/v1/memory_stores/{id}/memory_versions": omitsNext,
	"/v1/dreams":                             omitsNext,
}

// TestListRoutesAreClassified reads server.go's registrations rather than a
// running mux, which cannot be enumerated: every `GET /v1/…` served by a
// list* handler must be in listRoutes, and listRoutes must name nothing else.
func TestListRoutesAreClassified(t *testing.T) {
	registered := registeredLists(t, "server.go")
	for pattern := range registered {
		if _, ok := listRoutes[pattern]; !ok {
			t.Errorf("list route %s has no terminal envelope in listRoutes", pattern)
		}
	}
	for pattern := range listRoutes {
		if !registered[pattern] {
			t.Errorf("listRoutes names %s, which server.go does not register as a list", pattern)
		}
	}
}

// registeredLists parses a file and returns the pattern of every call that
// takes a `"GET /v1/…"` string literal and, anywhere among its arguments, a
// function or method named list* — so a handler wrapped in noStore, roleGate or
// any other call, or held in a variable named list*, still counts. The two
// console lists (the environment-key and API-key listings) are left out on
// purpose: their paths are built from constants, not literals, and they page
// with the console's offset envelope rather than next_page.
func registeredLists(t *testing.T, file string) map[string]bool {
	t.Helper()
	f, err := parser.ParseFile(token.NewFileSet(), file, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]bool{}
	ast.Inspect(f, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		pattern := ""
		for _, arg := range call.Args {
			if lit, ok := arg.(*ast.BasicLit); ok && lit.Kind == token.STRING {
				if v, err := strconv.Unquote(lit.Value); err == nil && strings.HasPrefix(v, "GET /v1/") {
					pattern = strings.TrimPrefix(v, "GET ")
				}
			}
		}
		if pattern == "" {
			return true
		}
		for _, arg := range call.Args {
			ast.Inspect(arg, func(n ast.Node) bool {
				var name string
				switch x := n.(type) {
				case *ast.SelectorExpr:
					name = x.Sel.Name
				case *ast.Ident:
					name = x.Name
				}
				if strings.HasPrefix(name, "list") {
					out[pattern] = true
				}
				return true
			})
		}
		return true
	})
	return out
}

// Vary only the direction or key type on a real continuation. A foreign list
// or workspace would reject the request before testing either constraint.
func checkPagePositions(t *testing.T, token string, bidirectional bool, read func(string) (int, map[string]any)) {
	t.Helper()
	raw, err := base64.RawURLEncoding.DecodeString(token)
	fields := strings.SplitN(string(raw), "|", 6)
	if err != nil || len(fields) != 6 || fields[0] != "k3" || fields[3] != "n" {
		t.Fatalf("expected a forward k3 cursor, got %q", token)
	}
	prefix := strings.Join(fields[:3], "|") + "|"
	send := func(direction, position string) (int, map[string]any) {
		raw := prefix + direction + "|" + position
		return read(base64.RawURLEncoding.EncodeToString([]byte(raw)))
	}
	t.Run("reverse", func(t *testing.T) {
		status, body := send("p", fields[4]+"|"+fields[5])
		if bidirectional {
			// The first forward page ends at the first row. Nothing precedes it.
			if status != http.StatusOK || len(listData(t, body)) != 0 {
				t.Fatalf("before first row: HTTP %d, got %v", status, body)
			}
			return
		}
		wantErr(t, status, body, http.StatusBadRequest, "invalid_request_error")
	})
	for name, key := range map[string]string{
		"time":     "t|1|sesn_abc",
		"version":  "v|1",
		"sequence": "s|a|1|sthr_abc|sevt_abc",
		"path":     "m|L2E", // /a
	} {
		if strings.HasPrefix(key, fields[4]+"|") {
			continue
		}
		t.Run("wrong_"+name, func(t *testing.T) {
			status, body := send("n", key)
			// Without the sequence check, a missing thread ID still yields a
			// 400 but blames the thread instead of the malformed position.
			switch fields[2] {
			case "session_events":
				wantErrMsg(t, status, body, http.StatusBadRequest, "invalid_request_error", "page token is not valid for this endpoint")
			case "thread_events":
				wantErrMsg(t, status, body, http.StatusBadRequest, "invalid_request_error", "invalid page cursor")
			default:
				wantErr(t, status, body, http.StatusBadRequest, "invalid_request_error")
			}
		})
	}
}

// TestListTerminalPageEnvelope pins next_page route by route, because the
// reference keeps two envelopes (#676): most lists omit the key on their last
// page and five send an explicit null. Every list holds at least two rows, and
// is read whole and then walked one row per page: each page before the last
// must carry a cursor, and the last must be exactly its route's envelope — so
// a cursor dropped mid-walk fails, and so does one minted on a last page that
// happens to be full.
func TestListTerminalPageEnvelope(t *testing.T) {
	s := newTestServer(t)
	auditHeaders := asBearer(issueCLITokens(t, s, "org:admin")["access_token"].(string))
	issueAPIKey(t, s, map[string]any{"name": "pagination fixture"})
	agentID, envID := fixture(t, s)
	if status, res := s.do(http.MethodPost, "/v1/agents/"+agentID, map[string]any{"version": 1, "name": "v2"}); status != http.StatusOK {
		t.Fatalf("second agent version: %d %v", status, res)
	}
	sessionID := createSession(t, s, map[string]any{"agent": agentID, "environment_id": envID})["id"].(string)
	sendEvents(t, s, sessionID, userMessage("one"), userMessage("two"))
	insertChild(t, s, sessionID, "idle")
	primaryID := domain.PrimaryThreadID(domain.ID(sessionID)).String()
	fileA, fileB := uploadOneFile(t, s, "a"), uploadOneFile(t, s, "b")
	resourceSession := createSession(t, s, map[string]any{"agent": agentID, "environment_id": envID, "resources": []any{
		map[string]any{"type": "file", "file_id": fileA, "mount_path": "/a"},
		map[string]any{"type": "file", "file_id": fileB, "mount_path": "/b"},
	}})["id"].(string)
	deploymentID := createDeployment(t, s, deploymentBody(agentID, envID))["id"].(string)
	createDeployment(t, s, deploymentBody(agentID, envID))
	runDeployment(t, s, deploymentID)
	runDeployment(t, s, deploymentID)
	storeID := createMemoryStore(t, s, "envelope-store")
	createMemory(t, s, storeID, "/a.md", "a")
	createMemory(t, s, storeID, "/b.md", "b")
	dreamStore, dreamSessions := createDreamInputs(t, s, 1)
	createDream(t, s, dreamBody(dreamStore, dreamSessions))
	createDream(t, s, dreamBody(dreamStore, dreamSessions))
	vaultID := createVault(t, s, "envelope-vault")
	createVault(t, s, "envelope-vault-2")
	createCredential(t, s, vaultID, envVarAuth("A"))
	createCredential(t, s, vaultID, envVarAuth("B"))
	skillID := s.createSkill(t)["id"].(string)
	s.createSkill(t)
	ct, form := skillForm(t, nil, []upFile{{name: "financial-skill/SKILL.md", content: testSkillMD}})
	if status, res := s.doForm(http.MethodPost, "/v1/skills/"+skillID+"/versions", ct, form); status != http.StatusOK {
		t.Fatalf("second skill version: %d %v", status, res)
	}
	workEnvID, _, key := selfHostedWorker(t, s, "ek-envelope")
	enqueueToolExec(t, s, agentID, workEnvID)
	enqueueToolExec(t, s, agentID, workEnvID)

	paths := map[string]string{
		auditKeysPath:                            auditKeysPath,
		"/v1/agents":                             "/v1/agents",
		"/v1/agents/{id}/versions":               "/v1/agents/" + agentID + "/versions",
		"/v1/environments":                       "/v1/environments",
		"/v1/environments/{id}/work":             "/v1/environments/" + workEnvID + "/work",
		"/v1/deployments":                        "/v1/deployments",
		"/v1/deployment_runs":                    "/v1/deployment_runs",
		"/v1/sessions":                           "/v1/sessions",
		"/v1/sessions/{id}/events":               "/v1/sessions/" + sessionID + "/events",
		"/v1/sessions/{id}/threads":              "/v1/sessions/" + sessionID + "/threads",
		"/v1/sessions/{id}/threads/{tid}/events": "/v1/sessions/" + sessionID + "/threads/" + primaryID + "/events",
		"/v1/sessions/{id}/resources":            "/v1/sessions/" + resourceSession + "/resources",
		"/v1/vaults":                             "/v1/vaults",
		"/v1/vaults/{id}/credentials":            "/v1/vaults/" + vaultID + "/credentials",
		"/v1/skills":                             "/v1/skills",
		"/v1/skills/{id}/versions":               "/v1/skills/" + skillID + "/versions",
		"/v1/files":                              "/v1/files",
		"/v1/memory_stores":                      "/v1/memory_stores",
		"/v1/memory_stores/{id}/memories":        "/v1/memory_stores/" + storeID + "/memories",
		"/v1/memory_stores/{id}/memory_versions": "/v1/memory_stores/" + storeID + "/memory_versions",
		"/v1/dreams":                             "/v1/dreams",
	}
	read := func(pattern, path string) (int, map[string]any) {
		switch pattern {
		case auditKeysPath:
			return s.decode(s.doRaw(http.MethodGet, path, nil, auditHeaders))
		case "/v1/environments/{id}/work":
			return s.decode(s.doRaw(http.MethodGet, path, nil, asBearer(key)))
		default:
			return s.do(http.MethodGet, path, nil)
		}
	}
	get := func(t *testing.T, pattern, path string) map[string]any {
		t.Helper()
		status, body := read(pattern, path)
		if status != http.StatusOK {
			t.Fatalf("GET %s: %d %v", path, status, body)
		}
		return body
	}
	checkPage := func(t *testing.T, env listEnvelope, body map[string]any, prev, more bool) {
		t.Helper()
		keys := []string{"data"}
		if prev {
			keys = append(keys, "prev_page")
			if token, _ := body["prev_page"].(string); token == "" {
				t.Error("missing previous page cursor")
			}
		}
		if env == memoriesNext {
			keys = append(keys, "prefixes")
			wantEmptyPrefixes(t, body)
		}
		if env == filesNext || env == adminKeyIDs {
			keys = append(keys, "has_more", "first_id", "last_id")
			rows := listData(t, body)
			if body["first_id"] != rows[0]["id"] || body["last_id"] != rows[len(rows)-1]["id"] {
				t.Errorf("first_id and last_id must match the page boundaries")
			}
			if body["has_more"] != more {
				t.Errorf("has_more = %v, want %v", body["has_more"], more)
			}
		}
		if env == nullNext || env == filesNext || (more && env != adminKeyIDs) {
			keys = append(keys, "next_page")
			if !more && body["next_page"] != nil {
				t.Errorf("last page next_page = %v, want null", body["next_page"])
			}
		}
		wantExactKeys(t, body, keys...)
	}

	for pattern, env := range listRoutes {
		t.Run(listLabel(pattern), func(t *testing.T) {
			path, ok := paths[pattern]
			if !ok {
				t.Fatalf("no fixture path for %s", pattern)
			}
			whole := get(t, pattern, path)
			all := listData(t, whole)
			n := len(all)
			if n < 2 || n >= 20 {
				t.Fatalf("the fixture holds %d rows, want 2 to 19 so the default page is the last", n)
			}
			checkPage(t, env, whole, false, false)
			query := path + "?limit=1"
			for i, want := range all {
				body := get(t, pattern, query)
				rows := listData(t, body)
				if len(rows) != 1 {
					t.Fatalf("page %d of %d holds %d rows, want 1", i+1, n, len(rows))
				}
				// Agent versions share the agent ID.
				got := rows[0]
				if id, _ := got["id"].(string); id == "" || id != want["id"] || got["version"] != want["version"] {
					t.Fatalf("page %d got (%v, %v), want (%v, %v)", i+1, id, got["version"], want["id"], want["version"])
				}
				more := i+1 < n
				checkPage(t, env, body, pattern == "/v1/sessions" && i > 0, more)
				if !more {
					break
				}
				if env == adminKeyIDs {
					lastID, _ := body["last_id"].(string)
					if lastID == "" {
						t.Fatal("missing Admin API key cursor before the terminal page")
					}
					query = path + "?limit=1&after_id=" + url.QueryEscape(lastID)
				} else {
					token := wantCursor(t, body)
					if i == 0 && pattern != "/v1/sessions/{id}/resources" {
						checkPagePositions(t, token, pattern == "/v1/sessions", func(v string) (int, map[string]any) {
							return read(pattern, path+"?limit=1&page="+v)
						})
					}
					query = path + "?limit=1&page=" + url.QueryEscape(token)
				}
			}
		})
	}
}

// TestSDKPagersEndOnEitherTerminalEnvelope is the compatibility half of #676:
// the typed SDK's pagers read an omitted next_page and a null one alike, as the
// end of the list. Each walk crosses a cursor page into a terminal one — the
// agents list (PageCursor) and the sessions list (BidirectionalPageCursor)
// omitting the key, the environments list sending null, and the memories list
// omitting it beside the recorded "prefixes": [], which the SDK does not model
// and so files under JSON.ExtraFields.
func TestSDKPagersEndOnEitherTerminalEnvelope(t *testing.T) {
	s := newTestServer(t)
	client := sdk.NewClient(option.WithoutEnvironmentDefaults(), option.WithBaseURL(s.url), option.WithAPIKey(testKey))
	storeID := createMemoryStore(t, s, "sdk-pager")
	var sessionIDs []string
	for i := range 3 {
		agentID, envID := fixture(t, s)
		sess := createSession(t, s, map[string]any{"agent": agentID, "environment_id": envID})
		sessionIDs = append(sessionIDs, sess["id"].(string))
		createMemory(t, s, storeID, fmt.Sprintf("/m%d.md", i), "x")
	}
	stampCreatedAt(t, s, "sessions", sessionIDs...)
	walk := func(name string, pager interface {
		Next() bool
		Err() error
	}) {
		t.Helper()
		n := 0
		for pager.Next() {
			if n++; n > 3 {
				t.Fatalf("%s: the walk read past the last row", name)
			}
		}
		if err := pager.Err(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if n != 3 {
			t.Errorf("%s: walked %d rows, want 3", name, n)
		}
	}
	ctx := t.Context()
	walk("agents", client.Beta.Agents.ListAutoPaging(ctx, sdk.BetaAgentListParams{Limit: sdk.Int(2)}))
	walk("sessions", client.Beta.Sessions.ListAutoPaging(ctx, sdk.BetaSessionListParams{Limit: sdk.Int(2)}))
	walk("environments", client.Beta.Environments.ListAutoPaging(ctx, sdk.BetaEnvironmentListParams{Limit: sdk.Int(2)}))
	walk("memories", client.Beta.MemoryStores.Memories.ListAutoPaging(ctx, storeID, sdk.BetaMemoryStoreMemoryListParams{Limit: sdk.Int(2)}))

	// Enter the middle page from both directions. Each time, try both
	// continuing and turning back. The SDK auto-pager follows only next_page.
	route := []int{2, 1, 2, 1, 0, 1, 0, 1, 2}
	params := sdk.BetaSessionListParams{Limit: sdk.Int(1)}
	for step, i := range route {
		p, err := client.Beta.Sessions.List(ctx, params)
		if err != nil {
			t.Fatal(err)
		}
		if len(p.Data) != 1 || p.Data[0].ID != sessionIDs[i] {
			t.Fatalf("step %d: want session %s", step, sessionIDs[i])
		}
		if (p.PrevPage != "") != (i < 2) || (p.NextPage != "") != (i > 0) {
			t.Fatalf("step %d: unexpected cursors next=%q prev=%q", step, p.NextPage, p.PrevPage)
		}
		if step+1 == len(route) {
			break
		}
		if route[step+1] < i {
			params.Page = sdk.String(p.NextPage)
		} else {
			params.Page = sdk.String(p.PrevPage)
		}
	}

	page, err := client.Beta.MemoryStores.Memories.List(ctx, storeID, sdk.BetaMemoryStoreMemoryListParams{})
	if err != nil {
		t.Fatal(err)
	}
	if f, ok := page.JSON.ExtraFields["prefixes"]; !ok || f.Raw() != "[]" {
		t.Errorf("typed memories page ExtraFields[prefixes] = %q (present %v), want the recorded []", f.Raw(), ok)
	}
}
