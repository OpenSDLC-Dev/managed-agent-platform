package executor

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/queue"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sandbox"
)

type refreshSandbox struct {
	*memoryWriteSandbox
	failures, attempts, reads int
	beforeApply               func()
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
		if w.Path == memMount+"/other.md" && string(w.Data) == "new" && s.failRefresh() {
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
	}{
		{"pull once", false, false, 1}, {"remove once", true, false, 1}, {"pull twice", false, false, 2}, {"remove twice", true, false, 2},
		{"reclaimed and refreshed", false, true, 1}, {"reclaimed and still stale", false, true, 3},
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
			if sb.attempts != max(tc.failures, 2) || h.liveOf(t, queue.ToolExec) != 0 || h.liveOf(t, queue.ModelTurn) != 1 {
				t.Fatalf("apply attempts=%d results=%+v", sb.attempts, results)
			}
			if tc.failures >= 2 {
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

func TestMemoryFileCheckpointsSkipUnrelatedMounts(t *testing.T) {
	sb := &memoryWriteSandbox{fakeSandbox: &fakeSandbox{}}
	h := newHarness(t, sb.fakeSandbox)
	h.prov.provisionHook = func(sandbox.Spec) (sandbox.Sandbox, error) { return sb, nil }
	h.seedMemoryStore(t, memStoreID, "Notes")
	h.refMemory(t, memStoreID, memMount, "read_write")
	const other = "memstore_01ARZ3NDEKTSV4RRFFQ69G5FAY"
	h.seedMemoryStore(t, other, "Other")
	if _, err := h.pool.Exec(t.Context(), `UPDATE sessions SET resources=resources||jsonb_build_array(
        jsonb_build_object('type','memory_store','memory_store_id',$2::text,'mount_path','/mnt/memory/other','access','read_write'))
        WHERE id=$1`, h.sid.String(), other); err != nil {
		t.Fatal(err)
	}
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
