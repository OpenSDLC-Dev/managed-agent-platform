package sandbox

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"strconv"
	"strings"
	"time"
)

// ExecFileWriter runs file delivery and its cleanup with the sandbox user's identity.
// Exec supplies the backend's guarded transport, bounded output and process exit code.
type ExecFileWriter struct {
	Backend      string
	StallTimeout time.Duration
	TempDir      string // preferred directory for batch bookkeeping
	Exec         func(context.Context, []string, io.Reader) (ExecResult, error)
}

func (w ExecFileWriter) run(ctx context.Context, label, what, script string, args []string, stdin io.Reader) (ExecResult, error) {
	f := NewFrame(label)
	argv := append([]string{"/bin/bash", "-c", f.Wrap(script)}, args...)
	res, err := w.Exec(ctx, argv, stdin)
	if err != nil {
		return ExecResult{}, err
	}
	return f.Answer(what, res)
}

const ExitWriteSize = 14
const fileCleanupBudget = 10 * time.Second

func (w ExecFileWriter) WriteFileStream(ctx context.Context, target string, src io.Reader, size int64) error {
	return w.writeFileStream(ctx, target, src, size, nil)
}

// ResolvedFileWriter reports where a file backend's atomic rename
// landed. A lexical path outside /mnt/memory may still reach a mount.
type ResolvedFileWriter interface {
	WriteFileResolved(context.Context, string, []byte) (string, error)
}

// WriteFileResolved returns the physical destination of the rename. An
// empty path means the bytes landed but their destination is unconfirmed.
func (w ExecFileWriter) WriteFileResolved(ctx context.Context, target string, data []byte) (string, error) {
	var landed string
	err := w.writeFileStream(ctx, target, bytes.NewReader(data), int64(len(data)), &landed)
	return landed, err
}

func (w ExecFileWriter) writeFileStream(ctx context.Context, target string, src io.Reader, size int64, landed *string) error {
	if err := CheckWriteSize(size); err != nil {
		return fmt.Errorf("%s: write %s: %w", w.Backend, target, err)
	}
	tmp, err := WriteTempPath(target)
	if err != nil {
		return err
	}
	mismatch := fmt.Errorf("%s: write %s: short write (expected exactly %d bytes)", w.Backend, target, size)
	var stdin io.Reader
	if size == 0 {
		// Kubernetes needs a stdin-less exec for an empty file (#318).
		if src != nil {
			if err := w.checkEmpty(ctx, src, mismatch); err != nil {
				return err
			}
		}
	} else {
		if src == nil {
			return mismatch
		}
		// Withhold the last byte until the source confirms EOF. Closing a failed
		// upload is also EOF to the sandbox. Even an error returned alongside the
		// final bytes must leave the script's count short of a committable file.
		reader := bufio.NewReader(src)
		stdin = io.MultiReader(io.LimitReader(reader, size-1), lastFileByte{reader, mismatch})
	}
	dir := path.Dir(tmp)
	args := []string{"map-write", target, dir, strconv.FormatInt(size, 10), tmp}
	if landed != nil {
		args = append(args, "resolve")
	}
	res, err := w.run(ctx, "write", "the write of "+target, WriteFileShell, args, stdin)
	if err != nil {
		// Closing the exec socket cannot release an uploader blocked in the
		// source's Read. Leave successful uploads under the caller's ownership.
		if closer, ok := src.(io.Closer); ok && stdin != nil {
			_ = closer.Close()
		}
		if !errors.Is(err, ErrStalled) && !errors.Is(err, ErrNotFound) {
			clean, cancel := context.WithTimeout(context.WithoutCancel(ctx), fileCleanupBudget)
			defer cancel()
			_, _ = w.run(clean, "discard", "discarding a file", `rm -f -- "$1"`, []string{"map-discard", tmp}, nil)
		}
		return err
	}
	switch res.ExitCode {
	case 0:
		if landed != nil && !res.StdoutTruncated {
			// Strip only pwd's own newline. File names can end in one.
			if dir, ok := strings.CutSuffix(res.Stdout, "\n"); ok && path.IsAbs(dir) {
				*landed = path.Join(dir, path.Base(target))
			}
		}
		return nil
	case ExitWriteSize:
		return mismatch
	case ExitPathNotDirectory:
		return fmt.Errorf("%s: %w", dir, ErrNotDirectory)
	case ExitPathIsDirectory:
		return fmt.Errorf("%s: %w", target, ErrIsDirectory)
	case ExitPathNotReplaceable:
		return fmt.Errorf("%s: %w", target, ErrNotReplaceable)
	case ExitPathNotWritable:
		return &PathNotWritableError{Path: target, Reason: strings.TrimSpace(res.Stdout)}
	default:
		return fmt.Errorf("%s: write %s: exit %d: %s", w.Backend, target, res.ExitCode, strings.TrimSpace(res.Stderr))
	}
}

// The zero-length probe precedes the transport, so give a stalled object reader
// the same silence bound and caller cancellation as a nonempty upload.
func (w ExecFileWriter) checkEmpty(ctx context.Context, src io.Reader, mismatch error) error {
	gctx, guard := NewStallGuard(ctx, w.StallTimeout)
	defer guard.Stop()
	checked := make(chan error, 1)
	go func() {
		var probe [1]byte
		n, err := io.ReadFull(src, probe[:])
		switch {
		case n != 0:
			checked <- mismatch
		case err == io.EOF:
			checked <- nil
		default:
			checked <- err
		}
	}()
	select {
	case err := <-checked:
		return err
	case <-gctx.Done():
		if closer, ok := src.(io.Closer); ok {
			_ = closer.Close()
		}
		return guard.Cause(gctx.Err())
	}
}

type lastFileByte struct {
	reader   *bufio.Reader
	mismatch error
}

func (r lastFileByte) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	b, err := r.reader.Peek(2)
	if err == io.EOF && len(b) == 1 {
		p[0] = b[0]
		return 1, io.EOF
	}
	if err != nil && err != io.EOF {
		return 0, err
	}
	return 0, r.mismatch
}

func (w ExecFileWriter) WriteFiles(ctx context.Context, files []FileWrite) error {
	if len(files) == 0 {
		return nil
	}
	b, err := NewBulkWrite(w.TempDir, files)
	if err != nil {
		return err
	}
	res, err := w.writeBatch(ctx, b)
	if err == nil && res.ExitCode == exitBulkWorkdir && path.Dir(b.Manifest) != "/tmp" {
		// A volume can give the sandbox user a read-only workdir. This exit
		// happens before extraction, so the first attempt has nothing to shed.
		b.bookkeepingIn("/tmp")
		res, err = w.writeBatch(ctx, b)
	}
	if err == nil && res.ExitCode == exitBulkWorkdir {
		res, err = w.writeBatchBesideTarget(ctx, b)
	}
	if err == nil && res.ExitCode != 0 {
		err = b.Fault(w.Backend, res.ExitCode, res.Stderr)
	}
	if err != nil && !errors.Is(err, ErrStalled) && !errors.Is(err, ErrNotFound) {
		clean, cancel := context.WithTimeout(context.WithoutCancel(ctx), fileCleanupBudget)
		defer cancel()
		_, _ = w.bulk(clean, b, "bulkshed", "the bulk write's shed", bulkDiscardScript, bytes.NewReader(b.manifest))
	}
	return err
}

// If an image exposes only the target directories, create the directory list
// beside the first target. The ordinary writer can create missing parents and
// report permission failures. The batch still validates its complete archive
// before renaming any member.
func (w ExecFileWriter) writeBatchBesideTarget(ctx context.Context, b *BulkWrite) (ExecResult, error) {
	first := b.files[0].Path
	b.bookkeepingIn(path.Dir(first))
	if err := w.WriteFileStream(ctx, b.DirList, bytes.NewReader(b.dirs), int64(len(b.dirs))); err != nil {
		var denied *PathNotWritableError
		if errors.As(err, &denied) {
			if fault := w.RefusedBulk(ctx, b, bytes.NewReader(b.manifest)); fault != nil {
				return ExecResult{}, fault
			}
			if denied.Path == b.DirList {
				err = &PathNotWritableError{Path: first, Reason: denied.Reason}
			}
		}
		return ExecResult{}, err
	}
	res, err := w.writeBatch(ctx, b)
	if err == nil && res.ExitCode == exitBulkWorkdir {
		err = &PathNotWritableError{Path: first, Reason: "directory is no longer writable"}
	}
	return res, err
}

func (w ExecFileWriter) writeBatch(ctx context.Context, b *BulkWrite) (ExecResult, error) {
	res, err := w.deliver(ctx, b)
	if err != nil || res.ExitCode != ExitBulkExtract {
		return res, err
	}
	// The bookkeeping is the first part of the archive. Use it to classify
	// a blocked parent and prepare missing directories for one retry.
	res, err = w.bulk(ctx, b, "bulkprepare", "the bulk write's directories", bulkPrepareScript, nil)
	if err != nil || res.ExitCode != 0 {
		return res, err
	}
	res, err = w.deliver(ctx, b)
	if err != nil || res.ExitCode != ExitBulkExtract {
		return res, err
	}
	if err := w.RefusedBulk(ctx, b, nil); err != nil {
		return res, err
	}
	return res, fmt.Errorf("%s: bulk write: could not extract the archive: %s", w.Backend, strings.TrimSpace(res.Stderr))
}

// RefusedBulk classifies the first unwritable member. A supplied manifest also
// works when the sandbox could not create the bookkeeping files.
func (w ExecFileWriter) RefusedBulk(ctx context.Context, b *BulkWrite, manifest io.Reader) error {
	script := bulkRefusedScript
	if manifest != nil {
		script = BulkRefusedShell + `__map_bulk_refused /dev/stdin`
	}
	res, err := w.bulk(ctx, b, "bulkrefused", "the bulk write's refusal probe", script, manifest)
	if err != nil {
		return nil
	}
	return b.Refusal(w.Backend, res.ExitCode, res.Stderr)
}

func (w ExecFileWriter) deliver(ctx context.Context, b *BulkWrite) (ExecResult, error) {
	pr, pw := io.Pipe()
	go func() { _ = pw.CloseWithError(b.Archive(pw)) }()
	defer pr.Close()
	return w.bulk(ctx, b, "bulkwrite", "the bulk write", BulkWriteShell, pr)
}

func (w ExecFileWriter) bulk(ctx context.Context, b *BulkWrite, label, what, script string, stdin io.Reader) (ExecResult, error) {
	args := []string{"map-bulk-write", b.Manifest, b.DirList}
	return w.run(ctx, label, what, script, args, stdin)
}

// WriteFileShell stages one file beside its target, checks the delivered size and
// preserves the original permissions on replacement. Args are target, directory,
// expected size, temporary path and optionally "resolve". In that mode pin
// the physical parent before staging. A link may be retargeted during the
// upload. The final component is replaced, never followed.
const WriteFileShell = PathFaultShell + PreserveModeShell + UnreplaceableShell + `
export LC_ALL=C
msg=$(mkdir -p "$2" 2>&1) || { ( __map_path_fault "$2" ); pf=$?; cat >/dev/null; [ "$pf" -eq 0 ] && { printf '%s' "${msg##*: }"; exit 20; }; exit "$pf"; }
if [ -d "$1" ]; then cat >/dev/null; exit 16; fi
if __map_unreplaceable "$1"; then cat >/dev/null; exit 19; fi
if [ "${5-}" = resolve ]; then
  builtin cd -P -- "$2" >/dev/null || { cat >/dev/null; exit 1; }
  set -- "./${1##*/}" "$2" "$3" "./${4##*/}" resolve
fi
umask 022
msg=$({ : > "$4"; } 2>&1) || { cat >/dev/null; printf '%s' "${msg##*: }"; exit 20; }
chmod 0644 "$4" 2>/dev/null
set -o pipefail
sz=$(tee "$4" | wc -c) || { rm -f "$4"; cat >/dev/null; exit 1; }
[ "$sz" -eq "$3" ] || { rm -f "$4"; exit 14; }
if __map_unreplaceable "$1"; then rm -f "$4"; exit 19; fi
__map_preserve_mode "$1" "$4"
mv -f "$4" "$1" || { rm -f "$4"; exit 1; }
if [ -d "$1" ]; then rm -f "$1/${4##*/}"; exit 16; fi
if [ "${5-}" = resolve ]; then builtin pwd -P || :; fi
`

const exitBulkWorkdir = 21

// BulkWriteShell extracts a batch and commits its members as the sandbox user.
const BulkWriteShell = BulkRenameShell + `
umask 022
bookdir=${1%/*}
if [ ! -w "${bookdir:-/}" ] || [ ! -x "${bookdir:-/}" ]; then cat >/dev/null; exit 21; fi
tar -xf - -C / || { cat >/dev/null; exit 18; }
__map_bulk_rename "$1" "$2"
`

const bulkPrepareScript = BulkPrepareShell + `
__map_bulk_prepare "$2"
`

const bulkRefusedScript = BulkRefusedShell + `
__map_bulk_refused "$1"
`
