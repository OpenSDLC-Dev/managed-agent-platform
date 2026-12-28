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

## [0.9.0] - 2026-12-28

### Added

- Cloud sessions can reuse [administrator-provided package images](docs/self-hosted-security.md#prebuilt-package-images)
  on Docker and Kubernetes, including packages installed under npm registry aliases.
  Missing images fall back to ordinary installation (#595).

- Count input tokens for stateless Responses requests at
  `POST /v1/responses/input_tokens` and `POST /openai/v1/responses/input_tokens`.
  The selected upstream must support native Messages token counting.

- Exchange workload identity assertions for short-lived service account tokens.
  Organization administrators can configure separate rules for inference,
  workspace development, read-only audit access and issuing Worker keys for
  specific self-hosted environments. See [the setup guide](docs/self-hosted-security.md#workload-identity-for-service-accounts).

- Workspace admins can register HTTPS endpoints through the private
  Console API to receive signed notifications when each outcome evaluation
  ends, including revision and interruption (#261).

- Administrators can [switch Cloud sandbox backends](https://github.com/OpenSDLC-Dev/managed-agent-platform/blob/main/docs/ARCHITECTURE.md#switching-the-cloud-sandbox-backend)
  after stopping all executors. The target must be empty of Platform sandboxes.
  Switching revokes old Cloud Gate tokens and keeps checkpoints and downloads.
  Allow one additional PostgreSQL connection per executor for the switch lock. (#28)

- Organization admins can set a monthly gateway spending limit in yuan.
  The gateway checks settled model charges across workspaces before each
  call. Each upstream attempt keeps the price at dispatch (#994).

- Signed-in Console clients can request role-based permissions with
  `GET /api/auth/session?include=account_permissions`. Workspace permissions
  are included once a workspace is selected (#403).

- Agents can restrict web tools by domain, limit fetched content and
  provide a search location. Search forwards only a supported country.
  Public usage reports zero fetch requests (#481).

- Management requests share limits across workspaces in an organization.
  Each minute allows 300 resource creates, 1,200 other requests and 30,000
  memory store requests. Respect `Retry-After` on HTTP 429. Throttled
  deployment runs fail without pausing the schedule.

### Changed

- Cloud KMS credentials can exceed the raw KMS input limit (#242). All new
  writes use envelope encryption. Existing `gcpkms:v1:` data remains readable.
  Drain and upgrade all control planes, executors and model gateways before
  resuming writes. Older versions cannot read `gcpkms:v2:` records.

- Cloud executor replicas check that they share one Docker daemon or one
  Kubernetes sandbox namespace before taking work. Stop older executors
  before upgrading (#28).

- Use a workspace developer credential or the Console to read a work item
  or patch its metadata. Environment keys receive 403 for those requests.
  Both can read queue statistics. Only workers can list, poll or execute work.
  When crossing versions without a shared stop check, pause dispatch and
  drain active leases. Stop all built-in workers before replacing the API
  replicas. Start workers that match the target API, then resume dispatch.
  Follow the same order on rollback.

- The built-in worker can now confirm a graceful stop after a tool-start
  conflict without reading the full work item. Pause dispatch and drain
  active leases. Upgrade all API replicas, then the built-in workers, before
  restricting access to individual work items. For rollback, keep dispatch
  paused and stop or downgrade every new worker before rolling back any API
  replica. Workers using the standard protocol need no change.

- Helm binds an external database to the first release that successfully
  migrates it. Upgrade the intended owner first. To share one database,
  set the same `externalDatabase.sharedId` on the owner and each additional
  release. The binding survives uninstall (#468).

- Skills and versions accept a standalone SKILL.md and use the manifest
  name when it differs from the directory. Name a single archive with the
  .zip or .skill extension. FIFO manifests install as regular files.
  Upgrade all executors and built-in workers before publishing a skill with
  a FIFO manifest. Keep these runtimes in place while such versions are in
  use. Each live sandbox refreshes its installed skills once on upgrade.

- Cloud sessions keep their creation-time network policy across environment
  edits. Existing sessions take the policy in effect at upgrade. To apply a
  changed policy, start a new session.
- A new session reports conflicting credential hosts once at creation,
  including when idle. Credential rotation and revocation remain live.

- The cloud executor and built-in worker return numbered `read` results and
  reject output over 110,000 formatted characters. Use `view_range` to read a
  slice of a file larger than 4 MiB. The `edit` limit is unchanged (#970).

- Use fully qualified DNS names or explicit IP addresses for MCP servers.
  Replace short names in existing agents before upgrading. The executor and
  sandbox gate skip DNS search suffixes for declared MCP endpoints (#601).

- Helm places session Pods and the executor's Pod permissions in a dedicated
  namespace. Set `sandboxNamespace` to use a pre-created namespace. Before
  upgrading, save existing work and provide any registry pull Secrets in
  the target namespace (#239).

### Fixed

- When an Agent version cursor is used with another Agent, resume before
  the source snapshot time and keep that cutoff on subsequent pages.
  Local and legacy cursors still use version numbers. New snapshots
  use the write time after waiting for Agent or roster locks. Archiving
  an Agent after a concurrent update preserves the order of both writes.
  Malformed version list queries return 400 to keep the cutoff intact.
  Before migration 0092, drain Agent writes and pause Dream starts.
  The index build can delay deployment changes through a waiting
  Agent update. Drain version list traffic and switch API replicas
  together. Older replicas return 400 for new cursors. On rollback,
  discard partial results and restart at the first page. Recheck
  any cross-Agent selection.

- Session creation accepts GitHub repository URLs with one trailing slash and
  returns the URL without it. Deployment validation is unchanged (#78).

- Return `model.speed` as `standard` when omitted on agents, sessions,
  threads and new `session.updated` snapshots. Model calls, billing, past
  events and Dream responses are unchanged.

- Prevent caching of 400 responses for unknown MCP configuration options and messages sent to a child thread that is not waiting for recovery. (#78)

- Kubernetes can start a sandbox with a corrected user after its image was refused for using the Gate's reserved UID, even if the sidecar changed Pod status during cleanup. (#595)

- Docker sessions keep the inline MCP result and omit the temporary file link if the sandbox Gate has stopped, disappeared or been replaced. Archived sessions can still collect workspace files. (#595)

- Kubernetes cleanup preserves a sandbox that recovers during deletion. If its Gate credential was retired, the executor checkpoints the workspace before replacing the Pod. Docker and Kubernetes also protect a replacement workspace from late cleanup and checkpoint uploads after an executor loses its lock. (#595)

- Thread event lists now accept `order=asc`, as sent by the Console.
  The default order and page cursors stay the same. Descending order and
  session event filters still return HTTP 400 (#78).

- Prevent caching tool name, MCP server name length and non-ASCII MCP URL
  errors on Agent and session create and update. The same applies to
  Unicode names in a vault credential's allowed hosts. Retry hints stay
  unchanged (#1238).

- Accept the v1 Anthropic SDK and CLI workspace list query. Match recorded CLI
  OAuth cache directives and retry hints for scope refusals and workspace lists (#78).

- Send `Cache-Control: no-store` for recorded session creation and
  state errors. Session reads, event sends and streams return 400 for a
  malformed session ID on management requests. A missing session and a
  Worker without access still get 404.
  A session budget refusal identifies the first rejected event and
  distinguishes an unconfirmed cost from an exhausted budget (#78).

- When two executors create the same Docker sandbox or Gate, the second
  briefly waits for the first container to become visible and applies the same
  ownership and Gate checks as on a normal lookup (#595).

- Session and thread event streams now ask proxies to leave event data
  unchanged. The Console still forbids caching these streams (#78).

- Preserve explicit `5m` and `1h` cache lifetimes on compatible Kimi targets
  for Responses requests. Unsupported lifetimes and aliases without a
  compatible target return 400. The gateway also returns 400 for explicit
  `prompt_cache_retention` policies such as `24h` and `in_memory` (#902).
  Omitted lifetimes use the upstream default. Both lifetimes use the
  deployment's configured cache write price.

- Helm rejects the gvisor runtime on detected GKE clusters before
  deployment. GKE Sandbox cannot install the mandatory egress gate
  rules (#237).

- Worker heartbeats now return `Invalid bearer token` and `Cache-Control: no-store`
  for unknown or expired Bearer credentials. Retry hints stay unchanged (#78).

- The Anthropic model list now marks an invalid API key response as
  non-cacheable and non-retryable. The status remains 401 (#78).

- Listing or polling work with a revoked environment key returns a 401
  with `Cache-Control: no-store`. Only the list also sends
  `x-should-retry: false` (#78).

- Cloud sessions report a lost workspace and pause the affected threads
  before running another sandbox batch. Send a new message to each paused
  thread to continue. The interrupted calls are never replayed. Grading
  pauses on workspace loss. Earlier downloads remain available until a
  successful sandbox tool allows a new snapshot (#28).
- Stop all old Cloud executors before starting the migration. Upgrade the
  control plane and executors together so older binaries cannot create
  untracked workspaces. Keep any checkpoint storage available.

- Invalid page tokens now return the recorded error messages on the
  environment, vault, vault credential, skill version and memory version
  lists. The environment and skill version lists also send
  `x-should-retry: false` on the recorded pagination errors (#78).
  The memories list sends `Cache-Control: no-store` for an empty
  `path_prefix`, a nonpositive integer `depth`, an unknown or malformed
  store ID, or a forward page token used at a different depth.

- A worker heartbeat that fails its lease precondition now returns HTTP 412
  with `x-should-retry: false`, matching the recorded response to a second
  claim on active work (#78).

- If a session budget blocks a fallback after one or more upstream errors
  without usage data, the gateway closes the pending entry and records an
  unknown cost against the last model it called. Gateway usage and daily
  error counts reflect the refusal sent to the caller (#994).

- Archiving a running child thread now returns the recorded HTTP 400 message
  explaining how to interrupt that child with `session_thread_id` before
  retrying the archive (#78).

- With limited networking and `allow_mcp_servers=false`, the platform checks
  percent-encoded MCP hosts as written and preserves that spelling in
  refusal messages. Enabling the flag preserves Gate permissions for these
  URLs. Replace literal Unicode hostnames in older declarations with ASCII
  A-labels and update pinned deployments before upgrading.

- Kubernetes can retry a sandbox with a corrected user when its Gate
  sidecar finishes during cleanup of the rejected Pod (#28).

- The Docker executor checks the gate network at startup. Compose also checks
  the executor is attached to it. Standalone deployments can require a specific
  network ID with SANDBOX_DOCKER_GATE_NETWORK_ID.

- The model gateway keeps reasoning and assistant text between tool calls
  in the original turn when a Responses client returns each result
  immediately after its call.

- Deleting an environment, skill or skill version now returns its resource-specific ID alongside `id`, so newer clients receive the same identifier as older clients.

- Agent create and update now accept JSON `null` for the matching web tool's
  optional settings and omit them in resolved configs. Invalid domain lists
  and nonpositive fetch limits report the affected field. Other non-null
  settings remain unsupported and return HTTP 400 (#481).
- Duplicate keys within a built-in toolset configuration object now return
  HTTP 400. Separate entries for the same tool still merge by field.

- A self-hosted worker now completes a graceful stop that races with starting
  a tool, so the work item no longer stays in `stopping` after the conflict.

- Deployment descriptions preserve an explicit empty string. Omitted descriptions
  and legacy empty values still return `null` (#78). Wait until all control planes
  are upgraded before editing descriptions. Avoid these edits during rollback.
  A `null` saved by an older server can reappear as an empty string on upgrade.

- Cloud and the built-in worker wait briefly for a previous sandbox command to finish. If the workspace is still busy, new tools report that they did not run and the workspace is preserved. (#598)

- Dream redacts abbreviated live-key prefixes in transcripts, the index and caller instructions. The completion check also flags new memories containing these prefixes. (#1144)

- A database error during the last memory sync now keeps the sandbox available before cleanup or Gate migration. Retrying saves outstanding changes without creating duplicate versions in other stores.

- One blocked tool no longer stalls every session on a single executor or
  built-in self-hosted worker. Each process handles up to two sessions at once. (#396)

- A self-hosted worker that loses a tool reply now pauses the affected thread
  until the user sends a new message. The built-in worker records individual
  starts. Stock workers keep their existing protocol (#396).
  Drain leases, apply migration 0081 and replace all control-plane replicas
  before enabling the new worker. Drain leases again before rollback.

- If an MCP call may have reached its server but its reply is lost, the
  affected thread pauses for new user input. Reconnecting or reclaiming
  work does not send that call a second time (#396).

- The Anthropic SDK session runner now recognizes abandoned built-in
  calls on self-hosted sessions as answered. Reconnecting after an
  interrupt, child archive or lost MCP reply no longer runs them (#429).

- A temporary MCP credential lookup failure now retries twice before
  dispatch. A lasting outage reports a connection failure and resumes the
  waiting turn. Expiring the discovery deadline during a lookup no longer
  strands other threads (#408).

- Cloud memory writes and edits now confirm their contents in the same
  transaction as the tool result. A shell command with writable memory also
  waits for sync, even on timeout or nonzero exit. An unconfirmed write
  returns a tool error. If a remote change still cannot reach the sandbox
  after a second sync, the remaining sandbox tools report that they did
  not run (#626). Closing an in-place dream prevents its old sandbox from
  writing after the store has been released (#631).
- After a lost reply to a cloud `bash`, `write` or `edit`, the executor
  pauses the affected thread and reports that the tool may have run.
  Check the outcome before sending another message. For a paused child,
  include its `session_thread_id` on the new `user.message` (#396).

- Docker and Kubernetes now try to stop the running command and its process
  group when the caller cancels a sandbox operation. This also covers file
  transfers. Cleanup is time-limited and cannot run after an executor crash
  (#598). Kubernetes also discards late output after returning a timed-out
  command's result.

### Security

- The API now enforces memory store access for self-hosted work tokens.
  Workers can still list and read memories on `read_only` stores. Creating,
  updating, or deleting memories requires `read_write` on that store.

- The executor now requires `EXECUTOR_GATE_IMAGE` and `CONTROLPLANE_URL` at
  startup so `unrestricted` cloud sandboxes cannot bypass the egress gate
  when configuration is missing (#620). Helm requires Kubernetes 1.29 or newer
  and rejects an empty `executor.gateImage`. The BYOC worker is unchanged.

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

[Unreleased]: https://github.com/OpenSDLC-Dev/managed-agent-platform/compare/v0.9.0...HEAD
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
