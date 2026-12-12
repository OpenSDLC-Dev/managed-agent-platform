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
	if item.Kind != ToolExec {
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
		return events.StartTool(ctx, tx, item.SessionID, id, domain.EventAgentToolUse)
	})
}
