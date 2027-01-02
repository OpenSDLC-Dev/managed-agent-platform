# managed-agent-platform

An open-source, self-hostable platform for **long-horizon AI agents**, written in Go.

The platform ships one Apache-2.0 feature set. Run it on-premises or in your VPC and choose the compute, storage and model endpoints that handle your data.

> **Status: v0.10.0.** A `v*` tag publishes container images and the Helm chart to GHCR. The GitHub Release includes worker binaries and release notes. See [the release process](./docs/RELEASING.md).

Deploy locally with [Compose](./deploy/compose) or on Kubernetes with the [Helm chart](./deploy/helm). Compose defaults to development password login. Its `console` profile adds the Console and a same-origin edge. Helm enables both by default and requires the public origin and a native login mode. Existing installations should check the [Default workspace upgrade](./docs/ARCHITECTURE.md#default-workspace-upgrade) and the [upgrade from unowned keys](./docs/UPGRADING_PLAN69.md).

**Upgrading to v0.10.0.** Plan a maintenance window for Helm installations with bundled storage. The chart upgrade restarts the PostgreSQL, object storage and OpenBao pods. If you pinned `image.tag` or `executor.gateImage`, update those overrides too. Keep BYOC workers on the same release as the platform during upgrades and rollbacks.

[MCP OAuth verification](./docs/self-hosted-security.md#control-plane-mcp-oauth-verification) now blocks private token endpoints and MCP servers by default. If you need private access, allow only the required addresses. In a Compose override, set `MCP_OAUTH_VALIDATE_PRIVATE_CIDRS` under `services.controlplane.environment`. With Helm, set `controlplane.mcpOAuthValidatePrivateCIDRs` and supply all Service and Pod ranges. Rolling back to v0.9.0 removes this protection.

Use `ant auth login` with the Console origin, then select a workspace during browser consent. Automation can use a principal-owned API key. The control plane and model gateway require native login configuration. [CLI OAuth, first administrator and recovery](./docs/self-hosted-security.md#cli-oauth)

| Capability | What you can do |
| --- | --- |
| Agents and sessions | Stream events, ask for tool approval, coordinate multiple agent threads, grade an outcome against a rubric, or start a session on a schedule. [Execution flow](./docs/ARCHITECTURE.md#execution-flow) |
| Tools and compute | Run sandbox tools on Docker, Kubernetes or a customer-hosted worker. The executor handles web and MCP calls. [Deployment topology](./docs/ARCHITECTURE.md#process-topology) |
| Files and memory | Attach skills, files and versioned memory stores. Cloud sessions can mount repositories and publish files from `/mnt/session/outputs/`. Dreams consolidate session transcripts into memories. [Session resources](./internal/api/sessionresources_test.go) · [dreams](./docs/plan/41_dreams.md) |
| Models and cost | Route configured models through the gateway, set session budgets in Chinese fen, and inspect costs by session and thread. [Model gateway](./docs/plan/83_chat-to-messages.md) · [pricing and budgets](./docs/plan/79_session-cost-budget.md) |
| Access and secrets | Manage workspaces and service accounts, enable Console Playground access, and bind vault credentials to approved egress destinations. [Operator security guide](./docs/self-hosted-security.md) |

## Why

Most agent platforms are SaaS: your source code, your prompts, and your tool output all flow through someone else's infrastructure. For enterprises with data-residency, compliance, or air-gap requirements, that's a non-starter.

This project is that platform, self-hosted:

- **Bring your own model.** Providers are config-driven (`protocol` · `model` · `base_url` · `api_key`). The Anthropic-protocol provider works against *any* endpoint speaking Anthropic Messages — a gateway, a proxy, or a self-hosted model — and an OpenAI-compatible provider covers OpenAI, vLLM, and most internal gateways. Nothing hard-codes a vendor endpoint. Explicit `model.effort` is passed to the chosen endpoint (`output_config.effort` for Anthropic, `reasoning_effort` for OpenAI-compatible routes); omitted effort uses its default, and the endpoint decides model-specific support.
- **Bring your own compute.** Sandboxes run on Docker or Kubernetes under your control. Customer-run workers pull work from the platform, so **no inbound network access is required** into your environment.
- **Observability is built in.** OpenTelemetry traces, metrics, and logs over standard OTLP — point it at your existing Jaeger/Tempo/Prometheus stack.

## Relationship to Claude Managed Agents

Our public REST API follows Anthropic's Managed Agents contract. The [client matrix](./acceptance/client_compat_test.go) tests selected Go SDK and `ant` CLI releases against the same server. See the [compatibility register](./docs/DIVERGENCES.md) for differences.

`model.inference_geo` is preserved as protocol-compatible configuration metadata. It does not change provider requests or routing: inference geography is determined by your deployment and upstream configuration. Its echoed value is not a geographic execution guarantee; the platform does not implement workspace geo policies or regional enforcement. See [DIVERGENCES](docs/DIVERGENCES.md).

## Architecture

Sessions persist in PostgreSQL so a replacement brain can resume work. Executors and customer-hosted workers pull tool work from the queue. Configure the model route and the sandbox backend independently. [Architecture and executable contracts](./docs/ARCHITECTURE.md)

For production, consult the [self-hosted security guide](./docs/self-hosted-security.md) and the [Google Cloud deployment guide](./docs/deploy-gcp.md). The latter covers GKE sizing, workload isolation, required settings and resource cleanup. [Terraform configuration](./deploy/gcp/)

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

PR checks run without paid endpoints. Each live tier requires an explicit
environment variable. A configured `.env` supplies credentials only. Once
enabled, a tier fails if its configuration is missing.

| Tier | Opt-in | What it proves |
|---|---|---|
| Unit & contract | — | logic, wire shapes, scripted provider streams |
| Dependency integration | — | real Postgres, Docker, and Kubernetes (hard-fail without them), including a [cold restore](./docs/self-hosted-security.md#rehearse-a-cold-restore) with synthetic data |
| [Managed Agent scenarios](./acceptance/scenario_test.go) | `RUN_LIVE_SCENARIOS=1` | `go test -count=1 -timeout 30m -run '^TestScenario' ./acceptance` uses scripted turns by default. Opt in to run the same scenarios with a real model from `MODEL_*` and incur model charges. |
| [Client compatibility](./acceptance/client_compat_test.go) | — | `go test -tags=clientcompat -count=1 -timeout 20m -run '^TestClientCompatibility$' ./acceptance` runs pinned Go SDK and CLI pairs against the local stack with scripted model turns |
| Live client compatibility | `RUN_LIVE_CLIENTS=1` | Run the same command with a real model from `MODEL_*`. Each pair opens one session and investigates a synthetic incident log in Docker. |
| Live-model contract | `RUN_LIVE_MODEL_TESTS=1` | one real turn against your endpoint, through the adapter whose protocol it speaks (the other adapter's test skips); on an `anthropic` endpoint, also a brain tool loop of up to four requests that checks thinking replay, against the test Postgres |
| Live web backends | `RUN_LIVE_WEB_TESTS=1` | one real Tavily search and one real Jina Reader fetch through the web-tool adapters (`TAVILY_API_KEY` / `JINA_API_KEY`) |
| Live model gateway | `RUN_LIVE_MODELGATEWAY=deepseek,minimax,moonshot,gitee,zhipu,gemini` (the vendors consented to) | the official Go SDK through an in-process gateway to each named vendor's models (`DEEPSEEK_API_KEY`; `MINIMAX_API_KEY` and `MINIMAX_BASE_URL`; `KIMI_API_KEY`, a CN-site key; `GITEE_API_KEY`; `GLM_API_KEY`, a BigModel (CN) key; `GEMINI_API_KEY`; Zhipu's chat runs on its OpenAI endpoint alone, so the Anthropic endpoint's rows skip it): the model list, paged, holding every chat alias a key may use and no other; a text answer and a thinking tool call, whole and streamed, checked through a recording proxy that each model expected to think returns signed thinking — Moonshot's thinking comes back unsigned, and goes back to no vendor — and that the vendor is sent back exactly the signatures the gateway wrapped, and that the gateway's usage ledger holds what the SDK added up; a refusal relayed with the vendor's status; a fallback from a first choice that is down, whose continuation goes straight to its thinking's producer; with both named, a conversation that crosses from one to the other and back, and DeepSeek's refusal of a tool loop MiniMax opened, relayed; and, per vendor, `count_tokens` (Moonshot's 404 relayed), a `search_result` replay, the cache usage fields, the `tool_choice` values it honors beside those the gateway refuses for it (each asked of the vendor directly too, which must still ignore it), and for MiniMax its CN key on the international host; and, with openai-go on each vendor's OpenAI endpoint, Chat Completions for every model — a text answer whole and streamed, equal to the vendor's and counted in the ledger, a stream's usage chunk withheld from a caller that did not ask, a tool round trip — and each field the gateway refuses for the vendor, asked of the vendor directly too; the Go SDK again through the gateway's conversion to that endpoint, a text answer whole and streamed equal to the vendor's answer converted and counted in the ledger, and a tool round trip whose continuation sends the vendor its own reasoning back; openai-go through the gateway's Responses API, each model on its Anthropic endpoint and on its OpenAI endpoint alone, a text answer whole and streamed equal to the vendor's item for block and counted in the ledger, and a tool round trip with reasoning asked for, whose continuation, built from the Response's items, sends the vendor its own thinking back; the brain's own tool loop through the gateway, passthrough and converted, with a `system.message` between a call and its result, still sending the call's thinking back and answered — and, on DeepSeek, a route of the generic profile refused for dropping it; and on Gitee AI, embeddings through openai-go with `dimensions`, asked as float and as base64, `Qwen3-VL-Embedding-8B`'s one vector per input for a text with one image and with two, rerank scores mapped back by index, and each call's batch cap, the 400 past it relayed in Gitee's words; on Zhipu, embeddings asked as float and as base64, which it answers in floats; and on the Gemini API, its free `countTokens` for the `generateContent` request the gateway's conversion makes of a system prompt, tools with `$defs`, type unions and `additionalProperties`, a tool loop carrying a signature and the sentinel, an image, the sampling fields and each thinking setting — Gemini's parser checking each shape; the tier runs no Gemini generation; and the admin API's credential check, listing each vendor's models with its key and refused a made-up one, and its deployment test of each model and vectors deployment, one token asked for and written to the ledger as a test (results in [docs/HISTORY.md](./docs/HISTORY.md)) |
| Live MCP server | `RUN_LIVE_MCP_TESTS=1` | one handshake and one listing against a third-party MCP server (`MCP_LIVE_SERVER_URL`, optional `MCP_LIVE_SERVER_TOKEN`) through the guarded production client. Every other MCP test speaks to a fixture built from the same go-sdk the client is, so both ends agree even where that understanding is wrong; this is the only tier a real implementation can contradict |
| Live package install | `RUN_LIVE_PACKAGE_TESTS=1` | one real `apt-get install` of `jq` into a `debian:stable-slim` sandbox through the executor's package-install pass, then a `bash` tool call proving it answers — the only tier that reaches a public package mirror (`deb.debian.org`), which is why the same seam's default-tier row stubs `apt-get` instead |
| Live Cloud KMS | `RUN_LIVE_KMS_TESTS=1` | the shared credential-cipher contract suite against a real Cloud KMS key (`GCPKMS_KEY_NAME`), authenticating with Application Default Credentials — the tier that proves the envelope-encryption path against the service rather than a fake |
| Live Cloud Storage | `RUN_LIVE_GCS_TESTS=1` | the shared object-storage contract suite against a real GCS bucket (`GCS_BUCKET`) through the GCS-native backend, authenticating with Application Default Credentials — the only tier that exercises that client's production read transport, which the hermetic `fake-gcs-server` cannot serve |
| Live acceptance | `RUN_LIVE_ACCEPTANCE_TESTS=1` | the reference doc's [define-outcomes example](https://platform.claude.com/docs/en/managed-agents/define-outcomes) end-to-end against an externally running stack through the typed Go SDK — configured by `ACCEPTANCE_BASE_URL` / `ACCEPTANCE_API_KEY` / `ACCEPTANCE_MODEL` from the environment only, never `.env` (its deterministic scripted-model rehearsal runs in the default tier) |
| Live-system evals | `RUN_EVALS=1` (`make eval`) | whole sessions: API → brain → real model → sandbox → SSE, deterministically graded. [Registered tasks](./evals/tasks_test.go) (list offline with `make eval-list`) spanning the built-in toolset, permission allow/deny, single- and multi-turn, skill injection, file, repository and MCP-server mounting, outcome grading, coordinator delegation across two worker threads, and memory stores in both directions; results land in `evals/artifacts/`. CI also runs this tier daily on a schedule ([`evals.yml`](./.github/workflows/evals.yml)), reading the same four model variables plus `EVAL_GITHUB_REPO_URL` / `EVAL_GITHUB_REPO_TOKEN` from the `evals` deployment environment's secrets — and failing rather than skipping while they are unset |

Configure the dotenv-loading tiers once in a gitignored repo-root `.env`: the endpoint
itself — `MODEL_PROTOCOL` (`anthropic`|`openai`), `MODEL_BASE_URL`, `MODEL_API_KEY`,
`MODEL_ID` — and the per-tier names the table above spells out for the model, web, MCP,
KMS, Cloud Storage and eval tiers. For Anthropic endpoints, `MODEL_THINKING=adaptive`
enables adaptive thinking and `MODEL_EFFORT=high` sets the default effort when an
agent omits it. Both are optional. Scheduled and manual GitHub evals read these
two settings from variables in the `evals` environment. Locally, process variables
take precedence over `.env`. **Live acceptance** drives an external stack and reads
`RUN_LIVE_ACCEPTANCE_TESTS` and `ACCEPTANCE_*` only from the process environment.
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

The [architecture](./docs/ARCHITECTURE.md) describes the platform's execution model.

## License

[Apache-2.0](./LICENSE)
