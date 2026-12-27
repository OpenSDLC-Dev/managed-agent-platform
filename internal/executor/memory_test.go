package executor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/queue"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/workspace"
	"github.com/jackc/pgx/v5"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/memsync"
)

// Plan 36 slice 4's executor rows (docs/plan/36_memory-stores.md decisions
// 9-12): a store lands in the sandbox before the tools run, and the run-end
// sync carries what the agent did back to the store — pushes, pulls,
// deletions on either side, the store winning a conflict, the wipe guard,
// pull-only stores, and what the store refuses.

const (
	memStoreID = "memstore_01ARZ3NDEKTSV4RRFFQ69G5FAV"
	memMount   = "/mnt/memory/notes"
)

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
	ctx := workspace.WithID(context.Background(), workspace.Default)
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

func (h *harness) seedEmptyMemories(t *testing.T, count int) {
	t.Helper()
	if _, err := h.pool.Exec(t.Context(),
		`INSERT INTO memories (id, memory_store_id, path, content, content_sha256, content_size_bytes, memory_version_id)
		 SELECT 'mem_' || lpad(i::text, 26, '0'), $1, '/m/' || i, '', $2, 0, 'memver_' || lpad(i::text, 26, '0')
		   FROM generate_series(1, $3) AS i`, memStoreID, sha256hex(nil), count); err != nil {
		t.Fatal(err)
	}
}

// refMemory points the session's resources[] at one store, the id-less element
// the API stores at create (slice 3).
func (h *harness) refMemory(t *testing.T, storeID, mount, access string) {
	t.Helper()
	raw, _ := json.Marshal([]map[string]any{{
		"type": "memory_store", "memory_store_id": storeID, "access": access, "instructions": nil,
		"name": "Notes", "description": "", "mount_path": mount,
	}})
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
// so a want literal is written sorted too. Sorted rather than in write order,
// because memory_versions carries no write-order key: created_at is the
// database's clock_timestamp() at each insert (#552), and that clock can step
// backwards (#411), so even a settlement's own versions are separated by
// the wall clock alone. #525 is a pair that came back reversed across two
// transactions. Sorting costs no coverage: a settlement plans at
// most one action per path (internal/memsync's Plan), so a path's versions are
// the test's own script, never an order the sync decides.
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
	slices.Sort(out)
	return out
}

// danglingHeads counts the store's memories whose memory_version_id names no
// version row — what the wire's pointer and a redact's head check both need
// to be zero.
func (h *harness) danglingHeads(t *testing.T, storeID string) int {
	t.Helper()
	var n int
	if err := h.pool.QueryRow(context.Background(),
		`SELECT count(*) FROM memories m WHERE m.memory_store_id = $1
		    AND NOT EXISTS (SELECT 1 FROM memory_versions v WHERE v.id = m.memory_version_id)`, storeID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func (h *harness) step(t *testing.T) {
	t.Helper()
	h.suspend(t, writeUse("out.txt", "x"))
	if _, err := h.exec.step(context.Background()); err != nil {
		t.Fatalf("step: %v", err)
	}
}

func baselineOf(t *testing.T, sb *fakeSandbox, storeID string) memsync.Baseline {
	t.Helper()
	b, err := memsync.DecodeBaseline([]byte(sb.files[baselinePath(storeID)]))
	if err != nil {
		t.Fatalf("baseline: %v", err)
	}
	return b
}

// materialized seeds a store with two memories, attaches it with the given
// access, and runs one tool_exec so the store is in the sandbox.
func materialized(t *testing.T, access string) (*harness, *fakeSandbox) {
	t.Helper()
	sb := &fakeSandbox{}
	h := newHarness(t, sb)
	h.seedMemoryStore(t, memStoreID, "Notes")
	h.seedMemory(t, memStoreID, "/notes.md", "hello")
	h.seedMemory(t, memStoreID, "/a/b.md", "deep")
	h.refMemory(t, memStoreID, memMount, access)
	h.step(t)
	return h, sb
}

// TestMaterializesMemoryStore: the store's memories land at the mount with the
// marker and a baseline that names them — the claim first (an empty baseline
// and the marker, #867), then the memories and the baseline in one batch; a second run finds
// the marker and lands nothing again.
func TestMaterializesMemoryStore(t *testing.T) {
	h, sb := materialized(t, "read_write")
	if got := sb.files[memMount+"/notes.md"]; got != "hello" {
		t.Errorf("/notes.md = %q", got)
	}
	if got := sb.files[memMount+"/a/b.md"]; got != "deep" {
		t.Errorf("/a/b.md = %q", got)
	}
	if got := sb.files[memMount+"/.anthropic-memory-store"]; got != "version 1\n"+memStoreID {
		t.Errorf("marker = %q", got)
	}
	b := baselineOf(t, sb, memStoreID)
	if b.Synced["/notes.md"] != sha256hex([]byte("hello")) || b.Synced["/a/b.md"] != sha256hex([]byte("deep")) || len(b.Synced) != 2 {
		t.Errorf("baseline = %+v", b)
	}
	// The claim, then two memories with their receipts and the baseline in one batch.
	if !slices.Equal(sb.bulkSizes, []int{2, 5}) {
		t.Errorf("batches = %v, want the claim's two and then one of five members", sb.bulkSizes)
	}
	// Every memory file is 0666 (decision 10); the marker and the baseline
	// take the default.
	for p, want := range map[string]fs.FileMode{
		memMount + "/notes.md": 0o666, memMount + "/a/b.md": 0o666,
		memMount + "/.anthropic-memory-store": 0, baselinePath(memStoreID): 0,
	} {
		if got := sb.modes[p]; got != want {
			t.Errorf("%s written with mode %o, want %o", p, got, want)
		}
	}

	before := len(sb.bulkSizes)
	h.step(t)
	if len(sb.bulkSizes) != before {
		t.Errorf("a second run wrote %d more batches; the marker should have been trusted", len(sb.bulkSizes)-before)
	}
	if got := sb.files[memMount+"/notes.md"]; got != "hello" {
		t.Errorf("after the second run /notes.md = %q", got)
	}
}

// TestMemorySyncPushesLocalChanges: a new file is created in the store, an
// edited one updated, a deleted one deleted — each with a session_actor
// version — and the baseline follows.
func TestMemorySyncPushesLocalChanges(t *testing.T) {
	h, sb := materialized(t, "read_write")
	sb.files[memMount+"/new.md"] = "fresh"
	sb.files[memMount+"/notes.md"] = "hello v2"
	delete(sb.files, memMount+"/a/b.md")
	h.step(t)

	if got, _ := h.memoryContent(t, memStoreID, "/new.md"); got != "fresh" {
		t.Errorf("/new.md in the store = %q", got)
	}
	if got, _ := h.memoryContent(t, memStoreID, "/notes.md"); got != "hello v2" {
		t.Errorf("/notes.md in the store = %q", got)
	}
	if _, ok := h.memoryContent(t, memStoreID, "/a/b.md"); ok {
		t.Error("/a/b.md still in the store after its local deletion")
	}
	for path, want := range map[string][]string{
		"/new.md":   {"created/session_actor"},
		"/notes.md": {"created/none", "modified/session_actor"},
		"/a/b.md":   {"created/none", "deleted/session_actor"},
	} {
		if got := h.versionsOf(t, memStoreID, path); !slices.Equal(got, want) {
			t.Errorf("versions of %s = %v, want %v", path, got, want)
		}
	}
	// Each head points at the version the push wrote, not at an id nobody
	// inserted — the wire's memory_version_id resolves, and a redact of the
	// head sees a head.
	if n := h.danglingHeads(t, memStoreID); n != 0 {
		t.Errorf("%d memories point at a version that was never written", n)
	}
	b := baselineOf(t, sb, memStoreID)
	if b.Synced["/new.md"] != sha256hex([]byte("fresh")) || b.Synced["/notes.md"] != sha256hex([]byte("hello v2")) || len(b.Synced) != 2 {
		t.Errorf("baseline = %+v", b)
	}
}

// TestMemoryMountsOrderByStore: the stores a run acts on come in store-id
// order, not mount order — the one order every session shares, so two
// sessions settling the same stores lock their rows the same way round.
func TestMemoryMountsOrderByStore(t *testing.T) {
	got := memoryMounts([]memoryRef{
		{Type: "memory_store", MemoryStoreID: "memstore_b", MountPath: "/mnt/memory/alpha"},
		{Type: "github_repository", MountPath: "/workspace/x"},
		{Type: "memory_store", MemoryStoreID: "memstore_a", MountPath: "/mnt/memory/zeta"},
	})
	if len(got) != 2 || got[0].MemoryStoreID != "memstore_a" || got[1].MemoryStoreID != "memstore_b" {
		t.Fatalf("mounts = %+v", got)
	}
}

func refuseTestMemoryVersions(t *testing.T, h *harness) func() {
	t.Helper()
	ctx := workspace.WithID(context.Background(), workspace.Default)
	if _, err := h.pool.Exec(ctx, `
		CREATE OR REPLACE FUNCTION map_test_refuse_version() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN RAISE EXCEPTION 'refused by the test'; END $$;
		CREATE TRIGGER map_test_refuse_version BEFORE INSERT ON memory_versions
		  FOR EACH ROW WHEN (NEW.memory_store_id = '`+memStoreID+`') EXECUTE FUNCTION map_test_refuse_version()`); err != nil {
		t.Fatal(err)
	}
	dropTrigger := func() { _, _ = h.pool.Exec(ctx, `DROP TRIGGER IF EXISTS map_test_refuse_version ON memory_versions`) }
	t.Cleanup(dropTrigger)
	return dropTrigger
}

// TestMemorySettleFailureSkipsTheStore: a store whose settlement fails — here
// a version row the database refuses — is skipped for the run, its baseline
// kept and its sync retried next time, while the run's own result commits:
// the tools do not re-run for a memory they never depended on.
func TestMemorySettleFailureSkipsTheStore(t *testing.T) {
	h, sb := materialized(t, "read_write")
	dropTrigger := refuseTestMemoryVersions(t, h)
	before := sb.files[baselinePath(memStoreID)]
	sb.files[memMount+"/new.md"] = "fresh"
	h.step(t)
	results := h.toolResults(t)
	if len(results) == 0 || results[len(results)-1].IsError {
		t.Fatalf("the run's own result did not commit: %+v", results)
	}
	if _, ok := h.memoryContent(t, memStoreID, "/new.md"); ok {
		t.Error("a push landed through a failed settlement")
	}
	if sb.files[baselinePath(memStoreID)] != before {
		t.Error("the baseline was rewritten for a store whose settlement failed")
	}
	dropTrigger()
	h.step(t)
	if got, _ := h.memoryContent(t, memStoreID, "/new.md"); got != "fresh" {
		t.Errorf("/new.md after the retry = %q", got)
	}
}

// TestMemorySyncPullsRemoteChanges: what changed in the store since the last
// sync lands in the directory — a changed file, a new one, and a deletion,
// which removes the local file.
func TestMemorySyncPullsRemoteChanges(t *testing.T) {
	h, sb := materialized(t, "read_write")
	ctx := workspace.WithID(context.Background(), workspace.Default)
	if _, err := h.pool.Exec(ctx,
		`UPDATE memories SET content = 'remote v2', content_sha256 = $2 WHERE memory_store_id = $1 AND path = '/notes.md'`,
		memStoreID, sha256hex([]byte("remote v2"))); err != nil {
		t.Fatal(err)
	}
	h.seedMemory(t, memStoreID, "/c.md", "new remote")
	if _, err := h.pool.Exec(ctx, `DELETE FROM memories WHERE memory_store_id = $1 AND path = '/a/b.md'`, memStoreID); err != nil {
		t.Fatal(err)
	}
	h.step(t)

	if got := sb.files[memMount+"/notes.md"]; got != "remote v2" {
		t.Errorf("/notes.md = %q", got)
	}
	if got := sb.files[memMount+"/c.md"]; got != "new remote" {
		t.Errorf("/c.md = %q", got)
	}
	if _, ok := sb.files[memMount+"/a/b.md"]; ok {
		t.Error("/a/b.md still in the directory after its remote deletion")
	}
	b := baselineOf(t, sb, memStoreID)
	if b.Synced["/notes.md"] != sha256hex([]byte("remote v2")) || b.Synced["/c.md"] != sha256hex([]byte("new remote")) || len(b.Synced) != 2 {
		t.Errorf("baseline = %+v", b)
	}
	// Nothing was written to the store by the pull.
	if got := h.versionsOf(t, memStoreID, "/notes.md"); !slices.Equal(got, []string{"created/none"}) {
		t.Errorf("versions of /notes.md = %v", got)
	}
}

// TestMemorySyncStoreWinsAConflict is the lost race: a file edited locally
// while the store changed it too. The store's content wins, the local edit
// is overwritten, and the store's history shows no version from the
// session — decision 11's no-corroboration rule, counted as a conflict.
func TestMemorySyncStoreWinsAConflict(t *testing.T) {
	h, sb := materialized(t, "read_write")
	sb.files[memMount+"/notes.md"] = "mine"
	if _, err := h.pool.Exec(context.Background(),
		`UPDATE memories SET content = 'theirs', content_sha256 = $2 WHERE memory_store_id = $1 AND path = '/notes.md'`,
		memStoreID, sha256hex([]byte("theirs"))); err != nil {
		t.Fatal(err)
	}
	h.step(t)

	if got := sb.files[memMount+"/notes.md"]; got != "theirs" {
		t.Errorf("/notes.md = %q, want the store's", got)
	}
	if got, _ := h.memoryContent(t, memStoreID, "/notes.md"); got != "theirs" {
		t.Errorf("the store's /notes.md = %q; the losing edit was pushed", got)
	}
	if got := h.versionsOf(t, memStoreID, "/notes.md"); !slices.Equal(got, []string{"created/none"}) {
		t.Errorf("versions of /notes.md = %v; the session wrote one", got)
	}
	if b := baselineOf(t, sb, memStoreID); b.Synced["/notes.md"] != sha256hex([]byte("theirs")) {
		t.Errorf("baseline = %+v", b)
	}
}

// TestMemorySyncWipeGuard: an `rm -rf` of the mount — marker and all — against
// a baseline of two files is a wiped mount, not two deletions: both come
// back with the marker, nothing is deleted from the store, and the rebuilt
// directory pushes again at the next run rather than staying pull-only. The
// wipe happens inside a run, after materialization — the reaper's standalone
// sync is that shape exactly, and a wipe between runs would be repaired by
// the next materialization before any sync judged it.
func TestMemorySyncWipeGuard(t *testing.T) {
	h, sb := materialized(t, "read_write")
	delete(sb.files, memMount+"/notes.md")
	delete(sb.files, memMount+"/a/b.md")
	delete(sb.files, memMount+"/.anthropic-memory-store")
	if err := h.exec.syncMemoryStandalone(context.Background(), h.pool, sb, h.sid); err != nil {
		t.Fatalf("sync: %v", err)
	}

	if sb.files[memMount+"/notes.md"] != "hello" || sb.files[memMount+"/a/b.md"] != "deep" {
		t.Errorf("the wiped directory was not rebuilt: %v", sb.files)
	}
	if got := sb.files[memMount+"/.anthropic-memory-store"]; got != string(memsync.MarkerBytes(memStoreID)) {
		t.Errorf("the rebuilt directory's marker = %q", got)
	}
	for _, path := range []string{"/notes.md", "/a/b.md"} {
		if _, ok := h.memoryContent(t, memStoreID, path); !ok {
			t.Errorf("%s was deleted from the store", path)
		}
	}
	sb.files[memMount+"/after.md"] = "written after the rebuild"
	h.step(t)
	if got, _ := h.memoryContent(t, memStoreID, "/after.md"); got != "written after the rebuild" {
		t.Errorf("/after.md in the store = %q; the rebuilt directory stayed pull-only", got)
	}
}

// TestMemorySyncPullOnly: a read_only attachment, an archived store, and a
// directory whose marker was altered are each pulled from and never pushed to
// — a local edit and a new local file stay local, a remote change still lands.
func TestMemorySyncPullOnly(t *testing.T) {
	for _, tc := range []struct {
		name   string
		access string
		arm    func(t *testing.T, h *harness, sb *fakeSandbox)
	}{
		{"read_only attachment", "read_only", func(*testing.T, *harness, *fakeSandbox) {}},
		{"archived store", "read_write", func(t *testing.T, h *harness, _ *fakeSandbox) {
			if _, err := h.pool.Exec(context.Background(),
				`UPDATE memory_stores SET archived_at = now() WHERE id = $1`, memStoreID); err != nil {
				t.Fatal(err)
			}
		}},
		{"altered marker", "read_write", func(_ *testing.T, _ *harness, sb *fakeSandbox) {
			sb.files[memMount+"/.anthropic-memory-store"] = "version 1\nmemstore_00000000000000000000000001"
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, sb := materialized(t, tc.access)
			tc.arm(t, h, sb)
			sb.files[memMount+"/notes.md"] = "edited locally"
			sb.files[memMount+"/new.md"] = "new locally"
			if _, err := h.pool.Exec(context.Background(),
				`UPDATE memories SET content = 'deeper', content_sha256 = $2 WHERE memory_store_id = $1 AND path = '/a/b.md'`,
				memStoreID, sha256hex([]byte("deeper"))); err != nil {
				t.Fatal(err)
			}
			h.step(t)

			if got, _ := h.memoryContent(t, memStoreID, "/notes.md"); got != "hello" {
				t.Errorf("the store's /notes.md = %q; a pull-only store was pushed to", got)
			}
			if _, ok := h.memoryContent(t, memStoreID, "/new.md"); ok {
				t.Error("a new local file reached a pull-only store")
			}
			if got := sb.files[memMount+"/a/b.md"]; got != "deeper" {
				t.Errorf("/a/b.md = %q; the remote change was not pulled", got)
			}
			if got := sb.files[memMount+"/notes.md"]; got != "edited locally" {
				t.Errorf("/notes.md = %q; the local edit was overwritten though the store did not change", got)
			}
		})
	}
}

// TestMemorySyncRefusals: what the store would refuse is not pushed and is
// remembered so it is not re-read every run — a body over 100 kB, invalid
// UTF-8, a path the store rejects — and a create at an ancestor of a memory
// is the conflict the store wins: the file goes, not remembered either way.
func TestMemorySyncRefusals(t *testing.T) {
	h, sb := materialized(t, "read_write")
	big := strings.Repeat("x", memsync.MaxContentBytes+1)
	sb.files[memMount+"/big.md"] = big
	sb.files[memMount+"/bad.md"] = "not utf-8 \xff"
	// Valid UTF-8 that Postgres text refuses: unrefused, its push would fail
	// the store's whole settlement, every run, until the sandbox died.
	sb.files[memMount+"/nul.md"] = "a\x00b"
	sb.files[memMount+"/bad\x01name"] = "control byte in the name"
	sb.files[memMount+"/a"] = "occupies /a/b.md's ancestor"
	sb.files[memMount+"/good.md"] = "fine"
	h.step(t)

	// The refusals are the files', not the store's: the good file beside
	// them is pushed in the same run.
	if got, _ := h.memoryContent(t, memStoreID, "/good.md"); got != "fine" {
		t.Errorf("/good.md = %q in the store; the refusals held back the rest", got)
	}
	for _, path := range []string{"/big.md", "/bad.md", "/nul.md", "/bad\x01name", "/a"} {
		if _, ok := h.memoryContent(t, memStoreID, path); ok {
			t.Errorf("%s reached the store", path)
		}
	}
	b := baselineOf(t, sb, memStoreID)
	for path, content := range map[string]string{"/big.md": big, "/bad.md": "not utf-8 \xff", "/nul.md": "a\x00b", "/bad\x01name": "control byte in the name"} {
		if b.Refused[path] != sha256hex([]byte(content)) {
			t.Errorf("%s not remembered as refused: %+v", path, b.Refused)
		}
	}
	if _, ok := b.Refused["/a"]; ok {
		t.Error("an occupancy conflict was recorded as a refusal")
	}
	if _, ok := b.Synced["/a"]; ok {
		t.Error("an occupancy conflict was recorded as synced")
	}
	// The refused files stay as the agent wrote them; the file in the way of
	// the store's `/a/b.md` is gone, and `/a/b.md` is still there.
	if sb.files[memMount+"/big.md"] != big {
		t.Error("a refused file was removed or rewritten")
	}
	if _, ok := sb.files[memMount+"/a"]; ok {
		t.Error("a file at the ancestor of a memory survived the conflict; the store did not win")
	}
	if sb.files[memMount+"/a/b.md"] != "deep" {
		t.Errorf("/a/b.md = %q after the conflict", sb.files[memMount+"/a/b.md"])
	}
}

// TestMemorySyncSkipsAFloodedListing: more changed files than a store can
// hold is not a store's directory — bash can plant anything under the mount
// — so the run reads none of them and skips the store, baseline kept.
func TestMemorySyncSkipsAFloodedListing(t *testing.T) {
	h, sb := materialized(t, "read_write")
	for i := 0; i <= memsync.MaxMemoriesPerStore; i++ {
		sb.files[fmt.Sprintf("%s/flood/%d.md", memMount, i)] = "x"
	}
	sb.files[memMount+"/notes.md"] = "changed too"
	h.step(t)
	if _, ok := h.memoryContent(t, memStoreID, "/flood/0.md"); ok {
		t.Error("a flooded listing was pushed from")
	}
	if got, _ := h.memoryContent(t, memStoreID, "/notes.md"); got != "hello" {
		t.Errorf("/notes.md = %q; the flooded store was not skipped whole", got)
	}
	if b := baselineOf(t, sb, memStoreID); b.Synced["/notes.md"] != sha256hex([]byte("hello")) {
		t.Errorf("the baseline moved under a skipped store: %+v", b.Synced)
	}
}

// TestMemoryRefreshBeforeTheTools: a mount the sandbox already holds is
// reconciled before the run's tools read it, so a change another session or
// the API made reaches this session at its next run — the read tool sees it
// — not at the run after.
func TestMemoryRefreshBeforeTheTools(t *testing.T) {
	// A directory whose marker was altered is held too: pull-only, but not
	// a run stale — the docs promise every held mount a current view.
	for _, alter := range []bool{false, true} {
		t.Run(map[bool]string{false: "trusted marker", true: "altered marker"}[alter], func(t *testing.T) {
			h, sb := materialized(t, "read_write")
			if alter {
				sb.files[memMount+"/.anthropic-memory-store"] = "version 1\nsomeone else"
			}
			if _, err := h.pool.Exec(context.Background(),
				`UPDATE memories SET content = 'remote v2', content_sha256 = $2 WHERE memory_store_id = $1 AND path = '/notes.md'`,
				memStoreID, sha256hex([]byte("remote v2"))); err != nil {
				t.Fatal(err)
			}
			h.suspend(t, readUse(memMount+"/notes.md"))
			if _, err := h.exec.step(context.Background()); err != nil {
				t.Fatalf("step: %v", err)
			}
			results := h.toolResults(t)
			if last := results[len(results)-1]; last.IsError || !strings.Contains(resultText(last), "remote v2") {
				t.Errorf("the read answered %+v; want the store's change, landed before the tools", last)
			}
			if sb.files[memMount+"/notes.md"] != "remote v2" {
				t.Errorf("/notes.md = %q", sb.files[memMount+"/notes.md"])
			}
		})
	}
}

// TestMemorySyncReplacesADirectoryWithAFile: the agent deletes `/a/b.md` and
// writes a file at `/a` in one run — a transition the store's occupancy rule
// allows once the descendant is gone. Deletions settle first, so the create
// finds the path free; the file is the store's `/a` and the agent's copy
// stays.
func TestMemorySyncReplacesADirectoryWithAFile(t *testing.T) {
	h, sb := materialized(t, "read_write")
	delete(sb.files, memMount+"/a/b.md")
	sb.files[memMount+"/a"] = "flat now"
	h.step(t)
	if got, _ := h.memoryContent(t, memStoreID, "/a"); got != "flat now" {
		t.Errorf("the store's /a = %q; the create was judged before the deletion settled", got)
	}
	if _, ok := h.memoryContent(t, memStoreID, "/a/b.md"); ok {
		t.Error("/a/b.md survived its local deletion")
	}
	if sb.files[memMount+"/a"] != "flat now" {
		t.Errorf("the agent's /a = %q after the sync", sb.files[memMount+"/a"])
	}
	if got := h.versionsOf(t, memStoreID, "/a/b.md"); !slices.Equal(got, []string{"created/none", "deleted/session_actor"}) {
		t.Errorf("versions of /a/b.md = %v", got)
	}
	// One settlement wrote both versions, and each is stamped when it was
	// written, not when the settlement began (#552), where now() would tie
	// them. Distinct, not ordered: the database clock can step backwards
	// (#411), and #525 was a test that asserted an order the schema does
	// not guarantee.
	var deleted, created time.Time
	if err := h.pool.QueryRow(context.Background(),
		`SELECT max(created_at) FILTER (WHERE path = '/a/b.md' AND operation = 'deleted'),
		        max(created_at) FILTER (WHERE path = '/a' AND operation = 'created')
		   FROM memory_versions WHERE memory_store_id = $1`, memStoreID).Scan(&deleted, &created); err != nil {
		t.Fatal(err)
	}
	if deleted.Equal(created) {
		t.Errorf("the settlement's deletion and create are both stamped %v", created)
	}
}

// TestMemorySyncStampsEachMemoryAsItWritesIt: one settlement stamps each
// memory when it writes it, not when the settlement began (#975), as it
// stamps their versions (#552). A settlement that waits on the store lock
// stamps its creates and its update after the writer it waited on commits.
// now(), frozen at the settlement's BEGIN, would stamp all three at least hold
// earlier, and would tie the creates, leaving the list's id tiebreak, which is
// random, to order them. The bound gives back half of hold, for the reason
// internal/api's TestMemoryVersionIsStampedAfterTheLockWait argues. A create's
// two stamps are one reading, so they are equal, and each memory is stamped
// no later than its head version. The creates are distinct, not ordered, for
// TestMemorySyncReplacesADirectoryWithAFile's reason.
func TestMemorySyncStampsEachMemoryAsItWritesIt(t *testing.T) {
	const hold = 200 * time.Millisecond
	h, sb := materialized(t, "read_write")
	sb.files[memMount+"/new.md"] = "fresh"
	sb.files[memMount+"/other.md"] = "also fresh"
	sb.files[memMount+"/notes.md"] = "hello v2"
	h.suspend(t, writeUse("out.txt", "x"))

	ctx := workspace.WithID(context.Background(), workspace.Default)
	holder, err := h.pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin the lock holder: %v", err)
	}
	defer func() { _ = holder.Rollback(ctx) }()
	var pid int
	if err := holder.QueryRow(ctx,
		`SELECT pg_backend_pid() FROM memory_stores WHERE id = $1 FOR UPDATE`, memStoreID).Scan(&pid); err != nil {
		t.Fatalf("take the store lock: %v", err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := h.exec.step(ctx)
		done <- err
	}()
	// The settlement is the run's one statement that waits on the store row,
	// so a backend that pid blocks is it.
	deadline := time.Now().Add(15 * time.Second)
	for blocked := false; !blocked; {
		if time.Now().After(deadline) {
			t.Fatal("the settlement never waited on the store lock")
		}
		select {
		case err := <-done:
			t.Fatalf("the run ended before it waited on the store lock (err %v)", err)
		default:
		}
		if err := h.pool.QueryRow(ctx,
			`SELECT EXISTS (SELECT 1 FROM pg_stat_activity
			   WHERE wait_event_type = 'Lock' AND $1::int = ANY(pg_blocking_pids(pid)))`, pid).Scan(&blocked); err != nil {
			t.Fatalf("read pg_stat_activity: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(hold)
	var released time.Time
	if err := holder.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&released); err != nil {
		t.Fatalf("read the clock: %v", err)
	}
	if err := holder.Commit(ctx); err != nil {
		t.Fatalf("release the store lock: %v", err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("step: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the run did not end within 30s of the release")
	}

	rows, err := h.pool.Query(context.Background(),
		`SELECT m.path, m.created_at, m.updated_at, v.created_at
		   FROM memories m JOIN memory_versions v ON v.id = m.memory_version_id
		  WHERE m.memory_store_id = $1 AND m.path = ANY($2)`,
		memStoreID, []string{"/new.md", "/other.md", "/notes.md"})
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	created, updated := map[string]time.Time{}, map[string]time.Time{}
	for rows.Next() {
		var p string
		var c, u, v time.Time
		if err := rows.Scan(&p, &c, &u, &v); err != nil {
			t.Fatal(err)
		}
		created[p], updated[p] = c, u
		// The memory row goes in before its version, as the API writes them
		// (TestMemoryVersionIsStampedAfterTheLockWait argues the margin).
		if u.After(v) {
			t.Errorf("%s: updated_at %v is after its version's created_at %v", p, u, v)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(created) != 3 {
		t.Fatalf("the settlement left %d of its 3 memories: %v", len(created), created)
	}
	for p, u := range updated {
		if !u.After(released.Add(-hold / 2)) {
			t.Errorf("%s: updated_at %v is before the lock the settlement waited on was released at %v", p, u, released)
		}
	}
	for _, p := range []string{"/new.md", "/other.md"} {
		if !created[p].Equal(updated[p]) {
			t.Errorf("%s: created_at %v and updated_at %v differ", p, created[p], updated[p])
		}
	}
	if created["/new.md"].Equal(created["/other.md"]) {
		t.Errorf("the settlement's two creates are both stamped %v", created["/new.md"])
	}
}

// TestMemorySyncStoreWinsAPrefixConflict: a memory created in the store at
// an ancestor or a descendant of a file the agent created cannot share the
// filesystem with it, and left in place the file would block the memory's
// pull at every later run. The store wins: the file goes, the memory lands.
func TestMemorySyncStoreWinsAPrefixConflict(t *testing.T) {
	h, sb := materialized(t, "read_write")
	h.seedMemory(t, memStoreID, "/e", "the store's e")        // local /e/f.md is under it
	h.seedMemory(t, memStoreID, "/c/d.md", "the store's c/d") // local /c is above it
	sb.files[memMount+"/e/f.md"] = "the agent's e/f.md"
	sb.files[memMount+"/c"] = "the agent's c"
	h.step(t)
	for _, gone := range []string{"/e/f.md", "/c"} {
		if _, ok := sb.files[memMount+gone]; ok {
			t.Errorf("%s survived the conflict with the store's memory", gone)
		}
		if _, ok := h.memoryContent(t, memStoreID, gone); ok {
			t.Errorf("%s reached the store", gone)
		}
	}
	if sb.files[memMount+"/e"] != "the store's e" || sb.files[memMount+"/c/d.md"] != "the store's c/d" {
		t.Errorf("the store's memories did not land: %v", sb.files)
	}
	b := baselineOf(t, sb, memStoreID)
	if b.Synced["/e"] != sha256hex([]byte("the store's e")) || b.Synced["/c/d.md"] != sha256hex([]byte("the store's c/d")) || len(b.Refused) != 0 {
		t.Errorf("baseline = %+v", b)
	}
}

func TestMemorySyncLastSlot(t *testing.T) {
	first, second := &fakeSandbox{}, &fakeSandbox{}
	h := newHarness(t, first)
	t.Cleanup(func() { second.unscripted.Report(t) })
	h.seedMemoryStore(t, memStoreID, "Shared")
	h.seedEmptyMemories(t, memsync.MaxMemoriesPerStore-1)
	writers := []struct {
		run  *harness
		sb   *fakeSandbox
		path string
	}{
		{h, first, "/first.md"},
		{otherSession(t, h), second, "/second.md"},
	}
	for _, w := range writers {
		w.run.refMemory(t, memStoreID, memMount, "read_write")
		if err := h.exec.syncMemoryStandalone(t.Context(), h.pool, w.sb, w.run.sid); err != nil {
			t.Fatal(err)
		}
		w.sb.files[memMount+w.path] = "pending"
	}

	// Both sessions have seen one free slot. Block inserts so a missing
	// store lock lets both settlements count that slot before either writes.
	var group sync.WaitGroup
	defer group.Wait()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	tx, err := h.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `LOCK TABLE memories IN SHARE MODE`); err != nil {
		t.Fatal(err)
	}
	for _, w := range writers {
		group.Go(func() {
			if err := h.exec.syncMemoryStandalone(ctx, h.pool, w.sb, w.run.sid); err != nil {
				t.Errorf("sync %s: %v", w.path, err)
			}
		})
	}
	waitFor(t, func() bool {
		var waiting int
		if err := h.pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		return waiting == len(writers)
	})
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	group.Wait()

	var saved int
	for _, w := range writers {
		content, exists := h.memoryContent(t, memStoreID, w.path)
		_, synced := baselineOf(t, w.sb, memStoreID).Synced[w.path]
		if synced != exists || w.sb.files[memMount+w.path] != "pending" {
			t.Errorf("%s: stored=%t synced=%t local=%q", w.path, exists, synced, w.sb.files[memMount+w.path])
		}
		var want []string
		if exists {
			saved++
			want = []string{"created/session_actor"}
			if content != "pending" {
				t.Errorf("%s: stored %q", w.path, content)
			}
		}
		if got := w.run.versionsOf(t, memStoreID, w.path); !slices.Equal(got, want) {
			t.Errorf("%s: versions %v, want %v", w.path, got, want)
		}
	}
	if saved != 1 {
		t.Fatalf("%d new memories saved for one free slot", saved)
	}
}

// TestMemorySyncCapRefusesTheCreate: the 2,001st memory is the API's own
// refusal, so the sync's create push holds it too — but the store's fullness
// is not remembered against the file, and a deletion in the same settlement
// makes the room the create then takes.
func TestMemorySyncCapRefusesTheCreate(t *testing.T) {
	sb := &fakeSandbox{}
	h := newHarness(t, sb)
	h.seedMemoryStore(t, memStoreID, "Full")
	h.seedEmptyMemories(t, memsync.MaxMemoriesPerStore)
	h.refMemory(t, memStoreID, memMount, "read_write")
	h.step(t)
	if !slices.Contains(sb.bulkSizes, 2*memsync.MaxMemoriesPerStore+1) {
		t.Fatalf("batches = %v, want the full store, receipts and baseline in one", sb.bulkSizes)
	}
	sb.files[memMount+"/one-more.md"] = "over the cap"
	h.step(t)
	if _, ok := h.memoryContent(t, memStoreID, "/one-more.md"); ok {
		t.Error("the 2,001st memory was created by the sync")
	}
	if b := baselineOf(t, sb, memStoreID); len(b.Refused) != 0 {
		t.Errorf("the store's fullness was remembered against the file: %+v", b.Refused)
	}
	// Two local deletions make room for two creates in the same settlement,
	// whichever way the paths sort: deletions settle first.
	delete(sb.files, memMount+"/m/1")
	delete(sb.files, memMount+"/m/2")
	sb.files[memMount+"/a-first.md"] = "sorts before the deletions"
	h.step(t)
	for path, want := range map[string]string{"/one-more.md": "over the cap", "/a-first.md": "sorts before the deletions"} {
		if got, _ := h.memoryContent(t, memStoreID, path); got != want {
			t.Errorf("%s in the store = %q; the room a deletion made was not used", path, got)
		}
	}
	for _, gone := range []string{"/m/1", "/m/2"} {
		if _, ok := h.memoryContent(t, memStoreID, gone); ok {
			t.Errorf("%s survived its local deletion", gone)
		}
	}
}

// TestMemorySyncSkipsAnUnreliableListing: a listing that overflows the exec
// output cap, or one that failed — a directory find could not enter, which
// the command's pipefail turns into its exit — skips the store: nothing
// pushed, nothing pulled, nothing deleted, the baseline untouched, because a
// partial listing reads as deletions.
func TestMemorySyncSkipsAnUnreliableListing(t *testing.T) {
	for name, arm := range map[string]func(*fakeSandbox){
		"truncated": func(sb *fakeSandbox) { sb.listTruncated = true },
		"failed":    func(sb *fakeSandbox) { sb.listExit = 1 },
		// A listing whose output never carried its frame (sandbox.Frame).
		"unframed": func(sb *fakeSandbox) { sb.unframed = true },
	} {
		t.Run(name, func(t *testing.T) {
			h, sb := materialized(t, "read_write")
			before := sb.files[baselinePath(memStoreID)]
			arm(sb)
			sb.files[memMount+"/new.md"] = "fresh"
			delete(sb.files, memMount+"/a/b.md")
			h.step(t)
			if _, ok := h.memoryContent(t, memStoreID, "/new.md"); ok {
				t.Error("a store with an unreliable listing was pushed to")
			}
			if _, ok := h.memoryContent(t, memStoreID, "/a/b.md"); !ok {
				t.Error("a store with an unreliable listing had a memory deleted")
			}
			if sb.files[baselinePath(memStoreID)] != before {
				t.Error("the baseline was rewritten for a skipped store")
			}
		})
	}
}

// TestAStoreWhoseListingLostItsFrameLandsNextRun: a materialization whose
// listing did not answer (sandbox.Frame) knows nothing of the directory, so it
// lands nothing and holds nothing, and the run's syncs leave the store alone
// — a pull-only sync into a directory with no marker yet would fill it with
// files nothing vouches for, untrusted for the sandbox's life. The next run's
// listing answers, and the store lands, trusted: an edit the agent makes is
// pushed.
func TestAStoreWhoseListingLostItsFrameLandsNextRun(t *testing.T) {
	sb := &fakeSandbox{unframedNext: 1}
	h := newHarness(t, sb)
	h.seedMemoryStore(t, memStoreID, "Notes")
	h.seedMemory(t, memStoreID, "/notes.md", "hello")
	h.refMemory(t, memStoreID, memMount, "read_write")
	h.step(t)
	if results := h.toolResults(t); len(results) != 1 || !results[0].IsError || !strings.Contains(resultText(results[0]), "did not run") {
		t.Fatalf("unconfirmed mount exposed to tools: %+v", results)
	}
	for _, p := range []string{memMount + "/.anthropic-memory-store", memMount + "/notes.md", baselinePath(memStoreID)} {
		if _, ok := sb.files[p]; ok {
			t.Errorf("%s was written in the run whose listing did not answer", p)
		}
	}
	h.step(t)
	if got := sb.files[memMount+"/"+memsync.MarkerName]; got != string(memsync.MarkerBytes(memStoreID)) {
		t.Fatalf("marker = %q after the next run, want the store landed", got)
	}
	if got := sb.files[memMount+"/notes.md"]; got != "hello" {
		t.Errorf("notes.md = %q, want hello", got)
	}
	sb.files[memMount+"/edit.md"] = "the agent's"
	h.step(t)
	if got, ok := h.memoryContent(t, memStoreID, "/edit.md"); !ok || got != "the agent's" {
		t.Errorf("an edit in the landed store = %q, %v; want it pushed, the directory trusted", got, ok)
	}
}

// TestAnUnmarkedEmptyStoreIsLandedByTheRunsSync (#867): a materialization
// that failed leaves its store in the run's syncs, and a sync that finds the
// directory still empty with no marker lands it, the marker with the pulls,
// rather than filling it pull-only with files no marker vouches for, which
// would hold the store untrusted and pull-only for the sandbox's life. Here the
// marker's own write fails, so the materialization leaves no marker; the next
// run's edit is pushed.
func TestAnUnmarkedEmptyStoreIsLandedByTheRunsSync(t *testing.T) {
	sb := &fakeSandbox{bulkFailOn: "/" + memsync.MarkerName}
	h := newHarness(t, sb)
	h.seedMemoryStore(t, memStoreID, "Notes")
	h.seedMemory(t, memStoreID, "/notes.md", "hello")
	h.refMemory(t, memStoreID, memMount, "read_write")
	h.step(t)
	if got := sb.files[memMount+"/"+memsync.MarkerName]; got != string(memsync.MarkerBytes(memStoreID)) {
		t.Fatalf("marker = %q after the run's sync, want the store landed with it", got)
	}
	if got := sb.files[memMount+"/notes.md"]; got != "hello" {
		t.Errorf("notes.md = %q, want hello", got)
	}
	sb.files[memMount+"/edit.md"] = "the agent's"
	h.step(t)
	if got, ok := h.memoryContent(t, memStoreID, "/edit.md"); !ok || got != "the agent's" {
		t.Errorf("an edit in the landed store = %q, %v; want it pushed, the directory trusted", got, ok)
	}
}

// TestAnAgentWriteIntoAFailedLandingIsPushed (#867): materialization claims
// a fresh directory with its marker before anything that can fail, so a
// landing that fails after the claim still leaves a directory the platform
// vouches for. A file the agent writes there in the same run is pushed by the
// run's sync, and the store's memories are pulled beside it.
func TestAnAgentWriteIntoAFailedLandingIsPushed(t *testing.T) {
	sb := &fakeSandbox{bulkFailOn: "/notes.md"}
	h := newHarness(t, sb)
	h.seedMemoryStore(t, memStoreID, "Notes")
	h.seedMemory(t, memStoreID, "/notes.md", "hello")
	h.refMemory(t, memStoreID, memMount, "read_write")
	h.suspend(t, writeUse(memMount+"/mine.md", "the agent's"))
	if _, err := h.exec.step(context.Background()); err != nil {
		t.Fatalf("step: %v", err)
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
// The mount is gone but its baseline stayed; the next landing fails after the
// claim, and the run's sync deletes nothing: it pulls the store back, and
// pushes what the agent wrote meanwhile.
func TestAClaimNeverMeetsAnEarlierBaseline(t *testing.T) {
	for name, paths := range map[string][]string{
		"one-file store":                     {"/notes.md"},
		"larger store with an agent's write": {"/a.md", "/b.md", "/notes.md"},
	} {
		t.Run(name, func(t *testing.T) {
			sb := &fakeSandbox{}
			h := newHarness(t, sb)
			h.seedMemoryStore(t, memStoreID, "Notes")
			for _, p := range paths {
				h.seedMemory(t, memStoreID, p, "body of "+p)
			}
			h.refMemory(t, memStoreID, memMount, "read_write")
			h.step(t)
			if len(baselineOf(t, sb, memStoreID).Synced) != len(paths) {
				t.Fatalf("test bug: the first landing's baseline = %+v", baselineOf(t, sb, memStoreID))
			}
			for p := range sb.files {
				if strings.HasPrefix(p, memMount+"/") {
					delete(sb.files, p)
				}
			}
			sb.bulkFailOn = "/notes.md"
			use := writeUse("out.txt", "x")
			if len(paths) > 1 {
				use = writeUse(memMount+"/mine.md", "the agent's")
			}
			h.suspend(t, use)
			if _, err := h.exec.step(context.Background()); err != nil {
				t.Fatalf("step: %v", err)
			}
			for _, p := range paths {
				if _, ok := h.memoryContent(t, memStoreID, p); !ok {
					t.Errorf("%s was deleted from the store", p)
				}
				if got := sb.files[memMount+p]; got != "body of "+p {
					t.Errorf("%s = %q in the directory, want it pulled back", p, got)
				}
			}
			var deleted int
			if err := h.pool.QueryRow(context.Background(),
				`SELECT count(*) FROM memory_versions WHERE memory_store_id = $1 AND operation = 'deleted'`, memStoreID).Scan(&deleted); err != nil {
				t.Fatal(err)
			}
			if deleted != 0 {
				t.Errorf("%d deleted versions; a sync after a failed landing deleted from the store", deleted)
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
	const altered = "version 1\nmemstore_00000000000000000000000001"
	for name, arm := range map[string]func(*fakeSandbox){
		"altered marker":    func(sb *fakeSandbox) { sb.files[memMount+"/"+memsync.MarkerName] = altered },
		"unreadable marker": func(sb *fakeSandbox) { sb.readErrOn = "/" + memsync.MarkerName },
	} {
		t.Run(name, func(t *testing.T) {
			sb := &fakeSandbox{files: map[string]string{}}
			h := newHarness(t, sb)
			h.seedMemoryStore(t, memStoreID, "Notes")
			h.seedMemory(t, memStoreID, "/notes.md", "hello")
			arm(sb)
			marker, hadMarker := sb.files[memMount+"/"+memsync.MarkerName]
			refs := []memoryRef{{Type: "memory_store", MemoryStoreID: memStoreID, Access: "read_write", MountPath: memMount}}
			sync := func() {
				t.Helper()
				if err := h.exec.syncMemoryNow(workspace.WithID(context.Background(), workspace.Default), h.pool, sb, h.sid, refs, func() {}); err != nil {
					t.Fatalf("sync: %v", err)
				}
			}
			sync()
			if got := sb.files[memMount+"/notes.md"]; got != "hello" {
				t.Errorf("notes.md = %q; want it pulled, pull-only", got)
			}
			if got, ok := sb.files[memMount+"/"+memsync.MarkerName]; got != marker || ok != hadMarker {
				t.Errorf("marker = %q (present %v), want it as it was: %q (present %v)", got, ok, marker, hadMarker)
			}
			sb.files[memMount+"/mine.md"] = "the agent's"
			sync()
			if _, ok := h.memoryContent(t, memStoreID, "/mine.md"); ok {
				t.Error("a file was pushed from a directory whose marker does not vouch for it")
			}
		})
	}
}

// TestReaperLandsAStoreItFindsUnlanded (#867): the reaper's sync of a store
// whose directory never landed lands it, marker and all, so a reap that then
// aborts leaves a sandbox whose store is trusted rather than filled with files
// no marker vouches for.
func TestReaperLandsAStoreItFindsUnlanded(t *testing.T) {
	sb := &fakeSandbox{}
	h := newHarness(t, sb)
	h.seedMemoryStore(t, memStoreID, "Notes")
	h.seedMemory(t, memStoreID, "/notes.md", "hello")
	h.refMemory(t, memStoreID, memMount, "read_write")
	setStatus(t, h, "terminated")
	h.prov.owned = []domain.ID{h.sid}
	h.prov.markRunning(h.sid)
	if err := h.exec.reapPass(context.Background()); err != nil {
		t.Fatalf("reap pass: %v", err)
	}
	if got := sb.files[memMount+"/notes.md"]; got != "hello" {
		t.Fatalf("notes.md = %q; the reaper did not sync the store", got)
	}
	if got := sb.files[memMount+"/"+memsync.MarkerName]; got != string(memsync.MarkerBytes(memStoreID)) {
		t.Errorf("marker = %q; the reaper filled a directory no marker vouches for", got)
	}
}

// TestMemoryStoreMissingOrUntrusted: a store whose row is gone materializes
// nothing (the brain's block hedges it); a directory that holds files but no
// marker is left as found and never pushed from; a store deleted after the
// attachment leaves the directory alone.
func TestMemoryStoreMissingOrUntrusted(t *testing.T) {
	t.Run("missing store", func(t *testing.T) {
		sb := &fakeSandbox{}
		h := newHarness(t, sb)
		h.refMemory(t, memStoreID, memMount, "read_write")
		h.step(t)
		if _, ok := sb.files[memMount+"/.anthropic-memory-store"]; ok {
			t.Error("a marker was written for a store that does not exist")
		}
	})
	t.Run("files without a marker", func(t *testing.T) {
		sb := &fakeSandbox{files: map[string]string{memMount + "/loose.md": "already here"}}
		h := newHarness(t, sb)
		h.seedMemoryStore(t, memStoreID, "Notes")
		h.seedMemory(t, memStoreID, "/notes.md", "hello")
		h.refMemory(t, memStoreID, memMount, "read_write")
		h.step(t)
		// Not re-materialized: no marker is stamped over a directory nothing
		// vouches for. The run-end sync still pulls into it (decision 12:
		// "pulled from and never pushed to"), and its own file stays local.
		if _, ok := sb.files[memMount+"/.anthropic-memory-store"]; ok {
			t.Error("a marker was stamped over a directory with files and no marker")
		}
		if got := sb.files[memMount+"/notes.md"]; got != "hello" {
			t.Errorf("/notes.md = %q; the untrusted directory was not pulled into", got)
		}
		if _, ok := h.memoryContent(t, memStoreID, "/loose.md"); ok {
			t.Error("a file from an untrusted directory was pushed")
		}
		if sb.files[memMount+"/loose.md"] != "already here" {
			t.Error("the untrusted directory's own file was changed")
		}
	})
	for name, sb := range map[string]*fakeSandbox{
		"listing failed": {listExit: 123},
		// An empty directory's listing whose output never carried its frame
		// (sandbox.Frame) says nothing of the directory either.
		"listing unframed": {unframed: true},
	} {
		t.Run(name, func(t *testing.T) {
			// A listing that fails vouches for nothing: the directory is
			// neither overwritten with the store nor synced from.
			logged := captureLogs(t)
			h := newHarness(t, sb)
			h.seedMemoryStore(t, memStoreID, "Notes")
			h.seedMemory(t, memStoreID, "/notes.md", "hello")
			h.refMemory(t, memStoreID, memMount, "read_write")
			h.step(t)
			for _, p := range []string{memMount + "/.anthropic-memory-store", memMount + "/notes.md", baselinePath(memStoreID)} {
				if _, ok := sb.files[p]; ok {
					t.Errorf("%s was written over a directory whose listing did not answer", p)
				}
			}
			// An unframed listing says so, and not that the directory holds
			// files, which nothing showed.
			if sb.unframed {
				var said, misread bool
				for _, r := range logged() {
					said = said || strings.Contains(r.message, "listing did not answer")
					misread = misread || strings.Contains(r.message, "holds files but no trusted marker")
				}
				if !said || misread {
					t.Errorf("logged %+v; want the listing's own reason, and not the untrusted directory's", logged())
				}
			}
		})
	}
	t.Run("store deleted after attach", func(t *testing.T) {
		h, sb := materialized(t, "read_write")
		if _, err := h.pool.Exec(context.Background(), `DELETE FROM memory_stores WHERE id = $1`, memStoreID); err != nil {
			t.Fatal(err)
		}
		sb.files[memMount+"/notes.md"] = "edited after the delete"
		h.step(t)
		if sb.files[memMount+"/notes.md"] != "edited after the delete" {
			t.Error("the directory of a deleted store was changed")
		}
	})
}

// TestMemorySyncSkipsAFaultedRun: a run that ended in a backend fault does
// not sync — the sandbox is not one to wait on, and the next run does.
func TestMemorySyncSkipsAFaultedRun(t *testing.T) {
	h, sb := materialized(t, "read_write")
	// Complete the turn queued by the initial materialization.
	turn, err := h.queue.Claim(t.Context(), queue.ModelTurn, time.Minute)
	if err != nil || turn == nil {
		t.Fatalf("claim first turn: %v, %v", turn, err)
	}
	if err := h.queue.Complete(t.Context(), h.pool, turn); err != nil {
		t.Fatal(err)
	}
	// The change lands mid-run: planted before the run, the sync an existing
	// mount opens with would push it before the fault.
	sb.failPath = "faulty.txt"
	sb.faultPlants = map[string]string{memMount + "/new.md": "fresh"}
	uses := h.suspend(t, writeUse("faulty.txt", "x"))
	if _, err := h.exec.step(context.Background()); err != nil {
		t.Fatalf("step: %v", err)
	}
	h.checkUnknown(t, "", uses[0].ID)
	if _, ok := h.memoryContent(t, memStoreID, "/new.md"); ok {
		t.Error("a faulted run synced")
	}
	// A later healthy sync recovers the file without repeating the write.
	sb.failPath = ""
	if err := h.exec.syncMemoryStandalone(t.Context(), h.pool, sb, h.sid); err != nil {
		t.Fatal(err)
	}
	if _, ok := h.memoryContent(t, memStoreID, "/new.md"); !ok {
		t.Error("the next healthy run did not sync")
	}
}

// TestReaperSyncsBeforeReaping: the idle reaper's twin of the run-end sync —
// what is in the directory reaches the store before the sandbox goes, through
// Attach rather than a provision.
func TestReaperSyncsBeforeReaping(t *testing.T) {
	h, sb := materialized(t, "read_write")
	sb.files[memMount+"/late.md"] = "written after the last run"
	setStatus(t, h, "terminated")
	h.prov.owned = []domain.ID{h.sid}
	if err := h.exec.reapPass(context.Background()); err != nil {
		t.Fatalf("reap pass: %v", err)
	}
	if !slices.Contains(h.prov.reapedSnapshot(), h.sid) {
		t.Error("the sandbox was not reaped")
	}
	if got, _ := h.memoryContent(t, memStoreID, "/late.md"); got != "written after the last run" {
		t.Errorf("the store's /late.md = %q; the reaper did not sync", got)
	}
	if got := h.versionsOf(t, memStoreID, "/late.md"); !slices.Equal(got, []string{"created/session_actor"}) {
		t.Errorf("versions = %v", got)
	}
}

// TestMemoryShadowingTheMarkerIsSkipped: the store may hold a memory at
// `/.anthropic-memory-store` — the reference accepts one (#669) — or under
// it, and neither ever lands in the mount: one at the path would be written
// over the marker, and one under it needs a directory where the marker file
// is, which fails every batch it rides in. Whether the store holds it when it
// lands or gains it later, the marker keeps its bytes, the baseline never
// names the path, the store's other changes still land, the store stays
// writable, and the memory itself is left alone in the store — never pulled
// and never read as a local deletion. It is still a memory of the store's, so
// it counts toward the cap.
func TestMemoryShadowingTheMarkerIsSkipped(t *testing.T) {
	const markerMemory = "/.anthropic-memory-store"
	for name, shadow := range map[string]string{
		"at the marker's path":    markerMemory,
		"under the marker's path": markerMemory + "/x.md",
	} {
		check := func(t *testing.T, h *harness, sb *fakeSandbox) {
			t.Helper()
			if got := sb.files[memMount+"/"+memsync.MarkerName]; got != string(memsync.MarkerBytes(memStoreID)) {
				t.Errorf("marker = %q; a memory was written over it", got)
			}
			if _, ok := baselineOf(t, sb, memStoreID).Synced[shadow]; ok {
				t.Errorf("the baseline names %s: %+v", shadow, baselineOf(t, sb, memStoreID))
			}
			if _, err := h.pool.Exec(context.Background(),
				`UPDATE memories SET content = 'remote v2', content_sha256 = $2 WHERE memory_store_id = $1 AND path = '/notes.md'`,
				memStoreID, sha256hex([]byte("remote v2"))); err != nil {
				t.Fatal(err)
			}
			sb.files[memMount+"/new.md"] = "fresh"
			h.step(t)
			if got := sb.files[memMount+"/notes.md"]; got != "remote v2" {
				t.Errorf("/notes.md = %q; the store's other changes did not land", got)
			}
			if got, _ := h.memoryContent(t, memStoreID, "/new.md"); got != "fresh" {
				t.Errorf("/new.md in the store = %q; the store went pull-only", got)
			}
			h.step(t)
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
			h.seedMemory(t, memStoreID, "/notes.md", "hello")
			h.seedMemory(t, memStoreID, shadow, "m")
			h.refMemory(t, memStoreID, memMount, "read_write")
			h.step(t)
			if got := sb.files[memMount+"/notes.md"]; got != "hello" {
				t.Errorf("/notes.md = %q", got)
			}
			check(t, h, sb)
		})
		t.Run(name+", created after the store landed", func(t *testing.T) {
			h, sb := materialized(t, "read_write")
			h.seedMemory(t, memStoreID, shadow, "m")
			h.step(t)
			check(t, h, sb)
		})
	}
	t.Run("counted toward the cap", func(t *testing.T) {
		sb := &fakeSandbox{}
		h := newHarness(t, sb)
		h.seedMemoryStore(t, memStoreID, "Full")
		h.seedEmptyMemories(t, memsync.MaxMemoriesPerStore-1)
		h.seedMemory(t, memStoreID, markerMemory, "m")
		h.refMemory(t, memStoreID, memMount, "read_write")
		h.step(t)
		sb.files[memMount+"/one-more.md"] = "over the cap"
		h.step(t)
		if _, ok := h.memoryContent(t, memStoreID, "/one-more.md"); ok {
			t.Error("the 2,001st memory was created by the sync; the one at the marker's path went uncounted")
		}
	})
}

// TestMemoryDeletionTheStartupEndedKeepsTheBaseline: a store's deletion whose
// shell the image's startup ended before it began, with status 0, leaves the
// file and the baseline that names it, and the next sync removes the file.
// Read as the removal's own, that 0 wrote a baseline without the file still on
// disk, and the next sync pushed it back to the store (#942).
func TestMemoryDeletionTheStartupEndedKeepsTheBaseline(t *testing.T) {
	h, sb := materialized(t, "read_write")
	if _, err := h.pool.Exec(context.Background(),
		`DELETE FROM memories WHERE memory_store_id = $1 AND path = '/a/b.md'`, memStoreID); err != nil {
		t.Fatal(err)
	}
	sb.startupEnds = map[string]int{"; rm -f -- ": 0}
	h.step(t)
	if _, ok := sb.files[memMount+"/a/b.md"]; !ok {
		t.Fatal("/a/b.md gone, though the startup ended its removal")
	}
	if _, ok := baselineOf(t, sb, memStoreID).Synced["/a/b.md"]; !ok {
		t.Error("the baseline no longer names /a/b.md, still on disk")
	}

	sb.startupEnds = nil
	h.step(t)
	if _, ok := sb.files[memMount+"/a/b.md"]; ok {
		t.Error("/a/b.md still on disk after a sync the startup let run")
	}
	if _, ok := h.memoryContent(t, memStoreID, "/a/b.md"); ok {
		t.Error("/a/b.md pushed back to the store it was deleted from")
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
	refs := []memoryRef{{Type: "memory_store", MemoryStoreID: memStoreID, Access: "read_write", MountPath: memMount}}
	if err := h.exec.syncMemoryNow(workspace.WithID(context.Background(), workspace.Default), h.pool, sb, h.sid, refs, func() {}); err != nil {
		t.Fatalf("sync: %v", err)
	}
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
	h, sb := materialized(t, "read_write")
	before, ok := sb.files[baselinePath(memStoreID)]
	if !ok {
		t.Fatal("the store landed no baseline")
	}
	for p := range sb.files {
		if strings.HasPrefix(p, memMount+"/") && p != memMount+"/"+memsync.MarkerName {
			delete(sb.files, p)
		}
	}
	sb.readStartupOn = "/" + memsync.MarkerName
	h.step(t)
	if _, ok := sb.files[memMount+"/notes.md"]; ok {
		t.Error("notes.md pulled back into a directory whose marker read did not answer")
	}
	if got := sb.files[baselinePath(memStoreID)]; got != before {
		t.Errorf("baseline = %q, want it as it was: %q", got, before)
	}
}
