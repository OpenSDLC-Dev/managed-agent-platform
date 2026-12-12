package executor

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/memsync"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sandbox"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/toolset"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/workspace"
)

// This file is the platform-managed half of memory stores (plan 36 slice 4,
// decisions 9-12): a cloud session's attached stores land in its sandbox
// before the tools run, and what the agent does to those directories is
// reconciled with the stores when the run ends. The BYOC worker will do the
// same over the wire (slice 6); the rules both halves share — the marker, the
// baseline, the tree hash and the per-path decision — are internal/memsync's.

// memoryRef is the memory_store arm of a session's resources[] as the executor
// reads it: the store, the access the attachment asked for, and the mount the
// API derived from the store's name. The other element types decode to an
// empty Type-mismatch and are filtered out, as fileRef and repoRef do.
type memoryRef struct {
	Type          string `json:"type"`
	MemoryStoreID string `json:"memory_store_id"`
	Access        string `json:"access"`
	MountPath     string `json:"mount_path"`
}

const (
	// memorySyncDir holds one baseline file per store (toolset.MemorySyncDir).
	memorySyncDir = toolset.MemorySyncDir
	// Memory-store materialization requests mode 0666 (plan 36, decision 10).
	memoryFileMode = 0o666
)

func baselinePath(storeID string) string { return path.Join(memorySyncDir, storeID) }

// memoryMounts is the attached stores a run acts on, in store-id order — the
// one order every session shares, since a mount path is a slug of the name
// the store had when each session attached it — so two sessions settling the
// same stores lock their rows the same way round and cannot deadlock, and the
// passes and their telemetry are reproducible.
func memoryMounts(refs []memoryRef) []memoryRef {
	mounts := make([]memoryRef, 0, len(refs))
	for _, r := range refs {
		if r.Type == "memory_store" && r.MemoryStoreID != "" && strings.HasPrefix(r.MountPath, toolset.MemoryMountRoot+"/") {
			mounts = append(mounts, r)
		}
	}
	sort.Slice(mounts, func(i, j int) bool { return mounts[i].MemoryStoreID < mounts[j].MemoryStoreID })
	return mounts
}

// archivedStores answers which of the mounted stores are archived — read-only
// whatever their attachment asked (decision 3). Nothing for no mounts.
func (e *Executor) archivedStores(ctx context.Context, mounts []memoryRef) (map[string]bool, error) {
	if len(mounts) == 0 {
		return nil, nil
	}
	ids := make([]string, len(mounts))
	for i, m := range mounts {
		ids[i] = m.MemoryStoreID
	}
	rows, err := e.pool.Query(ctx,
		`SELECT id FROM memory_stores WHERE id = ANY($1) AND workspace_id = $2 AND archived_at IS NOT NULL`, ids, workspace.ID(ctx))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	archived := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		archived[id] = true
	}
	return archived, rows.Err()
}

// materializeMemory writes each attached store into the sandbox at its mount
// before the tools run — the memory twin of materializeFiles, after it in
// provisionAndRun. A store whose marker is present and holds the expected
// bytes is left alone (the sync reconciles it); one whose directory holds
// files but no trusted marker is left alone too, and the sync treats it as
// pull-only (decision 12); a fresh directory gets the marker first (the
// claim, materializeStore), then the store's memories and a baseline that
// says they agree. A missing store row is a logged, counted miss the brain's
// block hedges; a failed write is logged and tolerated, never fatal to the
// run, and its store stays in the run's syncs, which land it. It answers how
// many stores the sandbox already held, for the caller to reconcile before
// the tools read them.
//
// unanswered names the stores whose directory's listing, or marker's read,
// did not answer (errListingUnanswered, errMarkerUnanswered): nothing is known
// of such a directory, so it is
// neither held nor landed, and the caller leaves it out of this run's syncs,
// so the next run's materialization asks again. Since #867 a sync no longer
// fills an empty unmarked directory without its marker, so this is no longer
// what keeps one trusted (#860 added it as that); it stays because a listing
// that just failed to answer is no ground for a sync either.
func (e *Executor) materializeMemory(ctx context.Context, sb sandbox.Sandbox, sid domain.ID, refs []memoryRef, progress func()) (existing int, unanswered map[string]bool) {
	mounts := memoryMounts(refs)
	if len(mounts) == 0 {
		return 0, nil
	}
	ctx, span := otel.GetTracerProvider().Tracer(tracerName).Start(ctx, "memory_materialize")
	defer span.End()
	start := time.Now()
	defer func() { recordMemoryMaterializeDuration(ctx, time.Since(start)) }()
	span.SetAttributes(attribute.Int("memory.referenced", len(mounts)))

	landed := 0
	for _, m := range mounts {
		// Reported per store for materializeFiles's reason: a store can be
		// 2,000 files, and the pass has moved whether it landed or was skipped.
		progress()
		outcome, err := e.materializeStore(ctx, sb, sid, m)
		recordMemoryMaterialized(ctx, outcome)
		switch {
		case errors.Is(err, errListingUnanswered), errors.Is(err, errMarkerUnanswered):
			if unanswered == nil {
				unanswered = map[string]bool{}
			}
			unanswered[m.MemoryStoreID] = true
			why := "memory store not materialized: its directory's listing did not answer; not synced this run, and asked again the next"
			if errors.Is(err, errMarkerUnanswered) {
				why = "memory store not materialized: its marker's read did not answer; not synced this run, and asked again the next"
			}
			slog.WarnContext(ctx, why,
				"session_id", sid, "memory_store_id", m.MemoryStoreID, "mount_path", m.MountPath, "err", err)
		case err != nil:
			slog.WarnContext(ctx, "memory store not materialized",
				"session_id", sid, "memory_store_id", m.MemoryStoreID, "mount_path", m.MountPath,
				"outcome", outcome, "err", err)
		case outcome == memoryOutcomeOK:
			landed++
			slog.InfoContext(ctx, "memory store materialized",
				"session_id", sid, "memory_store_id", m.MemoryStoreID, "mount_path", m.MountPath)
		case outcome == memoryOutcomeUnchanged:
			existing++
		case outcome == memoryOutcomeUntrusted:
			// Held all the same: the sync before the tools pulls into it
			// (readMemory judges the marker and makes it pull-only), so
			// the view the tools get is current, not a run stale.
			existing++
			slog.WarnContext(ctx, "memory store directory holds files but no trusted marker; not re-materialized, and pull-only until the sandbox is replaced",
				"session_id", sid, "memory_store_id", m.MemoryStoreID, "mount_path", m.MountPath)
		}
	}
	progress()
	span.SetAttributes(attribute.Int("memory.materialized", landed))
	return existing, unanswered
}

// errListingUnanswered is a store directory's listing that did not reach the
// output whole (sandbox.Frame): a shell that died before it, a startup that
// filled the output cap. It says nothing of the directory (materializeMemory).
var errListingUnanswered = errors.New("its listing did not reach the output whole")

// errMarkerUnanswered is a store directory's marker read that the image's
// startup kept from answering (sandbox.ErrImageStartup). It says nothing of
// the directory either, and is answered as errListingUnanswered is.
var errMarkerUnanswered = errors.New("its marker's read did not answer")

// withoutStores is refs less the stores named in skip.
func withoutStores(refs []memoryRef, skip map[string]bool) []memoryRef {
	if len(skip) == 0 {
		return refs
	}
	return slices.DeleteFunc(slices.Clone(refs), func(r memoryRef) bool { return skip[r.MemoryStoreID] })
}

// materializeStore lands one store, answering with its outcome.
func (e *Executor) materializeStore(ctx context.Context, sb sandbox.Sandbox, sid domain.ID, m memoryRef) (string, error) {
	marker := path.Join(m.MountPath, memsync.MarkerName)
	want := memsync.MarkerBytes(m.MemoryStoreID)
	// The marker's bytes, not its presence: the directory is agent-writable,
	// and a marker rewritten to name another store is the altered marker
	// decision 12 stops trusting.
	prev, err := sb.ReadFile(ctx, marker)
	if err == nil && bytes.Equal(prev, want) {
		return memoryOutcomeUnchanged, nil
	}
	if errors.Is(err, sandbox.ErrImageStartup) {
		// The image's startup kept the read from answering (#942): the
		// directory may be this store's, landed and synced, and a listing that
		// reads it empty is then no ground for a claim, whose empty baseline
		// and pull would undo the agent's deletions. As a listing that did
		// not answer: not landed, not held, and not synced this run.
		return memoryOutcomeFailed, fmt.Errorf("%w: %w", errMarkerUnanswered, err)
	}
	res, framed, err := sandbox.ExecFramed(ctx, sb, "memsync", sandbox.ExecRequest{Command: memsync.HashTreeCommand(m.MountPath)})
	if err != nil {
		return memoryOutcomeFailed, err
	}
	// A listing with anything in it — or one too long to capture, or one
	// that failed — is a directory nothing vouches for: files with no marker,
	// files the listing could not read, or a path that is no longer the
	// directory. An absent directory lists nothing and exits 0, which is the
	// fresh case.
	if !framed {
		// A listing that did not answer says nothing of the directory: not
		// landed, not held, and not synced this run (materializeMemory).
		return memoryOutcomeFailed, fmt.Errorf("%w (exit %d)", errListingUnanswered, res.ExitCode)
	}
	if len(res.Stdout) > 0 || res.Truncated() || res.ExitCode != 0 {
		return memoryOutcomeUntrusted, nil
	}

	var exists bool
	err = e.pool.QueryRow(ctx, `SELECT true FROM memory_stores WHERE id = $1 AND workspace_id = $2`, m.MemoryStoreID, workspace.ID(ctx)).Scan(&exists)
	if errors.Is(err, pgx.ErrNoRows) {
		return memoryOutcomeNotFound, errors.New("memory store row missing")
	}
	if err != nil {
		return memoryOutcomeFailed, err
	}
	// The claim (#867): the marker lands before the read and the batch that
	// can fail, so a landing that fails after it leaves a directory the
	// platform vouches for rather than an empty one with no marker — which a
	// file the agent writes there would turn into a directory holding files no
	// marker vouches for, untrusted and pull-only for the sandbox's life, every
	// edit withheld. Its store stays in the run's syncs, and the next sync lands
	// the store against an empty baseline: the store's memories pulled, what
	// the agent wrote pushed, the store winning a path both hold. The row read
	// above comes first so a store that is gone gets no directory.
	//
	// An empty baseline lands with the marker, and before it — a batch lands
	// in order and stops at its first failure — so the marker never sits
	// beside the baseline of an earlier landing (a mount removed, its baseline
	// left in .sync): trusting the marker, the next sync would read that
	// baseline's memories, absent from the directory, as the agent's deletions
	// and delete them from the store.
	//
	// A directory the claim never reached — the row read above or the claim's
	// own write failing, a listing that did not answer, among others — is not
	// covered: a sync that finds it still empty lands it, marker and all
	// (memsync.Plan's Unmarked), but a file the agent writes there first leaves
	// it untrusted for the sandbox's life.
	if err := sb.WriteFiles(ctx, []sandbox.FileWrite{
		{Path: baselinePath(m.MemoryStoreID), Data: memsync.Baseline{}.Encode()},
		{Path: marker, Data: want},
	}); err != nil {
		return memoryOutcomeFailed, err
	}
	rows, err := e.pool.Query(ctx,
		`SELECT path, content, content_sha256 FROM memories WHERE memory_store_id = $1 ORDER BY path`,
		m.MemoryStoreID)
	if err != nil {
		return memoryOutcomeFailed, err
	}
	defer rows.Close()
	// One batch for the whole store, bounded by the store's own caps (2,000
	// memories of 100 kB): the members, and the baseline saying the directory
	// and the store agree on every one of them.
	var writes []sandbox.FileWrite
	baseline := memsync.Baseline{Synced: map[string]string{}}
	for rows.Next() {
		var p, content, sha string
		if err := rows.Scan(&p, &content, &sha); err != nil {
			return memoryOutcomeFailed, err
		}
		// Landed after the claim it would land over the marker, and under the
		// marker's name it would fail the whole batch.
		if memsync.ShadowsMarker(p) {
			memsync.WarnShadowedMemory(ctx, sid.String(), m.MemoryStoreID, p)
			continue
		}
		writes = append(writes, sandbox.FileWrite{Path: m.MountPath + p, Data: []byte(content), Mode: memoryFileMode})
		baseline.Synced[p] = sha
	}
	if err := rows.Err(); err != nil {
		return memoryOutcomeFailed, err
	}
	writes = append(writes, sandbox.FileWrite{Path: baselinePath(m.MemoryStoreID), Data: baseline.Encode()})
	if err := sb.WriteFiles(ctx, writes); err != nil {
		return memoryOutcomeFailed, err
	}
	return memoryOutcomeOK, nil
}

// memorySync is one sync of a session's stores, carried across its three
// phases (decision 11): read, which happens in the sandbox once the tools
// have run; settle, which happens inside the transaction that commits the
// run; and apply, which writes the settlement back into the sandbox after the
// commit. The phases are split that way so the store's rows and the run's
// results commit together, and the sandbox is written only from a state the
// database holds.
type memorySync struct {
	sb     sandbox.Sandbox
	sid    domain.ID
	stores []*storeSync
	span   trace.Span
	start  time.Time
	ended  bool
}

// storeSync is one store's sync: what the read phase saw, and what the
// settlement decided the sandbox should get.
type storeSync struct {
	ref      memoryRef
	markerOK bool
	pullOnly bool // includes a store archived while the tool was running
	// markerAbsent is a marker read that found no file at all — not one
	// that names another store, nor one that could not be read: only an
	// empty directory with no marker is the fresh case a sync lands
	// (memsync.Plan's Unmarked); the others stay pull-only (decision 12).
	markerAbsent bool
	local        map[string]string
	baseline     memsync.Baseline
	// raw is the baseline file as read, so a sync that changed nothing can
	// tell it has nothing to write back.
	raw []byte
	// contents holds the bytes of every locally changed file, read before
	// the settlement so a push carries exactly what was hashed. Its bound is
	// the store's own (2,000 memories of 100 kB) and only for files that
	// changed since the baseline — the common run reads none.
	contents map[string][]byte
	// skipped marks a store this sync leaves alone: a listing that could not
	// be read or trusted, a settlement that failed, or a store whose row is
	// gone.
	skipped bool
	// restamp marks a rebuilt directory: the marker goes back with the files.
	restamp bool

	writes []sandbox.FileWrite
	// removals are memory paths the store deleted, for the apply phase to
	// unlink.
	removals []string
	next     memsync.Baseline
	counts   memorySyncCounts
}

// memorySyncCounts is a store's sync in numbers; all but withheld — the
// pushes a pull-only sync dropped, logged rather than measured — are the
// memory.sync.actions instrument's.
type memorySyncCounts struct{ pulled, pushed, deleted, conflict, refused, withheld int }

// readMemory is the read phase: each store's tree hash, its baseline and the
// bytes of what changed. Nil when the session has no stores. The span and
// the duration it opens end in apply — or in end, whichever the caller
// reaches — so they cover the settlement too.
func (e *Executor) readMemory(ctx context.Context, sb sandbox.Sandbox, sid domain.ID, refs []memoryRef, progress func()) *memorySync {
	mounts := memoryMounts(refs)
	if len(mounts) == 0 {
		return nil
	}
	_, span := otel.GetTracerProvider().Tracer(tracerName).Start(ctx, "memory_sync")
	ms := &memorySync{sb: sb, sid: sid, span: span, start: time.Now()}
	span.SetAttributes(attribute.Int("memory.stores", len(mounts)))
	for _, m := range mounts {
		progress()
		st := &storeSync{ref: m}
		ms.stores = append(ms.stores, st)
		if err := e.readStore(ctx, sb, st); err != nil {
			st.skipped = true
			slog.WarnContext(ctx, "memory store not synced: its directory could not be read",
				"session_id", sid, "memory_store_id", m.MemoryStoreID, "mount_path", m.MountPath, "err", err)
		}
	}
	progress()
	return ms
}

func (e *Executor) readStore(ctx context.Context, sb sandbox.Sandbox, st *storeSync) error {
	mount, id := st.ref.MountPath, st.ref.MemoryStoreID
	marker, err := sb.ReadFile(ctx, path.Join(mount, memsync.MarkerName))
	if errors.Is(err, sandbox.ErrImageStartup) {
		// The image's startup kept the read from answering (#942): the marker
		// may be this store's, another's or none. Plan 67 (decision 7) stops
		// the store's sync for the pass on that, before it pulls or writes a
		// baseline. A marker that could not be read for another reason stays
		// pull-only, as decision 12 makes it.
		return fmt.Errorf("read the marker: %w", err)
	}
	st.markerOK = err == nil && bytes.Equal(marker, memsync.MarkerBytes(id))
	st.markerAbsent = errors.Is(err, sandbox.ErrFileNotExist)

	// Framed, so what an image's startup prints around the listing is no
	// record of it (#860); one that did not reach the output whole skips the
	// store's sync, as one that failed does.
	res, framed, err := sandbox.ExecFramed(ctx, sb, "memsync", sandbox.ExecRequest{Command: memsync.HashTreeCommand(mount)})
	if err != nil {
		return err
	}
	if !framed {
		return fmt.Errorf("the listing did not reach the output whole (exit %d): %s", res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	if res.Truncated() {
		return errors.New("the listing overflows the exec output cap")
	}
	// A non-zero exit is a listing not to act on — under the command's
	// pipefail, a stage that failed: a directory find could not enter, whose
	// files would otherwise read as deleted; or a mount that is no longer the
	// directory the store was landed in. An absent directory is an empty
	// listing that exits 0 — the empty tree the wipe guard then judges.
	if res.ExitCode != 0 {
		return fmt.Errorf("the listing exited %d: %s", res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	st.local, err = memsync.ParseHashTree([]byte(res.Stdout))
	if err != nil {
		return err
	}
	raw, err := sb.ReadFile(ctx, baselinePath(id))
	if err != nil && !errors.Is(err, sandbox.ErrFileNotExist) {
		return fmt.Errorf("read baseline: %w", err)
	}
	st.raw = raw
	if st.baseline, err = memsync.DecodeBaseline(raw); err != nil {
		// The reference worker's answer: an unreadable baseline is an empty
		// one. Every file then looks new, and the store wins where the two
		// differ — a bounded loss, where refusing to sync at all would be an
		// unbounded one.
		slog.WarnContext(ctx, "memory baseline unreadable; treated as empty",
			"memory_store_id", id, "err", err)
		st.baseline, _ = memsync.DecodeBaseline(nil)
	}
	st.contents = map[string][]byte{}
	changed := 0
	for p, sha := range st.local {
		if st.baseline.Synced[p] != sha && st.baseline.Refused[p] != sha {
			changed++
		}
	}
	// What this reads is bounded by the store's own shape — at most a
	// store's worth of changed files, each read up to the content cap and
	// no further — not by what bash could plant under the mount: a listing
	// with more changed files than a store holds is not a store's directory,
	// and is skipped this run like a listing that failed.
	if changed > memsync.MaxMemoriesPerStore {
		return fmt.Errorf("%d changed files, more than a store holds", changed)
	}
	for p, sha := range st.local {
		if st.baseline.Synced[p] == sha || st.baseline.Refused[p] == sha {
			continue
		}
		data, err := readCapped(ctx, sb, mount+p, memsync.MaxContentBytes)
		if errors.Is(err, sandbox.ErrFileTooLarge) {
			st.baseline.Refused[p] = sha
			continue
		}
		if err != nil {
			return fmt.Errorf("read %s: %w", p, err)
		}
		// The bytes are what a push carries, so their digest is the one the
		// plan decides from — a file rewritten between the listing and this
		// read is pushed as read, not as listed.
		if sum := sha256hex(data); sum != sha {
			st.local[p], sha = sum, sum
		}
		if err := memsync.ValidateContent(string(data)); err != nil {
			st.baseline.Refused[p] = sha
			slog.WarnContext(ctx, "memory file refused", "memory_store_id", id, "path", p, "err", err)
			continue
		}
		st.contents[p] = data
	}
	return nil
}

// readCapped reads a file of at most maxBytes, ErrFileTooLarge past that —
// so a file the content cap will refuse is never read in full.
func readCapped(ctx context.Context, sb sandbox.Sandbox, p string, maxBytes int64) ([]byte, error) {
	rc, _, err := sb.ReadFileStream(ctx, p, maxBytes)
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	return io.ReadAll(rc)
}

func sha256hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// settleMemory is the settle phase, inside the transaction that commits the
// run (the session row is already locked by it): each store's row is locked
// like the API's own writers lock it, its heads listed, the plan made, and
// every write to the store applied with the compare-and-set the plan carries.
// A conflict, a refusal and a vanished store are outcomes, counted and
// applied. Each store settles inside a savepoint of the run's transaction,
// so a store whose settlement fails is skipped — its baseline kept, its sync
// retried next run — rather than failing the commit, which would re-run
// every tool for a memory the run's results never depended on. The sandbox
// is not touched here.
func (e *Executor) settleMemory(ctx context.Context, tx pgx.Tx, ms *memorySync) error {
	if ms == nil {
		return nil
	}
	for _, st := range ms.stores {
		if st.skipped {
			continue
		}
		sp, err := tx.Begin(ctx)
		if err != nil {
			return err
		}
		if err := e.settleStore(ctx, sp, ms.sid, st); err != nil {
			_ = sp.Rollback(ctx)
			st.skipped = true
			slog.WarnContext(ctx, "memory store not synced: its settlement failed; retried at the next run",
				"session_id", ms.sid, "memory_store_id", st.ref.MemoryStoreID, "err", err)
			continue
		}
		if err := sp.Commit(ctx); err != nil {
			return fmt.Errorf("memory store %s: %w", st.ref.MemoryStoreID, err)
		}
	}
	return nil
}

func (e *Executor) settleStore(ctx context.Context, tx pgx.Tx, sid domain.ID, st *storeSync) error {
	id := st.ref.MemoryStoreID
	var archivedAt *time.Time
	// Both settlement paths hold the session row. Closing an in-place
	// dream takes that same lock before it releases its target. Check the
	// hold here, after any sandbox reads. Taking a dream lock here would
	// reverse the runner's dream-then-session lock order.
	err := tx.QueryRow(ctx, `
		SELECT archived_at FROM memory_stores
		 WHERE id = $1 AND workspace_id = $2
		   AND NOT EXISTS (
			   SELECT 1 FROM dreams
			    WHERE workspace_id = $2 AND session_id = $3
			      AND target_memory_store_id = $1 AND closed_at IS NOT NULL
		   )
		 FOR UPDATE`, id, workspace.ID(ctx), sid.String()).Scan(&archivedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		// Deleted since attachment, or the dream released its target.
		st.skipped = true
		slog.InfoContext(ctx, "memory store no longer available to this session",
			"session_id", sid, "memory_store_id", id)
		return nil
	}
	if err != nil {
		return err
	}
	rows, err := tx.Query(ctx, `SELECT id, path, content_sha256 FROM memories WHERE memory_store_id = $1`, id)
	if err != nil {
		return err
	}
	remote := map[string]memsync.Head{}
	held := 0
	for rows.Next() {
		var head memsync.Head
		var p string
		if err := rows.Scan(&head.ID, &p, &head.SHA); err != nil {
			rows.Close()
			return err
		}
		// Counted toward the cap, but never planned: a pull would land it
		// over the marker or fail the batch under it, and once in the
		// baseline its absence from the directory would read as a local
		// deletion.
		held++
		if memsync.ShadowsMarker(p) {
			memsync.WarnShadowedMemory(ctx, sid.String(), id, p)
			continue
		}
		remote[p] = head
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	// read_only is the attachment's; archived is the store's; an untrusted
	// marker is the directory's. Any of the three makes this sync pull-only.
	st.pullOnly = st.ref.Access == "read_only" || archivedAt != nil || !st.markerOK
	plan := memsync.Plan(memsync.Input{
		Local: st.local, Baseline: st.baseline, Remote: remote,
		PullOnly: st.pullOnly,
		Unmarked: st.markerAbsent,
	})
	st.next = plan.Next
	st.counts.refused += len(plan.Skipped)
	st.counts.withheld = plan.Withheld
	st.restamp = plan.Rebuild
	switch {
	case plan.Rebuild && st.markerAbsent:
		slog.WarnContext(ctx, "memory store directory is empty and has no marker; landed from the store, marker and all",
			"session_id", sid, "memory_store_id", id)
	case plan.Rebuild:
		slog.WarnContext(ctx, "memory store directory is empty against a baseline of several files; rebuilt, nothing deleted",
			"session_id", sid, "memory_store_id", id, "baseline_files", len(st.baseline.Synced))
	}
	// The wire's session_actor (decision 6), the attribution every version a
	// session writes carries.
	actorJSON, _ := json.Marshal(map[string]string{"type": "session_actor", "session_id": sid.String()})
	actor := json.RawMessage(actorJSON)
	// Deletions settle first, then the rest in path order: a create needs
	// the room a deletion makes under the cap, and a file replacing a
	// directory (`/a/b` gone, `/a` written) needs the descendant's deletion
	// settled before its occupancy check, or the store would refuse it.
	ordered := make([]memsync.Action, 0, len(plan.Actions))
	for _, act := range plan.Actions {
		if act.Kind == memsync.DeleteRemote {
			ordered = append(ordered, act)
		}
	}
	for _, act := range plan.Actions {
		if act.Kind != memsync.DeleteRemote {
			ordered = append(ordered, act)
		}
	}
	for _, act := range ordered {
		target := st.ref.MountPath + act.Path
		switch act.Kind {
		case memsync.Pull:
			var content string
			if err := tx.QueryRow(ctx, `SELECT content FROM memories WHERE id = $1`, act.ID).Scan(&content); err != nil {
				return fmt.Errorf("pull %s: %w", act.Path, err)
			}
			st.writes = append(st.writes, sandbox.FileWrite{Path: target, Data: []byte(content), Mode: memoryFileMode})
			st.next.Synced[act.Path] = act.RemoteSHA
			st.counts.pulled++
			if act.Conflict {
				st.counts.conflict++
			}
		case memsync.RemoveLocal:
			st.removals = append(st.removals, act.Path)
			st.counts.deleted++
		case memsync.DeleteRemote:
			tag, err := tx.Exec(ctx, `DELETE FROM memories WHERE id = $1 AND content_sha256 = $2`, act.ID, act.BaselineSHA)
			if err != nil {
				return err
			}
			if tag.RowsAffected() == 0 {
				// The store moved on (or the memory is already gone): the
				// baseline is kept, so the next sync sees the change and pulls.
				st.next.Synced[act.Path] = act.BaselineSHA
				st.counts.conflict++
				continue
			}
			versionID := domain.NewID(domain.PrefixMemoryVersion).String()
			if err := insertSessionVersion(ctx, tx, versionID, id, act.ID, "deleted", act.Path, nil, actor); err != nil {
				return err
			}
			held-- // room for a create later in this same settlement
			st.counts.deleted++
		case memsync.Push:
			data, ok := st.contents[act.Path]
			if !ok {
				return fmt.Errorf("push %s: no bytes were read for it", act.Path)
			}
			outcome, err := e.pushMemory(ctx, tx, id, act, data, actor, &held)
			if err != nil {
				return err
			}
			switch outcome {
			case memoryPushOK:
				st.next.Synced[act.Path] = act.LocalSHA
				st.counts.pushed++
			case memoryPushConflict:
				if act.ID == "" {
					// A create the store's occupancy refused: the store holds
					// a memory at an ancestor or descendant of this path (a
					// head at the path itself would have been a pull), and a
					// file and a directory cannot share a name. The store wins,
					// as it wins every both-sides change: the file goes, and
					// the memory's own pull lands where the file was in its way.
					slog.WarnContext(ctx, "memory file removed: the store holds a memory at an ancestor or descendant path",
						"session_id", sid, "memory_store_id", id, "path", act.Path)
					st.removals = append(st.removals, act.Path)
				} else {
					// An update the store's head no longer matches: the file
					// stays as written, unrecorded, so the next sync judges
					// it against the store's answer.
					st.next.Synced[act.Path] = act.BaselineSHA
				}
				st.counts.conflict++
			case memoryPushOverCap:
				// The store's state, not the file's: not remembered, so the
				// next run retries it against whatever room deletions made.
				slog.WarnContext(ctx, "memory not created: the store holds its maximum",
					"session_id", sid, "memory_store_id", id, "path", act.Path, "cap", memsync.MaxMemoriesPerStore)
				st.counts.refused++
			}
		}
	}
	return nil
}

const (
	memoryPushOK       = "ok"
	memoryPushConflict = "conflict"
	memoryPushOverCap  = "over the cap"
)

// pushMemory writes one file to the store: a create (act.ID empty) refused by
// occupancy or the 2,000 cap, or an update conditioned on the head the
// baseline recorded — the API's own rules and the reference worker's own
// answers to them (a 409 loses, a 400 or 413 is remembered as refused). The
// head row is written with the version's id before the version row, which is
// what a compare-and-set that lands nothing must leave nothing behind; the
// version row then carries that same id, so the head points at a version
// that exists (a redact's head check and the wire's pointer both read it).
func (e *Executor) pushMemory(ctx context.Context, tx pgx.Tx, storeID string, act memsync.Action,
	data []byte, actor json.RawMessage, held *int) (string, error) {
	content := string(data)
	versionID := domain.NewID(domain.PrefixMemoryVersion).String()
	if act.ID == "" {
		// Occupancy is the API's predicate (internal/api/memories.go
		// occupiedBy): a path, its ancestors and its descendants. The unique
		// index would catch only the first, and here nothing else can — the
		// store row is locked, so no other writer is between the listing and
		// this insert.
		var occupied bool
		if err := tx.QueryRow(ctx,
			`SELECT EXISTS (SELECT 1 FROM memories
			   WHERE memory_store_id = $1
			     AND (path = $2
			       OR left(path, length($2) + 1) = $2 || '/'
			       OR left($2, length(path) + 1) = path || '/'))`, storeID, act.Path).Scan(&occupied); err != nil {
			return "", err
		}
		if occupied {
			return memoryPushConflict, nil
		}
		if *held >= memsync.MaxMemoriesPerStore {
			return memoryPushOverCap, nil
		}
		memoryID := domain.NewID(domain.PrefixMemory).String()
		// This insert and the update below stamp with statement_timestamp()
		// for internal/api createMemory's reason (#975), and for one more: a
		// settlement writes all its memories in one transaction, which now()
		// would stamp identically.
		tag, err := tx.Exec(ctx,
			`INSERT INTO memories
			   (id, memory_store_id, path, content, content_sha256, content_size_bytes, memory_version_id,
			    created_at, updated_at)
			 VALUES ($1, $2, $3, $4, $5, $6, $7, statement_timestamp(), statement_timestamp())
			 ON CONFLICT DO NOTHING`,
			memoryID, storeID, act.Path, content, act.LocalSHA, len(content), versionID)
		if err != nil {
			return "", err
		}
		if tag.RowsAffected() == 0 {
			return memoryPushConflict, nil
		}
		*held++
		return memoryPushOK, insertSessionVersion(ctx, tx, versionID, storeID, memoryID, "created", act.Path, &content, actor)
	}
	tag, err := tx.Exec(ctx,
		`UPDATE memories
		    SET content = $3, content_sha256 = $4, content_size_bytes = $5,
		        memory_version_id = $6, updated_at = statement_timestamp()
		  WHERE id = $1 AND content_sha256 = $2`,
		act.ID, act.BaselineSHA, content, act.LocalSHA, len(content), versionID)
	if err != nil {
		return "", err
	}
	if tag.RowsAffected() == 0 {
		return memoryPushConflict, nil
	}
	return memoryPushOK, insertSessionVersion(ctx, tx, versionID, storeID, act.ID, "modified", act.Path, &content, actor)
}

// insertSessionVersion is the version row every session write appends, the
// shape internal/api's insertMemoryVersion writes with a session_actor for
// its created_by (decision 6; migration 0029 names the columns), under the
// id the head row was given: a `deleted` version carries its path and
// nothing else. created_at is clock_timestamp() for insertMemoryVersion's
// reason, and for one more: a settlement writes all its versions in one
// transaction, which now() would stamp identically (#552).
func insertSessionVersion(ctx context.Context, tx pgx.Tx, versionID, storeID, memoryID, operation, p string,
	content *string, actor json.RawMessage) error {
	var body, sha, size any
	if content != nil {
		body, sha, size = *content, sha256hex([]byte(*content)), len(*content)
	}
	_, err := tx.Exec(ctx,
		`INSERT INTO memory_versions
		   (id, memory_store_id, memory_id, operation, path, content, content_sha256,
		    content_size_bytes, created_by, created_at)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, clock_timestamp())`,
		versionID, storeID, memoryID, operation, p, body, sha, size, actor)
	return err
}

// applyMemory is the apply phase, after the commit: the store's deletions are
// removed from the directory (and their emptied directories with them), then
// its changes, the marker if the directory was rebuilt, and the new baseline
// are written in one batch — in that order, because a baseline that no
// longer names a file still present would push it back as new on the next
// sync. A write that fails leaves the old baseline, and the next sync
// re-derives what this one could not land: a push already committed then
// reads as agreement, a pull as still pending. What the settlement committed
// is counted before the sandbox is touched, so a failed apply never hides it.
// Return the mounts whose remote contents could not be applied. A
// baseline-only failure leaves the actual files available to the tools.
func (e *Executor) applyMemory(ctx context.Context, ms *memorySync) []memoryRef {
	if ms == nil {
		return nil
	}
	var pending []memoryRef
	defer ms.end(ctx)
	for _, st := range ms.stores {
		if st.skipped {
			continue
		}
		id := st.ref.MemoryStoreID
		recordMemorySyncActions(ctx, st.counts)
		if c := st.counts; c.pulled+c.pushed+c.deleted+c.conflict+c.refused+c.withheld > 0 {
			slog.InfoContext(ctx, "memory store synced",
				"session_id", ms.sid, "memory_store_id", id, "pulled", c.pulled, "pushed", c.pushed,
				"deleted", c.deleted, "conflict", c.conflict, "refused", c.refused, "withheld", c.withheld)
		}
		removed := true
		for _, cmd := range memsync.RemoveCommands(st.ref.MountPath, st.removals) {
			// Each removal's status is its answer, read only where its frame
			// arrived (sandbox.ExecStatus): a 0 an image's startup chose would
			// write a baseline without files still on disk, which the next
			// sync pushes back (#942).
			res, err := sandbox.ExecStatus(ctx, ms.sb, "memremove", "the memory deletion", sandbox.ExecRequest{Command: cmd})
			if err != nil || res.ExitCode != 0 {
				slog.WarnContext(ctx, "memory deletions not applied; the baseline is kept for the next sync",
					"session_id", ms.sid, "memory_store_id", id, "err", err, "exit", res.ExitCode, "stderr", strings.TrimSpace(res.Stderr))
				removed = false
				break
			}
		}
		if !removed {
			pending = append(pending, st.ref)
			continue
		}
		// A sync that moved nothing and agrees with the baseline it read has
		// nothing to write: the common run costs the directory one listing.
		next := st.next.Encode()
		if len(st.writes) == 0 && !st.restamp && bytes.Equal(next, st.raw) {
			continue
		}
		writes := st.writes
		if st.restamp {
			// A rebuilt directory gets its marker back with its files — the
			// reference worker's stampAndPull — or it would stay pull-only for
			// the sandbox's life, the agent's every later write withheld.
			writes = append(writes, sandbox.FileWrite{Path: path.Join(st.ref.MountPath, memsync.MarkerName), Data: memsync.MarkerBytes(id)})
		}
		writes = append(writes, sandbox.FileWrite{Path: baselinePath(id), Data: next})
		if err := ms.sb.WriteFiles(ctx, writes); err != nil {
			if len(st.writes) > 0 || st.restamp {
				pending = append(pending, st.ref)
			}
			slog.WarnContext(ctx, "memory changes not applied; the baseline is kept for the next sync",
				"session_id", ms.sid, "memory_store_id", id, "err", err)
		}
	}
	return pending
}

// end closes the sync's span and records its duration, once, whichever phase
// the sync got to.
func (ms *memorySync) end(ctx context.Context) {
	if ms == nil || ms.ended {
		return
	}
	ms.ended = true
	var c memorySyncCounts
	for _, st := range ms.stores {
		if st.skipped {
			continue // a settlement rolled back counted nothing that landed
		}
		c.pulled += st.counts.pulled
		c.pushed += st.counts.pushed
		c.deleted += st.counts.deleted
		c.conflict += st.counts.conflict
		c.refused += st.counts.refused
	}
	ms.span.SetAttributes(
		attribute.Int("memory.pulled", c.pulled), attribute.Int("memory.pushed", c.pushed),
		attribute.Int("memory.deleted", c.deleted), attribute.Int("memory.conflict", c.conflict),
		attribute.Int("memory.refused", c.refused))
	recordMemorySyncDuration(ctx, time.Since(ms.start))
	ms.span.End()
}

// syncMemoryStandalone is the three phases in one call, for a sandbox no run
// is committing for: the reaper's, before it checkpoints and destroys an idle
// session's sandbox (decision 11), so what the agent wrote after its last run
// — nothing, unless that run faulted — reaches the store before the sandbox
// goes. The resources are read here, since the reaper holds no session.
func (e *Executor) syncMemoryStandalone(ctx context.Context, sb sandbox.Sandbox, sid domain.ID) error {
	var resourcesJSON []byte
	var space string
	err := e.pool.QueryRow(ctx, `SELECT resources, workspace_id FROM sessions WHERE id = $1`, sid.String()).Scan(&resourcesJSON, &space)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var refs []memoryRef
	if err := json.Unmarshal(resourcesJSON, &refs); err != nil {
		return err
	}
	return e.syncMemoryNow(workspace.WithID(ctx, space), sb, sid, refs, func() {})
}

// syncMemoryNow runs the three phases in their own transaction, which takes
// the session row lock the run's commit would: the reaper's sync, and the
// run's own before its tools read a mount the sandbox already held — so a
// store's change reaches a session at its next run rather than the one
// after (scope decision 7), and a run that faulted before its sync pushes
// what it wrote at the next.
func (e *Executor) syncMemoryNow(ctx context.Context, sb sandbox.Sandbox, sid domain.ID, refs []memoryRef, progress func()) error {
	_, err := e.syncMemoryPass(ctx, sb, sid, refs, progress)
	return err
}

func (e *Executor) syncMemoryPass(ctx context.Context, sb sandbox.Sandbox, sid domain.ID, refs []memoryRef, progress func()) ([]memoryRef, error) {
	ms := e.readMemory(ctx, sb, sid, refs, progress)
	if ms == nil {
		return nil, nil
	}
	defer ms.end(ctx)
	tx, err := e.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// A concurrent delete clears dreams.session_id. A read made before
	// deletion grants no right to write after the session has disappeared.
	tag, err := tx.Exec(ctx, `SELECT 1 FROM sessions WHERE id = $1 AND workspace_id = $2 FOR UPDATE`, sid.String(), workspace.ID(ctx))
	if err != nil || tag.RowsAffected() == 0 {
		return nil, err
	}
	if err := e.settleMemory(ctx, tx, ms); err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return e.applyMemory(ctx, ms), nil
}
