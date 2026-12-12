---
status: archived
issue: "#626"
---

# Confirming cloud memory writes

A later tool can replace the file or lose the sandbox. End a pass at a
successful memory write, edit or shell command with writable mounts.
Confirm the file's digest against the locked store. For a shell, any
writable mount can have changed. Require all of them to reconcile.

Commit the versions and result with the lease check. If confirmation
fails, answer that call once with a tool error and keep earlier answers.
The next pass runs the remaining calls. An error leaves open the possibility
that a later sync recovers the bytes.

Closing an in-place dream releases its target (#631). Check ownership
after sandbox reads while holding the session lock, including during
reaping. A missing session or a closed dream cannot advance that store.
The BYOC worker continues to use its own sync protocol.
