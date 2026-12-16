---
status: archived
issue: "#598"
---

# Cancelling sandbox commands and reclaiming work (plan 47)

The session lock protects provisioning, but a lost lease can release it
while a package manager or extractor is still writing. Other materialization
steps run after provisioning, outside that lock. A second executor can adopt
the same workspace. BYOC workers also reuse sandboxes.

## Slice 1 · caller cancellation

Docker and Kubernetes now attempt to stop the command group before returning
the caller's error. Both run bulk and streaming writes through `ExecFileWriter`.
Kubernetes also runs file reads and checkpoint exports as pod commands.
Closing an export early requests cancellation of its tar process.

A fresh exec keeps request values and has 1.5 seconds for startup, signalling
and cleanup. It checks a live member's invocation label and original process
group. A background child can keep the stream open after its shell exits.
Kubernetes still writes deadline records, which the cancellation path removes after
giving the wrapper time to collect its child. The label is visible to the
command. Clearing the environment on exec, hiding process information or
changing the runtime's process topology can prevent a match.

The shared `CancelRunningCommand` cases exercise both sides of startup,
deadline versus caller cancellation, file transfers and late cleanup.
`TestRepoCancellationStopsExtractionBeforeSweep` covers the detached clone
sweep. The delivery checks include mutation tests for these cases.

## Slice 2 · executor crash

Docker and Kubernetes check for an earlier invocation group before a
new owner changes the workspace. They wait about one second and bound
the probe at two seconds. A busy workspace stays intact. The executor and
built-in worker answer pending sandbox tools with an explicit error and
never start or replay the old call. Normal cancellation still takes priority.
Only a confirmed foreground result and shell snapshot can release
background jobs. Losing the release reply leaves the result intact.
Without the release marker, adoption waits for the jobs to finish.

The same check protects checkpoint replacement, Gate migration, memory
flush and final sync. A stopped worker can retry the idle check within
its existing shutdown budget. It skips the push if the check stays inconclusive.
Idle output collection can retry. Optional MCP file spill falls back to
the inline result. See the shared
`WaitForIdleSandbox` contract.

## Limits

Children that start a new session escape the original process group.
The sandbox remains one trust domain. A tenant can interfere with the
label or deadline records. A disconnected backend may outlast the cleanup
budget. The caller still receives its cancellation error with `TimedOut`
false. A command's own watchdog continues to enforce `ExecRequest.Timeout`.
