package executor

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/events"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/queue"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sandbox"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/workspace"
)

func (h *harness) checkUnknown(t *testing.T, tid, id domain.ID) {
	t.Helper()
	h.checkToolPause(t, tid, id, "terminal")
}

func (h *harness) checkToolPause(t *testing.T, tid, id domain.ID, retry string) {
	t.Helper()
	var status, reason string
	thread := tid
	if thread == "" {
		thread = domain.PrimaryThreadID(h.sid)
	}
	if err := h.pool.QueryRow(t.Context(), `SELECT status,COALESCE(stop_reason->>'type','') FROM session_threads WHERE id=$1`, thread.String()).Scan(&status, &reason); err != nil {
		t.Fatal(err)
	}
	if status != "idle" || reason != "retries_exhausted" {
		t.Fatalf("thread: %s, %s", status, reason)
	}
	errs := h.sessionErrors(t)
	if len(errs) != 1 || errs[0].ThreadID != tid || !strings.Contains(string(errs[0].Body), id.String()) || !strings.Contains(string(errs[0].Body), "new message") {
		t.Fatalf("notices: %+v", errs)
	}
	var notice struct {
		Error struct {
			Type  string `json:"type"`
			Retry struct {
				Type string `json:"type"`
			} `json:"retry_status"`
		} `json:"error"`
	}
	if err := json.Unmarshal(errs[0].Body, &notice); err != nil || notice.Error.Type != "unknown_error" || notice.Error.Retry.Type != retry {
		t.Fatalf("notice: %s, %v", errs[0].Body, err)
	}
	for _, turn := range h.liveTurnThreads(t) {
		if turn == tid.String() {
			t.Fatal("paused thread auto-resumed")
		}
	}
}

func TestUnknownWritePausesOnlyItsThread(t *testing.T) {
	sb := &fakeSandbox{failPath: "lost.txt", faultPlants: map[string]string{"/workspace/lost.txt": "possibly written"}}
	h := newHarness(t, sb)
	a, b := h.childThread(t, "running"), h.childThread(t, "running")
	first := h.appendOn(t, a, domain.EventAgentToolUse, writeUse("first.txt", "confirmed"))
	lost := h.appendOn(t, a, domain.EventAgentToolUse, writeUse("lost.txt", "new"))
	after := h.appendOn(t, a, domain.EventAgentToolUse, writeUse("later.txt", "unstarted"))
	sibling := h.appendOn(t, b, domain.EventAgentToolUse, writeUse("other.txt", "ok"))
	h.enqueueToolExec(t)
	h.stepOnce(t)
	h.checkUnknown(t, a, lost)
	if sb.writes != 2 || sb.files["/workspace/lost.txt"] != "possibly written" {
		t.Fatalf("unexpected execution: %d, %v", sb.writes, sb.files)
	}
	sb.failPath = ""
	h.stepOnce(t)
	if sb.writes != 3 || sb.files["/workspace/lost.txt"] != "possibly written" || sb.files["/workspace/later.txt"] != "" || sb.files["/workspace/other.txt"] != "ok" {
		t.Fatalf("replayed or skipped an effect: %v", sb.files)
	}
	h.checkUnknown(t, a, lost)
	for _, id := range []domain.ID{first, lost, after} {
		if tid, cross, ok := h.resultFor(t, id); !ok || !cross || tid != a.String() {
			t.Fatalf("routing for %s: %s, %v, %v", id, tid, cross, ok)
		}
	}
	results := h.toolResults(t)
	if len(results) != 4 {
		t.Fatalf("got %d results, want 4", len(results))
	}
	for i, want := range []struct {
		id      domain.ID
		isError bool
		detail  string
	}{
		{first, false, "first.txt"},
		{lost, true, "outcome of this tool call is unknown"},
		{after, true, "closed because another call had an unknown outcome"},
		{sibling, false, "other.txt"},
	} {
		got := results[i]
		if got.ToolUseID != want.id.String() || got.IsError != want.isError ||
			len(got.Content) == 0 || !strings.Contains(got.Content[0].Text, want.detail) {
			t.Fatalf("result %d for %s: got %s, is_error=%t, content=%+v", i, want.id, got.ToolUseID, got.IsError, got.Content)
		}
	}
	if got := h.liveTurnThreads(t); len(got) != 2 || got[1] != b.String() {
		t.Fatalf("woken: %v", got)
	}
}

func (h *harness) forceReclaim(t *testing.T, item *queue.Item) *queue.Item {
	t.Helper()
	if _, err := h.pool.Exec(t.Context(), `UPDATE work_items SET lease_expires_at=now()-interval '1 second' WHERE id=$1`, item.ID); err != nil {
		t.Fatal(err)
	}
	next, err := h.queue.Claim(t.Context(), item.Kind, time.Minute)
	if err != nil || next == nil || !next.Reclaimed {
		t.Fatalf("reclaim: %v %v", next, err)
	}
	return next
}

func TestDispatchCrashClosesTheOriginalUseBeforeProvisioning(t *testing.T) {
	h := newHarness(t, &fakeSandbox{})
	id := h.suspend(t, writeUse("side-effect", "one"))[0].ID
	ctx := workspace.WithID(t.Context(), workspace.Default)
	item, err := h.queue.Claim(ctx, queue.ToolExec, time.Minute)
	if item == nil || err != nil {
		t.Fatal(err)
	}
	next := h.forceReclaim(t, item)
	if err := h.queue.StartTool(ctx, item, id); !errors.Is(err, queue.ErrLeaseLost) {
		t.Fatalf("stale start: %v", err)
	}
	if err := h.queue.StartTool(ctx, next, id); err != nil {
		t.Fatal(err)
	}
	if err := h.queue.StartTool(ctx, next, id); err == nil {
		t.Fatal("authorized the same dispatch twice")
	}
	replacement := h.forceReclaim(t, next)
	h.prov.provisionErr = errors.New("do not provision again")
	if err := h.exec.process(ctx, replacement); err != nil {
		t.Fatal(err)
	}
	h.checkUnknown(t, "", id)
	if results := h.toolResults(t); len(results) != 1 || !results[0].IsError || results[0].ToolUseID != id.String() {
		t.Fatalf("results: %+v", results)
	}
	if h.liveOf(t, queue.ToolExec) != 0 {
		t.Fatal("left a replayable claim")
	}
}

func TestFailureBeforeEditDoesNotConsumeDispatch(t *testing.T) {
	sb := &fakeSandbox{readErrOn: "note.txt", files: map[string]string{"/workspace/note.txt": "old"}}
	h := newHarness(t, sb)
	use := h.suspend(t, `{"name":"edit","input":{"file_path":"note.txt","old_string":"old","new_string":"new"}}`)[0]
	h.stepOnce(t)
	if starts, err := events.DispatchedTools(workspace.WithID(t.Context(), workspace.Default), h.pool, h.sid, domain.EventAgentToolUse); err != nil || len(starts) != 0 || len(h.toolResults(t)) != 0 {
		t.Fatalf("starts after failed read: %v, %v", starts, err)
	}
	sb.readErrOn = ""
	if _, err := h.pool.Exec(t.Context(), `UPDATE work_items SET lease_expires_at=now()-interval '1 second' WHERE session_id=$1 AND kind='tool_exec'`, h.sid.String()); err != nil {
		t.Fatal(err)
	}
	h.stepOnce(t)
	if results := h.toolResults(t); len(results) != 1 || results[0].ToolUseID != use.ID.String() || results[0].IsError || sb.files["/workspace/note.txt"] != "new" || sb.writes != 1 {
		t.Fatalf("edit: %+v, %v", results, sb.files)
	}
}

func TestLostShellStatusPausesOnlyPossibleEffects(t *testing.T) {
	for _, tc := range []struct {
		name    string
		err     error
		unknown bool
	}{
		{"exit-record", &sandbox.StartupExitError{What: "the command's exit record", Status: 137, MayHaveRun: true}, true},
		{"before-command", &sandbox.StartupExitError{What: "the command", Status: 7}, false},
		{"before-output", &sandbox.StartupOutputError{What: "the command"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, &fakeSandbox{execErr: tc.err})
			id := h.suspend(t, `{"name":"bash","input":{"command":"echo x >> count"}}`)[0].ID
			h.stepOnce(t)
			results := h.toolResults(t)
			if len(results) != 1 || !results[0].IsError || results[0].ToolUseID != id.String() || h.liveOf(t, queue.ToolExec) != 0 {
				t.Fatalf("results = %+v", results)
			}
			if tc.unknown {
				h.checkUnknown(t, "", id)
				if text := results[0].Content[0].Text; !strings.Contains(text, "unknown") || !strings.Contains(text, "may have run") {
					t.Fatalf("missing diagnosis: %s", text)
				}
			} else if len(h.sessionErrors(t)) != 0 || h.liveOf(t, queue.ModelTurn) != 1 {
				t.Fatal("known failure blocked the model")
			}
		})
	}
}

func TestUnknownToolReclaimWhileFirstWriteIsStillBlocked(t *testing.T) {
	sb := &fakeSandbox{entered: make(chan struct{}, 1), gate: make(chan struct{})}
	h := newHarnessWith(t, &fakeProvider{sb: sb}, Config{LeaseTTL: time.Minute})
	id := h.suspend(t, writeUse("out", "one"))[0].ID
	ctx, cancel := context.WithTimeout(workspace.WithID(t.Context(), workspace.Default), 10*time.Second)
	defer cancel()
	old, err := h.queue.Claim(ctx, queue.ToolExec, time.Minute)
	if old == nil || err != nil {
		t.Fatalf("claim: %v, %v", old, err)
	}
	done := make(chan error, 1)
	go func() { done <- h.exec.process(ctx, old) }()
	select {
	case <-sb.entered:
	case err := <-done:
		t.Fatalf("write returned before dispatch: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	replacement := h.forceReclaim(t, old)
	if err := h.exec.process(ctx, replacement); err != nil {
		t.Fatal(err)
	}
	h.checkUnknown(t, "", id)
	close(sb.gate)
	select {
	case err := <-done:
		if !errors.Is(err, queue.ErrLeaseLost) {
			t.Fatalf("late writer: %v", err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if results := h.toolResults(t); len(results) != 1 || !results[0].IsError || sb.writes != 1 {
		t.Fatalf("writes=%d, answers=%+v", sb.writes, results)
	}
	h.checkUnknown(t, "", id)
}

func TestShellDispatchBoundary(t *testing.T) {
	for _, tc := range []struct {
		name    string
		input   string
		failed  string
		unknown bool
	}{
		{"staging", `{"command":"echo x"}`, "/cmd/", false},
		{"restart", `{"restart":true}`, "/head", true},
		{"restart-and-command", `{"restart":true,"command":"echo x"}`, "/head", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sb := &fakeSandbox{failPath: tc.failed}
			h := newHarness(t, sb)
			id := h.suspend(t, `{"name":"bash","input":`+tc.input+`}`)[0].ID
			if !tc.unknown {
				sb.failPath += id.String()
			}
			h.stepOnce(t)
			if tc.unknown {
				h.checkUnknown(t, "", id)
				if sb.writes != 1 {
					t.Fatalf("writes: %d", sb.writes)
				}
			} else if n := h.liveOf(t, queue.ToolExec); n != 1 || len(h.toolResults(t)) != 0 || len(h.sessionErrors(t)) != 0 {
				t.Fatalf("staging fault should be retryable, live=%d", n)
			}
		})
	}
}

func TestShellResetAndCommandUseOneDispatch(t *testing.T) {
	h := newHarness(t, &fakeSandbox{})
	id := h.suspend(t, `{"name":"bash","input":{"restart":true,"command":"true"}}`)[0].ID
	h.stepOnce(t)
	if got := h.toolResults(t); len(got) != 1 || got[0].ToolUseID != id.String() || got[0].IsError || h.liveOf(t, queue.ModelTurn) != 1 {
		t.Fatalf("results: %+v", got)
	}
}

func TestUnknownWriteWithoutReceipt(t *testing.T) {
	for _, kind := range []string{"write", "edit"} {
		t.Run(kind, func(t *testing.T) {
			h, p := dockerRepoHarness(t)
			ctx := t.Context()
			sb, err := p.Provision(ctx, sandbox.Spec{SessionID: h.sid, Image: testImage, Env: map[string]string{"BASH_ENV": "/tmp/startup"}})
			if err != nil {
				t.Fatal(err)
			}
			if err := sb.WriteFile(ctx, "/workspace/note.txt", []byte("old")); err != nil {
				t.Fatal(err)
			}
			// Silence only the write's receipt. The rename still happens.
			if err := sb.WriteFile(ctx, "/tmp/startup", []byte("if [[ $0 == map-write && $1 == /workspace/note.txt ]]; then exec >/dev/null 2>&1; fi\n")); err != nil {
				t.Fatal(err)
			}
			use := writeUse("note.txt", "changed")
			if kind == "edit" {
				use = `{"name":"edit","input":{"file_path":"note.txt","old_string":"old","new_string":"changed"}}`
			}
			calls := h.suspend(t, use, writeUse("after.txt", "unexpected"))
			h.stepOnce(t)
			if got := readSandboxFile(t, sb, "/workspace/note.txt"); got != "changed" {
				t.Fatalf("lost write never landed: %q", got)
			}
			if got, err := sb.ReadFile(ctx, "/workspace/after.txt"); !errors.Is(err, sandbox.ErrFileNotExist) {
				t.Fatalf("ran after lost receipt: %q, %v", got, err)
			}
			h.checkUnknown(t, "", calls[0].ID)
			answers := h.toolResults(t)
			if len(answers) != 2 || !answers[0].IsError || answers[0].ToolUseID != calls[0].ID.String() || !strings.Contains(resultText(answers[0]), "unknown") || !answers[1].IsError || answers[1].ToolUseID != calls[1].ID.String() {
				t.Fatalf("answers: %+v", answers)
			}
		})
	}
}

func TestDispatchExpiresWhileBlocked(t *testing.T) {
	for _, target := range []string{"work", "event"} {
		t.Run(target, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(workspace.WithID(t.Context(), workspace.Default), 20*time.Second)
			defer cancel()
			h := newHarness(t, &fakeSandbox{})
			id := h.suspend(t, writeUse("note.txt", "once"))[0].ID
			item, err := h.queue.Claim(ctx, queue.ToolExec, 2*time.Second)
			if err != nil || item == nil {
				t.Fatalf("claim: %v, %v", item, err)
			}
			holder, err := h.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = holder.Rollback(ctx) }()
			var pid int
			if target == "work" {
				err = holder.QueryRow(ctx, `SELECT pg_backend_pid() FROM work_items WHERE id=$1 FOR UPDATE`, item.ID).Scan(&pid)
			} else {
				err = holder.QueryRow(ctx, `SELECT pg_backend_pid() FROM events WHERE id=$1 FOR UPDATE`, id).Scan(&pid)
			}
			if err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() { done <- h.queue.StartTool(ctx, item, id) }()
			// Observe a live claim waiting for this transaction. Releasing an
			// unchanged row must still cause expiry to be checked after the wait.
			for {
				var waiting, expired bool
				if err := h.pool.QueryRow(ctx, `SELECT EXISTS(
            SELECT 1 FROM pg_stat_activity WHERE datname=current_database() AND $1=ANY(pg_blocking_pids(pid))
        ),lease_expires_at<=clock_timestamp() FROM work_items WHERE id=$2`, pid, item.ID).Scan(&waiting, &expired); err != nil {
					t.Fatal(err)
				}
				if expired {
					t.Fatal("dispatch did not wait while the claim was live")
				}
				if waiting {
					break
				}
				select {
				case err := <-done:
					t.Fatalf("early dispatch: %v", err)
				case <-time.After(10 * time.Millisecond):
				}
			}
			if _, err := holder.Exec(ctx, `SELECT pg_sleep(GREATEST(0,EXTRACT(epoch FROM lease_expires_at-clock_timestamp()))+0.01)
       FROM work_items WHERE id=$1`, item.ID); err != nil {
				t.Fatal(err)
			}
			if err := holder.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			err = <-done
			marked, readErr := events.DispatchedTools(ctx, h.pool, h.sid, domain.EventAgentToolUse)
			if !errors.Is(err, queue.ErrLeaseLost) || readErr != nil || len(marked) != 0 {
				t.Fatalf("dispatch: %v, markers: %v, %v", err, marked, readErr)
			}
		})
	}
}

func (h *harness) childPauseMessage(t *testing.T, child, id domain.ID) string {
	t.Helper()
	var count int
	var message string
	err := h.pool.QueryRow(t.Context(), `SELECT count(*), COALESCE(max(payload->'content'->0->>'text'),'')
		FROM events WHERE session_id=$1 AND thread_id IS NULL AND type='agent.thread_message_received'
			AND payload->>'from_session_thread_id'=$2`, h.sid, child).Scan(&count, &message)
	if err != nil || count != 1 || !strings.Contains(message, id.String()) ||
		!strings.Contains(message, "new user message") || !strings.Contains(message, "Do not repeat") {
		t.Fatalf("notices = %d, text = %q, err = %v", count, message, err)
	}
	return message
}

func TestUnknownToolNotifiesCoordinatorAfterChildPause(t *testing.T) {
	for _, tc := range []struct {
		name    string
		sibling bool
	}{
		{"last-busy-child", false},
		{"sibling-awaits-approval", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sb := &fakeSandbox{failPath: "lost.txt"}
			h := newHarness(t, sb)
			h.setThread(t, domain.PrimaryThreadID(h.sid), "idle", `{"type":"end_turn"}`)
			child := h.childThread(t, "running")
			if tc.sibling {
				sibling := h.childThread(t, "idle")
				ask := h.appendOn(t, sibling, domain.EventAgentToolUse, withPerm(writeUse("ask.txt", "ok"), "ask"))
				h.setThread(t, sibling, "idle", `{"type":"requires_action","event_ids":["`+ask.String()+`"]}`)
			}
			id := h.appendOn(t, child, domain.EventAgentToolUse, writeUse("lost.txt", "one"))
			h.enqueueToolExec(t)
			h.stepOnce(t)
			h.checkUnknown(t, child, id)
			turns := h.liveTurnThreads(t)
			if tc.sibling && len(turns) != 0 || !tc.sibling && (len(turns) != 1 || turns[0] != "") {
				t.Fatalf("coordinator turn count = %d, threads = %q", len(turns), turns)
			}
			if message := h.childPauseMessage(t, child, id); !strings.Contains(message, "unknown") {
				t.Fatalf("coordinator notice: %q", message)
			}
		})
	}
}

type interruptBeforeEdit struct {
	*fakeSandbox
	interrupt func()
}

func (s *interruptBeforeEdit) ReadFile(ctx context.Context, p string) ([]byte, error) {
	data, err := s.fakeSandbox.ReadFile(ctx, p)
	s.interrupt()
	return data, err
}

func TestEditInterruptedBeforeDispatchLeavesSiblingRunnable(t *testing.T) {
	sb := &fakeSandbox{files: map[string]string{"/workspace/note.txt": "old"}}
	h := newHarnessWith(t, &fakeProvider{sb: sb}, Config{LeaseTTL: time.Minute})
	child := h.childThread(t, "running")
	h.appendOn(t, child, domain.EventAgentToolUse, withPerm(`{"name":"edit","input":{"file_path":"note.txt","old_string":"old","new_string":"new"}}`, "allow"))
	sibling := h.appendOn(t, "", domain.EventAgentToolUse, withPerm(writeUse("other", "ok"), "allow"))
	h.enqueueToolExec(t)
	ctx := workspace.WithID(t.Context(), workspace.Default)
	item, err := h.queue.Claim(ctx, queue.ToolExec, time.Minute)
	if err != nil || item == nil {
		t.Fatalf("claim: %v %v", item, err)
	}
	uses, err := runnableToolUses(ctx, h.pool, h.sid)
	if err != nil || len(uses) != 2 {
		t.Fatalf("uses: %v %v", uses, err)
	}
	held := &interruptBeforeEdit{sb, func() { h.sendLookupEvent(t, `{"type":"user.interrupt","session_thread_id":"`+child.String()+`"}`) }}
	run, err := h.exec.runTools(ctx, held, item, uses, nil, &nestedSkills{}, func() {})
	if err != nil || len(run.results) != 1 || resultRef(run.results[0]) != sibling || sb.writes != 1 || sb.files["/workspace/note.txt"] != "old" || sb.files["/workspace/other"] != "ok" {
		t.Fatalf("results=%d writes=%d files=%v err=%v", len(run.results), sb.writes, sb.files, err)
	}
}
