package executor

// The workspace checkpoint/restore engine (plan 24 slice 4). Capture reads
// the agent's durable state out of a sandbox the reaper is about to destroy —
// the workdir, the persistent shell's cwd/env state, and the published
// deliverables — into one gzipped tar in object storage; restore replays it
// into a fresh sandbox so an idle-reaped session resumes where it left off
// (#28). Both halves run under the session advisory lock: capture inside the
// reaper's hold (the TTL tier), restore inside provisionSandbox's. That tier is
// live: reaper.go calls captureCheckpoint before it destroys an idle sandbox,
// and without an object store configured the tier is disarmed rather than
// destroying uncaptured state.

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	gopath "path"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/blob"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sandbox"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/skills"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/store"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/workspace"
)

const (
	// MetricCheckpoints counts capture attempts by outcome; the duration
	// histogram shares its name with a ".duration" suffix.
	MetricCheckpoints = "sandbox.checkpoint"
	// MetricRestores counts restore attempts by outcome.
	MetricRestores = "sandbox.restore"
)

// ErrCheckpointTooLarge reports a capture whose members exceed the configured
// budget. The TTL tier treats it as "reap without checkpoint" — an agent must
// not pin its sandbox immortal by filling the disk (plan 24 D8).
var ErrCheckpointTooLarge = errors.New("executor: checkpoint exceeds the configured size budget")

// errCaptureDegradable marks the other capture failure plan 24 D8 sanctions
// reaping through: the sandbox itself cannot be read (a Failed pod, an
// exec/archive failure). Everything outside the sandbox — the executor's
// spool disk, the object store, the marker write — is deliberately NOT
// wrapped: those failures abort the reap so the sandbox stays owned and the
// next pass retries, exactly like the deleted tier's failed blob delete.
var errCaptureDegradable = errors.New("sandbox unreadable")

// errCaptureSessionDeleted reports that the session row vanished between the
// reaper's under-lock re-classification and the marker write — a concurrent
// DELETE won the race. The capture removed its own just-uploaded blob (the
// deleting transaction already swept the marker, and a marker written now
// would resurrect it against a dead session); the reap itself may proceed.
var errCaptureSessionDeleted = errors.New("session deleted during capture")

// checkpointRoots are the roots plan 24 D5 preserves: the workdir, the
// persistent shell's per-session state (cwd/env survive a resume), and the
// published deliverables (a resumed session's next harvest must not erase
// them). /workspace is preserved too, since every repository mounts there
// whatever the workdir (#922): a workdir below it is captured with it, and
// any other is a root of its own. /tmp is explicitly not preserved;
// file-resource mounts re-materialize from their own store.
func (e *Executor) checkpointRoots(sid domain.ID) []string {
	roots := []string{sandbox.RepositoryRoot}
	if wd := e.checkpointWorkdir(); wd != sandbox.RepositoryRoot && !strings.HasPrefix(wd, sandbox.RepositoryRoot+"/") {
		roots = []string{wd, sandbox.RepositoryRoot}
	}
	return append(roots, sandbox.ShellStateRoot+"/"+sid.String(), outputsDir)
}

// checkpointWorkdir resolves the workdir the way every other consumer does:
// empty means sandbox.DefaultWorkdir on both sides of the provision.
func (e *Executor) checkpointWorkdir() string {
	if e.cfg.Workdir == "" {
		return sandbox.DefaultWorkdir
	}
	return gopath.Clean(e.cfg.Workdir)
}

// ValidateWorkdir refuses a configured workdir that would alias the
// checkpoint's other roots or its own machinery: a workdir under (or over)
// the shell-state root or /mnt/session double-captures and double-charges the
// shared subtree, and one under /tmp would put the restore staging file — and
// state the checkpoint deliberately drops — inside the archive. cmd/executor
// calls this at startup; a violation is configuration, not data.
func ValidateWorkdir(workdir string) error {
	if workdir == "" {
		return nil
	}
	w := gopath.Clean(workdir)
	if !gopath.IsAbs(w) {
		return fmt.Errorf("workdir %q must be an absolute path", workdir)
	}
	if w == "/" {
		return errors.New(`workdir "/" would checkpoint the whole filesystem`)
	}
	for _, reserved := range []string{"/tmp", sandbox.ShellStateRoot, "/mnt/session"} {
		if w == reserved || strings.HasPrefix(w, reserved+"/") || strings.HasPrefix(reserved, w+"/") {
			return fmt.Errorf("workdir %q overlaps the reserved path %s", workdir, reserved)
		}
	}
	return nil
}

// captureCheckpoint reads the session's durable roots out of its sandbox into
// one gzipped tar in object storage and marks it `ready`. Roots the session
// never used are skipped; any other read failure aborts — a partial
// checkpoint restored later would silently lose state. The caller holds the
// session's advisory lock.
func (e *Executor) captureCheckpoint(ctx context.Context, conn *pgxpool.Conn, sid domain.ID, instance string) (err error) {
	start := time.Now()
	defer func() { recordCheckpoint(ctx, err, time.Since(start)) }()
	if e.blobs == nil {
		return errors.New("executor: checkpoint capture needs an object store")
	}

	spool, err := os.CreateTemp("", "map-checkpoint-*.tar.gz")
	if err != nil {
		return err
	}
	defer func() {
		spool.Close()
		os.Remove(spool.Name())
	}()
	gz := gzip.NewWriter(spool)
	// The budget meters the framed tar stream itself — every header, padding
	// and trailer byte — because that is precisely what restore's decompressed
	// bound measures. One measure on both sides makes "captured cleanly but
	// arithmetically unrestorable" impossible; charging member content alone
	// would let framing overhead (unbounded across many small members,
	// directories and symlinks, which carry no content at all) push a passing
	// capture over restore's identical cap.
	lw := &limitedWriter{w: gz, remaining: e.cfg.CheckpointMaxBytes}
	tw := tar.NewWriter(lw)

	workdir := e.checkpointWorkdir()
	for _, root := range e.checkpointRoots(sid) {
		rc, err := e.provider.Export(ctx, sid, instance, root)
		if errors.Is(err, sandbox.ErrFileNotExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("%w: export %s: %w", errCaptureDegradable, root, err)
		}
		err = rerootInto(tw, rc, root, workdirSentinels(root, workdir))
		if err == nil {
			// The export stream's own failure can arrive only AFTER the
			// archive's end-of-archive blocks: tar.Reader stops reading at
			// them, so a K8s tar that exited non-zero behind a
			// syntactically complete archive is visible only by draining
			// the stream to its close error. Without this, a partial
			// export is captured and marked ready as if complete.
			_, err = io.Copy(io.Discard, rc)
		}
		rc.Close()
		if err != nil {
			// Reroot/drain failures are the export stream's — a truncated or
			// malformed archive, a tar that died behind a complete-looking one
			// — so they share the export error's degradability. The budget
			// refusal travels this path too and keeps its own sentinel.
			return fmt.Errorf("%w: capture %s: %w", errCaptureDegradable, root, err)
		}
	}
	if err := tw.Close(); err != nil {
		return err
	}
	if err := gz.Close(); err != nil {
		return err
	}

	size, err := spool.Seek(0, io.SeekEnd)
	if err != nil {
		return err
	}
	if _, err := spool.Seek(0, io.SeekStart); err != nil {
		return err
	}
	// Every upload has its own key. Even if the advisory lock connection dies
	// during Put, the late writer cannot overwrite the next holder's bytes.
	key := blob.NewSessionCheckpointKey(sid.String())
	// Reserve cleanup before sending bytes. The sweeper can collect an
	// interrupted upload after its entire call budget plus a grace period.
	// Publishing cancels that exact reservation in the marker transaction.
	budget := max(e.cfg.StallTimeout, DefaultStallTimeout)
	upload, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	due, err := reserveCheckpoint(upload, conn, key, budget+time.Hour)
	if err != nil {
		return fmt.Errorf("reserve checkpoint cleanup: %w", err)
	}
	if err := e.blobs.Put(upload, key, spool, size, "application/gzip"); err != nil {
		return fmt.Errorf("upload checkpoint: %w", err)
	}
	err = publishCheckpoint(ctx, conn, sid, instance, key, due)
	if errors.Is(err, errCaptureSessionDeleted) {
		// Preserve synchronous withdrawal on a concurrent session delete.
		// A failed withdrawal is also owed by the durable cleanup queue.
		if derr := e.blobs.Delete(ctx, key); derr != nil {
			return fmt.Errorf("session deleted during capture; the orphaned blob could not be withdrawn: %w", derr)
		}
	}
	return err
}

// Put runs outside the transaction. A crash at any point after reservation
// leaves an ordinary cleanup job for the existing object sweeper.
func reserveCheckpoint(ctx context.Context, conn *pgxpool.Conn, key string, hold time.Duration) (time.Time, error) {
	var due time.Time
	tx, err := store.BeginObjectDelete(ctx, conn)
	if err != nil {
		return due, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := store.EnqueueObjectDeletes(ctx, tx, []string{key}); err != nil {
		return due, err
	}
	err = tx.QueryRow(ctx, `UPDATE pending_object_deletes
          SET next_attempt_at=clock_timestamp()+make_interval(secs => $2)
        WHERE object_key=$1 RETURNING next_attempt_at`, key, hold.Seconds()).Scan(&due)
	if err != nil {
		return due, err
	}
	return due, tx.Commit(ctx)
}

// Use the same connection that acquired the sandbox lock. An ambiguous
// commit leaves either the new marker or its cleanup debt, never both.
// The session lock here also orders publication against API deletion.
func publishCheckpoint(ctx context.Context, conn *pgxpool.Conn, sid domain.ID, instance, key string, due time.Time) error {
	return pgx.BeginTxFunc(ctx, conn, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		var current bool
		err := tx.QueryRow(ctx, `SELECT NOT COALESCE(i.reset_pending, false)
           AND (i.instance_id IS NULL OR i.instance_id=$3)
          FROM sessions s
          LEFT JOIN session_sandbox_instances i ON i.workspace_id=s.workspace_id AND i.session_id=s.id
         WHERE s.id=$1 AND s.workspace_id=$2 FOR KEY SHARE OF s`,
			sid.String(), workspace.ID(ctx), instance).Scan(&current)
		if errors.Is(err, pgx.ErrNoRows) {
			var deleted bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM deleted_sessions WHERE id=$1)`, sid.String()).Scan(&deleted); err != nil {
				return err
			}
			if deleted {
				return errCaptureSessionDeleted
			}
			return errors.New("missing checkpoint workspace")
		}
		if err != nil {
			return err
		}
		if !current {
			return errors.New("sandbox changed during checkpoint capture")
		}
		tag, err := tx.Exec(ctx, `DELETE FROM pending_object_deletes
          WHERE object_key=$1 AND next_attempt_at=$2 AND next_attempt_at > clock_timestamp() AND attempts=0`, key, due)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return errors.New("checkpoint upload reservation expired")
		}
		tag, err = tx.Exec(ctx, `INSERT INTO session_checkpoints (session_id, blob_key, state, taken_at)
          VALUES ($1, $2, 'ready', clock_timestamp())
          ON CONFLICT (session_id) DO UPDATE
             SET blob_key=excluded.blob_key, state='ready', taken_at=excluded.taken_at
           WHERE session_checkpoints.state='consumed'`, sid.String(), key)
		if err != nil {
			return err
		}
		if tag.RowsAffected() != 1 {
			return errors.New("session already has a ready checkpoint")
		}
		return nil
	})
}

// limitedWriter meters the capture's framed tar stream and refuses the byte
// that would exceed the budget — the write path's half of the one-measure
// rule captureCheckpoint documents.
type limitedWriter struct {
	w         io.Writer
	remaining int64
}

func (l *limitedWriter) Write(p []byte) (int, error) {
	if int64(len(p)) > l.remaining {
		return 0, ErrCheckpointTooLarge
	}
	n, err := l.w.Write(p)
	l.remaining -= int64(n)
	return n, err
}

// rerootInto copies one exported root into the combined checkpoint tar,
// enforcing the walk contract as it goes: member paths must be clean and
// relative with no dot-dot, member types are regular files, directories, and
// symlinks only (anything else — devices, fifos, and hardlinks too — is
// dropped: an agent can mkfifo in its workspace, and a checkpoint that
// refuses to exist over it would let that pin the sandbox; a hardlinked
// name's content survives under the member the archiver stored the bytes on,
// the extra name alone is lost — a conscious trade recorded before the TTL
// tier makes capture routine), and the materialization sentinels are stripped
// so a restored workspace re-materializes skills and files instead of
// trusting a restored, agent-writable marker. Export's contract puts every
// member under one top-level directory named after the root's base name; this
// strips that prefix and re-roots the member at the root's real path.
func rerootInto(tw *tar.Writer, rc io.Reader, root string, strip func(rest string) bool) error {
	prefix := strings.TrimPrefix(gopath.Clean(root), "/")
	base := gopath.Base(prefix)
	tr := tar.NewReader(rc)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		name := gopath.Clean(hdr.Name)
		if gopath.IsAbs(name) || name == ".." || strings.HasPrefix(name, "../") {
			return fmt.Errorf("member %q escapes the archive", hdr.Name)
		}
		switch hdr.Typeflag {
		case tar.TypeReg, tar.TypeDir, tar.TypeSymlink:
		default:
			continue
		}
		var rest string
		switch {
		case name == base:
			rest = ""
		case strings.HasPrefix(name, base+"/"):
			rest = name[len(base)+1:]
		default:
			return fmt.Errorf("member %q outside the export's top-level directory", hdr.Name)
		}
		if strip != nil && strip(rest) {
			continue
		}
		out := *hdr // shallow copy; Name is rewritten, everything else carried
		// Except the detected wire format: re-rooting lengthens the name, and
		// a member the export encoded as plain ustar would pin the writer to
		// a format whose 100-byte name field the longer path can overflow.
		// Unknown lets the writer pick (PAX when needed).
		out.Format = tar.FormatUnknown
		switch {
		case rest == "" && hdr.Typeflag == tar.TypeDir:
			out.Name = prefix + "/"
		case rest == "":
			// The root itself, but not a directory — an agent can replace a
			// root with a plain file, and a trailing slash on a non-dir
			// member is a malformed archive, not this member's name.
			out.Name = prefix
		default:
			out.Name = prefix + "/" + rest
		}
		if err := tw.WriteHeader(&out); err != nil {
			return err
		}
		if hdr.Typeflag == tar.TypeReg {
			if _, err := io.Copy(tw, tr); err != nil {
				return err
			}
		}
	}
}

// workdirSentinels reports, for a member's path relative to root, whether it
// is one of the workdir's materialization sentinels (isSentinel). It is nil
// for a root that does not hold the workdir, where a same-named file is
// state.
func workdirSentinels(root, workdir string) func(rest string) bool {
	if root == workdir {
		return isSentinel
	}
	if rel, ok := strings.CutPrefix(workdir, root+"/"); ok {
		return func(rest string) bool {
			r, ok := strings.CutPrefix(rest, rel+"/")
			return ok && isSentinel(r)
		}
	}
	return nil
}

// isSentinel reports whether a workdir-relative member is one of the two
// materialization markers: skills/.materialized and .files_materialized.
// Matched by exact relative path, not by base name — an agent's own file that
// happens to share the name elsewhere is workspace state and is preserved.
func isSentinel(rest string) bool {
	return rest == "skills/"+skills.SentinelName || rest == filesSentinelName
}

// rowQueryer is the one query shape checkpointMarker needs, satisfied by both
// the pool and the provision lock's pinned connection.
type rowQueryer interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// checkpointMarker reads the session's restore marker on q (the provision
// lock's own connection — see classifyForReap on why). No row means no
// checkpoint was ever taken.
func checkpointMarker(ctx context.Context, q rowQueryer, sid domain.ID) (state, key string, err error) {
	err = q.QueryRow(ctx,
		`SELECT state, blob_key FROM session_checkpoints WHERE session_id = $1`, sid.String()).
		Scan(&state, &key)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", nil
	}
	return state, key, err
}

// restoreCheckpoint replays a ready checkpoint into a fresh sandbox: download,
// decompress under the same byte budget capture enforced, re-validate the
// walk (a blob is storage, not memory — defense against anything that touched
// it), stream the tar in, extract it in-sandbox as the sandbox user (the one
// transfer path that preserves modes and symlinks), and only then flip the
// marker consumed — a crash mid-restore leaves `ready` standing and the next
// provision replaces the half-restored tree (plan 24 D6). The caller holds
// the session's advisory lock and hands in the lock's connection.
func (e *Executor) restoreCheckpoint(ctx context.Context, conn *pgxpool.Conn, sid domain.ID, key string, sb sandbox.Sandbox, progress func()) (err error) {
	start := time.Now()
	defer func() { recordRestore(ctx, err, time.Since(start)) }()

	rc, _, err := e.blobs.Get(ctx, key)
	if err != nil {
		return fmt.Errorf("fetch checkpoint: %w", err)
	}
	defer rc.Close()
	gz, err := gzip.NewReader(rc)
	if err != nil {
		return fmt.Errorf("open checkpoint: %w", err)
	}

	spool, err := os.CreateTemp("", "map-restore-*.tar")
	if err != nil {
		return err
	}
	defer func() {
		spool.Close()
		os.Remove(spool.Name())
	}()
	// Decompressed budget from actual bytes, not the blob's claimed size — the
	// +1 lets an over-budget stream be detected rather than truncated silently.
	n, err := io.Copy(spool, io.LimitReader(gz, e.cfg.CheckpointMaxBytes+1))
	if err != nil {
		return fmt.Errorf("spool checkpoint: %w", err)
	}
	if n > e.cfg.CheckpointMaxBytes {
		return ErrCheckpointTooLarge
	}
	// A restore is four steps, not one, and each is its own silent interval:
	// the workspace comes down from object storage, is validated, is shipped
	// into the sandbox and is extracted there. Reporting only on return put a
	// whole restore under one stall budget — and CheckpointMaxBytes is
	// operator-raisable with no relation to that budget, so a large enough
	// workspace was cancelled as a wedge while the marker deliberately stayed
	// "ready", making every reclaim restart the same restore and die at the same
	// point (#383).
	progress()
	if _, err := spool.Seek(0, io.SeekStart); err != nil {
		return err
	}
	if err := validateCheckpointTar(spool, e.checkpointRoots(sid)); err != nil {
		return fmt.Errorf("invalid checkpoint: %w", err)
	}
	progress()
	if _, err := spool.Seek(0, io.SeekStart); err != nil {
		return err
	}

	// Provision may have adopted a successor's container while the
	// original lock connection was down. Check that connection after
	// binding the handle and again after the potentially long upload.
	check := func() error {
		state, current, err := checkpointMarker(ctx, conn, sid)
		if err != nil {
			return fmt.Errorf("check checkpoint before restore: %w", err)
		}
		if state != "ready" || current != key {
			return errors.New("checkpoint changed before restore")
		}
		return nil
	}
	if err := check(); err != nil {
		return err
	}
	// Kubernetes exec targets a reusable pod name. Concurrent attempts
	// must never share a staging path, even when restoring the same key.
	restoreTarPath := "/tmp/.map-restore.tar." + rand.Text()
	if err := sb.WriteFileStream(ctx, restoreTarPath, spool, n); err != nil {
		return fmt.Errorf("ship checkpoint: %w", err)
	}
	progress()
	if err := check(); err != nil {
		return err
	}
	// The extraction's status is its answer, read only where its frame
	// arrived (sandbox.ExecStatus): a 0 an image's startup chose would mark
	// the checkpoint consumed with nothing extracted (#942). The startup's
	// error fails the restore and leaves the marker as it was, as any failed
	// restore does.
	res, err := sandbox.ExecStatus(ctx, sb, "restore", "the checkpoint's extraction", sandbox.ExecRequest{
		Command: "tar -xf " + restoreTarPath + " -C / && rm -f " + restoreTarPath,
	})
	if err != nil {
		return fmt.Errorf("extract checkpoint: %w", err)
	}
	if res.ExitCode != 0 {
		return fmt.Errorf("extract checkpoint: tar exited %d: %s", res.ExitCode, res.Stderr)
	}
	// The extraction is done and the marker update is its own round trip. A pass
	// cancelled between them leaves the marker `ready` by plan 24 D6's crash
	// rule, so the reclaim reaps the restored sandbox and does the whole restore
	// again — the loop, one step later (#383).
	progress()

	// Commit the restored identity with the marker. A crash must never leave a
	// consumed checkpoint pointing at the replaced instance.
	tag, err := conn.Exec(ctx, `WITH restored AS (
  UPDATE session_checkpoints SET state='consumed'
  WHERE session_id=$1 AND blob_key=$2 AND state='ready' RETURNING session_id
 ) INSERT INTO session_sandbox_instances(session_id,instance_id,workspace_id)
 SELECT session_id,$3,$4 FROM restored
 ON CONFLICT(workspace_id,session_id) DO UPDATE SET instance_id=excluded.instance_id`, sid.String(), key, sb.InstanceID(), workspace.ID(ctx))
	if err != nil {
		return fmt.Errorf("consume checkpoint marker: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return errors.New("checkpoint changed during restore")
	}
	return nil
}

// validateCheckpointTar re-walks a spooled checkpoint before anything ships
// into the sandbox: clean relative dot-dot-free paths, only regular files,
// directories, and symlinks, and every member under one of the durable roots
// the capture walk writes (capture never writes anything else, so anything
// else here is tampering, not data — the extraction runs `tar -C /`, and
// without the root restriction a corrupted blob's relative `etc/profile`
// would land on the sandbox's real /etc). The walk confines member paths;
// symlink linknames stay free — agents legitimately write them — so
// link-chain traversal at extraction is the in-sandbox GNU tar's own defense.
func validateCheckpointTar(r io.Reader, roots []string) error {
	prefixes := make([]string, 0, len(roots))
	for _, root := range roots {
		prefixes = append(prefixes, strings.TrimPrefix(gopath.Clean(root), "/"))
	}
	tr := tar.NewReader(r)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		name := gopath.Clean(hdr.Name)
		if gopath.IsAbs(name) || name == ".." || strings.HasPrefix(name, "../") {
			return fmt.Errorf("member %q escapes the extraction root", hdr.Name)
		}
		switch hdr.Typeflag {
		case tar.TypeReg, tar.TypeDir, tar.TypeSymlink:
		default:
			return fmt.Errorf("member %q has forbidden type %d", hdr.Name, hdr.Typeflag)
		}
		under := false
		for _, p := range prefixes {
			if name == p || strings.HasPrefix(name, p+"/") {
				under = true
				break
			}
		}
		if !under {
			return fmt.Errorf("member %q is outside every checkpoint root", hdr.Name)
		}
	}
}

// recordCheckpoint counts one capture by outcome with its duration.
func recordCheckpoint(ctx context.Context, err error, d time.Duration) {
	recordTransfer(ctx, MetricCheckpoints, "Workspace checkpoints captured by the reaper, by outcome.", err, d)
}

// recordRestore counts one restore by outcome with its duration.
func recordRestore(ctx context.Context, err error, d time.Duration) {
	recordTransfer(ctx, MetricRestores, "Workspace checkpoints restored at provision, by outcome.", err, d)
}

func recordTransfer(ctx context.Context, name, desc string, err error, d time.Duration) {
	outcome := "ok"
	switch {
	case errors.Is(err, ErrCheckpointTooLarge):
		outcome = "too_large"
	case err != nil:
		outcome = "error"
	}
	meter := otel.GetMeterProvider().Meter(meterName)
	counter, cerr := meter.Int64Counter(name, metric.WithDescription(desc))
	if cerr == nil {
		counter.Add(ctx, 1, metric.WithAttributes(attribute.String("outcome", outcome)))
	}
	hist, herr := meter.Float64Histogram(name+".duration", metric.WithUnit("s"))
	if herr == nil {
		hist.Record(ctx, d.Seconds(), metric.WithAttributes(attribute.String("outcome", outcome)))
	}
}
