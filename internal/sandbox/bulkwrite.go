package sandbox

import (
	"archive/tar"
	"bytes"
	"fmt"
	"io"
	"io/fs"
	gopath "path"
	"strconv"
	"strings"
	"time"
)

// FileWrite is one member of a bulk write. Path must be absolute and clean
// (`/a/b`, never `/a/../b` or `/a/b/`), because it also names an entry in the
// archive that carries it; Data is the file's bytes.
//
// Mode specifies the permission bits for a newly created file. Zero selects
// 0644. An existing target retains its permissions on replacement.
type FileWrite struct {
	Path string
	Data []byte
	Mode fs.FileMode
}

// BulkWrite is one prepared batch: the archive a backend delivers, the two
// bookkeeping files the shared scripts read, and the classification of what the
// scripts report back. A backend builds one, delivers Archive, and runs the
// scripts; the batch is replayable, so a delivery that failed can be retried
// from the same value.
type BulkWrite struct {
	// Manifest names the file listing `tmp\0target\0mode\0` for every member,
	// and DirList the deduplicated parent directories. Both land in the bookkeeping directory,
	// and both are the archive's first entries — so a delivery that
	// fails on a later one has still landed what the recovery pass needs. The
	// rename script removes them.
	Manifest string
	DirList  string

	files    []FileWrite
	tmps     []string
	modes    []fs.FileMode
	dirList  []string
	manifest []byte
	dirs     []byte
	// stamp is taken once so the archive is byte-identical every time it is
	// built: a delivery that failed is retried from this same value, and a tar
	// header carrying a fresh clock would make the retry a different archive.
	stamp time.Time
}

// NewBulkWrite prepares files for delivery into a sandbox whose workdir is
// workdir (empty means DefaultWorkdir). Every member's temporary file goes in
// its own target's directory — that is what keeps the rename inside one
// filesystem, and therefore atomic — and every member of one batch shares a
// nonce, so two concurrent batches into one directory cannot collide.
func NewBulkWrite(workdir string, files []FileWrite) (*BulkWrite, error) {
	if workdir == "" {
		workdir = DefaultWorkdir
	}
	if !gopath.IsAbs(workdir) || strings.ContainsRune(workdir, 0) {
		return nil, fmt.Errorf("sandbox: invalid bulk bookkeeping directory %q", workdir)
	}
	nonce := TempName()
	b := &BulkWrite{
		Manifest: gopath.Join(workdir, nonce),
		DirList:  gopath.Join(workdir, nonce+".dirs"),
		files:    files,
		tmps:     make([]string, 0, len(files)),
	}
	var manifest, dirs bytes.Buffer
	seen := make(map[string]bool, len(files))
	for i, f := range files {
		if f.Path == "" || f.Path[0] != '/' || f.Path == "/" || gopath.Clean(f.Path) != f.Path {
			return nil, fmt.Errorf("sandbox: bulk write path %q is not an absolute, clean path", f.Path)
		}
		// A NUL is what separates the manifest's fields, so a path carrying one
		// would split its own record: the shell would read the bytes before it as
		// the whole target, rename the member onto THAT path, and take the
		// remainder for the next record — a write landing somewhere the caller
		// never named, reported as a success. No such path can exist on a POSIX
		// filesystem anyway, so refusing costs nothing and closes the misroute.
		if strings.ContainsRune(f.Path, 0) {
			return nil, fmt.Errorf("sandbox: bulk write path %q contains a NUL byte", f.Path)
		}
		mode := f.Mode
		if mode == 0 {
			mode = 0o644
		}
		if mode&^fs.ModePerm != 0 {
			return nil, fmt.Errorf("sandbox: bulk write mode %v for %q is not permission bits", f.Mode, f.Path)
		}
		dir := gopath.Dir(f.Path)
		tmp := gopath.Join(dir, nonce+"-"+strconv.Itoa(i))
		b.tmps = append(b.tmps, tmp)
		b.modes = append(b.modes, mode)
		manifest.WriteString(tmp)
		manifest.WriteByte(0)
		manifest.WriteString(f.Path)
		manifest.WriteByte(0)
		manifest.WriteString(fmt.Sprintf("%04o", mode))
		manifest.WriteByte(0)
		if !seen[dir] {
			seen[dir] = true
			b.dirList = append(b.dirList, dir)
			dirs.WriteString(dir)
			dirs.WriteByte(0)
		}
	}
	b.manifest, b.dirs = manifest.Bytes(), dirs.Bytes()
	b.stamp = time.Now()
	return b, nil
}

func (b *BulkWrite) bookkeepingIn(dir string) {
	b.Manifest = gopath.Join(dir, gopath.Base(b.Manifest))
	b.DirList = b.Manifest + ".dirs"
}

// Archive emits only regular files. Omitting directory headers preserves the
// permissions of existing directories. Bookkeeping comes first so an incomplete
// delivery can still identify a blocked member.
func (b *BulkWrite) Archive(w io.Writer) error {
	tw := tar.NewWriter(w)
	entry := func(path string, data []byte, mode fs.FileMode) error {
		err := tw.WriteHeader(&tar.Header{Name: strings.TrimPrefix(path, "/"), Typeflag: tar.TypeReg,
			Mode: int64(mode), Size: int64(len(data)), ModTime: b.stamp})
		if err != nil {
			return err
		}
		_, err = tw.Write(data)
		return err
	}
	if err := entry(b.Manifest, b.manifest, 0o644); err != nil {
		return err
	}
	if err := entry(b.DirList, b.dirs, 0o644); err != nil {
		return err
	}
	for i, f := range b.files {
		if err := entry(b.tmps[i], f.Data, b.modes[i]); err != nil {
			return err
		}
	}
	return tw.Close()
}

// Fault turns what a shared bulk script exited with into the error the caller
// sees. backend names the backend for the messages that are its own failure
// rather than the path's, exactly as the single-file writes name it. stderr is
// the exec's: it carries the marker naming which member failed, and — for a
// blocked path — `mkdir`'s own message naming the directory, which is better
// than anything invented here.
func (b *BulkWrite) Fault(backend string, code int, stderr string) error {
	stderr = strings.TrimSpace(stderr)
	switch code {
	case ExitPathIsDirectory:
		return fmt.Errorf("%s: %w", b.blamed(stderr), ErrIsDirectory)
	case ExitPathNotReplaceable:
		return fmt.Errorf("%s: %w", b.blamed(stderr), ErrNotReplaceable)
	case ExitPathNotWritable:
		if path, reason, ok := b.unwritable(stderr); ok {
			return &PathNotWritableError{Path: path, Reason: reason}
		}
		return fmt.Errorf("%s: bulk write %s: %w", backend, b.blamed(""), ErrNotWritable)
	case ExitPathNotDirectory:
		return fmt.Errorf("%s: bulk write: %w (%s)", backend, ErrNotDirectory, stderr)
	case ExitBulkIncomplete:
		return fmt.Errorf("%s: bulk write %s: the archive did not deliver every member",
			backend, b.blamed(stderr))
	default:
		return fmt.Errorf("%s: bulk write: exit %d: %s", backend, code, stderr)
	}
}

// Refusal is Fault for what BulkRefusedShell exited with, and nil for anything
// but the three answers it gives — the caller then keeps the error the delivery
// itself failed with, as a single write keeps the daemon's when its own probes
// find nothing.
func (b *BulkWrite) Refusal(backend string, code int, stderr string) error {
	switch code {
	case ExitPathIsDirectory, ExitPathNotReplaceable, ExitPathNotWritable:
		return b.Fault(backend, code, stderr)
	}
	return nil
}

// bulkFailMarker introduces the index of a refused member on stderr. The shell
// starts a fresh line so a startup banner cannot swallow the marker (#860).
const bulkFailMarker = "map-bulk-fail "

// blamed resolves the marker in stderr back to the member's path, falling back
// to naming the batch when there is no usable marker — a script that died before
// printing one, or an image that wrote over it. The search runs backwards
// because the script prints its marker last, immediately before it exits:
// anything wearing the marker ahead of that came from the image.
func (b *BulkWrite) blamed(stderr string) string {
	lines := strings.Split(stderr, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if !strings.HasPrefix(line, bulkFailMarker) {
			continue
		}
		n, err := strconv.Atoi(strings.TrimPrefix(line, bulkFailMarker))
		if err != nil || n < 0 || n >= len(b.files) {
			continue
		}
		return b.files[n].Path
	}
	return fmt.Sprintf("(one of %d files)", len(b.files))
}

// bulkUnwritableMarker prefixes the line a script prints when the sandbox user
// cannot create a file where the batch needs one (ExitPathNotWritable): an index
// — a member's, or `d` and an index into the directory list for a directory the
// prepare pass could not make — then the shell's own strerror text, the reason a
// PathNotWritableError carries. An index rather than a path for bulkFailMarker's
// reason; the reason is the shell's own words, as the single write's probe hands
// them over too.
const bulkUnwritableMarker = "map-bulk-unwritable "

// unwritable resolves the last unwritable marker in stderr to the path it names
// — the member's target, or the directory — and the reason after it. ok is false
// when there is no marker naming one of this batch's own.
func (b *BulkWrite) unwritable(stderr string) (path, reason string, ok bool) {
	lines := strings.Split(stderr, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		rest, found := strings.CutPrefix(strings.TrimSpace(lines[i]), bulkUnwritableMarker)
		if !found {
			continue
		}
		token, reason, _ := strings.Cut(rest, " ")
		d, isDir := strings.CutPrefix(token, "d")
		n, err := strconv.Atoi(d)
		switch {
		case err != nil || n < 0:
		case isDir && n < len(b.dirList):
			return b.dirList[n], strings.TrimSpace(reason), true
		case !isDir && n < len(b.files):
			return b.files[n].Path, strings.TrimSpace(reason), true
		}
	}
	return "", "", false
}

// BulkRenameShell checks every staged member before replacing targets in
// manifest order. Apply a new file's requested mode explicitly because a
// non-root tar can inherit a directory's default ACL. Chunk the common-mode
// chmod calls to keep each argv within Linux's limit.
const BulkRenameShell = PreserveModeShell + `
__map_bulk_rename() {
  __tmps=(); __dsts=(); __modes=(); __plain=(); __bad=-1
  while IFS= read -r -d '' __t && IFS= read -r -d '' __d && IFS= read -r -d '' __m; do
    if [ ! -f "$__t" ] && [ "$__bad" -lt 0 ]; then __bad=${#__tmps[@]}; fi
    case "$__m" in 0[0-7][0-7][0-7]) ;; *) __m=0644 ;; esac
    __tmps+=("$__t"); __dsts+=("$__d"); __modes+=("$__m")
    [ "$__m" = 0644 ] && __plain+=("$__t")
  done < "$1"
  [ "${#__tmps[@]}" -eq 0 ] && __bad=0
  if [ "$__bad" -ge 0 ]; then
    [ "${#__tmps[@]}" -eq 0 ] || rm -f -- "${__tmps[@]}"
    rm -f "$1" "$2"
    printf '\nmap-bulk-fail %d\n' "$__bad" >&2
    return 17
  fi
  __i=0
  while [ "$__i" -lt "${#__plain[@]}" ]; do
    chmod 0644 "${__plain[@]:$__i:100}" 2>/dev/null
    __i=$((__i+100))
  done
  __i=0
  while [ "$__i" -lt "${#__tmps[@]}" ]; do
    [ "${__modes[$__i]}" = 0644 ] || chmod "${__modes[$__i]}" "${__tmps[$__i]}" 2>/dev/null
    __i=$((__i+1))
  done
  __code=0; __bad=0; __i=0
  while [ "$__i" -lt "${#__tmps[@]}" ]; do
    __t=${__tmps[$__i]}; __d=${__dsts[$__i]}; __at=$__i; __i=$((__i+1))
    if [ "$__code" -ne 0 ]; then rm -f "$__t"; continue; fi
    if [ -d "$__d" ]; then rm -f "$__t"; __code=16; __bad=$__at; continue; fi
    __map_preserve_mode "$__d" "$__t"
    mv -f "$__t" "$__d" || { rm -f "$__t"; __code=1; __bad=$__at; continue; }
    if [ -d "$__d" ]; then rm -f "$__d/${__t##*/}"; __code=16; __bad=$__at; continue; fi
  done
  rm -f "$1" "$2"
  [ "$__code" -eq 0 ] || printf '\nmap-bulk-fail %d\n' "$__bad" >&2
  return "$__code"
}
`

// BulkPrepareShell makes missing parent directories and classifies a refusal
// using its index in the batch's directory list.
const BulkPrepareShell = PathFaultShell + `
__map_bulk_prepare() {
  [ -f "$1" ] || return 0
  __dirs=()
  while IFS= read -r -d '' __d; do __dirs+=("$__d"); done < "$1"
  [ "${#__dirs[@]}" -eq 0 ] && return 0
  umask 022
  mkdir -p "${__dirs[@]}" && return 0
  for __d in "${__dirs[@]}"; do __map_path_fault "$__d"; done
  __i=0
  for __d in "${__dirs[@]}"; do
    if [ ! -d "$__d" ]; then
      __msg=$(export LC_ALL=C; mkdir -p "$__d" 2>&1) || {
        __msg=${__msg%%$'\n'*}
        printf '\n` + bulkUnwritableMarker + `d%d %s\n' "$__i" "${__msg##*: }" >&2
        return 20
      }
    fi
    __i=$((__i+1))
  done
  return 1
}
`

// BulkRefusedShell classifies an extraction failure while the manifest is
// available. Read mountinfo once for all the targets.
const BulkRefusedShell = `
__map_bulk_refused() {
  [ "$1" = /dev/stdin ] || [ -f "$1" ] || return 0
  export LC_ALL=C
  __mps=()
  if [ -r /proc/self/mountinfo ]; then
    while read -r __a __b __c __e __mp __rest; do __mps+=("$__mp"); done < /proc/self/mountinfo
  fi
  __i=0
  while IFS= read -r -d '' __t && IFS= read -r -d '' __d && IFS= read -r -d '' __m; do
    if [ -d "$__d" ]; then printf '\nmap-bulk-fail %d\n' "$__i" >&2; return 16; fi
    if [ ! -h "$__d" ]; then
      __u=1
      if [ -b "$__d" ] || [ -c "$__d" ]; then
        __u=0
      elif [ -e "$__d" ]; then
        for __mp in "${__mps[@]}"; do [ "$__mp" = "$__d" ] && __u=0 && break; done
      fi
      if [ "$__u" -eq 0 ]; then printf '\nmap-bulk-fail %d\n' "$__i" >&2; return 19; fi
    fi
    __p=${__t%/*}
    [ -n "$__p" ] || __p=/
    if [ ! -w "$__p" ]; then
      if __msg=$({ : > "$__t.probe"; } 2>&1); then
        rm -f "$__t.probe"
      else
        __msg=${__msg%%$'\n'*}
        printf '\n` + bulkUnwritableMarker + `%d %s\n' "$__i" "${__msg##*: }" >&2
        return 20
      fi
    fi
    __i=$((__i+1))
  done < "$1"
  return 0
}
`

// The cleanup reads the platform's copy of the manifest on stdin. It can
// remove staging files even when the on-disk manifest was lost mid-transfer.
// Only temporary names are unlinked, in bounded groups.
const bulkDiscardScript = `
paths=()
while IFS= read -r -d '' tmp && IFS= read -r -d '' dst && IFS= read -r -d '' mode; do
  paths+=("$tmp")
  if [ "${#paths[@]}" -eq 100 ]; then rm -f -- "${paths[@]}"; paths=(); fi
done
rm -f -- "${paths[@]}" "$1" "$2"
`
