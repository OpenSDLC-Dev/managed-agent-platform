# Project harness

The checkout supplies a Python 3.11+ CLI for Claude Code, Codex and Antigravity.
Git and Python are sufficient for an offline doctor check. Platform tests use
the Go toolchain and the services specified in the verify skill.

| Command at the worktree root | Result |
| --- | --- |
| `python3 .harness doctor check` | Check the guide, policies and generated adapters. Add `--host claude`, `--host codex` or `--host antigravity` for one client. |
| `python3 .harness doctor rules <paths...>` | Read every applicable path rule, including rules for proposed files. |
| `python3 .harness doctor sync` | Render registered adapters from this directory. Conflicting settings or unregistered files require reconciliation. |
| `make harness-doctor-test` | Check the installed adapters and exercise their offline contracts. |

Edit the manifest, rule and agent bodies, complete skill directories and native
hook declarations here. Claude uses its generated skills, rules and agent files.
Codex and Antigravity share the generated skills in `.agents/skills/`.
Antigravity uses glob rules and Markdown agents. Codex uses TOML roles and the
doctor's rule lookup. Review the generated changes alongside their sources.

The registrations run the launcher through a Git alias so it starts at the
worktree root even when the tool runs in a subdirectory. On Windows the launcher
probes the installed interpreter before handing it the hook payload. Start Claude
Code from the root or supply the absolute project settings path. In a fresh,
trusted session confirm the independent `harness-doctor: OK` receipt. If Git
locates a different checkout, inspect inherited `GIT_DIR` and `GIT_WORK_TREE`.

The structured reader serves the guarded Claude triage role. For Codex and
Antigravity the caller supplies issue evidence. Codex limits triage and reviewer
tools to file evidence. The verifier can run verification commands. Validate
loader or permission changes against the actual clients in temporary profiles
using a loopback provider.

## Project capabilities

| Kind | Project entries | How the harness manages them |
| --- | --- | --- |
| Hooks | SessionStart, PreToolUse, PostToolUse, Stop | Native declarations in `hooks/` call the shared doctor and gate. Pre/post events attribute edits to the session. Stop checks its delivery. |
| Role hook | Claude issue-triage PreToolUse for Bash | The manifest enables the structured read-only command guard on this role. Doctor renders it into the Claude agent file. |
| Rules | wire, migrations, harness | The manifest maps each rule to paths. Doctor produces native rules and provides the same lookup to Codex. |
| Agents | issue-triage, reviewer, verifier | Doctor renders role bodies and tool permissions to Claude/Antigravity Markdown and Codex TOML. |
| Skills | verify, run-reviews | Doctor copies each registered directory and its attachments to the hosts' discovery paths. |

## Verification

Use `python3 .harness verify triggers|run|stamp|status --for commit|done`.
The [verify skill](skills/verify/SKILL.md) gives the evidence format and workflow.
Versioned checks and gate defaults live in `verify/`. Local reports, stamps,
per-session records and proof attachments live alongside the harness under
`.verify/` at the worktree root. Commit messages carry the signed report's final line.

The startup receipt identifies the host session and captures its baseline.
A client already running during an upgrade captures its baseline on its first
native tool call. The gate records which event supplied the baseline and checks
that first tool under the same policy. A fresh session supplies the installation receipt.
A verified commit requires its staged tree and exact trailer. Finishing a change
requires delivery evidence. A read-only question can end with existing dirty files.
During a merge, edit and stage conflicted files normally. Verification requires
all index conflicts to be resolved. In Codex, wait for a background shell command
that can change the worktree to finish before ending the session.
The default gate mode is `enforce`. Maintainers can set `VERIFY_GATE_MODE=observe`
or `off` before launching a client. The startup record holds that choice for the
session. Diagnostic decisions do not issue verification stamps.
