---
status: archived
---

# Session list cost and budget

The maintainer accepted the read contract for [#1102](https://github.com/OpenSDLC-Dev/managed-agent-platform/issues/1102). Model Gateway is the operator's source for provider/model prices. [#432](https://github.com/OpenSDLC-Dev/managed-agent-platform/issues/432) implements charge settlement, budget changes, enforcement and resumption. This contract also applies to custom models and installations with no Claude models.

## Price and accounting

| Consumption | Self-hosted rate and attribution |
| --- | --- |
| Model call | Resolve the alias to the deployment that actually serves the call. At admission capture its provider, deployment, model, explicit CNY currency, per-million input/output/cache-read/cache-write rates and effective timestamp. The existing common cache-write rate applies to both recorded TTL buckets. Charge uncached input, output, cache reads, 5-minute writes and 1-hour writes separately. Use the served fallback's rates on a reroute. |
| Server tools | Meter each billable web search once on the issuing thread. Web fetch has zero per-request charge. Tool results can consume model tokens on subsequent requests. Local tools have no separate invocation fee. |
| Runtime | Charge the session for the union of its running intervals in seconds. Two threads running at once use one session clock. Thread charges exclude runtime. |

The operator sets Chinese yuan prices for search and runtime through the Gateway admin API. Search and runtime need an explicit installation tariff, including an explicit zero for free service, before a settlement can price nonzero consumption in either category. No vendor model lookup, exchange-rate conversion or automatic Claude tariff is implied. A category with zero consumption contributes zero. [Claude pricing and coverage](https://platform.claude.com/docs/en/managed-agents/budgets)

The settlement engine must retain immutable quantity and rate observations under the workspace, session and issuing thread. Effective dates start with an operator edit and apply to subsequent admissions. Split metered time at a tariff boundary. De-duplicate settlement by stable call/tool/interval identity on replay. Store exact decimal yuan, preserving fractional fen until presentation. Existing provider-ledger `cost` can include different terms and coalesces missing component rates to zero. It stays on the Gateway usage report. Repricing today’s alias, summing that ledger, or summing rounded thread totals cannot recover a historical list price.

The session total includes its primary and child calls once, plus billable tools and shared runtime. Accumulate against each served model, including any supported advisor, and round each published session/thread total independently to the nearest fen. Use half-up for an exact nonnegative half fen as the self-hosted tie rule. A complete observed zero is `{"amount":"0","currency":"CNY"}`. Absent or null `usage.list_cost` means undetermined, including a missing observation, a missing used rate, a price in another currency, or a partially priced history. Known subtotals stay internal. For delegated inference the Gateway commits the serving endpoint’s counters before sending the terminal response. Missing input or output counters leave the receipt unpriced, including when a protocol adapter supplies zeroes for its caller. Preserve settled observations when rates change. Historical activity lacking its original rates stays unpriced. [Claude session and thread usage](https://platform.claude.com/docs/en/managed-agents/session-observability)

## Workspace read contract

The private workspace Sessions directory returns `usage.list_cost` and `budget` with each filtered, cursor-paginated row. The public session list and get, including the Console's authenticated workspace proxy, use the same projection. The existing thread list/get return each thread's own `usage.list_cost`. A never-transitioned primary can have `usage:null`. A thread has no cap of its own. Cross-workspace IDs have the normal not-found result. Reading a page incurs no per-row request. [API contract tests](../../internal/api/session_cost_test.go)

The session resource always carries `budget`. SQL NULL renders as JSON null (no cap). A new positive CNY cap renders as `{"type":"limit","max_list_cost":{"amount":"30","currency":"CNY"}}`. The stored cost and cap can be read independently. Migration 0075 leaves existing sessions unbudgeted. The settlement writes usage from durable price and quantity observations. A previous run without those observations keeps its unknown cost.

## Budget lifecycle

- Accept a cap at session creation in positive whole CNY fen encoded as a canonical decimal string. Check rates for every possible root, callable and advisor model, the session runtime, and web search if enabled on any of those agents. Explicit zero rates qualify. If an alias can fall back, every eligible destination must have complete model rates. Reject an unpriceable budgeted create with HTTP 400 before starting work. An unbudgeted session may run with unpriced usage.
- An existing cap may rise or fall to a positive amount strictly above exact consumed cost. Reject invalid writes atomically. Clearing it with `budget:null` is permanent for that session. A session that started without a cap cannot add one later. A deployment's configuration is a template for future sessions.
- Serialize admission and cap updates per session. Check its exact unrounded total before each new model request. Each active thread may already have one admitted call when the shared cap is crossed. Complete those calls and settle resulting tools. Preserve pending tool approvals and accept their results. An outstanding action can take precedence over the budget pause. Do not issue another model request until the limit permits it.
- Pause affected continuations with `budget_reached`. A thread that already ended can keep `end_turn`. Emit cumulative `session.usage` at a budget pause and immediately before session idle, including the cap when present. Reject new work while capped. Increasing or clearing the cap resumes eligible saved work asynchronously, exactly once through retries. A rejected message must be submitted again. If a rate needed for budgeted work becomes unknown, pause and require cap removal to resume. [Budget lifecycle](https://platform.claude.com/docs/en/managed-agents/budgets) · [Recorded tool settlement, pause and resume](https://github.com/OpenSDLC-Dev/managed-agent-platform/issues/432)

## Worked examples and acceptance

| Case | Expected result |
| --- | --- |
| Alias uses a custom provider with no declared output price and consumes output tokens | Expose an unknown total. Known input charges alone cannot establish the total. |
| A fully priced custom model, with only Model Gateway's current price configuration | A budgeted create returns 400 until the operator sets a runtime tariff. With free runtime explicitly configured, a search-enabled agent also needs a search tariff. A session without a cap can start in either case. |
| All used components explicitly priced at zero | A complete settlement reports `"0"`. An empty historical usage object continues to display a dash. |
| A 30-fen cap, two concurrent threads | At ¥0.296 the display can show ¥0.30 and a new call may still start. At ¥0.304 the display still shows ¥0.30 and admission pauses. With exact cost ¥0.304, updating to 30 fen fails and 31 fen permits continuation. |
| Primary model ¥0.094, child ¥0.039, shared runtime ¥0.007 | The session reports 14 fen, the primary 9 and child 4. Selecting the child keeps the 30-fen budget attached to the session. |
| Workspaces A and B use the same alias | A's directory sees its own 14-fen session and 30-fen cap. B's list omits that row and B's direct reads of the session or child return 404. |

Write-side acceptance covers price edits between calls, fallback routing, in-flight sibling requests, tools awaiting confirmation, cap removal and restart during automatic continuation. Check API snapshots against the pinned SDK and event history. [Session API](https://platform.claude.com/docs/en/api/beta/sessions/list)

## Operator configuration

Model Gateway reads the four per-million token rates and their currency from the serving deployment. Set installation tariffs with an organization Admin browser session using `PUT /admin/v1/session-tariff`. Supply both `runtime_cny_per_hour` and `search_cny_per_request` as nonnegative decimal strings or null. For example, `{"runtime_cny_per_hour":"0","search_cny_per_request":null}` prices runtime as free and leaves search unpriced. `GET /admin/v1/session-tariff` returns the effective tariff. Edits apply to future consumption and divide an open runtime interval at the effective instant. The brain publishes its Gateway routing names at startup so creation can validate the root and callable agents.

## Upgrade from USD

Migration 0077 preserves the denomination of existing caps, rate receipts, priced session or thread projections and open runtime intervals. Sessions with no monetary history start in CNY. Subsequent settlement uses the session's denomination. A foreign model quote leaves cumulative cost unavailable, and a budgeted request requires a matching price. Historical USD caps can be cleared. A deployment with an existing USD cap requires an explicit replacement in CNY or removal before it can start a new session. An unrelated template edit preserves its original currency. If a scheduled run has already paused the deployment, unpause it after replacing or clearing its cap.

Before upgrading, drain work, stop the previous control plane, brain, gateway and executor, then start the new binaries together. The migration renames monetary columns. Restoring an earlier version requires the pre-upgrade database backup. Enter CNY search and runtime tariffs after upgrading. Existing USD tariff revisions remain available to historical sessions.
