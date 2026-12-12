// Package execgroup stops a single in-sandbox command on caller cancellation.
package execgroup

import (
	"context"
	"time"
)

// The kernel ties this per-exec label to a live process. It disappears on
// exit, cannot block on a FIFO and cannot name a recycled PID. It is visible
// to the command and is neither a credential nor a security boundary.
// Use the persistent shell's reserved prefix to keep it out of snapshots.
const Name = "__map_exec_group"
const Env = Name + "="

// Direct is for an exec started by the runtime outside the container's PID
// namespace. An in-pod wrapper instead records its own PID after the colon.
// A child opening a new session inherits the label but has a different parent.
func Direct(state string) string { return Env + state + ":0" }

// Budget bounds the complete cleanup round trip, including command startup.
const Budget = 1500 * time.Millisecond

// Cancel runs a fresh, bounded exec. The original transport may already be
// closed. Keep the trace but never inherit a cancelled deadline, and leave
// the caller's error intact if the sandbox is unreachable.
func Cancel(ctx context.Context, state string, run func(context.Context, []string)) {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), Budget)
	defer cancel()
	run(cleanup, []string{"/bin/bash", "-p", "-c", stop, "map-cancel", state})
}

// Docker exec, CRI exec and the k8s wrapper's setsid create a new session
// with the command as group leader. A second lookup just before signalling
// rejects a leader that has exited. A cancelled request can also race ahead
// of startup. Bound that wait inside the sandbox as well as at the caller.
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
  [[ ! -f "$1.exit" ]] || break
  for dir in /proc/[0-9]*; do
    pid=${dir##*/}
    [[ $pid != 1 && $pid != "$$" ]] || continue
    IFS= read -r row <"$dir/stat" || continue
    read -r status parent pg sid _ <<<"${row##*) }"
    [[ $pid == "$pg" && $pg == "$sid" && $status != Z ]] || continue
    owner "$pid" "$1" "$parent" || continue
    [[ $parent == 0 ]] || wrapped=1
    if kill -0 "$pid" && owner "$pid" "$1" "$parent"; then
      kill -KILL -- "-$pid" || :
    fi
    break 2
  done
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
