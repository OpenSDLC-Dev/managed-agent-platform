package executor

import (
	"context"
	"encoding/json"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/events"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/queue"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/toolset"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/workspace"
	"github.com/jackc/pgx/v5"
)

// What every exec driver does after its pass, now that a session's calls
// belong to sibling threads (plan 35 decision 5): the exec item stays
// session-keyed — one shared sandbox, one item covers every thread's backlog
// — but the drain is per thread, and so is the wake.

// execKinds names each runnable exec family's queue kind; ExecNone maps to
// the zero Kind.
var execKinds = map[events.ExecClass]queue.Kind{
	events.ExecMCP: queue.MCPExec, events.ExecWeb: queue.WebExec, events.ExecTool: queue.ToolExec,
}

// Recover before touching a replacement sandbox or preparing another
// connection. Recheck under the session lock: a result can arrive while
// the claimant waits for it.
func (e *Executor) recoverDispatch(ctx context.Context, item *queue.Item, family domain.EventType) (bool, error) {
	ctx = workspace.WithID(ctx, item.WorkspaceID)
	uses, err := events.DispatchedTools(ctx, e.pool, item.SessionID, family)
	if err != nil || len(uses) == 0 {
		return false, err
	}
	return true, e.commitResults(ctx, item, nil, func(ctx context.Context, tx pgx.Tx) error {
		return e.settleDrain(ctx, tx, item, drainOptions{dispatch: family})
	})
}

type drainOptions struct {
	reset     *workspaceReset
	dispatch  domain.EventType
	unknown   events.UnknownTool
	leaveLive bool
	// A delayed retry commits with any earlier answers in this pass.
	retry *mcpLookupFault
}

// settleDrain schedules what follows a driver's pass, inside the settlement's
// transaction under the session lock, after the pass's results are appended.
// First the wake, per thread: every running thread whose own calls are all
// answered gets its model_turn (Enqueue dedupes against a live one). Then the
// chain: the exec kind the session's runnable calls still need — mcp_exec
// first, then web_exec, then tool_exec, the precedence every settlement
// shares — handed this very item back when it is the driver's own kind (a
// call committed under the live item by a sibling's settlement is found by
// the re-scan, never stranded: Enqueue is keyed over the live states, so a
// fresh item of this kind would drop on conflict), enqueued and the item
// completed when it is another's, the item completed when nothing is left.
// leaveLive is the fault path: the item stays leased for the reclaim to retry
// what it could not answer (the lease asserted, so a claim lost while blocked
// on the lock commits nothing) — the chain to another kind still runs, since
// only that kind's driver can answer those calls — unless nothing runnable
// of any kind remains, when it has nothing left to do and completes.
func (e *Executor) settleDrain(ctx context.Context, tx pgx.Tx, item *queue.Item, opts drainOptions) error {
	own := item.Kind

	idled := false
	if opts.reset != nil {
		paused, err := e.pauseAfterReset(ctx, tx, item.SessionID, opts.reset)
		if err != nil {
			return err
		}
		idled = paused
	}
	if opts.dispatch != "" {
		paused, err := e.log.PauseDispatched(ctx, tx, item.SessionID, opts.dispatch, opts.unknown)
		if paused {
			// The failed call is answered. Hand runnable siblings back
			// immediately and check whether to harvest on a full idle.
			opts.leaveLive = false
			idled = true
		}
		if err != nil {
			return err
		}
	}
	toolThreads, err := events.ToolFlowThreads(ctx, tx, item.SessionID)
	if err != nil {
		return err
	}
	for _, tid := range toolThreads {
		flow, err := e.log.AdvanceThreadTools(ctx, tx, item.SessionID, tid, func(name string) bool { return toolset.IsWebTool(name) || toolset.IsDelegationTool(name) })
		if err != nil {
			return err
		}
		moved, err := e.log.SettleToolFlow(ctx, tx, item.SessionID, tid, flow)
		if err != nil {
			return err
		}
		idled = idled || (moved != nil && *moved == domain.SessionIdle)
	}
	threads, err := events.ResumableThreads(ctx, tx, item.SessionID)
	if err != nil {
		return err
	}
	for _, tid := range threads {
		if _, err := e.queue.EnqueueThread(ctx, tx, item.EnvironmentID, item.SessionID, tid, queue.ModelTurn); err != nil {
			return err
		}
	}
	class, err := events.RunnableExecClass(ctx, tx, item.SessionID, nil, nil,
		toolset.IsWebTool, toolset.IsDelegationTool)
	if err != nil {
		return err
	}

	if idled && class == events.ExecNone {
		var status domain.SessionStatus
		var envKind string
		if err := tx.QueryRow(ctx,
			`SELECT s.status, e.kind FROM sessions s JOIN environments e ON e.id=s.environment_id
			 WHERE s.id=$1`, item.SessionID.String()).Scan(&status, &envKind); err != nil {
			return err
		}
		if status == domain.SessionIdle && envKind == string(domain.EnvCloud) {
			if _, err := e.queue.EnqueueOutputsHarvest(ctx, tx, item.EnvironmentID, item.SessionID, false); err != nil {
				return err
			}
		}
	}
	kind := execKinds[class]
	// A call can interrupt a delayed discovery pass. Keep its item until
	// discovery itself settles, even after the last call is answered.
	discovery := own == queue.MCPExec && hasPendingDiscovery(item.MCPLookup)
	if kind == "" && !discovery {
		return e.queue.Complete(ctx, tx, item)
	}
	if kind != "" && kind != own {
		if _, err := e.queue.Enqueue(ctx, tx, item.EnvironmentID, item.SessionID, kind); err != nil {
			return err
		}
	}
	switch {
	case opts.leaveLive:
		// The reclaim's pass answers what it can; its complete settlement
		// chains whatever else is left.
		return e.queue.Assert(ctx, tx, item)
	case kind == own && opts.retry != nil:
		// A thread interrupt can answer this use after the watch stopped.
		// A runnable sibling must not inherit its backoff.
		answered, err := events.Answered(ctx, tx, item.SessionID, domain.ID(opts.retry.operation))
		if err != nil {
			return err
		}
		if answered {
			delete(item.MCPLookup, opts.retry.operation)
			return e.queue.Requeue(ctx, tx, item)
		}
		op := opts.retry.operation
		return e.queue.RequeueMCPLookup(ctx, tx, item, op, lookupDelay(item.MCPLookup[op]))
	case kind == own || discovery:
		return e.queue.Requeue(ctx, tx, item)
	default:
		return e.queue.Complete(ctx, tx, item)
	}
}

// answeredWatch is the drivers' answered-means-cancelled check for a call in
// flight (decision 9): a thread-scoped interrupt answers its thread's calls
// itself and never stops the shared exec item, so the item's lease keeper
// cannot tell the driver — this does, on the keeper's own beat. It returns a
// context cancelled once a result references the use, and a stop func the
// caller runs when the call returns, which reports whether the watch was
// what cancelled it (a late result for such a call is dropped by the
// caller — and once more, under the lock, by commitResults, for the answer
// that lands between the last beat and the return). The check is
// best-effort: a failed read is one missed beat, never a cancelled call; the
// read runs under the watch's own context, so stopping the watch never waits
// on a read in flight.
func (e *Executor) answeredWatch(ctx context.Context, sid, useID domain.ID, beat time.Duration) (context.Context, func() bool) {
	wctx, cancel := context.WithCancel(ctx)
	if beat <= 0 {
		beat = time.Second
	}
	done := make(chan struct{})
	answered := false
	go func() {
		defer close(done)
		t := time.NewTicker(beat)
		defer t.Stop()
		for {
			select {
			case <-wctx.Done():
				return
			case <-t.C:
				if ok, err := events.Answered(wctx, e.pool, sid, useID); err == nil && ok {
					answered = true
					cancel()
					return
				}
			}
		}
	}()
	return wctx, func() bool {
		cancel()
		<-done
		return answered
	}
}

// commitResults appends a driver's results and runs its settlement in one
// transaction under the session row lock, dropping first any result whose
// call is already answered on the log — a thread-scoped interrupt's own
// result committed between the watch's last beat and the call's return
// (decision 9), or a sibling claimant's: a late result is dropped under the
// lock, never appended as a second answer every replay would then carry. An
// event riding beside a dropped result — the MCP lane's failure explaining
// it — goes with it. One query for the whole batch, so the lock is held for
// two round trips however large it is. An emptied batch still settles.
func (e *Executor) commitResults(ctx context.Context, item *queue.Item, results []events.NewEvent, settle func(context.Context, pgx.Tx) error) error {
	return e.commitRun(ctx, e.pool, item, &toolRun{results: results}, settle)
}

func (e *Executor) commitRun(ctx context.Context, db runDB, item *queue.Item, run *toolRun, settle func(context.Context, pgx.Tx) error) error {
	ctx = workspace.WithID(ctx, item.WorkspaceID)
	sid := item.SessionID
	results := run.results
	tx, err := db.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var before, after domain.SessionStatus
	if err := tx.QueryRow(ctx, `SELECT status FROM sessions WHERE id=$1 AND workspace_id=$2 FOR UPDATE`,
		sid, item.WorkspaceID).Scan(&before); err != nil {
		return err
	}
	approvalThreads, err := events.PendingApprovalThreads(ctx, tx, sid)
	if err != nil {
		return err
	}
	refs := make([]domain.ID, len(results))
	for i, r := range results {
		refs[i] = resultRef(r)
	}
	answered, err := events.AnsweredSet(ctx, tx, sid, refs)
	if err != nil {
		return err
	}
	kept := results[:0:0]
	var dropped domain.ID
	for i, r := range results {
		switch {
		case refs[i] != "" && answered[refs[i]]:
			dropped = refs[i]
		case refs[i] == "" && dropped != "" && r.Type == domain.EventSessionError:
			// The failure beside the result just dropped.
		default:
			dropped = ""
			kept = append(kept, r)
		}
	}
	// Resolve persistence before serializing the corresponding answer.
	// Lease validation, memory versions and results share this transaction.
	if run.check != nil && answered[run.check.use] {
		// The interrupt won during readback. End this pass here, as
		// when the watcher sees it. A second pass through even an
		// already answered tail would sync the dropped write again.
		// The final drain requeues any runnable sibling.
		run.memory = nil
		run.tail = nil
	} else {
		if err := e.settleMemory(ctx, tx, run.memory); err != nil {
			return err
		}
		if err := run.check.confirm(run.memory, kept); err != nil {
			return err
		}
	}
	// Only a committed sandbox success permits replacing the old downloads.
	// Check after interrupt filtering and memory confirmation. A lost lease
	// rolls this transition back with the result.
	if item.Kind == queue.ToolExec {
		for _, r := range kept {
			if r.Type != domain.EventAgentToolResult {
				continue
			}
			var result struct {
				IsError *bool `json:"is_error"`
			}
			if err := json.Unmarshal(r.Payload, &result); err != nil {
				return err
			}
			if result.IsError == nil || *result.IsError {
				continue
			}
			if _, err := tx.Exec(ctx, `UPDATE session_sandbox_instances SET output_state='needs_harvest'
                WHERE workspace_id=$1 AND session_id=$2 AND output_state='needs_tool' AND NOT reset_pending`, item.WorkspaceID, sid); err != nil {
				return err
			}
			break
		}
	}
	if _, err := e.log.AppendInTx(ctx, tx, sid, kept, events.AppendOptions{Then: settle}); err != nil {
		return err
	}
	var approvalWaits []float64
	for _, tid := range approvalThreads {
		seconds, err := events.ClearedApprovalWait(ctx, tx, sid, tid)
		if err != nil {
			return err
		}
		if seconds != nil {
			approvalWaits = append(approvalWaits, *seconds)
		}
	}
	if err := tx.QueryRow(ctx, `SELECT status FROM sessions WHERE id=$1 AND workspace_id=$2`, sid, item.WorkspaceID).Scan(&after); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	if before != after {
		events.RecordSessionStatus(ctx, after)
	}
	for _, seconds := range approvalWaits {
		events.RecordApprovalWait(ctx, seconds)
	}
	return nil
}

// resultRef is the tool-use id a driver's result answers (agent.tool_result's
// tool_use_id, agent.mcp_tool_result's mcp_tool_use_id); empty for an event
// that answers none (the MCP lane's session.error beside a result).
func resultRef(r events.NewEvent) domain.ID {
	var ref struct {
		ToolUseID    string `json:"tool_use_id"`
		MCPToolUseID string `json:"mcp_tool_use_id"`
	}
	_ = json.Unmarshal(r.Payload, &ref)
	if ref.MCPToolUseID != "" {
		return domain.ID(ref.MCPToolUseID)
	}
	return domain.ID(ref.ToolUseID)
}
