---
status: in-progress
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

A dead executor runs no cancellation code. The choice of how to serialize
adoption with an earlier command remains open. A worker can also disappear
before a cleanup request reaches the sandbox. Keep #598 open for this case.

Four options still need evidence before a decision.

- An in-sandbox lock travels to BYOC. It needs a bounded way to decide
  whether its owner is alive on customer images.
- Widening the PostgreSQL advisory lock changes what the reaper can do
  concurrently (plan 24, decision 4) and leaves BYOC workers uncovered.
- Re-provisioning stops every process and discards uncheckpointed changes.
- An adoption-time sweep also works on BYOC. It must identify obsolete work
  after the original caller is gone without signalling a new owner.

Include the worker's detached shutdown memory flush in the reclaim tests.
Separately, the executor's post-run memory apply and the reaper's standalone
memory sync have their own lifetimes. Cancellation adds no new deadline to
either operation.

## Limits

Children that start a new session escape the original process group.
The sandbox remains one trust domain. A tenant can interfere with the
label or deadline records. A disconnected backend may outlast the cleanup
budget. The caller still receives its cancellation error with `TimedOut`
false. A command's own watchdog continues to enforce `ExecRequest.Timeout`.
