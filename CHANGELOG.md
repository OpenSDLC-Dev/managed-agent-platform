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

## [0.8.0] - 2026-12-12

### Changed

- Contributor sessions now load a short root guide. CI checks migration history, plan metadata, domain imports and source references in maintained guides. The architecture guide links to the implementation and its contract tests.

- Contributors can check and sync Claude Code, Codex and Antigravity with the [Python 3.11+ harness](./.harness/README.md). Its commit and completion hooks check evidence for the staged tree and final delivery. Each verified commit carries the matching proof trailer.

### Removed

- **Go harness launchers** — Run `python3 .harness doctor` for project checks. Project hooks use the Python launcher, and the independent review workflow is available as the `review` skill in Claude Code, Codex and Antigravity.

### Fixed

- The deploy notifier retries when GitHub omits job steps. A parked run now closes a notifier wiring alert and leaves deploy failures open until a deployment succeeds (#1118).

- Model turns and executor tasks can finish after a lease renewal commits but its response times out. A reclaimed task stays with its new holder (#400).

- **Messages stream recovery** — The Anthropic provider can retry once when an endpoint opens a stream with an internal or overload error. The retry uses the same turn deadline and honors the endpoint's retry delay. A stream that has started a content block still reports the failure to the caller (#1119).

### Security

- The outbound address floor now blocks the Alibaba Cloud, Volcengine, and AWS IPv6 instance metadata endpoints. Gated sessions receive HTTP 403 for these destinations, including with unrestricted networking or an explicit allowed host.

- The egress gate now applies the platform address floor to every destination in an environment’s `allowed_hosts`. Requests to loopback and link-local addresses receive HTTP 403, including when an allowed name resolves to one of those addresses.

- **Console dream access requires a workspace developer or admin.** The Console proxy now returns HTTP 403 for the `limited_developer` role across the dreams family, preventing that role from listing workspace dream inputs or starting a session that writes to a memory store (#1123).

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

[Unreleased]: https://github.com/OpenSDLC-Dev/managed-agent-platform/compare/v0.8.0...HEAD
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
