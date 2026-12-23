package executor

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/memsync"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/queue"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sandbox"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/workspace"
	"github.com/jackc/pgx/v5/pgxpool"
)

type refreshSandbox struct {
	*memoryWriteSandbox
	failures, attempts, reads int
	beforeApply               func()
	readFailure               string
	beforeRead                func(string)
	partial, baselineOnly     bool
}

func (s *refreshSandbox) failRefresh() bool {
	s.attempts++
	if s.beforeApply != nil {
		s.beforeApply()
		s.beforeApply = nil
	}
	return s.attempts <= s.failures
}
func (s *refreshSandbox) WriteFiles(ctx context.Context, writes []sandbox.FileWrite) error {
	for _, w := range writes {
		if s.baselineOnly && len(writes) == 1 && w.Path == baselinePath(memStoreID) && s.failRefresh() {
			return errors.New("baseline failed")
		}
		if w.Path == memMount+"/other.md" && string(w.Data) == "new" {
			if s.partial && s.attempts == 0 {
				if err := s.fakeSandbox.WriteFiles(ctx, []sandbox.FileWrite{w}); err != nil {
					return err
				}
			}
			if !s.failRefresh() {
				continue
			}
			return errors.New("pull failed")
		}
	}
	return s.fakeSandbox.WriteFiles(ctx, writes)
}
func (s *refreshSandbox) Exec(ctx context.Context, req sandbox.ExecRequest) (sandbox.ExecResult, error) {
	if strings.Contains(req.Command, "rm -f -- 'other.md'") && s.failRefresh() {
		return sandbox.ExecResult{}, errors.New("removal failed")
	}
	return s.fakeSandbox.Exec(ctx, req)
}
func (s *refreshSandbox) ReadFile(ctx context.Context, p string) ([]byte, error) {
	if s.beforeRead != nil {
		s.beforeRead(p)
	}
	if p == s.readFailure {
		return nil, &sandbox.StartupExitError{What: "refresh metadata"}
	}
	if p == memMount+"/other.md" {
		s.reads++
	}
	return s.fakeSandbox.ReadFile(ctx, p)
}

// The committed prefix stays visible during a second attempt to land
// remote changes. No remaining tool may observe the stale local file.
func TestMemoryRefreshBeforeTail(t *testing.T) {
	for _, tc := range []struct {
		name             string
		deleted, reclaim bool
		failures         int
		unreadable       string
	}{
		{"pull once", false, false, 1, ""}, {"remove once", true, false, 1, ""},
		{"pull twice", false, false, 2, ""}, {"remove twice", true, false, 2, ""},
		{"reclaimed and refreshed", false, true, 1, ""}, {"reclaimed and still stale", false, true, 3, ""},
		{"reclaimed without baseline", false, true, 1, baselinePath(memStoreID)},
		{"reclaimed without receipt", false, true, 1, baselinePath(memStoreID) + ".applied"},
		{"reclaimed without marker", false, true, 1, memMount + "/" + memsync.MarkerName},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sb := &refreshSandbox{memoryWriteSandbox: &memoryWriteSandbox{fakeSandbox: &fakeSandbox{}}, failures: tc.failures}
			h := newHarness(t, sb.fakeSandbox)
			h.prov.provisionHook = func(sandbox.Spec) (sandbox.Sandbox, error) { return sb, nil }
			h.seedMemoryStore(t, memStoreID, "Notes")
			h.refMemory(t, memStoreID, memMount, "read_write")
			id := h.seedMemory(t, memStoreID, "/other.md", "old")
			sb.afterWrite = func() {
				if tc.deleted {
					if _, err := h.pool.Exec(t.Context(), `DELETE FROM memories WHERE id=$1`, id); err != nil {
						t.Fatal(err)
					}
				} else if _, err := h.pool.Exec(t.Context(), `UPDATE memories SET content='new',content_sha256=$2 WHERE id=$1`, id, sha256hex([]byte("new"))); err != nil {
					t.Fatal(err)
				}
			}
			sb.beforeApply = func() {
				if got, _ := h.memoryContent(t, memStoreID, "/new.md"); got != "first" || len(h.toolResults(t)) != 1 {
					t.Fatal("missing committed prefix before pull")
				}
				if tc.reclaim {
					sb.readFailure = tc.unreadable
					tag, err := h.pool.Exec(t.Context(), `UPDATE work_items SET lease_expires_at=clock_timestamp()-interval '1 second' WHERE session_id=$1 AND kind='tool_exec' AND state='active'`, h.sid.String())
					if err != nil || tag.RowsAffected() != 1 {
						t.Fatalf("moving lease: %v %v", tag, err)
					}
				}
			}
			uses := h.suspend(t, writeUse(memMount+"/new.md", "first"), readUse(memMount+"/other.md"), writeUse("tail.txt", "done"))
			h.stepOnce(t)
			if tc.reclaim {
				if sb.reads != 0 || len(h.toolResults(t)) != 1 || sb.attempts != 1 || h.liveOf(t, queue.ToolExec) != 1 {
					t.Fatal("stale claimant ran the remainder")
				}
				h.stepOnce(t)
			}
			results := h.toolResults(t)
			if sb.writes != 1 || len(h.versionsOf(t, memStoreID, "/new.md")) != 1 || len(results) != 3 || results[0].IsError || results[0].ToolUseID != uses[0].ID.String() {
				t.Fatalf("writes=%d results=%+v", sb.writes, results)
			}
			wantAttempts := max(tc.failures, 2)
			if tc.unreadable != "" {
				wantAttempts = 1
			}
			if sb.attempts != wantAttempts || h.liveOf(t, queue.ToolExec) != 0 || h.liveOf(t, queue.ModelTurn) != 1 {
				t.Fatalf("apply attempts=%d results=%+v", sb.attempts, results)
			}
			if tc.failures >= 2 || tc.unreadable != "" {
				if sb.reads != 0 || sb.files["/workspace/tail.txt"] != "" {
					t.Fatal("ran the tail on stale memory")
				}
				for i := 1; i < len(results); i++ {
					if !results[i].IsError || results[i].ToolUseID != uses[i].ID.String() || !strings.Contains(resultText(results[i]), "did not run") {
						t.Fatalf("unanswered tail: %+v", results[i])
					}
				}
				return
			}
			want := "new"
			if tc.deleted {
				want = "no such file"
			}
			if sb.reads != 1 || results[1].IsError != tc.deleted || !strings.Contains(resultText(results[1]), want) || results[2].IsError || sb.files["/workspace/tail.txt"] != "done" {
				t.Fatalf("reads=%d, tail=%+v", sb.reads, results[1:])
			}
		})
	}
}

func addOtherMemoryMount(t *testing.T, h *harness) string {
	t.Helper()
	const other = "memstore_01ARZ3NDEKTSV4RRFFQ69G5FAY"
	h.seedMemoryStore(t, other, "Other")
	if _, err := h.pool.Exec(t.Context(), `UPDATE sessions SET resources=resources||jsonb_build_array(
        jsonb_build_object('type','memory_store','memory_store_id',$2::text,'mount_path','/mnt/memory/other','access','read_write'))
        WHERE id=$1`, h.sid.String(), other); err != nil {
		t.Fatal(err)
	}
	return other
}

func TestMemoryFileCheckpointsSkipUnrelatedMounts(t *testing.T) {
	sb := &memoryWriteSandbox{fakeSandbox: &fakeSandbox{}}
	h := newHarness(t, sb.fakeSandbox)
	h.prov.provisionHook = func(sandbox.Spec) (sandbox.Sandbox, error) { return sb, nil }
	h.seedMemoryStore(t, memStoreID, "Notes")
	h.refMemory(t, memStoreID, memMount, "read_write")
	addOtherMemoryMount(t, h)
	start := -1
	sb.afterWrite = func() {
		if start < 0 {
			start = len(sb.cmds)
		}
	}
	h.suspend(t, writeUse(memMount+"/new.md", "1"), writeUse(memMount+"/new.md", "2"), bash("command"), writeUse(memMount+"/new.md", "3"))
	h.stepOnce(t)
	if start < 0 || sb.writes != 3 || len(h.toolResults(t)) != 4 {
		t.Fatal("did not complete the whole batch")
	}
	scans := map[string]int{}
	for _, cmd := range sb.cmds[start:] {
		if mount, ok := hashTreeMount(cmd); ok {
			scans[mount]++
		}
	}
	// Only the shell and the final sync require the second store.
	if scans[memMount] != 4 || scans["/mnt/memory/other"] != 2 {
		t.Fatalf("tree scans by mount: %v", scans)
	}
}

// A failed batch may have written only a prefix. The next sync must
// follow a later deletion or revert of those bytes without re-publishing
// either the accepted tool write or part of the interrupted pull.
func TestMemoryRefreshRespectsNewerHeads(t *testing.T) {
	for _, tc := range []struct {
		name                                   string
		baselineOnly, partial, revert, reclaim bool
	}{
		{"confirmed write deleted", false, false, false, false},
		{"only baseline failed", true, false, false, false},
		{"partial pull deleted", false, true, false, false},
		{"partial pull reverted", false, true, true, false},
		{"reclaimed partial pull", false, true, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sb := &refreshSandbox{memoryWriteSandbox: &memoryWriteSandbox{fakeSandbox: &fakeSandbox{}}, failures: 1, partial: tc.partial, baselineOnly: tc.baselineOnly}
			h := newHarness(t, sb.fakeSandbox)
			h.prov.provisionHook = func(sandbox.Spec) (sandbox.Sandbox, error) { return sb, nil }
			h.seedMemoryStore(t, memStoreID, "Notes")
			h.refMemory(t, memStoreID, memMount, "read_write")
			other := h.seedMemory(t, memStoreID, "/other.md", "old")
			move := func(content string) {
				t.Helper()
				tag, err := h.pool.Exec(t.Context(), `UPDATE memories SET content=$2,content_sha256=$3 WHERE id=$1`, other, content, sha256hex([]byte(content)))
				if err != nil || tag.RowsAffected() != 1 {
					t.Fatalf("move head: %v %v", tag, err)
				}
			}
			if !tc.baselineOnly {
				sb.afterWrite = func() { move("new") }
			}
			path := "/new.md"
			if tc.partial {
				path = "/other.md"
			}
			sb.beforeApply = func() {
				if r := h.toolResults(t); len(r) != 1 || r[0].IsError {
					t.Fatalf("unconfirmed prefix: %+v", r)
				}
				if tc.revert {
					move("old")
				} else {
					tag, err := h.pool.Exec(t.Context(), `DELETE FROM memories WHERE memory_store_id=$1 AND path=$2`, memStoreID, path)
					if err != nil || tag.RowsAffected() != 1 {
						t.Fatalf("remove head: %v %v", tag, err)
					}
				}
				if tc.reclaim {
					tag, err := h.pool.Exec(t.Context(), `UPDATE work_items SET lease_expires_at=clock_timestamp()-interval '1 second' WHERE session_id=$1 AND kind='tool_exec' AND state='active'`, h.sid.String())
					if err != nil || tag.RowsAffected() != 1 {
						t.Fatalf("expire: %v %v", tag, err)
					}
				}
			}
			h.suspend(t, writeUse(memMount+"/new.md", "first"), readUse(memMount+path))
			h.stepOnce(t)
			if tc.reclaim {
				if len(h.toolResults(t)) != 1 {
					t.Fatal("old claimant ran the tail")
				}
				h.stepOnce(t)
			}
			results := h.toolResults(t)
			if sb.beforeApply != nil || sb.writes != 1 || len(results) != 2 || results[0].IsError {
				t.Fatalf("writes=%d results=%+v", sb.writes, results)
			}
			got, present := h.memoryContent(t, memStoreID, path)
			if present != tc.revert || len(h.versionsOf(t, memStoreID, path)) != 1 {
				t.Fatalf("published stale bytes: %s=%q, versions %v", path, got, h.versionsOf(t, memStoreID, path))
			}
			want := "no such file"
			if tc.revert {
				want = "old"
				if got != want {
					t.Fatalf("reverted content %q", got)
				}
			}
			if results[1].IsError == tc.revert || !strings.Contains(resultText(results[1]), want) {
				t.Fatalf("stale tail: %+v", results[1])
			}
		})
	}
}

func TestMemoryRefreshRejectsLateAck(t *testing.T) {
	ctx := workspace.WithID(t.Context(), workspace.Default)
	h, sb := materialized(t, "read_write")
	// Lose the baseline twice, both times with the same bytes in flight.
	sb.failPath = memStoreID
	sb.files[memMount+"/added.md"] = "acknowledged"
	sync := func() {
		t.Helper()
		if err := h.exec.syncMemoryStandalone(ctx, h.pool, sb, h.sid); err != nil {
			t.Fatal(err)
		}
	}
	revision := func() string {
		t.Helper()
		var id string
		if err := h.pool.QueryRow(ctx, `SELECT revision::text FROM session_memory_refreshes WHERE session_id=$1 AND memory_store_id=$2`, h.sid.String(), memStoreID).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	sync()
	old := &storeSync{ref: memoryRef{MemoryStoreID: memStoreID}, revision: revision()}
	sync()
	current := revision()
	if current == old.revision {
		t.Fatal("applies shared one revision")
	}
	if err := finishRefresh(ctx, h.pool, h.sid, old); err == nil || revision() != current {
		t.Fatal("late acknowledgement cleared newer work")
	}
	if tag, err := h.pool.Exec(ctx, `DELETE FROM memories WHERE memory_store_id=$1 AND path='/added.md'`, memStoreID); err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("delete: %v %v", tag, err)
	}
	sb.failPath = ""
	sb.files[memMount+"/notes.md"] = "later independent edit"
	sync()
	if got, _ := h.memoryContent(t, memStoreID, "/notes.md"); got != "later independent edit" {
		t.Fatalf("lost independent edit %q", got)
	}
	if _, ok := sb.files[memMount+"/added.md"]; ok || len(h.versionsOf(t, memStoreID, "/added.md")) != 1 {
		t.Fatal("a later sync recreated a deleted memory")
	}
	assertRefreshCount(t, h, 0)
	sb.failPath = memStoreID
	sb.files[memMount+"/cleanup.md"] = "pending"
	sync()
	assertRefreshCount(t, h, 1)
	if _, err := h.pool.Exec(ctx, `DELETE FROM sessions WHERE id=$1`, h.sid.String()); err != nil {
		t.Fatal(err)
	}
	assertRefreshCount(t, h, 0)
}

func assertRefreshCount(t *testing.T, h *harness, want int) {
	t.Helper()
	var n int
	if err := h.pool.QueryRow(t.Context(), `SELECT count(*) FROM session_memory_refreshes WHERE session_id=$1`, h.sid.String()).Scan(&n); err != nil || n != want {
		t.Fatalf("pending refreshes = %d, want %d: %v", n, want, err)
	}
}

// An acknowledged local change is the third side of the next comparison,
// even when its baseline file never reached the sandbox.
func TestMemoryRefreshUsesAcceptedBaseline(t *testing.T) {
	for _, tc := range []struct {
		name, local, remote, want string
	}{
		{"later edit", "second", "", "second"},
		{"back to old bytes", "hello", "", "hello"},
		{"later removal", "", "", ""},
		{"remote conflict", "second", "elsewhere", "elsewhere"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, sb := materialized(t, "read_write")
			const file = memMount + "/notes.md"
			sb.failPath = memStoreID
			h.suspend(t, writeUse(file, "first"))
			h.stepOnce(t)
			if r := h.toolResults(t); len(r) != 2 || r[1].IsError {
				t.Fatalf("missing confirmed result: %+v", r)
			}
			assertRefreshCount(t, h, 1)
			sb.failPath = ""
			if tc.local == "" {
				delete(sb.files, file)
			} else {
				sb.files[file] = tc.local
			}
			if tc.remote != "" {
				if _, err := h.pool.Exec(t.Context(), `UPDATE memories SET content=$1,content_sha256=$2 WHERE memory_store_id=$3 AND path='/notes.md'`, tc.remote, sha256hex([]byte(tc.remote)), memStoreID); err != nil {
					t.Fatal(err)
				}
			}
			h.suspend(t, readUse(file))
			h.stepOnce(t)
			r := h.toolResults(t)
			got, present := h.memoryContent(t, memStoreID, "/notes.md")
			if len(r) != 3 || r[2].IsError != (tc.want == "") || !strings.Contains(resultText(r[2]), tc.want) || got != tc.want || present != (tc.want != "") || sb.files[file] != tc.want {
				t.Fatalf("head=%q present=%v local=%q results=%+v", got, present, sb.files[file], r)
			}
			assertRefreshCount(t, h, 0)
		})
	}
}

func TestMemoryRefreshPreservesRecreation(t *testing.T) {
	for _, where := range []string{"store", "sandbox"} {
		t.Run(where, func(t *testing.T) {
			h, sb := materialized(t, "read_write")
			sync := func() {
				t.Helper()
				if err := h.exec.syncMemoryStandalone(t.Context(), h.pool, sb, h.sid); err != nil {
					t.Fatal(err)
				}
			}
			const file = memMount + "/notes.md"
			delete(sb.files, file)
			sb.failPath = memStoreID
			sync()
			sync() // the same pending deletion must survive another failure
			if _, ok := h.memoryContent(t, memStoreID, "/notes.md"); ok {
				t.Fatal("deletion did not reach the store")
			}
			assertRefreshCount(t, h, 1)
			if where == "store" {
				h.seedMemory(t, memStoreID, "/notes.md", "hello")
			} else {
				sb.files[file] = "hello"
			}
			sb.failPath = ""
			sync()
			got, ok := h.memoryContent(t, memStoreID, "/notes.md")
			if !ok || got != "hello" || sb.files[file] != "hello" || len(h.versionsOf(t, memStoreID, "/notes.md")) != 3 {
				t.Fatalf("recreation lost: head=%q local=%q versions=%v", got, sb.files[file], h.versionsOf(t, memStoreID, "/notes.md"))
			}
			assertRefreshCount(t, h, 0)
		})
	}
}

type replacementMount struct {
	*fakeSandbox
	failures, attempts, reads int
	afterPrefix               func()
}

func (s *replacementMount) WriteFiles(ctx context.Context, batch []sandbox.FileWrite) error {
	for i, w := range batch {
		if w.Path != memMount+"/z.md" {
			continue
		}
		s.attempts++
		if s.attempts <= s.failures {
			if i > 0 {
				if err := s.fakeSandbox.WriteFiles(ctx, batch[:i]); err != nil {
					return err
				}
			}
			if s.afterPrefix != nil {
				s.afterPrefix()
				s.afterPrefix = nil
			}
			return errors.New("replacement interrupted after prefix")
		}
	}
	return s.fakeSandbox.WriteFiles(ctx, batch)
}
func (s *replacementMount) ReadFile(ctx context.Context, p string) ([]byte, error) {
	if p == memMount+"/z.md" {
		s.reads++
	}
	return s.fakeSandbox.ReadFile(ctx, p)
}

// The old mount's accepted write must not become a local deletion
// when the replacement has loaded only the beginning of the store.
func TestMemoryRefreshOnReplacement(t *testing.T) {
	for _, tc := range []struct {
		name         string
		lostBaseline bool
		failures     int
	}{
		{"completed baseline", false, 1},
		{"lost baseline", true, 0},
		{"partial replacement", true, 1},
		{"failed twice", true, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, old := materialized(t, "read_write")
			if tc.lostBaseline {
				old.failPath = memStoreID
			}
			const file = memMount + "/z.md"
			id := h.suspend(t, writeUse(file, "confirmed"))[0].ID.String()
			h.stepOnce(t)
			if got := h.toolResults(t); len(got) != 2 || got[1].IsError || got[1].ToolUseID != id {
				t.Fatalf("unconfirmed write: %+v", got)
			}
			if tc.lostBaseline {
				assertRefreshCount(t, h, 1)
			} else {
				assertRefreshCount(t, h, 0)
			}
			fresh := &replacementMount{fakeSandbox: &fakeSandbox{}, failures: tc.failures}
			h.prov.provisionHook = func(sandbox.Spec) (sandbox.Sandbox, error) { return fresh, nil }
			tail := h.suspend(t, readUse(file), writeUse("tail.txt", "done"))
			h.stepOnce(t)
			results := h.toolResults(t)
			if len(results) != 4 || results[1].IsError || results[1].ToolUseID != id {
				t.Fatalf("prefix: %+v", results)
			}
			if v, ok := h.memoryContent(t, memStoreID, "/z.md"); !ok || v != "confirmed" || len(h.versionsOf(t, memStoreID, "/z.md")) != 1 {
				t.Fatalf("accepted file changed: %q, versions %v", v, h.versionsOf(t, memStoreID, "/z.md"))
			}
			if fresh.attempts != min(tc.failures+1, 2) || fresh.files[memMount+"/notes.md"] != "hello" {
				t.Fatalf("partial landing attempts=%d, files=%v", fresh.attempts, fresh.files)
			}
			if tc.failures == 2 {
				if fresh.reads != 0 || fresh.files["/workspace/tail.txt"] != "" {
					t.Fatal("stale tools ran")
				}
				for i, r := range results[2:] {
					if r.ToolUseID != tail[i].ID.String() || !r.IsError || !strings.Contains(resultText(r), "did not run") {
						t.Fatalf("unexecuted tool: %+v", r)
					}
				}
				assertRefreshCount(t, h, 1)
				h.suspend(t, readUse(file))
				h.stepOnce(t)
				if got := h.toolResults(t); len(got) != 5 || got[4].IsError || !strings.Contains(resultText(got[4]), "confirmed") || fresh.files["/workspace/tail.txt"] != "" {
					t.Fatalf("later recovery: %+v", got)
				}
			} else if results[2].IsError || !strings.Contains(resultText(results[2]), "confirmed") || results[3].IsError || fresh.files["/workspace/tail.txt"] != "done" {
				t.Fatalf("missing refreshed data: %+v", results)
			}
			assertRefreshCount(t, h, 0)
		})
	}
}

func TestMemoryRefreshRejectsExpiredReplacement(t *testing.T) {
	h, old := materialized(t, "read_write")
	old.failPath = memStoreID
	const file = memMount + "/z.md"
	h.suspend(t, writeUse(file, "confirmed"))
	h.stepOnce(t)
	snapshot := func() string {
		t.Helper()
		var state string
		if err := h.pool.QueryRow(t.Context(), `SELECT revision::text||paths::text FROM session_memory_refreshes WHERE session_id=$1 AND memory_store_id=$2`, h.sid.String(), memStoreID).Scan(&state); err != nil {
			t.Fatal(err)
		}
		return state
	}
	before := snapshot()
	fresh := &fakeSandbox{}
	h.prov.provisionHook = func(sandbox.Spec) (sandbox.Sandbox, error) {
		tag, err := h.pool.Exec(t.Context(), `UPDATE work_items SET lease_expires_at=clock_timestamp()-interval '1 second' WHERE session_id=$1 AND kind='tool_exec' AND state='active'`, h.sid.String())
		if err != nil || tag.RowsAffected() != 1 {
			t.Fatalf("expire claim: %v %v", tag, err)
		}
		return fresh, nil
	}
	h.suspend(t, readUse(file))
	h.stepOnce(t)
	if snapshot() != before || len(h.toolResults(t)) != 2 || fresh.files[file] != "" || fresh.files[memMount+"/"+memsync.MarkerName] != "" || fresh.files[baselinePath(memStoreID)] != "" {
		t.Fatalf("old claim replaced state: files=%v results=%v", fresh.files, h.toolResults(t))
	}
	h.prov.provisionHook = func(sandbox.Spec) (sandbox.Sandbox, error) { return fresh, nil }
	h.stepOnce(t)
	if got := h.toolResults(t); len(got) != 3 || got[2].IsError || !strings.Contains(resultText(got[2]), "confirmed") {
		t.Fatalf("takeover: %+v", got)
	}
	assertRefreshCount(t, h, 0)
}

func TestMemoryRefreshReplacementKeepsConcurrentDelete(t *testing.T) {
	h, _ := materialized(t, "read_write")
	h.seedMemory(t, memStoreID, "/z.md", "last")
	fresh := &replacementMount{fakeSandbox: &fakeSandbox{}, failures: 1}
	fresh.afterPrefix = func() {
		if fresh.files[memMount+"/notes.md"] != "hello" {
			t.Fatal("no prefix")
		}
		tag, err := h.pool.Exec(t.Context(), `DELETE FROM memories WHERE memory_store_id=$1 AND path='/notes.md'`, memStoreID)
		if err != nil || tag.RowsAffected() != 1 {
			t.Fatalf("delete: %v %v", tag, err)
		}
	}
	h.prov.provisionHook = func(sandbox.Spec) (sandbox.Sandbox, error) { return fresh, nil }
	h.suspend(t, readUse(memMount+"/z.md"))
	h.stepOnce(t)
	if fresh.attempts != 2 || fresh.afterPrefix != nil {
		t.Fatal("did not retry the partial landing")
	}
	if _, ok := h.memoryContent(t, memStoreID, "/notes.md"); ok || fresh.files[memMount+"/notes.md"] != "" {
		t.Fatal("partial landing recreated a remotely deleted file")
	}
	if got := h.toolResults(t); len(got) != 2 || got[1].IsError || !strings.Contains(resultText(got[1]), "last") {
		t.Fatalf("retry: %+v", got)
	}
	assertRefreshCount(t, h, 0)
}

func TestMemoryRefreshLandingNeedsDurableState(t *testing.T) {
	h, _ := materialized(t, "read_write")
	if _, err := h.pool.Exec(t.Context(), `
 CREATE FUNCTION refuse_landing() RETURNS trigger LANGUAGE plpgsql AS $$
 BEGIN RAISE EXCEPTION 'refresh unavailable'; END $$;
 CREATE TRIGGER refuse_landing BEFORE INSERT ON session_memory_refreshes
 FOR EACH ROW EXECUTE FUNCTION refuse_landing()`); err != nil {
		t.Fatal(err)
	}
	fresh := &fakeSandbox{}
	h.prov.provisionHook = func(sandbox.Spec) (sandbox.Sandbox, error) { return fresh, nil }
	uses := h.suspend(t, readUse(memMount+"/notes.md"), writeUse("tail.txt", "done"))
	h.stepOnce(t)
	got := h.toolResults(t)
	if len(got) != 3 || fresh.files["/workspace/tail.txt"] != "" || fresh.files[memMount+"/notes.md"] != "" {
		t.Fatalf("used unrefreshed mount: %+v files=%v", got, fresh.files)
	}
	for i, r := range got[1:] {
		if !r.IsError || r.ToolUseID != uses[i].ID.String() || !strings.Contains(resultText(r), "did not run") {
			t.Fatalf("unexecuted call: %+v", r)
		}
	}
	if _, err := h.pool.Exec(t.Context(), `DROP TRIGGER refuse_landing ON session_memory_refreshes`); err != nil {
		t.Fatal(err)
	}
	h.suspend(t, readUse(memMount+"/notes.md"))
	h.stepOnce(t)
	if got := h.toolResults(t); len(got) != 4 || got[3].IsError || !strings.Contains(resultText(got[3]), "hello") || fresh.files["/workspace/tail.txt"] != "" {
		t.Fatalf("recovery: %+v", got)
	}
}

// A file that still has its pre-pull bytes may also be a deliberate
// edit back to those bytes. Exercise both sides of that distinction.
type missedPullReply struct {
	*fakeSandbox
	stop           string
	readbackFailed bool
}

func (s *missedPullReply) Exec(ctx context.Context, req sandbox.ExecRequest) (sandbox.ExecResult, error) {
	if s.readbackFailed {
		return sandbox.ExecResult{}, errors.New("replacement unavailable for readback")
	}
	return s.fakeSandbox.Exec(ctx, req)
}
func (s *missedPullReply) WriteFiles(ctx context.Context, ws []sandbox.FileWrite) error {
	if s.stop == "" || len(ws) == 0 || ws[0].Path != memMount+"/notes.md" {
		return s.fakeSandbox.WriteFiles(ctx, ws)
	}
	n := 0
	switch s.stop {
	case "after file":
		n = 1
	case "before baseline":
		n = len(ws) - 1
		s.readbackFailed = true
	}
	s.stop = ""
	if n > 0 {
		if err := s.fakeSandbox.WriteFiles(ctx, ws[:n]); err != nil {
			return err
		}
	}
	return errors.New("lost pull reply")
}
func TestMemoryRefreshDistinguishesRevertedPull(t *testing.T) {
	for _, stop := range []string{"before file", "after file", "before baseline", "lost acknowledgement"} {
		t.Run(stop, func(t *testing.T) {
			h, sb := materialized(t, "read_write")
			const file = memMount + "/notes.md"
			if _, err := h.pool.Exec(t.Context(), `UPDATE memories SET content='remote',content_sha256=$2 WHERE memory_store_id=$1 AND path='/notes.md'`, memStoreID, sha256hex([]byte("remote"))); err != nil {
				t.Fatal(err)
			}
			w := &missedPullReply{fakeSandbox: sb, stop: stop}
			if stop == "lost acknowledgement" {
				w.stop = ""
				if _, err := h.pool.Exec(t.Context(), `
       CREATE FUNCTION ignore_ack() RETURNS trigger LANGUAGE plpgsql AS $$
       BEGIN RETURN NULL; END $$;
       CREATE TRIGGER ignore_ack BEFORE DELETE ON session_memory_refreshes FOR EACH ROW EXECUTE FUNCTION ignore_ack()`); err != nil {
					t.Fatal(err)
				}
			}
			if err := h.exec.syncMemoryStandalone(t.Context(), h.pool, w, h.sid); err != nil {
				t.Fatal(err)
			}
			if w.stop != "" {
				t.Fatal("pull did not reach the sandbox")
			}
			if stop == "before baseline" && !w.readbackFailed {
				t.Fatal("expected unavailable readback")
			}
			assertRefreshCount(t, h, 1)
			if stop == "lost acknowledgement" {
				if _, err := h.pool.Exec(t.Context(), `DROP TRIGGER ignore_ack ON session_memory_refreshes`); err != nil {
					t.Fatal(err)
				}
			}
			want := "remote"
			if stop != "before file" {
				if sb.files[file] != "remote" {
					t.Fatalf("pull did not land: %q", sb.files[file])
				}
				sb.files[file] = "hello"
				want = "hello"
			}
			h.suspend(t, readUse(file))
			h.stepOnce(t)
			v, ok := h.memoryContent(t, memStoreID, "/notes.md")
			got := h.toolResults(t)
			if !ok || v != want || sb.files[file] != want || len(got) != 2 || got[1].IsError || !strings.Contains(resultText(got[1]), want) {
				t.Fatalf("store=%q local=%q want %q", v, sb.files[file], want)
			}
			assertRefreshCount(t, h, 0)
		})
	}
}

func TestMemoryRefreshBeforeToolsNeedsDurableState(t *testing.T) {
	for _, once := range []bool{true, false} {
		name := "persistent"
		if once {
			name = "once"
		}
		t.Run(name, func(t *testing.T) {
			h, sb := materialized(t, "read_write")
			if _, err := h.pool.Exec(t.Context(), `UPDATE memories SET content='remote',content_sha256=$2 WHERE memory_store_id=$1 AND path='/notes.md'`, memStoreID, sha256hex([]byte("remote"))); err != nil {
				t.Fatal(err)
			}
			condition := "true"
			if once {
				condition = "attempt=1"
			}
			if _, err := h.pool.Exec(t.Context(), `
      CREATE SEQUENCE refresh_attempt;
      CREATE FUNCTION fail_stage() RETURNS trigger LANGUAGE plpgsql AS $$
      DECLARE attempt integer := nextval('refresh_attempt');
      BEGIN
        IF `+condition+` THEN RAISE EXCEPTION 'refresh unavailable'; END IF;
        RETURN NEW;
      END $$;
      CREATE TRIGGER fail_stage BEFORE INSERT ON session_memory_refreshes FOR EACH ROW EXECUTE FUNCTION fail_stage()`); err != nil {
				t.Fatal(err)
			}
			h.suspend(t, readUse(memMount+"/notes.md"), writeUse("tail.txt", "done"))
			h.stepOnce(t)
			got := h.toolResults(t)
			var attempts int
			if err := h.pool.QueryRow(t.Context(), `SELECT last_value FROM refresh_attempt`).Scan(&attempts); err != nil {
				t.Fatal(err)
			}
			if attempts != 2 || len(got) != 3 {
				t.Fatalf("attempts=%d results=%+v", attempts, got)
			}
			if once {
				if got[1].IsError || !strings.Contains(resultText(got[1]), "remote") || got[2].IsError || sb.files["/workspace/tail.txt"] != "done" {
					t.Fatalf("read stale data: %+v", got)
				}
			} else {
				if sb.files["/workspace/tail.txt"] != "" {
					t.Fatal("executed on stale store")
				}
				for _, r := range got[1:] {
					if !r.IsError || !strings.Contains(resultText(r), "did not run") {
						t.Fatalf("stale response: %+v", r)
					}
				}
			}
		})
	}
}

func refreshLockTimeout(t *testing.T, h *harness) {
	t.Helper()
	ctx := t.Context()
	cfg := h.pool.Config()
	cfg.ConnConfig.RuntimeParams["lock_timeout"] = "100ms"
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	h.exec.pool = pool
}

// Return a release hook so a one-off lock timeout ends exactly when the
// second read starts, regardless of how long the host takes to schedule it.
func holdRefreshLock(t *testing.T, h *harness, fault string) func() {
	t.Helper()
	ctx := t.Context()
	tx, err := h.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	switch fault {
	case "sandbox lock":
		_, err = tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", sessionLockKey(h.sid))
	case "store lock":
		_, err = tx.Exec(ctx, "SELECT id FROM memory_stores WHERE id=$1 FOR UPDATE", memStoreID)
	case "heads lock":
		_, err = tx.Exec(ctx, "LOCK TABLE memories IN ACCESS EXCLUSIVE MODE")
	case "journal lock":
		_, err = tx.Exec(ctx, "LOCK TABLE session_memory_refreshes IN ACCESS EXCLUSIVE MODE")
	default:
		t.Fatal(fault)
	}
	if err != nil {
		t.Fatal(err)
	}
	return func() {
		if err := tx.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
	}
}

func TestMemoryRefreshBeforePlan(t *testing.T) {
	for _, fault := range []string{"sandbox lock", "store lock", "heads lock", "journal lock", "baseline", "listing", "marker", "marker transport"} {
		for _, once := range []bool{false, true} {
			name := "persistent"
			if once {
				name = "once"
			}
			t.Run(fault+"/"+name, func(t *testing.T) {
				ctx := t.Context()
				sb := &refreshSandbox{memoryWriteSandbox: &memoryWriteSandbox{fakeSandbox: &fakeSandbox{}}}
				h := newHarness(t, sb.fakeSandbox)
				h.prov.provisionHook = func(sandbox.Spec) (sandbox.Sandbox, error) { return sb, nil }
				h.seedMemoryStore(t, memStoreID, "Notes")
				h.refMemory(t, memStoreID, memMount, "read_write")
				id := h.seedMemory(t, memStoreID, "/other.md", "old")
				h.suspend(t, writeUse(memMount+"/new.md", "first"))
				h.stepOnce(t)
				assertRefreshCount(t, h, 0)
				if _, err := h.pool.Exec(ctx, "UPDATE memories SET content='new',content_sha256=$2 WHERE id=$1", id, sha256hex([]byte("new"))); err != nil {
					t.Fatal(err)
				}
				probe := baselinePath(memStoreID)
				var release func()
				switch fault {
				case "sandbox lock":
					refreshLockTimeout(t, h) // Acquire only after provisioning releases this lock.
				case "marker transport":
					probe = memMount + "/" + memsync.MarkerName
					sb.readErrOn = probe
					release = func() { sb.readErrOn = "" }
				case "baseline", "marker":
					if fault == "marker" {
						probe = memMount + "/" + memsync.MarkerName
					}
					sb.readFailure = probe
					release = func() { sb.readFailure = "" }
				case "listing":
					if once {
						sb.unframedNext = 1
					} else {
						sb.listExit = 1
					}
				default:
					refreshLockTimeout(t, h)
					release = holdRefreshLock(t, h, fault)
				}
				attempts := 0
				sb.beforeRead = func(p string) {
					if p == probe {
						attempts++
						if attempts == 1 && fault == "sandbox lock" {
							release = holdRefreshLock(t, h, fault)
						}
						if once && attempts == 2 && release != nil {
							release()
						}
					}
				}
				uses := h.suspend(t, readUse(memMount+"/other.md"), writeUse("tail.txt", "done"))
				h.stepOnce(t)
				results := h.toolResults(t)
				if len(results) != 3 || results[0].IsError || sb.writes != 1 || results[1].ToolUseID != uses[0].ID.String() || results[2].ToolUseID != uses[1].ID.String() {
					t.Fatalf("writes=%d results=%+v", sb.writes, results)
				}
				if fault != "listing" && (attempts < 2 || (!once && attempts != 2)) {
					t.Fatalf("attempts = %d", attempts)
				}
				var dispatched bool
				if err := h.pool.QueryRow(ctx, "SELECT tool_dispatched FROM events WHERE id=$1", uses[1].ID).Scan(&dispatched); err != nil {
					t.Fatal(err)
				}
				if once {
					if sb.reads != 1 || results[1].IsError || !strings.Contains(resultText(results[1]), "new") || results[2].IsError || !dispatched || sb.files["/workspace/tail.txt"] != "done" {
						t.Fatalf("read after retry: %+v, reads=%d", results, sb.reads)
					}
					return
				}
				if sb.reads != 0 || dispatched || sb.files["/workspace/tail.txt"] != "" || h.liveOf(t, queue.ToolExec) != 0 {
					t.Fatalf("ran on stale data: %+v", results)
				}
				for _, r := range results[1:] {
					if !r.IsError || !strings.Contains(resultText(r), "did not run") {
						t.Fatalf("missing error: %+v", r)
					}
				}
			})
		}
	}
}

// The first answer is already durable when the pull fails. A timeout on
// the second attempt must not leave the tail runnable on reclaim.
func TestMemoryRefreshLockAfterWrite(t *testing.T) {
	t.Run("live", func(t *testing.T) { checkRefreshLockAfterWrite(t, false) })
	t.Run("expired", func(t *testing.T) { checkRefreshLockAfterWrite(t, true) })
}

func checkRefreshLockAfterWrite(t *testing.T, expire bool) {
	t.Helper()
	sb := &refreshSandbox{memoryWriteSandbox: &memoryWriteSandbox{fakeSandbox: &fakeSandbox{}}, failures: 1}
	h := newHarness(t, sb.fakeSandbox)
	h.prov.provisionHook = func(sandbox.Spec) (sandbox.Sandbox, error) { return sb, nil }
	h.seedMemoryStore(t, memStoreID, "Notes")
	h.refMemory(t, memStoreID, memMount, "read_write")
	id := h.seedMemory(t, memStoreID, "/other.md", "old")
	refreshLockTimeout(t, h)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	sb.afterWrite = func() {
		if _, err := h.pool.Exec(t.Context(), "UPDATE memories SET content='new',content_sha256=$2 WHERE id=$1", id, sha256hex([]byte("new"))); err != nil {
			t.Fatal(err)
		}
	}
	var release func()
	sb.beforeApply = func() {
		if r := h.toolResults(t); len(r) != 1 || r[0].IsError {
			t.Fatalf("missing confirmed prefix: %+v", r)
		}
		sb.beforeRead = func(p string) {
			if p != baselinePath(memStoreID) || release != nil {
				return
			}
			release = holdRefreshLock(t, h, "sandbox lock")
			if expire {
				// Leave the row and claim generation unchanged. Matching the
				// recorded timestamp alone must not authorize a late answer.
				if _, err := h.pool.Exec(ctx, "SELECT pg_sleep_until(lease_expires_at) FROM work_items WHERE session_id=$1 AND kind='tool_exec' AND state='active'", h.sid.String()); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	uses := h.suspend(t, writeUse(memMount+"/new.md", "first"), readUse(memMount+"/other.md"), writeUse("tail.txt", "done"))
	if expire {
		// The claim expires before the keeper's first renewal.
		h.exec.cfg.LeaseTTL = time.Minute
		item, err := h.queue.Claim(ctx, queue.ToolExec, 2*time.Second)
		if err != nil || item == nil {
			t.Fatalf("claim: %v %v", item, err)
		}
		if err := h.exec.process(workspace.WithID(ctx, item.WorkspaceID), item); !errors.Is(err, queue.ErrLeaseLost) {
			t.Fatalf("expired refresh: %v", err)
		}
	} else {
		h.stepOnce(t)
	}
	r := h.toolResults(t)
	if release == nil || sb.reads != 0 || sb.writes != 1 || sb.attempts != 1 || sb.files["/workspace/tail.txt"] != "" || len(h.versionsOf(t, memStoreID, "/new.md")) != 1 || len(r) == 0 || r[0].IsError {
		t.Fatalf("writes=%d reads=%d attempts=%d answers=%+v", sb.writes, sb.reads, sb.attempts, r)
	}
	release()
	if expire {
		if len(r) != 1 || h.liveOf(t, queue.ToolExec) != 1 {
			t.Fatalf("old claim settled after expiry: %+v", r)
		}
		h.stepOnce(t)
		r = h.toolResults(t)
		if len(r) != 3 || r[1].IsError || !strings.Contains(resultText(r[1]), "new") || r[2].IsError || sb.files["/workspace/tail.txt"] != "done" || sb.writes != 1 || sb.reads != 1 || h.liveOf(t, queue.ToolExec) != 0 {
			t.Fatalf("takeover: %+v", r)
		}
		return
	}
	if len(r) != 3 || h.liveOf(t, queue.ToolExec) != 0 {
		t.Fatalf("unsettled tail: %+v", r)
	}
	for i, u := range uses {
		if r[i].ToolUseID != u.ID.String() || (i > 0 && (!r[i].IsError || !strings.Contains(resultText(r[i]), "did not run"))) {
			t.Fatalf("answer %d: %+v", i, r[i])
		}
	}
}

// A failed identity check cannot authorize a fresh landing, even if
// the next inspection reveals an empty directory.
func TestMemoryRefreshUnansweredMount(t *testing.T) {
	for _, fault := range []string{"marker", "listing"} {
		t.Run(fault, func(t *testing.T) {
			sb := &refreshSandbox{memoryWriteSandbox: &memoryWriteSandbox{fakeSandbox: &fakeSandbox{}}}
			h := newHarness(t, sb.fakeSandbox)
			h.prov.provisionHook = func(sandbox.Spec) (sandbox.Sandbox, error) { return sb, nil }
			h.seedMemoryStore(t, memStoreID, "Notes")
			h.refMemory(t, memStoreID, memMount, "read_write")
			h.seedMemory(t, memStoreID, "/other.md", "current")
			marker := memMount + "/" + memsync.MarkerName
			probes := 0
			sb.beforeRead = func(p string) {
				if p != marker {
					return
				}
				probes++
				sb.readErrOn = ""
				sb.execErr = nil
				if probes == 1 {
					if fault == "marker" {
						sb.readErrOn = marker
					} else {
						sb.execErrOn = memMount
						sb.execErr = errors.New("listing interrupted")
					}
				}
			}
			h.suspend(t, writeUse(memMount+"/new.md", "local"), writeUse("tail.txt", "done"))
			h.stepOnce(t)
			results := h.toolResults(t)
			if _, stamped := sb.files[marker]; stamped || probes != 2 || len(results) != 2 || sb.writes != 0 || sb.files["/workspace/tail.txt"] != "" {
				t.Fatalf("probes=%d files=%v results=%+v", probes, sb.files, results)
			}
			for _, r := range results {
				if !r.IsError || !strings.Contains(resultText(r), "did not run") {
					t.Fatalf("answer: %+v", r)
				}
			}
			h.suspend(t, readUse(memMount+"/other.md"))
			h.stepOnce(t)
			if r := h.toolResults(t); len(r) != 3 || r[2].IsError || !strings.Contains(resultText(r[2]), "current") {
				t.Fatalf("next run: %+v", r)
			}
		})
	}
}

func TestMemoryRefreshForeignMarkerAfterWipe(t *testing.T) {
	for _, mode := range []string{"run", "standalone", "unreadable"} {
		t.Run(mode, func(t *testing.T) {
			h, sb := materialized(t, "read_write")
			marker := memMount + "/" + memsync.MarkerName
			const foreign = "version 1\nmemstore_01ARZ3NDEKTSV4RRFFQ69G5FAY"
			delete(sb.files, memMount+"/notes.md")
			delete(sb.files, memMount+"/a/b.md")
			sb.files[marker] = foreign
			if mode == "unreadable" {
				sb.readErrOn = marker
			}
			if mode == "run" {
				h.suspend(t, writeUse(memMount+"/mine.md", "local"))
				h.stepOnce(t)
			} else {
				if err := h.exec.syncMemoryStandalone(t.Context(), h.pool, sb, h.sid); err != nil {
					t.Fatal(err)
				}
				sb.readErrOn = ""
				sb.files[memMount+"/mine.md"] = "local"
				if err := h.exec.syncMemoryStandalone(t.Context(), h.pool, sb, h.sid); err != nil {
					t.Fatal(err)
				}
			}
			if sb.files[marker] != foreign || sb.files[memMount+"/notes.md"] != "hello" || sb.files[memMount+"/a/b.md"] != "deep" {
				t.Fatalf("pull-only rebuild: %v", sb.files)
			}
			if _, ok := h.memoryContent(t, memStoreID, "/mine.md"); ok {
				t.Fatal("pushed under an untrusted marker")
			}
		})
	}
}

// Settlement commits before the sandbox receives its new baseline. A
// failed SQL acknowledgement must stop the reaper at that boundary.
func TestReaperRequiresRefreshConnection(t *testing.T) {
	for _, tc := range []struct {
		name, operation, fault string
	}{
		{"lost connection", "DELETE", "PERFORM pg_terminate_backend(pg_backend_pid());"},
		{"failed acknowledgement", "DELETE", "RAISE EXCEPTION 'refuse acknowledgement';"},
		{"failed progress", "UPDATE", "RAISE EXCEPTION 'refuse progress';"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, sb := materialized(t, "read_write")
			ctx := t.Context()
			other := addOtherMemoryMount(t, h)
			h.seedMemory(t, other, "/remote.md", "waiting")
			const later = "/mnt/memory/other/remote.md"
			setStatus(t, h, "terminated")
			sb.files[memMount+"/late.md"] = "confirmed"
			if tc.operation == "UPDATE" {
				// Land the pull, then fail the baseline so the progress UPDATE runs.
				h.seedMemory(t, memStoreID, "/remote.md", "new")
				sb.failPath = memStoreID
			}
			if _, err := h.pool.Exec(ctx, `
				CREATE FUNCTION reject_ack() RETURNS trigger LANGUAGE plpgsql AS $$
				BEGIN `+tc.fault+` RETURN NULL; END $$;
				CREATE TRIGGER reject_ack BEFORE `+tc.operation+` ON session_memory_refreshes
				FOR EACH ROW EXECUTE FUNCTION reject_ack()`); err != nil {
				t.Fatal(err)
			}
			err := h.exec.reapSession(ctx, h.sid)
			if !errors.Is(err, errRefreshDB) || len(h.prov.reapedSnapshot()) != 0 {
				t.Fatalf("reap continued after the acknowledgement failed: err=%v reaped=%v", err, h.prov.reapedSnapshot())
			}
			assertRefreshCount(t, h, 2)
			if _, ok := sb.files[later]; ok {
				t.Fatal("wrote another mount after the database error")
			}
			if got, _ := h.memoryContent(t, memStoreID, "/late.md"); got != "confirmed" {
				t.Fatalf("missing committed write: %q", got)
			}
			if _, err := h.pool.Exec(ctx, "DROP TRIGGER reject_ack ON session_memory_refreshes"); err != nil {
				t.Fatal(err)
			}
			sb.failPath = ""
			if err := h.exec.reapSession(ctx, h.sid); err != nil {
				t.Fatal(err)
			}
			assertRefreshCount(t, h, 0)
			if sb.files[later] != "waiting" {
				t.Fatal("did not refresh the remaining mount on retry")
			}
			if got := h.versionsOf(t, memStoreID, "/late.md"); len(got) != 1 || len(h.prov.reapedSnapshot()) != 1 {
				t.Fatalf("after retry: versions=%v reaped=%v", got, h.prov.reapedSnapshot())
			}
		})
	}
}

// Once the baseline lands, retry may clear the previous receipt in a
// savepoint, or replace it when another file was written in the meantime.
func TestReaperRetriesPersistentRefreshFault(t *testing.T) {
	for _, name := range []string{"clear", "replace"} {
		t.Run(name, func(t *testing.T) {
			h, sb := materialized(t, "read_write")
			ctx := t.Context()
			setStatus(t, h, "terminated")
			sb.files[memMount+"/first.md"] = "confirmed"
			if _, err := h.pool.Exec(ctx, `CREATE FUNCTION reject_receipt() RETURNS trigger LANGUAGE plpgsql AS $$
                BEGIN RAISE EXCEPTION 'journal offline'; END $$;
                CREATE TRIGGER reject_receipt BEFORE DELETE OR UPDATE ON session_memory_refreshes
                FOR EACH ROW EXECUTE FUNCTION reject_receipt()`); err != nil {
				t.Fatal(err)
			}
			for attempt := 1; attempt <= 2; attempt++ {
				if err := h.exec.reapSession(ctx, h.sid); err == nil || len(h.prov.reapedSnapshot()) != 0 {
					t.Fatalf("attempt %d: err=%v reaped=%v", attempt, err, h.prov.reapedSnapshot())
				}
				assertRefreshCount(t, h, 1)
				if got, _ := h.memoryContent(t, memStoreID, "/first.md"); got != "confirmed" {
					t.Fatalf("lost committed write: %q", got)
				}
				if name == "replace" && attempt == 1 {
					sb.files[memMount+"/second.md"] = "after"
				}
			}
			if _, ok := h.memoryContent(t, memStoreID, "/second.md"); ok {
				t.Fatal("failed savepoint published a write")
			}
			if _, err := h.pool.Exec(ctx, "DROP TRIGGER reject_receipt ON session_memory_refreshes"); err != nil {
				t.Fatal(err)
			}
			if err := h.exec.reapSession(ctx, h.sid); err != nil {
				t.Fatal(err)
			}
			assertRefreshCount(t, h, 0)
			if len(h.prov.reapedSnapshot()) != 1 || len(h.versionsOf(t, memStoreID, "/first.md")) != 1 {
				t.Fatal("expected one reap and one committed version")
			}
			if got, ok := h.memoryContent(t, memStoreID, "/second.md"); ok != (name == "replace") || (ok && got != "after") {
				t.Fatalf("new write: %q, present=%t", got, ok)
			}
		})
	}
}

func TestReaperRetainsFailedMemoryStore(t *testing.T) {
	h, sb := materialized(t, "read_write")
	ctx := t.Context()
	other := addOtherMemoryMount(t, h)
	if err := h.exec.syncMemoryStandalone(ctx, h.pool, sb, h.sid); err != nil {
		t.Fatal(err)
	}
	setStatus(t, h, "terminated")
	sb.files[memMount+"/late.md"] = "retry"
	sb.files["/mnt/memory/other/sibling.md"] = "confirmed"
	allowVersions := refuseTestMemoryVersions(t, h)
	if err := h.exec.reapSession(ctx, h.sid); err == nil || len(h.prov.reapedSnapshot()) != 0 {
		t.Fatalf("lost retry opportunity: %v", err)
	}
	if got, _ := h.memoryContent(t, other, "/sibling.md"); got != "confirmed" {
		t.Fatal("unaffected store did not commit")
	}
	assertRefreshCount(t, h, 0)
	if baselineOf(t, sb, other).Synced["/sibling.md"] != sha256hex([]byte("confirmed")) {
		t.Fatal("unaffected store did not land its baseline before retry")
	}
	allowVersions()
	if err := h.exec.reapSession(ctx, h.sid); err != nil {
		t.Fatal(err)
	}
	if got, _ := h.memoryContent(t, memStoreID, "/late.md"); got != "retry" || len(h.versionsOf(t, other, "/sibling.md")) != 1 || len(h.prov.reapedSnapshot()) != 1 {
		t.Fatalf("retry: content=%q reaped=%v", got, h.prov.reapedSnapshot())
	}
}

func TestReaperRequiresReadableRefresh(t *testing.T) {
	h, sb := materialized(t, "read_write")
	ctx := t.Context()
	setStatus(t, h, "terminated")
	sb.files[memMount+"/late.md"] = "retry"
	// A database row that cannot be decoded must not look like no receipt.
	if _, err := h.pool.Exec(ctx, `INSERT INTO session_memory_refreshes
          (session_id,memory_store_id,workspace_id,paths) VALUES ($1,$2,$3,'[]')`,
		h.sid.String(), memStoreID, workspace.Default); err != nil {
		t.Fatal(err)
	}
	if err := h.exec.reapSession(ctx, h.sid); err == nil || len(h.prov.reapedSnapshot()) != 0 {
		t.Fatalf("lost retry opportunity: %v", err)
	}
	if _, err := h.pool.Exec(ctx, `UPDATE session_memory_refreshes SET paths='{}' WHERE session_id=$1 AND memory_store_id=$2`, h.sid.String(), memStoreID); err != nil {
		t.Fatal(err)
	}
	if err := h.exec.reapSession(ctx, h.sid); err != nil {
		t.Fatal(err)
	}
	if got, _ := h.memoryContent(t, memStoreID, "/late.md"); got != "retry" || len(h.prov.reapedSnapshot()) != 1 {
		t.Fatalf("retry: content=%q reaped=%v", got, h.prov.reapedSnapshot())
	}
}

func TestGateMigrationRetainsFailedMemoryStore(t *testing.T) {
	h, sb := materialized(t, "read_write")
	ctx := workspace.WithID(t.Context(), workspace.Default)
	h.exec.cfg.GateImage = "gate:1"
	h.exec.cfg.ControlplaneURL = "http://cp"
	h.prov.owned = []domain.ID{h.sid}
	h.prov.exports = map[string][]byte{
		"/workspace": exportTar(t, map[string]string{"workspace/work.txt": "keep"}, nil),
	}
	h.prov.provisionHook = func(sandbox.Spec) (sandbox.Sandbox, error) {
		if len(h.prov.reapedSnapshot()) == 0 {
			return nil, sandbox.ErrGateShapeMismatch
		}
		return sb, nil
	}
	sb.files[memMount+"/late.md"] = "retry"
	allowVersions := refuseTestMemoryVersions(t, h)
	sess := sessionRun{
		networking: domain.Networking{Type: domain.NetUnrestricted},
		memories: []memoryRef{{
			Type: "memory_store", MemoryStoreID: memStoreID, MountPath: memMount, Access: "read_write",
		}},
	}
	if _, err := h.exec.provisionSandbox(fixtureWorkspace(ctx), h.sid, sess, func() {}); err == nil || !strings.Contains(err.Error(), "refused by the test") {
		t.Errorf("expected the write failure to stop migration, got %v", err)
	}
	if state, _ := markerState(t, h); state != "" || len(h.prov.reapedSnapshot()) != 0 {
		t.Fatalf("failed sync left a checkpoint or removed the sandbox: state=%q reaped=%v", state, h.prov.reapedSnapshot())
	}

	allowVersions()
	if _, err := h.exec.provisionSandbox(fixtureWorkspace(ctx), h.sid, sess, func() {}); err != nil {
		t.Fatal(err)
	}
	if got, _ := h.memoryContent(t, memStoreID, "/late.md"); got != "retry" || len(h.prov.reapedSnapshot()) != 1 {
		t.Fatalf("migration retry: content=%q reaped=%v", got, h.prov.reapedSnapshot())
	}
}
