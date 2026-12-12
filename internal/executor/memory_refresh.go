package executor

import (
	"bytes"
	"context"
	"errors"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/queue"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sandbox"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/workspace"
)

// Each file is replaced atomically, but a batch can fail between files.
// An accepted push or deletion has equal observed and target digests.
// An empty digest means absence, including a confirmed deletion.
type refreshPoint struct {
	Observed string `json:"observed"`
	Target   string `json:"target"`
	Step     int    `json:"step,omitempty"`
}

type refreshPaths map[string]refreshPoint

// Recover the comparison baseline before selecting local files to read.
// If a pull did not land, the observed file still needs to follow the
// store. Otherwise compare later edits against the confirmed target,
// including edits back to the bytes in the old on-disk baseline.
func (e *Executor) recoverBaseline(ctx context.Context, sb sandbox.Sandbox, sid domain.ID, st *storeSync) error {
	st.disk = st.baseline.Synced
	var paths refreshPaths
	err := e.pool.QueryRow(ctx, `SELECT revision::text, paths FROM session_memory_refreshes
        WHERE session_id=$1 AND memory_store_id=$2 AND workspace_id=$3`,
		sid.String(), st.ref.MemoryStoreID, workspace.ID(ctx)).Scan(&st.readRevision, &paths)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	through, err := st.appliedThrough(ctx, sb)
	if err != nil {
		return err
	}
	st.baseline.Synced = maps.Clone(st.disk)
	for path, point := range paths {
		base := point.Target
		if point.Step > through && st.local[path] == point.Observed {
			base = point.Observed
		}
		if base == "" {
			delete(st.baseline.Synced, path)
		} else {
			st.baseline.Synced[path] = base
		}
	}
	return nil
}

func (st *storeSync) refreshPaths() refreshPaths {
	paths := refreshPaths{}
	record := func(p string, step int) {
		paths[p] = refreshPoint{Observed: st.local[p], Target: st.next.Synced[p], Step: step}
	}
	for p, sha := range st.next.Synced {
		if sha == st.local[p] && sha != st.disk[p] {
			record(p, 0)
		}
	}
	// Preserve a committed deletion even across repeated failed applies.
	// A new memory may have the same path and bytes as the old one.
	for p := range st.disk {
		if st.local[p] == "" && st.next.Synced[p] == "" {
			record(p, 0)
		}
	}
	for _, p := range st.removals {
		record(p, removalsApplied)
	}
	for i, w := range st.writes {
		record(strings.TrimPrefix(w.Path, st.ref.MountPath), fileApplied(i))
	}
	return paths
}

// WriteFiles applies an ordered prefix. After the removals and after
// each pull, replace one small receipt outside the mount in the same
// batch. A previous batch's receipt cannot attest to this revision.
const removalsApplied = 1

func fileApplied(i int) int               { return removalsApplied + 1 + i }
func (st *storeSync) receiptPath() string { return baselinePath(st.ref.MemoryStoreID) + ".applied" }

func (st *storeSync) appliedThrough(ctx context.Context, sb sandbox.Sandbox) (int, error) {
	b, err := sb.ReadFile(ctx, st.receiptPath())
	if errors.Is(err, sandbox.ErrFileNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	revision, n, ok := strings.Cut(string(b), " ")
	if !ok || revision != st.readRevision {
		return 0, nil
	}
	step, err := strconv.Atoi(n)
	if err != nil || step < 0 {
		return 0, errors.New("invalid memory refresh receipt")
	}
	return step, nil
}

func (st *storeSync) withReceipts() []sandbox.FileWrite {
	writes := make([]sandbox.FileWrite, 0, 2*len(st.writes)+3)
	receipt := func(step int) {
		writes = append(writes, sandbox.FileWrite{Path: st.receiptPath(), Data: []byte(st.revision + " " + strconv.Itoa(step))})
	}
	if len(st.removals) > 0 {
		receipt(removalsApplied)
	}
	for i, w := range st.writes {
		writes = append(writes, w)
		receipt(fileApplied(i))
	}
	return writes
}

// A failed batch may stop between a rename and its receipt, or
// midway through the removals. While still holding the sandbox lock,
// record whatever can be confirmed. Keep the same revision fence.
func (st *storeSync) recordPartial(ctx context.Context, db queue.DB, sb sandbox.Sandbox, sid domain.ID) error {
	if len(st.writes)+len(st.removals) == 0 {
		return nil
	}
	local, err := memoryTree(ctx, sb, st.ref.MountPath)
	if err != nil {
		return err
	}
	paths := st.refreshPaths()
	changed := false
	for p, point := range paths {
		if point.Step != 0 && local[p] == point.Target {
			point.Observed = point.Target
			point.Step = 0
			paths[p] = point
			changed = true
		}
	}
	if !changed {
		return nil
	}
	_, err = db.Exec(ctx, `UPDATE session_memory_refreshes SET paths=$5
 WHERE session_id=$1 AND memory_store_id=$2 AND workspace_id=$3 AND revision=$4`, sid.String(), st.ref.MemoryStoreID, workspace.ID(ctx), st.revision, paths)
	return err
}

// Save only the paths involved in this apply, never the file contents.
// The result and this recovery state commit together. Every new apply
// gets a fresh revision so late acknowledgements cannot erase its work.
func (st *storeSync) stageRefresh(ctx context.Context, tx pgx.Tx, sid domain.ID) error {
	next := st.next.Encode()
	if len(st.writes) == 0 && len(st.removals) == 0 && !st.restamp && bytes.Equal(next, st.raw) {
		if st.readRevision == "" {
			return nil
		}
		_, err := tx.Exec(ctx, `DELETE FROM session_memory_refreshes
            WHERE session_id=$1 AND memory_store_id=$2 AND workspace_id=$3`, sid.String(), st.ref.MemoryStoreID, workspace.ID(ctx))
		return err
	}
	st.encoded = next
	return tx.QueryRow(ctx, `INSERT INTO session_memory_refreshes(session_id,memory_store_id,workspace_id,paths)
        VALUES ($1,$2,$3,$4)
        ON CONFLICT (session_id,memory_store_id) DO UPDATE
           SET revision=EXCLUDED.revision,paths=EXCLUDED.paths
         WHERE session_memory_refreshes.workspace_id=EXCLUDED.workspace_id
        RETURNING revision::text`, sid.String(), st.ref.MemoryStoreID, workspace.ID(ctx), st.refreshPaths()).Scan(&st.revision)
}

func finishRefresh(ctx context.Context, db queue.DB, sid domain.ID, st *storeSync) error {
	tag, err := db.Exec(ctx, `DELETE FROM session_memory_refreshes
        WHERE session_id=$1 AND memory_store_id=$2 AND workspace_id=$3 AND revision=$4`,
		sid.String(), st.ref.MemoryStoreID, workspace.ID(ctx), st.revision)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return errors.New("memory refresh superseded")
	}
	return nil
}

// A previous claimant may have committed the result and then vanished.
// Include unanswered mounts here even when their marker or baseline
// could not be read during the normal pre-run sync.
func (e *Executor) pendingRefresh(ctx context.Context, sid domain.ID, refs, failed []memoryRef) ([]memoryRef, error) {
	mounts := memoryMounts(refs)
	if len(mounts) == 0 {
		return nil, nil
	}
	rows, err := e.pool.Query(ctx, `SELECT memory_store_id FROM session_memory_refreshes
         WHERE session_id=$1 AND workspace_id=$2`, sid.String(), workspace.ID(ctx))
	if err != nil {
		return nil, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, err
	}
	// A failed transaction may have rolled back the record itself.
	for _, m := range failed {
		ids = append(ids, m.MemoryStoreID)
	}
	return slices.DeleteFunc(mounts, func(m memoryRef) bool { return !slices.Contains(ids, m.MemoryStoreID) }), nil
}
