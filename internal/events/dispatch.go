package events

import (
	"context"
	"errors"
	"fmt"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/workspace"
	"github.com/jackc/pgx/v5"
)

// ErrToolUnavailable covers a lost race to either dispatch or answer.
var ErrToolUnavailable = errors.New("tool use is no longer available for dispatch")

// ErrToolAnswered marks an interrupt or other answer that won before dispatch.
// An unanswered start is a different case and must still be recovered.
var ErrToolAnswered = fmt.Errorf("%w: tool use already answered", ErrToolUnavailable)

// StartTool runs under the session lock after the caller proves its claim.
// Commit this marker before dispatch. A crash in the gap can conservatively
// report an unknown outcome, but it cannot authorize a second dispatch.
func StartTool(ctx context.Context, tx pgx.Tx, sid, id domain.ID, family domain.EventType) error {
	tag, err := tx.Exec(ctx, `UPDATE events tu SET tool_dispatched = true
          WHERE tu.session_id = $1 AND tu.id = $2 AND tu.type = $3 AND tu.workspace_id = $5
            AND NOT tu.tool_dispatched AND NOT `+answeredBy(4), sid.String(), id.String(), string(family), toolResultTypes, workspace.ID(ctx))
	if err != nil {
		return fmt.Errorf("record tool dispatch: %w", err)
	}
	if tag.RowsAffected() != 1 {
		if answered, err := Answered(ctx, tx, sid, id); err != nil {
			return err
		} else if answered {
			return fmt.Errorf("%w: %s", ErrToolAnswered, id)
		}
		return fmt.Errorf("%w: %s", ErrToolUnavailable, id)
	}
	return nil
}

// DispatchedTools selects only this driver's unanswered starts. A confirmed
// result, including a concurrent interrupt, always wins over its marker.
func DispatchedTools(ctx context.Context, q Querier, sid domain.ID, family domain.EventType) ([]ToolUseRef, error) {
	return scanToolUseRefs(q.Query(ctx, `SELECT tu.id, tu.type, COALESCE(tu.thread_id,''), tu.cross_posted
           FROM events tu
          WHERE tu.session_id = $1 AND tu.type = $2 AND tu.workspace_id = $4
            AND tu.tool_dispatched AND NOT `+answeredBy(3)+` ORDER BY tu.seq`, sid.String(), string(family), toolResultTypes, workspace.ID(ctx)))
}

const (
	unknownResult = "The outcome of this tool call is unknown. It may have taken effect. Check the outcome before deciding what to do next."
	notRunResult  = "This tool call was closed because another call had an unknown outcome."
)

// UnknownTool carries an optional diagnosis for a specific started call.
// A replacement executor may have only the durable dispatch marker.
type UnknownTool struct {
	ID     domain.ID
	Detail string
}

// SessionEnvironmentKind selects the result family for abandoned built-ins.
// The platform runs MCP on both cloud and self-hosted sessions.
func SessionEnvironmentKind(ctx context.Context, q Querier, sid domain.ID) (domain.EnvironmentKind, error) {
	var kind domain.EnvironmentKind
	err := q.QueryRow(ctx, `SELECT e.kind FROM sessions s JOIN environments e ON e.id=s.environment_id
    WHERE s.id=$1 AND s.workspace_id=$2`, sid, workspace.ID(ctx)).Scan(&kind)
	return kind, err
}

// PauseDispatched holds the session lock through answers, status changes
// and settlement. Only threads with an unresolved start are paused. Close
// the rest of their turn so new input never resumes an old tool use.
func (l *Log) PauseDispatched(ctx context.Context, tx pgx.Tx, sid domain.ID, family domain.EventType, cause UnknownTool) (bool, error) {
	pending, err := DispatchedTools(ctx, tx, sid, family)
	if err != nil || len(pending) == 0 {
		return false, err
	}
	env, err := SessionEnvironmentKind(ctx, tx, sid)
	if err != nil {
		return false, err
	}
	result, err := l.pauseTools(ctx, tx, sid, pending, pauseCause{UnknownTool: cause}, env)
	return result.Paused, err
}

// RunnableWorkerEffects lists permitted worker calls that may change state.
// A self-hosted worker can execute approved calls before an earlier custom
// response arrives. Only processing the results waits for their log order.
func RunnableWorkerEffects(ctx context.Context, q Querier, sid domain.ID) ([]ToolUseRef, error) {
	return scanToolUseRefs(q.Query(ctx, `SELECT tu.id,tu.type,COALESCE(tu.thread_id,''),tu.cross_posted FROM events tu
        WHERE `+runnableToolUse+` AND tu.workspace_id=$6 AND tu.payload->>'name'=ANY($7) ORDER BY tu.seq`,
		sid, []string{string(domain.EventAgentToolUse)}, toolResultTypes, []string{}, []string{}, workspace.ID(ctx), []string{"bash", "write", "edit"}))
}

// ToolPause describes the scheduling work left to a worker recovery.
type ToolPause struct {
	Paused          bool
	WokeCoordinator bool
	Moves           []domain.SessionStatus
}

// RecordMoves counts the API's session transitions in order, after commit.
func (p ToolPause) RecordMoves(ctx context.Context) {
	for _, st := range p.Moves {
		RecordSessionStatus(ctx, st)
	}
}

// PauseWorkerTools writes the same answers the SDK uses to reconcile
// self-hosted work on reconnect, including for a lost stock-worker lease.
func (l *Log) PauseWorkerTools(ctx context.Context, tx pgx.Tx, sid domain.ID, pending []ToolUseRef) (ToolPause, error) {
	return l.pauseTools(ctx, tx, sid, pending, pauseCause{}, domain.EnvSelfHosted)
}

// The other driver can have in-flight effects on the same thread. Their
// outcomes are also unknown. Only the recovering driver's calls select
// which threads pause.
func otherDriverEffects(ctx context.Context, tx pgx.Tx, sid domain.ID, env domain.EnvironmentKind, driver domain.EventType) ([]ToolUseRef, error) {
	if driver == domain.EventAgentToolUse {
		return DispatchedTools(ctx, tx, sid, domain.EventAgentMCPToolUse)
	}
	if env == domain.EnvSelfHosted {
		// Only queued work can still negotiate. Serialize that first ack
		// with the pause without delaying heartbeats on active work. A
		// separate read sees any acknowledgement committed while waiting.
		if _, err := tx.Exec(ctx, `SELECT id FROM work_items
            WHERE session_id=$1 AND workspace_id=$2 AND kind='tool_exec'
              AND state='queued' FOR UPDATE`, sid, workspace.ID(ctx)); err != nil {
			return nil, err
		}
		var stock bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM work_items
            WHERE session_id=$1 AND workspace_id=$2 AND kind='tool_exec'
              AND state IN ('starting','active','stopping') AND acknowledged_at IS NOT NULL
              AND dispatch_work_id IS DISTINCT FROM id)`, sid, workspace.ID(ctx)).Scan(&stock); err != nil {
			return nil, err
		}
		if stock {
			return RunnableWorkerEffects(ctx, tx, sid)
		}
	}
	return DispatchedTools(ctx, tx, sid, domain.EventAgentToolUse)
}

type pauseCause struct {
	UnknownTool
	reset bool
}

// PauseWorkspaceReset closes every thread with an unanswered sandbox call
// under the session lock. A preceding web call or a permission check can
// delay execution until after another thread acknowledges the reset.
func (l *Log) PauseWorkspaceReset(ctx context.Context, tx pgx.Tx, sid domain.ID, sandboxNames []string) (bool, error) {
	pending, err := scanToolUseRefs(tx.Query(ctx, `SELECT tu.id,tu.type,COALESCE(tu.thread_id,''),tu.cross_posted FROM events tu
        WHERE `+unansweredToolUse+` AND tu.workspace_id=$5 AND tu.payload->>'name'=ANY($6) ORDER BY tu.seq`,
		sid, []string{string(domain.EventAgentToolUse)}, toolResultTypes, []string{}, workspace.ID(ctx), sandboxNames))
	if err != nil {
		return false, err
	}
	result, err := l.pauseTools(ctx, tx, sid, pending, pauseCause{reset: true}, domain.EnvCloud)
	return result.Paused, err
}

func (l *Log) pauseTools(ctx context.Context, tx pgx.Tx, sid domain.ID, pending []ToolUseRef, cause pauseCause, env domain.EnvironmentKind) (ToolPause, error) {
	if len(pending) == 0 {
		return ToolPause{}, nil
	}
	others, err := otherDriverEffects(ctx, tx, sid, env, pending[0].Type)
	if err != nil {
		return ToolPause{}, err
	}
	started := make(map[string]bool, len(others)+len(pending))
	for _, use := range others {
		started[use.ID] = true
	}
	for _, use := range pending {
		started[use.ID] = !cause.reset
	}
	seen := map[domain.ID]bool{}
	var result ToolPause
	for _, use := range pending {
		tid := use.ThreadID
		if seen[tid] {
			continue
		}
		seen[tid] = true
		calls, err := UnansweredThreadToolUses(ctx, tx, sid, tid, nil)
		if err != nil {
			return ToolPause{}, err
		}
		answers, err := closeToolCalls(calls, env, func(id string) string {
			if started[id] {
				if id == cause.ID.String() && cause.Detail != "" {
					return cause.Detail
				}
				return unknownResult
			}
			if cause.reset {
				if _, inBatch := started[id]; inBatch {
					return "The sandbox workspace was reset. Its previous files are unavailable. This tool did not run and will not be replayed."
				}
				return "This pending call was closed because the sandbox workspace was reset."
			}
			return notRunResult
		})
		if err != nil {
			return ToolPause{}, err
		}
		if len(answers) == 0 {
			continue
		}
		if err := StampSupersededAnswers(ctx, tx, sid, calls, *answers[0].ProcessedAt); err != nil {
			return ToolPause{}, err
		}
		if _, err := l.AppendInTx(ctx, tx, sid, answers, AppendOptions{}); err != nil {
			return ToolPause{}, err
		}

		// A result received out of order was already on the log. It keeps
		// its payload and can now be processed behind the missing answer.
		flow, err := l.AdvanceThreadTools(ctx, tx, sid, tid, func(string) bool { return false })
		if err != nil {
			return ToolPause{}, err
		}
		if flow.Unsettled {
			return ToolPause{}, fmt.Errorf("unsettled tools after pausing thread %s", tid)
		}
		instruction := "Send a new message to this thread to continue."
		if tid != "" {
			instruction = fmt.Sprintf("Send a new message with session_thread_id %s to continue.", tid)
		}
		detail := map[string]any{
			"type": "unknown_error", "retry_status": map[string]string{"type": "terminal"},
			"message": fmt.Sprintf("The result of tool call %s is unknown. It may have taken effect. This thread is paused. Check the outcome first. %s", use.ID, instruction),
		}
		if cause.reset {
			detail["retry_status"] = map[string]string{"type": "exhausted"}
			detail["message"] = fmt.Sprintf("The sandbox workspace was reset and its previous files are unavailable. Earlier downloads may be out of date. Tool call %s and the rest of its sandbox batch did not run. This thread is paused. %s", use.ID, instruction)
		}
		if use.Type == domain.EventAgentMCPToolUse {
			// Even after a crash, report the server on the original call.
			// Neither endpoint credentials nor gateway text belong here.
			var server string
			if err := tx.QueryRow(ctx, `SELECT COALESCE(payload->>'mcp_server_name','') FROM events
				WHERE session_id=$1 AND id=$2 AND workspace_id=$3`, sid, use.ID, workspace.ID(ctx)).Scan(&server); err != nil {
				return ToolPause{}, err
			}
			detail["type"] = "mcp_connection_failed_error"
			detail["mcp_server_name"] = server
		}
		notice := NewEvent{Type: domain.EventSessionError, ThreadID: tid, CrossPosted: tid != "", Payload: mustJSON(map[string]any{"error": detail})}
		batch := []NewEvent{notice}
		if tid != "" {
			stopped, err := ChildEndedNotice(ctx, tx, sid, tid, func(name string) string {
				const resume = "\n\nOnly a new user message to this child can resume it. Do not repeat the call."
				if cause.reset {
					return fmt.Sprintf("[agent %s paused because the sandbox workspace was reset. Tool call %s did not run]"+resume, name, use.ID)
				}
				return fmt.Sprintf("[agent %s paused because the outcome of tool call %s is unknown]"+resume, name, use.ID)
			})
			if err != nil {
				return ToolPause{}, err
			}
			if stopped != nil {
				// Check for other busy children before idling this one. The
				// caller enqueues the coordinator if delivery wakes it.
				told, err := DeliverThreadEnded(ctx, tx, sid, tid, *stopped)
				if err != nil {
					return ToolPause{}, err
				}
				if told.Moved != nil {
					result.Moves = append(result.Moves, *told.Moved)
				}
				batch = append(batch, told.Events()...)
				result.WokeCoordinator = result.WokeCoordinator || told.Woke()
			}
		}
		status, moved, err := TransitionThread(ctx, tx, sid, ThreadTransition{ThreadID: tid, Status: domain.SessionIdle, Stop: &domain.StopReason{Type: domain.StopRetriesExhausted}, Reemit: true})
		if err != nil {
			return ToolPause{}, err
		}
		if err := setToolPause(ctx, tx, sid, tid, true); err != nil {
			return ToolPause{}, err
		}
		if _, err := l.AppendInTx(ctx, tx, sid, append(batch, status...), AppendOptions{}); err != nil {
			return ToolPause{}, err
		}
		if moved != nil {
			result.Moves = append(result.Moves, *moved)
		}
		result.Paused = true
	}
	return result, nil
}

// ClearToolPause releases a thread only in the transaction accepting its
// next user.message. The caller holds the session lock.
func ClearToolPause(ctx context.Context, tx pgx.Tx, sid, tid domain.ID) error {
	return setToolPause(ctx, tx, sid, tid, false)
}

func setToolPause(ctx context.Context, tx pgx.Tx, sid, tid domain.ID, paused bool) error {
	if tid == "" {
		tid = domain.PrimaryThreadID(sid)
	}
	tag, err := tx.Exec(ctx, `UPDATE session_threads SET awaiting_tool_message=$3
		WHERE session_id=$1 AND id=$2 AND workspace_id=$4 AND archived_at IS NULL AND status='idle'`, sid, tid, paused, workspace.ID(ctx))
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return fmt.Errorf("missing idle thread %s for tool pause", tid)
	}
	return nil
}
