# Changelog

All notable changes to this project are documented here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/); released sections
group entries newest-first by the PR that landed them.

A change and its changelog entry land in the **same PR** — the entry as a
fragment in [changelog.d/](./changelog.d/), its body the final entry verbatim.
A release PR assembles the fragments into a dated section here (`make
changelog`; see [docs/RELEASING.md](./docs/RELEASING.md)); post-release, the
section moves to [docs/changelog/](./docs/changelog/) behind the index stub
below (`make changelog-archive`, relative links re-based, byte-reversibly);
no other PR edits this file. The fragment is the **one place a change's
narrative is written**: [docs/HISTORY.md](./docs/HISTORY.md) holds only what
a changelog structurally cannot (acceptance-run and review-hardening records,
decisions evaluated and rejected, archived plans' progress summaries), never
a second copy of an entry here.

## [Unreleased]

Unreleased changes accumulate as one fragment file per PR in
[changelog.d/](./changelog.d/) and are assembled into a dated section here
by `make changelog` at release time (see [docs/RELEASING.md](./docs/RELEASING.md)).

## [0.10.0] - 2027-01-02

### Changed

- The BYOC worker now uses the platform HTTP client. It retries transient resource reads and leaves uncertain tool result submissions to control-plane recovery. Brain uses the Anthropic Go SDK v2 for Messages and keeps the existing API version, gateway authentication, tracing and route overrides. No configuration changes are required.

### Fixed

- MCP OAuth credential verification now blocks private destinations by default for both token refresh and MCP initialization. Operators can allow specific VPC networks with `MCP_OAUTH_VALIDATE_PRIVATE_CIDRS`. Cluster and platform service exclusions take precedence. Private responses expose only the HTTP status.

## [0.9.0] - 2026-12-28

Added · Changed · Fixed · Security — the full section lives in [docs/changelog/0.9.0.md](./docs/changelog/0.9.0.md).

## [0.8.0] - 2026-12-12

Changed · Removed · Fixed · Security — the full section lives in [docs/changelog/0.8.0.md](./docs/changelog/0.8.0.md).

## [0.7.5] - 2026-12-04

Added · Fixed · Security — the full section lives in [docs/changelog/0.7.5.md](./docs/changelog/0.7.5.md).

## [0.7.0] - 2026-12-02

Added · Changed · Fixed · Security — the full section lives in [docs/changelog/0.7.0.md](./docs/changelog/0.7.0.md).

## [0.6.0] - 2026-11-18

Added · Changed · Removed · Fixed · Security — the full section lives in [docs/changelog/0.6.0.md](./docs/changelog/0.6.0.md).

## [0.5.1] - 2026-10-04

Fixed — the full section lives in [docs/changelog/0.5.1.md](./docs/changelog/0.5.1.md).

## [0.5.0] - 2026-10-04

Added · Changed · Fixed · Security — the full section lives in [docs/changelog/0.5.0.md](./docs/changelog/0.5.0.md).

## [0.4.0] - 2026-09-17

Added · Changed · Fixed · Security — the full section lives in [docs/changelog/0.4.0.md](./docs/changelog/0.4.0.md).

## [0.3.0] - 2026-08-16

Added · Changed · Fixed · Security — the full section lives in [docs/changelog/0.3.0.md](./docs/changelog/0.3.0.md).

## [0.2.0] - 2026-08-07

Added · Changed · Fixed · Security — the full section lives in [docs/changelog/0.2.0.md](./docs/changelog/0.2.0.md).

## [0.1.0] - 2026-07-17

Added · Changed · Fixed — the full section lives in [docs/changelog/0.1.0.md](./docs/changelog/0.1.0.md).

[Unreleased]: https://github.com/OpenSDLC-Dev/managed-agent-platform/compare/v0.10.0...HEAD
[0.10.0]: https://github.com/OpenSDLC-Dev/managed-agent-platform/compare/v0.9.0...v0.10.0
[0.9.0]: https://github.com/OpenSDLC-Dev/managed-agent-platform/compare/v0.8.0...v0.9.0
[0.8.0]: https://github.com/OpenSDLC-Dev/managed-agent-platform/compare/v0.7.5...v0.8.0
[0.7.5]: https://github.com/OpenSDLC-Dev/managed-agent-platform/compare/v0.7.0...v0.7.5
[0.7.0]: https://github.com/OpenSDLC-Dev/managed-agent-platform/compare/v0.6.0...v0.7.0
[0.6.0]: https://github.com/OpenSDLC-Dev/managed-agent-platform/compare/v0.5.1...v0.6.0
[0.5.1]: https://github.com/OpenSDLC-Dev/managed-agent-platform/compare/v0.5.0...v0.5.1
[0.5.0]: https://github.com/OpenSDLC-Dev/managed-agent-platform/compare/v0.4.0...v0.5.0
[0.4.0]: https://github.com/OpenSDLC-Dev/managed-agent-platform/compare/v0.3.0...v0.4.0
[0.3.0]: https://github.com/OpenSDLC-Dev/managed-agent-platform/compare/v0.2.0...v0.3.0
[0.2.0]: https://github.com/OpenSDLC-Dev/managed-agent-platform/compare/v0.1.0...v0.2.0
[0.1.0]: https://github.com/OpenSDLC-Dev/managed-agent-platform/releases/tag/v0.1.0
