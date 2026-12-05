# STATE.md — Active work

What is being worked on right now, and how far along it is — nothing else. **Size budget: ~30 lines.** Everything static lives elsewhere: conventions and the doc index in [AGENTS.md](./AGENTS.md), the as-built system in [docs/ARCHITECTURE.md](./docs/ARCHITECTURE.md), a change's narrative (written once) as a [changelog.d/](./changelog.d/) fragment assembled into [CHANGELOG.md](./CHANGELOG.md) at release time, the backlog in GitHub issues. The verifier checks this file's claims against reality on its docs-consistency rung.

## Active work

Agents workspace overview for the native Console. See the [private report contract](./docs/DIVERGENCES.md#private-agents-workspace-report).

## Tasks

The [Messages stream regression](./internal/provider/anthropic/stream_retry_test.go) replays the upstream error from #1119.

The Python harness provides the three clients with project hooks and the [review skill](./.harness/skills/review/SKILL.md). See the [plan 85 acceptance record](./docs/HISTORY.md#plan-85--project-verification).

The [workspace membership contract](./internal/api/workspacemembership_test.go) covers Console dream access before and after demotion to Limited Developer.

The [context-overflow regression](./acceptance/terminal_failure_test.go) covers #577.
#1115 tracks add/delete resource probes on an unarchived terminal session.

The [gateway contract tests](./internal/modelgateway/chat_messages_test.go) cover Chat Completions over Messages-only credentials (#905).

The [mixed-version harvest contract](./internal/store/harvest_upgrade_test.go) covers idle queue routing and lease recovery for #587.

Web fetch document results passed the [plan 80 contracts](./docs/HISTORY.md#plan-80--web-fetch-document-results-547).

The [session currency upgrade](./docs/plan/79_session-cost-budget.md#upgrade-from-usd) defines CNY settlement and preservation of historical amounts.

The [PostgreSQL contract](./internal/api/agentsoverview_test.go) covers authorization, window boundaries, error recovery, active clocks and chart ranks. Consumer acceptance runs in managed-agent-console.
