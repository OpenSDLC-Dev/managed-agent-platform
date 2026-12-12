package executor

import (
	"context"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/events"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/memsync"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/queue"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sandbox"
)

// The next command fails after replacing a just-written file. A read after
// the fault would capture the wrong bytes, or nothing on a lost sandbox.
func TestAcknowledgedMemorySurvivesLaterFaultAndSandboxLoss(t *testing.T) {
	sb := &fakeSandbox{failPath: "faulty.txt", faultPlants: map[string]string{memMount + "/MEMORY.md": "unconfirmed"}}
	h := newHarness(t, sb)
	h.seedMemoryStore(t, memStoreID, "Notes")
	h.refMemory(t, memStoreID, memMount, "read_write")
	uses := h.suspend(t, writeUse(memMount+"/MEMORY.md", "confirmed"), writeUse("faulty.txt", "x"))
	h.stepOnce(t)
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
	h.stepOnce(t)
	if sb.files[memMount+"/MEMORY.md"] != "unconfirmed" || h.liveOf(t, queue.ToolExec) != 1 || h.liveOf(t, queue.ModelTurn) != 0 {
		t.Fatal("second tool did not fault over the pending work")
	}
	if got, _ := h.memoryContent(t, memStoreID, "/MEMORY.md"); got != "confirmed" {
		t.Errorf("after fault, durable content was %q", got)
	}
	h.prov.sb = &fakeSandbox{}
	if _, err := h.pool.Exec(t.Context(), `UPDATE work_items SET lease_expires_at=now()-interval '1 second' WHERE session_id=$1 AND kind='tool_exec'`, h.sid.String()); err != nil {
		t.Fatal(err)
	}
	h.stepOnce(t)
	if got := h.prov.sb.files[memMount+"/MEMORY.md"]; got != "confirmed" {
		t.Errorf("new sandbox content = %q", got)
	}
	if got := h.versionsOf(t, memStoreID, "/MEMORY.md"); !slices.Equal(got, []string{"created/session_actor"}) {
		t.Errorf("versions: %v", got)
	}
	if results := h.toolResults(t); len(results) != 2 || results[1].ToolUseID != uses[1].ID.String() || results[1].IsError {
		t.Fatalf("results after reclaim: %+v", results)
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
	if err := h.exec.syncMemoryStandalone(t.Context(), sb, h.sid); err != nil {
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
			if err := h.exec.syncMemoryStandalone(t.Context(), handoff, h.sid); err != nil {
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
	writes     int
	afterWrite func()
}

func (s *memoryWriteSandbox) WriteFile(ctx context.Context, p string, data []byte) error {
	if err := s.fakeSandbox.WriteFile(ctx, p, data); err != nil {
		return err
	}
	if p == memMount+"/new.md" {
		s.writes++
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
			h.seedMemoryStore(t, memStoreID, "Notes")
			h.refMemory(t, memStoreID, memMount, "read_write")
			data := "new content"
			switch fault {
			case "store failure":
				refuseTestMemoryVersions(t, h)
			case "unconfirmed mount":
				sb.unframedNext = 1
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
			if len(got) != 2 || got[0].IsError || got[0].ToolUseID != uses[0].ID.String() || got[1].ToolUseID != uses[1].ID.String() || !got[1].IsError || !strings.Contains(resultText(got[1]), "memory changes could not be confirmed") {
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
			h.stepOnce(t)
			got = h.toolResults(t)
			if len(got) != 3 || got[2].ToolUseID != uses[2].ID.String() || got[2].IsError || sb.writes != 1 || h.liveOf(t, queue.ToolExec) != 0 {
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
	uses := h.suspend(t, `{"name":"edit","input":{"file_path":"/mnt/memory/notes/notes.md","old_string":"original","new_string":"edited"}}`,
		bash("printf ' via shell' >> "+memMount+"/notes.md"), readUse(memMount+"/notes.md"))
	for i, want := range []string{"edited", "edited via shell", "edited via shell"} {
		h.stepOnce(t)
		got := h.toolResults(t)
		if len(got) != i+1 || got[i].ToolUseID != uses[i].ID.String() || got[i].IsError {
			t.Fatalf("step %d: %+v", i, got)
		}
		if v, _ := h.memoryContent(t, memStoreID, "/notes.md"); v != want {
			t.Errorf("step %d: store contains %q, want %q", i, v, want)
		}
		if i == 2 {
			if !strings.Contains(resultText(got[i]), want) {
				t.Errorf("read after replacement: %q", resultText(got[i]))
			}
		} else if err := p.Reap(t.Context(), h.sid); err != nil {
			t.Fatal(err)
		}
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
	if len(got) != 1 || !got[0].IsError || !strings.Contains(resultText(got[0]), "memory changes could not be confirmed") {
		t.Fatalf("unconfirmed shell: %+v", got)
	}
	h.stepOnce(t)
	got = h.toolResults(t)
	if len(got) != 2 || got[1].IsError || strings.Count(resultText(got[1]), "once") != 1 {
		t.Fatalf("effects after continuing: %+v", got)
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
	h, sb := materialized(t, "read_write")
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
