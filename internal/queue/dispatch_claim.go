package queue

import (
	"context"
	"errors"
	"fmt"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/events"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/workspace"
	"github.com/jackc/pgx/v5"
)

// StartTool uses the immutable claim generation. The lease keeper may
// concurrently extend the expiry, so only the database reads that value.
func (q *Queue) StartTool(ctx context.Context, item *Item, id domain.ID) error {
	var family domain.EventType
	switch item.Kind {
	case ToolExec:
		family = domain.EventAgentToolUse
	case MCPExec:
		family = domain.EventAgentMCPToolUse
	default:
		return errors.New("tool dispatch requires a tool claim")
	}
	ctx = workspace.WithID(ctx, item.WorkspaceID)
	return pgx.BeginFunc(ctx, q.pool, func(tx pgx.Tx) error {
		var one int
		if err := tx.QueryRow(ctx, `SELECT 1 FROM sessions WHERE id=$1 AND workspace_id=$2 FOR UPDATE`, item.SessionID.String(), item.WorkspaceID).Scan(&one); err != nil {
			return err
		}
		err := tx.QueryRow(ctx, `SELECT 1 FROM work_items
              WHERE id = $1 AND session_id = $2 AND kind = $3 AND claim_generation = $4
                AND workspace_id = $5 AND state = 'active' AND lease_expires_at > clock_timestamp()
              FOR UPDATE`,
			item.ID, item.SessionID, item.Kind, item.claimGeneration, item.WorkspaceID).Scan(&one)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("queue: start tool %s: %w", id, ErrLeaseLost)
		}
		if err != nil {
			return err
		}
		if err := events.StartTool(ctx, tx, item.SessionID, id, family); err != nil {
			return err
		}
		return CheckDispatchLease(ctx, tx, item.ID)
	})
}

// CheckDispatchLease validates a previously locked claim at the end of its start transaction.
// A WHERE predicate can run before FOR UPDATE waits on the work row.
// The event update can also block. Recheck after both writes are locked
// so an expired holder rolls back the marker instead of starting a tool.
func CheckDispatchLease(ctx context.Context, tx pgx.Tx, id domain.ID) error {
	var live bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM work_items
        WHERE id=$1 AND workspace_id=$2 AND lease_expires_at>clock_timestamp())`, id, workspace.ID(ctx)).Scan(&live); err != nil {
		return err
	}
	if !live {
		return fmt.Errorf("queue: start on %s: %w", id, ErrLeaseLost)
	}
	return nil
}
