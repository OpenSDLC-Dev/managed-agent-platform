---
status: archived
---

# Docker sandbox file ownership

The maintainer chose sandbox-user exec for Docker file delivery. The prerequisite for writable mounts under a read-only root shipped in #864. [Decision for #863 and #209](https://github.com/OpenSDLC-Dev/managed-agent-platform/issues/863#issuecomment-5970037433)

1. Measure buffered, streamed and batched delivery on the existing archive path. Add a shared non-root contract covering ownership, executable rewrites and writes directly into sticky `/tmp`.
2. Send file contents through an exec running with the configured sandbox identity, including the existing gated identity check. Use the sandbox user's permissions throughout staging, rename and cleanup. Keep byte-count validation, per-file atomic replacement, classified path errors, bounded output and transport cancellation.
3. Verify both backend contracts, repeat the throughput measurement and run the platform rehearsal. A refused write must leave the protected directory untouched. A successful write must be owned by the sandbox user and preserve the existing target's permission bits.
