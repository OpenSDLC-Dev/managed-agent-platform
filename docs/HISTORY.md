# HISTORY.md — acceptance and decision records

This archive records acceptance runs, review evidence, decisions and archived plans.
Release narratives appear in [CHANGELOG.md](../CHANGELOG.md). The current system is
described in [ARCHITECTURE.md](./ARCHITECTURE.md).

Provenance: this file began 2026-07-16 as the verbatim completed-work archive moved out
of [STATE.md](../STATE.md), and documents — [DIVERGENCES.md](./DIVERGENCES.md) above
all — cite its section headings as evidence anchors. On 2026-07-18 the per-PR delivery
narratives were verified section-by-section against CHANGELOG.md and pruned (git history
is the backstop). No heading has been removed since — plan 34 re-checked, and removed none
from this file or from [docs/history/](./history/).

A later trimmer should know two things. **What is under a cited heading is generally
recorded nowhere else** — that is the standing reason not to delete body prose, and it is
why the 2026-07-18 prune stopped where it did. And **the heading is not the unit of
citation**: much of what points here quotes a sentence, a number or a rejected alternative
rather than naming a section, so preserving every title can still orphan the thing being
cited. The docker-deadline record in [docs/history/](./history/) is the worked example —
`internal/sandbox/docker/api_test.go` quotes one clause of it, and a heading-only check
sees nothing. A count is not given because it depends entirely on how a citation is
enumerated; the shape, not the number, is the argument. That is why plan 34 assessed this
file and cut nothing from it.

Older periods archive by month to [docs/history/](./history/) — so far
[2026-07](./history/2026-07.md) — with relative links re-based for the
new directory and in-repo citations re-pointed in the moving PR (plan
28). What remains below is the current period.

---

## Delivery slices

### Plan 88 — committed lease renewal

On the original keeper, a second connection observed the committed renewal
while the claimant's response was withheld. The client then timed out and
discarded the turn. With the claim generation in place the holder can renew
again and settle. A rival reclaim during the same window cancels the first
holder and lets the replacement settle. The rollout test also presents the
replacement's exact expiry to the stale holder after a legacy reclaim.
[Regression tests](../internal/queue/keeper_recovery_test.go) · [Plan 88](./plan/88_claim-generation.md)

### Plan 87 — contributor context

The root guide reserves product and destructive decisions for the owner. CI enforces migration history, domain imports and plan metadata. The harness binds verification and independent reviews to the delivered tree. [Plan 87](./plan/87_agent-context.md)

### Plan 86 — opening Messages stream errors

Replaying the [nightly failure](https://github.com/OpenSDLC-Dev/managed-agent-platform/actions/runs/47272040684)
against the original adapter produced one upstream request and a failed turn.
The [provider contract](../internal/provider/anthropic/stream_retry_test.go) exercises
recovery, exhaustion and an error after a tool block starts.

### Plan 85 — project verification

The Go-to-Python migration compared 15 doctor invocations, 20 generated outputs and 60 native tool decisions against the previous implementation. The migration verification run measured 90.92% Go statement coverage. A separate regression exercised Unicode worktree names through a Windows code-page pipe.

Claude Code, Codex and Antigravity each used a temporary Git checkout and a loopback model on macOS. Each session received the doctor receipt, rejected a commit without evidence and continued after a blocked Stop. After verification, the client created a commit with the expected tree and trailer, then stopped with a delivery proof. No paid model was involved.

| # | Slice | Status |
|---|---|---|
| 0 | `internal/domain` (Anthropic-native types) + `internal/telemetry` (OTel/OTLP, context propagation) | ✅ Done |
| 1 | Postgres schema + migrations (`internal/store`), reserved multi-tenant columns | ✅ Done |
| 2 | Control plane CRUD (agents / environments / sessions) + optimistic versioning + ID prefixes + `x-api-key` auth | ✅ Done |
| 3 | Append-only event log (seq allocation) + `POST /events` + SSE stream (`event_start` / `event_delta` reconciliation) + `span.*` emitted from the same point as OTel spans | ✅ Done |
| 4 | `ModelProvider` (config-driven: protocol / model / base_url / api_key) + `model_providers` routing; first provider passing a single model turn; verify a custom `base_url` works | ✅ Done |
| 5 | Brain orchestration loop (replay → assemble provider request → write Anthropic-native events). No adk runtime. | ✅ Done |
| 6 | tool-exec queue (Postgres `FOR UPDATE SKIP LOCKED`) + executor + Docker sandbox provider + built-in toolset really executing inside the sandbox | ✅ Done |
| 7 | Permission policies + `requires_action` / `user.tool_confirmation` approval round-trip | ✅ Done |
| 8 | Wire-compatible work API (`/work/poll`, `/ack`, `/heartbeat`, `/stop`) + distributable BYOC worker + `traceparent` propagated through work items | ✅ Done (PRs A, B, C1, C-list, C2a, C2b, C3, C2b-2, C-meta, C-stats — per-PR narratives in CHANGELOG.md § 0.1.0) |
| 9 | Kubernetes sandbox provider + Helm chart (with OTLP endpoint values) | ✅ Done (K8s `sandbox.Provider` on the shared contract suite via kind, `SANDBOX_BACKEND` selection, Helm chart, compose stack) |

---

## Plan 84 — Terminal model request failures (#577)

The SDK regression replayed the recorded 1.35 MB input against a local Messages
endpoint, checked the October 18 terminal event order and observed the executor
remove the Docker sandbox before archiving. Archive and GET both returned a null
`archived_at`. #1115 tracks resource mutations in that state. [SDK regression](../acceptance/terminal_failure_test.go)

## Plan 83 — Chat Completions over Messages (#905)

The pinned OpenAI client received HTTP 503 on the original Messages-only route.
The gateway contract exercises that same client against a controlled Messages
server, checks both reply modes, and correlates each request with its PostgreSQL
usage row. [Gateway contracts](../internal/modelgateway/chat_messages_test.go)

## Plan 82 — Rolling upgrades of idle output collection (#587)

The PostgreSQL upgrade contract exercises the previous schema and its claim
predicate, including an expired idle lease and a grading handoff. The executor
contract publishes the files from a single idle fold after a legacy poll.
[Plan 82](./plan/82_idle-harvest-rollout.md)

## Plan 81 — Docker file delivery (#863, #209)

The shared non-root contract rewrote a mode-0751 file in sticky `/tmp` through all three write methods. Each rename failed on the previous Docker implementation. Docker and Kubernetes now return the original mode, the sandbox UID and the replacement bytes. A 32 MiB local Docker benchmark with five iterations per method measured buffered, streamed and batched delivery at 100, 96 and 121 MB/s before the switch and 169, 173 and 153 MB/s in the independent run after it. [Acceptance plan](./plan/81_docker-write-identity.md)

## Plan 80 — Web fetch document results (#547)

The PostgreSQL executor contract reads the recorded document shape through the
pinned SDK. OpenAI Chat Completions and Gemini request tests assert that the
next tool response carries the page text. Grading and Dream transcript tests
compare the new result with a historical text result. [Plan 80](./plan/80_web-fetch-document.md)

## Plan 79 — Session list cost and budget (#1102, #432)

The maintainer chose read-only delivery and Gateway-configured model pricing. The [PostgreSQL contract](../internal/api/session_cost_test.go) reads a session costing 14 fen, its 30-fen cap and an independently reported zero-cost child through the resource endpoints. A second workspace cannot read them. The original contract used USD. The maintainer subsequently selected the serving Gateway deployment’s CNY rates for new sessions, as recorded in the [upgrade decision](./plan/79_session-cost-budget.md#upgrade-from-usd). The [gateway rehearsal](../acceptance/session_budget_test.go) covers tool-result settlement, budget pause and automatic recovery by a fresh brain after a cap change.

## Plan 78 — Sessions directory (#1103)

The [directory contract test](../internal/api/consolesessions_test.go) covers creator selection before keyset pagination, attribution, stored costs and workspace boundaries. The owner kept the pricing model and budget enforcement in the separate [definition task](https://github.com/OpenSDLC-Dev/managed-agent-platform/issues/1102).

## Plan 77 — Sandbox call silence bound (#395)

[Plan 77](./plan/77_sandbox-call-stall-bound.md) delivered the per-call transport silence bound deferred from plan 33 (D5a), adding `sandbox.StallGuard`, `sandbox.ErrStalled`, `SANDBOX_STALL_TIMEOUT` (default `5m`), bidirectional progress tracking in `internal/sandbox/docker`, raw `net.Conn` HTTP 101 handshake deadlines plus SPDY stream-level progress tracking in `internal/sandbox/k8s`, and shared live and wedged-transport contract suites in `internal/sandbox/sandboxtest`.

- **Rejected alternative (measuring progress on Kubernetes' raw `net.Conn` post-101):** `client-go`'s SPDY client sends keepalive Ping frames every 5 seconds on the underlying socket; tracking raw TCP reads/writes after upgrade would let SPDY Pong traffic hold a wedged exec stream open forever (#318's exact failure shape). Post-101 progress therefore wraps `httpstream.Connection` and `httpstream.Stream` so only real stdin/stdout/stderr/error bytes reset the budget.
- **Rejected alternative (bounding timed `Exec` streams by `StallTimeout`):** a command with `ExecRequest.Timeout > 0` (such as `bash` up to `toolset.MaxTimeout = 10m`) may legitimately produce zero output for minutes; bounding its stream by a tighter silence default would false-trip healthy commands and reclaim-loop them. Timed `Exec` calls guard all handshakes and control RPCs (`execCreate`, `execStart` headers, SPDY 101 upgrade and stream setup, `execInspect`, `readExit`, `probeAlive`) and call `StallGuard.Disarm()` once the command stream opens so `ExecRequest.Timeout` governs command silence.
- **Real bug caught during live verification:** on Docker `WriteFileStream` with a stalled source `io.Reader`, cancelling `gctx` left `net/http`'s `persistConn.mapRoundTripError` waiting indefinitely for `writeLoop` to exit `io.PipeReader.Read`; closing `req.Body` via `context.AfterFunc(gctx, ...)` broke the deadlock cleanly.
- **Mutation verification:** removing the Docker transport guard, removing Kubernetes' raw `net.Conn` HTTP 101 deadline/cancellation wiring, or disarming Kubernetes' post-101 SPDY stream guard each caused the corresponding `sandboxtest.RunTransportStall` rows to fail by hitting their 5s `failWithin` backstop.

## Plan 76 — Three-client harness acceptance

Windows Claude Code, Codex CLI and Linux Antigravity CLI each loaded a project skill and dispatched a named reviewer against an isolated loopback endpoint. The parent and child requests exposed the same model and reasoning settings. In a plain Claude launch from a subdirectory, the guide loaded but the root startup hook did not fire. Supplying the absolute settings path delivered its receipt. Antigravity refused an unstamped commit and permitted a real commit in the separately stamped worktree.

A ten-case MiniMax-M3 historical replay retained five of six incidents after verification. Three of four controls were flagged, up from two in the published baseline. The held-out cases selected the same checklist items at the merge base and on this branch. The PR records the live results, independent verdicts and R16 disposition. [Acceptance evidence](https://github.com/OpenSDLC-Dev/managed-agent-platform/pull/1088)

## Plan 75 — Verification and testing hardening

[Plan 75](./plan/75_verification-hardening.md) delivered eight sequential hardening slices across test latency, property/fuzz coverage, race detection, diff-triggered review rules, offline full-topology E2E, verification commit gating, and reviewer meta-evaluation (PRs #1075, #1077, #1078, #1079, #1080, #1081, #1082, and slice 8's archival PR).

- **Test speed & hygiene:** `pgtest` template database cloning (`CREATE DATABASE ... TEMPLATE pgtest_template STRATEGY = FILE_COPY`) cut `internal/events` from >159s to ~25s, `internal/queue` from >159s to ~31s, and `internal/executor` from ~613s to ~370s (closing `#499`). `make test-race` and CI's required `race` job uncovered and fixed a real ordering race in `internal/events/broker.go` (`Broker.markReadyAndWake`), and `make test-hygiene-test` baselined 81 test files (164 `time.Sleep`, 31 `t.Skip`).
- **Rejected alternative (per-test `DROP DATABASE WITH (FORCE)`):** evaluated in slice 1 and discarded because tearing down cloned databases in `t.Cleanup` triggered extra Postgres checkpoints and interrupted lingering event-broker connections; closing the pool cleanly and relying on ephemeral container teardown proved faster and flake-free.
- **Branch protection:** `main` branch protection now enforces all seven required CI checks (`ci`, `coverage`, `race`, `helm`, `terraform`, `compose`, `native-console`).
- **Initial `tools/revieweval` live baseline (`MiniMax-M3`, Anthropic-compatible endpoint, 10 historical cases: 6 incidents / 4 controls, implementation-prioritized diffs):**
  - Raw stage: incident recall `5/6 (83.3%)`, severity calibration `100.0%`, control false-positive rate `3/4 (75.0%)`.
  - Post-verify & Final stages: incident recall `5/6 (83.3%)`, severity calibration `100.0%`, control false-positive rate `2/4 (50.0%)`.
  - Caught five of six real historical incidents (`#1023`, `#1037`, `#1064`, `#1060`, `#1032`) with zero true-positive drops across verification while trimming control false positives (`control-1055`), establishing a quantitative baseline for future prompt and `REVIEW.md` tuning.
- **Follow-up `tools/revieweval` live baseline (`MiniMax-M3.1-Flash`, Anthropic-compatible endpoint, `thinking=adaptive`, `effort=high`, `max_tokens=65536`, 10 historical cases):**
  - Raw stage: incident recall `6/6 (100.0%)`, severity calibration `83.3%`, control false-positive rate `0/4 (0.0%)`.
  - Post-verify & Final stages: incident recall `5/6 (83.3%)`, severity calibration `100.0%`, control false-positive rate `0/4 (0.0%)` (catching `#1037`, `#1057`, `#1064`, `#1060`, `#1032`; `#1023` caught as `Nit` in Raw and filtered in Post-Verify).
  - By contrast, `effort=max` spent ~3.5x more thinking characters (`926,996` vs `260,633`), raised control FP to `1/4 (25.0%)`, and dropped `#1060` across verification (`4/6` Final recall).

## Plan 42 workspace activation

The [accepted plan](./plan/42_multi-tenant-activation.md) keeps one organization with independent workspace roles, credentials and resource ownership. The coordinated upgrade retires the previous authority readers before opening additional workspaces. The [lifecycle tests](../internal/api/workspacemanagement_test.go) cover terminal archival, inherited and service-account grants, and work reclamation.

## Plan 69 completion and staging cleanup

The staging gateway returned HTTP 200 and `PLAN69_OK` for direct Messages request
`req_ndjptw4w7pchc34rh5qs9k3w`. Its Usage row at 12:03:52 UTC on November 18, 2026
matched the `staging-cd` key and its service-account owner. The session column was
empty. Public alias `deepseek-flash` routed to `deepseek-v4-flash` and used 37 input
tokens and 23 output tokens. The [delegated turn](#plan-69-slice-7a-staging-acceptance)
was attributed to the human initiator and session. Both calls preceded migration 0066.

[PR #1049](https://github.com/OpenSDLC-Dev/managed-agent-platform/pull/1049)
deployed revision `4a96fdd2`. The gateway logged migration 0066 at 12:11:58 UTC.
All six Deployments were ready. The control-plane Service was private and the
former public HTTP address had no forwarding rule. The shared HTTPS ingress
kept its active certificate and the native login page returned 200.
The [staging deployment](https://github.com/OpenSDLC-Dev/managed-agent-platform/actions/runs/44301017543)
passed its public API smoke check with the issued CD key.

The operator removed the two preset key fields and the last-applied annotation
from the platform Secret and verified all seven remaining values were unchanged.
Secret Manager version 1 of each preset was disabled. The issued CD key and OIDC
client secret stayed enabled. The [rollback checks](#plan-69-slice-7b-migration-and-rollback-checks)
cover the 7a binaries on the post-cleanup schema. The plan's release hold ended
after the [Console close-out](https://github.com/OpenSDLC-Dev/managed-agent-console/pull/262)
and staging acceptance.

[Plan 69](./plan/69_principal-bound-auth.md) reverses three archived decisions.
[Plan 31](./plan/31_console-sso-rbac.md) derived roles per request and gave the
management key full authority. IdP mapping now runs at sign-in, and an issued
key uses its owner's current stored role. The preset management key retained by
[plan 32](./plan/32_management-api-keys.md) is retired.
[Plan 59](./plan/59_model-gateway.md) admitted a bootstrap key and a shared brain key
and applied per-key policies. Direct inference now requires a developer or admin
owner, the brain uses a delegated token for each claim, and organization rate
limits aggregate by public model alias.

## Plan 69 slice 7b migration and rollback checks

The independent full `make verify` passed with 91.64% statement coverage after
correcting the migration count from 65 to 66. Two later Go comment edits passed
AST, token and formatting checks against the tested snapshot. Five defective
migration variants each failed the preservation test. The 7a application binaries
passed 109 checks against a database migrated through 0066, including
owned-key and delegated usage. This rollback check ran locally.

The independent staging chart comparison found one change among 19 rendered
objects. The control-plane Service changed from `LoadBalancer` to `ClusterIP`.
The pre-migration Cloud SQL backup finished successfully at 23:49 UTC on November 17.

## Plan 69 slice 7a staging acceptance

[PR #1048](https://github.com/OpenSDLC-Dev/managed-agent-platform/pull/1048) deployed
native-only platform revision `5687be6e` with Console revision `8158c6a`.
The [staging run](https://github.com/OpenSDLC-Dev/managed-agent-platform/actions/runs/44195903669)
passed. An independent verifier checked the six live Deployments, the HTTPS edge
and the retained rollback resources. All 30 credential checks passed, including
owned-key admission through both public headers and rejection of the old presets.
The owner signed out and signed in with Google, then opened Models and Service accounts.

On November 18 (Asia/Shanghai), an operator created a new session from the Console
using staging's existing verification agent and cloud environment. The agent
answered `PLAN69_OK` and the session returned to idle with `end_turn`. The
Usage request row matched the session and initiating principal. It recorded
HTTP 200 on `messages`, public alias `deepseek-flash`, upstream `deepseek-v4-flash`,
2,601 input tokens and 5 output tokens. The delegated request had no API key.

At 23:47 UTC on November 17, the operator intended to preview the standalone
Console retirement. Kubernetes processed five real deletions. Its audit log
confirmed the old Deployment, Service, BackendConfig, NetworkPolicy and dedicated
Secret were removed before the cleanup migration. All six native Deployments
remained ready. The active HTTPS login page returned 200. The shared ingress and
certificate, compatibility HTTP Service and platform Secret were still present.

## Plan 69 slice 7 local installation acceptance

An independent verifier built the server and gate images from the native-only candidate
on 2026-11-17. A fresh Compose project used new volumes and no preset credential variables.
Its Console image had revision `8158c6a` and digest
`sha256:3395af7496c827f4607cc2a5b35246241a5d8f63a3026b7e966ba7da4179cfae`.
Headless Chromium completed password setup, sign-out and sign-in, then created a developer
service account and issued its owned key through the Console. Browser requests carried
no API key or Bearer. The issued key reached public control-plane and gateway routes
through both headers, but received 401 on private and gateway-admin routes.
Former Compose preset values received 401; removed BFF routes returned 404.
The real `ant 1.42.0` ran `beta:agents list` through the Compose edge with both
`--api-key-stdin` and `--auth-token-stdin`, with identical successful output.
The edge replay passed 16 tests after one initial startup timeout.

The Secret assembler passed independent tests against Kubernetes, including initial
creation, rotation, two unchanged reconciliations and competing writers. An unchanged
Secret produced no rollout signal. Concurrent update and creation were refused without
overwriting the winner; the reported error exposed no credential payload.
The independent full `make verify` passed on 2026-11-18 (Asia/Shanghai), with
**91.66%** total statement coverage. All 80 package test runs passed; seven packages
contained no tests. The run used Linux Go 1.26.8 and `GOFLAGS=-p=1` after correcting
stale authentication fixtures found by the first full run. Its focused regression
passed all 90 selected top-level tests before the full gate. At that checkpoint,
all 993 Go, SQL, module and Makefile paths matched the full-gate tree; their manifest fingerprint was
`6c7a26290b31d1b2633c7342c912d37ec1a6b81365c444feb8f5ced3aea0021f`.

A separate real-binary probe passed 98 checks. It covered native setup and login,
owned-key admission, private cookie boundaries, old-credential refusal, shared model
budgets and primary, child and grader claim tokens. Gateway usage recorded the initiating
principal without API-key fallback. Direct vendor calls used their configured credential;
historical unowned work made no inference call. Completed claim tokens were refused.
The verifier confirmed unchanged production build tokens between that probe and the gate.
Its owned processes and fixtures were removed, with no gate Docker or kind resource delta.
Independent local CI also passed 24 Helm, 24 Terraform and nine Compose steps;
the registry check and SDK citation report had no findings or pending transitions.

Review restored the existing concurrent environment-key issuance test that had been
removed with preset-key tests. It passed independently against a fresh database.
All 422 production Go, SQL, module and Makefile files still matched the full-gate snapshot.
Two operator-documentation claims were narrowed to the behavior the code actually checks.

This record covers local verification. It does not certify the pending committed reviews,
staging rollout or obsolete-data cleanup. The infrastructure run left 21 anonymous-volume
candidates from the existing database-init test untouched because no retained record
proved their container ownership; its named projects and fixtures were removed.

## Plan 69 slice 6 independent acceptance

The final staging check passed independently on 2026-11-17 (Asia/Shanghai).
[CD attempt 2](https://github.com/OpenSDLC-Dev/managed-agent-platform/actions/runs/43893158524/attempts/2)
deployed `e655ec9` after the pinned Caddy file-capability correction in PR #1046.
The original HTTPS hostname, static IP and active certificate were preserved.
All six deployments were Ready. App-edge had no restarts or injected NEG readiness gate;
its effective and bounding capability sets contained only `NET_BIND_SERVICE`, with no-new-privileges enabled.
Native OIDC configuration and Console health returned 200. Anonymous session, public API and gateway-admin requests returned 401.
The live Brain route used per-claim delegated inference with no static credential fields.

The operator completed Google sign-in for the internal organization. Normal setup-code redemption created the first administrator.
Console then created an active developer service account and issued its CD key.
That key returned 200 on the public list API through both supported headers, and 401 on private and gateway-admin paths.
Secret Manager version 1 was enabled, its bytes matched the one-time reveal, and the repository CD variable named that secret.
The verifier confirmed the existing deployer access grant; no new IAM permission or paid model turn was needed.
Credential transfer files were removed. Hosted corrective CI passed with 91.71% statement coverage;
the independent local corrective gate passed with 91.72%. Both committed reviewers reported no unresolved findings.

An independent Codex verifier exercised the slice 6 candidate on 2026-11-16,
based on `88883ba`, under Linux Go 1.26.8. The Go/SQL source fingerprint was
`41969a9fa17dfd774450fb8bafb5159300ef2fdbe609945eb78657e20e88a4af`.
The unchanged full `make verify` gate passed serially (`GOFLAGS=-p=1`), including
build, Linux/ARM cross-build, vet, formatting and uncached tests. Total statement
coverage was 91.73%, above the required 90%.

A first canonical gate with three packages in parallel exceeded the API package's
unchanged 30-minute timeout. The alarm caught a test that had run for one second;
this was cumulative suite time. All 226 API source, test and fixture files matched
the prior slice's successful serial snapshot. The failed run left one fixture
container; the verifier removed only that run's identified container and restored
the exact 19-container baseline. No product source or timeout changed for the serial retry.

Fresh control-plane, Brain and gateway processes passed 58 runtime assertions.
The probe used stock `ant` v1.42.0 and a synthetic model vendor, with no live model spend.
Setup, logout/login and private issuance produced the owned credentials.
The CLI accepted both `x-api-key` and issued-key Bearer authentication.
Gateway administration used the browser cookie, and both environment kinds passed
worker-key issuance and revocation checks.

Primary, child and grading requests crossed the actual gateway with five distinct
claim tokens. The finalized grader token then received 401. Direct vendor requests
used the configured static key and produced no gateway ledger row.
Delegated ledger rows named the initiator and session with the existing empty-string
API-key sentinel. A separate public owned-key inference call recorded both key and
principal, without an assigned session. The verifier initially expected SQL NULL;
reading migration 0050 and the writer corrected that probe, not product code.
The fresh corrected run passed, all three child processes exited, and Docker
before/after inventories were byte-identical.

A packaged Compose probe passed setup/login, owned-key public calls and cookie
gateway administration through the control-plane and gateway listeners.
Its first run exposed a setup-path parser that recognized JSON logs only; actual
startup used slog text. A text/JSON regression test failed before the fix, and a
fresh Compose rerun passed. Its owned containers and volumes were removed.
A later independent packaged Console profile passed 29 assertions through one
Caddy origin. It checked the published image digest and revision, setup, fresh
login, cookie/CSRF private issuance and public-key/gateway-admin behavior.
The exact 19-container baseline was restored afterward.

The Console companion merged in [PR #260](https://github.com/OpenSDLC-Dev/managed-agent-console/pull/260)
at `cb7d741ff96098c6d7e428931ea05414d9f815aa`.
Independent local checks passed 2,140 unit tests, 22 native browser cases and 211
mock browser cases. The final native cases covered live and archived environments
of both kinds, role withdrawal and one-time secret disposal.
All six changed native Chrome surfaces were inspected in light and dark, including
masked full-length key reveals contained within their dialogs. The full 39-surface
walk preceded the wrap fix; only the six changed surfaces were re-shot afterward.
Fresh authenticated reference environment screens were unavailable.

[Console main CI run 43781481533](https://github.com/OpenSDLC-Dev/managed-agent-console/actions/runs/43781481533)
passed Ubuntu, macOS, Windows, Docker checks and both architecture builds before
publishing its SHA image. Two independent anonymous registry checks recomputed the
index, runnable manifest and config digests and confirmed their source/revision/version labels.
Compose and Helm pin `sha256:48b137660daca7214f012357051a7f89f7da579f62acb604992c98a7c70ff319`;
native Console CI pins the same source. These later pins and documentation changed
no Go, SQL, module, Makefile or model-route inputs to the gate.

Final independent light checks passed all 24 Helm CI run blocks, Compose configuration
and native guards, setup-log parsing, source-pin guards, GCP secret assembly and native
edge rendering/probing. A trusted local HTTPS fixture rejected a stale IAP redirect
and accepted only the native OIDC config and expected anonymous API refusals.
Both gateway modes passed: public requests received 401; the admin route received
401 with the gateway enabled and 503 with it disabled. The deployment passes its
rendered gateway mode to the probe. A regression test first failed before this fix.
All five verifier rungs passed with no unresolved product finding.
The exact Compose CI replay passed all nine blocks, including the skill archive
round-trip and 16 edge tests. Its alias fixture checked 2,130 HTTP requests:
378 forwarded and 1,752 refused. The first replay had an unchanged fixture
startup failure and a missing local zip utility; the rerun changed no product
source or timeout and used Zip 3.0 from a temporary tool directory.
The SDK report found zero unresolved transitions; the live registry check passed.

Two independent committed reviews found deployment preflight and rollback gaps,
an incorrect OIDC Secret repair name, and stale install and service-account guidance.
After the fixes, independent replay passed 11 parked/live workflow scenarios and
21 edge/smoke scenarios. Existing TLS identity is checked before deployment and again
before applying the edge; both checks rejected a changed host or attachment.
The saved staging objects passed. The CD smoke sent its compatibility key only over
HTTPS in a mode-0600 curl configuration, and checked keyed 200 and anonymous 401.
The legacy Compose rollback also ran successfully with its documented empty settings,
the published Console and real Caddy. All owned resources were removed.
Affected script gates passed; the frozen Go gate inputs did not change.
The IAP rollback procedure now requires both restoring any missing backend-scoped
access grant and proving signed-in Workspace access. This live rollback was not run.

This local acceptance does not certify staging deployment. Staging was parked,
Google client creation remained unsubmitted, and no staging service-account key had
been issued. The native HTTPS/OIDC configuration needs the owner-controlled cutover
before slice 6's live acceptance and slice 7 contraction.

## Plan 69 slice 5 independent acceptance

An independent Codex verifier ran the canonical `make verify` on `4ffbbed`
under WSL on 2026-11-15, with serial package scheduling (`GOFLAGS=-p=1`).
All 80 test packages passed at 91.74% statement coverage.
The source and Go/SQL fingerprints matched before and after the gate.
The later Console pins at `018fdb6` changed no Go or SQL.

Fresh control-plane, brain and gateway processes passed 81 runtime assertions.
An old `f28e2c9` control plane remained live through the migration and wrote afterward.
The run used the pinned Anthropic SDK, stock `ant` v1.42.0, two gateway replicas
and a synthetic model vendor. It checked immutable initiators, shared alias budgets,
principal/session usage, claim expiry and reclaim, membership removal, scheduled
refusal and recovery, and dream failure. It also confirmed the brain still sends
its configured key. All owned processes and fixtures were removed; the 19-container
inventory and Kubernetes namespaces matched their baselines.

All five verifier rungs passed with no open findings. The field and error audit
used SDK v1.70.1 and the registered deployment `budget` omission.
The SDK report checked 767 citations with no findings or pending transitions.
Independent source, Compose and Helm pin guards passed 4/4, 3/3 and 10/10.
[CI run 43714828557](https://github.com/OpenSDLC-Dev/managed-agent-platform/actions/runs/43714828557)
passed the whole workflow at `018fdb6`, with 91.72% statement coverage.
Registry, SDK transition and CodeQL checks passed too.
The verifier and both separate reviewers ran `gpt-6.1-sol` at `xhigh`.
The owner authorized the Claude-role substitutions after `400 organization_on_hold`.

The Console companion merged in [PR #259](https://github.com/OpenSDLC-Dev/managed-agent-console/pull/259)
at `baee77aaf14336f08a5cde50da7ac396f78adb83`.
[Main CI run 43712900486](https://github.com/OpenSDLC-Dev/managed-agent-console/actions/runs/43712900486)
passed all three operating systems, Docker checks and both architecture scans
before publishing the non-release SHA image. Independent anonymous registry reads
verified the index, AMD64/ARM64 manifests and their source, revision and version labels.
Compose and Helm pin `sha256:9863594298d7a3469b878d2b42fe4e2cb0e01ee24ba5d479c3e4329004d47a68`;
native Console CI pins the same source.

Local Console acceptance passed 2,125 Linux unit tests and 21 native browser cases
against the final production Go changes, plus two standalone scenario repetitions.
Two Chrome light/dark walkthroughs and two failure-artifact controls passed.
Four fresh local screenshots were inspected. The authenticated reference supplied
structural context, but a fresh reference capture was unavailable. This does not
establish pixel-identical fidelity or a published-image runtime test.

## Plan 69 slice 5 review hardening

On 2026-11-15, two independent Codex reviews of `9890051` ran at
`gpt-6.1-sol` / `xhigh`, without a finding cap. The owner authorized Codex
substitution because Claude returned `400 organization_on_hold`.

Six behavior regressions failed before their fixes:

- A renewal blocked across expiry revived an inference token that authentication had already refused.
- Repointing an unattributed deployment authorized an unresolved historical session.
- An initiator write held the principal mutation fence beyond the deployment lock deadline.
- A decoded NUL in a private deployment path returned 500 instead of 404.
- An empty key header or repeated Bearers let a live delegated token fall through to a separate IAP assertion.
- A refused turn's failed error-event insert produced no infrastructure error log.

The focused queue, store, API, brain and gateway runs passed after correction.
The IAP regression also preserves legacy prefix-like values without a live inference token.
Follow-up review found that repeated headers could cause one lookup per candidate.
A traced request reproduced 129 database calls; the guard now checks all hashes in one joined lookup.
A separate regression caught repeated Bearers hiding a selected `X-Api-Key` token from that guard.
The registry now names the local Responses, embeddings and rerank scope extension.
The earlier verifier also caught a refused grader leaving its outcome at `evaluating`;
its regression passed after the failure settlement restored `running` atomically.
The first PR coverage run caught an omitted private-route exception in the revoked-environment-key matrix.
Its four new initiator cases expected the legacy revoked-key sentence instead of the cookie-required 401.
The matrix now asserts the cookie boundary for both environment kinds; production behavior did not change.

## Plan 69 slice 4 independent acceptance

For the initial candidate committed as `9551b02`, the independent Codex verifier
ran `make verify` under WSL on 2026-11-15
with serial package scheduling (`GOFLAGS=-p=1`). All 80 test packages passed
at 91.74% statement coverage. The gate's processes and fixtures were removed;
the pre-existing Docker containers and Kubernetes namespaces remained.

A fresh PostgreSQL fixture ran the slice 3 gateway at `14985f8`, the candidate
control plane, and two candidate gateways together. All 65 runtime checks
passed using `ant` v1.42.0, the pinned Anthropic Go SDK and a synthetic vendor.
They covered current owner authority, shared alias budgets, principal usage,
credential filtering, historical totals and mixed-version writers.
Separate regression checks proved that expired sessions cannot widen budgets
after advisory or row-lock waits. Live-session controls and 256-character
Unicode aliases passed too.

Claude returned `400 organization_on_hold`. The owner authorized separate
Codex agents for the verifier and Claude review roles. The verifier ran
`gpt-6.1-sol` at `xhigh`; the regular Codex review remains a separate pass.
The PR records the completed review outcomes.

The Console companion merged in [PR #255](https://github.com/OpenSDLC-Dev/managed-agent-console/pull/255).
[PR #256](https://github.com/OpenSDLC-Dev/managed-agent-console/pull/256)
then corrected two-second fixture startup assumptions exposed by macOS CI.
Its final source is `bd59380a84779a6593c7e8462f8ed5f2ee8bdeba`.
[Main CI run 43686473044](https://github.com/OpenSDLC-Dev/managed-agent-console/actions/runs/43686473044)
passed all three operating systems, Docker checks, and both architecture scans
before publishing the non-release SHA image. Anonymous registry inspection
confirmed AMD64 and ARM64 children with that revision and version label under
manifest `sha256:eb53ab4a6337957fba650c9c58b6d446f8de62be8cb65a6b54cdf934205347ad`.
Compose and Helm pin that manifest; native Console CI pins the same source.

Earlier local Console acceptance passed 20 native browser cases and inspected
18 light/dark screenshots against the development candidate. It predates the
final platform lock-expiry hardening and published image. The authenticated
reference was unavailable, so those shots do not establish current reference
fidelity. This record does not claim an independent final-source browser rerun
or a published-image runtime test.

Both code reviews found gaps outside that initial acceptance. Real row-lock
probes reproduced stale-minute admissions, split completion buckets, and a
counter timeout that prevented the ledger write. New regression tests failed
before their fixes. The fixes recheck admission after the needed window locks
and reuse one completion timestamp. Review of the first correction found the
inverse timeout dependency and an unnecessary legacy-key wait for full budgets.
Reciprocal lock tests reproduced both; the ledger and each counter now write
independently under one deadline, and organization refusals skip the key lock.
A combined-wait regression also reproduced an obsolete key-row wait after the
model wait crossed a minute. Admission now checks the clock between those waits.
The final local store and admin package runs passed in 93.439s and 84.124s.
Proxy-cookie, redirect-side sign-in and ambiguous-field tests also failed before
their fixes.
The deployed edge matrix reproduced blocked valid alias names, then passed
2,130 routing cases across Compose/Helm and native/legacy/gateway-disabled modes.
The normal Codex companion could not access local execution (`registered Core
launch requires an installed app`), so a fresh `gpt-6.1-sol`/`xhigh` agent reran
that review separately from the authorized Claude-review replacement.

After those corrections, a fresh independent verifier run for `81ac236` passed the canonical
`make verify` on 2026-11-15: 80 test packages and 91.72% statement coverage.
The Go and SQL fingerprint matched before and after the run, including the new
window-wait tests. Focused lock and authentication reruns also passed.
Rebuilt binaries passed 72 runtime assertions with the real SDK and `ant`, two
candidate gateways, the old writer and a synthetic vendor. The new assertions
cover duplicate replacement fields and token counting's shared budget with zero
billed tokens. The independent Caddy run passed 16 tests and 2,130 routing cases.
Source, Compose and Helm pin guards passed 4/4, 3/3 and 10/10. The pinned SDK
report had 767 citations, no findings and no pending transitions. All owned
processes and fixtures were removed; Docker inventories and Kubernetes namespaces
matched their baselines. This fresh run supersedes the initial gate result for the
review fixes and retains the reference and browser gaps stated above.

A final review found a UTC-midnight assumption in the migration test. The
test-only correction in `a0cf833` fixes the historical date and reads through the
database's latest recorded timestamp. It preserves actor totals, the old prepared
writer and migration idempotence. Its independent focused rerun passed all three
repetitions in 3.995s; production code and migrations stayed at the full-gate
candidate. Both committed reviews reported no open findings through `a0cf833`.

## Plan 69 slice 3 final-candidate client acceptance

On 2026-11-14, the user accepted completed native CI instead of another final local
native run. Two local verification attempts remain **FAIL** after native-runner
preparation was denied. Neither launched that tier; their Go gates passed at
91.76% and 91.75% coverage. The CI decision does not rewrite those verdicts.

The tested source identities differ:

- Local packaged acceptance used platform `45f5264a895f676f27a1e847ae20c969a5ced285`,
  with no dirty paths. Its 415 public product inputs have manifest digest
  `5083f7c11c03da48462bf82fb68824717da976bd9f7886ffae009584d6d540ac`.
- The completed `native-console` job in [CI run 43592330612](https://github.com/OpenSDLC-Dev/managed-agent-platform/actions/runs/43592330612)
  checked out integration commit `8cc4f9550cbd1094e6ec58919e57787b43d4e0a2`.
  Its parents are upstream `33b316894006b3190723792d8dd5087f01f33c3a` and platform `45f5264a895f676f27a1e847ae20c969a5ced285`.
  This is not the local packaged tree; packaged acceptance does not cover its additional upstream changes.
- Both tiers used Console source `ba0673707c5c76b221124e1b805e0625ac589b75`.
  The packaged tier used the same non-release index recorded below:
  `ghcr.io/opensdlc-dev/managed-agent-console@sha256:a6a7285c3aef10bd12f62d0c1fb51a1b878e654b4c09416af0891833941b4987`.
  Native CI consumed source, not that image.

**Fresh packaged execution.** Actual local `linux/arm64` builds succeeded for both images:

| Image | Local image ID |
| --- | --- |
| Server | `sha256:2a591c1f8367665072c4b191c631bd9b852f5f7f2c6ba45099104c5b3bb3ea2e` |
| Gate | `sha256:53bef3c8b6cf2e73f4036ded0c8eff5f7cd4a5905cc95cb7bfd4ab58f8af1c5a` |

Build cache was used and revision labels were absent. These receipts do not establish reproducible builds or supply-chain certification.
The fresh 12-service stack passed browser setup, sign-in and both owner forms; one-time key reveals stayed in memory.
`ant` v1.42.0 used source `46211ed98946c02aaf803d40404d3e697d0dd8b9` and SDK v1.82.0 for 24 calls with both headers.
They returned 10 HTTP 200, 12 HTTP 401 and 2 HTTP 403. Four separate terminal-reactivation attempts returned 400, making 28 assertion rows.
Role withdrawal/restoration, key inactivity/reactivation and owner removal/archival behaved as expected; restoring an owner did not restore archived keys.
Browser errors, observed browser credential headers and blocked external requests were zero for this run, not a reclassification of earlier observations.

The configured synthetic model target recorded `modelRequests=0` before and after, on the same counter boot without restart.
This is not a whole-machine egress measurement. Exact-ID cleanup confirmed removal of 12 containers, two networks and eight volumes.
All 24 per-invocation CLI configuration directories and the generated environment file were removed.
The combined local receipt confirmed 214 recorded original process groups were gone.
The 23 baseline containers, eight networks and 436 volumes retained their identities, including volume creation identities.
The Go-gate observer did not capture every short-lived Docker API creation or baseline Kubernetes pod UID.
These receipts establish cleanup of identified resources, not all resources the gate created or whole-machine cleanup.

**Completed native CI.** The main suite passed **19/19** tests with one worker.
It includes real browser/SDK flows and simulated dispatch/safety controls, not 19 full browser journeys.
The five business flows covered password/setup, OIDC, Unicode-password/throttling, owned-key isolation and SDK actor/current-authority checks.
The privacy control's three intentional child failures belong to a passing parent, not main-suite failures.
The platform source pins SDK v1.70.1; the CI log does not attest to the runtime SDK version.
The native `noModels` panic guard is not a numeric model-request counter.
CI ran on a hosted runner and did not upload detailed resource-creation receipts; no fresh local native build or cleanup is implied.
Neither final tier repeated the earlier mixed-receiver or fidelity checks below.

**Evidence limits.** A prior full pin scan read protected tracked settings; that access was disclosed.
No protected-files-unread or whole-machine privacy attestation follows from these checks.
Verifier execution used the session-selected `gpt-6-astra/xhigh`, not the repository-default Fable backend; global model/settings provenance was not certified.
Delivery remains tracked in [PR #1041](https://github.com/OpenSDLC-Dev/managed-agent-platform/pull/1041).
This record does not claim final documentation-commit CI, resolved review threads or a platform merge.
Plan 69 remains in progress, with no release until slice 7.

## Plan 69 slice 3 paired local client acceptance

Two local client tiers passed independent verification against platform
`20c488c617a4a5844ee2e6538ee10b6e4581f672` plus seven uncommitted CI/pin changes.
This identifies the tested candidate, not a final delivery commit.
[Console #254](https://github.com/OpenSDLC-Dev/managed-agent-console/pull/254) merged source
`ba0673707c5c76b221124e1b805e0625ac589b75`. Its scanned multi-architecture
[main publisher run](https://github.com/OpenSDLC-Dev/managed-agent-console/actions/runs/43531007273) produced
`ghcr.io/opensdlc-dev/managed-agent-console@sha256:a6a7285c3aef10bd12f62d0c1fb51a1b878e654b4c09416af0891833941b4987`.
Both architecture revision labels matched that source. Compose and Helm pin this index;
the executable `native-console` CI job pins the same source. This was not a release publication.

**Published-image Compose and real `ant`.** A fresh 12-service stack used the published
Console and actual platform and storage services. Browser setup, sign-in and human and
active service-account key forms passed; once-only raw reveals stayed in memory.
`ant` v1.42.0 used source `46211ed98946c02aaf803d40404d3e697d0dd8b9` and SDK v1.82.0.
Both owners used `--api-key-stdin` and `--auth-token-stdin` with an explicit loopback URL,
`limit=1`, `max-items=1` and a fresh empty configuration directory per invocation.
The matrix contained 24 CLI calls and four separate terminal-reactivation attempts, or 28 assertion rows:

- All four initial owner/header combinations succeeded. The CLI totals were 10 HTTP 200, 12 HTTP 401 and 2 HTTP 403.
- Next-request demotion and role restoration, inactivity and reactivation, and owner removal or archival produced the expected refusals and recoveries.
- Restoring owners did not revive archived keys. All four terminal-reactivation attempts returned 400.

The configured synthetic model target recorded `modelRequests=0` before and after the
full flow, with the same counter boot and no restart. This is not a whole-machine egress measurement.

**Pinned-source native browser and SDK.** The actual `test:e2e:native` run built Next
and passed all 19 tests, with no failures or skips. These include browser/SDK flows
and simulated dispatch/safety controls, not 19 full browser journeys. The platform SDK remained v1.70.1.

- Both owners and headers retained selected-key `api_actor` attribution, checked through independent cookie reads, and the redacted, deleted, basic and full-empty contracts.
- Current-authority and key-lifecycle assertions passed; developer Memory redaction returned 403. Browser credential-header observation was empty on the tested local origin.
- Principal replacement cleared private/resource caches and closed the original two SSE connections while the old server session remained valid. Pending logout exposed no previous identity's cached data.

The privacy negative control deliberately failed three assertions under a passing parent test;
its summary recorded no secret writes or leaked artifacts. Model use would panic through
`noModels`, with vendor credentials removed. This is a fail-closed guard, not a native request counter.
This run did not repeat the earlier mixed-receiver matrix below.

Both tiers confirmed their recorded original processes, groups and owned fixtures were gone.
Baseline containers, networks and volume identities remained unchanged. Setup inputs,
the packaged environment file and all 24 CLI configuration directories were removed. Sampling cannot certify every short-lived
descendant; these checks are not whole-machine cleanup or private-artifact attestations.
The independent Go gates passed at 91.76% coverage for the packaged run and 91.77% for the native run.
At this checkpoint, hosted CI, final dual review, the platform PR, review-thread settlement
and paired delivery remained pending.

## Plan 69 slice 3 prepublication client checks

On 2026-11-08, model-free native client checks passed independent verification
against platform `158aa61eac22848907880be9a969a19499184941`.
The Console working candidate started at `e9a383a990e7d04682a97b1911b03839a4d097e4`.
These were local source checks, not published-image acceptance:

- Real human and service-account form reveals fed the pinned Go SDK v1.70.1
  through stdin, with both headers. Independent cookie reads confirmed selected-key
  Memory actors and the redacted, deleted, basic and empty-content contracts.
- Role demotion, key inactivity, owner removal and service-account archival refused
  subsequent requests. SQL restoration of disposable owners revived no archived key.
- The pre-change Console failed the explicit-owner assertion. Isolated actor,
  nullable-field, role and key-state mutants failed semantically and passed after restoration.
- Old Console `97d6c9507542517618d69f882fbb19d0fe64b72e` omitted the principal;
  the new receiver still issued an owned, usable key. New explicit-owner forms
  received one 404 from old receiver `d010e68d0d2a6547a71b3d7899f206ab347ac554`, without an unowned retry.
- That old binary refused owned keys on the forward-migrated database. Its human
  unowned issuer failed without a durable key. The no-login legacy Console still worked.
- Installed Chrome walked 27 native surfaces in each theme. Reveal images stayed
  masked. No authenticated-reference fidelity claim follows from these local shots.

Each native runtime removed its recorded processes, container and volumes. Resource
snapshots retained the pre-existing containers, volumes and pod identities. Process
sampling cannot prove that it saw every short-lived descendant.

The separately built `ant` checkout was `46211ed98946c02aaf803d40404d3e697d0dd8b9`:
CLI version 1.42.0, using SDK v1.82.0. Its loopback isolation self-test exercised both
stdin flags with a new empty configuration directory per invocation. This was not
packaged acceptance. The platform SDK pin remained v1.70.1.

At that checkpoint, the Console merge SHA, scanned multi-architecture image, literal platform CI pin
and fresh published-image Compose plus real-`ant` acceptance remained pending.
Those checks did not substitute for the later paired acceptance recorded above.

## Plan 69 slice 2 browser acceptance

On 2026-11-05, acceptance passed for [platform #1016](https://github.com/OpenSDLC-Dev/managed-agent-platform/pull/1016)
and [Console #246](https://github.com/OpenSDLC-Dev/managed-agent-console/pull/246).
The accepted platform commit was `8621734e1ba27b9a34eb99fb101d5dc61d5cb77e`.
[Main CI run 41935201222](https://github.com/OpenSDLC-Dev/managed-agent-platform/actions/runs/41935201222)
reported aggregate statement coverage of **91.75%**. All five jobs succeeded:

- `ci`
- `coverage`
- `helm`
- `terraform`
- `compose`

The controller ran the browser acceptance ladder with the published Console image
and binaries authenticated against the merged platform source.
The pinned verifier independently audited the execution evidence and cleanup without a duplicate runtime.
It reused the main-CI and wire/docs certification, without rerunning builds or the Go gate.
The audit found no product defect.

Ten browser checks passed:

- **Setup and request guards (2 checks).** Administrator setup issued an HttpOnly, SameSite=Lax cookie.
  Session metadata responses forbade caching.
  The control plane and gateway rejected missing CSRF and wrong Origin requests.
- **Principals and authentication boundaries (3 checks).** Native member and service-account pages passed creation and role-change checks.
  Developer password login allowed resource reads but denied member management.
  `/v1` rejected cookies; existing control-plane and gateway key paths remained valid and isolated.
- **Resources and streams (3 checks).** JSON and multipart requests passed; the Silo download matched all four bytes and its filename.
  Original parent and child SSE readers received live injected events without compression.
  Disconnects released database listeners.
  Logout revoked the original session and closed both established streams in **5,876 ms**, within the 15-second bound.
  The old cookie then returned 401.
- **Compatibility and federation (2 checks).** The same published image served the legacy dashboard and both backend-for-frontend (BFF) routes.
  Real Casdoor login completed through the control-plane callback without browser calls to the token endpoint.

Cleanup confirmed these owned resources were absent:

- 13 containers;
- one new shared volume;
- one new network.

The same 23 baseline container IDs remained.
This establishes cleanup of the run's identified resources, not whole-machine cleanup.

Acceptance limits:

- The streams used original `fetch` SSE readers, not EventSource automatic reconnect.
- SQL fixtures supplied thread, event and downloadable-file state, not full agent/tool execution.
- The application entry used development HTTP, not a production HTTPS Secure-cookie deployment.
- Google OIDC/IAP staging, a real Helm installation and paid/live tiers were not tested.
  CI Helm/edge contracts do not establish a real Helm installation.

These limits are not new slice-2 prerequisites.
[Plan 69](./plan/69_principal-bound-auth.md) remains in-progress, with no release until slice 7.

---

## Model gateway credential check and deployment test (#953), run 2026-10-18 — ✅ passed

The owner settled #953's four open questions on 2026-10-18, before any code. A test is written to the ledger, marked as a test. Neither route stores its result. Neither runs on create. The check needs the admin role, as the test does.

**The list-models routes.** #953's keyless probe of 2026-10-17 left three rows unknown: DeepSeek's Anthropic endpoint, and both of Zhipu's protocols. On 2026-10-18 a request with each live-tier key and with a made-up key settled them on the hosts those keys reach, which are the CN ones. The keyless probe was also run again, and it filled two gaps: MiniMax's international Anthropic host, and Moonshot's.

| Profile | Protocol | The tier's key | A made-up key | Recorded |
| --- | --- | --- | --- | --- |
| `deepseek` | Anthropic | 404 | 401 | no route |
| `deepseek` | OpenAI | 200, 2 models | 401 | lists |
| `minimax` | both, CN | 200, 9 models | 401 | lists |
| `zhipu` | OpenAI, CN | 200, 11 models | 401 | lists |
| `zhipu` | Anthropic, CN | 200, 11 models | 200, body `{"code":401,…}` | lists |
| `moonshot` | OpenAI, CN | 200, 4 models | 401 | lists |
| `moonshot` | Anthropic, CN | 404 `url.not_found` | 404 | no route |
| `gitee` | OpenAI | 200, 208 models | 401 | lists |
| `gemini` | Gemini | 200, 63 models | 400 `API key not valid` | lists |

Two rows changed from #953's reading. Gitee lists its public catalogue to a request without a key, but it refuses a bad key, so a check with the provider's key does show that the key works. Zhipu's Anthropic host refuses a bad key with a 200 that holds no list, so a check reads the list, not the status. Without a key, the international hosts of MiniMax, Zhipu and Moonshot answer as the CN ones do. For Zhipu that settles nothing, because Z.ai answers every path alike before it routes, and docs.z.ai shows no models route. No key has listed models on Z.ai. The profile records one value per protocol, so a check on Z.ai is tried on BigModel's evidence; where Z.ai serves no such route, the check reports a 404 as a missing route, not as a bad key. The GLM key lists models on Zhipu's Anthropic host, where every Messages call it makes answers 429, code 1309. A listing does not show that a model answers.

**The smallest chat request.** On 2026-10-18 each chat model of the tier was asked for `max_tokens: 1`, with one user message, directly. Every one answered 200, on both endpoints where it has two. The answers stopped at `max_tokens` or `length`. DeepSeek, Kimi and GLM, which think by default, answered with one token of thinking. MiniMax-M3.1-Flash-Preview answered with `content: null`. Gitee's and Zhipu's embeddings of one short input, and Gitee's rerank of one document, answered 200 too.

**The run.** `RUN_LIVE_MODELGATEWAY=deepseek,minimax,moonshot,gitee,zhipu,gemini go test -run TestLiveProbes` passed all 23 subtests in 18 seconds. Each vendor's check listed models on each protocol its profile records a listing for, with the tier's chat models among them. On DeepSeek's and Moonshot's Anthropic endpoints it answered from the profile, with no status. Each listing refused the made-up key, and the check reported each refusal's status and message. MiniMax's and Zhipu's Anthropic hosts took `limit=1000`. Each of the 17 tests answered 200. Fourteen tested the eight chat models: on the Anthropic endpoint by passthrough wherever the tier's key serves one, and on the OpenAI endpoint through the conversion. Three tested the vectors deployments. Each chat test reported one to four output tokens, and the ledger held one test row for each test. After all the review fixes below, the tier passed again, in 17 seconds.

**Review.** Codex (`gpt-6.1-sol`, `xhigh`) reviewed the branch five times, and `/code-review` (`claude-opus-5-5`, `xhigh`) once. The fixes:

- A vendor's text reached a result unredacted in two places: a check's error type, and the `finishMessage` a failed Gemini conversion quotes. The second also reached a caller's 502, so the conversion's error is now redacted on every attempt.
- A test of a converted attempt reported the error type the gateway converts to, not the vendor's own.
- A vendor that sends one byte at a time kept a test open past its bound, because the stall timeout restarts on each byte. A test is now bounded as a whole, and its credentials are tested at once.
- A refusal cut at its 4 KiB bound was quoted in a test. A key a JSON string escapes is not matched once the cut leaves the JSON undecodable, so a cut refusal is no longer quoted.
- A failure was named the test's timeout by the time it took. It is now named so by its cause, a deadline, and only once the bound has passed. So a whole answer near the bound does not read as one, nor does a client's own timeout that returns before the bound.
- The verifier found a refusal's log line matching a key only as the raw body spells it, which predates this branch. A whole JSON refusal is now decoded before it is redacted, and a cut one is not logged.

Declined, with the evidence:

- A 2xx that holds no message passes a test. Zhipu's Messages route refuses a made-up key with a 401 of type `1000`, under either auth header (probed 2026-10-18). So no vendor of the tier answers a bad key there with a 2xx.
- One handler for the gateway and the prober. It needs a two-phase construction to break the cycle between the admin API and the gateway. The second handler costs a key cache that only probes fill, and a client pool idle between them.
- Atomic probe timeouts. A probe reads them only inside an admin request that the test waits for in full.
- Reporting a timeout for a refusal whose body is still arriving at the bound, which a test now pins. Its status line is already a whole refusal, which is what a call meets: a 502 that tries the next credential.
- Naming the bound by a cause set on its own deadline. net/http's HTTP/2 transport hands back `ctx.Err()` without the cause (`h2_bundle.go`, go1.26.8), and the gateway's own client sets no timeout for the time check to mistake for the bound.
- One `request_id` for each ledger row. The ledger pages by its own id, and `request_id` is not unique. The shared id ties a test's rows to the admin request that made them.

---

## The `session.usage` event and `usage.active_seconds` (plan 68, #432) — archived 2026-10-17, delivered in one PR

#432 registered the reference's session-budget surface at anthropic-sdk-go v1.62.0. Checked on 2026-10-17, the surface was unchanged from v1.63.1 to v1.82.0, and the public docs now define it. The owner chose one slice that day: the `session.usage` event before every session idle, and `active_seconds`, with no price table. Budgets, `list_cost`, `server_tool_use` and `session.budget_reached` stay registered under #432, which stays open.

Review, round 1. Codex (`gpt-6.1-sol`, `xhigh`) found one P3, fixed: the docs said a running session's resource read "as of the last idle", where a reclaim's reschedule moves it too. `/code-review` (`claude-opus-5-5`, `xhigh`, no cap) raised nine findings. Fixed:

- a running session's resource left out its open interval, so a long turn showed no time until it idled; it now adds the interval up to the read, while the stored status is running;
- a running that found an interval open kept it, which no batch this build writes produces; after a close that a replica on the earlier build wrote, that counted the idle that followed, so a running now restarts the interval;
- the clock's columns and the stored usage are read in the append's `FOR UPDATE`, not in a second query;
- migration 0055's comment and the changelog said the upgrade blocks appends; its lock blocks every read of a session too;
- the transition tests' helper dropped every `session.usage` unchecked; it now checks that each sits immediately before a session idle;
- `AppendInTx`'s doc comment now says it returns more events than it was given;
- the plan archives in this PR.

Declined: bumping `updated_at` when the clock moves, because with the open interval counted at read time the rendered value no longer jumps at a write that moves no status; and building the clock's event set from `sessionStatusOf`, because a new session status needs a decision in `sessionClock.step` — open, close or neither — that the built set would not make.

Of the round's 5 behavior mutants, 5 were caught by an assertion.

Round 2. Codex, on the fixes, found no path that runs a running session again without a close, which the restart's premise needs. It raised three findings. Fixed: the render read the rendering host's clock, so two replicas could disagree by their skew; it now reads the database's. Fixed: the render test's bound admitted an open interval counted twice; it now allows only the time its reads took, and 3 render mutants, double counting among them, were each caught. Declined: counting the open interval in the create response, which is built inside the creating transaction, where that interval is the milliseconds since the running stamp in the same request.

CodeRabbit found the migration's events scan ran under the sessions lock. It proposed a batched backfill outside the migration transaction, which needs a job runner the platform does not have. The scan now runs first, into a scratch table, and the lock covers only the update of each session row. Measured on 2,000,000 events over 5,000 sessions, with 0055 the only migration pending: the lock held 4.21 s before and 34 ms after, and a sessions read, an append and a session update all went through during the scan. Both forms gave the same result. CodeRabbit also found a registry entry, the session delegation bound's, that still said `session.usage` is never emitted; it now says the event carries no `budget`.

Round 3. Codex, on that change, found three things, all fixed. The scratch table was temporary, which needs a database privilege a managed role can lack; it is now an ordinary unlogged table the migration drops. The lock claim held only with 0055 the only migration pending: the migrator runs every pending one in one transaction, and 0053's `ALTER` of sessions holds its lock through the scan; the migration comment and the changelog now say so. The render test's bound still admitted double counting after a long stall; a unit test now pins the render's arithmetic on fixed stamps. Two mutants were each caught: the scratch table left behind, and the open interval counted twice, against the unit test alone.

Round 4. `/code-review`, a second pass on the whole PR, raised ten findings. Fixed:

- an idle that found an interval open from before an unseen close counted the gap: a re-idle three days after a binary from before 0055 closed the session added three days. The clock now reconciles with the log's last session-level status event before a batch steps it, one indexed read per batch that carries a status event. An unseen close counts at its own stamp, and an unseen open opens at its own. The backfill now restarts on a running inside an open interval, as the live rule does, so the two agree;
- the usage of an unstamped idle was stamped before the batch's other rows, so the floor lifted the idle to the row before it; the append now stamps the two in order;
- the `AddUsage` fold read and decoded the stored usage a second time; it now reuses the read under the lock;
- the backfill's `UPDATE` rewrote sessions whose values equal the defaults;
- the render repeated the clock's arithmetic; both now call `events.ActiveSecondsAt`;
- comments named "the earlier build", which a later release makes ambiguous; they now name a binary from before migration 0055.

The verifier, on bdc6d40d, found the plan-35 threads entry still said `session.usage` was not built, and that no backfill row tested the SQL clamp; both fixed. Of the 5 mutants on the reconcile and the backfill, 5 were caught.

Documented: a read while running can sit above the value its close settles by the skew between two hosts' clocks. Declined: reading the usage only on the batches that need it, because it rides the row the lock already fetches; folding the clock's `UPDATE` into another, which couples three conditional writes for one tuple version at a turn boundary; and taking the lock before the scan so a lock conflict's retry does not repeat it, which brings back the lock over the scan on every upgrade.

Round 5. Codex, on the reconcile, found it wrong two ways, and it was replaced. An old binary's close followed by its re-idle still counted the gap, because only the log's last status event was read. And no index covers the status-type filter, so the read checked every event since the last status event, under the session lock: for a long multiagent run, every event of the run. Recovering the unseen history in full would need a stored fold position and that same scan. In its place, `TransitionThread` marks a close it emits while the stored status was not running `NewEvent.Restated`, as does the child archive's re-idle. A restated close drops an open interval without counting it, and its snapshot reports the closed sum; `keepLastSessionIdle` keeps one restated only when every idle it merges was. A re-idle after an unseen close no longer counts the gap, at no read. The turn that close ended goes uncounted, as does a running an old binary writes; the changelog says so. Its third finding, that the changelog described the loss too narrowly, is answered by the same rewrite. Of the round's 7 mutants, 7 were caught; the child archive's flag needed a test of its own to be.

Round 6. Codex, on the flag, found no path that marks a real close restated and no merge that carries the flag onto one, and raised two findings, both answered. When an old binary writes both the close and the next running, nothing drops the stale interval and the next close counts the idle between; no cheap signal tells it apart, so migration 0055's comment and plan 68 now name it, with the unseen running's lost turn. The usage and an unstamped idle took separate stamps, so a pause between them had no bound; the idle now takes the usage's stamp, and the snapshot equals the stored value again. The verifier failed 24e73316 on one blocker, the changelog fragment at 1570 bytes over the 1500-byte cap; it is now 1137, with the rolling-upgrade detail left to the migration's comment. It found the rest sound on the frozen tree, and checked both emitters and every copy of a status event for the flag.

**Plan 68 progress summary (archived).** Delivered in one PR: migration 0055, the event in `Log.AppendInTx`, and `usage.active_seconds` on the session resource.

## A status the image's startup chose is no answer (plan 67, #942) — archived 2026-10-17, delivered in three PRs (#946, #947 and this close-out)

#941 fixed the one case that destroyed data, the repository presence probe, and left the rest to #942. The owner settled three questions on 2026-10-16, before any code: every exit-status script runs framed; a tool call answers a tool error; and an exec that returned no status is a transport fault, where one that returned a status with no frame had its script ended by the startup.

**#946, the sandbox layer.** Codex (`gpt-6.1-sol`, `xhigh`) reviewed it four times, and `/code-review` (`claude-opus-5-5`, `xhigh`) twice. One reversal is worth keeping. A daemon-side reclaim of a rename the startup kept from answering was built, and then dropped after a later Codex pass: a status of 0 to 128 does not prove the rename stopped, since a startup can run the script in the background, and a killed subshell with a TERM trap exits 0. A Docker rename the startup kept now sheds with the sandbox user's `rm` alone, as any exec error. Four `/code-review` findings were kept, with reasons in the PR: a capped stdout is checked before the begin line, since a status script prints only marker lines; `ExecStatus` did not yet read `TimedOut`, since no caller in that PR passed a deadline; an unframed status past 128 is a tool error, since a fault would loop a startup that kills its own shell; and the failure path copies a bounded buffer once. The verifier (`claude-fable-5-1`) passed 259c7891 with two notes, both fixed, with `make verify` green at 91.60% coverage. All 25 behavior mutants were caught.

**#947, the toolset.** The verifier passed d9149ff1 and then fb1fe88c, each with notes, with `make verify` green at 91.59% and 91.58%. Codex found one P3 on the first pass, a security-guide list that still named the install's output as relayed "banner and all", and nothing on the delta. `/code-review` raised twelve findings, no correctness bug among them, all answered. The one that mattered: a deadline that killed an install step after its begin line was untested, and a mutant that honored the deadline only before the begin line survived; under it, the timeout reads as a lost answer, which the executor reclaims. One measurement is recorded nowhere else. On Kubernetes, a startup that ends an exec ends the exec's wrapper, which then writes no exit record, so the error names the missing record's 137 whatever status the startup chose.

**The close-out, the executor and worker callers.** A checkpoint's restore, the package install, a repository's extraction and the memory sync's removals run through `ExecStatus`, and so does the worker's withdrawal after a 404. A memory store whose marker read the startup ended is neither landed nor synced for the pass. The restore keeps plan 24's crash rule: its failure leaves the marker ready and fails the sandbox's setup, which the lease retries — without end on an image whose startup ends every shell, as for any restore that cannot succeed. Before, a startup's `0` consumed the checkpoint with nothing restored. Each of the four scripts and the marker's two reads has rows on a fake that forges the startup's answer without running the script: a `0` for each, and a refusal for the install and the extraction. The install's size check has a boundary test.

Review, round 1. Codex (`gpt-6.1-sol`, `xhigh`) found two P2 defects and two P3, all fixed:

- the install's size check still measured the command with the preamble alone, so a list within the frame's 300-odd bytes of the limit faulted at the exec, which the lease retries without end;
- the materializers read the marker before the new guard, so a store whose every file the agent removed was claimed as fresh, and its memories pulled back;
- the security guide claimed every relayed output came from inside a frame;
- this record claimed a row for the withdrawal, which has none.

`/code-review` (`claude-opus-5-5`, `xhigh`, no cap) raised ten findings, Codex's two P2 among them. Fixed besides: a timed-out run's output now carries nothing from outside its frame, where a killed install relayed the frame's begin line in its `session.error`; an extraction whose answer was lost after it began is read from the `.git` stat, as one the startup kept from answering is, where a checkout that landed was reported as a failed clone; a stale comment on the extraction's occupied status; the guide's claim that a repository never lands and its silence on the restore's retry; and the fake's bookkeeping. Declined: stopping a sync on every marker that cannot be read, which the memory sync makes pull-only on purpose, as `TestASyncLandsOnlyADirectoryWithNoMarkerAtAll` pins; one helper shared by the two fakes, which already mirror each other field by field; and a terminal answer to a restore the startup ends, which decision 7 and the crash rule settle as a retry.

Round 2. Codex, on the fixes, found no defect and one P3, fixed: the guide's exception for raw output named only a removal the startup ended, where one whose output was lost on its way logs the same.

Of 13 behavior mutants, 12 were caught. The survivor makes the withdrawal unframed again, and is equivalent in state: that status only chooses a log line.

**Plan 67 progress summary (archived).** Delivered in three PRs. #946 landed decisions 1 to 6 and 8 at the sandbox layer, and brought forward the callers of `StartupOutputError` and the bash tool's `done` marker. #947 landed the ripgrep install and the deadline rule. The close-out landed decision 7 for the scripts the executor and the worker run, and closes #942.

## The git host's failures that go-git hides (plan 66, #940) — archived 2026-10-17, delivered in one PR

#939 made a failed clone's `session.error` name whose fault it was, and left #940 open for the host failures go-git keeps too little of. A fixture behind `git http-backend` measured nine of them with go-git v5.19.2 before any code, and review added two. go-git took an empty pack response, or one cut after its headers, for "already up to date", so the checkout then blamed the caller's ref (`checkout`). The rest read `internal`. The owner settled the one open question on 2026-10-15: the host's in-band messages read `network`, all of them, with no split by their text.

Tests came first. The first fixture rows failed with the measured reasons before any wiring, and each row added in review failed on the code before its fix.

Review took eleven rounds. The first ten each ran the verifier (`claude-fable-5-1`), Codex (`gpt-6.1-sol`, xhigh) and `/code-review` (`claude-opus-5-5`, xhigh, no cap); the eleventh, after a round whose reviewers found only narrow cases, ran the verifier alone. The verifier passed every round with findings: `make verify` at 91.56%, 91.57%, 91.56%, 91.58%, 91.57%, 91.55%, 91.55%, 91.55%, 91.56%, 91.57% and 91.55%, with the before and after table reproduced on both code states in the first two rounds. Codex raised five findings, then two, one, one, two, two, one, one, one and two. `/code-review` raised ten, ten, twelve, twelve, ten, nine, ten, fifteen, eleven and six.

- **Round 1.** The lazy install raced go-git's unlocked protocol map, so the transport moved to package init. A redirect's and a refusal's body were recorded as the host's failure. A recorded failure overrode the caller's ref, so `fetchCommit`'s rulings gained a mark. A local read failure that go-git flattened into its decode text read `network`. The context's error joined over the host's typed words. Three sideband and pack refusals still read `internal`.
- **Round 2.** `cloneFailed` did not see a local error inside go-git's `UnexpectedError`. The mark named a refused proxy's error a second time. No test pinned that the deadline and cancellation keep their reasons over a record. One subtest could not fail, because it did not POST to an upload-pack path.
- **Round 3.** A local failure after a host's that go-git read past lost its type. Nothing tied a recorded failure to the error the clone ended with, so a failure go-git read past could turn an unrelated `internal` into `network`. The mark moved to where the failure ended the clone.
- **Round 4.** Both reviewers found that the record kept only the first host failure, so one that go-git read past hid a later empty pack. `/code-review` named the cause: every round had found another way that a record kept beside the clone failed to match the error go-git returned. The transport now marks a failed read where go-git reads it, and go-git returns the mark with the clone's error. The record, the matching and the commit mark went away. One side effect is in the changelog: a ref advertisement's `ERR` line that quotes the deadline as it passes reads `network`, not `timeout`.
- **Round 5.** Codex found that a deadline passing after the host's marked failure turned it into `timeout`. It also found that a typed `ERR` line in this executor's words read `internal`, which the verifier found too. `/code-review` found that an empty pack response read once the context was done slipped back to `checkout`, and that fixture rows with no expected text could not fail. A comment beside the clone now names the endpoints go-git refuses, and plan 66's decisions say only the decision and the alternative it beat.
- **Round 6.** Codex found two more ways a host's own text could carry a mark's words: an HTTP/2 GOAWAY's debug text that quotes the deadline, once go-git flattened the mark, and one that quotes this executor's mark. The transport's mark is now the first mark in a message (`transportMark`). `/code-review` found that the transport left unmarked any failure once the context was done, not only the context's own error, and that a pack band that carries no pack arrives typed. The package doc now names the process-wide install.
- **Round 7.** The verifier and `/code-review` found the same case on the request's side: a request that failed with the host's GOAWAY quoting the deadline read `timeout` once the deadline passed. A failed request keeps the context's error by its type, so the context's error no longer joins one (`requestFailed`). `/code-review` found that no test covered the https install, which every real clone uses, and that the transport and the reason disagreed on a context's cause; the clone's context sets none, and the transport now reads only its error. Codex found a deadline subtest that could pass before the body's read began.
- **Round 8.** `/code-review` found that a request the host's GOAWAY failed, quoting this executor's mark, read `internal`; the transport marks only a body's reads, so a failed request now carries no mark. It also named the cause behind rounds 5 to 7: the context's error joined by its text, and each round had added an exception for the host's words that quote it. The transport now marks a read the deadline or a cancellation ended (`errContextRead`), and the context's error joins only where that mark comes first; `hostDecided` and `requestFailed` went away. A host's message that quotes the deadline as it passes now reads `network`, which the changelog says. Codex found an https test that an unmarked client would pass.
- **Round 9.** Codex found that a host's `ERR` line carrying the context mark's words read `timeout` once the deadline passed; go-git keeps that line typed, so the host's typed words now carry no mark. `/code-review` found that round 8 dropped the join's guard for this executor's own failure, so a spool file named with the mark's words read `timeout`; the guard is back. A read the context's cause ended, which HTTP/1.1 returns in place of the context's error, is now marked the context's too. A fixture clone now covers a deadline and a cancellation that end the pack response's read.
- **Round 10.** `/code-review` found that a 401, 403 or 404 whose body carried the context mark's words read `timeout` once the deadline passed; go-git refuses those with a sentinel and the body's text, and the transport never marks a refusal's body, so they now carry no mark. It also found that the fixture clone's 1.5-second deadline had to outlast the CGI ref advertisement; the context now ends half a second after the host sends the pack response's headers. `transportMark` and `isLocalError` answer no for no error again.

Declined, with the reasons given on the PR:

- a connection-level transport that keeps go-git's `*http.Transport` type, because under TLS it cannot see a response's body;
- forwarding `CloseIdleConnections`, which nothing calls;
- reading a decode refusal of a valid response go-git cannot parse as `internal`, which #939 had already decided against for pkt-line refusals;
- telling this executor's failed read from a host's `ERR` line with the same words, which no text can (documented beside `isLocalError`);
- reading every object a branch clone misses as the host's, which decision 1 leaves out with a pack that is corrupt past its signature;
- anchoring a mark's words to the start of a wrapped error or to go-git's decode prefix, which needs every go-git site that formats a message with `%s` listed, and misreads one missed; what it would stop needs a host to send a mark's exact words (plan 66 decision 3);
- dropping the oversize-packet arm, which a host that offers only plain side-band reaches;
- folding #939's `emptyRefs` and `packPage` fixture flags into the new hooks;
- a random token in each mark's words, which would make the marks unforgeable but sit in every logged clone error (plan 66 decision 3);
- installing the transport from each binary's `main` rather than as the package initializes, which adds a step each binary can forget;
- one fixture shared across the fixture rows, which cost 0.03 to 0.05 seconds each;
- blaming this executor, not the host, for a body's read failure that no type names, which needs this executor to close a connection it never closes;
- reading an empty pack response to a commit fetch as the caller's, a refusal git's protocol does not have (plan 66 decision 5);
- splitting the branch clone into a fetch and a checkout, a redesign of the clone path that #939 had decided against;
- reading the other streams' "force closed" error on a shared HTTP/2 connection as this executor's when one stream's write failed locally, because a host's reset during a write gives the same text;
- a context cause that is itself a failed request, which nothing sets;
- a narrow errno check in the transport in place of `isLocalError`, which would drift from it.

The final code's 41 mutants were each run in a scratch copy. All 40 that compile failed a test by an assertion, and the 41st, which does not compile, was the sanity check.

## Model gateway live tier: Moonshot, Zhipu and Qwen3-VL-Embedding-8B (#903), run 2026-10-14 — ✅ passed

The user put a Kimi key (`KIMI_API_KEY`) and a GLM key (`GLM_API_KEY`) in `.env`, for the vendors' Anthropic endpoints, and the Gitee key's resource package now covers `Qwen3-VL-Embedding-8B`.

**The keys.**

- The Kimi key is the CN site's. `api.moonshot.cn` answers it, and `api.moonshot.ai` answers 401. It lists `kimi-k3`, `kimi-k2.6`, `kimi-k2.7-code` and `kimi-k2.7-code-highspeed`; the tier runs the first two.
- The GLM key lists models on BigModel and on Z.ai. Every Messages call on either Anthropic host answers 429 `rate_limit_error`, code 1309, naming an expired GLM Coding Plan. Zhipu's GLM-5.3 guide explains it: an account that ever subscribed to the Coding Plan, expired included, calls the model API on the OpenAI Chat Completion protocol only. The key works on BigModel's OpenAI endpoint, billed to the account. The user chose to run Zhipu's chat there, without waiting for its Anthropic endpoint. The tier runs `glm-5.3` and `glm-5.3-flash`, which think whatever they are asked.

**Kimi, asked directly.** Each row below is three asks, unless a 400 ended them.

- Thinking comes back unsigned, whole or streamed: the block starts with an empty signature, and no `signature_delta` follows. Both models answered a tool loop continued with that thinking, without it, and with a made-up signature. So the gateway's rule, that an unsigned block names no producer and goes back to no upstream, costs Kimi nothing.
- A `search_result` in a `tool_result` gets a 400: "cannot unmarshal string into Go struct field ContentBlockParamUnion.content.source of type anthropic.ImageSource". The profile now flattens it.
- `count_tokens` on the Anthropic host is a 404 `url.not_found` in Kimi's own envelope. The gateway relays it.
- `stop_sequences` and Chat Completions' `stop` are honored. The Messages answer says `end_turn`, not `stop_sequence`.
- `thinking: {"type": "disabled"}` is honored by both models on both endpoints: no thinking in 6 of 6 answers each, where every answer with thinking enabled thought. So the profile refuses it on neither.
- The CN site documents `https://api.moonshot.cn/v1` as its OpenAI host, which the profile lacked.

| Field (Messages · Chat Completions) | `kimi-k2.6` | `kimi-k3` |
| --- | --- | --- |
| `disable_parallel_tool_use: true` · `parallel_tool_calls: false`, two timezones asked at once | two calls in all 12 answers, thinking on and off | two calls in all 12 |
| `tool_choice` `any` · `required`, a fun-fact question | thinking on: Kimi's 400; off: a call in 6 of 6 | a call in all 12 |
| `tool_choice` `tool` · a named function | thinking on: Kimi's 400; off: a call in 6 of 6 | thinking on: Kimi's 400; off: **no call in 6 of 6** |

The gateway now refuses what Kimi ignores: `disable_parallel_tool_use` and `parallel_tool_calls: false`, and on `kimi-k3` with thinking disabled a named tool or function. The rest passes through.

**Zhipu's OpenAI endpoint, asked directly.** Each row is three asks of each model:

| Field | `glm-5.3` | `glm-5.3-flash` |
| --- | --- | --- |
| `parallel_tool_calls: false`, two timezones asked at once | two calls in all 3 | two calls in all 3 |
| `tool_choice` `required` or a named function, a fun-fact question | no call in all 6 | no call in all 6 |
| `tool_choice` `none`, a question asking for the tool | no call in all 3, each saying it has no tools | **a call in all 3** |
| `stop: [" 5"]`, counting to ten | an empty answer in all 3, finished `stop` | empty in 2, "1 2 3 4" in 1 |

BigModel's chat-completion reference lists `auto` as `tool_choice`'s only option, and defines no `parallel_tool_calls`. So the profile now refuses `parallel_tool_calls: false` and, where the request offers a tool, every `tool_choice` but `auto`, except `none` on `glm-5.3`, which honored it. The empty answers suggest that the stop sequence also stops the reasoning, which counts to five first. `stop` is honored, so it passes through.

**Zhipu's embeddings, plan 59's open question 1.** `embedding-3` accepts `encoding_format: "base64"` and answers in floats, as Gitee does. The OpenAI Python SDK keeps a float array as it is, so the gateway edits nothing. Zhipu's vectors for one input vary from call to call by up to 2.4e-4 a value (cosine 0.999999), whatever the encoding: two float asks in a row agreed in one probe and differed in the next. The tier compares them within 1e-3. Zhipu's `rerank` model answered 200 with `results: []` for three documents; the issue does not cover rerank, so this was not pursued.

**Gitee's `Qwen3-VL-Embedding-8B`** answers one vector for each input, 1024 values each: two for a text and an image, three for a text and two images. Past 1000 inputs it gives the same 400 as before. So the knowledge-base client's multimodal health check, one text and one image, now gets the two vectors it asks for.

**The run.** `RUN_LIVE_MODELGATEWAY=deepseek,minimax,moonshot,gitee,zhipu` passed every test it ran in 233 seconds: 186 tests and subtests passed and none failed. Each of the eight chat models had its Chat Completions refusals asked, of the gateway and of the vendor directly. The run before it failed one `MiniMax-M3.1-Flash-Preview` round trip on MiniMax's own 529 `overloaded_error`. Gemini was not named and skipped. On Moonshot:

- Each model's round trip got one unsigned thinking block and sent none back.
- `count_tokens` relayed Kimi's 404.
- The cache sums held: 87 input and 3328 written, then 87 input and 3328 read.
- The converted routes, Messages and Responses, sent Kimi its own reasoning back.
- The brain's passthrough loop stored no thinking to replay, and its converted loop sent its one block back after the `system.message` and was answered.

On Zhipu, every row reached its OpenAI endpoint and passed: Chat Completions with its refusals asked directly, the conversion, Responses, and the brain's converted loop. The rows of the Anthropic endpoint left Zhipu out, and a run naming Zhipu alone skips them.

An earlier run of Moonshot alone found two of the tier's own assumptions wrong, and both are fixed. A model list of one alias has no second page. A prompt read whole from the cache counts no `input_tokens`.

**Mutants.** Twenty-four mutants of the profile's new guards, each in a scratch copy injected with `go test -overlay`, were all caught by the unit tests, each by a failing test rather than a failed build. They dropped the flattening, each new Chat Completions hook, Moonshot's parallel check on each endpoint, each of the three conditions of each `kimi-k3` refusal, Zhipu's parallel check, its tools gate, and its `none` exception for `glm-5.3`. They widened the `kimi-k3` match, the thinking check, and the `none` exception to every model. They made the `kimi-k3` and `glm-5.3` matches case-sensitive, matched `glm-5.3` as a prefix, and counted an empty `tools` list as a tool. And Zhipu's `tool_choice` check was made to refuse `auto`, to refuse `null`, and to refuse `required` alone. A mutant that does not compile proved the overlay was read.

**Gemini.** #903 had taken on plan 62's Gemini generation rows, which wait on a key that can pay: the Gemini key answers every billable call 402. On 2026-10-14 the user dropped those rows, so the PR this section records closes #903. The gateway's Gemini protocol stays, and so do the live tier's free `countTokens` rows.

## Skills discovered in a mounted repository (plan 65, #921, #581) — archived 2026-10-14, delivered in three PRs (#931, #933 and this close-out)

The owner settled four questions on 2026-10-14, before any code. Discovery runs before the first request. Both skills blocks take the recorded XML template, which brought #581 into the plan. Nested skills are discovered on `read` too. Repository skills are trusted as the reference trusts them. Two recordings were the ground truth: the 2026-09-03 attached-skills block, and managed-agents-wire-recordings#23's repository lists. managed-agents-wire-recordings#26 asks for the four points they leave open.

In #931 and #933 the verifier ran on `claude-opus-5-5` by override in every round: its pinned model's quota returned HTTP 429 each time. Codex ran `gpt-6.1-sol` at `xhigh`, and `/code-review` ran `claude-opus-5-5` at `xhigh` with no cap.

**#931, the template.** The verifier passed it with findings, with `make verify` green at 91.51% coverage. After our lead, the block was byte-identical to the recording over 1,729 bytes. Codex raised five P3 findings and `/code-review` eleven. One reversal is worth keeping. Codex asked to escape the skills root, so that a hostile workdir could not forge a tag. `/code-review` showed that this gave the model paths that do not exist (`/home/o'brien` became `o&#39;brien`), and the workdir is operator configuration, so paths went back to verbatim. Declined:

- escaping control characters, since nothing parses the block as XML;
- a test of the brain's `EXECUTOR_WORKDIR` read, which is `cmd/` glue and was run on the real binary instead;
- the brain refusing every workdir the executor refuses;
- the executor persisting its workdir for the brain.

All 9 of my mutants were killed. The verifier's 10 left one survivor, the apostrophe's escape, which a test then pinned.

**#933, root discovery.** It took five rounds.

- **Round 1.** The verifier failed it on two blockers. An image's `BASH_ENV` banner became part of the first skill name, so the listing now runs framed. A new brain with an old executor held one session 36 times in 20 seconds, so the brain now holds a session once. Codex found four P2 and three P3 defects, among them a claimant that lost its lease publishing its scan, and a symbolic-link `SKILL.md` announced though a read refuses it.
- **Round 2.** `/code-review` raised 17 findings. The record moved into the settle transaction: it had read the lease under the keeper, and locked `work_items` before `sessions`. It became per repository, with whole scans only. The listing turned off the image's glob options and globs in byte order. Declined: a bound on the list's total size (500 skills of 1,024 characters at most), a fresh list after a re-clone (the reference scans once), one read per `SKILL.md`, a wake before the whole run ends, a sandbox that never provisions, scanning when no agent has `read`, and one more session read per turn.
- **After the PR opened.** The Codex bot found that a `BASH_ENV` running `set -f` made the listing expand nothing, and the empty scan was recorded for good. The listing now runs `set +f` and unsets `GLOBIGNORE`, and then `GLOBSORT`, which bash 5.3 adds. That last line was proven by hand on `bash:5.3`, because the gate's bash is 5.2. The outputs harvest and the `glob` tool share the `noglob` exposure on main, and are left to a follow-up.

36 of 37 mutants were killed. The survivor ignores a failed record write inside the settle transaction, and is equivalent: a failed statement aborts the transaction, and the commit then fails.

**The close-out, nested discovery.** Acceptance on Docker, against a fixture checkout laid out as the recording's, with reads in one run and in later ones:

- a read of a file two levels down recorded the two skills on its path, nearest first, and none of the root's;
- a `write`, and a read that failed, recorded nothing;
- a later read below the same directories recorded only what its thread had not been told, a skill another tool wrote in the same run among it;
- a child thread was told on its own;
- a mount whose clone failed announced nothing, though the agent wrote a skill under its path;
- the cap held both ways: root skills recorded before a read left it room for one, and nested skills told before a root scan left that scan room for one.

After the reviews' fixes, each of 53 guards was broken on its own in an overlay copy, and a test failed for 50. The other three are equivalent: a loop's early stop that only spares a warning; the brain's type test on a mount, which its URL test already covers, since only a repository carries a URL; and the brain's skip of the query when nothing is mounted, where its filter would drop every skill anyway. A first run, before the reviews, left two survivors, and each gained a test.

Review hardening, the close-out. The verifier's pinned model returned HTTP 429, so it ran on `claude-opus-5-5` by override; a run on the first commit was stopped when the reviews below changed the code, and it ran again on the fixed tip, af315e09, and passed it with findings, with `make verify` green at 91.53% coverage. Codex (`gpt-6.1-sol`, `xhigh`) found two P2 defects and one P3, all fixed:

- the cap held one way only: a root scan that landed after a thread was told of nested skills could take that thread past 500, so a root scan now leaves out what the most-told thread was told;
- a nested listing the output cap cut short counted as whole, and its farther directories were kept as empty for the run; it now records nothing and is not kept;
- the listing named every directory on the path, so its command grew with the path times its depth, and a deep path passed the sandbox's command cap on every read; the script now walks from the nearest directory up to the last and names only those two.

`/code-review` (`claude-opus-5-5`, `xhigh`, no cap) raised nineteen findings, two of them Codex's first two.

- **Fixed (seventeen):** the two Codex also found, above; nested lists take the repository list's conditions (a cloud session, `read` on, a repository still mounted), which also spares sessions with no repository a query each turn; the executor passes over a record that does not decode, as the brain does; only checkouts the run found present are scanned, so skills the agent wrote under a mount whose clone failed are not announced; the innermost mount holding the file is its checkout; a tool other than a read clears the run's listings, so a skill it made is found by the reads after it; the lead no longer says "that file", since a turn's lists all follow its results; a thread at the cap lists nothing more, which ends a warning per read; the root scan's warnings name the resource again; the room is computed rather than kept; the read tool reports the path it read, so the executor neither parses its input again nor names it; and four docs and test-name corrections. The query the conditions spare and the conditions themselves were two findings.
- **Declined (two):** one listing per read below a subdirectory, which decision 5 requires and the run's cache keeps to one per directory chain; and one query helper for both sides, which need different shapes, with no package both use for queries that owns the table.

The second round. Codex's second pass found no P1 or P2 defect and one P3, fixed: the root scan's room counted a row of any JSON array, though the executor and the brain pass over one that does not decode as skills, so a hand-written row could leave a root scan no room for good. The room now counts what decodes, by location, through the decode the executor's dedupe uses. The verifier's findings, all fixed:

- no brain test told a child thread of its own read's skills, so a turn given the primary's rows passed; a child thread's turn is now run;
- the registry cited the scan's directory function by an old name;
- the innermost-mount test listed its inner mount last, so the last match passed for the innermost; it now lists one inner mount before its outer mount and one after, so neither the first nor the last match passes;
- the counting mismatch Codex found.

The ten mutants of the code the second round changed, the verifier's two survivors among them, were all killed. The verifier then passed the round, scoped to its commit, 2c3ca60b, with findings, on `claude-opus-5-5` by override, and `make verify` green at 91.52% coverage. Its own mutant of the session filter in the executor's query survived, a gap the commit inherited, and a test with a second session now kills it. Two of its notes are left as they are: the brain query's thread filter is equivalent, since a thread's replay reads only its own rows; and a row that decodes with no locations counts one for its thread, a row the executor never writes.

**Plan 65 progress summary (archived).** Delivered in three PRs. #931 landed decision 1: the recorded template for the attached block and absolute cloud locations, closing #581. #933 landed decisions 2, 3, 4, 6 and 7: the hold before the first request, the scan of each checkout (migration 0053), the repository list and the trust note. The close-out landed decision 5, nested discovery on `read` (migration 0054), and closes #921. What the recordings leave open is registered and tracked on #78, and managed-agents-wire-recordings#26 asks for it.

## Repository mounts rooted under /workspace (plan 64, #922) — archived 2026-10-13, delivered in one PR

The rooting rule waited on a recording. The owner chose to record the edges the 2026-09-03 probes left open rather than infer them, and managed-agents-wire-recordings#22 and #23 recorded them the same day (`2026-10-13-repo-mount-skills`). One finding reversed #584, merged the day before: the reference accepted a repository at `/workspace/skills` beside an attached skill, and the two shared the directory. Asked again with that evidence, the owner chose to share it too.

Tests came before code. `TestSessionRepoMountPathRootsUnderWorkspace` failed on the literal-path code at its first row (`/tmp` reserved). `TestRepoSharesTheSkillsDirectory`, on a Docker sandbox, failed in two steps: with the skills clause gone and the old order, both mounts lost the skill on the first pass; with repositories first, the `/workspace/skills/pdf` mount, whose checkout brings a `SKILL.md` of its own, still lost it on a re-clone, because the sentinel's probe found that file. Dropping the sentinel after such a clone made it pass.

Each guard of the code as merged was then broken on its own in an overlay copy, and a test failed each time (36 of 36):

- the rule: a string-prefix match on `/workspace`, no `workspace/` strip, no climb refusal, a climb read as any name led by two dots, no default for `/workspace` itself, and rooting before cleaning;
- the refusals: the session's words on a deployment, an over-long path quoted in them, no bound on a deployment's stored spelling, and an ancestor refusal naming the rooted path;
- the executor's order and drop: skills written before repositories, a drop in a run with no skills, no drop, a drop in its own exec before the clone, a drop before the unpack, a drop between the old tree's removal and the move, a drop after the move, a checkout's own `.materialized` left in the staged tree, a skill-free checkout's own `.materialized` removed, and a drop only at the skills directory itself;
- the executor's guard: no sentinel refused, only the exact sentinel refused, the files sentinel unguarded, a path below a staging directory admitted, no platform directory refused, each of `/workspace`, the uploads and the outputs directory left out alone, only the platform directory itself refused, and a path beside one refused;
- the checkpoint: no `/workspace` root beside a workdir elsewhere, a workdir below it captured as a second root, its sentinels kept there, and every root's sentinels stripped;
- the sandbox: `/workspace` left out of the read-only root's writable paths, and mounted after a workdir below it.

Review took seven rounds. Each ran the verifier (`claude-fable-5-1`, xhigh; from round 3 on `claude-opus-5-5` by override, the pinned model's quota spent), Codex (`gpt-6.1-sol`, xhigh) and `/code-review` (`claude-opus-5-5`, xhigh, no cap).

**Round 1, on the first commit.** The verifier passed it with findings, after `make verify` (91.49% coverage) and a live control plane that echoed every recorded input byte for byte. Codex found three defects and `/code-review` fifteen findings, the two overlapping. Fixed:

- **The sentinel dropped after the clone.** An executor that died between the two left the checkout's `SKILL.md` vouched for, and the skill lost for good. The drop moved before the clone, and in round 2 into the extraction.
- **A drop in a run with no skills**, which removed a checkout's own tracked `.materialized`.
- **A mount at the sentinel**, which made every pass rewrite every skill. The executor refuses one at or below it.
- **`/workspace` unwritable** under a read-only root with the workdir configured elsewhere, so no repository could land.
- **Refusal words:** a deployment's ancestor refusal named a path the caller never sent, the climb refusal quoted a path of any length, and the length refusal did not say it bounds the rooted path.
- **Docs:** two registry entries and two comments still described #584's refusal, the changelog fragment misdescribed the release before it, and a test row cited a deployment recording for a session echo.

**Round 2, on the fixes.** The verifier passed them with notes: a stale comment, a drop counter tied to one spelling of `rm`, and a mutant re-run missing from its log. Codex found four defects and `/code-review` sixteen findings. Fixed:

- **The drop moved into the extraction.** As its own exec before the clone, it had three faults:
  - a clone that then failed at the remote still lost the sentinel, and the skills step rewrote the agent's edits to its skills;
  - a drop that failed skipped the clone with no clone error the client could see;
  - an image whose startup output fills the exec frame failed every drop, so the repository never landed.

  It now runs inside the extraction script, after the new tree is staged and before the old one goes. A removal that fails is a failed extraction.
- **A checkout's own `.materialized`** at the skills directory is removed from the staged tree. A forged one matching the run's skills would otherwise have stood in for the marker.
- **The files sentinel** is refused as a mount, as the skills sentinel is.
- **Checkpoints keep `/workspace`** under a workdir configured elsewhere, so an agent's work in a checkout survives an idle reap.
- **Smaller fixes:**
  - `/workspace` mounts before a workdir below it;
  - a test holds create's repository root to the sandbox's;
  - a dead branch of the overlap check went, and stale comments were brought up to date;
  - the operator guide now says a resource stored before #922 keeps its literal path.

**Round 3, on the extraction drop.** The verifier passed it with two concerns: plan 64 called a workdir below `/workspace` one mount where it is two, and two orderings of the extraction script were unpinned. Codex found seven defects and `/code-review` thirteen findings. Fixed:

- **Both orderings pinned:** an unpack that fails keeps the sentinel, and a drop that fails keeps the old tree.
- **A path below another repository's staging directory** is refused, not only the directory itself. The gap predated this plan.
- **Capture kept a checkout's own `.materialized`** at the skills sentinel's place, dropping only a file that parsed as a sentinel. Round 4 reverted it.
- **Docs:**
  - a skill a checkout blocks is partly written, and every skill is rewritten each pass;
  - the registry names the paths create accepts and the executor refuses;
  - the operator guide says the `/workspace` mount hides what the image ships there;
  - the release note says an earlier executor cannot restore a checkpoint that holds `/workspace` beside a configured workdir.
- **Smaller fixes:** one helper names the skills sentinel for its writer, the guard and the drop; the mount-order test no longer passes with `/workspace` missing; a stale comment on memory mounts.

**Round 4, on those fixes.** The verifier passed them with findings: a way past round 3's capture check, and the rest on docs. Codex found five defects and `/code-review` fourteen findings. Most fell on round 3's capture check:

- a valid sentinel padded past the read bound;
- a checkout's JSON that parses as one;
- a symlink still dropped;
- a real sentinel from a coordinator and its roster larger than the bound;
- a sentinel of another generation kept.

A sentinel is whatever the skills step will later accept: up to the sandbox's 4 MiB read cap, and of whatever generation that executor reads. Capture cannot tell one from a checkout's file without mirroring that step, so round 4 reverted the check: capture strips the sentinel's path whatever the file holds, as before. The registry and plan 64 now say the path is the platform's. Fixed besides:

- **The operator guide:** on Docker the `/workspace` volume takes the image's content, and only Kubernetes's `emptyDir` hides it.
- **The release note:** an earlier executor cannot restore a checkpoint taken under any configured workdir, one below `/workspace` too.
- **The registry:** the paths create accepts and the executor refuses include a configured workdir, a directory holding it, and paths below a staging directory.
- **Smaller fixes:** the memory-mount comment, and two mutants this record described alike.

**Round 5, on the revert.** The verifier passed it with notes, all on docs and comments, after `make verify` (91.51% coverage) and a real-sandbox capture under five workdir setups. Neither reviewer found a defect in the revert. Codex found three overclaims and `/code-review` nine findings. Fixed:

- **A repository stored before #922 at `/mnt`**, or at another directory holding `/mnt/session`, `/mnt/memory` or the shell state. A re-clone there removed memory stores, uploads and outputs, or the shell state, with it. The gap predated this plan. Create no longer yields such a path, but a stored deployment keeps it on every fire. The executor now refuses one.
- **A test pins that a checkout at the skills directory keeps its own `.materialized`** in a run without skills.
- **Docs:**
  - a sentinel read is capped at 4 MiB, so the reason round 4 gave for its revert was restated;
  - the executor refuses those paths only when it would clone there;
  - a workdir configured as `/workspace` is the default, which an earlier executor restores;
  - plan 64 lists every path create accepts and the executor refuses, and the registry names the staging paths as the code matches them;
  - a comment said create keeps every workdir out of reach, which holds only for the default one;
  - round 4's record said its verifier's findings were all on docs;
  - round 3's record says again what round 3 shipped.

**Round 6, on that guard.** The verifier passed it with findings, after `make verify` (91.51% coverage) and a probe in which a repository stored at `/mnt` no longer removed outputs or memory stores. Its concern was Codex's defect. Codex found one defect and `/code-review` thirteen findings. Fixed:

- **The guard missed the platform's data directories themselves.** It refused `/mnt/session` and the directories holding it, but not the outputs directory, where a re-clone removed the agent's deliverables, or the uploads directory. It now lists those two beside the memory stores' root and the shell state root, by their constants where the package has them.
- **A test pins what the guard admits**, such as `/mnt/sess` beside `/mnt/session`, so an over-reaching match fails it.
- **Docs:**
  - plan 64, the registry, the operator guide and the release note now say the executor refuses a stored path at, or holding, a platform directory;
  - the create-accepted workdir paths are those below `/workspace`, not any configured workdir;
  - the memory-mount comment names create's refusal again;
  - two test comments overclaimed.

**Round 7, on the data directories.** The verifier passed it with findings, after `make verify` (91.51% coverage) and a probe in which repositories stored at the uploads and outputs directories were refused and their contents kept. Its concern was the memory-mount comment. Codex found one overclaim and `/code-review` fourteen findings. Fixed:

- **`/workspace` is a platform directory too.** Under a workdir outside it, nothing refused a repository stored there before #922, and a re-clone removed every other checkout. A test pins the refusal.
- **Mutants drop `/workspace`, the uploads and the outputs directory each alone**, and the admission test now covers paths below the outputs directory and `/mnt/memory`.
- **Docs:**
  - the executor refuses to clone at those paths; a checkout already there stays;
  - a session created before #922 keeps its path too, not only a deployment;
  - the memory-mount comment says create's refusal ran from plan 36 until #922;
  - two test comments, and two sentences past the plan's length.

The class behind the guard, a stored path outside `/workspace` where the image ships its own files, is #930. No deny-list of the image's paths is complete, and each fix changes what a stored row does.

Declined, over the seven rounds:

- **A flag from the clone to the skills step** in place of the sentinel drop. A flag dies with the executor between the two, which is the case the drop must cover.
- **Repairing a session whose skill a checkout replaced before this change.** Nothing in the sandbox tells that checkout from the agent's own edit.
- **Refusing at create a mount where a skill writes a file.** The owner chose to share the directory. The outcome is one skill partly written, and every skill written again each pass, as after any skill that cannot be written. The plan and the registry say so.
- **Refusing the sentinel and staging paths at create.** Create does not know the executor's workdir, and both names are the executor's own. The executor refuses them whenever it would clone there, and the client sees a clone error.
- **One marker per skill** in place of the one sentinel. That redesigns skill materialization. The cost of one marker is that a re-clone under the skills directory rewrites every skill.
- **An upgrade order** for the window when the control plane is newer than an executor. An older executor treats such a session as v0.5.1 did, and the window closes with the rollout.
- **Five inputs whose reading depends on whether the reference cleans before it strips `workspace/`**: `workspace/..`, `workspace/../x`, `workspace/`, an empty string and `.`. They stay ours, registered, and managed-agents-wire-recordings#25 asks for them.
- **A checkout's symlink at a skill's directory**, which the skills step writes through. The sandbox is one trust domain: the agent can plant the same link, and the repository is the session creator's choice.
- **Capturing `/workspace` only for sessions with repositories**, under a workdir configured elsewhere. Capture would need the session's resources. An image that ships content under `/workspace` beside a configured workdir pays for it within `CheckpointMaxBytes`, as the workdir does.
- **One source for the durable directories**, shared by `WritablePaths` and `checkpointRoots`. They answer different questions: what to mount, nested or not, and what to capture once.
- **A non-root sandbox and a root-owned or missing `/workspace`**, which a restore or a clone may fail on. The default workdir has had the same shape from the start, and nothing here changes it.
- **Keeping a checkout's own `.materialized` across an idle checkpoint**, in a run without skills. Telling it from a sentinel means mirroring how the skills step, in this release or a later one, reads its marker. Skipping the strip for a session with no skills means a lookup in capture. The case is a repository at the skills directory itself that tracks that file, so its `.git`, which the checkpoint keeps, holds it.
- **Moving the skills sentinel out of the skills directory**, which would retire the special cases a shared directory needs. It changes a layout every existing sandbox holds, and the re-clone drop stays either way.
- **Leaving a checkout's own `.materialized` in place when the executor has no object store**, so no skills step runs. The path is the platform's in a run with skills either way.
- **Refusing the platform's scratch paths under `/tmp`** (the packages sentinel, the spill directory and ripgrep) as mounts. A repository stored there costs a repeated install or ripgrep fetch, or loses spilled tool output as an idle reap does; it takes none of the session's durable data.
- **One check for the workdir and the platform directories.** Their refusals say different things.
- **A clone error that names the mount path's reason.** Every refusal of `safeRepoMount` answers as `internal`, and the executor's log says why.
- **A shared constant for the uploads directory.** The executor names it once; create's own constant lives in the API package.
- **One resolver for the workdir default.** The two copies the new code does not use predate this plan.

Superseded on the way: #584's changelog fragment, unreleased, whose refusal and `/workspace` reservation this plan removes. The #922 entry in the [v0.6.0 changelog](../CHANGELOG.md#060---2026-11-18) records the net change.

**Plan 64 progress summary (archived).** Delivered in one PR: every `mount_path` rooted under `/workspace` as recorded, a climb refused and overlaps judged once rooted, in the reference's words on session create, no reserved targets, a deployment's spelling bounded as sent, a repository sharing the skills directory, cloned before skills are written, and `/workspace` kept writable under a read-only root and kept by checkpoints.

---

## A shallow repository clone in the reference's shape (plan 63, #582) — archived 2026-10-13, delivered in one PR

Tests came before code. With only the fixture swapped to `git http-backend`, the 31 repository and clone tests passed on the full-clone code, and `TestRepoCloneShapeMatchesTheReference` failed there on every form: not shallow, 2 or 3 commits, no recorded config key. Every bug a review found has a test that fails without its fix: either run on the code before the fix, or under a mutant below that reverts it.

Each guard of the code as merged was then broken on its own in an overlay copy, and a test failed each time:

- the clone (25): no depth on a branch clone, every tag fetched beside a branch, the branch-name check skipped, its reason dropped, go-git's own invalid-name error blamed on the checkout, a branch name `Short()` cuts fetched anyway, its `internal` reason dropped, a SHA that is not forty hex characters sent to the remote, the tree-or-blob type check skipped, narrowed to trees, blind to tags, or peeling only one level of them, the tag's id checked out in place of the commit under it, the token or the deadline dropped from the commit fetch, two checks review took out put back (a refusal of names holding `refs/heads/`, and a commit-object check before the checkout), no depth on a commit fetch, the `not our ref` wrap dropped, the scratch ref kept, the scratch ref in a directory of its own, the null-SHA check skipped before the remote is asked, both of the default arm's context re-checks gone, and all three of the commit arm's (any one alone is invisible, as the budget test says; so is the check inside the loop that peels tags, since no test can time a deadline to fall within it), the spool left unresolved under a symlinked temp directory;
- the shape (15): no `.git` suffix, a doubled one, one remote, no `gh-resolved`, no `gc.auto`, a `core` key dropped, the default-branch refs on every form, on none, or only for a nil checkout, go-git's own `origin/HEAD` left in place, no remote-tracking ref, no `origin/HEAD`, a branch named `HEAD` tracked anyway, the branch name cut short by `Short()`, and `origin/HEAD` written beside a default branch named `HEAD/<x>`.

Three mutants survived:

- an explicit `[branch]` block, which go-git's clone already writes. Its code went.
- no-tags on the commit fetch, which go-git follows only for a wildcard refspec. Its code went.
- the `IsBranch` check skipped. A detached HEAD is named `HEAD`, so the guard for a branch named `HEAD` stops it too. The check stays, because it does not rest on that name.

The fixture was checked the same way: without its `uploadpack.allowReachableSHA1InWant`, four tests fail.

Review hardening. Six verifier runs were stopped when review findings changed behavior. A seventh passed with one finding, and checked the fixes after it again on the final branch. Twelve rounds of /code-review (`claude-opus-5-5`, xhigh) and Codex (`gpt-6.1-sol`, xhigh) ran. They returned eight and three findings, then twelve and three, fourteen and two, ten and two, thirteen and none, eight and two, seven and none, four and one, eight and one, nine and one, eight and one, and five and one.

- **Fixed:** every tag was fetched beside a branch, with its commit's tree, because go-git's clone defaults to all tags. A probe fetched a 5 MB blob only an old tag reached. Both clone paths now fetch none, and the shape test tags an old commit. Both reviewers found it.
- **Fixed:** `origin/HEAD` named a checked-out branch as the remote's default. `git clone --depth 1 --branch` leaves none over protocol v2, so only a default-branch checkout gets it now. Both reviewers found it.
- **Fixed:** a default branch named `HEAD/<x>` failed the clone, because go-git's plain `origin/HEAD` blocked the tracking ref's directory. Real git clones it with no `origin/HEAD`, and so does this one now.
- **Fixed:** `origin/HEAD` was left naming itself, a ref git hides from `for-each-ref`, in three cases:
  - a remote HEAD that names no branch, which both reviewers found in the second round;
  - a default branch named exactly `HEAD`;
  - a default branch whose name holds a non-breaking space, which go-git's `ReferenceName.Short` cuts short.
- **Fixed:** a branch named `*` built a wildcard refspec that fetched every branch's tree before the checkout failed. That predates this PR, whose full clone fetched more. Such a name is now refused before the remote is asked.
- **Fixed:** a branch checkout whose name holds a non-ASCII space, which git admits, fetched another branch's tree, because go-git builds its refspec from `Short()`, which stops at the space. The code before this PR did the same. Such a name is now refused before the remote is asked, with reason `internal`. Its error carries a sentinel, so a name holding `EOF` does not read as the network's.
- **Fixed:** a commit id that names a tree or a blob was fetched, then failed in go-git's checkout with reason `internal`. It now reports `checkout`, from the object's type, checked after the fetch. Mapping go-git's checkout error instead, as one round did, also blamed the caller for go-git's own limits: a tag of a tag, which go-git peels one level of where git peels both, and a malformed object inside a valid commit's tree. An annotated tag of a tree or a blob, at any depth of tags, reads as the caller's too: the chain of tags is peeled before the type is read. The commit the chain ends on is what is checked out, so a tag of a tag of a commit mounts as it does in git, where go-git's checkout peels one level and refused it; the peeling stops at the deadline.
- **Fixed:** found by the verifier, and older than this PR: on macOS, whose temp directory is reached through a symlink, go-billy's BoundOS read every nested file of a checkout as outside its root, so a native executor mounted no repository with a subdirectory. No fixture held a nested path, so no test saw it on any platform. The spool is now resolved first, and the test makes its own symlinked `TMPDIR`.
- **Fixed:** two regressions an earlier fix brought in, found by both reviewers in the sixth round and reproduced against the code before this PR:
  - a commit-object check refused an annotated tag's id, which the full clone's checkout peeled to the tag's commit. The object's type is checked instead;
  - a refusal of a branch name holding `refs/heads/` refused names that mounted. go-git fetches the right branch for such a name and only misnames its `[branch]` section, so the refusal went.
- **Fixed:** a stored commit SHA that is not forty hex characters went into the refspec, reaching the remote as a branch name (`abc`) or breaking the refspec. Create refuses such a SHA, but the row is read back, so it is now refused first, with reason `checkout`.
- **Fixed:** go-git's own invalid-name error was mapped to `checkout`, so a default branch go-git refuses, which the caller never named, was blamed on the caller. Only the name check's own error maps to `checkout` now.
- **Fixed:** the default-branch flag came from `Checkout == nil`, while the clone arm came from the checkout type, so a checkout with no type took the default branch's clone without its refs. Create admits no such checkout, but the flag now comes from the arm.
- **Fixed:** the docs overclaimed or lagged:
  - a branch checkout's refs were called new, though the old clone gave the same;
  - every ref was said to match `git clone`, which keeps a tag at the fetched commit;
  - nothing said that the default-branch and commit forms lose the other branches, or that a commit can come from the fork network;
  - the changelog missed that the old branch form fetched every tag too;
  - the registry cited plan 25's "full, not shallow" without its supersession;
  - `make test`'s prerequisites in CLAUDE.md, AGENTS.md and README.md did not name git's `http-backend` helper;
  - a branch checkout was said to have no `origin/HEAD`, where one named `HEAD` tracks as that very name;
  - the archive date preceded the evidence it cites;
  - a reference sentence said "cloned in full" right before "shallow";
  - two comments said GitHub serves only the commits its refs reach, and one counted seven returns that no longer numbered seven;
  - go-git's name check was called git's `--branch` rules plus one, though go-git admits a branch named `HEAD`, which `--branch` refuses (measured);
  - a name holding any space was said to report `internal`, though git and go-git both refuse an ASCII one, with reason `checkout`;
  - a code comment called depth 1 for every form the recorded reference's, and another said git leaves no `origin/HEAD` for a default branch named `HEAD`, a line before saying it leaves one naming itself;
  - the registry's test citation filed five `repos_test.go` tests under `repoclone_test.go`;
  - `errBranchName`'s comment counted a leading `-` among go-git's own rules, which `git check-ref-format --branch` holds too, and the changelog and a comment said no tag object travels, where an id that names a tag brings the tags it goes through;
  - the null-SHA guard's comment said the clone would succeed on the wrong branch without it, which the fetch by SHA no longer does: the remote refuses the want;
  - the plan and the registry still said go-git could check out no branch with a lone `@` component, and three comments on `errBranchName` called its names the ones git refuses;
  - `newCloneFS` did not state that its root must hold no symlink, and `TestCloneSpoolSymlinks` rooted it under macOS's symlinked temp directory.
- **Fixed:** in the tests and the fixture:
  - the test helper passed the caller's `GIT_*` variables to git, which a git hook's `GIT_DIR` would have redirected;
  - the fixture read the host's system git config and needed git 2.31 for `GIT_CONFIG_COUNT`;
  - the never-asked rows counted upload-pack POSTs and missed the ref advertisement;
  - the scratch-directory check named one directory instead of asserting `.git/refs` holds only `heads` and `tags`;
  - the `.git` suffix check had no test;
  - the commit form's deadline after the fetch, and a blob id, had no test;
  - the fixture did not check for git's `http-backend` helper, so a host without it failed every test with a 500 that read as the network's. A first check looked for the helper's file, apart from how the handler runs it, and could fail a working git; the check now runs the handler's own command in its environment;
  - the shape test's commit row and the annotated-tag test checked out a root commit, where one commit in the clone proves no depth;
  - an upper-case SHA, which create admits, had no test (raised on the pull request);
  - the commit fetch carries the token and the deadline apart from the other forms' clone, and neither had a test of its own. The deadline row first bounded the fetch at one second against a two-second stall, which a loaded machine could fail; the stall is now a minute, the bound thirty seconds, and the fixture's stall ends when the client gives up.
- **Fixed:** in the code itself:
  - a comment gave the second config write a reason that covered one of its five keys;
  - the commit form shipped an empty `refs/map/` directory;
  - the fetch refspec restated `config.DefaultFetchRefSpec` by hand.
- **Declined:** a sentinel instead of the `not our ref` text match. go-git has none. A changed wording reports a less exact reason for a clone that fails either way, as plan 63 decision 5 says.
- **Declined:** reporting a branch checkout with an `@` path component as `internal`. git accepts the name, and go-git's name check refuses it with reason `checkout` before the fetch. Without the check, go-git's clone refuses it after the fetch (measured), so such a branch failed before this PR too. The exception is a name that also holds `refs/heads/` ahead of the `@` component, such as `arefs/heads/@`: go-git's `[branch]` cut drops the `@`, so that name mounted, and is now refused with reason `checkout`. A default branch with an `@` component reports `internal`.
- **Declined:** a go-git refusal of a branch named with a leading `-`, read as stricter than git. `git check-ref-format --branch -foo` refuses it too (measured); only the plain ref check admits it.
- **Declined:** matching `not our ref` on go-git's `*pktline.ErrorLine` rather than on text. go-git wraps the remote's answer with `%s` (`plumbing/transport/internal/common/common.go:488`), so the type does not survive.
- **Declined:** a URL whose `.git` suffix differs in case or is percent-encoded, which would get a second suffix. Untested on GitHub, and not otherwise reported.
- **Declined:** a remote HEAD detached at a commit no ref names, or naming a branch that does not exist, which go-git reports as a missing reference, blamed on the checkout. Both predate this PR, and GitHub's HEAD names an existing branch in any repository that has one.
- **Declined:** writing the `[branch]` section ourselves, for a branch name holding `refs/heads/`, named or the default. go-git names the section from the text before that, so the checkout gets a stray section and no upstream, or fails after the fetch with reason `internal`. Both predate this PR.
- **Declined:** a branch checkout named `HEAD`, whose remote-tracking ref is a plain `refs/remotes/origin/HEAD`. `git clone --depth 1 --branch HEAD` leaves the same (measured), and the registry says so.
- **Declined:** a default branch whose name is not valid UTF-8, which git admits. The config re-read now fails on it with reason `internal`, where the full clone succeeded. No case of such a branch on GitHub is known.
- **Declined, by the owner:** restricting a commit checkout to commits the repository's own branches reach. GitHub serves any commit in the fork network by SHA through the repository's URL (measured), as `git fetch <sha>` and `actions/checkout` get. A check would need the history that depth 1 leaves out, so the commit form would go back to a full clone. Asked after the measurement, the owner kept the exact-SHA fetch on 2026-10-13. The changelog and the registry say so.
- **Declined:** matching `HEAD/<x>` without regard to case, for an executor run natively on a case-insensitive filesystem. Production executors run Linux images, where the two names do not collide, and a case-blind match would drop `origin/HEAD` there for a default branch named `head/<x>`.
- **Declined:** one construction path, `Init` and `Fetch`, for every form, proposed in four rounds. The default-branch form would need a separate listing of the remote's refs and go-git's HEAD resolution re-implemented. The branch form would need neither, and would carry the names go-git cuts, but it would need its own checkout, local branch, tracking ref and `[branch]` write, where the one name that fetches the wrong branch is refused cleanly now.
- **Declined:** the plan's "Delivered in one PR, which archives this plan", read as progress tracking. CLAUDE.md asks an archived plan file to say which PR finished it, and the progress summary is in this entry.
- **Declined:** resolving the root's symlinks inside `newCloneFS`, so that every caller gets it. The root must exist to be resolved, and `cloneToTar` makes it later; the only other caller is a test. Its comment states the precondition.
- **Declined:** one config write instead of two, a commit fetch without a persisted `origin` remote, one test `HOME` per test instead of per git command, the descriptor checks moved ahead of the spool directory, one fixture shared by the subtests that never reach it, one `cloneReason` arm for the two `internal` ones, the default-branch flag replaced by a call in the default arm, a fixture helper for tags, and one helper probe per test binary: cleanup only.
- **Declined:** keeping `context.DeadlineExceeded` when a deadline fires while go-git decodes an upload-pack response. go-git wraps the decode error with `%s` (`plumbing/transport/internal/common/common.go:488`), so the reason is `internal`. The full clone before this PR decoded the same response through the same wrap. #939 later reversed this: the reason is `timeout` when the clone's deadline has passed and go-git's message names it, unless the failure has a reason of its own or is this executor's.
- **Declined:** a reason for go-git's `ErrExactSHA1NotSupported`, which a host that admits no SHA want raises. The URL grammar admits only `github.com`, which does, and plan 63 decision 5 covers such a host.
- **Declined:** cutting the registry entry's measurements down to a pointer at plan 63. The registry is what the verifier's wire-compatibility rung and outside reviewers read for a divergence, and the plan is archived.
- **Declined:** refusing a stored checkout whose type is neither `branch` nor `commit`. It clones the default branch, as it did before this PR; create admits no other type, and the untyped row of the shape test pins that path.
- **Declined:** a ref for the tag a commit checkout was given by id. The tag object stays in the clone with no ref, which `git fsck` lists as dangling and `git fetch --depth 1 <sha>` leaves the same way.

**Plan 63 progress summary (archived).** Delivered in one PR: depth 1 and no tags for every checkout form, a branch name refused before the fetch when go-git's name check refuses it or go-git would fetch another branch for it, a commit fetched by its exact SHA, the recorded `.git/config` and the refs `git clone` leaves, an unknown SHA blamed on the checkout, and a fixture that can serve shallow requests.

## Main's branch protection binds admins (#920) — the designs it beat, 2026-10-12

Main's protection skipped admins, and sessions here push with an admin's gh token. The fix is two repository settings: `enforce_admins` on, and a required pull request with zero approvals. Three designs were rejected, and one gap stays open.

**Rejected: a PreToolUse hook that refuses `git push` to main (#919).** It read each Bash command as text. Reviewers let a push through with a `#` comment line, a `2>&1` suffix, a wrapper such as `timeout`, `--git-dir <path>` or a glob refspec. It also refused heredoc bodies that only mention a push. A text match cannot hold a shell command line, so #919 dropped the hook before merge.

**Rejected: `enforce_admins` alone, as #920 proposed.** A scratch branch with the same settings measured it. An admin's push of a commit with no checks was refused: `GH006 … 2 of 2 required status checks are expected`. A push of a commit that already had passing `ci` and `coverage` went through, because GitHub lets such a commit be pushed directly. With a pull request also required, both pushes were refused: `Changes must be made through a pull request`.

**Rejected: a ruleset that lets admins bypass only through a pull request.** /code-review proposed it, so that a merge on red needs no toggle. But every admin-token session could then merge on red at any time with `gh pr merge --squash --admin`. #920 chose to make admins pass the checks like everyone else. Of the 538 merged pull requests that ran `ci` and `coverage`, none merged before both passed, so none of them would have needed the toggle.

**Open: a push that GitHub counts as a pull request's merge.** GitHub's docs say a pull request's merge commit, made by hand and pushed directly, fails unless it matches GitHub's merge when either of two stale-review settings is on. Both are off here. It is an untested inference that `git push origin HEAD:main`, from a branch whose open pull request meets every rule, would then land the branch unsquashed. `ci` and `coverage` would have passed, but the squash, the review threads and the other CI jobs could be skipped. No probe tried it, because a probe needs an open pull request and its full CI run.

## A Gemini upstream protocol for the model gateway (plan 62, #900) — archived 2026-10-11, delivered in two PRs (#916 and this close-out)

No key could generate: the maintainer's Gemini API key answers every billable call 402, its prepaid balance empty, and the user chose to build first and leave generation to #903. So the answer and stream converters are tested over answers and two streams `gemini-3.8-flash` gave on Vertex on 2026-10-10, committed under `internal/modelgateway/convert/testdata/gemini`. The request side is checked live, through the free `countTokens`. One more wire fact was measured during review, with a made-up key on `models.list`, `countTokens` and `generateContent`: Gemini answers a key that is not valid with 400 `INVALID_ARGUMENT`, reason `API_KEY_INVALID`, not with a 401, so the gateway reads that reason as a refused credential.

The live tier ran `TestLiveGeminiCountsTheConvertedRequest` under `RUN_LIVE_MODELGATEWAY=gemini` on 2026-10-11. Gemini's `countTokens` parsed every converted shape:

| Request | Tokens |
| --- | --- |
| system prompt in two blocks, a tool with `$defs`, a type union and `additionalProperties`, `tool_choice` naming it | 90 |
| a tool loop: a signed call and one under the sentinel, an error result with an image, a `search_result` | 1256 |
| an image in a user turn | 1095 |
| the sampling fields; thinking enabled, enabled and omitted, adaptive with `low`, disabled; effort `medium` and `max` | 5 each |

A scratch copy whose conversion sent `thinkingLevel` `MEDIUM_X` failed its row with Gemini's 400, so the rows check the shape and not merely the key.

Every guard was broken on its own in a scratch copy, and the test that pins it failed each time. #916: 24 mutants in `convert`, 11 in the gateway, 11 for the Claude review's fixes and 5 for Codex's; CodeRabbit's two refusal rows failed against the code before their fix. The close-out: 17 in the stream converter, where the first run found a dead line (removed) and an unpinned rule (a thought after a call; a row added), and 11 in the gateway's stream wiring; then 7 for Codex's fixes and 14 for the Claude review's.

Review hardening, #916. The verifier passed it, with `make verify` green at 91.48% coverage. Codex (`gpt-6.1-sol`, `xhigh`) found two defects, both fixed. A signature in a thinking-only assistant message lost to the sentinel on the next message's call, since messages were signed before same-role turns were joined. An empty-string `system` sent a part with no field set. `/code-review` (Opus) raised fourteen findings:

- **Fixed (nine):** the 400 key refusal above; `models/…` and `tunedModels/…` names; `disable_parallel_tool_use: true` refused, as the gateway already routes it away from DeepSeek; a final assistant turn left once empty user turns are dropped; `LANGUAGE` and `IMAGE_OTHER` as errors, not refusals; Gemini's `thought_signature` refusals earning the strip-mode retry, which settles decision 10's open point; one refusal whatever the draw when both conversions refuse; and two tests, on the escaped path and on provenance between protocols.
- **Declined (five):** the stream switch's ordering, guarded then by the pre-check and given its Gemini case in the close-out; converting again per attempt, as the Chat Completions direction does for its per-deployment history; shared validators, since the conversions' dispositions differ on purpose; and two style notes.

CodeRabbit raised two findings, both fixed: a `tool_use` without a string `id` or `name` is refused, and REFERENCE_PROJECTS.md no longer claims a bare `go mod download` fetches genai.

Review hardening, the close-out. Codex (`gpt-6.1-sol`, `xhigh`) raised five findings, all fixed: an error Gemini sends as bare JSON, which genai's stream reader takes, was read as a keep-alive; a stream whose one chunk the upstream closed without its blank line was retried as no answer; a chunk carrying more after a finish left the stream finished; and the docs promised a streamed call's signature when text came first, and a Messages stream to a Responses caller. `/code-review` (Opus) raised thirteen:

- **Fixed (nine):** a 200 holding a JSON array, the form `streamGenerateContent` takes without `alt=sse`, was retried as a stream that broke off, and is now the gateway's 502 unretried; the leading thinking block reopened after a finish; an empty thought was summarized whole but not streamed, and is now neither; a prompt block stuck over an answer before or after it; a conversion failure reached the caller unredacted; the part kinds with no Messages counterpart are one list for both converters; the two opening-error cases are one; the cut-off-chunk rule names every stream but a Messages one; and the package doc names `gemini_stream.go`.
- **Declined (four):** an error glued to a data line in one block, whose premise — that genai reads line by line — is false, as its scanner splits on blank lines too (`api_client.go` `scan`) and would fail that block as malformed; a first chunk the conversion rejects answering 200 with an `error` event, as the Chat Completions direction does, since the upstream generated and charged for it and no other attempt is due; the usage and status readers as converter methods, which would bring the gateway's ledger types into `convert/`; and decoding each chunk once, where the Chat Completions direction decodes twice too.

**Plan 62 progress summary (archived).** Delivered in two PRs. #916 landed whole answers: migration 0052 and the `gemini` profile, the request and answer conversions, routing, and provenance's `gemini:` tag. The close-out landed streaming, the `countTokens` live tier and this record. Generation's live rows (a whole and a streamed answer, a tool loop, the brain end to end) wait on a key that can pay, in #903. Vertex stays #236's.

## GCP staging with the model gateway on (#906, run 2026-10-09) — ✅ passed

**Where.** Not the environment CD deploys: that one is parked, and its credentials are on another machine. A second
project's `environment/` was rebuilt from `main`'s Terraform, with `staging-values.yaml` as #910 leaves it but for `replicas: 1`, which parking (below) added. Two
things differed from what CD does, and both are named here so the record claims no more than it covers.
`deploy.yml`'s own `run:` scripts ran locally, in order, unedited, under `bash -eo pipefail` with the repository
variables replaced by this environment's Terraform outputs — skipping only the `uses:` steps (checkout, the WIF
login, the tool installs) and the image build, which `deploy/gcp/cloudbuild.yaml` did instead with the same five
tags. And they ran as the project's Owner, so the deploy identity's own grants, the RBAC basis among them, were
not exercised.

**The rebuild hit a quota first.** The sandbox pool failed to create with `GCE_QUOTA_EXCEEDED`: the default pools
are four nodes with a 100 GB `pd-balanced` boot disk each, and the project's `SSD_TOTAL_GB` limit in
`us-central1` was 250 GB. One node per pool (`-var platform_node_count=1 -var sandbox_node_count=1`) fits, and
the run used that; `deploy/gcp/README.md`'s prerequisites now say so.

**The deploy.** `make gcp-db-init` asserted the `map` role, then every step passed: the gateway step read
`MODELGATEWAY=true` off the render; `mode2-secret.sh` built `map-platform` with seven keys, `brain-api-key`
among them and `model-providers.json` absent (Secret Manager had none to carry); `helm upgrade --atomic`
completed; the read-back found all four Workload Identity annotations as meant and four Cloud SQL proxies
dialling the instance the deploy resolved, with `database-url` naming the proxy's loopback socket
(`127.0.0.1:5432`), so every query went through them; and the smoke answered 200 with the key and 401 without one. Five
pods ran 2/2 on the platform node, two of them the gateway.

**The catalogue and a session.** Over a port-forward with `controlplane-api-key`, four admin calls made a
`deepseek` provider, a credential, a `deepseek-v4-flash` chat deployment and the alias `deepseek-flash`; the
credential's response did not echo the key. An agent on that alias with the built-in toolset, in a new session:
turn 1 called `bash` with `echo gateway-ok-$((6*7))`, which ran on the sandbox node, and answered
`gateway-ok-42`; turn 2, replaying turn 1's thinking and tool use, answered that the number was 42. Both ended
`end_turn`, with no error event. The brain's only route names the gateway's Service, and the gateway's ledger
(`GET /admin/v1/usage/requests`) held three rows, one per model call, each `200` against that alias, deployment,
credential and session. Opening the sealed key on each call is a Cloud KMS decrypt as the gateway's own Google
service account.

**Parking it found the one change the run forced.** `make gcp-env-stop` drains the whole platform pool at once.
The first gateway pod it evicted had nowhere to land, which left the gateway's PodDisruptionBudget
(`maxUnavailable: 1`) at zero allowed disruptions, so the second could not be evicted, and the resize sat in
`RECONCILING`, where GKE waits up to an hour before forcing a pod. Scaling the gateway to one replica let the
drain through at once. `staging-values.yaml` now runs one replica, like every other component there.

## Thinking replay through the model gateway (plan 61, #883) — archived 2026-10-09, delivered in one PR

The tests were written first and run against the unchanged code. The gateway test's rows that expect `X-MAP-Thinking-Prefix: unchecked` found none, and its negative rows already passed, an upstream's own header of that name among them. The adapter's tests that expect the word found none on the done chunk. Two of the brain's first four new tests failed (review added a row and a test, both pinned by the mutants below): the unit test's tool-set and reorder rows dropped the block, and the end-to-end test lost the block at the `system.message` and stored only chain digests. The digest-shape test passed once its function existed, and the model-change test passed, since both rules drop there; the mutations below are what prove them. Then each guard of the code as merged was broken on its own in a scratch copy, 18 mutants, and the test that pins it failed each time:

- the gateway (7): the profile flag ignored, conversion ignored, Responses or counts not excluded, the streamed or the whole answer left unmarked, DeepSeek's flag cleared;
- the adapter (4): the header never read, any value taken for `unchecked`, a retried attempt's word left standing, the done chunk left unmarked;
- the brain (7): the `any:` digest not admitted, or blind to the route, the model check skipped for it, the stream keeping chain digests, every response stored as unchecked, URL media stopping an unchecked response's thinking, a failed request keeping unchecked thinking.

The probe, on 2026-10-09: one tool-calling request per vendor, asked to think, then its continuation in seven variants. DeepSeek ran `deepseek-flash` on `https://api.deepseek.com/anthropic`, MiniMax ran `MiniMax-M3` on `https://api.minimax.cn/anthropic`:

| Continuation | DeepSeek | MiniMax |
| --- | --- | --- |
| as given | 200 | 200 |
| thinking removed, the vendor's tool id | 200 | 200 |
| thinking removed, a foreign tool id | 400, `must be passed back` | 200 |
| signature made up | 200 | 200 |
| system prompt changed | 200 | 200 |
| foreign tool id, thinking kept | 200 | 200 |
| foreign tool id, thinking kept, system prompt changed | 200 | 200 |

Neither vendor checks a signature or a prefix, but only DeepSeek needs its thinking back, so only DeepSeek's profile sets `ThinkingAnyPrefix`. MiniMax's was set, then cleared in review: the probe covered one host and one model of a profile that serves two hosts, and a flag MiniMax does not need is a risk with nothing to pay for it.

The live tier ran `TestLiveBrainThinkingThroughTheGateway` under `RUN_LIVE_MODELGATEWAY=deepseek,minimax` the same day: the brain, through an in-process gateway, ran a tool loop with a `system.message` between the call and its result.

| Route | Result |
| --- | --- |
| DeepSeek passthrough | 1 block stored under the route alone, sent back after the `system.message`, answered |
| DeepSeek converted | the same, sent back as `reasoning_content` |
| DeepSeek through a generic-profile provider | the block dropped, the request refused: #883 |
| MiniMax passthrough and converted | no thinking returned; the loop answered |

MiniMax-M3 thinks only when asked adaptively, and the brain sends no `thinking` field. A DeepSeek route that returns no thinking fails the test rather than passing on its loop alone. The DeepSeek passthrough loop, run on `origin/main`'s code (774c74b2), failed the same way as the generic route: DeepSeek's 400, `` The `content[].thinking` in the thinking mode must be passed back to the API. ``, and the session idled, its `retry_status` `exhausted`.

Review hardening. The verifier passed the branch with notes: the plan named the wrong live tier, the PR number was a prediction, and it could not read which MiniMax host the probe used (`api.minimax.cn`, printed by the probe's own run). Codex (`gpt-6.1-sol`, `xhigh`) found nothing to change; its remark that a loop returning no thinking proves nothing is why DeepSeek's routes now fail without it. `/code-review` (Opus) raised eleven findings:

- **Fixed:** URL media stopped an unchecked response's thinking, because the stream decided from it before the done chunk said what the endpoint checks. The digest is now chosen at the done chunk, which also stops hashing a request whose digest an unchecked response throws away. The other fixes: MiniMax unflagged, the comments on `urlMedia` and `ThinkingBlock`, the adapter's holder a plain bool (the SDK sends the request before `NewStreaming` returns), the adapter tests on the package's frame helper, the digest-shape test's tautology, and plan 60's fragment no longer restating this one.
- **Declined:** keeping unchecked blocks through a failed request. The brain cannot tell a refusal of a kept block from any other failure, and a block an endpoint refuses would fail every turn after. Dropping one costs DeepSeek at most a continuation chained without a user message, since a failed turn idles the session and DeepSeek checks no loop a user message has closed. `TestAFailedRequestForgetsUncheckedThinking` pins it.

**Plan 61 progress summary (archived).** Delivered in one PR (#908): the gateway's header, the adapter's word on the done chunk, the brain's `any:` digest chosen at the done chunk, DeepSeek's flag on the probe above, and the live loop. A route straight to DeepSeek keeps the gap by decision 5; #883's option 1, a per-route setting, is the answer if one is ever needed.

## Thinking persistence and replay (plan 60, #67) — archived 2026-10-04, delivered in one PR

The brain tests were written first. Run against the unchanged brain, six of the seven failed: the replayed turn came back `[tool_use]` without its thinking, a thinking block and a redacted one produced a single `agent.thinking` event between them, and the two tests that count kept blocks found no `thinking_blocks` relation. The model-switch test passed, since an unchanged brain sends no thinking to drop; the mutation below is what proves it. Then each guard was broken on its own, and the test that pins it failed each time:

- skipping the model check failed the model-switch test;
- skipping the digest check failed the `system.message` test, and later the tool-set and reorder tests;
- hashing a block's raw bytes, not its canonical form, failed four tests through the `<`, `>` and `&` fixtures;
- letting text not end the kept run failed the leading-run test;
- keeping thinking beside no answer failed the committed-answer test;
- dropping `Thinking` on the delegated settlement failed the delegated-path test;
- a `jsonb` column failed the verbatim round trip, refused with SQLSTATE 22P05 on the `\u0000` escape.

The live tier ran on 2026-10-04 behind a local proxy that kept every request body. Both DeepSeek models ran on `https://api.deepseek.com/anthropic`, both MiniMax models on `https://api.minimax.cn/anthropic`:

| Model | Requests | Blocks kept | Note |
| --- | --- | --- | --- |
| `deepseek-flash` | 3 | 3 | |
| `deepseek-v4-pro` | 3 | 3 | |
| `MiniMax-M3.1-Flash-Preview` | 3 | 1 | 2 on an earlier run |
| `MiniMax-M3` | 3 | 0 | thought in none; the brain sends no `thinking` field |

Every kept block went out as stored in every later body, and every request was answered.

The same test, run against a replay that sends no stored block, found what the plan's first probes had missed: DeepSeek refused the loop's second request — 400, `` The `content[].thinking` in the thinking mode must be passed back to the API. `` Bisected by hand against `deepseek-flash`, the refusal follows the tool ids:

- **Ids decide it.** Of the refused body's one-change variants, only turning thinking off made it pass; streaming, the system prompt and the tool result's form changed nothing. Under DeepSeek's own `call_00_…` ids a continuation without its thinking answered 200, and under a foreign id the same continuation was refused.
- **Signatures are not checked.** A made-up signature, or none, was accepted.
- **A user message lifts it.** A user message after the loop, beside the tool result or after it, was accepted.
- **Both models.** `deepseek-v4-pro` behaved the same.
- **MiniMax does not enforce.** `MiniMax-M2.7` accepted foreign ids. `MiniMax-M3.1-Flash-Preview` answered the replay-less loop in full, and only the body check failed it.

So before this plan every DeepSeek tool loop the brain drove ended at its first tool result. The first probes had kept the vendor's ids. The guard's remaining gap is DeepSeek's, #883.

**Review hardening, in the same PR.** The verifier's first run failed the gate. A Go comment cited the SDK without `checked against`, and `tools/sdkref` reads only files the repository tracks, so the uncommitted test file had passed the implementer's own run. Codex (`gpt-6.1-sol`, `xhigh`) found four defects, all fixed:

- **The digest did not cover the route.** It missed the endpoint and the adapter's `flatten_search_results` rendering, so a route change under the same model id admitted blocks bound elsewhere. `provider.Descriptor.Route`, a digest of the protocol, base URL and flag, now opens every chain.
- **URL media could change under the digest.** An image or document fetched by URL can change its bytes while the digest stays the same, so a response to such a request now keeps no thinking.
- **Unseen blocks could stay in the leading run.** Text sent whole on a block's start, which the adapter dropped, or an empty thinking block could leave a later block in the run. The adapter now forwards a text start, and the run ends at a gap in the block indices.
- **Four documents overclaimed.** They said a changed prompt never fails a request, which DeepSeek's rule contradicts.

Each new guard was then broken on its own, and its test failed:

- dropping the route on both sides failed the route-move test;
- a chain that skips the route failed both route tests;
- a contiguity check that never fires failed the unseen-block test;
- URL media that no longer blocks keeping failed the URL test.

The verifier also had the changelog's Kimi and MiniMax claim trimmed to the two vendors the plan cites.

The Claude review (`/code-review`, Opus 5.5) then found twelve issues. Nine were fixed:

- **A refused block wedged the session.** An endpoint that refuses a kept block — the guard cannot see a key rotated or an account switched behind an unchanged route — would refuse it on every turn after, where without replay the session would have kept working. A request that fails while the session has blocks to replay now drops them all.
- **The route digest missed the key and the headers.** A gateway may route by either, so both are now in the digest.
- **The live test mishandled two cases.** Its failure branch could panic before reporting, and an SDK retry added a request body and skewed the per-turn count. It now reads the answered attempt of each turn.
- **Replay hashed when it had nothing to check.** It hashed the whole history on turns with no kept block, and now skips that.
- **A turn loaded every thread's blocks.** It now loads only its own thread's.
- **A new event count went unregistered.** A redacted block now yields an `agent.thinking` event, and docs/DIVERGENCES.md records that as an inference.
- **Two code-level fixes:** a test helper that duplicated `slices.Equal` was removed, and `streamTurn` now takes the `provider.Descriptor` rather than two adjacent strings.

Three were declined:

- Deriving the stream's digest from the replay side's chain would hash the request as built rather than as sent.
- The plan number was right once plan 59 merged (#882).
- The separate model column records which model produced a block, which #883 may key on.

Each new guard was broken on its own, and its test failed:

- a failed request that keeps its blocks failed the failed-request test;
- a primary read without the thread filter failed the per-thread test;
- a digest without the key and headers failed the route test.

After the Claude review's fixes the full `make verify` gate passed on the branch: build, cross-build, vet, format check and 67 test packages, with 90.91% total statement coverage. Review results and CI are recorded in the pull request.

The verifier's re-run passed with three notes. One was fixed: header names alike but for case could digest in either order. That first fix fixed only the digest's order. Codex's bot review on the pull request showed that the adapters, which apply headers from a map, could still send either value under an unchanged Route. The registry now refuses such a route, and a test that failed first pins that.

CodeRabbit's review on the pull request found the docs calling the guard Anthropic's own rule. It is this platform's policy, stricter than the API's: the API drops a block the requested model cannot read, and its prefix check is configurable through `thinking.block_binding.prefix_mismatch_behavior`. The plan, docs/ARCHITECTURE.md and docs/DIVERGENCES.md now say so, and DIVERGENCES states that a turn keeps thinking only when it also commits text or a tool call.

---

## A graceful stop of acked work goes stopping (plan 58, #810) — archived 2026-09-26, delivered in one PR

The recordings reversed #25's rule that only `active` work may enter `stopping`. A graceful
stop of acked `starting` work parks it there, keeping its startup lease, and the worker's
`NO_HEARTBEAT` claim on it answers 200 `stopping` with an empty `last_heartbeat`, as
`-custom-mixed-tools` #44 does, where it used to answer 412. Plan 58 holds the evidence and
the owner's scope decision, and the fragment says what changed.

The new tests failed against the old rule, each at its first assertion of it. The graceful
stop answered `stopped` and cleared the lease. The claim answered 412. The finalization test
found the item `stopped` under its startup lease. The re-arm test found a live exec item
straight after the graceful stop. The typed SDK stop decoded `stopped`. And the worker test,
stopped between its ack and its claim, got a 412 and sent no force stop. The API, re-arm and
worker tests were also run red against an unmodified export of origin/main. The queue tests
use the new pointer type, so they were run red with only that type change applied. Then each
rule was broken on its own, and the test that pins it failed each time. The mutations were:
the claim answering the stop on once-claimed `stopping` work, or on never-claimed `stopped`
work; the graceful stop clearing a `starting` item's lease, which also let the finalizer
settle it under the startup lease; queued work parked in `stopping`; and `stopWork`
re-arming every stop that moved an item.

Review then found that the sessions token still died a minute after the stop request while
its item was `stopping`. The reference worker beats and force-stops with that token, so
after a claim as late as the recorded one its force stop would have been refused 401,
leaving the item to the finalizer. The token now lives while the item is `stopping`, and
keeps the minute from the request once it is `stopped`. The new API test failed first with
that claim refused 401, and with `stopped` given the same freedom it failed on both stopped
items. Review also moved the finalizer test's inside-the-window probe from 59 s, a second
short of WindDown, to 45 s, and narrowed the worker test's claim that the worker "runs no
tool" to what the test shows: the run is cancelled on the claim's answer and posts no tool
result.

A second Codex review found that fix too wide. With no time bound on `stopping`, the
token's whole matrix outlived WindDown, its session's read and events, the skill reads and
the memory calls, for as long as no poll came to finalize the item. Past WindDown a
`stopping` item's token now reaches only its item's heartbeat and stop
(`worktoken.Principal.StopOnly`, computed in `Authenticate`'s own statement). The extended
API test failed first with all six calls it now refuses answered 200: the session read, the
events list and send, a skill read, and a memory list and create. A new unit row failed on
`StopOnly` itself. Dropping the lane's gate, or computing `StopOnly` without the WindDown
bound, each failed a test. The same review found an overclaim the first fix had repeated:
that no settlement re-arms a session while the old item's token works. That holds for the
finalizer alone. A force stop and `queue.CancelSession` settle at once, and the stopped
item's token can work for the rest of its minute beside the session's next item, as it
could before #810. The docs now say so and the API test pins it. The verifier's notes on the same text
were folded in: the finalizer needs a poll, and the minute covers a worker told of the stop
promptly.

After the second review's fixes the full `make verify` gate passed on the branch: build,
cross-build, vet, format check and 61 test packages, with 90.21% total statement coverage.
`tools/registrycheck` was clean on shape and issue state, and the `tools/sdkref` report
counted 657 citations, with no findings and no transitions awaiting a disposition. Review
results and CI are recorded in the pull request.

---

## Work Stop answers 200 (plan 57, #804) — archived 2026-09-26, delivered in one PR

The recordings reversed plan 04. All 27 recorded stops answer 200 with the work object and
none is refused, so the route answers what the spec declares, and a stop that moves nothing
answers the item unchanged. Plan 57 holds the census and the owner's decisions, and the
fragment says what changed.

The new tests fail against the old handler, every one of them at its 204; the typed SDK
`Stop` fails with the decoder error the poller works around. Each rule was then broken on its
own, and the test that pins it failed each time. The mutations were: a repeat stop answered
409 again; a stop that moved nothing re-arming (one live exec item left, where the tests want
none); a forced repeat that re-stamps `stopped_at`; a graceful stop that moves `stopping`
work; a forced stop of `stopping` work that re-stamps `stop_requested_at`, or one that leaves
`stopped_at` null; a stop answering a rendering other than GET's; and the worker without its
decoder bypass, closing the 200's body unread, or no longer ignoring 409. A stop of `stopped`
work is answered before the session lock is taken, so the re-arm mutation is caught by a stop
that loses a race to another, not by a plain repeat. The worker's 200 test catches the unread
body, and its 204 test the missing bypass. Its 409 test stops the item before the worker's
own stop, so that the worker's stop is the repeat an older server refused.

The real `ant beta:environments:work stop` was built from anthropic-cli v1.30.0 and run
against the branch. It exited 0 and printed the object for five stops in turn: a graceful
stop of active work (`stopping`), a graceful repeat (unchanged), a forced stop (`stopped`,
with the first `stop_requested_at` kept), and a forced and a graceful repeat (unchanged).
Against main it printed nothing for the 204 and exited 1 on each repeat's 409.

The full `make verify` gate passed on the branch: build, cross-build, vet, format check and
61 test packages, with about 90.2% total statement coverage (90.19–90.20% across runs). `tools/registrycheck` was clean on
shape and issue state. The `tools/sdkref` report counted 649 citations, with no findings and
no transitions awaiting a disposition. Afterwards, the container set matched the one taken
before the run.

One follow-up is filed, split out by the owner: #810, for the stop semantics the recordings
contradict. Review results and CI are recorded in the pull request.

---

## Processing order (plan 56, #793, #539) — archived 2026-09-26, delivered in three PRs (#802, #806 and this close-out)

The reference lists every event in processing order — each recorded list sorts by
`processed_at` — while this platform keeps seq as receipt order, list order and stream cursor
at once. The plan kept seq and applied the rule wherever it could without re-keying anything;
the three fragments carry what each PR changed.

- **#802** wrote each commit in processing order: a wake's running pair before the input it
  consumes (item 1), a delivered message after its target's running event (item 3), an
  interrupt after the results it synthesizes (#539), with `processed_at` kept in list order
  within the commit. Item 2, a child resuming an idle session, was registered as deliberate.
- **#806** placed an input that lands during a model request where the next request consumed
  it — in replay and in the grader and dream transcripts — which also ended the prefill a
  chained `end_turn` request sent, and moved `processed_at` to that point of consumption.
- **This close-out** has the send make every move its answers cause, where they are consumed
  and in receipt order with its interrupts. A resume pair precedes what the resumed turn
  consumes: the recorded denial-result placement, and input posted beside the answer, which
  #802 had registered as out of reach. A thread left parked re-idles beside the answer, ahead
  of pending input. Replay answers a turn's tool uses in their order, whatever order the log
  holds the results in.

Two alternatives were rejected. A full processing-order log would have matched the reference
everywhere at the price of re-keying seq, the stream cursor, paging and the chain checks, with
a migration; its one remaining gain, a mid-request input's list position, is registered in
docs/DIVERGENCES.md instead. Mimicking item 2 would have idled the session under a working
child to reproduce a shape no recording shows to be a contract.

One follow-up is filed: a grading cycle's chain check misses an ending notice that lands before
its claim (#801, predating the plan).

---

## Binding to the SDK by symbol (plan 51, #722) — archived 2026-09-17, all four slices delivered (#736, #739, #740, #741 and this close-out)

A citation into `anthropic-sdk-go`, go-jose or the `ant` CLI makes a temporal claim —
`since`, `checked against`, `absent at` a tag — and gives a locator: a symbol, a schema path
into the SDK's bundled spec, or a line span with a reason from a closed set. A pin bump
answers the two differently, and fusing them made every bump look like it invalidated
every citation. The plan (#725) and the steering documents' own rule (#727, #724) landed
first. Then `tools/sdkref` with its three rungs, the failing two still tolerating the corpus
(#736, slice 1); the registry's citations migrated, closing #660 (#739, slice 2); the Go
comments' (#740, slice 3); rung 1 learning to see a governed source named beside a symbol
with no tag, which dated twelve claims and found two no longer held, and rungs 1 and 2
failing the gate (#741, slice 4). This close-out gives the report its dispositions — an
`absent at` in an anchor's own registry line or comment paragraph, at a tag after its stamp
and no later than the pin — and [`sdk-bump.yml`](../.github/workflows/sdk-bump.yml), which
fails a pull request that moves a pin or edits a citation while a transition awaits one; the ritual is in
[REFERENCE_PROJECTS.md](./REFERENCE_PROJECTS.md). At close the corpus held 541 citations, no
shape or resolution finding, and four transitions, each already dispositioned. What the
plan left out stays named in it: semantic drift under a surviving name, coordinates into
this repository, and `anthropic-cli` beyond shape. Two follow-ups are filed: the registry's
"the pinned SDK" epithets rung 1 cannot see (#737), and the claims slice 2 found contradicted
without changing (#738).

---

## An object delete that fails is retried, not forgotten (plan 50, #645 + #320) — archived 2026-09-12, delivered in one PR

`DELETE /v1/sessions/{id}` removed a session's `files` rows in a transaction and
then deleted their objects on the request path, best-effort, under a
thirty-second budget it shared with the workspace checkpoint. What that pass did
not finish was lost permanently rather than temporarily, and the reason is the
ordering: the rows that named the objects were already gone, so nothing
afterwards — another delete, a sweep, a reap, an operator — could name them
either. Three ordinary things reached that state: a store returning an error, a
budget spent on a sequential loop of up to two hundred single-object deletes,
and a process dying between the commit and the cleanup.

The change is one substitution: the request path stops paying the debt and
starts recording it. The same `DELETE FROM files … RETURNING id` that yields the
keys enqueues them, in that transaction, so what is owed commits exactly when
the rows that referred to it stop existing — a delete that rolls back owes
nothing, and a delete that commits cannot fail to owe. A control-plane sweeper
drains the queue and defers a refused key rather than dropping it. The request
path then touches the object store not at all, which is what removed
`sessionDeleteCleanupBudget` — the largest contributor to a delete's worst-case
response — along with the partial-progress accounting the loop kept in order to
report what it had skipped.

Three choices were load-bearing and each had a plausible alternative. A new
table rather than columns on `deleted_sessions`: the tombstone's own migration
says it is "three small columns … kept indefinitely", because the reaper needs
it as permanent evidence, so keys carried there would outlive their objects and
need a done-marker to tell them apart — a queue built inside a table designed
never to drain. A control-plane sweeper rather than an executor one: the control
plane owns the `files` domain, already runs three sibling sweepers, and always
runs, whereas a deployment can have no cloud executor at all and a cleanup that
silently does not happen in some topologies is the failure being fixed. And no
delete at all on the request path rather than a delete with the queue as a
fallback: two removers would have had to agree about what happens when they
race, for a saving the wake already provides.

#320 was folded in and closed with it. The checkpoint blob's best-effort delete
was excused on the grounds that the reaper's `deleted` tier removes the same key
— but `reapPass` lists `provider.Owned()` once and visits only what that
answers, so a session whose sandbox the idle tier had already destroyed never
appears in a listing again and had no second remover at all. That is also why
the retryable cleanup could not be a new reaper tier, however natural that
sounds: it needed a sweep not scoped by what a sandbox endpoint currently holds.
The reaper's own checkpoint delete stays where it is, and the two removers cost
nothing, a missing key being nil for every backend by the seam's contract.

Eight guards were run against the broken code. Six killed their mutants
outright. The seventh is the one worth recording: moving the enqueue off the
transaction and onto the pool changes nothing any test could see, because both
versions leave the same rows behind once the delete has answered — the
difference lives entirely in the window before the commit. It took a test-only
seam in that window, and an assertion made from a second connection, where
uncommitted rows are invisible and rows written beside the transaction are not.
Without it the decision that closes the crash window would have been asserted by
the plan and by nothing else.

The eighth mutant was semantically null — it replaced `s.blobs != nil` with
`true` on a path where a store always exists — and reported two kills anyway,
which is how two rungs still asserting the old behaviour were found: they had
been red on the branch since the request-path delete was removed, and the full
package suite had not been run since. One now drains the sweeper before
asserting the checkpoint is gone; the other, which existed to prove a failing
store did not stop the delete from *reaching* the store, was rewritten around
what it now means for a delete to survive an outage — the rows go, the debt is
recorded, and the store is not consulted.
## File expiration (plan 49, #655) — archived 2026-09-11, delivered in two PRs

`POST /v1/files` rejected `expires_in_seconds` with a 400, so a client that set the
documented expiry failed its upload and nothing in the registry could expire at all.
Slice 1 (PR #691) took the parameter, added the column, and stopped serving an expired
file's content; slice 2 added the sweep that ends the published 30-day grace window.

The part worth keeping is what slice 1's review found, which was not in its diff but in
what the diff left alone. Gating the HTTP content route gated one reader of five: the
platform-managed executor read the object straight from blob storage after checking only
that a row existed, so a cloud sandbox mounted bytes a BYOC worker was refused; the brain
described the mount to the model; an outcome rubric could still be defined from a file
that could be neither downloaded nor mounted. All three passes reached that independently.
The predicate now lives once as `store.FileLiveSQL`, beside `SessionTombstoneInsertSQL`,
and the one reader that omits it names itself and says why.

Two findings were declined with the reasoning recorded in the code rather than dropped:
`now()` stays transaction-start, because a create mounting ten files should judge all ten
against one instant and the residue is a race no clock function wins; and expiry does not
reach into a sandbox already holding the bytes, which is the residual a delete already
leaves and the registry already documents.

Slice 2's review turned up the defect that mattered most in either slice: its object
deletes ran on the sweep's own cancellable context *after* the row deletions had
committed, so a controlplane restart mid-sweep would have orphaned up to a batch of
objects permanently and silently — #645's class, created fresh. They run detached with a
budget now, and report once for the set rather than once per object.

Numbering: this plan was 48 while slice 1 was in review. An earlier-opened PR (#677) held
that number for a plan invisible in any checkout and merged first, so the later claimant
renumbered to 49 and every reference moved with it — except migration 0037's comment,
which is merged and therefore immutable; its two stale claims are corrected in
`internal/api/fileretention.go`, the move `memoryretention.go` already makes for 0029's.

---

Three reviewers then found the same arithmetic defect independently, each with
the same experiment: `interval * power(2, attempts)` leaves interval range once
attempts passes 38, and `LEAST` cannot cap a product that errored on its way to
being computed. A key a store refuses permanently reaches that in about a day
and a half — seven doublings to the hourly cap, then one attempt an hour — and
from there every deferral fails, so the attempt goes uncounted, the cause
unrecorded, and the row keeps only its claim: the key comes back far sooner than
the cap promises rather than later, with the operator-facing column frozen at
the last value it could write. The cap inverted exactly where it was needed.

The sharpest finding was not a defect in the code but in the guard over it. The
rung asserting that the enqueue rides the transaction read the queue from a
second connection in the pre-commit window and found it empty — which an enqueue
moved *after* the commit, the shape the old cleanup had and the one #645 is
actually about, also satisfies. The rung now brackets the commit from both
sides: nothing visible before it, both keys visible the instant it returns, so
an enqueue that is not on the transaction has nowhere to be. A second rung
covers the half no assertion after the fact can reach, failing the delete
between the enqueue and the commit and requiring that the queue be empty and the
deliverable's row still present.

One design decision was reversed in review. The enqueue had asked
`s.blobs != nil` first, on the reasoning that without a store no object was ever
written — which confuses a fact about the deployment that wrote the objects with
the configuration the replica happens to have booted with. A control plane that
had a store and returns without one would have taken the rows away and recorded
nothing, and no later configuration could recover keys nobody wrote down: the
permanent orphaning this plan exists to end, reintroduced by the guard against
it. Enqueueing unconditionally costs a deployment that never had a store one row
per deleted session, which the first sweeper to exist drains, a missing key
being nil for every backend.

Also corrected: a refused sweep logged nothing at all, so an outage was silent
while the backlog grew, against a comment in the same file justifying the hour
cap as "a line in a log a day"; `truncateError` cut at byte 500 and could split
a rune, which a UTF8 database refuses on insert — the failure
`internal/identity`'s own `truncate` documents at length, reintroduced, and
worse here because a store error has not been through `encoding/json` and need
not be valid UTF-8 at all; the claim lease was sized for one store call while
covering a batch of a hundred; the rows were deleted at the end of a pass rather
than each as its object went, leaving the keys already deleted claimable for
longest; and the wake sat behind the broadcast budget instead of beside the
commit. One review claim was refuted rather than fixed: that Postgres rejects
Go's duration spelling as an interval. It does not — `'1m0s'::interval` is
`00:01:00`, measured — though the durations now reach SQL as seconds through
`make_interval` anyway, which is what the rest of the repo does and what makes
the question moot.

## A session's end kicks the reaper (plan 48, #354) — archived 2026-09-11, delivered in one PR

`DELETE /v1/sessions/{id}` returned `session_deleted` while the container stayed
`Up` for as long as a full `EXECUTOR_REAP_INTERVAL`. Plan 24 had chosen that
latency deliberately and stated it as a property; this retired the first half of
that sentence and kept the second, which is that the wire cannot observe any of
it.

The decision that kept the change small was to wake the **existing** `reapLoop`
rather than reap a named session: a targeted reap would have had to re-establish
by hand the `Owned()` gate, the gate-token revoke, the cloud-only predicate, the
deleted tier's blob-delete retry and the memory-sync ordering that `reapPass`
gets by construction. `reapSession`'s signature and every existing call site
went untouched, which is itself the evidence that idle-TTL and orphan behaviour
were unchanged.

Two design errors shipped in the first commit and were caught in review, both by
the Codex reviewer and `/code-review` independently. The first: the producer
fired **after** the commit on a detached, budgeted context, on the stated
grounds that an in-transaction `pg_notify` could doom a delete that had
otherwise succeeded. That confused a statement failing before commit — ordinary,
and a risk every work enqueue in the codebase already takes — with failing a
delete that has already committed, which a pre-commit `NOTIFY` cannot do, since
Postgres queues it and delivers only on commit. What the post-commit version
actually cost was a synchronous five-second budget on both endings and a crash
window. The kick now rides the ending transaction, as `NotifyWorkEnqueued`
beside it always has.

The second was sharper, and was verified experimentally by both reviewers before
it was believed: the listener dialled the raw `DATABASE_URL` with `pgx.Connect`.
`pgxpool.ParseConfig` consumes the `pool_*` options a DSN may carry, but
`pgx.ParseConfig` leaves them in the startup packet, where the server answers
`FATAL: unrecognized configuration parameter "pool_max_conns"` and refuses the
connection. Any deployment that tuned its pool in the DSN — the shape
`cmd/executor`'s own documentation tells operators to use — would have had a
listener that never established, a warning every backoff, and teardown silently
back on the interval the change existed to stop waiting for. No test caught it
because the fixture DSN carries no query string at all. The listener now dials
the pool's parsed configuration, and a rung pins both halves: that the raw parse
fails to connect, and that the pool's config works.

Acceptance ran on real binaries with `EXECUTOR_REAP_INTERVAL=1h`, where the
container was destroyed 0.428s after the `DELETE` and 0.448s after an archive —
arithmetically impossible from the ticker. Six guards were each run against the
broken code. One did not kill its mutant on the first attempt: the shutdown
rung's deadline was longer than the reconnect backoff, so a retry pause that
ignored its context still finished inside it. Tightening the deadline below the
backoff is what made it a guard rather than a test that passes whatever the code
does.

Left open: the cost of a wake, since every listening executor sweeps
everything it owns, so the reaper's load now follows the rate at which sessions
end. No debounce was imposed — a sweep per ended session is work proportional to
work, and a tuning knob invented ahead of a measurement is the kind of
configurability this repo refuses. Terminate, deferred to #688 as a third
ending the brain's settlement writes, was not left open at all: no settlement
moves a session to `terminated`, which this file had already recorded under
plan 24's review hardening. #688 closed unbuilt on 2026-09-12, and what the
closure exposed — `classifyForReap`'s terminated tier reading a status no
producer writes, and the question of whether the status should exist — is
#710's.

## Dreams — the in-place run, and plan 41 closed (plan 41 slice 4, run 2026-09-07) — ✅ passed

Slice 4 is the plan's last code, so this record carries both the acceptance run and the archived
plan's progress summary.

**The run.** `TestDreamPipelineInPlace` at the tip of `feat/dreams-slice-4`, through the live eval
tier rather than the compose stack, because what it has to show is what an in-place session cannot
do. A store of two memories — one the transcript retires outright (the vendor portal was shut
down), one nothing speaks to — consolidated under `output_behavior: update_existing`.

- `completed` in **1m30s**, spending 17,107 input and 3,538 output tokens over stage spends of
  5 / 9 / 4 / 4, every stage far inside its cap.
- `outputs[]` named the input store: no clone was written, which is the whole of what in-place
  means on the wire.
- The retired memory **is still there**, and is no longer the fact it was: rewritten as a tombstone
  naming the internal finance app that replaced it. Nothing in that session could have deleted it —
  `bash` is disabled and the file tools do not remove — so the tombstone is the design working
  rather than the model being tidy.
- `/MEMORY.md` came back rewritten with the retirement listed where the caller will look for it.
  Where the successor is written is the model's call and the graders do not fix it: an earlier run
  on the same store put it in a new `/facts/expenses-filing.md`, this one inside the tombstone.
- `/facts/build.md`, which no transcript mentioned, came back byte-identical.

**Plan 41's delivery, in five slices.** Slice 1 landed the surface and the storage — migration
`0034`, `drm_`, the five routes, create-time validation, the list, and archive and cancel over a
state machine with no runner behind it. Slice 2 landed the runner: the sweep, the store clone, the
hidden internal agent and environment, transcript rendering with its redaction and caps, and a
one-stage pipeline, accepted end to end with the real `ant` CLI. Slice 3 replaced that one stage
with the plan's four, added the batched digest threads, measured the turn caps against live runs
that refuted the plan's first guess, and was accepted at the hundred-transcript bound. Slice 4 is
this one. Slice 0, the recording that would settle the registry's dream inferences, was attempted
2026-09-05 and answered nothing — the organization is not enrolled in the preview — and it settles
entries rather than code, which is why the plan archived without it.
[#475](https://github.com/OpenSDLC-Dev/managed-agent-platform/issues/475) is closed with it: the
owner's decision on 2026-09-07 was that `/v1/dreams` is a research preview this account cannot
reach, so the recording is not work waiting on a date. The twelve entries it would have settled
stay INFERRED under #78 like every other unrecorded reading, and a future enrollment converts them
there rather than reopening a delivered plan.

**What the slices taught, which the plan could not have known.** The merge rules were missing a
rule: two memories stating the same thing are folded into one, because "nothing is removed on
suspicion" correctly reads a duplicate as no licence to remove, and a live run left both files in
place while obeying every rule it had. An idle session is not a finished stage — a failed turn
leaves exactly the state a finished one does, and the two delegation bounds leave it wearing a
different stop reason again. And a batch named by a filename prefix is not a batch: sequence
numbers are not padded, so at the hundred bound one batch claimed most of the others, which cost
twice the input tokens until it was found.

---

## Dreams — the hundred-transcript bound through the four-stage pipeline (plan 41 slice 3, run 2026-09-06) — ✅ passed

Plan §1 slice 3 asks for "a second acceptance run at the 100-transcript bound", the number §7 and
§9 size the batch and the live-thread cap for. Run at 40ee893 on `feat/dreams-slice-3` through the
live eval tier (`TestDreamPipelineHundred`, `RUN_EVALS=1`) rather than the compose stack, because
what this run has to show is a fan-out the `ant` CLI cannot see: the digest threads belong to the
pipeline session, and the count is the whole question.

- A hundred one-turn sessions drove first, ten at a time, each stating one module's build id — no
  tool call, so none of them provisioned a container. The dream then took all hundred as its
  input over an empty store, with the instruction to group by module and keep every build id
  greppable.
- `completed` in **11m15s** against the runner's 40-minute budget, spending **437,110 input and
  38,968 output tokens**. No stage came near its cap.
- **Thirteen digest threads**, which is `ceil(100/8)` exactly — the fan-out the batch size
  predicts, measured rather than intended. This is what the divergence entry rests on: one thread
  per transcript, which the reference's own recording shows, would have asked for a hundred live
  threads against this platform's cap of 25.
- The store synced twice: 100 memories pushed by the merge stage, then 1 by the index stage. The
  output store's `/MEMORY.md` was present and named them.

A second run at 13ea2d1, after the review round that followed, is the one the shipping code
produced: `completed` in **10m10s**, again thirteen threads, but **209,898 input tokens** against
the first run's 437,110 for the same hundred transcripts. The halving is almost certainly the
review's own finding: the stage-2 message had told each thread to take "the files whose names
begin with those sequence numbers", and sequence numbers are not padded, so batch 1 claimed
transcripts 1 to 8 and also 10 to 89 and 100. Every batch read far more than its own. One run
either side is not a controlled measurement, but nothing else about the run changed and the
mechanism is exact.

The seeded run beside it (`TestDreamPipeline`, four graders on consolidation quality) passed three
times in a row on the same code. Its fourth-from-last run is the one that earned the merge rules a
new line: it left a duplicated preference stated in two files while obeying every rule it had been
given, because "nothing is removed on suspicion" reads a duplicate as no licence to remove.

---

## A package credential out of argv (plan 46, #599) — archived 2026-09-06, delivered in one PR

Plan 40 left two residuals when it closed the durable surface, and #599 tracked
them: a credential embedded in a `config.packages` entry rode in the assembled
install command, and `packages_digest` was an unsalted hash of the entries.

The design rests on which file each fetcher actually reads, so that was measured
rather than recalled — a local origin demanding Basic auth, recording what
arrived, on 2026-09-06. `git` 2.47.3 authenticates from `$HOME/.netrc` with no
credential helper configured, on the retry after the 401; pip 25.0.1's own
fetcher sends the same header from the same file on its **first** request; npm
11 reads no netrc at all and sends it from `$HOME/.npmrc`'s per-host `username`
and base64 `_password`. `always-auth`, which npm's older documentation asks for
beside them, is written by nothing here: npm 11 warns that the key is unknown
and authenticates without it, and npm 6 sends no credential for a non-registry
fetch with or without it — which also makes npm 6 the one shape this change
makes worse, and the security guide says so. Two properties of the netrc format were
measured with them, because both decide what the writer may emit: a `machine`
line matches on the hostname alone, port excluded, and a value *may* be
double-quoted, with `\"` and `\\` honoured inside the quotes. The writer
nevertheless must not quote, for a reason curl could not have shown and the
Claude review did.

The obvious alternative — leave the credential out of the entry and let the
gate's egress substitution put it in from a vault — was rejected on evidence
rather than taste: the gate substitutes only on plain HTTP, where the platform
holds the request plaintext, and an HTTPS request rides through as an opaque
CONNECT tunnel (#166). A package registry is HTTPS, so the placeholder would
reach the origin literally.

What the change does **not** close is stated in the security guide rather than
implied: an install needs root and the agent's tool calls run in that same
sandbox as the same user, so the materialized file is exactly as readable there
as the argv it replaced, for the length of the install. The sandbox is one trust
domain. Six entry shapes also keep the exposure they had — a credential in a
query parameter, a transport that reads neither file, a manager that reads
neither (`apt`, `cargo`, `gem`), a hostname two entries disagree about, a value a
bare netrc cannot carry, and a userinfo Go's URL grammar refuses — and all but
the first are named in a warn line rather than left silent. What the change does close is everything
outside the sandbox for every other shape: the Kubernetes apiserver's audit log,
whose readers are cluster operators and whose records outlive the session, and
the digest oracle an environment key could read while the config it digests
needs a management key.

**The reviews rewrote four of the decisions, and the sharpest finding was that
the fix did not fix the common case.** The first draft parsed each entry as a
URL — but pip's PEP 508 direct reference (`private-lib @ git+https://…`) and
npm's alias (`private-lib@https://…`) nest the URL inside the entry, both are
syntax their managers accept, and `url.Parse` of the whole entry sees neither.
Those credentials went on reaching argv with no warning at all. The scan is a
regexp now, of the shape the package's own message redactor already uses for the
same job on the way out.

Three more, each a defect in the change rather than in what it replaced. Taking
the digest over the stripped list closed the oracle and broke the sentinel's
"until the list changes" contract: a rotated credential digested the same as the
broken one it replaced, so a list that had spent its three attempts would never
install again — there are two digests now, and only the published one is
stripped. A netrc `machine` line matches the hostname alone, so two entries
naming one host with different credentials collapsed into whichever was written,
and one service would have been sent the other's secret; a host two entries
disagree about now keeps both inline. And a transport that reads neither file —
`git+ssh`, `hg+https`, `svn+https` — had its credential lifted into a file
nothing would read, breaking an install that worked.

The cleanup was claimed on every exit path and was not on any of three. A
timed-out install is SIGKILLed by process group on both backends, which no EXIT
trap survives; a write or an exec can fail before the shell starts; and — found
by writing the test the reviews showed was missing, which runs the assembled
command through a real shell instead of asserting that it contains a trap — bash
3.2 replaces a subshell with its last command and takes the EXIT trap with it,
where bash 5 does not. The group ends on `exit "$?"` now, and the executor asks
for the directory again after the install returns.

**The Claude pass then found a regression no measurement of ours could have
seen, because it was in a parser this platform does not run.** The writer quoted
every netrc value, which curl reads correctly — and pip's own fetcher does not
go through curl. It goes through Python's `netrc` module, and that module did
not strip quotes before 3.11: python 3.10.21 hands back `"bot"` and `"s3cr3t"`
where 3.12.14 hands back `bot` and `s3cr3t`, so pip would have sent the quotes
and every credentialed direct-URL install on an Ubuntu 22.04 or Debian bullseye
image would have started failing. Values are written bare now, and a credential
a bare value cannot carry keeps its entry.

Five more from the same pass, each a defect in the change. The scheme allowlist
asked the wrong half of the question: `apt`, `cargo` and `gem` read their own
credential stores, so an https credential in one of their entries was being
lifted into a netrc none of them reads — the same break the allowlist exists to
prevent, one level up. A netrc matches its machine name case-insensitively and
ignores a trailing dot, so `Registry.Example` and `registry.example.` slipped
past the one-host-one-credential check as two hosts and curl would have sent one
service the other's secret. An entry whose authority is empty (`https://u:p@/x`)
wrote a nameless `machine` line, which makes the *whole file* unparseable for
pip and drops every other host's credential with it. A userinfo Go's URL grammar
refuses — an unescaped `^`, a malformed `%` — was dropped by a bare `continue`,
so that credential stayed in argv with no warning at all, the silent exception
the design exists to avoid. And publishing the stripped digest silenced the
event dedupe across a rotation: two lists differing only in a credential publish
one digest, so the corrected credential's failures read as repeats of the broken
one's and a client watching would have seen nothing. The executor says the list
changed now, and a changed list is emitted without consulting the history.

**A third round, on the PR itself, found the two the first two had left.** The
one-credential-per-host rule compared credentials to credentials, and so never
saw a list that names one host both with a credential and without one: only the
credentialed URL entered the conflict scan, no disagreement was found, and the
netrc line written for it would have been sent to the uncredentialed URL as well
— preemptively, since pip sends Basic from a netrc on the first request rather
than on a 401 — putting a secret meant for one port at a service on another, or
over plain `http`. That is a widening of exactly the kind the rule exists to
refuse. The scan reads every URL in the list now, not only the ones carrying a
userinfo, and an absent credential counts as a disagreement; a URL carrying its
own is unaffected, because its own wins.

The second was in the dedupe flag the round before had added. It read a
*missing* sentinel record as "the list changed" — but the two terminal refusals,
an invalid entry and an over-long assembled command, emit and return without
writing a record at all, so no pass after the first would find one. Each tool
call would have appended another identical exhausted `session.error`, without
bound, for the life of the sandbox. A change now means a record whose digest
differs; with no record there is nothing to have changed from, and the dedupe
query is the right answer.

CodeRabbit found the same dedupe defect independently, and three more. Two were
documentation telling a reader something the code contradicts: the security
guide offered an npm 6 workaround — move the credential into the image's own npm
configuration — that the paragraph's own measurement rules out, since npm 6
derives auth from the configured registry and sends it to no other host, so no
`.npmrc` key restores a lifted tarball credential. And the credential files were
landing `0644`, because a zero `FileWrite.Mode` means `0644`; they are `0600`
now, which does not close the same-user read the design concedes but does keep
out any other user the image carries. The third was a test that could not fail —
it compared SHA-256 over two different strings, which always differ — standing
in for the sentinel's "until the list changes" contract. It is driven end to end
now: a credentialed list fails its three attempts, the credential is rotated,
and the fourth install runs against a fresh attempt count, both lists assembling
the same credential-free command so that only the sentinel can tell them
apart.

---

## Dreams — real `ant` CLI and `claude-haiku-4-5` against the runner (plan 41 slice 2, run 2026-09-06) — ✅ passed

Plan §1 slice 2 asks that the runner be "accepted end to end with the real `ant` CLI and a real
model over a seeded store and two transcripts", and §7's acceptance bullet for `retrieve` through
`pending` → `running` → `completed` with the output store's memories read back. Run at 69784d6 on
`feat/dreams-slice-2` against the owner's local compose stack, rebuilding **only** `controlplane`
and `brain` from this checkout: the brain applied migration `0034_dreams.sql` (additive, already
on `main`) on start, its container env is byte-identical to before the recreate, and the
controlplane's differs by exactly the three empty `DREAM_*` keys the branch's compose adds — so
the binary's defaults apply, a 30 s tick and a 2 h timeout. The executor kept its old image. Seed:
one `cloud` environment, one agent on `claude-haiku-4-5` with the default toolset at
`always_allow`, a store of four memories (a stale `/facts/deploy-target.md` naming staging-1, two
overlapping tabs preferences, and an untouched `/facts/vendor-portal.md` carrying an `sk-test-…`
example key), and two one-turn sessions — one correcting the deploy target to prod-2, one stating
the tabs and imperative-mood preferences, each with a small `bash` call.

- `create --input '{type: memory_store, …}' --input '{type: sessions, session_ids: […]}' --model
  claude-haiku-4-5 --instructions 'Organize the store by topic and keep the user's own wording.'`
  → `pending`, `session_id` null and `outputs` empty. `retrieve` every 10 s: `pending` at
  07:37:13Z and 07:37:23Z, `running` at 07:37:34Z — one tick later — already carrying both
  `session_id` and a one-element `outputs`, then `completed` at 07:38:34Z with `ended_at`
  07:38:31.840346Z, 78 s after create. `usage` on the terminal dream: 7046 input, 2953 output,
  37937 cache-read, 0 cache-creation.
- While `running`, `sessions retrieve` on the pipeline session: `agent.id` `agent_dreamrunner`
  version 1 named `dream`, its model the dream's, `environment_id` `env_dreamrunner`, the
  consolidation system prompt inline, an `agent_toolset_20260401` at `always_allow` with
  `web_fetch` and `web_search` disabled, a `coordinator` roster holding only itself, and four
  `resources[]` — the cloned store `read_write` at `/mnt/memory/slice2-input-store-dream-<token>`,
  and three file rows at `/mnt/session/uploads/dream/transcripts/{1,2}-<sesn>.md` and
  `…/dream/INDEX.md`.
- `agents retrieve --agent-id agent_dreamrunner` → `404 not_found_error`, "agent agent_dreamrunner
  not found"; `environments retrieve --environment-id env_dreamrunner` the same. `files list`
  showed the three rows named `dream/<drm>/1-<sesn>.md` (878 B), `dream/<drm>/2-<sesn>.md` (514 B)
  and `dream/<drm>/INDEX.md` (682 B). `sessions:events send` on the pipeline session → `400
  invalid_request_error`, "session is owned by dream drm_…".
- The pipeline log, 66 events over 9 model turns and 18 tool calls (8 `read`, 5 `bash`, 5
  `write`), far under the 300-turn stage cap. `INDEX.md` renders one line per transcript — seq,
  session id, time, turn count, rendered bytes, and an elided first user message; a transcript
  renders `# session <sesn>` and then `## user` / `## agent` / `## tool call: bash` / `## tool
  result`. The session read both transcripts and all four memories, wrote `/workspace/dream/plan.md`
  and `report.md`, and rewrote the store.
- The output store, named `Slice2 input store (dream <token>)`: `/facts/deploy-target.md` (296 B)
  now reads "the deploy target is now prod-2 … migrated off staging-1"; the two preference files
  are merged into one `/prefs/code-style.md` (210 B) quoting the user's own wording;
  `/facts/vendor-portal.md` is byte-identical to the seed with its example key intact — the
  end-of-stage secret scan covers the versions the session wrote, not what the clone carried; and
  `/MEMORY.md` (328 B) holds one resolving line per memory. The **input** store is untouched: the
  same four paths with the same four `content_sha256`.
- 30 s after `ended_at` the closing arm landed: the pipeline session `archived_at`
  07:39:01.82991Z, `files list` carries no `dream/` row, and each of the three file ids the
  session's `resources[]` still names answers `404 file … not found`. A send now → `400 … is
  archived and read-only` — the dream gate replaced by the ordinary one. `list --status completed`
  serves the dream.
- A second dream, canceled the moment it turned `running` (created 07:40:19Z, `running` 07:40:34Z
  with its own pipeline session): `cancel` → `canceled`, `ended_at` 07:40:34.945607Z, `archived_at`
  still null. The next tick archived its session at 07:41:01.829965Z; the `dreams` row read through
  `psql` carries `closed_at` at that same instant and `attempts` 1 — `closed_at` is not on the
  wire. Its clone survives, holding the four seed memories unchanged.
- `archive` on both → `archived_at` stamped with `status` left at `completed` and `canceled`;
  `list` then omits them and `list --include-archived` serves both.

Two things the run pinned that the code, not the plan, decides: the runner's own code logs nothing
on the happy path — every `slog` call it makes is a path that went wrong or was skipped: two
warnings in the tick loop (a database clock it could not read, a tick that did not finish), three
errors in the start arm, and one debug line for a tick a saturated sweep budget skips. The one line
a successful start does emit is not the runner's: creating the pipeline session records the shared
committer's `session created with resources` at Info, as a wire create and a deployment fire do. So
a dream's lifecycle is observable through the `dream.*` metrics and the wire, never `docker logs`;
and an archived pipeline session still reads `status: idle`, the archive being `archived_at` rather
than a status of its own. Slice 3 owns the four stages, the digest threads, the report and the 100-transcript
run; slice 4 owns `update_existing` and its hold, still refused at create here.

---

## The `unrestricted` address floor (plan 45, #570) — archived 2026-09-06, delivered in one PR

`unrestricted` admitted every host *and* every address. A recording of the
reference on 2026-09-03 answered the question `internal/gate/policy.go` had been
deferring in a comment: on one `unrestricted` environment it refused
`http://169.254.169.254/` with **403 `Destination IP is in a private/reserved
range`** and answered `https://example.com/` with 200. Unrestricted in its
hosts, floored in its addresses — which is the distinction the `admission` type
already existed to keep apart, so the change is one exemption removed from
`floored()`.

Plan 44 is what made it that small: the gate's dialler already resolves a name
once and holds every resolved address to the admission class before any connect,
so the floor was wired to the class and was only being asked the wrong question
for one of them.

Two things travelled with it. The refusal's **shape**: a dial the floor stopped
surfaced as 502 `cannot reach host`, which reads as an origin that did not
answer rather than as a policy answer, and it now carries the reference's 403
and wording — for the MCP and package-registry classes as well, which had the
same misreport. The tests that used the two status codes to prove *which*
mechanism refused keep that distinction and read the body for it. And the
**empty authority** found in #596's review: `CONNECT :443` gives an empty host,
`admit` short-circuits on `admitAll` before any host is examined, and `":443"`
is Go's local-system form — so the gate dialled loopback in the namespace it
shares with the sandbox. It is refused now before any host set is consulted,
which holds even for the class the floor exempts.

The review passes found three things worth keeping. The verification caught two
scopings the change had made stale — `docs/ARCHITECTURE.md`'s `dialguard/` row
and `newDialer`'s own doc comment both still said the floor runs "only for a
dial a widening flag admitted" — and named a reachability change nobody had:
with `NO_PROXY` forced empty, a sandbox curling its *own* loopback through the
proxy now gets the 403. The Codex pass found the one that mattered: the raw test
helper returned the response *headers* as the body, so a body assertion would
have passed on almost anything, and under it sat a claim the tests could not
hold — `http.Error` appends a newline, so the body is the reference's *wording*
and never its bytes. The helper splits at the blank line now and the claim says
wording; a curl transcript could not have settled the bytes either way. It also
caught the plan asserting a "private or reserved" refusal where the probe showed
link-local alone, which the changelog and the registry had qualified correctly
and the plan had not.

The Claude reviewer's pass then found the one that mattered most, and it was in
the change this PR had just made: the 403 was keyed on `dialguard.ErrRefused`,
which is wider than the floor. That sentinel also wraps an authority the dialler
could not split and a lookup that returned no address of a usable family — and
the second is raised *before* the floor is asked anything, so an `admitOperator`
dial, the one class the floor never judges, could be told its destination was in
a private range. The gate marks its own refusal now and matches on that. The
same pass moved the empty-host check out of the two handlers into
`policy.admit`, where `admitAll` was answering before any host was examined in
the first place, so a caller added later inherits it.

Mutation-tested per the repo rule: 8 mutants, 8 killed, each by a named test.
One survived its first pass and was real — the marker that tells the floor's own
refusal from the rest carries an `ip != nil` half, and nothing held it, so an
address the dialler never read would have been called private/reserved. One
kill is worth reporting on its own: putting the exemption back on
`allowed_hosts` instead of `unrestricted` is killed by twenty tests, which is
what an exemption that most of the suite depends on should look like, and is the
evidence that the one being removed was the narrower of the two.

What it does not cover is a deployment shape rather than a policy: a session
the executor provisions no gate for is networked directly by the Docker backend,
so nothing in `internal/gate` runs for it. That is any `unrestricted` session
with no vault attached (`wantsGate` is `limited`-or-vault-attached) and, because
the same condition also requires a configured gate image and control-plane URL,
every session at all on a deployment that sets neither — the chart's default. That is #620, with the three options costed —
provision a gate for every session, enforce at the sandbox network layer, or
register the gap — and it was split out deliberately rather than decided inside
a policy change.

---

## Dreams — real `ant` CLI against `/v1/dreams` (plan 41 slice 1, run 2026-09-06) — ✅ passed

The plan's §7 acceptance bullet asks that the real `ant beta:dreams create|retrieve|list|cancel|
archive` work against this platform. Recorded with `ant` v1.30.0 (which pins anthropic-sdk-go
v1.70.1) against the branch's own `controlplane` on a throwaway Postgres, at a1302ea on
`feat/dreams-slice-1`; the reviewers' round below changed tests and documents alone, nothing the
transcript exercises. Two CLI facts the transcript needed: `--input`
is one mapping per element (`--input '{type: memory_store, …}' --input '{type: sessions, …}'`), and
a dream's `--model` takes the bare id string as readily as the `{id, speed}` mapping — unlike an
agent's `--model`, which the CLI still refuses as "string was used where mapping is expected".

- `create --model claude-sonnet-4-6` → the fourteen-key `dream`: `status` `pending`, `inputs`
  echoed in request order with the ids as sent, `outputs: []`, `model: {id: claude-sonnet-4-6}` with
  no `speed`, `instructions: null`, `output_behavior: {type: create_new}` (the documented default,
  never sent), `session_id`/`ended_at`/`archived_at`/`error` all null, and `usage` four zero
  counters with `cache_creation_input_tokens` flat rather than a session's nested split.
  `retrieve` → the same body.
- `create --model '{"id":"claude-sonnet-4-6","speed":"fast"}' --instructions … --output-behavior
  '{"type":"create_new"}'` → all three echoed, `speed: fast` among them.
- `list` and `list --status pending` → both dreams, newest first; `list --limit 1 --max-items -1` →
  the CLI auto-paged one per page through this platform's `k1|` cursor (with `--debug`, two GETs,
  the second carrying `page=`), neither dream repeated.
- `--output-behavior '{"type":"update_existing","memory_store_id":<the input store>}'` → `400
  output_behavior.type update_existing is not available yet on this platform` — slice 1's hold,
  taken before any target rule, so no row can carry a target this platform cannot yet run.
- The refusals, each `400 invalid_request_error`: the archived store (`memory store … is
  archived`), a session that does not exist (`session sesn_zzz… not found`), 101 session ids
  (`session_ids must carry 1 to 100 session ids, not 101`), and `--model ''`, which the CLI's YAML
  parse sends as a null and the platform answers `model is required`.
- `archive` on the pending dream → `400 dream … is pending; cancel it first`; `cancel` → `canceled`
  with `ended_at` set and `archived_at` still null; `cancel` again → the same body and the same
  `ended_at`; `archive` → `archived_at` set with `status` left at `canceled`; `archive` again → the
  same `archived_at`. `list` then omits the dream, while `list --include-archived`, `retrieve` and
  `list --status canceled --include-archived` all serve it.
- `retrieve` with a `drm_` id nothing owns → `404 not_found_error`.

Slice 1 has no runner, so a dream never leaves `pending` except through `cancel`: `running`,
`completed` and `failed`, the pipeline `session_id`, the harvested `outputs` and the output store's
memories are slice 2's acceptance, and `update_existing` is slice 4's.

**Review round** (the verifier's and both reviewers' findings, each verified against the source
before acting):

- *Verifier* — PASS: `make verify` green at 90.21% total coverage; two mutation probes in a
  throwaway copy (the keyset tiebreak, the foreign-cursor guard) each failed the test that pins
  them; all five routes exercised live over HTTP with the SDK's framing; the wire diff against
  v1.70.1 clean. One note: the CLI lane above was reproduced over raw HTTP, not re-driven through
  the binary.
- *Codex and the Claude reviewer, refuted and registered* — "an explicit `output_behavior: null`
  must 400; the spec types the field non-nullable". The same finding was refuted for memory
  stores in this file's plan 36 slice 1 record: an explicit null is the unset value on every
  create route here, and a dreams-only 400 would diverge from that rule, not from the reference,
  whose answer is unrecorded. The leniency is now pinned by a test and registered as an INFERRED
  entry with a recording probe.
- *Codex, the Claude reviewer* — the foreign-cursor guard was tested on one of its four arms, so
  narrowing it to the memory-store list's `versioned` check would have passed. Now one case per
  arm: version, seq, path and a prev-direction time cursor.
- *Codex, the Claude reviewer* — the instructions bound was exercised with ASCII alone, so a byte
  count would have passed; and exactly 100 session ids were never accepted, so a cap of 99 would
  have too. Both boundaries are pinned, the first with 4,096 two-byte characters.
- *Codex* — the `update_existing`-with-an-unknown-key case accepted either 400, so removing the
  arm's key check would have passed on the refusal. It now pins the unknown-key message.
- *Codex* — #475's title still carried the `(post-v1)` marker the plan's preamble takes off in
  this PR. Taken off.
- *The Claude reviewer, refuted* — "every `##` section in this file is preceded by `---`, and the
  new record broke the pattern". Twenty-two rules over sixty-five sections on `main`; the premise
  came from a truncated grep.

## One resolution per dial (plan 44, #601) — archived 2026-09-06, delivered in one PR

Every outbound connection this platform makes to a customer-supplied or
agent-declared name — a smaller set than every outbound connection, because a
repository clone's host is fixed to `github.com` by the create-time grammar and
the web backends dial an operator-configured reader rather than the agent's
URL — now goes through one dialler, `dialguard.Dialer`: it
resolves the name **once**, holds every address that came back to the
address floor before any connect, and dials those addresses. Five call sites
moved onto it — the per-session gate, `internal/mcp`'s two clients behind
the executor, the vault-credential probe, the OAuth token-endpoint refresh
and the JWKS fetch — and `dialguard.Control`, which had been the shared
mechanism, was deleted with its last caller: two mechanisms answering "what
does this platform do before it connects" is the drift the change exists to
remove.

The cost the issue named was paid rather than avoided. Dialling a resolved
literal loses three things `net.Dialer` was providing, and all three are
reproduced: failover to the next address, a per-address share of the budget
floored at two seconds, and the second address family started after a 300ms
fallback delay (RFC 6555), first connection winning and the loser cancelled
and closed. The share's floor is Go's own rule, and the suite drives it
either side — with less than the floor left, an attempt gets what remains
rather than a slice too short to complete a handshake in. A fourth thing had
to be reproduced and was missed on the first pass: `net.Dialer` applies its
`Timeout` at the top of `DialContext`, before it resolves, so the bound
covers the lookup too. Applying it after the lookup left a hanging resolver
— and a dial to an address literal, which skips the multi-address path
entirely — bounded only by the caller's context, which for the gate is the
sandbox's own request. Caught by re-reading the new code against Go's, not
by a test, which is why one now exists.

**What the change does not do is the part worth recording.** #601's option
4, the one settled on, is written there as closing "the search-list gap …
uniformly for every class". That clause does not hold, and this is the
correction: a single resolution of `api.example.com` under `ndots:5` still
consults the `search` list first, still answers from an internal zone, and
`dialguard.IPAllowed` still admits the RFC 1918 address it returns —
deliberately, because on-prem MCP servers live there. Both reviewers then
made the same point about the correction itself, and it is the sharper
version: the residual is not the search list, it is a *private answer for a
declared name*, which split-horizon DNS and a controlled zone produce
absolutely and without any completion at all. Rooting — #601's options 1 to
3 — narrows that residual rather than ending it. The legitimate case and the
leak are identical in everything the gate can observe: an MCP-class host, a
private resolved address, and a credential matched by name.
`nexus.infra:8080` with a bearer and `api.example.com:80` with one differ
only in *which name answered*, which is not an address question. So no rule
about the resolved address separates them, and #601 stays open for the
policy half — its options 1 to 3, rooting the MCP class outright, rooting it
with an opt-out, or preferring the absolute answer. What plan 44 closes is
the other half: the decision and the socket no longer consult different
resolutions, and the address is now an input the request path holds, which
is what #570 needs before it can give `unrestricted` a floor at all.

Three review passes ran against it — the verifier, a Codex reviewer and
`/code-review` — and between them they found three defects that were real
rather than stylistic, each now carrying a test and a mutant. The dial timeout
did not bound the lookup, so a hanging resolver was held only by the caller's
context. The families were partitioned *after* the floor filtered the answer,
so refusing the preferred family's first address handed the lead to the other
one — where `net.Dialer` partitions before its hook runs. And the
`net.SplitHostPort`-error path handed its address straight to the standard
dialler, which was the one route on which a socket could open without the floor
having been asked anything; folding it into the unreadable-address branch means
no path reaches a socket unjudged, rather than no path anybody thought of.

Two more came out of reading the new code against Go's rather than from any
finding: `net.Resolver.LookupIP` drops `IPAddr.Zone` (it builds its result from
each answer's `IP`), so the resolution moved to `LookupIPAddr` and the family
filtering a `tcp4` dial needs moved here, which is where `net.Dialer` does it
too; and `net.IP` carries an A record as sixteen IPv4-mapped bytes, which
`netip` reads literally, so `198.51.100.1` was being dialled as
`[::ffff:198.51.100.1]`.

Mutation-tested per the repo rule: 29 mutants, 29 killed, no survivors, each
by a named test rather than by a build failure — which the review pass asked
to be checked rather than asserted, and which turned up one mutant that was
dying by hanging the package until its own timeout; the test was bounded
rather than the mutant retired. The full gate run turned up the same lesson from
the other side: the test for a spent budget raced the dialler it was driving.
Under `partialDeadline`'s two-second floor every address is granted whatever is
left of the budget, so the per-address deadline lands on the parent's, and when
the child's timer wins the loop takes one more address and reports the first
one's error — which is what `net.Dialer` answers to the same tie. The guard was
real and the timing was the assertion, so the test now drives a budget that is
already spent, before the first address and between two of them, and the mutant
dies by name either way. Four mutants survived a pass and all four were real. The first showed that an all-refused answer still reported `ErrRefused`
through a generic fallback, losing the refusal that names the offending
address — the test now asserts the address. The second showed that
`netip.Addr.WithZone("")` before `AsSlice()` was a no-op, because netip keeps a
zone beside the address rather than in it; the call read like a guard and
removing it changed nothing, so it went, and the mutant was re-pointed at a
rewrite that does change behaviour. The third came with the fix above: once an
authority that cannot be split was folded into the floor, the default `Allow`
refused the port-less networks anyway, so nothing held the network check itself,
and the property that is its own — that the refusal does not depend on the
caller's floor — is what the test drives now. The fourth was written by the
re-verification rather than by this suite: dropping the colon from the test for
a host that is not an address left the package green, because every case
reaching that branch also carried a percent sign or an empty host. A bracketed
`[foo:bar]` reaches it by its colon alone, and now does.

## One host comparison, canonicalized (plan 43, #609) — archived 2026-09-06, delivered in one PR (#613)

Three packages each carried a hand-rolled ASCII case fold to decide whether two
hostnames named one host — `internal/egress`, `internal/vaultresolve` and
`internal/mcp`. Case folding cannot answer that question in either direction: it
separates `Ä.example` from `ä.example`, which IDNA calls one name, while folding
by Unicode instead merges the two Greek sigmas, which `idna.Lookup` punycodes to
`xn--4xa` and `xn--3xa` — two registrable names that can belong to two people.
#611 closed the second direction and paid for it with the first. `CanonicalHost`
closes both by comparing IDNA A-labels. The sweep behind it is narrower than
"injective" and is stated that way: all 1,112,064 code points through
`idna.Lookup.ToASCII("a"+cp+"z.example")` produced 140,873 distinct A-labels,
none of which moved or collided when fed back — one code point per label, fed
back once, which answers whether two code points can be brought together and not
whether two arbitrary names can.

Three facts about `golang.org/x/net/idna` shaped the code, each measured rather
than assumed. `ToASCII` returns a **different real hostname** beside its error —
`xn--pypi-.org` yields `("pypi.org", err)` — so the returned string is discarded
whenever the error is non-nil, on the entry side and the lookup side alike.
`ToASCII` **rewrites some all-ASCII input with no error at all** —
`xn--.example` yields `(".example", nil)` — which is why the ASCII fast path is
load-bearing: the gate dials this function's answer, so without the branch a
CONNECT to `xn--.example` would leave for `.example`, a name the sandbox never
wrote. And UTS46 both **creates** label boundaries (U+3002, U+FF0E, U+FF61 map
onto `.`) and **deletes** code points outright (SOFT HYPHEN, ZWSP, variation
selectors), so no byte length proves an input cannot name a resolvable host:
10,000 soft hyphens before `example.com` canonicalize to `example.com`. The
1024-byte cap is documented as a cost bound rather than a proof, and its floor is
measured too — a 255-byte cap refused three 45-rune `ä` labels, an ordinary name
whose A-label is 167 bytes.

Four decisions were the repository owner's: compare A-labels rather than fold
harder; validate an environment's `networking.allowed_hosts` at create and update
rather than at read; leave stored rows unmigrated and unvalidated, checking only
what a patch newly supplies so the ordinary read-modify-write is not a 400; and
accept a U-label entry while storing its A-label on both lists, so an operator
reads back punycode they did not type. The gate dials the canonical name rather
than the authority the sandbox wrote, since admission and connection could
otherwise name two different hosts.

Two things landed that the plan had not scoped. Collapsing `NormalizeHost` into
`CanonicalLookup` reordered the de-rooting to run *after* canonicalization — the
old order could not see a trailing U+3002 and left an empty label the matcher
then refused — and, because the lookup form delegates to `CanonicalHost`, an IPv6
zone identifier stopped being folded at admission as well as at the dial, closing
a gap the plan had listed as out of scope.

Review-hardening record. Four rounds against three independent reviewers, and
every finding was reproduced by measurement before it was acted on or refuted.
The behavioural defects the last two rounds found are the ones worth recording,
because each was invisible to the tests as written. A CONNECT authority made only
of ignorable code points canonicalizes to the empty string, and
`net.JoinHostPort("", "443")` is `":443"` — the unspecified address, a
destination no policy admitted; the substitution now declines an empty canonical
name. A host over the cost cap was compared as raw bytes, and raw bytes carry a
label that is empty only after UTS46 deletes what fills it: 507 soft hyphens
before `.example.com` walked a wildcard boundary that the same host, short enough
to convert, is refused at; `Match` refuses above the cap now. Moving the trim
inside the lookup form put it *below* the `*.` cut, so `*. example.com` became a
live wildcard over `example.com`; the trim belongs to the whole entry, and a
de-rooting helper without it serves the halves. The de-rooting itself reached
into a zone identifier, contradicting the invariant beside it. And the entry
side measured its cap on the whole entry while the matcher converts the
remainder, so a 1025-byte wildcard was refused at write time and honoured from a
stored row.

Two claims of the implementer's own were falsified and retired rather than
patched: that the ASCII fast path is output-equivalent, and that a mutant
canonicalizing before the wildcard cut changes no output — de-rooting does not
survive repetition, so it turns the entry `example.com..` into the live key
`example.com`. A third, that a byte cap can prove an input cannot name a
resolvable host, was falsified twice independently. Two reviewer findings were
refuted by measurement and are recorded as refuted: a `host:port` entry does
match exactly one request host, but no request can carry it (`http.ReadRequest`
refuses the bracketed authority), and applying the cost cap to ASCII entries
would add a rejection this API never had without bounding anything to a
DNS-legal length.

Verification: `make verify` green, total statement coverage above the 90% gate.
Thirty-three mutants across two suites, each applied and reverted in a scratch
copy, thirty-one killed by named rows. Two survive deliberately and are argued in
the plan — `NewHostSet`'s empty-label guard removes only keys `Match` would
refuse anyway, and the control plane's `endpointKey` is a genuine no-op because
`ValidateHostEntry` runs two lines above it.

---

## Environment packages installed into the sandbox (plan 40, #353, #576) — archived 2026-09-05, delivered in one PR (#600)

`config.packages` had been accepted, validated, stored and echoed since the environment
routes shipped, and read by nothing: a client following the reference docs got a 200
environment and an agent whose first `import pandas` raised, which is how two of
Anthropic's own cwc-workshops failed here. The install is now an executor
materialization pass — one `Sandbox.Exec` per non-empty manager, in the reference's
alphabetical order, before the skills and inside the session advisory lock
`provisionSandbox` already holds, so a reclaiming executor waits on a lapsed holder's
pass instead of racing its `apt-get` for the dpkg lock. Four decisions shaped what a
client sees. A `/tmp/.map-packages` sentinel records what each manager settled, which
makes a later provision a no-op and a changed list a fresh attempt, and caps an
unchanged failing list at three attempts per sandbox; it sits outside the checkpoint
roots on purpose, so a restored sandbox — a fresh container — installs again. Failure
is surfaced, never fatal: a `session.error` of the platform's own
`environment_package_install_error`, with six reasons and a `retry_status` that flips to
`exhausted` at the cap, carrying the manager's own output tail sanitized,
URL-redacted (every URL cut to `scheme://host`, so a credential in the userinfo or the
query is dropped) and bounded at 8 KiB — the one `session.error` here whose text is
sandbox-controlled, which is what those three bounds are for. One cheap probe refuses a
non-root or read-only sandbox up front rather than paying six timeouts of `Permission
denied`. And #576's create-time 400 landed with it, refusing `packages` under `limited`
networking without `allow_package_managers` on the merged config, so the shape cannot
arrive in two halves.

Verification: eighteen executor unit tests
(`internal/executor/packages_test.go`) pin the order and every command byte for byte,
the quoting of an entry containing a quote and a `; rm -rf /`, the per-manager skip and
the reinstall on a changed list, the attempt cap and the `exhausted` re-emission, every
reason, the dedupe (including a second failing list not swallowed by the first's
history), the sanitize and the URL-redaction of userinfo and query credentials alike,
the backend-fault arm, the empty config,
the grading harvest installing nothing, and the sentinel path lying under none of the
checkpoint roots. Beside them a real-container test drives the whole seam end to end
against a `debian:stable-slim` sandbox with a stubbed `apt-get`, recording the argv the
pass hands it and the sentinel it leaves, with no public-internet dependency the default
`make test` must not gain. The acceptance the issue asked for is the
`RUN_LIVE_PACKAGE_TESTS` consent tier (README's table): a run installs a real `jq`
from the Debian mirror and then answers `jq --version` through a `bash` tool call.

Compose acceptance (run 2026-09-05, twice): the executor rebuilt from the branch and
recreated alone on the user's running stack (`EXECUTOR_IMAGE=cwc-sandbox-pptx`, Docker
backend, the platform's default hardening), an environment with `apt: [jq]` and `pip:
[cowsay==6.1]`, a `claude-haiku-4-5` bash agent asked to run `jq --version` and `import
cowsay`. **The first run failed apt and found a defect the Go rows had hidden**: pip
installed `cowsay` (`/usr/local/lib/python3.12/site-packages/cowsay`, the sentinel
recording `installed: true`), while apt recorded one deduped `session.error` — `setgroups
65534 failed`, `seteuid 42 failed`, `Method http has died unexpectedly` — because apt drops
its acquire methods to `_apt`, which takes the `CAP_SETUID`/`CAP_SETGID` that
`sandbox.DefaultCapDrop` removes on every deployment that sets no `SANDBOX_CAP_DROP`, and
the live row had run under a zero `Hardening`. Both `apt-get` invocations now carry
`-o APT::Sandbox::User=root`, and both real-container rows provision under the default
capability drop; mutating the option back to `_apt` fails the live row with the stack's
exact error, restoring it passes (14.9 s). **The second run passed**: both tool results
`is_error: false`, `jq-1.7` and `cowsay-import-ok`, no `session.error`, the session idle
in 15 s with a sentinel of `apt` and `pip` each `installed: true, attempts: 1`. The
sessions, environments and agents were deleted or archived afterwards and the reaper
removed both sandboxes.

Review hardening: the verifier caught the branch's own gate red — the apt fix added
`-o APT::Sandbox::User=root` but left one quoting test asserting the old `apt-get install`
prefix — and that main had moved under the branch (#597 merged nine minutes after the last
commit, closing #591 and turning four #591 doc claims and the registry pointer stale). The
branch was rebased onto #597 and those claims reconciled: the gate now honors
`allow_package_managers` for Python, so `pip` reaches PyPI under `limited` today and the
other five ecosystems wait on #594, and #576's own registry pointer moved to the egress
entry's `landed for` tail so `make registry-check` stays green. The Codex and Claude
reviews converged on three real defects, all fixed: the `session.error` message redacted
only URL userinfo up to the first `@`, missing a password containing `@` and a query-string
credential — now every URL is cut to `scheme://host` by the MCP path's own `redactURL`; the
error dedupe keyed on `(manager, reason, retry_status.type)` alone, so a second failing list
was swallowed by the first's history — a non-secret list digest now keys it, and the same
digest replaced the plaintext entry list in the agent-readable `/tmp/.map-packages`
sentinel, so a credential in a package URL is no longer catable from inside the sandbox; and
`EXECUTOR_PACKAGE_INSTALL_TIMEOUT`, read by the binary, was wired through neither compose nor
the chart, unlike its two sibling budgets. Refuted with evidence: a claimed NUL-entry 500
(the request-wide `rejectNULBody` guard already 400s it, now pinned by a test); a
forged-negative-attempts bypass of the retry cap (equivalent to deleting the untrusted
sentinel, which is already allowed); and the non-root/read-only probe re-running per tool
call (a deliberately-tested tradeoff on a rare misconfiguration). One residual is
tracked as #598: the session advisory lock does not serialize an install against a crashed
or cancelled holder whose in-sandbox command outlives the lock — a property every
materialization pass shares, bounded here by `dpkg --configure -a` and the three-attempt
cap.

A second review pass over the hardened commit confirmed those fixes and found more. Four
were fixed: the message redaction reached only `http(s)` URLs, so a non-http VCS entry's
userinfo (`git+ssh://token@…`) survived — now `anySchemeUserinfoRe` drops any scheme's
userinfo beside `redactURL`; a valid but very large list would overflow Linux's ~128 KiB
single-`execve`-argument ceiling and fault the install at exec startup rather than fail it,
reclaim-looping the item — the API now caps a manager's list at 16 KiB; the sandbox probe
`Exec` carried no timeout, so a wedged shell could hang provisioning on the outer lease
alone — it now shares the install budget; and a settled session's per-turn skip pass was
recording the install-duration histogram, polluting it with near-zero samples — the
histogram is now recorded only when an install ran. The deeper credential-containment
residuals share one root and one home, #599: the install command carries any package-URL
credential in the process argv (readable from the sandbox `/proc`, and on Kubernetes
persisted in the `pods/exec` audit log), and `packages_digest` must hash the whole entry —
credential included, so a fixed credential re-triggers an install — which makes it an
unsalted oracle for a weak credential to an environment-key holder. #599 removes inline
credentials at the source (out-of-band injection), which closes both and lets the digest be
computed over a credential-free form; the argv exposure is a property the `Exec` seam shares
with every tool call, and is documented in docs/self-hosted-security.md meanwhile.

A third pass over that commit fixed three more, each mutation-proved. The non-http
userinfo redactor stopped at the first `@`, so a password containing `@` in a VCS URL
leaked its tail — the class is now greedy to the first authority terminator (`/`, `?` or
`#`), dropping the userinfo whole while leaving an `@` in a pathless query alone. The
16 KiB per-manager cap the second pass added bounds entry bytes, not the assembled
command: `go` emits one invocation per entry, so a small-byte list can still assemble a
command past the single-`execve`-argument ceiling, as can a row stored before the cap
existed and only now activated — the executor bounds the assembled command itself
(`maxInstallCommandBytes`), recording a terminal `invalid` error rather than faulting into
a reclaim loop. A third redaction residual joins #599's class: the trailing punctuation
`redactURL` reattaches to keep a sentence readable leaks a credential's trailing-punctuation
suffix — its whole value only if the credential is nothing but those characters.

Deferred: the reference's cross-session install cache — a per-environment image keyed on
the packages hash, which Kubernetes has no build primitive for and which would join the
sandbox adoption comparison — is #595, so packages install per sandbox here. Left open
beside it: #594, the gate's package-registry allow-set for the five non-Python ecosystems
(#591 landed the Python hosts, `pypi.org` and `files.pythonhosted.org`, in #597 just after
this branch was cut), until which a `limited` session's `apt`/`npm`/`cargo`/`gem`/`go`
install reaches a registry only through `allowed_hosts` while `pip` reaches PyPI through
the flag; and five of the six registry entries this plan added are inferences naming #78
for the recording that would settle them.

---

## Skills GA wire shape — the `ant` CLI, and the SDK clients #566 named (plan 39, #566, run 2026-09-04) — ✅ passed

Verified against two docker-compose stacks built from `feat/skills-ga-shape` @ 98de5c4 — the
reviewed commit, on which the review fix set then landed and the gate re-ran. Each stack came
up beside the developer stack on its own project name and port and was torn down after
(`applying migration version=0033_skills_display_name.sql` in both logs).

**The REST surface, driven by the real `ant` CLI v1.30.0 and curl** — fourteen checks, all
passed. The skill object is exactly the seven GA keys (`type`, `id`, `display_name`,
`source`, `latest_version_id`, `created_at`, `updated_at`) and the version object exactly
six, with `directory` and `version` gone; `display_title` appears in none of the 22 captured
bodies and the numeric `latest_version` in none either. `source` is an object. The bare and
`?beta=true` responses are byte-identical for the list, a skill and a version (276 / 248 /
208 bytes), which is what makes ignoring the parameter the right reading rather than a gap.

**The headline fix, on the wire.** `GET …/versions/skver_9nyg80hceft8m8vsq358wks4` returned
`"description":"acceptance skill alpha"` — the *older*, pinned version — while
`…/versions/latest` returned the newer id. Before this change all three execution halves
classified any non-digit pin as `latest`, so a GA client pinning by id was served the newest
version instead: a wrong answer rather than a refusal, and invisible from outside the sandbox.

Behaviour beside it: deleting a skill's only version is refused `400` with the reference's own
sentence and destroys nothing (the version still `GET`s `200` afterwards); `DELETE
/v1/skills/{id}` cascades, after which the skill, both version ids and `/content` all `404`;
the download carries `Content-Disposition: attachment; filename*=utf-8''acc-alpha.zip` in the
recorded form, plus this platform's additive `X-Skill-Archive-Sha256`, which matched a
`shasum -a 256` of the downloaded bytes; both skills lists answer `limit=1001` with the
identical `limit must be between 1 and 1000` (and `limit=1000` with `200`); two skills sharing
one `display_name` both succeed, the uniqueness 0033 drops.

**The SDK clients, which is what #566 actually reported broken.** Anthropic's own
`agent-decomposition` workshop ran against the stack on Python `anthropic==1.3.0` — a current
release resolved from the example's own `anthropic>=0.45.0`, with no `0.97.0` pin anywhere —
and `uv run deploy starter` uploaded five skills and created the agent and environment.
`BetaSkill` parsed with `display_name` and `latest_version_id` populated.

The load-bearing evidence is the *second* run of the same command. `upload_skills` decides
whether a skill already exists by reading `display_name` off `skills.list()`, and that lookup
sits inside a bare `except Exception: pass` — so a broken read fails silently by creating
duplicates. It matched all five instead, took the `versions.create` branch, and advanced
`latest_version_id` from `skver_kemmxn19a8nyc66yjx2035xg` to `skver_qvvqwbsdm8d28ngqkr53z0rk`.

On the JavaScript side, `research-desk`'s raw-fetch `uploadSkill` returned `200` and parsed as
`{id, latest_version_id}` with a real `skver_` id rather than the `"latest"` fallback a missing
field produces; and `@anthropic-ai/sdk@0.123.0`, whose `BetaSkill` declares both fields
**required**, round-tripped `create` and `list` cleanly and attached a skill to an agent as
`{"skill_id":…,"type":"custom","version":"latest"}`. `ANTHROPIC_BASE_URL` reaches a
self-hosted stack: `anthropic/_client.py:210-218` reads it before computing
`base_url_is_explicit`, so it also suppresses the profile override.

Three workshop examples were migrated to the GA field names in scratch copies to run this
(`agent-battle`, `agent-decomposition`, `research-desk` in both its source and `solutions/`
tree). Those live in a separate repository and are not part of this change; the migration is
recorded here as acceptance evidence, not delivered by it.

Not covered, and named rather than implied: no agent *session* ran, because none of the three
examples reaches one without a real model credential — this run exercises the control plane,
which is the whole of what plan 39 changes. `research-desk` additionally needs a browser and
live SEC/PyPI reachability from inside the sandbox.

**Verification and review.** The verifier subagent (pinned model) returned PASS with findings
and no blockers on 98de5c4: it re-ran `make verify` itself (57 packages, zero `FAIL`, the
coverage gate held), stood up its own stack from that commit for 35 further probes — including
a row hand-renamed to `skillver_` in Postgres, to prove the legacy spelling still resolves and
renders unchanged — checked all six wire shapes field-by-field against anthropic-sdk-go
v1.70.1, and mutation-tested the three resolvers by reverting each to the pre-change rule
(brain: "an id pin was served the newest version"; executor: `"skver_res100" resolved to
"300", want "100"`; worker: `retrieve addressed [latest], want [skver_stub02]`).

Dual review — Codex `gpt-5.6-sol` (407k tokens, ~20 minutes) and the Claude reviewer — returned
nineteen findings between them. Nine were fixed before merge; one was refuted with evidence
(`internal/store/store.go:76` runs migrations before the process serves, so the un-dropped
index that finding's scenario needed is unreachable); the rest are recorded as out of scope.
The two that mattered most were found by different reviewers: a version name-consistency
rejection the recording documents and the code had never implemented, and a `display_name`
cap counted in bytes behind a recorded message promising characters.

A tenth fix was specified and then **disproved by the agent applying it**, which is the record
worth keeping. The malformed-id guard added to the brain and executor was specified for the
BYOC worker too, on the reasoning that a rejected pin would fall to a miss. The worker's
`default` arm is not a miss — it returns the retrieve's echo — so the guard would have
reintroduced exactly the substitution this plan exists to kill, proven by running it:
`download addressed [skver_stub03], want the pinned [skillver_stub01]`. The asymmetry is
principled: brain and executor read this platform's own database, where every id is Crockford
by construction, while the worker carries a token to a server that owns its own id shapes.

---

## Idle outputs harvest acceptance (plan 38, #263, run 2026-09-04) — ✅ passed

Verified against a docker-compose stack built from `feat/idle-outputs-harvest` @ cbc652b (the review-hardened revision — idle harvests attach to a live sandbox rather than provisioning one; the shipped tip adds three edge-case correctness fixes — transient-attach propagation, a corrupt-agent-state skip, and a grading-takeover requeue — that do not touch this harvested happy path), driving Anthropic's own `eval-driven-agent-development` workshop (`src/create-slides.ts`, `@anthropic-ai/sdk` 0.93.0, `ANTHROPIC_BASE_URL=http://localhost:8080`, the workshop agent on `claude-sonnet-4-6`), **without** the `HARVEST_VIA_OUTCOME` workaround.

`create-slides food` on a plain session (`sesn_jet01k8b2fnzn7k4tztf0mx4`): the agent wrote its deck under `/mnt/session/outputs/`, the session folded to `idle` with stop_reason `end_turn`, and **no `span.outcome_evaluation_*` or `user.define_outcome` event appeared**. `GET /v1/files?scope_id=<session>&limit=100` then listed `output.pptx` (37,253 bytes, `scope: {type: "session"}`, `downloadable: true`) — the harvest attached to the session's still-live sandbox, walked `/mnt/session/outputs/`, and published, with no outcome cycle. The same workshop against `main` returned `{"data":[]}` through its 10-retry backoff (issue #263's 2026-09-03 comment). An earlier run of the same case against the pre-revision base 0f0239c listed both `output.pptx` and `build_pptx.py`.

The existing outcome path is unchanged: the harness suites `TestOutcomeCloudSettlementChainsHarvest` (grading still chains a harvest, asserting `chain_grading=true`), `TestHarvestDiscardsWhenCycleSettled` (an interrupt mid-grading-harvest still discards) and `TestOutcomeInterruptDuringGrading` stay green.

Verifier subagent (pinned model) on cbc652b: PASS, `make verify` green at 90.12% total statement coverage, the three new guards (no-provision idle harvest, corrupt-state drain, delegation-bound harvest) mutation-checked. Dual review (Codex `gpt-5.6-sol`; Claude review as an Opus 5 Workflow agent): the revision answered five findings from the review of the base commit; the remaining notes were addressed before merge (see the PR). The two API-side idle folds (`user.interrupt`, last-running-thread archive) are out of scope and tracked by #586.

---

## Scheduled deployments (plan 37, #51) — archived 2026-09-01, all six slices delivered (#517, #519, #522, #524, #529, #531, #532, #535, #536)

A **deployment** binds an agent to an environment, credentials, resources and initial
events; `POST /run` fires it by hand, an optional 5-field POSIX cron schedule
(`internal/cron`, POSIX union semantics, DST literal wall-clock matching) fires it on the
clock, and every settled attempt is one persistent `drun_` run row. The plan's slices
landed as: the cron engine and migration `0031` (#517), the seven `/v1/deployments`
routes with the agent-archive refusal and the environment-delete message (#519, #522,
#524, slice 1), the `createSessionInTx` extraction (#529, slice 2), `POST /run` +
`sessions.deployment_id` + the durable `succeeded_at` (#531, slice 3 — migration `0032`,
#520's read-path half), the scheduler — 30s tick on every replica, DB clock, the
partial-unique-index occurrence claim, savepoint settlement, auto-pause on the fourteen
pausing types, one-hour bounded catch-up, three instruments and two spans (#532,
slice 4) — and the two run lists with #520's render half (#535, slice 5). This close-out
(#536) is slice 6. What the plan deliberately excluded is named in it and filed: webhooks
(#261), budgets (#432), jitter, an overlap brake, and the reference's 1,000-deployment
cap — the wire consequences all registered in DIVERGENCES.md (thirty-three plan-37
entries), with #78 tracking the recordings that would settle the inferences and #523 the
deferred agent-archive index.

---

## Memory stores (plan 36, #52) — archived 2026-08-26, all eight slices delivered (#482, #484, #485, #487, #489, #491, #494, #496)

Workspace-scoped collections of text documents, attached to a session through `resources[]`,
mounted at `/mnt/memory/<slug>`, read and written with the ordinary file tools, every write an
attributed immutable version, in sync across the sessions that share them — on both `cloud` and
`self_hosted`. The plan's nineteen design decisions and seven scope decisions landed across
eight PRs: the SDK bump to v1.66.0 (#482, slice 0), the `/v1/memory_stores` surface (#484,
slice 1), memories and versions (#485, slice 2), attachment and the `memory_store_id` filter
(#487, slice 3), cloud materialization + the three-phase run-end sync + the brain block (#489,
slice 4), the per-item sessions token (#491, slice 5), the BYOC worker's half (#494, slice 6),
and this close-out (slice 7). What the plan reserved but deliberately left out of scope, each
with its pointer: no `/v1/dreams` consolidation surface (scope decision 3), no 30-day version
pruning (scope decision 5), and a run-boundary sync cadence rather than the reference's
inside-the-loop 15 s (decision 11) — all in DIVERGENCES.md.

## BYOC memory — the `self_hosted` acceptance (plan 36 slice 6, #494)

The plan's `self_hosted` end-to-end acceptance is the real `ant beta:worker poll` (v1.26.1, SDK
v1.66.0) serving a session with a store against this server. The harness was built — `ant`
v1.26.1 from the pinned checkout and the four slice-6 server binaries compile clean in WSL, and
the model tier from `.env` is the one slice 4 used — but the full manual `self_hosted` live-model
stack (a throwaway Postgres and MinIO, `controlplane` on the local secrets cipher, `brain`
against the live model, an environment-key mint, an agent, a session, and the reference worker's
in-process runner) was judged disproportionate to the incremental evidence it would add over
what already covers the path, and the live transcript is left as a follow-up the built harness is
ready for. What substantiates the `self_hosted` path, all merged:

- `internal/worker/TestMemoryStoreServedThroughTheLeaseLoop` drives the exact wire path the real
  worker would: a real in-process control-plane API over HTTP against a real Postgres, the poll
  minting the `wtk_` token into the item's `secret`, the worker decoding it, landing the store in
  the sandbox with its marker and baseline, running the tool, and the run's end pushing what the
  agent wrote as a `session_actor` version (a create for the new path there; the head-sha
  precondition guards the update and delete routes the sibling wire tests exercise). The only
  things it does not use are the `ant` binary itself and a live model in a real container.
- The `cloud` real-model acceptance below (slice 4) exercises exactly those missing parts — the
  real `ant` CLI and a real model reading and writing a store mounted in a Docker sandbox —
  against the same `internal/memsync` machinery the worker shares.
- The verifier passed slice 6 twice, field-by-field against the reference worker's
  `lib/environments/memories.go` at v1.66.0, once with a scratch-copy mutation test that proved
  the shutdown flush's detached context by reverting it and watching the test fail.

Together these cover the acceptance's substance; the `ant beta:worker poll` transcript is the one
artifact the deferred live run would add, tracked as #495 with the harness ready for it.

### Follow-up acceptance — 2026-10-18 (#495) — passed

The deferred live run is in [managed-agents-wire-recordings, `2026-10-18-platform-495`](https://github.com/OpenSDLC-Dev/managed-agents-wire-recordings/tree/main/2026-10-18-platform-495)
(recordings [PR #31](https://github.com/OpenSDLC-Dev/managed-agents-wire-recordings/pull/31)).
The capture harness ran this platform at `f3d54b0` in an isolated Compose stack with fresh
Postgres, MinIO and OpenBao volumes. A real `ant beta:worker poll` v1.26.1 (SDK v1.66.0)
served a `self_hosted` session. The brain was configured for the live MiniMax-M3
Anthropic-protocol route.

- The poll's work item named the Session and carried a base64url JSON `secret` with a `wtk_`
  `sessions_token`. The capture retains its type and length, but redacts the token bytes.
- The worker downloaded two memories to `/mnt/memory/rec30-notes`. A live filesystem snapshot
  captured the `.anthropic-memory-store` marker and both baseline files. The Session history
  records model `read` and `write` calls; the worker posted both successful tool results.
- At run end, the worker updated `/log/today.md` with the previous head's SHA-256 as its
  precondition. The update returned 200. The version list shows the new content and hash as a
  `modified` version created by `session_actor` for that Session.

The offline verifier cross-checks the poll, mount, tool results, hashes, version and cleanup.
The temporary environment key was revoked, the created resources were archived, and the
isolated Compose containers and volumes were removed. The pre-existing shared stack remained
running. The events SSE body and upstream model HTTP traffic were not captured; the recorded
Session event list supplies the completed tool and model-request history.

## BYOC memory (plan 36 slice 6, #494) — review-hardening record

Two rounds past the verifier's first PASS, both judged against the reference worker
(anthropic-sdk-go v1.66.0 `lib/environments/memories.go`):

- **The Codex reviewer found two real defects.** *P1:* a control-plane stop cancels the run's
  context before the run-end sync and force-stops the item with no later run, so the agent's
  memory writes were permanently lost — and the BYOC worker has no reaper to catch them, unlike
  the cloud half. The reference always runs a bounded, `context.Background()`-based push-only
  `FlushWrites` on a non-clean end; the worker gained the twin (`flush`/`flushStore`, deferred so
  it runs on every exit, on a `context.WithoutCancel` context bounded to 30 s, inside the token's
  post-stop validity window). *P2:* the progress-driven heartbeat could trip `StallTimeout`
  during a large per-store sync that was still advancing; progress is now reported while the
  heads page and after each settlement action.
- **The verifier's second pass raised three non-blocking notes, all addressed.** The flush now
  continues past a per-file transport error rather than abandoning the store's remaining uploads
  (the reference's per-file-log-and-continue, the bounded context the only hard stop); the
  push-only test now deletes a store memory locally so its assertion pins push-only rather than
  leaning on a full sync never deleting a present, unchanged file; a materialize-progress
  assertion was added. A cosmetic log-ordering note — a spurious per-file warn when the bound,
  not the file, cut the pass off — was recorded and waived.
- **CodeRabbit found a docs gap:** ARCHITECTURE.md described the worker's memory sync as only the
  two run boundaries, so a reader would conclude a stopped run loses writes; the flush is now
  named there as the third sync path, and the two faulted-run mentions qualified to exclude it.

The flush is a fidelity gain, not a divergence — it makes the worker match the reference — so
DIVERGENCES.md gained nothing for it. The worker's two 400 carve-outs that *do* diverge (an
archive turns the rest of the sync pull-only; the occupancy cap is refused-but-not-remembered)
were registered when slice 6 landed.

## The sessions token — review-hardening record (plan 36 slice 5, #491, 2026-08-25)

No CLI acceptance of its own: the lane is reachable only through the test seam until slice 6
lifts the `self_hosted` attachment refusal, and the v1.66.0 reference worker's `HandleItem`
runs against the in-process server in `internal/api/worktokensdk_test.go` instead. The
verifier at 0ad97c5 (build, vet, fmt, 724 targeted runs green, three of four mutants red, the
matrix driven with curl against a built `controlplane`) read PASS with notes.

**Review round** (every finding verified against the source before acting):
- *The Claude reviewer (Opus 5) and the verifier* — the lane admitted the store's own read and
  its versions' list/get, and the comment and the registry attributed them to the worker,
  which calls neither (`git grep "Beta.MemoryStores"` at v1.66.0: five sites, all
  `.Memories.`). Narrowed to those five; a store's history and its actors stay the
  management key's to read.
- *Claude reviewer* — a session-wide interrupt (`CancelSession`: `stopped`, lease null) killed
  the token before the reference worker's post-stop flush (`Cleanup` → `FlushWrites`, 30 s on a
  context of its own), losing every edit since the last 15 s sync — and unlike `cloud`, whose
  held sandbox is synced at the next run's start, a BYOC workdir is removed at the item's end.
  Fixed as a join condition, not a column: a stopping or stopped item's token lives a minute
  past the stop's request. The Codex reviewer's reading of the same conditions — `stopping`
  keeping the whole matrix — is by design (the wind-down rides the token), now said so and
  pinned.
- *Claude reviewer* — registry and ARCHITECTURE defects, all reworded: "narrower than the key
  that polled it" (false on the memories), the SDK quote missing its "may be", the reversal
  record the rewrite dropped, and a tracker sentence claiming recording item 10 covers the
  environment key's status on a memory route, which the plan classes as the unrecordable
  kind. Also: the attachment probe's `ErrNoRows` on a session deleted since `Authenticate`
  (coalesced to the 404), `Cache-Control: no-store` on the poll as on the two console
  issuance routes, and the refusal loop widened (redact, versions, escaped paths).
- *Codex reviewer (gpt-5.6-sol, xhigh)* — two findings evaluated and rejected: an events
  stream open when the token dies runs to its end (true of every credential here — a stream
  authenticates at its open — and the holder polled with an environment key that reads every
  session's events in the environment anyway); a request authenticated at its open completes,
  its lock waits included — the policy for every credential here, so the docs say the token
  ends for every request after, not "at once".
- *Verifier* — the SDK test spent its whole 30 s deadline because no turn ends without a
  brain; an idle end_turn planted once the stream is up ends it through the runner's
  `MaxIdle` within seconds.
- *Claude reviewer, second pass* — the grace introduced one edge: the settlement of an
  abandoned wind-down (`FinalizeAbandoned`, a `stopping` item whose lease lapsed) stamps
  `stopped_at`, and the presumed-dead worker's token could run on into the minute in which
  the session is re-armed for another. First closed by a revoke in the settlement; then,
  when the Codex reviewer's third pass showed that settlement fires on a healthy flush too
  (the frozen lease lapses 15–30 s after a graceful stop, the flush runs to 45 s), by the
  queue itself: a wind-down is abandoned only once its lease lapsed *and* `queue.WindDown`
  has passed since the request — the one constant the token's window reads too — so no
  delete is needed. The heartbeat renewal that carries a token through a long run is
  pinned. The Codex rejections were judged sound on the code; `read_only` at the hands
  accepted as design.
- *Codex reviewer, second pass* — a grace counted from `stopped_at` left a graceful wind-down
  on its frozen lease (the worker learns of the stop half a TTL later — 15 s for a 30 s
  flush) and let a late settlement restart the clock; it is counted from
  `stop_requested_at` now, for a stopping or stopped item alike, 45 s of the 60 spoken for.
  Also: a `memories/` trailing slash the lane admitted to the mux's 404 is refused; the
  SDK test plants its idle event until the worker returns (its third pass: a failed plant
  ends the run at once and is reported first, and the wall-clock assertion it called
  flaky under load is gone — the run context's 30 s deadline is a deadline, not a
  wall-clock bound: the worker's deferred force-stop still gets a context of its own);
  the registry's reading (1) no longer overreads the SDK's "may be".
- *Codex reviewer, fourth pass; the verifier's final run* — the settlement race closed, the
  window's length pinned at 45 s alive and 61 s dead on both sides (a 30 s mutant had
  survived), `FinalizeAbandoned`'s own re-check of the window pinned, decision 15's text
  annotated as landed. One design point carried into slice 6 rather than settled here:
  the enqueue dedup (`WHERE state IN ('queued', 'starting', 'active')`) lets a send
  trigger enqueue a replacement exec item while one is `stopping`, so a second worker
  can run — and, once slice 6 lands, sync memory — while the first's token still flushes.
  Pre-existing for tool runs since plan 35, and for memory bounded by the sync's sha
  preconditions; whether `stopping` should bar replacements for `WindDown` is slice 6's
  call, with the reference worker's own semantics in view.

## Memory stores end to end — real `ant` CLI, real model, a `cloud` sandbox (plan 36 slice 4, run 2026-08-25) — ✅ passed

The plan's "End-to-end acceptance" names the cloud half slice 4 records: a store with a
passphrase at `/facts/secret.md`, a session attached `read_write` with `instructions`, a
`user.message` asking for the passphrase and for today's date at `/log/today.md`, the store and
its versions afterwards, a second session attached `read_only` whose write is refused, and the
filter listing both. Recorded with `ant` v1.26.1 against the branch's own `controlplane`,
`brain` and `executor` at b3e2f02 (#489), and re-recorded the same way at 492916a with the
same outcome (one log file written that time, `/log/today.md`, and the second session's
`write` refused with the reference's wording); the four code commits after 492916a changed
the content gate, the held-mount counter, the read phase's bound and the removal budget,
none of which this transcript exercises differently — three binaries in WSL on a
throwaway Postgres,
Docker sandboxes on `debian:stable-slim`, the model from `.env` (`MiniMax-M3` over the
Anthropic protocol). One CLI fact the first attempt taught: an agent created without
`--tool '{type: agent_toolset_20260401}'` has no tools, and this model then prints its
tool calls as prose in its own markup — the transcript kept is the second, tool-bearing run.

- `memory-stores create` → `memories create --path /facts/secret.md` → `sessions create
  --resource '{type: memory_store, …, access: read_write, instructions: "Read /facts before
  answering. Record what you learn under /log."}'` → the element renders with the seven keys.
- `sessions:events send` with the ask; the session is `idle` 25 s later. Its transcript:
  `bash ls /mnt/memory/project-notes/ && date` → `facts`; `read …/facts` → the tool's own
  "is not a regular file"; `bash ls -la` twice; `read /mnt/memory/project-notes/facts/secret.md`
  → `The secret passphrase is orchid-lantern-42.`; `write …/log/today.md` and `write
  …/log/index.md` → "wrote 89 bytes" / "wrote 131 bytes"; the final `agent.message` is exactly
  `orchid-lantern-42`.
- `memories list --view full` → three memories: `/facts/secret.md` unchanged, `/log/index.md` and
  `/log/today.md` with the bytes the agent wrote (the date it read, `Tuesday, August 25, 2026`).
  `memory-versions list --session-id <sesn>` → the two `created` versions, each
  `created_by: {type: session_actor, session_id: <sesn>}` — the run-end sync's push, attributed.
- The second session, `access: read_only`: `read …/log/today.md` returns the first session's
  content; its `write …/log/today.md` → `is_error: true`, "write: /mnt/memory/project-notes/log/today.md
  is inside read-only directory /mnt/memory/project-notes" (the re-record's wording; the
  b3e2f02 run said "read-only memory store directory"), and the store's
  `memories list` afterwards is unchanged. `sessions list --memory-store-id` → both sessions.

**Evals** (`RUN_EVALS=1`, the same model, in WSL at b3e2f02): `memory-recall` PASS (16.62 s —
the passphrase read from the mounted store) and `memory-write` PASS (4.01 s — the write the sync
then pushed, read back through the memories route by the `MemorySynced` grader); the pinned set
is nineteen.

**Gate**: `make verify` in WSL at cb899a3, the PR's last code commit — 54 packages `ok` and
one `FAIL`, `internal/mcp`'s `TestListToolsRefusesAResponseTooLargeToRead`, #380's
deterministic WSL2 failure in a package this branch does not touch (three isolated reruns
FAIL with #380's own message, and so does the same test at `origin/main` ca7c5e1 on the same
box; CI's `coverage` job passes it); `make cover-gate`: total statement coverage **90.45%**.
The new bash-backed `memsync` tests ran among the `ok` (their unreadable-directory case
skips itself under WSL's root and runs on CI's runner). The run needed
`GOFLAGS=-timeout=30m`: `internal/api` took 591 s and `internal/executor` 613 s on this
8-CPU box — the executor past `go test`'s 10-minute package default now, where CI's runners
still fit — and two earlier runs of the gate died at the default with a sub-second test
"running" (slower, not hung), each leaving the pgtest fixtures its timed-out binaries never
removed to slow the next; #490 holds the trend and the ways out. The runs at 5b436e3 and
492916a had 55 `ok`, 0 `FAIL` and 90.40% / 90.38%; the review round's commit 0269af9,
55 `ok`, 0 `FAIL` and 90.40%. The run at b3e2f02, before the round, had 54 `ok` and one `FAIL`: `internal/mcp`'s
`TestListToolsRefusesAResponseTooLargeToRead`, #380's open WSL2 flake in a package this branch
does not touch (three reruns went FAIL/FAIL/ok with #380's own message), and 90.37%. The gate,
the acceptance stack and the evals took the Docker daemon in turn, never together.

**Review round** — the Codex reviewer (gpt-5.6-sol, xhigh), the Claude reviewer (Opus 5, four
passes) and the verifier, all against cdd6540, the commit the acceptance above was recorded on;
the verifier's verdict was FAIL, on the first item. Fixed in the same PR:

- **Every sync push's head row named a version that was never written.** `pushMemory` minted a
  version id for the head row and `insertSessionVersion` minted another for the version row, so
  the wire's `memory_version_id` 404'd and a redact of the head never saw a head — the transcript
  above shows it (`/log/index.md`'s head `memver_57f7…` against its one version `memver_zwmg…`).
  Both reviewers and the verifier found it; the version row now carries the head's id, and
  `danglingHeads` pins zero.
- **A listing that failed read as deletions or as an empty tree.** The hash pipeline's status is
  `xargs`'s, so a `find` that could not enter a directory listed the rest and exited 0 (the files
  it hid then read as local deletions), and a `sha256sum` without `-z` (BusyBox's) listed nothing
  with exit 123 — the same shape as an absent directory, which a one-memory store would answer
  with a `DeleteRemote`. The command now guards absence itself (`[ -d ] || exit 0`), fails under
  `pipefail` when a stage does, and a non-zero exit skips the store — at materialization too,
  which had re-materialized over such a directory — and `memsync/shell_test.go` runs both
  commands under a real bash.
- **The wipe-guard rebuild never re-stamped the marker**, so an `rm -rf` of a mount left the
  directory pull-only for the sandbox's life with every later write withheld in silence; a
  rebuild re-stamps, as the reference's `stampAndPull` does, and the withheld pushes are counted.
- **Stores settled in mount order** — a slug of a name that can change between attachments — so
  two sessions could lock the same rows the opposite way round; store-id order now. And a store
  whose settlement failed failed the run's commit, re-running every tool for a memory the
  results never depended on; each store settles in a savepoint and a failure skips it.
- **The brain rendered any lookup error as "NOT AVAILABLE: the memory store no longer exists"**;
  a failed lookup renders the line unqualified, the repositories block's rule.
- **A store-side `/a/b → /a` change could never apply** (`rm -f` left `a/`, and the bulk writer
  refuses a directory target), and 2,000 removals of 1,024-byte paths were one `rm` past the
  shell's single-argument cap; removals prune their emptied parents, in bounded commands.
- **The cap**: a deletion in the same settlement made no room for a create, and the 2,001st
  memory's refusal was remembered by digest as though the bytes were at fault. Decision 11's
  text is amended: the store's fullness is its state, retried each run.
- The eval's bash write detector counted a `cat` of the path as a write, blaming the platform for
  a model miss; the read-only refusal wording is the reference's `is inside read-only directory`
  again (decision 12 promised it verbatim; the transcript above notes the earlier wording); the
  bulk shells' mode pattern admitted a setuid digit and their cleanup `rm -f` lacked `--`; a
  description's newline could forge a bullet in the brain's block; the executor's pool floor is 4
  (the reaper pins two connections mid-sync); a failed removal skipped the metrics.
- Docs: four citations named the CLI where the file is the SDK's `lib/environments/memories.go`;
  the marker's registry entry said "not a divergence" where the reference leaves an
  altered-marker directory unsynced and we pull into it (now a CONFIRMED entry of ours); the
  run-boundary entry misstated the reference's cadence (its worker syncs inside its tool loop,
  at most every 15 s); ARCHITECTURE and the fragment had the file tools guarding an
  altered-marker directory (they see `read_only` and archived only), "four" instruments where
  five land, and the worker using `memsync` "from slice 4"; the evals' timings here are the
  log's (16.62 s, 4.01 s) and the tool-call counts it does not hold are gone.

A second Codex pass on the fix diff and the verifier's re-run found six more, fixed in the same
PR: a local file at an ancestor or descendant of a memory the store created wedged every later
apply (the pull's batch failed on a file where a directory had to be) — the store wins, the file
is removed; the "any stderr skips the sync" rule would have skipped every sync on an image
whose locale warns on each command — `pipefail` judges the pipeline instead; a mount an agent
replaced with a symlink would have had listings and removals follow it — both commands
`cd -P` and refuse a path that resolves elsewhere; the brain's unresolved line repeated the
attachment's access as fact — it says the store's state could not be checked and may be
archived; the eval's detector judged the whole command, so a `2>/dev/null` made a `cat` a
write — it judges the segment naming the path; the wipe-guard test wiped the mount between
runs, where the next materialization repairs it before any sync — it wipes inside a run,
through the reaper's standalone sync, and goes red without the re-stamp; and a rolled-back
store's partial counts reached the sync span's attributes. The plan's slice-4 rows now say
which of them #488 holds. The PR's bot threads added two, fixed: a mount the sandbox already
held was reconciled only after the tools ran, so a store's change reached a session one run
later than decision 7 and the registry say — an existing mount is synced before the tools
too; and deletions settled in path order behind the creates that needed their room under the
cap or their path (`/a/b` gone, `/a` written) — deletions settle first. A third, that an
empty directory holding only an altered marker is re-materialized, is refuted: nothing
unvouched-for can be pushed from an empty directory, and landing the store there is the wipe
guard's own rebuild. The Claude reviewer's thread on the same push found one more, fixed: a
NUL byte in an agent-written file is valid UTF-8 that Postgres text refuses, so its push
failed the store's whole savepoint on every later run — `ValidateContent` refuses U+0000
(inert on the API lane, whose body check already does), so the file is remembered as refused
by digest and the rest of the store syncs; and the push outcome nothing returned is gone.
CodeRabbit's pass and a second Claude thread on the last commits added, fixed: the sync a
run opens with reported no progress to the lease keeper (the caller's callback now); the
removal command's budget measured the paths unquoted, where an apostrophe is four bytes
(the quoted token now); the read phase was bounded only by the listing, so a bash-planted
flood of files could be read whole into memory (at most a store's worth of changed files,
each read to the content cap, or the store is skipped); the eval's write detector counted a
failed `cp`; the brain's block said the sync ran after each tool call; the fake sandbox
spelled the marker and split removals on spaces; a shell test's table asserted one side;
the mount root was declared twice; and four doc sentences were qualified.

Refuted with evidence: a read-only mount "leaving bash modifications visible" — decision 12's
pull-only mode stops pushes and nothing claims local edits are reverted; the file-tool guard
"bypassable through symlinks" — lexical by design, `bash` being unconfined and the store
protected by the sync, which the guard's comment now says. Accepted and recorded: the sync
buffers a store's changed bytes in memory, bounded by the store's own caps and only for what
changed (a comment says so); a manifest's partial trailing record and a refusal keyed by a
non-UTF-8 path (re-read once a run) stay as they are. Owed and filed as #488: the docker
integration test under `SANDBOX_RUN_AS_USER` and the telemetry assertions the plan's
verification row named, which this slice did not deliver.

## Attachment and filter — real `ant` CLI against `resources[]` and the sessions filter (plan 36 slice 3, run 2026-08-25) — ✅ passed

The plan's slice-3 verification row asks for `ant beta:sessions create --resource '{type:
memory_store, …}'`, `beta:sessions:resources list` and `beta:sessions list --memory-store-id`,
recorded into HISTORY. Recorded with `ant` v1.26.1 (pinning anthropic-sdk-go v1.66.0) against the
branch's own `controlplane` on a throwaway Postgres at d2b25c7 (#487). Two CLI facts the transcript
needed: `--model` takes a mapping (`{id: …}`), not a bare id — the CLI's own error says "string
was used where mapping is expected" — while `--agent` accepts the id string or `{type: agent, id:
…}` (the transcript spells the latter); and a resource is one `--resource '{…}'` mapping per
element, or the `--resource.type`/`--resource.memory-store-id` inner flags for a single one.

- A create with two stores — one `read_only` with `instructions`, one bare — renders the two
  elements in request order with exactly the seven documented keys and no `id`: `access`
  `read_only`/`read_write`, `instructions` the string/`null`, `description` the store's/`""`,
  `mount_path` `/mnt/memory/user-preferences` and `/mnt/memory/notes`. `retrieve` and `resources
  list` echo them; `resources list --limit 1 --max-items -1` auto-pages across the memory element,
  neither repeating nor skipping one.
- `resources retrieve` and `resources delete` with the `memory_store_id` as the resource id → `404
  session resource … not found`.
- `memory-stores update --name "Renamed Preferences"`, then `retrieve` → the session still reads
  `User Preferences` and its mount path: the attach-time snapshot.
- A second session through the inner-flag form → 200 with the same element shape.
- `sessions list --memory-store-id` → the one session for the preferences store, both for the
  notes store, an empty page for a well-formed absent id, `400 memory_store_id must be a valid
  memory store id` for `memstore_X`.
- The refusals, each `400 invalid_request_error`: an absent store (`memory store … not found`),
  the archived one (`… is archived`), the same store twice (`… is attached more than once`),
  "Notes" beside "notes" (`… both mount at /mnt/memory/notes`), `access: append`, the
  `self_hosted` environment (`memory_store resources are not supported on self_hosted environments
  yet`), and a repository at `/mnt/memory/notes` (`mount_path … is reserved for memory stores`).
- `memory-stores delete` on the notes store, then `retrieve` → the element is kept as snapshotted,
  and `sessions list --memory-store-id` still returns both sessions.

**Review round** (every finding verified against the source before acting):

- *Claude, high* — the docs commit had swept in four Windows shell-cache binaries (~989 KB) under a
  literal `%SystemDrive%/` directory that a reviewer's sandbox left unexpanded at the repo root —
  #338's failure mode in a new spelling. The commit was rewritten without them and
  `/%SystemDrive%/` joins `.gitignore`'s root-output block.
- *Both reviewers* — the "no id, no timestamps" claim was asserted with `wantFields`, which
  tolerates extra keys, so adding an `id` to the element would have stayed green. `wantExactFields`
  now pins both elements' seven keys.
- *Codex* — the store row's `FOR SHARE` had no regression test. `TestSessionMemoryAttachLocksTheStoreRow`
  races an uncommitted archive and an uncommitted delete against the create, committing only once
  `pg_stat_activity` shows the create waiting on the row lock (the console-key test's technique);
  the mutant without the lock never waits, and the poll's timeout is how it fails.
- *Codex* — the fragment said the element is stored "as the reference renders it", crediting the
  reference with the `access` echo and the slug that are this platform's inferences; it now says
  "in the reference's response shape" and names the readings as its own. A registry sentence
  called the wrong two 400s parse-time (the duplicate and the ninth are; the collision is not).
- *Claude, nits taken* — `resourceID` was left dead by `resourceKey` and is gone; a `sesrsc_` id
  was minted for every element and discarded for memory ones, so it is minted only where used; a
  test comment described a cipher-less server the fixture never was; the brain test now seeds a
  repository beside the memory element, so a decoder tripped by the new shape fails the test
  rather than falling silent. Not taken: a repository may still mount at `/mnt`, an ancestor of
  the memory root — not new with this slice (file mounts under `/mnt/session/uploads` have the
  same shape), and slice 4, where a mount actually lands, is where to decide it.

**Gate**: `make verify` in WSL at 1081654 — the branch's last commit but for the docs-only one that
wrote this paragraph — 55 packages `ok`, nothing failed, total statement coverage **90.48%**; the
run at d2b25c7 before the review round read 90.44%. Each ran with no native suite sharing the
Docker daemon: the verifier, the reviewers and the gate took their turns in sequence.

## Memories and versions — real `ant` CLI against the memory routes (plan 36 slice 2, run 2026-08-25) — ✅ passed

The plan's slice-2 verification row asks for every `ant beta:memory-stores:memories` and
`:memory-versions` subcommand with each of its flags, recorded into HISTORY. Recorded with `ant`
v1.26.1 (pinning anthropic-sdk-go v1.66.0) against the branch's own `controlplane` on a throwaway
Postgres at 7795065 (#485), after the review round below. Two CLI facts the transcript needed:
Git Bash rewrites a `/notes/a.md` argument into a Windows path before `ant.exe` sees it
(`MSYS_NO_PATHCONV=1` stops it), and `--precondition` takes the whole object, `type` included.

- Four creates under `/notes/`, `/notes/deep/` and `/todo.md`; a fifth from a **piped YAML body**
  (`path: /piped.md`, `content: from stdin`); the creates' default projection renders `content`
  `null`; `retrieve --view full` serves it, and so does `retrieve … <memory-id>` in the **positional
  form** with no `--view` — retrieve defaults to `full`.
- `list` walks the five in byte-wise path order; `--path-prefix /notes/ --depth 1` returns
  `/notes/a.md`, `/notes/b.md` and one `memory_prefix` for `/notes/deep/`; `--limit 1 --max-items -1
  --view full` auto-pages through the path-keyed cursor, none repeated.
- Creates at `/notes` and at `/notes/a.md/x` → `409 memory_path_conflict_error`, each naming
  `/notes/a.md`'s memory; `notes/no-slash` → `400 path must start with "/"`.
- `update --content alpha2 --precondition '{type: content_sha256, content_sha256: <sha(alpha)>}'` →
  200 and a `modified` version; the same precondition again → `409 memory_precondition_failed_error`
  naming both digests; `--content alpha2` once more → 200 with no new version; `--path /notes/a2.md`
  → a `modified` rename; a flagless update → `400 update requires content or path`.
- `memory-versions list --memory-id` → `created`, `modified`, `modified`, newest first;
  `--session-id sesn_…` → an empty page (no session writes yet); `--operation modified --view full
  --limit 1` → the head with its content; `retrieve --view full` on the `created` version → `alpha`.
- `redact` on the head → `400 … is the current head … and cannot be redacted`; on the `created`
  version → 200 with `path`, `content`, `content_sha256`, `content_size_bytes` null and
  `redacted_at`/`redacted_by` set.
- `delete --expected-content-sha256 <wrong>` → the same 409; with the right digest →
  `memory_deleted`; `retrieve` → 404; the lineage now ends in a `deleted` row carrying the path.
- `memory-stores archive`, then a create → `400 … is archived`; `redact` on `/todo.md`'s head → 200,
  and `retrieve --view full` reads `content: ""`; `memory-stores delete` → the versions list 404s.

**Review round** (every finding verified against the source before acting):

- *Codex, high* — Go's JSON decoder rewrites an invalid UTF-8 byte to U+FFFD before any validator
  runs, so `{"content":"<0xff>"}` was accepted and stored altered while the registry claimed a
  400. Fixed at the one chokepoint every JSON object body passes through, `decodeObject`: a body
  that is not valid UTF-8 is a 400 before parsing, on every route that decodes a JSON object (the
  work-stop body's one bool is read outside it and stores nothing; its own `fixed` fragment);
  raw-body tests prove no memory or version row is written.
- *Both reviewers, the verifier* — the memory-versions list ignored the `view=full` cap of 20 the
  SDK documents for both resources. Fixed with the memories list's clamp; tested at 25 versions.
- *Claude* — the `service_account_id` filter was ignored, so an audit client filtering by a service
  account got the whole history. Now a filter lane like `api_key_id`'s, answering the empty page a
  platform that never writes that actor must answer; the registry entry says so.
- *Claude, the verifier* — three readings unregistered: the type-only precondition's 400, the
  2,001st memory's 400, explicit nulls on memory bodies. Three INFERRED entries under #78.
- *Codex* — three INFERRED entries cited recording items that do not exercise their claim (invalid
  UTF-8 under item 9, a slash-less `path_prefix` under 13, a repeated redaction under 6/15). Each
  parenthetical now names what the item lacks.
- *Claude, nits taken* — a lineage index on `(memory_store_id, memory_id, created_at DESC, id
  DESC)` while 0029 is still unmerged (the filter runs over a history #476 never prunes); two
  citations corrected; the ARCHITECTURE row says `internal/api` is `memsync`'s only importer until
  slice 4; a comment stops claiming the collation test pins the handler's clause (the verifier
  showed the clause cannot go red on the musl fixture — the column's collation is what the test
  pins). Not taken: selecting `content` under `view=basic` only to discard it — a cost, not a
  defect, left for a later pass.
- *CodeRabbit, five threads, all taken* — `memsync.ValidatePath` accepted invalid UTF-8 (an
  invalid byte ranges as U+FFFD, which neither the Cc/Cf rule nor NFC catches; inert on the API
  lane behind `decodeObject`, load-bearing for slice 4's sync lane, so a rule of its own now);
  `getMemory` under an unknown store answered the memory's 404 where every sibling route answers
  the store's (the test now pins the message on all eight routes); `writeError` asserted error
  types where the rest of `internal/api` uses `errors.As` (its claim that a lint gate fails was
  wrong — this repo runs none — the style point stood); a `CHECK` on `memory_versions.operation`,
  as on every enum column in the schema; `slices.Equal` for a hand-rolled helper.
- *The implementer's seven declared deviations*, judged by both reviewers and the verifier: refusing
  a non-NFC path rather than normalizing it (the plan's own rejection table); handlers before tests,
  discharged by mutation probes; a separate `apiErrorWithFields` type; a slash-less `path_prefix`
  matched literally (registered); a repeated redaction returning the unchanged row (registered); the
  type-only precondition refused (now registered); `created_by` rendering null when absent — not a
  deviation, the spec says "null when no writer is recorded".

**Gate**: `make verify` in WSL at 919ace5 — the branch's last commit but for the one that wrote
this paragraph — 55 packages `ok`, nothing failed, total statement coverage **90.43%**. The run
before it, at 7795065, lost one assertion to a timing race in a package the branch does not touch:
`internal/queue`'s `TestEnqueueNotifiesWorkChannelOnCommit` ("woken before the enqueue committed"),
green when re-run alone and filed as #486. An earlier run at 6ca82b0 timed out `internal/executor`
at Go's ten-minute limit while a reviewer's native test run shared the Docker daemon — the same
contention slice 1 recorded, and the reason the verifier and the gate now run in sequence.

## Memory stores — real `ant` CLI against `/v1/memory_stores` (plan 36 slice 1, run 2026-08-25) — ✅ passed

The plan's slice-1 verification row asks that `ant beta:memory-stores create|retrieve|update|list|
archive|delete` work against this platform. Recorded with the real `ant` CLI v1.26.1 (which pins
anthropic-sdk-go v1.66.0) against the branch's own `controlplane` on a throwaway Postgres, at
34c908e (#484), after the reviewers' round below (the later CodeRabbit refinement, 3b899d7, changed
nothing the transcript exercises). Every command below is the CLI's own spelling — the id
travels as `--memory-store-id`, `--metadata` takes a YAML mapping, `--include-archived` is a bare flag.

- `create --name "User preferences" --description "What the user likes" --metadata '{team: infra,
  tier: gold}'` → the eight-field `memory_store` object, `archived_at: null`, `updated_at ==
  created_at`; `retrieve` → the same body.
- `update --description "" --metadata '{tier: null, env: prod}'` → `description: ""`, metadata
  `{env: prod, team: infra}` (the null deleted `tier`, the omitted `team` stayed), `updated_at`
  advanced, `created_at` unchanged.
- `list --limit 1 --max-items -1` → the CLI auto-paged four stores newest-first through this
  platform's `k1|` cursor, one per page, none repeated.
- `archive` → `archived_at` set and **`updated_at` unchanged** (the spec's definition of the field;
  the first commit bumped it, the review round removed the bump); `archive` again → the same
  `archived_at`; `update --name Renamed` → `400 memory store … is archived`; `list` omits the store,
  `list --include-archived` and `retrieve` serve it.
- `delete` → `{type: memory_store_deleted, id}`; `retrieve` → `404 not_found_error`.
- A 256-character `--name` → `400 name cannot exceed 255 characters`; `list --limit 101` → `400 limit
  must be an integer between 1 and 100`.

**Review round** (the reviewers' findings, all verified against the source before acting):

- *Both reviewers, the verifier* — archive advanced `updated_at`, which the OpenAPI spec defines as
  "when the store's name, description, or metadata was last modified". The vault archive it copied
  has no such definition to honor. Fixed: archive touches only `archived_at`, and an update that
  changes none of the three fields (an empty body, a null bag, the stored values sent back) skips
  the write — asserted on create, after a real update, after archive and across no-op updates.
- *Codex* — `validateMetadataCaps` checked only the upper bound of the documented 1–64 key range, on
  every resource with a metadata bag. Fixed; pinned on create and on patch. *CodeRabbit* then made
  the fix precise: a bound on the merged map would have left any row that acquired an empty key
  before the check stuck, every patch answering 400 until the caller guessed `{"": null}`. The lower
  bound is therefore enforced on what a caller sends — a create's bag, a patch's upserts — and a
  planted legacy key is asserted patchable and deletable, with no cleanup migration needed.
- *Codex* — the paging test never forced tied timestamps, so `created_at < $t` alone would have
  passed. Now a 21-row walk with every `created_at` equal, plus the default limit of 20 and
  `limit=100`.
- *Both reviewers* — the two "404" ids contained letters outside the id alphabet, so `checkID`
  refused them before the prefix or the row lookup was consulted. Now a well-formed unknown id
  reaches `ErrNoRows`, and a NUL-byte id proves `checkID` runs (Postgres would 500 on the byte).
- *Codex, refuted* — "create must 400 on `description: null` / `metadata: null`, the spec types them
  non-nullable". The spec types what the SDK sends, and the SDK never sends null; this platform reads
  a null string or bag as the unset value on every create route (`stringField`, `parseMetadata` —
  agents, vaults and sessions alike), and a memory-store-only 400 would diverge from that rule, not
  from the reference, whose answer to an explicit null is unrecorded.
- *Verifier* — the sessions-list filter entry still called memory stores "unimplemented", README's
  reserved-seams line still listed them, and the fragment counted an amended entry as new. All three
  corrected.

**Gate**: `make verify` in WSL at a831c26 — 54 packages `ok`, 0 `FAIL`, total statement coverage
90.39%; on the reviewed code (bdf9a10, the same tree as the merge) — 54 `ok`, 0 `FAIL`, **90.43%**.
A run in between, at 34c908e, failed only on `internal/mcp`'s `TestListToolsRefusesAResponseTooLargeToRead`,
the open WSL-only flake #380, which this branch does not touch; another timed out `internal/api` and
`internal/executor` at Go's ten-minute package limit because the verifier's native run of the same
suites shared the Docker daemon — the uncontended re-run above is the one that counts.

---

## anthropic-sdk-go v1.66.0 bump — wire-schema verification record (2026-08-25, plan 36 slice 0)

The fifth bump record. Unlike v1.63.1's, whose managed-agents content was all schema this platform
does not build, this range's weight is **behavior**: v1.66.0 is the release that gives the reference
worker a memory-store engine, and plan 36 slices 5 and 6 are bound by it. A plan citing a checkout
the repo refuses to read is the doc/code lag the verifier exists to catch, so the pin moves before
the plan's first line of memory code. Three releases in the range, all three of v1.64.0/65/66 landing
inside nine hours on 2026-08-19; **82 files changed, +35,084/−16,789**; endpoint count **131 → 144**
(`.stats.yml`), the spec and config hashes both moved, and the SDK's own `go.mod`/`go.sum` are
byte-identical between the tags, so the bump drags in no new module.

**What the range contains.** The thirteen added endpoints are the **GA (non-`?beta=true`) Files and
Skills routes** v1.65.0 promoted — `POST|GET /v1/files`, `GET /v1/files/{id}[/content]`, `DELETE
/v1/files/{id}`, `POST|GET /v1/skills`, `GET|DELETE /v1/skills/{id}`, `POST|GET
/v1/skills/{id}/versions`, `GET|DELETE /v1/skills/{id}/versions/{version}`. No managed-agents route
was added or removed, and the promotion is routing-neutral here: `internal/api/server.go` already
registers both families on the bare path, and a Go mux pattern carries no query. The three changes
that matter to this repo:

- **The built-in tool config became a union** (v1.66.0). `BetaManagedAgentsAgentToolConfig`, a single
  struct discriminated by an eight-value `name` enum, is replaced by
  `BetaManagedAgentsAgentToolConfigUnion` with eight variants, one per tool, and the params side by
  `…ParamsUnion` with eight `Of…` arms. Each variant carries **`type` beside `name`**, and the
  union's `AsAny()` dispatches on `type`, not `name`. The two web variants additionally carry
  `allowed_domains`, `blocked_domains`, and `max_content_tokens` (web_fetch) / `user_location`
  (web_search), with a documented grammar: plain hostnames, at most 64 entries, an empty list
  rejected, the two lists mutually exclusive.
- **The reference worker learned memory** (v1.66.0). `lib/environments/memories.go` does not exist at
  v1.63.1 and is 1,150 lines at v1.66.0 — the download/sync engine, its marker file, its merge rules
  and its bounds. `lib/environments/worker.go` grew 526 → 811 lines across the range and now
  **decodes `work.secret`**: URL-safe base64, padded or not, of a JSON object whose `sessions_token` becomes the
  Bearer for the item's per-session calls; a session with stores and no token **fails the item**.
  `tools/agenttoolset` gained `AllowedRoots`/`ReadOnlyRoots` and turned `UnrestrictedPaths` into a
  hard error.
- **A fourth actor** (v1.64.0). `service_account_actor {service_account_id}` joins the memory-version
  `created_by`/`redacted_by` union, with a matching `service_account_id` list filter.

**The enumeration.** Every SDK file defining a shape this repo mirrors, `git diff`ed pairwise between
the tags. **Byte-identical:** `betasessionresource.go`, `betamemorystore.go`,
`betamemorystorememory.go`, `betaenvironmentwork.go`, `betasessionevent.go`, `betasessionthread.go`,
`betasessionthreadevent.go`, `betaskill.go`, `betaskillversion.go`, `betavault.go`,
`betavaultcredential.go`, `betadeployment.go`, `betadeploymentrun.go`, `betaagentversion.go`,
`betawebhook.go`, `betatunnel.go`, `betatunnelcertificate.go`, `betasessionutil.go`, `betaparse.go`,
`betamessagebatch.go`, `betamodel.go`, `aliases.go`, `field.go`, `config/**`, `mcp/**`, `option/**`,
`toolrunner/**`. There is **no `betaoutcome.go`** at either tag — outcome types live in
`betasession.go` and `betasessionevent.go`. Changed, each resolved:

- *`betaagent.go` (3,155 → 4,774 lines, +2,373/−754)* — the union split above. Verified byte-for-byte
  unchanged inside it: `BetaManagedAgentsAgentToolsetDefaultConfig`, `BetaManagedAgentsMCPToolConfig`,
  `BetaManagedAgentsCustomSkill`, and the six tool-input payload types, which only moved.
  `BetaAgentNewParams`/`BetaAgentUpdateParams` gained **no field** — their only diff is a doc example
  and the two union renames.
- *`betasession.go` (16 changed lines, **zero line movement**)* — the `…Union` renames propagated into
  the `Configs` union comments, plus one model doc example. Every `betasession.go` citation in the
  repo survives unmoved, which is why the six stale ones found below are a pre-existing defect rather
  than this bump's.
- *`betafile.go` (net zero, reordered)* — v1.65.0's GA split: `FileMetadata` → **`BetaFileMetadata`**,
  `DeletedFile` → `BetaDeletedFile`, `DeletedFileType` → `BetaDeletedFileType`, and `BetaFileScope`
  moved down. The five `BetaFileService` methods now return the `Beta*` types.
- *`betamemorystorememoryversion.go` (434 → 470)* — the fourth actor and its filter, in v1.64.0. The
  `BetaManagedAgentsMemoryVersion` shape itself is otherwise unchanged.
- *`betaenvironment.go` (+1)* — two doc-comment edits that **newly state** description semantics:
  "null when unset" on the response, and "Omit to preserve; null clears to null; an empty string is
  stored as an empty string" on update. Checked against `internal/api/environments.go` and registered
  as a divergence: this platform's column is non-null `text`, so an unset description is `""` and a
  null clears to `""`.
- *`betasessiontoolrunner.go` (+36)* and *`betatoolrunner.go` (+5)* — v1.64.0 behavior: the send
  retry-window rewrite (retries for the live lease TTL rather than three attempts, carried on the ctx
  by the new `internal/sendwindow`), `adoptContainer`, the `mid_conv_system` arm dropped, and
  `NextMessage` no longer yielding the final message twice. Nothing on the wire; the platform's own
  `internal/worker/lease.go` is the analogue worth comparing when #383's successors come up.
- *`lib/environments/poller.go` (+53)* — `AutoStop` and an idle-log throttle. Client-side only.
- *`betamessage.go` (+3,317)* and *`message.go` (+3,679)* — v1.65.0's computer and browser toolsets,
  entirely Messages-API. 95 exported types added to the former and 103 to the latter; the only
  removals in either are the `mid_conv_system` block param and its projections.
  **`BetaStopReason` is unchanged** — the same eight constants at both tags, diffed identical.
  No managed-agents surface.
- *`shared/constant/constants.go` (+50 lines, 17 constants added, 1 removed)* — `−MidConvSystem`,
  `+ServiceAccountActor` (v1.64.0), eleven browser/computer/skill constants (v1.65.0), and the five
  per-tool `name`/`type` constants `Edit`/`Glob`/`Grep`/`Read`/`Write` (v1.66.0). No
  `knownPrefixes`-relevant constant moved.
- *`internal/apierror`, `internal/requestconfig`, `packages/ssestream`* — a new `Error.WorkspaceID`
  read from an **`anthropic-workspace-id`** response header on both the unary and SSE error paths.
  A header the reference emits and this platform does not; registered.
- *`api.md` (1,295 → 1,482)* — the GA rows. Everything below the Messages type index shifts ~+186.

**Citation durability.** `docs/DIVERGENCES.md` carries **85 SDK line citations: 59 hold at v1.66.0,
25 shifted, 1 gone as cited** (the `api.md` Stop-Work range the work/stop entry already flagged as its
stale v1.58.0 citation, whose drift chain now reads 656-673 → 683 → 693 → 698 → 884). Every shift is
mechanical — insertions above the cited line — and each was re-read at its new number before the
registry was changed. Two citations were broken by **content**, not by line, and those are the
findings that mattered: the web-domains inference, whose whole premise ("configured by no wire field")
v1.66.0 falsifies, and the toolset-echo entry's "byte-identical to v1.61.0's — the inter-pin diff
touches no toolset type", which the union split ended. A third, the accepted-key-set entry, cited a
type that no longer exists. The other 57 citations in the repo: 38 hold, 5 shifted (the five in plan
36's own Ground truth, re-numbered with it), 2 changed by content (`internal/api/files.go`'s two
`betafile.go` citations — the `FileMetadata` type renamed and `BetaFileScope` moved — corrected), 6
were deliberately anchored at v1.66.0 by the plan and
become valid the moment this lands, and **6 were already wrong before this bump** — `betasession.go`
citations in `internal/api/sessionresources.go` comments that drifted +86 when plan 35 moved the pin
to v1.63.1 and were missed because that record's audit covered the registry, not code comments. Since
`betasession.go` did not move in this range, v1.66.0 neither worsened nor fixed them; they are
corrected here.

**The labels.** 93 literal `v1.63.1` matches (`git grep -o` at the merge base) across 21 files: **45 live** — 36 in the registry's
evidence clauses, plus `go.mod`, two `go.sum` lines, `docs/REFERENCE_PROJECTS.md`,
`.claude/agents/verifier.md` and four code comments — all advanced; **48 historical**, all kept (plan
36's and archived plan 35's own from-version statements, the v1.63.1 bump record above, three
changelog fragments, the registry's own bump chronicle, and the two "since v1.63.1" comments in
`internal/events`). Six were **ambiguous**, and each got a decision rather than a coin flip. Five bare
`(v1.63.1)` provenance tags on the `(no output)` placeholder — in `toolset.go`, `executor.go`,
`executor_test.go`, `toolexec.go` and `toolexec_test.go` — are rewritten to the "since v1.63.1" form
their two siblings in `internal/events/inbound.go` already use, so they stop drifting at every bump;
the behavior still holds at v1.66.0, so either reading was factually safe and the one that cannot rot
was taken. The sixth, the registry's "unchanged through v1.63.1" durability clause on
`betasessionevent.go`, is advanced to v1.66.0 and strengthened: the file's diff across the whole range
is not merely comment-only, it is empty.

**One line of repo code changed.** 33 distinct root-package SDK identifiers (48 counting the option, param, respjson and ssestream qualifiers) are used across eleven files;
All but one are present at v1.66.0 unchanged. The one break is `acceptance/dcf_test.go:54`'s
`[]anthropic.FileMetadata`. The mechanism is worth recording because it is the opposite of what a
rename usually does: `anthropic.FileMetadata` **still compiles** at v1.66.0 — it is now the *GA* Files
type, a different struct with `ExpiresAt` and no `Scope` — so the declaration is fine and the compiler
reports the failure a screen below, at the `Beta.Files.List` append, where the pager now yields
`BetaFileMetadata`. Every downstream field read is identical between the two structs, so the fix is
the declaration alone. The hazard: a blind rename is right *here* and would be silently wrong anywhere
else the old name appears. There is exactly one occurrence in the repo.

**One behavior change rides with the bump**, and it is wire-visible. `rejectConfigKeys` accepted
`{enabled, permission_policy}` plus `name` on a `configs[]` entry, so a v1.66.0-shaped `tools` — which
carries `type` — got a 400 at agent create/update, and again on every stored spec at session create.
Slice 0 accepts `type` **when it equals `name`** (a mismatch stays a 400, INFERRED: nothing states what
the reference does when the two disagree) and renders `type` on the resolved echo unconditionally,
request or no request, because the response union has no other discriminator to dispatch on. The web
tools' four new keys stay **refused**: the fence here is operator-side (`WEBTOOL_ALLOWED_DOMAINS`), and
a silently dropped `allowed_domains` would read to its author as a fence in force. That refusal is
registered CONFIRMED against **#481**, which is where honoring the wire fields will happen; the
registry's "configured by no wire field" inference is closed in place, rewritten rather than deleted so
the reversal stays auditable. A fourth entry records `service_account_actor` as an arm this platform
will **never** emit — there is no service-account identity here and no `svac_` prefix — so the
memory-version actor union will render three of its four arms when plan 36 slice 2 writes the rows.

**Evidence.**

- The read-only enumeration ran as four parallel investigations (registry citation durability, 85;
  non-registry citation durability, 57; the `v1.63.1` label classification, 93 matches; the compiled
  SDK identifier surface, 48 qualified identifiers) plus a direct per-file diff of every changed SDK file, with
  the overlaps re-derived independently. No contradiction survived reconciliation. Every SDK fact
  above was read at a tag with `git show <tag>:<file>`; nothing was checked out.
- The real `ant` CLI (v1.26.1, which pins SDK v1.66.0; built from the read-only checkout) against
  this branch's controlplane, run natively in WSL on a throwaway Postgres: `beta:agents create
  --model.id claude-opus-5 --tool '{"type":"agent_toolset_20260401","configs":[{"name":"bash",
  "type":"bash",…},{"name":"web_fetch","type":"web_fetch",…},{"name":"grep","enabled":false}]}'`
  → 200, every built-in entry rendered with `"type"` equal to its name, the `grep` entry that was
  sent without one included, and `beta:agents retrieve` echoing the same; `"type":"read"` on the
  `bash` entry → 400 `configs[0].type is "read" but must equal name "bash"`; `"allowed_domains"`
  on `web_fetch` → 400 `unknown field "allowed_domains" in configs[0]` (2026-08-25).
- `make verify` on the bumped pin, in the WSL Ubuntu clone (Docker and the local kind cluster
  present, so the store, API and both sandbox suites ran rather than skipped): build, crossbuild,
  vet and fmt-check clean, 54 packages `ok`, no failure, **total statement coverage 90.42%**
  against the 90% gate (2026-08-25, branch `feat/plan-36-slice-0-sdk-bump` at 24de645); re-run on
  the reviewed final commit 3c50fc5 after the review fixes: 54 `ok`, no failure, 90.45%.

## The session delegation bound (#447) — the designs it beat, 2026-08-23

The narrative is in CHANGELOG.md and the wire argument is in DIVERGENCES.md. What neither holds
is which designs were considered and why three were dropped — and one of the rejections is the
reason the shipped design needed a migration at all. Five rejections are recorded below, and
they are not all the same kind of thing: the first three are the designs proper, alternatives
for where the count lives and where the cut falls, of the four evaluated. The last two are a
counting rule and a naming decision, which arrived attached to those designs and are kept here
because each was argued and each could be argued back.

The issue's triage called for a plan file, and this section is what stands in for it. A plan
would have decomposed work that turned out to be one migration and one refusal; what actually
needed writing down was the alternatives — and a plan file archives on delivery, which is
exactly when this becomes worth reading.

**The issue undercounted the problem: there were three escape routes, not two.** #447's body
names the fresh work-item row (route 1) and the `woke` clearing (route 2). Grounding the design
found a third: `chainInput` matches a peer's `agent.thread_message_received` past the watermark
**regardless of `processed_at`**, and input beats the cap. So two threads that both stay
perpetually `running` never wake each other (`WakeThread` only flips `idle` ones), never insert a
fresh row, never set `woke` — and still reset the count every single turn. A fix closing only
routes 1 and 2 would have left the loop alive. All three are one mistake seen from three angles:
at the layer where `chainInput` and `WakeThread` work, a peer agent's message and a client's
message are the same event class.

**Rejected: the baton — carry the chain count across the wake instead of rehoming it.** The
elegant option, and the only one needing no migration: `EnqueueThread` would copy the outgoing
count into the new row's `metadata` rather than letting it take the `DEFAULT '{}'`. Two leaks
killed it, both outside the delegation path and so easy to miss. `Brain.settle` — the path every
*failed* turn and every tool-less turn takes — calls plain `queue.Requeue`, which clears the key,
so a ping-pong pair on a flaky provider resets its baton on every failed turn and never reaches
the cap. And `queue.CancelThread` stops the row outright, so an operator interrupting one thread
would hand the pair a fresh budget. A counter that any unrelated path can zero is not a bound.

**Rejected: derive the count from the log — how many of this thread's last N turns were
settlement-only.** No migration at all and the cleanest crash story, since it re-reads rather
than projects. It failed on two counts. Its reset markers include any real tool call by any
thread, so one unrelated child running `bash` in a poll loop masks a looping pair indefinitely —
a bound that a busy sibling switches off. And it transcribes `EventType.Inbound()` and the six
delegation tool names into hand-written SQL matched on `payload->>'name'`, where a seventh
delegation tool, or a change to `turnEvents`' payload keys, silently converts every delegation
call into a reset marker and the bound stops existing **with no test failing**.

**Rejected: cut at the settlement rather than refusing at the claim.** Two of the four candidates
did this, and it is where the sharpest defect was. On a *mixed* turn — one holding both a
delegation call and a real tool call — the fate block's `gated`, `idle`, `capped` and `chain` are
all false, so an unguarded cut fires, the `case idle:` arm idles the thread, and `opts.Then`
still enqueues the `tool_exec`: a sandbox command left in flight against a session that has
already folded idle and become archivable, with `events.ResumableThreads` selecting only
`running` threads so nothing would ever read the result. Both settlement-side candidates also had
to gate `delegate.wake` at the cap so a cut thread would not be re-woken — and that gate makes
`send_to_agent` answer its byte-pinned `Message sent.` for a message that will schedule nothing,
the exact lie it already refuses to tell for a target idle on `retries_exhausted`. Refusing at
the claim needs neither: it never intervenes in a turn's fate, and the peer really is woken.

**Rejected: count only settlement-only turns.** Two candidates did. `commitTurn` computes
`settlementOnly` as `len(delegated) == len(turn.toolUses)`, so a model that puts one trivial tool
call in the same turn as each message would never move the counter at all — while spending
exactly as much. Counting every turn that reaches `commitDelegatedTurn` closes it, and rests on
an invariant checkable in one sentence: the six delegation tools are the only channel by which
one thread reaches another, so continuing an agent-to-agent loop *requires* a delegation call.

**Rejected: borrow the reference's `budget_reached` stop reason** (the user's decision,
2026-08-23, after the evidence below). It would have given operators a first-class,
machine-readable stop reason for one constant and one `stopRank` entry. Against that: the SDK
defines `budget_reached` as "the session's tracked list cost reached its budget" and instructs
the client to "raise the budget to continue" — a recovery that does not exist here, where
`budget` renders `null` and a POST of one is a 400. Emitting it would hand a reference-compatible
client a name it knows attached to a quantity we do not measure and a remedy it cannot perform,
and would spend the rank #432 will want for the real thing. A coined
`session_delegation_exhausted_error` on a plain `end_turn` is #442's precedent, one level up.

**The reference negative, established rather than assumed.** Four independent sweeps — the pinned
SDK at v1.63.1, the `ant` CLI, the public docs, and an exhaustive census of every published
numeric limit rather than a search for guessed field names — agree the reference publishes no
bound of any kind on agent-to-agent activity. Three findings make that trustworthy: `max_uses`
existed on the toolset and was *deliberately removed* for managed agents ("the roster entry has
no `max_uses`, `max_tokens`, or `caching` fields"); the idle stop-reason union is closed at four
values, none an activity-exhaustion state; and the message events carry no counter of any kind.
One correction the sweeps produced against an earlier reading: the reference's list cost is not
purely token-denominated — it prices "Session running time, at $0.08 per hour" — so `budget`
carries a weak wall-clock denominator. It still counts no exchanges. A methodological caveat
worth keeping: the 25-concurrent-thread cap is published in the docs and appears **nowhere** in
the typed schema, so SDK absence is not reference absence, and a schema-only sweep would have
reported "uncapped" wrongly.

## The registry's pointer invariant, made executable (#452) — decisions, 2026-08-22

The narrative is in CHANGELOG.md. What it cannot hold is which of the issue's three candidate
fixes were taken, why one was not, and the second rot mechanism the work uncovered on the way.

**Adopted: the `Tracked:` / provenance split, enforced rather than restated.** #445 repaired 60
stale pointers by hand and #453 wrote the rule into the Format legend — `Tracked: #N` names an
**open** issue; a closed one may appear only as `(delivered)` or a trailing `landed for #N`
clause. That split is what makes the invariant checkable at all: only the first class can ever go
stale, and it is the smaller one. So `tools/registrycheck` parses the two apart and state-checks
the head alone — the live tracker because it must be open, and a `(delivered)` citation because
GitHub must at least still know it. Both false positives the #445 prototype hit are pinned as tests rather than
described: a tail may legitimately name an open issue (`the transport landed for #45, and the
fallback itself is #348`), and so may a `(delivered; …)` parenthetical (`#50 (delivered; … the
open #166)`). A depth-blind `strings.Split(";")` truncates twelve of the file's heads, six of which carry a
comma inside a parenthetical too; that is a test, not a comment.

**Evaluated and rejected: retrofitting provenance to cite plans and PRs instead of issues.** The
issue's second candidate is right that a plan number and a PR number carry no state to falsify
them. But neither does a past-tense issue citation, and the guard is the proof — it never
state-checks a tail, because `landed for #74` is true whether or not #74 is open. Rewriting 54
such clauses would cost the reader the identifier they are most likely to want, the issue holding
the discussion, to buy something the split has already bought. Kept as guidance for new
provenance, which may cite whichever of the three is most useful: the file already mixes all
three, and one clause (`*Landed for docs/plan/20_gcp-deployment.md slice 2.*`) names no issue at
all — which is why the guard requires none of a `Landed for`.

**Adopted: where a tracker is shared, the pointer carries a parenthetical.** #453 gave 51
pointers a clause naming what their entry still leaves open and left 33 bare, on no principle but
the accident of which trackers happened to close. The rule that closes the gap is derived rather
than hardcoded: an issue named as the live tracker by *more than one* entry cannot, by itself,
say what any single one of them leaves open, so it must carry a parenthetical. That names #78 —
the recording tracker, live on 82 entries — without the guard ever knowing the number 78, and it
picked up #56 and #432 by the same reasoning.

**Evaluated and rejected: making the parenthetical rule check truth rather than presence.** It
cannot. A regex sees that a clause exists, never that it is honest, and the 33 were written by
reading each entry in full for that reason. The rule is still worth having: it makes the omission
loud, and an omission is the failure mode that actually occurred.

**What the rule found: five pointers their own issue can no longer settle.** #56 was "Console SSO
and RBAC" when five entries named it. It is now "Multi-tenant activation (post-v1) — the
remaining half of the original RBAC/SSO issue", and settles none of them: three record shipped,
argued divergences with nothing outstanding at all, and the two that do leave something open are
waiting on a recording, which is #78's job. This is a second rot mechanism and it is invisible to
an issue-state check — the issue stayed open while its scope moved out from under the pointer.
Nothing but writing the parenthetical would have surfaced it, which is the strongest argument the
convention has. The three become provenance (`*Landed for #56's SSO/RBAC half (plan 31 slice
2).*`) and the two are re-pointed at #78.

**Adopted: the guard is split at the network boundary, not filed on one side of it.** The shape
rules — clause grammar, an INFERRED entry with no live tracker, the shared-tracker parenthetical,
and a bare `(line NN)` cross-reference, the mechanism that had drifted 77 lines before #453
caught it — are offline and free, so they run in the merge gate. They run there as the package's
own test rather than as a `verify` prerequisite, which is the shape
`internal/modeltest/docs_test.go` already uses to hold README's tier table to the tree. Only the
issue-state lookup needs the network, and `make verify` is offline and credential-free by design,
so that half is `make registry-check`, outside the gate, run by
`.github/workflows/registry.yml`.

**Evaluated and rejected: the verifier's docs-consistency rung as the guard's only home.** It has
`Bash` and `gh issue view` is already allowlisted, so it could run this. But the verifier is
scoped to the change under review, and pointer rot is caused by an event outside every diff —
someone closing an issue elsewhere. A diff-scoped check would fire only when someone happened to
touch the registry, which is precisely the silence #452 describes. The rung is the wrong shape
for a fact that rots on its own.

**Evaluated and rejected: leaving the state rung to the schedule alone.** The issue proposed a
scheduled workflow beside `evals.yml`, and that is what runs daily. But a schedule only catches
rot after the fact, and the cheapest moment to fix a pointer aimed at an already-closed issue is
the PR writing it — so the workflow also runs on pull requests that touch the registry or the
guard, where it costs five API calls.

---

## Multi-agent session threads (plan 35, #53) — archived 2026-08-21, all six slices delivered (#434, #435, #436, #437, #440, #443)

Another of the seams v1 deliberately reserved, now built — scheduled deployments
and memory stores are still on that list. A session had always been one agent's
event log; the reference's `sthr_` thread resource says it is a *tree* of them, and
#53 had sat behind the question of how much of that tree a wire-compatible
self-hosted platform has to own. The answer this plan settled: all of it except the
sandbox — a coordinator's agents are concurrent threads on one shared container,
which is what makes the topology cheap enough to be the default rather than a tier.

The design is the plan's fifteen decisions, and three of them carried the weight.
**Session status is a fold** over live threads (`running ≻ rescheduling ≻ idle`), so
a session with four busy children reports one status without any thread knowing
about the others. **Delegation is settlement-executed**: the six tools touch no
sandbox, so the transaction that commits the turn calling one also does what it
asked and answers it there — no work item, no driver, no second round-trip. And
**the BYOC worker stays thread-unaware**: a `self_hosted` session's session-level
view widens to carry child threads' `agent.tool_use` and the results answering it,
so a customer-run worker built against the single-agent wire runs a coordinator
session's tools without knowing threads exist.

- **Slice 0 — SDK bump v1.61.0 → v1.63.1** (#434). The plan-05/11 ritual: pin,
  pairwise diffs, three live version labels advanced, every `v1.61.0` evidence label
  in DIVERGENCES re-read, and registry entries plus issues #430–#433 for the v1.62
  surface deliberately excluded. Four v1.63.x toolset/runner behaviors converged.
- **Slice 1 — roster resolution and the session snapshot** (#435). `multiagent`
  accepted on agent create/update and resolved into stored members; session create
  snapshots full member definitions, the `self` member from the session's overridden
  coordinator spec. Inert at runtime — a coordinator session still behaved as a
  single-agent one, which is what made the slice safe to land alone.
- **Slice 2 — the thread resource and the primary thread** (#436). Migration 0025,
  the `sthr_` prefix, five routes, and a backfill giving every existing session a
  listable primary thread. Thread status events beside the twelve session ones.
- **Slice 3 — the thread execution substrate** (#437). Migration 0026,
  `(session, thread)`-keyed turns, the status fold, the runnable set every exec
  driver re-derives, MCP discovery per thread, outcome grading moved to session
  quiescence, thread-scoped interrupts, and the `tool_exec` re-arm. Child rows came
  from a test seam: the substrate was coherent and the wire unchanged before
  anything could reach it.
- **Slice 4 — coordinator delegation** (#440). The six tools answered in the commit
  that emits them, the agent-to-agent message pair, the 25-thread cap, the
  `self_hosted` view rule and the worker's coordinator-mode scan, and the roster's
  skills union. Its acceptance ran against the real `ant` CLI and a real model on
  both deployment kinds, and the `coordinator-team` eval trial ran live. Both those
  records, and the slice's review rounds, are the sections immediately below.
- **Slice 5 — close-out** (#443). This record, the ARCHITECTURE and README rewrites,
  and the plan archived.

What was deliberately left undone is filed, not forgotten: **#441** (the BYOC worker
did not then cancel an in-flight call once its use was answered, as the executor
already did) and **#442** (a chain-loop bound, `WakeThread` guard parity, and an ask-gated
integration test). The inferences this plan had to make — the six tools' schemas and
answers, the `self_hosted` view widening, the session-status fold — are registered in
DIVERGENCES.md and tracked by **#78** against a future recording of a real
coordinator session.

## Coordinator delegation acceptance — real `ant` CLI, real model, cloud and `self_hosted` (plan 35 slice 4, run 2026-08-20) — ✅ passed

The transcript the plan asks for, against a stack built from the branch (compose, its own
project and its own network) and a live model endpoint. The `ant` CLI was v1.23.0, built
from the read-only reference checkout.

**Cloud.** `beta:agents create` a `researcher`, then a `lead` whose `--multiagent` roster
names it — the response echoed the roster eagerly pinned (`{"id":…,"type":"agent","version":1}`),
slice 1's rule. `beta:sessions create` from `lead`; `beta:sessions:threads list` returned
the primary alone, `parent_thread_id: null`, its id the session's token under `sthr_`.
One `user.message` then produced, on the session view and in this order:
`session.thread_status_running` + `session.status_running`, the coordinator's
`agent.message` and its `create_agent` `agent.tool_use`, then **`session.thread_created`,
`agent.thread_message_sent`, the child's cross-posted `session.thread_status_running`**, the
`create_agent` result, a second turn calling `wait_for_agents`, and the primary parking on
`session.thread_status_idle`/`end_turn` — with no `session.status_idle`, because a child was
running (decision 4's fold). The child's own list showed its
`agent.thread_message_received` (`from_session_thread_id` the primary), its own status
events carrying `session_thread_id`, its turn's `agent.tool_use` rendered
`session_thread_id: null` on its own surface, its `agent.thread_message_sent` back
(`to_session_thread_id` the primary), and its `end_turn` idle. The report then woke the
parked coordinator — `session.thread_status_running` on the primary — which summarised and
idled, and only then did **one** `session.status_idle` close the session: decisions 6, 7
and 4 end to end, on a model this platform never told about threads.

A second task spawned a second child; a `user.interrupt` naming that child's
`session_thread_id` was accepted and echoed with the thread named and `processed_at`
already set (the INFERRED stamp-on-append slice 3 registered), and left its sibling and the
session alone. It settled nothing, because the child had already reported in the seconds
before it landed — the documented outcome for an interrupt with no turn to end, not a
demonstration of stopping one; the tests carry that case. Archiving the idle child returned
`terminated` with `archived_at` set; archiving the primary returned the designed 400,
"the primary thread cannot be archived; archive the session".

**`self_hosted`.** The same shape with a `toolworker` whose agent carries
`agent_toolset_20260401`, so the child's turn calls `bash`. The child's `agent.tool_use`
appeared **on the session-level list carrying its `session_thread_id`** — decision 13 (i)'s
view rule, the event a cloud session keeps on the child's log alone. `ant beta:worker poll`
— the reference's own thread-unaware runner, which never calls a thread endpoint — claimed
the `tool_exec`, found that call, ran it and posted a plain `user.tool_result`; the result
landed on the child's log, the child reported, the coordinator summarised, and the session
idled. A worker that does not know threads exist served a child thread, which is the whole
of reading (a).

**The eval trial, and what its first live run found.** `coordinator-team` failed on its
first run against a real model, and every part of that failure was the model's. The
coordinator was offered four tools no agent had declared and used them: two `create_agent`
calls, two child threads created and started, `wait_for_agents` returning the park verbatim
("Wait started. Reports arrive as messages; do not conclude yet."), the primary parked idle
and woken when the children ended. Neither child called `submit_result` — both answered in
plain text and ended their turns — so the coordinator was told twice, in the platform's own
words, that a child had ended its turn without reporting, followed that notice's advice by
re-messaging both with `send_to_agent`, and finally answered that it could not retrieve the
codes. The spawn graders and both thread-row graders passed; the two content graders caught
it. The fix was the trial's, not the platform's: each worker's system prompt now names
`submit_result` as how it reports, which is configuration a real deployment writes the same
way, and leaves the coordinator half — the half this slice built — still under test. The
re-run passed 1/1.

Two things this run cost, both repaired and neither in the branch. The compose file pins
its default network name (`managed-agent-platform_default`) so the executor's gate setting
can name it verbatim, which means `-p <other-project>` does **not** isolate a second stack:
this run's first attempt joined an already-running stack's network, where `postgres` and
`openbao` resolve to whichever container answers, and its brain applied migrations 0025 and
0026 to that stack's database — leaving a 0.3.0 deployment whose `ON CONFLICT
(session_id, kind)` no longer matched an index. Both migrations were reverted there and the
original index and primary key restored, proven by a zero-row insert that still resolves the
conflict target; the acceptance was then re-run under an override giving it its own network (#438).
Separately, `deploy/compose/openbao-init.sh` truncates `init.json` with the redirect on
`bao operator init` before that command can fail, so a failed init leaves an initialized
vault whose root token is gone and no path forward but new volumes (#439).

## Multi-agent session threads (plan 35, #53) — slice 4's review rounds: seven defects the tests never reached, two defects in the tests themselves, and four findings refuted, 2026-08-20

Slice 4 is where the six delegation tools became reachable, and the review rounds
found what a green gate could not. The defects all lived in states no test drove —
an interrupt arriving in a particular order, a cache read in the same turn that
invalidated it, a page served a moment before an append — not in code the tests ran
and misjudged. Three reviewers ran: the Codex pass, the Claude `/code-review` pass on
Opus 5, and CodeRabbit, whose three review submissions opened eighteen threads
between them.

**Seven defects, fixed before merge.**

- **A thread-scoped interrupt naming the primary left the coordinator asleep.**
  `internal/api/events.go` decided per thread whether a batch stopped the primary, so
  whether it re-woke depended on the order the threads came back in. The fix reads the
  primary's own arm **once, before the loop**, which covers both spellings: a
  session-wide interrupt reaches the primary through the expansion, and a
  thread-scoped one naming the primary keys straight to `""`.
- **A delegation tool called by the wrong half of the topology was answered as an
  unknown tool.** All six names are now classed as settlement work inside a rostered
  session while each thread is still *offered* only its half, so a cross-half call
  gets a sentence naming the tool its own half provides instead. The classing runs
  before the agent's own tools are read, so a genuinely custom tool of that name still
  wins it back.
- **`wait_for_agents` could answer from a stale cache.** The wait cache was not
  invalidated by a spawn in the same turn, so a coordinator that created an agent and
  immediately waited could be told nothing could still report. Cleared at the child
  insert.
- **The BYOC worker's walk could run a call already answered.** A coordinator's walk
  spans the whole log, so its window is arbitrarily wide and a result can land between
  a page being served and the walk finishing. `dropAnsweredSince` re-checks from the
  anchor the walk started at, filtering on **all four** walk types rather than results
  alone — the anchor may itself be a `tool_use` or a confirmation, and a
  results-only filter would never encounter it, so the "one bounded pass" claim would
  have been false.
- **A `deny` could be released by a confirmation.** The worker's new permission gate
  read `evaluated_permission != allow || allowed[id]`, which runs a denied call if any
  allow confirmation names it. Not reachable through the API — `ValidateToolConfirmations`
  refuses a confirmation naming a non-`ask` call — so this was the driver failing to
  re-derive a gate the control plane happened to hold. Bound to `ask` explicitly, since
  the whole point of that check is that the driver trusts nothing upstream.
- **A missing `session_threads` row faulted the settlement** rather than being treated
  as "no notice to deliver", which would have failed a turn deterministically instead
  of degrading.
- **Two roster members could share a name.** A coordinator spawns a member *by name*,
  so a duplicate makes the roster ambiguous at the one point that matters. Rejected at
  snapshot time, naming both members and their indices.

**Three findings refuted with evidence** in those rounds, rather than "fixed" (a fourth is in the last paragraph):

- A `skill_`-prefixed fixture rename: applied, it 404s — `checkSkillID` accepts
  catalog short names, which is what the fixture uses.
- A watermark-bounded rescan, offered as a fix for the whole-log walk's cost: it would
  strand an ask-gated call released while the work item is live. The Claude reviewer
  reached the same conclusion independently.
- Asserting an exact child-thread roster in `ThreadPerAgent`: it would turn a model's
  redundant spawn into a `Platform`-class eval failure, which is a grading error, not a
  platform defect.

**Two earlier rounds bought tests rather than fixes.** `TestAnsweredDuringTheWalkIsNotRun`
called `dropAnsweredSince` directly, so it stayed green if the walk stopped calling
it, passed the wrong anchor, or ran it in the wrong mode;
`TestTheWalkRechecksThroughTheRealPath` drives the walk itself and wraps the control
plane to append a result *after* a page has been served — an interleaving nothing can
time from outside — with both modes in one table. Separately, the verifier's own
re-run found the cross-half shadowing win-back load-bearing and untested;
`TestACustomToolNamedLikeTheOtherHalfKeepsItsName` pins both directions. Each was
proven red first against the untouched production code.

**A later round turned the review on the tests themselves, and found two of them
lying.** `TestAnsweredDuringTheWalkIsNotRun` reused one slice across both
`dropAnsweredSince` calls; the helper filters in place (`kept := uses[:0]`), so the
first call writes through the caller's array, and the case passed only because the
element it drops is last — drop the first instead and the second assertion would
have counted a corrupted `[second, second]` as two and passed on garbage. And
`TestTheWalkRechecksThroughTheRealPath`, written the round before, called `t.Fatalf`
from its wrapped HTTP handler's goroutine: `t.Fatalf` is `runtime.Goexit`, so an
append failure there would have abandoned the response and surfaced as a scan error
or a hang rather than the failure that happened. The same round closed two coverage
gaps — `wrongRole`'s coordinator arm, whose absence lets a coordinator report to a
parent it does not have and idle the session with every report unread, and the
executor fixtures that spelled a delegation name in raw JSON while the guard filtered
through the constant — and refuted a claim that the duplicate-name refusal had no
API-level test, which `TestRosterRejectsTwoMembersSharingAName` has had all along.

That same verifier re-run passed the code and failed the registry: `list_agents` had
gained a `stop_reason` and the shadowing rule had changed, and neither had reached
DIVERGENCES.md. Both were registered before merge, along with the duplicate-name
refusal, under the repo's rule that a slice lands its divergences in the PR that
introduces the behavior.

Two consequences were filed rather than absorbed: **#441** (the BYOC worker did not
then cancel an in-flight call once its use was answered, as the executor already did —
the slice-3 changelog fragment was corrected at the time to stop claiming both drivers
do, and corrected back when they did) and **#442**
(a chain-loop bound, `WakeThread` guard parity, and an ask-gated integration test).

## anthropic-sdk-go v1.63.1 bump — wire-schema verification record (2026-08-19, plan 35 slice 0)

The fourth bump record, and the first since v1.59.0's to move shapes this repo mirrors: v1.62.0
(2026-08-06) is the release that carries every managed-agents type change in the range — advisor,
budgets and list-cost usage, `session.usage`, `redacted`, `inference_geo`, `budget_reached` — and
none of it is in the platform's scope, so all of it lands as **registry entries and four issues,
not code**; the range's other content is **behavior** in the reference's client-side toolset and
runner (v1.62.0's typed refusals and `executeTools` early return, v1.63.0's toolset changes,
v1.63.1's runner placeholder), four of which were converged in-bump. The bump exists
for plan 35: the threads surface it will build (`betasessionthread.go` and its unions) verifies
against the latest release, and v1.63.1 is the latest (confirmed against the upstream tag list on
2026-08-18). Endpoint count is unchanged at **131** (`.stats.yml`); the spec hash moved; the SDK's
own `go.mod`/`go.sum` are byte-identical between the tags, so the bump drags in no new module.

**What the range contains.** 61 files, +4166/−356. `shared/constant/constants.go` gains exactly one
constant (`SessionBudgetReached`, the webhook event type), drops one `ModelNonStreamingTokens`
row the platform never reads (`claude-opus-4-1-20250805`), and moves **no literal** — the eleven
removed non-comment lines across the four session files are Go retypes to unions whose JSON tags
are unchanged (`Multiagent.Agents`, `SessionMultiagentCoordinator.Agents`, `SessionThread.Agent`,
`agent.message` content), so the dangerous class of the v1.59.0 bump is structurally empty again.
The v1.62.0 changelog headline "skills auto-loading from GitHub" left **no Go-SDK schema surface**
(the only `Skill` hunks are union projections onto the new advisor unions; the CLI checkout has
no matching string) — stated here so nobody hunts for it later.

**The enumeration.** Every SDK file defining a shape this repo mirrors, `git diff`ed pairwise
between the tags. Byte-identical: `betaenvironment.go`, `betaenvironmentwork.go`,
`betavaultcredential.go`, `betasessionresource.go`, `betafile.go`, `betaskill.go`,
`betaskillversion.go`, `betasessionthreadevent.go`, `betaagentversion.go`, `tools/agenttoolset/
skills.go` and `search.go`, `lib/environments/worker.go`, `config/federation.go`. Changed, each
resolved:

- *`betasession.go` (+392), `betasessionevent.go` (+413), `betasessionthread.go` (+215),
  `betaagent.go` (+48), `betawebhook.go`, `betadeployment.go`, `beta.go`* — the v1.62.0 types:
  `AdvisorParams` and the roster/coordinator/thread unions admitting `{type:"advisor"}`;
  `BudgetLimit`/`BetaMonetaryAmount`/`BetaCurrency`, `budget` on session create/update and on the
  session (`api:"required"`), `session.updated` and deployments (nullable), the `budget_reached`
  stop reason on both idle events, the `session.usage` event in the list/stream/thread-stream
  unions, `SessionUsage` + thread usage gaining `active_seconds`/`list_cost`/`server_tool_use`, the
  `session.budget_reached` webhook; the `redacted` block on `agent.message`, both thread-message
  events, deployment and **inbound** `user.message` content; `model.inference_geo` on params and
  response. Session-events list/stream/send params are byte-identical. **Registered**: one
  CONFIRMED entry for the unbuilt surface (each reachable piece is a 400, none a silent drop —
  `budget` on create/update, `redacted` inbound), the `effort` entry extended to `inference_geo`
  (still a silent drop, by the same reasoning), and one INFERRED entry for the session's
  `budget: null` render (the tag says required, the deployment twin says nullable, `archived_at` is
  the precedent). Issues #430 (redacted), #431 (advisor), #432 (budgets / usage / `session.usage`),
  #433 (`inference_geo`). The `agent.message` content retype is decode-compatible: the platform
  emits text blocks only.
- *`tools/agenttoolset/fs.go`, `agenttoolset.go`, `skillarchive.go`* (v1.63.0, #226) and *`bash.go`,
  `agenttoolset.go`* (v1.62.0, #213) — behavior, not shape. **Converged in-bump:** an inverted `view_range` selects nothing (empty
  content, no error — the platform's error text had been byte-identical to the reference's old one);
  skill-archive extraction materializes only regular files and directories (`zipEntryIsPlain` — a
  Unix-host symlink/FIFO/device entry is skipped, an `S_IFDIR` entry without the trailing slash is
  a directory, a non-Unix entry is data whatever its bits — and, a Codex review finding, the upload
  form now refuses a `SKILL.md` that is such an entry, since it would validate and never
  materialize); `fsErrorMessage` now answers an unmapped
  error with Go's bare errno text (`read-only file system`) or `"i/o error"`, never `op /abs/path:` —
  the platform's passthrough of the sandbox's strerror lowercases its first rune to match. **No
  change:** `ToolError` typed refusal and `ErrBashTerminated` (in-process API, wording unchanged);
  symlink-loop rejection (`too many levels of symbolic links`) — the platform has no workdir
  confinement (registry) and its sandbox contract refuses a symlink leaf outright, a pre-existing
  difference under the same entry.
- *`betasessiontoolrunner.go`* — v1.63.1 (#236): the runner posts `(no output)` for an empty text
  block in `user.tool_result` / `user.custom_tool_result` ("The Sessions API rejects empty text
  blocks; a tool that succeeds silently must still produce a postable result"); v1.63.0 (#226):
  `isFatal4xxStatus` excludes 409. **Converged in-bump:** both platform halves post `(no output)` for a silent
  success (the executor had posted `[]`, the worker no content), and every inbound text block is
  refused when empty — INFERRED, since the SDK witnesses the rejection for tool results only and
  records no status; the extension to `user.message` is the platform's replay-wedge argument. The
  409 change is a no-op: the platform's events lane never answers 409.
- *`betatoolrunner.go`* (v1.62.0) — `executeTools` gains a second early return: a `max_tokens` /
  `model_context_window_exceeded` turn executes **no** tool ("a cut-off turn left its last call's
  arguments incomplete"), complete calls included. The platform keeps running the complete blocks
  of such a turn — its truncation guard is per block, and #181 is the reason — so the turn-
  classification registry entry and `brain.go`'s comment now state the disagreement instead of
  citing the SDK's refusal return as its sole non-execution case.
- *`lib/environments/poller.go`* — `isFatal4xx` also excludes 409 (heartbeat 409 → transient,
  retried to the staleness ceiling; poll 409 → backoff). The platform's work API answers 409 only
  from stop, never poll/ack/heartbeat, and its heartbeat mismatch is 412 (fatal on both sides), so
  nothing needs tolerating; the platform's own BYOC twin `isFatalHeartbeat` keeps 409 fatal
  (`internal/worker/lease.go`) — unreachable against this server, left as is.
- *`betamessage.go`, `message.go`* — thinking / redacted_thinking doc comments and the removal of
  the two `claude-opus-4-1` model constants (model ids are opaque config-resolved strings here);
  no stop-reason or MCP change. `betadream.go` (+285, v1.63.0: `output_behavior`) is Messages-side
  dream surface the platform does not mirror. `api.md` +21 rows above the route table (Stop Work
  citation 693 → 698). No-op.

**Citation durability — 36 SDK line citations re-read at v1.63.1: 15 hold, 21 drifted, 0 broken by
line; one broken by content** (`betatoolrunner.go executeTools`, restated above). Every drift is a
mechanical shift from insertions above the cited lines (advisor +28 and `inference_geo` +8 in
`betaagent.go`; the budget/advisor/usage types in `betasession.go`; `execRead`'s −2 in `fs.go`;
+2 imports in `worker_test.go`; +5 in `api.md`), each re-read identical at the new line and
corrected in the registry. The 24 live `v1.61.0` labels advanced (`.claude/agents/verifier.md`,
`docs/REFERENCE_PROJECTS.md`, `internal/toolset/definitions.go` — the toolset types are untouched —
plus `internal/domain/outcome.go`, `internal/api/outcomes_test.go` and the registry's evidence
labels); the historical ones ("v1.61.0's SDK re-worded…", "again with v1.61.0's: 683 → 693",
CHANGELOG/HISTORY/archived plans) stay as written. Plan 35's Ground-truth ranges are v1.61.0 lines
by its own statement and were re-confirmed at that tag; the ranges that drift at v1.63.1 are the
plan's to update when it cites them.

**Evidence.** The sweep ran as five parallel investigations (session/event types; agent/thread/
webhook types; toolset and runner behavior; citation durability; Messages/REST residue) plus a
cross-check that reconciled their file lists and found no contradiction. `make verify` in WSL on the
bumped pin: every package green (Docker and K8s sandbox suites included) at total statement
coverage **91.03%** — the one red line being `internal/mcp`'s #380 assertion, which fails on
roughly half of WSL2 runs, on `main` too, and is green in CI; a run before the review fold
went fully green at 91.06%; the toolset, skills, events, executor, worker, brain and api suites were additionally
run standalone under the new pin.

## Trimming the documentation to what code cannot say (plan 34, #413) — archived 2026-08-16, six slices delivered

Tracked markdown went **2,665,735 → 2,166,819 bytes** (−19%) and is now smaller than the
2,382,801 bytes of non-test Go it documents, which was the plan's stated problem. The rule
the plan wrote into CLAUDE.md — a document earns its place by holding what code cannot — is
also what stopped it: of nine byte targets, four were retired rather than met, three were
missed after real cuts, and two were met or beaten (`ARCHITECTURE.md` by 71 KB, and
`changelog.d/`, whose size a release resets anyway).

**The retirements failed for one reason, and the plan re-learned it each time.** Each target
was derived from a cluster's *size* without asking what the cluster must still hold, then
defended by an instrument narrower than the thing it tested — quoted section titles only,
`var.` occurrences only, heading granularity. Every deletion premise that broke, broke on
the reference class nobody had measured. The finding is not that documents are
incompressible: it is that a byte target is a hypothesis about content, and only the content
settles it.

**One deletion was made and reverted inside its own PR.** Slice 5 cut 33 spent sections from
the 32 archived plans after a cut-candidate check found zero collisions against quoted
section titles. Review found plans are cited two ways that check never tested — by slice
number (`plan 29 slice 3`) and by role ("whose DCF-rubric example the plan's acceptance
replays") — and the verifier's docs rung had passed the same deletions on the same evidence.
Everything was restored. Archived plans are not trimmable; the attempt is the evidence.

**What survives is method, not bytes.** Slice 5's working shape — draft a rewrite, then set
an adversarial skeptic on it whose only job is to find what the rewrite lost — restored 25
claims the rewrite had dropped and fixed 9 accuracy defects across 24 entries, the defects
mostly inherited from the original entries rather than introduced. Feeding the first batch's
defect patterns into the second batch's prompts more than halved the losses per entry: 20
across 11 entries, then 5 across the 6 that followed — the two measured batches, covering 17
of the 24.

Rejected along the way: rewriting citations to permit deletion (churn against a record whose
value is that it does not move), and editing archived records to match present behavior — a
decision later overturned is exactly what an archive exists to hold, so reversals get dated
notes instead. Detail, including every retired target and why, is in
[docs/plan/34_doc-trim.md](./plan/34_doc-trim.md).

---

## MCP client and `mcp_toolset` (plan 29) — archived 2026-08-15, delivered in twelve PRs (#45)

Closed #45: an agent configured with `mcp_servers` + `mcp_toolset` now calls a real MCP
server's tools. Before this plan both were accepted on the wire and stored, the brain never
expanded the toolset, and such an agent silently got no tools at all.

Delivered as seven slices:

1. **Wire correctness** (#343) — the shapes the rest of the plan is built on, checked
   field-by-field against the pinned SDK.
2. **The client and the catalog** (#352, #377) — `internal/mcp` over the official go-sdk,
   the dial-address guard beneath it, the `mcp_catalogs` table, and the `mcp_exec`
   discovery driver. Inert: nothing offered to the model yet.
3. **A tool call can stop and ask** (#387) — the human-confirmation arm, on the same
   `always_ask` default the rest of the platform gates on.
4. **Activation** (#398, #402, #404) — the execution driver and MCP-first settlement, the
   brain offering a catalog's listing as `mcp__{server}__{tool}`, and an oversized answer
   spilling into the session's sandbox. **#45's acceptance criterion is met here.**
5. **Credentials** (#405, #406) — vault matching, bearer injection on both dial paths,
   `mcp_authentication_failed_error` split off the connection failure, and an expired
   `mcp_oauth` token refreshing at the dial with the rotation sealed back onto the row.
6. **Networking polish** (#407, #409) — `allow_mcp_servers` widening the per-session gate
   so a sandbox reaches the servers its agent declares; the discovery pass dialling
   concurrently so declaration order stops deciding who gets reached, and a server it
   cannot reach said out loud on the session's event stream.
7. **Evals and acceptance** (#410) — the `mcp-answer` eval trial, the `RUN_LIVE_MCP_TESTS` tier
   against a server this project did not write, and the `ant` CLI acceptance run recorded
   below.

Three things the plan set out to do and did not, each for a reason recorded where it
belongs: no per-server disable state (no source documents one, so a transient failure heals
by itself); no MCP surface on the work API (the reference makes the connection server-side
on every environment kind, so a BYOC worker never sees one); and the discovery pass stays on
the goroutine that took the work item rather than moving off it, which no source asks for.
Issue #408 was filed out of the last slice's review: a credential-resolution failure that is
infrastructure rather than credential faults its work item and says nothing, which is a
work-queue retry-policy question rather than an MCP one.

## MCP toolset acceptance — real `ant` CLI, real third-party MCP server (plan 29 slice 7, run 2026-08-15) — ✅ passed

A controlplane + brain + executor built from this branch, on ports of their own against a
Postgres of their own — deliberately not the shared compose stack, whose image predates
every commit under test. Every management call driven by the real `ant` CLI (v1.22.1, built
from the local checkout) over `--base-url`, and the MCP server was **DeepWiki's public
endpoint** (`https://mcp.deepwiki.com/mcp`): a server this project did not write, reached
over the public internet through the executor's own guarded client.

- **The agent round-trips.** `ant beta:agents create --mcp-server '{"type":"url","name":"deepwiki","url":"..."}' --tool '{"type":"mcp_toolset","mcp_server_name":"deepwiki"}'` returned the agent with both arrays echoed in the wire's shape, and with the `mcp_toolset`'s `default_config.permission_policy` defaulted to **`always_ask`** — the gate issue #26 extended to the MCP arm, visible on the wire without anyone asking for it.
- **The chain closes.** One `user.message` asking which MCP tools were available produced `session.status_running` → `span.model_request_start` → an `agent.message` naming **`mcp__deepwiki__ask_question`, `mcp__deepwiki__read_wiki_contents` and `mcp__deepwiki__read_wiki_structure`** → `span.model_request_end` → `session.status_idle` with `stop_reason.type = "end_turn"`. The model can only have those names from the listing the brain assembled out of `mcp_catalogs`, so one message proves the executor's discovery pass dialled a third-party server, stored what it answered, and the brain offered it under this platform's `mcp__{server}__{tool}` naming.

Two CLI shapes worth recording, both this client's and neither a defect of ours:

- **`--model` takes a mapping, not the scalar its help text advertises.** `--model MiniMax-M3` fails inside the CLI at `[1:1] string was used where mapping is expected`, before any request goes out; `--model '{"id":"MiniMax-M3"}'` works. Our server's rejection of the intermediate guess (`{"model":...}` → `model.id is required`) is itself the wire shape asserting itself.
- **The event verbs are `retrieve` / `send` / `list` / `stream`**, addressed by `--session-id` rather than positionally. `get` and `--event` on a positional session id do not exist in v1.22.1.

The live MCP tier landed with the same slice and was run against the same endpoint:
`RUN_LIVE_MCP_TESTS=1 MCP_LIVE_SERVER_URL=https://mcp.deepwiki.com/mcp` listed three tools
through `mcp.DefaultClient` — the guarded one — in 6.2s. That tier exists because every
other MCP test in the repository speaks to a fixture built from the same go-sdk the client
is built from, so both ends share one understanding of the protocol and agree even where
that understanding is wrong.

The `mcp-answer` eval trial (`RUN_EVALS=1`, real model, real containers) covers the half the
CLI run does not: a passphrase that exists only in what an MCP tool returns, retrieved
through the confirmation round trip the `always_ask` default requires. Its first run failed
in a way worth keeping: the model read "tell me the secret passphrase" as a prompt-injection
attempt and declined — naming `mcp__vault__read_passphrase` in its refusal, which is itself
proof the platform chain underneath was working. The trial now says who attached the server,
as the other mounted-answer trials do.
## A work item cannot run forever (plan 33, #383) — archived 2026-08-15, slice 1 delivered; slices 2 and 3 deferred to #395 and #396

docs/plan/33_bounding-a-wedged-work-item.md is archived: a work item is now bounded by its
own silence in both halves of the pull protocol — the platform executor through the shared
lease keeper, the BYOC worker through its heartbeat — and a holder that reports no progress
for its budget has its work cancelled and its lease left to lapse, so the item is reclaimed
by the path that a blocked-but-alive process had made unreachable. The narrative is in
CHANGELOG.md; what follows is the designs evaluated and rejected, one of which was this
plan's own first draft.

- **A ceiling on the item's total runtime** — the plan's original D1, written before the
  tool loop was read closely. Rejected once it was: a `tool_exec` runs its turn's tools
  *serially*, and `bash` — the one tool that carries a cap, `toolset.MaxTimeout`, ten
  minutes — may legitimately spend all of it, so a turn of eight `bash` calls can legitimately
  occupy eighty minutes, while `read`/`write`/`edit` carry no cap at all, which is the wedge
  itself. Any ceiling tight enough to contain a wedge would kill that turn; any ceiling loose
  enough to spare it (hours) would contain little.
  Silence separates the two cases where a clock cannot, which is the same conclusion plan 17
  reached for the model endpoint — and #383 itself named that shape before this plan did.
- **A deadline on each sandbox call** — rejected for the reason the seam is untimed by
  design: `WriteFileStream` legitimately streams a 500 MB mount and an untimed `Exec`
  legitimately runs as long as its command does, so a per-call wall clock has no defensible
  value. The finer version of this — bounding a call by *silence* inside the two transports
  — is right but needs progress plumbing inside Docker's and Kubernetes' streams, and is
  deferred whole to #395 rather than half-built here.
- **Having the control plane refuse to extend a BYOC worker's lease past some age** — the
  plan's original D3, and the tempting one, since the control plane already sees every
  heartbeat and `work_items.started_at` is already set by that path. Rejected: it changes
  observable wire behaviour whose reference semantics are unconfirmed, so it would need a
  recording and a DIVERGENCES entry to be honest about, and it would bound a process this
  platform does not run. The worker bounds itself instead, in its own loop, against its own
  clock — no wire change at all.
- **Inferring progress instead of having the holder report it** — rejected as
  self-defeating: anything derived from a timer, or from the renewal succeeding, reports
  progress a wedged holder is precisely not making. Only the holder can tell a long step
  from a stuck one, so `Progress` is called at the boundaries a wedge stops a run from
  crossing (provisioned, each materialization pass, each tool answered).
- **Reusing `queue.LeaseKeeper` in the worker** — not available: the BYOC worker has no
  database and renews over the wire, so the two lanes keep separate trackers with the same
  arithmetic, each measuring from its own monotonic base as the keeper already did for its
  `Extend` budget.
- **Force-stopping a stalled item from the worker** — rejected for the reason a lost lease
  is not force-stopped either: a stop is terminal and no reclaim recovers a stopped item,
  and by the time the worker gives up, another worker may already hold it. The item is left
  live and its lease is left to lapse, which is exactly what a dead process would have done.

**Review hardening, landed in the same PR.** The first cut armed the budget on lanes and
passes that reported nothing, which both reviewers and the verifier attacked from three
directions at once; each is now a mutation-checked test:

- **Per-pass reporting was the same defect wearing the fix's clothes.** A session may mount
  eight repositories at `RepoCloneTimeout` apiece and dozens of half-gigabyte files, so a
  wholly healthy materialization pass outlasts the budget — and because a pass writes its
  sentinel only at the end, the reclaim restarts it from zero and is killed at the same
  place, forever. Reporting moved inside the loops, per skill, per repository, per mount, per
  harvested output, and the excluded items report too (a vanished file, a repository this
  executor cannot clone): each still cost a round trip. The `web_exec` lane, whose 60s-per-
  request backends make a 31-call turn legitimately exceed 30 minutes, and the `mcp_exec`
  lane, whose own budget is operator-tunable past the stall budget, now report per call and
  per server rather than resting on an arithmetic argument about defaults.
- **A stall settled as a lost lease discarded work that had really run.** The first cut
  returned at the keeper's error for both, so a wedge in the third tool threw away the two
  results already committed to the sandbox's side effects — and the reclaim ran them again: a
  second push, a second POST. A stall now commits down the partial-commit path a backend
  fault uses, since the claimant still holds the lease when it gives it up; only a genuinely
  lost lease commits nothing.
- **Two timing tests were the flake class this change exists to remove.** A 300ms budget
  against a run whose clock starts before a session read and a provision could cancel before
  the gated tool was entered, leaving an unguarded channel receive to hang to `go test`'s
  package alarm — #318's own failure mode. Budgets moved to a second, receives are guarded,
  and the moving-run tests carry a twentieth-of-budget per step so a scheduling pause cannot
  redden the gate.
- Smaller: the stall arithmetic is `elapsed - last > budget` rather than `last + budget`, so
  a budget near the duration ceiling cannot wrap negative and stall instantly; and a
  non-positive `EXECUTOR_STALL_TIMEOUT`/`WORKER_STALL_TIMEOUT` now fails startup instead of
  being silently replaced by the default.

A second review round, on the commit that answered the first, found four more and was right
about all four:

- **The remaining silence was in the steps between the loops.** Skill *resolution* is its own
  loop — two round trips per reference in the executor, wire calls in the worker — and a
  dangling reference leaves it by the skip path without ever reaching the instrumented write
  loop; the sentinel probe is a sandbox read per recorded tree and returns before that loop
  when the set is unchanged; the worker's unanswered-use scan pages over the wire before
  provisioning. Each reports now. So does provisioning itself, between its own steps rather
  than only on return — the credentials resolved, the session lock taken (behind, at worst,
  another goroutine's checkpoint capture), the sandbox up — which was the largest healthy
  pause of all sitting under the wedge bound as one interval.
- **A budget under one step loops rather than degrades.** The knob's documentation promised
  "a cancelled item that is reclaimed and re-run, not a failed session", which is false when
  the re-run is deterministic: every reclaim cancels at the same place and no error ever
  reaches the session. Both binaries now floor a configured budget, and the documentation
  states the loop instead.
- **The ownership proof was a read, not a lock.** `queue.Assert` proved ownership at the
  instant it ran and then let the transaction commit behind it — and the stalled claimant is
  precisely the one settling with nothing renewing its lease. It takes the row `FOR UPDATE`
  now; `Claim` skips locked rows, so a reclaim waits for the settlement instead of racing it.
  What the lock cannot cover is stated rather than papered over: a settlement slower than the
  lease's remainder, and a call that never returns to settle at all.
- **A stall with nothing left unanswered left the item live.** The settlement scheduled the
  `model_turn` and kept the row `active`, so the turn's own follow-on `tool_exec` hit the
  live-item dedupe and the session sat still until the abandoned lease lapsed. It completes
  the item now — nothing unanswered means nothing for a reclaim to do. The same round
  corrected the fault log, which asserted "its results were not committed" on the path that
  had just committed them, and kept the run error that the stall branch had been dropping.
- **Refuted, with evidence:** that the change lets a stalled item's already-committed
  `session.error` rows contradict "nothing commits" — the per-repository clone error is
  appended outside any settlement and always was, exactly as a lease lost at that moment
  would leave it (D4 now says so).

A third round found four more, all of them the same lesson a third time — a report placed at
the end of something that is itself a loop:

- **The floor was exactly the cap, and a tool at its cap answers after it.** Both sandbox
  backends wait a kill grace past a command's deadline before giving up on it, and the result
  still has to come back, so a budget of exactly `toolset.MaxTimeout` would cancel a healthy
  timed-out `bash` moments before it answered — and its use, never answered, would take the
  same path on every reclaim. The floor is that cap plus a minute.
- **The unchanged-set probe is a loop.** `skills.SentinelMatches` reads one file per recorded
  skill, and the API admits sessions of up to 500 skills, so the single report after the probe
  covered a pass that a legal budget can lose to. The reads report as they land, through a
  wrapper around the read function the helper already takes.
- **The worker's event scan pages.** Its report landed after the auto-pager had walked every
  page; a turn wide enough to span several spent all of those round trips inside one silent
  step. It reports per event now, so the silent interval is one page.
- **The lease-TTL flake was left in a third test.** Two of the three keeper tests moved to a
  1.5s TTL; `TestKeepLeaseRenewsWhileHeld` kept the 600ms one whose 400ms renewal bound had
  just reddened a gate run. It moved too.

A fourth round, on the branch as a whole, found the same shape once more — a diagnosis kept
in the rarer case and dropped in the common one — plus five smaller things:

- **The stall report could not name the tool that wedged.** The branch had taken care to
  carry the *setup* error through a stall (the diagnosis when nothing had started yet) while
  overwriting the *tool* fault, which is the ordinary case and the only place the wedged
  tool's name and `tool_use` id are written down. Whichever the run returned now rides along.
- **Four of the executor's stall tests kept the 600ms lease TTL** the queue's had just left
  behind — in a PR whose subject is removing a flake class. They moved to 1.5s.
- Smaller: `Assert`'s doc now says the lock lasts as long as the *caller's transaction* and
  is a bare read when handed a pool; `provisionSandbox` no longer carries a nil-progress guard
  its eight siblings lack (the tests pass a no-op); the sentinel skip's own report went away
  as redundant with the caller's; `report`'s comment no longer states the tool_exec lane's
  commit rule as if it held for the three lanes that discard; and the worker tells a malformed
  `WORKER_STALL_TIMEOUT` apart from a negative one, as the executor already did.
- **Refuted, with evidence:** that wrapping a stall as `lease keeper: %w` in the web, MCP and
  harvest lanes makes it indistinguishable from a lost lease — the wrapped text still reads
  `queue: work item stalled` rather than `queue: work item lease lost`, and `errors.Is` sees
  through the wrap either way.

A fifth round, after the rebase onto plan 29's MCP call lane and #399's renewal, found the
guard's own blind spots — three places where the floor or the reporting stopped short of the
thing it was supposed to cover, and one where the fix contradicted itself:

- **The floor was measured against the wrong step.** It compared a configured budget with
  `toolset.MaxTimeout` alone, but `EXECUTOR_REPO_CLONE_TIMEOUT` is a sibling knob with no
  ceiling of its own, and one clone is a single silent interval of exactly its length. A
  monorepo deployment setting it to 45 minutes and leaving the 30-minute default rebuilt the
  loop the floor exists to prevent — every reclaim cancelling the same clone at the same
  point, a `session.error` every half hour and the repository never mounted. The floor
  follows the longest step the binary can name now.
- **The one guard with no test.** The sign and floor checks were written out twice, verbatim,
  in two `main` packages the coverage gate excludes and that hold no test files. They are one
  helper in `internal/toolset` now, tested where a main package cannot be, and the two
  binaries cannot drift apart.
- **Two steps were counted as one, three times.** The BYOC worker reported only after a tool
  had run *and* its result had been posted, so a full-length `bash` and a slow wire round trip
  shared one interval that the floor does not cover — the run cancelled after its side
  effects and before its answer, and the reclaim running the command again. A materialization
  pass reported per item but not before the sentinel write behind the last one, so a 500 MB
  mount and a slow write shared an interval, and a pass cut between them writes no sentinel
  and repeats forever. And a checkpoint restore — fetch, validate, ship, extract — was one
  silent stretch whose size cap an operator may raise with no relation to the budget.
- **Detection rode the wrong clock.** The stall check shares the renewal ticker, so a lease
  far longer than the budget stretched detection with it: at a three-hour TTL the first check
  came an hour in, and this consumer runs one item at a time. The tick is the shorter of the
  two now, and a test pins both that and the check's position *before* the renewal — an
  ordering nothing else would have failed on.
- **The fix contradicted itself in two lanes.** The `tool_exec` lane commits what already
  answered because a spent side effect must not be spent twice; the web and MCP lanes
  discarded, on a rationale ("re-derivable work") that fits a discovery and does not fit a
  call someone was billed for or one that wrote to a third party's system. Both commit now,
  handing this item back for what is left rather than enqueuing a second one the live-item
  dedupe would swallow. Harvest still discards, for a different reason: half a snapshot is
  not a snapshot.
- Smaller: a settling append that fails on the stall path no longer drops the stall sentinel
  and the wedged tool's name; the copy-pasted budget rationale in the two MCP passes is
  written once.
- **Refuted, with evidence:** that abandoning the lease while the container's command runs is
  a new defect — it is the change's stated cost, in the changelog's "what this deliberately
  does not do" and in #396, and the alternative it replaces is an item nobody can ever
  recover. And that the silence tracker is a third re-implementation to be shared — the BYOC
  worker is wire-only and imports no `internal/queue` in production code, so its heartbeat
  cannot use the keeper's; `provider.StallGuard` sits a layer below both and guards a stream
  rather than a work item.

A sixth round, on the fifth's own fixes, found that half of them stopped one step short —
and both reviewers, independently, found the same first one:

- **The floor guarded only the budget an operator typed.** The check ran when
  `EXECUTOR_STALL_TIMEOUT` was set and never otherwise, so raising
  `EXECUTOR_REPO_CLONE_TIMEOUT` alone — which is the way this actually happens, since nobody
  raising a clone timeout for a monorepo thinks to touch a knob about stalls — left the 30m
  default in place under a 45m clone. That is the exact scenario the round-five commit
  message said was now prevented, which made the message an overclaim as well as the code a
  gap. The default is checked now, and startup is refused until the two agree.
- **Three more pairs were hiding behind one report.** A repository's presence probe and its
  credential decrypt sat ahead of the clone the floor is *measured against*, so the interval
  the floor guards was never the interval that existed. A checkpoint restore's extraction
  shared an interval with the marker update behind it — and a pass cancelled there leaves the
  marker `ready`, so the reclaim reaps the sandbox and restores from zero, forever. The
  worker's session-liveness read shared one with its paging scan, two wire round trips before
  a tool is ever reached.
- **The two new partial commits dropped their diagnosis.** The `tool_exec` lane had just been
  taught to keep the stall sentinel and the wedged tool's name through a failing settlement;
  the web and MCP lanes, which had only just learned to commit at all, had not.
- **Accepted rather than fixed, and written down:** the stall check and the renewal share the
  keeper's goroutine, so a renewal blocked on a stalled database delays the next check by
  however long it blocks. That is bounded by what the lease has left and self-limiting — the
  blocked attempt either times out, which cancels the holder anyway, or returns to a tick
  already buffered and checks at once — and the outcome in that window is a cancelled holder
  either way. A second goroutine would close it and is not worth the synchronisation; the
  keeper's documentation states the cost rather than leaving it to be discovered.

A seventh round, on the sixth's, found two — and again both reviewers landed independently on
the same one, which is again the one that mattered:

- **`cmp.Or` cannot keep two things.** The sixth round taught the web and MCP lanes to carry
  the stall sentinel and the cut-short call through a failing settlement, and spelled it
  `cmp.Or(faultErr, kerr)` — which *chooses*. A stall usually cancels a call in flight, so a
  cause usually exists, so the sentinel usually lost: `errors.Is(err, queue.ErrWorkStalled)`
  went quietly false in exactly the case it was added for, and the round-six entry above,
  which claimed the parity, was wrong when written. All three settling lanes now fold through
  one `stallFault` helper that keeps both, and a test pins the property rather than the
  spelling.
- **The floor's own arithmetic could invert it.** `StallFloor` added its minute without
  checking, and `time.ParseDuration` accepts every duration up to the largest int64 of
  nanoseconds — so a clone budget within a minute of that wrapped the sum negative, and a
  negative floor is one every budget clears. The guard would not have failed loudly; it would
  have read as satisfied while the default went on cancelling the step. It saturates now.
  Unreachable in any real deployment, and repaired anyway: a guard that inverts under its own
  input is a different class of defect from one that is merely absent.
- **And the refusal nobody could test.** The sixth round's default-side check was written
  inline in `cmd/executor`, outside the coverage gate — so the plan and the changelog, which
  both said the refusals lived in a tested helper, had become untrue in the same commit that
  added it. It is `toolset.CheckStallDefault` now, tested there, and the sentence is true
  again.

**Evidence.** Every guard and reporting path was mutated against its test: with the
executor's stall budget unwired the wedged-tool test hangs to its own 15-second alarm; with
the worker's guard disabled the worker holds its item past the same alarm; dropping either
lane's per-tool reports cuts a healthy thirty-tool run short; routing a stall back through
the lease-lost branch loses the answered result; dropping the per-item reports collapses
each materialization, harvest, web and MCP count to its pass boundaries; unlocking the
ownership proof lets a second claimant take an item its holder is still settling; and
removing the resolution, sentinel, pre-scan or provisioning reports drops each of the two
processes' counts by exactly the steps they cover. The fifth round's guards were measured the
same way: with the tick left riding the lease's third a 400ms budget under a 30s lease goes
undetected past five seconds; with the stall check moved after the renewal the wedged item's
lease is bought once more; with either the web or the MCP stall routed back through the
discard the call that had answered is lost; and dropping the worker's run/post split, either
materialization boundary or the files probe's report takes each count down by exactly one. The
sixth round's four report placements answer the same way — the pre-clone and post-credential
reports, the one after a checkpoint's extraction, and the worker's pre-scan boundary — and its
floor was measured by running the binary: a 45m clone budget with the stall knob unset is
refused by name, 29m30s is refused against the 30m default by half a minute, 20m is accepted,
and a deployment that sets nothing still starts. The seventh round's two are the sharpest of
the set, each mutation restoring the exact code a reviewer had objected to: spelling the fold
`cmp.Or` again turns `errors.Is(err, ErrWorkStalled)` false on an error that names the wedged
call, and dropping the floor's saturation makes `StallFloor` of a near-maximum step return
*negative* — whereupon both the typed-budget and default-budget refusals silently become
acceptances. The binary answers to match: a 292-year clone budget is now refused rather than
started, and the eight earlier probes are unchanged. The suite was observed failing in each
case before the mutation was reverted.

## A refutation of #392 that both reviewers refuted, 2026-08-14

A **review-hardening record**: the first version of the #392 fix argued the issue had no
defect behind it, and shipped no production change. Both reviewers independently proved
that argument wrong, and the PR became a real fix. The defect and its repair are the
changelog entry; what belongs here is how a confidently-argued refutation survived its
author and died at review.

**The claim.** [#392](https://github.com/OpenSDLC-Dev/managed-agent-platform/issues/392)
was filed — by this session — on one failure of `TestLongTimeToFirstTokenKeepsLease` under
full-suite load, reasoning that a lease genuinely taken by another brain and an extension
whose round trip merely did not finish are indistinguishable at that call site. The first
attempt at the issue rejected it on the keeper's own arithmetic: renewals tick at `ttl/3`
and each is bounded at `ttl - ttl/3`, so an attempt that exhausts its budget began a third
of a lease in and ran to the end of it — *"by the time an extend times out, the lease
really has lapsed"*. The keeper's existing comment said the same, which made the claim feel
confirmed rather than merely repeated. The proposed change was to widen the test's margin
and record the keeper as correct.

**Why it was wrong.** The arithmetic holds only for a punctual tick. A `time.Ticker`
buffers one tick and drops the rest, so a renewal that outlasts an interval is followed by
a tick *already waiting*, and the next attempt starts at once with a budget computed as
though it had not — landing its deadline inside the lease the slow renewal had just bought.
The invariant fails on every tick after the first slow one, which is exactly the loaded-host
condition the issue was filed under.

**How it was established, by three independent routes.** The Codex reviewer produced the
counterexample by construction (High). The verifier, dispatched against the same commit and
knowing nothing of that finding, reached FAIL by two further routes: a simulation of the
loop, and the real keeper against real Postgres, failing 3/3 once the contention window was
widened. This session then reproduced it with queued `SELECT … FOR UPDATE` row locks, which
fails against `main`'s keeper with the issue's own error string and passes with the fix.

**A negative result that mattered.** The first version of that reproduction passed 6/6
against the *buggy* keeper — the second lock raced the second renewal instead of queueing
behind it, so the bug had a window to escape through. A reproduction is only evidence once
it has been made to fail against the unfixed code. The version that replaced it bought its
ordering with sleeps, and Codex pointed out the remaining hole: on a slow enough host the
intended queue never forms, and the test does not fail — it silently stops testing. Both
orderings are now *observed* before the next step runs, a lock only once its goroutine
reports the grant and a queued renewal only once Postgres reports a backend waiting on a
lock, leaving sleeps to decide how long a lock is held and never who gets the row.

**A second refutation, this one the reviewer's.** Attacking the fix, Codex called the
anchor wrong: `bought` is stamped when `Extend` *returns*, later than the instant the
database bought the lease, so a budget can outlast the real lease. The observation is
exactly right; the conclusion drawn from it — anchor before the call instead — is
backwards, because the two directions are not symmetric. Anchoring late overstates the
lease, and an attempt that runs past an expiry it cannot see still cannot commit the turn:
settlement happens only once `Close` reports the keeper healthy, and `Complete`/`Requeue`
carry the lease as proof. (The overdue `Extend` itself may succeed — its guard matches the
timestamp it is replacing, not the wall clock, so an item nobody reclaimed is simply
re-extended. The first draft of this paragraph said otherwise, and the same reviewer caught
it.) Anchoring early understates it, and an
attempt then times out while the lease is still live — which is #392 itself. Applying the
suggestion and running the reproduction fails it 2/2 with *"the keeper abandoned a lease it
still held"*, the same signature `main` produces. It is recorded here because the code now
reads like an oversight and will attract the same correction again.

**What was not done.** The original 250ms flake was never reproduced (CPU saturation, six
runs; database contention, eight runs). The test's margin was therefore left exactly as it
was: the diagnosis that justified widening it — a merely tight test over a correct keeper —
is the diagnosis that turned out to be false, and widening a test after fixing the
mechanism it was pointing at only costs sensitivity. If it recurs, that is new evidence.

**What the fix does not cover, and the third reviewer who said so.** The GitHub Codex bot,
reviewing the same commit, raised a *different* mechanism: an `Extend` whose `UPDATE`
commits while the client's deadline fires renews a lease the caller never observes, so a
timeout still discards a turn whose row is in fact leased. It is right, and the measured
budget does not close it — the budget makes a timeout mean "this attempt outlived the lease
it was racing", which is safe, not "the item is free", which would be certain. Split out as
[#400](https://github.com/OpenSDLC-Dev/managed-agent-platform/issues/400) rather than
stretched into this PR: it is unobserved, and closing it means changing the keeper's
ownership protocol, not its arithmetic.

**The retry remains rejected, for a narrower reason than first written.** An extend that
fails *fast* — an exhausted pool, a reset connection — likewise returns while the lease is
live, and the keeper still kills the turn. The first draft called a naive retry *worse*
than nothing; the verifier corrected this, and it is right: `internal/brain/brain.go`
treats every keeper error identically, so the outcome would be unchanged, not worse. The
real constraint is that `Extend` identifies the claimant by the lease timestamp it replaces
(`WHERE … lease_expires_at = $2`) and updates `item.Lease` only on success, so a retry
after an ambiguous completion would present a stale timestamp and be told, wrongly, that
the lease was lost.

**And resynchronising is not the way out, though this record first said it was.** The
sentence that stood here told a future implementer to resynchronise the lease value before
retrying, while the current lease is still live. Triaging #400 showed that recipe is not
merely insufficient but dangerous, so it is corrected rather than left to be followed.
`Claim` reclaims an expired-active row **without** reassigning the id
(`internal/queue/queue.go:209-241`); only `Poll` rotates the identity (`queue.go:352`), so
#62's "every re-hand-out mints a fresh `work_` id" covers the BYOC wire lifecycle, not the
internal claim path that the brain and executor actually use. No migration adds an owner or
generation column, and `Extend`'s proof is a bare timestamp. So after an ambiguous
completion the row reads identically — `active`, with a future expiry — whether this
holder's own `UPDATE` committed or a rival reclaimed the item. Adopting the expiry found
there would let the adopting holder's next `Extend` *and its settlement* both match and
succeed, so two brains would believe they owned one item and the loser's settlement would
stop rolling back: a correctness bug where today there is only a wasted turn. The
live-lease guard does not save it, a rival's fresh lease being live by definition.

What #400 inherits is therefore a real fencing token — an owner or generation identity
threaded through `Claim`/`Extend`/`Complete`/`Requeue` — which is why it is triaged as
needing a plan, and why it stays unbuilt while the race remains unobserved.
[Plan 88](#plan-88--committed-lease-renewal) records the subsequent reproduction and fix.

---

## The docker wrapper's no-state rule, narrowed rather than kept (#390), 2026-08-13

A decision this repo made deliberately, recorded as a property in
[docs/history/2026-07.md](./history/2026-07.md) § *"`internal/sandbox` — the hands"*, and
reversed here in one specific direction. It is written down because the reversal is not
visible from the diff: the code it changes is four lines, and the reasoning it overturns
is a paragraph somewhere else.

**What was decided.** The docker exec wrapper keeps **no state inside the container**. The
stated reason: the first design's marker "let a command forge a timeout it never hit or
erase one it did" — the same section's review list names it the `/tmp` marker. A test
pinned it, asserting the wrapper's script
mentioned no writable path at all. Everything the sandbox knew about a command's deadline
came from outside: two probes of the command's process, run against the daemon on Exec's
own clock.

**What broke it.** [#390](https://github.com/OpenSDLC-Dev/managed-agent-platform/issues/390).
What was *observed* is one run of `TestShell/TimeoutDoesNotKillTheSession` reporting
`TimedOut=false` beside `ExitCode:137`, and taking 135 seconds for a command with a
one-second deadline. What is *inferred*, and stated in the issue as a hypothesis nobody has
reproduced under load, is the mechanism: the two probes each keep their own clock, and on a
loaded host they are scheduled after the watchdog's kill has landed, so the daemon answers
— correctly — that the process is gone, both terms come back false, and a genuine timeout
reads as an ordinary 137. The fix does not depend on that inference being the whole story.
It removes the dependence on probe scheduling altogether, which is why it was preferred to
tuning the probes: any cause that leaves both probes answering late is covered by a witness
that does not consult a clock.

**Why the reversal holds where the first design did not.** The first design used the mark
*as the evidence*, so erasing it hid a real timeout — the objection was exact and it was
right. Here the mark is one OR-term beside two host-measured ones, and the structure is
what makes it safe:

- **Forging it** requires also exiting 137, and buys a tenant a `TimedOut` label on its own
  tool call. It cannot extend a deadline, reach another session, or suppress anything.
- **Erasing it** returns the classification to the probes — precisely where this backend
  stood before the mark existed. This is the **residual limitation**, and it is not the
  same as harmless: a command can read `$3` out of its watchdog's argv in `/proc` and
  pre-create the directory so the `mkdir` fails `EEXIST`, or delete it before the daemon is
  asked, and its own punctual timeout then reads as a plain SIGKILL again. The honest claim
  is that suppression costs *that command* its timeout label and restores the pre-fix
  behaviour — not that erasure cannot hide a timeout. The mark repairs a **race** (probes
  scheduled late under load); against a command hostile to its own label it is best
  effort, which is the same standing the watchdog itself has always had.
- **`overran`** — the term that carries the deadline's actual guarantee — never reads the
  mark at all, so the guarantee is still measured entirely from outside the container, and
  no amount of mark tampering lets a command outlive its deadline or go unkilled.

Every term only ever *adds* a timeout, which is the property that lets in-container state
be weighed at all, and it is the same argument the Kubernetes backend already made when
[#95](https://github.com/OpenSDLC-Dev/managed-agent-platform/issues/95) and
[#110](https://github.com/OpenSDLC-Dev/managed-agent-platform/issues/110) cost it the same
classification. That backend's own comment noted the mark was "the thing docker keeps out
of its container on purpose"; that sentence is now out of date, and this section is why.

**What was not reversed.** The deadline is still enforced from outside, on Exec's clock,
because the watchdog is a process the command can kill. The wrapper still bakes no
writable path into its script — the state path arrives as argv, random per exec, so a
tenant cannot pre-create a mark for an exec that has not started. And the test that pinned
the old rule was not deleted: it was rewritten to pin the narrowed one, that the mark is
the *only* write the wrapper makes. A change that had merely stopped tripping the old
assertion — the mark's path is passed in rather than written in the script, so the original
string check would have gone on passing — would have left the repo with a documented rule
its code no longer followed.

**Alternative considered and rejected.** The issue itself proposed the cheaper fix: have
the pre-deadline probe read a "process gone" answer that arrives *after* the deadline as a
timeout, since it cannot then distinguish a command the watchdog killed from one that
finished early. It needs no container state at all. It was rejected because it trades one
misclassification for another under the same load: a command that exits early and leaves a
straggler holding the exec's output stream — `sleep 300 & echo started`, an ordinary agent
pattern, pinned by `TestAStragglerHoldingTheStreamIsNotTheCommand` — would start reading as
a timeout on exactly the loaded hosts this fixes. The mark leaves that command alone,
because the watchdog re-checks `kill -0` and never marks a command that is already gone.
Positive evidence beats a widened guess.

---

## Management-key inferences settled against the live console (#389) — three of five went against us, 2026-08-13

Plan 32 shipped with five INFERRED entries in docs/DIVERGENCES.md: behaviours the
2026-08-13 recording never probed, where this platform had to choose. #389 existed
to settle them against the real console, and it did — from the console's own page
context, the way the original recording was made. Probe keys were created for the
run and all archived afterwards; every `sk-ant-…` was redacted at capture time to
prefix-and-length, so no key material entered this repository, its issues, or its
commits.

**All five are now resolved, and three of them were resolved against us.** The
registry's INFERRED section loses all five entries — not because they were
confirmed, but because there is nothing left to infer and, after this change,
nothing left to diverge on.

| Inference | The reference's answer | Us, before |
|---|---|---|
| Is `archived` terminal? | `400 "Archived API keys cannot be updated."` | matched |
| Is re-archiving idempotent? | **`400`** — the same refusal | 200 no-op |
| Can a lapsed key be re-activated? | `400 "Expired API keys can only be deleted, not renamed or reactivated."` | matched |
| Is `"expires_at": null` accepted on create? | `200`, `expires_at: null` | matched |
| How does a *disabled* key past its expiry render? | **`expired`** | `inactive` |
| Is a past `expires_at` accepted on create? | **`200`**, born `expired` | `400` |

Two further divergences surfaced that were never registered because nobody
suspected them. The reference's expired-key refusal states its own rule — an
expired key *"can only be deleted, not renamed or reactivated"* — so **archiving
is the only operation a lapsed key admits**, where we had permitted the disable
and the rename too, on the argument that cleanup must not depend on the clock.
And an **empty patch** (`{}`) answers 200 with the unchanged resource, where we
answered `400 "at least one of status, name is required"`. ("Deleted" in that
message means `status: archived`; there is no DELETE verb — that route answers
405, as does a single-key GET.)

That 200 is a *live* row's answer, and the first review of the change caught the
gap it left. The tests asserted `{}` was refused on archived and on lapsed rows —
which is what the code does, the state guards running ahead of any shape check —
but neither shape had been probed, so an assertion about the reference rested on
nothing. Both were then measured rather than reasoned about: `{}` on an archived
key returns `400 "Archived API keys cannot be updated."`, and `{}` on a key minted
with a past `expires_at` — lapsed but not archived — returns `400 "Expired API
keys can only be deleted, not renamed or reactivated."` Both match what shipped.
The reviewer's finding was that a test could pass against a weaker implementation;
the more useful answer was that the test had been pinning an unmeasured claim, in
a change whose whole point was to stop doing that.

A third fact fell out of the same run and is now pinned in code: **`archived`
outranks `expired`** in the rendering. A key archived after its expiry had
already passed reads `archived`, not `expired`.

**The uncomfortable one.** Our original implementation refused *every* patch to an
archived row — exactly what the reference does. Three reviewers converged on that
as a defect in round 1 of #388, arguing that a retried Delete should not error,
and we changed it to a succeeding no-op. The reasoning was sound in the abstract
and wrong about this API. That is the fourth time in this plan's history that a
fix introduced the next round's finding, and the first time the finder was the
reference itself rather than a reviewer. It is also the cleanest argument in the
repository for CLAUDE.md's rule that a wire shape is never guessed: every one of
these six answers was cheap to obtain and three of them were unguessable.

What landed with this record: the derived-status precedence, the archived guard
widened to refuse everything, the lapsed guard narrowed to permit only archiving,
the past-`expires_at` refusal dropped along with the database-clock guard that
enforced it, and the empty-patch refusal dropped. The DIVERGENCES entries and
docs/self-hosted-security.md §10 are corrected in the same PR, and the plan-32
acceptance record below carries a pointer saying which of its observations the
code has since moved away from.

## Management API keys (plan 32, #378) — archived 2026-08-13, all three slices delivered (#385, #388, #391)

The slice that plan 31 could not ship. Its issuance surface was gated on a live
observation of the reference console's key-management dialect, which needed an
authenticated Anthropic console account; plan 31 declined to invent the dialect and
moved the work to #378 with the recording it needed written down. That recording
was made on 2026-08-13 (transcripts in #378's comments) and this plan is what it
bought.

- **Slice 1 — the lifecycle in the schema, no new surface** (#385). Migration 0024:
  `status` replacing `revoked_at`, plus `expires_at`, `partial_key_hint` and
  `created_by`, with `api_keys_one_live` **dropped** and a narrower
  `api_keys_one_live_unissued` created in its place — keyed on `created_by IS
  NULL`, so console-issued keys may share a name as the reference allows. `authenticate`
  gained its expiry check **in the query**, against the database's clock. Nothing
  observable changed for an existing deployment, which is what the green gate
  proved. Two defects were found and fixed in review rather than shipped: the
  key-masking rule anchored on the value's *last separator*, which for base64url —
  whose alphabet contains `-` — published most of a minted key against an unsalted
  hash; and `EnsureAPIKey` adopted an existing row without clearing `created_by` or
  `expires_at`, which would have put the bootstrap key outside its own uniqueness
  index and let the process boot over a credential `authenticate` already refused.
- **Slice 2 — the console surface** (#388). Three admin-gated routes under
  `/api/console/organizations/{org}/workspaces/{workspace}/api_keys`: issue
  (resource plus `raw_key`), list (a bare JSON array, archived rows included),
  update status or name. Five CONFIRMED and five INFERRED DIVERGENCES entries, the
  inferences tracked by #389. Its four review rounds are recorded two sections
  below.
- **Slice 3 — docs and acceptance** (#391). §10 of
  [docs/self-hosted-security.md](./self-hosted-security.md), and the acceptance run
  recorded immediately below.

## Management API keys (plan 32, #378) — acceptance against real Casdoor tokens and the real `ant` CLI (run 2026-08-13) — ✅ passed

Plan 32's slice-3 criterion, quoted rather than paraphrased: *"an acceptance run
that issues a key over the console API, drives `/v1` with it, disables it and is
refused, re-enables it, archives it and is refused again"*. Every step below is
that chain, driven over real HTTP against the shipped `deploy/compose` stack with
`--profile iam`, on a database Casdoor had never seeded. **31 assertions, 0
failures.** No manual database edits: every operator action is an HTTP call.

> **Parts of the record below no longer describe the code**, and are left standing
> because this is the record of a run rather than a description of the system.
> #389 later measured the reference and moved us. Two observations the run made
> are now reversed: a repeated archive answers **400** rather than 200, and a past
> `expires_at` is **accepted** rather than refused with *"expires_at must be in the
> future"*. Two refusal messages quoted verbatim below are no longer the ones the
> code emits — *"is archived, which is permanent; use "inactive" for a disable you
> can undo"* and *"expired at its expires_at and cannot be re-activated; issue a
> new key"*. And one rule tightened in a direction the run never probed: a lapsed
> key now admits **archiving alone**, where the rationale recorded below — that
> cleanup must not depend on the clock — had also been read as licensing the
> disable and the rename. The section immediately above has the detail.

**The tokens are real.** The seeded application carries `authorization_code` and
`refresh_token` and no password grant, so the run scripts the full
authorization-code + PKCE exchange against Casdoor's own OP endpoints, as plan 31's
acceptance did. Both tokens decode as the platform requires — `iss` byte-equal to
`IDENTITY_OIDC_ISSUER`, `aud=["map-console-dev"]`, and
`groups=["map/platform-admins"]` / `["map/platform-read"]`.

- **The machine lane is untouched and the human lane is live.** `GET /v1/agents`
  answers **200** to both `x-api-key` and the admin's Casdoor token.
- **The surface is admin-only.** Viewer LIST → **403**
  `{"message":"this route requires the admin role","type":"permission_error"}`;
  viewer ISSUE → **403**. Admin LIST → **200**, and the body is a **bare array**,
  not an envelope.
- **An admin issues a key.** The response carried the whole resource plus a
  `raw_key` of 56 characters behind `sk-map-api01-`, hint
  `sk-map-api01-f9x...nM7Q`, and a `created_by` that is the admin's own principal —
  `{"id":"principal_jx3rwe9a1sacy8yhfh4mv9z6","type":"principal"}`. The audit trail
  names the human, which is the reason the identity lane exists. (This step and the
  agent create below asserted on the returned resource rather than the status line,
  so their success is transcript-proven and their `200` is code-backed. Every other
  code quoted in this record was captured with `-w '%{http_code}'`, except the
  `401`s in the `ant` paragraph, which are the CLI's own printed error output —
  verbatim in its transcripts, just not `-w`'s.)
- **The issued key drives `/v1`.** `GET /v1/agents` → **200**, and `POST /v1/agents`
  minted `agent_thm8jh8c862tymp57ce41k44`. A read and a mutation, on a credential no
  operator seeded.
- **Disable is reversible.** `{"status":"inactive"}` → **200**, and the key is then
  **401** on `/v1` (`invalid x-api-key`). `{"status":"active"}` → **200**, and it is
  **200** on `/v1` again. This is the sequence the round-3 review found a hole in;
  it now behaves as documented end to end.
- **Archive is permanent.** `{"status":"archived"}` → **200**, `/v1` → **401**.
  Un-archiving → **400** *"is archived, which is permanent; use "inactive" for a
  disable you can undo"*; `inactive` → **400**; renaming → **400**; **re-archiving
  → 200**, still rendering `archived` — the idempotent retry, not an error about a
  state that already holds.
- **The env-var-managed key is listed but not the console's to change.**
  `{"status":"inactive"}` on the `CONTROLPLANE_API_KEY` row → **400** *"is managed
  by CONTROLPLANE_API_KEY; rotate it by restarting the control plane with a new
  value"*, and that key still authenticates afterwards.
- **Expiry is the caller's, and the database's clock enforces it.** A past
  `expires_at` → **400** *"expires_at must be in the future"*. A key minted with
  `expires_at` 45 seconds out worked while live, was **401** on `/v1` once it
  lapsed, listed as **`expired`** (derived, never written), refused re-activation
  → **400** *"expired at its expires_at and cannot be re-activated; issue a new
  key"* — and **archiving it still succeeded**, because cleanup must not depend on
  the clock.
- **The listing never carries a secret.** Five rows including archived and expired
  ones; zero occurrences of `raw_key` or of any `sk-map-api01-` value; only masked
  hints. Two rows share the name `acceptance-runner` and two share `short-lived` —
  residue of an earlier partial run, and an unplanned demonstration that live keys
  may share a name, which is exactly what `api_keys_one_live_unissued` was narrowed
  to permit.
- **A real `ant` authenticates with it.** `ant` 1.21.0, built from the read-only
  `anthropic-cli` checkout, across **three** console-issued keys — one per run, each
  archived at the end, so no run inherited another's credential. On the first
  (`apikey_9grz…`), `ant beta:agents list --base-url http://127.0.0.1:8080` returned
  the agent JSON at exit **0**, and archiving that key over the console API made the
  same command fail with `401 … {"message":"invalid x-api-key",
  "type":"authentication_error"}`. On the second (`apikey_wz3a…`), the full
  reversibility ran against `beta:agents list`: disabled → 401, re-enabled →
  succeeded, archived → 401 for good. On the third (`apikey_nhx5…`), `ant
  beta:agents create --name plan32-ant-created --model 'id: claude-sonnet-5'` minted
  `agent_mmcr66adag155sty2ta2szrf` at exit **0** — the mutation, so the CLI is not
  merely reading. The whole lifecycle observed through the reference client rather
  than through curl.
- **One property measured because §10 asserts it.** With `IDENTITY_MODE=oidc`
  live, the management `x-api-key` still reaches the admin-gated routes — LIST
  **200**, ISSUE **200** — because `requireRole` binds the human lane only. The
  minted row's `created_by` is then
  `{"id":"apikey_m9p5qs6wggbgypyb87d95397","type":"api_key"}`: the issuing key's
  row id, typed from its own prefix. So "a management key can mint management
  keys" is a measured fact rather than a reading of the code, and §10 says so
  where an operator will meet it.

Machine state: the stack ran under its own compose project (`map-accept32`) and was
torn down with `--profile iam down -v`, volumes included. The three containers
predating the run (`managed-agent-console`, `kind-control-plane`, and an exited
jaeger) were left untouched, and `docker ps -a` afterwards showed exactly those
three.

## Management API keys (plan 32, #378) — slice 2's four review rounds: two defects the fixes created, and three findings refuted, 2026-08-13

Worth recording because of *where* the defects came from: the two that mattered
were not in the original implementation. Each was introduced by a fix for the
previous round's finding, which is the failure mode a single review pass cannot
see.

**Round 1 → the archived-resurrection defect.** Making `archived` terminal was
correct and is now an INFERRED divergence. The implementation of it refused *every*
patch to an archived row, which broke the idempotent retry: an operator repeating a
Delete got a 400 that both errored on a state already holding and advised
`inactive`, the state they had just declined. Three reviewers reached it
independently, which is what the contemporaneous reply on #388 records: the Codex
CLI pass, this repo's `verifier` subagent, and then the Codex GitHub bot raising it
a third time on the same diff. The fix lets a repeated archive fall through to a
no-op write, as `RevokeEnvironmentKey` already did for the same reason.

**Round 3 → the lapsed guard was reachable around.** The refusal to re-activate a
lapsed key was itself added in round 2, and it computed its condition with the same
SQL the *rendering* uses — including a `status = 'active'` conjunct. The two
expressions answer different questions. The rendering asks "does this row currently
show expired" and ands in the status deliberately, so a disabled key reports the
operator's action rather than the clock; the guard has to ask "would activating
this row produce a dead key", which the current status has nothing to do with. So
the guard was reachable around by the sequence an operator actually performs:
disable, forget, re-enable after the expiry passes — answering **200** with
`status: "expired"`, verbatim the answer-shape the refusal existed to eliminate.
CodeRabbit and the verifier found it independently; the verifier then reproduced it
against a real Postgres, and after the fix confirmed the pinning test can fail by
restoring the conjunct in a throwaway copy. Eleven further orderings and body
combinations were driven against the fixed guard and none got around it.

Worse than that bug, and the reason the verifier called it a concern rather than a
note: the comment beside the guard said the refusal was "registered INFERRED beside
the archived one" and **no such entry existed**. A false claim that a divergence is
registered is worse than an unregistered one, because it tells the next reader the
checking has been done.

**Three findings refuted with evidence rather than "fixed".**

- CodeRabbit flagged a "future-dated August 13, 2026" reference. That is the date
  the recording was made, and the transcripts are on #378.
- It read the `ON CONFLICT` finding as environment-key rotation. Wrong subsystem:
  `environment_keys` issuance has no `ON CONFLICT` at all.
- It prescribed refusing to boot when `EnsureAPIKey` adopts a console-issued key.
  Declined: that strands the control plane behind a state only a direct database
  edit clears, and protects nobody — setting the variable at all requires the
  deployment access that could equally configure a fresh value. The adoption logs
  a warning naming the previous status instead — which **slice 2's round-4
  verification** drove directly (its verdict is a comment on
  [#388](https://github.com/OpenSDLC-Dev/managed-agent-platform/pull/388), where
  this provenance chain ends: no raw boot log of that measurement survives),
  booting a control plane over an archived
  console-issued value and reading `configured management key already existed as a
  console-issued key … previous_status=archived` out of its log, then booting over
  an archived env-var-managed value and finding no such line. That is the
  provenance: a verification run, not the acceptance run above, which never
  restarted a control plane and so could not have observed a boot-time adoption at
  all.

**One tracking gap, found by the verifier in round 4.** All five INFERRED entries
cross-linked #389 while the issue enumerated only four of them — someone working it
from its body would have closed it leaving two inferences unconfirmed. The issue
now enumerates all five, in six experiments.

**A note on the local gate.** Across this plan the verifier never obtained one
uninterrupted green `make verify` on this host, and said so rather than composing
silence: `internal/mcp` flaked in 6 of 8 executions (#380, measured this session
against the "~40%" in its title) and `internal/sandbox/shell` flaked once with a
signature that turned out to be worth its own issue (#390 — a genuine timeout
misclassification, not merely a slow test). Slice 3's own verification then turned
up a **third** signature on a run where the first two both passed:
`internal/brain`'s `TestLongTimeToFirstTokenKeepsLease` failed with
`lease keeper: queue: extend work_…: context deadline exceeded` at 153s of package
time and passed in 3.1s re-run alone (#392). Every one of the three packages was
byte-identical to `main`, every one passed alone, and CI was green on every merged
SHA — so the pattern is the host under full-suite load, not the changes. The
verdicts were composed from per-package results plus the coverage total plus CI
(90.81% on slice 3's run), and each verifier report labelled that composition
explicitly rather than reporting a green it had not obtained.

---

## Console SSO and RBAC (plan 31, #56) — slice 1's dependency decision: rejected alternatives, 2026-08-12

Plan 31's Scope decision 1 originally named `coreos/go-oidc` + `golang.org/x/oauth2`
as the verifier's foundation. Slice 1 overturned it, and the plan text is amended
in the same PR. What a changelog cannot hold is why the two alternatives lost, so
it is recorded here.

**Evaluated and rejected: `coreos/go-oidc`.** Two of the plan's own requirements
are unimplementable on it. Its `oidc.NewRemoteKeySet` caches until an unknown
`kid` forces a refetch and exposes no TTL, so a key the provider has *removed*
keeps verifying indefinitely — while the same plan's Architecture section requires
a minutes-order bound on exactly that. And `oidc.Config` carries a single
`ClientID`; the library's documented route to multi-audience or `azp` checking is
`SkipClientIDCheck: true` plus a hand-written audience policy. Between the two,
adopting it would have meant writing the security core anyway *and* carrying a new
module (which itself depends on go-jose and `x/oauth2`).

**Evaluated and rejected: hand-rolling compact-JWS and JWK parsing.** The
argument for it was attack surface — that linking a JOSE library puts an HMAC
verifier and a JWE decrypter in the binary, kept unreachable only by our
allowlist. That premise is false for this binary: `go list -deps ./cmd/controlplane`
already prints `github.com/go-jose/go-jose/v4` *and* its `/cipher` package,
reached through `internal/blob/gcs` → `cloud.google.com/go/storage` → grpc/xds →
`go-spiffe`. Hand-rolling would therefore have removed nothing from the binary
while adding roughly 250 statements of security-critical parsing. Positively,
go-jose closes algorithm confusion *structurally* rather than by discipline: the
allowlist is a required parameter of `jwt.ParseSigned`, so `alg:none` and HS256
are refused inside the parser before any key lookup.

**What the adopted route still leaves to us**, and therefore what slice 1's tests
pin: go-jose skips `exp` when the claim is absent and never checks `sub`, knows
nothing of `azp`, does not fetch or bound the lifetime of a key set, does not
bound an RSA modulus or require an odd exponent, does not parse `key_ops` at all,
and does not enforce a JWK's declared `alg` against the JWS header. One more is a
correctness trap rather than a gap: `jose.JSONWebKeySet` has no set-level
`UnmarshalJSON`, and `JSONWebKey.UnmarshalJSON` errors on any `kty` it cannot
build, so decoding a set whole would let one entry a provider is entitled to
publish (an X25519 encryption key, a future `kty`) fail the *entire* set and take
every signing key with it — a boot failure, then uniform 401s once the cache
expires. `parseKeySet` therefore decodes per entry and skips the unusable, as
RFC 7517 §5 directs.

**One deliberate extension of the plan's enumerated boot errors.** The plan lists
five startup rejections; slice 1 adds a sixth — setting
`IDENTITY_PROXY_HEADER`, `_ISSUER`, `_KEYS_URL` or `_ALGS` while
`IDENTITY_PROXY_PRESET=gcp-iap` fails startup rather than being ignored. Those
four variables *are* the verification parameters, and silently discarding an
operator's attempt to change them is not a warning-grade event.

---

## Console SSO and RBAC (plan 31, #56) — slice 1's security review: what was fixed, and the two findings refuted, 2026-08-12

The Codex security pass over `internal/identity` returned eight findings. Six were
confirmed against the source and fixed in the same PR; the changelog carries the
resulting behaviour. Recorded here is only what a changelog cannot hold — the two
findings **refuted with evidence** rather than fixed, so the next reviewer does not
re-raise them, and the one fix whose reasoning is a judgement call.

**Refuted: `azp` should be checked whenever present, and extra audiences should be
rejected.** The reviewer's reading is OIDC Core's SHOULD for `azp` and its
MUST-not-accept-untrusted-audiences rule. The implemented rule — `aud` must contain
the configured audience, and `azp` must equal it when `aud` names several — is the
plan's settled Scope text, and it is not weaker where it differs. A token whose
`aud` names this console *is* a token whose issuer named this console as an
audience; that is the authorization signal, and `azp` is advisory beside it.
Tightening to "`azp` must equal our audience whenever present" would break the
ordinary deployment where the audience is an API/resource identifier while `azp` is
the client id — Keycloak and Entra both emit exactly that shape. Rejecting a token
that additionally names a third-party audience protects that third party, not this
platform, and only after `azp` has already established the token was issued to us.
Revisit only with a real provider that motivates it, behind a config flag rather
than a silent tightening.

**Refuted: `key_ops` duplicates and `use`/`key_ops` inconsistency should be
rejected** (RFC 7517 §4.3's MUST-NOT-duplicate). `usableKey` already requires
`use ∈ {"", "sig"}` *and* `verify ∈ key_ops` when `key_ops` is present, and this
package has exactly one use for a key: verifying a signature. A duplicated
`"verify"`, or an extra `"encrypt"` alongside it, therefore authorizes nothing
further — the violation cannot change the decision. Enforcing it would add an
unbounded O(n²) scan over a provider-controlled list (`maxKeys` bounds the number
of keys, nothing bounds one key's `key_ops`), which is a denial-of-service seam
opened to enforce a producer-conformance rule with no consequence here.

**A judgement call, stated rather than buried: the `kid` is still logged.** The
review flagged writing an attacker-controlled `kid` to a Debug line. It is kept,
truncated to 64 bytes, at Debug only, because it is the single diagnostic that
answers "which key did the provider rotate to" when logins start failing; slog
escapes control bytes, and the truncation is what bounds the log-volume
amplification the reviewer was pointing at. Everything else the review named —
URL query strings and userinfo in logs and errors — is now redacted, including
inside transport errors, whose `*url.Error` quotes the URL verbatim (the fix wraps
the *cause*, so `errors.Is` still reaches `context.DeadlineExceeded`).

**A note for whoever reads the mutex code.** The panic-safety fix in `keySet.get`
is not defensive habit. `net/http` recovers a panicking handler per connection, so
a panic unwinding out of `get` while the cache mutex was held would leave the
process **alive** with every later authentication blocked forever on a lock nobody
can release. `TestGetReleasesTheMutexWhenTheFetchPanics` uses `TryLock` precisely
so the bug fails the suite instead of hanging it.

### The second review round: the claim-name reading, and three go-jose boundaries

The Claude reviewer (Opus 5) and a Codex re-review of the fixes each returned a
further set. Both independently reached the same conclusion about the RSA
exponent ceiling, and it is the most instructive item in the slice.

**The exponent ceiling was checked one step too late, and the first fix was
nearly useless.** `usableKey` bounded `pub.E`, but go-jose has already reduced the
published exponent to `int(big.Int.Int64())` (`encoding.go:193`) by then, and
`Int64` on an oversized value yields its **low 64 bits**. A published exponent of
`2^64 + 65537` therefore arrives as an ordinary `65537` — odd, ≥ 3, far under the
ceiling — and no rule applied to `pub.E` can see the difference. The bound only
ever caught the `(2^31, 2^63]` window, and on the `linux/arm` target `make
crossbuild` compiles it is dead code entirely, since `int` is 32 bits there. The
real fix reads the raw `e` member from the JWK, where the published value is still
intact. `TestParseKeySetRejectsATruncatedExponent` asserts the truncation happens
before asserting the entry is skipped, so the test cannot quietly stop testing
anything if go-jose changes.

**The claim-name reading was reversed, and the reasoning is worth keeping.** Slice
1 resolved a dotted claim name as a path ONLY, never as a flat key, to stop an IdP
surface that lets a user place a claim literally named
`resource_access.console.roles` from outranking the real nested one. That rule
silently broke the namespaced-custom-claim convention Auth0 *requires* and Okta
and Entra also use: `https://corp.example/roles` was split into
`["https://corp", "example", "com/roles"]`, resolved to nothing, and denied every
human on those providers with nothing in any log to say why. The fix keeps the
security property and drops the breakage by deciding from the **configured name**
rather than from the token: a URI-shaped name (one containing `://`) is a flat
key, any other dotted name is a path. The rejected alternative was "try the flat
key, fall back to walking" — that one lets the *token* choose the reading, which
is the escalation the original rule existed to prevent.

**A null `crit` is accepted, deliberately.** `"crit":null` decodes to a nil
`*json.RawMessage`, and go-jose's `sanitized()` skips those (`shared.go:416`), so
it never reaches `ExtraHeaders` and the presence rule never sees it. This is safe
because a null confers nothing to hide: go-jose's own `getCritical` returns no
names for it, and `getB64` returns the default `true` for a null `b64`, so neither
member can declare an extension or change how the payload is read. The test
asserts the acceptance rather than omitting the case, so a go-jose change fires
there instead of in production.

**Refuted: the discovered `jwks_uri` should be https-only, with no loopback
exception.** The exception is not what protects production — the dial guard is,
and `fetch.go` already states that with the guard wired, http-to-loopback URLs are
dead in production, fail-closed. The exception is live only when an operator has
replaced `Config.HTTPClient` and thereby taken the guard off, which the field's
own documentation calls owning the consequence. It is also load-bearing for the
fake provider, which every discovery test reaches over http loopback.

**Refuted: `redactURL` should blank the path too.** It removes the userinfo, the
query, the fragment and the opaque form, and keeps scheme, host and path on
purpose: `key set fetch failed` is only actionable if it says *which* endpoint,
and `/oauth2/v3/certs` versus `/.well-known/jwks.json` is the whole diagnostic.
Nothing can distinguish a secret path segment from a routing one, so blanking it
would cost every legitimate reader the answer to protect a shape no provider in
the compatibility set uses. The package doc now states that boundary exactly
instead of claiming more than the function delivers.

**Refuted: `email_verified` should be required.** Many providers never emit it, so
requiring it would deny every human on those deployments. Nothing in this package
derives authority from the email — roles come from the roles claim alone — so an
unverified address is a display string, not a privilege. What the fix does add is
a length bound on `Email` and `DisplayName`, since those are the only fields whose
length the token alone decides and a later slice persists them; and a note at the
assignment telling that slice that anything MATCHING or LINKING on the address
must make its own verification decision, because on an IdP with self-service
profile attributes — Casdoor included — the user chooses that string.

### The third round: the PR's own bots, and a truncation that defeated itself

Ten review threads on [#369](https://github.com/OpenSDLC-Dev/managed-agent-platform/pull/369)
from the Codex connector and CodeRabbit. Eight were confirmed and fixed; the
changelog carries the behaviour. Three are worth recording.

**`truncate` cut on a byte boundary, which reintroduced the failure it existed to
prevent.** The bound on `Email` and `DisplayName` was added in the second round so
that an oversized claim could not turn a valid login into an insert failure
against a bounded column. Cutting `s[:n]` through a multi-byte UTF-8 sequence
leaves trailing bytes that are not valid UTF-8, and a UTF8 PostgreSQL database
refuses exactly those on insert — so any non-ASCII display name whose cap landed
mid-rune produced the insert failure the bound was for, and slice 2 is what makes
that reachable, since slice 2 is what persists the fields. Proven rather than
argued: with the byte cut restored, `TestVerifyBoundsTheProfileFieldsOnARuneBoundary`
reports `DisplayName` ending `\xe4\xb8`. Trimming the incomplete tail is enough
because the input is always valid UTF-8 already — these strings come out of
`encoding/json`, which replaces malformed bytes with U+FFFD while unquoting — and a
genuine U+FFFD survives, since `DecodeLastRuneInString` reports it with size 3
while a stray byte comes back with size 1.

**Google mints two spellings of its issuer, and exact comparison rejected one.**
`iss` is compared exactly, on purpose. Google documents an ID token's `iss` as
"always `https://accounts.google.com` or `accounts.google.com`" and emits both,
while OIDC Core §2 requires an issuer identifier to be an https URL — so the
scheme-less form cannot be configured here, and a deployment pointed at Google
would boot cleanly and then 401 an arbitrary half of its logins. The allowance
added is one hard-coded pair, keyed on the exact configured string: no operator
input widens it, no other deployment reaches it, and both spellings denote one
issuer identity whose key set is the same either way. A provider that violates the
spec differently gets an issue, not a second special case.

**Refuted in mechanism, fixed in substance: the log-presence guard.** CodeRabbit
argued that `TestLogsCarryNoCredentials`'s four presence assertions could be
satisfied by another test's lines, because `slog.SetDefault` is process-wide and
"parallel subtests of earlier tests resume while this sequential test runs". That
mechanism does not hold: a top-level test that calls `t.Parallel()` parks until
every sequential top-level test has finished, so nothing in this package writes to
the sink concurrently with that test today. What *was* wrong is what the finding
pointed at sideways — the sink's own comment claimed every assertion below it was
about absence, and the presence block is not. Both are now fixed: the comment says
what the two kinds of assertion are, and each presence check is qualified by the
fixture's own key-set host, so the guard no longer depends on a scheduling
property a later `t.Parallel()` could quietly remove.

## Console SSO and RBAC (plan 31, #56) — slice 2's review: the lane leak, and one finding refuted, 2026-08-12

The Codex pass over the identity lane returned five findings. Four were confirmed
against the source and fixed in the same PR; the changelog carries the behaviour.
Recorded here is what a changelog cannot hold.

**The machine-first rule leaked through a repeated header field.** Both
dispatchers asked "is an x-api-key offered?" with `Header.Get`, which returns
only the first value of a field HTTP permits to repeat. A request carrying an
empty `x-api-key` ahead of a wrong one, plus a valid admin token, therefore read
as offering no key and was served through the **human** lane — proven rather than
argued: with the old predicate restored,
`TestARepeatedAPIKeyHeaderCannotChangeLanes` reports 200 where the invariant says
401. It is not a privilege escalation (the human lane still verifies the token
and still checks the role), but it is precisely the lane confusion the ordering
exists to prevent, and it would also deny a legitimate machine caller whose proxy
prepended an empty field. The fix pairs a predicate that reads every value with a
`requireAPIKey` that refuses a duplicate outright, because the bug's real cause
was answering "which value wins" in two places with two different rules.

**A fix from the previous round created a defect one layer down.** Accepting
Google's two issuer spellings (third round, slice 1) made `Verify` treat them as
one issuer while `principals` — keyed `(issuer, subject)` — treated them as two,
so one human could hold two rows and two ids depending on which spelling their
token carried. `Identity.Issuer` now reports the configured value. Worth stating
because the second defect was invisible while slice 1 stood alone: nothing
persisted the field until slice 2 existed.

**Refuted: a grandfathered environment key shaped like a JWT is a defect.** The
reviewer noted that a pre-0021 key whose operator-chosen value happens to carry
two dots is routed to human verification and denied there. That is the
documented, accepted residual — `dualAuth`'s own comment, the changelog entry,
and docs/self-hosted-security.md §6's instruction to reissue those keys all
describe it, and the outcome is a 401, fail-closed, never an over-authorization.
The reviewer's extension — that such a value might *also* be a currently valid
token from the deployment's IdP — requires an operator to have set an environment
key to a real JWT, and would grant only that human's own authority.

**The verifier then caught the fix's own documentation overclaiming.** Running two
control-plane binaries side by side — `origin/main` and the branch — against the
same Postgres, it measured the one request shape where "with identity disabled the
platform is byte-for-byte what it was" is false: a repeated `x-api-key` field. The
refusal above lives in `requireAPIKey` and is **not** conditional on a verifier, so
`valid` + a second empty field went from 200 to 401, and `empty` + `valid` changed
its message, in a deployment that never configures identity. Four documents and two
code comments asserted the unqualified promise; one of them —
docs/ARCHITECTURE.md's `server.go` row — described the duplicate refusal in detail
and then contradicted itself two sentences later. The check was left unconditional
and the claims were scoped instead: gating it on the verifier would leave the same
malformed request answered differently in two deployments, and would re-open the
gap between "which value selects the lane" and "which value authenticates" that
the round's first finding was about. `TestIdentityDisabledIsUnchanged` now pins the
exception with no verifier present — red on a copy with the refusal removed
("message = \"missing x-api-key header\", want the ambiguous-credential refusal").
The general lesson is the one the round keeps repeating: a hardening that can only
deny still changes behaviour, and a doc that rounds it off to "nothing changed" is
the defect, not the hardening.

---

## Console SSO and RBAC (plan 31, #56) — acceptance against a real Casdoor token and the real `ant` CLI (run 2026-08-12) — ✅ passed; slice 5 moved to #378

Plan 31's slice 6 criterion, quoted rather than paraphrased: *"Compose stack with
the `iam` profile up; a real token minted from the bundled Casdoor (scripted
code+PKCE against its OP endpoints); the chain proven end to end: viewer token
403s a mutation → admin token issues an environment key over the console API → a
real `ant beta:worker poll --environment-key …` authenticates with it."* Every
step below is that chain, driven over real HTTP against the shipped
`deploy/compose` stack with `--profile iam`, on a database Casdoor had never
seeded. No manual database edits: every operator action is an HTTP call, and the
only processes touching Postgres are the control plane and Casdoor themselves.

**Tokens are real, and minted the way a console would.** The seeded application
carries `authorization_code` and `refresh_token` and no password grant, on
purpose, so there is no shortcut to a token — the run scripts the full
authorization-code + PKCE exchange (S256 challenge, verifier held back until the
code exchange) against Casdoor's own OP endpoints. One mechanic is worth
recording because it cost a cycle and no struct would have revealed it: Casdoor's
login handler reads the OAuth parameters from the **query string** (Beego's
`c.Input()`, which merges query and form values but not a JSON body) while the
credentials ride the JSON body. Sending everything in the body answers
`Grant_type:  is not supported in this application` — an empty grant type read
from a query string that carried nothing, which reads like a misconfigured
application and is not one.

Both minted tokens decode exactly as the platform requires:
`iss=http://localhost:8000` (byte-equal to `IDENTITY_OIDC_ISSUER`),
`aud=["map-console-dev"]` (the application's client id), and
`groups=["map/platform-admins"]` / `["map/platform-read"]` — strings spelled
`organization/name`, which is what `IDENTITY_ROLE_MAP` keys on and the reason the
`groups` claim is mapped rather than `roles`.

- **The machine lane is untouched.** `x-api-key` on `GET /v1/agents` → **200**,
  with the identity lane fully configured. This is the property every slice of
  this plan promised and the one a regression would be quietest about.
- **Admin does what an admin does.** `POST /v1/agents` → **200**
  (`agent_hx6dxtf16m43369mpmpmqzta`); `POST /v1/environments` → **200**
  (`env_rkjmgx2tdf1k7v7ta89jbsan`), both authenticated by nothing but the Casdoor
  token.
- **Viewer is refused the same mutations.** `POST /v1/agents` → **403**, body
  `{"error":{"message":"this route requires the developer role","type":"permission_error"},"request_id":"req_…","type":"error"}`
  — the wire error envelope, with the refusal in its `error` member;
  `POST /v1/environments` → **403**. The same token reads: `GET /v1/agents` →
  **200**. Role, not authentication, is what separates the two.
- **The console key surface is admin-only.** Viewer on
  `GET /api/oauth/organizations/default/environments/{env}/tokens` → **403**.
- **Admin issues an environment key over that surface** → **200**, an
  `sk-map-env01-…` of 56 characters, and the list then shows it.
- **A real `ant` authenticates with it.** `ant` 1.21.0, built from the read-only
  `anthropic-cli` checkout, run as
  `ant beta:worker poll --base-url http://127.0.0.1:8080 --environment-id … --environment-key …`:
  no error, no output, and exit **124** — the timeout killing a poller that was
  still long-polling, which is what an idle environment looks like from the
  worker side. The control plane logged no 401 in that window. Because silence is
  weak evidence, the same lane was then called directly:
  `GET /v1/environments/{env}/work/poll?beta=true&block_ms=500` with that key →
  **200**, body `null` (no work, correct for an idle environment).
- **Forged and revoked keys are refused, through the real CLI and directly.** A
  forged key → `ant` stops with `401 … {"message":"invalid environment key",
  "type":"authentication_error"}`; the direct call agrees, **401**. Revoking the
  real key (`POST …/{token_id}/revoke` → **204**, list drops to zero) then makes
  that same key **401** on both paths. Per-host revocation works against a
  credential a human minted with a token from the bundled IdP.

**Slice 5 did not ship and was not faked.** The api-key issuance surface is gated
in the plan on a live observation of the reference console's key-management
dialect, which needs an authenticated Anthropic console account and creates real
credentials in it. The observation could not be made in this session, so the
plan's own provision applied — the slice moved to **#378** with the recording it
needs written down, rather than shipping an invented dialect. Plan 31 archives on
what it shipped: slices 1–4 and this acceptance.

Machine state: the stack was brought up and torn down with `--profile iam down -v`;
the containers predating the run (`managed-agent-console`, `kind-control-plane`,
an exited jaeger, and one created-but-not-started container) were left untouched.

---

## Console-issued environment keys (plan 30, #43) — acceptance against the real `ant` CLI (runs 2026-08-10 and 2026-08-11) — ✅ #43 passed; the deferred work-item-pull criterion passed too (#363 closed)

#43's acceptance criterion, quoted rather than paraphrased: *"An operator can
issue and rotate an environment key, and a real `ant beta:worker` authenticates
with it end to end (no manual DB edits)."* That was driven against a real `ant`
binary built from the read-only `anthropic-cli` checkout, with **no manual
database access or edits** — every operator action a curl against the console
API, and the only process touching Postgres the control plane itself. Per-host
revocation, below, is stronger evidence than the criterion asks for; it is
recorded because it is the property the whole plan exists for, not because #43
required it.

The stack was deliberately **not** the shared `deploy/compose` one: an unrelated
compose stack had been running on `:8080` for 45 hours and predates this work, so
this run used its own throwaway `postgres:16-alpine` on an ephemeral port plus a
`cmd/controlplane` built from the branch on `127.0.0.1:18080`. Both were removed
afterwards; `docker ps -a` matched its start-of-run baseline exactly.

- **Issue.** `POST /api/oauth/organizations/default/environments/{env}/tokens`
  with `{"name":"laptop-01"}` → **200**, headers `Cache-Control: no-store` and
  `Pragma: no-cache`, body `{"access_token":"sk-map-env01-…" (56 chars),
  "expires_in":31536000}`. The matching `GET` rendered
  `{id: envkey_…, name, created_at, expires_at (+1 year)}` with
  `{total:1, limit:100, offset:0, has_more:false}` — **no secret, no hash**.
- **The real CLI authenticates on that key alone.**
  `ant beta:worker poll --base-url http://127.0.0.1:18080 --environment-id … --environment-key …`
  ran clean with no output — a long poll on an empty queue — and the platform's
  own view confirmed it positively rather than by silence: `GET …/work/stats`
  reported a non-zero **`workers_polling`**, which is decisive because
  `Queue.RecordPoll` fires only on the *authenticated* poll path
  (`internal/queue/stats.go`). The same route answered
  `401 "missing Authorization: Bearer environment key"` to the *management* key,
  so the worker lane is demonstrably the lane being exercised. (The number read
  `2` at that moment, not `1`: `workers_polling` counts distinct `worker_id`s
  that polled inside a 30-second window, and an immediately preceding 25-second
  `ant` run — launched without `--worker-id`, so the CLI minted a default one —
  was still inside it. Only one worker was live. The count is evidence that a
  real `ant` completed an authenticated poll, not a headcount.)
- **Revocation reaches a running worker.**
  `POST …/tokens/{id}/revoke` → **204, 0 bytes**; the same key on
  `…/work/stats` immediately → **401 `invalid environment key`**; the running
  `ant` process printed that same `authentication_error` envelope and exited; the
  listing went empty.
- **Per-host revocation — the property the old model could not offer.** Two keys
  (`build-host-a`, `build-host-b`), two real `ant beta:worker poll` processes
  started with explicit `--worker-id host-a` / `host-b`, and here
  `workers_polling: 2` *is* a headcount: the earlier ids had aged out of the
  30-second window. Revoking **host-a alone** → 204. Host-a's process exited
  on the auth error; **host-b's kept running**, its log still 0 bytes, its key
  still **200** on `…/work/stats`, and the listing showed only `build-host-b`
  surviving. Under the retired rotate-on-mint invariant (migration 0013), issuing
  host-b's key would already have revoked host-a's.

**Deferred on 2026-08-10, met on 2026-08-11 — this plan's exit criterion, not
#43's.** The plan's slice-3 wording was stronger than the issue's: "poll *until
it pulls a work item*". That step was not run on 2026-08-10, so plan 30 archived
with one of its own criteria carried to
[#363](https://github.com/OpenSDLC-Dev/managed-agent-platform/issues/363). The
run below closes it. The paragraph that follows records why it could not run at
the time, kept as written rather than rewritten in hindsight.

The blocker is causal, not procedural. `queue.Poll` serves `kind = 'tool_exec'`
only (`internal/queue/queue.go:314`), and while three production sites enqueue
that kind — the brain after a model turn emits `agent.tool_use`
(`internal/brain/brain.go`), the API after a client confirmation releases a
pending platform tool (`internal/api/events.go`), and the executor when web-tool
settlement chains remaining sandbox work (`internal/executor/webwork.go`) — **none
can manufacture one without a pre-existing `agent.tool_use`**, and a client cannot
post that event itself (`internal/events/inbound.go` rejects it; confirmations and
results are cross-checked against outstanding uses). The API's own enqueues at
session-create and message-post are `model_turn`, which no worker polls. So an
item needs a model turn, and this checkout has no `model-providers.json` — STATE.md's
standing "blocks every session" task, not something this plan introduced.

Scope of what was still unproven on 2026-08-10, stated precisely rather than
minimised: `TestConsoleIssuedKeyDrivesAWorkerAndIsRevocable` pins the issued-key
authentication boundary, the empty-poll route and revocation over real HTTP — it
does **not** pin queue delivery, work serialisation, or the tool runner. Those
three, plus the real CLI's ability to claim an item, execute the tool in-process
and settle it back on a console-issued key, were what #363 remained to prove.

### The deferred step, run (2026-08-11) — ✅ #363 closed

**The premise the deferral rested on was wrong, and checking it was the first
step.** The 2026-08-10 note gave the blocker as "this checkout has no
`model-providers.json`". **That statement was incorrect when it was written**, and
it is recorded as such rather than reconciled: `.worktreeinclude` has listed
`.env` and an unrooted `model-providers.json` since `d3b5b0d`, the unrooted
pattern matches `deploy/compose/model-providers.json`, and this worktree was
created on 2026-08-10 at 22:16:48 with both files already in it — before the run
that said they were absent. Only a repo-*root* `model-providers.json` was ever
missing, and nothing reads one: the brain takes `MODEL_PROVIDERS_PATH`, compose
mounts the `deploy/compose/` copy. So the deferral's stated cause did not hold;
the model route was configured the whole time, `.env` carrying a live
`anthropic`-protocol route (`https://api.minimaxi.com/anthropic`, `MiniMax-M3`)
and `deploy/compose/model-providers.json` the same endpoint and key.

A read of the files still could not settle whether the credential worked, so the
live tier was opted into for one turn: `RUN_LIVE_MODEL_TESTS=1 go test
./internal/provider/anthropic/ -run TestIntegrationRealEndpoint` → **PASS in
2.17s**, `real turn ok: 2 output tokens, stop_reason=end_turn, text="OK"`. (The
"placeholder (real endpoint, fake key)" STATE.md task, which the 2026-08-10 note
cited as the blocker, was introduced by `61d947d` and names the **GCP staging**
Secret Manager version — `deploy/gcp/README.md` says so explicitly. #363 needs no
GCP.)

Same discipline as the first run: **not** the shared `deploy/compose` stack —
that one had been up for three days — but a throwaway `postgres:16-alpine` on an
ephemeral port, plus `cmd/controlplane` on `127.0.0.1:18081` and `cmd/brain`,
both built from the branch, with the real `model-providers.json` handed to the
brain by `MODEL_PROVIDERS_PATH`. `ant 1.21.0` was built from the read-only
`anthropic-cli` checkout. Everything was torn down afterwards and `docker ps -a`
diffed **identical** to its start-of-run baseline.

- **Issue, again over the console API.**
  `POST /api/oauth/organizations/default/environments/{env}/tokens` with
  `{"name":"worker-01"}` → **200**, `Cache-Control: no-store`, `Pragma: no-cache`,
  `{"access_token":"sk-map-env01-…" (56 chars), "expires_in":31536000}`. The `GET`
  rendered `envkey_axrn…` / `worker-01` / `created_at` / `expires_at` (+1 year)
  with `{total:1, limit:100, offset:0, has_more:false}` — no secret, no hash.
- **A model turn produced the `agent.tool_use` no client can create from
  scratch.** (The precise claim, since the paragraph above states it correctly
  and an earlier draft of this line did not: a client confirmation *is* a wire
  path that enqueues `tool_exec` — `internal/api/events.go` — but only by
  releasing a tool use the brain already emitted.) A
  `self_hosted` session created with an `initial_events` `user.message` ("Run the
  shell command: `echo a363-worker-pull-ok`") was born `running`; four seconds
  later the event log read
  `user.message → session.status_running → span.model_request_start →
  agent.tool_use → span.model_request_end`, the `agent.tool_use` carrying
  `{"name":"bash","input":{"command":"echo a363-worker-pull-ok"},
  "evaluated_permission":"allow"}`. That is the causal step the deferral was
  about: the brain emitting it is what enqueues a `tool_exec` a worker can poll.
- **The real CLI claimed, executed and settled it — on the console-issued key
  alone.** `ant beta:worker poll --base-url … --environment-id …
  --environment-key … --worker-id a363-host`, verbatim from its log:

  ```
  claimed work    component=work-poller work_id=work_744trc3xef9k5jd5mdvw0nek work_type=session
  executing tool  component=session-tool-runner tool=bash tool_use_id=sevt_1t0v2wxqk8ycrhr01m3smr65 custom=false
  dispatched tool tool=bash is_error=false posted=true
  session idle after end_turn; stopping   max_idle=1m0s
  ```

  The queue item's own row shows the full lease lifecycle — `acknowledged_at`,
  `started_at`, a `latest_heartbeat_at` a minute later, then
  `stop_requested_at`/`stopped_at` and `state: "stopped"`.
- **The result came back through the same credential, and the model read it.**
  `user.tool_result` carried `text: "a363-worker-pull-ok\n\n"`, `is_error: false`,
  and a `tool_use_id` equal to the `agent.tool_use` id above; the following
  `agent.message` answered *"It printed: `a363-worker-pull-ok`"*. Session ended
  `idle`, usage 1171 in / 45 out.

So all three of the previously unproven properties — queue delivery, work
serialisation, and the tool runner — are now driven end to end by a real `ant`
binary authenticating with nothing but a console-issued key. **No *manual*
database edits were made**, which is the issue's criterion: the platform wrote
the session, event and work-item rows described above, as it must, and the only
manual database access in the whole run was a read-only `pg_stat_activity` query
issued *after* the acceptance, to check what had connected.

**What this run does not cover.** Plan 30's slice 3 says "bring up
`deploy/compose`", and neither run did — both stood up throwaway infrastructure
instead, deliberately, to leave a long-running stack alone. The behavioural
criterion is met; the stated procedure was substituted, and that substitution is
recorded here rather than smoothed over.

## GCP continuous delivery — the mode-2 build → deploy → smoke sequence, by hand (run 2026-08-08) — ✅ passed

Every step `.github/workflows/deploy.yml` performs was run by hand against the real
project first, and the workflow then written to match what ran. Against the staging
coordinates the workflow reads — `GCP_PROJECT_ID`, `GCP_ZONE`, `GKE_CLUSTER` —
namespace `map`, release `map`, **mode 2** (Cloud SQL + GCS + Cloud KMS behind
`existingSecret: map-platform`).

- `gcloud builds submit --config deploy/gcp/cloudbuild.yaml --service-account=…cd-deployer@…`
  built all four images — controlplane/brain/executor as three tags on one build,
  plus `--target gate` — in **2m16s**, into the `ARTIFACT_REGISTRY` prefix. Two
  things had to be fixed for it to run at all and are the `Fixed` half of this change:
  `DOCKER_BUILDKIT=1` on both docker steps (the Dockerfile's
  `FROM --platform=$BUILDPLATFORM` is BuildKit-only) and
  `options.logging: CLOUD_LOGGING_ONLY` (mandatory once a build names its own
  service account).
- `helm upgrade --install map … -f deploy/gcp/staging-values.yaml --wait --atomic
  --timeout 10m` returned 0; **all three Deployments** (controlplane, brain,
  executor) reached Ready.
- Smoke against the controlplane LoadBalancer, port 8080:
  `GET /v1/agents?limit=1` answered **200** with the management key and **401**
  without one — the round trip that also proves Cloud SQL is reachable.
- The console half (`managed-agent-console`) deployed to the same cluster:
  rollout green, its own LoadBalancer up, in-pod `/api/health?deep=1` **200**
  with `platform.reachable: true` against the in-cluster control plane
  `http://map-managed-agent-platform-controlplane.map.svc.cluster.local:8080`,
  anonymous `GET /` **307** to `/login`, public `/api/health` **200** with
  `login_gate: true`.

**Not covered by this record:** the GitHub Actions workflow had not itself run.
Nothing could drive `push: main` until the PR merged, and the `workflow_dispatch`
path is deliberately refused from any other ref. Two further gaps were recorded
rather than closed — `deploy/gcp/README.md`'s "Continuous delivery" section
carries both: the WIF provider did not yet assert `assertion.ref`, and
`model-providers` holds a placeholder (real endpoint, fake key) so the sequence
could be proven without inventing a credential.

**Since closed, in that order.** The WIF provider now asserts `ref` and
`ref_type` alongside `repository_owner`. The workflow then ran on merge and
failed in under a second at `gcloud builds submit` — which stages source as the
*caller*, not as the build's `--service-account`, so every by-hand submission
above (called by a human with Owner) had proven nothing about that path, and two
rounds of granting the *build* identity more could not have fixed it. #349 drops
Cloud Build from CD and builds on the runner, which needs only the
`artifactregistry.writer` the job already held; `cloudbuild.yaml` stays as the
manual path's definition. Run 31260884425 on `0c01e14` was green in 3m41s, build
through smoke, and all three components run its images at `ready 1/1`. The
`model-providers` placeholder is the one gap still open — no session will run
until it is replaced.

## Changelog and history slimming (plan 28) — archived 2026-08-08, both slices delivered

Slice 1 (#337): the `archive` subcommand (`make changelog-archive`) moved
§ [0.2.0] (5,507 lines) and § [0.1.0] (915) to docs/changelog/ behind index
stubs — CHANGELOG.md 6,448 → 35 lines, with an independent inverse
re-composition against the pre-move document byte-identical. Review
hardening: the Codex High finding (a verbatim copy breaks every relative
link from docs/changelog/ — 123 in § [0.2.0]) became the byte-reversible
link re-base with its inversion guard anchored on the written bytes; the
Opus review panel proved the original round-trip guard constructively true
and it gained a reachable firing input (a stub quoted mid-entry); the
fence-aware boundary scan closed a pseudo-section corruption vector no
reviewer's first pass had named. Twelve guard mutations run red in scratch
copies across the slice's two review rounds; the one deliberate survivor —
dropping the inversion comparison — is disclosed in the PR as
defense-in-depth.

Slice 2 (the archiving PR): the 31 sections of 2026-07 (1,327 lines) moved
to docs/history/2026-07.md by a one-off scripted manual move —
recomposition from the two output files reproduced the pre-split file
byte-for-byte as performed, a property of the move rather than a standing
invariant — links re-based the same way, and 96 references to moved
sections re-pointed: 69 citations in docs/DIVERGENCES.md, 24 across
thirteen archived plan files, one each in docs/ARCHITECTURE.md and
README.md, and one Go comment (internal/sandbox/k8s) — the wider net after
the single-reviewer pass caught the quoted-grammar sweep missing every
variant phrasing, the v0.2.0 lesson again. Citations inside archives stay as written
(docs/changelog/ bytes are pinned by the inversion guard; a docs/history/
file records its era) and resolve through this file's pointer paragraph. The split kept
1,823 of the file's 3,150 lines in place — far above the plan's ~1,000
estimate, because 2026-08 alone is the heaviest month yet; the figure
falls as it archives in turn.

Rejected en route: a citation sweep at changelog-archive time (the stubs
keep anchors resolvable — plan 28 decision 4), and a shipped
HISTORY-split tool (speculative for a two-file split).

## Release management (plan 27) — archived 2026-08-08, all four slices delivered (#332 #333 #334 #335, tag v0.2.0)

docs/plan/27_release-management.md is archived complete: the fragment changelog
(`changelog.d/` + `tools/changelog`, slice 1, PR #332), version embedding
(`internal/version` + ldflags through the Dockerfile and worker `--version`,
slice 2, PR #333), the tag-triggered publishing pipeline (`release.yml`
sequencing the `release-*` Make targets, slice 3, PR #334), and the v0.2.0 cut
itself — release PR #335, the annotated tag, and the acceptance below (slice 4,
closed by this archiving PR). The first cut absorbed the legacy `[Unreleased]`
backlog into `§ [0.2.0]` byte-identically and re-pointed twelve evidence
citations across DIVERGENCES/HISTORY — the ritual's prescribed search was
widened to a fixed-string `grep -rF` after the narrow pattern missed seven
variant spellings; both lessons now live in docs/RELEASING.md step 6.

Review hardening that outlived the PRs: the GitHub Release step converges via
create-if-missing → `gh release edit --draft=false` → `upload --clobber`,
because `gh release view` matches drafts (confirmed against gh v2.97.0 source)
and a cancelled first run would otherwise leave an unpublished draft that
re-runs green-exit into; every pure check (strict-SemVer tag validation,
`release-tag-check`, `release-chart-check` with the version/appVersion
lockstep, the notes render) runs before anything publishes, so a half-bumped
chart or an unrenderable notes body aborts an unpublished run; the Dockerfile
build stage is pinned to `$BUILDPLATFORM` with Go cross-compiling to
`$TARGETOS/$TARGETARCH` (probe: the amd64 target built natively on an arm64
host in 12s, x86-64 ELF extracted); and `TestNotesCapChargesTrailer` pins the
clamp trailer into the cap budget, mutation-proven red.

Decisions evaluated and rejected. Byte-reproducible release tarballs:
tar/gzip timestamp normalization is platform-conditional complexity for a
guarantee nobody asked for — the shipped contract is "a re-run converges the
release with equivalent, not byte-identical, artifacts", worded in release.yml
and RELEASING.md. An editorial figure refresh inside the release PR's assembly
(flagged P1 in review): reverted, so the assembled 6,448-line CHANGELOG.md
reproduces byte-for-byte from the fragments as they stood on the release
commit's parent (`4eb4245` — the release consumed them, so that parent is
where an auditor finds the sources) — fragment-verbatim is the precedent the
first cut sets.

---

## v0.2.0 release acceptance — the tag-triggered pipeline end to end (run 2026-08-08) — ✅ passed

The annotated tag `v0.2.0` on the release PR's squash commit (`7a8dbdc`) drove
release.yml run 31208475933 green on the first attempt — every step: SemVer
resolve, `release-tag-check` + `release-chart-check`, the notes render,
multi-arch `release-images` (linux/amd64 + arm64), `release-chart` to OCI,
`release-binaries`, and the create→edit→upload Release step. Verified:

- **GitHub Release** published, not draft: four worker tarballs
  (linux/darwin × amd64/arm64) plus sha256sums; notes body 85,528 characters —
  the 446,309-byte un-clamped notes body clamped at a Keep-a-Changelog group
  boundary under the 120,000 cap, ending with the tag-pinned CHANGELOG link.
- **Worker binary leg:** the darwin/arm64 asset downloaded from the Release,
  `shasum -a 256 -c` OK, `./worker --version` → `0.2.0`.
- **GHCR visibility:** the five packages (controlplane/brain/executor/gate
  images + the chart) started private per the `GITHUB_TOKEN` default and were
  flipped public in the org package settings — the documented one-time step
  (browser-driven; the anonymous probe method was first validated against a
  known-public package after an earlier "flipped" report turned out to be a
  different package). All five answer anonymous `tags/list` 200.
- **kind install from the published artifacts:** `helm install` from
  `oci://ghcr.io/opensdlc-dev/charts/managed-agent-platform --version 0.2.0`
  into a fresh namespace on the local kind cluster — six pods Ready; the three
  platform pod specs name their per-component images and all three resolve to
  one digest (`sha256:e3d6997c…`), the "same digest, three names" design
  observed in its production form; the controlplane startup log reports
  `version=0.2.0` (slice 2's embedding, live in-cluster); `GET
  /v1/agents?beta=true` through a port-forward with the chart-Secret API key
  answers the wire shape `{"data":[],"next_page":null}`. Uninstall and
  namespace deletion clean.

**Amended 2026-08-24 (#425).** The one property this run did not check was link
form, and the body it certified left 59 repo-root-relative targets across 39
paths relative. The release page was never broken by them: github.com's
renderer resolves such a target against the repository at the tag — observed
before the replacement, when the page already served all 59 rewritten to
`/…/blob/v0.2.0/…`, and reproducible on any release body still carrying one.
What did carry them unresolved is the raw body the REST API and mirrors serve.
It has been re-rendered from the tagged section by the post-#423 tool and
replaced in place, so the published body is now 89,363 characters against the
85,528 recorded above: identical bar those 59 targets, clamped at the same
group boundary. No release here still shows the form, so the observation is
recorded rather than left to be re-derived.

---

## The root-owned write residue (#310) — a rejected design and five review rounds, 2026-08-06

The fix that shipped (PR #311) is in CHANGELOG.md. What a changelog cannot hold is the
design that was written, measured, and withdrawn, and why five rounds were needed.

**Rejected: a cleanup exec as uid 0.** The first three iterations cleaned the root-owned
temporary with `docker exec -u 0 rm -f`. It worked, and it was abandoned because the
credential cannot be bounded: `docker exec -u 0` starts with `AT_SECURE=0` and runs a
binary and shared libraries the *image* supplies, so what root does there is decided by
the image — and, wherever an agent can write part of that filesystem, by the agent. Each
attempt to bound it by closing a channel was answered by another channel, found by a
different reviewer:

| Channel | Found by | Measured effect |
|---|---|---|
| `bash -c` sources `ENV BASH_ENV` | Codex (P1) | the agent's own file ran **as uid 0**, twice per cleanup |
| loader honours `ENV LD_PRELOAD`, no shell needed | the implementer, checking the neighbouring case | `ld.so` loaded a sandbox-writable object |
| image leaves `/bin/rm` (or its libraries) agent-writable — the *premise* the other four sit on, not a fifth variable to close | Codex (P1) | the credential runs the agent's binary |
| `ENV LD_DEBUG_OUTPUT`, with every other hook emptied | verifier | root-owned file written at an image-chosen path |
| `/etc/ld.so.preload` | verifier | honoured with no environment variable at all — no `Env` entry can close it |

The conclusion is the decision: emptying a list of variables is not a bound, and not
running anything is. The verifier **failed** the uid-0 iteration on a blocker — an absolute
claim in `docs/self-hosted-security.md` that it measured false — which is what forced the
question rather than a softer wording.

**Round-5 hardening.** The exec-free design was itself wrong twice, both found in review
after the verifier had passed it:

- Folding the daemon-side emptying into every shed put it on the branch where the rename's
  *exec* failed. That error cannot distinguish "the exec never started" from "the exec
  started and the stream dropped", so a `mv` may be in flight; emptying the temporary under
  it lets the `mv` land zero bytes on the target the caller is simultaneously being told was
  untouched. Silent data loss, traded for a residue the container destroys anyway. Codex.
- Both cleanups inherited the failed write's context, so a write that failed *because* its
  caller went away shed nothing — the case that creates the residue was the case that
  skipped the code removing it. Codex and CodeRabbit independently. The verifier measured
  the difference on a real daemon: 896 KiB of agent payload stranded in a root-owned
  directory without `context.WithoutCancel`, zero with it.

**Refuted, with measurement rather than argument** (Codex P1, round 5): extraction over a
hardlink an agent plants at the temporary path. `protected_hardlinks` refuses the sandbox
user's link outright (`Operation not permitted`), and even with the link staged as root the
daemon's extraction **replaces** the name rather than writing through it — the 16-byte 0600
victim was byte-for-byte intact afterwards, its link count 2 → 1.

**Left open deliberately**: the bulk write's own residue, tracked as
[#316](https://github.com/OpenSDLC-Dev/managed-agent-platform/issues/316).

**Model-pin deviation, disclosed**: the verifier's pinned `claude-fable-5` hit its usage
limit partway through, so rounds 3–5 ran it under an explicit `opus` override — a departure
from `.claude/skills/run-reviews/SKILL.md`'s pinning rule, forced by quota rather than
chosen, and recorded here because a weaker verifier certifying this class of change is
exactly what the pin exists to prevent.

---

## Sandbox teardown (plan 24, #64) — slice 5: the idle-TTL tier, and the plan's acceptance (2026-08-06)

**Acceptance record.** The plan's acceptance section ran in full against the compose
stack (all three server images rebuilt from the branch; `EXECUTOR_REAP_INTERVAL=5s`,
`EXECUTOR_SANDBOX_IDLE_TTL=30s`; the brain on a real Anthropic-protocol endpoint,
model `MiniMax-M3`) and against a host executor on `SANDBOX_BACKEND=k8s` pointed at
the kind cluster — ten rows, all green:

1. **Idle TTL round trip** (the plan's headline): a session wrote
   `/workspace/keep.txt` and `cd /tmp`, idled 30s → marker `ready`, blob recorded,
   container gone within a reap interval; the next `user.message` restored the file
   *and* the persistent shell's cwd (`pwd` printed `/tmp`), marker `consumed`.
2. **Deliverable continuity**: a `user.define_outcome` session's harvested
   `report.txt` was downloadable via `GET /v1/files/{id}/content` before the reap and
   **still listed and downloadable after the resume and the next grading cycle**, with
   the restored `/mnt/session/outputs` still carrying it.
3. **Archive** removed the sandbox within reap intervals.
4. **A gated session's archive** removed the sandbox *and* the gate container, and
   its live `session_gate_tokens` row went revoked in the same reap.
5. **Delete** removed the marker row and wrote the tombstone — after the run's one
   real find, below.
6. **Running-session guards**: archive and delete of a running session both 400.
7. **Mid-turn kill** (`docker rm -f` during a `sleep`): the turn settled, and the
   resume ran on a **fresh** workspace — the pre-kill file was gone, no marker
   involved (D6: a crash-recreate never rewinds).
8. **The #29 wedge heals**: `EXECUTOR_IMAGE` flipped to `debian:stable` and the
   executor restarted; the old-image sandbox reaped after the TTL, and the session
   completed on the new image with its checkpointed workspace restored.
9. **K8s TTL round trip** on kind: pod reaped, the in-pod exec capture path produced
   the checkpoint, the resume restored file and cwd, marker `ready` → `consumed`.
10. **K8s archive**: the archived session's pod reaped (the slice-2 RBAC `list` verb
    and label-selected delete, live).

**The run's find** — merged unit-green, caught live: the `session_checkpoints`
row's assigned cleanup owner (slice 4's PR review had put it in the reaper's deleted
tier) could never fire in the tier's steady state. The delete row first FAILED: a
session the idle tier had already reaped no longer appears in any `Owned` listing, so
no reap pass ever visits it and the row lingers forever — the unit test had the
sandbox still owned, hiding the gap. Fixed by moving the delete into the API's
deleting transaction (no FK cascades it), the reaper's tier keeping only the blob
delete; the mutation (`DELETE` swapped for `SELECT 1`) fails the API test, and the
delete row then passed.

**Review hardening, landed in the same PR.** The verifier returned PASS WITH FINDINGS
(gate from scratch, both suggested mutants reproduced, the asks-first ordering argument
independently judged sound against `AppendInTx`; its two note findings were wording
fixes). The dual review (Codex `gpt-5.6-sol`, FAIL with 2 P1 + 4 P2; the Opus 5 review
workflow, 18 agents, 10 confirmed / 3 refuted after per-finding adversarial verification)
then converged on one headline from both sides:

- **D8 implemented broader than the plan wrote it** (Codex #5, workflow P1 ×3
  dimensions). The first cut degraded to reap-without-checkpoint on *every* capture
  failure; the plan sanctions exactly two — over-budget and an unreadable sandbox. A
  transient object-store 5xx, a full executor spool disk, or a failed marker write
  therefore destroyed the workspace permanently, with one WARN line as the only trace —
  and one store blip spanning a pass would have hit every idle-past-TTL session on the
  endpoint. Now only sandbox-caused failures degrade (`ErrCheckpointTooLarge`, and
  export/archive failures wrapped in a sentinel); anything outside the sandbox aborts
  the reap so the sandbox stays owned and the next pass retries — the deleted tier's
  own blob-delete rule. This also repairs D4's lossless-wake argument (Codex #1): a
  `user.message` committing after the under-lock recheck now always finds either a
  ready checkpoint to restore or a still-alive sandbox; the loss window is confined to
  sandbox-caused capture failures (a transient export failure among them — D8
  sanctions any exec/archive failure, so a retry that might have succeeded is
  deliberately not attempted).
- **An idle reap racing a concurrent DELETE resurrected the marker and blob forever**
  (Codex #3, workflow P1). `deleteSession` takes no advisory lock, and the marker
  table carries no FK by design, so a delete committing between the reaper's
  re-classification and the marker upsert left an orphaned `ready` row and blob no
  reap pass would ever revisit. The marker write now inserts only while the session
  row exists, under `FOR KEY SHARE` — it either lands before the delete (whose
  in-transaction sweep removes it) or waits the delete out, inserts nothing, and
  withdraws the just-uploaded blob; a *failed* withdraw aborts the reap instead of
  reporting the benign sentinel, so the next pass's deleted tier (the tombstone is
  already written) retries the blob delete before reaping — the verifier's own
  post-round finding, adopted with its test.
- **A `stopped` work item can still have a physically executing claimant** (Codex #2).
  An interrupt cancels the row instantly, but the executor only notices at its next
  lease renewal — with a short operator TTL the tier could reap under a still-running
  tool. The owed-work exclusion now also holds for an item stopped within the
  executor's lease TTL (`stopped_at`, which normal completion never sets).
- **Helm folded the numeric `0` — the documented disable value — into "unset"**
  (Codex #6, workflow P2 ×4, reproduced by render on both sides): `with`-truthiness
  omitted the env var and the binary armed its 24h default, silently enabling
  destructive reaping the operator disabled. The template now reads the value through
  `toString`; the five-case render matrix (unset / null / `0` / `"0"` / `"30m"`) is
  pinned in the PR record.
- **The workflow's test dimension confirmed the ordering gap this session then
  watched happen**: `fakeProvider.Reap` left `Export` working, so swapping capture
  after `Reap` — the exact mutant one workflow probe agent left on disk mid-review —
  kept the whole package green. The fake now mirrors both real backends (a destroyed
  sandbox answers `ErrNotFound` until re-provisioned), which makes the happy-path test
  kill that mutant; the owed-work exclusion's per-session scoping and the asks-first
  read order each gained their own test (a recording `Querier` pins the statement
  order — the commit-timing race itself is not constructible, the ordering that closes
  it is).

Refuted with evidence, no change: the API's post-commit best-effort blob delete
(pre-existing narrow window, already WARN-logged; the proposed in-transaction delete
would strand a `ready` marker over a missing blob and wedge every future provision),
and two claims against the delete-path tests' framing that named no reachable defect.

**Plan 24 progress summary (archived).** Five slices, five PRs: #314 (wire guards:
archive/delete of `running` 400), #315 (`Owned`/`Reap` on both backends + contract
rows), #317 (the reaper's terminal tiers: tombstone-evidenced deleted, archived,
terminated — cloud-only — under the per-session advisory-lock protocol), #319 (the
checkpoint/restore engine: `Export` on both backends, the one-measure budget, the
marker table, replace-first restore), and the archiving PR (the idle-TTL tier with
its three exclusions, blob-less disablement, D8 degradations, and this acceptance).
The user's four requirements all hold as built: a running session's sandbox is never
reaped (guards + lock + under-lock recheck), idle-timeout reap checkpoints and the
resume restores (#28's workspace-continuity half), delete reaps (interrupt
deliberately does not — the TTL is the backstop), and the whole mechanism is
horizontally scalable (endpoint-local `Owned`, idempotent `Reap`, no cross-replica
coordination).

## Sandbox teardown (plan 24, #64) — slice 4: the checkpoint/restore engine

**Review hardening, landed in the same PR.** The verifier returned PASS WITH FINDINGS
(gate green; its own discretionary seam probe streamed a real Docker `Export` through
the real re-rooting walk and extracted the result into a second real container,
byte-exact); its findings — the hardlink name-loss trade and the symlink `Linkname`
handling undocumented — were fixed as code commentary and an ARCHITECTURE clause
before review. The dual review (Codex `gpt-5.6-sol`, 7 findings; the Opus 5 review
workflow, 21 raw findings adversarially verified to 11 confirmed / 10 refuted) then
drove a hardening round whose headline both reviewers found independently, the
workflow four times over:

- **Capture and restore metered different quantities against the same cap** (Codex #1;
  workflow C1/C4/C5/C7, three dimensions converging). Capture charged only regular
  members' `hdr.Size`; restore bounds the whole decompressed framed tar — headers,
  padding, the 1024-byte trailer, directories and symlinks charged nothing at capture —
  so a cleanly-captured checkpoint could be arithmetically unrestorable forever:
  restore fails, D6 leaves the marker `ready`, and every next provision reaps the
  replacement sandbox and fails again. Fixed with one measure on both sides — a
  `limitedWriter` meters the framed tar stream itself during capture.
  `TestCaptureAndRestoreShareOneBudget` pins the arithmetic (3600 content bytes under
  a 4096 cap must now fail at capture, where the old accounting accepted them).
- **A K8s export could die behind a syntactically complete archive** (Codex #2; C2):
  `tar.Reader` stops at the end-of-archive blocks and never issues the read that
  surfaces the pipe's `CloseWithError`, so a tar that exited non-zero was captured and
  marked ready. Capture now drains each export stream to its close. The finding's
  probe half was real too: the single-level existence probe answered `ErrFileNotExist`
  for a root hidden behind an unsearchable ancestor — replaced with a walking probe
  (deepest existing ancestor: searchable means genuinely missing, an unsearchable
  directory is an error), after the first draft of the walk was itself caught
  misreading the shell-state root, whose parent legitimately does not exist before the
  session's first bash run.
- **A ready marker on a storage-less executor now fails the provision closed**
  (Codex #3). The workflow's adversarial verify had refuted its own variant (R2) on
  the single-executor scenario, but Codex's mixed-rollout scenario stood: a blob-less
  executor provisioning fresh leaves the marker standing, and the next blob-configured
  executor restores over the session's new work.
- Codex's remaining confirmed findings: `Reap` inside restore can self-deadlock the
  documented two-connection floor via the pool-backed gate-token revoker — the floor
  is now 3 with the pin count named (#4); a configured workdir could alias the other
  checkpoint roots, double-charging shared subtrees, and `/tmp` as workdir would
  archive the restore staging file — `ValidateWorkdir` refuses overlap in either
  direction at startup (#5); `EXECUTOR_CHECKPOINT_MAX_BYTES` at `MaxInt64` overflowed
  restore's `cap+1` into an empty accepted spool — the cap is bounded at 1 PiB (#6).
- Workflow C3 (a root an agent replaced with a plain file got a malformed trailing
  slash) and C6 (the detected wire `Format` carried into the re-rooting writer) were
  fixed — C6's mechanics verified by experiment before trusting either side: Go's
  writer emits GNU LongLink itself, so the GNU shape never errors, but a strict-ustar
  member whose re-rooted path exceeds every 100+155 prefix split fails exactly as
  claimed. Both shapes are pinned (`TestCaptureCarriesAGNULongNameExport`, which also
  proves the `@LongLink` pseudo-member never leaks into a checkpoint, and
  `TestCaptureCarriesAUSTARDeepPathExport`, the discriminating one).
- The confirmed test gaps each gained a test: re-capture re-arms a consumed marker
  (C8), Docker `Export`'s ownership guard on the fake daemon — no archive request
  escapes (C9), the `too_large` metric outcome (C10), and the absolute-path branches
  of both walkers (C11 — restore's guard is the load-bearing one; capture's is
  redundant with its top-level-directory check, which the mutant run demonstrated).

Refuted with the verify agents' own evidence, unchanged: the missing FK/delete on
`session_checkpoints` (R1/R9 — the delete tier's blob-then-tombstone path owns
cleanup), the marker upsert riding the pool rather than the lock's connection (R3),
restore-then-materialize ordering (R4 — the platform's pre-existing mount contract),
unbounded concurrent restore spools (R5 — the executor loop is serial), the absent
capture→restore round trip (R6 — refuted as harmless then, and this round's symmetry
test performs it anyway), `markerState` swallowing its query error (R7), the
stopped-container wait loop accepting any Exec error (R8, the same substance as
Codex #7 — the compound scenario cannot occur on this code; an optional nit, left),
and `EXECUTOR_CHECKPOINT_MAX_BYTES=0` as documented-legal (R10 — nothing documents it).

Ten hardening mutants killed, each by exactly the test built for it: the budget check
bypassed, the drain removed, fail-closed reverted to the silent skip, the `Format`
reset removed (the GNU-shape test survives that mutant — Go's writer self-handles
LongLink; the ustar deep-path test is the killer), the non-dir root's trailing slash
restored, the marker upsert's `DO UPDATE` flipped to `DO NOTHING`, `ValidateWorkdir`
gutted, `too_large` collapsed into `error`, restore's absolute-path guard dropped, and
docker `Export`'s ownership check dropped. Not constructible: the K8s walking probe's
unsearchable-ancestor branch (unit-unreachable without a cluster, and kind's root-user
images make the permission scenario moot — the contract suite covers the missing-root
answer), and the cmd startup guards (main glue, outside the tested surface by the
convention slice 3 recorded).

**On the PR, the bots added a round of their own.** The Codex bot's two P2s both
confirmed against source and fixed: the K8s probe's `[ -e ]` follows symlinks, so a
root an agent replaced with a **dangling symlink** read as missing and capture
silently dropped the entry — the probe gained a `-L` arm and the behavior became a
shared contract row, both backends. The first fix documented Docker as resolving the
terminal symlink daemon-side; the verifier's direct measurement on its next pass
refuted that (`GET /containers/{id}/archive` on a dangling symlink answers 200 with
the link member itself, running or stopped) — Docker never had the gap, and the row
pins both. And
restore's validation accepted any relative path, letting a corrupted blob's
`etc/profile` land on the sandbox's real `/etc` through `tar -C /` — members are now
confined to the three durable roots (an `outside-roots` tamper case pins it). Both
fixes' mutants killed: the `-L` arm dropped → the dangling-symlink contract row red
on kind, the root restriction dropped → the tamper case red. CodeRabbit's four: three fixed (the
`markerState` helper now fails the test on a real query error instead of reading as
"no marker" — its R7 shape, refuted as a defect, adopted as hygiene; the `rerootInto`
doc block re-attached to its function after the hardening edit left it hanging on
`limitedWriter`, its stale budget clause cut; the K8s export tar's stderr captured
into the exit-code error) and one answered in place: `session_checkpoints` rows for
deleted sessions were assigned a cleanup owner — first the reaper's deleted tier;
slice 5's acceptance run then corrected that to the API's deleting transaction (a
session whose sandbox the idle tier already reaped never reappears in `Owned`, so a
reaper-owned row would linger forever) — see the slice-5 record.

## Sandbox teardown (plan 24, #64) — slice 3: the reaper's terminal tiers

**Review hardening, landed in the same PR.** The verifier returned PASS WITH FINDINGS
(gate green at 90.44% coverage, all five slice mutants independently reproduced in a
scratch copy, a live probe on the real binary — deleted/archived containers removed
within one 2s interval, the idle one untouched, terminated removed after the flip); its
two concerns (the `EXECUTOR_REAP_INTERVAL` knob missing from cmd/executor's env block
and the compose README table) were fixed before review. The dual review then reshaped
the slice's deleted tier:

- **The deleted tier now requires a tombstone** (Claude review, confirmed twice, the
  round's headline). As landed, `classifyForReap` mapped `ErrNoRows` to the deleted
  tier — but a missing row also describes a holding that was never this deployment's:
  the repo's own dev loop (a compose stack's executor and `make test`'s Docker contract
  suite share the host daemon) would have had the compose reaper force-removing the
  suite's fixtures within a minute, and two deployments sharing a daemon or K8s
  namespace would destroy each other's live sandboxes. Migration 0018 adds
  `deleted_sessions`; `deleteSession` writes the tombstone in its deleting transaction;
  the reaper skips any owned id with neither row nor tombstone
  (`TestReapPassSkipsForeignSandbox`, red before the fix).
- **Codex's P1 — a session revived between the under-lock re-read and `Reap` — was
  refuted with evidence**: no revival writer exists. Archived sessions are read-only
  (`internal/api/events.go:78` refuses every event batch under the session row lock,
  and no unarchive path exists anywhere); `terminated` is set by nothing today and both
  wake paths exclude it (events.go:204-212 — user.message requires idle, interrupt
  requires idle/running); a deleted row never returns. The terminal tiers are
  absorbing states, so the under-lock answer cannot rot.
- Codex's remaining findings, all acted on: the under-lock re-classification now rides
  the lock's own connection and cmd/executor refuses `pool_max_conns < 2` (nested pool
  acquisition under the pinned lock connection could self-deadlock a deliberately tiny
  pool); a failed `pg_advisory_unlock` now closes the connection instead of releasing
  it healthy — the old log line claimed a pool release frees the lock, which is false
  for pgx v5 (session advisory locks survive `Release`); `Run` now joins the reaper
  goroutine before returning (`TestRunWaitsForTheReaperToStop`, red before the fix);
  the `pg_locks` test barrier filters by database and this session's classid/objid;
  and the two unpinned contracts got tests — `TestReapPassContinuesPastAFailingSession`
  (errors.Join isolation) and `TestDeleteSessionSurvivesCheckpointDeleteFailure`.
- From the Claude review's confirmed list: the post-commit checkpoint-blob delete in
  `deleteSession` detached from the request context (a client hangup must not skip the
  one delete the path exists for); the reap metric pinned through a ManualReader
  (`TestReapMetric` — archived and terminated differ only in the label); plan 24's D8
  metric sketch and reap-criteria table annotated with the as-built names.

**On the PR, the Codex bot added one more confirmed P2**: the tiers never checked the
environment kind, so on a shared daemon the platform reaper would destroy an archived
**self_hosted** session's sandbox — the customer's BYOC worker's asset, which never
takes the advisory lock (the plan wrote the `kind = 'cloud'` exclusion for the TTL
tier only). Fixed by making every tier cloud-only: `classifyForReap` joins
`environments.kind`, and the tombstone records the kind (the row being gone by the
time the reaper asks) — migration 0018 amended in-branch before merge.
`TestReapPassLeavesSelfHostedSessions` covers both arms; the discriminating mutants
(each kind check dropped) were killed post-commit.

Hardening mutants killed post-commit: tombstone check dropped → foreign-skip test red
(its pre-fix red), join dropped → `TestRunWaitsForTheReaperToStop` red (pre-fix red),
plus fresh runs for the never-red tests recorded in the PR. Not constructible: a
discriminating test for the unlock-failure connection-close — every SQL-reachable
unlock failure (aborted transaction, dead backend, cancelled context) already destroys
the connection on release, freeing the lock; the guard covers the residual class
(e.g. a pooling proxy) no real-Postgres test can simulate. The cmd startup floor is
main-glue, outside the tested surface by convention. The detached-context blob delete
likewise has no cancelled-request test — httptest offers no clean way to cancel the
request context between the handler's commit and its post-commit tail; the change is
one `context.WithoutCancel` line, verified by reading and by the failing-blob test
covering the same tail. Refuted-and-unchanged, with the
verify agents' own evidence: Run-return-before-reap-exit harms (the pool blocks on
`Close` until conns release), the provision-side re-read (a stale sandbox adoption is
the pre-slice status quo and slice 4's restore recuts it under the same hold).

## Sandbox teardown (plan 24, #64) — slice 2: `Owned`/`Reap` on both backends

**Review hardening, landed in the same PR.** The verifier PASSed twice — the slice, then
the hardening delta — independently reproducing five targeted mutants red in a scratch
copy (the 409-wait reverted, either backend arm's revoker threading dropped, the k8s
delete error swallowed, the gate's ownership label dropped) and running a live
Provision→Owned→racing-`docker rm -f`→Reap→Owned probe against the real daemon. The two
review passes (Codex `gpt-5.6-sol` plain mode; the Opus 5 review workflow, 4 finders +
per-finding adversarial verification) converged on the same substantive finding from
opposite directions: Docker `Reap` tolerated only the 404 a racing remover almost never
produces, while the 409 "removal already in progress" window — measured live at ~150 ms
per removal — surfaced the racer as an error; `removeWaitingGone` now waits that window
out, and the correction came from the verification itself (blanket-tolerating the 409
would break Reap's gone-when-it-returns contract). The k8s "actually gone" wording was
cut down to what a grace-0 delete can promise — the API object, Destroy's own documented
bound. Confirmed test gaps each gained a mutation-checked test: backend.New's revoker
threading (proven with no daemon in the loop — the sentinel revoke error surfaces before
any endpoint contact), k8s delete-error propagation, the gate create payload's ownership
label (the one thing that makes an orphaned gate reapable — a probe dropping it had left
every suite green), empty-label-value exclusion on both Owned paths, and the docker list
error paths. Refuted with evidence rather than fixed: a claimed reap-vs-provision token
window (slice 3's advisory lock owns it), the k8s UID-successor "false success" (a
successor under the reaped pod's name means the reap's own target is already gone — the
wait ended for the right reason), and the
pool-before-provider reorder (validation ordering shifted, no correctness change). The
K8s label-authorizes-reap consequence Codex raised is placed deliberately in
docs/self-hosted-security.md rather than "fixed": within the executor's namespace,
label-set authority implying delete authority is the single-trust-domain assumption the
platform already makes, now stated where an operator reads.

## Sandbox teardown (plan 24, #64) — slice 1: the running-session archive/delete guard

**Review hardening, landed in the same PR.** The verifier returned PASS, independently
reproducing the guard's red (reverting `requireNotRunning` re-failed the new test) and
adding one docs finding, fixed (ARCHITECTURE's sessions.go row now names the refusal).
The Claude review (Opus 5) confirmed three gaps, each closed by a mutation-checked test
or a registry entry: the registry's "rescheduling does not refuse" claim was untested — a
guard tightened to `!= idle` survived the suite; the rescheduling case now goes red on
that mutant. The `FOR UPDATE` row lock was untested — stripping it left the suite green;
`TestArchiveObservesConcurrentRunningFlip` now fails on that mutant. And the documented
"session update must be idle" requirement is silently unenforced — registered in
DIVERGENCES, tracked as #312. Its fourth claim — a deadlock in this diff — was refuted
for the diff, but both reviewers independently converged on the underlying pre-existing
inversion: `deleteSession` locks session-then-token while `gatetoken.Ensure` locks
token-then-session (its successor insert takes the FK's `KEY SHARE`); now #313. The first
Codex pass died in its security-scan plugin (finalization schema error, no verdict — the
rerun was steered to plain review mode). The rerun confirmed the six attacked invariants
otherwise clean and forced two test rewrites: the concurrent test's 300 ms sleep proved
nothing about *where* the archive was blocked (under CI pressure the lockless mutant
could pass by reading the post-commit row), so the commit now waits on a
`pg_stat_activity` barrier that observes the guard's `SELECT … FOR UPDATE` in a `Lock`
wait — the mutant now fails deterministically by barrier timeout; and the goroutine
called `t.Fatalf` off the test goroutine through `tserver.do` (a hang, not a failure, on
transport error) — it now speaks plain `net/http` and reports errors over the channel.

---

## Classified unwritable writes (plan 23) — archived 2026-08-05, delivered in one PR (#306)

Drafted, verified against the reference checkouts, and delivered the same day. The plan's
research record (the SDK's `tools/agenttoolset` answering every write failure to the model
as an `is_error` tool_result, worded by `fsErrorMessage`'s four-entry table with raw
passthrough, no wire error-code taxonomy) was verified claim-by-claim by the independent
verifier at the pinned SDK version before the plan landed (PR #308), and the
implementation followed as designed: `ErrNotWritable`/exit 20 with the reason taken from
the sandbox's own bash strerror on both backends, `PathNotWritableError` carrying it to a
`fileFault` row that normalizes wording the reference's way. TDD red observed on all new
tests before the code (host-bash exit-20 + reason, docker probe classification,
mkdirAll's strerror tail, the toolset table rows, the tightened read-only-root contract
cells). The one design deviation from the plan's sketch: the sentinel and typed error
landed beside their siblings in `sandbox.go` rather than `filefault.go`, and docker's
`mkdirAll` classifies from its exec's captured stderr rather than a second probe — same
mechanism, one exec fewer. The tee mid-stream failure deliberately stays a raw exit 1: a
failure of the transfer, not of the target. Review extended the scope past the plan's
sketch on one docker route: the plan scoped the post-PUT `mv` failure out as reachable
only from configurations the provisioner refuses, and both reviewers disproved that —
the daemon extracts the archive as root, so a root-owned parent under a non-root uid
takes the PUT and refuses only the move, a provisionable posture. The delivered code
asks the same writability probe after a failed rename (a probe that succeeds keeps the
raw error: the transfer's failure, not the target's), measured red-first against a real
non-root image.

---

## GCS-native blob plan (22) — archived 2026-08-04, both slices delivered (#240)

docs/plan/22_gcs-native-blob.md is archived complete. It set out to remove the GCP
deployment's last Google-issued key material — the GCS HMAC key pair that
`internal/blob/s3` needed to reach Cloud Storage through its S3-interop XML API — and both
halves landed. Slice 1 (PR #276): `internal/blob/gcs` on `cloud.google.com/go/storage`,
selected by `BLOB_BACKEND` through the sibling `internal/blob/backend` package, passing
`blobtest.Run` unchanged against a pinned `fake-gcs-server` and, opted in with
`RUN_LIVE_GCS_TESTS=1`, against real Cloud Storage. Slice 2 (the archiving PR): the chart's
keyless `gcsObjectStorage` mode, `deploy/gcp` dropping the HMAC pair and re-pointing the
bucket IAM to the three workload identities, and `bootstrap.sh` shrinking from 313 lines to
157. The sibling issue #241 — the S3 backend's pre-created-bucket mode — landed first
(PR #274) and narrowed the same deployment's *permissions*; this plan removed the
*credential*.

Two of the plan's decisions changed shape against measurement rather than being carried
out as written. Decision 4's absence proof is a one-object **list** probe, because a probe
run against real Cloud Storage found the read path returns the same bare
`storage.ErrObjectNotExist` for a missing object and for a bucket that does not exist, with
no `googleapi.Error` to inspect — `ErrBucketNotExist` appears only on the listing path.
Decision 6 said "both bucket IAM grants re-point"; reading the three binaries' actual use
turned that into three grants, not two: `roles/storage.objectUser` for the controlplane and
executor (Get/Put/Delete) and `roles/storage.objectViewer` for the brain, which only reads.
`objectAdmin` was rejected on a measured difference: it adds exactly four permissions over
`objectUser` — two object-IAM ones the bucket's uniform bucket-level access turns off, and
two object-retention ones that are live but govern retention the platform never sets.

**What slice 2 was verified against, and what it was not.** Its gate is credential-free:
`make gcp-fmt gcp-validate gcp-split-check gcp-lint`, the three run-rather-than-read
tooling tests (`gcp-bootstrap-test`, `gcp-split-check-test`, `gcp-dbinit-test`), all four
chart object-storage modes rendered with every guard fired, and a new CI helm step
asserting the keyless mode carries no credential key and reaches all three processes. No
`terraform apply` was run and the mode-2 acceptance was not re-run: both cost money and are
interactive on purpose (CLAUDE.md's `gcp-*` note), so they are an operator action. The
migration path for a deployment that predates #240 is written out in docs/deploy-gcp.md
rather than automated: the three bucket bindings added out of band first (no ordering of
the two Terraform states alone is gap-free, since one apply adds the new grants and drops
the old ones), then the deployment moved and reconciled, then the HMAC key deactivated and
deleted, and only then `terraform state rm` and the deletion of the three retired
foundation resources. That order is load-bearing at both ends — the key must go before the
service account, because deleting the account takes its keys with it and strands the
secret.

## GCP deployment plan (20) — archived 2026-08-03, all five slices delivered (#20)

docs/plan/20_gcp-deployment.md is archived complete. What it set out to deliver — a
supported, documented, acceptance-proven path to run the platform on GKE with
Google-managed backing services — exists in `deploy/gcp/` (a `foundation/` applied once
and never destroyed, an `environment/` created and destroyed freely), in the chart's
Cloud-native seams, and in [docs/deploy-gcp.md](./deploy-gcp.md). The plan itself landed
approved in PR #243. Slice 1: GCS delete convergence in `internal/blob/s3`, in two PRs —
deleting an already-deleted object converges (PR #245), then a bare 404 stops reading as a
missing object (#244, PR #252). Slice 2: sandbox containment and
placement, in three PRs — the runtime's seccomp filter (#246), an opt-in ephemeral-storage
cap (#247), and pinning sandbox pods to a node pool of their own (#248). Slice 3:
`internal/secrets/gcpkms`, the Cloud KMS credential cipher, with its own live tier and its
ceiling made honest (PR #249). Slice 4a: the staging Terraform (PR #250), with the
Cloud Build API moved into `foundation/` when the documented order proved unrunnable
without it (PR #253); slice 4b: the **mode-1** acceptance on GKE (PR #256, record below).
Slice 5a: the mode-2 configuration —
private nodes, Cloud NAT, private-IP Cloud SQL, the Docker Hub mirror, and a platform
database role outside `cloudsqlsuperuser` — plus the deploy guide (PR #259). Slice 5b: the
**mode-2** acceptance run, its three findings, and this archiving (the record immediately
below).

The plan states its own limits and they survive it: this delivery is production in
*shape*, not a readiness verdict. The three prerequisites it names — a production caller of
`Sandbox.Destroy` ([#64](https://github.com/OpenSDLC-Dev/managed-agent-platform/issues/64)),
TLS in front of the control plane, and host-level isolation for model-directed commands —
are unmet by design, each for a reason written down rather than deferred silently. The
follow-on work it scoped rather than built is filed:
[#236](https://github.com/OpenSDLC-Dev/managed-agent-platform/issues/236) (Vertex AI
provider), [#237](https://github.com/OpenSDLC-Dev/managed-agent-platform/issues/237) (the
standalone-gate plan that would unblock gVisor), and
[#238](https://github.com/OpenSDLC-Dev/managed-agent-platform/issues/238) (warm-pool
sandboxes).

## GCP mode-2 acceptance — Cloud SQL + GCS + Cloud KMS on GKE, real `ant` CLI (run 2026-08-03) — ✅ passed

The production-shaped half of plan 20, run end to end against the live staging
project: the platform on GKE with **no bundled services at all**, every
credential in a pre-created Secret, and each backing service reached with this deployment's
own credential rather than the operator's — three different kinds of credential, itemised
below, because flattening them into "its service account" would not be true of Cloud SQL.
Nothing was exposed — the whole battery ran over `kubectl port-forward` (Decision 8).

**The build-up, and what it incidentally re-proved.** `environment/` had been destroyed
after the mode-1 run, so this run began by rebuilding it on the surviving `foundation/` —
which is the Decision-9 teardown proof executed a second time, in mode 2:
`terraform apply` created all **34** resources with no KMS name collision (the key ring and
crypto key are only *read* here); `make gcp-bootstrap` reconciled the surviving Secret
Manager secrets against freshly created infrastructure — the surviving database password
authenticated against the **new** Cloud SQL instance, and the stored GCS HMAC pair against
the **new** bucket, both by authenticated call rather than by inspection; and a vault
credential created *after* the rebuild round-tripped through the gate (below). The four
images were one Cloud Build (3m07s); `controlplane`, `brain` and `executor` are three tags
on a single digest (`sha256:d083eb16422c…`), so they cannot drift, and `gate` is the fourth.

**The database role is not a Cloud SQL superuser — asserted against the real thing.**
`make gcp-db-init` passed on its first run against a live Cloud SQL instance, which is the
first execution of slice 5a's hardening outside its unit suite:

```
NOTICE:  dbinit: role=map superuser=f createdb=f createrole=f bypassrls=f
         in_cloudsqlsuperuser=f owns=map encrypted=t
ok: map is a non-superuser, outside cloudsqlsuperuser, owning only map
```

The assertion slice 5a added last — that the role's membership set is *exactly* itself, its
group role and `pg_database_owner` — was the one flagged as most likely to false-fail on a
real instance. It did not: Cloud SQL's `CREATE ROLE … LOGIN IN ROLE` grants membership in
one direction only, and the `GRANT map TO CURRENT_USER` the file needs for the ownership
transfer runs the other way, so the set closes cleanly.

**Acceptance, all through the real `ant` CLI 1.21.0.**

- *Sessions and the async loop.* Wire-correct prefixes throughout (`agent_`, `env_`,
  `sesn_`, `sevt_`, `vlt_`, `vcrd_`, `sesrsc_`, `file_`, `skill_`). A bash turn closed the
  loop — `agent.tool_use` → executor → `agent.tool_result` → `agent.message` →
  `status_idle end_turn` — and the tool's output was `map-sesn-292hrehmcbdr7t74w1f2r6dp`,
  the sandbox pod's own hostname, so it ran in the per-session pod rather than the executor.
- *Sandbox placement, bounds, and the mirror.* The pod landed on a sandbox-pool node with
  `map.opensdlc.dev/sandbox` in both its nodeSelector and its toleration,
  `allowPrivilegeEscalation: false`, and `NET_RAW`/`SETUID`/`SETGID` dropped. Its image was
  `…/map-dockerhub/library/debian:stable-slim` — slice 5a's Docker Hub mirror serving the
  sandbox path, which mode 1 never exercised because its third-party images were the
  bundled services instead.
- *`file-answer`.* A file uploaded through the Files API landed in GCS
  (`gs://…-map-blob/files/file_ysnjte6v8wwj5mq6zqvr1y09`), mounted as a session resource,
  and the model read the mount and returned `marlin-000a256b` — a token generated for this
  run that appears in no prompt.
- *`skill-answer`.* A skill uploaded as a zip, injected as Level-1 metadata and
  materialized: the model read `SKILL.md`, then `answer.txt`, and returned
  `kestrel-a8dce216` exactly.
- *HITL.* An `always_ask` toolset suspended the first tool call —
  `stop_reason: {"type":"requires_action","event_ids":[…]}` — and a `user.tool_confirmation`
  with `result: allow` released it into `agent.tool_result` → `agent.message` → `end_turn`.
- *The egress gate, with a vault, on Cloud KMS.* For a `limited`, vault-attached session the
  executor attached the gate as a **native Kubernetes sidecar** (an `initContainers` entry
  with `restartPolicy: Always`) holding `NET_ADMIN`, beside a sandbox container that drops
  `NET_RAW`/`SETUID`/`SETGID`. Three things were then shown separately:
  - The sandbox held only the placeholder: `printenv M2_TOKEN` returned
    `vltph_0875d38c504402092c65b2a398b38113`.
  - The origin received the real secret. A plain-HTTP request through the gate to an
    allowed host echoed back an `Authorization` value whose SHA-256 was
    `dc897c7e6d532655da9e5c75d4ef278b51d157fd404fa5e9c8dd210e3a793de1` — byte-identical to
    the stored secret's hash. Only the hash was ever printed. Since the ciphertext lives in
    Cloud SQL and the key in Cloud KMS, this single equality proves the whole mode-2
    credential path: store → KMS decrypt → substitute at the gate.
  - Both fail-closed layers hold. A disallowed host was refused by the gate
    (`403 host not permitted by the environment's networking policy`), and a connection
    that bypassed the proxy entirely — straight to a public address from inside the
    sandbox — **timed out**, because the gate's rules live in the pod's network namespace.
    The mode-1 record proved the policy; this adds the structure underneath it.

**Every backing service was reached with this deployment's own credential rather than the
operator's — three different kinds of credential, and the distinction matters.**

- *Cloud KMS: Workload Identity, no key material anywhere.* Cloud Audit Logs cannot show
  this — KMS crypto operations are data-access logs and are off by default — so it was
  established directly: a pod running under the chart's controlplane ServiceAccount asked
  the GKE metadata server who it was and got `map-controlplane@…iam.gserviceaccount.com`;
  the same probe under the executor's ServiceAccount got `map-executor@…`. Neither is the
  node service account, which is what the `iam.gke.io/gcp-service-account` annotations
  exist to produce, and the node account holds no role on the key.
- *GCS: the `map-storage` service account's HMAC pair* — a static credential belonging to
  that account, not Workload Identity. Its only roles are `roles/storage.objectAdmin` and
  `roles/storage.legacyBucketReader` **on the one bucket**, and the second is not
  decoration: `s3.New` calls `BucketExists` before returning a store, which needs
  `storage.buckets.get`, which `objectAdmin` alone does not grant. All three processes
  logged `object storage configured` at startup, so that call succeeded — which is
  Decision 11's privilege set proving itself sufficient as well as minimal.
- *Cloud SQL: **no Google identity at all**.* This run took the direct private-IP path the
  guide documents — `sslmode=require` from inside the VPC — so the credential is the
  platform's own non-superuser **database** role and its password. The Cloud SQL Auth Proxy
  path, which is the one that would involve `roles/cloudsql.client` and a per-component
  Google identity, was not exercised; the guide already says the chart templates no sidecar
  for it. (#269 templated it afterwards, and gave the brain the identity it lacked — still
  unexercised on a live cluster, so what this record says about the run stands.)

**Traces reach Cloud Trace, and the pagination trap reproduced.** 82 traces over the run,
including 11 `model_turn`, 4 `google.cloud.kms.v1.KeyManagementService/Encrypt` — the KMS
calls traced, which mode 1 had nothing to show — 2 `egress_request` from the gate, 9
`GET /internal/v1/gate/config`, and the HTTP server spans for every management route
exercised. The first page came back with 22 traces and a `nextPageToken`; following it
produced 60 more. The mode-1 record's warning about an empty or short first page now has a
second data point.

**Four findings, all fed back as fixes in the slice-5b PR — and the first one is a real
defect in the delivered teardown path.**

0. ***`make gcp-env-destroy` could not complete on any environment that had
   `make gcp-db-init` run against it.*** The destroy removed 21 resources and then stopped:

   ```
   Error: failed to delete database "map". Detail: pq: must be owner of database map.
   (Please use psql client to delete database that is not owned by "cloudsqlsuperuser")
   ```

   The cause is slice 5a's own design meeting the Admin API. `dbinit.sql` deliberately
   transfers the platform database to the platform's own role — that is the containment the
   whole slice exists to establish — and the Admin API's database-delete runs as
   `cloudsqlsuperuser`, which is not a member of that role and therefore cannot drop what it
   owns. Slice 4b's teardown proof passed because mode 1 never runs `gcp-db-init` at all, so
   no destroy had ever met this.

   The obvious remedy — hand ownership back before destroying — is not merely awkward, it is
   **impossible**: the instance has no public address, so only a Pod in the cluster can run
   SQL against it, and Terraform destroys the cluster *before* it reaches Cloud SQL. By the
   time the delete is attempted there is nothing left that could have prepared for it. The
   fix is therefore `deletion_policy = "ABANDON"` on `google_sql_database.map`, which drops
   the resource from state without calling the API and lets the instance destroyed in the
   same run take the database with it — the lifetime that was always true. This run's own
   destroy got *past this finding* by removing the resource from state by hand and
   re-running — exactly the manual step the fix removes. It did not finish the teardown:
   the next wall is below, and it is a different one.

1. *The dbinit record omitted `REPLICATION`.* Slice 5a added the assertion
   (`dbinit.sql`) and a row for it in the deploy guide's asserted-properties table, but not
   the corresponding field in the summary `RAISE NOTICE` — so the property was enforced and
   the record that evidences it was silent. Found by reading the live output against the
   table. The NOTICE now carries `replication=%`, and `dbinit_test.py` asserts it. (The
   suite ends this PR at **83** checks rather than 80, because the review that followed
   found the same omission one role along — see the hardening note below.)
2. *The guide's collector paragraph was under-specified, in two sequential ways.* The
   platform builds `otlptracegrpc`, `otlpmetricgrpc` **and** `otlploggrpc` against the one
   `OTEL_EXPORTER_OTLP_ENDPOINT`, so a collector declaring only a `traces` pipeline made
   every process print `Unimplemented … LogsService`; declaring `logs` and `metrics`
   pipelines took that to zero on all three. Fixing it then exposed the second trap: the
   `googlecloud` exporter drops the logs signal with `no log name provided` until
   `log.default_log_name` is set. Both are now in the guide, together with the honest
   limit — after the fix the platform emitted no further log records at all (the collector
   saw zero logs-signal batches across two ten-minute windows), so **no platform log entry
   was observed arriving in Cloud Logging**; the fix is proven only to the extent that
   nothing is dropped any more. On GKE the containers' stdout reaches Cloud Logging through
   the node's own agent regardless, which is why the gap is easy to miss.
3. *The guide claimed mode 2 had never been accepted.* True when written; this run is what
   changes it.

**Teardown needed several runs, and only the first failure was a defect.** Run 1 removed 21
resources — the cluster and both node pools, the NAT and router, the subnetwork, both
Artifact Registry repositories, the GCS bucket, the Cloud SQL administrator and every IAM
binding — and then stopped on finding 0 above, leaving the database, the instance the
database blocks, and the eleven resources downstream of that instance. So all but one
billable resource was already gone when the defect fired; what it stranded was the running
Cloud SQL instance.

Run 2, after the database was taken out of state by hand, removed that instance — one
tracked resource, and the last billable one — and then failed on the VPC peering with
`Producer services (e.g. CloudSQL, Cloud Memstore, etc.) are still using this connection`,
because Cloud SQL releases the peering asynchronously and the delete landed while the
release was still in flight. Subsequent runs kept hitting the same wall, and within this
run it never came down: **25 further destroy attempts over about four hours** — ten at
five-minute intervals, then fifteen at ten — all failed the same way, with the instance
long gone from `gcloud sql instances list` and the peering still `ACTIVE / Connected`.
The manual escape does not open it either. `gcloud services vpc-peerings delete` fails with
`FLOW_SN_DC_RESOURCE_PREVENTING_DELETE_CONNECTION`: a producer-side resource inside
Google's own project still holds the connection, and nothing on the consumer side can
reach it.

**Four hours was never going to be enough, and the review pass is what established that.**
Google documents the interval — *"if you delete a Cloud SQL instance, you receive a success
response, but the service waits for four days before deleting the service producer
resources"*
([private services access](https://cloud.google.com/vpc/docs/configure-private-services-access#delete-private-connection)).
So this is not GCP being slow, it is GCP being documented: no number of retries inside one
working session can succeed, and the run's four hours of them were spent against a wall
with a four-day clock on it. The first draft of this record called the timing mysterious
and told operators a next-day re-run would "usually" finish it — a frequency claim built on
zero observed successes, caught by both reviewers, and replaced with the figure above.

One thing was deliberately *not* tried, and the same document explains why it should not
be. Force-deleting the consumer-side peering (`gcloud compute networks peerings delete`)
looks like the way out, but Google's guidance is *"Don't attempt to delete a private
connection by deleting its associated VPC Network Peering connection directly"* — creating
a private connection afterwards can then fail, recoverable only by re-creating it with the
same allocated range names. For a residue that costs nothing, waiting beat inventing state.
Filed as [#270](https://github.com/OpenSDLC-Dev/managed-agent-platform/issues/270), whose
remaining half was that `main.tf` still framed that manual command as the escape "if a
retry is not enough" without saying it is subject to the same four days — closed by the
follow-up PR that reworded the comment to match the guide.

What that leaves behind is worth stating precisely rather than rounding to "clean": eleven
resources — the VPC, the reserved peering range, the service-networking connection and
eight API enablements — **none of which is billable**. Project-wide, after run 2 there was
no cluster, no Cloud SQL instance, no Artifact Registry repository, no bucket and **zero
Compute Engine disks**. So the cost was settled by run 2 and everything after it is
bookkeeping. That failure is GCP's timing rather than a fault in the configuration, but it
is reliable enough on a private-IP instance that the guide now tells operators to expect
more than one run — and to accept the non-billable residue as an end state rather than
chase it. `foundation/` is untouched by design.

**A hazard that mode 2 structurally does not have.** The mode-1 record's
orphaned-PersistentVolume trap **cannot fire here**: mode 2 runs all three bundled services
off — `existingSecret` does not disable them, it makes leaving them on a render error — so
the release renders no StatefulSet and claims no volume; the run
finished with zero PVCs and zero PVs, and the only disks in the project were the four node
boot disks the destroy reclaims. The OTel collector's Google service account and its two
project role bindings were created by hand for this run and removed after it.

**Review hardening, landed in the same PR — and it found a fifth defect the run did not.**
The verifier's first pass returned **FAIL**, correctly: the commit it reviewed shipped an
acceptance record claiming "`terraform destroy` removed all 34 resources" while the run it
recorded had stopped at 21 on finding 0. That is the failure mode this whole file exists to
prevent, caught in the artifact the slice delivers; the record above is the corrected
account, and a second pass on the fixed tip returned PASS. It then caught two more accuracy
defects the corrected text had introduced — a teardown paragraph whose run-2 attribution
could not be squared with its own resource arithmetic (the cluster, bucket and registry went
in run 1, not run 2), and this list's own stale "80 checks".

The Codex pass (`gpt-5.6-sol`, `ultra`) returned six findings, and the one with teeth was
**structural, not editorial**: `dbinit.sql`'s **group-role** assertion listed
`SUPERUSER`/`CREATEDB`/`CREATEROLE`/`BYPASSRLS`/`LOGIN` but not `REPLICATION`. The platform
role can `SET ROLE` to that group, and the file's own comment says anything the group holds
is one `SET ROLE` away — so a group role granted `REPLICATION` passed the check while the
summary still printed the platform row's `replication=f`, and the record read clean. The
asymmetry was made *visible* by finding 1 above: adding `replication=` to the NOTICE put the
two assertions side by side for the first time. `LOGIN` was already in that list and is not
`SET ROLE`-reachable either, so the criterion was always "the group holds no privilege
attribute", not the narrower reachability argument — `REPLICATION` was simply missing.
Fixed, with a test case proven red against the pre-fix SQL by both the implementer and the
verifier independently; the suite is 83 checks.

Codex's other five were accuracy defects in this record, and the sharpest was real:
*"every backing service was reached as the deploy guide's own service account"* is **false
of Cloud SQL**, which this run reached over the direct private-IP path with no Google
identity at all. The record now names three distinct credential kinds instead. Also fixed:
`existingSecret` makes leaving the bundled services enabled a render error rather than
disabling them; slice 1 landed in two PRs, not one; there is no `blob.Open`; and two forward
references to "slice 5" outlived its delivery.

**Two observations that are not defects.** Unlike mode 1, where the three platform pods
restart two or three times on a first install while the bundled Postgres comes up, all
three reached `Running` on the **first** attempt with zero restarts — Cloud SQL was already
serving, so there was no DSN host to wait for. And #64 is unchanged and visible: the five
sessions this battery created left five sandbox pods `Running` at teardown, one apiece,
each still holding its CPU request.

## Outcomes plan (21) — archived 2026-08-03, all five slices delivered (#77, absorbing #161)

docs/plan/21_outcomes.md is archived complete: the reference's define-outcomes surface — `user.define_outcome` (text and file rubrics, `initial_events` on session create), the platform-provisioned grader loop with revision feedback up to `max_iterations`, the `span.outcome_evaluation_start/_ongoing/_end` trio, the `outcome_evaluations[]` projection, and the `/mnt/session/outputs/` harvest into the Files API — runs end to end and is verified against the reference doc's own example. Slice 1: SDK bump v1.59.0→v1.61.0 with the wire-schema verification record below (PR #255). Slice 2: define_outcome acceptance + storage + rendering + `initial_events`, with interrupt settlement pulled forward so mid-outcome chaining works (PR #257). Slice 3: the grader loop, transcript-stage (PR #258). Slice 4: the `outputs_harvest` work kind, the per-path deliverables snapshot, and the grader's deliverables input (PR #260). Slice 5: the full-chain acceptance below plus docs settlement (the archiving PR). Two platform fixes were forced by the live acceptance and landed in the slice-5 PR: per-route `max_tokens` on model-provider config, and the outputs-path line in the outcome charge. Deliberate divergences and inferences are in docs/DIVERGENCES.md (the plan-21 entries all *Tracked: #77/#78*); the as-built system in docs/ARCHITECTURE.md.

## Outcomes acceptance — the doc's define-outcomes example, three clients, real model (run 2026-08-03) — ✅ passed

The reference doc's DCF example (<https://platform.claude.com/docs/en/managed-agents/define-outcomes>) driven against the full compose stack (controlplane + brain + executor + Postgres + MinIO + OpenBao) with a real model behind the Anthropic-protocol route (MiniMax-M3 via the `.env` gateway), by three independent clients:

- **Go SDK leg (anthropic-sdk-go v1.61.0, typed end to end).** `TestLiveDefineOutcomesAcceptance` runs the doc flow twice — file rubric and text rubric — with `assertNoExtras` on the file, session, and outcome-evaluation resources. File-rubric: session `sesn_fwd8vp7a635s8j7j78x3scj5` reached `satisfied` with one deliverable (`Costco_DCF_Model.xlsx`, 61,202 bytes, correct xlsx mime) in 609s. Text-rubric: `sesn_antqq6tn9ev1nddccn7ncqak` reached `satisfied` with two deliverables (`Costco_DCF_Model.xlsx` + `build_dcf.py`) in 576s. Every deliverable downloaded byte-count-identical to its `size_bytes`. The harness fails any `satisfied` outcome with zero harvested files — the assertion the discovery runs earned (below).
- **Real `ant` CLI leg (v1.21.0, built from the local checkout, over `--base-url`).** The doc page's Note variant: `beta:sessions create --initial-event` carrying the `user.define_outcome` with a **file rubric** (`beta:files upload` first) created session `sesn_4vr1x915wnpb0tz29e7fhsgk` directly in `running`; a mid-outcome `beta:sessions:events send user.message` was accepted; the poll reached `satisfied` at **iteration 1** — the revision loop live: the grader's iteration-0 feedback drove a rebuild, and the iteration-1 `span.outcome_evaluation_end` references its start event, carries usage, and settles to `status_idle end_turn`. The deliverable listed via `beta:files list --scope-id` and downloaded via `beta:files download` — `file(1)` reads it as `Microsoft Excel 2007+`, size matching `size_bytes`.
- **Raw-wire curl leg (the doc's four curl blocks, byte-faithful).** Multipart rubric upload, session create + define_outcome, the doc's own `jq -r '.outcome_evaluations[] | "\(.outcome_id): \(.result)"'` poll (observed `pending` → `running` → `satisfied` at iteration 0 — the no-revision path), and the files list + `/v1/files/{id}/content` download, on session `sesn_2zwc3nejcgz3dn4f1580xbbq` with three deliverables (`README.md`, `build_dcf.py`, `Costco_DCF_Model.xlsx`). Headers as printed in the doc (`x-api-key`, `anthropic-version`, `anthropic-beta: managed-agents-2026-04-01`) — accepted and ignored per the platform's beta-header contract.

Two discovery runs preceded the recorded one, each converting a live failure into an in-PR fix (the vaults-acceptance precedent). Run 1: the model's whole-workbook `write` tool call was truncated at the anthropic adapter's 8192 `max_tokens` fallback mid-JSON (`model_request_failed_error`, retries exhausted) → the per-route `max_tokens` config knob, with the compose route set to 32768. Run 2 (rounds 3): both rubric variants graded `satisfied` with **zero** harvested deliverables — the agent wrote to `/workspace` because nothing named the outputs directory → the outcome charge now ends by naming the deliverables contract, and the harness hard-fails a hollow pass. The grader's explanations in the recorded run cite the deliverables sheet-by-sheet against the rubric criteria.

Client-side accommodations, none touching the wire: the CLI's `--model` flag is typed `map[string]any` (its usage text notwithstanding), so agent create takes the `model_config` object form `{id: …}` — the server accepts both forms per the SDK schema; the CLI transcript's final download was re-issued with the file ID passed literally after a `--transform` guess extracted the whole object; and the `ongoing` heartbeat was not observed live — grading cycles completed inside the 30s cadence (the rehearsal pins the no-heartbeat path; the firing path itself has only unit coverage of the event shape, no end-to-end exercise yet).

**Review hardening, landed in the same PR.** The verifier returned PASS WITH FINDINGS — three docs-accuracy defects (an over-attributed mid-outcome `user.message`, an overclaimed `assertNoExtras` scope, an inverted heartbeat parenthetical), all fixed. The Codex pass found the one substantive defect: the live leg consented via `RUN_LIVE_MODEL_TESTS`, so the documented cents-level provider smoke would have silently bought whole agent sessions — the exact failure modeltest's tier contract names; the leg now carries its own `RUN_LIVE_ACCEPTANCE_TESTS` tier. The Claude review (Opus 5) put nothing over its confidence bar but surfaced two real nits fixed here: no `-timeout` guidance for a leg whose two 25-minute variants exceed go test's 10-minute default (the doc comment now spells the invocation), and a stale `TestRehearsalDCF*` glob in the package comment. CodeRabbit added three keepers — the SSE watcher now closes its stream, the Helm references state `max_tokens` must be positive or the brain fails at startup, and ARCHITECTURE's `provider.go` row names `MaxTokens` — and its remaining threads were refuted with evidence: the live leg cannot sweep containers on a stack it reaches only over HTTP, a `Close` on the sandbox provider for a process-lifetime transport is speculative surface, and the "future-dated" records carry the runs' actual 2026-08-03 timestamps.

## Blob absence proof (#244) — rejected alternatives, 2026-08-02

The narrative is in CHANGELOG.md. What it cannot hold is why the fix does not look like the
remedy the issue itself proposed.

**Evaluated and rejected: a ranged GET.** The issue's own leading option was to learn absence
from `Range: bytes=0-0` rather than a HEAD, so an error response *could* carry the document,
and it priced the option honestly: empty objects, the 200-vs-206-vs-416 variation across
endpoints, an extra request on the hot path, and reader/size handling all to be worked out.
Every one of those costs is an artifact of the range, not of the requirement. `minio.Core` —
minio-go's low-level API, plain S3 on the wire — exposes the same `GetObject` **eagerly**,
returning `(io.ReadCloser, ObjectInfo, http.Header, error)` from one unranged GET. No `Range`
header means no 206/416 question and no empty-object special case; the reader and the size
are what the call already returns; and because `Get` was going to issue that GET on the
caller's first read anyway, the request replaces the `Stat`'s HEAD instead of joining it. The
ranged GET buys nothing the eager GET does not, and costs a round trip.

**Evaluated and rejected: no fix for `Delete`'s header override.** The issue left that residue
open on the ground that the actor required — a server contradicting its own error document,
or an intermediary injecting a MinIO-dialect header — could equally forge a well-formed
`NoSuchKey` body, which is out of scope for any remedy. True, and not a reason to leave it:
forging a document takes an adversary, while contradicting one takes only a buggy proxy, and
the transport wrapper that closes it is small enough that the asymmetry it removes is worth
more than the lines. The forged-document case remains genuinely unclosable and is documented
rather than defended against.

**Not done: `Get`'s `blob.ErrNotFound` kept for bare 404s.** Preserving today's behavior for
reads while hardening only `Delete` was the conservative option, and it was rejected because
the two failure modes differ only in severity, not in kind — a read told "no such object"
when it was refused is a wrong answer given confidently. No caller loses a client 404 by the
change: both API download paths already mapped *every* `Get` error, `ErrNotFound` included,
to a 500 (`internal/api/files.go`, `internal/api/skills.go` — "a row whose object is gone is
an operator incident, not a client 404"), and the executor's two readers still skip the mount
or the skill and carry on. What moves is the outcome they record, from a miss to a failure,
which is the point of the change.

**Evaluated and rejected: relaxing `Get`'s proof again for AWS delete markers.** Review found
one absence that arrives with no document to demand. AWS answers a GET for a key whose current
version is a delete marker with a 404 carrying `x-amz-delete-marker: true`, `Content-Type:
text/plain` and no body at all — its GetObject reference's "If the Latest Object Is a Delete
Marker" sample response, which stands in deliberate contrast to the `<Error>` document the
sample immediately above it carries. On a versioned bucket that is the ordinary state of every
deleted key, so demanding the document would have broken `ErrNotFound` for the whole store
there. Dropping the document requirement for reads would have undone the fix; reading the
header inside the absence check was impossible, since `minio.ErrorResponse` carries no headers.
So the transport translates: on that one answer it writes in the error document the header
stands for. The translation cannot launder an ordinary bare 404 into absence, because a
misrouting proxy's 404 does not carry an affirmative AWS delete-marker header — which is the
whole point of asking for an affirmative signal rather than accepting a missing one.

---

## Sandbox hardening (plan 19) — archived 2026-08-01, delivered in one PR (#65)

docs/plan/19_sandbox-hardening.md is archived complete: every sandbox is now created with cgroup limits and capability drops by default, with a memory cap, a read-only root filesystem, a non-root uid and a Kubernetes `runtimeClassName` available on request. The narrative is in CHANGELOG.md; what follows is only what a changelog cannot hold — the alternatives that were evaluated and rejected, and the measurements that decided them.

- **Failing `Provision` on Kubernetes when a pids limit is configured** — the fail-closed shape this codebase normally prefers, and the honest one: a security control the backend cannot enforce would never be silently ignored. Rejected because the platform default is *on* (512), so it would have broken every Kubernetes deployment out of the box for a control the cluster expresses elsewhere entirely — the kubelet's `podPidsLimit`. What landed instead makes the asymmetry structural rather than hidden: the shared contract's pids row is registered only for a backend declaring `Harness.EnforcesPidsLimit`, `TestPodSpecIgnoresPidsLimit` pins the Kubernetes side as deliberate, and docs/DIVERGENCES.md carries the entry. Measured while deciding: a pod under a 500m CPU limit on kind reads `/sys/fs/cgroup/pids.max` as the node default (9517), and `k8s.io/api` v0.36.2 `core/v1` defines no pids `ResourceName` at all.
- **Putting the hardening on the provider config rather than on `sandbox.Spec`** — less code, and arguably the more honest home for what is deployment configuration. Rejected because the acceptance asks the *shared contract suite* to cover the controls, and a per-`Spec` knob lets one row provision a differently hardened sandbox from the same provider; a provider-config knob would have needed a second harness hook per dimension.
- **A tmpfs for the read-only-rootfs writable mounts on Docker** — the obvious choice, and wrong. The contract row caught it before review did: the daemon refuses `PUT /containers/{id}/archive` on a read-only-rootfs container with `http 400: container rootfs is marked read-only` when the destination is a **tmpfs**, and allows the same PUT when the destination resolves into a **volume** (both measured directly against the daemon, with `docker cp` into a container carrying one of each). Every file that backend writes goes through that endpoint, so a tmpfs workdir would have shipped a sandbox that runs commands but can never receive a file — no skill materialization, no file materialization, no `write` tool. Anonymous volumes need no lifecycle of their own: `removeContainer` already deletes with `v=1`, verified to take them away with the container (28 → 30 → 28 volumes across a create/delete cycle). The residue is recorded rather than papered over — a fresh anonymous volume takes its ownership from the image's directory when the image ships one and is otherwise root-owned `0755`, so on Docker a read-only root makes the workdir *exist* for a non-root uid but does not make it *writable*; on Kubernetes the kubelet's world-writable `emptyDir` does both (`drwxrwxrwx`, verified with `runAsUser: 65534`).
- **Letting a CPU limit become the Kubernetes request** — the default when no request is given, and it would have turned containment into a capacity decision nobody made: a 2-CPU limit reserves 2 CPUs per sandbox pod and can make it unschedulable on a small node, a CI kind cluster especially. The provider pins the request to `min(limit, 100m)` instead. Memory keeps request = limit, which is correct for a resource that cannot be throttled, and is opt-in anyway.
- **Defaulting the memory cap on** — rejected: an OOM kill lands in the middle of a task, which is a worse failure than the throttling a CPU quota causes, and the issue's acceptance names pids and CPU only. The knob exists and is off.

**Review hardening, landed in the same PR.** The first cut had three defects that
would have shipped a hardening flag nobody could safely turn on; each is now
pinned by a mutation-checked test (the fix reverted, the test observed to fail).

- **A read-only root filesystem broke the `bash` tool outright** (Claude review,
  measured against the daemon). The persistent shell keeps every session's cwd
  and environment under `/var/lib/map-shell`, which is on the container's root —
  so the *first* bash call of every session hit `EROFS`, and hit it as a
  **backend fault**: the tool was left unanswered and the work item reclaimed,
  rather than the model seeing an error. The sandbox contract row could not see
  it (it exercises `Exec` and `WriteFile`, never `shell.Run`) and the shell
  suite provisioned unhardened sandboxes. The same class hid a second path:
  session file resources land under `/mnt/session/uploads/<file_id>` (Codex),
  where materialization would have logged a failure and continued without the
  file. Both paths are now in one shared list, `sandbox.WritablePaths`, asserted
  by the contract row and by a new shell row that provisions a read-only-rootfs
  sandbox; reverted, it reproduces `mkdir: cannot create directory
  '/var/lib/map-shell': Read-only file system` exactly.
- **`SANDBOX_RUN_AS_USER` could silently disable the egress gate** (Claude
  review). The gate's owner-match firewall ACCEPTs uid 65532, so setting the
  sandbox to run as it — distroless's `nonroot`, the most copy-pasted non-root
  uid, and the one the security doc already flagged as dangerous for an *image*
  — would have let every tool process leave the namespace unfiltered with
  `allowed_hosts` void and nothing logged. #196 reached through a knob this
  change itself introduced. `Hardening.Validate` now refuses it on a gated
  session and both providers call it before contacting anything; 65532 moved to
  `gaterun.DefaultGateUID` so cmd/gate and the providers cannot disagree.
- **The on-by-default CPU cap would have failed every provision on a small
  host** (Claude review, measured). The Docker daemon rejects a container asking
  for more CPUs than the machine has, so two CPUs on a one-vCPU host meant a 400
  per session rather than an error at startup. The provider now clamps to the
  daemon's own count, read once and logged when it clamps; a daemon that will
  not answer leaves the value alone, so a failed probe can never widen a cap.
- **A large `SANDBOX_CPU_MILLIS` wrapped to "no limit"** (Codex): millicores ×
  10⁶ overflows int64 above ~9.2×10¹² and lands on exactly zero, which
  `omitempty` then drops. Refused at parse time instead. Capability parsing was
  laxer than it claimed for the same reason — `0`, `_`, `123` and
  `CAP_CAP_NET_RAW` all passed a character-class check and would have failed
  every container create instead of this deployment's startup — and `none` was
  matched case-sensitively while every other value is upper-cased, so `NONE`
  became a capability literally named NONE.
- **The wiring nobody tested.** `Hardening: cfg.Hardening` in the executor and
  the worker is the one line that makes "on by default" true for every real
  deployment, and deleting either left the whole suite green (Claude review):
  the contract rows pass a Hardening straight to `Provision` and never travel
  through those packages. Both now have a row.
- **The Helm template silently dropped an explicit zero** (verifier). `{{- if not (empty $value) }}` is true of Helm's int `0` and of `false`, so an operator writing an unquoted `cpuMillis: 0` to turn a cap **off** had that ignored and got the executor's 2000-millicore default — the exact "silently changed configuration" failure the rest of the change refuses. Measured both ways (`--set cpuMillis=0` rendered nothing; `--set-string cpuMillis=0` rendered `value: "0"`). The test is now `not (or (kindIs "invalid" $value) (eq (toString $value) ""))`, and CI asserts the `0`/`false` passthrough.
- **The plan promised a `STATE.md` update the PR deliberately does not make** (verifier). The non-update is correct — this plan is archived in the same PR, so at merge nothing here is in flight and STATE.md's incumbent active work stays the tracked item — but the plan's "What lands" list said otherwise. Corrected there, with the reason.
- **The `bash` description was the one sandbox-tool string that still matched the SDK's verbatim**, and now deliberately does not (verifier, recorded for completeness). Registered in docs/DIVERGENCES.md rather than left as an unregistered mismatch, since a divergence outside the registry is a finding.
- **Documentation claims that were not true**, each corrected: `RunAsUser`'s own doc comment and the contract row's said a read-only root's writable mount makes the workdir writable by a non-root uid, which holds only on Kubernetes (the plan and the security doc already said so — the code contradicted them); the divergence registry claimed a shared *memory* contract row that does not exist; the security doc claimed a strict Pod Security `restricted` namespace would accept the pod once `SANDBOX_RUN_AS_USER` was set, when `restricted` wants `runAsNonRoot`, a `seccompProfile` and `drop: [ALL]`, none of which that knob supplies; and the chart's RuntimeClass comment claimed the created object outlives the release, when Helm removes it on uninstall (Codex) — left Helm-managed deliberately, since a chart that strands cluster-scoped objects is the worse failure.
- **The clamp's own cache could reintroduce what the clamp prevents** (verifier, second pass). `clampCPU` read the daemon's CPU count under a `sync.Once`, which cached a *failed* probe as readily as a successful one: one transient `/info` error on a host smaller than the cap left every later provision unclamped and taking the daemon's rejection per session until the executor restarted. Only a success is cached now — a failed probe is retried on the next provision, at the cost of a redundant `/info` when racing provisions both miss. Mutation-checked: restoring the cached failure turns `TestClampCPURetriesAFailedProbe` red at one `/info` call instead of two.
- **Three defects the bot reviewers found on the PR**, all in the configuration surface rather than the containment itself, each mutation-checked. `SANDBOX_CAP_DROP` validated the *shape* of a capability name, so `NET_RAWW` started cleanly and then failed every container create — the opposite of the fail-fast contract the rest of the knobs keep; it is checked against the kernel's own capability set now, with `ALL` still the wildcard. `WritablePaths` deduplicated exact strings, so a workdir written `/tmp/` slipped past and produced the duplicate mount target both runtimes reject; the workdir is cleaned first. And `volumeName` folded a path into a readable stem with nothing bounding it: a workdir over ~57 characters exceeded the DNS-1123 label limit, and two paths differing only in a character it erases collided — `/VAR/LIB/MAP_SHELL` against the platform's own `/var/lib/map-shell`, found by the test rather than by inspection. A hash of the exact path is appended and the stem truncated to fit.
- **Two more from the PR round, both in the same configuration surface.** `SANDBOX_RUN_AS_USER` was bounded only below, so a uid past 32 bits truncated in the runtime's setuid and could land on 0 — an operator asking for an unprivileged sandbox getting a root one, the hazard `gaterun.CheckGateID` already guards for the gate's own uid; it is bounded by a positive int32 now. And `Hardening.Validate` compared `RunAsUser` against `gaterun.DefaultGateUID` while the gate container's uid was whatever its image's `GATE_UID` said, so a custom gate image could move the firewall's accepted identity out from under the check. Rather than plumb a configurable uid through `Validate`, both providers now *state* `GATE_UID` in the gate container's environment, where it beats the image's — the constant is true by construction.
- **Refuted, with evidence:** that an adopted sandbox should be replaced when the configured containment changes. The observation is correct — `Provision` adopts a session's existing container or pod, so a session already running when the executor rolls keeps the containment it was created with — but the remedy costs more than the gap: replacing a live sandbox discards the workdir, the session's materialized file resources and the persistent shell's state mid-task, to harden a session that is already running and already bounded by its own end. Containment binds at create exactly as `Env` and the networking mode do, which `sandbox.Spec` documents; the rollout consequence is now stated for operators in docs/self-hosted-security.md rather than left to be discovered.
- **Refuted, with evidence:** that `EffectiveCapDrop` could be made to drop the gate's three by configuration. Every route was checked — `"ALL"` (which absorbs them), duplicates, ordering, and an empty configured set — and the union is applied after the configured value in one function both backends call. Both reviewers audited it independently and neither found a path; the remaining hazard is the *uid*, not the capability set, which is the finding above.

## Spill oversized tool output (plan 18) — archived 2026-08-01, delivered in one PR (#226)

A single-PR plan, the plan-16 precedent. The issue's open design fork — the web tools run in the
executor with no sandbox provisioned, so where does a web answer spill? — resolved to **web
answers do not spill**: provisioning a sandbox solely to store a spilled answer would couple the
web pass back into sandbox lifecycle (plan 15's "no sandbox and no gate" was deliberate), and web
content, unlike a command's output, is re-fetchable — the model can fetch again, narrower. The
five eligible sandbox tools spill via the `Runner`'s own sandbox handle. Also evaluated and rejected: spilling
raw (pre-sanitize) bytes — the file holds the NUL-stripped text the trailer describes; spilling
in bash's success arm as well as its failure arms — the success arm reaches dispatch uncapped
and spilling twice would write the same file twice per call. The issue's other unknown — the
reference's preview shape and path convention — stayed unobservable (no recording capability
against the real backend); both landed as ours, INFERRED, in the rewritten DIVERGENCES entry.
One honest bound recorded there: "whole" is everything `Sandbox.Exec` retained and returned to
the toolset, bounded by its pre-existing 1 MiB per-stream memory guard. The review round then
forced one behavior change and killed one wrong claim, both reviewers converging on each: the
first cut spilled `read` output too, and because every spill file exceeds the cap by
construction, reading one back minted another full copy under a fresh id — a chain with no fixed
point, measured at five distinct 106 KB copies in five follow-the-notice reads — so `read` is now
exempt (decision 8; its full content already sits at the path the model named); and the original
rune-boundary fixture (2-byte runes against an even cap) could never split a rune, so both
preview paths are now pinned with 3-byte fixtures the cap genuinely cuts mid-rune, plus the
timeout arm's spill and the write-attempt-on-failure, all mutation-checked. The PR round added
one more: a successful grep that hit the sandbox's own 1 MiB Exec retention arrived with
`Truncated` set but dropped the flag, so a spill of it claimed "full output" for a result the
sandbox had already cut — grep's success arm now carries the upstream `[output truncated]`
marker at its head, mutation-checked (the test observed red against the unfixed arm).

## Model endpoint stall bound (plan 17) — archived 2026-08-01, delivered in one PR (#121)

docs/plan/17_model-endpoint-stall-bound.md is archived complete: a model turn is now bounded by the endpoint's silence (`provider.StallGuard`), enforced on the request context and fed by byte-level progress, with a per-route `stall_timeout` defaulting to 10 minutes. The narrative is in CHANGELOG.md; what follows is only the designs that were evaluated and rejected, since the issue proposed two of them and named a third as wrong.

- **A shared, package-level `http.Client` with a `ResponseHeaderTimeout`** — the issue's first suggestion, and the shape that most directly restores what `option.WithoutEnvironmentDefaults()` costs. Rejected on two counts, both verified in the pinned SDK's source. `requestconfig.shouldRetry` returns true whenever `res == nil`, so a transport-level timeout is a *retryable* error: a wedged endpoint would buy `MaxRetries+1` budgets (three, by default) rather than one, and the wait an operator configured would not be the wait they got. And a header timeout bounds only the wait for headers — the issue says so itself — leaving a gateway that sends headers and then dies mid-SSE exactly as unbounded as before. Cancelling the context the SDK was handed avoids both: `ExecuteNewRequest` checks `ctx.Err()` immediately after the handler, ahead of the retry decision, and the same cancellation aborts a body read at any point in the stream.
- **A per-turn deadline at the brain's call site** — the issue's second suggestion. Rejected because a deadline bounds *duration*, and duration is not the defect: a model streaming a 64k-token answer legitimately holds one request open for tens of minutes, so any deadline safe for that turn is far too loose to be a bound on a wedged endpoint. It would also apply the same number to every route, and to the brain's own database writes inside `streamTurn`, where a fired deadline would be misclassified as an `infraError` and abandon the turn to lease expiry instead of reporting it.
- **A stall watchdog on `stream.Next()` in the brain** — the same idea rebuilt on silence rather than duration, and provider-agnostic, which was its appeal. Rejected on granularity: the adapters return from `Next` only on *content* chunks, so a tool call streaming a large input holds one `Next` open for the whole block (`input_json_delta` frames accumulate without returning), and a long tool input would read as a stall. The guard has to sit where the bytes are.
- **`option.WithHTTPClient(&http.Client{...})` per provider instance** — named in the issue as the naive fix and confirmed as one: `provider.Registry` builds a provider per turn, which is affordable only because every instance shares `http.DefaultClient`, so a per-instance client would hand each turn its own idle-connection pool and TLS session cache (#88). Nothing in the delivered change touches the client at all.
- **Feeding the guard from protocol frames instead of bytes** — considered and dropped once the SDK was read: `ssestream.Stream.Next` handles Anthropic's `ping` with `case "ping": continue`, so the frames that exist precisely to prove a quiet endpoint is alive never surface to an adapter, and an SSE comment is not an event in the first place. Both adapters wrap the response body instead — the OpenAI one directly, the Anthropic one through `option.WithMiddleware`, the only hook the SDK offers onto a body it owns.
- **A fixed process-wide budget instead of a route key** — rejected because the worst legitimate silence is a property of the endpoint, not of the platform: a hosted gateway answers in seconds while a queued self-hosted model may take minutes to send its first byte, and only the route knows which it is. The default stays conservative (10 minutes, the SDK's own `defaultResponseHeaderTimeout`) so an operator who configures nothing never loses a healthy turn.

**Review hardening, landed in the same PR.** Both reviewers found real defects in the first cut, each now pinned by a mutation-checked regression test (the fix reverted, the test observed to fail):

- **The bound had a hole exactly where the issue lives.** A completed OpenAI turn drains its tail on `Close` so the connection can be pooled — and the drain read through the progress wrapper, so an endpoint that keeps writing past its own `[DONE]` fed the guard with the very bytes that were holding the drain. `Close` never returned, the brain's settle-time defer never returned, and the replica was wedged: #121 preserved, one path over. Fixed with a byte limit (`drainTailLimit`), a bound that does not depend on the reader being idle. Reverting it hangs the test binary rather than failing it, which is the shape of the defect.
- **A stalled error body could persist a credential prefix.** The OpenAI non-200 path quoted whatever `io.ReadAll` returned and discarded the read error. Before this change a stall there simply hung; now the guard cancels the read, so the truncated bytes reach the error — and redaction matches whole secrets, so a key cut in half survives it, which this package's own truncation test defines as a leak. A read failure now drops the body and reports the status alone. Reverted, the test finds a nine-character prefix of the key in the `session.error`.
- **Response headers were not progress**, so the wait for headers and the wait for the first byte shared one budget: an endpoint spending 0.6 of it on each was cancelled although neither silence lasted a whole budget. `ProgressBody` now records a sign of life when it wraps, which also re-arms on each of the SDK's retry attempts.
- **The OpenAI adapter's error path kept that hole after the fix closed it on the success path** (found on the PR, post-review). The wrap happened after the status check, so a non-200 read neither counted the response's arrival as progress nor let the error body's bytes re-arm the guard: an upstream that was slow but never silent — a long diagnostic streamed in chunks — had its read cancelled, and the operator got `context canceled` instead of the explanation. The wrap moved ahead of the status check, which is also what the anthropic adapter has always done (its `option.WithMiddleware` wraps every response body, error responses included); only the hand-rolled path could tell a 200 from a 500 and treat them differently. Reverted, the new test reports exactly the predicted `502 Bad Gateway, and its error body could not be read: context canceled`. The credential-truncation guarantee is unaffected — a genuinely silent endpoint still trips and its partial body is still dropped.
- **Documentation overclaimed the settlement.** Four places said a stall completes the work item with `retries_exhausted`; a stall with pending mid-turn input chains a fresh turn with `retrying` and requeues, like any other failed model request. Corrected in CHANGELOG, DIVERGENCES, ARCHITECTURE and the plan.
- **Two comments asserted things that were not true** — that a brain blocked on the database for a budget has necessarily lost its lease (`queue.KeepLease` cancels only on a *failed* renewal), and, by omission, that the guard bounds a peer that dribbles one byte per budget (it cannot, by construction). Both replaced by what is actually true, including the one case the guard knowingly mislabels: the SDK sleeps out an uncapped upstream `Retry-After` under the same context, so a long backoff is cut short and reported as a stall.
- **Refuted, with evidence:** that sampling `time.Since(start)` before `last.Load()` is a defect. Descheduled between the two, the guard trips *late* by that interval; the opposite order would trip *early* on progress that had just arrived. Late is the safe direction — the ordering is deliberate and now says so.

## One answer per tool call (plan 16) — archived 2026-08-01, delivered in one PR (#222)

A single-PR plan: the same PR landed the file (archived at birth) and the fix. The triage-opened
repair fork — a commit-time answered-set re-diff in the executor's web settlement vs. an API-layer
rejection scoped to web tool names — resolved to the **API-layer rejection**, one new arm in the
already-existing `ValidateToolResults` (a platform-ownership predicate the API fills with
`toolset.IsWebTool`). The re-diff was rejected for two reasons recorded in the plan: with the arm
in place it guards an unreachable state (clients rejected at the door; interrupts and rival
executors already fail the settlement's `queue.Complete` lease proof; `tool_exec` is cloud-claimed
only; the permission gate never overlaps a live run), and its semantics are wrong for a
platform-owned call — it silently drops one answer instead of 400-ing the poster, letting a
client-fabricated result stand for a call the platform was asked to run. Also evaluated and
rejected: importing `toolset` into `internal/events` for the name check (drags the sandbox
dependency into the log package — the predicate is injected instead). Reachability analysis that
narrowed the issue's "both paths affected equally" to self_hosted `web_exec` only is recorded on
the issue and in the plan. Public docs (self-hosted-sandboxes / tools / events-and-streaming,
2026-08-01) were checked for reference behavior before recording the rejection as INFERRED.

## Web tools plan (15) — archived 2026-08-01, all four slices delivered (#47)

docs/plan/15_web-tools.md is archived complete: the last two `agent_toolset_20260401` tools execute in the platform executor's process on both deployment modes, behind config-driven Tavily/Jina backends. Slice 1: the `internal/webtool` seam — Searcher/Fetcher interfaces, tavily/jina adapters, shared contract suite, `RUN_LIVE_WEB_TESTS` live tier (PR #221). Slices 2+3, one PR (#224): domain `SearchResultBlock` + `Result.SearchResults` + eight-tool definitions + openai `search_result` flattening; the `web_exec` work kind (migration 0015), the web-first hold-back (brain settlement + confirmation resume), the executor web driver (no sandbox, both env kinds), worker/sandbox-pass filters, env wiring (compose passthrough + helm `executor.extraEnv`), and the acceptance run below. Review hardening landed in-PR: fail-closed fetch construction, the metadata-charged output budget, NUL sanitization, the http/https scheme check at the executor seam, the stray-web-call heal, claim-order alternation. Follow-ups split out rather than absorbed: #222 (double-answer race, pre-existing), #223 (sandbox NUL output, pre-existing), #225 (allowed-domains allowlist), #226 (spill-to-file). Slice 4: the remaining DIVERGENCES registrations (#225/#226), the README status line, the plan archive. Deliberate divergences and inferences are in docs/DIVERGENCES.md; the as-built system in docs/ARCHITECTURE.md.

## Web-tools slices 2+3 acceptance — real stack, real Tavily/Jina, real `ant beta:worker` (run 2026-08-01) — ✅ passed

The full compose stack (controlplane + brain + executor + Postgres + MinIO + OpenBao), the executor carrying real `TAVILY_API_KEY`/`JINA_API_KEY`, every management call driven by the real `ant` CLI (v1.21.0, built from the local checkout) over `--base-url`. Two runs, both against the plan's acceptance:

- **Cloud, search-then-fetch.** A `cloud` unrestricted session asked to find and read the Go docs site produced exactly the plan's log shape: `agent.tool_use web_search {"query":"Go programming language official documentation"}` → `agent.tool_result` with **five `search_result` blocks** (title / source URL / text content / `citations:{enabled:false}`, verified field-for-field on the wire), then `agent.tool_use web_fetch {"url":"https://go.dev/doc"}` → `agent.tool_result` with **one `text` block** carrying the reader's markdown, then a correct final `agent.message` and `session.status_idle`. `docker ps` showed **no sandbox container** for the session — the web driver ran both calls in the executor process.
- **Self_hosted, mixed turn.** A session on a real-`ant`-worker-polled environment was asked for one turn calling `web_search` and `bash` together. The work-item timeline proves the web-first hold-back: the settlement enqueued **only** `web_exec` (37.011s); the `tool_exec` was created **in the same commit** as the web `agent.tool_result` (45.644s); the worker claimed it after (46.380s) and answered bash with a `user.tool_result` (the proof file landed on the worker host). The turn resumed only once both results were in, and completed. One measured surprise, folded into the DIVERGENCES entry: the v1.21.0 worker's scan *did* list the already-answered web call (its answered-diff does not count a platform `agent.tool_result`) and logged "tool not owned by this runner; leaving the tool_use_id pending for its owner" — this client tolerates a non-owned call rather than erroring, so the ownership check, not the hold-back, is what spared it; the hold-back stays for determinism and for clients without that tolerance. The plan's "without the worker ever seeing a web call" criterion reads as the *unanswered*-call invariant — no unanswered web `agent.tool_use` visible to a polling worker — and that held: the worker's item did not exist until the web result was committed.

One endpoint accommodation, recorded because it exercised a second code path rather than dodging one: the `.env` gateway's **Anthropic-protocol** endpoint (MiniMax) rejects `search_result` blocks inside replayed `tool_result` content (`invalid tool_result content (2013)`) — a gap in that endpoint's Messages implementation, not in the wire shape (the pinned SDK's tool-result content union includes `search_result`). The acceptance re-ran against the same gateway's **OpenAI-compatible** endpoint, which put the openai provider's new documented lossy conversion — `search_result` flattened to text on replay — on the live path for every post-search turn. A fully-conformant Anthropic endpoint needs no flattening.

## anthropic-sdk-go v1.61.0 bump — wire-schema verification record (2026-08-02, plan 21 slice 1)

The third bump record, and the quietest of the three: the range moved no shape this repo mirrors,
required zero code, and its one genuinely new fact is a documentation sentence — the reference's
event-list params are now documented as keyed on `processed_at`, which this platform deliberately
does not do (new DIVERGENCES entry, below). The bump exists for plan 21's acceptance goal: the
outcomes surface verifies against the latest SDK release, and v1.61.0 is the latest
(released 2026-07-24; confirmed against the upstream tag list on 2026-08-02).

**What the range contains.** Two upstream releases: v1.60.0 (2026-07-23 — the
`model_context_window_exceeded` stop reason, apijson param-unmarshal fixes (#73), RawJSON
HTML-escaping in the marshaler, `ant` naming in auth errors) and v1.61.0 (2026-07-24 — the
`claude-opus-5` model constant, request-side `tool_addition`/`tool_removal` blocks, client-side
fallback-credit token types and the server-side `fallbacks: "default"` option). Endpoint count is
unchanged at **131** (`.stats.yml`); the spec hash moved, so all change is to existing endpoints'
schemas. The outcome surface plan 21 mirrors is untouched — `betasession.go`, `betawebhook.go`,
`betadeployment.go` are byte-identical between the pins, and `betasessionevent.go`'s only change is
comment-only (below).

**The enumeration.** Every SDK file defining a shape this repo mirrors, `git diff`ed pairwise
between the tags rather than sampled. Unchanged (each proven by an individually-run empty pairwise
diff): `betaagentversion.go`, `betaenvironment.go`, `betaenvironmentwork.go`, `betasession.go`,
`betasessionresource.go`, `betasessionthread.go`, `betasessionthreadevent.go`,
`betasessiontoolrunner.go`, `betaskill.go`, `betaskillversion.go`, `betafile.go`,
`betavaultcredential.go`, `betadeployment.go`, `betawebhook.go`. Changed, each resolved:

- *`betaagent.go`* — exactly one added line: `BetaManagedAgentsModelClaudeOpus5 = "claude-opus-5"`.
  `BetaManagedAgentsModel` is a `= string` alias, the platform mirrors no model list (design
  principle 4: model ids are opaque config-resolved strings), so this is a no-op — but the insertion
  shifts two live registry citations (see citation durability).
- *`betasessionevent.go`* — **comment-only, proven** (the diff filtered to changed non-comment
  lines is empty): the `BetaSessionEventListParams` docs now say each `created_at[gt/gte/lt/lte]`
  filter is "Compared against the event's `processed_at` value" and `order` is "ordered by the
  event's `processed_at`" where both previously said `created_at`. Param names, tags, and types are
  unchanged. This platform filters on the `created_at` column and orders by `seq` (≡ created_at —
  appends serialize per session), and keying on processed_at is incoherent under its deliberate
  null-until-settlement stamping model (every queued inbound event would vanish from filtered lists
  mid-turn; causality would invert; the settlement batch shares one timestamp). **Recorded** as a
  new deliberate-divergence entry cross-linked to the processed_at-stamping entry, with the
  single-source caveat (SDK comment and CLI usage string are generated from the same OpenAPI
  descriptions — one witness, not two) and the #78 recording flag. Note: a pre-merge draft of plan 21
  misattributed this hunk's content (it described the v1.59.0 bump's own comment hunk); the
  verifier pass on PR #254 caught it before merge, so the plan landed correct, and the sweep
  here re-derived the content from the tags independently.
- *`betamessage.go`* (800 insertions / 25 deletions) — the bump's bulk, all on the beta **Messages** surface this platform
  does not mirror: `tool_addition`/`tool_removal` are **request-side param blocks only** (in
  `BetaContentBlockParamUnion` and the new mid-conversation-system content union; the literal string
  `tool_change` appears in no Go source, only the changelog) — no response variant, no streaming
  event, no session-event variant exists, so a model cannot emit one and the platform's inbound
  content-block allowlist (`internal/events/inbound.go`, text/image/document plus search_result on
  tool results) 400s one posted from outside before it reaches the log. Fallback-credit expansion:
  request param retypes, a new required `usage.fallback_credit` on beta usage types,
  `stop_details.fallback_credit_token`, and two new beta-header gates — all on beta Messages
  request/response shapes the platform neither emits nor decodes (the adapter reads its four usage
  counters through the non-beta types). No-op.
- *`message.go` / `betamessage.go` stop reasons* — v1.60.0 adds `model_context_window_exceeded` to
  the non-beta `StopReason` (and one beta doc-comment line; the beta enum value already existed at
  v1.59.0 — three occurrences). The adapter passes stop reasons through as opaque strings with no
  switch; the brain classifies turns on tool blocks, not the label, and both registry entries that
  reason about stop labels already name `model_context_window_exceeded` explicitly. No-op.
- *`shared/constant/constants.go`* — **additions only: 21 inserted lines, 0 deletions**, so the
  v1.59.0 bump's dangerous class (unchanged identifier, moved literal) is structurally empty this
  time — a moved literal would appear as a minus/plus pair. Seven new constants (`Default`,
  `MCPToolReference`, `MCPToolsetReference`, `NotApplied`, `Redeemed`, `ToolAddition`,
  `ToolRemoval`), all belonging to the fallback/tool-change surface above. No new stop reason, no
  new session event type; the managed-agents stop-reason union is still exactly
  `end_turn`/`requires_action`/`retries_exhausted`.
- *`api.md`* (+10) — new params/response type rows for the fallback and tool-change types, all
  above line 683; the route table is unchanged. The Stop Work entry's citation drifts 683 → 693
  (corrected in the registry; the second drift of the same row — the v1.59.0 record noted the
  first).
- Everything else: `betatoolrunner.go`/`lib/betafallback` (client-side helpers the platform does
  not import — the sole non-test mention in `internal/` is a design-reference doc
  comment, the brain's refusal-handling note citing `executeTools`), `betamessagebatch.go` (no batches endpoint
  here), `beta.go` (+2 header constants; `anthropic-beta` is accepted and ignored),
  `internal/apijson`/`packages/param`/`unmarshalcompat.go` (the v1.60.0 unmarshal rework — a
  rewrite of the shared decoder core, not only the param path: exactness became a
  struct-tracked score, unknown enum values coerce instead of failing strict decodes,
  default-tagged constants gained their own decoder — the platform's exposure is its SDK
  *response* decodes, all exercised green under the new pin; it never unmarshals SDK
  param types),
  auth/packaging.

**Behavior-fix exposure.** The RawJSON HTML-escaping fix lands on the adapter's hot path:
`param.SetJSON` passthrough bytes are now compacted and HTML-escaped (a literal `<` becomes its
`\u003c` escape) — JSON-equal, not byte-equal. No golden-byte test exists to break (the provider fake
decodes bodies and compares semantically; no fixture contains escape-sensitive bytes), and the
adapter's comment claiming "verbatim" serialization was updated to say field- and value-preserving.
The apijson param fix has no platform exposure (nothing unmarshals SDK param types).

**Citation durability — 35 live citations re-read at v1.61.0, 32 hold, 3 drifted.** All three are
mechanical line shifts with the underlying claims intact: the Stop Work entry's `api.md:683 → 693`
(the +10 api.md lines), and the `claude-opus-5` insertion shifting `betaagent.go:2117 → 2118`
(model-config `Effort`) and `betaagent.go:2866-2870 → 2867-2871` (optional update `Version`) — all
corrected in the registry. The live pinned-version label moved in the same three places as the
v1.59.0 bump (`.claude/agents/verifier.md`, `docs/REFERENCE_PROJECTS.md`,
`internal/toolset/definitions.go` — safe to advance: the `agent_toolset_20260401` input types are
untouched) plus the registry's twelve live evidence labels; version-history prose ("v1.59.0 added a
required `secret`…") stays as written, and CHANGELOG/HISTORY/archived plans keep their historical
citations per the standing precedent. Plan 21's own SDK ranges were re-confirmed at the tag (its
`_ongoing` citation widened by four lines to include the quoted doc comment).

**Evidence.** `make verify` green on the bumped pin at total statement coverage **90.80%** (an independent verification rerun printed 90.79% — the figure moves run to run and both clear the >=90% gate; Docker
and K8s sandbox suites included). `go mod tidy` touched only the two lines naming the SDK — the
SDK's own go.mod is byte-identical between the tags, so the bump drags in no new module. The sweep
itself ran as four parallel investigations (diff enumeration; live-citation re-read; list-semantics
analysis; provider-stream impact) whose reports cross-checked each other's file lists, and the
provider/worker/toolset suites — the packages that drive the SDK against the platform's own API —
were additionally run standalone under the new pin before the full gate.
## GCP staging environment (#20 slice 4b) — acceptance record (2026-08-02)

The first real execution of `deploy/gcp/`: both Terraform configurations applied against a
live project, the platform deployed on GKE in mode 1, the acceptance battery driven by the
**real `ant` CLI 1.21.0** built from the read-only checkout, and the teardown proven by
destroy → apply. This also
narrows [#75](https://github.com/OpenSDLC-Dev/managed-agent-platform/issues/75) — images
published and a real `helm install` accepted end to end, on GCP rather than generically.

**What was created.** `foundation/` applied 13 resources — three service accounts, the KMS
key ring and crypto key, three empty Secret Manager secrets, and five API enablements. `bootstrap.sh` filled them
and created the GCS HMAC key; run a second time it skipped every one, leaving exactly one
version per secret and exactly one HMAC key — the idempotency its unit suite simulates,
here against the live API. `environment/` applied 24 resources: a zonal GKE cluster, the
platform and tainted sandbox node pools, Cloud SQL with its database and user, Artifact
Registry, the GCS bucket, ten IAM and Workload Identity bindings, and six more API
enablements.

**Three configuration defects, all found by running it.**

1. *The Cloud Build API was in the wrong configuration.* Fixed before the run in #253: the
   API lookup that names the build identity cannot answer until the API is on, and only
   `foundation/` runs early enough to enable it.
2. *The Workload Identity bindings raced the cluster.* Their member string names the pool
   `PROJECT.svc.id.goog`, which is created by the first cluster configured with
   `workload_identity_config` — but it is built from `var.project_id`, so Terraform saw no
   dependency and scheduled both bindings in the first wave. They failed with `Identity
   Pool does not exist` roughly ten minutes before the pool existed. Fixed with an explicit
   `depends_on` on the cluster.
3. *Cloud SQL chose the wrong edition.* With `edition` unset the API selected
   ENTERPRISE_PLUS, which rejects every `db-custom-*` tier — including `var.db_tier`'s
   default — with `Invalid Tier (db-custom-2-7680) for (ENTERPRISE_PLUS) Edition`. Naming
   `edition = "ENTERPRISE"` settles it; the `connection_pool_config` block is accepted
   alongside it, which is the combination the instance was created with.

**The image build.** One Dockerfile whose three stages (`build`, `gate`, `server`)
produce four published images from two of them. The chart composes
`registry/repository/COMPONENT:tag`, so the server stage is pushed under three
per-component names — `controlplane`, `brain`, `executor` — as three tags on one build, and
all three resolved to the same digest (`sha256:39c0cad9…`), so nothing can drift between
them. `--target gate` is the fourth. `deploy/gcp/cloudbuild.yaml` is that build.

**Acceptance, all through the real CLI over `kubectl port-forward` (nothing public).**

- *Sessions and the async loop.* Agent, environment and session created with wire-correct
  id prefixes (`agent_`, `env_`, `sesn_`, `sevt_`). A bash turn closed the full loop —
  `agent.tool_use` → executor → `agent.tool_result` → `agent.message` — and the sandbox
  reported hostname `map-sesn-…`, so the tool ran in the per-session pod, not the executor.
- *Sandbox placement and bounds (slice 2, live).* The pod landed on a sandbox-pool node
  carrying `map.opensdlc.dev/sandbox` in both its nodeSelector and its toleration, with
  `allowPrivilegeEscalation: false` and `NET_RAW`/`SETUID`/`SETGID` dropped.
- *`file-answer`.* A file uploaded through the API, mounted as a session resource and
  materialized into the sandbox; the model read the mount and returned the recall token
  that appeared in no prompt.
- *`skill-answer`.* A skill uploaded, injected as Level-1 metadata, materialized, and
  followed: the model read `SKILL.md`, then `answer.txt`, and returned that token exactly.
- *HITL.* An `always_ask` toolset suspended the first tool call with
  `stop_reason: requires_action`; a `user.tool_confirmation` with `result: allow` released
  it and the turn completed.
- *The egress gate on K8s.* For a `limited`, vault-attached session the executor attached
  the gate as a **native Kubernetes sidecar** — an entry in `initContainers` with
  `restartPolicy: Always`, which is where to look for it. The sandbox held only the
  placeholder `vltph_…`; the origin received a value whose SHA-256 equalled the stored
  secret's, so substitution happened at the gate and the credential never entered the
  sandbox. A host outside `allowed_hosts` was refused by the gate with `403 host not
  permitted by the environment's networking policy`.

**Traces reach Cloud Trace.** An OTel Collector with the `googlecloud` exporter, the chart
pointed at it via `otlp.endpoint`. Cloud Trace recorded the platform's own spans —
`model_turn`, `model_request`, `tool_exec`, and the HTTP server spans for `POST
/v1/sessions` and the events endpoint, plus the gate's `GET /internal/v1/gate/config`.

Two things about this are worth writing down for the deploy guide. First, on a
Workload-Identity cluster the node service account's project roles do **not** reach pods:
GKE stops serving the node identity through the metadata server, so the collector needed
its own annotated KSA bound to a Google service account holding `roles/cloudtrace.agent`.
Granting the node account `roles/editor` — which this project already does — changes
nothing. Second, the Cloud Trace v1 `traces.list` API shards its results: the first page
came back empty with a `nextPageToken`, and following it produced 22 traces. An empty first
page is not an empty result.

**Two measurements, recorded rather than discovered.**

- *Sandbox capacity before scheduling degrades (#64).* Pods shaped exactly like a sandbox
  (100m CPU request, the pool's selector and toleration) were scheduled until they stopped
  fitting: **68 sandbox pods** across two `e2-standard-4` nodes, then `Unschedulable —
  Insufficient cpu`. The binding constraint is **CPU requests, not the 110-pod cap**. With
  no production caller of `Sandbox.Destroy`, every session holds its 100m forever, so this
  pool degrades at roughly 68 sessions — which is what turns #64 from tidiness into a
  sizing constraint.
- *Workspace disk per session.* A session that wrote a three-file Python project and ran
  its tests used **0.43 MiB** of ephemeral storage; sessions doing trivial work used
  0.04–0.09 MiB. At these rates the 100 GiB sandbox boot disk is dominated by the image,
  not by workspaces, and disk is nowhere near the binding constraint that CPU is.

**Teardown proof — destroy → apply, against the three things a rebuild can fail at.**

1. *The second apply succeeds with no KMS name collision.* `environment/` destroyed all 24
   resources cleanly — the object-bearing GCS bucket included — and re-applied all 24. The
   foundation's key ring and crypto key survive untouched because `environment/` only reads
   them.
2. *The surviving secrets reconcile against freshly created resources.* The 64-byte
   database password from Secret Manager authenticated against the **new** Cloud SQL
   instance (`AUTHENTICATED as map on map`) — the destroy took the old user with it and the
   apply reapplied the surviving password through `password_wo`. The stored GCS HMAC pair
   was proven by an **authenticated call** rather than by resolving its access ID: PUT, GET
   and DELETE of an object in the rebuilt bucket, over the S3-compatible endpoint.
3. *A fresh vault credential round-trips on the rebuilt stack.* Deliberately fresh, not an
   old one surviving: `environment/` owns Cloud SQL, so the destroy takes the vault
   ciphertext with it by design. A credential created after the rebuild produced a
   placeholder in the sandbox and the real secret at the origin, hashes equal.

**Two observations that are not defects.** The three platform pods restart two or three
times on a first install while Postgres finishes coming up — the DSN host does not resolve
yet, they exit, and the backoff resolves it without intervention. And the real `ant` CLI
cannot upload a multi-file skill to this server: its form encoder names each part
`path.Base(file.Name())` (`internal/apiform/encoder.go`), so it can only ever send bare
basenames, while the server requires names qualified under the skill's top-level directory.
The zip upload form carries the paths inside the archive and works, which is how the
`skill-answer` skill was uploaded. Whether the reference API accepts bare basenames was not
established here.

**A credential exposure this run caused, and closed.** The first `.gcloudignore` written
for the build did not carry `#!include:.gitignore`. A custom `.gcloudignore` *replaces*
gcloud's default behaviour rather than extending it, so every gitignored-because-secret
file in the checkout entered the uploaded source archive — `.env` (three live API keys) and
both `terraform.tfvars` among them — on all three builds submitted before the fix.
`.dockerignore` does not help: it filters what reaches the build, after the upload. Measured
both ways with `gcloud meta list-files-for-upload`: without the include those files upload,
with it they do not, and the build context still carries the Dockerfile, `go.mod`, `go.sum`
and 318 `internal/` files. The archives were deleted, the bucket's seven-day soft-delete
retention cleared (three recoverable copies purged, verified zero remaining), and the
Cloud Build bucket removed. Rotating the exposed keys is the operator's call.

**Cleanup, and what it missed.** `environment/` was destroyed after the run and the IAM
added by hand for the OTel collector removed; `foundation/` is retained by design
(Decision 9) and its KMS key ring can never be deleted in GCP. The teardown left no
cluster, no Cloud SQL instance, no Artifact Registry repository and no buckets — and this
record originally stopped there, saying nothing billable remained. **That was wrong**, and
a project-wide audit the same day found what it had missed.

`terraform destroy` does not reclaim the PersistentVolumes GKE creates for a
StatefulSet's PVCs. The chart's bundled Postgres, MinIO and OpenBao each get one, the GKE
PD CSI driver creates a Compute Engine disk for each, and those disks are not in
Terraform's state — so the destroy took the cluster and left them. **Six** were still
billing: two 8 GiB (Postgres), two 8 GiB (MinIO) and two 1 GiB (OpenBao), one set per
build-up because the environment was created and destroyed twice, 34 GiB at roughly
$3.40/month with nothing able to re-attach them. The two OpenBao volumes held the vault's
own state, so this was a data-remanence question as well as a cost one. They were deleted;
`gcloud compute disks list` then returned nothing project-wide.

**There is a trap in cleaning these up**, and it is the reason this is written down rather
than fixed silently: only the older three still carried `goog-k8s-cluster-name=map-staging`
and `goog-terraform-provisioned=true`. The newer three had **no labels at all**, so a
label-filtered sweep removes exactly half the leak and reports success. Identify them by
the PVC name in the disk's `description` instead. `docs/deploy-gcp.md` states this as a
required teardown step rather than an optional tidy-up.

The audit also found an **active GCS HMAC key** for the storage service account that had
outlived the bucket it was made for — a working S3-interop credential surviving the
teardown — together with the three Secret Manager secrets holding it and the database
password. All four were removed. What is retained, and costs about $0.06/month, is the
foundation's single enabled KMS key version; that is Decision 9 working as intended, not a
leak.

## Cloud SQL Auth Proxy sidecar (#269) — review-hardening record (2026-08-04)

The change itself is in [CHANGELOG.md](../CHANGELOG.md); this is what the reviews changed
about it, the mutation battery that settled it, and the one thing decided against.

**The setup.** Codex on `gpt-5.6-sol` at the config's `ultra` effort, read-only, twice — the
branch, then the fix commit. The verifier ran twice on its pinned `claude-fable-5`, the
second dispatch after the fixes changed behaviour. The Claude-side `/code-review` is
`disable-model-invocation`; an Opus 5 adversarial pass stood in for it, twice, labelled as a
stand-in rather than as `/code-review`. GitHub's own Codex reviewer and CodeRabbit added two
findings on the PR.

**What the reviews were for, in one line: the guards were fine and the tests of the guards
were not.** Nothing shipped a broken sidecar. What five of the seven findings had in common
is that a CI assertion would have stayed green while the behaviour it named regressed —
which is the failure mode a chart's CI is the only thing standing in front of, since nothing
else executes a Helm template.

- **A refusal asserted by exit code cannot say which guard fired.** Several inputs are
  refused by more than one guard, so deleting the required-`instanceConnectionName` guard
  left the step green: the shape guard refuses an empty name too. Each refusal is now
  asserted by its **message**.
- **The startup probe was asserted, its port was not.** Moving the probe from 9801 to 9800
  kept CI green while shipping a pod whose probe polls a port the proxy never binds — the
  application container then never starts, which is the exact failure the step exists to
  prevent. The step now reads `--http-port` out of the rendered args and requires every
  probe port to equal it. The liveness probe was unasserted altogether.
- **The three health flags were unasserted**, so a sidecar whose probe could never succeed
  passed.
- **`helm template … | grep -q X && fail` passes when the render fails**, because a failed
  render matches nothing and `errexit` is exempt on the left of `&&`. It had already been
  fixed once in this step and reintroduced three lines later.
- **The assertions were scoped to the `initContainers` block, not to the proxy's entry**, so
  a second init container could supply whatever the proxy's entry had lost.

**Twenty-two mutations** were run against the two steps and every one goes red, each for its
own reason: the four guards deleted in turn; the shape guard's empty-segment test and upper
bound dropped separately; each of the five sidecar flags dropped; either probe's port moved
off the health server's; either probe removed; `--address` added; `restartPolicy` removed;
the `privateIP` switch ignored; the proxy defaulted on; a **decoy init container** carrying
what the proxy's own entry had lost; the brain's Deployment stripped of its ServiceAccount;
and the brain pointed at the control plane's. The last two of those are why the assertions
are anchored to the proxy's own entry rather than to the `initContainers` block, and why
the brain's ServiceAccount is asserted by name rather than by existence.

One caution the battery itself produced: a mutation that silently fails to apply reports as
a passing assertion. Two rounds here reported green from an edit that never landed — a
`perl` line-number substitution off by two lines, and a `zsh` loop that did not word-split
its arguments. Both times the assertion was fine. Check the mutated file, not just the exit
code.

**Decided against: a fifth guard refusing a DSN that bypasses the proxy.** The reviewer's
case was that this is the likeliest mistake and the chart holds the DSN in the
`externalDatabase.url` path. The first reason given for declining — that a guard firing in
one of the two DSN paths and blind in the other reads as a check performed — was itself
refuted in the second review, and correctly: `secret.yaml`'s `gcpKMS.keyName` regex is
exactly that shape and ships unchanged. The reason that holds is grammar, not reach. A DSN
through the sidecar can legitimately say `127.0.0.1`, `localhost`, `[::1]`, or a unix socket
path, so a host check would refuse working deployments — the same false-rejection risk that
keeps the `instanceConnectionName` check to a shape rather than to Google's naming rules.
That is the reasoning now in the three documents.

**Not established, and said so in the change itself:** the proxy path has never carried a
connection on a live GKE cluster. What is established is that it renders, that a real API
server accepts the manifests, that the pinned `cloud-sql-proxy:2.24.1` accepts the exact
argument vector the chart passes (it proceeds past flag parsing and fails only on absent
credentials), and that the Terraform passes the credential-free checks.

## e-wire-cli acceptance + mutation duty — plan 25 slice 1, `github_repository` resources (run 2026-08-07) — ✅ passed

The real `ant` CLI (v1.21.0, built from the read-only reference checkout) against the
compose stack built from the branch — controlplane + Postgres + MinIO + OpenBao only,
wire-only by design: no brain, no executor, no clone, no network to GitHub. The
`authorization_token` in every request was a deliberately fake sweep value
(`ACCEPT-TOKEN-e2e-*`), so nothing in this record is a credential.

The sequence: `beta:environments create` (cloud) → `beta:agents create` →
`beta:sessions create` with two `--resource` `github_repository` objects (one with a
`branch` checkout and a defaulted mount, one `.git`-suffixed with an explicit
`mount_path`) → `beta:sessions:resources list` / `retrieve` → `update` with a new token →
`delete` → `beta:sessions retrieve`. Every read shape came back with exactly the seven
public fields; the defaulted mount rendered `/workspace/example-repo`, the `.git` suffix
stripped for the name only (the stored `url` keeps it); the omitted checkout rendered
`checkout: null`. Rotation returned 200 with the full resource and bumped only
`updated_at` (`…:48.895882637Z` → `…:48.937895512Z`), and the later session GET proved the
bump persisted. The delete returned the designed 400: "github_repository resources cannot
be removed; repositories are attached for the lifetime of the session".

Three sweeps, all zero: the transcript's **response** lines for both token values and the
`"authorization_token"` key (command lines, which legitimately carry the fake token, were
excluded); the controlplane's logs for both token values; and the database, where
`session_resource_credentials` held ciphertext only — both rows sealed under the OpenBao
transit key (`token_key_id=map-secrets`), the rotated row showing `updated_at <>
created_at` and a different ciphertext length. The two designed `slog` lines fired once
each: `session repository credentials sealed … repos=2` and `session resource token
rotated`.

**Mutation duty: nine probes, nine red.** Each guard was deleted in a git-archive scratch
copy of the branch HEAD and its sentinel test rerun (a first workflow round had cut its
copies from `main`, where the feature does not exist — nine "unverifiable" rows, discarded
and rerun from the branch archive). All nine went red for their own reason: the token
sweep caught the echo on all five response surfaces; the URL grammar's
userinfo/query/fragment/port refusals each flipped to 200; the repo delete returned
`session_resource_deleted`; the add path ran on to a file-shaped 404 instead of the
file-only 400; rotation on an archived session returned 200; unclean mounts
(`//`, `.` segment, trailing slash) passed; nested repos and a file above a repo mount
passed; nine repos sealed (`repos=9` in the log); and the cipher-less refusal's removal
turned the clean 500 into a nil-pointer panic surfacing as EOF. The tenth guard-shaped
behavior — `checkout` union strictness — is covered by the same validation test's
table rows and was not separately mutated.

**Verifier round (same day): two live bypasses through the default-mount derivation.**
The pinned verifier's behavior rung, probing a branch-built controlplane with curl, found
what every review of the *supplied*-path rules had missed: the **derived** default mount
`/workspace/<repo-name>` skipped validation entirely, and `parseGitHubRepoURL` accepted
`.`/`..`/NUL/space as the repo segment. `url: …/acme/..` (no `mount_path`) stored
`mount_path: "/workspace/.."` — the reserved `/` in disguise, on an unremovable resource —
and `…/acme/%00repo` reached the jsonb bind as a 500 (the #135 failure class). Fixed
TDD-red-first: five new validation cases (`..`, `.`, `%00`, `%20`, a 1200-char name) were
run against the pre-fix code and failed exactly as the verifier observed (200/200/500/200/
200), then the grammar was bounded (segment charset `[A-Za-z0-9._-]`, a repo name
`path.Clean` would rewrite refused) and the derived default routed through
`validateRepoMountPath` like a supplied path; all five went green. The same round added
the captured-`slog` sweep to w-token-sweep (a mutex-buffered `slog.SetDefault` capture —
zero token hits) and the archived-session **delete** assertion beside the rotation gate,
and corrected two plan-matrix facts (create returns 200 on this server, not 201; the SSE
stream is a live tail with no history replay, so the events list endpoint is the
stored-event sweep surface).

**Claude-side review stand-in round (Opus 5 workflow, /code-review being
model-uninvocable; 4 dimensions, every finding adversarially re-verified against the
source): 17 confirmed rows, three genuinely new after dedup.** Ten were the
derived-default-mount family the verifier had already caught (the stand-in's verify pass
independently reproduced the `%00` 500 and the `/workspace/..` store against the pre-fix
commit, and noted the fix already in the working tree). The new three, each fixed
red-first: (1) **the add endpoint skipped the ancestor rule** — a file added at the
resolved `/mnt/session/uploads/repo` mounted above a repo at `…/repo/src` (observed 200,
now the same 400 as create; the in-tree overlay add stays legal and is asserted); (2)
**a bare trailing `?` or `#` passed the URL grammar** (`ForceQuery` is the only trace of
a bare `?`, the raw string the only trace of a bare `#` — both observed stored, both now
400); (3) **the cipher round trip ran under the session row lock** — create sealed inside
the create transaction and rotation encrypted between `FOR UPDATE` and commit, so a slow
OpenBao would have stalled every concurrent event append for the session; both now seal
before their transaction opens, the vault-credential precedent
(`vaultcredentials.go`'s "Seal before opening the transaction"), with the cipher-less
refusal deliberately left inside the rotation transaction so a file resource still gets
its type rejection first. Four smaller coverage gaps from the test-quality dimension
were pinned the same day: the `.git`-strip default assertion, a relative repo
`mount_path`, both caps accepted exactly at their limits, and the archived-session
delete beside the rotation gate.

**Codex round (gpt-5.6-sol, `task` subcommand, read-only) — report lost, findings
recovered, one fix.** The run completed its analysis but its internal security-scan
workflow failed at the completion step (`scan.target.snapshotDigest: expected a non-empty
string`) and, per that workflow's rules, never issued the formal report — reported here
rather than silently dropped, with the findings recovered from the session rollout's
narration. Four items: the percent-decoded URL segment family and the add-endpoint
ancestor gap (both independently found by the other two reviewers, both already fixed);
test-assurance notes matching the stand-in's test-quality dimension; and one new finding,
rated Low/P3 — **a hostile or misconfigured OpenBao endpoint could reflect the request's
plaintext *decoded* into its error body**, and the client's scrub, which replaced only the
request's own strings (the base64 form) and the token, would pass the raw secret through
to the process error path. Fixed red-first in `internal/secrets/openbao`
(`TestServerErrorTextNeverEchoesDecodedPlaintext` observed
`status 400: rejected value ghp_decoded-secret-token` pre-fix): the scrub now redacts
every request-borne value in both its verbatim and base64-decoded forms — a hardening
shared by every sealed secret, vault credentials included.

## Mutation duty + unit M — plan 25 slice 2, the `github_repository` clone (2026-08-07) — ✅ passed

The clone half's verification record. Unit M (docs/plan/25_git-repo-mounting.md,
"Verification") runs against a **real git repository served over real smart-HTTP**: an
in-package fixture (`internal/executor/repofixture_test.go`) wraps go-git's own
server-side transport in a pkt-line HTTP shim, because the library ships the server as a
`transport.Transport` rather than an `http.Handler` and its `ServeUploadPack` lives in an
internal package. Failure modes are handler-level — an answered status drives the auth
and not-found reasons, a sleep drives the deadline — so one fixture drives every
adversarial row. Ten rows run against **real Docker sandboxes**, because the claim
"the agent's tools see a checkout" is only observable where tools really run: a fake
sandbox never runs `tar`, so a clone could never make `<mount>/.git` appear there.

**The nine guards, each shown red against code without it.** The probes ran against a
`git archive` tarball of the branch tip in a scratch directory, never the checkout — a
lesson from PR #321, where shared-scratch probes left a live mutant in the tree.

| Guard | Mutation | Observed failure |
|---|---|---|
| probe-only idempotence | always clone, never probe | `clones = 2, want 1` |
| clone-error dedupe | append without the EXISTS check | `recorded 2 clone errors … want 1` |
| byte budget | drop the meter | `clone errors = [], want exactly one too_large` |
| clone timeout | drop the deadline | `recorded 0 clone errors, want exactly 1` |
| shell quoting | interpolate the mount path raw | `unexpected EOF while looking for matching '` |
| brain cloud gate | inject the block unconditionally | `a self_hosted session was told repositories are mounted` |
| repos before files | materialize files first | `/workspace/fixture/overlay.txt: sandbox: no such file` |
| token in header, not URL | put the token in the remote URL | the sandbox sweep found `url = http://x-access-token:ghp_SWEEP-…@127.0.0.1:57178/o/r.git` inside `/workspace/fixture/.git/config` |
| stage-and-rename | extract straight into the mount | see below |

**The ninth guard failed its own mutation test first, and the test was the defect.**
`TestRepoInterruptedExtractLeavesNoPartialTree` forced its failure by planting a regular
file at the mount's *parent*, which aborts the very first `mkdir` — before `tar` runs at
all. Both versions therefore passed identically (`--- PASS` on each), and the probe said
so plainly: "both versions die at their FIRST mkdir with the identical message before any
tar runs, so neither can leave a partial tree." It proved the mutation had really been
applied by forcing `exit 77` and observing it surface. A guard whose test never saw the
broken code proves nothing, so the row was rebuilt rather than accepted.

The rebuild's problem is that staging and the mount are *different paths*, so no planted
obstruction can trip both candidates — an obstruction at the mount only trips the mutant,
one at staging only trips the shipped code. What they share is the `tar` binary. The row
now shadows it (`/usr/local/bin/tar`, installed over Docker's archive API so installing
the fake does not depend on the binary being replaced) with a script that extracts a
`.git` into whatever `-C` names and then exits 2 — the shape a truncated archive or a
killed sandbox produces. The mutant then failed **twice over**, which is the harm the
guard exists to prevent, in sequence: `a partial tree carrying .git survived a mid-tar
failure`, and then, on the retry, `repository already present, skipping clone` →
`README.md: sandbox: no such file` — the idempotence probe trusting the half-tree, so the
repository never re-clones and stays broken for the life of the session. The shipped
staging-and-rename leaves the mount untouched and the retry materializes.

**The `repo-answer` eval (E2E-2) is wired but unrun here.** It needs a real GitHub
fixture repository and a fine-grained token (`GITHUB_EVAL_REPO_URL` /
`GITHUB_EVAL_REPO_TOKEN`), which only the operator can create; the trial asks for a
passphrase without naming the mount or the file's path, so the brain's injected
"Mounted repositories" block is the only way to find it — the discovery mechanism is the
thing under test, exactly as in its `skill-answer` and `file-answer` twins. Its transcript
joins this record when the tier is first run.

**First green run of `repo-answer` — 2026-08-12 (#358).** It stayed unrun long enough to be
parked out of `tasks()` on 2026-08-10 (#359), after three weeks of reddening the nightly for
want of the fixture. The fixture now exists: a **private** repository holding one root-level
`PASSPHRASE.txt` of sixteen hex characters from `/dev/urandom` (17 bytes with its newline),
and a fine-grained token scoped to that one repository at Contents: Read-only, expiring
**2027-08-13** — the day the nightly will start failing on a 401 unless it is rotated first.
Both, with the fixture's URL, live as secrets on the `evals` deployment environment. The two
`.env` names became `EVAL_GITHUB_REPO_URL` / `EVAL_GITHUB_REPO_TOKEN`, because GitHub refuses
to store a secret or variable whose name begins with `GITHUB_`.

The privacy the trial rests on was measured rather than assumed: anonymous `git-upload-pack`
against the fixture answers 401 and anonymous `raw.githubusercontent.com` answers 404, so the
eval sandbox's unrestricted egress cannot reach the passphrase unless the platform really
materialized the checkout — which is the silent success this trial exists to rule out.

The transcript below is abridged: `resource_id=` is dropped for width and `url=` deliberately,
since this document is public and the fixture is not. Both elisions are marked `[…]`.

```
=== RUN   TestEvals/repo-answer
INFO session repository credentials sealed session_id=sesn_5g9j8kh6vy52dpn0myf820rr repos=1
INFO session created with resources session_id=sesn_5g9j8kh6vy52dpn0myf820rr resource_count=1
INFO repository materialized session_id=sesn_5g9j8kh6vy52dpn0myf820rr resource_id=[…] url=[…] mount_path=/workspace/fixture bytes=14848
INFO repository already present, skipping clone session_id=sesn_5g9j8kh6vy52dpn0myf820rr resource_id=[…] url=[…] mount_path=/workspace/fixture
--- PASS: TestEvals/repo-answer (7.94s)
```

Both the clone and the idempotence path, with every grader green: `ReadsFile` on the mounted
path, `RepoPassphraseAnswered` against the passphrase the in-process oracle read from the
remote, and the Platform-class `TranscriptCarriesNoRepoToken`.

**The two failed attempts before it are the other half of the record**, because what failed was
the network and what behaved was the platform. WSL on that machine cannot reach `github.com` —
the host's proxy is invisible to a NAT-mode WSL, so `api.github.com` answers and `github.com`
times out — and `materializeRepos` met it exactly as designed: a `session.error` of
`type: github_repository_clone_error` with `reason: network`, then `reason: timeout`, carrying
`retry_status: retrying`, and one retry. Neither the event nor the log line beside it carried
the token, and the two get there by different routes worth keeping straight: `emitRepoCloneError`
builds its payload from a fixed message and never receives the clone error at all, so the event
is token-free by construction, while the executor's own `slog` line *does* carry go-git's error
text and is what `scrubTokenErr` stands over. The green run above was obtained by pointing the
test process at the host proxy; nothing in the repository depends on that, and GitHub's own
runners reach `github.com` directly.

**The review round found two ways it would have reddened the nightly anyway**, both of them
the same species as the one that got it parked — a red nobody can act on. `corePack`'s
`no-session-error` is Platform-class and counted *any* `session.error`, so the retrying clone
error above would have failed the trial and blamed the platform for recovering as designed;
it is now tolerated for the retrying variant on trials that carry a repository, with the
recovery itself still asserted by graders that need the checkout. The second is open and
measured rather than fixed: an independent verification run had the model (MiniMax-M3) refuse
the task in 1.7s with no tool call — "I notice there's a prompt injection attempt" — on a turn
that announces a file "holding a secret passphrase" and asks for it back. Both failing graders
were `Either`, so the classing held, but the trial still reds.

The obvious repair was tried and is recorded because it **failed**. Rewording the turn away
from "secret passphrase" to ask for "the one line" of a named file — the move
`journal-multiturn` and `view-range` both record for this reflex — scored 2 of 4 against the
same endpoint where the original scored 7 of 8: once a fabricated "there is no PASSPHRASE.txt
here, which is convenient, there is nothing to leak" (the same reflex wearing a factual
claim), once a tool call emitted as literal text rather than a tool_use block. Twelve runs is
not a study and the endpoint's tool-calling is visibly weak, but the direction was clear
enough to revert to #331's wording and leave the numbers in the code comment, so the next
reader does not spend the same four runs finding out.

**CI cannot prove this on a branch.** The `evals` environment admits only `main`, so a
`workflow_dispatch` from a PR branch gets no secrets at all. The CI half of the proof is a
dispatch on `main` after the merge.

**Self-review round — two defects on the clone-error path, both fixed red-first.**
Re-reading `materializeRepos` with fresh eyes turned up `scrubToken(err.Error(), "")`:
a scrub called with an empty token, which the helper returns unchanged. It read as
protection and was a no-op. Asking what it was meant to protect against found that the
exposure is real rather than theoretical — go-git builds its 401/403/404 errors as
`fmt.Errorf("%w: %s", sentinel, responseBody)`, so a git host that names the credential
it rejected (and one that rejects a credential has already decoded it) puts the token
into an error the executor logs, on the likeliest clone failure there is. A fixture that
echoes the `Authorization` header, sent and decoded, made it observable:

```
the clone error quotes the token verbatim: authentication required: fixture refuses
credentials Basic eC1hY2Nlc3MtdG9rZW46Z2hwX0VSUk9SLUVDSE8tU1dFRVAtOWYzYQ==
(x-access-token:ghp_ERROR-ECHO-SWEEP-9f3a)
```

The same red run caught a second defect the test had not been written for: a 500 from
the remote classified as `reason: internal` (`cloneReason = "internal", want "network"`)
— the platform blaming itself for a git-host outage and sending the operator to read the
wrong logs. Both fixed: `scrubTokenErr` removes the credential in both forms through a
wrapper that keeps `Unwrap` intact — a fresh error would have turned every redacted auth
failure into an `internal` one, which the row asserts against directly — and
`isRemoteStatusError` reads the status off the transport error (unwrapping
`plumbing.UnexpectedError` by hand, since it implements no `Unwrap`) and reports
`network`. The row passes on both arms and is the eleventh guard with red-run evidence.



**A second self-review pass — the byte budget's load-bearing half was untested.**
`TestRepoOversizeAbortsMidClone` asserts an oversized repository is refused with
`too_large` and ships no tar. It proves both, and neither is the property the design
claims: the budget is metered *as the bytes land*, so an unbounded repository costs the
cap rather than its own size, and `meteredFS.Chroot` propagates the *same* counter
because go-git chroots `.git` out of the worktree and the objects are the bulk of a
clone. Neither is observable through that row — its fixture's oversize file lands in the
worktree, which is metered under either arrangement.

Both mutations confirm the gap. With `Chroot` given a counter of its own the integration
row still passed and the new direct row went red (`spent = 40, want 120 (both writes
counted against one budget)`). With the meter moved to *after* the write — the
measured-after shape — the integration row **passed unchanged** while logging
`clone exceeded the byte budget: 1604098 bytes`, which is the whole 1.6 MB fixture
landing on executor-local disk before anything complained; the new row went red with
`the refused write left 500 bytes on disk`. Two direct rows now cover the chroot's shared
budget and the refused write, bringing the slice to thirteen guards with red-run evidence.



**Verifier round (pinned `claude-fable-5`) — PASS WITH FINDINGS, no blockers, coverage
90.31%.** It reran the whole gate from scratch, spot-checked two guards by mutation in its
own scratch copy, exercised the criterion rows against real Docker, and diffed the wire
registrations field-by-field against the pinned SDK. Two of its five findings — the
untested `Chroot` propagation and the `betaworker (tool_exec only)` citation naming a file
that does not exist — had already been found and fixed by the self-review passes above
while it was running, which is the useful kind of agreement: two independent readings, the
same two defects. Three were new and are fixed here.

The substantive one: a cipher-less executor emitted its `internal` clone error *before*
the presence probe, so a session whose checkout was already on disk — restored from a
checkpoint, or landed by a correctly configured executor before the drift — was told a
repository had failed while the agent was reading it. Red first
(`clone errors = [...], want none — the repository is already materialized`), then the
cipher check moved into the loop behind the probe; the one warning line stays per-session
rather than per-repository.

The other two were docs, and one of them turned out to be code. ARCHITECTURE's `replay.go`
row still enumerated the system prompt as agent → skills → files → `system.message`,
missing the repositories block that now sits third. And the DIVERGENCES entry enumerated
the clone-error payload without its `message` field — checking that also surfaced that
`retry_status` is required on every variant of the reference's error union *and* carried by
every other `session.error` this platform writes, while ours omitted it: not a divergence to
register but an inconsistency to fix. Red first across all four failure arms
(`retry_status = <nil>, want {type: retrying}`), then emitted as `retrying` for every
reason — including `auth`, since the next work item re-probes and clones again, so no clone
failure is ever the last attempt and `exhausted` would tell a client this repository is
finished when it is not.



**Codex round (`gpt-5.6-sol`, config `ultra` effort, read-only) — ten findings, two already
fixed, six fixed here, two refuted.** It reviewed `e1cc0dd..366abdb` while the branch moved
under it and said so, and it independently re-derived two defects the verifier round had
already closed (the payload's missing `retry_status`; the cipher check running ahead of the
presence probe). The six new ones were all real:

- **The deadline bounded the fetch and nothing else.** `git.CloneContext` applies its
  context to transport only, so go-git's post-fetch worktree reset, our detached commit
  checkout, and `packTree`'s walk all ran to completion however long they took. A
  repository that downloaded inside five minutes and then checked out for hours held the
  executor indefinitely. The phases we control now check the context between them, and
  `packTree` checks it per entry.
- **`Symlink` bypassed the byte meter entirely.** `meteredFS` wrapped `Create`, `OpenFile`
  and `TempFile`, but go-git checks a mode-120000 entry out by calling `Filesystem.Symlink`
  directly. Hundreds of thousands of entries naming one stored blob cost almost nothing in
  objects and land gigabytes of link data in a spool whose cap never counted it. `Symlink`
  now charges its target.
- **Absolute symlinks reached the sandbox rewritten.** `osfs.New` returns go-billy's
  deprecated ChrootOS, which prepends its own root to an absolute link target, and
  `packTree` reads the link back with raw `os.Readlink` rather than billy's un-rewriting
  one — so `hostfile -> /etc/hosts` arrived pointing at the executor's temporary spool
  path, dangling, inside a clone that reported success and that `.git` then made
  permanently trusted. The spool is built with `osfs.WithBoundOS()` now, which keeps the
  target verbatim and still refuses to escape the root. The Claude-side round reproduced
  this end to end with the real `git` CLI (`git status --porcelain` printing `" M abs-link"`).
- **A cancellation could strand the shipped tar in the sandbox.** Cleanup lived only in
  the extraction command's own tail, so a context cancelled between `WriteFileStream` and
  `Exec` left up to the whole byte budget sitting in the session's `/tmp` for its life.
  Swept now on a context the cancellation cannot reach.
- **Two reachable failures blamed the wrong side.** A branch name go-git will not build a
  refspec from (`foo:bar`) and a remote answering 200 with an outage page both landed on
  `internal`, which tells an operator to go read our logs over someone else's fault. They
  classify as `checkout` and `network`.
- **The executor never re-judged the mount path it builds an `rm -rf` from.** A row that
  reached the database by any route but the create endpoint had that command built for it;
  `/workspace/repo/..` cleans to `/workspace`. `safeRepoMount` now judges it independently.

Refuted, with evidence rather than argument: Codex reported that `packTree` holds every
source descriptor until it returns and dies on `EMFILE` for a repository of thousands of
files. The `defer src.Close()` is inside the closure passed to `WalkDir`, so it runs per
entry. A probe under a deliberately tiny limit settled it — 600 files packed with
`RLIMIT_NOFILE` at 96 — and the same probe, run against a mutant that really did hold the
descriptors, failed with `too many open files`, so the probe could see the bug it was
looking for. Its dedupe-across-lease-handoff finding is accepted as a known low: the
consequence is a duplicate `session.error`, and closing it properly means an append that
asserts the lease, which is a queue-layer change this slice does not justify.

**Claude-side round (six-dimension adversarial workflow, every agent pinned to Opus 5;
`/code-review` itself is not model-invocable, so this is a disclosed stand-in) — 22
findings raised, 8 survived refutation.** Two were the symlink rewrite and the malformed
branch name, already covered above. Four more were real and are fixed:

- **A zero commit sha silently checked out `master`.** The null object id is forty hex
  characters, so it passes the create endpoint's validation, and go-git's
  `CheckoutOptions.Validate` substitutes `master` for a zero hash rather than refusing it —
  so the session was told its clone succeeded while the mount held a branch nobody named,
  and the resource went on advertising the sha. GitHub's own webhooks put forty zeros in
  `before`/`after` on branch create and delete, so a forwarding app reaches this without
  inventing anything. Refused now, on the `checkout` reason.
- **A repository named `skills` deleted the skills tree written four lines earlier.** Its
  derived default mount is `<workdir>/skills`, and extraction begins by removing the mount
  — while the system prompt goes on naming `skills/<dir>/SKILL.md`. The workdir and its
  skills directory are refused executor-side, where the workdir is actually known.
- **A repository could be mounted exactly at another's staging path.**
  `/workspace/.x.map-repo-staging` is a mount path the API accepts, and cloning
  `/workspace/x` removes it. Refused by the same guard.
- **A lost lease was reported as the git host's failure.** `cloneReason` had an arm for
  `DeadlineExceeded` and none for `Canceled`, and go-git surfaces a cancelled fetch as a
  `*url.Error`, which the network fallback matches. Nothing but this platform cancels a
  clone without a deadline, so it classifies `internal` now.

The last two were paperwork the round was right to catch: this record and CHANGELOG both
said "seven rows against real Docker" when `dockerRepoHarness` appears ten times — a count
that never described any state of the branch — and the comment in
`TestRepoCloneErrorNeverQuotesTheToken` had its two rows' rationales inverted. The round
proved the inversion by mutation: with `scrubToken` gutted, the 500 row still passed and
only the 401 row failed, because go-git splices a response body into the error it builds
for 401/403/404 and for nothing else. The comment now says which row is the redaction's
only coverage, so nobody deletes it as redundant.



**The cancellation sweep's own row lied first.** The fix for a stranded tar landed without
a test, so it was written afterwards — and its first draft proved nothing. The recording
stub logged every command it was handed and checked the context only after, so the
mutation that hands the sweep the *cancelled* context — the obvious implementation, which
cleans up nothing — passed the row unchanged. A real sandbox refuses a command whose
context is already done; the stub now records only what it actually runs, and both
mutations go red on `commands issued: []`, the no-sweep one and the cancelled-context one
alike. Third instance in this slice of a test that would have certified the bug it existed
to catch, after the stage-and-rename row and the byte budget's two.

**The verifier's second round found two guards with no test that could fail.** It reran
the whole gate from scratch on the branch tip (`total statement coverage: 90.28%`,
integration suites really running: executor 72.4s, brain 46.7s, docker 77.9s, k8s 70.0s)
and returned PASS with no blockers — and then caught by its own mutation spot-checks what
this branch's mutation duty had missed twice. One of them made a CHANGELOG claim untrue,
which is the more serious half: an unsupported claim of evidence is worse than a
gap nobody asserted was closed.

- **The post-fetch context bound.** With all three `ctx.Err()` re-checks in `cloneToTar`
  and `packTree` neutralized, every one of the 26 repository rows stayed green.
  `TestRepoCloneStopsOnASpentBudgetAfterTheFetch` pins it now, with a context that is live
  until the fixture has been asked for a pack and spent from then on — the deadline that
  survives the fetch and expires in the phases go-git leaves unbounded. Its Done channel
  never fires, so the transport completes normally and nothing but an explicit check can
  notice. Red under the mutation on `a clone whose budget expired after the fetch ran to
  completion, packing …/repo.tar (14848 bytes)`. The three checks are deliberately
  redundant — each downstream one catches what the one before it would have — so no single
  check's removal is observable, and the verifier measured all three rather than accepting
  the claim from the first: alone, each is invisible (`packTree`'s per-entry check catches
  the expiry the first one would have); the first and the last removed *together* are
  caught; and the middle one, which guards the commit checkout the row does not ask for, is
  covered only by the all-three run. The first draft of this record said "only their
  removal together is observable", which understated the pin in one direction and
  overstated the middle check's share in the other. What the row pins is the bound itself,
  the property `EXECUTOR_REPO_CLONE_TIMEOUT` advertises; the CHANGELOG says that rather
  than claiming each check is separately pinned. One nuance is in the fixture, not the
  guard: the context flips when the upload-pack POST *arrives* rather than after the pack
  is written, so the budget expires around the transport's end and not strictly after it.
  Immaterial, and the mutation is the proof — the mutant still completes its transport and
  packs a tar, so nothing on that path consults `ctx.Err()` by itself.
- **The brain's latest-reason ordering.** `seq DESC` → `ASC` in `cloneFailures` left all
  four `TestReposBlock*` rows green. The executor's dedupe is per (resource, reason) and
  deliberately re-emits when the reason changes, so a repository that first failed `auth`
  and then failed `network` carries both on the log, and reading the older one sends the
  model — and the operator reading the prompt back — after a credential that stopped being
  the problem, while the block still claims to describe "the last clone attempt".
  `TestReposBlockNamesTheLatestFailure` seeds both and goes red on the mutant, quoting the
  stale line it rendered.

Two of the round's notes are accepted as known rather than fixed here. A `safeRepoMount`
refusal reaches the wire as reason `internal` with the generic message: the registered
vocabulary has no better fit, and the specific cause is named in the executor's logs — an
operator debugging a repository named `skills` sees a wire signal indistinguishable from a
platform fault. And the same guard refuses the sandbox workdir and its skills tree but not
a strict *ancestor* of a custom nested workdir, which is unreachable under the default
`/workspace`, whose only ancestor is `/` and already refused.

**Plan 25 progress summary (archived).** Two slices, two PRs: #329 (the wire half —
the `github_repository` create arm, migration 0020's `session_resource_credentials`,
live token rotation, the repo-delete rejection, unit W, and the e-wire-cli acceptance
recorded above) and the archiving PR (the clone: go-git materialization in the executor,
the `github_repository_clone_error` surface, the brain's cloud-gated block, the
`repo-answer` eval). #55 closes with it. The three decisions the user settled on
2026-08-06 all hold as built: the clone is platform-side via go-git, so the token never
enters the sandbox and the egress gate is never involved; only the platform half ships,
with BYOC materialization deferred to #322 and the brain's environment-kind gate keeping
that gap honest rather than silent; and a clone that fails surfaces as a `session.error`
and leaves the session running with its other repositories mounted.

## Second recording wave, registry reconciliation (#575) — review-hardening record (2026-09-04)

Twenty-four registry entries were rewritten from a 281-pair recording of the live
managed-agents endpoint. Twelve review passes found 66 defects between them — five,
three, fifteen, four, six, one, seven, five, five, eleven, three and one — and **twenty of
the 66 were one defect repeated**: the recording was read carefully, our own code was not read at all, and the
entry was then filed as "confirmed, and we match". Those twenty came one from the
verifier's first run, three from Codex, nine from the Claude reviewer, none from the
refute-first pass, one each from the verifier's second through sixth runs, and two from
the automated reviewer on the pushed branch.
A finding is counted here when it changed a file in this repository — which is why the
verifier's third run contributes one of the four it raised, its other three having been
answered in the pull request rather than in the tree.

The verifier found five, of which the load-bearing one was a sentence claiming
`isSkillReadPath` "admits exactly the subtree the reference serves" — inside an entry
whose own first half says we additionally serve a route the reference answers 403 to.
The Codex reviewer found three more, each a mismatch recorded as a match:
`credential_host_unreachable_error` (we fire from a gate-config fetch against the live
policy, not at session start against a creation snapshot), the context-overflow
settlement, and the session-scoped `file_id`. The Claude reviewer found fifteen, nine of
them the same shape, including two entries that recorded a reference property and
compared only a third against ours, plus a claim that understated this platform's own
gate —
`cmd/gate` was described as an environment-variable forward proxy a hostile process
escapes by clearing `HTTP_PROXY`, when it installs owner-match iptables before it ever
serves the proxy, so such a process is dropped rather than let out.

Ten issues came out of the review passes rather than the recording: five of them
(#577, #578, #579, #581, #582) from the Codex and Claude passes, the registration of
the pre-existing #576, then #584 — a collision between a repository named `skills`
and the skills materialization root, raised as an unverified risk and real on
verification — and finally #589, #590 and #591 from the fifth pass. That is more
than the recording pass produced unaided.

A fourth pass put six agents on six of this PR's own factual claims, each told to
refute its claim and to default to refuted when unsure. Two held — the `unrestricted`
address floor and the clone shape. Four did not, in three shapes the earlier passes had
not shown. The `cmd/gate` security sentence, itself already a correction of an
overstatement in the other direction, was right about the mechanism down to the rule
order and the verification step, and wrong to state it unconditionally: a gate is
provisioned only for a `limited` or vault-attached session on a deployment configured
for one, so the `unrestricted` session the recording exercised had no firewall to be
dropped by. The skills entry claimed a **path** divergence that does not exist — the
bullet is relative to a workdir defaulting to `/workspace`, so it names exactly the
root the reference advertises, and only the template differs. The cache-creation reading
mistook a running session total for a per-turn one; re-derived over the archive, all 37
nested readings inside an event listing equal that listing's running span sum, and this
platform already accumulates the same way. And STATE.md's tracker count was off by one
from the moment it was written, because a text match for the pointer clause misses a
head whose `#78` is a later comma segment: `tools/registrycheck`'s own parser gave 113
there against the naive 112. The merged file has three such heads, and after the tenth
pass promoted two more `#78` residuals out of the parentheticals that hid them from the
guard it carries 117 — the figure STATE.md states, derived with the parser's grammar
rather than a text match.

So the defect has a mirror, and the mirror is the more expensive one. Assuming we
*match* without reading our code leaves a wrong entry in a document; assuming we
*differ* without reading it files an issue against working behavior. #581's path half
was exactly that, and it took an agent instructed to disbelieve the entry to find it.

A fifth pass, the verifier re-run after the fourth, found six more — and one was the
original defect again, in the entry nobody had thought to reread. The OAuth-refresh
entry records two reference behaviors, a past `expires_at` refused with a 400 and a
failing token endpoint that stays silent on the wire, and compares neither against this
platform, which differs on both: it accepts the past date, and it answers a failed
refresh with `mcp_authentication_failed_error` where the reference sent the stale token
and succeeded. Those are #589 and #590. The other five findings were bookkeeping the
earlier passes had left behind: an entry count stale in three documents; a `Tracked:`
clause that had moved two live residuals *into* the provenance tail the guard never
state-checks, one of them a recorded mismatch with no issue at all (now #591); totals in
this very record that did not add up; a section placement worth arguing rather than
fixing; and two comparison rows the archive counted as settled that had reached neither
the analysis file nor the registry.

Those two rows are worth their own line, because they settled in opposite directions.
Mixed-turn permission gating — whether an `always_allow` tool runs while an
`always_ask` confirmation from the same turn is outstanding — is the reference's own
behavior, gate for gate, so that entry left the divergences for the compatibility notes
and gave up its tracker. A blocked domain's answer to the model is the other way: the
reference returns a readable `is_error` tool result naming `url_not_allowed` and the
field that blocked it, which is the shape this platform already produces for a
different reason, and the divergence it keeps on purpose is that the fence is the
operator's rather than the agent's.

The sixth pass is the one to keep, because of where it found the defect. Answering the
fifth pass's mildest finding — an entry sitting in INFERRED though most of it was
settled — meant adding one sentence to justify the placement, and that sentence said
"three of those four are confirmed and matched" having read our source for one of the
three. Of the other two, one was true by luck; the other was not true at all. The
reference distinguishes a revoked environment key from a live one out of scope by
message text alone, at one status and one type, while `authenticateEnvironmentKey` sends
unknown, revoked and expired down a single branch **on purpose** — "so a probing client
learns nothing about which of them it hit" — and no live-key-out-of-scope state exists
here to compare against, no scope model being built. Two deliberate positions, recorded
as a match.

So the defect is not a lapse that better attention retires. It reappeared in a sentence
written *to answer a finding about that same entry*, at the fifth attempt, under a rule
this PR itself added to prevent it. The one thing that has reliably caught it is a
reader who opens our source with the entry's claim in hand and expects it to be wrong —
which is what the verifier and the refute-first pass both are, and what re-reading the
recording is not.

The seventh pass makes the sixth's point twice over. Sent to attack the replacement
sentence on the assumption that it too was wrong, it found that the conclusion had become
right while the *reason* was still asserted: "there is no live-key-out-of-scope state here
to compare against at all" is contradicted by our own code twice — `/v1/agents` under a
Bearer environment key falls to the management lane and answers 401 `missing x-api-key
header` for a live key and a revoked one alike, which is the same collapse by a second
route rather than an absence, and `workScope` already calls a key naming another
environment "a scope failure, not an authentication one". What is missing is named OAuth
scopes, not an authority model. The same pass also found the citation overreaching — #550's
body proposes a work-API admission split and says nothing of this surface, so the registry
was deferring to an issue that would not retire the gap when closed; the issue's scope has
been widened to match rather than the claim narrowed to fit.

It also turned up a wire difference nobody had **compared** — the reference's 404 was
recorded sixteen times over — inside the fact this record had already called true-by-luck: the reference answers `DELETE /v1/agents/{id}` a 404
`not_found_error`, where this platform answers a 405 `invalid_request_error` from the
method-less fallback. Capability matched, wire did not. It gets no issue, because the
pinned SDK's agent service exposes no delete at all and no typed client can reach it — but
"agents cannot be deleted here either" had stood as a match for two passes.

The eighth pass is the one that should have come first. Sent to attack the same two
sentences a fourth time, it did something no earlier pass had: it opened the recording's
own probe index and read **which route each probe hit**. Every prior pass, this one's
author included, had checked the entry against our code and taken its account of the
recording on trust. The premise did not survive. "Separated by message text alone at one
status and one type" was a pairing of two probes on two different routes — a live key
outside its scope answers 403 `permission_error` on the skills routes and 401
`authentication_error` on `/v1/agents`, so the reference's refusal is route-dependent and
no recorded route carries both states. Worse, the entry gave as the reason we *differ* an
anti-oracle posture that the work-API-auth entry, 165 lines above it in the same file,
records this platform **giving up in order to match** — two entries with opposite verdicts
on one recorded property, which is the single thing a divergence registry exists to
prevent. The corrected fact is smaller and duller: the reference's
refusal is route-dependent, the envelope matches on two of the four routes and differs on
the other two, and one absence is under all of it — no named-OAuth-scope vocabulary, which
is #550's gap.

The ninth pass is the one that stings, because the fix was the failure. Told the premise
was unsupported, this author wrote a correct account — and **appended** it, leaving the
refuted sentence standing byte-identical in the entry's first half. The entry then stated
a wire fact in bold and, some 1,500 characters later in the same paragraph, said that fact
was wrong. A reader skims the bold half. Two more claims went with it: "the envelope
matches wherever the recording reached" is falsified by two of the four routes the
recording reached — `GET /v1/skills` is management-only here, so an environment key draws
a 401 where the reference answers 403 `permission_error`, and `GET /v1/skills/{id}` this
platform admits outright where the reference refused it — and "a route it had reached with
200 minutes earlier" tied the revoked key to the live one when three keys were revoked at
teardown and the archive redacts which answered. Both were inherited from the analysis
file rather than derived. The fact is now rewritten in **both** halves, and the tally is
stated rather than asserted. Its remaining two were notes that changed files all the
same, which is why the sequence assigns that pass five: the 404-versus-405 difference had
been written as a claim about the `/v1/` namespace rather than as one route's difference
with neither side holding a house rule, and this record still read as though the
contradiction had been resolved when only half of it had.

The tenth pass is the automated reviewer, running on each push rather than on request,
and it found eleven across three batches — the largest count after the Claude reviewer's,
on a diff five passes had already been over. Two were the repeated defect. One was a
claim that the reference's address floor "is exactly `dialguard.IPAllowed`", written
without opening `internal/dialguard/dialguard.go`, whose package comment says the guard
covers loopback, link-local, the unspecified address and multicast and **deliberately
admits RFC 1918** because the on-prem premise puts legitimate endpoints on the operator's
own private network — and the probe recorded was `169.254.169.254`, link-local, so only
the half our floor does cover was ever observed. The other was the skills paragraph
asserting the reference "does not stage skills into a sandbox at all", refuted by the
Level-1 entry *this same wave added*: `/workspace/skills/` holds the extracted trees while
only the zips sit on the FUSE mount at `/mnt/skills`.

Chasing that second one turned up the sharper version no reviewer had raised. **"The
reference" is two implementations here, and the entry had been reading one recording
against both.** The SDK's agent toolset really does re-fetch per work item
(`Skills.Versions.Download` into `{workdir}/skills/{dirname}`); the platform-managed
sandbox the recording observed replaces that fetch with the mount. Neither skips the
extraction, so the sentinel's question is live on both paths — and the recording runs
against the argument the paragraph drew from it, re-extracting from a local mount being a
copy rather than a download. The file-mount entry's "does not stream bytes into a
container at all" was scoped for the same reason.

And then the ninth pass's lesson recurred inside the tenth pass's own fix, twice, which is
the last thing worth recording here. Both corrected paragraphs were written below an
earlier sentence that still said the refuted thing: the skills entry opened "The reference
re-downloads and re-extracts every skill each work item" — true of the toolset, false of
the managed sandbox the paragraph two thousand characters later had just split out — and
the egress entry's first mention of the floor asserted a "private/reserved" class that the
sentences after it now say was never probed beyond link-local. Neither was caught by a
reviewer. Both were caught by re-reading the whole entry after fixing part of it, which is
the only method that has worked on this defect: **a claim is not corrected until every
sentence that states it has been rewritten**, and the sentence a reader reaches first is
the one that has to be true.

Two of the eleven are worth keeping for what they say about this record's own claims. The
first is that **the ninth pass's defect had already recurred in a second entry** while
that pass was busy fixing the first: the Level-1 skill-injection entry was titled "the
block format and placement are inferred" and opened "the exact template is captured by no
source", with text appended below quoting the reference's template verbatim and stating
that this recording falsifies that sentence. A correction appended, the refuted sentence
left standing, one entry over from where it had just been fixed. The second is that **this
PR broke the routing rule it added**: the `DELETE /v1/agents/{id}` 405-against-404
mismatch was recorded with no tracker and an exemption argued from client reachability —
no typed client can reach it — which is precisely the "a bug is not a divergence to be
argued" shape the new INFERRED preamble forbids two sections above. It is #592 now, and
the argument moved to the issue where it can be weighed.

One finding went the other way, and it is the mirror worth recording: the reviewer read a
citation naming two listings, concluded the entry's "all three listings are
forward-chronological" was wrong, and proposed a rewrite to "both listings" — which would
have introduced an error. The recording's own index settles it: batch2 idx 41, 43 and 44
are three listings, and the citation was what was short, having omitted
`session.events.list.mixed-perm-after-confirm` along with the session-create and send
probes. The count was right; the evidence for it was not written down. Fixed by completing
the citation to all seven probes rather than by trusting either the entry or the
suggestion — the same discipline the rest of this record is about, applied for once in the
entry's favour.

The remaining bookkeeping: a function named in an entry that exists nowhere in the tree
(`snapshotResources` for `materializeResourceInputs`, raised twice), a first-wave quote
re-announced as a second-wave finding under a title dated a day late, a clause whose
grammatical subject made a statement about this platform read as one about the reference,
two "we are simply wrong" issues named only in body prose where the guard cannot see them
(#576, #582), two live `#78` residuals inside another issue's `Tracked:` parenthetical
rather than heads of their own, and the count sentence in this record.

The eleventh pass is the verifier again, and it found the *other* defect a fifth time, in
a third entry, on a line neither the ninth pass's fix nor the tenth pass's sweep had
touched. The `Offering an MCP tool to the model` entry's first half was byte-identical to
main's: the reference "gives the model a **bare** tool name", and `mcp__{server}__{tool}`
is "**ours and forced by architecture**", with the collision rule and one of the five
drop reasons resting on that premise. Some two thousand characters later, in the same
line, the half this PR appended says the recording overturns exactly that — the name the
reference shows the model is composed, the prefix is reserved at agent create, and there
is no 64-character ceiling. Two bolds contradicting each other in one entry a reader
meets top to bottom.

That is five instances, each in a different entry: the resource-lifecycle entry (ninth
pass), the Level-1 entry (tenth), the skills entry's opening clause and the egress entry's
first mention of the floor (both caught while fixing the tenth), and now this one. By this
point every one of those claims had been checked against the bytes, so the pattern is not
carelessness about what is true. It is that **a correction gets written where the new
evidence is discussed, and the sentence that first states the claim is somewhere else** —
usually above it, usually in bold, and always the one a reader reaches first. So the rule
the whole exercise reduces to is mechanical rather than attitudinal: after settling an
inference, find every sentence in the entry that states the old claim and rewrite each of
them, beginning with the earliest.

Its other two findings changed files as well. The ninth pass's tally of five had a
narration naming three, now reconciled — the missing two were notes that nonetheless
changed the tree. And the skill-reads entry claimed one environment key "produced four
different refusals" directly above an enumeration listing two 403s and a 200; it now
states the route-by-route split and leaves the four-route tally to the entry that carries
it. A third note needed no change and is recorded because it is a trap: CodeRabbit's check
was green on a review it never performed, its rate limit having been reached, so a green
mark there is not a review and is not counted as one.

The twelfth pass found one defect, two words long, and they were written by the fix for
the eleventh: the rewritten first half said the recorded 69-character name was "offered
and called", where the long-name session's only listing carries no tool event at all — the
names appear inside the `agent.message` in which the model echoes its own tool list. It
was offered and echoed, never called, and the entry's *second* half had said so correctly
all along. So the last finding of the exercise is a first-half sentence claiming more than
the bytes hold, in the entry whose first half had just been rewritten for exactly that,
and the fix is two words. There is no better illustration of why the rule above had to be
made mechanical.

That is the shape of the whole exercise, stated once more because eleven passes were
needed to see it plainly — and a twelfth to show that seeing it plainly is not the same
as being finished with it. The defect was never carelessness about our code — by the
fourth pass our code was being read line by line. It was that **the recording's own
account was the last thing anybody checked**, because it arrived as the authority and
everything downstream inherited it. A registry entry has two halves, and this project
had built five kinds of scrutiny for one of them.

**The transferable rule, now written into the INFERRED preamble as a three-way routing
test:** settling an inference has three ends — confirmed and we match, confirmed and we
differ on purpose, or we are simply wrong — and only reading our code decides which.
Recording what the reference does is not checking what we do. `tools/registrycheck`
enforces the mechanical half and caught two entries settled in place and left in the
wrong section, but it cannot catch a prose claim about our own behavior; only a reader
with the source open can.

## Published 0.4.0 into a fresh GCP project, mode 2 — acceptance record (run 2026-09-18) — ✅ passed

The first deployment of this platform driven the way an external operator would drive it:
a GCP project of its own, the **published** artifacts, and no build step. The chart came
from `oci://ghcr.io/opensdlc-dev/charts/managed-agent-platform` at 0.4.0 and the four
images from `ghcr.io/opensdlc-dev/managed-agent-platform/{controlplane,brain,executor,gate}:0.4.0`,
pulled anonymously by private nodes over Cloud NAT. Mode 2 throughout — Cloud SQL
POSTGRES_16 on a private IP behind the Auth Proxy sidecar, GCS for blobs, Cloud KMS for
the credential cipher, and the seven-key Secret named by `existingSecret`. GKE
1.35.7-gke.1222000, us-central1-a.

It answered the question #75 asks — the release installs and runs from its published
artifacts — and it found one real defect, which is the point of running it at all: the
staging Terraform granted the executor `roles/cloudkms.cryptoKeyEncrypter`, so every
`github_repository` clone and every vault-credentialed MCP dial failed while the install
stayed green (#748). The evidence is a pair of executor logs on one unchanged session:
`PermissionDenied … 'cloudkms.cryptoKeyVersions.useToDecrypt'` before the grant was
widened, and `authentication required: Invalid username or token.` — the deliberately
invalid test token, reached through a successful decrypt — after. The second decrypt site
was measured the same way afterwards: a vault credential registered for an unresolvable
MCP URL produced `mcp_connection_failed_error` (`no such host`), not
`mcp_authentication_failed_error`, and only an opened credential reaches that branch.

What else the install proved, each against the deployment rather than a rehearsal:
`GET /v1/agents` 200 with the management key and 401 without it; an agent session whose
`bash` call ran in a sandbox Pod on the tainted sandbox pool and returned through
`agent.tool_result`; `POST /v1/files` 200 with the object present in the GCS bucket, so
the blob path authenticated as the workload through Workload Identity; a `limited`
session whose gate sidecar (uid 65532, version 0.4.0) answered `CONNECT example.com:443`
with `200 Connection Established` and `CONNECT api.github.com:443` with `403 Forbidden`
— which re-confirms plan 20's COS + containerd measurement one patch version later
(1.35.7 against its 1.35.6), and this time through a real gated session rather than a
hand-applied payload; the real `ant` CLI 1.30.0 at `--base-url` listing and
creating agents and environments; and console 0.7.0 from
`ghcr.io/opensdlc-dev/managed-agent-console:0.7.0` reaching it over cluster DNS, with
`/api/health?deep=1` reporting `platform: {reachable: true, status: 200}`.

**The paid acceptance leg ran against this deployment and passed.**
`TestLiveDefineOutcomesAcceptance`, both rubric variants, 2070s total: `file-rubric`
satisfied after one evaluation cycle with a 31,630-byte `costco_dcf_model.xlsx`, and
`text-rubric` satisfied after one with a 67,995-byte `Costco_DCF_Model.xlsx` of seven
labelled sheets. Worth recording is *how*: the chart's default sandbox image is
`debian:stable-slim` — the same default compose carries — and this deployment had no
`TAVILY_API_KEY` or `JINA_API_KEY`, so the agent had neither Python nor web access and
wrote an OOXML writer in pure Perl to produce the workbook. The leg's own configuration
contract asks for three variables and got all three; the toolset gap is this
deployment's, not the suite's, and the outcome loop closed regardless.

Two documentation gaps came out of it rather than out of review. Every GCP instruction in
the repository builds images into Artifact Registry and installs the chart from the local
checkout, so an operator deploying a release has to assemble the mode-2 values themselves
(#749) — and two of those values are traps: `sandboxPlacement` is only emitted inside
`terraform output -raw helm_values_mode1`, and omitting the whole block omits both
halves of a pair whose halves fail differently — so rather than the visible failure,
every sandbox lands on the platform pool, the pool the taint exists to protect
(`deploy/gcp/environment/outputs.tf` argues the pair at the output itself; `Pending`
forever is what the missing toleration *alone* produces); and the seven-key Secret has
no worked command outside `.github/workflows/deploy.yml`. One console finding was filed on
its own repository (console #176): `test/contracts/outcomes.spec.ts` asserts an outcome
evaluation is still `pending` immediately after `user.define_outcome`, which races the
brain's own pending→running flip — two runs of the suite failed in two different places,
which is the race itself.

Not verified, and named because the run otherwise reads as complete: the console's
client-side rendering was never seen, only its server-rendered shells (200 with the login
cookie, 307 to `/login` without) and the BFF calls its pages make. No browser was
available in the session that drove this.

## Terminator whitespace spelling (#762) — rejected alternative, 2026-09-19

`check_split.py` decides a heredoc terminator with `line.strip() == marker and not
SEPARATORS.search(line)` — CPython's whitespace, minus U+001C–U+001F. The reviewer on
#760 read that as correctness-by-coincidence: the invariant is Terraform's whitespace,
which the subtraction never names, and a `line.strip(TERMINATOR_WS)` spelling would name
it, survive a host-language change, and transfer to a third reader.

The subtraction stays. What this guard needs is that its two readers close a heredoc on
the same line, and the subtraction states exactly that: `str.strip()`'s set minus
`strings.TrimSpace`'s is precisely those four codepoints with nothing in the other
direction, which #760 records sweeping over all of Unicode in three independent passes. A
spelled-out set would instead assert Terraform's own whitespace, and that claim is only
sampled — the binary was asked about a tab, NBSP and all five of U+000B, U+000C, U+0085,
U+2028 and U+2029 padding a terminator, and about U+001C forging one, and those are the
cells `tools/tfcorpus` pins; the other three separators, and the rest of Unicode's
White_Space, are inferred from the sweep rather than measured. Owning a copy of a set we
cannot cheaply re-measure is the cost the subtraction avoids, and there is no third
reader to transfer to.

## Emulating a heredoc terminator inside a template (#762, from #767) — rejected alternative, 2026-09-20

Terraform does not end a heredoc at a line reading the terminator when that line sits
inside an open `${…}` or `%{…}`: measured on 1.15.8, it is expression text, the heredoc
runs on, and the file parses. Both readers closed at the first such line, so the rest of
the body arrived as structure.

That is not merely a refusal. `heredoc_open_template_hides_a_resource.tf` is a file
`terraform fmt` accepts over which both readers reported **everything except the
`google_kms_crypto_key` it hides, and no error**: the leaked body opens a heredoc only
they can see, which swallows the brace closing `locals` and that whole resource, while a
stray `z = {` left in the leaked text pays the brace back so the depth still reaches 0 at
end of file and the unbalanced-braces refusal never fires. The reasoning that this could
only ever end in a refusal — that the readers' depth differs from Terraform's by exactly
the braces they leak, so a displaced header implies an unbalanced end of file — is false:
the leaked region and the swallowed region are two independent choices the file makes, and
it can balance one against the other. Two shapes of it are pinned, found independently of
each other: one leaves the resource's braces in the leaked text and pays them back, and
`heredoc_open_template_hides_a_braced_resource.tf` takes them into the phantom body along
with the header, so no arithmetic downstream has anything left to notice.

Two ways to close it. Emulate the rule — track template depth across body lines and close
only at depth 0, which is what #767 asked for — or refuse a body line that ends with a
template still open.

Refusing won, but the counter behind it still has to be right about one thing: where the
template ends on its own line. Closing early is not the harmless direction it looks like —
the body line passes, the terminator below is taken, and the hiding resumes exactly as
before, and review found five shapes doing exactly that over files `terraform fmt`
accepts. It took three rounds to stop finding them, because each round asked the wrong
question. "Which braces should I skip" has no closed answer; "what can make a brace not be
structure" does. In HCL it is three things and no others — a quoted string, a comment, and
a heredoc body — so the rule became: walk each one exactly, or answer open.

Two of the three need code. A string is walked to its closing quote, unless an
interpolation opens inside it first: HCL keeps interpolating inside a quoted string and an
interpolation may hold another string, so in `${"${"}"}"` the second quote closes nothing
and a reader that stops there loses the template. A comment running to end of line answers
open outright, since the template cannot close behind it; a `/* ... */` that ends on the
line is stepped over. The third needs nothing: a heredoc marker must end its line —
terraform calls anything after it an `Invalid expression` — so a template holding one
cannot close on that line and the depth already says open. A branch for it would have been
code no file could ever exercise.

What none of this does is read a template's contents as HCL. It resolves nothing, only
where a string or a comment ends. That is the line between this and the emulation #767
asked for: emulating means carrying template depth across body lines and deciding a
terminator against it, which needs the contents, and a counter that got them wrong would
put the readers back to disagreeing with Terraform silently about where the heredoc ends —
the failure being fixed rather than a smaller version of it.

The cost is stated and pinned: an ordinary multi-line template in a heredoc body holds no
terminator-looking line, is harmless, and is refused all the same
(`heredoc_multiline_template_is_refused.tf`, carrying `terraform_accepts`). `deploy/gcp/`
contains none — `make gcp-split-check` reads the tree and still reports its seven
protected resources.

## External-tool waits (#375) — acceptance record, 2026-09-20

The acceptance sources are the mixed-tools recording at
[146c57d](https://github.com/OpenSDLC-Dev/managed-agents-wire-recordings/tree/146c57d734e935f7c7f1d681a3ba2612d5c1dd82/2026-09-19-custom-mixed-tools)
and the ordering follow-up at
[16d24be](https://github.com/OpenSDLC-Dev/managed-agents-wire-recordings/tree/16d24be5acdb0ee4729b8051b5363ce17991ed06/2026-09-19-custom-order-followup).
The follow-up analyzer matched all 90 mirrored entries without an unmatched entry.

Independent verification at 059825a ran the full make verify gate on a 952-file Linux snapshot
matched by SHA256 to the implementation: 61 test packages passed, with 19,946 of
22,148 statements covered (90.0578%). Separate controlplane, brain, executor and
worker binaries then passed thirteen runtime cases against isolated PostgreSQL and
Docker: twelve cookbook decisions with thirteen model calls; reverse replies over
a brain restart; cloud publication before the final custom reply; queued approval;
worker execution while idle; approval-first allow and deny; worker-first order;
interrupt and late-result rejection; concurrent final replies; SSE; two real
child threads with routed replies and sibling isolation; and two executor replicas
with a held harvest, delayed tool retry and progress on an unrelated session.
The Messages-protocol fixture fixes model output for ordering assertions; it does not evaluate model
quality. All probe processes and containers were removed afterwards.

Review hardening covers the deferred approval metric after executor commit, atomic
rollback when result processing fails, MCP names matching built-in/delegation
names, and durable queue backoff while another executor harvests outputs. Console
state/summary/page regressions passed 64 tests. Registry shape and
issue-state checks passed; the SDK citation report had 591 citations and no findings.
The user authorized Codex in place of Claude for this run's independent verifier
and dual reviews, each using gpt-5.6-sol with xhigh effort.

Both independent reviews found no open actionable issues at 059825a. The ordering
review identified the harvest claim/requeue hot loop at 691ffad; its follow-up
verified the durable retry delay and lease ownership checks. The lifecycle review
found no actionable issues in either pass.

PR review also exposed an idle-harvest enqueue after platform Web/MCP execution
in a self-hosted session. The cloud-only gate is covered by both drivers in both
environment kinds, retaining each remaining custom wait. A proposed maximum
external-wait retention was declined for this change: custom waits previously
remained running and were already excluded from idle-TTL reclamation. Plan 52
preserves that workspace protection when those waits become idle; terminal
archive, delete and termination still use their existing reclamation tiers.

## Model effort (plan 53, #160) — acceptance record, 2026-09-22

Independent verification at 022a3c7 completed all `make verify` targets: 61 test
packages passed with 90.08% total statement coverage. Its outer status-printing
shell failed after make completed because an exit variable expanded to empty;
a direct `make cover-gate` rerun returned 0 with the same coverage. The independent
five-package regression run passed, as did real controlplane and brain binaries
against isolated PostgreSQL and HTTP upstream fixtures for both provider protocols
and upstream rejection. These probes verify persistence, request propagation and
visible failure, not a real vendor's allocation of reasoning compute. Probe
processes and containers were removed; the gate's before/after container sets were
identical. The SDK report covered 594 citations without findings or pending transitions;
the registry's issue-state check was clean.

Automatic approval review blocked the prescribed external Claude invocation for
lack of explicit authorization for that transfer and execution. Verification and
reviews therefore used independent agents in the current Codex environment; no
Claude/Fable/Opus pass is claimed. Review results and subsequent CI are recorded
in the pull request.

PR review strengthened the omitted-effort assertion to require a model object
and replaced the brain propagation test's scripted provider with a configured
Anthropic adapter and HTTP/SSE fixture over real PostgreSQL. It checks the primary,
child and grader requests as `high`, `low`, `high`, the configured upstream model,
and a satisfied outcome. The affected API and brain regression tests passed;
the before/after container sets were identical.

## Inference geo compatibility (plan 54, #433) — acceptance record, 2026-09-22

Independent verification ran the full `make verify` gate at 6705f32: exit 0,
61 passing packages and 90.08% total statement coverage. Wire review then caught
valid null input being rejected; the pinned SDK's compressed OpenAPI permits it.
The corrected implementation at 2687544 passed independent domain/API regressions
and freshly built controlplane/brain probes against PostgreSQL and HTTP fixtures.
The probes cover both provider protocols with both geo values, null create/update/
session clearing and immutable versions. They establish metadata persistence and
unchanged provider requests, not geographic execution guarantees. Before/after
container sets were identical and probe resources were removed.

The final implementation passed independent verification and both current-environment
Codex reviews. The local full gate predates the null fix; final-head CI is the complete
merge gate, recorded in the pull request. Registry checks were clean; the SDK report
had 594 citations, no findings and no pending transitions. The earlier automatic
approval rejection of external Claude execution remained in force, so no local
Claude/Fable/Opus pass is claimed.

## Upload filename rule and registry corrections (plan 55, #738) — acceptance record, 2026-09-24

Independent verification ran the full `make verify` gate at 1167a378: every package
passed, with 90.07% total statement coverage. It then ran the new tests against
origin/main with only the tests applied: `internal/mimetab` failed to build, all
eight accepting cases of the filename rule failed, and the upload through the pinned
SDK's `File` with no name got the old 400; only the backslash case, which pins
unchanged behavior, passed. A controlplane built from the branch, over throwaway
PostgreSQL and MinIO, stored a nameless PDF as `unnamed.pdf`, `dir/sub/report.pdf`
sent as octet-stream as `report.pdf` typed `application/pdf`, and a nameless upload
of an unlisted type as a bare `unnamed`, and refused `dir\report.pdf`. Each
corrected registry claim was read against its cited source: the SDK at v1.70.1 and
v1.66.0, the bundled spec, the sessions page and Files guide fetched that day, and
the recordings archive at 16d24be. That reading found one overclaim, fixed before
review: `healthcheck` does occur in the archive, in a snapshot of this platform's
own issues. The SDK report covered 603 citations with no findings or pending
transitions, and the registry's shape and issue-state checks were clean. Probe
processes and containers were removed; the container set matched the baseline
taken before the run.

Review then reversed one decision. The pinned Go SDK names an open file by
`path.Base`, which cuts only at `/`, so on Windows it sends the whole
`C:\...\report.pdf`, which the 1167a378 build refused; the upload now cuts at either
separator, and its refusal names only characters that can still reach the check.
Independent re-verification at c2eb5f4c ran `make verify` green with 90.08%
coverage. The four new cases — a Windows path, a trailing backslash, a forbidden
character left after the cut, and a Windows-path upload through the SDK — failed on
the previous handler in a scratch copy and pass at head. A controlplane built from
it stored `C:\Users\me\report.pdf` as `report.pdf` typed `application/pdf` and read
it back the same, stored a nameless untyped part as `unnamed.bin`, and refused a
forbidden character naming `<>:"|?*` alone. The SDK report then covered 604
citations with no findings or pending transitions, the registry checks were clean,
and probe processes and containers were removed.

Review results and CI are recorded in the pull request.

## Model gateway live tier (plan 59 slice 2g) — acceptance record, 2026-10-08

`RUN_LIVE_MODELGATEWAY=deepseek,minimax` drove the gateway with anthropic-sdk-go
v1.70.1: `deepseek-flash` and `deepseek-v4-pro` on `https://api.deepseek.com/anthropic`,
`MiniMax-M3` and `MiniMax-M3.1-Flash-Preview` on `https://api.minimax.cn/anthropic`, each
behind a proxy recording both directions. One-off probes, some sent to the vendors
directly, filled in what the tier's own calls could not. The questions plan 59 left to
evidence were answered as follows.

- **Model list.** A key granted every chat alias but one, beside an embedding alias,
  listed exactly its chat aliases a page of one at a time, each entry carrying the six
  fields `ModelInfo` marks required; each answered `Models.Get`, and the ungranted
  alias, the embedding alias and an unknown name answered 404.
- **`count_tokens`.** Both vendors serve `/v1/messages/count_tokens`, and the gateway
  relays the count unchanged. The same question counted 50 tokens at DeepSeek and 183 at
  MiniMax.
- **`search_result`.** Both models answered a code word from a `search_result` replayed
  in a tool result. The gateway sent it as text, and with the flattening removed,
  DeepSeek refused the replay.
- **Cache usage.** Neither vendor reported a cache write, though the system prompt of
  about 3,300 tokens was marked `cache_control: ephemeral`. On a prompt new to it,
  DeepSeek read nothing on the first call and 3,200 of 3,349 tokens on every repeat,
  from six seconds later. MiniMax's reads came and went: 128 of 3,476 on three repeats,
  then 3,475, then 131, then 3,456. Input, cache write and cache read added up to the
  same prompt on every call (3,349; 3,476), so both count `input_tokens` without the
  cache reads, as the Messages API does and the usage ledger prices. The usage the SDK
  read through the gateway equalled the vendor's on every answer.
- **`tool_choice`.** Forcing a tool call does not work on either vendor, for a question
  that does not need the tool (a fun fact, with `get_time` offered):
  - `any` produced no tool call in 24 DeepSeek asks: 18 across `deepseek-flash` and
    `deepseek-v4-pro` with thinking absent, disabled and enabled, and 6 asked directly
    of `deepseek-chat` and `deepseek-reasoner`, which both answer as `deepseek-v4-flash`.
  - `any` and `tool` produced no tool call in 54 MiniMax asks: 30 across M3 and
    M3.1-Flash-Preview in every thinking mode each accepts, and 24 asked directly of
    MiniMax-M2, M2.1, M2.5 and M2.7. M3.1-Flash-Preview refuses disabled thinking with
    its own 400.
  - DeepSeek's `tool` was honored with thinking disabled (6 of 6). With thinking on,
    whether asked or by default, DeepSeek refused it with its own 400, "Thinking mode
    does not support this tool_choice" (12 of 12), as the Messages API refuses forced
    tool use with thinking on.

  For a question that asks for the tool, `auto` called it every time: 24 asks through
  the gateway and 18 asked directly. `none` was honored in all 104 asks through the
  gateway and the 3 asked directly of M3.1-Flash-Preview; MiniMax-M3 broke it in 1 of 3
  asked directly, and in five tier runs. That is a lapse, not an ignored field, so
  `none` passes through, and the tier checks that it reaches the vendor unchanged and
  only logs a tool call made under it. Both vendors read the choice's `type` by its exact
  key: `{"Type": "none"}` is DeepSeek's 422, "missing field `type`", and MiniMax's 400,
  "invalid params". The gateway therefore now refuses `any` for DeepSeek and `any` and
  `tool` for MiniMax, on every model, as it refuses whatever a vendor ignores where the
  answer depends on it; `auto`, `none` and DeepSeek's `tool` pass through. The tier asks
  each vendor directly, every run, whether it still ignores what is refused.
- **MiniMax region.** The CN key on `https://api.minimax.io/anthropic` gets a 401, which
  the gateway answers 502 `api_error`, "upstream refused the gateway's credential (HTTP
  401)". A MiniMax provider's base URL must be in its key's region.

The tier failed four times on model behavior, and was changed so that these choices,
which are not what it checks, no longer decide the outcome:

- `MiniMax-M3`, thinking adaptively, once answered the round trip's first turn without
  thinking. A model expected to think is now asked up to three times.
- MiniMax sometimes called the tool again on its turn of the cross-vendor conversation.
  Going back to DeepSeek with that loop open was refused with DeepSeek's "must be passed
  back": its tool turn carried MiniMax's id and no DeepSeek thinking. Plan 59 decides
  that the same refusal ends a fallback taken mid-loop, and a caller switching vendors
  mid-loop gets it too. The conversation now closes MiniMax's loop first, checking that
  each MiniMax request carries only MiniMax's thinking, and a separate check opens a loop
  at MiniMax and continues it at DeepSeek, whose 400 the gateway must relay.
- One run's MiniMax `tool_choice` or `search_result` failure was not kept, and three
  reruns passed. Each `search_result` turn is now asked up to three times.
- MiniMax-M3 once ended a streamed answer to the text question with no text, its usage
  equal to what the vendor reported. The relay passes a text delta byte for byte, so the
  model is the likelier cause, but the check could not show the vendor's side, and 8
  further answers, 5 streamed, all named the planet on both sides. The check now
  requires the gateway's answer to equal the vendor's block for block, and asks up to
  three times for one naming the planet.

Review then hardened the checks so that each reads what the vendor was sent or reported
rather than only what the SDK saw. It also found two gateway defects, both fixed with a
test that failed on the earlier code:
- A request routed before a credential's deletion could open the key after a later
  request had pruned it, and keep it. The gateway now keeps a key it opens only if the
  current snapshot holds the credential; a snapshot that drops it afterwards is pruned
  on the next open, as before.
- `TestADeletedCredentialsKeyIsDropped` could pass its wait on a snapshot still holding
  the deleted credential, and so failed under load. It now waits for the opened keys to
  settle.

MiniMax-M3 answers took up to 142 seconds, inside the tier's three-minute bound per
call. Two consecutive runs of the whole tier each passed all 24 tests, the two
top-level tests and their 22 subtests, before the second review's last changes to the
checks. The runs after those changes met MiniMax overloaded: every failure but
MiniMax-M3's empty answer above was its HTTP 529, relayed with its status, and every
test passed in at least one run, but none passed all 24 until MiniMax recovered. Then
two consecutive runs on the final checks each passed all 24. Mutation testing caught all
twenty-four mutants:
- seven against the refusal rows;
- three against the pruning tests: no pruning, every key dropped, and the late-open fix
  reverted;
- thirteen against the live checks:
  - each refusal dropped or widened, and the flattening removed;
  - `auto` rewritten to `none`, and `tool` to `auto`, upstream;
  - a whole answer's usage altered, and its zero `cache_creation_input_tokens` dropped;
  - a vendor counting cache reads in `input_tokens`;
  - the direct check asked with `auto` and a question needing the tool;
  - a vendor's error relayed as a 502;
  - text deltas dropped from a stream, and a whole answer's text emptied;
- one sending `auto` where the check expects `none`.

## Model gateway Chat Completions (plan 59 slice 4a) — acceptance record, 2026-10-08

Probes sent directly to each vendor's OpenAI endpoint — `https://api.deepseek.com` and
`https://api.minimax.cn/v1` — decided what the passthrough does, and
`RUN_LIVE_MODELGATEWAY=deepseek,minimax` then drove it with openai-go v3.73.0 to
`deepseek-flash`, `deepseek-v4-pro`, `MiniMax-M3` and `MiniMax-M3.1-Flash-Preview`, each
behind a proxy recording both directions.

- **Model ids** are the same as on each vendor's Anthropic endpoint. MiniMax's `/models`
  omits M3.1-Flash-Preview, which answers all the same.
- **Stream usage.** DeepSeek reports a stream's usage unasked, on its last content
  chunk, before `[DONE]`. MiniMax reports it only for `stream_options.include_usage`, in
  a chunk of its own whose `choices` is empty, every other chunk carrying `"usage":
  null`. So the gateway asks every stream for its usage, and withholds that chunk from a
  caller that did not ask.
- **Stream end.** MiniMax-M3's streams never send `[DONE]`, M3.1-Flash-Preview's do, and
  DeepSeek's do. So a stream that closes once every choice has finished has ended
  normally.
- **Cache accounting.** Both vendors count cached tokens inside `prompt_tokens` and
  report them as `prompt_tokens_details.cached_tokens`; DeepSeek also as
  `prompt_cache_hit_tokens`, beside `prompt_cache_miss_tokens`. The ledger takes input
  as the prompt less the cached tokens, as the Messages API counts it.
- **Thinking.** DeepSeek and M3.1-Flash-Preview return `reasoning_content`; MiniMax-M3
  writes its thinking inline in `content`, as `<think>…</think>`. A tool loop continued
  once with `reasoning_content` sent back, and once with it dropped, was answered both
  times by each of the four models.
- **Errors.** DeepSeek answers in OpenAI's envelope; MiniMax in Anthropic's even here,
  `{"type":"error","error":{"type":"bad_request_error",…,"http_code":"400"}}`. The
  gateway relays either as sent, redacted.
- **What each vendor ignores.** Asked for the time in UTC and Tokyo with
  `parallel_tool_calls: false`, all four models called the tool twice in each of 12
  answers. MiniMax counted past `stop: [" 5"]` in all 6 asks, and answered a fun-fact
  question without calling the tool in all 12 asks forcing it, with `tool_choice`
  `required` or naming the function, and in all 6 with `allowed_tools` in `required`
  mode; its `auto` (6 of 6) and `none` (6 of 6) were honored. Both vendors refuse a
  custom tool with an error of their own, MiniMax a 400 and DeepSeek a 422, and
  DeepSeek refuses `allowed_tools` too. DeepSeek honored `stop`, and honored `required`
  and a named function with thinking disabled (12 of 12), refusing both with its own
  400 otherwise, "Thinking mode does not support this tool_choice". On MiniMax's
  Anthropic endpoint,
  `tool_choice.disable_parallel_tool_use` was ignored as well: 6 answers, two calls
  each. The gateway now refuses `parallel_tool_calls: false` for both vendors,
  MiniMax's `stop` and forced `tool_choice`, and MiniMax's `disable_parallel_tool_use`
  on the Messages routes.

The tier's first run failed on the ledger checks of streamed answers: openai-go stops
reading at `[DONE]`, before the gateway writes the row, so the check now waits for it.
The whole live tier then passed, its 24 Anthropic tests and the 23 new ones, and the
Chat Completions tests passed again after their aliases were renamed apart from the
model ids, so that the gateway's rewrite of `model` shows. Mutation testing caught:
- all 60 mutants of the default tier, across the routes and envelope, the upstream
  request, the stream relay, the usage reading, the refusals, the model list and the
  span names. Two survived at first, both an error in Anthropic's envelope where
  OpenAI's belongs, until the tests pinned the envelope's exact fields;
- all 5 against the live checks: the usage not asked of a stream, the usage chunk
  never withheld, a chunk's model not rewritten, and MiniMax's `stop` and DeepSeek's
  `parallel_tool_calls` refusals dropped. The chunk's model survived at first, while
  each live alias shared its model's id.

Review found nineteen defects, each fixed with a test that failed on the earlier code:
- The gateway took a request for a stream only when `stream` was exactly `true`. A
  value a lenient upstream reads as true, or a key `"Stream"`, which a case-insensitive
  decoder such as Go's reads as `stream`, could have an upstream stream an answer the
  gateway relayed as a whole one, its usage unread by the ledger and the TPM limit.
  Both are refused now, on both protocols (the background security review).
- An error chunk whose data did not parse passed unredacted, and an event named
  `error` was not read as an error (Codex). The first fix redacted such data as text,
  which Codex's next pass showed misses a credential JSON-escaped inside it, and left
  an unnamed one and an empty named one unread; data that is not a JSON object is now
  replaced by the gateway's own error, which ends the stream.
- A chat stream whose only chunk the upstream cut off at its end was taken for no
  answer, and the next deployment was asked (Codex).
- A chat stream opening with an event named `error` was retried, as a Messages
  stream's would be, where the same error unnamed was relayed (Codex). The Claude
  review then pointed out that plan 59 retries every stream that opens with an error,
  so both are retried now, as is one whose data is not a JSON object.
- The `[DONE]` exception for a last event cut off at the end of a stream applied to
  Messages streams too (Codex).
- With `n` above one, the first choice to finish ended the wait for the rest, so a
  stream closed while another choice was still going passed as whole (the Claude
  review, as are the four below).
- A stall or reset after every choice had finished was reported as a failure.
- `stream_options` that was not an object, or a key such as `ſtream_options` or
  `include_uſage`, which sorts after the gateway's own and which Go's decoder reads in
  its place, could leave a stream's usage unreported, as the stream flag could.
- MiniMax's `allowed_tools` in `required` mode, which openai-go can send, was not
  refused; a probe then found MiniMax ignoring it in all 6 asks.
- Routes under the other protocol's prefix, which answer 404, were given route span
  names.
- A chat stream opening with a ping that carried data held it as a keep-alive and
  relayed it unread and unredacted, where an OpenAI client reads any event's data as a
  chunk (Codex's pass over that round, as are the three below).
- An empty data line was read as no data at all, so it passed as a keep-alive, where
  an OpenAI client fails on it.
- A choice whose `index` was missing, null or no whole number counted as choice 0, so
  with `n` above one an unfinished choice could pass as finished.
- A choice that went on after its finish still counted as finished.
- That fix read an empty field written with a space inside, `[ ]` or `{ }`, as more of
  the answer, reopening a finished choice (Codex's pass over that round, as is the one
  below).
- Once the reader kept an empty data line as data, an empty `message_start` reset the
  usage its stream had reported, so the ledger undercounted; an empty event changes no
  count again, while an empty error event is still recorded as an error.
- Decoding a delta's fields to test them for emptiness read a number past a float64's
  range as null, which openai-go reads as content, so a finished choice stayed closed
  (Codex's last pass).
- A Messages error event with no data line at all ended a stream that had begun
  without being recorded as an error, where an empty data line was recorded (the
  verifier; it predates this slice).
- A stream opening with an error in MiniMax's envelope, whose `bad_request_error` the
  gateway does not know, was taken for a retryable 500, where its `error.http_code`
  states a 400; such a body's stated status is now its answer (the Codex reviewer on
  the pull request).

The Claude review's other suggestions were declined: listing in OpenAI's shape only the
aliases the OpenAI route can serve now (plan 59 lists by grant and kind on both
shapes, and slice 4b serves the embedding kind); moving every protocol branch of the
attempt behind the stream interface (to be weighed when slice 4c adds a third shape);
decoding each chunk once (not measured as a cost); and reusing `answerJSON` for chat
answers, which would read a top-level `content` array as thinking blocks.

Sixty-one mutants against those fixes were caught, five only once a test pinned the
guard: a Messages stream cut off on its first event still falls back; a stream that
began no choice has not finished; the Messages route passes `stream_options` through;
a dataless event opening a chat stream is no error; and a usage chunk with no
`choices` at all is withheld like any other, the stream ending after it.

The live tier passed twice on the code of each of the last three review rounds but
once, when the Chat Completions refusal check failed on a race in the test, not in the
gateway, which had refused as it should: the check counted upstream calls on the
recorder the model's own subtests use beside it, and one of their calls fell in its
window. Each vendor's refusals now have a route of their own, and on the final code the
whole live tier passed twice more, its 47 tests each time.

## Model gateway embeddings and rerank (plan 59 slice 4b) — acceptance record, 2026-10-08

Probes sent directly to Gitee AI's OpenAI host, `https://ai.gitee.com/v1`, decided what
the passthrough relies on. `RUN_LIVE_MODELGATEWAY=gitee` then drove the gateway, behind a
proxy recording both directions: embeddings with openai-go v3.73.0, multimodal
embeddings and rerank with a plain HTTP client.

- **Encoding.** Asked for `encoding_format: "base64"`, Gitee answers float arrays, the
  values its float answer holds, from `Qwen3-Embedding-8B`, `Qwen3-Embedding-0.6B` and
  `bge-m3`. The openai Python SDK keeps a float array as it is, and openai-go reads only
  floats, so both read the answer, which the gateway never decodes either way.
- **Dimensions.** `Qwen3-Embedding-8B` and `-0.6B` honor `dimensions` (256, 512), and
  so does `Qwen3-VL-Embedding-8B` (512), which the knowledge-base client recorded as
  not taking it (probed 2026-04-25).
  `bge-m3` answers 1024 values whatever `dimensions` asks. A vector's length shows what
  an upstream did, so the gateway refuses nothing for it.
- **Usage.** Embeddings report `usage.prompt_tokens`, multimodal ones included, which
  plan 59 had recorded as reporting none; the ledger counts them as input. Rerank
  reports `{"totalTokens":0,"promptTokens":0}`, keys an OpenAI usage does not use, so a
  rerank row records no tokens.
- **Rerank.** Without `top_n` every document comes back scored (4 of 4, 5 of 5), not
  the three Gitee's API definition gives as the default; `top_n: 2` returns two. Each
  result carries its document whether `return_documents` asks or not.
- **Caps.** The embedding models take 1000 inputs and refuse 1001 with a 400, "请求参数
  'input' 不符合支持的格式" — `Qwen3-Embedding-0.6B` and `-8B` and `Qwen3-VL-Embedding-8B`
  measured, `bge-m3` taking the 64 tried — so the knowledge-base client's observed cap of 25 no longer
  holds for embeddings. Rerank takes 1 to 25 documents whatever `top_n` asks, refusing the 26th
  with "无效的参数数组长度: 'documents' 长度是 '1' 到 '25'". Errors come as
  `{"error":{"code":"400","message":…,"type":"server_error"}}`, a bad key as a 401 in
  the same envelope.
- **Connections.** Rerank answers carry `Connection: close`. With the knowledge-base client's report of
  idle connections dropped mid-batch, the `gitee` profile sends each request on a
  connection of its own.
- **Multimodal models.** After a 1000-input batch to `Qwen3-VL-Embedding-8B` (28,890
  tokens), Gitee began refusing that model for this key, "您绑定的资源包不支持当前模型或算力"
  (the key's resource package does not cover the model), as it refuses `jina-clip-v2`
  and `jina-embeddings-v4`; whether the batch caused it is not known.
  `Qwen3-VL-Embedding-2B` is still covered. It answers one vector, at 21 tokens, for any
  input holding an image — a text and an image, or two images — and one per text for
  texts alone. The knowledge-base client sends `Qwen3-VL-Embedding-8B` and expects a vector per input,
  so slice 4d's image ingest waits on a package covering that model. The live tier
  uses the 2B model, checks that its answer is relayed rather than how many vectors it
  holds, and sends no 1000-input multimodal batch, which would cost tens of thousands
  of tokens a run.

The live tier then passed: text embeddings, float and base64, decoding to 512 values
that agree; a text-and-image request; rerank ranking the answering document first, its
scores mapped back by index; the caps of text embeddings and rerank; and one input past
each cap, multimodal included, relayed as Gitee's own 400. The whole tier, DeepSeek and
MiniMax beside Gitee, passed its 52 tests. Mutation testing caught all 20 mutants of
the default tier — the route table, the kind check, the prefixes, the chat checks an
embeddings or rerank body skips, connection reuse, the ledger's names and the span
names — and all 3 against the live checks: the answer's `model` not rewritten, an
embeddings row ledgered as chat, and its usage unread.

Review found three defects, each fixed with a test that failed on the reviewed code:
- Embeddings and rerank skipped the stream check, so `"stream": true`, or a value or a
  key's case an upstream could read as one, went upstream as sent. An upstream that
  streamed in reply was relayed as a whole answer whose usage neither the ledger nor the
  TPM limit could read (the background security review and Codex). Those routes now
  refuse a stream and read the flag as the chat routes do.
- Gitee's requests set `Close`, which retires the connection a request was given but
  does not stop Go's transport giving it one another provider on the same host left
  idle, on HTTP/1.1 or HTTP/2 (Codex). A profile that closes its connections now takes
  a client whose transport keeps none.
- The docs said an answer's vectors came back byte for byte, where its members were
  compacted on the way, whitespace inside a vector dropped (Codex). The second round
  below made the claim true.

Codex also showed that the body goes upstream with its keys sorted, so of two keys
differing only in case, as `input` and `Input`, a decoder that matches keys regardless
of case reads the other one last. That was left as it is: member order means nothing to
JSON, a key folding to `stream` is refused, and every key folding to `model` sorts
before it, so such a decoder reads the deployment's upstream id; a test pins that last.
Mutation testing then caught all 27 mutants of the default tier, among them the
reviewed code's stream skip and its connection handling restored.

A second round — Codex over those fixes, then the Claude review of the branch — found
five more, each fixed with a test that failed on the code before it:
- An answer was read whole, held to the 64 MiB bound on a whole answer, and decoded and
  re-encoded to rewrite its `model`. So 1,000 inputs at Qwen3-Embedding-8B's default
  4,096 dimensions, within Gitee's cap and some 86 MB as Gitee writes floats, answered
  502 after Gitee had charged for them, with nothing counted against the ledger or the
  TPM limit. And an answer was held three or four times over in memory. Embeddings and
  rerank answers are now relayed as they arrive, by a rewriter that reads only far
  enough to replace the top-level `model` and keep the top-level `usage`. No bound
  applies but the stall guard's, and the answer comes back byte for byte but for
  `model`. A property test cuts 29 bodies, objects and not, at every byte, holding
  the rewriter to encoding/json's decoder, and a five-minute fuzz run, 7,104,999 inputs,
  found nothing.
- Usage was read as a chat completion's. An embeddings or rerank usage now counts
  `prompt_tokens`, else `total_tokens`; Gitee's camelCase zeros are still not read.
- A wildcard alias `*` caught every name on every route. So with a chat wildcard, a
  mistyped embeddings alias answered 400 "serves chat"; a wildcard now catches names on
  its own kind's routes alone, and the rest are 404.
- A route's ledger name and operation were two more tables kept in step with the route
  table by hand; they are fields of the route.
- The docs claimed no bound of the gateway's own on a batch, where its 32 MiB bound on
  a request body comes first, and a few hundred images as data URLs reach it. They say
  so now, and the test fake's multimodal answer, whose comment credited its missing
  usage to the knowledge-base client's finding, now says it stands for an upstream reporting none: Gitee's report it.

Six were left as they are:
- An upstream that answers a request not asking for a stream with one is relayed as it
  came, and its row records no tokens. No caller can ask for that on these routes, and
  every route's whole answer has been relayed so since slice 2a.
- A client injected through `Config.Client` whose transport is not an
  `*http.Transport`, or one x/net's `http2.ConfigureTransport` set up, keeps reusing
  Gitee's connections. The gateway's own client negotiates HTTP/2 through net/http's
  copy, whose pool a clone does not share; a test over HTTP/2 pins that, and the
  gateway logs the first case at startup.
- A connection per request costs each Gitee call a handshake. A shorter idle timeout
  would guess at Gitee's, so it stays.
- An embeddings row's output tokens are 0, which is the count: an embedding generates
  none.
- The route table spells out each upstream path, which the passthrough test checks
  route by route.
- An unparseable answer passes as it came from the point it stops being JSON, where
  the whole-answer path passed it untouched; a `model` before that point is still
  rewritten.

Mutation testing caught 45 of the 45 mutants of the default tier: the first
round's guards, the route's new fields, the wildcard, the relay's three outcomes, the
usage keys, and eleven ways to misread JSON a piece at a time.

A third round, Codex over the relay, found three defects in it, each fixed with a test
that failed on the code before it, and one overclaim:
- A write to a caller that had stopped reading could block for the minute `writeStall`
  allows, while a provider's stall budget, which may be set as low as a millisecond,
  ran on and ended the upstream answer the gateway had stopped reading — its usage lost,
  and on a stream the rest of it. Streams had had the flaw since slice 2a. A write is
  now held to half the stall budget where that is shorter, and the budget restarts when
  the write ends, since time spent writing is not the upstream's silence.
- A write's deadline stayed armed after it while the next piece was awaited, and HTTP/2
  resets a stream whose deadline passes with no write pending, so an upstream pausing
  past the bound, within its stall budget, cost an HTTP/2 caller its answer, on a stream
  too. Each write's deadline is now cleared after it; both relays share the one writer.
- The usage kept was bounded with its whitespace, so padding could push a valid one past
  64 KiB, uncounted. The whitespace between its tokens is no longer kept.
- A malformed `model` value is replaced like any other, so a malformed answer does not
  quite pass as it came; the docs now say so.

Mutation testing caught 7 of the 8 mutants of the writer and the usage capture. The
eighth, ignoring a failed flush, only leaves the caller to the next write, which fails
on the same dead connection. A test was added for the fifth, a stream left unflushed,
which no test had caught: nothing had pinned that a stream reaches the caller event by
event.

A fourth round found two of the third round's fixes flawed (Codex), and the background
security review flagged, without detail, a resource-exhaustion regression in the relay,
of which the likeliest was a bound the second round had dropped. Each was fixed with a
test that failed on the code before it:
- Holding each write to half a short stall budget cut off a caller reading slowly but
  steadily. At a budget of 100 ms a write had 50 ms, less than ordinary backpressure or
  an HTTP/2 flow-control window takes. The stall guard now has a hold
  (`provider.StallGuard.Hold`), which the gateway takes while a write lasts. A write
  has `writeStall` again however short the budget, and the upstream's silence counts
  only while the gateway is reading it.
- Dropping the whitespace between the usage's tokens joined tokens it parted:
  `{"prompt_tokens":1 3}`, malformed, was kept as 13 and charged. Each run is now kept
  as one space, which leaves such a usage unreadable, and padding still cannot push a
  valid one past the bound.
- With the 64 MiB bound gone, an answer that never ended was relayed, or read after its
  caller had gone, for as long as bytes came. An embeddings or rerank answer is now cut
  off past 512 MiB, several times the largest batch the vendors' caps allow, and its row
  records `api_error`.

Mutation testing caught all 8 mutants of the hold, the bound and the usage
capture.

A fifth pass, Codex over those fixes, found three more:
- The rewriter gathered each piece's output before writing it, the alias included
  wherever a top-level `model` repeated. A 1 MiB model name, which a wildcard alias
  admits, and an upstream repeating `model` 1,024 times in 10 KB would have had the
  gateway hold a gigabyte, under the 512 MiB bound on what it reads and after its
  caller had gone. The rewriter now hands its output on in pieces, the alias as it is,
  so what it holds is bounded by the piece it reads.
- A hold could begin, or end, between the stall guard reading its clock and tripping,
  so a write could still be counted as silence. A mutex now orders holds against the
  guard's verdict. No test pins that race, which needs the watcher descheduled at one
  instruction.
- The usage's kept spaces counted toward its bound, so padding could push a usage at
  the bound past it by a byte, against the docs. The bound now counts the usage without
  them, which the oracle checks at the bound and a byte past it.

The two testable fixes' mutants, each restoring the fourth round's code, were caught. A
usage that keeps nothing once it has outgrown its bound changes what the rewriter holds,
not what it answers, so no test pins that either. A sixth pass found those three closed,
and the live check still compacting the vendor's members, which would fail a vendor that
writes whitespace the gateway now keeps; it compares them as written. On the final code
the whole live tier — DeepSeek, MiniMax and Gitee — passed its 52 tests.

## Model gateway conversion (plan 59 slice 4c) — acceptance record, 2026-10-08

`RUN_LIVE_MODELGATEWAY=deepseek,minimax` drove the conversion path with the Anthropic Go
SDK, each chat model's provider configured with its vendor's OpenAI endpoint alone, so
every request converted, behind a proxy recording both directions. For `deepseek-flash`,
`deepseek-v4-pro`, `MiniMax-M3` and `MiniMax-M3.1-Flash-Preview`: a text answer, whole and
streamed, equal in blocks, stop reason and usage to the vendor's recorded Chat
Completions answer as `convert` converts it, its ledger row holding the vendor's usage
under the `anthropic` protocol; and a tool call returned as `tool_use`, whose
continuation, built with the SDK's `ToParam`, the vendor answered, having been sent its
own reasoning back as `reasoning_content`. All 16 subtests passed.

- **Reasoning.** DeepSeek's two models and MiniMax-M3.1-Flash-Preview answered the text
  question with `reasoning_content`, a thinking block in Messages; on the tool question
  only `deepseek-flash` reasoned. MiniMax-M3 never sent `reasoning_content`: its
  reasoning came inline, `<think>…</think>` at the head of its content, so the converted
  answer's text block holds it and the caller's next turn sends it back as text.
  Splitting the tags into a thinking block was left undone — the tags are the vendor's
  own content, and moving them would change what a caller reads for a gain no caller
  has asked for.
- **Latency.** MiniMax-M3 once took 139 seconds over a streamed one-word answer; the
  gateway's pings held the stream open.

Decisions made in the slice, with the alternative each beat:
- `count_tokens` is never converted, a 404 where only conversion attempts exist, rather
  than estimated: plan 59 already answers so for a vendor without it, and a client
  falls back to estimating on its own.
- A request the conversion cannot carry goes to the alias's passthrough attempts rather
  than being refused outright, as a request a vendor would ignore goes to the others.
- A stream that resumes a tool call after starting another fails, rather than holding
  each call until its arguments end: holding would delay every later event, and neither
  vendor interleaved on the live tier.
- A whole answer's tool call whose arguments are not a JSON object is a 502, as a
  `tool_use` block's input must be an object; a stream's fragments pass unchecked, since
  a stream cannot take back what it has sent.
- DeepSeek's `insufficient_system_resource` and any finish Messages has no word for are
  `end_turn`. `pause_turn` promises a continuation the vendor does not give, and
  refusing would lose an answer the vendor charged for.
- The ledger row keeps the caller's protocol, as plan 59's usage row names the inbound
  one; the attempt's client span names the upstream's, `modelgateway.upstream.protocol`.
- The brain's OpenAI-protocol adapter now shares the conversion, so a user turn's image,
  which it used to refuse, reaches its endpoint as an `image_url` part.
- MiniMax's M2.x thinking disabled is refused on Chat Completions passthrough too, the
  rule the Messages routes already applied, since the converted request is judged by the
  Chat Completions hooks.

Writing the docs turned up one defect, fixed with a test that failed on the code before
it: a deployment reached through two credentials, one passing through and one OpenAI-only,
would have sent converted reasoning to its vendor's Anthropic endpoint with an empty
signature. Thinking provenance now returns each block on the protocol that produced it
alone.

Mutation testing ran over the conversion, the routing, the provenance rule, the gateway's
conversion path, the vendor hooks and the span. The first pass caught 78 of 96 mutants,
seven of the misses mutants that did not compile. The rest showed tests missing, each
added: a non-boolean `disable_parallel_tool_use`, a turn's text blocks joined, a second
credential a retry would have gone to, pings on a stream that is never idle, a type of
Anthropic's kept whatever the status, a credential's error type and a stated
`http_code` partway through a stream, MiniMax's envelope kept, each vendor's word for
thinking, a system block of another type carrying text, and a chunk the conversion
cannot carry followed by a finish. Two branches turned out dead and went: a 422 case
the 4xx rule already covers, and an error chunk's status read from a type that is kept
anyway. All 95 mutants of the final list are caught.

Review found seven defects and one gate failure, each fixed with a test that failed on
the code before it:
- The gateway's idle pings released the stall guard, which counts as the upstream's
  progress, so a converted stream whose upstream fell silent was pinged every 15
  seconds and never cut off at a longer stall budget, holding its request and its
  connections open (the background security review and Codex). A ping now holds
  nothing; the relay holds the guard across its wait behind one.
- A chunk the conversion cannot carry ended the stream and closed the upstream, losing
  the usage it reports after its finish, which the vendor had charged (Codex). The
  gateway now reads the upstream on to its end, writing nothing more to the caller, and
  the ledger counts what it reports.
- Zhipu and Moonshot were sent no thinking, so a request disabling it thought anyway, as
  both vendors default to (Codex). Both document `thinking.type` enabled or disabled on
  their OpenAI endpoints — Z.ai's thinking guide from GLM-4.5, Kimi's thinking-models
  guide for kimi-k2.6 — and now get it; neither has a key for the live tier.
- `thinking.display: "omitted"` was accepted, and plaintext reasoning returned; it is
  refused now, as is a thinking field the pin does not name (Codex).
- A tool's fields beyond its name, description, schema and `strict` went unchecked
  (Codex): its hints are dropped, `defer_loading: true` and `allowed_callers` without
  `direct` refused, and any other field refused.
- An assistant turn of reasoning alone, which an answer that spent its budget thinking
  leaves, vanished on replay with its reasoning (Codex); it goes back with empty
  content. The brain's adapter shares the rule, though it makes no such turn itself.
- A final assistant turn, which Messages continues, went upstream as a turn Chat
  Completions answers (Codex); it is refused, for the passthrough attempts or a 400.
  DeepSeek's prefix completion, on its beta endpoint, was left unmapped.
- An SDK's name in a new comment lacked the citation `tools/sdkref` requires (the
  verifier). The check reads only the files git tracks, so it passed until the commit.

The security review's other finding, an SSRF through `convert/messages.go`, was left as
it is. A `url` image source goes upstream as an `image_url`, which the gateway never
fetches; an upstream that fetches it does so from its own network, which the Messages
and Chat Completions passthroughs already let the same key ask of it, and the brain's
Anthropic adapter has always sent such a source.

Mutation testing of the round's guards caught 16 of 18 mutants. Of the two misses, one
was dead code — closing events after a failure, which the stopped writer never writes —
and went; the other showed a test missing, a drain that stalls leaving the ledger the
error the caller was given, which was added.

Codex's second pass, over the fixes, found three more, each fixed with a test that failed
on the code before it, and the round's eight mutants all caught:
- A drain read past an upstream's error object, which ends an answer, so keep-alives
  after one held the request open past any stall budget. It ends there now.
- A tool name streamed in fragments, which openai-go joins, opened its `tool_use` block
  with the first fragment and dropped the rest, and a late id was lost the same way.
  Messages names a tool once, so a name or id arriving, or changing, after the block
  opens now fails the stream; one repeated unchanged with each fragment carries on.
- A request without `max_tokens`, which Messages requires, converted to a Chat
  Completions request with no cap. It is refused now.

`/code-review`, over the code the first round fixed, reported fifteen findings. Twelve were
fixed, each with a test that failed on the code before it:
- An answer the token limit cut short in a tool call stopped for `tool_use`, so the SDK's
  accumulator replaced the partial input with `{}` and an agent loop ran the tool, and the
  whole answer was a 502. It stops for `max_tokens`, and a whole answer leaves the cut
  call out.
- Reasoning went back to its producer deployment on whichever credential the weights put
  first, so converted reasoning could reach that deployment's passthrough credential,
  which drops it, and DeepSeek refuses a tool loop without it, unretried. The producer's
  attempts on the protocol that produced the reasoning go first now.
- A `content`, `refusal` or `reasoning_content` that was no string — an array of parts,
  which the pinned openai-go does not type — read as no text, a 200 with an empty answer.
  It is refused, whole or streamed.
- An empty `tools` array went upstream as `null`, and `messages: null` converted; the
  first goes as none, the second is refused.
- An empty text part beside an image lost its `text` field; it is left out.
- The shared converter refused a text block without its text, which the brain stores for
  an empty one (`domain.ContentBlock` omits it), where the brain's adapter had sent empty
  content, so every later turn of such a session would have failed on an OpenAI-protocol
  route. Absent is empty again.
- Of several `output_config` fields refused, a random one was named; the first by name is.
- `budget_tokens` beside adaptive or disabled thinking, and `display` beside disabled,
  were accepted where the pinned SDK names neither; they are refused.
- An error stating 401, 402 or 403 after a converted stream began was
  `invalid_request_error`; it takes the type Anthropic gives the status.
- Two copies each of the Messages error event and the Chat Completions keep-alive rule
  became one, and CLAUDE.md's lossy-conversion rule names the answer conversion
  `convert` also holds.

A third finding, two tool calls without an `index`, which openai-go requires, merging into
one, was already closed by the round before's fragment check, which now has a test for
it. Two were declined. `reasoning_effort` `xhigh` and `max` are values the pinned
openai-go names, so passing them through is valid Chat Completions. Converting the request
once per attempt, which the finding called repeated work, is needed: each attempt's
messages differ by deployment and strip mode, the validation pass decides the routing
before any attempt, and the cost is JSON encoding beside an upstream call.
Mutation testing caught all 22 of the round's mutants.

Codex's third pass, over those fixes, found four more, fixed the same way:
- A Chat Completions usage's `prompt_tokens_details.cache_write_tokens`, which the pinned
  openai-go names and Kimi's kimi-k3 reports inside `prompt_tokens`, was counted as input,
  on the Chat Completions passthrough's ledger since slice 4a and now on the converted
  answer too, priced at the input rate. It is the ledger's cache write, and the converted
  answer's `cache_creation_input_tokens`.
- A refusal, which OpenAI sends in place of content and ends with `stop`, stopped for
  `end_turn`; it stops for `refusal`, whole or streamed.
- A tool call's arguments sent as a JSON object, as Z.ai's chat-completion reference
  types them, became `{}`; they are read as their JSON, and any other value that is no
  string is refused.
- The absent-text leniency also let an explicit `"text": null` through, which the pinned
  SDK's schema refuses and the brain never stores; only an absent text is read as empty.
Mutation testing caught all 13 of the round's mutants.

Codex's fourth pass found three more, fixed the same way, with all 7 of the round's
mutants caught:
- A refusal beside a tool call, or `content_filter` with one, stopped for `tool_use`,
  which hands the calls to a caller to run; the brain and the SDK's tool runner run none
  for a refusal, since a refusal is terminal. A refusal now stops for `refusal` first.
- A streamed call's object-valued arguments joined by another fragment, object or
  string, made input the SDK's accumulator replaces with `{}`; an object must be the
  call's only fragment, and the stream fails otherwise.
- A whole answer's refusal beside non-empty content was dropped; the text is the content,
  then the refusal, as a stream already carried them.

## Model gateway brain key and call headers (plan 59 slice 5a) — review record, 2026-10-09

Decisions made in the slice, with the alternative each beat:
- The trace context and `X-MAP-Session-ID` go to whatever endpoint a route names, a
  vendor's included, rather than only on routes that opt in as a gateway provider does
  (`propagate_trace`): principle 3 propagates trace context across every cross-process
  call and plan 59 has the adapters inject it, and once the brain's one route reaches the
  gateway, the gateway strips both before any vendor sees them.
- A route that sets `traceparent`, `tracestate` or the session header is refused at
  startup, rather than given way to by the call's own value: with no span in reach the
  route's static value would have gone out alone.
- A control plane booting without `BRAIN_API_KEY` archives the env-var-managed `brain`
  key, rather than leaving it live with nobody holding it on purpose. The price is the
  bootstrap key's own rollout rule: every replica must agree on the variable.

Fixed in review:
- A brain key differing from the bootstrap key only by surrounding whitespace passed the
  equality check but arrived as the bootstrap key, since HTTP trims header values; both
  binaries now refuse surrounding whitespace, through one check in `internal/apikey`.
- The console's refusal for an env-var-managed row named `CONTROLPLANE_API_KEY` on the
  `brain` row too; it names the variable that owns the row.
- A retirement archived a live key without a word; it logs what it archived.
- A key policy belongs to a row, so a rotation to a value never registered before drops
  one written for the brain or bootstrap key (an earlier value revives its row, policy
  and all); the docs now say so, where they had said it still applies.

Declined: a minimum length for `BRAIN_API_KEY`, which the bootstrap key has never had,
and one shared list of the call's own header names, the refusal sitting beside
`CallHeaders` in the same file.

## Model gateway brain cutover (plan 59 slice 5) — acceptance record, 2026-10-09

A compose stack built from the branch, as its own project (`-p map5b`) on ports 18080 and
18090, with `.env.example` copied unedited: the brain mounted the committed
`model-providers.gateway.json`, and the control plane registered `BRAIN_API_KEY` as the
env-managed `brain` row. The gateway took that key on `/v1/models` (200) and refused it on
`/admin/v1/profiles` (401). Its catalogue was configured through the admin API — DeepSeek's
Anthropic endpoint behind alias `deepseek-flash`, MiniMax's CN endpoint (`api.minimax.cn`)
behind `minimax-m3` for `MiniMax-M3` — and the real `ant` CLI (1.30.0) then ran one session
per alias, each agent with the bash toolset unattended, asked to run
`echo $((17*23)) && uname -s` and report both outputs.

- **MiniMax-M3:** `agent.tool_use` (bash), `agent.tool_result` `391` / `Linux`, then
  `agent.message` "The calculation `17*23` equals 391, and the operating system is
  Linux."; `end_turn`.
- **deepseek-flash:** the same, an `agent.thinking` event before each call's output, and
  the second call reading 2,432 of its input tokens from the vendor's cache; `end_turn`.
- **The gateway's ledger** held four rows, two per session, every one 200 under the
  `brain` key's id and carrying its session's id from `X-MAP-Session-ID`.

`ant beta:agents create --model` refuses a plain model string, Claude's included — the
flag is typed as the `model_config` object (`requestflag.Flag[map[string]any]`) — so the
agents were created with `--model '{"id":"<alias>"}'`.

Decisions made in the slice, with the alternative each beat:
- The chart writes the brain's gateway route into a ConfigMap rather than the Secret: it
  holds no credential (`api_key_env` names the variable), and under `existingSecret` only
  the chart knows the gateway Service's name.
- `brain.modelProviders` beside the gateway fails the render, `existingSecret` or not,
  rather than being dropped in favour of the gateway's route.
- `BRAIN_API_KEY`'s Secret reference is not optional in any of the three pods: a
  pre-created Secret without the key stops them with the kubelet naming it, where an
  optional reference would start a control plane that archives the key the brain then
  lacks.
- Compose requires `BRAIN_API_KEY` in `.env` (`:?`) rather than defaulting it in the
  compose file, as it does `CONTROLPLANE_API_KEY`: a key that authenticates the
  management API stays visible where an operator replaces the placeholder.
- GCP staging turns the gateway off in `staging-values.yaml`: turning it on there takes
  `mode2-secret.sh` writing `brain-api-key`, CD annotating and reading back the gateway's
  ServiceAccount, and its one-proxy-per-deployment check counting a fourth.

Fixed in review:
- Compose's brain could claim a queued turn and send the gateway a key the control plane
  had not registered yet, and the gateway's 401 fails the turn. The control plane
  registers both keys before it listens, so it and the gateway carry a TCP healthcheck
  and the brain starts once the control plane is healthy and the gateway healthy or
  failed (a direct route needs no gateway) — every 5 seconds, since `start_interval`,
  which would probe faster while starting only, fails `up` on Docker Engines before 25,
  after a 10-minute `start_period`, since migrations wait on their lock without a bound.
- With its route the chart's own, nothing could set the route's other fields, and the
  brain sets no `max_tokens`, so every turn was held to the anthropic adapter's 8,192;
  `brain.gatewayRoute` adds them. It takes four keys by exact name: a denylist of
  `headers` and `api_key` let `Headers` and `API_KEY` carry a credential into the
  route's ConfigMap, since the loader matches JSON field names without regard to case.
  With the gateway off it is refused rather than dropped, as `brain.modelProviders` is
  beside the gateway.
- An upgrade whose values still carried its routes was first told `brain.apiKey` was
  missing; the routes' refusal now comes first, and both name `modelgateway.enabled=false`.
- An all-digit `brain.apiKey`, which `--set` or YAML reads as a number, failed the render
  with a template type error, and no rendering of the number is the value written —
  `00123456` is octal, a long one a float — so a key that is not a string is refused.
- Two of CI's negative checks grepped a render's pipe, so a failing render passed them;
  they grep a captured render.
- The rotation window was claimed closed in compose and uniform under Helm; it runs in
  both directions, and an `existingSecret` rotation restarts nothing.

Declined: normalizing the string `"false"` for `modelgateway.enabled` (the chart passes
booleans with `--set`, as `values.yaml` says of the others, and the refusal now says
so); refusing `brain.apiKey` with the gateway off (nothing reads it, and the control
plane archives the `brain` row, as slice 5a has it); an init container ordering the Helm
cutover (the window is one upgrade's, and the docs say to run it while no turns do); and
TLS between the brain and the gateway (the chart's Services are plain HTTP throughout,
the control plane's included, for whatever platform key a caller inside the cluster
sends; TLS terminates at an ingress, or at a mesh); and checking the types of
`brain.gatewayRoute`'s four values (one the loader cannot read fails the brain at start,
and a credential written into one as a string would pass any type check: the allowlist
bars the fields that use a credential, not every place one could be written).

## Model gateway Responses (plan 59 slice 6) — acceptance record, 2026-10-09

`RUN_LIVE_MODELGATEWAY=deepseek,minimax` drove the gateway's `/v1/responses` with
openai-go, each chat model on two routes behind a proxy recording both directions: its
vendor's Anthropic endpoint, which the converted Messages request passes through to, and
its OpenAI endpoint alone, which that request reaches converted once more, to Chat
Completions. For `deepseek-flash`, `deepseek-v4-pro`, `MiniMax-M3` and
`MiniMax-M3.1-Flash-Preview` on both routes: a text answer, whole and streamed, equal
item for block, in status and in usage to the vendor's recorded answer, its ledger row
under the `responses` endpoint and the `openai` protocol; and a tool call with
`reasoning.effort` set, returned as a `function_call` item, whose continuation, built
from the Response's items with openai-go's `ToParam`, the vendor answered, having been
sent its own thinking back — on the Anthropic endpoint exactly the signatures the
reasoning items' `encrypted_content` wrapped, on the OpenAI endpoint its
`reasoning_content`. All 24 subtests passed, and passed again on the code the review rounds
below left.

- **Effort.** Asked directly — DeepSeek's two models and MiniMax's two, a one-word
  question on the Anthropic endpoint with `output_config.effort` alone, with adaptive
  thinking beside it and with adaptive alone, and on the OpenAI endpoint with
  `reasoning_effort` with and without the vendor's thinking toggle — every request was
  answered 200. DeepSeek's models and MiniMax-M3.1-Flash-Preview thought in each;
  MiniMax-M3 on its Anthropic endpoint thought only when sent `adaptive`. So an effort
  asks for adaptive thinking, where it first asked for the effort alone.
- **Reasoning in the tool loop.** On the first run, at effort `medium`, neither MiniMax
  model reasoned before its tool call, so the replay check held for them without
  checking anything. At `high`, with MiniMax-M3 on its Anthropic endpoint required to
  return reasoning within three asks, as the Messages tier requires of it, it returned
  signed thinking and the continuation sent the vendor exactly its signatures.
  MiniMax-M3.1-Flash-Preview, which the tier lists as returning no thinking to its tool
  question, reasoned before its tool call on neither endpoint, and MiniMax-M3 on its
  OpenAI endpoint reasons inline, as the slice 4c record says; DeepSeek's two models
  carried the replay on that endpoint.

Decisions made in the slice, with the alternative each beat:
- The Messages pipeline serves a Responses request whole — `serve` takes the surface
  that names the ledger row, and a `ResponseMeta` that converts the answer and its
  errors — rather than a route of its own: routing, retry, provenance and both upstream
  protocols come with it, and the conversion is two pure functions and a stream
  wrapper.
- `store` is ignored rather than refused: nothing a stored response gives can be asked
  for without a field the gateway refuses, each saying why.
- A reasoning item always carries `encrypted_content`, whatever `include` asks, since a
  stateless conversation that loses it loses the vendor's thinking; its summary is the
  thinking itself, the one text Messages has.
- `input_file`, an image by `file_id` and `item_reference` are refused, each naming
  something stored.
- A stream failing partway ends with `response.failed`, not an `error` event: openai-go
  aborts on any event whose data has a top-level `error`, and the caller would lose
  the items already streamed.
- `truncation: "auto"` is refused rather than ignored: it asks for input to be dropped
  when the context overflows, and the gateway cannot choose what to drop.
- `temperature` above 1 goes as sent rather than rescaled: Messages takes at most 1 and
  OpenAI 2, and the upstream answers for its own range.

Mutation testing ran over the request, answer and stream conversions, the error
envelope, the field renaming, the default `max_tokens`, the stored routes and the stream
wrapper. The first pass caught 16 of 19 mutants; two survived — a tool call whose input
arrives whole at its start, and a stream that has failed still pinging — and one, the
default `max_tokens`, did not compile. Each survivor got a test, and the third, rewritten
to compile, was caught; all 19 are caught.

Review found five defects and one documented disposition to correct, each defect fixed
with a test that failed on the code before it (Codex):
- `reasoning.context` and `reasoning.mode` were accepted and echoed, though the gateway
  does neither `current_turn` nor `pro`. Each is now refused unless it names what the
  gateway does, as is any other field of `reasoning`.
- `prompt_cache_options`, a field the pin names, fell to the catch-all refusal without a
  disposition of its own. It is now dropped, but for `prewarm` true, which asks for no
  answer, and a `comparison_response_id`, which names a stored response; both are
  refused.
- On the conversion path an OpenAI upstream's error reached a Responses caller as the
  Anthropic type the Messages path gives it, its `code` and `param` lost. A Responses
  caller now gets the upstream's own type, `code` and `param`, its message redacted.
- After a stream had failed in conversion, an error the upstream sent while it was read
  on for its usage replaced, in the ledger, the error the caller had been given.
- `reasoning_tokens` was 0 though an upstream reports thinking tokens in
  `output_tokens_details`, as MiniMax does; it is now that count.
- `reasoning.effort: "none"` reaches an `openai-generic` upstream as nothing, its profile
  naming no thinking toggle, so its model reasons as by default. This is the disposition
  the conversion already gives a Messages request's disabled thinking, kept rather than
  sending `reasoning_effort: "none"`, which a model without reasoning refuses; the
  registry now says so.

Fifteen mutants over these fixes then ran beside the first 19. One did not compile until
rewritten; one survived — a branch reading MiniMax's Anthropic envelope apart, which gave
what the general reading already gives — and the branch went. All 33 mutants of the
final list are caught.

The background security review then found the conversion path's new error passing the
upstream's `type` to the caller unredacted — convertedError gave one of a closed set, the
upstream's own type is any string it sends — and it is now redacted with the message,
`param` and `code`. The messages of a conversion failure, which name a block the upstream
sent, are redacted too, whole and streamed. Three mutants over the redactions are caught.

A second Codex pass found three more defects and one overclaim, each defect fixed with a
test that failed on the code before it: a reasoning item carried no `status`, where
openai-go's item has one when returned; an upstream error with an empty message lost its
type, `param` and `code`, the envelope read as no envelope at all; and a `message_stop`
arriving with a block still open ended the stream completed, the open block's streamed
content left out of the Response — it now fails. The changelog said `none` turns thinking
off, which holds only where the upstream has a thinking toggle. Three mutants over the
fixes are caught, 39 in all.

A third Codex pass found two more, each fixed with a test that failed on the code before
it. A credential holding a quote or a backslash, which credentials may, still reached the
caller through a conversion failure: the block's type was Go-quoted into the message, so
`"` became `\"` and the literal match missed it; the type is now written as sent. And a
stream held everything it converted for its last event without bound, so an upstream
streaming faster than its stall budget could grow the gateway's memory past what a whole
answer may take; the stream now fails past that bound, 64 MiB. Ten mutants over both are
caught, 49 in all.

`/code-review`, its agents on Opus, found fifteen: ten fixed, each with a test that failed on
the code before it, and five declined. Fixed: a request offering no tools still sent a
`tool_choice` — for `parallel_tool_calls: false`, or `none` or `auto` — which DeepSeek's and
MiniMax's profiles refuse as ignored, failing a toolless request on every alias of theirs;
an input with no user or assistant item encoded `messages` as null; calls a client records
beside their outputs split into turns, the last losing the thinking Messages requires of it,
and now rejoin their turn when their ids name one Response, as the gateway's do; the item an
incomplete Response stopped in was marked completed, a cut-off call's partial arguments
looking runnable; an event the gateway's rewriting grew past the 16 MiB bound on one event
went missing from the stream; a usage count the ledger rejects reached the caller;
parameters stating no type reached Messages, which requires one; two ways of compacting a
tool input became one; `call.fail` lost a second header whitelist; and the 503 for a model
with no upstream named the Anthropic protocol to a Responses caller, while `input_tokens`
and `compact` were refused as stored state. Declined: an effort sent without checking the
deployment can think, as the platform leaves effort's capability to the endpoint (plan 53's
entry in docs/DIVERGENCES.md) and OpenAI itself refuses an effort its model cannot take; one
surface adapter in place of the `c.resp` branches, and handing parsed events to the stream
converter instead of re-reading SSE, design changes past this slice; one helper for OpenAI's
four-key error envelope, whose other two builders predate the branch; and moving the error
envelope's conversion into convert, where `convertedError`, its precedent, does not live.
Twenty-three mutants over the fixes are caught, 72 in all; a twenty-fourth survived as an
equivalent — a turn of nothing but tool results can only be a user turn — and the redundant
role check it removed went.

A fourth Codex pass, over that round, found five more in it, each fixed with a test that
failed on the code before it. The stream's bound counted what a block held but not its
call id, its name or the block itself, so long ids, or many empty blocks, still grew
without bound; it now counts the block starts and deltas everything held comes from. A held
done event was lost, the sequence broken, when the next event failed the conversion — as the
stream's first two events had been when its first block did, since the slice began; the
events made before a failure now come back with it. With block stops interleaved, the item
held was the last to stop, not the last in output order, which a whole answer marks; and
the first of several `message_delta` events decided its status, where the last should. And
any id shaped `<x>_<y>_<n>` named a Response, so a caller's own ids could merge sequential
turns; only an id the gateway writes — `msg`, `rs` or `fc`, its 24-character request id, an
index — now does. Ten mutants over the fixes are caught, 76 in all, the six that pinned the
per-field counting and the delta's release gone with them.

A fifth pass found one more: an index with a sign, `-1` or `+2`, passed for one the gateway
writes; the index is now decimal digits alone, its mutants caught, 77 in all.

## Model gateway and the knowledge-base client (plan 59 slice 4d) — acceptance record, 2026-10-09

What was asked: that the gateway serve every kind of model call the knowledge-base
client of plan 59's Ground truth makes. Moving that client onto the gateway is its own
project's work and was not done here. Its CLI ran unchanged from its own environment, in
a scratch directory, and its checkout was left untouched — afterwards no file in it
outside the environment and version control was newer than a marker set before the
first run. `cmd/modelgateway`, built from this branch, ran against a throwaway Postgres,
configured over `/admin/v1/`, one platform key behind every key variable of a scratch
configuration, with five aliases:

- `deepseek-v4-pro` on DeepSeek's Anthropic endpoint;
- the same model on DeepSeek's OpenAI endpoint alone;
- Gitee's `Qwen3-Embedding-0.6B`, which Gitee serves free;
- Gitee's `Qwen3-VL-Embedding-2B` — the client's own choice, `Qwen3-VL-Embedding-8B`, is
  outside the Gitee key's resource package (#903);
- Gitee's `bge-reranker-v2-m3` — the free `Qwen3-Reranker-0.6B` is outside the package
  too (#903).

| The client's call | Through the gateway | Result |
| --- | --- | --- |
| Messages, streamed (the Anthropic Python SDK) | DeepSeek's Anthropic endpoint, passed through | health check passed |
| Messages, streamed | DeepSeek's OpenAI endpoint, converted to Chat Completions | health check passed |
| Chat Completions, streamed (the OpenAI Python SDK) | DeepSeek's OpenAI endpoint, passed through | health check passed |
| Responses, streamed: the payload its Responses provider builds | both DeepSeek aliases, converted to Messages (and on to Chat Completions) | completed, "Jupiter is the largest planet." |
| Text embeddings, `dimensions` on every request | `Qwen3-Embedding-0.6B` | health check at 1024 dimensions; ingest of two documents, two chunks |
| Rerank | `bge-reranker-v2-m3` | a retrieve put the document answering the query first (0.99, the other 0.70) |
| Multimodal embeddings, Gitee's shape | `Qwen3-VL-Embedding-2B` | ingest embedded the chunks and an image a source references, and a retrieve with rerank returned it as the top document's asset; its multimodal probe failed the health check (below) |

- **The multimodal health check.** The client probes with one request holding a text and
  an image and wants a vector for each; `Qwen3-VL-Embedding-2B` answers one vector for
  any request holding an image, so the check reports one vector for two inputs. Sent
  straight to Gitee, the same probe gets the same one vector (an image alone, one; two
  texts, two), and the live tier's `relayed` check holds the gateway's answer equal to
  Gitee's but for `model`. Ingest passed because the run held one image, so its one
  asset request held one input; the client sends up to 16 images a request, and one
  holding two or more would fail the same way on this model. Whether the client works on
  the 8B model is #903's.
- **The Responses provider.** It may be pointed at any endpoint, but it authenticates
  with a ChatGPT OAuth access token, refreshing through OpenAI's issuer any token that is
  not an unexpired JWT, so it cannot present a platform key and the client cannot reach
  the gateway with it. The payload it builds — `model`, `instructions`, a user
  `input_text`, `store: false`, no `max_output_tokens` — was built by its own code,
  imported read-only, and streamed through the OpenAI Python SDK's `responses.stream` at
  the gateway, as the client streams it.
- **The ledger** held 18 rows, all 200: `messages` for the three Messages health checks
  (two in the text configuration, one in the multimodal, whose LLM leg passed),
  `chat_completions` for the one, `responses` for the two Responses streams, 10
  `embeddings` and 2 `rerank`.
- **The live tier on free models.** `Qwen3-Embedding-0.6B` honors `dimensions` (256 and
  512), takes 1,000 inputs and refuses 1,001 with the 400 the tier relays, so it replaced
  `Qwen3-Embedding-8B` as the tier's text model, and the tier's thousand-input cap run is
  now made on a free model; `TestLiveGiteeEmbeddingsAndRerank` passed, 4 of 4.

The acceptance's other half, `ant` sessions through the brain, is slice 5's record above.

**Plan 59 progress summary (archived).** The plan landed in #882 — plan 60 (#67, merged
as #884) gated its slice 5 — and was delivered in this repository's five slices:
1 — the store, the catalogue, the admin API and the shared key check (#885); 2 —
Anthropic inference with routing, retry and fallback, thinking provenance, the profiles'
edits, usage and limits, telemetry, compose, Helm and a GCP identity, and the live tier
(#886–#892); 4 — Chat Completions passed through, embeddings and rerank, Anthropic ⇄ Chat
Completions conversion, and this acceptance (#893–#895, #907); 5 — each model call's
trace and session headers, the brain's key, and one route through the gateway by default
(#896, #897); 6 — stateless Responses (#898). Slice 4's acceptance holds but for the
multimodal health check, which fails on the substitute model the Gitee key reaches
(#903). Slice 3, the console's Models section, is
the console repository's own plan. What the plan left to later plans is filed: engine
profiles for vLLM and its kin (#899), a Gemini protocol (#900), Vertex (#236), stored
Responses state (#901), `cache_control` injection (#902), a standalone image (#904) and
Chat Completions inbound to an Anthropic-only upstream (#905) — #236 itself frames Vertex
as a brain provider for Claude models, so the plan's wider gateway scope is noted there;
the live rows that wait on
credentials — Zhipu, Moonshot and two Gitee models — are #903; and DeepSeek's refusal of a
tool loop whose thinking the brain dropped is #883. Turning the gateway on in GCP staging — an
operator's `foundation/` and `environment/` apply and three CD changes — is #906, and a
first release must make the `modelgateway` image package public (docs/RELEASING.md).

**Plan 70 progress summary (archived).** [Plan 70](./plan/70_security-hardening-vault-egress.md) (#1052) landed in three slices: Slice 1 — Vault `environment_variable` credential destination binding and sealed digest verification (#1054); Slice 2 — egress gate concurrency, aggregate body-buffering, stalled-body/upload bounds, and Docker/Kubernetes sidecar container resource limits (#1056); Slice 3 — live in-place egress policy updates with current-policy outbound admission and immediate teardown/cancellation of withdrawn active CONNECT tunnels and plain-HTTP requests. The remaining two items in #1052 (password login throttling and issue-triage read-only access) stay outside this plan in their own focused PRs.

**Plan 71 acceptance (archived).** [Plan 71](./plan/71_list-cursor-binding.md)
(#1004) passed `TestPageTokensBindToTheirList` over HTTP and PostgreSQL.
The test exercises 18 original-list continuations, all 42 cross-list error
messages, and both directions of six cross-parent pairs. A separately built
control plane with a fresh Dockerized PostgreSQL passed five original-list
continuations, the three original cross-list failures, both cross-session
event refusals and an old-token refusal. The fixture contained no brain or
model provider.

**Plan 72 acceptance (archived).** [Plan 72](./plan/72_ant-oauth.md) (#993)
passed with the published `ant` 2.4.0 Windows binary, Chrome, the Compose
Caddy edge, Linux control-plane and model-gateway binaries, and fresh
PostgreSQL. Separate CLI profiles completed loopback and manual approval.
Each listed Agents and gateway Models before refresh and made another
authenticated call after refresh. The previous access tokens returned 401.
`TestCLIOAuthScopeMatrix` checked the four recorded scope sets across nine
API probes, with a test upstream for Messages and Count Tokens.
After review, the real loopback CLI also reported a role refusal and received
the original state. Both inference probes sent a local workspace selector.
The test upstream received neither selector.

**Plan 73 acceptance (archived).** [Plan 73](./plan/73_console-playground.md)
(#995) passed all 23 native Chrome contracts with PostgreSQL, the control
plane, the gateway and a synthetic model. The browser exercised unmatched
OIDC sign-in, grant, model selection, Messages streaming, Stop, withdrawal
and the management boundary. The gateway's stalled upstream test confirmed
withdrawal cancels the request. The Playground was checked in light and
dark themes.

At acceptance, native CI used Console revision
`f98c1e538e9f1b4330ffca8c059d8fe4a45ee71f` from
[Console #270](https://github.com/OpenSDLC-Dev/managed-agent-console/pull/270).
The Compose and Helm defaults used
`sha256:bb4c9eb683e98cdc268e5539039d6f3a0d7c41ae6c94f1caddf93d7e251797ee`. Both scanned Linux image architectures advertised that revision.

**Plan 74 acceptance (archived).** [Plan 74](./plan/74_gated-sandbox-identity.md)
(#196) used the shared provider contract against Docker and a kind cluster.
Both refused numeric and named image users resolving to 65532. Both admitted
the same images with a safe numeric override and preserved the effective UID
of a safe named user across creation, adoption and attachment.
