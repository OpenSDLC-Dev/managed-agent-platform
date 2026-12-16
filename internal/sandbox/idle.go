package sandbox

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sandbox/internal/execgroup"
)

// ErrSandboxBusy means a previous invocation has not cleared the wait.
var ErrSandboxBusy = errors.New("could not confirm the sandbox was idle before the wait ended")

// CheckIdle uses the normal guarded exec transport with image startup
// hooks disabled. No extra utility or lock file is required. A lost or
// incomplete answer must never count as proof the sandbox is idle.
func CheckIdle(ctx context.Context, quick func(context.Context) bool, run func(context.Context, []string, io.Reader, string) (ExecResult, error)) error {
	// Leave part of the two seconds for the detached cleanup exec.
	check, cancel := context.WithTimeout(ctx, 2*time.Second-execgroup.ProbeCleanup)
	defer cancel()
	if quick != nil && quick(check) && check.Err() == nil {
		return nil
	}
	f := NewFrame("idle")
	res, err := run(check, []string{"/bin/bash", "-p", "-c", f.Wrap(idleScript), "map-idle"}, nil, execgroup.ProbeState())
	if err := ctx.Err(); err != nil {
		return err
	}
	if check.Err() != nil {
		return fmt.Errorf("%w: %w", ErrSandboxBusy, check.Err())
	}
	if err != nil {
		return err
	}
	res, err = f.Answer("sandbox activity", res)
	if err != nil {
		return err
	}
	if res.ExitCode == 0 && !res.StdoutTruncated && !res.TimedOut {
		switch res.Stdout {
		case "idle":
			return nil
		case "busy":
			return ErrSandboxBusy
		}
	}
	return fmt.Errorf("cannot determine previous sandbox activity (exit %d)", res.ExitCode)
}

const idleScript = `# Only the original, still-active invocation group can delay adoption.
exec 2>/dev/null
set +m
[[ -r /proc/self/stat && -r /proc/self/environ ]] || exit 1
acknowledged() {
  local path
  for path in "` + ShellStateRoot + `"/*/"` + execgroup.BackgroundPrefix + `$1"; do
    [[ -f "$path" ]] && return 0
  done
  return 1
}
other_running() {
  local dir pid record state parent group session field
  local -a before after
  before=(/proc/[0-9]*)
  for dir in "${before[@]}"; do
    pid=${dir##*/}
    [[ $pid != 1 && $pid != "$$" ]] || continue
    record=$(<"$dir/stat") || return 0
    read -r state parent group session _ <<<"${record##*) }" || return 0
    [[ -n $session ]] || return 0
    [[ $state != Z && $session == "$group" && $group != 1 && $group != "$$" ]] || continue
    while IFS= read -r -d '' field; do
      if [[ $field =~ ^"` + execgroup.Env + `"("` + execgroup.Wrapper + `")?"` + execgroup.StatePrefix + `"([0-9a-f]{16}):$group$ ]]; then
        [[ $pid != "$group" ]] && acknowledged "${BASH_REMATCH[2]}" && break
        return 0
      fi
    done <"$dir/environ" || return 0
  done
  # A parent can fork and become a zombie between the glob and its
  # stat read. Require the same set of PIDs around the whole scan.
  after=(/proc/[0-9]*)
  [[ "${before[*]}" != "${after[*]}" ]]
}
for ((i=0;i<20;i++)); do
  other_running || { printf idle; exit 0; }
  command -p sleep 0.05 || { printf busy; exit 0; }
done
if other_running; then printf busy; else printf idle; fi
`
