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

## [0.7.0] - 2026-12-02

### Added

- Sessions settle served model tokens, server searches and shared runtime at configured rates. Reaching the session budget pauses new inference. Raising or clearing it resumes saved work, and deployment templates apply a cap to future sessions.

- **Reported session and thread costs** — Sessions expose stored list cost in its recorded currency and the shared session cap on workspace-scoped list and detail reads. Threads expose their own reported cost. Sessions without a cap report a null budget. [Plan 79](./docs/plan/79_session-cost-budget.md) specifies the self-hosted pricing and execution contract for #432.

- **Sessions directory** — Workspace members with session access can filter by creator before paging. The Console can read the creator and any reported session list cost together with each row.

- Create, rename and archive workspaces, assign member and service-account grants, and preserve historical usage when a workspace is retired. (#56)

- Browser tabs and CLI grants select a workspace. The model gateway attributes key, Playground and delegated inference to that workspace and restricts request details and billing summaries to their authorized scope. (#56)

- Bind resource reads, file downloads, session snapshots, worker credentials and scheduled execution to their owning workspace. (#56)

- **Default workspace grants and credential binding** — Existing members and service accounts retain their effective access on upgrade. Administrators can assign Default roles independently of organization roles, and owned keys and CLI grants keep their original owners and public workspace ID. Stop the old application processes before upgrading. See the [upgrade procedure](./docs/ARCHITECTURE.md#default-workspace-upgrade) (#56).

- **Agents workspace overview** — A native developer or administrator can read 30 UTC days of session counts, error rates, median active times and sorted agent activity, including archived agents. The private report supports agent-level drill-down, compares the previous 30 days and excludes internal agents.

- **Configurable model, thinking mode, and reasoning effort in `tools/revieweval`** — Added `-model`, `-thinking` (`adaptive` | `enabled` | `disabled`), `-effort` (`low` | `medium` | `high` | `xhigh` | `max`), `-max-tokens`, and `-timeout` CLI flags (with matching `REVIEWEVAL_*` env / `.env` keys) to [tools/revieweval](./tools/revieweval/eval.go), automatically scaling default completion token budgets (`65536`) and HTTP timeouts (`5m`) when thinking is active and surfacing actionable `max_tokens` truncation errors.

- **Model gateway deployment pricing** — Admins can record a three-letter currency code and a short note about when the four fixed token rates apply. The deployment list and detail return both fields. Existing rates keep an unspecified currency until an admin sets it. Use one currency for deployments whose costs will be totaled together.

- **Reviewer meta-evaluation framework (`tools/revieweval`), rule pruning policy, and Plan 75 archival** — added [tools/revieweval/](./tools/revieweval/) with a 10-case historical dataset (6 incident/revert PRs and 4 clean control PRs split into `tuning` and `eval`), stage-by-stage recall/false-positive/severity scoring (`raw` → `post_verify` → `final`), offline validation (`make revieweval-dry-run`), and config-driven OpenAI/Anthropic live benchmarking; added a quarterly/release-cadence pruning policy to [REVIEW.md](./REVIEW.md) and archived [plan 75](./docs/plan/75_verification-hardening.md) ([plan 75](./docs/plan/75_verification-hardening.md) slice 8).

- **Verification stamping and commit gate hook (`off`/`observe`/`enforce`)** — added [harness/hooks/verify-stamp.sh](./harness/hooks/verify-stamp.sh) (invoked automatically by `make test-fast`, `make test-race`, and `make verify`) and [harness/hooks/verify-commit-gate.sh](./harness/hooks/verify-commit-gate.sh) wired into [.claude/settings.json](./.claude/settings.json) in `observe` mode by default, supporting staging-invariant worktree fingerprints, `Verified-By:` commit trailers, and a two-block escape valve in `enforce` mode, tested by `make verify-commit-gate-test` in CI ([plan 75](./docs/plan/75_verification-hardening.md) slice 7).

- **Full-topology offline E2E and SDK wire-differential acceptance suites** — added [acceptance/topology_e2e_test.go](./acceptance/topology_e2e_test.go) exercising `controlplane`, `brain` (delegated inference claims), `modelgateway` (credential decryption and usage ledger attribution), real Docker sandboxes paired with the real `gate` egress container, and the BYOC `worker` HTTP pull loop against a scripted Anthropic SSE upstream, plus [acceptance/wire_differential_test.go](./acceptance/wire_differential_test.go) validating required SDK fields, zero undocumented extra fields against [docs/DIVERGENCES.md](./docs/DIVERGENCES.md), pagination, and error envelopes across Agents, Environments, Sessions, Vaults/Credentials, Files, Skills, and Memory Stores ([plan 75](./docs/plan/75_verification-hardening.md) slice 6).

- **`REVIEW.md` diff-triggered reliability checklist and base-branch review isolation** — added root `REVIEW.md` with 16 incident-backed diff-triggered reliability checks (`R01`–`R16`) and `Important`/`Nit`/`Pre-existing` severity tagging, added `make review-checklist-test` (`.github/scripts/review_checklist_test.py`) with `--diff origin/main` matching, updated `.claude/agents/verifier.md` and `.claude/skills/run-reviews/SKILL.md` to read `REVIEW.md` from `origin/main` and pass prior review context across rounds, added a CI gate-modification audit summary step, and updated required branch protection checks in `CLAUDE.md`/`AGENTS.md` to include `race` ([plan 75](docs/plan/75_verification-hardening.md)).

- **Race detector CI job, `events.Broker` Ready/wakeAll race fix, and test-hygiene ratchet** — added `make test-race` and a dedicated CI `race` job covering high-concurrency core packages, fixed an ordering race in `internal/events.Broker` where `Ready()` could return before `wakeAll()` delivered the initial heal-wake, widened a 2s CI-load deadline in `internal/gate/limiter_test.go`, and added `make test-hygiene-test` to baseline existing `time.Sleep` and `t.Skip` calls in `*_test.go` and block unannotated additions ([plan 75](docs/plan/75_verification-hardening.md)).

- **Property tests, `Fuzz*` targets, and weekly fuzz workflow** — added zero-dependency property tests and Go `Fuzz*` targets covering `internal/modelgateway/convert` (tool-name shortening and answer/stream parsers), `internal/sandbox/shell` (POSIX single-quote round-trips), `internal/egress` (host validation, canonicalization idempotency, and binding digest order/dedup invariance), `internal/domain` (ID validation and event JSON round-trips), and `internal/api` (pagination cursor round-trips and foreign-list rejection), along with `make fuzz` and a weekly `.github/workflows/fuzz.yml` schedule ([plan 75](docs/plan/75_verification-hardening.md)).

- **Local `verify` skill, three-round repair escalation cap, and branch protection alignment** — added `.claude/skills/verify/SKILL.md` to codify repeatable local end-to-end smoke checks (SDK rehearsal, isolated Compose stack, and `ant` CLI probes) linked from the verifier's behavior rung, documented a three-round cap on autonomous repair loops before escalating to a human in `CLAUDE.md` and `AGENTS.md`, and aligned `main` branch protection required checks with all six CI jobs (`ci`, `coverage`, `helm`, `terraform`, `compose`, `native-console`) ([plan 75](docs/plan/75_verification-hardening.md)).

- **Audit archived API keys** — Administrators can list and retrieve key metadata through the public Admin API with an `org:admin` CLI OAuth grant. Console deletion revokes the credential and leaves its ID available for audit. Upgrades remove retired system `bootstrap` keys from the default tenant. Same-name keys with a recorded issuer or owner survive, along with historical usage and initiator IDs. See the [audit procedure](./docs/self-hosted-security.md#audit-archived-api-keys).

- **Platform version in the Console** — The signed-in session reports the running control plane build. Releases show `vX.Y.Z`. Development builds show their stable release baseline and eight-character Git revision, such as `v0.6.0-dev-41a8318b`. An unstamped build reports `unknown`. The account menu follows upgrades and shows the same version as startup logs and `worker --version` (#1068).

- **Console Playground** — Administrators can grant a member with the `user` role access to run prompts against configured chat models. The Playground uses the browser session and the model gateway's existing limits and usage attribution. Unmatched sign-ins start without permission to run prompts (#995).

- **Browser sign-in for the CLI** — `ant auth login` can authorize a local profile through the platform's Console. CLI profiles can call management and Anthropic inference APIs within the scopes granted by the signed-in user. The control plane rotates refresh tokens and revokes a grant on replay or principal removal (#993).

### Changed

- New sessions and deployment budgets use Chinese yuan. List costs use the serving Model Gateway deployment’s CNY prices, with budgets enforced in whole fen. Existing USD records retain their denomination. [Upgrade instructions](./docs/plan/79_session-cost-budget.md#upgrade-from-usd)

- **Workspace design** — [Plan 42](./docs/plan/42_multi-tenant-activation.md) specifies per-workspace roles, the Default upgrade and isolation checks for the control plane and model gateway. [#56](https://github.com/OpenSDLC-Dev/managed-agent-platform/issues/56) tracks implementation.

- **Shared coding-agent instructions** (#1088) — Claude Code, Codex and Antigravity CLI load the platform's contributor guide, skills and independent review roles from the same maintained sources. A new-session check reports configuration drift in the current worktree. Reviewers inherit the development model and record their effective settings. The three clients share the existing commit verification policy.

- **Faster Postgres test cloning, dead-owner fixture reaping, and `make test-fast`** — `internal/pgtest.NewPool` now migrates a single read-only template database per test binary and clones it per test via `CREATE DATABASE ... TEMPLATE`, cutting per-test schema migration overhead while keeping `FreshDB` empty for migration tests; `internal/dockertest` records Linux kernel process identity (`boot_id`, PID namespace, PID, start ticks) to reap dead-owner fixture containers immediately without touching live parallel runs, and `make test-fast` runs container-free packages for rapid local feedback (#499, [plan 75](docs/plan/75_verification-hardening.md)).

- **Identity startup diagnostics** — The control plane relies on the identity verifier to log its configuration at startup. The missing `jwks_uri` diagnostic uses the same URL redaction as the other discovery diagnostics (#376).

- **Issue triage** — Issue reports now use GitHub's Bug, Feature and Task types. Two labels show priority and difficulty. Deployment and evaluation alerts follow the same rules (#1069).

### Fixed

- **Per-call silence bound inside the Docker and Kubernetes sandbox transports** (#395). Both sandbox transports now bound individual calls by byte-level silence (`sandbox.StallGuard`, default `5m`, configurable via `SANDBOX_STALL_TIMEOUT` in `cmd/executor` and `cmd/worker`) and surface stalls as `sandbox.ErrStalled` rather than blocking until the 30m work-item stall budget expires. On Docker, every Engine API call tracks upload and download progress and closes stalled request pipes on cancellation; on Kubernetes, the SPDY transport enforces a raw `net.Conn` deadline and context cancellation across the HTTP 101 upgrade (`newConnectionAndStream`) and measures progress on SPDY data streams so 5s keepalive pings cannot mask a wedged stream. Timed `Exec` calls still guard handshakes and control RPCs while disarming the stream timer once running so silent commands up to `ExecRequest.Timeout` are not cut short.

- **Dream prompts now keep retired memories separate from their replacements** — an in-place dream could retitle a memory whose subject ended, write the replacement fact into that file, and still list the file under `## To remove`, so the caller's removal would delete the new fact. Merge rule 1 now asks not to reuse or retitle a memory being removed or retired, in-place merge rule 4 states that a retired file holds only its one-line tombstone and no live or replacement facts, and the ended-subject rule (rule 4 in `create_new`, rule 5 in `update_existing`) asks to write any replacement into a separate memory before removing or retiring the ended file. Stage 3 repeats that separation, and an in-place dream's stage 4 audit asks to verify every file listed under `## To remove` holds only its one-line tombstone and that every replacement or surviving fact appears in a kept memory; the model writes those files and nothing validates them. (#1084)

- **Release notes and changelog archives** — Both commands preserve code examples and rewrite relative Markdown links with the same rules. Release notes keep whole groups within the byte cap. The archive command refuses fences that hide a release section, and CI checks the shipped archive stubs and relative links (#424).

- **Page tokens stay with their list** — A page token from another list now returns HTTP 400, with the recorded message where available. Event tokens also belong to the originating thread. Vault credentials, agent and skill versions, and memories and their versions can still reuse a position across parents while returning rows from the requested parent. Restart pagination at the first page if you have an older token (#1004).

- **Deliverables after archiving a cloud session** — When archiving ends the last rescheduling child and the session folds to idle outside an active outcome, the executor collects deliverables from the existing sandbox for the Files API before the sandbox is reaped (#586).

- **Deliverables after a cloud session interrupt** — A session-wide `user.interrupt` that leaves the cloud session newly idle outside an active outcome now collects deliverables for the session-scoped Files API. Interrupted grading cycles continue to discard unfinished harvests (#586).

- **Shared temporary path checks for sandbox writes** — Docker and Kubernetes generate and validate single-file temporary paths with the same rule as the file tools. Both backends refuse an overlong temporary path before creating directories, reading a stream, or transferring file data (#862).

- **Docker writes to long paths with single quotes** — The `write` and `edit` tools accept paths within Linux's limits even when quoting those paths would previously exceed Docker's command length limit (#862).

- **Changelog fragment link validation** — Fragment loading checks that relative links can be rewritten for release notes. CI reports unsupported targets with the fragment name before the PR merges (#424).

### Security

- **Restrict self-hosted worker credentials to `user.tool_result` on session event sends (#1100)** — `POST /v1/sessions/{id}/events` now refuses `user.tool_confirmation`, `user.message`, `user.interrupt`, `user.define_outcome`, `user.custom_tool_result`, and `system.message` with `403 permission_error` when authenticated with a `self_hosted` environment key (`sk-map-env01-…`) or per-item work token (`wtk_…`). Worker credentials remain scoped to `user.tool_result` on `self_hosted` sessions, preventing a compromised worker credential from clearing `always_ask` tool gates (including platform-executed MCP calls) or driving session turns.

- **Unrestricted cloud sandboxes now provision the per-session egress gate and Helm enables it by default** — `internal/executor` now requests a per-session egress gate for every cloud session (including `networking.type: unrestricted` sessions without attached vaults) whenever `EXECUTOR_GATE_IMAGE` and `CONTROLPLANE_URL` are configured, routing outbound traffic through the gate's owner-match firewall and `dialguard.IPAllowed` address floor (blocking cloud metadata / link-local, loopback, unspecified, multicast, and embedded IPv6 transition targets). Existing sandboxes whose gate shape changes on upgrade are no longer deleted directly by `Provision`: the executor checkpoints and restores their workspace, deliverables, and shell state (failing closed intact if no object store is configured or capture fails). The Helm chart (`deploy/helm/managed-agent-platform/values.yaml`) now defaults `executor.gateImage` to the published gate image matching the chart’s app version, which requires Kubernetes 1.29+ (native sidecars) and a namespace permitting `CAP_NET_ADMIN`; set `executor.gateImage=""` to opt out where a cluster or namespace does not meet those prerequisites. RFC 1918 destinations remain reachable under `unrestricted` networking by design and still require a Kubernetes `NetworkPolicy` or `networking.type: limited`.

- **Gated sandboxes check the image user before running commands.** Docker and Kubernetes refuse provisioning when an image's numeric or named user resolves to the egress gate's reserved UID. An explicit safe sandbox UID can still use that image. Executors configured for a gate require a matching gate image and refuse to adopt gated sandboxes created without the identity check (#196).

- **Issue-triage Bash access now enforces read-only inspection through a structured command wrapper** ([#1052](https://github.com/OpenSDLC-Dev/managed-agent-platform/issues/1052)) — Added `.claude/hooks/issue-triage-read.sh`, a structured read-only CLI covering `issue-view`, `issue-list`, `pr-view`, `git-log`, and `git-show` with a narrow per-subcommand argument allowlist and direct `exec` (disabling `git` external diff/textconv hooks, `fsmonitor`, and pagers). Tightened `.claude/hooks/issue-triage-bash-guard.sh` to reject all shell metacharacters, quotes, backslashes, globs, and expansions and permit only validated invocations of `.claude/hooks/issue-triage-read.sh`, updated `.claude/agents/issue-triage.md`, and added `make issue-triage-guard-test` in CI.

- **Password login throttling now separates unrelated clients behind `app-edge`** ([#1052](https://github.com/OpenSDLC-Dev/managed-agent-platform/issues/1052)) — `app-edge` (`native.caddy`) now overwrites caller-supplied `X-Platform-Client-IP` and `X-Platform-Edge-Token` headers with Caddy's observed transport client address (`{http.request.remote.host}`) and configured `APP_EDGE_CLIENT_IP_TOKEN`. In development password mode, `internal/login.Manager.Throttle` keys the per-client quota on `X-Platform-Client-IP` only when a single constant-time-verified `X-Platform-Edge-Token` matches `APP_EDGE_CLIENT_IP_TOKEN`, failing closed on malformed or repeated edge IP headers while ignoring generic forwarding headers (`X-Forwarded-For`, `Forwarded`, `X-Real-IP`) and preserving direct-request transport-peer throttling.

- **Egress gate now applies live policy updates at outbound admission and severs withdrawn active work** ([#1052](https://github.com/OpenSDLC-Dev/managed-agent-platform/issues/1052); [plan 70](docs/plan/70_security-hardening-vault-egress.md) slice 3) — `gate.Gate.Update` now replaces networking policy and credentials in place on one long-lived gate instead of leaving in-flight handlers on superseded gate instances. Plain-HTTP requests buffer raw bodies before loading the current policy/credential snapshot for substitution and outbound admission, and both plain-HTTP and CONNECT dials re-check the current policy immediately before opening sockets. On policy or credential withdrawal (including `401` session revocation), `Update` drops idle pooled connections, immediately closes active CONNECT tunnels whose destination or address floor is no longer permitted, and cancels active plain-HTTP requests whose destination, address floor, or substituted credentials were withdrawn, while leaving unaffected tunnels and requests running.

- **Egress gate now enforces concurrent work, aggregate body-buffering, and container resource limits** ([#1052](https://github.com/OpenSDLC-Dev/managed-agent-platform/issues/1052); [plan 70](docs/plan/70_security-hardening-vault-egress.md) slice 2) — `internal/gate` now bounds concurrent plain-HTTP requests (default 64), concurrent CONNECT tunnels (default 64), aggregate plain-HTTP body buffering (default 32 MiB, reserved incrementally during reads and placeholder substitution), body read stalls (default 30 s), and outbound upload stalls (default 60 s) through a `Limiter` shared across `gaterun.SwappableHandler` policy swaps, while `cmd/gate` sets `http.Server.MaxHeaderBytes` to 64 KiB. Over-budget traffic returns `503` (or `408` on a stalled inbound upload) without blocking ordinary requests, and outbound request body buffers and reservations are released when `http.Transport` closes the upload body. Both the Docker and Kubernetes sandbox providers now apply independent default resource limits to the gate container (256 MiB memory and 500m CPU on both, plus 128 PIDs on Docker) even when sandbox memory limits are disabled.

- **Vault `environment_variable` credentials now bind stored secrets to their approved destinations** ([#1052](https://github.com/OpenSDLC-Dev/managed-agent-platform/issues/1052); [plan 70](docs/plan/70_security-hardening-vault-egress.md) slice 1) — Updating an `environment_variable` credential to expand its `auth.networking` policy (`limited` to `unrestricted`, or adding hosts not covered by the stored `allowed_hosts`) now requires supplying `secret_value` for all roles, returning `400 invalid_request_error` when omitted. Preserving or narrowing destinations, changing `injection_location`, and metadata-only or `display_name`-only updates continue to work without resending the secret. Each create and auth update seals a canonical destination digest (`approved_networking_sha256`) inside the encrypted secret map; `vaultresolve.Credentials` fails closed if the stored `auth.networking` column diverges from that digest, while pre-existing credentials lacking the digest remain readable until their next auth update.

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

[Unreleased]: https://github.com/OpenSDLC-Dev/managed-agent-platform/compare/v0.7.0...HEAD
[0.7.0]: https://github.com/OpenSDLC-Dev/managed-agent-platform/compare/v0.6.0...v0.7.0
[0.6.0]: https://github.com/OpenSDLC-Dev/managed-agent-platform/compare/v0.5.1...v0.6.0
[0.5.1]: https://github.com/OpenSDLC-Dev/managed-agent-platform/compare/v0.5.0...v0.5.1
[0.5.0]: https://github.com/OpenSDLC-Dev/managed-agent-platform/compare/v0.4.0...v0.5.0
[0.4.0]: https://github.com/OpenSDLC-Dev/managed-agent-platform/compare/v0.3.0...v0.4.0
[0.3.0]: https://github.com/OpenSDLC-Dev/managed-agent-platform/compare/v0.2.0...v0.3.0
[0.2.0]: https://github.com/OpenSDLC-Dev/managed-agent-platform/compare/v0.1.0...v0.2.0
[0.1.0]: https://github.com/OpenSDLC-Dev/managed-agent-platform/releases/tag/v0.1.0
