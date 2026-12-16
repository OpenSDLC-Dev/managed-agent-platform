// Package execgroup stops a single in-sandbox command on caller cancellation.
package execgroup

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"strings"
	"time"
)

// The non-secret label binds this invocation to the original process
// group. Members inherit it. A child that creates its own session keeps
// the old label, so cancellation cannot mistake it for the original group.
const Name = "__map_exec_group"
const Env = Name + "="
const StatePrefix = "/tmp/.map-exec-"
const BackgroundPrefix = ".background-"

// Wrapper prefixes the command's state on the Kubernetes launcher. Its
// group shares the same receipt but is never a cancellation target.
const Wrapper = "map-wrapper:"

// State gives each invocation a fresh path outside the workspace. Reuse
// could make an old timeout marker apply to an unrelated command.
func State() string { return StatePrefix + nonce() }

const probePrefix = "/tmp/.map-idle-"

// ProbeCleanup comes out of the activity check's total time budget.
const ProbeCleanup = 250 * time.Millisecond

// ProbeState keeps an idle check cancellable, with a distinct label so two
// concurrent observers cannot make each other look like active writers.
func ProbeState() string { return probePrefix + nonce() }

func nonce() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// Label a direct Docker or CRI exec with its own group ID before running
// any image startup code. exec preserves the PID. Bash -p skips BASH_ENV
// in this small launcher so the command's normal startup still runs once.
func Label(state string, argv []string) []string {
	return append([]string{"/bin/bash", "-p", "-c", start, "map-start", state}, argv...)
}

// Bash rewrites exported SHELLOPTS and BASHOPTS even when -p ignored
// them at startup. Inheriting that copy would also put the real shell
// in privileged mode and suppress its BASH_ENV. Restore just these two
// entries from the launcher's initial environment, including empty values.
// Keep them in positional parameters so no other image variable is touched.
const start = `
while IFS= read -r -d '' __map_exec_group; do
  case $__map_exec_group in
    SHELLOPTS=*|BASHOPTS=*) set -- "$1" "$__map_exec_group" "${@:2}" ;;
  esac
done </proc/self/environ || exit 125
export ` + Env + `"$1:$$"
shift
case $1 in
  SHELLOPTS=*|BASHOPTS=*) exec "$(command -pv env)" "$@" ;;
esac
exec "$@"
`

// Budget bounds the complete cleanup round trip, including command startup.
const Budget = 1500 * time.Millisecond

// Cancel runs a fresh, bounded exec. The original transport may already be
// closed. Keep the trace but never inherit a cancelled deadline, and leave
// the caller's error intact if the sandbox is unreachable.
func Cancel(ctx context.Context, state string, run func(context.Context, []string)) {
	deadline := time.Now().Add(Budget)
	if strings.HasPrefix(state, probePrefix) {
		deadline = time.Now().Add(ProbeCleanup)
		if end, ok := ctx.Deadline(); ok && end.Add(ProbeCleanup).Before(deadline) {
			deadline = end.Add(ProbeCleanup)
		}
	}
	cleanup, cancel := context.WithDeadline(context.WithoutCancel(ctx), deadline)
	defer cancel()
	run(cleanup, []string{"/bin/bash", "-p", "-c", stop, "map-cancel", state})
}

// The shell can exit while an ordinary background child still holds the
// stream open. Match a live member, including after a Kubernetes exit
// record, and check the label again just before signalling its group.
const stop = `
exec 2>/dev/null
owner() {
  local field
  while IFS= read -r -d '' field; do
    if [[ $field == "` + Env + `$2:$3" ]]; then return 0; fi
  done <"/proc/$1/environ"
  return 1
}
wrapped=0
for ((attempt=0; attempt<24; attempt++)); do
  for dir in /proc/[0-9]*; do
    pid=${dir##*/}
    [[ $pid != 1 && $pid != "$$" ]] || continue
    IFS= read -r row <"$dir/stat" || continue
    read -r status parent pg sid _ <<<"${row##*) }"
    [[ $pg == "$sid" && $pg != 1 && $status != Z ]] || continue
    owner "$pid" "$1" "$pg" || continue
    if [[ $parent != 0 && $pid == "$pg" ]]; then wrapped=1; fi
    if kill -0 "$pid" && owner "$pid" "$1" "$pg"; then
      kill -KILL -- "-$pg" && break 2
    fi
  done
  [[ ! -f "$1.exit" ]] || break
  sleep 0.04 || break
done
# The Kubernetes deadline wrapper writes .exit after reaping its child.
# Its child may have started before the wrapper could write .pid.
if [[ $wrapped == 1 || -e "$1.pid" || -e "$1.exit" ]]; then
  for ((i=0; i<20; i++)); do
    [[ ! -f "$1.exit" ]] || break
    sleep 0.01 || break
  done
  rm -f -- "$1.pid" "$1.exit"
fi
rmdir -- "$1.killed" || :
`
