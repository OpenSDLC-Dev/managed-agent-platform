# STATE.md — Active work

The native Console workspace overview uses the [private report contract](./docs/DIVERGENCES.md#private-agents-workspace-report). Consumer acceptance runs in `managed-agent-console`.

Preparing [v0.10.0](./CHANGELOG.md#0100---2027-01-02) for release.

## Tasks

The [Messages stream regression](./internal/provider/anthropic/stream_retry_test.go) replays the upstream error from #1119.

#1115 still needs a reference recording for the [local add and delete checks after termination](./acceptance/terminal_failure_test.go).

After the release PR merges, tag the approved commit and archive the v0.10.0 changelog after publication.
