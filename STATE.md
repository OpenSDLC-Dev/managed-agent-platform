# STATE.md — Active work

The native Console workspace overview uses the [private report contract](./docs/DIVERGENCES.md#private-agents-workspace-report). Consumer acceptance runs in `managed-agent-console`.

Preparing [v0.8.0](./CHANGELOG.md#080---2026-12-12) for release.

## Tasks

The [Messages stream regression](./internal/provider/anthropic/stream_retry_test.go) replays the upstream error from #1119.

#1115 tracks add/delete resource probes on an unarchived terminal session.

After the release PR merges, tag its squash commit and archive the v0.8.0 changelog after publication.
