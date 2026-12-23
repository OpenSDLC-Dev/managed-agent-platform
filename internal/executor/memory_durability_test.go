package executor

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/api"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/api/apitest"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/events"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/memsync"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/pgtest"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/queue"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sandbox"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/toolset"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/workspace"
	"github.com/jackc/pgx/v5"
)

// The next command fails after replacing a just-written file. A read after
// the fault would capture the wrong bytes, or nothing on a lost sandbox.
func TestAcknowledgedMemorySurvivesLaterFaultAndSandboxLoss(t *testing.T) {
	sb := &fakeSandbox{failPath: "faulty.txt", faultPlants: map[string]string{memMount + "/MEMORY.md": "unconfirmed"}}
	h := newHarness(t, sb)
	h.seedMemoryStore(t, memStoreID, "Notes")
	h.refMemory(t, memStoreID, memMount, "read_write")
	uses := h.suspend(t, writeUse(memMount+"/MEMORY.md", "confirmed"), writeUse("faulty.txt", "x"))
	observed := false
	probe := &memoryWriteSandbox{fakeSandbox: sb, beforeWrite: func(p string) {
		if p != "/workspace/faulty.txt" {
			return
		}
		observed = true
		results := h.toolResults(t)
		if len(results) != 1 || results[0].ToolUseID != uses[0].ID.String() || results[0].IsError {
			t.Fatalf("expected only a successful memory result, got %+v", results)
		}
		if got, _ := h.memoryContent(t, memStoreID, "/MEMORY.md"); got != "confirmed" {
			t.Errorf("after success, durable content was %q", got)
		}
		if h.liveOf(t, queue.ToolExec) != 1 || h.liveOf(t, queue.ModelTurn) != 0 {
			t.Fatal("resumed before the second call")
		}
		if sb.files[memMount+"/MEMORY.md"] != "confirmed" {
			t.Fatalf("next tool ran before the memory result committed")
		}
	}}
	h.prov.provisionHook = func(sandbox.Spec) (sandbox.Sandbox, error) { return probe, nil }
	h.stepOnce(t)
	h.prov.provisionHook = nil
	if !observed {
		t.Fatal("the second tool did not run")
	}
	if sb.files[memMount+"/MEMORY.md"] != "unconfirmed" || h.liveOf(t, queue.ToolExec) != 0 || h.liveOf(t, queue.ModelTurn) != 0 {
		t.Fatal("second tool did not fault over the pending work")
	}
	if got, _ := h.memoryContent(t, memStoreID, "/MEMORY.md"); got != "confirmed" {
		t.Errorf("after fault, durable content was %q", got)
	}
	h.checkUnknown(t, "", uses[1].ID)
	h.prov.sb = &fakeSandbox{}
	// The next message asks for the stored file in a fresh sandbox.
	h.userSays(t, "Check which memory was saved.")
	if err := pgx.BeginFunc(t.Context(), h.pool, func(tx pgx.Tx) error {
		return events.ClearToolPause(workspace.WithID(t.Context(), workspace.Default), tx, h.sid, "")
	}); err != nil {
		t.Fatal(err)
	}
	pgtest.SetSessionStatus(t, h.pool, h.sid, "running")
	read := h.suspend(t, readUse(memMount+"/MEMORY.md"))[0]
	h.stepOnce(t)
	if h.liveOf(t, queue.ToolExec) > 0 {
		// The preceding idle can have scheduled an outputs harvest.
		h.stepOnce(t)
	}
	if got := h.prov.sb.files[memMount+"/MEMORY.md"]; got != "confirmed" {
		t.Errorf("new sandbox content = %q", got)
	}
	if got := h.versionsOf(t, memStoreID, "/MEMORY.md"); !slices.Equal(got, []string{"created/session_actor"}) {
		t.Errorf("versions: %v", got)
	}
	if results := h.toolResults(t); len(results) != 3 || results[1].ToolUseID != uses[1].ID.String() || !results[1].IsError || results[2].ToolUseID != read.ID.String() || results[2].IsError {
		t.Fatalf("results after new message: %+v", results)
	}
}

// An open dream can still sync in the interval between a terminal status
// and closed_at. Closing releases the hold even if the sandbox survives.
func startMemoryDream(t *testing.T, h *harness) {
	t.Helper()
	if _, err := h.pool.Exec(t.Context(), `
        INSERT INTO dreams (id,status,inputs,input_memory_store_id,input_session_ids,model,output_behavior,
                            target_memory_store_id,session_id,ended_at)
        VALUES ('old','canceled','[]',$1,'{}','{}','{"type":"update_existing"}',$1,$2,now())`,
		memStoreID, h.sid.String()); err != nil {
		t.Fatal(err)
	}
}

func handOffMemoryStore(t *testing.T, h *harness) {
	t.Helper()
	archiveSession(t, h)
	if _, err := h.pool.Exec(t.Context(), `UPDATE dreams SET closed_at=now() WHERE id='old'`); err != nil {
		t.Fatal(err)
	}
	if _, err := h.pool.Exec(t.Context(), `
        INSERT INTO dreams (id,status,inputs,input_memory_store_id,input_session_ids,model,output_behavior,
                            target_memory_store_id)
        VALUES ('new','pending','[]',$1,'{}','{}','{"type":"update_existing"}',$1)`, memStoreID); err != nil {
		t.Fatal(err)
	}
}

// A path the successor has not touched passes ordinary compare-and-set.
func TestClosedDreamReaperCannotWriteUnderANewHold(t *testing.T) {
	h, sb := materialized(t, "read_write")
	startMemoryDream(t, h)
	sb.files[memMount+"/before.md"] = "still held"
	if err := h.exec.syncMemoryStandalone(t.Context(), h.pool, sb, h.sid); err != nil {
		t.Fatal(err)
	}
	if got, _ := h.memoryContent(t, memStoreID, "/before.md"); got != "still held" {
		t.Fatalf("sync while still held = %q", got)
	}
	handOffMemoryStore(t, h)
	sb.files[memMount+"/late.md"] = "unconfirmed"
	sb.files[memMount+"/notes.md"] = "obsolete"
	delete(sb.files, memMount+"/a/b.md")
	h.seedMemory(t, memStoreID, "/new.md", "successor")
	h.prov.owned = []domain.ID{h.sid}
	if err := h.exec.reapPass(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(h.prov.reapedSnapshot(), h.sid) {
		t.Fatal("sandbox not reaped")
	}
	if _, ok := h.memoryContent(t, memStoreID, "/late.md"); ok {
		t.Error("old dream created a path after close")
	}
	for name, want := range map[string]string{"/notes.md": "hello", "/a/b.md": "deep", "/new.md": "successor"} {
		if got, _ := h.memoryContent(t, memStoreID, name); got != want {
			t.Errorf("old dream changed %s from %q to %q", name, want, got)
		}
	}
}

// Release after the sandbox has handed over its bytes. Checking closed_at
// only at the start of a reap would miss this order.
type memoryHandoffSandbox struct {
	*fakeSandbox
	afterRead func()
}

func (s *memoryHandoffSandbox) ReadFileStream(ctx context.Context, path string, cap int64) (io.ReadCloser, int64, error) {
	rc, size, err := s.fakeSandbox.ReadFileStream(ctx, path, cap)
	if err == nil && path == memMount+"/notes.md" && s.afterRead != nil {
		s.afterRead()
		s.afterRead = nil
	}
	return rc, size, err
}

func TestMemorySyncChecksOwnerAfterSandboxRead(t *testing.T) {
	for _, deleted := range []bool{false, true} {
		name := "closed"
		if deleted {
			name = "deleted"
		}
		t.Run(name, func(t *testing.T) {
			h, sb := materialized(t, "read_write")
			startMemoryDream(t, h)
			sb.files[memMount+"/notes.md"] = "from the old sandbox"
			before := sb.files[baselinePath(memStoreID)]
			handoff := &memoryHandoffSandbox{sb, func() {
				handOffMemoryStore(t, h)
				if deleted {
					deleteSessionRow(t, h)
				}
			}}
			if err := h.exec.syncMemoryStandalone(t.Context(), h.pool, handoff, h.sid); err != nil {
				t.Fatal(err)
			}
			if handoff.afterRead != nil {
				t.Fatal("the sandbox read never reached handoff")
			}
			if got, _ := h.memoryContent(t, memStoreID, "/notes.md"); got != "hello" {
				t.Errorf("old writer changed the head to %q", got)
			}
			if got := h.versionsOf(t, memStoreID, "/notes.md"); !slices.Equal(got, []string{"created/none"}) {
				t.Errorf("old writer created versions: %v", got)
			}
			if got := sb.files[baselinePath(memStoreID)]; got != before {
				t.Error("old writer advanced the baseline")
			}
		})
	}
}

// Observe real tool writes, independently of a subsequent sync applying
// changes with WriteFiles. The command has run even if persistence fails.
type memoryWriteSandbox struct {
	*fakeSandbox
	writes      int
	beforeWrite func(string)
	afterWrite  func()
	duringWrite func(context.Context)
}

func (s *memoryWriteSandbox) WriteFile(ctx context.Context, p string, data []byte) error {
	if s.beforeWrite != nil {
		s.beforeWrite(p)
	}
	if err := s.fakeSandbox.WriteFile(ctx, p, data); err != nil {
		return err
	}
	if p == memMount+"/new.md" {
		s.writes++
		if s.duringWrite != nil {
			s.duringWrite(ctx)
		}
		if s.afterWrite != nil {
			s.afterWrite()
		}
	}
	return nil
}

func TestUnconfirmedMemoryWriteIsAnsweredOnce(t *testing.T) {
	for _, fault := range []string{"store failure", "listing failure", "changed bytes", "conflict", "too large", "missing marker", "unconfirmed mount"} {
		t.Run(fault, func(t *testing.T) {
			sb := &memoryWriteSandbox{fakeSandbox: &fakeSandbox{}}
			h := newHarness(t, sb.fakeSandbox)
			h.prov.provisionHook = func(sandbox.Spec) (sandbox.Sandbox, error) { return sb, nil }
			if fault != "unconfirmed mount" {
				h.seedMemoryStore(t, memStoreID, "Notes")
			}
			h.refMemory(t, memStoreID, memMount, "read_write")
			data := "new content"
			switch fault {
			case "store failure":
				refuseTestMemoryVersions(t, h)
			case "listing failure":
				sb.afterWrite = func() { sb.listExit = 1 }
			case "changed bytes":
				sb.afterWrite = func() { sb.files[memMount+"/new.md"] = "unexpected" }
			case "conflict":
				sb.afterWrite = func() { h.seedMemory(t, memStoreID, "/new.md", "remote") }
			case "too large":
				data = strings.Repeat("x", memsync.MaxContentBytes+1)
			case "missing marker":
				sb.afterWrite = func() { delete(sb.files, memMount+"/"+memsync.MarkerName) }
			}
			uses := h.suspend(t, writeUse("earlier", "ok"), writeUse(memMount+"/new.md", data), writeUse("later", "ok"))
			h.stepOnce(t)
			got := h.toolResults(t)
			if len(got) != 3 || got[0].IsError || got[0].ToolUseID != uses[0].ID.String() || got[1].ToolUseID != uses[1].ID.String() || !got[1].IsError || !strings.Contains(resultText(got[1]), "memory changes could not be confirmed") {
				t.Fatalf("results: %+v", got)
			}
			if sb.writes != 1 {
				t.Fatalf("tool writes: %d", sb.writes)
			}
			if value, ok := h.memoryContent(t, memStoreID, "/new.md"); ok && value == data {
				t.Error("unexpected durable write despite failure")
			}
			if fault == "conflict" {
				if value, _ := h.memoryContent(t, memStoreID, "/new.md"); value != "remote" {
					t.Fatalf("conflicting head now %q", value)
				}
			}
			blocked := fault == "listing failure"
			if blocked && (!strings.Contains(resultText(got[2]), "did not run") || sb.files["/workspace/later"] != "") {
				t.Fatalf("ran a later tool without a current listing: %+v", got[2])
			}
			if got[2].ToolUseID != uses[2].ID.String() || got[2].IsError != blocked || sb.writes != 1 || h.liveOf(t, queue.ToolExec) != 0 {
				t.Fatalf("after continuing: writes=%d results=%+v", sb.writes, got)
			}
		})
	}
}

func TestMemoryEditAndShellSurviveSandboxReplacement(t *testing.T) {
	h, p := dockerRepoHarness(t)
	h.seedMemoryStore(t, memStoreID, "Notes")
	h.seedMemory(t, memStoreID, "/notes.md", "original")
	h.refMemory(t, memStoreID, memMount, "read_write")
	handler := api.NewHandler(h.pool, h.blobs, h.cipher, nil)
	key := apitest.OwnedKey(t, h.pool)
	ctx := fixtureWorkspace(t.Context())
	// Stand in for the model consuming its next turn before posting a call.
	nextTurn := func() {
		t.Helper()
		item, err := h.queue.Claim(ctx, queue.ModelTurn, time.Minute)
		if err != nil || item == nil {
			t.Fatalf("missing model turn: %v", err)
		}
		if err := h.queue.Complete(ctx, h.pool, item); err != nil {
			t.Fatal(err)
		}
	}
	count := 0
	run := func(call string) resultBody {
		t.Helper()
		use := h.suspend(t, call)[0]
		h.stepOnce(t)
		count++
		results := h.toolResults(t)
		if len(results) != count || results[count-1].ToolUseID != use.ID.String() {
			t.Fatalf("call %d: %+v", count, results)
		}
		return results[count-1]
	}
	calls := []string{`{"name":"edit","input":{"file_path":"/mnt/memory/notes/notes.md","old_string":"original","new_string":"edited"}}`,
		bash("printf ' via shell' >> " + memMount + "/notes.md"), readUse(memMount + "/notes.md")}
	for i, want := range []string{"edited", "edited via shell", "edited via shell"} {
		if i > 0 {
			if err := p.Reap(ctx, h.sid); err != nil {
				t.Fatal(err)
			}
			nextTurn()
			skipped := run(writeUse(memMount+"/blocked.md", "never"))
			if !skipped.IsError || !strings.Contains(resultText(skipped), "workspace was reset") {
				t.Fatalf("step %d: lost workspace was not reported: %+v", i, skipped)
			}
			if len(h.sessionErrors(t)) != i || h.liveOf(t, queue.ToolExec) != 0 || h.liveOf(t, queue.ModelTurn) != 0 {
				t.Fatal("missing notice or automatic replay after workspace loss")
			}
			if h.liveOf(t, queue.IdleOutputsHarvest) != 0 {
				h.stepOnce(t)
			}
			body := `{"events":[{"type":"user.message","content":[{"type":"text","text":"Continue with the saved memory."}]}]}`
			req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/sessions/"+h.sid.String()+"/events", strings.NewReader(body))
			req.Header.Set("x-api-key", key)
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("new message: %d %s", rec.Code, rec.Body.String())
			}
			nextTurn()
		}
		got := run(calls[i])
		if got.IsError {
			t.Fatalf("step %d: %s", i, resultText(got))
		}
		if v, _ := h.memoryContent(t, memStoreID, "/notes.md"); v != want {
			t.Errorf("step %d: store contains %q, want %q", i, v, want)
		}
		if i == 2 && !strings.Contains(resultText(got), want) {
			t.Errorf("read after replacement: %q", resultText(got))
		}
	}
	if _, ok := h.memoryContent(t, memStoreID, "/blocked.md"); ok {
		t.Error("a refused write was replayed")
	}
	if v := h.versionsOf(t, memStoreID, "/notes.md"); !slices.Equal(v, []string{"created/none", "modified/session_actor", "modified/session_actor"}) {
		t.Errorf("versions = %v", v)
	}
}

func TestUnconfirmedShellWritesReturnAnError(t *testing.T) {
	h, _ := dockerRepoHarness(t)
	h.seedMemoryStore(t, memStoreID, "Notes")
	h.refMemory(t, memStoreID, memMount, "read_write")
	refuseTestMemoryVersions(t, h)
	h.suspend(t, bash("echo once >> /workspace/count && echo changed > "+memMount+"/new.md"), readUse("/workspace/count"))
	h.stepOnce(t)
	got := h.toolResults(t)
	if len(got) != 2 || !got[0].IsError || !strings.Contains(resultText(got[0]), "memory changes could not be confirmed") {
		t.Fatalf("unconfirmed shell: %+v", got)
	}
	if got[1].IsError || strings.Count(resultText(got[1]), "once") != 1 {
		t.Fatalf("effects after continuing: %+v", got)
	}
}

// A failed command may have written memory first. If those bytes cannot
// be committed, both failures must reach the caller in the one answer.
func TestShellMemoryFailureKeepsCommandStatus(t *testing.T) {
	for _, tc := range []struct {
		name, status string
		refuse       bool
		result       sandbox.ExecResult
	}{
		{"stored", "exit code: 7", false, sandbox.ExecResult{ExitCode: 7, Stdout: "changed"}},
		{"refused", "exit code: 7", true, sandbox.ExecResult{ExitCode: 7, Stdout: "changed"}},
		{"timeout and refusal", "command timed out", true, sandbox.ExecResult{TimedOut: true, Stdout: "changed" + strings.Repeat("读", 40000)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, sb := materialized(t, "read_write")
			want := "late"
			if tc.refuse {
				refuseTestMemoryVersions(t, h)
				want = "hello"
			}
			id := h.suspend(t, bash("change-memory"))[0].ID
			runs := 0
			sb.execHook = func(req sandbox.ExecRequest) *sandbox.ExecResult {
				if !strings.Contains(req.Command, id.String()) {
					return nil
				}
				runs++
				sb.files[memMount+"/notes.md"] = "late"
				return &tc.result
			}
			h.stepOnce(t)
			got := h.toolResults(t)
			if runs != 1 || len(got) != 2 || got[1].ToolUseID != id.String() || !got[1].IsError {
				t.Fatalf("runs=%d results=%d", runs, len(got))
			}
			text := resultText(got[1])
			if !strings.Contains(text, "changed") || !strings.Contains(text, tc.status) ||
				strings.Contains(text, "memory changes could not be confirmed") != tc.refuse ||
				len(text) > toolset.MaxOutputBytes || strings.Contains(text, "\uFFFD") {
				t.Fatalf("lost command or memory error in %d bytes: %.80q", len(text), text)
			}
			if tc.result.TimedOut && !strings.Contains(text, "/tmp/tool_outputs/") {
				t.Fatal("lost the path to the complete command output")
			}
			if got, _ := h.memoryContent(t, memStoreID, "/notes.md"); got != want {
				t.Fatalf("stored %q, want %q", got, want)
			}
		})
	}
}

func TestMemoryVersionsAndAnswerRollBackTogetherOnLostLease(t *testing.T) {
	sb := &memoryWriteSandbox{fakeSandbox: &fakeSandbox{}}
	h := newHarness(t, sb.fakeSandbox)
	h.prov.provisionHook = func(sandbox.Spec) (sandbox.Sandbox, error) { return sb, nil }
	h.seedMemoryStore(t, memStoreID, "Notes")
	h.refMemory(t, memStoreID, memMount, "read_write")
	sb.afterWrite = func() {
		tag, err := h.pool.Exec(t.Context(), `UPDATE work_items SET lease_expires_at=lease_expires_at+interval '1 second' WHERE session_id=$1 AND kind='tool_exec' AND state='active'`, h.sid.String())
		if err != nil || tag.RowsAffected() != 1 {
			t.Fatalf("moving lease: %v, %v", tag, err)
		}
	}
	h.suspend(t, writeUse(memMount+"/new.md", "ran"))
	h.stepOnce(t)
	if sb.writes != 1 || sb.files[memMount+"/new.md"] != "ran" {
		t.Fatal("did not reach the memory write")
	}
	if n := len(h.toolResults(t)); n != 0 {
		t.Errorf("stale claimant published %d answers", n)
	}
	assertRefreshCount(t, h, 0)
	if n := len(h.versionsOf(t, memStoreID, "/new.md")); n != 0 {
		t.Errorf("stale claimant published %d versions", n)
	}
	if _, ok := h.memoryContent(t, memStoreID, "/new.md"); ok {
		t.Error("memory committed without an answer")
	}
	if h.liveOf(t, queue.ModelTurn) != 0 {
		t.Error("stale claimant woke the model")
	}
}

func TestMemoryFailureIsScopedToTheWrite(t *testing.T) {
	t.Run("ordinary", func(t *testing.T) { checkScopedFailure(t, false) })
	t.Run("after retry", func(t *testing.T) { checkScopedFailure(t, true) })
}
func checkScopedFailure(t *testing.T, retry bool) {
	t.Helper()
	h, sb := materialized(t, "read_write")
	if retry {
		// Only the first store needs another listing. Its failed local
		// upload does not leave a remote pull outstanding.
		calls := 0
		sb.execHook = func(req sandbox.ExecRequest) *sandbox.ExecResult {
			if mount, ok := hashTreeMount(req.Command); ok && mount == memMount {
				calls++
				if calls == 1 {
					return &sandbox.ExecResult{ExitCode: 1}
				}
			}
			return nil
		}
		t.Cleanup(func() {
			if calls < 2 {
				t.Errorf("listings=%d, expected a retry", calls)
			}
		})
	}
	const other = "memstore_01ARZ3NDEKTSV4RRFFQ69G5FAY"
	h.seedMemoryStore(t, other, "Other")
	if _, err := h.pool.Exec(t.Context(), `UPDATE sessions SET resources=resources||jsonb_build_array(
        jsonb_build_object('type','memory_store','memory_store_id',$2::text,'mount_path','/mnt/memory/other','access','read_write'))
        WHERE id=$1`, h.sid.String(), other); err != nil {
		t.Fatal(err)
	}
	refuseTestMemoryVersions(t, h)
	sb.files[memMount+"/uncommitted.md"] = "stays local"
	uses := h.suspend(t, writeUse("/mnt/memory/other/ok.md", "acknowledged"))
	h.stepOnce(t)
	results := h.toolResults(t)
	if n := len(results); n != 2 || results[n-1].ToolUseID != uses[0].ID.String() || results[n-1].IsError {
		t.Fatalf("results: %+v", results)
	}
	if got, _ := h.memoryContent(t, other, "/ok.md"); got != "acknowledged" {
		t.Fatalf("second store contains %q", got)
	}
	if _, ok := h.memoryContent(t, memStoreID, "/uncommitted.md"); ok {
		t.Error("failed store unexpectedly committed")
	}
}

// A pull-only deletion is intentionally ignored by the sync planner. A
// successful shell exit cannot certify a deletion if that store was just
// archived. Conflicts and refused bytes also leave no durable confirmation.
func TestShellMemoryChangesRequireConfirmation(t *testing.T) {
	for _, fault := range []string{"archive during delete", "rejected bytes", "remote conflict"} {
		t.Run(fault, func(t *testing.T) {
			h, sb := materialized(t, "read_write")
			uses := h.suspend(t, bash("change-memory"))
			ran := 0
			sb.execHook = func(req sandbox.ExecRequest) *sandbox.ExecResult {
				if !strings.Contains(req.Command, uses[0].ID.String()) {
					return nil
				}
				ran++
				switch fault {
				case "archive during delete":
					delete(sb.files, memMount+"/notes.md")
					if _, err := h.pool.Exec(t.Context(), `UPDATE memory_stores SET archived_at=now() WHERE id=$1`, memStoreID); err != nil {
						t.Fatal(err)
					}
				case "rejected bytes":
					sb.files[memMount+"/notes.md"] = strings.Repeat("x", memsync.MaxContentBytes+1)
				case "remote conflict":
					sb.files[memMount+"/new.md"] = "local"
					h.seedMemory(t, memStoreID, "/new.md", "remote")
				}
				return &sandbox.ExecResult{}
			}
			h.stepOnce(t)
			results := h.toolResults(t)
			if len(results) != 2 || results[1].ToolUseID != uses[0].ID.String() || !results[1].IsError || !strings.Contains(resultText(results[1]), "memory changes could not be confirmed") || ran != 1 {
				t.Fatalf("executions = %d, results = %+v", ran, results)
			}
			if got, _ := h.memoryContent(t, memStoreID, "/notes.md"); got != "hello" {
				t.Errorf("store after shell: %q", got)
			}
		})
	}
}

// The interrupt lands after the tool returned, while the executor is
// collecting the bytes for settlement. Its answer wins under the session lock.
func TestInterruptedMemoryResultDoesNotSettleLate(t *testing.T) {
	sb := &memoryHandoffSandbox{fakeSandbox: &fakeSandbox{}}
	h := newHarness(t, sb.fakeSandbox)
	h.prov.provisionHook = func(sandbox.Spec) (sandbox.Sandbox, error) { return sb, nil }
	h.seedMemoryStore(t, memStoreID, "Notes")
	h.refMemory(t, memStoreID, memMount, "read_write")
	child := h.childThread(t, "running")
	id := h.appendOn(t, child, domain.EventAgentToolUse, writeUse(memMount+"/notes.md", "late"))
	h.enqueueToolExec(t)
	sb.afterRead = func() {
		h.appendOn(t, child, domain.EventAgentToolResult,
			`{"tool_use_id":"`+id.String()+`","content":[{"type":"text","text":"`+events.InterruptResultText+`"}],"is_error":true}`)
	}
	h.stepOnce(t)
	if sb.afterRead != nil {
		t.Fatal("the interrupt never ran")
	}
	results := h.toolResults(t)
	if len(results) != 1 || results[0].ToolUseID != id.String() || resultText(results[0]) != events.InterruptResultText {
		t.Fatalf("expected only the interrupt result: %v", results)
	}
	if _, ok := h.memoryContent(t, memStoreID, "/notes.md"); ok {
		t.Error("committed the interrupted tool's bytes with a dropped answer")
	}
}

// A thread interrupt can settle the checked write during memory readback.
// A pending tail must not start a second sync in that same pass, even if
// every remaining call has already received an interrupt result.
func TestInterruptedMemoryStopsPreparedBatch(t *testing.T) {
	for _, tc := range []struct {
		name    string
		sibling bool
		shell   *sandbox.ExecResult
	}{
		{"same thread", false, nil},
		{"sibling", true, nil},
		{"failed shell", true, &sandbox.ExecResult{ExitCode: 7}},
		{"timed out shell", false, &sandbox.ExecResult{TimedOut: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sb := &memoryHandoffSandbox{fakeSandbox: &fakeSandbox{}}
			h := newHarness(t, sb.fakeSandbox)
			h.prov.provisionHook = func(sandbox.Spec) (sandbox.Sandbox, error) { return sb, nil }
			h.seedMemoryStore(t, memStoreID, "Notes")
			h.refMemory(t, memStoreID, memMount, "read_write")
			child := h.childThread(t, "running")
			use := writeUse(memMount+"/notes.md", "late")
			if tc.shell != nil {
				use = bash("change-memory")
			}
			first := h.appendOn(t, child, domain.EventAgentToolUse, use)
			if tc.shell != nil {
				sb.execHook = func(req sandbox.ExecRequest) *sandbox.ExecResult {
					if !strings.Contains(req.Command, first.String()) {
						return nil
					}
					sb.files[memMount+"/notes.md"] = "late"
					return tc.shell
				}
			}
			other := child
			if tc.sibling {
				other = h.childThread(t, "running")
			}
			last := h.appendOn(t, other, domain.EventAgentToolUse, writeUse("tail.txt", "done"))
			h.enqueueToolExec(t)

			handler := api.NewHandler(h.pool, h.blobs, h.cipher, nil)
			key := apitest.OwnedKey(t, h.pool)
			sb.afterRead = func() {
				body := `{"events":[{"type":"user.interrupt","session_thread_id":"` + child.String() + `"}]}`
				req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/sessions/"+h.sid.String()+"/events", strings.NewReader(body))
				req.Header.Set("x-api-key", key)
				req.Header.Set("Content-Type", "application/json")
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, req)
				if rec.Code != http.StatusOK {
					t.Fatalf("interrupt: %d %s", rec.Code, rec.Body.String())
				}
			}
			h.stepOnce(t)
			results := h.toolResults(t)
			if sb.afterRead != nil || len(results) == 0 || results[0].ToolUseID != first.String() ||
				!results[0].IsError || resultText(results[0]) != events.InterruptResultText {
				t.Fatalf("expected the interrupt to answer the write: %+v", results)
			}
			if _, ok := h.memoryContent(t, memStoreID, "/notes.md"); ok {
				t.Error("the interrupted pass published the dropped write")
			}
			if sb.files[memMount+"/notes.md"] != "late" || sb.files["/workspace/tail.txt"] != "" {
				t.Fatalf("unexpected sandbox contents at interrupt: %v", sb.files)
			}

			// A later run or reap still reconciles the live sandbox. Change
			// its contents first so that replaying the old write is visible.
			sb.files[memMount+"/notes.md"] = "newer"
			if other == child {
				if len(results) != 2 || results[1].ToolUseID != last.String() || !results[1].IsError ||
					resultText(results[1]) != events.InterruptResultText || h.liveOf(t, queue.ToolExec) != 0 {
					t.Fatalf("interrupted tail: %+v", results)
				}
				if err := h.exec.syncMemoryStandalone(t.Context(), h.pool, sb, h.sid); err != nil {
					t.Fatal(err)
				}
			} else {
				if len(results) != 1 || h.liveOf(t, queue.ToolExec) != 1 {
					t.Fatalf("sibling was not requeued: %+v", results)
				}
				h.stepOnce(t)
				results = h.toolResults(t)
				if len(results) != 2 || results[1].ToolUseID != last.String() || results[1].IsError ||
					sb.files["/workspace/tail.txt"] != "done" {
					t.Fatalf("sibling did not finish: %+v", results)
				}
			}
			if got, ok := h.memoryContent(t, memStoreID, "/notes.md"); !ok || got != "newer" {
				t.Fatalf("later sync got %q, want current sandbox content", got)
			}
		})
	}
}

// The watcher can see the interrupt after the write landed but before
// its transport returns. This timing skips the ordinary result path.
func TestInterruptedMemoryWriteWhileReturning(t *testing.T) {
	sb := &memoryWriteSandbox{fakeSandbox: &fakeSandbox{}}
	p := &fakeProvider{sb: sb.fakeSandbox}
	p.provisionHook = func(sandbox.Spec) (sandbox.Sandbox, error) { return sb, nil }
	h := newHarnessWith(t, p, Config{LeaseTTL: time.Second})
	h.seedMemoryStore(t, memStoreID, "Notes")
	h.refMemory(t, memStoreID, memMount, "read_write")
	child := h.childThread(t, "running")
	use := h.appendOn(t, child, domain.EventAgentToolUse, writeUse(memMount+"/new.md", "late"))
	h.enqueueToolExec(t)
	observed := false
	sb.duringWrite = func(ctx context.Context) {
		h.appendOn(t, child, domain.EventAgentToolResult, `{"tool_use_id":"`+use.String()+`","content":[{"type":"text","text":"`+events.InterruptResultText+`"}],"is_error":true}`)
		h.setThread(t, child, "idle", `{"type":"end_turn"}`)
		select {
		case <-ctx.Done():
			observed = true
		case <-time.After(5 * time.Second):
			t.Fatal("interrupted write was not cancelled")
		}
	}
	h.stepOnce(t)
	if results := h.toolResults(t); !observed || len(results) != 1 || resultText(results[0]) != events.InterruptResultText || sb.files[memMount+"/new.md"] != "late" {
		t.Fatalf("interrupted write: %v, observed %v", results, observed)
	}
	if _, ok := h.memoryContent(t, memStoreID, "/new.md"); ok {
		t.Fatal("interrupted bytes committed without a write result")
	}
}

func TestMemoryWritesThroughDirectoryLinks(t *testing.T) {
	for _, test := range []struct {
		name, use string
		reject    bool
	}{
		{"write", writeUse("notes/new.md", "changed"), true},
		{"edit", `{"name":"edit","input":{"file_path":"notes/new.md","old_string":"original","new_string":"changed"}}`, true},
		{"confirmed", writeUse("notes/new.md", "changed"), false},
	} {
		t.Run(test.name, func(t *testing.T) {
			h, p := dockerRepoHarness(t)
			h.seedMemoryStore(t, memStoreID, "Notes")
			h.seedMemory(t, memStoreID, "/new.md", "original")
			h.refMemory(t, memStoreID, memMount, "read_write")
			sb := adopt(t, p, h)
			if res, err := sb.Exec(t.Context(), sandbox.ExecRequest{Command: "ln -s " + memMount + " /workspace/notes"}); err != nil || res.ExitCode != 0 {
				t.Fatalf("link: %v %v", res, err)
			}
			if test.reject {
				refuseTestMemoryVersions(t, h)
			}
			uses := h.suspend(t, test.use, writeUse("later", "ok"))
			h.stepOnce(t)
			if got := readSandboxFile(t, sb, memMount+"/new.md"); got != "changed" {
				t.Fatalf("sandbox: %q", got)
			}
			want := "changed"
			if test.reject {
				want = "original"
			}
			if got, _ := h.memoryContent(t, memStoreID, "/new.md"); got != want {
				t.Fatalf("store = %q, want %q", got, want)
			}
			if got := h.toolResults(t); len(got) != 2 || got[0].ToolUseID != uses[0].ID.String() || got[0].IsError != test.reject || got[1].ToolUseID != uses[1].ID.String() || got[1].IsError {
				t.Fatalf("link write: %+v, want first is_error=%v then success", got, test.reject)
			}
		})
	}
}

type incompleteLanding struct {
	sandbox.Sandbox
	partial bool
}

func (s *incompleteLanding) WriteFiles(ctx context.Context, ws []sandbox.FileWrite) error {
	if !s.partial && len(ws) == 3 && ws[0].Path == memMount+"/old.md" && ws[2].Path == baselinePath(memStoreID) {
		if err := s.Sandbox.WriteFiles(ctx, ws[:1]); err != nil {
			return err
		}
		s.partial = true
		return errors.New("baseline write failed after materializing the memory")
	}
	return s.Sandbox.WriteFiles(ctx, ws)
}

func TestShellMemoryDeletionNeedsCompleteBaseline(t *testing.T) {
	for _, tc := range []struct {
		name                       string
		partial, loseDuringCommand bool
	}{
		{"lost during command", false, true},
		{"partial landing then lost during command", true, true},
		{"partial landing then successful retry", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			partial := tc.partial
			var wrapped *incompleteLanding
			h, p := wrappedRepoHarness(t, func(p sandbox.Provider) sandbox.Provider {
				if !partial {
					return p
				}
				return incompleteProvider{Provider: p, wrap: func(sb sandbox.Sandbox) sandbox.Sandbox {
					wrapped = &incompleteLanding{Sandbox: sb}
					return wrapped
				}}
			})
			h.seedMemoryStore(t, memStoreID, "Notes")
			h.seedMemory(t, memStoreID, "/old.md", "keep")
			h.refMemory(t, memStoreID, memMount, "read_write")
			command := "rm " + memMount + "/old.md"
			if tc.loseDuringCommand {
				command += " " + baselinePath(memStoreID)
			}
			h.suspend(t, bash(command+" && test ! -e "+memMount+"/old.md && printf removed >/workspace/deletion"))
			h.stepOnce(t)
			if partial && (wrapped == nil || !wrapped.partial) {
				t.Fatal("never interrupted materialization")
			}
			if got := readSandboxFile(t, adopt(t, p, h), "/workspace/deletion"); got != "removed" {
				t.Fatal("file was not removed")
			}
			if !tc.loseDuringCommand {
				// The retry must restore the missing baseline before the shell
				// starts. Its explicit deletion can now be confirmed exactly once.
				if _, ok := h.memoryContent(t, memStoreID, "/old.md"); ok || len(h.versionsOf(t, memStoreID, "/old.md")) != 2 {
					t.Fatal("retried landing did not allow the confirmed deletion")
				}
				if got := h.toolResults(t); len(got) != 1 || got[0].IsError {
					t.Fatalf("confirmed deletion: %v", got)
				}
				return
			}
			if data, ok := h.memoryContent(t, memStoreID, "/old.md"); !ok || data != "keep" {
				t.Fatalf("unverified deletion changed store: %q", data)
			}
			if got := h.toolResults(t); len(got) != 1 || !got[0].IsError || !strings.Contains(resultText(got[0]), "could not be confirmed") {
				t.Fatalf("unconfirmed deletion: %v", got)
			}
		})
	}
}

type incompleteProvider struct {
	sandbox.Provider
	wrap func(sandbox.Sandbox) sandbox.Sandbox
}

func (p incompleteProvider) Provision(ctx context.Context, spec sandbox.Spec) (sandbox.Sandbox, error) {
	sb, err := p.Provider.Provision(ctx, spec)
	if err != nil {
		return nil, err
	}
	return p.wrap(sb), nil
}

func TestReclaimedShellDoesNotRepeatMemoryWrite(t *testing.T) {
	h, p := dockerRepoHarness(t)
	h.seedMemoryStore(t, memStoreID, "Notes")
	h.refMemory(t, memStoreID, memMount, "read_write")
	sb := adopt(t, p, h)
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	use := h.suspend(t, bash("printf X >> /workspace/counter; printf Y >> "+memMount+"/new.md; until [ -e /workspace/release ]; do sleep 0.04; done"))
	done := make(chan error, 1)
	go func() {
		defer close(done)
		_, err := h.exec.step(ctx)
		done <- err
	}()
	defer func() {
		cancel()
		for range done {
		}
	}()
	for {
		if v, e := sb.ReadFile(ctx, memMount+"/new.md"); e == nil && string(v) == "Y" {
			break
		}
		select {
		case e := <-done:
			t.Fatalf("command ended early %v", e)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(40 * time.Millisecond):
		}
	}
	tag, err := h.pool.Exec(ctx, `UPDATE work_items SET lease_expires_at=lease_expires_at+interval '1 second' WHERE session_id=$1 AND kind='tool_exec' AND state='active'`, h.sid.String())
	if err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("move lease: %v %v", tag, err)
	}
	if err = sb.WriteFile(ctx, "/workspace/release", []byte("ok")); err != nil {
		t.Fatal(err)
	}
	if err = <-done; err != nil {
		t.Fatal(err)
	}
	if _, _, ok := h.resultFor(t, use[0].ID); ok {
		t.Fatal("stale answer published")
	}
	if _, ok := h.memoryContent(t, memStoreID, "/new.md"); ok {
		t.Fatal("stale write published")
	}
	tag, err = h.pool.Exec(ctx, `UPDATE work_items SET lease_expires_at=now()-interval '1 second' WHERE session_id=$1 AND kind='tool_exec' AND state='active'`, h.sid.String())
	if err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("expire lease: %v %v", tag, err)
	}
	h.stepOnce(t)
	count := readSandboxFile(t, sb, "/workspace/counter")
	durable, ok := h.memoryContent(t, memStoreID, "/new.md")
	got := h.toolResults(t)
	if len(got) != 1 || got[0].ToolUseID != use[0].ID.String() {
		t.Fatalf("missing unique answer after reclaim: %+v", got)
	}
	versions := h.versionsOf(t, memStoreID, "/new.md")
	if count != "X" || ok || len(versions) != 0 || !got[0].IsError || !strings.Contains(resultText(got[0]), "unknown") || h.liveOf(t, queue.ModelTurn) != 0 {
		t.Fatalf("reclaim: count=%q memory=%q versions=%d error=%v text=%q turns=%d", count, durable, len(versions), got[0].IsError, resultText(got[0]), h.liveOf(t, queue.ModelTurn))
	}
}

func TestMemoryPassKeepsMovedUploadAbsent(t *testing.T) {
	h, p := dockerRepoHarness(t)
	h.seedMemoryStore(t, memStoreID, "Notes")
	h.refMemory(t, memStoreID, memMount, "read_write")
	h.seedFile(t, "file_move", "content")
	const path = "/mnt/session/uploads/input.txt"
	if _, err := h.pool.Exec(t.Context(), `UPDATE sessions SET resources=resources||jsonb_build_array(
        jsonb_build_object('type','file','file_id','file_move','mount_path',$2::text))
        WHERE id=$1`, h.sid, path); err != nil {
		t.Fatal(err)
	}
	h.suspend(t, bash("mv "+path+" /workspace/saved.txt && echo changed > "+memMount+"/note.md"), bash("test ! -e "+path))
	h.stepOnce(t)
	if h.liveOf(t, queue.ToolExec) > 0 {
		h.stepOnce(t)
	}
	if results := h.toolResults(t); len(results) != 2 || results[0].IsError || results[1].IsError {
		t.Fatalf("upload was restored between tools: %+v", results)
	}
	if got := readSandboxFile(t, adopt(t, p, h), "/workspace/saved.txt"); got != "content" {
		t.Fatalf("saved: %q", got)
	}
	if got, _ := h.memoryContent(t, memStoreID, "/note.md"); got != "changed\n" {
		t.Fatalf("memory: %q", got)
	}
}

func TestMemoryAliasPointingOutOfStoreWritesOrdinaryFile(t *testing.T) {
	h, p := dockerRepoHarness(t)
	h.seedMemoryStore(t, memStoreID, "Notes")
	h.refMemory(t, memStoreID, memMount, "read_write")
	h.suspend(t, bash("mkdir /workspace/plain && ln -s /workspace/plain "+memMount+"/link"),
		writeUse(memMount+"/link/out.txt", "normal"))
	h.stepOnce(t)
	if h.liveOf(t, queue.ToolExec) > 0 {
		h.stepOnce(t)
	}
	results := h.toolResults(t)
	if len(results) != 2 || results[1].IsError {
		t.Fatalf("an ordinary write must not need a store receipt: %+v", results)
	}
	if got := readSandboxFile(t, adopt(t, p, h), "/workspace/plain/out.txt"); got != "normal" {
		t.Errorf("physical path: %q", got)
	}
	if _, ok := h.memoryContent(t, memStoreID, "/link/out.txt"); ok {
		t.Fatal("ordinary file pushed to store")
	}
}

type inspectMemoryApply struct {
	*memoryWriteSandbox
	atPull func()
}

func (s *inspectMemoryApply) WriteFiles(ctx context.Context, writes []sandbox.FileWrite) error {
	for _, w := range writes {
		if w.Path == memMount+"/other.md" && string(w.Data) == "remote" && s.atPull != nil {
			s.atPull()
			s.atPull = nil
		}
	}
	return s.fakeSandbox.WriteFiles(ctx, writes)
}

func TestMemoryApplyHoldsClaimUntilPullLands(t *testing.T) {
	sb := &inspectMemoryApply{memoryWriteSandbox: &memoryWriteSandbox{fakeSandbox: &fakeSandbox{}}}
	h := newHarness(t, sb.fakeSandbox)
	h.prov.provisionHook = func(sandbox.Spec) (sandbox.Sandbox, error) { return sb, nil }
	h.seedMemoryStore(t, memStoreID, "Notes")
	h.refMemory(t, memStoreID, memMount, "read_write")
	sb.afterWrite = func() { h.seedMemory(t, memStoreID, "/other.md", "remote") }
	sb.atPull = func() {
		// A replacement may own an expired lease. It must wait at
		// provisioning until the old filesystem write has returned.
		var same, other bool
		key := sessionLockKey(h.sid)
		if err := h.pool.QueryRow(t.Context(), `SELECT pg_try_advisory_xact_lock($1), pg_try_advisory_xact_lock($2)`, key, key^1).Scan(&same, &other); err != nil || same || !other {
			t.Fatalf("sandbox apply locks: same=%v other=%v err=%v", same, other, err)
		}
		if got, _ := h.memoryContent(t, memStoreID, "/new.md"); got != "first" || len(h.toolResults(t)) != 1 {
			t.Fatal("write and result not committed before apply")
		}
		if next, err := queue.New(h.pool).Claim(t.Context(), queue.ToolExec, time.Minute); err != nil || next != nil {
			t.Fatalf("another executor can claim the tail while the old pull is still applying: %+v %v", next, err)
		}
	}
	h.suspend(t, writeUse(memMount+"/new.md", "first"), writeUse(memMount+"/other.md", "second"))
	h.stepOnce(t)
	if sb.atPull != nil {
		t.Fatal("missing staged pull")
	}
	if h.liveOf(t, queue.ToolExec) > 0 {
		h.stepOnce(t)
	}
	if got, _ := h.memoryContent(t, memStoreID, "/other.md"); got != "second" || sb.files[memMount+"/other.md"] != "second" {
		t.Fatalf("store=%q local=%q", got, sb.files[memMount+"/other.md"])
	}
	if got := h.toolResults(t); len(got) != 2 || got[0].IsError || got[1].IsError {
		t.Fatalf("results: %+v", got)
	}
}
