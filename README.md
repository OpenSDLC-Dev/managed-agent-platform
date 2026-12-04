# managed-agent-platform

An open-source, self-hostable platform for **long-horizon AI agents**, written in Go.

Run the whole thing on-prem or in your own VPC — **your data and your compute never leave your boundary**.

> **Status: v0.7.5.** A `v*` tag publishes container images and the Helm chart to GHCR. The GitHub Release includes worker binaries and release notes. See [the release process](./docs/RELEASING.md).

The control plane and model gateway require native login configuration. Public
management APIs authorize an issued key using its owner's current grant in the bound workspace. Private
APIs and gateway administration require browser sessions.
Gateway inference accepts workspace developer credentials or delegated tokens for an eligible initiator.
Organization budgets share each public model alias across keys and protocols.
Organization administrators manage workspaces in Console Settings. Workspace administrators assign members and service accounts in their workspace.
Existing installations need a short maintenance window for the [Default workspace upgrade](./docs/ARCHITECTURE.md#default-workspace-upgrade).

The [workspace Sessions directory](./docs/DIVERGENCES.md#private-sessions-directory) supports filtering by creator. New session budgets are set in whole Chinese fen and limit model calls across all threads. Sessions report the total list cost and threads report their own costs. [Self-hosted pricing contract](./docs/plan/79_session-cost-budget.md)

What runs today, end to end:

- **The core loop** — the wire-compatible control-plane API over an append-only session event log with SSE streaming, config-driven model providers (Anthropic-protocol and OpenAI-compatible), and the brain orchestration loop.
- **Tools in sandboxes** — the complete `agent_toolset_20260401`, executing in per-session Docker or Kubernetes sandboxes under permission policies with human-in-the-loop approval. Files are written as the configured sandbox user. `web_search` and `web_fetch` are the deliberate exception: they run in the platform executor behind config-driven backends, on both deployment modes, with no sandbox involved. A cloud environment's `config.packages` is installed into the sandbox — the six managers the reference names, in its alphabetical order — before the session's first tool runs.
- **Your own compute** — BYOC workers run a self-hosted session's tools, with dead-worker recovery and a single OTel trace across the process boundary.
- **Sandbox lifecycle** — an executor-resident reaper destroys the sandboxes of deleted, archived and terminated **cloud** sessions, and checkpoints an idle one's workspace to object storage, restoring it intact when the next message arrives. A `self_hosted` session's sandbox belongs to its BYOC worker and is never touched.
- **Session resources** — **skills**, **files** and **GitHub repositories** mount into a session; each mounted file is the session's own copy, with its own `file_id` and the upload's bytes, so deleting the upload leaves the session's mount in place; repositories are cloned platform-side into a **cloud** session, so the token never enters the container the agent controls, and a `self_hosted` session or deployment refuses one, as the reference does.
- **Memory stores** — a workspace-scoped, versioned collection of text documents attaches through `resources[]`, mounts at `/mnt/memory/<slug>`, and is read and written with the ordinary file tools; every write becomes an attributed, immutable version, and the store stays in sync across the sessions that share it, `cloud` and BYOC alike — the BYOC worker reconciling over the wire with the per-item sessions token its work items carry.
- **Dreams** — a dream consolidates one memory store over 1–100 past session transcripts. The control plane renders each transcript with secrets redacted and its size capped, mounts them beside a clone of the store, and runs a pipeline session under the model the request names — so what the job rewrites is the clone, which you review and keep or discard, and the store you fed it is untouched. The five `/v1/dreams` routes are the reference's, `ant beta:dreams` drives them, and the pipeline behind them runs four stages — orient over the transcripts, digest them through one delegated thread per batch, merge the digests into the store, then rewrite its index and report. Asking for `update_existing` instead consolidates the store you named in place, at most one such job per store at a time; that session runs with no shell, so it can create and change memories but never delete one, and a memory it retires is left as a tombstone naming its successor for you to remove.
- **Outcomes** — a text or file rubric is graded each work cycle, and revision feedback runs up to `max_iterations`.
- A failed primary model request with no pending input emits `session.error` and ends the session as `terminated`. Its cloud sandbox is eligible for immediate cleanup.
- **Session deliverables** — whatever the agent writes under `/mnt/session/outputs/` in a **cloud** session is harvested into the Files API, with or without an outcome, and lists and downloads through `GET /v1/files?scope_id=<session>` — the unfiltered list leaves a session's files out. A plain `end_turn`, a local failure that idles with `retries_exhausted`, a confirmation gate, a delegated park, or a spent delegation budget can trigger a harvest. A session-wide `user.interrupt` also triggers one when the session newly becomes idle outside an active outcome. An interrupted grading cycle discards its unfinished harvest. Archiving also collects deliverables when ending the last rescheduling child makes the session idle outside an active outcome. [#586](https://github.com/OpenSDLC-Dev/managed-agent-platform/issues/586) A `self_hosted` session never harvests, because the platform cannot reach a BYOC sandbox. Deleting the session takes what it harvested with it, rows and bytes both; archiving keeps them, and a file you uploaded through the Files API is untouched by either.
- **Vaults and egress** — `/v1/vaults` holds cipher-sealed, write-only credentials that a session attaches at create time; a `limited` environment's traffic leaves through a per-session egress gate that enforces `allowed_hosts` — widened only by the two flags beside it, which open the agent's declared MCP endpoints and a curated thirty-host set of package-registry, source-forge and container-registry hosts (host reach is what the recording establishes; whole clones and image pulls are not) — and substitutes those credentials on the way out, so the sandbox only ever holds an opaque placeholder.
- **MCP servers** — declared per agent, discovered, offered to the model and answered under human confirmation by default, with vault credentials matched and expiring OAuth tokens refreshed at the dial.
- **Multi-agent teams** — a coordinator agent's `multiagent` roster runs as concurrent **session threads** on one shared sandbox, each thread with its own agent, event log, status and stream, matching the reference's `sthr_` thread resource and its `/threads` routes. The coordinator spawns its agents, messages them, lists them and waits on them; they report back, and the session's status is a fold over its threads'. Cloud and BYOC alike — the customer-run worker stays thread-unaware, because the session view it already reads carries the child calls it must run.
- **Scheduled deployments** — a deployment binds an agent to an environment, credentials, resources and initial events; `POST /run` fires it by hand, and an optional 5-field POSIX cron schedule fires it on the clock — at most one run per occurrence across every control-plane replica, a bounded catch-up after downtime, and a classified fire failure recording an error-bearing run that auto-pauses the schedule (an unclassified one rolls back whole and retries — [docs/DIVERGENCES.md](./docs/DIVERGENCES.md) registers the trade). `/v1/deployment_runs` reads the history back.
- **Human authentication** — the control plane's private login routes issue revocable browser sessions through OIDC code flow, signed-proxy login or development-only passwords. OIDC uses no vendor SDK, with optional bundled [Casdoor](https://casdoor.org). The control plane and gateway administration share stored `user`, `developer` and `admin` roles. Mapping is optional; a first unmatched sign-in gets `user`, which reads nothing. Resource reads require `developer`; there is no read-only role. [The security guide](./docs/self-hosted-security.md#9-single-sign-on-and-the-bundled-identity-provider) covers native login, first-admin setup and recovery. Private key-management surfaces require the browser session.

Public `/v1` does not admit IdP JWTs or proxy assertions. Browser sessions reach resources through the private proxy, not raw `/v1` requests. Worker-facing public routes still admit valid environment keys, including grandfathered JWT-shaped values, without IdP sign-in. Reissue weak values or keys without expiry; enabling SSO alone does not require reissuance. See [the security guide](./docs/self-hosted-security.md) §6.

OpenAI Chat Completions clients can use chat aliases backed by Anthropic Messages endpoints. [Gateway conversion contract](./docs/plan/83_chat-to-messages.md)

The Console Playground sends prompts to configured chat models through the model gateway. An administrator enables access in Members for accounts with the `user` role. See [Playground access](./docs/self-hosted-security.md#playground).

Use `ant auth login` with the platform's Console origin for interactive CLI access. Select a workspace during browser consent. The CLI saves its scoped credentials in the selected profile. Automation can use a principal-owned API key. Native login requires `CONSOLE_PUBLIC_ORIGIN`, and private routes accept only browser sessions. See [CLI OAuth and browser login](./docs/self-hosted-security.md#cli-oauth) and the [archived key audit procedure](./docs/self-hosted-security.md#audit-archived-api-keys).

Deploy locally with [docker-compose](./deploy/compose) or to Kubernetes with the [Helm chart](./deploy/helm). Compose defaults to development password login; its `console` profile adds the published Console and one-origin edge. Helm enables both by default and requires a native login mode and public origin. Follow the [Plan 69 upgrade procedure](./docs/UPGRADING_PLAN69.md) before replacing a deployment that uses unowned keys. [CHANGELOG.md](./CHANGELOG.md) is what landed when; the [issue tracker](https://github.com/OpenSDLC-Dev/managed-agent-platform/issues) is what's next.

## Why

Most agent platforms are SaaS: your source code, your prompts, and your tool output all flow through someone else's infrastructure. For enterprises with data-residency, compliance, or air-gap requirements, that's a non-starter.

This project is that platform, self-hosted:

- **Bring your own model.** Providers are config-driven (`protocol` · `model` · `base_url` · `api_key`). The Anthropic-protocol provider works against *any* endpoint speaking Anthropic Messages — a gateway, a proxy, or a self-hosted model — and an OpenAI-compatible provider covers OpenAI, vLLM, and most internal gateways. Nothing hard-codes a vendor endpoint. Explicit `model.effort` is passed to the chosen endpoint (`output_config.effort` for Anthropic, `reasoning_effort` for OpenAI-compatible routes); omitted effort uses its default, and the endpoint decides model-specific support.
- **Bring your own compute.** Sandboxes run on Docker or Kubernetes under your control. Customer-run workers pull work from the platform, so **no inbound network access is required** into your environment.
- **Observability is built in.** OpenTelemetry traces, metrics, and logs over standard OTLP — point it at your existing Jaeger/Tempo/Prometheus stack.

## Relationship to Claude Managed Agents

We take Anthropic's **Claude Managed Agents** as our **reference implementation**: we adopt its domain model and keep our public REST API **wire-compatible** with it, so the real `ant` CLI and the Anthropic SDKs can drive this server unchanged.

This is a deliberate compatibility and design choice, not an attempt to reproduce that product. Where our goals — self-hosting, pluggable model backends, first-class OTel — call for something different, we diverge on purpose and document why.

`model.inference_geo` is preserved as protocol-compatible configuration metadata. It does not change provider requests or routing: inference geography is determined by your deployment and upstream configuration. Its echoed value is not a geographic execution guarantee; the platform does not implement workspace geo policies or regional enforcement. See [DIVERGENCES](docs/DIVERGENCES.md).

## Architecture

An agent is three independently-swappable pieces:

| Piece | What it is | Property |
|---|---|---|
| **Session** | An append-only **event log** (Postgres) | The single source of truth. All durable state lives here. |
| **Brain** (harness) | The loop that calls the model and routes tool calls | **Stateless, horizontally scalable.** If it crashes, any fresh brain replays the log and continues. |
| **Sandbox** (hands) | A disposable per-session container that runs tools | *Cattle, not pets.* A dying container is one tool-call error, not a lost session. |

Execution is **fully asynchronous through the event log and a work queue.** The brain runs no agent tool in-process: it emits `agent.tool_use`, an executor pulls that work, runs it inside a sandbox, and posts the result back; the brain wakes and continues. (Multi-agent delegation is the one exception — those tools touch no sandbox and are answered where the turn commits.) Platform-managed sandboxes and customer-run (BYOC) workers are the **same pull protocol at two deployment points**.

Two security invariants, adopted from the reference design:

1. **Credentials never reach the sandbox.** Repos are cloned with a token the sandbox never sees; tool credentials are injected at egress.
2. **A session is not a context window.** The harness may replay, slice, or rewind the event log before feeding the model, so context strategy is never baked into an irreversible compaction.

Self-hosting means you own the infrastructure these run on. The **[self-hosted shared-responsibility model](./docs/self-hosted-security.md)** draws the line: what the platform enforces in code (credential isolation, scoped auth, fail-closed egress, and the sandbox's own cgroup limits and capability drops — on by default) versus what you configure (the sandbox image, egress policy for non-`limited` environments, a hardened container runtime, environment-key rotation).

For Google Cloud specifically, **[docs/deploy-gcp.md](./docs/deploy-gcp.md)** is the deployment guide — GKE with Cloud SQL, Cloud Storage and Cloud KMS, the settings that are required rather than recommended (`podPidsLimit`, TLS in front of the control plane), sandbox-pool sizing from measured numbers, the gVisor boundary, and the teardown step `terraform destroy` does not do. The Terraform it describes is [deploy/gcp/](./deploy/gcp/). Both deployment shapes have been stood up and accepted on real GKE — the bundled-services one and the Google-managed one, the latter with the platform's database role held outside `cloudsqlsuperuser` and every backing service reached with the deployment's own credential rather than the operator's; the acceptance records are in [docs/HISTORY.md](./docs/HISTORY.md). Production *shape*, not a readiness verdict: the guide names what it does not establish.

## Roadmap

v1 delivered the core loop: `create agent → create environment → create session → send a message → the model calls a tool → an executor runs it in a sandbox → results stream back over SSE → a human approves a gated tool → the session goes idle`.

Progress is tracked in:

- **[CHANGELOG.md](./CHANGELOG.md)** — landed work, newest first; new changes accumulate as fragments in [changelog.d/](./changelog.d/) until a release folds them in, and released sections archive to [docs/changelog/](./docs/changelog/) behind index stubs post-release.
- **[GitHub issues](https://github.com/OpenSDLC-Dev/managed-agent-platform/issues)** — the backlog and open questions.
- **[STATE.md](./STATE.md)** — the active work and its task progress. The as-built system is [docs/ARCHITECTURE.md](./docs/ARCHITECTURE.md); acceptance and decision records are [docs/HISTORY.md](./docs/HISTORY.md) (older months archive to [docs/history/](./docs/history/)).

Deferred past v1 — **seams reserved, not implemented**, each tracked as an issue. The canonical list is the open issues whose titles carry the `(post-v1)` marker (`gh issue list --state open --limit 100 --search "post-v1 in:title"`, which also returns the occasional issue that merely mentions the phrase); the notes below single out what most often surprises a reader, and are neither the whole of that set nor confined to it. Vaults, skills, files, repository mounting, memory stores and scheduled deployments were on this list and have since landed; what remains includes:

- **BYOC gate delivery** ([#165](https://github.com/OpenSDLC-Dev/managed-agent-platform/issues/165)) and **credential substitution inside TLS** ([#166](https://github.com/OpenSDLC-Dev/managed-agent-platform/issues/166)) — until #166, an in-sandbox HTTPS request keeps its vault placeholders rather than having them substituted at egress.

## Development

Requires **Go 1.26+** and Docker. `go.mod`'s `toolchain` line names the Go
release CI and the release images build with; a local `go` older than it
downloads and runs that release, while a newer one keeps itself, as does any
`go` under `GOTOOLCHAIN=local`. The storage and API contract tests start
their own disposable Postgres containers, and the sandbox, shell, toolset, and
executor tests start a disposable `debian:stable-slim` container (the toolset's
search tests start a `postgres:16-alpine` one too, and one built from
`bash:3.2`). The fixtures
that drive the daemon through the `docker` CLI rather than its HTTP API — the
storage, API, sandbox and toolset ones — need that binary on PATH as well. The Kubernetes
sandbox provider's contract test additionally needs a cluster — a local
[kind](https://kind.sigs.k8s.io) cluster works, and CI provisions one. The
executor's repository tests serve a real repository through git's
`http-backend` helper, which some distributions package apart from git. A
missing daemon, binary or cluster is a hard test failure, not a skip, so the
coverage gate cannot be hollowed out.

The executor and the worker embed the static ripgrep their `grep` tool runs in
a sandbox. It is fetched, not committed: `make ripgrep` downloads the pinned
release archives from GitHub and checks their digests, and `make test`, `make
eval`, the release targets and the Dockerfile run it first. A plain `go build`
or `go run` without it still compiles, into an executor and a worker that log a
warning at startup and whose `grep` reports that they carry no ripgrep.

```bash
make build                 # build (go build ./...)
make build-worker          # write a version-stamped ./worker with the pinned ripgrep
make ripgrep               # fetch the pinned static ripgrep the executor and worker embed
make test                  # unit + contract tests (go test -count=1, with coverage profile)
make vet fmt-check         # lint
make verify                # the whole Go gate (CI additionally runs its helm, terraform and compose jobs)
make eval                  # RUN_EVALS=1: the live end-to-end eval suite (real model + sandboxes)
make registry-check        # ask GitHub about docs/DIVERGENCES.md's pointers: live trackers open, provenance known
```

Tests come in tiers. The first two run on every PR and call no model; the rest drive a
real endpoint, so they cost money and are **opt-in by an environment variable** — a
configured `.env` supplies the endpoint, never the consent to spend it on. Once opted in,
missing configuration **fails** rather than skipping: a safety net that quietly skips
itself when its credentials rot is not a safety net.

| Tier | Opt-in | What it proves |
|---|---|---|
| Unit & contract | — | logic, wire shapes, scripted provider streams |
| Dependency integration | — | real Postgres, Docker, and Kubernetes (hard-fail without them) |
| Live-model contract | `RUN_LIVE_MODEL_TESTS=1` | one real turn against your endpoint, through the adapter whose protocol it speaks (the other adapter's test skips); on an `anthropic` endpoint, also a brain tool loop of up to four requests that checks thinking replay, against the test Postgres |
| Live web backends | `RUN_LIVE_WEB_TESTS=1` | one real Tavily search and one real Jina Reader fetch through the web-tool adapters (`TAVILY_API_KEY` / `JINA_API_KEY`) |
| Live model gateway | `RUN_LIVE_MODELGATEWAY=deepseek,minimax,moonshot,gitee,zhipu,gemini` (the vendors consented to) | the official Go SDK through an in-process gateway to each named vendor's models (`DEEPSEEK_API_KEY`; `MINIMAX_API_KEY` and `MINIMAX_BASE_URL`; `KIMI_API_KEY`, a CN-site key; `GITEE_API_KEY`; `GLM_API_KEY`, a BigModel (CN) key; `GEMINI_API_KEY`; Zhipu's chat runs on its OpenAI endpoint alone, so the Anthropic endpoint's rows skip it): the model list, paged, holding every chat alias a key may use and no other; a text answer and a thinking tool call, whole and streamed, checked through a recording proxy that each model expected to think returns signed thinking — Moonshot's thinking comes back unsigned, and goes back to no vendor — and that the vendor is sent back exactly the signatures the gateway wrapped, and that the gateway's usage ledger holds what the SDK added up; a refusal relayed with the vendor's status; a fallback from a first choice that is down, whose continuation goes straight to its thinking's producer; with both named, a conversation that crosses from one to the other and back, and DeepSeek's refusal of a tool loop MiniMax opened, relayed; and, per vendor, `count_tokens` (Moonshot's 404 relayed), a `search_result` replay, the cache usage fields, the `tool_choice` values it honors beside those the gateway refuses for it (each asked of the vendor directly too, which must still ignore it), and for MiniMax its CN key on the international host; and, with openai-go on each vendor's OpenAI endpoint, Chat Completions for every model — a text answer whole and streamed, equal to the vendor's and counted in the ledger, a stream's usage chunk withheld from a caller that did not ask, a tool round trip — and each field the gateway refuses for the vendor, asked of the vendor directly too; the Go SDK again through the gateway's conversion to that endpoint, a text answer whole and streamed equal to the vendor's answer converted and counted in the ledger, and a tool round trip whose continuation sends the vendor its own reasoning back; openai-go through the gateway's Responses API, each model on its Anthropic endpoint and on its OpenAI endpoint alone, a text answer whole and streamed equal to the vendor's item for block and counted in the ledger, and a tool round trip with reasoning asked for, whose continuation, built from the Response's items, sends the vendor its own thinking back; the brain's own tool loop through the gateway, passthrough and converted, with a `system.message` between a call and its result, still sending the call's thinking back and answered — and, on DeepSeek, a route of the generic profile refused for dropping it; and on Gitee AI, embeddings through openai-go with `dimensions`, asked as float and as base64, `Qwen3-VL-Embedding-8B`'s one vector per input for a text with one image and with two, rerank scores mapped back by index, and each call's batch cap, the 400 past it relayed in Gitee's words; on Zhipu, embeddings asked as float and as base64, which it answers in floats; and on the Gemini API, its free `countTokens` for the `generateContent` request the gateway's conversion makes of a system prompt, tools with `$defs`, type unions and `additionalProperties`, a tool loop carrying a signature and the sentinel, an image, the sampling fields and each thinking setting — Gemini's parser checking each shape; the tier runs no Gemini generation; and the admin API's credential check, listing each vendor's models with its key and refused a made-up one, and its deployment test of each model and vectors deployment, one token asked for and written to the ledger as a test (results in [docs/HISTORY.md](./docs/HISTORY.md)) |
| Live MCP server | `RUN_LIVE_MCP_TESTS=1` | one handshake and one listing against a third-party MCP server (`MCP_LIVE_SERVER_URL`, optional `MCP_LIVE_SERVER_TOKEN`) through the guarded production client. Every other MCP test speaks to a fixture built from the same go-sdk the client is, so both ends agree even where that understanding is wrong; this is the only tier a real implementation can contradict |
| Live package install | `RUN_LIVE_PACKAGE_TESTS=1` | one real `apt-get install` of `jq` into a `debian:stable-slim` sandbox through the executor's package-install pass, then a `bash` tool call proving it answers — the only tier that reaches a public package mirror (`deb.debian.org`), which is why the same seam's default-tier row stubs `apt-get` instead |
| Live Cloud KMS | `RUN_LIVE_KMS_TESTS=1` | the shared credential-cipher contract suite against a real Cloud KMS key (`GCPKMS_KEY_NAME`), authenticating with Application Default Credentials — the tier that proves the envelope-encryption path against the service rather than a fake |
| Live Cloud Storage | `RUN_LIVE_GCS_TESTS=1` | the shared object-storage contract suite against a real GCS bucket (`GCS_BUCKET`) through the GCS-native backend, authenticating with Application Default Credentials — the only tier that exercises that client's production read transport, which the hermetic `fake-gcs-server` cannot serve |
| Live acceptance | `RUN_LIVE_ACCEPTANCE_TESTS=1` | the reference doc's [define-outcomes example](https://platform.claude.com/docs/en/managed-agents/define-outcomes) end-to-end against an externally running stack through the typed Go SDK — configured by `ACCEPTANCE_BASE_URL` / `ACCEPTANCE_API_KEY` / `ACCEPTANCE_MODEL` from the environment only, never `.env` (its deterministic scripted-model rehearsal runs in the default tier) |
| Live-system evals | `RUN_EVALS=1` (`make eval`) | whole sessions: API → brain → real model → sandbox → SSE, deterministically graded. [Nineteen regression tasks](./docs/plan/02_evals-system.md) spanning the built-in toolset, permission allow/deny, single- and multi-turn, skill injection, file, repository and MCP-server mounting, outcome grading, coordinator delegation across two worker threads, and memory stores in both directions; results land in `evals/artifacts/`. CI also runs this tier daily on a schedule ([`evals.yml`](./.github/workflows/evals.yml)), reading the same four model variables plus `EVAL_GITHUB_REPO_URL` / `EVAL_GITHUB_REPO_TOKEN` from the `evals` deployment environment's secrets — and failing rather than skipping while they are unset |

Configure the dotenv-loading tiers once in a gitignored repo-root `.env`: the endpoint
itself — `MODEL_PROTOCOL` (`anthropic`|`openai`), `MODEL_BASE_URL`, `MODEL_API_KEY`,
`MODEL_ID` — and the per-tier names the table above spells out for the model, web, MCP,
KMS, Cloud Storage and eval tiers. The environment wins over the file. **Live acceptance is
the exception**: `RUN_LIVE_ACCEPTANCE_TESTS` and its `ACCEPTANCE_*` settings are read from
the process environment only and are never loaded from `.env`, because that tier drives an
externally running stack rather than this checkout's.
**Never commit real credentials.** The eval fixture is the one entry with a requirement of
its own: `EVAL_GITHUB_REPO_URL` must name a **private** repository holding a
`PASSPHRASE.txt`, and `EVAL_GITHUB_REPO_TOKEN` a fine-grained, single-repository,
Contents: Read-only token for it. That trial carries no per-trial nonce, so the
repository's privacy is what keeps the answer secret.

Those are *test* settings. What a running deployment reads is separate: `BLOB_BACKEND`
picks the object-storage backend — unset or `s3` for any S3-compatible endpoint
(`BLOB_ENDPOINT` and its `BLOB_*` companions), `gcs` for Google Cloud Storage natively,
which takes `BLOB_BUCKET` alone and authenticates with Application Default Credentials, so
there is no key to distribute.

**Run the platform locally** with the docker-compose stack — controlplane, brain, executor and the model gateway against a bundled Postgres, object store (PGSTY Silo, a MinIO fork), and OpenBao (and an optional Jaeger):

```bash
cd deploy/compose
cp .env.example .env
./compose --profile console up --build  # Console: http://localhost:3000
```

Complete password setup in Console with the restricted setup-code file named by the
control-plane log. Sign in and issue an owned API key for the CLI.

Then drive it with the real CLI: `ANTHROPIC_API_KEY=<key> ant --base-url http://localhost:8080 beta:agents list` (management commands take `--base-url` explicitly; they ignore `ANTHROPIC_BASE_URL`, which only the worker/auth subcommands honor). The brain sends every model call to the model gateway, so the stack idles until the gateway's catalogue names a vendor deployment for the agent's model (configured through its `/admin/v1/` API, which managed-agent-console drives); to route the brain to your endpoint directly instead, copy `model-providers.example.json` and set `MODEL_PROVIDERS_FILE`. See [`deploy/compose/README.md`](./deploy/compose/README.md) for details; production deploys use the [Helm chart](./deploy/helm) — from v0.2.0 onward installable straight from the registry (`helm install map oci://ghcr.io/opensdlc-dev/charts/managed-agent-platform --version <X.Y.Z> ...`), with prebuilt worker binaries attached to each [GitHub Release](https://github.com/OpenSDLC-Dev/managed-agent-platform/releases). Upgrade BYOC workers together with the platform: the brain offers the model the tools of its release and a worker runs those of its own, and the work protocol, the reference's, carries no worker version, so nothing refuses or flags a mismatch.

The [project harness](./.harness/README.md) checks client configuration offline with Git and Python 3.11 or later. Its verify command tests the staged tree before a commit and the session's delivery before completion.

Contributions are welcome. Please read [AGENTS.md](./AGENTS.md) first — it documents the non-negotiable design principles and the working conventions (notably: **never guess at the wire schema**; verify against the real `ant` CLI) — and [docs/ARCHITECTURE.md](./docs/ARCHITECTURE.md) for how the platform is built.

## License

[Apache-2.0](./LICENSE)
