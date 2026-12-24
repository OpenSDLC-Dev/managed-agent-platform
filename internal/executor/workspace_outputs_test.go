package executor

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/pgtest"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/queue"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sandbox"
)

func lostReport(t *testing.T) (*harness, *fakeSandbox, func()) {
	t.Helper()
	sb := &fakeSandbox{files: map[string]string{outputsDir + "/old.txt": "previous report"}}
	h := newHarness(t, sb)
	h.prov.markRunning(h.sid)
	h.enqueueIdleHarvest(t)
	h.stepOnce(t)
	before := h.fileRows(t)
	if len(before) != 1 {
		t.Fatal("missing initial report")
	}
	if err := observeInstance(fixtureWorkspace(t.Context()), h.pool, h.sid, "previous-instance"); err != nil {
		t.Fatal(err)
	}
	pgtest.SetSessionStatus(t, h.pool, h.sid, "running")
	sb.files = map[string]string{}
	return h, sb, func() {
		t.Helper()
		rows := h.fileRows(t)
		if len(rows) != 1 || rows[0].id != before[0].id || h.blobBytes(t, rows[0].id) != "previous report" || len(h.pendingKeys(t)) != 0 {
			t.Fatalf("published download changed before a successful tool: %v", rows)
		}
	}
}

func TestWorkspaceResetHoldsDownloads(t *testing.T) {
	for _, mode := range []string{"grading", "tool", "text only", "lost again", "failed read"} {
		t.Run(mode, func(t *testing.T) {
			ctx := fixtureWorkspace(t.Context())
			h, sb, checkReport := lostReport(t)
			grade := func() {
				h.seedOutcome(t, domain.OutcomeResultEvaluating)
				h.enqueueHarvest(t)
			}
			if mode == "tool" {
				h.suspend(t, writeUse("blocked", "must not run"))
			} else {
				grade()
			}
			step := func() {
				t.Helper()
				h.stepOnce(t)
				if h.liveHarvests(t) != 0 {
					h.stepOnce(t)
				}
			}
			checkPause := func(want int) {
				t.Helper()
				var paused bool
				var state, result string
				err := h.pool.QueryRow(ctx, `SELECT s.status,COALESCE(s.outcome_evaluations->0->>'result',''), tr.awaiting_tool_message
                    FROM sessions s JOIN session_threads tr ON tr.session_id=s.id WHERE s.id=$1`, h.sid).Scan(&state, &result, &paused)
				if err != nil {
					t.Fatal(err)
				}
				if !paused || state != "idle" || mode != "tool" && result != "running" || h.liveOf(t, queue.ModelTurn) != 0 || h.liveOf(t, queue.ToolExec) != 0 || h.liveHarvests(t) != 0 || sb.writes != 0 {
					t.Fatalf("pause=%t state=%s outcome=%s writes=%d", paused, state, result, sb.writes)
				}
				notices := h.sessionErrors(t)
				if len(notices) != want || !strings.Contains(string(notices[want-1].Body), "downloads may be out of date") {
					t.Fatalf("reset notices %v", notices)
				}
				var notice struct {
					Error struct {
						RetryStatus struct{ Type string } `json:"retry_status"`
					}
				}
				if err := json.Unmarshal(notices[want-1].Body, &notice); err != nil || notice.Error.RetryStatus.Type != "exhausted" {
					t.Fatalf("expected a recoverable pause: %s (%v)", notices[want-1].Body, err)
				}
				checkReport()
			}
			step()
			checkPause(1)
			h.sendLookupEvent(t, `{"type":"user.message","content":[{"type":"text","text":"Make a fresh report"}]}`)
			checkReport()
			finishReportTurn(t, h)
			switch mode {
			case "text only":
				grade()
				step()
				checkPause(2)
				return
			case "lost again":
				if _, err := h.pool.Exec(ctx, `UPDATE session_sandbox_instances SET instance_id='lost-again' WHERE session_id=$1`, h.sid); err != nil {
					t.Fatal(err)
				}
			case "failed read":
				h.suspend(t, readUse("missing"))
				step()
				if results := h.toolResults(t); len(results) != 1 || !results[0].IsError {
					t.Fatal("expected a failed read")
				}
				h.enqueueIdleHarvest(t)
				step()
				checkReport()
				return
			}
			h.suspend(t, writeUse(outputsDir+"/fresh.txt", "fresh report"))
			step()
			if mode == "lost again" {
				checkPause(2)
				return
			}
			h.enqueueIdleHarvest(t)
			step()
			rows := h.fileRows(t)
			if len(rows) != 1 || h.blobBytes(t, rows[0].id) != "fresh report" || sb.writes != 1 {
				t.Fatalf("expected replacement report, rows=%v writes=%d", rows, sb.writes)
			}
		})
	}
}

func TestWorkspaceResetAcknowledgesQueuedInput(t *testing.T) {
	ctx := fixtureWorkspace(t.Context())
	for _, queued := range []bool{false, true} {
		h, _, checkReport := lostReport(t)
		h.seedOutcome(t, domain.OutcomeResultEvaluating)
		h.enqueueHarvest(t)
		want := 0
		if queued {
			h.sendLookupEvent(t, `{"type":"user.message","content":[{"type":"text","text":"also add a chart"}]}`)
			want++
		}
		h.stepOnce(t)
		checkReport()
		notices := h.sessionErrors(t)
		if len(notices) != 1 || strings.Contains(string(notices[0].Body), "will process it with your next message") != queued {
			t.Fatalf("queued=%v, notices=%v", queued, notices)
		}
		check := func(paused bool, turns int) {
			t.Helper()
			var waiting bool
			var pending int
			err := h.pool.QueryRow(ctx, `SELECT t.awaiting_tool_message,
				(SELECT count(*) FROM events WHERE session_id=s.id AND type='user.message' AND processed_at IS NULL)
				FROM sessions s JOIN session_threads t ON t.session_id=s.id
				WHERE s.id=$1 AND s.outcome_evaluations->0->>'result'='running'`, h.sid).Scan(&waiting, &pending)
			if err != nil || waiting != paused || pending != want || h.liveOf(t, queue.ModelTurn) != turns {
				t.Fatalf("pending=%d want=%d paused=%v turns=%d err=%v", pending, want, waiting, h.liveOf(t, queue.ModelTurn), err)
			}
		}
		check(true, 0)
		h.sendLookupEvent(t, `{"type":"user.message","content":[{"type":"text","text":"rebuild the report"}]}`)
		want++
		check(false, 1)
		checkReport()
	}
}

func TestWorkspaceGradingLeaseTransfer(t *testing.T) {
	ctx := fixtureWorkspace(t.Context())
	h, sb, checkReport := lostReport(t)
	h.seedOutcome(t, domain.OutcomeResultEvaluating)
	h.enqueueHarvest(t)
	first, err := h.queue.Claim(ctx, queue.OutputsHarvest, time.Minute)
	if err != nil || first == nil {
		t.Fatalf("claim grading harvest: %v", err)
	}
	var next *queue.Item
	h.prov.provisionHook = func(sandbox.Spec) (sandbox.Sandbox, error) {
		next = h.forceReclaim(t, first)
		return sb, nil
	}
	err = h.exec.processHarvest(ctx, first)
	h.prov.provisionHook = nil
	if !errors.Is(err, queue.ErrLeaseLost) || next == nil {
		t.Fatalf("stale harvest: %v", err)
	}
	if len(h.sessionErrors(t)) != 0 || h.liveOf(t, queue.ModelTurn) != 0 {
		t.Fatal("stale holder settled the evaluation")
	}
	if err := h.exec.processHarvest(ctx, next); err != nil {
		t.Fatal(err)
	}
	if h.liveOf(t, queue.ModelTurn) != 0 || h.liveHarvests(t) != 0 {
		t.Fatal("grading cannot use a previous report after workspace loss")
	}
	checkReport()
}

func TestWorkspaceOutputsRequireConfirmedMemoryWrite(t *testing.T) {
	for _, fault := range []string{"store", "listing", "conflict", "success", "prior-success"} {
		t.Run(fault, func(t *testing.T) {
			ctx := fixtureWorkspace(t.Context())
			sb := &memoryWriteSandbox{fakeSandbox: &fakeSandbox{}}
			h := newHarness(t, sb.fakeSandbox)
			h.prov.provisionHook = func(sandbox.Spec) (sandbox.Sandbox, error) { return sb, nil }
			h.seedMemoryStore(t, memStoreID, "Notes")
			h.refMemory(t, memStoreID, memMount, "read_write")
			if err := observeInstance(ctx, h.pool, h.sid, sb.InstanceID()); err != nil {
				t.Fatal(err)
			}
			tag, err := h.pool.Exec(ctx, "UPDATE session_sandbox_instances SET output_state='needs_tool' WHERE session_id=$1", h.sid.String())
			if err != nil || tag.RowsAffected() != 1 {
				t.Fatal("hold", err)
			}
			switch fault {
			case "store", "prior-success":
				refuseTestMemoryVersions(t, h)
			case "listing":
				sb.afterWrite = func() { sb.listExit = 1 }
			case "conflict":
				sb.afterWrite = func() { h.seedMemory(t, memStoreID, "/new.md", "remote") }
			}
			calls := []string{writeUse(memMount+"/new.md", "new content")}
			if fault == "prior-success" {
				calls = append([]string{writeUse("earlier", "ok")}, calls...)
			}
			h.suspend(t, calls...)
			h.stepOnce(t)
			got := h.toolResults(t)
			if len(got) != len(calls) || sb.writes != 1 {
				t.Fatalf("answers=%d writes=%d", len(got), sb.writes)
			}
			last := got[len(got)-1]
			if last.IsError != (fault != "success") || last.IsError && !strings.Contains(resultText(last), "memory changes could not be confirmed") {
				t.Fatalf("unexpected tool status %t", last.IsError)
			}
			want := "needs_tool"
			if fault == "success" || fault == "prior-success" {
				want = "needs_harvest"
			}
			checkOutputState(t, h, want)
		})
	}
}

func TestLostWorkspaceGradingNeedsFreshSnapshot(t *testing.T) {
	for _, mode := range []string{"complete", "image startup", "no store"} {
		t.Run(mode, func(t *testing.T) {
			h, sb, check := lostReport(t)
			h.suspend(t, writeUse("blocked", "must not run"))
			h.stepOnce(t)
			if h.liveHarvests(t) > 0 {
				h.stepOnce(t)
			}
			check()
			h.sendLookupEvent(t, `{"type":"user.message","content":[{"type":"text","text":"Make a new report"}]}`)
			finishReportTurn(t, h)
			h.suspend(t, writeUse(outputsDir+"/new.txt", "replacement"))
			h.stepOnce(t)
			if results := h.toolResults(t); len(results) != 2 || results[1].IsError {
				t.Fatal("new tool failed")
			}
			finishReportTurn(t, h)
			check()
			checkOutputState(t, h, "needs_harvest")
			store := h.exec.blobs
			switch mode {
			case "image startup":
				sb.execErr = &sandbox.StartupOutputError{What: "the command's exit record", Ran: true}
				sb.execErrOn = "globstar"
			case "no store":
				h.exec.blobs = nil
			}
			grade := func() {
				t.Helper()
				h.seedOutcome(t, domain.OutcomeResultEvaluating)
				h.enqueueHarvest(t)
				h.stepOnce(t)
				if h.liveHarvests(t) != 0 {
					t.Fatal("live grading harvest left")
				}
			}
			grade()
			if mode != "complete" {
				check()
				checkOutputState(t, h, "needs_harvest")
				if turns := h.liveOf(t, queue.ModelTurn); turns != 0 || len(h.sessionErrors(t)) != 2 {
					t.Fatalf("grading queued with previous workspace files: turns=%d notices=%d", turns, len(h.sessionErrors(t)))
				}
				sb.execErr = nil
				h.exec.blobs = store
				h.sendLookupEvent(t, `{"type":"user.message","content":[{"type":"text","text":"Try grading again"}]}`)
				finishReportTurn(t, h)
				grade()
			}
			rows := h.fileRows(t)
			if h.liveOf(t, queue.ModelTurn) != 1 || len(rows) != 1 || h.blobBytes(t, rows[0].id) != "replacement" || sb.writes != 1 {
				t.Fatal("expected one new snapshot and one grading turn, without replaying the tool")
			}
			checkOutputState(t, h, "current")
		})
	}
}

func finishReportTurn(t *testing.T, h *harness) {
	t.Helper()
	ctx := fixtureWorkspace(t.Context())
	item, err := h.queue.Claim(ctx, queue.ModelTurn, time.Minute)
	if err != nil || item == nil {
		t.Fatalf("expected model turn: %v", err)
	}
	if err := h.queue.Complete(ctx, h.pool, item); err != nil {
		t.Fatal(err)
	}
}

func checkOutputState(t *testing.T, h *harness, want string) {
	t.Helper()
	var state string
	if err := h.pool.QueryRow(t.Context(), "SELECT output_state FROM session_sandbox_instances WHERE session_id=$1", h.sid.String()).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != want {
		t.Fatalf("output state %q, want %q", state, want)
	}
}

// The idle item and a later grading request share one slot. A previous
// holder may have lost its lease before delivering a reset notice, or
// the new workspace may have vanished before its first successful harvest.
func TestGradingRefreshesWorkspaceBeforeNotice(t *testing.T) {
	for _, tc := range []struct {
		state   string
		pending bool
	}{
		{"current", true},
		{"needs_tool", true},
		{"needs_tool", false},
		{"needs_harvest", false},
	} {
		exercise := func(t *testing.T, via, storage, loss string) {
			t.Helper()
			ctx := fixtureWorkspace(t.Context())
			h, sb, check := lostReport(t)
			if _, err := h.pool.Exec(ctx, "UPDATE session_sandbox_instances SET reset_pending=$2, output_state=$3 WHERE session_id=$1", h.sid, tc.pending, tc.state); err != nil {
				t.Fatal(err)
			}
			if loss == "missing" {
				h.prov.mu.Lock()
				h.prov.running = nil
				h.prov.owned = nil
				h.prov.mu.Unlock()
			}
			original := h.exec.blobs
			if storage == "absent" {
				h.exec.blobs = nil
			}
			if via == "takeover" {
				h.enqueueIdleHarvest(t)
				pgtest.SetSessionStatus(t, h.pool, h.sid, "running")
			}
			h.seedOutcome(t, domain.OutcomeResultEvaluating)
			h.enqueueHarvest(t)
			if h.liveHarvests(t) != 1 {
				t.Fatal("expected a single harvest slot")
			}
			h.stepOnce(t)
			if h.liveHarvests(t) != 0 {
				if via != "takeover" || !h.chainGradingOf(t) || len(h.sessionErrors(t)) != 0 || h.liveOf(t, queue.ModelTurn) != 0 {
					t.Fatal("expected a handoff before grading or notifying")
				}
				check()
				h.stepOnce(t)
			}
			check()
			if n := len(h.sessionErrors(t)); n != 1 || h.liveOf(t, queue.ModelTurn) != 0 || h.liveHarvests(t) != 0 || sb.writes != 0 {
				t.Fatalf("expected a single pause before grading, notices=%d", n)
			}
			if storage == "absent" && h.prov.provisions != 0 {
				t.Fatal("created a workspace without storage")
			}
			checkOutputState(t, h, "needs_tool")
			h.exec.blobs = original
			h.sendLookupEvent(t, `{"type":"user.message","content":[{"type":"text","text":"Create replacement"}]}`)
			finishReportTurn(t, h)
			h.suspend(t, writeUse("fresh", "ok"))
			h.stepOnce(t)
			if n := len(h.sessionErrors(t)); n != 1 || sb.writes != 1 {
				t.Fatalf("first new message: notices=%d writes=%d", n, sb.writes)
			}
			checkOutputState(t, h, "needs_harvest")
			check()
		}
		name := tc.state
		if tc.pending {
			name += "-pending"
		}
		for _, via := range []string{"direct", "takeover"} {
			for _, storage := range []string{"configured", "absent"} {
				for _, loss := range []string{"missing", "replacement"} {
					t.Run(name+"/"+via+"/"+storage+"/"+loss, func(t *testing.T) {
						exercise(t, via, storage, loss)
					})
				}
			}
		}
	}
}

func TestGradeChecksWorkspaceEvenWithoutStorage(t *testing.T) {
	for _, mode := range []string{"replaced", "missing", "legacy missing", "pending missing", "pending replacement", "pending unassigned", "same", "stopped", "ready"} {
		t.Run(mode, func(t *testing.T) {
			ctx := fixtureWorkspace(t.Context())
			h, sb, check := lostReport(t)
			storage := h.exec.blobs
			h.exec.blobs = nil
			if mode == "missing" || mode == "legacy missing" || mode == "pending missing" || mode == "stopped" || mode == "ready" {
				h.prov.mu.Lock()
				h.prov.owned = nil
				h.prov.running = nil
				if mode == "stopped" {
					h.prov.owned = []domain.ID{h.sid}
				}
				h.prov.mu.Unlock()
			}
			if strings.HasPrefix(mode, "pending ") {
				// A previous claimant saw a reset but did not deliver its notice.
				if _, err := h.pool.Exec(ctx, "UPDATE session_sandbox_instances SET reset_pending=true WHERE session_id=$1", h.sid); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "legacy missing" || mode == "pending unassigned" {
				if _, err := h.pool.Exec(ctx, "UPDATE session_sandbox_instances SET instance_id=NULL WHERE session_id=$1", h.sid); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "same" || mode == "stopped" {
				if _, err := h.pool.Exec(ctx, "UPDATE session_sandbox_instances SET instance_id=$2 WHERE session_id=$1", h.sid, sb.InstanceID()); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "ready" {
				if _, err := h.pool.Exec(ctx, "INSERT INTO session_checkpoints(session_id,state,blob_key) VALUES ($1,'ready','available-checkpoint')", h.sid); err != nil {
					t.Fatal(err)
				}
			}
			h.seedOutcome(t, domain.OutcomeResultEvaluating)
			h.enqueueHarvest(t)
			h.stepOnce(t)
			check()
			blocked := mode == "replaced" || mode == "missing" || mode == "legacy missing" || strings.HasPrefix(mode, "pending ")
			turns, notices := h.liveOf(t, queue.ModelTurn), len(h.sessionErrors(t))

			if blocked && (turns != 0 || notices != 1) || !blocked && (turns != 1 || notices != 0) || h.liveHarvests(t) != 0 {
				t.Fatalf("blocked=%t turns=%d notices=%d", blocked, turns, notices)
			}
			if h.prov.provisions != 0 {
				t.Fatal("grading without storage created a sandbox")
			}
			if blocked {
				checkOutputState(t, h, "needs_tool")
				h.exec.blobs = storage
				h.sendLookupEvent(t, `{"type":"user.message","content":[{"type":"text","text":"Create replacement"}]}`)
				finishReportTurn(t, h)
				h.suspend(t, writeUse("fresh", "ok"))
				h.stepOnce(t)
				if sb.writes != 1 || len(h.sessionErrors(t)) != 1 {
					t.Fatal("loss was reported twice or the new operation did not run")
				}
				checkOutputState(t, h, "needs_harvest")
			}
		})
	}
}

// A reaper may hold the lock longer than the claim. Cover the lock wait
// with the same renewal and stall limits as the sandbox inspection.
func TestUnstoredGradingLease(t *testing.T) {
	for _, mode := range []string{"stalled", "renewed"} {
		t.Run(mode, func(t *testing.T) {
			h, _, check := lostReport(t)
			h.exec.blobs = nil
			h.exec.cfg.LeaseTTL = 1500 * time.Millisecond
			h.exec.cfg.StallTimeout = 10 * time.Second
			if mode == "stalled" {
				h.exec.cfg.StallTimeout = 100 * time.Millisecond
			}
			h.seedOutcome(t, domain.OutcomeResultEvaluating)
			h.enqueueHarvest(t)
			ctx, cancel := context.WithTimeout(fixtureWorkspace(t.Context()), 4*time.Second)
			defer cancel()
			lock, err := h.exec.lockSandbox(ctx, h.sid)
			if err != nil {
				t.Fatal(err)
			}
			defer lock.Release()
			defer unlockSession(lock, h.sid)
			item, err := h.queue.Claim(ctx, queue.OutputsHarvest, h.exec.cfg.LeaseTTL)
			if err != nil || item == nil {
				t.Fatalf("claim grading: %v", err)
			}
			start := item.Lease
			err = h.exec.processHarvest(ctx, item)
			if mode == "stalled" {
				if !errors.Is(err, queue.ErrWorkStalled) {
					t.Fatalf("unbounded lock wait: %v", err)
				}
			} else if ctx.Err() == nil || !item.Lease.After(start) {
				t.Fatalf("no renewal during lock wait: %v", err)
			}
			if h.liveOf(t, queue.ModelTurn) != 0 || len(h.sessionErrors(t)) != 0 || h.liveHarvests(t) != 1 {
				t.Fatal("incomplete inspection settled the grading work")
			}
			check()
		})
	}
}
