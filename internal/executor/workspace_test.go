package executor

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/dockertest"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/queue"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sandbox"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sandbox/docker"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/workspace"
)

func TestWorkspaceReplacementAndRestart(t *testing.T) {
	provider, err := docker.New(docker.Config{})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(fixtureWorkspace(t.Context()), time.Minute)
	defer cancel()
	net := domain.Networking{Type: domain.NetUnrestricted}
	h := newHarnessWith(t, provider, Config{Image: testImage, Workdir: "/workspace"})
	h.setNetworking(t, net)
	t.Cleanup(func() {
		cl, stop := context.WithTimeout(context.Background(), 20*time.Second)
		defer stop()
		if err := provider.Reap(cl, h.sid); err != nil {
			t.Error(err)
		}
	})
	open := func() sandbox.Sandbox {
		sb, err := h.exec.provisionSandbox(ctx, h.sid, sessionRun{networking: net}, func() {})
		if err != nil {
			t.Fatal(err)
		}
		return sb
	}
	sb := open()
	if err := sb.WriteFile(ctx, "/workspace/previous", []byte("preserved")); err != nil {
		t.Fatal(err)
	}
	if out, err := dockertest.CLI(ctx, "stop", "--time", "1", sb.ID()).CombinedOutput(); err != nil {
		t.Fatalf("stop fixture: %s %v", out, err)
	}
	// Simulate an upgrade while the container is stopped.
	if _, err := h.pool.Exec(ctx, `UPDATE session_sandbox_instances SET instance_id=NULL WHERE session_id=$1`, h.sid.String()); err != nil {
		t.Fatal(err)
	}
	again := open()
	if again.InstanceID() != sb.InstanceID() {
		t.Fatal("stopped sandbox was replaced")
	}
	if content, err := again.ReadFile(ctx, "/workspace/previous"); err != nil || string(content) != "preserved" {
		t.Fatalf("restart: %q, %v", content, err)
	}
	if err := again.Destroy(ctx); err != nil {
		t.Fatal(err)
	}
	uses := h.suspend(t, writeUse("blocked", "must-not-run"), readUse("previous"))
	h.stepOnce(t)
	h.checkToolPause(t, "", uses[0].ID, "exhausted")
	if notices := h.sessionErrors(t); !strings.Contains(string(notices[0].Body), "workspace was reset") {
		t.Fatalf("missing reset notice: %s", notices[0].Body)
	}
	results := h.toolResults(t)
	if len(results) != 2 {
		t.Fatalf("results: %+v", results)
	}
	for i, res := range results {
		if res.ToolUseID != uses[i].ID.String() || !res.IsError || !strings.Contains(resultText(res), "workspace was reset") || !strings.Contains(resultText(res), "did not run") {
			t.Fatalf("result %d: %+v", i, res)
		}
	}
	after, err := provider.Attach(ctx, h.sid)
	if err != nil {
		t.Fatal(err)
	}
	if after.InstanceID() == sb.InstanceID() {
		t.Fatal("stale layer")
	}
	if _, err := after.ReadFile(ctx, "/workspace/blocked"); !errors.Is(err, sandbox.ErrFileNotExist) {
		t.Fatalf("unexpected write: %v", err)
	}
	if h.liveOf(t, queue.ToolExec) != 0 || h.liveOf(t, queue.ModelTurn) != 0 {
		t.Fatal("reset triggered replay")
	}
}

func TestResetClosesSandboxCallsBehindOtherTools(t *testing.T) {
	sb := &fakeSandbox{}
	h := newHarness(t, sb)
	ctx := fixtureWorkspace(t.Context())
	if err := observeInstance(ctx, h.pool, h.sid, "removed"); err != nil {
		t.Fatal(err)
	}
	h.setThread(t, domain.PrimaryThreadID(h.sid), "idle", `{"type":"end_turn"}`)
	a, b := h.childThread(t, "running"), h.childThread(t, "running")
	first := h.appendOn(t, a, domain.EventAgentToolUse, writeUse("first", "A"))
	// The ToolExec holder has claimed A when B queues a different driver.
	h.enqueueToolExec(t)
	item, err := h.queue.Claim(ctx, queue.ToolExec, time.Minute)
	if err != nil || item == nil {
		t.Fatal("claim", err)
	}
	fetch := h.appendOn(t, b, domain.EventAgentToolUse, fetchUse("https://example.com"))
	second := h.appendOn(t, b, domain.EventAgentToolUse, writeUse("second", "B"))
	tail := h.appendOn(t, b, domain.EventAgentToolUse, readUse("second"))
	waiting := h.childThread(t, "idle")
	ask := h.appendOn(t, waiting, domain.EventAgentToolUse, withPerm(searchUse("search only"), "ask"))
	h.setThread(t, waiting, "idle", `{"type":"requires_action","event_ids":["`+ask.String()+`"]}`)
	// A pending write also targets the lost workspace. A later approval
	// must not turn it into the first write to the replacement.
	writeThread := h.childThread(t, "idle")
	writeAsk := h.appendOn(t, writeThread, domain.EventAgentToolUse, withPerm(writeUse("third", "C"), "ask"))
	h.setThread(t, writeThread, "idle", `{"type":"requires_action","event_ids":["`+writeAsk.String()+`"]}`)
	if err := h.exec.process(ctx, item); err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{first.String(): true, fetch.String(): false, second.String(): true, tail.String(): true, writeAsk.String(): true}
	for _, r := range h.toolResults(t) {
		sandbox, ok := want[r.ToolUseID]
		if !ok || !r.IsError || !strings.Contains(resultText(r), "workspace was reset") || strings.Contains(resultText(r), "did not run") != sandbox {
			t.Fatalf("unexpected result: %+v", r)
		}
		delete(want, r.ToolUseID)
	}
	if len(want) != 0 || len(h.sessionErrors(t)) != 3 || sb.writes != 0 || h.liveOf(t, queue.ToolExec)+h.liveOf(t, queue.WebExec) != 0 {
		t.Fatalf("unanswered=%d notices=%d writes=%d queued=%d", len(want), len(h.sessionErrors(t)), sb.writes, h.liveOf(t, queue.ToolExec)+h.liveOf(t, queue.WebExec))
	}
	for child, id := range map[domain.ID]domain.ID{a: first, b: second, writeThread: writeAsk} {
		if msg := h.childPauseMessage(t, child, id); !strings.Contains(msg, "did not run") {
			t.Error(msg)
		}
	}
	var paused, approvals int
	if err := h.pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE awaiting_tool_message AND id IN ($2,$3,$5)),
 count(*) FILTER (WHERE NOT awaiting_tool_message AND id=$4 AND stop_reason->>'type'='requires_action')
 FROM session_threads WHERE session_id=$1 AND status='idle'`, h.sid, a, b, waiting, writeThread).Scan(&paused, &approvals); err != nil || paused != 3 || approvals != 1 {
		t.Fatalf("pauses=%d approvals=%d err=%v", paused, approvals, err)
	}
}

func TestWorkspaceResetAfterLeaseTransfer(t *testing.T) {
	sb := &fakeSandbox{}
	h := newHarness(t, sb)
	ctx := workspace.WithID(t.Context(), workspace.Default)
	if err := observeInstance(ctx, h.pool, h.sid, "missing"); err != nil {
		t.Fatal(err)
	}
	a := h.childThread(t, "running")
	use := h.appendOn(t, a, domain.EventAgentToolUse, writeUse("skip", "no"))
	h.enqueueToolExec(t)
	item, err := h.queue.Claim(ctx, queue.ToolExec, time.Minute)
	if err != nil || item == nil {
		t.Fatal(err)
	}
	var reset *workspaceReset
	if err := observeInstance(ctx, h.pool, h.sid, sb.InstanceID()); !errors.As(err, &reset) {
		t.Fatalf("expected reset: %v", err)
	}
	replacement := h.forceReclaim(t, item)
	err = h.exec.commitResults(ctx, item, nil, func(ctx context.Context, tx pgx.Tx) error {
		return h.exec.settleDrain(ctx, tx, item, drainOptions{reset: reset})
	})
	if !errors.Is(err, queue.ErrLeaseLost) {
		t.Fatalf("stale commit: %v", err)
	}
	if len(h.sessionErrors(t)) != 0 || len(h.toolResults(t)) != 0 {
		t.Fatal("stale commit survived rollback")
	}
	if err := h.exec.process(ctx, replacement); err != nil {
		t.Fatal(err)
	}
	h.checkToolPause(t, a, use, "exhausted")
	message := h.childPauseMessage(t, a, use)
	if !strings.Contains(message, "workspace was reset") || !strings.Contains(message, "did not run") || strings.Contains(message, "unknown") {
		t.Fatalf("coordinator notice: %q", message)
	}
	if sb.writes != 0 || len(h.toolResults(t)) != 1 || !strings.Contains(string(h.sessionErrors(t)[0].Body), "session_thread_id "+a.String()) {
		t.Fatalf("child not paused: %+v", h.sessionErrors(t))
	}
	if err := observeInstance(ctx, h.pool, h.sid, sb.InstanceID()); err != nil {
		t.Fatalf("settled reset repeated: %v", err)
	}
}

func fixtureWorkspace(ctx context.Context) context.Context {
	return workspace.WithID(ctx, workspace.Default)
}

func TestSandboxIdentityRejectsWrongWorkspace(t *testing.T) {
	h := newHarness(t, &fakeSandbox{})
	ctx := fixtureWorkspace(t.Context())
	if err := observeInstance(ctx, h.pool, h.sid, "live"); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"", "other"} {
		if err := observeInstance(workspace.WithID(ctx, id), h.pool, h.sid, "replacement"); err == nil {
			t.Fatalf("unrelated workspace %q recorded a replacement", id)
		}
	}
	if err := observeInstance(ctx, h.pool, h.sid, "live"); err != nil {
		t.Fatalf("live identity changed: %v", err)
	}
}

func TestRestoreCommitsNewInstanceWithMarker(t *testing.T) {
	for _, pending := range []bool{false, true} {
		name := "continuity"
		if pending {
			name = "unacknowledged reset"
		}
		t.Run(name, func(t *testing.T) {
			sb := &fakeSandbox{}
			h := newHarness(t, sb)
			ctx := fixtureWorkspace(t.Context())
			if err := observeInstance(ctx, h.pool, h.sid, "previous"); err != nil {
				t.Fatal(err)
			}
			var reset *workspaceReset
			if pending {
				if err := observeInstance(ctx, h.pool, h.sid, "unannounced"); !errors.As(err, &reset) {
					t.Fatalf("first reset = %v", err)
				}
			}
			setMarker(t, h, "ready", checkpointBlob(t, h, map[string]string{"workspace/a": "b"}))
			_, err := h.exec.provisionSandbox(ctx, h.sid, sessionRun{networking: domain.Networking{Type: domain.NetUnrestricted}}, func() {})
			if pending {
				if !errors.As(err, &reset) || reset.instance != sb.InstanceID() {
					t.Fatalf("lost notification: %v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if state, _ := markerState(t, h); state != "consumed" {
				t.Fatalf("marker %q", state)
			}
			err = observeInstance(ctx, h.pool, h.sid, sb.InstanceID())
			if pending && !errors.As(err, &reset) || !pending && err != nil {
				t.Fatalf("next provision: %v", err)
			}
		})
	}
}

func TestLegacyWorkspaceAdoption(t *testing.T) {
	for _, mode := range []string{"missing", "lease lost after creation", "checkpoint", "lookup failure", "new"} {
		t.Run(mode, func(t *testing.T) {
			sb := &fakeSandbox{}
			h := newHarness(t, sb)
			ctx := fixtureWorkspace(t.Context())
			if mode != "new" {
				if _, err := h.pool.Exec(ctx, `INSERT INTO session_sandbox_instances(session_id,workspace_id) VALUES($1,$2)`, h.sid.String(), workspace.ID(ctx)); err != nil {
					t.Fatal(err)
				}
			}
			switch mode {
			case "lease lost after creation":
				// The first holder learns the files are gone but loses its lease
				// after creating the replacement and before recording its ID.
				conn, err := h.pool.Acquire(ctx)
				if err != nil {
					t.Fatal(err)
				}
				err = h.exec.identifyWorkspace(ctx, conn, h.sid, false)
				conn.Release()
				if err != nil {
					t.Fatal(err)
				}
				if _, err := h.prov.Provision(ctx, sandbox.Spec{SessionID: h.sid}); err != nil {
					t.Fatal(err)
				}
			case "checkpoint":
				setMarker(t, h, "ready", checkpointBlob(t, h, map[string]string{"workspace/a": "b"}))
			case "lookup failure":
				fault := errors.New("workspace lookup failed")
				h.prov.attachErr = fault
				_, err := h.exec.provisionSandbox(ctx, h.sid, sessionRun{}, func() {})
				if !errors.Is(err, fault) || h.prov.provisions != 0 {
					t.Fatalf("lookup: %v, provisions %d", err, h.prov.provisions)
				}
				h.prov.attachErr = nil
			}
			uses := h.suspend(t, writeUse("out", "test"))
			h.stepOnce(t)
			results := h.toolResults(t)
			if len(results) != 1 {
				t.Fatalf("results %+v", results)
			}
			if mode == "checkpoint" || mode == "new" {
				wantWrites := 1
				if mode == "checkpoint" {
					wantWrites++ // The restore writes its archive before the tool runs.
					if state, _ := markerState(t, h); state != "consumed" || sb.files[restoreTarPath] == "" {
						t.Fatalf("restored %q, files %v", state, sb.files)
					}
				}
				if results[0].IsError || sb.writes != wantWrites || sb.files["/workspace/out"] != "test" || len(h.sessionErrors(t)) > 0 {
					t.Fatalf("writes %d, files %v, results %+v", sb.writes, sb.files, results)
				}
				return
			}
			h.checkToolPause(t, "", uses[0].ID, "exhausted")
			if sb.writes != 0 || !results[0].IsError || !strings.Contains(resultText(results[0]), "workspace was reset") {
				t.Fatalf("writes %d results %+v", sb.writes, results)
			}
		})
	}
}

// An existing container can survive a failed reap or a partial restore.
// Only the ready checkpoint may supply files until restoration commits.
func TestIdleWorkPreservesReadyCheckpoint(t *testing.T) {
	for _, state := range []string{"stopped", "running"} {
		t.Run(state, func(t *testing.T) {
			ctx := fixtureWorkspace(t.Context())
			h := ttlHarness(t, &fakeSandbox{})
			if state == "running" {
				h.prov.markRunning(h.sid)
			}
			setMarker(t, h, "ready", checkpointBlob(t, h, map[string]string{"workspace/recent": "latest"}))
			item := &queue.Item{SessionID: h.sid, Kind: queue.IdleOutputsHarvest}
			sb, walk, err := h.exec.harvestSandbox(ctx, item, sessionRun{}, func() {})
			if err != nil || walk || sb != nil {
				t.Errorf("partial workspace selected for harvest: walk=%v err=%v", walk, err)
			}
			if err := h.exec.reapSession(ctx, h.sid); err != nil {
				t.Fatal(err)
			}
			if state, _ := markerState(t, h); state != "ready" {
				t.Errorf("marker %q", state)
			}
			if got := checkpointMembers(t, h); len(got) != 1 || got["workspace/recent"] != "latest" {
				t.Errorf("ready checkpoint replaced by old files: %v", keys(got))
			}
			if len(h.prov.reapedSnapshot()) != 1 {
				t.Error("old instance still present after idle reap")
			}
		})
	}
}

func TestReadyCheckpointSkipsStaleMemorySync(t *testing.T) {
	h, sb := materialized(t, "read_write")
	h.prov.owned = []domain.ID{h.sid}
	setStatus(t, h, "terminated")
	setMarker(t, h, "ready", checkpointBlob(t, h, map[string]string{"workspace/recent": "saved"}))
	sb.files[memMount+"/stale.md"] = "old"
	sb.idleErr = sandbox.ErrSandboxBusy
	if err := h.exec.reapSession(t.Context(), h.sid); !errors.Is(err, sandbox.ErrSandboxBusy) || len(h.prov.reapedSnapshot()) != 0 {
		t.Fatalf("busy sandbox: %v, reaped %v", err, h.prov.reapedSnapshot())
	}
	sb.idleErr = nil
	if err := h.exec.reapSession(t.Context(), h.sid); err != nil {
		t.Fatal(err)
	}
	if _, ok := h.memoryContent(t, memStoreID, "/stale.md"); ok {
		t.Fatal("reaped a partial workspace into memory")
	}
	if len(h.prov.reapedSnapshot()) != 1 {
		t.Fatal("idle sandbox not reaped")
	}
}

// An unavailable backend leaves the unstarted call live. The next holder
// decides whether it can run only after it has identified the workspace.
func TestWorkspaceRecoveryAfterOutage(t *testing.T) {
	for _, kind := range []string{"retained", "replaced"} {
		t.Run(kind, func(t *testing.T) {
			ctx := fixtureWorkspace(t.Context())
			sb := &fakeSandbox{}
			h := newHarness(t, sb)
			before := sb.InstanceID()
			if kind == "replaced" {
				before = "previous"
			}
			if err := observeInstance(ctx, h.pool, h.sid, before); err != nil {
				t.Fatal(err)
			}
			use := h.suspend(t, writeUse("after", "once"))[0].ID
			item, err := h.queue.Claim(ctx, queue.ToolExec, time.Minute)
			if err != nil || item == nil {
				t.Fatalf("claim: %v, %v", item, err)
			}
			down := errors.New("backend unreachable")
			h.prov.provisionErr = down
			if err := h.exec.process(ctx, item); !errors.Is(err, down) {
				t.Fatalf("outage: %v", err)
			}
			if sb.writes != 0 || len(h.toolResults(t)) != 0 || len(h.sessionErrors(t)) != 0 {
				t.Fatal("a failed provision ran a call or reported a reset")
			}
			var unchanged bool
			if err := h.pool.QueryRow(ctx, `SELECT instance_id=$3 AND NOT reset_pending FROM session_sandbox_instances
 WHERE workspace_id=$1 AND session_id=$2`, workspace.ID(ctx), h.sid.String(), before).Scan(&unchanged); err != nil || !unchanged {
				t.Fatalf("identity after outage: %v, %v", unchanged, err)
			}
			h.prov.provisionErr = nil
			if err := h.exec.process(ctx, h.forceReclaim(t, item)); err != nil {
				t.Fatal(err)
			}
			results := h.toolResults(t)
			if len(results) != 1 || h.liveOf(t, queue.ToolExec) != 0 {
				t.Fatalf("unsettled call: %+v", results)
			}
			if kind == "replaced" {
				h.checkToolPause(t, "", use, "exhausted")
				if sb.writes != 0 || !results[0].IsError || !strings.Contains(resultText(results[0]), "workspace was reset") {
					t.Fatalf("replacement: writes %d, results %+v", sb.writes, results)
				}
				return
			}
			if sb.writes != 1 || sb.files["/workspace/after"] != "once" || results[0].IsError || len(h.sessionErrors(t)) != 0 {
				t.Fatalf("retained: writes %d, results %+v", sb.writes, results)
			}
		})
	}
}

// The provider can create a replacement and lose its reply. If the user
// interrupts the session before the next claim, idle work may run first.
func TestIdlePassAfterInterruptedAdoption(t *testing.T) {
	for _, state := range []string{"running", "stopped"} {
		for _, same := range []bool{true, false} {
			name := state + "/lost"
			if same {
				name = state + "/retained"
			}
			t.Run(name, func(t *testing.T) {
				sb := &fakeSandbox{}
				h := ttlHarness(t, sb)
				ctx := fixtureWorkspace(t.Context())
				before := "missing"
				if same {
					before = sb.InstanceID()
				}
				if err := observeInstance(ctx, h.pool, h.sid, before); err != nil {
					t.Fatal(err)
				}
				if state == "running" {
					h.prov.markRunning(h.sid)
				}
				item := &queue.Item{SessionID: h.sid, Kind: queue.IdleOutputsHarvest}
				_, walk, err := h.exec.harvestSandbox(ctx, item, sessionRun{}, func() {})
				if err != nil || walk != (same && state == "running") {
					t.Errorf("idle harvest: walk=%v error=%v", walk, err)
				}
				// No per-workspace identity in the background reaper's context.
				if err := h.exec.reapSession(t.Context(), h.sid); err != nil {
					t.Fatal(err)
				}
				if len(h.prov.reapedSnapshot()) != 1 {
					t.Fatal("idle sandbox not reaped")
				}
				marker, _ := markerState(t, h)
				if same {
					if marker != "ready" || checkpointMembers(t, h)["workspace/notes.txt"] != "keep" {
						t.Fatalf("original was not preserved: %q", marker)
					}
					return
				}
				if marker != "" {
					t.Errorf("made a checkpoint of the replacement: %q", marker)
				}
				setStatus(t, h, "running")
				use := h.suspend(t, writeUse("after", "blocked"))[0].ID
				h.stepOnce(t)
				h.checkToolPause(t, "", use, "exhausted")
				results := h.toolResults(t)
				if len(results) != 1 || !results[0].IsError || !strings.Contains(resultText(results[0]), "workspace was reset") || sb.writes != 0 {
					t.Errorf("unexpected execution: writes=%d results=%+v", sb.writes, results)
				}
			})
		}
	}
}

func TestReplacementCannotPublishMemory(t *testing.T) {
	h, sb := materialized(t, "read_write")
	h.prov.owned = []domain.ID{h.sid}
	setStatus(t, h, "terminated")
	if tag, err := h.pool.Exec(t.Context(), `UPDATE session_sandbox_instances SET instance_id='missing' WHERE session_id=$1`, h.sid.String()); err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("seed previous instance: %v, %v", tag, err)
	}
	sb.files[memMount+"/unconfirmed.md"] = "unconfirmed"
	if err := h.exec.reapSession(t.Context(), h.sid); err != nil {
		t.Fatal(err)
	}
	if _, ok := h.memoryContent(t, memStoreID, "/unconfirmed.md"); ok {
		t.Error("replaced workspace wrote memory")
	}
	if len(h.prov.reapedSnapshot()) != 1 {
		t.Error("terminal sandbox not reaped")
	}
}

func TestGateMigrationChecksSource(t *testing.T) {
	for _, running := range []bool{false, true} {
		sb := &fakeSandbox{}
		h := ttlHarness(t, sb)
		ctx := fixtureWorkspace(t.Context())
		h.prov.provisionErr = sandbox.ErrGateShapeMismatch
		if running {
			h.prov.markRunning(h.sid)
		}
		if err := observeInstance(ctx, h.pool, h.sid, "previous"); err != nil {
			t.Fatal(err)
		}
		var reset *workspaceReset
		if _, err := h.exec.provisionSandbox(ctx, h.sid, sessionRun{}, func() {}); !errors.As(err, &reset) || reset.instance != sb.InstanceID() {
			t.Errorf("running=%v: expected reset before gate migration, got %v", running, err)
		}
		if state, _ := markerState(t, h); state != "" || len(h.prov.reapedSnapshot()) != 0 {
			t.Errorf("running=%v: replacement was migrated", running)
		}
	}
}

func TestPendingResetCannotPublish(t *testing.T) {
	sb := &fakeSandbox{}
	h := ttlHarness(t, sb)
	h.prov.markRunning(h.sid)
	ctx := fixtureWorkspace(t.Context())
	if err := observeInstance(ctx, h.pool, h.sid, "missing"); err != nil {
		t.Fatal(err)
	}
	var reset *workspaceReset
	if err := observeInstance(ctx, h.pool, h.sid, sb.InstanceID()); !errors.As(err, &reset) {
		t.Fatal("expected reset", err)
	}
	if err := h.exec.reapSession(t.Context(), h.sid); err != nil {
		t.Fatal(err)
	}
	if state, _ := markerState(t, h); state != "" {
		t.Errorf("published before notification: %q", state)
	}
	if err := observeInstance(ctx, h.pool, h.sid, sb.InstanceID()); !errors.As(err, &reset) {
		t.Errorf("lost reset after reap: %v", err)
	}
}

func TestWorkspacePublicationScope(t *testing.T) {
	sb := &fakeSandbox{}
	h := newHarness(t, sb)
	ctx := fixtureWorkspace(t.Context())
	for _, recorded := range []bool{false, true} {
		if recorded {
			if err := observeInstance(ctx, h.pool, h.sid, sb.InstanceID()); err != nil {
				t.Fatal(err)
			}
		}
		for _, id := range []string{"", "other", workspace.Default} {
			got, err := h.exec.publishableInstance(workspace.WithID(ctx, id), h.pool, h.sid, sb)
			want := ""
			if id == workspace.Default {
				want = sb.InstanceID()
			}
			if err != nil || got != want {
				t.Errorf("recorded=%t workspace=%q instance=%q want=%q err=%v", recorded, id, got, want, err)
			}
		}
	}
}
