# Platform architecture

## System overview

The platform runs general-purpose agents on infrastructure the operator controls. The control plane owns the public session API. A brain can resume a session on another replica because PostgreSQL holds the event log and work queue. A session can outlive both its brain and its sandbox. Model-specific replay context and sandbox files have their own lifetimes. [Original design decisions](./plan/01_v1-managed-agent-platform.md)

## Process topology

| Process | Responsibility | Source |
| --- | --- | --- |
| Control plane | Accept client requests, commit events and enqueue work | [HTTP routes](../internal/api/server.go) · [background jobs](../cmd/controlplane/main.go) |
| Brain | Claim a turn, replay the thread and call its configured model | [Brain entry point](../cmd/brain/main.go) · [replay contracts](../internal/brain/replay_test.go) |
| Executor | Claim platform work and run sandbox, web, MCP or output-collection jobs | [Work dispatch](../internal/executor/executor.go) |
| Customer-hosted worker | Poll the control plane over an outbound connection and return tool results | [Worker entry point](../cmd/worker/main.go) · [work API contracts](../internal/api/workapi_test.go) |
| Model gateway | Resolve model aliases, authorize inference, route calls and record usage | [Gateway entry point](../cmd/modelgateway/main.go) |

Committed rows carry the work. PostgreSQL notifications wake listeners so they can reread those rows. This lets a customer host a worker without exposing an inbound service. The cloud and customer-hosted flows run end to end in the [topology acceptance tests](../acceptance/topology_e2e_test.go).

Cloud executor replicas for one platform share one Docker engine or one Kubernetes sandbox namespace. Each executor [checks the backend identity](../internal/executor/backend.go) against PostgreSQL at startup. It rechecks the endpoint against that identity before polling and before sandbox operations. A failed check stops the executor. Stop older executors before enabling this check. [Replica continuity tests](../internal/executor/backend_test.go) cover first startup and handoff.

The executor [tracks sandbox instances](../internal/executor/workspace.go) by container ID or Pod UID. It can restart a stopped container or restore a ready checkpoint. If the backend is unreachable during provisioning, the unstarted batch remains available for [reclaim](../internal/executor/workspace_test.go) on the bound backend. If neither is available after a workspace disappears, the affected threads [wait for new input](../acceptance/unknown_tool_test.go). The event log remains available. Stop all Cloud executors before applying migration 0086 and upgrade them together with the control plane.

### Switching the Cloud sandbox backend

Each executor needs four pool connections and two dedicated PostgreSQL sessions for the backend lock and reaper notifications. Losing the lock connection stops claims, sandbox operations and MCP file writes. Already claimed Web and MCP requests can finish under their existing leases before the replica exits. Operator shutdown still cancels all work.

To replace the bound Docker engine or Kubernetes namespace, including a namespace recreated under the same name, use the [executor maintenance command](../cmd/executor/backend.go).

1. Drain work and stop **all** Cloud executors sharing this database. Use an image that supports `/executor backend`. Older executors ignore these arguments and start processing work without a switch lock. Keep the target dedicated and empty of Platform sandboxes, gates and guard volumes through restart.
2. Set the executor's `DATABASE_URL`, Helm ownership settings if applicable, and **target** sandbox configuration. Run `/executor backend status` and independently verify both IDs.
3. Run `/executor backend switch --from CURRENT_ID --to TARGET_ID` with the two printed values. If the response is lost, check status before retrying. Start the replicas against the confirmed target.

The [transaction](../internal/executor/backend_switch.go) revokes old Cloud Gate tokens and keeps ready checkpoints and published downloads. It leaves the old containers and Pods in place. Workspaces without a ready checkpoint follow the reset flow above. A switch back requires an empty target too.

## Execution flow

A client message queues a model turn. The claiming brain checks the session initiator's current membership, replays the thread and commits the response. Sandbox work runs asynchronously. Approvals and results settle against the originating tool call before its thread continues. A replacement brain can read the same history. [Initiator tests](../internal/brain/initiator_test.go) · [replay order](../internal/brain/replay_order_test.go) · [out-of-order tool results](../internal/events/orderedtools_test.go)

| When investigating | Executable contract |
| --- | --- |
| Interleaved client messages, signed thinking or a changed model route | [Consumption order](../internal/events/consumption_test.go) · [thinking replay](../internal/brain/thinking_prefix_test.go) |
| Concurrent children, delegated calls or an expired work claim | [Thread events](../internal/events/threads_test.go) · [delegation](../internal/brain/delegation_test.go) · [work leases](../internal/queue/lifecycle_test.go) |
| Grading outcomes, collecting deliverables or archiving a busy cloud session | [Outcomes](../internal/api/outcomes_test.go) · [harvest](../internal/executor/harvest_test.go) · [archive](../internal/executor/archiveharvest_test.go) |
| Mounted resources, memory reconciliation or dream consolidation | [Session resources](../internal/api/sessionresources_test.go) · [memory compare-and-set](../internal/executor/memorysync_test.go) · [dream runner](../internal/api/dreamrunner_test.go) |
| Reclaiming an idle sandbox or charging a session at its budget boundary | [Sandbox reaper](../internal/executor/reaper_test.go) · [session budgets](../acceptance/session_budget_test.go) |

During a rolling upgrade across migration 0078, keep an executor that understands idle output harvests. After a rollback, bringing one compatible executor back drains pending snapshots and lets waiting grading cycles resume. When upgrading an older fleet for ordered external waits, roll out the worker that accepts both running and idle sessions first. [Harvest upgrade contract](../internal/store/harvest_upgrade_test.go) · [external-wait rollout](./plan/52_external-tool-waits.md)

For migration 0080, drain in-flight calls and stop all old writers before migrating. Start the upgraded control plane before the brain, executors and workers. Older executors can repeat a dispatched call. Before rolling back, use the new release to reconcile unanswered starts, resolve paused threads and finish pending sandbox refreshes (`session_memory_refreshes`). Older writers cannot interpret those records.

When upgrading or rolling back across migration 0084, stop accepting manual deployment runs and deployment archive requests, including through the console proxy. Let both operations drain. Resume traffic for these routes once all control-plane replicas run the same version. An older replica can finish archiving while a newer replica is still creating a session. Only upgraded replicas charge the shared limits.

Migration 0090 keeps existing checkpoints readable. After a session publishes its first versioned object, the database rejects any attempt to switch back to a reusable key. The old reaper leaves the sandbox intact. Keep an upgraded executor available for capture during rollout and rollback. Finish the rollout to protect against disconnected replicas. Session deletion queues the versioned object even from an older control plane. If a recovered Pod has a retired Gate, configure working checkpoint storage before retrying. Without it, the executor preserves the Pod and refuses to run sandbox tools. [Upgrade test](../internal/store/checkpoint_upgrade_test.go) · [handoff test](../internal/executor/checkpoint_fence_test.go)

Before any upgraded service opens the database for migration 0092, pause Agent creation and updates through the API and Console. Drain in-flight writes and pause Dream starts until the migration commits. Draining traffic and stopping all old control planes before the upgrade also stops their Dream runners.

The index build on `agent_versions` allows reads but blocks writes. An update waiting to write a version can hold the Agent row lock, delaying deployment creation or causing reassignment to time out. A Dream can spend a start attempt waiting to write its internal Agent. The two-second migration timeout limits lock acquisition only.

When upgrading or rolling back across the Agent version cursor change, pause `GET /v1/agents/{id}/versions` and its Console proxy. Drain in-flight requests and switch all API replicas together. Resume these routes only after every serving replica runs the target version. A rolling update can otherwise send successive pages to different versions.

New replicas accept older cursors. Older replicas return 400 for new cursors even on the same Agent. Check the SDK iterator error or CLI exit status before using the results. After a rollback, discard partial output and restart from the first page without `page`. This loses any cross-Agent time cutoff, so recheck the selected versions.

## Wire-compatibility model

The public API follows the Managed Agents wire contract. Interpret request fields and protocol features independently of SDK and CLI release strings. Prefer a shared response that preserves existing fields when clients add new ones. [Reference sources and client matrix](./REFERENCE_PROJECTS.md) · [Protocol differences](./DIVERGENCES.md)

The domain uses Anthropic-native types and the Go standard library. Protocol conversion belongs at the provider or gateway boundary. An Anthropic Messages route can target an operator-configured endpoint. Only a route configured for delegated inference receives the claim token. [Domain dependency contract](../internal/domain/dependencies_test.go) · [provider contracts](../internal/provider/providertest) · [delegated route tests](../internal/modelgateway/inference_token_test.go)

### Workspace selection and accounting

Public credentials are bound to a workspace. Browser sessions can select one of their principal's active workspaces. Model usage is attributed to the originating workspace and the deployment that served the call. Start a new page walk after upgrading to workspace-bound pagination. [Two-workspace acceptance](../internal/api/workspaceclients_test.go) · [workspace SQL checks](../internal/api/scopematrix_test.go) · [accounting and budget decisions](./plan/79_session-cost-budget.md)

The [management API](../internal/api/managementrate.go) shares three 60-second request limits across an organization's workspaces and API replicas. Resource creation gets 300 requests, other management calls get 1,200 and the memory store API has its own 30,000. Each window starts on its first request. A 429 includes `Retry-After` in seconds. A manual or scheduled run uses one creation slot. Throttling records a failure and leaves the next occurrence eligible. Revocation of the initiator still pauses the schedule, even when the counter is full or times out. Pause and archive requests share the other management limit.

### Workspace administration

Organization administrators create and archive workspaces. Workspace administrators manage grants within their workspace. Archiving stops new work while preserving the workspace ID and its usage history. [Administration contracts](../internal/api/workspacemanagement_test.go) · [membership contracts](../internal/api/workspacemembership_test.go)

### Default workspace upgrade

Schedule a maintenance window for migrations 0071–0073. Drain in-flight gateway requests and stop every old control plane, gateway, brain, executor and other database writer or authorizer. Back up PostgreSQL and preserve object storage and its volumes. Start the new control plane to migrate, then start matching services before restoring traffic. Rolling back to the old authorization model requires restoring the pre-upgrade database and old services together. [Migration and continuation tests](../internal/store/workspaces_migration_test.go) · [migration SQL](../internal/store/migrations/)

The upgrade maps the existing CLI workspace to `default`. Organization administrators inherit Default Admin. Existing active developers receive an explicit Developer grant and legacy Playground access becomes Default User access. Critical scope mismatches stop the migration for reconciliation. [Default workspace migration](../internal/store/migrations/0071_default_workspace.sql) · [default grants](../internal/api/workspacemembership_test.go)

## Package reference

Run `go list -f '{{.ImportPath}} {{.Doc}}' ./internal/... ./cmd/...` for the package map. `go doc ./internal/domain` shows the public resource types. [Resource ID definitions](../internal/domain/id.go) · [command entry points](../cmd/)

## Security invariants

- The immutable initiator authorizes turns while still a member. Audit fields record attribution. A scheduled run inherits its deployment's initiator, while a manual run uses its caller. [Turn authorization](../internal/brain/initiator_test.go) · [deployment initiators](../internal/api/deploymentinitiator_test.go) · [dream initiators](../internal/api/dreaminitiator_test.go)
- Threads share the session's sandbox, environment and vault bindings. A roster should contain only agents trusted to use those resources together. [Thread design decisions](./plan/35_multiagent-threads.md) · [sandbox hardening](../internal/sandbox/hardening_test.go)
- Browser sessions, owned workspace keys, environment keys and per-work-item tokens have different audiences. A scheduled tool that requires approval can keep its session waiting until someone approves, interrupts or archives it. [Owned-key checks](../internal/api/ownedkeyauth_test.go) · [work-token checks](../internal/api/worktoken_test.go) · [inbound event authorization](../internal/api/sessioneventsauth_test.go)
- Cloud sessions capture the environment’s network policy at creation. Sandbox tools receive placeholders for vault credentials. Egress policy binds substitution to approved destinations. Operators configure container isolation, identity and network boundaries for their installation. [Credential binding](../internal/api/vaultcred_binding_test.go) · [egress policy](../internal/egress/engine_test.go) · [self-hosted security and rollout guide](./self-hosted-security.md)

## Observability

Public span events and OTel spans share an instrumentation point. Queue work carries parent context across processes. Forwarding trace headers to a model endpoint is a route-level choice. [Propagation contracts](../internal/telemetry/propagation_test.go) · [provider headers](../internal/brain/callheaders_test.go) · [committed event metrics](../internal/events/metrics_test.go)

## Testing architecture

Sandbox and model backends share contract suites. Store, queue and API integration tests use PostgreSQL. `make smoke-sdk`, `make smoke-compose` and `make smoke-ant` exercise the platform through its real clients. `make eval-list` prints the registered whole-session tasks offline. [Sandbox contracts](../internal/sandbox/sandboxtest) · [provider contracts](../internal/provider/providertest) · [verification commands](../Makefile) · [whole-session workflow](../.github/workflows/evals.yml)
