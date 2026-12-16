package api_test

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	sdk "github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/login"
)

// The memory-version wire surface (plan 36 slice 2, #52): one immutable
// attributed row per non-no-op mutation, per the SDK's
// BetaManagedAgentsMemoryVersion (checked against anthropic-sdk-go v1.70.1 —
// betamemorystorememoryversion.go BetaManagedAgentsMemoryVersion), with the
// nulls the spec states for a `deleted` operation and for redaction (checked
// against anthropic-sdk-go v1.70.1 — spec
// components.schemas.BetaManagedAgentsMemoryVersion).

func listVersions(t *testing.T, s *tserver, storeID, query string) []map[string]any {
	t.Helper()
	path := "/v1/memory_stores/" + storeID + "/memory_versions"
	if query != "" {
		path += "?" + query
	}
	status, body := s.do(http.MethodGet, path, nil)
	if status != http.StatusOK {
		t.Fatalf("list versions %q: status %d (%v)", query, status, body)
	}
	return listData(t, body)
}

// stampVersions is stampCreatedAt for one memory store's versions, with the
// guarantee this listing needs on top: every row of the store must be named,
// which is why the count is checked. One left out keeps its own stamp, newer
// than the whole stamped band, and lists first, silently moving every position
// the caller then asserts on. Three are named by the id their own responses
// returned and the fourth by exclusion, as the call site's query shows.
//
// The order of these rows is the wire contract the test below exists to pin, so
// it cannot be sidestepped by comparing a sorted list the way #525 was, and it
// cannot be left to the clock either — the listing orders on
// `created_at DESC, id DESC`, four HTTP requests leave a few milliseconds
// between rows (#551 carries the measurements), and #411 recorded this
// hardware's database clock stepping 20ms backwards.
//
// What this does give up is worth naming: the listing's order no longer comes
// from the platform's own stamps, so the test stops witnessing that successive
// versions get increasing timestamps. The writers stamp each version after the
// store lock (#552), which orders them as far as the database clock keeps
// time (#411); TestMemoryVersionIsStampedAfterTheLockWait pins which clock
// stamps them. The contract this test pins, that the handler returns them
// newest first, is exercised exactly as before. Inverting the handler's ORDER
// BY still fails this test.
func stampVersions(t *testing.T, s *tserver, storeID string, oldestFirst ...string) {
	t.Helper()
	var held int
	if err := s.pool.QueryRow(t.Context(),
		`SELECT count(*) FROM memory_versions WHERE memory_store_id = $1`, storeID).Scan(&held); err != nil {
		t.Fatalf("count the versions of %s: %v", storeID, err)
	}
	if held != len(oldestFirst) {
		t.Fatalf("%s holds %d version rows and %d were named; an unnamed row keeps its own stamp",
			storeID, held, len(oldestFirst))
	}
	stampCreatedAt(t, s, "memory_versions", oldestFirst...)
}

// sendPastTheStoreLock sends one memory write while another transaction holds
// the store's lock, holds it for hold once the write waits on it, and returns
// the database clock at the release. The holder rolls back on every path, so a
// test that fails before the commit still returns its connection to the pool,
// whose close would otherwise wait for it.
func sendPastTheStoreLock(t *testing.T, s *tserver, store string, hold time.Duration,
	path string, body map[string]any) time.Time {
	t.Helper()
	ctx := t.Context()
	holder, err := s.pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin the lock holder: %v", err)
	}
	defer func() { _ = holder.Rollback(ctx) }()
	var pid int
	if err := holder.QueryRow(ctx,
		`SELECT pg_backend_pid() FROM memory_stores WHERE id = $1 FOR UPDATE`, store).Scan(&pid); err != nil {
		t.Fatalf("take the store lock: %v", err)
	}

	done := s.sendAsync(http.MethodPost, path, body, map[string]string{"x-api-key": testKey})
	waitUntilBlockedOnALock(t, s.pool, pid, done)
	time.Sleep(hold)
	var released time.Time
	if err := holder.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&released); err != nil {
		t.Fatalf("read the clock: %v", err)
	}
	if err := holder.Commit(ctx); err != nil {
		t.Fatalf("release the store lock: %v", err)
	}
	if r := awaitReply(t, done); r.err != nil || r.code != http.StatusOK {
		t.Fatalf("POST %s: %d %s (%v)", path, r.code, r.body, r.err)
	}
	return released
}

// stampsOf reads a memory's updated_at and its head version's created_at.
func stampsOf(t *testing.T, s *tserver, memoryID string) (updated, version time.Time) {
	t.Helper()
	if err := s.pool.QueryRow(t.Context(),
		`SELECT m.updated_at, v.created_at FROM memories m JOIN memory_versions v ON v.id = m.memory_version_id
		  WHERE m.id = $1`, memoryID).Scan(&updated, &version); err != nil {
		t.Fatalf("read the stamps of %s: %v", memoryID, err)
	}
	return updated, version
}

// A version is stamped when it is written, not when its transaction began
// (#552): an update that waits on the store lock is stamped after the writer
// it waited on commits. now(), frozen at the update's BEGIN, would stamp it at
// least hold earlier. So is the memory's updated_at (#975), just before the
// version, as the reference stamps the two. The assertion gives back half of
// hold, so a database clock stepping backwards (#411 recorded 20ms) cannot
// fail it: the test tells which clock stamped the row, not whether that clock
// is monotonic. The memory and its version are two statements apart, and only
// a clock step inside that gap could put the version first.
func TestMemoryVersionIsStampedAfterTheLockWait(t *testing.T) {
	const hold = 200 * time.Millisecond
	s := newTestServer(t)
	store := createMemoryStore(t, s, "notes")
	id := createMemory(t, s, store, "/a.md", "first")["id"].(string)

	released := sendPastTheStoreLock(t, s, store, hold, "/v1/memory_stores/"+store+"/memories/"+id,
		map[string]any{"content": "second"})
	updated, stamped := stampsOf(t, s, id)
	if !stamped.After(released.Add(-hold / 2)) {
		t.Errorf("the update's version is stamped %s, before the lock it waited on was released at %s",
			stamped.Format(time.RFC3339Nano), released.Format(time.RFC3339Nano))
	}
	if !updated.After(released.Add(-hold / 2)) {
		t.Errorf("the memory's updated_at is %s, before the lock it waited on was released at %s",
			updated.Format(time.RFC3339Nano), released.Format(time.RFC3339Nano))
	}
	if updated.After(stamped) {
		t.Errorf("the memory's updated_at %s is after its version's created_at %s",
			updated.Format(time.RFC3339Nano), stamped.Format(time.RFC3339Nano))
	}
}

// A redaction is stamped when it is made, not when its transaction began
// (#989): a redaction that waits on the store lock is stamped after the writer
// it waited on commits. now(), frozen at the redaction's BEGIN, would stamp it
// at least hold earlier. The assertion gives back half of hold for the reason
// the test above gives.
func TestMemoryVersionRedactionIsStampedAfterTheLockWait(t *testing.T) {
	const hold = 200 * time.Millisecond
	s := newTestServer(t)
	store := createMemoryStore(t, s, "notes")
	created := createMemory(t, s, store, "/a.md", "first")
	id, older := created["id"].(string), created["memory_version_id"].(string)
	// A head version cannot be redacted, so the create's version is superseded
	// first.
	if status, body := s.do(http.MethodPost, "/v1/memory_stores/"+store+"/memories/"+id,
		map[string]any{"content": "second"}); status != http.StatusOK {
		t.Fatalf("update: status %d (%v)", status, body)
	}

	released := sendPastTheStoreLock(t, s, store, hold,
		"/v1/memory_stores/"+store+"/memory_versions/"+older+"/redact", map[string]any{})
	var redacted time.Time
	if err := s.pool.QueryRow(t.Context(),
		`SELECT redacted_at FROM memory_versions WHERE id = $1`, older).Scan(&redacted); err != nil {
		t.Fatalf("read the redaction stamp of %s: %v", older, err)
	}
	if !redacted.After(released.Add(-hold / 2)) {
		t.Errorf("the version is redacted at %s, before the lock the redaction waited on was released at %s",
			redacted.Format(time.RFC3339Nano), released.Format(time.RFC3339Nano))
	}
}

func TestMemoryVersionsPerOperation(t *testing.T) {
	s := newTestServer(t)
	store := createMemoryStore(t, s, "history")
	created := createMemory(t, s, store, "/notes.md", "one")
	id := created["id"].(string)

	// Every non-no-op mutation appends exactly one row, and all but the delete
	// name in their response the row they appended.
	status, updated := s.do(http.MethodPost, "/v1/memory_stores/"+store+"/memories/"+id,
		map[string]any{"content": "two"})
	if status != http.StatusOK {
		t.Fatalf("update: status %d (%v)", status, updated)
	}
	status, renamed := s.do(http.MethodPost, "/v1/memory_stores/"+store+"/memories/"+id,
		map[string]any{"path": "/renamed.md"})
	if status != http.StatusOK {
		t.Fatalf("rename: status %d (%v)", status, renamed)
	}
	if status, body := s.do(http.MethodDelete, "/v1/memory_stores/"+store+"/memories/"+id, nil); status != http.StatusOK {
		t.Fatalf("delete: status %d (%v)", status, body)
	}

	// The delete answers `{id, type}` and names no version, so its row is taken
	// by exclusion. Not by its `deleted` operation: that is what the assertions
	// below are about, and picking the row by the property under test would
	// leave them asserting the pick.
	wrote := []string{
		created["memory_version_id"].(string),
		updated["memory_version_id"].(string),
		renamed["memory_version_id"].(string),
	}
	var tombstoneID string
	if err := s.pool.QueryRow(t.Context(),
		`SELECT id FROM memory_versions WHERE memory_store_id = $1 AND id <> ALL($2)`,
		store, wrote).Scan(&tombstoneID); err != nil {
		t.Fatalf("find the version the delete wrote: %v", err)
	}
	stampVersions(t, s, store, append(wrote, tombstoneID)...)

	rows := listVersions(t, s, store, "view=full")
	if len(rows) != 4 {
		t.Fatalf("versions = %d, want 4 (created, modified, modified, deleted): %v", len(rows), rows)
	}
	// Newest first, with id as the tiebreak.
	wantOps := []string{"deleted", "modified", "modified", "created"}
	for i, row := range rows {
		if row["operation"] != wantOps[i] {
			t.Errorf("version %d operation = %v, want %s", i, row["operation"], wantOps[i])
		}
		wantFields(t, row, "type", "id", "memory_store_id", "memory_id", "operation",
			"path", "content", "content_size_bytes", "content_sha256", "created_by",
			"created_at", "redacted_at", "redacted_by")
		if row["type"] != "memory_version" || row["memory_id"] != id || row["memory_store_id"] != store {
			t.Errorf("version %d: %v", i, row)
		}
		if !strings.HasPrefix(row["id"].(string), "memver_") {
			t.Errorf("version id %v lacks the memver_ prefix", row["id"])
		}
		if row["redacted_at"] != nil || row["redacted_by"] != nil {
			t.Errorf("version %d is not redacted but says otherwise: %v", i, row)
		}
		// The API key that wrote it, under the reference's api_actor arm.
		actor, _ := row["created_by"].(map[string]any)
		if actor == nil || actor["type"] != "api_actor" || !strings.HasPrefix(actor["api_key_id"].(string), "apikey_") {
			t.Errorf("version %d created_by = %v, want an api_actor", i, row["created_by"])
		}
	}
	// "content … null when … operation is deleted", and the same for the
	// digest and the size — while the path is the one it had when it died.
	tombstone := rows[0]
	if tombstone["content"] != nil || tombstone["content_sha256"] != nil || tombstone["content_size_bytes"] != nil {
		t.Errorf("the deleted version carries content: %v", tombstone)
	}
	if tombstone["path"] != "/renamed.md" {
		t.Errorf("the deleted version's path = %v, want /renamed.md", tombstone["path"])
	}
	// The rename kept the content and appended `modified`.
	if rows[1]["content"] != "two" || rows[1]["path"] != "/renamed.md" {
		t.Errorf("the rename version = %v", rows[1])
	}
	if rows[2]["content"] != "two" || rows[2]["path"] != "/notes.md" {
		t.Errorf("the content version = %v", rows[2])
	}
	if rows[3]["content"] != "one" || rows[3]["content_sha256"] != digest("one") {
		t.Errorf("the create version = %v", rows[3])
	}

	// view: basic hides content, and retrieve defaults to full. The digest and
	// the size survive basic — a sync client diffs on them.
	basic := listVersions(t, s, store, "")
	for _, row := range basic {
		if row["content"] != nil {
			t.Errorf("the list defaults to basic: %v", row)
		}
	}
	if basic[3]["content_sha256"] != digest("one") || basic[3]["content_size_bytes"] != float64(3) {
		t.Errorf("digest/size must survive view=basic: %v", basic[3])
	}
	versionID := rows[3]["id"].(string)
	status, got := s.do(http.MethodGet, "/v1/memory_stores/"+store+"/memory_versions/"+versionID, nil)
	if status != http.StatusOK || got["content"] != "one" {
		t.Fatalf("get version: status %d (%v)", status, got)
	}
	status, got = s.do(http.MethodGet, "/v1/memory_stores/"+store+"/memory_versions/"+versionID+"?view=basic", nil)
	if status != http.StatusOK || got["content"] != nil {
		t.Fatalf("get version view=basic: status %d (%v)", status, got)
	}
	// The lineage of a deleted memory is still listable by its id.
	if rows := listVersions(t, s, store, "memory_id="+id); len(rows) != 4 {
		t.Errorf("the deleted memory's lineage = %d rows, want 4", len(rows))
	}
	// A wrong-prefix or unknown id 404s from the row lookup, a malformed one
	// from checkID before it — the NUL case proving checkID runs at all.
	for _, bad := range []string{
		"memstore_" + strings.Repeat("a", 24), "memver_missing00000000000",
		"not-an-id", "memver_%00",
	} {
		for _, call := range []struct{ method, path string }{
			{http.MethodGet, "/v1/memory_stores/" + store + "/memory_versions/" + bad},
			{http.MethodPost, "/v1/memory_stores/" + store + "/memory_versions/" + bad + "/redact"},
		} {
			if status, body := s.do(call.method, call.path, nil); status != http.StatusNotFound {
				t.Errorf("%s %s: status %d (%v)", call.method, call.path, status, body)
			}
		}
	}

	// The other half of the order the handler is contracted to produce: `id
	// DESC` behind a tie, which rows a second apart never reach and which
	// nothing pinned before (#561). The two newest versions are moved onto one
	// instant and must come back id-descending. Last in the test, because it
	// moves a position everything above reads.
	//
	// That instant is the stamped band's own maximum, read back from the rows
	// rather than taken from a second now() — which would make this case turn
	// on the clock advancing between two statements, the very dependence the
	// stamp above removes.
	//
	// What it catches is a reversed tiebreak, not an absent one: with no id
	// term Postgres may return a tie in any order, so there would be nothing
	// there to assert. And which id is the greater is asked of the database
	// rather than compared in Go, so the assertion means the same under any
	// collation the test cluster is built with.
	pair := []string{wrote[2], tombstoneID}
	if _, err := s.pool.Exec(t.Context(),
		`UPDATE memory_versions SET created_at =
		   (SELECT max(created_at) FROM memory_versions WHERE memory_store_id = $2)
		  WHERE id = ANY($1)`, pair, store); err != nil {
		t.Fatalf("tie the two newest versions: %v", err)
	}
	var hi, lo string
	if err := s.pool.QueryRow(t.Context(),
		`SELECT max(id), min(id) FROM memory_versions WHERE id = ANY($1)`, pair).Scan(&hi, &lo); err != nil {
		t.Fatalf("order the tied ids: %v", err)
	}
	if head := listVersions(t, s, store, ""); head[0]["id"] != hi || head[1]["id"] != lo {
		t.Errorf("tied versions came back %v then %v, want %s then %s (id descending)",
			head[0]["id"], head[1]["id"], hi, lo)
	}
}

func TestMemoryVersionList(t *testing.T) {
	s := newTestServer(t)
	store := createMemoryStore(t, s, "versions")
	first := createMemory(t, s, store, "/a.md", "a")["id"].(string)
	second := createMemory(t, s, store, "/b.md", "b")["id"].(string)
	if status, body := s.do(http.MethodDelete, "/v1/memory_stores/"+store+"/memories/"+second, nil); status != http.StatusOK {
		t.Fatalf("delete: status %d (%v)", status, body)
	}

	if rows := listVersions(t, s, store, "memory_id="+first); len(rows) != 1 || rows[0]["memory_id"] != first {
		t.Errorf("memory_id filter = %v", rows)
	}
	if rows := listVersions(t, s, store, "operation=deleted"); len(rows) != 1 || rows[0]["memory_id"] != second {
		t.Errorf("operation filter = %v", rows)
	}
	// The api_key_id filter reaches inside the actor object.
	var keyID string
	if err := s.pool.QueryRow(t.Context(), `SELECT id FROM api_keys`).Scan(&keyID); err != nil {
		t.Fatalf("read api key: %v", err)
	}
	if rows := listVersions(t, s, store, "api_key_id="+keyID); len(rows) != 3 {
		t.Errorf("api_key_id filter = %d rows, want all 3", len(rows))
	}
	if rows := listVersions(t, s, store, "api_key_id=apikey_nobody"); len(rows) != 0 {
		t.Errorf("an unmatched api_key_id filter = %v", rows)
	}
	// session_id reaches the same object, for the writes slice 4 will make.
	// Planted here rather than waited for: the filter is on the wire now.
	if _, err := s.pool.Exec(t.Context(),
		`UPDATE memory_versions SET created_by = '{"type":"session_actor","session_id":"sesn_synced0000000000000"}'
		  WHERE memory_id = $1`, first); err != nil {
		t.Fatalf("plant a session actor: %v", err)
	}
	rows := listVersions(t, s, store, "session_id=sesn_synced0000000000000")
	if len(rows) != 1 || rows[0]["memory_id"] != first {
		t.Fatalf("session_id filter = %v", rows)
	}
	if actor, _ := rows[0]["created_by"].(map[string]any); actor["type"] != "session_actor" {
		t.Errorf("the planted actor renders as %v", rows[0]["created_by"])
	}
	// service_account_id reaches the same object. This platform writes no
	// service_account_actor, which is what the filter has to answer with an
	// empty page: ignoring it would serve the whole history to a client that
	// asked for one service account's writes.
	status, filtered := s.do(http.MethodGet,
		"/v1/memory_stores/"+store+"/memory_versions?service_account_id=svac_x", nil)
	if status != http.StatusOK {
		t.Fatalf("service_account_id filter: status %d (%v)", status, filtered)
	}
	if got := listData(t, filtered); len(got) != 0 || nextPage(t, filtered) != "" {
		t.Errorf("service_account_id filter = %d rows, cursor %q, want an empty page",
			len(got), nextPage(t, filtered))
	}

	// Inclusive created_at bounds, at the exact boundary.
	all := listVersions(t, s, store, "")
	at, _ := all[1]["created_at"].(string)
	if got := listVersions(t, s, store, "created_at[gte]="+at); len(got) != 2 {
		t.Errorf("created_at[gte] at the boundary = %d rows, want 2", len(got))
	}
	if got := listVersions(t, s, store, "created_at[lte]="+at); len(got) != 2 {
		t.Errorf("created_at[lte] at the boundary = %d rows, want 2", len(got))
	}
	future := time.Now().Add(24 * time.Hour).UTC().Format(time.RFC3339)
	if got := listVersions(t, s, store, "created_at[gte]="+future); len(got) != 0 {
		t.Errorf("a future bound = %v", got)
	}

	for _, q := range []string{
		"limit=0", "limit=101", "limit=abc", "page=@@@", "view=deep",
		"operation=renamed", "memory_id=nonsense", "session_id=nonsense",
		"service_account_id=%00",
	} {
		status, body := s.do(http.MethodGet, "/v1/memory_stores/"+store+"/memory_versions?"+q, nil)
		wantErr(t, status, body, http.StatusBadRequest, "invalid_request_error")
	}
}

func TestMemoryVersionPagination(t *testing.T) {
	s := newTestServer(t)
	// Keep one older version from a different memory past the first page.
	bulk := createMemoryStore(t, s, "many")
	other := createMemory(t, s, bulk, "/other.md", "older")
	target := createMemory(t, s, bulk, "/churn.md", "0")
	id := target["id"].(string)
	all := []string{other["memory_version_id"].(string), target["memory_version_id"].(string)}
	for i := 1; i < 24; i++ {
		status, updated := s.do(http.MethodPost, "/v1/memory_stores/"+bulk+"/memories/"+id,
			map[string]any{"content": fmt.Sprintf("%d", i)})
		if status != http.StatusOK {
			t.Fatalf("churn %d: status %d (%v)", i, status, updated)
		}
		all = append(all, updated["memory_version_id"].(string))
	}
	stampVersions(t, s, bulk, all...)
	slices.Reverse(all)
	// "Listing with view=full caps limit at 20" — silently, as it does on the
	// memories list; view=basic keeps the caller's own limit.
	status, body := s.do(http.MethodGet, "/v1/memory_stores/"+bulk+"/memory_versions?view=full&limit=100", nil)
	if n := len(listData(t, body)); status != http.StatusOK || n != 20 {
		t.Fatalf("view=full limit: status %d, %d rows — want 20 and a cursor", status, n)
	}
	wantCursor(t, body)
	status, body = s.do(http.MethodGet, "/v1/memory_stores/"+bulk+"/memory_versions?view=basic&limit=100", nil)
	if n := len(listData(t, body)); status != http.StatusOK || n != 25 {
		t.Fatalf("view=basic limit=100: status %d, %d rows, want 25", status, n)
	}
	client := sdk.NewClient(option.WithoutEnvironmentDefaults(), option.WithBaseURL(s.url),
		option.WithAPIKey(s.managementKey()), option.WithMaxRetries(0))
	for _, tc := range []struct {
		name   string
		filter bool
		limit  int
	}{
		{"default", false, 0},
		{"filtered", true, 0},
		{"filtered five", true, 5},
		{"five", false, 5},
		{"seven", false, 7},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var params sdk.BetaMemoryStoreMemoryVersionListParams
			want := all
			if tc.filter {
				params.MemoryID = sdk.String(id)
				want = all[:24]
			}
			size := 20
			if tc.limit != 0 {
				size = tc.limit
				params.Limit = sdk.Int(int64(size))
			}
			page, err := client.Beta.MemoryStores.MemoryVersions.List(t.Context(), bulk, params)
			offset := 0
			for len(want) > 0 {
				n := min(size, len(want))
				if err != nil || page == nil || len(page.Data) != n {
					t.Fatalf("after %d versions, wanted a page of %d: %v", offset, n, err)
				}
				for i, v := range page.Data {
					if v.ID != want[i] || tc.filter && v.MemoryID != id {
						t.Fatalf("unexpected version %q at offset %d", v.ID, offset)
					}
					offset++
				}
				want = want[n:]
				if (page.NextPage != "") != (len(want) > 0) {
					t.Fatalf("cursor %q with %d versions left", page.NextPage, len(want))
				}
				if len(want) > 0 {
					page, err = page.GetNextPage()
				}
			}
		})
	}
}

// Redaction is the one in-place mutation a version row takes, and the only
// route in this family gated at admin.
func TestMemoryVersionRedact(t *testing.T) {
	s := newTestServer(t)
	store := createMemoryStore(t, s, "redaction")
	id := createMemory(t, s, store, "/secret.md", "a passphrase")["id"].(string)
	status, updated := s.do(http.MethodPost, "/v1/memory_stores/"+store+"/memories/"+id,
		map[string]any{"content": "rewritten"})
	if status != http.StatusOK {
		t.Fatalf("update: status %d (%v)", status, updated)
	}
	head := updated["memory_version_id"].(string)
	rows := listVersions(t, s, store, "view=full")
	if len(rows) != 2 {
		t.Fatalf("versions = %v, want the create and the update", rows)
	}
	// The superseded row is named rather than taken by position. Two requests
	// write these rows about 3ms apart, and the listing orders on wall time, so
	// index 1 is only probably the older one (#551). The head's id is already in
	// hand, which settles it without an order at all.
	older := rows[0]["id"].(string)
	if older == head {
		older = rows[1]["id"].(string)
	}

	// "A version that is the current head of a live memory cannot be
	// redacted", in the reference's words (2026-09-02 free_batch1 idx 93
	// `memver.redact.head`; #540).
	status, body := s.do(http.MethodPost, "/v1/memory_stores/"+store+"/memory_versions/"+head+"/redact", nil)
	wantErrMsg(t, status, body, http.StatusBadRequest, "invalid_request_error",
		"version is the current content of "+id+"; write a new version first")

	// The superseded one nulls all four fields, keeps its attribution, and
	// records who redacted it.
	status, body = s.do(http.MethodPost, "/v1/memory_stores/"+store+"/memory_versions/"+older+"/redact", nil)
	if status != http.StatusOK {
		t.Fatalf("redact: status %d (%v)", status, body)
	}
	for _, field := range []string{"content", "path", "content_sha256", "content_size_bytes"} {
		if body[field] != nil {
			t.Errorf("redacted %s = %v, want null", field, body[field])
		}
	}
	if body["redacted_at"] == nil {
		t.Fatalf("redacted_at is null after a redaction: %v", body)
	}
	if actor, _ := body["redacted_by"].(map[string]any); actor == nil || actor["type"] != "api_actor" {
		t.Errorf("redacted_by = %v, want an api_actor", body["redacted_by"])
	}
	if actor, _ := body["created_by"].(map[string]any); actor == nil || actor["type"] != "api_actor" {
		t.Errorf("created_by must survive redaction: %v", body["created_by"])
	}
	if body["operation"] != "created" {
		t.Errorf("operation must survive redaction: %v", body["operation"])
	}
	// "Retrieving a redacted version returns 200 … branch on redacted_at, not
	// HTTP status." And a second redaction is a no-op on the same row.
	status, got := s.do(http.MethodGet, "/v1/memory_stores/"+store+"/memory_versions/"+older, nil)
	if status != http.StatusOK || got["content"] != nil || got["redacted_at"] != body["redacted_at"] {
		t.Fatalf("get after redact: status %d (%v)", status, got)
	}
	status, again := s.do(http.MethodPost, "/v1/memory_stores/"+store+"/memory_versions/"+older+"/redact", nil)
	if status != http.StatusOK || again["redacted_at"] != body["redacted_at"] {
		t.Fatalf("redact twice: status %d (%v)", status, again)
	}
	// The head is untouched, so the memory still serves its bytes.
	if status, memory := s.do(http.MethodGet, "/v1/memory_stores/"+store+"/memories/"+id, nil); status != http.StatusOK || memory["content"] != "rewritten" {
		t.Fatalf("the memory after redacting an older version: status %d (%v)", status, memory)
	}

	if status, body := s.do(http.MethodPost,
		"/v1/memory_stores/"+store+"/memory_versions/memver_missing00000000000/redact", nil); status != http.StatusNotFound {
		t.Errorf("redacting an unknown version: status %d (%v)", status, body)
	}
}

// Decision 3's carve-out: an archived store refuses new content but admits a
// redaction. The head rule is a content rule, not an archive rule, so it holds
// there too — the reference refuses a head's redaction on an archived store
// with the same 400 as on a live one, and the memory keeps serving its bytes
// (the 2026-09-02 recording, #686).
func TestMemoryVersionRedactOnAnArchivedStore(t *testing.T) {
	s := newTestServer(t)
	store := createMemoryStore(t, s, "archived-redaction")
	created := createMemory(t, s, store, "/secret.md", "a passphrase")
	id, older := created["id"].(string), created["memory_version_id"].(string)
	status, updated := s.do(http.MethodPost, "/v1/memory_stores/"+store+"/memories/"+id,
		map[string]any{"content": "rewritten"})
	if status != http.StatusOK {
		t.Fatalf("update: status %d (%v)", status, updated)
	}
	head := updated["memory_version_id"].(string)
	if status, body := s.do(http.MethodPost, "/v1/memory_stores/"+store+"/archive", nil); status != http.StatusOK {
		t.Fatalf("archive: status %d (%v)", status, body)
	}

	status, body := s.do(http.MethodPost, "/v1/memory_stores/"+store+"/memory_versions/"+older+"/redact", nil)
	if status != http.StatusOK || body["content"] != nil || body["redacted_at"] == nil {
		t.Fatalf("redacting a superseded version on an archived store: status %d (%v)", status, body)
	}

	// The same words as on a live store (2026-09-02 free_batch1 idx 103
	// `memver.redact.archived.head`; #540).
	status, body = s.do(http.MethodPost, "/v1/memory_stores/"+store+"/memory_versions/"+head+"/redact", nil)
	wantErrMsg(t, status, body, http.StatusBadRequest, "invalid_request_error",
		"version is the current content of "+id+"; write a new version first")
	status, got := s.do(http.MethodGet, "/v1/memory_stores/"+store+"/memory_versions/"+head, nil)
	if status != http.StatusOK || got["redacted_at"] != nil || got["content"] != "rewritten" {
		t.Errorf("the refused head redaction changed the version: status %d (%v)", status, got)
	}
	status, memory := s.do(http.MethodGet, "/v1/memory_stores/"+store+"/memories/"+id, nil)
	if status != http.StatusOK || memory["content"] != "rewritten" || memory["content_sha256"] != digest("rewritten") {
		t.Errorf("the memory after the refused head redaction: status %d (%v)", status, memory)
	}

	// The way to its bytes is the memory's delete, which an archived store
	// admits: the version then heads nothing, and redacts like any other.
	if status, body := s.do(http.MethodDelete, "/v1/memory_stores/"+store+"/memories/"+id, nil); status != http.StatusOK {
		t.Fatalf("delete on an archived store: status %d (%v)", status, body)
	}
	status, body = s.do(http.MethodPost, "/v1/memory_stores/"+store+"/memory_versions/"+head+"/redact", nil)
	if status != http.StatusOK || body["content"] != nil || body["redacted_at"] == nil {
		t.Fatalf("redacting the deleted memory's last version: status %d (%v)", status, body)
	}
}

// Attribution on both auth lanes (decision 6): a machine key writes as
// api_actor carrying its own row id, a human as user_actor carrying their
// principal id — the reference's arms, with this platform's id shapes.
func TestMemoryVersionActorsOnBothLanes(t *testing.T) {
	s := newNativeServer(t, login.ModePassword)
	owner := s.seedLocal("memory-writer", "developer", "active")
	cookie, session := s.issue(owner)
	rawKey, keyID := issueOwnedHTTP(t, s, nativeHeaders(cookie, session.CSRFToken), "memory writer", nil)
	s.key = rawKey
	store := createMemoryStore(t, s.tserver, "actors")
	createMemory(t, s.tserver, store, "/machine.md", "written by a key")

	status, _, raw := laneRead(t, s.doRaw(http.MethodPost, "/api/organizations/default/proxy/v1/memory_stores/"+store+"/memories",
		map[string]any{"path": "/human.md", "content": "written by a person"}, map[string]string{"Cookie": cookie, "Origin": nativeOrigin, "X-CSRF-Token": session.CSRFToken}))
	if status != http.StatusOK {
		t.Fatalf("a developer creating a memory: status %d (%v)", status, laneMessage(t, raw))
	}

	var principalID string
	if err := s.pool.QueryRow(t.Context(), `SELECT id FROM principals`).Scan(&principalID); err != nil {
		t.Fatalf("read principal: %v", err)
	}
	for _, want := range []struct{ path, actorType, field, id string }{
		{"/machine.md", "api_actor", "api_key_id", keyID},
		{"/human.md", "user_actor", "user_id", principalID},
	} {
		var rendered map[string]any
		for _, row := range listVersions(t, s.tserver, store, "") {
			if row["path"] == want.path {
				rendered, _ = row["created_by"].(map[string]any)
			}
		}
		if rendered == nil {
			t.Fatalf("no version for %s", want.path)
		}
		if rendered["type"] != want.actorType || rendered[want.field] != want.id {
			t.Errorf("%s created_by = %v, want %s %s=%s", want.path, rendered, want.actorType, want.field, want.id)
		}
	}
}
