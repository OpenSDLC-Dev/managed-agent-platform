---
status: archived
issue: "#577"
---

# Terminate a session after a failed model request

Replay the September 3 context-overflow recording through the public API. A
primary model request that fails with no newer input must close its span and
emit `session.error` (`unknown_error`, `terminal`). Follow the newer October
18 tail with the primary thread termination and a bare session termination. Commit the status and the work item's completion
together. Preserve the retry for input already accepted during the request,
the coordinator notification for a failed child, and local validation errors.

Verify the recorded input, zero model usage, a single upstream attempt, an
unarchived terminal row, and sandbox teardown through the executor's terminal
tier. A public archive of that session must return the same resource. Keep
the unrecorded resource-mutation behavior tracked in #1115.
