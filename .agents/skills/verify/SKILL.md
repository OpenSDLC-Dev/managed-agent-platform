---
name: verify
description: Prove the staged Git tree before each commit and the whole change before reporting completion. Run project checks and real probes, then seal their evidence.
---

# Verify a platform change

Run at the worktree root. Use the native session token printed by the doctor receipt with `--session` on every command when running inside a client. Keep the same token through a commit and delivery.

1. Stage the intended changes, including partial hunks when appropriate. Inspect the required commands, review items and real probes with `python3 .harness verify triggers --for commit`. The harness resolves the actual index and pins the Git object at `origin/main` for the trusted review rules. Delivery uses the working tree, including untracked files.
2. Save explicit probe definitions outside the tracked tree, for example in `.verify/probes.json`. Each probe runs inside a separate checkout of the exact snapshot. Supply an argument array, expected output and a one-line observation for each E2E ID. Example for a change to a project command:

   ```json
   {"project-entry":{"argv":["python3",".harness","doctor","rules","Makefile"],"expect":".harness/rules/harness.md","note":"The Makefile resolves to the harness rule."}}
   ```

   For a runtime change exercise `runtime-happy`, `runtime-edge-1` and `runtime-edge-2` through the actual SDK, API, CLI or Compose stack. Harness changes exercise each installed host in an isolated profile using a local model endpoint. Capture startup, tool decisions and termination. Save only redacted output. Snapshot existing processes, containers and relevant cluster resources before starting services. Give each fixture its own name and clean up its resources.
3. Run `python3 .harness verify run --for commit --change "Describe the change" --probes .verify/probes.json`. The fast build, cross-build, vet, format, uncached tests and triggered commands write their real output under `.verify/proof/`. Inspect counts, individual skips, and every log for a failed command. Use `--note "what was repaired"` for a subsequent repair round.
4. Open the run's printed directory and fill its generated `observations.json`. Each triggered review ID needs a specific observation and the basename of an actual captured log, using `{"note":"…","proof":"…"}`. List applicable boundaries and reasons under `not_checked`. Required failures, skips and missing evidence prevent signing. Three real failed repair rounds on the same check produce `NEEDS-HUMAN.md`.
5. Run `python3 .harness verify stamp --for commit`, then `python3 .harness verify status --for commit`. End the message with the **exact final line** from the resulting report, preferably in a separate `git commit -m "subject" -m "Verified-by: …"` command. A literal message file is supported. Use the absolute target in `git -C` when the native client omits its tool working directory.
6. For final delivery repeat the steps with `--for done` after the last commit or edit. This runs full `make verify`. Dispatch the independent verifier for the exact Git tree from the run. Save its redacted Markdown attachment in the run directory. Copy the verdict, tree, full session token, model and effort from the verifier's five-line report header into the generated `verifier` fields and record its filename. Run `stamp` and `status` for done. Include the verdict, triggered checks, boundaries and key evidence in the PR.

The report, stamp, machine output and session records live under the ignored `.verify/`. Regenerate the proof after a change to its subject, baseline or attachments. Host receipts and the diagnostic modes alone do not issue proof.

## Runtime probes

Pick the runtime path matching the changed surface (run at least one whenever runtime behavior changes):

### Path A — Deterministic whole-platform SDK rehearsal (API + brain + queue + executor + Docker sandbox)

Runs the full platform in-process over real Postgres and a real Docker sandbox driven through the official `anthropic-sdk-go` client (no model spend):

```bash
go test -count=1 -v -run TestRehearsalDefineOutcomes ./acceptance/...
```

### Path B — Multi-container Compose stack (real binaries + Postgres + MinIO + modelgateway)

Use when changing `cmd/`, `deploy/compose/`, auth/login, skills/files, or gateway wiring. Set a unique per-run `COMPOSE_PROJECT_NAME` (`verify-smoke-$$`) so both `./compose` (which injects `PLATFORM_BUILD_VERSION` via `tools/build-version.sh`) and `smoke_login.py`'s internal `docker compose` calls stay isolated from any other session's stack, and let Docker allocate separate loopback ports for each stack. Pass an unused path inside a temp directory to `--key-file` (`smoke_login.py` opens it with `O_CREAT|O_EXCL`):

```bash
(
  set -euo pipefail
  cd deploy/compose
  [ -f .env ] || cp .env.example .env
  export COMPOSE_PROJECT_NAME="verify-smoke-$$" CONTROLPLANE_PORT=0 MODELGATEWAY_PORT=0
  TMP_DIR="$(mktemp -d)"
  trap 'rm -rf "$TMP_DIR"; ./compose down -v' EXIT
  ./compose up -d --build postgres minio controlplane brain modelgateway
  controlplane="$(./compose port controlplane 8080)"
  gateway="$(./compose port modelgateway 8090)"
  export CONTROLPLANE_URL="http://localhost:${controlplane##*:}"
  python3 -I smoke_login.py --controlplane-port "${controlplane##*:}" --gateway-port "${gateway##*:}" --key-file "$TMP_DIR/api-key"
  KEY="$(cat "$TMP_DIR/api-key")"
  agents="$(curl -sf -H "x-api-key: $KEY" "$CONTROLPLANE_URL/v1/agents")"
  printf '%s' "$agents" | grep '"data"' > /dev/null
  envs="$(curl -sf -H "x-api-key: $KEY" "$CONTROLPLANE_URL/v1/environments")"
  printf '%s' "$envs" | grep '"data"' > /dev/null
)
```

### Path C — Wire compatibility check with real `ant` CLI

Use when changing public `/v1/*` wire shapes, headers, SSE streams, or worker endpoints. Run against a live stack (either inserted before Path B's subshell exits using its `$KEY`, or against an already-running local stack with `KEY` set to a valid API key). Build `ant` from the read-only local checkout (see `docs/REFERENCE_PROJECTS.md`):

```bash
(
  set -euo pipefail
  : "${KEY:?export KEY from a running stack (or run inside Path B before teardown)}"
  SCRATCH="$(mktemp -d)"
  trap 'rm -rf "$SCRATCH"' EXIT
  ROOT="$(git rev-parse --show-toplevel)"
  (cd "$ROOT/../../anthropic-cli" && go build -o "$SCRATCH/ant" ./cmd/ant)
  ANTHROPIC_API_KEY="$KEY" "$SCRATCH/ant" --base-url "${CONTROLPLANE_URL:-http://localhost:8080}" beta:agents list
  ANTHROPIC_API_KEY="$KEY" "$SCRATCH/ant" --base-url "${CONTROLPLANE_URL:-http://localhost:8080}" beta:environments list
)
```
