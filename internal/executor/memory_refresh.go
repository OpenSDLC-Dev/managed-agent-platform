package executor

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/memsync"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/workspace"
)

// A digest identifies already accepted bytes missing from the on-disk
// baseline. An empty value marks a pull or removal which may have landed
// only in part. In either case, compare the observed file to today's head
// as an unchanged file. A later edit to an accepted file stays an edit.
type refreshPaths map[string]string

func (p refreshPaths) reconcile(st *storeSync) memsync.Baseline {
	base := st.baseline
	if len(p) == 0 {
		return base
	}
	base.Synced = maps.Clone(base.Synced)
	for path, accepted := range p {
		local := st.local[path]
		switch {
		case accepted != "" && local != accepted:
			continue
		case local == "":
			delete(base.Synced, path)
		default:
			base.Synced[path] = local
		}
	}
	return base
}

// Save only the paths involved in this apply, never the file contents.
// The result and this recovery state commit together. Every new apply
// gets a fresh revision so late acknowledgements cannot erase its work.
func (st *storeSync) stageRefresh(ctx context.Context, tx pgx.Tx, sid domain.ID, previous refreshPaths) error {
	next := st.next.Encode()
	if len(st.writes) == 0 && len(st.removals) == 0 && !st.restamp && bytes.Equal(next, st.raw) {
		if previous == nil {
			return nil
		}
		_, err := tx.Exec(ctx, `DELETE FROM session_memory_refreshes
            WHERE session_id=$1 AND memory_store_id=$2 AND workspace_id=$3`, sid.String(), st.ref.MemoryStoreID, workspace.ID(ctx))
		return err
	}
	st.encoded = next
	paths := refreshPaths{}
	for p, sha := range st.next.Synced {
		if sha == st.local[p] && sha != st.baseline.Synced[p] {
			paths[p] = sha
		}
	}
	for _, p := range st.removals {
		paths[p] = ""
	}
	for _, w := range st.writes {
		paths[strings.TrimPrefix(w.Path, st.ref.MountPath)] = ""
	}
	return tx.QueryRow(ctx, `INSERT INTO session_memory_refreshes(session_id,memory_store_id,workspace_id,paths)
        VALUES ($1,$2,$3,$4)
        ON CONFLICT (session_id,memory_store_id) DO UPDATE
           SET revision=EXCLUDED.revision,paths=EXCLUDED.paths
         WHERE session_memory_refreshes.workspace_id=EXCLUDED.workspace_id
        RETURNING revision::text`, sid.String(), st.ref.MemoryStoreID, workspace.ID(ctx), paths).Scan(&st.revision)
}

func (e *Executor) finishRefresh(ctx context.Context, sid domain.ID, st *storeSync) error {
	tag, err := e.pool.Exec(ctx, `DELETE FROM session_memory_refreshes
        WHERE session_id=$1 AND memory_store_id=$2 AND workspace_id=$3 AND revision=$4`,
		sid.String(), st.ref.MemoryStoreID, workspace.ID(ctx), st.revision)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return fmt.Errorf("memory refresh superseded")
	}
	return nil
}

// A previous claimant may have committed the result and then vanished.
// Include unanswered mounts here even when their marker or baseline
// could not be read during the normal pre-run sync.
func (e *Executor) pendingRefresh(ctx context.Context, sid domain.ID, refs []memoryRef) ([]memoryRef, error) {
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
	return slices.DeleteFunc(mounts, func(m memoryRef) bool { return !slices.Contains(ids, m.MemoryStoreID) }), nil
}
