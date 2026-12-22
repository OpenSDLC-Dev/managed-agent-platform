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

// A 409 on tool-start can mean either a stop or a lost claim. Expose only
// the stop bit for an acknowledged handout and the IDs the caller supplied.
func (s *server) workerStopStatus(r *http.Request) (any, error) {
	envID, wid, err := s.workScope(r)
	if err != nil {
		return nil, err
	}
	if err := checkWorkID(wid); err != nil {
		return nil, err
	}
	q, err := queryValues(r)
	if err != nil {
		return nil, err
	}
	ids := q["session_id"]
	if len(q) != 1 || len(ids) != 1 || !domain.WellFormedID(ids[0], domain.PrefixSession) {
		return nil, errInvalid("expected only one valid session_id")
	}
	sid := domain.ID(ids[0])
	stopping, err := s.queue.DispatchStopping(r.Context(), envID, wid, sid)
	if err != nil {
		return nil, mapWorkErr(err)
	}
	return domain.WorkStopStatus{ID: wid, EnvironmentID: envID, SessionID: sid, Stopping: stopping}, nil
}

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
              AND kind='tool_exec' AND dispatch_work_id=id AND state IN ('starting','active')
              AND lease_expires_at>clock_timestamp() FOR UPDATE`, wid, sid, envID, workspace.ID(ctx)).Scan(&one); err != nil {
			return err
		}
		calls, err := events.RunnableWorkerEffects(ctx, tx, sid)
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

func (s *server) recoverWorker(ctx context.Context, tx pgx.Tx, envID, sid domain.ID, reports bool) (events.ToolPause, error) {
	var pending []events.ToolUseRef
	var err error
	if reports {
		pending, err = events.DispatchedTools(ctx, tx, sid, domain.EventAgentToolUse)
	} else {
		pending, err = events.RunnableWorkerEffects(ctx, tx, sid)
	}
	if err != nil {
		return events.ToolPause{}, err
	}
	result, err := s.log.PauseWorkerTools(ctx, tx, sid, pending)
	if err != nil {
		return events.ToolPause{}, err
	}
	if result.WokeCoordinator {
		_, err = s.queue.Enqueue(ctx, tx, envID, sid, queue.ModelTurn)
	}
	return result, err
}
