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

The existing commit gate reads a per-worktree verification stamp or the
`Verified-By` trailer in the proposed commit message. The verify skill documents
its operating modes and expiry. When a normalized Codex shell event omits
its working directory, use an absolute `git -C` to identify the target tree.
