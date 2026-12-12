---
status: archived
issue: "#626"
---

# Confirming cloud memory writes

Before the next tool can replace a file or lose the sandbox, confirm each
memory write or edit. Check a shell's writable mounts even on failure.
Confirm the physical destination and digest against the locked store.
A shell can change any writable mount. Require every local tree to agree
with the store, including deletions.

Commit the versions and result with the lease check. If confirmation
fails, answer that call once with a tool error and keep earlier answers.
Keep the claim while applying the resulting changes to the prepared
sandbox. The transaction records affected paths and accepted digests until
the sandbox acknowledges its new baseline. After a partial pull or takeover,
follow later changes to those paths. Retry a failed sync once. On repeated failure
answer the remaining calls as unexecuted. A later sync can still recover
unconfirmed bytes.

Closing an in-place dream releases its target (#631). Check ownership
after sandbox reads while holding the session lock, including during
reaping. A missing session or a closed dream cannot advance that store.
The BYOC worker continues to use its own sync protocol.

A lost lease can leave no result to recover (#396). Record a possible
effect under the live claim before dispatch. On takeover, close the
unanswered call and pause its thread until the user addresses it. A
crash just before dispatch may therefore require a manual check.
