package executor

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sandbox"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/toolset"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/workspace"
)

type workspaceReset struct{ instance string }

func (*workspaceReset) Error() string { return "sandbox workspace was reset" }

// Called under the sandbox advisory lock. A new layer is not safe for use
// until the user has been told and the pending calls have been answered.
// Keep that obligation through a lost lease or a later checkpoint restore.
func observeInstance(ctx context.Context, q rowQueryer, sid domain.ID, instance string) error {
	if instance == "" {
		return errors.New("missing sandbox instance ID")
	}
	var prior string
	var pending bool
	err := q.QueryRow(ctx, `SELECT COALESCE(instance_id,''),reset_pending FROM session_sandbox_instances WHERE session_id=$1 AND workspace_id=$2`, sid.String(), workspace.ID(ctx)).Scan(&prior, &pending)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("read sandbox instance: %w", err)
	}
	if instance != prior {
		err = q.QueryRow(ctx, `INSERT INTO session_sandbox_instances(session_id,instance_id,workspace_id)
   VALUES($1,$2,$3) ON CONFLICT (workspace_id,session_id) DO UPDATE SET
     instance_id=excluded.instance_id,
     reset_pending=session_sandbox_instances.reset_pending OR COALESCE(
       session_sandbox_instances.instance_id <> excluded.instance_id,
       session_sandbox_instances.output_state <> 'needs_tool')
   RETURNING reset_pending`, sid.String(), instance, workspace.ID(ctx)).Scan(&pending)
		if err != nil {
			return fmt.Errorf("record sandbox instance: %w", err)
		}
	}
	if pending {
		return &workspaceReset{instance}
	}
	return nil
}

// Re-evaluate the batch under the same lock as interrupts. Commit the
// errors, pause, acknowledgement and work-item settlement atomically.
func (e *Executor) pauseAfterReset(ctx context.Context, tx pgx.Tx, sid domain.ID, reset *workspaceReset) (bool, error) {
	paused, err := e.log.PauseWorkspaceReset(ctx, tx, sid, toolset.SandboxToolNames())
	if err != nil || !paused {
		return false, err
	}
	ack, err := tx.Exec(ctx, `UPDATE session_sandbox_instances SET output_state='needs_tool', reset_pending=false
  WHERE session_id=$1 AND instance_id=$2 AND reset_pending AND workspace_id=$3`, sid.String(), reset.instance, workspace.ID(ctx))
	if err != nil {
		return false, err
	}
	if ack.RowsAffected() != 1 {
		return false, errors.New("sandbox changed during reset notification")
	}
	return true, nil
}

// Check the workspace under the sandbox lock. Before provisioning, record
// the identity of an older deployment's layer or the fact that it is gone.
// If grading skips provision, also check known identities. A NULL identity
// in needs_tool is a loss we already reported before creating a replacement.
func (e *Executor) identifyWorkspace(ctx context.Context, conn *pgxpool.Conn, sid domain.ID, checkKnown bool) error {
	// A prior holder may have seen a replacement and lost its lease
	// before notifying the user. Refresh that identity under the lock
	// so this notice covers any further loss before it was delivered.
	var previous string
	var pending bool
	err := conn.QueryRow(ctx, `SELECT COALESCE(instance_id,''), reset_pending FROM session_sandbox_instances
        WHERE workspace_id=$1 AND session_id=$2 AND (
          (output_state='current' AND NOT reset_pending AND instance_id IS NULL)
          OR ($3 AND (reset_pending OR instance_id IS NOT NULL OR output_state='needs_harvest')))`, workspace.ID(ctx), sid.String(), checkKnown).Scan(&previous, &pending)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	found, err := e.existingInstance(ctx, sid, nil)
	if errors.Is(err, sandbox.ErrNotFound) {
		found = ""
	} else if err != nil {
		return err
	}
	if previous != "" && previous == found {
		return nil
	}
	lost := pending || found == "" || (previous != "" && previous != found)
	tag, err := conn.Exec(ctx, `UPDATE session_sandbox_instances
 SET instance_id=NULLIF($3::text,''),reset_pending=$5
 WHERE workspace_id=$1 AND session_id=$2 AND COALESCE(instance_id,'')=$4 AND reset_pending=$6`, workspace.ID(ctx), sid.String(), found, previous, lost, pending)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return errors.New("sandbox changed during adoption")
	}
	return nil
}

// A grading pass that skips provisioning must still identify the current
// layer before reporting a loss. It may have changed since the last notice.
func (e *Executor) checkWorkspaceBeforeGrading(ctx context.Context, sid domain.ID) error {
	conn, err := e.lockSandbox(ctx, sid)
	if err != nil {
		return err
	}
	defer conn.Release()
	defer unlockSession(conn, sid)
	marker, _, err := checkpointMarker(ctx, conn, sid)
	if err != nil || marker == "ready" {
		return err
	}
	return e.identifyWorkspace(ctx, conn, sid, true)
}

// A provision can create a sandbox and lose its reply before the new
// identity is recorded. Never let an idle pass publish that layer or
// turn it into a checkpoint that would hide the loss on the next turn.
// The reaper supplies the workspace from the locked classification.
// An outputs harvest uses the workspace of the claimed item.
func (e *Executor) publishableInstance(ctx context.Context, q rowQueryer, sid domain.ID, sb sandbox.Sandbox) (string, error) {
	var blocked bool
	var prior string
	err := q.QueryRow(ctx, `SELECT COALESCE(c.state='ready',false) OR COALESCE(i.reset_pending,false),
    COALESCE(i.instance_id,'')
  FROM sessions s
  LEFT JOIN session_checkpoints c ON c.session_id=s.id
  LEFT JOIN session_sandbox_instances i ON i.workspace_id=s.workspace_id AND i.session_id=s.id
  WHERE s.id=$1 AND s.workspace_id=$2`, sid.String(), workspace.ID(ctx)).Scan(&blocked, &prior)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil || blocked {
		return "", err
	}
	// A legacy sandbox can still be the only copy of these files.
	current, err := e.existingInstance(ctx, sid, sb)
	if errors.Is(err, sandbox.ErrNotFound) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if prior != "" && current != prior {
		return "", nil
	}
	return current, nil
}

// A stopped Docker container cannot be attached but still has a layer.
func (e *Executor) existingInstance(ctx context.Context, sid domain.ID, sb sandbox.Sandbox) (string, error) {
	var id string
	var err error
	if sb != nil {
		id = sb.InstanceID()
	} else {
		id, err = e.provider.ExistingInstanceID(ctx, sid)
	}
	if err == nil && id == "" {
		return "", errors.New("missing sandbox instance ID")
	}
	return id, err
}
