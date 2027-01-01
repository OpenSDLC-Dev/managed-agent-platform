package worker

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/memsync"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/queue"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sandbox"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/worktoken"
)

// Plan 36 slice 6 (docs/plan/36_memory-stores.md decision 16): the BYOC
// worker's half of memory stores over the wire — the item's secret decoded
// to the sessions token, a store landed in the sandbox from the memory
// routes, the run-end sync's pushes, pulls and deletions through the same
// routes with their preconditions, the store winning a conflict, the races
// lost between a listing and a write, pull-only stores, what the store
// refuses, and the item a token-less server hands out.

const memMount = "/mnt/memory/notes"

// A valid, lowercase memory-store id — the API's own routes run checkID
// (domain.ID.Valid), which the executor tests' raw-SQL constant would fail.
var memStoreID = domain.NewID(domain.PrefixMemoryStore).String()

// memoryExec answers memsync.HashTreeCommand and memsync.RemoveCommands from
// the fake's in-memory tree — the executor test fake's answers: every file
// under the mount but the marker, digest first, in byte order, NUL-terminated
// as `sha256sum -z` prints it; an absent directory lists nothing and exits 0.
func (f *fakeSandbox) memoryExec(cmd string) (sandbox.ExecResult, bool) {
	if mount, ok := hashTreeMount(cmd); ok {
		var paths []string
		for p := range f.files {
			if strings.HasPrefix(p, mount+"/") && p != mount+"/"+memsync.MarkerName {
				paths = append(paths, p)
			}
		}
		sort.Strings(paths)
		var out strings.Builder
		for _, p := range paths {
			out.WriteString(sha256hex([]byte(f.files[p])) + "  ." + strings.TrimPrefix(p, mount) + "\x00")
		}
		return sandbox.ExecResult{Stdout: out.String()}, true
	}
	if strings.Contains(cmd, "sha256sum -z") {
		// A listing whose shape the fake no longer recognizes must not read
		// as an empty directory and arm the wipe guard.
		return sandbox.ExecResult{ExitCode: 2, Stderr: "fake sandbox: unrecognized memory listing"}, true
	}
	if rest, ok := strings.CutPrefix(cmd, "[ -d '"); ok && strings.Contains(rest, "; rm -f -- ") {
		mount, list, _ := strings.Cut(rest, "' ] || exit 0; ")
		_, list, _ = strings.Cut(list, "; rm -f -- ")
		list, _, _ = strings.Cut(list, " || exit 1")
		for _, q := range strings.Split(list, "' '") {
			p := strings.ReplaceAll(strings.TrimSuffix(strings.TrimPrefix(q, "'"), "'"), `'\''`, "'")
			delete(f.files, mount+"/"+p)
		}
		return sandbox.ExecResult{}, true
	}
	return sandbox.ExecResult{}, false
}

func hashTreeMount(cmd string) (string, bool) {
	rest, ok := strings.CutPrefix(cmd, "[ -d '")
	if !ok || !strings.Contains(cmd, "sha256sum -z") {
		return "", false
	}
	mount, _, ok := strings.Cut(rest, "' ] || exit 0; cd -P '")
	return mount, ok
}

func (h *harness) seedMemoryStore(t *testing.T, id, name string) {
	t.Helper()
	if _, err := h.pool.Exec(context.Background(),
		`INSERT INTO memory_stores (id, name) VALUES ($1, $2) ON CONFLICT (id) DO NOTHING`, id, name); err != nil {
		t.Fatalf("seed memory store: %v", err)
	}
}

// seedMemory plants a memory as the API's create would, with its created
// version, and returns the memory id.
func (h *harness) seedMemory(t *testing.T, storeID, path, content string) string {
	t.Helper()
	ctx := context.Background()
	memoryID := domain.NewID(domain.PrefixMemory).String()
	versionID := domain.NewID(domain.PrefixMemoryVersion).String()
	sha := sha256hex([]byte(content))
	if _, err := h.pool.Exec(ctx,
		`INSERT INTO memory_versions (id, memory_store_id, memory_id, operation, path, content, content_sha256, content_size_bytes)
		 VALUES ($1, $2, $3, 'created', $4, $5, $6, $7)`,
		versionID, storeID, memoryID, path, content, sha, len(content)); err != nil {
		t.Fatalf("seed version: %v", err)
	}
	if _, err := h.pool.Exec(ctx,
		`INSERT INTO memories (id, memory_store_id, path, content, content_sha256, content_size_bytes, memory_version_id)
		 VALUES ($1, $2, $3, $4, $5, $6, $7)`,
		memoryID, storeID, path, content, sha, len(content), versionID); err != nil {
		t.Fatalf("seed memory: %v", err)
	}
	return memoryID
}

// rewriteMemory moves a memory's head, as another session's write would.
func (h *harness) rewriteMemory(t *testing.T, storeID, path, content string) {
	t.Helper()
	if _, err := h.pool.Exec(context.Background(),
		`UPDATE memories SET content = $3, content_sha256 = $4, content_size_bytes = $5, updated_at = now()
		  WHERE memory_store_id = $1 AND path = $2`,
		storeID, path, content, sha256hex([]byte(content)), len(content)); err != nil {
		t.Fatalf("rewrite memory: %v", err)
	}
}

// refMemory points the session's resources[] at stores, the id-less elements
// the API stores at create; each triple is store id, mount, access.
func (h *harness) refMemory(t *testing.T, refs ...[3]string) {
	t.Helper()
	elements := make([]map[string]any, 0, len(refs))
	for _, r := range refs {
		elements = append(elements, map[string]any{
			"type": "memory_store", "memory_store_id": r[0], "access": r[2], "instructions": nil,
			"name": "Notes", "description": "", "mount_path": r[1],
		})
	}
	raw, _ := json.Marshal(elements)
	if _, err := h.pool.Exec(context.Background(),
		`UPDATE sessions SET resources = $2::jsonb WHERE id = $1`, h.sid.String(), raw); err != nil {
		t.Fatalf("set session resources: %v", err)
	}
}

// memoryContent reads a memory's stored content by path; ok is false when
// there is none.
func (h *harness) memoryContent(t *testing.T, storeID, path string) (content string, ok bool) {
	t.Helper()
	err := h.pool.QueryRow(context.Background(),
		`SELECT content FROM memories WHERE memory_store_id = $1 AND path = $2`, storeID, path).Scan(&content)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", false
		}
		t.Fatalf("read memory %s: %v", path, err)
	}
	return content, true
}

// versionsOf lists a path's versions as a sorted list of "operation/actor-type",
// so a want literal is written sorted too. Sorted rather than in write order for
// the reason the executor's twin of this helper carries in full: memory_versions
// has no write-order key, so the order the database returned was the wall
// clock's to decide (#525).
func (h *harness) versionsOf(t *testing.T, storeID, path string) []string {
	t.Helper()
	rows, err := h.pool.Query(context.Background(),
		`SELECT operation, coalesce(created_by->>'type', 'none'), coalesce(created_by->>'session_id', '')
		   FROM memory_versions WHERE memory_store_id = $1 AND path = $2`, storeID, path)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var op, actor, sid string
		if err := rows.Scan(&op, &actor, &sid); err != nil {
			t.Fatal(err)
		}
		if actor == "session_actor" && sid != h.sid.String() {
			t.Errorf("a session_actor version names session %q, want %s", sid, h.sid)
		}
		out = append(out, op+"/"+actor)
	}
	sort.Strings(out)
	return out
}

// baseline reads a store's baseline file back from the sandbox.
func (h *harness) baseline(t *testing.T, storeID string) memsync.Baseline {
	t.Helper()
	b, err := memsync.DecodeBaseline([]byte(h.prov.sb.files[baselinePath(storeID)]))
	if err != nil {
		t.Fatalf("baseline: %v", err)
	}
	return b
}

// sessionsToken claims a live work item for the session and mints its
// token, as the poll does for a store session — the credential the memory
// routes admit. The item stays live for its lease, which the runs below
// share; a test that runs the lease loop itself lets the poll mint instead.
func (h *harness) sessionsToken(t *testing.T) string {
	t.Helper()
	ctx := context.Background()
	h.enqueueWork(t)
	work, err := queue.New(h.pool).Poll(ctx, h.envID, 10*time.Minute)
	if err != nil || work == nil {
		t.Fatalf("poll: %v, %v", work, err)
	}
	token, err := worktoken.Mint(ctx, h.pool, work.ID.String(), h.sid.String())
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	return token
}

// runWith runs the driver with the token, on a session suspended on the
// given uses (a workspace write when the test needs a run and nothing else).
func (h *harness) runWith(t *testing.T, token string, uses ...string) []resultBody {
	t.Helper()
	if len(uses) == 0 {
		uses = []string{writeUse("out.txt", "x")}
	}
	before := len(h.results(t))
	h.suspend(t, uses...)
	if err := RunSessionTools(context.Background(), h.client, h.prov, h.sid.String(), ToolExecConfig{SessionsToken: token}); err != nil {
		t.Fatalf("RunSessionTools: %v", err)
	}
	return h.results(t)[before:]
}

// TestMemoryStoreServedThroughTheLeaseLoop is the item's whole path: the
// poll mints the token into the item's secret, the worker decodes it, lands
// the store in the sandbox with the marker and baseline, runs the tool, and
// the run's end pushes what the agent wrote as the session's own version.
func TestMemoryStoreServedThroughTheLeaseLoop(t *testing.T) {
	sb := &fakeSandbox{}
	h := newHarness(t, sb)
	h.seedMemoryStore(t, memStoreID, "Notes")
	h.seedMemory(t, memStoreID, "/facts/a.md", "alpha")
	h.refMemory(t, [3]string{memStoreID, memMount, "read_write"})
	h.suspend(t, writeUse(memMount+"/log/b.md", "hello"))
	h.enqueueWork(t)

	w, done := h.newWorker(Config{})
	cancel, errc := runWorker(w)
	waitDone(t, done)
	waitExit(t, cancel, errc)

	var minted int
	if err := h.pool.QueryRow(context.Background(),
		`SELECT count(*) FROM work_session_tokens WHERE session_id = $1`, h.sid.String()).Scan(&minted); err != nil || minted != 1 {
		t.Fatalf("tokens minted for the session = %d (%v), want 1", minted, err)
	}
	if got := sb.files[memMount+"/"+memsync.MarkerName]; got != string(memsync.MarkerBytes(memStoreID)) {
		t.Errorf("marker = %q", got)
	}
	if got := sb.files[memMount+"/facts/a.md"]; got != "alpha" {
		t.Errorf("landed memory = %q, want alpha", got)
	}
	results := h.results(t)
	if len(results) != 1 || results[0].IsError {
		t.Fatalf("results = %+v, want one clean write", results)
	}
	if got, ok := h.memoryContent(t, memStoreID, "/log/b.md"); !ok || got != "hello" {
		t.Errorf("pushed memory = %q, %v; want hello", got, ok)
	}
	if got := h.versionsOf(t, memStoreID, "/log/b.md"); !equalStrings(got, []string{"created/session_actor"}) {
		t.Errorf("versions = %v, want the session's created", got)
	}
	b := h.baseline(t, memStoreID)
	if b.Synced["/facts/a.md"] != sha256hex([]byte("alpha")) || b.Synced["/log/b.md"] != sha256hex([]byte("hello")) {
		t.Errorf("baseline = %+v", b)
	}
}

// TestMemorySyncOverTheWire walks the decision table through the routes: a
// store's change reaches a held mount before the tools read it; a both-sides
// change is the store's, pulled over the local edit; a local deletion
// deletes with the baseline's digest and is attributed; a store's deletion
// removes the file; an edit of a memory the store deleted is re-created.
func TestMemorySyncOverTheWire(t *testing.T) {
	sb := &fakeSandbox{}
	h := newHarness(t, sb)
	h.seedMemoryStore(t, memStoreID, "Notes")
	h.seedMemory(t, memStoreID, "/facts/a.md", "alpha")
	h.seedMemory(t, memStoreID, "/facts/b.md", "beta")
	h.refMemory(t, [3]string{memStoreID, memMount, "read_write"})
	token := h.sessionsToken(t)
	h.runWith(t, token)
	if sb.files[memMount+"/facts/a.md"] != "alpha" || sb.files[memMount+"/facts/b.md"] != "beta" {
		t.Fatalf("the store did not land: %v", sb.files)
	}

	// A held mount is reconciled before the tools run: the read sees the
	// store's newer content, not the run's stale copy.
	h.rewriteMemory(t, memStoreID, "/facts/a.md", "alpha two")
	res := h.runWith(t, token, readUse(memMount+"/facts/a.md"))
	if text, _ := res[0].Content[0]["text"].(string); !strings.Contains(text, "alpha two") {
		t.Errorf("read before the sync = %q, want the store's alpha two", text)
	}

	// Both sides changed: the store wins, the local edit is overwritten and
	// never pushed.
	sb.files[memMount+"/facts/a.md"] = "mine"
	h.rewriteMemory(t, memStoreID, "/facts/a.md", "theirs")
	h.runWith(t, token)
	if sb.files[memMount+"/facts/a.md"] != "theirs" {
		t.Errorf("conflict left the local edit: %q", sb.files[memMount+"/facts/a.md"])
	}
	if got, _ := h.memoryContent(t, memStoreID, "/facts/a.md"); got != "theirs" {
		t.Errorf("conflict pushed the local edit: %q", got)
	}
	if h.baseline(t, memStoreID).Synced["/facts/a.md"] != sha256hex([]byte("theirs")) {
		t.Errorf("baseline after the conflict = %+v", h.baseline(t, memStoreID))
	}

	// A local deletion (as bash would) deletes in the store, guarded by the
	// baseline's digest, and is the session's version.
	delete(sb.files, memMount+"/facts/b.md")
	h.runWith(t, token)
	if _, ok := h.memoryContent(t, memStoreID, "/facts/b.md"); ok {
		t.Error("the local deletion did not reach the store")
	}
	if got := h.versionsOf(t, memStoreID, "/facts/b.md"); !equalStrings(got, []string{"created/none", "deleted/session_actor"}) {
		t.Errorf("versions of the deleted memory = %v", got)
	}
	if _, ok := h.baseline(t, memStoreID).Synced["/facts/b.md"]; ok {
		t.Error("the baseline still names the deleted memory")
	}

	// The store's deletion removes the unchanged file.
	if _, err := h.pool.Exec(context.Background(), `DELETE FROM memories WHERE memory_store_id = $1 AND path = '/facts/a.md'`, memStoreID); err != nil {
		t.Fatal(err)
	}
	h.runWith(t, token)
	if _, ok := sb.files[memMount+"/facts/a.md"]; ok {
		t.Error("the store's deletion left the file")
	}

	// A memory the store deleted but the directory edited is re-created.
	h.seedMemory(t, memStoreID, "/facts/c.md", "gamma")
	h.runWith(t, token)
	sb.files[memMount+"/facts/c.md"] = "gamma kept"
	if _, err := h.pool.Exec(context.Background(), `DELETE FROM memories WHERE memory_store_id = $1 AND path = '/facts/c.md'`, memStoreID); err != nil {
		t.Fatal(err)
	}
	h.runWith(t, token)
	if got, ok := h.memoryContent(t, memStoreID, "/facts/c.md"); !ok || got != "gamma kept" {
		t.Errorf("edited-and-deleted memory = %q, %v; want re-created", got, ok)
	}
}

// TestMemorySyncLosesRacesToTheStore stages the two races the routes'
// preconditions exist for, between the listing and the write: an update
// whose memory is deleted meanwhile (404) re-creates it, the file being the
// only copy; a delete whose memory changed meanwhile (409) is dropped, the
// baseline kept so the next sync pulls the store's version.
func TestMemorySyncLosesRacesToTheStore(t *testing.T) {
	var (
		h        *harness
		race     string
		memoryOf = func(r *http.Request) string { return r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:] }
	)
	wrap := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.Contains(r.URL.Path, "/memories/mem_") {
				switch {
				case race == "update" && r.Method == http.MethodPost:
					race = ""
					if _, err := h.pool.Exec(r.Context(), `DELETE FROM memories WHERE id = $1`, memoryOf(r)); err != nil {
						panic(err)
					}
				case race == "delete" && r.Method == http.MethodDelete:
					race = ""
					if _, err := h.pool.Exec(r.Context(),
						`UPDATE memories SET content = 'raced', content_sha256 = $2 WHERE id = $1`,
						memoryOf(r), sha256hex([]byte("raced"))); err != nil {
						panic(err)
					}
				}
			}
			next.ServeHTTP(w, r)
		})
	}
	sb := &fakeSandbox{}
	h = newHarnessWrapped(t, sb, wrap)
	h.seedMemoryStore(t, memStoreID, "Notes")
	h.seedMemory(t, memStoreID, "/a.md", "alpha")
	h.refMemory(t, [3]string{memStoreID, memMount, "read_write"})
	token := h.sessionsToken(t)
	h.runWith(t, token)

	sb.files[memMount+"/a.md"] = "mine"
	race = "update"
	h.runWith(t, token)
	if got, ok := h.memoryContent(t, memStoreID, "/a.md"); !ok || got != "mine" {
		t.Errorf("after the 404: memory = %q, %v; want re-created with the edit", got, ok)
	}
	if got := h.versionsOf(t, memStoreID, "/a.md"); !equalStrings(got, []string{"created/none", "created/session_actor"}) {
		t.Errorf("versions = %v", got)
	}

	// A mounted store is reconciled before the tools run and again after, so
	// the lost delete and the pull that restores the store's version happen
	// in one run: the pre-tools sync's delete loses the precondition (the
	// wrap moved the memory to "raced"), and the post-tools sync sees the
	// store's newer version and pulls it back over the local deletion.
	delete(sb.files, memMount+"/a.md")
	race = "delete"
	h.runWith(t, token)
	if got, ok := h.memoryContent(t, memStoreID, "/a.md"); !ok || got != "raced" {
		t.Errorf("after the 409: memory = %q, %v; want the store's raced kept", got, ok)
	}
	if sb.files[memMount+"/a.md"] != "raced" {
		t.Errorf("the store's version was not pulled over the local deletion: %q", sb.files[memMount+"/a.md"])
	}
	if h.baseline(t, memStoreID).Synced["/a.md"] != sha256hex([]byte("raced")) {
		t.Errorf("baseline after the restore = %+v, want the pulled digest", h.baseline(t, memStoreID))
	}
}

// TestMemoryPullOnlyStores: a read_only attachment refuses the file tools'
// writes, and what bash writes there stays local while the store's changes
// still arrive; a directory found with files but no marker is not
// re-materialized and is synced pull-only until the sandbox is replaced.
func TestMemoryPullOnlyStores(t *testing.T) {
	otherID, otherMount := domain.NewID(domain.PrefixMemoryStore).String(), "/mnt/memory/other"
	sb := &fakeSandbox{files: map[string]string{otherMount + "/stray.md": "stray"}}
	h := newHarness(t, sb)
	h.seedMemoryStore(t, memStoreID, "Notes")
	h.seedMemory(t, memStoreID, "/a.md", "alpha")
	h.seedMemoryStore(t, otherID, "Other")
	h.seedMemory(t, otherID, "/r.md", "remote")
	h.refMemory(t, [3]string{memStoreID, memMount, "read_only"}, [3]string{otherID, otherMount, "read_write"})
	token := h.sessionsToken(t)

	res := h.runWith(t, token, writeUse(memMount+"/x.md", "nope"))
	if text, _ := res[0].Content[0]["text"].(string); !res[0].IsError || !strings.Contains(text, "read-only directory") {
		t.Errorf("write into a read_only store = %+v, want refused", res[0])
	}
	sb.files[memMount+"/y.md"] = "bash wrote"
	h.rewriteMemory(t, memStoreID, "/a.md", "alpha two")
	h.runWith(t, token)
	if _, ok := h.memoryContent(t, memStoreID, "/y.md"); ok {
		t.Error("a read_only store took a push")
	}
	if sb.files[memMount+"/a.md"] != "alpha two" {
		t.Errorf("a read_only store's change was not pulled: %q", sb.files[memMount+"/a.md"])
	}
	if _, ok := h.baseline(t, memStoreID).Synced["/y.md"]; ok {
		t.Error("a withheld push entered the baseline")
	}

	// The untrusted directory: no marker written, the stray file never
	// pushed, the store's memory pulled in beside it.
	if _, ok := sb.files[otherMount+"/"+memsync.MarkerName]; ok {
		t.Error("an untrusted directory was stamped")
	}
	if _, ok := h.memoryContent(t, otherID, "/stray.md"); ok {
		t.Error("an untrusted directory's file was pushed")
	}
	if sb.files[otherMount+"/r.md"] != "remote" {
		t.Errorf("an untrusted directory was not pulled into: %v", sb.files)
	}
}

// TestMemoryUnframedListingVouchesForNothing: the tree listing is read only
// from inside its frame (sandbox.ExecFramed), and one whose output never
// carried the frame — a shell that died first, a startup that filled the
// output cap — says nothing of the directory. The store is not landed over
// it, as over a directory whose listing failed, under a warning that says why,
// and the run's end does not sync it: what the agent wrote there is not
// pushed. Once the listing answers again, the store lands.
func TestMemoryUnframedListingVouchesForNothing(t *testing.T) {
	warnings := captureWarnings(t)
	sb := &fakeSandbox{unframed: true}
	h := newHarness(t, sb)
	h.seedMemoryStore(t, memStoreID, "Notes")
	h.seedMemory(t, memStoreID, "/facts/a.md", "alpha")
	h.refMemory(t, [3]string{memStoreID, memMount, "read_write"})
	token := h.sessionsToken(t)
	h.runWith(t, token, writeUse(memMount+"/log/b.md", "hello"))
	if _, ok := sb.files[memMount+"/"+memsync.MarkerName]; ok {
		t.Error("the store was landed over a directory whose listing never carried its frame")
	}
	if _, ok := h.memoryContent(t, memStoreID, "/log/b.md"); ok {
		t.Error("a store whose listing never carried its frame was pushed to")
	}
	// Its log says the listing did not answer, not that the directory holds
	// files, which nothing showed.
	if w := warnings(); !strings.Contains(w, "listing did not answer") || strings.Contains(w, "holds files but no trusted marker") {
		t.Errorf("warnings:\n%s\nwant the listing's own reason, and not the untrusted directory's", w)
	}
	sb.unframed = false
	delete(sb.files, memMount+"/log/b.md")
	h.runWith(t, token)
	if got := sb.files[memMount+"/facts/a.md"]; got != "alpha" {
		t.Errorf("landed memory = %q once the listing answered, want alpha", got)
	}
}

// TestAStoreWhoseListingLostItsFrameLandsNextRun: a materialize whose listing
// did not answer lands nothing and holds nothing, and the run's sync leaves
// the store alone, so the directory is not filled with files no marker vouches
// for. The next run lands it, trusted: an edit the agent makes is pushed.
func TestAStoreWhoseListingLostItsFrameLandsNextRun(t *testing.T) {
	sb := &fakeSandbox{unframedNext: 1}
	h := newHarness(t, sb)
	h.seedMemoryStore(t, memStoreID, "Notes")
	h.seedMemory(t, memStoreID, "/notes.md", "hello")
	h.refMemory(t, [3]string{memStoreID, memMount, "read_write"})
	token := h.sessionsToken(t)
	h.runWith(t, token)
	for _, p := range []string{memMount + "/" + memsync.MarkerName, memMount + "/notes.md", baselinePath(memStoreID)} {
		if _, ok := sb.files[p]; ok {
			t.Errorf("%s was written in the run whose listing did not answer", p)
		}
	}
	h.runWith(t, token)
	if got := sb.files[memMount+"/"+memsync.MarkerName]; got != string(memsync.MarkerBytes(memStoreID)) {
		t.Fatalf("marker = %q after the next run, want the store landed", got)
	}
	if got := sb.files[memMount+"/notes.md"]; got != "hello" {
		t.Errorf("notes.md = %q, want hello", got)
	}
	h.runWith(t, token, writeUse(memMount+"/edit.md", "the agent's"))
	if got, ok := h.memoryContent(t, memStoreID, "/edit.md"); !ok || got != "the agent's" {
		t.Errorf("an edit in the landed store = %q, %v; want it pushed, the directory trusted", got, ok)
	}
}

// TestAnUnmarkedEmptyStoreIsLandedByTheRunsSync (#867): a materialize that
// failed leaves its store in the run's sync, and a sync that finds the
// directory still empty with no marker lands it, the marker with the pulls,
// rather than filling it pull-only with files no marker vouches for, which
// would hold the store untrusted and pull-only for the sandbox's life. Here the
// marker's own write fails; the next run's edit is pushed.
func TestAnUnmarkedEmptyStoreIsLandedByTheRunsSync(t *testing.T) {
	sb := &fakeSandbox{bulkFailOn: "/" + memsync.MarkerName}
	h := newHarness(t, sb)
	h.seedMemoryStore(t, memStoreID, "Notes")
	h.seedMemory(t, memStoreID, "/notes.md", "hello")
	h.refMemory(t, [3]string{memStoreID, memMount, "read_write"})
	token := h.sessionsToken(t)
	h.runWith(t, token)
	if got := sb.files[memMount+"/"+memsync.MarkerName]; got != string(memsync.MarkerBytes(memStoreID)) {
		t.Fatalf("marker = %q after the run's sync, want the store landed with it", got)
	}
	if got := sb.files[memMount+"/notes.md"]; got != "hello" {
		t.Errorf("notes.md = %q, want hello", got)
	}
	h.runWith(t, token, writeUse(memMount+"/edit.md", "the agent's"))
	if got, ok := h.memoryContent(t, memStoreID, "/edit.md"); !ok || got != "the agent's" {
		t.Errorf("an edit in the landed store = %q, %v; want it pushed, the directory trusted", got, ok)
	}
}

// TestAnAgentWriteIntoAFailedLandingIsPushed (#867): materialize claims a
// fresh directory with its marker before the store's listing, so a listing
// that fails still leaves a directory the platform vouches for. A file the
// agent writes there in the same run is pushed by the run's sync, and the
// store's memories are pulled beside it.
func TestAnAgentWriteIntoAFailedLandingIsPushed(t *testing.T) {
	var failed atomic.Bool
	wrap := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/memories") &&
				r.URL.Query().Get("view") == "full" && failed.CompareAndSwap(false, true) {
				w.Header().Set("x-should-retry", "false")
				http.Error(w, `{"type":"error","error":{"type":"api_error","message":"unavailable"}}`, http.StatusServiceUnavailable)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
	sb := &fakeSandbox{}
	h := newHarnessWrapped(t, sb, wrap)
	h.seedMemoryStore(t, memStoreID, "Notes")
	h.seedMemory(t, memStoreID, "/notes.md", "hello")
	h.refMemory(t, [3]string{memStoreID, memMount, "read_write"})
	h.runWith(t, h.sessionsToken(t), writeUse(memMount+"/mine.md", "the agent's"))
	if !failed.Load() {
		t.Fatal("test bug: the store's listing never failed")
	}
	if got, ok := h.memoryContent(t, memStoreID, "/mine.md"); !ok || got != "the agent's" {
		t.Errorf("the agent's file in the store = %q, %v; want it pushed", got, ok)
	}
	if got := sb.files[memMount+"/"+memsync.MarkerName]; got != string(memsync.MarkerBytes(memStoreID)) {
		t.Errorf("marker = %q, want the claim", got)
	}
	if got := sb.files[memMount+"/notes.md"]; got != "hello" {
		t.Errorf("notes.md = %q, want it pulled by the run's sync", got)
	}
}

// TestAClaimNeverMeetsAnEarlierBaseline (#867): the claim's marker lands with
// an empty baseline, so a landing that fails after it never leaves the marker
// beside the baseline of an earlier landing — whose memories, missing from the
// directory, the next sync would trust the marker and delete from the store.
// The mount is gone but its baseline stayed; the next landing's listing fails
// after the claim, and the run's sync sends no deletion: it pulls the store
// back, and pushes what the agent wrote meanwhile.
func TestAClaimNeverMeetsAnEarlierBaseline(t *testing.T) {
	for name, paths := range map[string][]string{
		"one-file store":                     {"/notes.md"},
		"larger store with an agent's write": {"/a.md", "/b.md", "/notes.md"},
	} {
		t.Run(name, func(t *testing.T) {
			var armed, failed atomic.Bool
			var deletes atomic.Int32
			wrap := func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "/memories/") {
						deletes.Add(1)
					}
					if armed.Load() && r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/memories") &&
						r.URL.Query().Get("view") == "full" && failed.CompareAndSwap(false, true) {
						w.Header().Set("x-should-retry", "false")
						http.Error(w, `{"type":"error","error":{"type":"api_error","message":"unavailable"}}`, http.StatusServiceUnavailable)
						return
					}
					next.ServeHTTP(w, r)
				})
			}
			sb := &fakeSandbox{}
			h := newHarnessWrapped(t, sb, wrap)
			h.seedMemoryStore(t, memStoreID, "Notes")
			for _, p := range paths {
				h.seedMemory(t, memStoreID, p, "body of "+p)
			}
			h.refMemory(t, [3]string{memStoreID, memMount, "read_write"})
			token := h.sessionsToken(t)
			h.runWith(t, token)
			if len(h.baseline(t, memStoreID).Synced) != len(paths) {
				t.Fatalf("test bug: the first landing's baseline = %+v", h.baseline(t, memStoreID))
			}
			for p := range sb.files {
				if strings.HasPrefix(p, memMount+"/") {
					delete(sb.files, p)
				}
			}
			armed.Store(true)
			use := writeUse("out.txt", "x")
			if len(paths) > 1 {
				use = writeUse(memMount+"/mine.md", "the agent's")
			}
			h.runWith(t, token, use)
			if !failed.Load() {
				t.Fatal("test bug: the second landing's listing never failed")
			}
			if n := deletes.Load(); n != 0 {
				t.Errorf("%d deletions sent; a sync after a failed landing deleted from the store", n)
			}
			for _, p := range paths {
				if _, ok := h.memoryContent(t, memStoreID, p); !ok {
					t.Errorf("%s was deleted from the store", p)
				}
				if got := sb.files[memMount+p]; got != "body of "+p {
					t.Errorf("%s = %q in the directory, want it pulled back", p, got)
				}
			}
			if len(paths) > 1 {
				if got, ok := h.memoryContent(t, memStoreID, "/mine.md"); !ok || got != "the agent's" {
					t.Errorf("the agent's file in the store = %q, %v; want it pushed", got, ok)
				}
			}
		})
	}
}

// TestASyncLandsOnlyADirectoryWithNoMarkerAtAll (#867): the landing a sync
// gives an empty directory is for one whose marker is absent. One whose
// marker names another store, or whose marker cannot be read, stays what
// decision 12 makes it: pulled into, never restamped, never pushed from.
func TestASyncLandsOnlyADirectoryWithNoMarkerAtAll(t *testing.T) {
	altered := "version 1\n" + domain.NewID(domain.PrefixMemoryStore).String()
	for name, arm := range map[string]func(*fakeSandbox){
		"altered marker":    func(sb *fakeSandbox) { sb.files[memMount+"/"+memsync.MarkerName] = altered },
		"unreadable marker": func(sb *fakeSandbox) { sb.readErrOn = "/" + memsync.MarkerName },
	} {
		t.Run(name, func(t *testing.T) {
			sb := &fakeSandbox{files: map[string]string{}}
			h := newHarness(t, sb)
			h.seedMemoryStore(t, memStoreID, "Notes")
			h.seedMemory(t, memStoreID, "/notes.md", "hello")
			h.refMemory(t, [3]string{memStoreID, memMount, "read_write"})
			arm(sb)
			marker, hadMarker := sb.files[memMount+"/"+memsync.MarkerName]
			mem := newMemoryStores(h.client, h.sessionsToken(t), h.sid.String(), sb,
				[]memoryRef{{Type: "memory_store", MemoryStoreID: memStoreID, Access: "read_write", MountPath: memMount}})
			mem.sync(context.Background(), func() {})
			if got := sb.files[memMount+"/notes.md"]; got != "hello" {
				t.Errorf("notes.md = %q; want it pulled, pull-only", got)
			}
			if got, ok := sb.files[memMount+"/"+memsync.MarkerName]; got != marker || ok != hadMarker {
				t.Errorf("marker = %q (present %v), want it as it was: %q (present %v)", got, ok, marker, hadMarker)
			}
			sb.files[memMount+"/mine.md"] = "the agent's"
			mem.sync(context.Background(), func() {})
			if _, ok := h.memoryContent(t, memStoreID, "/mine.md"); ok {
				t.Error("a file was pushed from a directory whose marker does not vouch for it")
			}
		})
	}
}

// Only a complete refusal can retire local bytes or mark them permanently
// refused. Even a complete JSON object is uncertain if the HTTP body broke.
func TestMemoryIncompleteRefusalKeepsLocalEdit(t *testing.T) {
	for _, tc := range []struct {
		name   string
		code   int
		body   string
		length string
	}{
		{"archive", 400, `{"error":{"message":"cannot modify archi`, "128"},
		{"conflict", 409, `{"error":{"message":"path occupied"}}`, "128"},
		{"invalid", 400, `{"error":{}}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var attempts atomic.Int32
			var available atomic.Bool
			sb := &fakeSandbox{}
			h := newHarnessWrapped(t, sb, func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/memories") {
						attempts.Add(1)
						if available.Load() {
							next.ServeHTTP(w, r)
							return
						}
						if tc.length != "" {
							w.Header().Set("Content-Length", tc.length)
						}
						w.WriteHeader(tc.code)
						writeResponse(t, w, tc.body)
						return
					}
					next.ServeHTTP(w, r)
				})
			})
			h.seedMemoryStore(t, memStoreID, "Notes")
			h.refMemory(t, [3]string{memStoreID, memMount, "read_write"})
			token := h.sessionsToken(t)
			h.runWith(t, token)
			const path = "/draft.md"
			sb.files[memMount+path] = "only copy"
			// Keep the failure active through the pre-tool and final sync
			// as well as the shutdown flush. Each re-reads the remote heads.
			h.runWith(t, token)
			baseline := h.baseline(t, memStoreID)
			before := attempts.Load()
			if before == 0 || sb.files[memMount+path] != "only copy" || baseline.Refused[path] != "" || baseline.Synced[path] != "" {
				t.Errorf("uncertain write lost its pending edit: attempts=%d file=%q baseline=%+v", attempts.Load(), sb.files[memMount+path], baseline)
			}
			available.Store(true)
			h.runWith(t, token)
			if got, ok := h.memoryContent(t, memStoreID, path); !ok || got != "only copy" || attempts.Load() != before+1 {
				t.Errorf("next sync: attempts=%d content=%q present=%t", attempts.Load(), got, ok)
			}
		})
	}
}

// TestMemoryStoreRefusalsOverTheWire: the occupancy 409 on a create removes
// the file the store's memory is in the way of; the 2,000 cap's 400 is the
// store's state, refused but not remembered (so a retry lands once room is
// made); an archive's 400 makes the rest of the sync pull-only, the edit
// kept for the sync after the unarchive.
func TestMemoryStoreRefusalsOverTheWire(t *testing.T) {
	// The cap is the store's state, not a body's, so the reference worker's
	// remember-and-skip must not apply. Seeding 2,000 rows would also list
	// 2,000 heads to pull; the store's own message injected on the one create
	// is the same 400 the worker reads, without the bulk.
	var capNext string
	wrap := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if capNext != "" && r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/memories") {
				var body struct{ Path string }
				peek := &bytes.Buffer{}
				_ = json.NewDecoder(io.TeeReader(r.Body, peek)).Decode(&body)
				if body.Path == capNext {
					// Left set across the run: a mounted store syncs before the
					// tools and after, so a one-shot injection would let the
					// second create through. The test clears it between runs.
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusBadRequest)
					_, _ = w.Write([]byte(`{"type":"error","error":{"type":"invalid_request_error","message":"memory store ` + memStoreID +
						` holds ` + strconv.Itoa(memsync.MaxMemoriesPerStore) + ` memories"}}`))
					return
				}
				r.Body = io.NopCloser(peek)
			}
			next.ServeHTTP(w, r)
		})
	}
	sb := &fakeSandbox{}
	h := newHarnessWrapped(t, sb, wrap)
	h.seedMemoryStore(t, memStoreID, "Notes")
	h.seedMemory(t, memStoreID, "/a.md", "alpha")
	h.seedMemory(t, memStoreID, "/x/y.md", "why")
	h.refMemory(t, [3]string{memStoreID, memMount, "read_write"})
	token := h.sessionsToken(t)
	h.runWith(t, token)

	sb.files[memMount+"/x"] = "a file where the store has a directory"
	h.runWith(t, token)
	if _, ok := sb.files[memMount+"/x"]; ok {
		t.Error("the occupancy conflict left the file")
	}
	if _, ok := h.memoryContent(t, memStoreID, "/x"); ok {
		t.Error("the occupancy conflict pushed the file")
	}

	// The store answers the create with its cap 400 on every attempt this
	// run: refused, not remembered.
	capNext = "/new.md"
	sb.files[memMount+"/new.md"] = "one too many"
	h.runWith(t, token)
	if _, ok := h.memoryContent(t, memStoreID, "/new.md"); ok {
		t.Error("the cap did not refuse the create")
	}
	if b := h.baseline(t, memStoreID); len(b.Refused) != 0 {
		t.Errorf("the cap's refusal was remembered: %+v", b.Refused)
	}
	// Room made: the store no longer 400s, and the retry lands.
	capNext = ""
	h.runWith(t, token)
	if got, ok := h.memoryContent(t, memStoreID, "/new.md"); !ok || got != "one too many" {
		t.Errorf("after room was made: %q, %v; want the retry to land", got, ok)
	}

	// Archived: the edit stays local, the baseline keeps the digest the
	// store holds, and the unarchive lets the next sync push it.
	if _, err := h.pool.Exec(context.Background(), `UPDATE memory_stores SET archived_at = now() WHERE id = $1`, memStoreID); err != nil {
		t.Fatal(err)
	}
	sb.files[memMount+"/a.md"] = "edited while archived"
	sb.files[memMount+"/b.md"] = "created while archived"
	h.runWith(t, token)
	if got, _ := h.memoryContent(t, memStoreID, "/a.md"); got != "alpha" {
		t.Errorf("an archived store took a push: %q", got)
	}
	if b := h.baseline(t, memStoreID); b.Synced["/a.md"] != sha256hex([]byte("alpha")) || len(b.Refused) != 0 {
		t.Errorf("baseline while archived = %+v", b)
	}
	if _, err := h.pool.Exec(context.Background(), `UPDATE memory_stores SET archived_at = NULL WHERE id = $1`, memStoreID); err != nil {
		t.Fatal(err)
	}
	h.runWith(t, token)
	if got, _ := h.memoryContent(t, memStoreID, "/a.md"); got != "edited while archived" {
		t.Errorf("after the unarchive: %q, want the edit pushed", got)
	}
	if got, _ := h.memoryContent(t, memStoreID, "/b.md"); got != "created while archived" {
		t.Errorf("after the unarchive: %q, want the create pushed", got)
	}
}

// TestMemoryStoreGoneIsSkipped: a store deleted since the attachment (the
// element stays, decision 7) is neither synced — the directory is left as
// the agent left it — nor landed in a fresh sandbox.
func TestMemoryStoreGoneIsSkipped(t *testing.T) {
	sb := &fakeSandbox{}
	h := newHarness(t, sb)
	h.seedMemoryStore(t, memStoreID, "Notes")
	h.seedMemory(t, memStoreID, "/a.md", "alpha")
	h.refMemory(t, [3]string{memStoreID, memMount, "read_write"})
	token := h.sessionsToken(t)
	h.runWith(t, token)
	if _, err := h.pool.Exec(context.Background(), `DELETE FROM memory_stores WHERE id = $1`, memStoreID); err != nil {
		t.Fatal(err)
	}
	sb.files[memMount+"/a.md"] = "edited after the store went"
	before := len(sb.files)
	h.runWith(t, token)
	if sb.files[memMount+"/a.md"] != "edited after the store went" || len(sb.files) != before {
		t.Errorf("a gone store's directory was touched: %v", sb.files)
	}

	fresh := &fakeSandbox{}
	h.prov.sb = fresh
	h.runWith(t, token)
	for p := range fresh.files {
		if strings.HasPrefix(p, "/mnt/memory/") {
			t.Errorf("a gone store landed %s", p)
		}
	}
}

// TestMemoryNoTokenFailsTheItem: a session with a store served by a control
// plane that hands out no sessions token fails the item with the reference
// worker's own error, before any sandbox is provisioned, and the lease loop
// drains it rather than leaving it to reclaim without a token again.
func TestMemoryNoTokenFailsTheItem(t *testing.T) {
	wrap := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !strings.HasSuffix(r.URL.Path, "/work/poll") {
				next.ServeHTTP(w, r)
				return
			}
			rec := httptest.NewRecorder()
			next.ServeHTTP(rec, r)
			body := rec.Body.Bytes()
			if rec.Code == http.StatusOK {
				var item map[string]any
				if err := json.Unmarshal(body, &item); err == nil {
					delete(item, "secret")
					body, _ = json.Marshal(item)
				}
			}
			for k, v := range rec.Header() {
				w.Header()[k] = v
			}
			w.WriteHeader(rec.Code)
			_, _ = w.Write(body)
		})
	}
	sb := &fakeSandbox{}
	h := newHarnessWrapped(t, sb, wrap)
	h.seedMemoryStore(t, memStoreID, "Notes")
	h.refMemory(t, [3]string{memStoreID, memMount, "read_write"})
	h.suspend(t, writeUse("out.txt", "x"))

	err := RunSessionTools(context.Background(), h.client, h.prov, h.sid.String(), ToolExecConfig{})
	if !errors.Is(err, ErrSessionMemoryNoToken) {
		t.Fatalf("RunSessionTools without a token = %v, want ErrSessionMemoryNoToken", err)
	}
	if h.prov.provisions != 0 {
		t.Errorf("a sandbox was provisioned for an item that cannot run")
	}

	h.enqueueWork(t)
	w, done := h.newWorker(Config{})
	cancel, errc := runWorker(w)
	waitDone(t, done)
	waitExit(t, cancel, errc)
	var state string
	if err := h.pool.QueryRow(context.Background(), `SELECT state FROM work_items WHERE session_id = $1`, h.sid.String()).Scan(&state); err != nil || state != "stopped" {
		t.Errorf("the item's state = %q (%v), want stopped (drained)", state, err)
	}
	if got := h.results(t); len(got) != 0 {
		t.Errorf("results = %+v, want none: the tools must not run", got)
	}
}

// TestMemoryPushRefusedIsRememberedUntilBytesChange pins the safe-degrade of
// an unknown 400 (not the cap, not an archive — a body this platform's own
// routes never emit, reachable only from a server that words a refusal its
// own way): the file is refused, recorded so it is not retried, and retried
// only once its bytes change.
func TestMemoryPushRefusedIsRememberedUntilBytesChange(t *testing.T) {
	var refuseNext string
	wrap := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if refuseNext != "" && r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/memories") {
				var body struct{ Path string }
				peek := &bytes.Buffer{}
				_ = json.NewDecoder(io.TeeReader(r.Body, peek)).Decode(&body)
				if body.Path == refuseNext {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusBadRequest)
					_, _ = w.Write([]byte(`{"type":"error","error":{"type":"invalid_request_error","message":"the memory server refused this content"}}`))
					return
				}
				r.Body = io.NopCloser(peek)
			}
			next.ServeHTTP(w, r)
		})
	}
	sb := &fakeSandbox{}
	h := newHarnessWrapped(t, sb, wrap)
	h.seedMemoryStore(t, memStoreID, "Notes")
	h.seedMemory(t, memStoreID, "/a.md", "alpha")
	h.refMemory(t, [3]string{memStoreID, memMount, "read_write"})
	token := h.sessionsToken(t)
	h.runWith(t, token)

	refuseNext = "/new.md"
	sb.files[memMount+"/new.md"] = "v1"
	h.runWith(t, token)
	if _, ok := h.memoryContent(t, memStoreID, "/new.md"); ok {
		t.Error("the refused create reached the store")
	}
	if got := h.baseline(t, memStoreID).Refused["/new.md"]; got != sha256hex([]byte("v1")) {
		t.Errorf("refused digest = %q, want sha(v1) remembered", got)
	}

	// Injection off, bytes unchanged: the refusal is remembered, so nothing
	// is re-sent (a create now would succeed — the proof it was not tried).
	refuseNext = ""
	h.runWith(t, token)
	if _, ok := h.memoryContent(t, memStoreID, "/new.md"); ok {
		t.Error("a remembered refusal was retried without a change")
	}

	// Bytes change: the new digest is not the refused one, so it is retried.
	sb.files[memMount+"/new.md"] = "v2"
	h.runWith(t, token)
	if got, ok := h.memoryContent(t, memStoreID, "/new.md"); !ok || got != "v2" {
		t.Errorf("after the bytes changed: %q, %v; want v2 pushed", got, ok)
	}
	if _, ok := h.baseline(t, memStoreID).Refused["/new.md"]; ok {
		t.Error("the refusal was not cleared after a successful push")
	}
}

// TestMemoryDeleteReachesAnArchivedStore pins the DeleteRemote-vs-archive
// arm: an archived store admits a delete — an erasure, not new content, as
// the reference's store does (#685) — so a local deletion lands there and its
// baseline entry drops, where an edit would draw the store's archived 400.
func TestMemoryDeleteReachesAnArchivedStore(t *testing.T) {
	sb := &fakeSandbox{}
	h := newHarness(t, sb)
	h.seedMemoryStore(t, memStoreID, "Notes")
	h.seedMemory(t, memStoreID, "/a.md", "alpha")
	h.refMemory(t, [3]string{memStoreID, memMount, "read_write"})
	token := h.sessionsToken(t)
	h.runWith(t, token)

	if _, err := h.pool.Exec(context.Background(), `UPDATE memory_stores SET archived_at = now() WHERE id = $1`, memStoreID); err != nil {
		t.Fatal(err)
	}
	delete(sb.files, memMount+"/a.md")
	h.runWith(t, token)
	if _, ok := h.memoryContent(t, memStoreID, "/a.md"); ok {
		t.Error("the deletion did not reach the archived store")
	}
	if b := h.baseline(t, memStoreID); b.Synced["/a.md"] != "" {
		t.Errorf("baseline after the delete = %+v, want the memory dropped", b)
	}
}

// TestMemoryDeleteWithheldByAnOlderControlPlane pins both archived arms of a
// delete, which exist for a control plane older than #685's: one that answers
// a delete on an archived store with the store's archived 400. The first
// refused delete makes the rest of the sync pull-only, so the second is
// withheld without a request; both keep their baseline, the sync still
// settles — the remote change beside them is pulled — and the deletions
// propagate once the store is unarchived.
func TestMemoryDeleteWithheldByAnOlderControlPlane(t *testing.T) {
	var refuse atomic.Bool
	var mu sync.Mutex
	refused := map[string]int{} // memory id -> its delete requests refused
	wrap := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if refuse.Load() && r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "/memory_stores/"+memStoreID+"/memories/") {
				mu.Lock()
				refused[r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]]++
				mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"type":"error","error":{"type":"invalid_request_error","message":"memory store ` +
					memStoreID + ` is archived"}}`))
				return
			}
			next.ServeHTTP(w, r)
		})
	}
	sb := &fakeSandbox{}
	h := newHarnessWrapped(t, sb, wrap)
	h.seedMemoryStore(t, memStoreID, "Notes")
	idA := h.seedMemory(t, memStoreID, "/a.md", "alpha")
	idB := h.seedMemory(t, memStoreID, "/b.md", "beta")
	h.seedMemory(t, memStoreID, "/c.md", "gamma")
	h.refMemory(t, [3]string{memStoreID, memMount, "read_write"})
	token := h.sessionsToken(t)
	h.runWith(t, token)

	h.rewriteMemory(t, memStoreID, "/c.md", "gamma v2")
	if _, err := h.pool.Exec(context.Background(), `UPDATE memory_stores SET archived_at = now() WHERE id = $1`, memStoreID); err != nil {
		t.Fatal(err)
	}
	refuse.Store(true)
	delete(sb.files, memMount+"/a.md")
	delete(sb.files, memMount+"/b.md")
	h.runWith(t, token)
	// Deletions settle in path order, so /a.md's is the one sent and refused
	// — once per sync, and a run syncs before its tools and after — and
	// /b.md's is withheld behind it without a request.
	mu.Lock()
	sentA, sentB := refused[idA], refused[idB]
	mu.Unlock()
	if sentA == 0 || sentB != 0 {
		t.Errorf("refused deletes: /a.md %d, /b.md %d; want /a.md's sent and /b.md's withheld", sentA, sentB)
	}
	for p, content := range map[string]string{"/a.md": "alpha", "/b.md": "beta"} {
		if _, ok := h.memoryContent(t, memStoreID, p); !ok {
			t.Errorf("%s: a delete reached an archived store", p)
		}
		if got := h.baseline(t, memStoreID).Synced[p]; got != sha256hex([]byte(content)) {
			t.Errorf("%s: baseline while archived = %q, want the memory kept", p, got)
		}
	}
	if got := sb.files[memMount+"/c.md"]; got != "gamma v2" {
		t.Errorf("/c.md = %q, want the store's change pulled in the same sync", got)
	}

	refuse.Store(false)
	if _, err := h.pool.Exec(context.Background(), `UPDATE memory_stores SET archived_at = NULL WHERE id = $1`, memStoreID); err != nil {
		t.Fatal(err)
	}
	h.runWith(t, token)
	for _, p := range []string{"/a.md", "/b.md"} {
		if _, ok := h.memoryContent(t, memStoreID, p); ok {
			t.Errorf("%s: the deletion did not propagate after the unarchive", p)
		}
	}
}

// TestMemoryMaterializePagesTheListing pins that the store's whole listing is
// paged (the full view caps a page at 20) with the sessions token riding every
// page: a store of 25 memories lands all 25, which page 2 authorized by the
// env key alone could not.
func TestMemoryMaterializePagesTheListing(t *testing.T) {
	sb := &fakeSandbox{}
	h := newHarness(t, sb)
	h.seedMemoryStore(t, memStoreID, "Notes")
	const n = 25
	for i := 0; i < n; i++ {
		h.seedMemory(t, memStoreID, fmt.Sprintf("/m/%02d.md", i), fmt.Sprintf("body %d", i))
	}
	h.refMemory(t, [3]string{memStoreID, memMount, "read_write"})
	token := h.sessionsToken(t)
	h.runWith(t, token)

	landed := 0
	for i := 0; i < n; i++ {
		if got := sb.files[fmt.Sprintf("%s/m/%02d.md", memMount, i)]; got == fmt.Sprintf("body %d", i) {
			landed++
		}
	}
	if landed != n {
		t.Errorf("landed %d of %d memories; a page beyond the first did not authorize or paginate", landed, n)
	}
	if got := len(h.baseline(t, memStoreID).Synced); got != n {
		t.Errorf("baseline records %d memories, want %d", got, n)
	}
}

func TestSessionsTokenFromSecret(t *testing.T) {
	payload := []byte(`{"sessions_token":"wtk_abc"}`)
	for name, tc := range map[string]struct{ secret, want string }{
		"raw":          {base64.RawURLEncoding.EncodeToString(payload), "wtk_abc"},
		"padded":       {base64.URLEncoding.EncodeToString(payload), "wtk_abc"},
		"empty":        {"", ""},
		"not base64":   {"%%%", ""},
		"not json":     {base64.RawURLEncoding.EncodeToString([]byte("nope")), ""},
		"another key":  {base64.RawURLEncoding.EncodeToString([]byte(`{"other":"x"}`)), ""},
		"the platform": {worktoken.Secret("wtk_xyz"), "wtk_xyz"},
	} {
		if got := sessionsTokenFromSecret(tc.secret); got != tc.want {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
	}
}

func equalStrings(a, b []string) bool {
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

// TestMemoryFlushRescuesWritesOnAStop is the shutdown flush — the reference
// worker's FlushWrites. A run the control plane stopped never reaches its
// clean-end sync, and its item is force-stopped with no later run to
// reconcile, so the deferred flush is the only pass that saves what the agent
// wrote. It runs on a bounded context of its own, so the cancel a stop
// already made does not cut it off, and its push carries the sessions token,
// so the version is the session's.
func TestMemoryFlushRescuesWritesOnAStop(t *testing.T) {
	sb := &fakeSandbox{}
	h := newHarness(t, sb)
	h.seedMemoryStore(t, memStoreID, "Notes")
	h.seedMemory(t, memStoreID, "/facts/a.md", "alpha")
	h.refMemory(t, [3]string{memStoreID, memMount, "read_write"})
	token := h.sessionsToken(t)

	mounts, err := memoryRefs(context.Background(), h.client, h.sid.String())
	if err != nil {
		t.Fatalf("memoryRefs: %v", err)
	}
	mem := newMemoryStores(h.client, token, h.sid.String(), sb, mounts)
	mem.materialize(context.Background(), func() {})

	// The agent's write, made after the last sync the stop cut the run off
	// before — the write that is lost without the flush.
	sb.files[memMount+"/log/rescued.md"] = "keep me"
	// And a local deletion the push-only flush must NOT propagate: a full sync
	// would delete /facts/a.md from the store, so this pins push-only rather
	// than leaning on a full sync never deleting a present, unchanged file.
	delete(sb.files, memMount+"/facts/a.md")

	// The context the run held is already cancelled by the stop; the flush
	// must push on its own, detached from it.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	mem.flush(ctx, func() {})

	if got, ok := h.memoryContent(t, memStoreID, "/log/rescued.md"); !ok || got != "keep me" {
		t.Fatalf("the flush did not save the agent's write: %q ok=%v", got, ok)
	}
	if got := h.versionsOf(t, memStoreID, "/log/rescued.md"); !equalStrings(got, []string{"created/session_actor"}) {
		t.Errorf("flushed version = %v, want [created/session_actor]", got)
	}
	// Push-only: the local deletion above is not propagated to the store.
	if _, ok := h.memoryContent(t, memStoreID, "/facts/a.md"); !ok {
		t.Errorf("the flush deleted a store memory; it must upload only")
	}
}

// TestMemorySyncReportsProgressWithinTheStore keeps the heartbeat fed through
// a store's wire loops. A large sync makes up to thousands of sequential
// memory calls; reporting progress only once per store would let a valid sync
// trip StallTimeout and be reclaimed. Progress is reported while the heads
// page and after each settlement, so the count outruns the per-store floor.
func TestMemorySyncReportsProgressWithinTheStore(t *testing.T) {
	sb := &fakeSandbox{}
	h := newHarness(t, sb)
	h.seedMemoryStore(t, memStoreID, "Notes")
	h.seedMemory(t, memStoreID, "/facts/a.md", "alpha")
	h.seedMemory(t, memStoreID, "/facts/b.md", "beta")
	h.seedMemory(t, memStoreID, "/facts/c.md", "gamma")
	h.refMemory(t, [3]string{memStoreID, memMount, "read_write"})
	token := h.sessionsToken(t)

	mounts, err := memoryRefs(context.Background(), h.client, h.sid.String())
	if err != nil {
		t.Fatalf("memoryRefs: %v", err)
	}
	mem := newMemoryStores(h.client, token, h.sid.String(), sb, mounts)

	// Materialize reports per memory as it lands the three-file listing, so its
	// count clears the per-store floor of 2 too.
	matReports := 0
	mem.materialize(context.Background(), func() { matReports++ })
	if matReports < 4 {
		t.Errorf("materialize reported progress %d times; the in-listing report should outrun the per-store floor of 2", matReports)
	}

	// Two new local files to settle, on top of the three heads to page.
	sb.files[memMount+"/facts/d.md"] = "delta"
	sb.files[memMount+"/facts/e.md"] = "epsilon"

	reports := 0
	mem.sync(context.Background(), func() { reports++ })

	// The floor without in-loop reporting is 2 (once per store, once at the
	// end). Three heads paged and two files settled push it well past that.
	if reports < 6 {
		t.Errorf("sync reported progress %d times; the in-loop reports should outrun the per-store floor of 2", reports)
	}
}

// TestMemoryShadowingTheMarkerIsSkipped: the server may list a memory at
// `/.anthropic-memory-store` — the reference's does (#669) — or under it, and
// the worker skips both: the first the way the reference worker's listing
// does, the second because it needs a directory where the marker file is,
// which fails every batch it rides in. Whether the store holds it when it
// lands or gains it later, the marker keeps its bytes, the baseline never
// names the path, the store's other changes still land, the store stays
// writable, and the memory is left alone in the store — never pulled and
// never read as a local deletion.
func TestMemoryShadowingTheMarkerIsSkipped(t *testing.T) {
	const markerMemory = "/.anthropic-memory-store"
	for name, shadow := range map[string]string{
		"at the marker's path":    markerMemory,
		"under the marker's path": markerMemory + "/x.md",
	} {
		check := func(t *testing.T, h *harness, sb *fakeSandbox, token string) {
			t.Helper()
			if got := sb.files[memMount+"/"+memsync.MarkerName]; got != string(memsync.MarkerBytes(memStoreID)) {
				t.Errorf("marker = %q; a memory was written over it", got)
			}
			if _, ok := h.baseline(t, memStoreID).Synced[shadow]; ok {
				t.Errorf("the baseline names %s: %+v", shadow, h.baseline(t, memStoreID))
			}
			h.rewriteMemory(t, memStoreID, "/facts/a.md", "alpha two")
			sb.files[memMount+"/new.md"] = "fresh"
			h.runWith(t, token)
			if got := sb.files[memMount+"/facts/a.md"]; got != "alpha two" {
				t.Errorf("/facts/a.md = %q; the store's other changes did not land", got)
			}
			if got, _ := h.memoryContent(t, memStoreID, "/new.md"); got != "fresh" {
				t.Errorf("/new.md in the store = %q; the store went pull-only", got)
			}
			h.runWith(t, token)
			if got, ok := h.memoryContent(t, memStoreID, shadow); !ok || got != "m" {
				t.Errorf("%s in the store = %q, %v; want it left alone", shadow, got, ok)
			}
			if got := sb.files[memMount+"/"+memsync.MarkerName]; got != string(memsync.MarkerBytes(memStoreID)) {
				t.Errorf("marker after the syncs = %q", got)
			}
		}
		t.Run(name+", held when the store lands", func(t *testing.T) {
			sb := &fakeSandbox{}
			h := newHarness(t, sb)
			h.seedMemoryStore(t, memStoreID, "Notes")
			h.seedMemory(t, memStoreID, "/facts/a.md", "alpha")
			h.seedMemory(t, memStoreID, shadow, "m")
			h.refMemory(t, [3]string{memStoreID, memMount, "read_write"})
			token := h.sessionsToken(t)
			h.runWith(t, token)
			if got := sb.files[memMount+"/facts/a.md"]; got != "alpha" {
				t.Errorf("/facts/a.md = %q", got)
			}
			check(t, h, sb, token)
		})
		t.Run(name+", created after the store landed", func(t *testing.T) {
			sb := &fakeSandbox{}
			h := newHarness(t, sb)
			h.seedMemoryStore(t, memStoreID, "Notes")
			h.seedMemory(t, memStoreID, "/facts/a.md", "alpha")
			h.refMemory(t, [3]string{memStoreID, memMount, "read_write"})
			token := h.sessionsToken(t)
			h.runWith(t, token)
			h.seedMemory(t, memStoreID, shadow, "m")
			h.runWith(t, token)
			check(t, h, sb, token)
		})
	}
}

// TestMemorySkippedRowsReportProgress: a row the listing skips still costs
// its page, so it still reports progress — a store of shadowed memories
// (memsync.ShadowsMarker) pages through with nothing handed to the callers,
// and without a report per row a healthy run could outlast StallTimeout and
// be reclaimed. 105 of them page the full view (20 a page) and the basic one
// (100 a page), in materialize, the sync and the shutdown flush alike.
func TestMemorySkippedRowsReportProgress(t *testing.T) {
	const shadowed = 105
	sb := &fakeSandbox{}
	h := newHarness(t, sb)
	h.seedMemoryStore(t, memStoreID, "Notes")
	h.seedMemory(t, memStoreID, "/facts/a.md", "alpha")
	for i := 0; i < shadowed; i++ {
		h.seedMemory(t, memStoreID, fmt.Sprintf("/%s/%03d.md", memsync.MarkerName, i), "m")
	}
	h.refMemory(t, [3]string{memStoreID, memMount, "read_write"})
	token := h.sessionsToken(t)
	mounts, err := memoryRefs(context.Background(), h.client, h.sid.String())
	if err != nil {
		t.Fatalf("memoryRefs: %v", err)
	}
	mem := newMemoryStores(h.client, token, h.sid.String(), sb, mounts)

	count := func(pass func(func())) int {
		n := 0
		pass(func() { n++ })
		return n
	}
	if n := count(func(p func()) { mem.materialize(context.Background(), p) }); n < shadowed {
		t.Errorf("materialize reported progress %d times over %d skipped rows", n, shadowed)
	}
	if sb.files[memMount+"/facts/a.md"] != "alpha" || sb.files[memMount+"/"+memsync.MarkerName] != string(memsync.MarkerBytes(memStoreID)) {
		t.Fatalf("the store did not land around its skipped rows: %v", sb.files)
	}
	if n := count(func(p func()) { mem.sync(context.Background(), p) }); n < shadowed {
		t.Errorf("sync reported progress %d times over %d skipped rows", n, shadowed)
	}
	sb.files[memMount+"/facts/b.md"] = "beta"
	if n := count(func(p func()) { mem.flush(context.Background(), p) }); n < shadowed {
		t.Errorf("flush reported progress %d times over %d skipped rows", n, shadowed)
	}
}

// TestMemoryDeletionTheStartupEndedKeepsTheBaseline: a store's deletion whose
// shell the image's startup ended before it began, with status 0, leaves the
// file and the baseline that names it, and the next sync removes the file.
// Read as the removal's own, that 0 wrote a baseline without the file still on
// disk, and the next sync pushed it back to the store (#942).
func TestMemoryDeletionTheStartupEndedKeepsTheBaseline(t *testing.T) {
	sb := &fakeSandbox{}
	h := newHarness(t, sb)
	h.seedMemoryStore(t, memStoreID, "Notes")
	h.seedMemory(t, memStoreID, "/facts/a.md", "alpha")
	h.refMemory(t, [3]string{memStoreID, memMount, "read_write"})
	token := h.sessionsToken(t)
	h.runWith(t, token)
	if sb.files[memMount+"/facts/a.md"] != "alpha" {
		t.Fatalf("the store did not land: %v", sb.files)
	}
	if _, err := h.pool.Exec(context.Background(),
		`DELETE FROM memories WHERE memory_store_id = $1 AND path = '/facts/a.md'`, memStoreID); err != nil {
		t.Fatal(err)
	}

	sb.startupEnds = map[string]int{"; rm -f -- ": 0}
	h.runWith(t, token)
	if _, ok := sb.files[memMount+"/facts/a.md"]; !ok {
		t.Fatal("/facts/a.md gone, though the startup ended its removal")
	}
	if _, ok := h.baseline(t, memStoreID).Synced["/facts/a.md"]; !ok {
		t.Error("the baseline no longer names /facts/a.md, still on disk")
	}

	sb.startupEnds = nil
	h.runWith(t, token)
	if _, ok := sb.files[memMount+"/facts/a.md"]; ok {
		t.Error("/facts/a.md still on disk after a sync the startup let run")
	}
	if _, ok := h.memoryContent(t, memStoreID, "/facts/a.md"); ok {
		t.Error("/facts/a.md pushed back to the store it was deleted from")
	}
}

// TestAMarkerReadTheStartupEndedSkipsTheStore: a marker read the image's
// startup kept from answering says nothing of whose the directory is, so the
// store's sync stops for the run: nothing is pulled and no baseline is
// written. Pull-only, as for a marker that could not be read, pulled and
// wrote a baseline on that guess (#942).
func TestAMarkerReadTheStartupEndedSkipsTheStore(t *testing.T) {
	sb := &fakeSandbox{files: map[string]string{}, readStartupOn: "/" + memsync.MarkerName}
	h := newHarness(t, sb)
	h.seedMemoryStore(t, memStoreID, "Notes")
	h.seedMemory(t, memStoreID, "/notes.md", "hello")
	h.refMemory(t, [3]string{memStoreID, memMount, "read_write"})
	mem := newMemoryStores(h.client, h.sessionsToken(t), h.sid.String(), sb,
		[]memoryRef{{Type: "memory_store", MemoryStoreID: memStoreID, Access: "read_write", MountPath: memMount}})
	mem.sync(context.Background(), func() {})
	if _, ok := sb.files[memMount+"/notes.md"]; ok {
		t.Error("notes.md pulled into a directory whose marker read did not answer")
	}
	if _, ok := sb.files[baselinePath(memStoreID)]; ok {
		t.Error("a baseline written for a directory whose marker read did not answer")
	}
}

// TestAMarkerReadTheStartupEndedLandsNothing: a run whose marker read the
// image's startup kept from answering lands nothing in a directory that lists
// empty — here a landed store whose every file the agent removed — and leaves
// its baseline. Taken for a fresh directory, it was claimed: an empty baseline
// written, and the store's memories pulled back over the agent's deletions
// (#942).
func TestAMarkerReadTheStartupEndedLandsNothing(t *testing.T) {
	sb := &fakeSandbox{}
	h := newHarness(t, sb)
	h.seedMemoryStore(t, memStoreID, "Notes")
	h.seedMemory(t, memStoreID, "/facts/a.md", "alpha")
	h.refMemory(t, [3]string{memStoreID, memMount, "read_write"})
	token := h.sessionsToken(t)
	h.runWith(t, token)
	before, ok := sb.files[baselinePath(memStoreID)]
	if !ok || sb.files[memMount+"/facts/a.md"] != "alpha" {
		t.Fatalf("the store did not land: %v", sb.files)
	}
	delete(sb.files, memMount+"/facts/a.md")
	sb.readStartupOn = "/" + memsync.MarkerName
	h.runWith(t, token)
	if _, ok := sb.files[memMount+"/facts/a.md"]; ok {
		t.Error("/facts/a.md pulled back into a directory whose marker read did not answer")
	}
	if got := sb.files[baselinePath(memStoreID)]; got != before {
		t.Errorf("baseline = %q, want it as it was: %q", got, before)
	}
}

func TestDetachedFlushWaitsForOldWrites(t *testing.T) {
	sb := &fakeSandbox{}
	h := newHarness(t, sb)
	h.seedMemoryStore(t, memStoreID, "Notes")
	h.refMemory(t, [3]string{memStoreID, memMount, "read_write"})
	mounts, err := memoryRefs(t.Context(), h.client, h.sid.String())
	if err != nil {
		t.Fatal(err)
	}
	mem := newMemoryStores(h.client, h.sessionsToken(t), h.sid.String(), sb, mounts)
	mem.materialize(t.Context(), func() {})
	sb.files[memMount+"/late.md"] = "partial"
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	checks := 0
	sb.onIdleCheck = func() {
		checks++
		switch checks {
		case 1:
			sb.idleErr = sandbox.ErrSandboxBusy
		case 2:
			sb.idleErr = errors.New("probe response lost")
		case 3:
			if _, ok := h.memoryContent(t, memStoreID, "/late.md"); ok {
				t.Fatal("flushed a partial write")
			}
			sb.files[memMount+"/late.md"] = "done"
			sb.idleErr = nil
		}
	}
	// A terminal stop has just one detached flush and no later reaper.
	mem.flush(ctx, func() {})
	if checks != 3 {
		t.Fatalf("shutdown made %d idle checks", checks)
	}
	if got := h.versionsOf(t, memStoreID, "/late.md"); !equalStrings(got, []string{"created/session_actor"}) {
		t.Errorf("versions: %v", got)
	}
	if got, ok := h.memoryContent(t, memStoreID, "/late.md"); !ok || got != "done" {
		t.Fatalf("expected settled write, got %q %t", got, ok)
	}
}

func TestDetachedFlushSkipsReadOnlyMounts(t *testing.T) {
	sb := &fakeSandbox{onIdleCheck: func() { t.Fatal("read-only flush checked sandbox activity") }}
	mem := &memoryStores{sb: sb, mounts: []memoryRef{{Access: "read_only"}}}
	mem.flush(t.Context(), func() {})
}

func TestDetachedFlushStopsWhenStillBusy(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		checks := 0
		sb := &fakeSandbox{idleErr: sandbox.ErrSandboxBusy, onIdleCheck: func() { checks++ }}
		mem := &memoryStores{sb: sb, mounts: []memoryRef{{}}}
		start := time.Now()
		mem.flush(t.Context(), func() { t.Fatal("started store work while busy") })
		if elapsed := time.Since(start); elapsed <= 0 || elapsed > memoryFlushTimeout/2 || checks < 2 {
			t.Fatalf("%d idle checks took %v", checks, elapsed)
		}
	})
}
