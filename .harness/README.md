# Project harness

Run from the Git worktree root with Python 3.11 or later.

| Command | Use |
| --- | --- |
| `python3 .harness doctor check` | Diagnose source and adapter drift. Add `--host claude`, `--host codex` or `--host antigravity` for one client. |
| `python3 .harness doctor sync` | Regenerate the registered native adapters after editing their sources here. |
| `python3 .harness verify triggers --for commit` | Inspect checks and required probes for the staged tree. |
| `python3 .harness verify run --for commit --change "…" --probes PATH` | Capture commands and probes in an isolated checkout. Fill the generated observations file with references to the captured evidence. |
| `python3 .harness verify stamp --for commit` | Sign the report. Put its final line at the end of the commit message. |
| `python3 .harness verify status --for done` | Validate delivery evidence. Run and stamp with `--for done` to produce it. |
| `python3 .harness review` | Show the required review tier. Fill the delivery run’s `reviews-template.json` and save it as `reviews.json` for the final stamp. |

Start Claude Code at the worktree root. A fresh trusted session emits the `harness-doctor: OK` receipt and its verification token. For clients that cannot infer the token, pass it with `verify --session`. During a merge, resolve index conflicts before verification. On Codex, let background commands that write files finish before ending the session.

Use separate verifier and reviewer conversations. Read the effective model and effort from the host. The verifier exercises the changed behavior. Each reviewer examines the committed diff and its base branch's checklist independently. Reproduce findings and settle them before merging.

The [manifest](manifest.json) and [hook declarations](hooks) are the native adapter sources. The [checks](verify/checks.json) declare path triggers and exclusions. Each session's reports and logs are under `.verify/`. Maintainers can select diagnostic mode with `VERIFY_GATE_MODE` before starting a client.
