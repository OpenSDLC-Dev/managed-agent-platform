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

## [0.7.5] - 2026-12-04

### Added

- **Chat Completions on Anthropic Messages endpoints** — OpenAI clients can use a gateway chat alias backed by a Messages-only credential, including for streaming, function calls and usage reporting. A credential that supports both protocols still uses its native OpenAI endpoint. ([#905](https://github.com/OpenSDLC-Dev/managed-agent-platform/issues/905))

### Fixed

- **Terminal model failures** — A failed primary model request with no pending input now emits `unknown_error` with terminal retry status and ends the session. Its cloud sandbox is reaped, and archiving the ended session preserves its null archive timestamp (#577).

- **Idle session outputs during rolling upgrades** — A cloud session that goes idle once keeps its pending output collection until an upgraded executor can publish its files. Operators can upgrade the brain first. After migration 0078, retain an upgraded executor during rollbacks so pending snapshots and any grading cycles waiting on them can finish. [#587](https://github.com/OpenSDLC-Dev/managed-agent-platform/issues/587)

- **Web fetch results** — Successful `web_fetch` calls return a document with the reader's page text and available title. Clients can render the document from session events, and models reached through OpenAI Chat Completions or Gemini receive its text on the next turn. [#547](https://github.com/OpenSDLC-Dev/managed-agent-platform/issues/547)

### Security

- **Console session directory and agents overview deny `limited_developer`.** Browser sessions carrying the `limited_developer` workspace role are now refused with HTTP 403 on `GET /api/console/organizations/{org}/workspaces/{workspace}/sessions`, `/session_creators`, and `/agents/overview`, matching the Console proxy's `/v1/sessions` deny list. Workspace `developer` and `admin` browser sessions retain access.

- **Docker sandbox file writes respect the sandbox user.** Single-file, streaming and batch writes run with the configured user’s permissions. A refused write leaves protected directories untouched. On non-root images, written files belong to the sandbox user, existing executable bits survive rewrites, and files can be written directly in sticky `/tmp`. Docker sandbox images need `tee` and `wc` for single writes and `tar` for batches. (#863, #209)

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

[Unreleased]: https://github.com/OpenSDLC-Dev/managed-agent-platform/compare/v0.7.5...HEAD
[0.7.5]: https://github.com/OpenSDLC-Dev/managed-agent-platform/compare/v0.7.0...v0.7.5
[0.7.0]: https://github.com/OpenSDLC-Dev/managed-agent-platform/compare/v0.6.0...v0.7.0
[0.6.0]: https://github.com/OpenSDLC-Dev/managed-agent-platform/compare/v0.5.1...v0.6.0
[0.5.1]: https://github.com/OpenSDLC-Dev/managed-agent-platform/compare/v0.5.0...v0.5.1
[0.5.0]: https://github.com/OpenSDLC-Dev/managed-agent-platform/compare/v0.4.0...v0.5.0
[0.4.0]: https://github.com/OpenSDLC-Dev/managed-agent-platform/compare/v0.3.0...v0.4.0
[0.3.0]: https://github.com/OpenSDLC-Dev/managed-agent-platform/compare/v0.2.0...v0.3.0
[0.2.0]: https://github.com/OpenSDLC-Dev/managed-agent-platform/compare/v0.1.0...v0.2.0
[0.1.0]: https://github.com/OpenSDLC-Dev/managed-agent-platform/releases/tag/v0.1.0
