# ARCHITECTURE.md — the platform as built

The as-built architecture reference: how the platform actually works, component by
component. Related documents divide the labor: **[AGENTS.md](../AGENTS.md)** carries the
behavioral guardrails (the non-negotiable design principles and wire-compatibility rules,
in compressed form — this file is their descriptive depth);
**[docs/DIVERGENCES.md](./DIVERGENCES.md)** is the single registry of deliberate wire
divergences and unconfirmed inferences;
**[docs/plan/01_v1-managed-agent-platform.md](./plan/01_v1-managed-agent-platform.md)**
(archived) preserves the original design rationale; **[CHANGELOG.md](../CHANGELOG.md)**
records how each piece landed.

## System overview

An open-source, self-hostable platform for long-horizon agents, wire-compatible with
Anthropic's Claude Managed Agents: the real `ant` CLI and the Anthropic SDKs drive this
server unchanged. An agent is three independently-swappable pieces:

- **Session** — an append-only **event log** in Postgres. The single source of truth:
  all durable state lives here, and everything else can be rebuilt from it.
- **Brain / harness** — the loop that calls the model and routes tool calls.
  **Stateless and horizontally scalable**: a crashed brain loses nothing, because any
  fresh brain replays the log and continues.
- **Sandbox ("hands")** — a disposable per-session container that runs tools. Cattle,
  not pets: a dying container is one tool-call error, not a lost session.

```
  ant CLI / Anthropic SDK ──REST(API key)──▶ ┌── controlplane ───────────────────────────┐
  (wire-compatible)                            │  /v1/agents /environments /sessions       │
                                               │  /sessions/{id}/events  (POST + SSE)      │
                                               │  /environments/{id}/work/* (BYOC worker)  │
                                               │  resource CRUD + optimistic versions      │
                                               │  session state machine (idle/running/…)   │
                                               └──┬───────────────┬────────────────┬───────┘
                                 model_turn work  │               │ append-only    │ tool_exec, web_exec, mcp_exec,
                                                  ▼               ▼ event log      ▼ outputs_harvest (work queue)
                                          ┌──────────────┐  ┌──────────┐   ┌──────────────────────────┐
                                          │ brain pool   │  │ Postgres │   │ executor                 │
                                          │ (stateless:  │◀▶│ events   │◀─▶│  Docker / K8s sandbox    │
                                          │ replay log,  │  │ sessions │   │  providers; runs the     │
                                          │ call model,  │  │ agents…  │   │  built-in toolset in a   │
                                          │ emit events) │  └──────────┘   │  per-session container;  │
                                          └──────┬───────┘                 │  web_fetch/web_search    │
                                                 │                         │  and MCP in-process      │
                                                 │ model calls             │  (web_exec, mcp_exec,    │
                                                 │ (default route)         │  both env kinds)         │
                                                 │                         └──────────────────────────┘
                                                 │                             ┆ same pull protocol as the executor
                                                 │                             ┆
                                                 │          customer BYOC worker (ant beta:worker
                                                 │          or cmd/worker) polls the control plane's /work/poll
                                                 ▼
                                          ┌──────────────┐
                                          │ modelgateway │──▶ upstream model endpoints
                                          └──────────────┘
```

## Process topology

Five binaries under `cmd/`, each independently deployable and scalable; all state in
Postgres, all coordination through it:

| Binary | Role |
|---|---|
| `controlplane` | The wire-compatible REST surface: resource CRUD, the event log endpoints (POST/list/SSE), the work API for BYOC workers, auth (principal-owned management keys, native browser sessions and worker environment keys), and the session state machine. It also runs the five background sweeps no request drives — memory-version retention (#476), at startup and then hourly; expired-file retention (#655), at startup and then hourly, which removes a file's row once the published 30-day grace window past `expires_at` has elapsed — unless an open dream owns it, the manual delete route's own refusal — and enqueues its object in the same transaction rather than deleting it; the deployment scheduler (plan 37), at startup and then every 30 seconds; the object-delete drain (plan 50), at startup and then every minute or on the in-process wake a remover raises after its own commit, the one remover of what a transaction wrote down as owed — keys a commit recorded as it removed the rows that referred to them, which is now every path that deletes a row naming an object: session delete, the file sweep, the file, skill, skill-version and dream deletes, and the executor's harvest replacing a snapshot (#703). The queue counts references: a session's mounted file is a copy sharing its upload's object (#578), so migration 0046's trigger drops a key some `files` row still names, and the object is owed once the last row naming it goes. Every one of those but the harvest wakes it; the harvest runs in a binary that hosts no drain and so waits out the interval, which costs nothing on a path with no client behind it. The reference count refuses a `files/` key under REPEATABLE READ and SERIALIZABLE, so each remover names READ COMMITTED when it begins rather than inheriting the database's default, and SQL run by hand is held to the same ([the Helm chart's Database section](../deploy/helm/managed-agent-platform/README.md#database)). What a path still deletes for itself is the object whose row never committed — owed to nothing, and actively wrong to queue — and the session checkpoint the reaper removes a second time, whose key the session delete has already enqueued; and the dream runner (plan 41), at startup and then every `DREAM_TICK_INTERVAL` — all cancelled and drained before the pool closes. The scheduler's at-most-one-run-per-occurrence guarantee across replicas is the partial unique index on `(deployment_id, scheduled_at)` — the reference's own published idempotency key — not leader election, which this platform has nowhere; and its clock is Postgres's, one `SELECT now()` per tick, so a replica with a skewed clock cannot shift what fires. The runner needs no such index and keeps no lease renewal and no owner column: a tick takes one dream's row `FOR UPDATE SKIP LOCKED`, advances it by one step and commits, so one replica works a dream at a time and a replica that dies mid-tick costs the step it was in. The one claim that does span ticks is the start's — a constant against `updated_at` that keeps a claimed dream out of every replica's scan, and that a crashed claimant burns rather than renews. |
| `brain` | The harness pool. Claims `model_turn` work, replays the session's event log to rebuild context, calls the model provider, writes the resulting events, enqueues tool work, suspends. |
| `executor` | The built-in sandbox worker for platform-managed (`cloud`) environments. Claims `tool_exec` work, runs the tool inside the session's sandbox container, posts `agent.tool_result`. Also claims `web_exec` work — web_fetch/web_search, run in its own process with no sandbox, for **both** environment kinds — `outputs_harvest` and `idle_outputs_harvest` work, the deliverables snapshot of `/mnt/session/outputs/` a cloud session takes when an outcome-grading cycle begins and when a brain settlement folds the session idle, and `mcp_exec` work — both halves of the MCP path, likewise in its own process with no sandbox and for **both** environment kinds: the discovery that fills `mcp_catalogs`, enqueued when a turn suspends for a declared server with no row, and the tool call itself, enqueued when the brain routes an `mcp__{server}__{tool}` the model asked for. |
| `worker` | The distributable BYOC worker for `self_hosted` environments. Same pull protocol as the executor, run on customer compute, posting `user.tool_result` — the real `ant beta:worker` works against the same API. |
| `modelgateway` | The model gateway (plan 59): Anthropic Messages, OpenAI's Chat Completions, Responses (stateless) and Embeddings, and rerank for the platform's API keys, routed to the vendor deployments its catalogue configures, beside the `/admin/v1/` API that configures it. It runs one sweep no request drives — the usage ledger's retention, at startup and then hourly, under an advisory lock so replicas take turns. The brain's default route sends every model call to it, under the current claim token. Compose runs it; the Helm chart runs it unless `modelgateway.enabled=false`, two replicas behind a PodDisruptionBudget by default, and refuses to without a credential cipher. |

Processes never talk to each other directly, the brain's model calls to the model
gateway aside: those are the HTTP calls it would otherwise make to a vendor, and carry
none of a session's coordination. The brain and the executors communicate
through the control plane's event log and work queue, and where a poll would be too slow
to wait for, through a Postgres `NOTIFY` that says only *look now* — the work API's long
poll (#74) and the sandbox reaper's teardown wake (plan 48). Both are wakes over a
connection the listener dialled out on, never an inbound surface, which is what keeps
"customer-run worker with zero inbound network access" the same code path as the
platform's own executor, just deployed elsewhere — and both are droppable, because what
they point at is a committed row the listener re-reads for itself.

## Execution flow

**Fully asynchronous through the event log and the work queue.** One turn:

1. A client POSTs `user.message`; the session goes `running` and a `model_turn` work
   item is enqueued.
2. A brain claims it and checks the session initiator's current membership, including
   grading turns. A refusal settles the waking input through `session.error` before
   replay, MCP discovery or model spans. An admitted claim mints an internal
   `workspace:inference` token whose subject is the initiator and actor is the brain.
   The gateway accepts it while that claim and membership remain live. Routes with
   `delegated_inference: true` send that claim token, including child and grading
   calls. Direct routes keep their configured vendor key. The token never enters
   the registry's stable route identity, so renewal does not change thinking replay.
   The admitted brain replays the log into provider messages and streams the model's
   response — through the model gateway by default, where the agent's model names an
   alias and the gateway picks the vendor deployment — writing `agent.message` / `agent.thinking` events (with opt-in
   `event_start`/`event_delta` SSE previews) and `span.model_request_start/_end`.
   Replay, like the grader's and dreams' transcripts, follows consumption order
   (`events.ConsumptionOrder`): an input that landed while an earlier request was in
   flight renders after that request's reply and results, and one that landed after a
   grading cycle was scheduled — the cycle grades the log below its
   `span.outcome_evaluation_start` — after the verdict, where the next request read it, though
   the list keeps it at its receipt seq. The start's commit stamps `processed_at` on
   the inputs the request consumes and, on the primary, flips a pending outcome to
   `running`, the request being the first to read its `user.define_outcome`; the brain
   reads the history only after that commit, bounded by the start, so the request is
   exactly what the start consumed. Thinking is the one model output kept beside the
   log rather than in it: the settlement that commits a turn's text or tool calls also
   stores the response's leading signed `thinking` and `redacted_thinking` blocks in
   `thinking_blocks`, keyed by their content-free `agent.thinking` events, and replay
   sends each back only to the model id that produced it and only under the request
   prefix it was produced under. Any brain replays them. The guard is this platform's,
   stricter than the API's own binding: a changed prompt drops the blocks rather than
   sending one an Anthropic endpoint refuses (plan 60). DeepSeek refuses a tool loop
   that lost its thinking, so where the model gateway answers with
   `X-MAP-Thinking-Prefix: unchecked` — the producing vendor checks no prefix, or the
   gateway converted the answer — the brain stores those blocks under their route alone
   and sends them back under any prefix; a route straight to DeepSeek keeps the gap
   (#883; plan 61). A request that fails while blocks are there to
   replay drops them all, so a refused block cannot fail every turn after.
3. Tool calls commit as events with stable IDs. Custom calls and self-hosted
   sandbox calls wait on external results; ask-policy calls wait for authorization.
   A thread advertises these as idle/requires_action. The shared events-layer
   processor advances calls in generation order: a queued reply or confirmation
   cannot bypass an earlier call. Platform work uses tool_exec, web_exec or mcp_exec
   for the first ready lane; a driver can drain its contiguous ready prefix in order.
   A cloud command between two custom calls runs after the first reply and publishes
   its result before waiting on the second. Inline delegation is settled in its
   emitting transaction. Web and MCP execute on the platform in both environments.
4. For a platform-managed (`cloud`) environment the executor claims the item straight
   off the Postgres queue (`FOR UPDATE SKIP LOCKED`, lease + reclaim); for a
   `self_hosted` environment a BYOC worker claims the same kind of item over the wire
   work API (`poll`/`ack`/`heartbeat`/`stop`, lease expiry, dead-worker reclaim) — the
   same pull semantics at two deployment points; an item whose session attaches a
   memory store is handed out with a per-item sessions token in its `secret`, the
   credential the reference worker uses for that item's calls ("Security
   invariants"). On the platform side the executor first installs the environment's
   `config.packages` into the freshly provisioned sandbox — one sandbox command per
   non-empty manager, in the reference's alphabetical order, a manager that cannot
   install becoming a `session.error` the session then runs past (plan 40). Either
   half then materializes the agent's
   skills into that sandbox (`{workdir}/skills/<name>/`, versions
   resolved at use time, per-skill failure tolerated) along with the session's mounted
   resources (below), runs the tool, and posts the result event (`agent.tool_result`
   platform-managed, `user.tool_result` self-hosted). Either side also reconciles the
   session's memory stores with their directories at the run's end (below) — the
   platform executor against the store's rows (the sandbox read before the transaction
   that commits the results, the settlement inside it, the sandbox written after), the
   BYOC worker against the same routes over the wire; a faulted run leaves that to the
   next run — or, on the platform side, the reaper, while the BYOC worker flushes its
   writes on the way out instead (below).
5. The commit that appends the result also enqueues the next `model_turn` — only once
   every tool use in that thread's turn is processed. Receiving a later result alone
   does not release its blocker. A brain claims it (brains wake by polling the
   queue; the LISTEN/NOTIFY wakes serve the SSE fan-out, the work API's long poll and the
   sandbox reaper — never the brain), replays, and
   continues until the model stops calling tools, then writes `session.status_idle`
   with `stop_reason.end_turn`. Every session idle, whichever path writes it, follows
   a `session.usage` that `Log.AppendInTx` places before it. New sessions settle in Chinese yuan using the serving Gateway deployment’s CNY prices, the successful search tariff and the shared running interval. Exact spend controls admission before each new call. Pending tools can settle at the cap, and raising or clearing it queues saved continuations. [Session accounting and budget contract](./plan/79_session-cost-budget.md)

**Outcome grading** (plan 21). A session with an active outcome (`user.define_outcome`)
does not idle on `end_turn`: the settlement commits `span.outcome_evaluation_start`,
flips the outcome entry to `evaluating`, and schedules a grading cycle — on a cloud
environment by enqueueing an `outputs_harvest` item, whose executor-side settlement
snapshots `/mnt/session/outputs/` into the files registry (session-scoped rows,
listed under `GET /v1/files?scope_id=` and downloadable through
`GET /v1/files/{id}/content`) and chains the grading `model_turn`; on
self_hosted by requeueing the turn item directly (the platform cannot reach a BYOC
sandbox — grading is transcript-only there). The grading claim runs one grader call —
rubric + deliverables + transcript, no tools — and settles the verdict under the
session lock: satisfied/failed with budget left idle the session, any verdict on the
budget's last cycle (max_iterations_reached among them) runs one acknowledgment turn
first (#670), and needs_revision feeds the grader's findings back and runs another
agent cycle. A grading settlement that would idle the primary — a verdict with budget
left, or a failed grader call — chains instead on client input or a live child's message,
never on a child's ending notice (#801); an agent turn's own settlement still chains on
any row that landed past what it read, notices included.

**Deliverables at idle** (plan 38). Grading is not the only reason to harvest: five more
settlements enqueue an `idle_outputs_harvest` when they fold a *cloud* session to idle, with no
outcome required (#263) — `settleEndTurn`'s tool-less ending, `settle`'s
retries-exhausted fault, `commitTurn`'s confirmation gate, `commitDelegatedTurn`'s
park, cut chain or gated ending, and `cutExhaustedRun`'s delegation-bound refusal. (The
two that end an outcome cycle, `settleVerdict` with budget left and `settleGraderError`,
fold idle too and deliberately do not: that cycle's own harvest already published the
tree, and only a tool-less grader call ran since. A verdict on the last cycle folds
nothing itself; its acknowledgment turn's `end_turn` harvests like any other.)
A session-wide `user.interrupt` also queues an idle harvest when it leaves a
cloud session newly idle and interrupts no active outcome (#586). The API
cancels the old work before queuing the harvest in the same transaction.
An interrupted grading cycle still discards a harvest that had yet to publish.
A public cloud session archive that folds idle by ending the last rescheduling
child also queues a final harvest when it ends no active outcome (#586). The
archive replaces any old work with a marked harvest in the same transaction
that freezes the session. The executor attaches to the live sandbox, if any,
and settles the snapshot without grading. The archived reaper tier waits for
the marked item while it is live, and settlement wakes the reaper again.
Pending idle work waits for an executor that supports its queue kind. A leased idle
harvest and a pending archive marker use `outputs_harvest` in the `starting` state
so deployed tool executors and reapers observe their fences during upgrades.
Migration 0078 routes idle work from older producers too. Keep at least one
idle-capable executor when rolling back the other services. If all executors
roll back, restoring one upgraded executor drains pending idle harvests and
resumes grading cycles waiting on those snapshots.
The brain settlements share
one gate (`brain.enqueueIdleHarvest`) keyed on each site's own net session-level fold, so
a thread idling under a busy sibling schedules nothing. For open sessions, the work item's
`metadata` distinguishes a grading harvest from an idle one (`queue.Item.ChainGrading`)
because the session row cannot say. A grading harvest provisions a sandbox — the grader needs
a current snapshot — while an idle one only attaches to a live one and no-ops when none is
up, so a tool-less session that never ran a container is left untouched (never provisioned
just to walk an empty tree). That settlement reads the live outcome state first: a cycle
that turned `evaluating` while an idle-triggered item was queued is served by it, since the
two flavors share one live item per session — chaining the grader when it walked a live
sandbox, or requeuing itself as a grading harvest (which provisions on its next claim) when
it found none, so the grader never reads a snapshot the pass did not freshly collect.

An executor finishing a ready prefix also schedules a harvest when the final session
fold becomes idle. A queued idle harvest yields to runnable tools; tool execution
waits for an already active harvest to finish, with a queue-persisted retry delay
of one executor poll interval so replicas can serve other sessions during the wait.
Outstanding external calls protect
the sandbox from idle reaping.

**External waits / permissions.** An unresolved custom call, worker result or
approval contributes its event ID to requires_action. Approvals and results are
validated, routed, saved, selectively marked processed, and scheduled in one
transaction under the session row lock. Out-of-order inputs live in the existing
log; no client resend or separate outbox is needed. An allow releases execution;
a deny produces the usual error result when it reaches the processing position.
A self-hosted worker accepts both running and idle sessions and may execute later
already-authorized sandbox calls; its result is still processed in thread order.
Cloud drivers cannot cross an earlier unresolved call. A completed ready prefix
can therefore move a thread running → idle while another custom reply is pending.
Messages cannot bypass this wait: to a primary resting idle on these responses, a
`user.message` or `user.define_outcome` it could not read because it would still await
one once the send's own answers are in — an interrupt reaching it answers them all —
is refused with the reference's 400 (`events.CheckWhileAwaiting`); to a primary still
running, or behind a call that awaits nothing from outside, it is queued behind the call.
Session status remains the fold over threads,
and only the answered thread receives model work after all its calls settle.
Processing timestamps are independent of the model's replay watermark, so input
accepted during a model call still schedules its continuation. Legacy running
waits use the same result path. Roll out the running/idle-compatible worker first,
then coordinate controlplane, brain and executor; do not rewrite historical logs.

**Interrupting.** Not every stall has an owner to wait for: a `self_hosted` worker fleet
that never comes back, a custom tool the client never answers, a confirmation nobody
sends. `user.interrupt` is the one call that ends a turn from outside it — the control
plane answers whatever the turn left outstanding, settles the session `idle` on
`stop_reason.end_turn`, and cancels the session's work items so the claimant still running
it commits nothing. Sent together with a `user.message`, it is also how a client redirects
a working agent in one request.

**Session threads** ([plan 35](./plan/35_multiagent-threads.md)). Every session has a
primary `sthr_` thread, and a coordinator agent's roster spawns child threads — each with
its own agent, its own log and its own turn, all on the session's one sandbox, with at
most 25 threads live at once and the primary counted among them. The flow above then reads per thread: a turn is `(session, thread)`-keyed, the
`requires_action` suspension and the interrupt address one thread (an interrupt naming a
`session_thread_id` ends that thread alone and leaves the shared exec item; one without —
or one naming every live thread — cancels every thread's live work and re-idles the
session once), the exec drivers run only the runnable calls — every thread's sandbox
calls off the session's one `tool_exec`, the web and MCP lanes on their own items — and
wake each thread as its own calls are answered, outcome grading runs at
the session's quiescence, and the session's status is a fold over its threads' (running ≻
rescheduling ≻ idle; `requires_action ≻ retries_exhausted ≻ end_turn`, `event_ids` unioned) —
which an archived session's wire status overrides, reading `terminated` projected from
`archived_at` at render time rather than stored.
Delegation is the settlement's own work rather than any driver's: a coordinator's primary
thread is offered `create_agent` / `send_to_agent` / `list_agents` / `wait_for_agents` and
every child `submit_result` / `send_to_parent`, and the transaction that commits the turn
calling one also does what it asked and answers it there — inserting a thread row, writing
the `agent.thread_message_sent`/`_received` pair the agents talk through, enqueueing
whatever turn follows. The call and its answer stay on the calling thread's log, where
its replay reads them, but no events list or stream renders either, as none of the
reference's recorded lists does. The session's skills are the roster's union, the
coordinator's references first and each member's after, deduplicated by skill id. On a
`self_hosted` session the session-level list and stream additionally carry every child
thread's `agent.tool_use` but a delegation call, and the results answering it, which is
how the thread-unaware BYOC worker sees calls it must run on a thread it knows nothing
about. A single-agent session is the one-thread case of the same machinery and its wire
is unchanged. What is inferred versus documented is in [DIVERGENCES.md](./DIVERGENCES.md)
("Session status as a fold over threads", "Coordinator delegation", "The `self_hosted`
session view").

**Crash recovery is replay.** Sessions are never bound to a brain: any brain can pick up
any session's next turn from the log. A sandbox container dying surfaces as one
tool-call error; a worker dying strands its lease, which `poll` reclaims after expiry.

**Session resources** (plans 08 and 25). A session mounts things besides its agent's
skills: uploaded files, and `github_repository` entries cloned in-process by the executor
(go-git, so no `git` binary is in any image). Each is a `sesrsc_` row under
`/v1/sessions/{id}/resources` with the mount path it lands on; a private repository's
token is sealed through the same credential cipher the vaults use
(`session_resource_credentials`). Both halves work the same way at both ends — the
executor materializes them into the sandbox beside the skills, and the brain tells the
model where they are: for files, the reference's one sentence pointing at
`/mnt/session/uploads`, which lists none of them (only a legacy mount stored outside
that directory is named, by path); for repositories, a
"Mounted repositories" block naming each one. A resource that has gone missing costs its
own mount and a log line, never the turn.

A repository's skills (plan 65) take one more step, because they exist only once the
clone has landed. When the session mounts a repository and the agent's `read` tool is
on, the brain holds a cloud session's first turn, as it holds one for an MCP listing,
and enqueues a `tool_exec` with no tool to run. That run clones the repositories, scans
each checkout's `.claude/skills` once, and records what it found in
`sessions.repo_skills`, by repository, in the transaction that wakes the turn. The brain
then lists those skills after the attached ones, from Postgres on every turn. It holds a
session once: a turn woken with nothing recorded goes ahead without the list, which
joins the prompt once a run records it. A skill deeper in the checkout is announced
when the agent reads a file below it. The executor scans the directories between that
file and the checkout's root, and records what the thread was not yet told of in
`session_nested_skills`, keyed by the read's result event, in the transaction that
commits the result. Replay places the list after that result, in the thread that read
it.

**Memory stores** (plan 36) ride the same array as an id-less element that snapshots
the store's name and its `/mnt/memory/<slug>` mount. The sandbox lands the store's
memories there before the tools run — `0666` files beside a marker naming the store and
a baseline recording what the directory and the store agreed on — and the brain renders
the Memory-stores block after the repositories block: the reference's recorded layout,
its guidance rewritten for the run-boundary sync below. A `cloud` session's executor reads
and writes the store's rows directly; a `self_hosted` session's BYOC worker does the
same over the wire, through the five memory routes its per-item sessions token admits
(decision 15), the store landed from a `view=full` listing and reconciled with per-memory
`GET`s and the routes' own preconditions. The
directory is reconciled with the store when a tool run ends (a faulted `cloud` run leaves
it to the next run or the reaper; the BYOC worker flushes its writes on the way out
instead, below), in three phases the shared
rules in `internal/memsync` decide: the tree is hashed in the sandbox, the plan settles
— inside the transaction that commits a `cloud` run, over the wire against the routes for
a `self_hosted` one — (a push is a compare-and-set on the head's
digest and appends a `session_actor` version; the store wins a both-sides change; an
emptied directory against a baseline of several files is re-downloaded, never read as
deletions, and an empty one with no marker file is landed, marker and all), and the settlement is written back; a listing that fails, or holds more
changed files than a store can, skips the store rather than reading as deletions. A `read_only` or archived store, or a
directory whose marker was altered, is pulled from and never pushed to, with one exception
on `self_hosted` below. The file tools
refuse to write in a `read_only` store on either kind; an archived store is read-only at
the tools only on `cloud`, where the executor reads `archived_at` from the row — a
`self_hosted` worker's token cannot read the store, so it learns the archive from the
first create or update the store refuses, and a `bash` write there is withheld at the sync rather
than refused at the tool. The exception is a local deletion: an archived store admits a
delete (#685), and the worker settles deletions before its pushes, so a `self_hosted`
deletion reaches the archived store where the `cloud` executor keeps it local. On `cloud` the reaper syncs a sandbox before every tier's
action but the deleted tier's, and a run whose sandbox already held a mount syncs it
before its tools run as well, so a store's change reaches a session at its next run
rather than the one after. The BYOC worker has no reaper, so beyond the two run boundaries — a mount found already
present synced before the tools, and every run synced once at its clean end — it runs a
push-only flush on the way out of a faulted or stopped run (the reference worker's
`FlushWrites`, on a bounded context of its own): a stop force-stops the item with no
later run to reconcile it, so the flush is the only pass that saves what the agent wrote.
It fails the item (`ErrSessionMemoryNoToken`) rather than run a store session with no
token to mount from.

**A dream's pipeline session** (plan 41). A dream consolidates one memory store over 1–100
session transcripts, and it does that work in an ordinary session the control plane creates
for itself. The dream runner clones the input store, renders each input session's event log
to markdown — secrets shape-redacted and each transcript capped, the log streamed in pages
rather than loaded — and creates a session mounting the clone read-write beside those
transcripts and an `INDEX.md`, which ride in as `file` resources whose rows the dream owns.
An `update_existing` dream skips the clone and mounts the caller's own store instead, which
changes two things: a partial unique index holds that store against a second live in-place
dream, so a colliding create is a 409 naming the holder, and the session runs with `bash`
disabled — with only the file tools left, the jail around memory is code rather than prompt
(`write` and `edit` refuse a `/mnt/memory` path outside a mounted store), and the price is
that nothing can delete, so a retired memory becomes a tombstone the caller removes. The agent
and the `cloud` environment behind that session are internal rows the runner creates once
and nothing else can reach: absent from both lists, a 404 from every route addressing them
by id, refused by every resolver but the runner's. The dream's own model rides in as an
`agent_with_overrides`, and the runner drives the session by writing a `user.message` to its log and
waiting for it to idle, once per stage: orient, digest, merge, index and audit. The digest
stage fans out to one delegated thread per batch of transcripts and the coordinator waits on
them; every stage carries its own turn cap, every thread's counted, and every stage after the
first opens by checking the previous one's artefact — the runner cannot read the sandbox, so
recovering a scratch directory a dead container took is the prompt's job, not the tick's.
While the dream owns the session it is **read-only to the public API**: reads, the
list and the stream answer as they do for any session, and every mutation answers a 400
naming the dream, because that internal agent's toolset is `always_allow` — and a
`create_new` dream's has `bash` besides. When
the dream settles — completed, failed, timed out, or canceled through the same interrupt
`user.interrupt` runs, which folds a running or idle session to idle and leaves a
`rescheduling` or `terminated` one where it stands — the runner mirrors the final `usage`,
archives the session at whatever status it holds once its live children have ended, which
can itself move the status, deletes the transcript rows, and stamps
the dream closed. The objects are written down as owed by that same commit — the commit that
takes the transcript rows away — and the drain removes the bytes, unless a session mounted a
transcript: its copy still names the object, which outlives the close with it (#578).

**Sandboxes have a lifecycle** (plan 24). Provision is idempotent per session — it
returns, heals, or re-creates — and the **reaper in the executor is the single owner of
destruction**, on four tiers: a session `deleted`, `archived` or `terminated`, plus an
`idle` tier that reclaims a session idle past `EXECUTOR_SANDBOX_IDLE_TTL` with no work
owed. It needs no cross-replica coordination, because reaping is idempotent and each
executor lists only its own endpoint — one daemon's containers on Docker, one namespace's
pods on Kubernetes, where the chart's replicas share a namespace and so race for the same
pods at the cost of a redundant listing. `EXECUTOR_REAP_INTERVAL` is the worst case for
teardown rather than the usual one, and the loop passes once at startup before waiting it
out at all (#709): ending a session — deleting or archiving it —
publishes a wake the executor holds a `LISTEN` for, on a connection outside its pool, and
the sweep that wake triggers is the ordinary one (plan 48). The wake rides the ending
transaction, so it reaches nobody before the row it is owed to and nobody at all if the
ending rolls back, and it is allowed to be lost: what the sweep re-reads is that row — the
tombstone a delete wrote, `archived_at` for an archive — so losing a wake costs one
interval and never a sandbox. It is also not free: each wake sweeps everything every
listening executor owns, so its cost follows the rate at which sessions end. None of it is observable on the wire, which exposes no
sandbox. Before the idle tier destroys a sandbox, the checkpoint engine captures the
session's durable state as one gzipped tar in object storage: the workdir; `/workspace`,
where every repository created since #922 mounts, and which is the workdir itself by
default; the persistent shell's cwd/env; and the published deliverables. The next
provision restores it into a fresh sandbox, so an idle-reaped session resumes where it
left off. Both halves run under the session advisory lock. Without an object store
configured the idle tier is disarmed rather than lossy.

## Wire-compatibility model

The public REST API mirrors Anthropic's Claude Managed Agents resource model — paths,
JSON fields, ID prefixes,
pagination and error envelopes, and the `{domain}.{action}` event taxonomy (SSE deltas
use `content_delta`, not the Messages API's `content_block_delta`). The typed schema in
the pinned `anthropic-sdk-go` checkout is the ground truth; client behavior comes from
the `ant` CLI source (see [REFERENCE_PROJECTS.md](./REFERENCE_PROJECTS.md)). Where we
deliberately diverge — or infer behavior the references don't pin down —
[DIVERGENCES.md](./DIVERGENCES.md) is the single registry; the verifier resolves
wire-compat findings against it.

**ID prefixes**: `agent_` `env_` `sesn_` (accept a `session_` alias on input too — a lenient parse of ours, unobserved on the reference) `sevt_` `work_` `vlt_` `vcrd_` `sesrsc_` `depl_` `drun_` `file_` `skill_` `skver_` (accept the legacy `skillver_` spelling on input too) `outc_` `sthr_` `memstore_` `mem_` `memver_` `drm_` — `knownPrefixes` in `internal/domain/id.go` is the list, and a test fails this line if it drifts from it.

Interactive CLI OAuth (plan 72) uses a same-origin browser consent page and
a control-plane token endpoint. A PostgreSQL grant identifies the human
principal and consents to specific scopes. The control plane and model
gateway check the grant and current role on access. The token endpoint stores
credential hashes and serializes rotation on the grant. A replay or removal
of the principal revokes the grant.

Resource page tokens encode their workspace, list family and keyset position.
A different workspace or list rejects the token before querying the next page. Event
cursors also name the session or child thread being listed. Other nested
lists can reuse a position across parents, and their queries constrain results
to the requested parent. After upgrading to workspace-bound pagination, start
existing page walks again from the first page.
The public Admin key list takes resource IDs as its `after_id` and `before_id` cursors.

An application Caddy edge serves the published Console at the same origin
as private CP and gateway routes. The edge sends login, management, OAuth
authorization and private resource paths to CP. It sends the two Playground
paths and gateway administration to the gateway. The gateway checks current
browser authority for Playground, using the same budgets and usage ledger as
public inference. Console serves pages, assets and shallow health without
holding credentials. Raw `/v1` on the edge goes to CP. Public gateway inference
uses its separate listener. The edge rejects internal paths before
proxying and preserves SSE cancellation. Compose loopback ports and release-qualified
Helm resources do not adopt the separately deployed staging Console or IAP.

Private operator routes live under `/api/`, outside the SDK and CLI's `/v1` wire.
Existing key-management paths mirror the reference console's recorded paths;
[DIVERGENCES.md](./DIVERGENCES.md) registers their departures and our private extensions.

Private routes accept browser sessions only. API-key and Authorization headers are
refused, even beside a valid cookie; incidental proxy assertions supply no authority.
Workspace developers manage their own API keys. Workspace admins manage key records and environment keys in their workspace. They can issue a key for an active service account with resource access there. Organization admins manage membership, service accounts and deployment initiators. Historical
preset rows remain immutable. The resource proxy requires developer and preserves
each resource's role floor. [Security invariants](#security-invariants) describes
native login, cookie boundaries and public machine credentials.

Initiators are internal columns on sessions, deployments and dreams, separate from
audit `created_by`. Insert triggers preserve old writers; the claim resolves missing
session attribution without acquiring a session lock under its work-item lock.
Scheduled sessions inherit the deployment's initiator; manual runs use their caller.
An admin can select an active service account with workspace resource access through the cookie-only private API.
That changes future scheduled sessions only. A missing member causes a failed
scheduled run with `unknown_error` and an automatic pause. A dream checks its
initiator before creating its pipeline session. Withdrawal ends future model turns.

### Workspace selection and accounting

A browser session spans the organization. Its tab sends `x-workspace-id` or uses a private workspace path. Both selectors must agree. `GET /api/auth/workspaces` lists the signed-in principal's active workspaces. `GET /api/auth/session` returns the selected browser ID, name and effective role. Default uses the browser slug `default`. Other browser IDs and all public credential bindings use the registry's public ID.

CLI consent binds its grant to one active workspace. Owned keys, CLI grants, Playground and claim-bound inference record the originating workspace in the Gateway ledger and both UTC rollups. Workspace filtering precedes pagination and aggregation. Organization Admin and Billing can request an organization-wide daily rollup. Raw requests require workspace resource access. Organization limits apply across every workspace.

### Workspace administration

Organization administrators create and archive workspaces in Console Settings. A workspace administrator can rename the workspace and manage its user and service-account grants. Default keeps its permanent name and remains active. Workspace archival locks the registry row, retires its API keys and environment credentials, pauses deployments and reclaims outstanding leases in one transaction. Session termination events stop active clocks and make cloud sandboxes eligible for the executor reaper. In-flight calls can still record usage in their originating workspace. Organization reports include that history. Archived workspace IDs remain reserved.

### Default workspace upgrade

Use a maintenance window when crossing migrations 0071, 0072 or 0073. Migration 0073 changes the daily usage key. Drain in-flight Gateway requests and stop every previous Gateway replica before applying it so each completed call is recorded.
Drain requests and stop the old control planes, gateways, brains, executors and any other process
that opens this database or authorizes work. Preserve Postgres, object storage and
their volumes. Take a database backup, start the new control plane to migrate, then
start the matching workers and gateway before restoring traffic. An old binary
uses organization roles for resource access. A rollback to that version requires
the pre-upgrade database and coordinated restoration of the old services.

Migration 0072 makes resource workspace ownership immutable. Resource writers acquire a
shared lock on the registry entry and recheck the subject's grant inside the transaction.
Membership edits and archival serialize against that lock. Workers resolve ownership
from the session, deployment or dream that supplied their work. The SQL inventory
records the queries that derive authority from that parent.

The registry maps `default` to the existing CLI public ID. Migration preserves
owners, initiators, credentials and usage history. It reports unexpected scope
triples with the affected tables and counts and rolls back for reconciliation.
Organization Admin inherits Default Admin. Existing active Developers, including
service accounts, receive an explicit Developer grant. A legacy Playground
approval survives as Default User access. New members and service accounts receive
their explicit assignments through the organization administrator's existing
member and service-account create/update endpoints. Pass `default_workspace_role`
as `user`, `limited_developer`, `developer` or `admin`. If multiple IdP groups
map to organization roles, sign-in selects Admin, Developer, Billing, then User
in that order. On update, omit the workspace field to
preserve the grant or pass JSON null to withdraw it. Billing is inherited from
the organization and can be upgraded to Admin in Default. Resource operations
recheck the bound owner's grant. Existing work carries its initiator's continuation
generation, which survives role changes and expires on explicit withdrawal.

Model access is **config-driven**: a provider is constructed from `protocol`
(`anthropic` | `openai`) + `model` + `base_url` + `api_key` (+ optional headers), and a
`model_providers` routing table maps an agent's model string to a provider instance.
The Anthropic-protocol adapter is near-zero-conversion and works against any endpoint
speaking Anthropic Messages; the OpenAI-compatible adapter is the platform's lossy
conversion seam by default, confined to `internal/provider/openai` and the request
conversion it shares with the model gateway, `internal/modelgateway/convert`, and tested
hard. Its
`search_result` rendering lives in `internal/provider` rather than that package, so the
anthropic adapter can share it under the one route-level exception, a route's opt-in
`flatten_search_results` (#565), without becoming lossy by default. Providers are
built with `WithoutEnvironmentDefaults`, so ambient `ANTHROPIC_*` credentials can never
leak to a configured third-party endpoint.

## Package reference

A map, not a description — **the code is the reference.** Nearly every package
below carries more comment than this section ever spent on it, most by three to
ten times: `internal/api` 192 KB of comment against the 50 KB that was here,
`internal/executor` 169 KB against 43 KB, `internal/identity` 45 KB against 5 KB.
`internal/store` only clears it by counting the SQL comments under
`migrations/`, which is right — the schema *is* those files — but they are the
one substantial body of comment `go doc` will not print for you. Everything else
sits beside the code it describes, so it cannot drift from it; what stood here
was a second, staler copy that did.

Read a package with `go doc ./internal/X`. That prints the package doc and the
exported surface, which is the whole story for the seam packages — but not for
`api`, `brain` and `executor`, whose substance is unexported handlers, loops and
consumers; read those files directly. Each package doc states its own invariants
and names its neighbours.

Layout order is by layer, as the repo is.

### Domain and wire surface

| Package | What it owns |
|---|---|
| `domain/` | The Anthropic-native types every other package speaks — ids and their wire prefixes, the event taxonomy, session, agent, environment, outcome. Stdlib only: no adk-go, no genai, no provider SDK, because the wire schema is authoritative here. |
| `api/` | The control plane's HTTP surface and credential/route dispatch, with authentication before the shared `ServeMux`. See [Security invariants](#security-invariants) for native cookies and machine lanes. |
| `events/` | The append-only session event log — the single source of truth — plus per-session `seq` allocation, list queries, the Postgres LISTEN/NOTIFY broker behind SSE, the ephemeral preview frames, the `span.*` events emitted from the same instrumentation point as the OTel spans, and the thinking blocks a settlement keeps for replay beside the log (plan 60). |
| `unknownkey/` | Which key a refusal of unknown keys names — the least in byte order, so a body carrying several names the same one every time — for the three packages that refuse them, `api`, `toolset` and `events`, which cannot import one another for it. Stdlib only, and not `domain/`, which holds the Anthropic-native types alone. |

### Execution chain

| Package | What it owns |
|---|---|
| `brain/` | The stateless orchestration loop: claim a `model_turn`, replay the log into a provider request, stream the turn back as events, drive the session state machine at turn end. It runs no *agent* tool in-process — such a call is an emitted intent, and the turn resumes when the result event lands. The exception is the delegation six, which are the platform's own and are answered inside the settlement that emits them (plan 35 decision 6) — and a name the model was never offered at all, answered the same way with an `is_error` result so the model can self-correct (#567), and so is a call the output cap cut off, which runs nothing (#951). |
| `provider/` | Model backends behind Anthropic Messages semantics, constructed purely from configuration. `anthropic/` works against **any** endpoint speaking Anthropic Messages, unless a route opts into flattening `search_result` (`flatten_search_results`, #565); `openai/` is the platform's one lossy seam by default and confines every other conversion; `providertest/` is the contract suite both must pass. |
| `queue/` | The work queue over Postgres (`FOR UPDATE SKIP LOCKED`). Five kinds share `work_items`, and two ways take one: `Claim` is the in-process lane, `Poll` the wire lane that serves exactly a `tool_exec` item on a `self_hosted` environment. That split is what makes the executor and the BYOC worker one protocol at two deployment points. |
| `executor/` | The platform-managed half of that protocol: pull work, run the built-in toolset in the session's sandbox, append the results the brain resumes on. Also the web and MCP work, which run in its own process for **both** environment kinds, and the outputs harvest, which only a `cloud` session enqueues — on either trigger, grading or idle — because a `self_hosted` sandbox has no file lane to snapshot, so its grading stays transcript-only and its deliverables never reach the Files API (`brain/grader.go`). |
| `worker/` | The customer-hosted twin. It holds no database handle and reaches everything over the wire with its environment key — which is what makes "customer compute, zero inbound network access" the same code path as the executor's. |
| `toolset/` | What the model is offered and how one call runs: the built-in `agent_toolset_20260401` (bash, read, write, edit, glob, grep), the `web_fetch`/`web_search` definitions and the `IsWebTool` predicate that routes them, the six delegation tools a coordinator session's threads are offered by role with the `IsDelegationTool` twin, and the `mcp_toolset` arm — validation, and resolving an entry's `default_config`/`configs[]` against a server's listing. Nothing here knows what a call means for the session; that is the executor's. |
| `ripgrep/` | The static ripgrep the grep tool runs in the sandbox, written in the first time a sandbox greps: upstream's musl release archives for linux amd64 and arm64, pinned by URL and sha256 and embedded compressed. They are fetched (`make ripgrep`), never committed, and only a binary that can reach the toolset's `Runner` links them — the executor and the worker, darwin builds included. |
| `sandbox/` | The "hands" boundary: a disposable per-session container, `docker/` and `k8s/` behind one interface with one contract suite (`sandboxtest/`), plus `shell/`, the persistent per-session bash built on the stateless primitives. |
| `webtool/` | The `web_fetch` / `web_search` seam (`tavily/`, `jina/`). These run in the executor's process on both deployment modes — never in the sandbox, never on the worker, never through the egress gate. |
| `mcp/` | The MCP client: a thin wrapper over the official go-sdk, whose types never reach the domain layer. Connections are per-work-item, so a crashed executor loses nothing a fresh one cannot rebuild. |

### Egress, credentials and identity

| Package | What it owns |
|---|---|
| `egress/` | The substitution engine that rewrites vault placeholders into secrets, the host matcher both it and the gate use, and the one host list belonging to neither an operator nor a credential — the curated package registries `allow_package_managers` opens, which lives here because the gate and the control plane both have to be told it. Beside them, the MCP admission predicate (`MCPServerAdmitted`), which session create and the executor's dial both ask. It holds no I/O, and that is the invariant to keep. |
| `gate/` | The per-session forward proxy the sandbox reaches through `HTTP_PROXY`: the enforcement point where the networking policy admits a host and substitution rewrites placeholders on plain HTTP. HTTPS rides through as an opaque CONNECT tunnel. A shared `Limiter` bounds concurrent plain-HTTP requests, concurrent tunnels, and aggregate buffered body bytes, while Docker and Kubernetes apply independent container resource limits to the gate sidecar (plan 70 slice 2). Live `Gate.Update` replaces policy and credentials in place, enforces the current snapshot at outbound admission and dial, drops idle pooled sockets, and immediately closes active tunnels or cancels active requests whose host, address floor, or substituted credentials were withdrawn while leaving unaffected traffic running (plan 70 slice 3). |
| `gaterun/` | That gate's runtime — firewall, privilege drop, the config fetch-and-update loop. The OS-touching adapters live in `cmd/gate` behind seams declared here, so everything with logic stays testable off a container. |
| `gateconfig/` · `gatetoken/` | The internal gate-config endpoint's client and shared wire contract, and the per-session `gtk_` tokens that authenticate to it. Off the public wire, and registered as a divergence. `gatetoken`'s mint and hash are the one implementation every internal bearer uses, `worktoken`'s included. |
| `worktoken/` | The per-item sessions token (plan 36 decision 15): minted in the poll's claim transaction for an item whose session attaches a memory store, hash-only at rest, rendered as the item's `secret` in the envelope the reference worker decodes, and valid by join conditions on the live item — the id it names, the lease, the state, the session's archive — rather than a revocation column. The lane that admits it is `internal/api`'s. |
| `inferencetoken/` | The brain's internal per-claim bearer: minting shares the model-turn claim transaction; gateway authentication joins the live claim, session and current initiator membership. |
| `vaultresolve/` | Credential resolution at read time: a session's vault ids become the sandbox's placeholder bindings and the gate's decrypted secrets, under one selection rule so the two halves can never disagree, plus a third lane resolving an MCP endpoint's bearer by URL. Current rows every time, so rotation needs no session restart. It also performs the **one write** in this area — the OAuth refresh grant reseals the rotated token onto the credential row under a compare-and-set. |
| `secrets/` | The credential-cipher seam — `openbao/` in production, `gcpkms/` for GCP, `local/` (AES-256-GCM, one configured master key) for tests **and bao-less minimal deployments** — with the ciphertext persisted by the caller, never here. |
| `dialguard/` | The SSRF floor under the dials **no operator vouched for** — an agent's `mcp_servers` entry, a vault credential's MCP server or token endpoint, and inside the per-session gate every dial but one — a widening flag's (a declared MCP endpoint, a package registry `allow_package_managers` opened) and, since plan 45, an `unrestricted` session's, which reaches every host and has each resolved address judged underneath it. **Not a universal egress check**, and reading it as one misplaces three neighbours: a configured provider or web backend dials with its own ordinary client, the `github_repository` clone's host is pinned to the literal `github.com` by the create-time grammar rather than by an address check, and a host the gate admits from the operator's own `allowed_hosts` is dialled unfloored — listing it is the vouching. The package owns the dial itself (`dialguard.Dialer`): on these paths it resolves a name **once**, judges every address that came back before any connect, and dials those addresses — so nothing below a caller's decision can re-resolve the name into somewhere the floor never saw, and these five paths have one dialler between them rather than five copies of a hook. It does not change which answer a resolver gives, so a `search` list completing a relative name is still #601's open question rather than this package's. RFC 1918 is deliberately allowed — this platform runs in the operator's own network. |
| `identity/` | Verify IdP credentials and extract their mapped role. OIDC code-flow helpers add S256 PKCE and verified nonce checks without exposing HTTP routes. `RoleNone` means no mapping matched, not the resolved request's role; it also serves as a route minimum that admits no human. Machine credentials never come here. `identitytest/` is its fake OpenID Provider. |
| `principal/` | Resolve a verified person to their stored role, apply the optional IdP mapping, and refuse deactivated rows. The control plane applies this mapping at native sign-in. Private member/service-account aliases preserve stored principal IDs. |
| `login/` | Durable browser sessions, one-time browser-bound OIDC attempts, cookie/CSRF checks, local passwords and shared throttling (keyed on transport peer for direct requests, or the Caddy `app-edge` observed `X-Platform-Client-IP` when authenticated by `APP_EDGE_CLIENT_IP_TOKEN`). Control-plane private routes and gateway administration share the session reader. |
| `oauthrefresh/` | The RFC 6749 refresh grant, spelled once for the two places that perform it. |
| `apikey/` | The platform API key check — the stored hash, looked up active and unexpired by the database's clock — shared by the control plane and the model gateway, so a revoked key stops on both at once. |

### Model gateway (plan 59)

Served by `cmd/modelgateway`, which compose runs and the Helm chart runs unless `modelgateway.enabled=false`; the brain's default route sends every model call to it.

| Package | What it owns |
|---|---|
| `modelgateway/` | The inference surface: an owned key checked against its current owner role, a token bound to the current claim and checked against its initiator's membership, Anthropic Messages and OpenAI's Chat Completions, Embeddings and rerank (`chat.go`; `vectors.go` relays an embeddings or rerank answer as it arrives) each passed through to an upstream speaking the same protocol with `model` changed, its profile's edits applied (`edits.go`), and each signed thinking block sent back only to the deployment that produced it, which its returned signature names, up to the first unsigned block of an answer (`thinking.go`) — the answer relayed event by event, and every retry and fallback made before the caller's first byte. A Messages request reaching a credential the OpenAI protocol alone admits is converted instead (`converted.go`): `convert/` makes it Chat Completions, the conversion the brain's `provider/openai` shares, and the answer, whole or streamed, Messages again, its reasoning a thinking block that provenance returns to its deployment on that protocol alone. One reaching a credential the Gemini protocol alone admits goes to that deployment's `generateContent` instead (`gemini.go`, plan 62): `convert/` makes the request, the whole answer and the stream, the signature of the answer's first function call riding a leading thinking block that provenance returns to that deployment alone — in a stream, only when no text came before the call. A Responses request (`responses.go`) is converted to Messages by `convert/` and served as one, by passthrough or that conversion alike, the answer converted back, its thinking a reasoning item whose `encrypted_content` is the wrapped signature; nothing is stored, so a stored response's routes and the fields naming stored state are refused. `catalog/` orders the attempts — priority groups, then weighted deployments and credentials, hashed on a session id when one is sent — over the immutable configuration snapshot a replica reloads on each notification, on a tick, and on each resubscription; `upstream/` is the redirect-refusing client and the event reader; `profile/`, the compiled-in vendor profiles — hosts, the key's header, whether a connection is reused, and the edits each vendor's documentation, or the live tier, calls for; `store/`, the queries over the `modelgateway` schema, holding the invariants that span rows and announcing routing configuration on `modelgateway_config`; organization limits are read directly in their admission transaction; `admin/`, the `/admin/v1/` API, reached only by native browser sessions, whose credential check sends a vendor the headers and key an attempt sends, and whose deployment test is an attempt (`probes.go`). Each admitted request goes to the ledger once it is over, its caller gone or not (but not one a stopping replica's shutdown grace cuts off), with the tokens its upstream reported costed at the deployment's prices and rolled up per UTC day in the same statement (`usage.go`); organization RPM/input TPM/output TPM use shared PostgreSQL minute windows. |

### Storage and shared infrastructure

| Package | What it owns |
|---|---|
| `store/` | The Postgres schema. Every table lives in `migrations/`, embedded in the binaries so a deployment needs no migration step. Three properties of `Migrate` are contract rather than detail — one all-or-nothing transaction (retried whole on a lock timeout or deadlock), an advisory lock, and the filename as the immutable version record — and workspace-scoped resource rows have registry-backed ownership. |
| `blob/` | The object-storage seam: `s3/` for anything speaking S3, `gcs/` native on Application Default Credentials, one contract suite for both. |
| `skills/` | Skill-upload validation and canonical-zip normalization, funnelled through one place so the rules cannot drift between entry points. |
| `cron/` | The occurrence engine behind a deployment's schedule: the reference's 5-field POSIX dialect, matched literally against a wall clock in an IANA zone. `Due`, `Next` and `Upcoming` share one walk, so the list a client reads in `upcoming_runs_at` and the instant the scheduler fires cannot disagree. It imports `time/tzdata` itself rather than leaving that to a `main`, because the server image ships no zoneinfo and the failure would appear only there. |
| `memsync/` | What every writer of a memory store agrees on, so the halves of plan 36 cannot drift — `internal/api` since slice 2, the executor since slice 4, the BYOC worker from slice 6: the path and content rules every memory write obeys and the mount-path slug; the marker, baseline and tree-hash conventions, the two shell commands the sync runs, and the pure `Plan(local, baseline, remote)` decision table. |
| `transcript/` | Two renderers of a session's event log as text a model reads, in one package because the brain and the control plane each need one: the outcome grader's role-labelled plain text, and the dream's markdown — paged rather than loaded, secret-redacted before any truncation, capped per item and per transcript. It reaches for the domain and the log and nothing else. |
| `telemetry/` | OTel tracing and metrics init, and W3C trace-context propagation. The `span.*` domain events come from the spans started here, so the two views never drift. |
| `mimetab/` | The pinned extension → MIME table both writers of the files registry consult, so the serving host never decides a wire-visible value. |
| `sandbox/backend/` · `blob/backend/` · `secrets/backend/` | Where a deployment's backend is *chosen*, one selector per seam, so every binary constructs it from the same config point. Each is a sibling rather than part of its seam because the seam package holds the interface **and** the sentinel errors backends wrap, so it must not import them. |
| `version/` | The build stamp shared by the binaries. The control plane reports it in authenticated browser session metadata. |

### Test support, and `cmd/`

Test-support packages are excluded from the coverage denominator and production
code must never import them: `pgtest/`, `dockertest/`, `modeltest/`, and the
per-seam pairs — `sandbox/sandboxtest/`, `blob/blobtest/`, `blob/gcs/gcstest/`,
`provider/providertest/`, `secrets/secretstest/`, `secrets/gcpkms/gcpkmstest/`,
`webtool/webtooltest/`, `identity/identitytest/`, `mcp/mcptest/` — plus
`sandbox/hookedtest/`, which provisions sandboxes from an image whose startup
file prints, on both backends, for the suites that hold a platform script to
its frame (#860). Two rules run
through them, each over its own half of the list. The ones that start a
container — `pgtest`, `dockertest`, `sandboxtest`, `hookedtest`, `blobtest`,
`gcstest`, `secretstest` — treat a missing Docker daemon (and `hookedtest` a
missing Kubernetes cluster) as a hard failure rather than a
skip, because a skipped contract test hollows out the coverage gate silently.
They drive it through the `docker` CLI rather than its HTTP API, so the binary is
a requirement of theirs too, and of the suites that use them — but not of a suite
that reaches the daemon through the Go client, which is why `sandbox/shell`
passes with no `docker` on PATH (and `toolset` does not: its grep suite builds
and starts containers the provider has no knob for);
the rest serve an in-process fake (an httptest server, a fake gRPC endpoint, a
fake OpenID provider) and need no daemon. And the ones gating a paid tier take
consent from an environment variable, never from the presence of a configured
`.env`; once given, missing configuration fails rather than skips.

The five server binaries under `cmd/` — `controlplane`, `brain`, `executor`,
`worker`, `modelgateway` — are thin glue: they map the environment to a config and call into the
packages above. `cmd/gate` is not a server but the per-session egress sidecar,
and holds the two OS-touching adapters `gaterun/` declares.
The gate image also ships the static `cmd/uidguard` launcher. Docker and
Kubernetes expose it read-only in gated sandboxes. It checks the kernel's
effective UID before entering the image's startup command or a tool exec.

## Security invariants

- **Credentials never enter the sandbox.** Tool credentials (vaults) reach the wire only
  at egress time: the sandbox sees opaque `vltph_` placeholders, and the per-session gate
  substitutes the real value on admitted plain-HTTP egress alone (both backends when the
  executor opts in; in-sandbox HTTPS keeps its placeholders until #166). An
  `environment_variable` credential's sealed secret is bound to its approved `networking`
  destinations: updates that expand destinations without supplying a new `secret_value`
  are refused, and `vaultresolve.Credentials` checks the sealed destination digest against
  the stored `auth.networking` column before handing a secret to the gate (plan 70 slice 1). Model
  keys live sealed in the model gateway's catalogue, or in the brain's provider config
  where it routes past the gateway; the sandbox sees none of them. Provider adapters redact the credentials they were configured with
  — the api key, a `base_url` userinfo password, an auth header — out of the errors that
  quote an endpoint (`internal/provider/redact.go`), so an endpoint echoing the request's
  auth header back cannot land the key in a `session.error` event, which is append-only
  and re-served to clients. Matching is verbatim against the configured value in each
  form it is known to reach an error in — decoded, percent-encoded, base64 in a derived
  `Authorization: Basic`, and as written — and by design does not chase a credential an
  endpoint re-encodes into some form of its own. A model's *successful* output is a
  trusted boundary and is never redacted: it is the content the session exists to record.
  `provider.Config` has no redacting `String`, so it must not be formatted whole.
- **A session is not a context window.** The harness may replay, slice, or rewind the
  event log before feeding the model; context strategy is never baked into an
  irreversible compaction.
- **A thread is a concurrency boundary, not a security boundary.** A session's threads
  share the session, and that is the whole of what they share: the one sandbox its
  sandbox-executed tools run in, the vault bindings fixed when it was created (an update
  cannot add one), and the environment whose egress policy applies. The lanes that never
  enter a sandbox are the session's too — web and MCP work runs in the executor process,
  a delegation call is answered in the settlement itself — so a child inherits the blast
  radius of the session that spawned it, and delegation confers no authority that session
  did not already hold. What a member *may* do is set by the roster snapshot taken at
  session create, which pins each member's tools, MCP servers and the `permission_policy`
  declared inside them; the one exception is the coordinator's own `self` copy, which a
  session update patching `agent.tools` or `agent.mcp_servers` rewrites. `create_agent` is
  honored for a roster name and a task and nothing else, so a coordinator chooses *which*
  member runs and *what* it is asked to do, never what it is allowed to do: the unit of
  trust is the session, and a roster should hold only agents you would have run in it
  directly.
- **Auth is scoped.** Public management calls take owned keys through `x-api-key`
  or Bearer and check the owner's effective role in the key's bound workspace. Unowned keys are refused.
  Keys are hashed at rest. Rotation issues a replacement and archives the old key.
  Workers carry an environment key scoped to exactly one
  environment's work queue — a worker can neither read nor write another environment's
  sessions. A `cloud` environment's key, which the console issues as the reference
  does, has no worker to serve and reaches nothing of its own environment either: the
  work API refuses it its work, and its sessions and their mounted files answer it one
  404; only the workspace-global skill reads serve it, as the reference's do (#820).
  Inbound session event types are partitioned by credential: a `user.tool_result`
  (the result of a built-in toolset call) is admitted only under a worker's
  credential on `self_hosted` environments, refusing a management key or human
  403 on any session (#662). Every other inbound event type (`user.message`,
  `user.interrupt`, `user.tool_confirmation`, `user.custom_tool_result`,
  `user.define_outcome`, and `system.message`) requires a management credential
  and refuses an environment key or per-item sessions token with 403, so a worker
  credential cannot approve `always_ask` tools (including platform-executed MCP
  calls) or drive session turns. Environment keys are hashed at rest too, issued one per host so a
  compromised host is revoked alone, and expire a year after issue; expired and
  unknown are one indistinguishable 401, and a revoked key this platform minted gets
  the reference's own 401 on every public route (a management key beside it is
  served wherever the route takes one; public IdP/assertion credentials cannot
  replace that refusal); a revoked pre-0021 key stays one of the
  indistinguishable dead, for the reason docs/DIVERGENCES.md's *Environment key
  revocation and expiry* gives (#840). Issuing and revoking them is
  a **management** operation on the off-wire console API, so an environment key
  can never mint or retire another. That private surface requires an admin cookie. A work item whose session attaches a memory store is handed out
  with a per-item **sessions token** besides (`wtk_`, plan 36 decision 15): minted in
  the claim's own transaction, hashed at rest, rendered once in the poll response's
  `secret`, it is the credential the reference worker uses for that item instead of
  the environment key, and it reaches only the item's own heartbeat and stop, its own
  session's read and events, the skill reads, and the memories of the stores the
  session attaches (list, create, get, update, delete — the five calls the worker's
  sync makes; the store's own read, its versions and its lifecycle are not among
  them) — a sibling session or an unattached store is the same 404 another
  environment's session gets, everything else a 401 — narrower than the key that
  polled it everywhere but the memories, which are what it exists for, and a skill's
  own read, which the key lost to the reference's recorded refusal (#840). It dies with
  the item, by join condition, for every request after — a stream already open runs
  to its end, as one opened with any credential here does: a re-hand-out, a lapsed
  lease or an archive ends it. A stop leaves it whole for a minute from the request
  (`queue.WindDown`: the reference worker learns of the stop at its next heartbeat,
  then flushes its memory writes for up to 30 s on a context of its own). Past that
  minute a `stopped` item's token is dead, and a `stopping` item's reaches only the
  item's heartbeat and stop: such an item settles at a force stop, or at a poll of its
  environment once its lease and the minute have passed, and never if nothing polls,
  so stranded, its token can still finish the stop and nothing else. The queue
  settles a wind-down whose worker went silent only once that same minute is over,
  so that re-arm never runs beside the silent worker's token; a force stop or a
  session-wide interrupt (`queue.CancelSession`) settles at once, so for the rest of
  the minute an old item's token can work beside the session's next item.
  On the memory routes the environment key itself is refused, a token's write is the
  session's version (`session_actor`), and `read_only` is enforced at the hands on
  both deployment points — the executor's pull-only sync, the reference worker's
  read-only roots — rather than by the token: it reaches an attached store whatever
  the attachment's access.
- **The control plane resolves IdP identity at native sign-in.** `internal/identity`
  verifies the signature, issuer, audience and expiry. Invalid credentials receive
  401. A failed principal lookup or write remains a database error.
  `internal/principal` applies the optional role mapping at sign-in. The first
  sign-in without a match gets `user`. A match sets the mapped role. A formerly
  mapped person with no current match returns to `user`. A never-mapped person
  keeps their stored role. An older valid proxy assertion can reapply an older
  role at sign-in. Deactivated principals cannot sign in, and the database
  prohibits principal deletion and truncation. The public API and gateway
  read current authority without applying the sign-in mapping.
- **Native browser login stays private.** A canonical browser-serialized
  `CONSOLE_PUBLIC_ORIGIN` enables password, OIDC code-flow or signed-proxy login. Password
  mode also requires declared development. `internal/login` owns shared opaque
  sessions, password hashing, throttling and CSRF; `internal/identity` owns code
  exchange and nonce verification. Its discovery, JWKS and token requests inject
  current W3C trace context; shared key refresh detaches cancellation, not values.
  Cookies read live principal authority without
  applying a mapping. Private routes require actual cookie identity. The workspace Agents report reads persisted session transitions and running clocks in a single PostgreSQL snapshot, scoped to the authenticated organization and workspace.
  API-key and Authorization headers cannot select another private credential lane. Member and service-account mutations take the principal table
  lock before rechecking the caller's session and current admin authority.
  Key issuance and updates use a separate developer-or-admin fence in the same
  principal-first order. They finish reading the body before taking locks.
  Cookie callers recheck the session. Owner assignment and row permission are checked
  in that transaction. Principal and session locks last until commit.
  Worker-key issuance and gateway rate-limit writes retain their human admin fence.
  Manual demotion/removal protects the last active human admin; mapping is exempt.
  The cookie-only resource proxy re-enters management dispatch with the same
  role floors, audit actor and trace context. It cannot enter machine or inference
  routes. Streams recheck every 5 seconds with a 5-second lookup deadline;
  authority loss or store failure cancels them within 15 seconds.
  Gateway administration accepts current-session developer reads and admin writes.
  Inference never gains cookie authority.
  Public `/v1`, worker and gate paths never accept raw cookies. Public key
  authority is checked per request; withdrawal does not end already-open public
  streams. That lifetime is separate from the cookie proxy's bounded recheck.
- **Owned digests stay outside legacy database authentication.** Slice 3's preparatory
  migration separates owned digests from the legacy authentication column.
  One uniqueness rule spans both columns; credential identity cannot change.
  Existing keys remain unowned, regardless of their issuer audit ID. New human
  issuance binds the caller, or an active service account an admin cookie names.
  Unowned credentials cannot authenticate or issue keys. Migration 0061
  refuses old human-unowned INSERTs, including prepared statements and dangling
  human issuer IDs; historical rows and metadata updates remain valid.
  Principal deactivation archives owned keys transactionally; restoration revives none.
  The control plane's public lookup joins the key to its current active owner in
  the default organization. It enforces route roles for both humans and service
  accounts. Login configuration is required at startup. Owned keys are refused on private
  paths and gateway administration. Gateway inference admits active owners at
  developer or admin without a model grant. Audit and Memory attribution still name the
  selected key, not its owner or issuer. Human key mutations hold current authority
  through commit in the principal-first fence. Mixed receivers can refuse issuance
  or owned-key use until old receivers are drained. This is safe refusal, not
  uninterrupted availability; [the rollout contract](./self-hosted-security.md#owned-key-rollout-and-rollback)
  keeps the native cookie route ahead of public human-lane removal.
- **Gateway inference shares organization budgets by public model alias.**
  PostgreSQL serializes admission across replicas. One transaction checks and
  increments the public alias's organization request budget. No per-key policy remains.
  Admission rechecks the minute after row-lock waits and retries a crossed window.
  Input and output token limits use completed usage; in-flight requests can overshoot.
  Input includes cache writes, but excludes cache reads. The wildcard shares one budget.
  Rate-limit management takes human cookies only, with developer reads and fenced admin writes.
  Incidental proxy assertions cannot sign in or supply authority on those routes.
  Request usage retains the key ID and records its authenticated principal.
  One database completion timestamp binds the ledger and both token windows.
  Ledger and token counters use independent transactions under one deadline
  and share the database connection pool.
  The canonical daily rollup combines a principal's keys. Migration 0062 preserves
  historical key attribution and lets old ledger writers feed that rollup too.
  The old per-key rollup remains for mixed-version writers and credential-filtered reads.
- **Sessions are not bound to an end-user.** Organization and project use the reserved Default keys. The workspace registry resolves resource scope. End-user ownership is an application-layer
  concern hooked on session `metadata` and the audit-only `created_by`.
- **A scheduled fire creates unattributed, and the NULL is the audit answer.**
  `created_by` records who caused a row to exist: a manual `POST /run` is an
  authenticated request and attributes its session to the caller, while the scheduler's
  ticker carries no principal, so a scheduled session's `created_by` is NULL by design —
  a schedule is nobody, and inventing an attribution would falsify the column. The
  trail survives one hop away: the deployment's own `created_by` names who scheduled
  it, and the fired session links back to it through `deployment_id`.
- **A schedule does not bypass the permission policy.** A scheduled session whose
  agent's tools default `always_ask` (the MCP toolset does) has nobody awake to
  approve: when the model requests such a tool, the session goes idle on a pending
  confirmation and stays unreapable while that ask is pending — sessions accruing
  night after night until a human answers, interrupts or archives them. Deployment
  create deliberately does not refuse the combination, since a human who approves
  during the working day is a legitimate setup; the accrual is the operator's to
  watch, not the platform's to prevent.
- **The container is the boundary.** Tools run inside the per-session sandbox with no
  host filesystem access; the toolset does no lexical path confinement that a `bash`
  call could walk around, because the container itself is the wall. That wall is
  hardened when it is built, not left to the operator: every sandbox is created with
  cgroup limits and capability drops (`sandbox.Hardening`, defaults on), which is also
  the only containment for a process that escaped the exec deadline's process-group
  kill by calling `setsid`.
- **The platform runs nothing in a sandbox as anyone but the sandbox's own user.** No
  privileged exec, on either backend — the operator's `SANDBOX_RUN_AS_USER` (or the
  image's own user) is who every command runs as, cleanup included. One place had to be
  designed around it: docker's daemon lands a write's temporary as root, so a refused
  write leaves one where the sandbox uid cannot unlink, and the obvious `exec -u 0`
  cleanup was measured to be unboundable — `docker exec -u 0` starts with `AT_SECURE=0`
  and runs the image's own binary and libraries, so an image's `BASH_ENV`, `LD_PRELOAD`
  or `LD_DEBUG_OUTPUT`, or an `/etc/ld.so.preload` no environment setting closes, all
  reach it. The daemon empties what it landed instead, executing nothing (#310) — and
  the same for a **batch**, whose two sheds now name on stdout what their own `rm` could
  not take so the daemon can empty what is left in one archive — one per directory
  under a read-only root, cut as that root's deliveries are (#316, #859) — best
  effort, and with the exec-error branch's carve-out, exactly as the single write's. What
  pins the invariant is structural — docker's `execConfig` carries no `User` field to
  set, so no exec can name one — with a real-image row
  (`TestTheRootShedRunsNoAgentCodeOnANonRootImage`) covering the shell-hook channel
  behind it; what an operator must configure around it is docs/self-hosted-security.md.
- **A skill archive is verified before it is extracted.** The registry records the
  archive's sha256 at upload (Postgres) while the bytes live in object storage; both
  materialization halves check the object they read back against that digest before
  extracting it into a sandbox — the executor from the version row, the BYOC worker from
  the `x-skill-archive-sha256` download header, since it never touches the database.
  Bit-rot, truncation, and whole-object substitution are refused (`corrupt` outcome,
  skipped like any other per-skill miss rather than faulting the run). Two limits are
  deliberate: a version predating the digest column records none and is read unverified
  (logged), and a digest served by the same control plane that serves the bytes proves
  storage integrity, not provenance.

How these invariants divide between what the platform enforces and what a self-hosting
operator must configure — sandbox image hardening, capability drops, non-root execution,
read-only rootfs, egress policy, environment-key rotation — is
[docs/self-hosted-security.md](./self-hosted-security.md).

## Observability

OpenTelemetry is built in, not bolted on. Trace context propagates as W3C `traceparent`
across every process hop that continues a trace — HTTP headers between processes, and a
`trace_context` column that carries a turn's trace through `tool_exec` work items to
executors and BYOC workers (a `model_turn` item deliberately stores none: nothing reads
it back; the brain's `model_turn` span roots the turn's own trace instead) — so one
session's turn is one trace across process boundaries. All three claimants of the work
queue wrap a claimed item in a consumer span standing for its handling end to end — the
brain's `model_turn`, the executor's and the BYOC worker's `tool_exec` — and each reports
its item-handling faults from inside that span, so those logs are reachable from the red
span they describe. (The worker's heartbeat path is the exception and stays uncorrelated:
its lease-loss warnings are logged outside the run's span, and a cancellation-caused
reclaim deliberately leaves the span unset.) Anthropic
`span.*` wire events and OTel spans are emitted from the **same instrumentation point**
(they cannot drift); the business metrics ride the same points — model-request duration,
token-usage counters and the cache-token breakdown in `internal/events/metrics.go`,
session-status transition counts and approval (HITL) wait in
`internal/events/statusmetric.go`/`approvalmetric.go` (both recorded **after** the
transaction commits, so a rolled-back transition counts nothing), time-to-first-token
measured from the work claim in `internal/brain/telemetry.go`, tool-run duration in
`internal/toolset/telemetry.go`, skills-materialization outcomes/duration in
`internal/executor/telemetry.go` and `internal/worker/telemetry.go` (same instrument
names, two scopes), and the memory-store instruments beside them on both meters
(`memory.materialized`, `memory.sync.actions` by pulled/pushed/deleted/conflict/refused,
and the two durations — the executor's since slice 4, the worker's since slice 6). The
deployment scheduler roots its own trace the way a `model_turn` does — a tick has no
inbound request — as span `deployment.tick` with one `deployment.fire` child per attempt
(an idle sweep exports no span; red only when abandoned: a run recorded with an error is
a fire the platform handled),
and carries three instruments in `internal/api/deploymentscheduler.go`: `deployment.fires`
by outcome (`created`/`failed` sub-attributed by error.type/`abandoned`),
`deployment.occurrences.skipped` (the catch-up collapse count, added by the claim's winner
after its commit so a rollback cannot double-count), and `deployment.tick.duration`, the
signal that one sweep has outgrown its 30-second interval. Every model call the brain
makes carries its session in `X-MAP-Session-ID` and, with tracing on, the trace context
of the span it runs under, whatever the endpoint (`provider.CallHeaders`). The model gateway continues
a caller's `traceparent` in a server span per request, opens a client span per upstream
attempt, and records `modelgateway.requests`, `.request.duration`,
`.time_to_first_token`, `.tokens` by kind and `.cost` from each ledger row's usage, by matched
alias, deployment and key (`internal/modelgateway/telemetry.go`); a provider is sent
trace context only when it opts in. Queue `depth`/`pending`/`workers_polling` are OTLP
observable gauges (`internal/queue/metrics.go`) sampling the same work-stats view the API
serves — registered once by the control plane, reported per self_hosted environment. A
configured OTLP endpoint bridges
`slog` records — trace-correlated where a span is in reach — to the collector.
`internal/telemetry` owns init, propagation, and the shared process startup/exit sequence
that keeps a binary's fatal-exit log ahead of the flush that would drop it; an empty
endpoint is a fully-offline no-op.

## Testing architecture

Four tiers (see README's table for the opt-in contract): unit/contract tests and
dependency-integration tests run on every PR and call no model — the store, API, queue,
sandbox, and toolset suites run against real Postgres and real Docker/Kubernetes, and a
missing daemon or cluster is a hard failure, not a skip. The live tiers are consented by
environment variable (`RUN_LIVE_MODEL_TESTS`, `RUN_EVALS`), configured by the gitignored
`.env`, and fail rather than skip when misconfigured (`internal/modeltest` owns the
contract).

Backend variability lives behind interfaces, and where more than one backend exists the
contract is a **shared suite**: every sandbox provider passes
`internal/sandbox/sandboxtest` (a backend that declares the gate seam also runs the gated
egress rows against the real gate image), and both model-provider protocol adapters pass
`internal/provider/providertest` (the cross-provider invariants — stream termination,
`tool_use` stop, usage-nil-only-when-the-endpoint-reported-none, cancellation, `Close`;
the wire request shape, redaction, and the OpenAI lossy conversions stay per-package) — a
new backend inherits the whole battery. The queue still has one production implementation
(Postgres) contract-tested in its own package; a second queue backend would owe the same
extraction. The merge gate is `make verify`
(build, linux/arm cross-compile, vet, gofmt, `go test -count=1`, and **≥90% total
statement coverage** over the logic packages of `./internal/...`). `make test-fast`
runs the container-free packages for fast local iteration; `make test-race` (and CI's `race` job) runs the Go race detector over the high-concurrency core packages alongside `make test-hygiene-test`'s `time.Sleep`/`t.Skip` baseline ratchet; `make test-fast`, `make test-race`, and `make verify` also stamp the current git worktree fingerprint into `.git/.verify-stamp` via `.claude/hooks/verify-stamp.sh`, consumed by the PreToolUse commit gate hook `.claude/hooks/verify-commit-gate.sh` (`VERIFY_GATE_MODE=off|observe|enforce`, defaulting to `observe`, with a two-block escape valve and `Verified-By:` trailer support, tested by `make verify-commit-gate-test`); `tools/revieweval` evaluates code-review prompts and `REVIEW.md` rules across curated historical incident/revert PRs and clean control PRs (`make revieweval-dry-run` offline, `-live` against any OpenAI/Anthropic-compatible endpoint) with stage-by-stage recall (`raw` → `post_verify` → `final`), false-positive rate, and severity calibration metrics to support `REVIEW.md`'s release-cadence rule pruning policy; `make fuzz` (and `.github/workflows/fuzz.yml` weekly) exercises the repository's zero-dependency Go `Fuzz*` and property tests across model conversion, shell quoting, egress host policies, domain IDs, and pagination cursors; `internal/pgtest` clones a
once-migrated template database per test (`NewPool`), while `FreshDB` keeps an empty
database for migration tests, and `internal/dockertest` reaps confirmed dead-owner
Linux fixture containers immediately alongside its six-hour age fallback. On top sits the eval
system (`make eval`, [plan 02](./plan/02_evals-system.md)): nineteen deterministic regression
tasks driving whole sessions through the public API against a real model, graded
code-only with per-trial nonces and Platform/Model/Either failure classing. The classing
decides retries: an attempt failing only on Model/Either graders earns one fresh attempt
before the run reds, reported in the summary's headline and records, while a
Platform-class failure always stands — so a green nightly means "no platform signal",
not "no model wobble". `repo-answer`
is the one trial whose expected answer is not nonce-derived — it lives in a fixed private
GitHub fixture repository, whose privacy stands in for the nonce a fixed remote cannot
carry (#358). The registered set is pinned by an offline test, so adding or dropping a trial
fails `make verify` until that pinned list moves with it, and the failure names the two
documents — this one and README.md — whose spelled-out counts must move too. The tier stays out
of the merge gate — it spends money and minutes — but a scheduled workflow
(`.github/workflows/evals.yml`, daily plus manual dispatch) runs it against the `MODEL_*`
and `EVAL_GITHUB_REPO_*` secrets of the `evals` deployment environment — which admits only the default branch, so a
dispatch cannot borrow the credential onto an unreviewed ref — and a break in the
whole-session path therefore surfaces on the next scheduled run instead of at whoever's next
manual one. That job carries the same fail-not-skip rule: with the secrets unset it is red,
never green-and-silent — a green job means the suite ran and passed, never that it was skipped.
A second workflow, `.github/workflows/evals-alert.yml`, reads that job's run history every six
hours. It keeps one `Bug` open with the `p1` and `medium` labels while the newest verdict is a
failure or is more than 48 hours old, and closes it when a run passes. The age is the half a red job cannot
report: from 2026-10-07 one stuck run blocked every scheduled run for ten days, and nothing said so (#950).

Beside the evals sits the top-level `acceptance/` suite (plan 21, expanded in plan 75): the define-outcomes
doc example driven end-to-end through the latest Go SDK, offline full-topology E2E suites (`topology_e2e_test.go`) exercising `controlplane`, `brain`, `modelgateway` (delegated inference claims and usage attribution), real Docker sandboxes with the real `gate` image, and the BYOC `worker` pull loop against a scripted Anthropic SSE upstream, plus a bidirectional SDK wire-differential suite (`wire_differential_test.go`) verifying required fields, zero undocumented extra fields against `docs/DIVERGENCES.md`, pagination, and structured error envelopes across every major resource family. Its deterministic rehearsals —
a scripted model standing in for the real one — run in the merge gate like any other
suite; the live variant (`TestLiveDefineOutcomesAcceptance`) points the same harness at
a running compose stack and a real model, consented by its own tier variable
`RUN_LIVE_ACCEPTANCE_TESTS` (whole sessions cost an order of magnitude more than the
`RUN_LIVE_MODEL_TESTS` smoke of a turn and a four-request tool loop, which therefore must not buy them) with the
`ACCEPTANCE_*` variables naming the stack's key, model, and base URL.

One more check sits on that same in-gate / out-of-gate seam, over documentation rather
than code. `tools/registrycheck` holds [DIVERGENCES.md](./DIVERGENCES.md)'s pointers to the
grammar its own Format legend promises. Most of that grammar is readable from the file alone —
a clause parses at all, an INFERRED entry has a live tracker, a tracker several entries share
says what *this* one leaves open, and no cross-reference is a bare line number (one had drifted
77 lines before anyone noticed) — so those rules run in the gate as that package's own test,
the shape `internal/modeltest`'s README-tier test already uses. What is not readable from the file is
the part that rots: whether the issue a live `Tracked: #N` names is still open, and whether
GitHub still knows the issues its provenance cites — events no file in this repository can
see. That half is
`make registry-check` and [`registry.yml`](../.github/workflows/registry.yml), daily and on
every pull request that touches the registry.

`tools/sdkref` sits on the same seam over the other half of the same file, and over the
citations written in Go comments beside the code (plan 51). Where registrycheck reads a
pointer at this repository, sdkref reads a citation into a source this repository does not
control, at a tag — and keeps that citation's two jobs apart, because they answer a pin
bump differently: a temporal claim (`since`, `checked against`, `absent at`) and a locator
inside the source, so a bump moves one and not the other. Shape is syntax — plus which
files git tracks and which modules `go.mod` requires — and runs in the gate as the
package's own test. Resolution runs in the gate too, but only at the version `go.mod`
pins: `make verify` begins with `build`, so that module is guaranteed present while no
other tag is, and requiring one would have the gate download a module nothing pins: the
Go code and ripgrep it fetches are fixed by digest — go.sum's modules, the archives
`make ripgrep` checks against their sha256 — beside the container images its suites
pull by tag. Both fail the
gate on any finding, and `make sdk-bump-report` prints what they find too, above its
report. The report is the judgment rung, outside the gate — it resolves every anchor into
a pinned module against that pin, whatever the citation's stamp, falsifies a line span's
stated reason against the tag the span was written for wherever the module cache already
holds it, and never fails `make verify`, because at gate time a symbol that has vanished is not
yet a defect, and reddening until every such claim is re-verified is the wholesale
re-editing the plan removes. A transition is read on the pull request that brings it
instead: [`sdk-bump.yml`](../.github/workflows/sdk-bump.yml) runs the report on any change
to `go.mod` or a citation, and fails while one awaits the one-line disposition
[REFERENCE_PROJECTS.md](./REFERENCE_PROJECTS.md) describes.
