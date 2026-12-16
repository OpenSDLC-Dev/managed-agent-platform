package executor

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"strings"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/events"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/queue"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sandbox"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/toolset"
	"github.com/jackc/pgx/v5"
)

// A file tool knows what it wrote. A shell can change any writable mount.
// Either closes this pass before another tool can invalidate its evidence.
type memoryCheck struct {
	use     domain.ID
	stores  []string
	file    *toolset.MemoryWrite
	failure *toolset.ShellFailure
}

func checkMemoryWrite(u toolUse, res toolset.Result, mounts []memoryRef, archived map[string]bool) *memoryCheck {
	// A command may write before exiting nonzero or timing out. Validation
	// errors have no command status and leave no such effect to settle.
	if res.IsError && res.ShellFailure == nil {
		return nil
	}
	if res.MemoryWrite == nil && u.name != "bash" {
		return nil
	}
	check := &memoryCheck{use: u.id, file: res.MemoryWrite, failure: res.ShellFailure}
	for _, m := range mounts {
		if m.Access == "read_only" || archived[m.MemoryStoreID] {
			continue
		}
		if check.file != nil && !strings.HasPrefix(check.file.Path, m.MountPath+"/") {
			continue
		}
		check.stores = append(check.stores, m.MemoryStoreID)
	}
	if len(check.stores) == 0 && check.file == nil {
		return nil
	}
	return check
}

// The new baseline is built under the store lock. Only an accepted push
// or agreement with the head can record the requested content hash.
func (c *memoryCheck) confirmed(ms *memorySync) bool {
	if ms == nil || len(c.stores) == 0 {
		return false
	}
	// memoryMounts orders both lists by store ID. A store omitted during
	// materialization leaves a gap and cannot pass this check.
	confirmed := 0
	for _, st := range ms.stores {
		if confirmed == len(c.stores) {
			break
		}
		if st.ref.MemoryStoreID != c.stores[confirmed] {
			continue
		}
		if st.skipped {
			return false
		}
		if c.file != nil {
			path := strings.TrimPrefix(c.file.Path, st.ref.MountPath)
			if st.local[path] != c.file.SHA256 || st.next.Synced[path] != c.file.SHA256 {
				return false
			}
		} else if st.pullOnly || st.restamp || st.counts.conflict+st.counts.refused+st.counts.withheld > 0 ||
			!maps.Equal(st.local, st.next.Synced) {
			// A pull without a conflict can undo a shell deletion
			// when landing the baseline failed. Require the actual tree.
			return false
		}
		confirmed++
	}
	return confirmed == len(c.stores)
}

// Answer the executed call exactly once, including when its store was
// omitted from the sync or rolled back to a savepoint. Preserve routing.
func (c *memoryCheck) confirm(ms *memorySync, kept []events.NewEvent) error {
	if c == nil || c.confirmed(ms) {
		return nil
	}
	for i := range kept {
		if resultRef(kept[i]) != c.use {
			continue
		}
		message := "The tool ran, but its memory changes could not be confirmed in the store. Other effects may have occurred. Check the store before retrying."
		if c.failure != nil {
			message = c.failure.WithNote(message)
		}
		ev, err := toolResultEvent(c.use, toolset.Result{IsError: true, Content: message})
		if err != nil {
			return err
		}
		kept[i].Payload = ev.Payload
		break
	}
	return nil
}

// File receipts identify the physical mount. Check only that mount
// between calls. A shell and the end of the batch still sync every store.
func (r *toolRun) memoryScope(synced []memoryRef) []memoryRef {
	if len(r.tail) == 0 || r.check == nil || r.check.file == nil {
		return synced
	}
	return slices.DeleteFunc(slices.Clone(synced), func(m memoryRef) bool {
		return !slices.Contains(r.check.stores, m.MemoryStoreID)
	})
}

type runDB interface {
	queue.DB
	Begin(context.Context) (pgx.Tx, error)
}

// Commit the prefix with its memory versions but leave the item active.
// The keeper protects the sandbox pulls and baseline updates that follow.
// After a crash, a new owner skips the answered prefix in the event log.
func (e *Executor) commitMemoryRun(ctx context.Context, item *queue.Item, keeper *queue.LeaseKeeper, run *toolRun) ([]memoryRef, error) {
	defer run.memory.end(ctx)
	var db runDB = e.pool
	if run.memory != nil {
		// Acquire before validating the lease. A stale claimant waiting
		// behind a newer provision cannot commit or touch its files.
		// Reuse the connection to avoid waiting for a second pool slot.
		conn, err := e.lockSandbox(ctx, item.SessionID)
		if err != nil {
			return nil, err
		}
		defer conn.Release()
		defer unlockSession(conn, item.SessionID)
		db = conn
	}
	if err := e.commitRun(ctx, db, item, run, func(ctx context.Context, tx pgx.Tx) error {
		if err := run.skills.record(ctx, tx, item.SessionID); err != nil {
			return err
		}
		return keeper.AssertLive(ctx, tx)
	}); err != nil {
		return nil, err
	}
	keeper.Progress()
	// The result has committed. A failed acknowledgement leaves the pull
	// pending, so the next tool waits for a fresh sync without replay.
	applied := applyMemory(ctx, db, run.memory)
	keeper.Progress()
	return applied.pending, ctx.Err()
}

// Recompute a failed pull once under the same claim. A partial write
// may have landed, and the store may have changed in the meantime.
// The already committed tool and its answer are never part of this retry.
func (e *Executor) retryMemoryPull(ctx context.Context, sb sandbox.Sandbox, item *queue.Item, keeper *queue.LeaseKeeper, refs []memoryRef, unanswered map[string]bool) (bool, error) {
	retry := toolRun{memory: readMemory(ctx, e.pool, sb, item.SessionID, refs, keeper.Progress)}
	if retry.memory == nil {
		return false, nil
	}
	for _, st := range retry.memory.stores {
		if unanswered[st.ref.MemoryStoreID] && !st.markerOK {
			// No evidence this directory was ever ours. Leave it untouched
			// until the next materialization, including if it looks empty.
			retry.memory.end(ctx)
			return false, nil
		}
	}
	pending, err := e.commitMemoryRun(ctx, item, keeper, &retry)
	if err != nil {
		if ctx.Err() != nil || errors.Is(err, queue.ErrLeaseLost) {
			return false, err
		}
		// The retry itself may have timed out acquiring the sandbox lock.
		// Settle the untouched tail separately under a live claim.
		slog.WarnContext(ctx, "memory refresh retry failed", "session_id", item.SessionID, "err", err)
		return false, nil
	}
	// applyMemory distinguishes an unknown or failed pull from a local
	// push that rolled back without affecting the sandbox view.
	return len(pending) == 0, nil
}

// Only unanswered calls get this error. commitRun still filters any
// interrupt that arrived while the refresh was in progress.
func unrefreshedTools(uses []toolUse, skills skillRecords) (toolRun, error) {
	run := toolRun{skills: skills}
	for _, u := range uses {
		ev, err := toolResultEvent(u.id, toolset.Result{IsError: true, Content: "The tool did not run because the sandbox could not load the latest memory changes. Check the memory store before trying again."})
		if err != nil {
			return toolRun{}, err
		}
		ev.ThreadID, ev.CrossPosted = u.thread, u.crossPosted
		run.results = append(run.results, ev)
	}
	return run, nil
}
