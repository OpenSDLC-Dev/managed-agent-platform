# Project harness

Run from the Git worktree root with Python 3.11 or later.

| Command | Use |
| --- | --- |
| `python3 .harness doctor check` | Diagnose source and adapter drift. Add `--host claude`, `--host codex` or `--host antigravity` for one client. |
| `python3 .harness doctor sync` | Regenerate the registered native adapters after editing their sources here. |
| `python3 .harness verify triggers --for commit` | Inspect checks and required probes for the staged tree. |
| `python3 .harness verify run --for commit --change "…" --probes PATH` | Capture commands and probes in an isolated checkout. Fill the generated observations file with references to the captured evidence. |
| `python3 .harness verify stamp --for commit` | Sign the report. Put its final line at the end of the commit message. |
| `python3 .harness verify inspect --for done --session PARENT` | Check the parent’s completed run and log hashes before review. This does not run tests or grant a stamp. |
| `python3 .harness verify block --for done --session SESSION --user-confirmed --reason "Missing Kubernetes configuration"` | Record an explicit user decision to end verification and publish a blocked handoff. |
| `python3 .harness verify status --for done` | Validate delivery evidence. Run and stamp with `--for done` to produce it. |
| `python3 .harness review` | Show the required review tier. Fill the delivery run’s `reviews-template.json` and save it as `reviews.json` for the final stamp. |

Start Claude Code at the worktree root. A fresh trusted session emits the `harness-doctor: OK` receipt and its verification token. For clients that cannot infer the token, pass it with `verify --session`. During a merge, resolve index conflicts before verification. On Codex, let background commands that write files finish before ending the session.

A clean `git pull` that only fast-forwards the current branch to its configured remote-tracking tip needs no delivery run. Stop checks the original branch and upstream, the Git reflog, ancestry and the clean index and worktree. Local edits, local commits, other HEAD moves or insufficient evidence retain the usual checks. A successful sync starts a new baseline.

For development, the parent runs `verify run --for done` once with the required probes. Share its session token and run ID with the verifier. The verifier inspects that run, reads its logs and runs focused tests. Coordinate another full run only if evidence is missing or suspect or a failure needs reproduction. Wait for an in-progress run to finish.

Use separate verifier and reviewer conversations. Read the effective model and effort from the host. The verifier exercises the changed behavior. Each reviewer examines the committed diff and its base branch's checklist independently. Reproduce findings and settle them before merging.

## Ending verification

If Codex reports an unfinished shell, poll the listed process IDs with `write_stdin`. Bash can also be running without a reported ID. If approval was canceled or a terminal callback was lost, check the host's process list and exit records. Only after the user confirms no process remains, run `python3 .harness verify resolve-shell --confirm-no-process CODE` in the same Codex session and worktree with the code from Stop. Each code reconciles one call, including its file changes and any unused commit permission. A process with a known ID still requires a terminal event. The command does not approve a commit or change any verification result.

When an environment prerequisite needs a decision, offer the user **Fix the environment** or **End verification (结束验证)**. Only use `verify block` after the user chooses to end verification. Replace `SESSION` with the startup token and describe the missing prerequisite. Wait for any active run to finish. A completed failure keeps its original results and log links. If the prerequisite prevents a run on the current tree, the handoff explicitly records that no checks ran for that snapshot.

Stop also hands off automatically on the third consecutive attempt blocked by the same failed delivery run in the same session and worktree. A different run or intervening Stop decision resets the count. Missing, stale, damaged, running or unsigned successful evidence cannot trigger this path. Stop attempts do not count as repairs. Three distinct failed repair attempts for the same check still trigger the original handoff.

Both paths publish `.verify/NEEDS-HUMAN.md` and an archived copy. Report `BLOCKED` and end the session without further retries. The CLI exits nonzero and emits no `Verified-by` trailer. Commit and merge requirements remain unchanged. After resolving the dependency, start a new verification run.

The [manifest](manifest.json) and [hook declarations](hooks) are the native adapter sources. The [checks](verify/checks.json) declare path triggers and exclusions. Each session's reports and logs are under `.verify/`. Maintainers can select diagnostic mode with `VERIFY_GATE_MODE` before starting a client.
