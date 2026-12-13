package api

import (
	"context"
	"errors"
	"net/http"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/events"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/queue"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/unknownkey"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/workspace"
	"github.com/jackc/pgx/v5"
)

// A worker that acknowledged the negotiated protocol must obtain a receipt
// before each effect. A lost receipt can pause a call that never started.
func (s *server) startWorkerTool(r *http.Request) (any, error) {
	envID, wid, err := s.workScope(r)
	if err != nil {
		return nil, err
	}
	if err := checkWorkID(wid); err != nil {
		return nil, err
	}
	ctx := r.Context()
	work, err := s.queue.GetWork(ctx, envID, wid)
	if err != nil {
		return nil, mapWorkErr(err)
	}
	body, err := decodeObject(r)
	if err != nil {
		return nil, err
	}
	if k, ok := unknownkey.Least(body, "tool_use_id"); ok {
		return nil, errInvalid("unknown field %q", k)
	}
	id, err := requiredString(body, "tool_use_id")
	if err != nil {
		return nil, err
	}
	if !domain.WellFormedID(id, domain.PrefixEvent) {
		return nil, errInvalid("invalid tool_use_id")
	}
	sid := work.SessionID
	err = pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		// Poll rotates the work ID on every handout. Check it again under
		// lock so a worker cannot start work on an expired or replaced lease.
		var one int
		if err := tx.QueryRow(ctx, `SELECT 1 FROM sessions WHERE id=$1 AND environment_id=$2 AND workspace_id=$3 FOR UPDATE`, sid, envID, workspace.ID(ctx)).Scan(&one); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `SELECT 1 FROM work_items
            WHERE id=$1 AND session_id=$2 AND environment_id=$3 AND workspace_id=$4
              AND kind='tool_exec' AND reports_dispatch AND state IN ('starting','active')
              AND lease_expires_at>clock_timestamp() FOR UPDATE`, wid, sid, envID, workspace.ID(ctx)).Scan(&one); err != nil {
			return err
		}
		calls, err := runnableWorkerEffects(ctx, tx, sid)
		if err != nil {
			return err
		}
		for _, call := range calls {
			if call.ID == id {
				if err := events.StartTool(ctx, tx, sid, domain.ID(id), domain.EventAgentToolUse); err != nil {
					return err
				}
				return queue.CheckDispatchLease(ctx, tx, wid)
			}
		}
		return events.ErrToolUnavailable
	})
	if errors.Is(err, pgx.ErrNoRows) || errors.Is(err, events.ErrToolUnavailable) || errors.Is(err, queue.ErrLeaseLost) {
		return nil, errConflict("work item cannot start this tool call")
	}
	if err != nil {
		return nil, err
	}
	return domain.WorkToolStart{ToolUseID: domain.ID(id)}, nil
}

// An unmodified worker only acknowledges its item. Count every permitted
// command or file mutation that the worker could have executed.
func runnableWorkerEffects(ctx context.Context, tx pgx.Tx, sid domain.ID) ([]events.ToolUseRef, error) {
	return events.RunnableWorkerCalls(ctx, tx, sid, []string{"bash", "write", "edit"})
}

func (s *server) recoverWorker(ctx context.Context, tx pgx.Tx, envID, sid domain.ID, reports bool) (bool, error) {
	var pending []events.ToolUseRef
	var err error
	if reports {
		pending, err = events.DispatchedTools(ctx, tx, sid, domain.EventAgentToolUse)
	} else {
		pending, err = runnableWorkerEffects(ctx, tx, sid)
	}
	if err != nil {
		return false, err
	}
	result, err := s.log.PauseWorkerTools(ctx, tx, sid, pending)
	if err != nil {
		return false, err
	}
	if result.WokeCoordinator {
		_, err = s.queue.Enqueue(ctx, tx, envID, sid, queue.ModelTurn)
	}
	return result.Paused, err
}
