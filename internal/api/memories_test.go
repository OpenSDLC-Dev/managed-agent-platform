package api_test

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/memsync"
)

// The memory wire surface (plan 36 slice 2, #52): shapes per the SDK's
// BetaManagedAgentsMemory and BetaManagedAgentsMemoryPrefix (checked against
// anthropic-sdk-go v1.70.1 — betamemorystorememory.go BetaManagedAgentsMemory
// and BetaManagedAgentsMemoryPrefix), rules per the spec the SDK is generated
// from (the occupancy 409, checked against
// anthropic-sdk-go v1.70.1 — spec
// components.schemas.BetaManagedAgentsCreateMemoryParams; the no-op update,
// checked against anthropic-sdk-go v1.70.1 — spec
// components.schemas.BetaManagedAgentsUpdateMemoryParams; the precondition
// short-circuit, checked against anthropic-sdk-go v1.70.1 — spec
// components.schemas.BetaManagedAgentsContentSha256Precondition; the tombstone,
// checked against anthropic-sdk-go v1.70.1 — spec
// components.schemas.BetaManagedAgentsDeletedMemory) and the memory guide's
// caps.

func digest(content string) string {
	sum := sha256.Sum256([]byte(content))
	return hex.EncodeToString(sum[:])
}

func createMemory(t *testing.T, s *tserver, storeID, path, content string) map[string]any {
	t.Helper()
	status, body := s.do(http.MethodPost, "/v1/memory_stores/"+storeID+"/memories",
		map[string]any{"path": path, "content": content})
	if status != http.StatusOK {
		t.Fatalf("create memory %s: status %d (%v)", path, status, body)
	}
	return body
}

// memoryPaths lists a store's paths in the order the endpoint returned them,
// prefix rollups included (their path is the key too).
func memoryPaths(t *testing.T, body map[string]any) []string {
	t.Helper()
	var out []string
	for _, row := range memoryRows(t, body) {
		path, _ := row["path"].(string)
		if row["type"] == "memory_prefix" {
			path = "prefix:" + path
		}
		out = append(out, path)
	}
	return out
}

// memoryRows is listData for a memories list page, which it first holds to
// wantEmptyPrefixes; every memories list read in this file goes through it.
func memoryRows(t *testing.T, body map[string]any) []map[string]any {
	t.Helper()
	wantEmptyPrefixes(t, body)
	return listData(t, body)
}

// wantEmptyPrefixes holds a memories list page to the recorded `"prefixes": []`
// — an empty array on every page and at every depth, never null or omitted
// (#676).
func wantEmptyPrefixes(t *testing.T, body map[string]any) {
	t.Helper()
	v, ok := body["prefixes"]
	if arr, isArr := v.([]any); !ok || !isArr || len(arr) != 0 {
		t.Errorf(`memories list "prefixes" = %v (present %v), want []`, v, ok)
	}
}

func TestMemoryCRUD(t *testing.T) {
	s := newTestServer(t)
	store := createMemoryStore(t, s, "notes")

	body := createMemory(t, s, store, "/projects/foo/notes.md", "first")
	id, _ := body["id"].(string)
	if !strings.HasPrefix(id, "mem_") {
		t.Fatalf("id %q lacks the mem_ prefix", id)
	}
	wantFields(t, body, "type", "id", "memory_store_id", "path", "content",
		"content_size_bytes", "content_sha256", "memory_version_id", "created_at", "updated_at")
	if body["type"] != "memory" || body["memory_store_id"] != store || body["path"] != "/projects/foo/notes.md" {
		t.Fatalf("unexpected create body: %v", body)
	}
	// Create defaults to view=basic, so content is null — but the digest and
	// the size are "Always populated, regardless of view".
	if body["content"] != nil {
		t.Errorf("content = %v on a basic create, want null", body["content"])
	}
	if body["content_sha256"] != digest("first") || body["content_size_bytes"] != float64(5) {
		t.Errorf("digest/size = %v/%v, want %s/5", body["content_sha256"], body["content_size_bytes"], digest("first"))
	}
	version, _ := body["memory_version_id"].(string)
	if !strings.HasPrefix(version, "memver_") {
		t.Errorf("memory_version_id %q lacks the memver_ prefix", version)
	}
	if body["updated_at"] != body["created_at"] {
		t.Errorf("updated_at = %v on create, want created_at %v", body["updated_at"], body["created_at"])
	}
	createdAt := stamp(t, body["created_at"])

	// view=full on the create echo carries the content back.
	status, full := s.do(http.MethodPost, "/v1/memory_stores/"+store+"/memories?view=full",
		map[string]any{"path": "/second.md", "content": "two"})
	if status != http.StatusOK || full["content"] != "two" {
		t.Fatalf("create with view=full: status %d (%v)", status, full)
	}

	// Retrieve is the one endpoint that defaults to full.
	status, got := s.do(http.MethodGet, "/v1/memory_stores/"+store+"/memories/"+id, nil)
	if status != http.StatusOK || got["content"] != "first" {
		t.Fatalf("get: status %d (%v)", status, got)
	}
	status, got = s.do(http.MethodGet, "/v1/memory_stores/"+store+"/memories/"+id+"?view=basic", nil)
	if status != http.StatusOK || got["content"] != nil {
		t.Fatalf("get with view=basic: status %d (%v)", status, got)
	}
	for _, bad := range []string{"?view=raw", "?view=BASIC"} {
		status, resp := s.do(http.MethodGet, "/v1/memory_stores/"+store+"/memories/"+id+bad, nil)
		wantErr(t, status, resp, http.StatusBadRequest, "invalid_request_error")
	}

	// Update replaces the content: new digest, new size, new head version.
	status, updated := s.do(http.MethodPost, "/v1/memory_stores/"+store+"/memories/"+id+"?view=full",
		map[string]any{"content": "rewritten"})
	if status != http.StatusOK || updated["content"] != "rewritten" {
		t.Fatalf("update: status %d (%v)", status, updated)
	}
	if updated["content_sha256"] != digest("rewritten") || updated["content_size_bytes"] != float64(9) {
		t.Errorf("update digest/size = %v/%v", updated["content_sha256"], updated["content_size_bytes"])
	}
	if updated["memory_version_id"] == version {
		t.Errorf("memory_version_id did not move on update: %v", updated["memory_version_id"])
	}
	if at := stamp(t, updated["updated_at"]); !at.After(createdAt) {
		t.Errorf("updated_at = %v, want later than created_at %v", at, createdAt)
	}
	if updated["created_at"] != body["created_at"] {
		t.Errorf("created_at moved on update: %v", updated["created_at"])
	}
	// The id is "Stable across renames".
	status, renamed := s.do(http.MethodPost, "/v1/memory_stores/"+store+"/memories/"+id,
		map[string]any{"path": "/projects/foo/renamed.md"})
	if status != http.StatusOK || renamed["id"] != id || renamed["path"] != "/projects/foo/renamed.md" {
		t.Fatalf("rename: status %d (%v)", status, renamed)
	}

	// Delete is a tombstone; the memory then 404s on every route — the read in
	// the reference's words (2026-09-02 free_batch1 idx 110 `mem.get.deleted`;
	// #540), the update and the delete, never recorded missing one, in ours.
	status, tomb := s.do(http.MethodDelete, "/v1/memory_stores/"+store+"/memories/"+id, nil)
	if status != http.StatusOK || tomb["type"] != "memory_deleted" || tomb["id"] != id {
		t.Fatalf("delete: status %d (%v)", status, tomb)
	}
	for _, call := range []struct{ method, path, msg string }{
		{http.MethodGet, "/v1/memory_stores/" + store + "/memories/" + id, "memory `" + id + "` not found"},
		{http.MethodPost, "/v1/memory_stores/" + store + "/memories/" + id, "memory " + id + " not found"},
		{http.MethodDelete, "/v1/memory_stores/" + store + "/memories/" + id, "memory " + id + " not found"},
	} {
		status, resp := s.do(call.method, call.path, map[string]any{"content": "x"})
		wantErrMsg(t, status, resp, http.StatusNotFound, "not_found_error", call.msg)
	}
	// A memory addressed under the wrong store is not found either, and an
	// unknown store 404s before any collection under it answers.
	other := createMemoryStore(t, s, "elsewhere")
	kept := createMemory(t, s, store, "/kept.md", "k")["id"].(string)
	if status, resp := s.do(http.MethodGet, "/v1/memory_stores/"+other+"/memories/"+kept, nil); status != http.StatusNotFound {
		t.Errorf("cross-store get: status %d (%v)", status, resp)
	}
	// A store id that is unknown, wrong-prefixed or malformed 404s on every
	// collection under it, whichever method asks — the last spelling proving
	// checkID runs, since a NUL would otherwise reach Postgres as a 500 (#135).
	for _, missing := range []string{"memstore_missing00000000000", "vlt_" + strings.Repeat("a", 24), "memstore_%00"} {
		base := "/v1/memory_stores/" + missing
		for _, call := range []struct{ method, path string }{
			{http.MethodGet, base + "/memories"},
			{http.MethodPost, base + "/memories"},
			{http.MethodGet, base + "/memories/" + kept},
			{http.MethodPost, base + "/memories/" + kept},
			{http.MethodDelete, base + "/memories/" + kept},
			{http.MethodGet, base + "/memory_versions"},
			{http.MethodGet, base + "/memory_versions/memver_missing00000000000"},
			{http.MethodPost, base + "/memory_versions/memver_missing00000000000/redact"},
		} {
			status, resp := s.do(call.method, call.path, map[string]any{"path": "/x.md", "content": "x"})
			if status != http.StatusNotFound {
				t.Errorf("%s %s: status %d (%v)", call.method, call.path, status, resp)
			}
			// The message names the store, not the memory or version under it:
			// the store is what is missing, whichever collection was asked.
			if msg, _ := resp["error"].(map[string]any)["message"].(string); strings.HasPrefix(missing, "memstore_m") && !strings.Contains(msg, "memory store "+missing) {
				t.Errorf("%s %s: message %q does not name the store", call.method, call.path, msg)
			}
		}
	}
}

// The path table reaches the route, one documented rejection at a time. The
// rules themselves are memsync's, with their own table there; this pins that
// the handler runs them and answers 400.
func TestMemoryPathRules(t *testing.T) {
	s := newTestServer(t)
	store := createMemoryStore(t, s, "paths")

	for name, path := range map[string]any{
		"absent":                nil,
		"empty":                 "",
		"no leading slash":      "notes.md",
		"the root alone":        "/",
		"an empty segment":      "/notes//today.md",
		"a trailing slash":      "/notes/",
		"a dot segment":         "/notes/./today.md",
		"a dot-dot segment":     "/notes/../today.md",
		"a control character":   "/notes/\u0007bell.md",
		"a format character":    "/notes/rtl\u200e.md",
		"a line separator":      "/notes/line\u2028break.md",
		"a paragraph separator": "/notes/para\u2029break.md",
		"an NFD path":           "/cafe\u0301.md",
		"1025 bytes":            "/" + strings.Repeat("a", 1024),
		"not a string":          42,
	} {
		status, body := s.do(http.MethodPost, "/v1/memory_stores/"+store+"/memories",
			map[string]any{"path": path, "content": ""})
		if status != http.StatusBadRequest {
			t.Errorf("create with %s (%v): status %d (%v)", name, path, status, body)
		}
	}
	// The marker collides only at a store's root: a memory of that name in a
	// subdirectory is an ordinary memory.
	createMemory(t, s, store, "/x/.anthropic-memory-store", "not the marker")
	createMemory(t, s, store, "/"+strings.Repeat("a", 1023), "at the byte bound")
	createMemory(t, s, store, "/café.md", "NFC")

	// The same rules hold on a rename \u2014 and a rename onto the marker's path
	// stays refused, which is this platform's choice: the reference was never
	// recorded answering one (docs/DIVERGENCES.md).
	id := createMemory(t, s, store, "/renamable.md", "x")["id"].(string)
	for _, path := range []string{"relative.md", "/a//b", "/..", "/.anthropic-memory-store", "/re\u2028named.md"} {
		status, body := s.do(http.MethodPost, "/v1/memory_stores/"+store+"/memories/"+id,
			map[string]any{"path": path})
		if status != http.StatusBadRequest {
			t.Errorf("rename to %q: status %d (%v)", path, status, body)
		}
	}

	// A create at the marker's own path is an ordinary memory, as the
	// reference answers it (#669): 200, and listed like any other row. What
	// keeps it off a mount's marker file is the consumers' skip, not the API.
	created := createMemory(t, s, store, "/.anthropic-memory-store", "m")
	marker := created["id"].(string)
	status, body := s.do(http.MethodGet, "/v1/memory_stores/"+store+"/memories?view=full", nil)
	if status != http.StatusOK {
		t.Fatalf("list: status %d (%v)", status, body)
	}
	listed := false
	for _, row := range memoryRows(t, body) {
		if row["path"] == "/.anthropic-memory-store" {
			listed = row["type"] == "memory" && row["id"] == marker && row["content"] == "m"
		}
	}
	if !listed {
		t.Errorf("the memory at the marker's path is not listed as an ordinary memory: %v", memoryRows(t, body))
	}
	// An update naming the path the memory already holds is no rename, and
	// renaming it away is an ordinary rename.
	status, body = s.do(http.MethodPost, "/v1/memory_stores/"+store+"/memories/"+marker,
		map[string]any{"path": "/.anthropic-memory-store", "content": "m2"})
	if status != http.StatusOK || body["path"] != "/.anthropic-memory-store" {
		t.Errorf("update in place at the marker's path: status %d (%v)", status, body)
	}
	status, body = s.do(http.MethodGet, "/v1/memory_stores/"+store+"/memories/"+marker, nil)
	if status != http.StatusOK || body["content"] != "m2" || body["content_sha256"] != digest("m2") ||
		body["memory_version_id"] == created["memory_version_id"] {
		t.Errorf("the update in place did not land as a new version: status %d (%v)", status, body)
	}
	status, body = s.do(http.MethodPost, "/v1/memory_stores/"+store+"/memories/"+marker,
		map[string]any{"path": "/moved.md"})
	if status != http.StatusOK || body["path"] != "/moved.md" {
		t.Errorf("rename away from the marker's path: status %d (%v)", status, body)
	}
	// The rename guard is judged once the memory is read, so a memory that is
	// not there answers its 404 first (the order docs/DIVERGENCES.md states).
	gone := createMemory(t, s, store, "/gone.md", "g")["id"].(string)
	if status, body := s.do(http.MethodDelete, "/v1/memory_stores/"+store+"/memories/"+gone, nil); status != http.StatusOK {
		t.Fatalf("delete: status %d (%v)", status, body)
	}
	status, body = s.do(http.MethodPost, "/v1/memory_stores/"+store+"/memories/"+gone,
		map[string]any{"path": "/.anthropic-memory-store"})
	if status != http.StatusNotFound {
		t.Errorf("rename of a missing memory onto the marker's path: status %d (%v), want its 404", status, body)
	}
}

func TestMemoryContentRules(t *testing.T) {
	s := newTestServer(t)
	store := createMemoryStore(t, s, "content")

	// content is required — "pass \"\" explicitly to create an empty memory" —
	// so an absent or null one is a 400 and an empty string is a memory.
	for name, body := range map[string]map[string]any{
		"absent":       {"path": "/a.md"},
		"null":         {"path": "/a.md", "content": nil},
		"not a string": {"path": "/a.md", "content": 7},
		"unknown key":  {"path": "/a.md", "content": "x", "surprise": true},
	} {
		status, resp := s.do(http.MethodPost, "/v1/memory_stores/"+store+"/memories", body)
		if status != http.StatusBadRequest {
			t.Errorf("create with %s: status %d (%v)", name, status, resp)
		}
	}
	// Over 100 kB, in the reference's words (2026-09-02 free_batch1 idx 30
	// `mem.create.102401-bytes`; #540).
	const tooBig = "content must be at most 102400 bytes"
	status, resp := s.do(http.MethodPost, "/v1/memory_stores/"+store+"/memories",
		map[string]any{"path": "/a.md", "content": strings.Repeat("x", 102401)})
	wantErrMsg(t, status, resp, http.StatusBadRequest, "invalid_request_error", tooBig)
	empty := createMemory(t, s, store, "/empty.md", "")
	if empty["content_size_bytes"] != float64(0) || empty["content_sha256"] != digest("") {
		t.Errorf("an empty memory: %v", empty)
	}
	big := createMemory(t, s, store, "/big.md", strings.Repeat("x", 102400))
	if big["content_size_bytes"] != float64(102400) {
		t.Errorf("100 kB exactly: %v", big["content_size_bytes"])
	}
	// And on update, which shares the rule and its words.
	status, resp = s.do(http.MethodPost, "/v1/memory_stores/"+store+"/memories/"+big["id"].(string),
		map[string]any{"content": strings.Repeat("x", 102401)})
	wantErrMsg(t, status, resp, http.StatusBadRequest, "invalid_request_error", tooBig)
}

// A body carrying a byte that is not valid UTF-8 is refused whole, on create
// and on update alike. The bodies are sent raw because no marshaler would
// produce one: encoding/json rewrites such a byte to U+FFFD, and on the way IN
// it does the same — which is why the refusal has to happen at the decode
// rather than in memsync.ValidateContent, where the content would already be
// valid, already altered, and about to be stored.
func TestMemoryRejectsInvalidUTF8(t *testing.T) {
	s := newTestServer(t)
	store := createMemoryStore(t, s, "utf8")
	id := createMemory(t, s, store, "/notes.md", "clean")["id"].(string)

	status, body := s.do(http.MethodPost, "/v1/memory_stores/"+store+"/memories",
		"{\"path\":\"/bad.md\",\"content\":\"\xff\"}")
	wantErr(t, status, body, http.StatusBadRequest, "invalid_request_error")
	status, body = s.do(http.MethodPost, "/v1/memory_stores/"+store+"/memories/"+id,
		"{\"content\":\"\xff\"}")
	wantErr(t, status, body, http.StatusBadRequest, "invalid_request_error")

	// Neither write reached the database: no second memory row, and the
	// create's version is still the only one in the store's history.
	var memories int
	if err := s.pool.QueryRow(t.Context(),
		`SELECT count(*) FROM memories WHERE memory_store_id = $1`, store).Scan(&memories); err != nil {
		t.Fatalf("count memories: %v", err)
	}
	if n := countVersions(t, s, store); memories != 1 || n != 1 {
		t.Errorf("after the refused writes: %d memories, %d versions, want 1 and 1", memories, n)
	}
	// And the memory still serves the bytes it was created with.
	if status, got := s.do(http.MethodGet, "/v1/memory_stores/"+store+"/memories/"+id, nil); status != http.StatusOK ||
		got["content"] != "clean" {
		t.Fatalf("the memory after the refused update: status %d (%v)", status, got)
	}
}

// Occupancy in all four directions (decision 4): a path is taken when a memory
// sits at it, at an ancestor of it, or at a descendant of it — /a and /a/b
// cannot both be files — on create and on rename alike.
func memoryRefusal(t *testing.T, s *tserver, method, path string, body any, retry string) (int, map[string]any) {
	t.Helper()
	r := s.doRaw(method, path, body, map[string]string{"x-api-key": s.managementKey()})
	checkResponseHeader(t, r, "X-Should-Retry", retry)
	return s.decode(r)
}

func TestMemoryPathOccupancy(t *testing.T) {
	s := newTestServer(t)

	conflict := func(t *testing.T, store, path string, body map[string]any, wantID, wantPath, wantMsg string) {
		t.Helper()
		status, resp := memoryRefusal(t, s, http.MethodPost, "/v1/memory_stores/"+store+path, body, "false")
		wantErrMsg(t, status, resp, http.StatusConflict, "memory_path_conflict_error", wantMsg)
		inner, _ := resp["error"].(map[string]any)
		if inner["conflicting_memory_id"] != wantID || inner["conflicting_path"] != wantPath {
			t.Errorf("conflict names %v at %v, want %s at %s",
				inner["conflicting_memory_id"], inner["conflicting_path"], wantID, wantPath)
		}
	}
	// The reference's words tell an occupied path from a prefix relation, and
	// end the first with the next step for a create or a rename (2026-09-02
	// free_batch1 idx 24 `mem.create.at-occupied`, idx 25
	// `mem.create.under-existing-file`, idx 23 `mem.rename.onto-occupied`,
	// idx 21 `mem.rename.onto-ancestor`, idx 22
	// `mem.rename.onto-descendant-of-other`; #540).
	prefixed := func(path string) string {
		return "path `" + path + "` conflicts with existing memory at `/a/b`: a memory and a path prefix of it cannot coexist. Delete or rename the other memory first."
	}

	// A descendant blocks a create at its ancestor, and the reverse.
	store := createMemoryStore(t, s, "occupancy")
	deep := createMemory(t, s, store, "/a/b", "deep")["id"].(string)
	conflict(t, store, "/memories", map[string]any{"path": "/a", "content": "x"}, deep, "/a/b", prefixed("/a"))
	conflict(t, store, "/memories", map[string]any{"path": "/a/b", "content": "x"}, deep, "/a/b",
		"path `/a/b` is already used by `"+deep+"`; use update to modify it")
	conflict(t, store, "/memories", map[string]any{"path": "/a/b/c", "content": "x"}, deep, "/a/b", prefixed("/a/b/c"))

	// Rename onto each — spec-stated for an occupied path, and recorded for an
	// ancestor or a descendant of one.
	mover := createMemory(t, s, store, "/mover.md", "m")["id"].(string)
	for path, msg := range map[string]string{
		"/a":     prefixed("/a"),
		"/a/b":   "path `/a/b` is already used by `" + deep + "`; delete it first to rename-and-replace",
		"/a/b/c": prefixed("/a/b/c"),
	} {
		conflict(t, store, "/memories/"+mover, map[string]any{"path": path}, deep, "/a/b", msg)
	}
	// Two descendants occupy one ancestor: the conflict names the least path
	// in byte order, whichever was written first, on every call.
	twice := createMemoryStore(t, s, "two-conflicts")
	createMemory(t, s, twice, "/p/z", "written first")
	least := createMemory(t, s, twice, "/p/b", "the least path")["id"].(string)
	for range 3 {
		conflict(t, twice, "/memories", map[string]any{"path": "/p", "content": "x"}, least, "/p/b",
			"path `/p` conflicts with existing memory at `/p/b`: a memory and a path prefix of it cannot coexist. Delete or rename the other memory first.")
	}

	// Renaming a memory onto its own path is the no-op, not a self-conflict.
	status, same := s.do(http.MethodPost, "/v1/memory_stores/"+store+"/memories/"+mover,
		map[string]any{"path": "/mover.md"})
	if status != http.StatusOK || same["path"] != "/mover.md" {
		t.Fatalf("rename onto itself: status %d (%v)", status, same)
	}

	// The occupancy predicate is a literal left(), never LIKE: `_` and `%` are
	// legal path bytes, and a pattern would make /acb/x occupy /a_b.
	literal := createMemoryStore(t, s, "metacharacters")
	createMemory(t, s, literal, "/acb/x", "under a c b")
	createMemory(t, s, literal, "/a_b", "an underscore")
	createMemory(t, s, literal, "/1000/x", "a thousand")
	createMemory(t, s, literal, "/100%", "a percent")
}

func TestMemoryUpdateSemantics(t *testing.T) {
	s := newTestServer(t)
	store := createMemoryStore(t, s, "updates")
	created := createMemory(t, s, store, "/notes.md", "original")
	id := created["id"].(string)
	head := created["memory_version_id"].(string)

	// Spec: "At least one of content or path must be provided."
	for name, body := range map[string]map[string]any{
		"an empty body":         {},
		"both null":             {"content": nil, "path": nil},
		"an unknown key":        {"surprise": true},
		"a bad precondition":    {"content": "x", "precondition": map[string]any{"type": "etag"}},
		"a string precondition": {"content": "x", "precondition": "sha"},
		"an over-full precondition": {"content": "x", "precondition": map[string]any{
			"type": "content_sha256", "content_sha256": digest("x"), "surprise": 1}},
	} {
		status, resp := s.do(http.MethodPost, "/v1/memory_stores/"+store+"/memories/"+id, body)
		if status != http.StatusBadRequest {
			t.Errorf("update with %s: status %d (%v)", name, status, resp)
		}
	}
	// A precondition without its type, or without its hash, takes the
	// reference's words (2026-09-03 batch1 idx 23
	// `memory.update.precondition-no-type`, idx 21
	// `memory.update.precondition-type-only`; #540). An empty hash fails the
	// same two rules an absent one does, and shares its words.
	const shaShape = "precondition.content_sha256: must be 64 characters (and 1 more validation errors)"
	for _, tc := range []struct {
		precondition map[string]any
		msg          string
	}{
		{map[string]any{"content_sha256": digest("x")}, "Failed to parse request: precondition.type: Field required"},
		{map[string]any{"type": "content_sha256"}, shaShape},
		{map[string]any{"type": "content_sha256", "content_sha256": ""}, shaShape},
	} {
		status, resp := s.do(http.MethodPost, "/v1/memory_stores/"+store+"/memories/"+id,
			map[string]any{"content": "x", "precondition": tc.precondition})
		wantInvalidRequest(t, fmt.Sprintf("update with precondition %v", tc.precondition), status, resp, tc.msg)
	}

	// A stale precondition is a 409 of the memory surface's own type, in the
	// reference's words (2026-09-03 batch1 idx 24
	// `memory.update.precondition-wrong-sha`; #540), which name neither digest:
	// the log keeps both.
	logs := captureLogs(t, slog.LevelInfo)
	status, resp := memoryRefusal(t, s, http.MethodPost, "/v1/memory_stores/"+store+"/memories/"+id, map[string]any{
		"content": "changed", "precondition": map[string]any{"type": "content_sha256", "content_sha256": digest("stale")},
	}, "false")
	wantErrMsg(t, status, resp, http.StatusConflict, "memory_precondition_failed_error",
		"precondition content_sha256 failed: content has changed")
	wantStaleContentLog(t, logs(), "memory update refused: stale content_sha256", resp,
		id, digest("stale"), digest("original"))

	// "If the precondition fails but the stored state already exactly matches
	// the requested content and path, the server returns 200 instead of 409."
	status, resp = s.do(http.MethodPost, "/v1/memory_stores/"+store+"/memories/"+id, map[string]any{
		"content": "original", "path": "/notes.md",
		"precondition": map[string]any{"type": "content_sha256", "content_sha256": digest("stale")},
	})
	if status != http.StatusOK || resp["memory_version_id"] != head {
		t.Fatalf("the precondition short-circuit: status %d (%v)", status, resp)
	}

	// "An update where every supplied field already matches the stored value is
	// a no-op: it returns 200 with the existing memory and writes no new
	// version" — so updated_at stays where it was, and the head does not move.
	updatedAt := stamp(t, created["updated_at"])
	for _, body := range []map[string]any{
		{"content": "original"},
		{"path": "/notes.md"},
		{"content": "original", "path": "/notes.md"},
	} {
		status, resp := s.do(http.MethodPost, "/v1/memory_stores/"+store+"/memories/"+id, body)
		if status != http.StatusOK {
			t.Fatalf("no-op update %v: status %d (%v)", body, status, resp)
		}
		if resp["memory_version_id"] != head {
			t.Errorf("no-op update %v moved the head to %v", body, resp["memory_version_id"])
		}
		if at := stamp(t, resp["updated_at"]); !at.Equal(updatedAt) {
			t.Errorf("no-op update %v moved updated_at to %v, want %v", body, at, updatedAt)
		}
	}
	if n := countVersions(t, s, store); n != 1 {
		t.Errorf("no-op updates wrote %d versions, want the create's 1", n)
	}

	// A matching precondition applies the write.
	status, resp = s.do(http.MethodPost, "/v1/memory_stores/"+store+"/memories/"+id, map[string]any{
		"content": "changed", "precondition": map[string]any{"type": "content_sha256", "content_sha256": digest("original")},
	})
	if status != http.StatusOK || resp["content_sha256"] != digest("changed") {
		t.Fatalf("update under a matching precondition: status %d (%v)", status, resp)
	}
	// A rename-only update keeps the content and still appends a version.
	status, resp = s.do(http.MethodPost, "/v1/memory_stores/"+store+"/memories/"+id+"?view=full",
		map[string]any{"path": "/moved.md"})
	if status != http.StatusOK || resp["content"] != "changed" || resp["path"] != "/moved.md" {
		t.Fatalf("rename-only: status %d (%v)", status, resp)
	}
	if n := countVersions(t, s, store); n != 3 {
		t.Errorf("versions = %d, want 3 (created, modified, modified)", n)
	}
}

// wantStaleContentLog finds the log line a stale content_sha256 refusal
// writes and holds it to the memory, both digests and the request id.
func wantStaleContentLog(t *testing.T, logs, event string, resp map[string]any, memoryID, supplied, stored string) {
	t.Helper()
	line := ""
	for _, l := range strings.Split(logs, "\n") {
		if strings.Contains(l, event) {
			line = l
		}
	}
	requestID, _ := resp["request_id"].(string)
	for _, want := range []string{"memory_id=" + memoryID, "supplied_content_sha256=" + supplied,
		"stored_content_sha256=" + stored, "request_id=" + requestID} {
		if !strings.Contains(line, want) {
			t.Errorf("%q log line %q lacks %q", event, line, want)
		}
	}
}

func countVersions(t *testing.T, s *tserver, storeID string) int {
	t.Helper()
	var n int
	if err := s.pool.QueryRow(t.Context(),
		`SELECT count(*) FROM memory_versions WHERE memory_store_id = $1`, storeID).Scan(&n); err != nil {
		t.Fatalf("count versions: %v", err)
	}
	return n
}

func TestMemoryDeletePrecondition(t *testing.T) {
	s := newTestServer(t)
	store := createMemoryStore(t, s, "deletes")
	id := createMemory(t, s, store, "/doomed.md", "bytes")["id"].(string)
	path := "/v1/memory_stores/" + store + "/memories/" + id

	// A byte Postgres cannot store is refused before it can bind into the
	// comparison as a 500 (#135), and a malformed id is the 404 an unknown one
	// gets. Both run before the transaction opens.
	if status, resp := s.do(http.MethodDelete, path+"?expected_content_sha256=%00", nil); status != http.StatusBadRequest {
		t.Errorf("a NUL in expected_content_sha256: status %d (%v)", status, resp)
	}
	// The read words a malformed id as it words an absent one, in the
	// reference's words (2026-09-02 free_batch1 idx 110 `mem.get.deleted`;
	// #540); the update and the delete keep checkID's.
	for _, bad := range []struct{ path, id string }{
		{"not-an-id", "not-an-id"}, {"mem_%00", "mem_\x00"}, {"vlt_" + strings.Repeat("a", 24), "vlt_" + strings.Repeat("a", 24)},
	} {
		badPath := "/v1/memory_stores/" + store + "/memories/" + bad.path
		for method, msg := range map[string]string{
			http.MethodGet:    "memory `" + bad.id + "` not found",
			http.MethodPost:   "memory " + bad.id + " not found",
			http.MethodDelete: "memory " + bad.id + " not found",
		} {
			status, resp := s.do(method, badPath, map[string]any{"content": "x"})
			wantErrMsg(t, status, resp, http.StatusNotFound, "not_found_error", msg)
		}
	}

	// A value that is not a digest's shape is refused as such, before any
	// comparison: the reference answers `nothex` with a 400
	// invalid_request_error, and a well-formed digest that does not match with
	// the 409 below (the 2026-09-02 recording, #684). The uppercase spelling of
	// the stored digest is refused too, since what is stored is lowercase, and
	// so is a parameter supplied empty — the SDK sends one for param.NewOpt("")
	// — since only an absent parameter means no precondition. A value failing
	// both of the reference's rules, length and hex, takes its words
	// (2026-09-02 free_batch1 idx 27 `mem.delete.malformed-sha`; #540), an
	// empty one among them; one failing a single rule was never recorded and
	// keeps ours.
	const both = "expected_content_sha256: must be 64 characters (and 1 more validation errors)"
	const ours = "expected_content_sha256: must be 64 lowercase hex characters"
	for bad, msg := range map[string]string{
		"nothex": both, "": both, "zz": both,
		strings.Repeat("a", 63): ours, strings.Repeat("a", 65): ours, "ABC": ours,
		strings.Repeat("g", 64): ours, strings.ToUpper(digest("bytes")): ours,
	} {
		status, resp := memoryRefusal(t, s, http.MethodDelete, path+"?expected_content_sha256="+bad, nil, "")
		wantErrMsg(t, status, resp, http.StatusBadRequest, "invalid_request_error", msg)
	}
	// A query string that does not parse is refused whole: url.Values drops a
	// malformed pair, so a corrupted precondition would otherwise read as
	// absent and the delete run unconditionally.
	for _, raw := range []string{"expected_content_sha256=%zz",
		"expected_content_sha256=" + digest("other") + ";x=1"} {
		status, resp := s.do(http.MethodDelete, path+"?"+raw, nil)
		wantErr(t, status, resp, http.StatusBadRequest, "invalid_request_error")
		if status, got := s.do(http.MethodGet, path, nil); status != http.StatusOK || got["content"] != "bytes" {
			t.Fatalf("?%s: the memory after the refused delete: status %d (%v)", raw, status, got)
		}
	}

	// The precondition rides the query string on delete, and a mismatch is the
	// same 409 an update's is — the status, type and words the reference
	// answers a well-formed wrong digest with (2026-09-02 free_batch1 idx 26
	// `mem.delete.wrong-sha`; #540), the digests in the log.
	logs := captureLogs(t, slog.LevelInfo)
	status, resp := memoryRefusal(t, s, http.MethodDelete, path+"?expected_content_sha256="+digest("other"), nil, "false")
	wantErrMsg(t, status, resp, http.StatusConflict, "memory_precondition_failed_error",
		"precondition content_sha256 failed: content has changed")
	wantStaleContentLog(t, logs(), "memory delete refused: stale content_sha256", resp,
		id, digest("other"), digest("bytes"))
	if status, got := s.do(http.MethodGet, path, nil); status != http.StatusOK || got["content"] != "bytes" {
		t.Fatalf("the refused delete changed the memory: status %d (%v)", status, got)
	}
	status, resp = s.do(http.MethodDelete, path+"?expected_content_sha256="+digest("bytes"), nil)
	if status != http.StatusOK || resp["type"] != "memory_deleted" {
		t.Fatalf("delete under a matching precondition: status %d (%v)", status, resp)
	}
	if status, resp = s.do(http.MethodDelete, path+"?expected_content_sha256="+digest("bytes"), nil); status != http.StatusNotFound {
		t.Fatalf("delete after delete: status %d (%v)", status, resp)
	}
}

func TestMemoryList(t *testing.T) {
	s := newTestServer(t)
	store := createMemoryStore(t, s, "listing")
	// Written out of path order, so neither path order nor its reverse is the
	// newest-first order the list must give.
	for _, path := range []string{"/b.md", "/a/deep.md", "/c.md", "/a/also.md"} {
		createMemory(t, s, store, path, path)
	}
	// Newest first, as the reference was recorded answering a list with no
	// depth (2026-09-02 free_batch1 `mem.list.noprefix`; #549).
	newestFirst := []string{"/a/also.md", "/c.md", "/a/deep.md", "/b.md"}

	status, body := s.do(http.MethodGet, "/v1/memory_stores/"+store+"/memories", nil)
	if status != http.StatusOK {
		t.Fatalf("list: status %d (%v)", status, body)
	}
	if got := memoryPaths(t, body); !slices.Equal(got, newestFirst) {
		t.Errorf("list order = %v, want newest first %v", got, newestFirst)
	}
	wantExactKeys(t, body, "data", "prefixes")
	// The list defaults to basic.
	for _, row := range memoryRows(t, body) {
		if row["content"] != nil {
			t.Errorf("list defaults to basic, but %v carries content", row["path"])
		}
		if row["content_sha256"] == nil || row["content_size_bytes"] == nil {
			t.Errorf("the digest and size must survive view=basic: %v", row)
		}
	}
	status, body = s.do(http.MethodGet, "/v1/memory_stores/"+store+"/memories?view=full", nil)
	if status != http.StatusOK {
		t.Fatalf("list view=full: status %d (%v)", status, body)
	}
	for _, row := range memoryRows(t, body) {
		if row["content"] != row["path"] {
			t.Errorf("view=full should carry content: %v", row)
		}
	}

	// Keyset paging walks each memory exactly once.
	var seen []string
	query := "/v1/memory_stores/" + store + "/memories?limit=1"
	for page := 0; page < 5; page++ {
		status, body = s.do(http.MethodGet, query, nil)
		if status != http.StatusOK {
			t.Fatalf("page %d: status %d (%v)", page, status, body)
		}
		seen = append(seen, memoryPaths(t, body)...)
		cursor := nextPage(t, body)
		if cursor == "" {
			break
		}
		query = "/v1/memory_stores/" + store + "/memories?limit=1&page=" + cursor
	}
	if !slices.Equal(seen, newestFirst) {
		t.Errorf("paged walk = %v, want %v", seen, newestFirst)
	}
	// A memory written mid-walk is newer than every cursor, so the walk's
	// remaining pages neither repeat a memory nor take the new one. Since #975
	// that holds for a create that waited on the store lock too, because it is
	// stamped after the lock, as far as the database clock keeps time (#411).
	status, body = s.do(http.MethodGet, "/v1/memory_stores/"+store+"/memories?limit=2", nil)
	if status != http.StatusOK {
		t.Fatalf("first page: status %d (%v)", status, body)
	}
	cursor := wantCursor(t, body)
	createMemory(t, s, store, "/late.md", "/late.md")
	status, body = s.do(http.MethodGet, "/v1/memory_stores/"+store+"/memories?limit=2&page="+cursor, nil)
	if got := memoryPaths(t, body); status != http.StatusOK || !slices.Equal(got, newestFirst[2:]) {
		t.Errorf("the page after a mid-walk write: status %d, %v, want %v", status, got, newestFirst[2:])
	}
	// The order is by created_at, so rewriting the oldest memory leaves it
	// last. An order by updated_at would move it to the front.
	status, body = s.do(http.MethodGet, "/v1/memory_stores/"+store+"/memories", nil)
	rows := memoryRows(t, body)
	if status != http.StatusOK || len(rows) != 5 {
		t.Fatalf("list after the late write: status %d, %d rows (%v)", status, len(rows), body)
	}
	oldest := rows[4]
	if status, resp := s.do(http.MethodPost, "/v1/memory_stores/"+store+"/memories/"+oldest["id"].(string),
		map[string]any{"content": "rewritten"}); status != http.StatusOK {
		t.Fatalf("rewrite %v: status %d (%v)", oldest["path"], status, resp)
	}
	afterRewrite := append([]string{"/late.md"}, newestFirst...)
	status, body = s.do(http.MethodGet, "/v1/memory_stores/"+store+"/memories", nil)
	if got := memoryPaths(t, body); status != http.StatusOK || !slices.Equal(got, afterRewrite) {
		t.Errorf("list after rewriting %v: status %d, %v, want %v", oldest["path"], status, got, afterRewrite)
	}

	// view=full caps the limit at 20 silently; view=basic does not.
	bulk := createMemoryStore(t, s, "bulk")
	for i := 0; i < 25; i++ {
		createMemory(t, s, bulk, fmt.Sprintf("/n%02d.md", i), "x")
	}
	status, body = s.do(http.MethodGet, "/v1/memory_stores/"+bulk+"/memories?view=full&limit=100", nil)
	if n := len(memoryRows(t, body)); status != http.StatusOK || n != 20 {
		t.Fatalf("view=full limit: status %d, %d rows — want 20 and a cursor", status, n)
	}
	wantCursor(t, body)
	status, body = s.do(http.MethodGet, "/v1/memory_stores/"+bulk+"/memories?limit=100", nil)
	if n := len(memoryRows(t, body)); status != http.StatusOK || n != 25 {
		t.Fatalf("view=basic limit=100: status %d, %d rows, want 25", status, n)
	}
	status, body = s.do(http.MethodGet, "/v1/memory_stores/"+bulk+"/memories", nil)
	if n := len(memoryRows(t, body)); status != http.StatusOK || n != 20 {
		t.Fatalf("the default limit: status %d, %d rows, want 20", status, n)
	}

	for _, q := range []string{
		"limit=0", "limit=abc", "view=deep", "path_prefix=%00",
	} {
		status, body := s.do(http.MethodGet, "/v1/memory_stores/"+store+"/memories?"+q, nil)
		wantErr(t, status, body, http.StatusBadRequest, "invalid_request_error")
	}
	// The reference's words for a limit past either of its two bounds
	// (2026-09-05 batch4 idx 8 `rec85.memories.list.limit-101`, which also
	// recorded 200 and 1000, and idx 11 `rec85.memories.list.limit-1001`), and
	// for depth=2 (2026-09-02 free_batch1 idx 13 `mem.list.depth2`; #540),
	// which a depth that is not an integer shares. A depth under 1 is bounded
	// in other words, recorded beside a path_prefix (idx 16
	// `mem.list.prefix/x/.depth0`, idx 19 `mem.list.prefix/.depth0`; #549) and
	// without one, and for -1 (2026-10-22 memory-list-order idx 34
	// `depth0.no-prefix`, idx 36 `depth.negative-root-prefix`; #979). A
	// path_prefix sent empty is refused ahead of the depth (idx 35
	// `depth0.empty-prefix`); alone it was not recorded.
	const inner = "limit: value must be greater than or equal to 1 and less than or equal to 100"
	const depthZero = "depth: must be greater than or equal to 1"
	const emptyPrefix = "invalid parameter 'path_prefix' in query: empty value is not allowed"
	for q, msg := range map[string]string{
		"limit=101": inner, "limit=1000": inner,
		"limit=1001": "limit: must be greater than or equal to 1 and less than or equal to 1000",
		"depth=2":    "depth must be 0 or 1 when provided", "depth=all": "depth must be 0 or 1 when provided",
		"depth=0": depthZero, "depth=-1": depthZero, "depth=-99999999999999999999": depthZero,
		"depth=99999999999999999999": "depth must be 0 or 1 when provided",
		// A token that does not decode takes the reference's words
		// (2026-10-24 tool-name-page-tokens idx 47–48; #983).
		"page=@@@":                "invalid page token",
		"path_prefix=%2F&depth=0": depthZero, "path_prefix=%2Fx%2F&depth=0": depthZero,
		"path_prefix=%2F&depth=-1": depthZero, "path_prefix=%2Fx%2F&depth=-1": depthZero,
		"path_prefix=": emptyPrefix, "path_prefix=&depth=0": emptyPrefix,
	} {
		t.Run(q, func(t *testing.T) {
			var want pageHeaders
			if msg == depthZero || msg == emptyPrefix || q == "page=@@@" {
				want.cache = "no-store"
			}
			checkPageRefusal(t, s, "/v1/memory_stores/"+store+"/memories?"+q, msg, want)
		})
	}
	// A cursor from another list's grammar is not a depth=1 memory cursor.
	// Without a depth the list is time-keyed like the store list, so there the
	// grammar cannot tell the two lists' cursors apart.
	status, body = s.do(http.MethodGet, "/v1/memory_stores?limit=1", nil)
	if status != http.StatusOK {
		t.Fatalf("store list: status %d (%v)", status, body)
	}
	status, resp := s.do(http.MethodGet, "/v1/memory_stores/"+store+"/memories?depth=1&page="+wantCursor(t, body), nil)
	wantInvalidRequest(t, "a store-list cursor at depth=1", status, resp,
		"page token does not match this request's parameters or API version; restart pagination from the first page")
}

// path_prefix is a literal prefix match, and depth=1 rolls everything below the
// next segment into one memory_prefix item that interleaves with memories in
// path order — including across a page boundary.
func TestMemoryListPrefixAndDepth(t *testing.T) {
	s := newTestServer(t)
	store := createMemoryStore(t, s, "tree")
	for _, path := range []string{
		"/100%/x", "/1000/x", "/a_b/x", "/acb/x",
		"/notes/deep/b.md", "/notes/a.md", "/notes/deep/c.md", "/notes-archive/old.md",
		"/z.md",
	} {
		createMemory(t, s, store, path, "x")
	}
	list := func(t *testing.T, q string) []string {
		t.Helper()
		status, body := s.do(http.MethodGet, "/v1/memory_stores/"+store+"/memories?limit=100&"+q, nil)
		if status != http.StatusOK {
			t.Fatalf("list %s: status %d (%v)", q, status, body)
		}
		return memoryPaths(t, body)
	}

	// Segment alignment: /notes/ must not reach /notes-archive/. Without a
	// depth the list stays newest first under a prefix too. The three were
	// written out of path order, so neither path order nor its reverse gives
	// this answer.
	if got := list(t, "path_prefix=%2Fnotes%2F"); !slices.Equal(got,
		[]string{"/notes/deep/c.md", "/notes/a.md", "/notes/deep/b.md"}) {
		t.Errorf("path_prefix=/notes/ = %v", got)
	}
	// Literal metacharacters: neither `_` nor `%` is a wildcard. As patterns,
	// /a_b/ would reach /acb/x and /100%/ would reach /1000/x.
	if got := list(t, "path_prefix="+url.QueryEscape("/a_b/")); !slices.Equal(got, []string{"/a_b/x"}) {
		t.Errorf("path_prefix=/a_b/ = %v", got)
	}
	if got := list(t, "path_prefix="+url.QueryEscape("/100%/")); !slices.Equal(got, []string{"/100%/x"}) {
		t.Errorf("path_prefix=/100%%/ = %v", got)
	}
	// A prefix that does not end with "/" is refused in the reference's words
	// (2026-09-02 free_batch1 `mem.list.prefix/x`; #549), at either depth, so
	// /notes cannot reach /notes-archive/ by matching bytes.
	// It comes before depth is read and before the store is looked up, an
	// order docs/DIVERGENCES.md registers as inferred.
	const unslashed = "path_prefix must be segment-aligned and end with /"
	for _, q := range []string{"path_prefix=%2Fx", "path_prefix=%2Fnotes", "depth=1&path_prefix=%2Fnotes",
		"path_prefix=" + url.QueryEscape("/a_b"), "path_prefix=%2Fx&depth=2"} {
		status, body := s.do(http.MethodGet, "/v1/memory_stores/"+store+"/memories?"+q, nil)
		wantInvalidRequest(t, q, status, body, unslashed)
	}
	status, body := s.do(http.MethodGet, "/v1/memory_stores/memstore_0000000000000000000000gk/memories?path_prefix=%2Fx", nil)
	wantInvalidRequest(t, "a missing store", status, body, unslashed)
	// The October 22 memory-list-order capture (rows 37–40) checks depth
	// before the store. Row 38's zeroes are legal in local IDs, so the
	// missing store returns 404 here. All four errors prohibit caching.
	const recordedID = "memstore_01KjguWkm5aE3snTZqYkkZKA"
	const zerosID = "memstore_010000000000000000000000"
	for _, id := range []string{"memstore_0000000000000000000000gk", zerosID, recordedID} {
		path := "/v1/memory_stores/" + id + "/memories"
		for _, q := range []string{"path_prefix=%2Fx%2F&depth=0", "path_prefix=%2F&depth=0", "depth=0"} {
			checkPageRefusal(t, s, path+"?"+q, "depth: must be greater than or equal to 1", pageHeaders{cache: "no-store"})
		}
		checkListError(t, s, path, http.StatusNotFound, "not_found_error", "memory store "+id+" not found", pageHeaders{cache: "no-store"})
	}
	// An omitted prefix means "/", which is every path. The unrecorded
	// "segment-aligned" neighbours still match literally.
	for _, q := range []string{"", "path_prefix=%2F"} {
		if got := list(t, q); len(got) != 9 {
			t.Errorf("%q returned %d rows, want all 9: %v", q, len(got), got)
		}
	}
	for _, q := range []string{"path_prefix=notes%2F", "path_prefix=%2Fnotes%2F%2F"} {
		if got := list(t, q); len(got) != 0 {
			t.Errorf("%s = %v, want none", q, got)
		}
	}

	// depth=1 is ls: immediate children, everything deeper rolled up.
	if got := list(t, "depth=1"); !slices.Equal(got, []string{
		"prefix:/100%/", "prefix:/1000/", "prefix:/a_b/", "prefix:/acb/",
		"prefix:/notes-archive/", "prefix:/notes/", "/z.md",
	}) {
		t.Errorf("depth=1 at the root = %v", got)
	}
	if got := list(t, "depth=1&path_prefix=%2Fnotes%2F"); !slices.Equal(got,
		[]string{"/notes/a.md", "prefix:/notes/deep/"}) {
		t.Errorf("depth=1 under /notes/ = %v", got)
	}
	// A prefix rollup can be drilled into by passing it straight back.
	if got := list(t, "depth=1&path_prefix=%2Fnotes%2Fdeep%2F"); !slices.Equal(got,
		[]string{"/notes/deep/b.md", "/notes/deep/c.md"}) {
		t.Errorf("drilling into /notes/deep/ = %v", got)
	}

	// The rollup interleaves in path order across a page boundary: seven items
	// at depth=1, walked two at a time, must come back in the same order and
	// with no item repeated or skipped.
	var seen []string
	query := "/v1/memory_stores/" + store + "/memories?depth=1&limit=2"
	for page := 0; page < 5; page++ {
		status, body := s.do(http.MethodGet, query, nil)
		if status != http.StatusOK {
			t.Fatalf("depth=1 page %d: status %d (%v)", page, status, body)
		}
		seen = append(seen, memoryPaths(t, body)...)
		cursor := nextPage(t, body)
		if cursor == "" {
			break
		}
		if page == 0 {
			checkPagePositions(t, cursor, false, func(v string) (int, map[string]any) {
				return s.do(http.MethodGet, query+"&page="+v, nil)
			})
		}
		query = "/v1/memory_stores/" + store + "/memories?depth=1&limit=2&page=" + cursor
	}
	if !slices.Equal(seen, []string{
		"prefix:/100%/", "prefix:/1000/", "prefix:/a_b/", "prefix:/acb/",
		"prefix:/notes-archive/", "prefix:/notes/", "/z.md",
	}) {
		t.Errorf("the paged depth=1 walk = %v", seen)
	}

	// A full depth=1 page that ends in a prefix carries a cursor even when
	// nothing follows it, and that cursor leads to an empty page without one, as
	// the reference was recorded answering (2026-10-22 memory-list-order idx
	// 25–28 `pages.depth.1`–`pages.depth.4`; #979). Without a depth a full last
	// page carries none, which was not recorded (docs/DIVERGENCES.md).
	status, body = s.do(http.MethodGet, "/v1/memory_stores/"+store+"/memories?depth=1&limit=2&path_prefix=%2Fnotes%2F", nil)
	if got := memoryPaths(t, body); status != http.StatusOK || len(got) != 2 {
		t.Fatalf("a full depth=1 page: status %d, %v", status, got)
	}
	status, body = s.do(http.MethodGet, "/v1/memory_stores/"+store+"/memories?depth=1&limit=2&path_prefix=%2Fnotes%2F&page="+wantCursor(t, body), nil)
	if got := memoryPaths(t, body); status != http.StatusOK || len(got) != 0 || nextPage(t, body) != "" {
		t.Errorf("the page after a full last depth=1 page: status %d, %v, next_page %q, want none of either",
			status, got, nextPage(t, body))
	}
	// One that ends in a memory carries a cursor only when a row follows it
	// (2026-10-24 tool-name-page-tokens idx 43 and 52, `page.third.memories`).
	status, body = s.do(http.MethodGet, "/v1/memory_stores/"+store+"/memories?depth=1&limit=2&path_prefix=%2Fnotes%2Fdeep%2F", nil)
	if got := memoryPaths(t, body); status != http.StatusOK || len(got) != 2 || nextPage(t, body) != "" {
		t.Errorf("a full last depth=1 page ending in a memory: status %d, %v, next_page %q, want 2 rows and none",
			status, got, nextPage(t, body))
	}
	status, body = s.do(http.MethodGet, "/v1/memory_stores/"+store+"/memories?depth=1&limit=1&path_prefix=%2Fnotes%2F", nil)
	if got := memoryPaths(t, body); status != http.StatusOK || !slices.Equal(got, []string{"/notes/a.md"}) || nextPage(t, body) == "" {
		t.Errorf("a full depth=1 page ending in a memory, a prefix after it: status %d, %v, next_page %q, want a cursor",
			status, got, nextPage(t, body))
	}
	status, body = s.do(http.MethodGet, "/v1/memory_stores/"+store+"/memories?limit=9", nil)
	if got := memoryPaths(t, body); status != http.StatusOK || len(got) != 9 || nextPage(t, body) != "" {
		t.Errorf("a full last page without a depth: status %d, %d rows, next_page %q, want 9 and none",
			status, len(got), nextPage(t, body))
	}

	// A cursor belongs to the depth that issued it. depth=1 pages by path and
	// the list without a depth pages by time, so each refuses the other's, in
	// the reference's words (2026-10-22 memory-list-order idx 32
	// `cursor.depth-to-flat`, idx 33 `cursor.flat-to-depth`; #979).
	status, body = s.do(http.MethodGet, "/v1/memory_stores/"+store+"/memories?depth=1&limit=2", nil)
	if status != http.StatusOK {
		t.Fatalf("depth=1 first page: status %d (%v)", status, body)
	}
	pathCursor := wantCursor(t, body)
	status, body = s.do(http.MethodGet, "/v1/memory_stores/"+store+"/memories?limit=2", nil)
	if status != http.StatusOK {
		t.Fatalf("first page: status %d (%v)", status, body)
	}
	timeCursor := wantCursor(t, body)
	for _, q := range []string{"page=" + pathCursor, "depth=1&page=" + timeCursor} {
		checkPageRefusal(t, s, "/v1/memory_stores/"+store+"/memories?"+q,
			"page token does not match this request's parameters or API version; restart pagination from the first page",
			pageHeaders{cache: "no-store"})
	}

	// A depth=1 cursor is not bound to limit, view or path_prefix: the
	// reference accepted one resent with each changed (2026-10-24
	// tool-name-page-tokens idx 43–45). Under another limit the walk goes on.
	// Under another path_prefix the reference answered an empty page and this
	// list serves the rows after the cursor, which #78 tracks.
	status, body = s.do(http.MethodGet, "/v1/memory_stores/"+store+"/memories?depth=1&limit=3&page="+pathCursor, nil)
	if got := memoryPaths(t, body); status != http.StatusOK ||
		!slices.Equal(got, []string{"prefix:/a_b/", "prefix:/acb/", "prefix:/notes-archive/"}) {
		t.Errorf("a depth=1 cursor under another limit: status %d, %v", status, got)
	}
	for _, q := range []string{"view=full", "path_prefix=%2Fnotes%2F"} {
		status, body := s.do(http.MethodGet, "/v1/memory_stores/"+store+"/memories?depth=1&limit=2&"+q+"&page="+pathCursor, nil)
		if status != http.StatusOK {
			t.Errorf("a depth=1 cursor under %s: status %d (%v)", q, status, body)
		}
	}
}

// Rows that share a created_at are ordered by id, newest first, as the
// memory-versions list documents for itself; the memories list documents no
// tiebreak, so docs/DIVERGENCES.md registers this one as inferred. Planted in
// one statement, the three rows share its now(), and their ids run against
// their paths so neither path order nor its reverse passes.
func TestMemoryListBreaksATieOnID(t *testing.T) {
	s := newTestServer(t)
	store := createMemoryStore(t, s, "tied")
	if _, err := s.pool.Exec(t.Context(),
		`INSERT INTO memories (id, memory_store_id, path, content, content_sha256,
		                       content_size_bytes, memory_version_id)
		 SELECT 'mem_' || lpad(i::text, 24, '0'), $1, p, '', $2, 0,
		        'memver_' || lpad(i::text, 24, '0')
		   FROM unnest(ARRAY['/c.md', '/a.md', '/b.md']) WITH ORDINALITY AS t(p, i)`,
		store, digest("")); err != nil {
		t.Fatalf("plant three memories: %v", err)
	}
	want := []string{"/b.md", "/a.md", "/c.md"}

	status, body := s.do(http.MethodGet, "/v1/memory_stores/"+store+"/memories", nil)
	if got := memoryPaths(t, body); status != http.StatusOK || !slices.Equal(got, want) {
		t.Errorf("list: status %d, %v, want %v", status, got, want)
	}
	// The cursor carries the id, so a walk through the tie, one row a page,
	// takes each row once.
	var seen []string
	query := "/v1/memory_stores/" + store + "/memories?limit=1"
	for page := 0; page < 4; page++ {
		status, body := s.do(http.MethodGet, query, nil)
		if status != http.StatusOK {
			t.Fatalf("page %d: status %d (%v)", page, status, body)
		}
		seen = append(seen, memoryPaths(t, body)...)
		cursor := nextPage(t, body)
		if cursor == "" {
			break
		}
		query = "/v1/memory_stores/" + store + "/memories?limit=1&page=" + cursor
	}
	if !slices.Equal(seen, want) {
		t.Errorf("the paged walk through a tie = %v, want %v", seen, want)
	}
}

// Plant close to the limit without thousands of HTTP requests.
func seedMemories(t *testing.T, s *tserver, store string, n int) {
	t.Helper()
	if _, err := s.pool.Exec(t.Context(),
		`INSERT INTO memories (id, memory_store_id, path, content, content_sha256,
		                       content_size_bytes, memory_version_id)
		 SELECT 'mem_' || lpad(i::text, 24, '0'), $1, '/bulk/' || i, '', $2, 0,
		        'memver_' || lpad(i::text, 24, '0')
		   FROM generate_series(1, $3::int) i`, store, digest(""), n); err != nil {
		t.Fatalf("plant %d memories: %v", n, err)
	}
}

func TestMemoryStoreLastSlot(t *testing.T) {
	s := newTestServer(t)
	store := createMemoryStore(t, s, "last-slot")
	seedMemories(t, s, store, memsync.MaxMemoriesPerStore-1)

	// Let both requests read but hold back the first INSERT. Without
	// serialization on the store row both would count the same free slot.
	ctx := t.Context()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `LOCK TABLE memories IN SHARE MODE`); err != nil {
		t.Fatal(err)
	}
	paths := []string{"/first.md", "/second.md"}
	var pending []<-chan reply
	for _, path := range paths {
		pending = append(pending, s.sendAsync(http.MethodPost, "/v1/memory_stores/"+store+"/memories",
			map[string]any{"path": path, "content": "x"},
			map[string]string{"x-api-key": testKey, "content-type": "application/json"}))
	}
	awaitLockWaiters(t, s.pool, len(pending))
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	var winner string
	for i, done := range pending {
		r := awaitReply(t, done)
		if r.err != nil {
			t.Fatal(r.err)
		}
		var body map[string]any
		if err := json.Unmarshal([]byte(r.body), &body); err != nil {
			t.Fatal(err)
		}
		if r.code == http.StatusOK {
			if winner != "" || body["path"] != paths[i] {
				t.Fatalf("unexpected success for %s after %q: %s", paths[i], winner, r.body)
			}
			winner = paths[i]
			continue
		}
		wantErr(t, r.code, body, http.StatusBadRequest, "invalid_request_error")
		if !strings.Contains(r.body, fmt.Sprintf("holds %d memories", memsync.MaxMemoriesPerStore)) {
			t.Errorf("unexpected refusal: %s", r.body)
		}
	}
	var total, matched int
	if err := s.pool.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE path = $2)
		FROM memories WHERE memory_store_id = $1`, store, winner).Scan(&total, &matched); err != nil {
		t.Fatal(err)
	}
	if winner == "" || total != memsync.MaxMemoriesPerStore || matched != 1 {
		t.Fatalf("winner %q, %d memories, %d matching", winner, total, matched)
	}
}

func TestMemoryStoreCapacity(t *testing.T) {
	s := newTestServer(t)
	store := createMemoryStore(t, s, "full")
	seedMemories(t, s, store, 2000)
	status, body := s.do(http.MethodPost, "/v1/memory_stores/"+store+"/memories",
		map[string]any{"path": "/one-more.md", "content": "x"})
	wantErr(t, status, body, http.StatusBadRequest, "invalid_request_error")
	if msg, _ := body["error"].(map[string]any)["message"].(string); !strings.Contains(msg, "2000 memories") {
		t.Errorf("cap message = %q, want it to name the cap", msg)
	}
	// The cap is on new memories only.
	status, body = s.do(http.MethodPost,
		"/v1/memory_stores/"+store+"/memories/mem_"+strings.Repeat("0", 23)+"1",
		map[string]any{"content": "still editable"})
	if status != http.StatusOK {
		t.Fatalf("editing an existing memory at the cap: status %d (%v)", status, body)
	}
}

// An archived store takes no new content (decision 3): its memories still
// read, a create or an update answers the store's own 400, and a delete — an
// erasure, not new content — is admitted, as the reference admits it (the
// 2026-09-02 recording, #685).
func TestMemoryArchivedStoreRefusesNewContentAdmitsDelete(t *testing.T) {
	s := newTestServer(t)
	store := createMemoryStore(t, s, "archived")
	id := createMemory(t, s, store, "/kept.md", "bytes")["id"].(string)
	if status, body := s.do(http.MethodPost, "/v1/memory_stores/"+store+"/archive", nil); status != http.StatusOK {
		t.Fatalf("archive: status %d (%v)", status, body)
	}

	for _, call := range []struct {
		method, path string
		body         map[string]any
	}{
		{http.MethodPost, "/v1/memory_stores/" + store + "/memories", map[string]any{"path": "/new.md", "content": "x"}},
		{http.MethodPost, "/v1/memory_stores/" + store + "/memories/" + id, map[string]any{"content": "x"}},
	} {
		// The reference's words on both routes (2026-09-02 free_batch1 idx 83
		// `mem.create.on-archived-store`, idx 106 `mem.update.archived-store`;
		// #540).
		status, body := s.do(call.method, call.path, call.body)
		wantInvalidRequest(t, call.method+" "+call.path+" on an archived store", status, body,
			"cannot modify archived resource: memory store "+store)
	}
	if status, body := s.do(http.MethodGet, "/v1/memory_stores/"+store+"/memories/"+id, nil); status != http.StatusOK || body["content"] != "bytes" {
		t.Fatalf("read on an archived store: status %d (%v)", status, body)
	}
	if status, body := s.do(http.MethodGet, "/v1/memory_stores/"+store+"/memories", nil); status != http.StatusOK || len(memoryRows(t, body)) != 1 {
		t.Fatalf("list on an archived store: status %d (%v)", status, body)
	}

	status, body := s.do(http.MethodDelete, "/v1/memory_stores/"+store+"/memories/"+id, nil)
	if status != http.StatusOK || body["id"] != id || body["type"] != "memory_deleted" {
		t.Fatalf("delete on an archived store: status %d (%v)", status, body)
	}
	if status, body := s.do(http.MethodGet, "/v1/memory_stores/"+store+"/memories/"+id, nil); status != http.StatusNotFound {
		t.Fatalf("read after the delete: status %d (%v)", status, body)
	}
	if n := countVersions(t, s, store); n != 2 {
		t.Errorf("versions = %d, want 2 (created, deleted)", n)
	}
}

// "The store and all its memories and versions are no longer retrievable" — by
// the ON DELETE CASCADE 0029 gives both tables, so the tombstone is one
// statement rather than a containment scan.
func TestMemoryStoreDeleteCascades(t *testing.T) {
	s := newTestServer(t)
	store := createMemoryStore(t, s, "doomed")
	id := createMemory(t, s, store, "/a.md", "one")["id"].(string)
	if status, body := s.do(http.MethodPost, "/v1/memory_stores/"+store+"/memories/"+id,
		map[string]any{"content": "two"}); status != http.StatusOK {
		t.Fatalf("update: status %d (%v)", status, body)
	}
	if n := countVersions(t, s, store); n != 2 {
		t.Fatalf("versions before delete = %d, want 2", n)
	}
	if status, body := s.do(http.MethodDelete, "/v1/memory_stores/"+store, nil); status != http.StatusOK {
		t.Fatalf("delete store: status %d (%v)", status, body)
	}
	var memories int
	if err := s.pool.QueryRow(t.Context(),
		`SELECT count(*) FROM memories WHERE memory_store_id = $1`, store).Scan(&memories); err != nil {
		t.Fatalf("count memories: %v", err)
	}
	if memories != 0 || countVersions(t, s, store) != 0 {
		t.Errorf("after the store's delete: %d memories, %d versions", memories, countVersions(t, s, store))
	}
	for _, path := range []string{"/memories", "/memories/" + id, "/memory_versions"} {
		if status, body := s.do(http.MethodGet, "/v1/memory_stores/"+store+path, nil); status != http.StatusNotFound {
			t.Errorf("GET %s after the store's delete: status %d (%v)", path, status, body)
		}
	}
}

func TestMemoryMethodNotAllowed(t *testing.T) {
	s := newTestServer(t)
	store := createMemoryStore(t, s, "fallbacks")
	id := createMemory(t, s, store, "/a.md", "x")["id"].(string)
	base := "/v1/memory_stores/" + store

	for _, call := range []struct{ method, path string }{
		{http.MethodPut, base + "/memories"},
		{http.MethodDelete, base + "/memories"},
		{http.MethodPut, base + "/memories/" + id},
		{http.MethodPost, base + "/memory_versions"},
		{http.MethodDelete, base + "/memory_versions"},
		{http.MethodPost, base + "/memory_versions/memver_nonexistent"},
		{http.MethodDelete, base + "/memory_versions/memver_nonexistent"},
		{http.MethodGet, base + "/memory_versions/memver_nonexistent/redact"},
	} {
		status, body := s.do(call.method, call.path, nil)
		wantErr(t, status, body, http.StatusMethodNotAllowed, "invalid_request_error")
	}
}

// The memories list at depth=1 must order by bytes on every database this
// platform runs against, and no test here can prove that: the suite's
// postgres:16-alpine is musl, which sorts en_US.utf8 as bytes anyway, so a
// page reordered on Cloud SQL's glibc would still come back correct here.
// Two things ARE checkable, and together they are why listMemories can rely
// on a bare `ORDER BY key`. The column's own collation is "C" — the migration
// says so, and this asks the database rather than the file. And an explicitly
// collated expression keeps that collation out through a subquery, which is
// the derivation rule the list query leans on when it collates the rolled key
// once, inside.
func TestMemoryPathsSortUnderTheCCollation(t *testing.T) {
	s := newTestServer(t)
	store := createMemoryStore(t, s, "collation")
	createMemory(t, s, store, "/B.md", "upper")
	createMemory(t, s, store, "/a.md", "lower")

	var column string
	if err := s.pool.QueryRow(t.Context(),
		`SELECT pg_collation_for(path) FROM memories LIMIT 1`).Scan(&column); err != nil {
		t.Fatalf("read the column's collation: %v", err)
	}
	var key string
	if err := s.pool.QueryRow(t.Context(),
		`SELECT pg_collation_for(key) FROM (
		   SELECT (CASE WHEN false THEN '' ELSE path END) COLLATE "C" AS key FROM memories
		 ) rolled LIMIT 1`).Scan(&key); err != nil {
		t.Fatalf("read the rolled key's collation: %v", err)
	}
	if column != `"C"` || key != `"C"` {
		t.Errorf(`collations: path %s, the rolled key %s — want "C" for both`, column, key)
	}

	// And on this database that is the order the endpoint serves at depth=1:
	// uppercase before lowercase, which is byte order and not en_US's. /a.md
	// is the newer, so the list without a depth gives the opposite order.
	status, body := s.do(http.MethodGet, "/v1/memory_stores/"+store+"/memories?depth=1", nil)
	if status != http.StatusOK {
		t.Fatalf("list: status %d (%v)", status, body)
	}
	if got := memoryPaths(t, body); !slices.Equal(got, []string{"/B.md", "/a.md"}) {
		t.Errorf("list order = %v, want /B.md before /a.md", got)
	}
}

// A null content or path, an empty update body and a null precondition hash
// take the reference's recorded words (2026-09-03 batch1
// `memory.create.content-null`, `memory.update.content-null`,
// `memory.update.content-and-path-null`, `memory.update.empty-body`,
// `memory.update.precondition-sha-null`), each refusal leaving the memory as
// it was (`memory.get.after-null-updates`).
func TestMemoryNullsTakeTheRecordedWords(t *testing.T) {
	s := newTestServer(t)
	store := createMemoryStore(t, s, "nulls")
	base := "/v1/memory_stores/" + store + "/memories"

	status, body := s.do(http.MethodPost, base, map[string]any{"path": "/n.md", "content": nil})
	wantInvalidRequest(t, "create with a null content", status, body, "content: value is required")

	id := createMemory(t, s, store, "/n.md", "original")["id"].(string)
	_, before := s.do(http.MethodGet, base+"/"+id, nil)
	for _, patch := range []map[string]any{{"content": nil}, {"content": nil, "path": nil}, {}} {
		status, body := s.do(http.MethodPost, base+"/"+id, patch)
		wantInvalidRequest(t, fmt.Sprintf("update with %v", patch), status, body,
			"v1_update_memory_params: at least one of content or path must be provided")
	}
	status, body = s.do(http.MethodPost, base+"/"+id, map[string]any{
		"content": "changed", "precondition": map[string]any{"type": "content_sha256", "content_sha256": nil}})
	wantInvalidRequest(t, "a null precondition hash", status, body, "precondition.content_sha256: Value is not nullable")
	if _, after := s.do(http.MethodGet, base+"/"+id, nil); !reflect.DeepEqual(after, before) {
		t.Errorf("a refused update changed the memory: %v, was %v", after, before)
	}
}

// A memory is stamped when it is written, not when its transaction began
// (#975), as its versions are (#552). A create that waits on the store lock is
// stamped after the writer it waited on commits, so the list, ordered on
// created_at, follows the commits. now(), frozen at BEGIN, would stamp it at
// least hold earlier. A create's two stamps are one reading, so they are
// equal, as the reference shows them, and they come just before its version's.
// TestMemoryVersionIsStampedAfterTheLockWait pins an update the same way, and
// argues the margins.
func TestMemoryIsStampedAfterTheLockWait(t *testing.T) {
	const hold = 200 * time.Millisecond
	s := newTestServer(t)
	store := createMemoryStore(t, s, "notes")

	released := sendPastTheStoreLock(t, s, store, hold, "/v1/memory_stores/"+store+"/memories",
		map[string]any{"path": "/a.md", "content": "a"})
	var id string
	var created time.Time
	if err := s.pool.QueryRow(t.Context(),
		`SELECT id, created_at FROM memories WHERE memory_store_id = $1 AND path = '/a.md'`, store).
		Scan(&id, &created); err != nil {
		t.Fatalf("read the memory: %v", err)
	}
	updated, version := stampsOf(t, s, id)
	if !created.After(released.Add(-hold / 2)) {
		t.Errorf("created_at is %s, before the lock it waited on was released at %s",
			created.Format(time.RFC3339Nano), released.Format(time.RFC3339Nano))
	}
	if !created.Equal(updated) {
		t.Errorf("created_at %s and updated_at %s differ",
			created.Format(time.RFC3339Nano), updated.Format(time.RFC3339Nano))
	}
	if created.After(version) {
		t.Errorf("created_at %s is after its version's created_at %s",
			created.Format(time.RFC3339Nano), version.Format(time.RFC3339Nano))
	}
}
