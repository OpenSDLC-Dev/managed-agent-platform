# managed-agent-platform Helm chart

Deploys the platform's four server processes into a Kubernetes namespace, the
model gateway among them unless `modelgateway.enabled=false`:

| Process | Kind | Scales | Role |
|---|---|---|---|
| **controlplane** | Deployment + Service | independently | the wire-compatible REST API + event log |
| **brain** | Deployment | independently | the model-turn orchestration pool |
| **executor** | Deployment + RBAC | independently | runs tools in a per-session **Kubernetes sandbox Pod** |
| **modelgateway** | Deployment + Service + PodDisruptionBudget | independently (two replicas) | the model gateway every model call goes through |

An optional in-cluster **Postgres** (StatefulSet) is included for a batteries-included
install, likewise an optional in-cluster **MinIO** (StatefulSet, running PGSTY
Silo, a maintained MinIO fork, since MinIO no longer publishes community images:
#799) — S3-compatible object storage for skill archives (consumed by the skills registry as
docs/plan/06_skills.md lands) — and an optional in-cluster **OpenBao**
(StatefulSet) — the transit cipher for vault credential material
(docs/plan/12_vaults-credentials.md). All three follow the same rule: bundled
single-node instances for dev/POC, hand-written templates rather than subcharts
(air-gap self-hosting must not require pulling an external chart), and a
production recommendation to disable them and point `externalDatabase` /
`externalObjectStorage` / `externalOpenBao` at services with their own backup
and upgrade lifecycle. The platform speaks plain S3 — any compatible store
(AWS S3, Ceph RGW, …) works — and the plain Vault-compatible transit HTTP API.
On Google Cloud there is a third object-storage option, `gcsObjectStorage`,
which reaches Cloud Storage natively and carries no credential at all (#240).

A fourth optional in-cluster service is the **identity provider** — a bundled,
hardened **Casdoor** behind `casdoor.enabled` (default off), for the private
cluster that has no cloud IdP to point `identity.oidc` at. It follows the same
rule as the other three: first-party templates rather than a subchart, and a
deployment with its own provider leaves it off. See
[Single sign-on and roles](#single-sign-on-and-roles-identity-casdoor).

The **BYOC worker is deliberately not in this chart** — it runs on the customer's own
compute, outside the platform cluster, and reaches the control plane only over the wire.

## Prerequisites

- Kubernetes ≥ 1.29 with native sidecars and Helm ≥ 3.
- **Container images.** From v0.2.0 onward, releases publish `controlplane`,
  `brain`, and `executor` images to `ghcr.io/opensdlc-dev/managed-agent-platform`,
  and `modelgateway` from the first release carrying the gateway (one build, one
  name per component — same digest; see docs/RELEASING.md), and the chart's
  defaults resolve to them with the tag following `appVersion`. For a chart
  predating the first published release, or to run your own build, push images a
  cluster can pull and point `image.registry` / `image.repository` / `image.tag`
  at them. Between releases, set `image.tag` to a build from the same
  checkout as the chart. The default `appVersion` still names the last release.
  Each image must be available at `{registry}/{repository}/{component}:{tag}`.
- A vendor account for the model gateway's catalogue, configured after install
  through its admin API — or, with `modelgateway.enabled=false`, a model endpoint
  the brain reaches itself (an Anthropic-protocol endpoint or an OpenAI-compatible
  gateway), configured via `brain.modelProviders`.

## Install

Minimum required values: a native login mode and public Console origin,
and — with the bundled Postgres, MinIO, and OpenBao — a database password, MinIO root
credentials, and the OpenBao seal key + platform token (none is auto-generated: a
generated credential is unstable under `helm template`/GitOps; MinIO requires a
root password of at least 8 characters).

```bash
helm install map ./deploy/helm/managed-agent-platform \
  --namespace map --create-namespace \
  --set identity.mode=oidc \
  --set console.publicOrigin=https://console.example.com \
  --set identity.oidc.issuer=https://idp.example.com \
  --set identity.oidc.clientId=map-console \
  --set identity.oidc.audience=map-console \
  -f private-oidc-values.yaml \
  --set postgresql.password=$(openssl rand -hex 24) \
  --set minio.rootUser=map \
  --set minio.rootPassword=$(openssl rand -hex 24) \
  --set openbao.staticSealKey=$(openssl rand -base64 32) \
  --set openbao.platformToken=$(openssl rand -hex 24)
```

Configure `identity.oidc.clientSecret` in the private values file when the client
requires one, and register `<console.publicOrigin>/api/auth/callback` at the IdP.
The application edge must be served at that HTTPS origin. A development-only
password install instead sets `developmentMode=true`, `identity.mode=password`
and a literal-loopback HTTP origin. The chart refuses empty or disabled login modes.

The brain then sends every model call to the model gateway, which answers none until
its catalogue names a deployment for the agent's model (see
[the model gateway](#the-model-gateway-modelgatewayenabled) below).

### Without the gateway

With `modelgateway.enabled=false`, the brain routes itself, and
`brain.modelProviders` supplies the required direct routes:

```bash
  --set modelgateway.enabled=false \
  --set-json 'brain.modelProviders=[{"model":"*","protocol":"anthropic","base_url":"https://gateway.internal","api_key":"sk-..."}]'
```

`brain.modelProviders` is a **list** of model routes, rendered verbatim as a JSON
array to the file the brain reads (`MODEL_PROVIDERS_PATH`); its `api_key` is stored
in the chart's Secret. Each entry is `model` (route key, `"*"` = default),
`protocol`, `base_url`, and `api_key`, plus optional `upstream_model` / `headers` /
`stall_timeout` / `max_tokens` / `flatten_search_results` — no other keys. `stall_timeout` is a Go duration bounding how long
that endpoint may send nothing at all before the turn is abandoned (default 10
minutes; every byte received buys the budget back, so it never ends a healthy
turn — [#121](https://github.com/OpenSDLC-Dev/managed-agent-platform/issues/121)).
`max_tokens` is the default output cap for turns that set none themselves (omitted,
the anthropic adapter sends 8192 and the openai adapter defers to the endpoint); it
must be positive — zero or negative fails the brain at startup rather than silently
taking the default — and worth sizing up for routes whose agents write whole files
through tool calls. `flatten_search_results` (`protocol: anthropic` routes only —
rejected at startup on `protocol: openai`, which always flattens) rewrites
`search_result` blocks inside a replayed `web_search` tool_result to text before the
request leaves the adapter, for an endpoint that rejects the block (MiniMax does —
[#565](https://github.com/OpenSDLC-Dev/managed-agent-platform/issues/565)); default
off (see docs/DIVERGENCES.md for why). `base_url` is
the API root — the adapter appends `/v1/messages`
(anthropic) or `/v1/chat/completions` (openai), so omit a trailing `/v1`. (The loader
also accepts `api_key_env`, but the chart injects no extra
env into the brain, so supply `api_key` here.) See `internal/provider` for the schema.

A `"*"` route with no `upstream_model` — the common shape in front of a gateway, and
the shape of the route the chart writes for its own unless `brain.gatewayRoute` sets
one — **passes the caller's own model string through** to the endpoint and
into the `gen_ai.request.model` metric attribute. Metric attributes are aggregation
keys, so anyone who can supply a model string (creating an agent, or a session with an
`agent_with_overrides` block) then controls your metrics backend's series count. Set
`upstream_model` (with the gateway on, `brain.gatewayRoute.upstream_model`, which
pins every agent to that alias; the gateway refusing an unknown alias comes after the
brain has recorded it), or use per-model routes, if those paths are exposed to untrusted
callers — see the `brain.modelProviders` comment in `values.yaml` and
[#88](https://github.com/OpenSDLC-Dev/managed-agent-platform/issues/88).

Upgrade with your values file, or `--reset-then-reuse-values` (Helm ≥ 3.14), rather
than `--reuse-values`: that flag keeps the installed chart's defaults instead of the
new chart's, so a values section a release adds arrives empty — `casdoor`, added in
v0.3.0, fails the render on it, and `modelgateway` keeps the installed chart's
default, off.

## One-origin Console (`console.enabled`)

Enabled by default with native login. The chart adds release-qualified Console
and application-edge Deployments and Services. It creates no external Ingress.
Staging CD attaches the existing HTTPS ingress to this edge; see the
[staging runbook](../../gcp/README.md#native-google-sign-in-and-the-staging-https-edge).
`console.image` and `appEdge.image` require independent immutable digest references;
platform `image.tag` overrides never change them.
The Console pin supports native login, workspace management at `/settings/workspaces`, owned API keys and key management for cloud and archived environments.
Follow the [native-routing and rollback contract](../../../docs/self-hosted-security.md#owned-key-rollout-and-rollback) when upgrading an older install.
Legacy SSO resource BFF calls cannot replace the required native cookie route.

Set `console.publicOrigin=https://console.example`
with the chosen `identity.mode`. An empty or disabled login mode is rejected.
An older chart revision is required to roll back to legacy BFF routing.
Console holds no credentials. See the [Plan 69 upgrade note](../../../docs/UPGRADING_PLAN69.md) before upgrading.
After same-name content rotation in `existingSecret`, roll the consuming Deployments yourself.
Changing the Secret reference name changes their Pod templates.
The Console and edge never read the platform database or RP client secret.

For external OIDC, set `identity.oidc.clientId` equal to `identity.oidc.audience`.
An optional `identity.oidc.clientSecret` goes only to CP through the generated Secret.
With `existingSecret`, leave that value empty. For a confidential client, set
`identity.oidc.clientSecretKey` to a required key in the existing Secret. A missing
required key prevents CP startup. Without either setting, a public client reads no
secret key, including stale keys in an existing Secret. Validation also runs with
`existingSecret`; it does not read Secret bytes from a cluster.
Bundled Casdoor instead shares its generated seed Secret's `client-secret` key with CP.
The client IDs must match, and native `redirectURIs` must contain only
`<console.publicOrigin>/api/auth/callback`.

Password mode additionally requires `developmentMode=true` and a public origin.
Only literal-loopback HTTP is allowed in development. HTTPS is required otherwise.
For a private IdP CA, `identity.caSecret` mounts `ca.crt` into CP and gateway only.
This replaces their default certificate-file list; include all required roots.
CP must reach discovery, token and JWKS endpoints through the IdP's protected ingress.
Do not bypass the Casdoor NetworkPolicy or its SAML/CAS denial routes.

Expose the app-edge Service behind your TLS ingress. Preserve the public origin and
streaming response; do not add compression, buffering or a short SSE timeout.
Readiness uses Console's shallow `/api/health`, never native deep health (which returns 503).
With the gateway disabled, native `/admin/v1` returns 503 and never falls back to CP or Console.
Raw `/v1` still goes to CP. Keep gateway inference on its existing separate listener.
For IAP and SDK bypass, follow [the security guide](../../../docs/self-hosted-security.md#native-browser-login).

## The executor and the Kubernetes sandbox

Helm creates a dedicated namespace per release for session Pods. Its name
appears in `helm get notes`. The executor ServiceAccount stays in the release
namespace. Its Role permits Pod management and exec only in the sandbox
namespace and lets it read that namespace's UID by name. Every executor
replica checks the same UID at startup, before polling for work and before
provisioning or reaping. A failed check stops the executor. Recreating a namespace
changes its UID even if the name stays the same. To reconnect the database to
an empty replacement, follow the [offline backend switch](../../../docs/ARCHITECTURE.md#switching-the-cloud-sandbox-backend)
with the new release's executor settings and ServiceAccount.

**Before the first executor starts**, decide whether the database will
outlive the release. Helm needs permission to manage the default namespace.
Uninstall or a failed atomic installation can delete it and its contents.
To reuse the database after reinstalling, set `sandboxNamespace` up front
to a precreated, dedicated namespace and keep that object. Provide registry
pull Secrets there separately. The gate reaches the control plane through
the Service in the release namespace.
`sandboxImagePullSecrets: null` inherits only the names.

### First upgrade across migration 0086

Save work and drain sessions. Before starting **any** upgraded service,
stop the old Cloud executors in **every** release sharing the database.
They can run tools without recording the workspace identity. The chart
starts the executor through `/executor-0086`. Older images lack this entry
point and cannot start under the new chart. The upgrade check verifies
the command and annotation in the rollback revision and live workloads.

1. Using the exact installed chart, images and values, save a Helm revision
   with `--set executor.replicas=0 --wait`. A direct `kubectl scale` leaves
   the previous replica count in Helm's automatic rollback target.
2. Wait for the old Pods to exit. From the new source tree, run
   `python3 -I deploy/helm/check_executor_upgrade.py RELEASE NAMESPACE`
   for each release. Staging CD runs this check for its own release.
3. Upgrade with the matching chart and images. Restore the desired replica
   count only on compatible versions. On failure keep the old executors
   at zero, fix the upgrade and retry. Subsequent compatible revisions
   support rolling updates.

If the database is still unbound and sandboxes share the platform namespace,
choose a dedicated namespace in the values file. Existing Pods do not move.

**After binding**, draining sessions, upgrading or rolling back leaves the
binding in place. A chart change can delete the old namespace. Recreating
it gives it a new UID and blocks startup. To move to an empty namespace,
stop all executors and follow the [offline switch procedure](../../../docs/ARCHITECTURE.md#switching-the-cloud-sandbox-backend)
with an executor image that supports `/executor backend switch`.

## The model gateway (`modelgateway.enabled`)

On by default. It runs `cmd/modelgateway`
([plan 59](../../../docs/plan/59_model-gateway.md)) as `modelgateway.replicas` pods
(default two, which the scheduler prefers to place on different nodes) behind a
ClusterIP Service on port 8090, with a PodDisruptionBudget of
`maxUnavailable: 1` and `unhealthyPodEvictionPolicy: AlwaysAllow`: a drain evicts one
Ready pod at a time, waiting for its replacement before the next, never pins a lone
replica, and evicts a pod that is not Ready regardless (from Kubernetes 1.27). It reads `database-url` from the release's Secret and validates native browser sessions.
Only the control plane talks to the IdP. The gateway seals vendor keys with the
release's credential cipher, so it needs one. A chart-managed
Secret that resolves none fails the render; with `existingSecret` the chart cannot see
the keys, and a Secret without `secrets-*` leaves the gateway refusing to start. Under
`gcpKMS` its ServiceAccount needs `roles/cloudkms.cryptoKeyEncrypterDecrypter`, as the
controlplane's and executor's do; [`deploy/gcp/`](../../gcp/) creates the account and the
grant.

The brain's one route is the chart's, in the ConfigMap `<release>-brain-routes`: every
model string to the gateway's Service, where it names an alias. The route selects
`delegated_inference: true`; each primary, child or grading call uses its own claim token.
`brain.gatewayRoute` adds the route's other fields —
`upstream_model`, `stall_timeout`, `flatten_search_results` and, above all, `max_tokens`,
since the brain sets none and the anthropic adapter otherwise sends 8192; any other key
fails the render, since the route is a ConfigMap. `brain.modelProviders` set beside the
gateway, or `brain.gatewayRoute` without it, fails the render rather than being dropped. The upgrade that turns the gateway on fails the turns that run while its
pods and the new control plane come up, so run it while no turns do. The gateway answers no model until its catalogue
names a deployment for the agent's model: configure vendors through its `/admin/v1/`
API, which managed-agent-console drives.

## Database

`postgresql.enabled=true` (default) runs a single-replica in-cluster Postgres and builds
`DATABASE_URL` for you. You must set `postgresql.password` — the chart does **not**
auto-generate it (a generated password is unstable under `helm template`/GitOps, where it
would churn on every render and drift from the initialized database). The password is
embedded in `DATABASE_URL`, so it must be URL-safe; the chart rejects a value containing
`@ : / ? # %` or spaces. Postgres listens on the standard `5432` (not configurable for the
bundled instance).

**For production, disable the bundled Postgres and point at your own managed database:**

```bash
--set postgresql.enabled=false \
--set externalDatabase.url='postgres://user:pass@host:5432/db?sslmode=require'
```

Stop old executors in **every** release. Then upgrade the intended owner first.
Keep them stopped during rollback. Start only executors that check the same
sandbox backend. The first committed migration transaction
binds the external database to the Helm namespace and release name, including
with `existingSecret` or Cloud SQL Proxy. The owner needs permission to create
`public.map_helm_binding`. All releases must be able to read it. The binding
covers every search path. A different release stops before migrations.
Older binaries cannot check the binding. Use distinct namespace/name pairs
across clusters that can reach the same database. Identical pairs identify
the same owner, even across clusters.

For intentional sharing, set the same non-secret `externalDatabase.sharedId`
on every release. Quote the ID in YAML or use `--set-string` to preserve
leading zeros. Upgrade the owner first to enable sharing on a private database.
Once set, the ID must match on every startup, including the owner's.
Use compatible versions across releases because they share schema upgrades.
For releases with separate sandbox namespaces, set `executor.replicas: 0`
on every secondary release before any executor starts. Start executors only
in the owning release. The first executor to bind selects the namespace.

**Recovery after enabling sharing.** Keep the chosen ID in the release values.
A later startup failure, Helm rollback or uninstall leaves the committed
binding and shared ID in place. Even an automatic rollback can restore values
that omit the ID and prevent pods from starting. Verify the target database,
then run `helm upgrade` for the owner with a known working chart and image
that support the binding. Use the previous working values plus
`--set-string externalDatabase.sharedId="$SHARED_ID"`, with the exact ID from
the sharing upgrade. Wait for the owner to become ready before starting
other releases. Restoring the sharing ID leaves the sandbox binding intact.
The executor still requires the currently bound namespace UID.

Run `controlplane -import-anthropic-skills` with the same database settings
as the release. Outside its pods, pass `DATABASE_HELM_RELEASE=namespace/name`
and, for a shared database, `DATABASE_HELM_SHARED_ID` as well.

**SQL you run by hand against the files tables** meets one rule of migration 0046 (#578),
which the platform's own transactions follow. It holds for any Postgres the platform runs
on, the compose stack's included. An `INSERT INTO pending_object_deletes` of a `files/` key,
which is how the bytes of a `files` row you delete get removed (its key is
`coalesce(object_key, 'files/' || id)`), is counted: a key another `files` row still names
is dropped rather than queued, and the bytes stay, so a session file copy's key, which is
its upload's, is dropped while the upload remains. Under `REPEATABLE READ` or
`SERIALIZABLE` the insert fails before it is counted. Any other key, a skill archive's or a
checkpoint's, goes in at any level. Each platform transaction that enqueues a key names
`READ COMMITTED` when it begins, so a stricter `default_transaction_isolation` does not
fail it; a hand-run transaction inherits the default unless it says
`BEGIN ISOLATION LEVEL READ COMMITTED`. Nothing else is asked of it: a `DELETE FROM files`
takes a copy (a row with `source_file_id` set) like any other row, and an
`INSERT INTO deleted_sessions`, a session's tombstone, leaves its files alone: to take
them with a session you delete by hand, delete its session-scoped `files` rows
(`RETURNING coalesce(object_key, 'files/' || id)`) and enqueue those keys in the same
`READ COMMITTED` transaction, as the platform's session delete does.

### Cloud SQL Auth Proxy (`cloudSQLProxy.enabled`)

On GKE, Google's documented way to reach a **private-IP** Cloud SQL instance is the Cloud
SQL Auth Proxy running in the same pod as the workload. Turning it on adds that container to
the controlplane, brain and executor deployments, and to the model gateway's when enabled:

```bash
--set postgresql.enabled=false \
--set cloudSQLProxy.enabled=true \
--set cloudSQLProxy.instanceConnectionName=my-project:us-central1:my-instance \
--set externalDatabase.url='postgres://user:pass@127.0.0.1:5432/db?sslmode=disable'
```

Four things about it are worth knowing before you turn it on.

**The DSN is yours to point at the proxy.** The chart does not rewrite it, and under
`existingSecret` it never sees one — so a sidecar with a DSN still naming the instance's own
address is a proxy nothing connects through. It does not refuse that in the
`externalDatabase.url` path either, where it *does* hold the DSN, and the reason is not
reach but grammar: a DSN through the sidecar can legitimately say `127.0.0.1`, `localhost`,
`[::1]`, or a unix socket path, so a host check would refuse working deployments.

**`sslmode=disable` is correct here and nowhere else.** The proxy terminates the encrypted
leg itself and hands the process a loopback socket, so the hop the DSN describes never
leaves the pod. That is also why this is a sidecar rather than a shared proxy Deployment:
the tidier-looking shape puts the password and every query on the pod network in cleartext,
on the near side of the encryption, where neither the instance's `ssl_mode` setting nor
`pg_stat_ssl` can see it.

**One switch, every deployment.** They all read a single `database-url` Secret key, so a
DSN cannot name a loopback socket for some pods and an address for the others.

**Each pod needs an identity.** The proxy authenticates as the pod's Google service account,
which needs `roles/cloudsql.client` — so every `serviceAccount.annotations` block comes
into play, including `brain.serviceAccount.annotations`. Give the brain an account of its
own rather than the control plane's, which carries KMS decrypt it has no business holding.
[`deploy/gcp/`](../../gcp/) creates every account and its Workload Identity binding,
and [docs/deploy-gcp.md](../../../docs/deploy-gcp.md) documents the simpler alternative:
a Pod reaching the private IP directly with `sslmode=require`, no sidecar and no Google
identity, trading certificate verification and IAM authorization for having nothing to set
up.

It renders as a **native sidecar** — an `initContainer` with `restartPolicy: Always` — with
a startup probe on the proxy's own health endpoint, so the socket is listening before the
process that dials it starts. That needs **Kubernetes >= 1.29**; older clusters fail the
render. So do a missing `instanceConnectionName`, one of the wrong shape, and the bundled
Postgres left enabled alongside it.

The shape check is exactly this: **three or four non-empty colon-separated segments** —
`PROJECT:REGION:INSTANCE`, or `DOMAIN:PROJECT:REGION:INSTANCE` for a legacy domain-scoped
project. It refuses an address such as `10.1.2.3` or `db.internal:5432`, and a name with an
empty part; it does not look inside the segments — deliberately, because encoding Google's
own naming rules in a template would refuse a valid name the day Google widens one.

**A well-formed name that names nothing therefore renders**, and the proxy will not object:
it binds its listener and reports itself up without dialing, and none of its three health
endpoints dials either — `/readiness` included, whatever Google's example manifest says about
it.

What catches it is the **application**, once `database-url` names the proxy's loopback
socket: the platform pings the database before serving and exits non-zero when that fails, so
the pods crash-loop, never go Ready, and `helm upgrade --wait --atomic` rolls the release
back. A wrong instance does not deploy green. What it does is deploy *confusingly* —
application containers unable to reach Postgres, and the work of tracing that back to a proxy
pointed at an instance that does not exist.

`cloudSQLProxy.connectionTest=true` moves that check into the proxy, where the error names
the instance. It passes `--run-connection-test`, so the proxy dials before reporting up and
an unreachable instance exits the sidecar before the application container starts at all.

Its real value is the window where the proxy is enabled but the DSN does **not** route
through it yet — the deliberate first step of a cutover, where the proxy runs unused. Nothing
exercises it there, so a wrong connection name stays invisible until the DSN moves, by which
time the change that broke it is no longer the change being deployed.

Off by default, because for a DSN already routing through the proxy it mostly duplicates the
application's own check a second earlier. Two cautions: it is a **boolean** — pass it with
`--set`, never `--set-string`, since Helm reads the non-empty string `"false"` as true — and
it runs inside the startupProbe's budget, so a dial that *hangs* rather than refusing can be
killed by the probe first, showing a CrashLoopBackOff instead of the proxy's own
`Connection test failed` (#493).

## Credential cipher (OpenBao)

`openbao.enabled=true` (default) runs a single-replica in-cluster OpenBao whose
**transit** engine encrypts vault credential material
(docs/plan/12_vaults-credentials.md): ciphertext lives in Postgres, only the key
material lives in OpenBao's storage. The StatefulSet self-initializes — an init
sidecar performs `bao operator init` on first boot (root token and recovery keys
land on the data PVC, a documented dev-grade convenience), mounts transit, and
mints the transit-scoped periodic token the controlplane and executor
authenticate with (`openbao.platformToken`). `openbao.staticSealKey` (base64 of
exactly 32 random bytes) drives the KMS-free static auto-unseal; changing it
after first boot bricks the instance.

**Back up in pairs, restore in order:** a Postgres backup restores ciphertext
that only the matching transit key can open — back up OpenBao's storage
alongside Postgres **and preserve `openbao.staticSealKey`** (it lives in your
values/Secret, not on the PVC, and a restored instance cannot unseal without
the exact key it was sealed with), restore OpenBao first, and treat losing the
transit key as losing every secret encrypted under it (credential metadata
survives; secrets must be re-entered). See docs/self-hosted-security.md.

**For production, point at your own OpenBao/Vault** — any endpoint speaking the
Vault-compatible transit HTTP API:

```bash
--set openbao.enabled=false \
--set externalOpenBao.address='https://bao.internal:8200' \
--set externalOpenBao.token='<transit-scoped token>'
```

The token needs `update` on `transit/encrypt/<transitKey>` and
`transit/decrypt/<transitKey>`, plus `create`/`read`/`update` on
`transit/keys/<transitKey>` (the platform POSTs that path at startup to ensure
the key exists — an update once the key does), mirroring the bundled init
policy.

With the bundled instance disabled and no `externalOpenBao.address`, setting
`localCipher.masterKey` (base64, 32 bytes) selects the AES-256-GCM local cipher —
minimal deployments only. Leaving all four unset deploys without a cipher only with
`modelgateway.enabled=false`, which the gateway needs: the platform then runs with
vault credential storage unavailable.

### Google Cloud KMS (`gcpKMS.keyName`)

On GCP, set `openbao.enabled=false` and `gcpKMS.keyName` to a full CryptoKey
resource name — `projects/P/locations/L/keyRings/R/cryptoKeys/K` — and the
platform seals credential material through Cloud KMS. This is the one cipher
option that puts **no key material in the release**: KMS needs a key name, which
is not a secret, and an identity, which is an annotation.

That identity is the half the chart cannot supply for you. Authentication is
Application Default Credentials, which on GKE means Workload Identity, which
means binding a Google service account holding
`roles/cloudkms.cryptoKeyEncrypterDecrypter` on the key to the two Kubernetes
ServiceAccounts that hold a cipher:

```
--set openbao.enabled=false \
--set gcpKMS.keyName='projects/my-project/locations/us-central1/keyRings/map/cryptoKeys/credentials' \
--set 'controlplane.serviceAccount.annotations.iam\.gke\.io/gcp-service-account=map-kms@my-project.iam.gserviceaccount.com' \
--set 'executor.serviceAccount.annotations.iam\.gke\.io/gcp-service-account=map-kms@my-project.iam.gserviceaccount.com'
```

and, on the Google side, granting those two Kubernetes ServiceAccounts the right
to impersonate it. **Use the names the chart actually created** — they are
`<fullname>-controlplane` and `<fullname>-executor`, where `<fullname>` is the
release name only when it already contains the chart name and `RELEASE-CHARTNAME`
otherwise, so `helm install map ...` yields
`map-managed-agent-platform-controlplane`. Read them off the cluster rather than
constructing them:

```
# Select by THIS release's instance label, never by a name suffix: a namespace
# holding another release — or any unrelated ServiceAccount ending in
# -controlplane — would otherwise be granted the right to impersonate the KMS
# identity and inherit its key permissions.
kubectl get sa -n NAMESPACE \
  -l app.kubernetes.io/instance=RELEASE \
  -o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}'   # confirm the two names

for ksa in $(kubectl get sa -n NAMESPACE -l app.kubernetes.io/instance=RELEASE \
               -o jsonpath='{range .items[*]}{.metadata.name}{"\n"}{end}'); do
  gcloud iam service-accounts add-iam-policy-binding map-kms@my-project.iam.gserviceaccount.com \
    --role roles/iam.workloadIdentityUser \
    --member "serviceAccount:my-project.svc.id.goog[NAMESPACE/$ksa]"
done
```

**Both need `roles/cloudkms.cryptoKeyEncrypterDecrypter`.** The control plane
encrypts on write and decrypts for `mcp_oauth_validate`. The executor decrypts
too, in two places: a `github_repository` clone opens the resource's sealed
authorization token, and an MCP dial resolves a vault's bearer credential.
Egress substitution is the one that stays control-plane side, at the
gate-config endpoint.

```
gcloud kms keys add-iam-policy-binding credentials \
  --keyring map --location us-central1 \
  --member serviceAccount:map-kms@my-project.iam.gserviceaccount.com \
  --role roles/cloudkms.cryptoKeyEncrypterDecrypter
```

`roles/cloudkms.cryptoKeyEncrypter` on the executor is the shape to avoid, and
it is quiet about it: the cipher's startup probe only encrypts, so the pods go
Ready and the install is green. The failures arrive per session — a clone ends
in `session.error` `github_repository_clone_error` with reason `internal`, and
a vault-credentialed MCP server reads as an authentication failure.

The brain never gets the key name: it holds no cipher, so on KMS grounds it has
no reason to hold the identity either. It does have a **ServiceAccount** of its
own, for reasons that have nothing to do with KMS — reading the blob bucket
(`gcsObjectStorage`, #240) and the Cloud SQL Auth Proxy below — and keeping that
account separate is what stops the two from merging. **Do not annotate the
brain's KSA onto the KMS account above**: if you do, the brain inherits that
account's KMS decrypt, which is precisely the privilege it has no use for. Point
it at its own Google service account, the one carrying
`roles/storage.objectViewer` on the bucket and `roles/cloudsql.client` — and no
cipher role. It is also why each component has a ServiceAccount rather than falling
back to the namespace's `default` — annotating `default` would hand one Google
identity to every pod in the namespace that also defaults.

Two refusals are worth knowing before you deploy. A **CryptoKeyVersion** name
(`.../cryptoKeys/K/cryptoKeyVersions/1`) fails the render: `Encrypt` accepts one
where `Decrypt` refuses it, so a release configured with a version would seal
credentials it could never unseal. And Cloud KMS's raw `Encrypt` bounds
plaintext where OpenBao's transit engine does not — so a vault credential whose
sealed secrets exceed the bound is answered with a `400` naming the limit where
another cipher would have stored it
([docs/DIVERGENCES.md](../../../docs/DIVERGENCES.md)).

That bound depends on the key you point at, which is why the platform reads it
from the key at startup rather than assuming: **65536 bytes** for a
software-protected key, but only **8192** for an HSM one, where the service
bounds plaintext plus AAD together. Nothing in a resource name says which you
have. Real credential material — OAuth and bearer tokens, environment-variable
values — sits orders of magnitude below either.

## Single sign-on and roles (`identity.*`, `casdoor.*`)

Human login uses OIDC, a trusted proxy or development-only passwords. The control plane and
gateway administration use browser sessions with stored `user`, `developer` and `admin` roles.
Resource reads require developer; no read-only role exists.
The `identity` block configures the control plane's login provider.
The gateway receives only the mode and session configuration, not IdP credentials.
`casdoor.enabled` deploys a bundled provider for clusters that have none.

Choose a native login mode and `console.publicOrigin` explicitly. Empty or disabled
identity is rejected. Browser sessions use the member's current role; owned public
API keys use their owner's current role. Unowned keys retained by earlier revisions
must be replaced before upgrading; see [the upgrade procedure](../../../docs/UPGRADING_PLAN69.md).
Workers continue to use environment keys.

```bash
# Any compliant provider — Keycloak, Entra ID, Cognito, accounts.google.com.
--set identity.mode=oidc \
--set identity.oidc.issuer=https://idp.example.com/realms/platform \
--set-string "identity.oidc.audience=$CLIENT_ID" \
--set-string "identity.oidc.clientId=$CLIENT_ID" \
--set-string "console.publicOrigin=$CONSOLE_ORIGIN" \
--set 'identity.roleMap.platform-admins=admin' \
--set 'identity.roleMap.platform-devs=developer'
```

`identity.roleMap` is written as a **map** — claim value to role — and the chart
encodes it into the flat `value=role,...` the verifier parses; a claim value or
role containing `,` or `=` fails the render, because it would encode as a
different, still-valid map. The map is **optional** in both IdP modes. Native IdP
sign-in applies it; cookie lookup never replays it.
A match sets the stored role, a former match now absent
resets to user, and a never-mapped person keeps the stored role. First unmatched
sign-in gets user, which reaches auth/session routes and setup redemption, not resources.
Legacy viewer entries mean user and lose read access; map readers to developer.
Older unexpired tokens can reapply their old mapped role. Deactivated principals
are refused regardless of mapping.

Without an admin-granting map, a never-bootstrapped install delivers a one-hour
setup code in a restricted local file. Logs show only its path and expiry.
Retrieve it from that specific control-plane pod and redeem it promptly; see
[the security guide](../../../docs/self-hosted-security.md#9-single-sign-on-and-the-bundled-identity-provider)
for retrieval, recovery and local-reader risks. Later demotion never reopens setup.

`identity.claims.roles` names the claim those values come from (default `roles`),
and **how you spell that name decides how it is read**:

| Configured name | Read as |
|---|---|
| `roles` — no dot | one top-level claim |
| `https://corp.example/roles` — URI-shaped | one top-level claim, dots and all (the namespaced convention Auth0 requires, and Okta and Entra use) |
| `resource_access.console.roles` — any other dotted name | a path, walked segment by segment (the Keycloak shape) |

The reading is fixed by your configured name before any token is seen, never
inferred from the token — so a user who can place a flat claim literally named
`resource_access.console.roles` on themselves cannot use it to outrank the real
nested claim and grant themselves a role.

Everything else the platform refuses, it refuses at **startup** and by variable
name — an unreachable issuer, a malformed pair, or an unknown role. Required
issuer, audience and key-set settings are unchanged. Both URLs must be `https`:
the verifier requires an https key set and
its dial guard refuses loopback, so a plain-HTTP provider cannot be wired to this
platform at all, and the control plane must be able to reach the issuer from
inside the cluster with a certificate its image's trust store already accepts.

Behind a cloud vendor's authenticating proxy, use `trusted_proxy` instead — the
shipped preset is Google's IAP, which supplies the header, issuer, key set and
algorithms itself and takes only the backend-service audience:

```bash
--set identity.mode=trusted_proxy \
--set-string "console.publicOrigin=$CONSOLE_ORIGIN" \
--set identity.proxy.preset=gcp-iap \
--set identity.proxy.audience=/projects/123456789/global/backendServices/987654321
```

### The bundled provider (`casdoor.enabled`, default `false`)

For the private cluster with no cloud IdP — the deployment this project exists
for — `casdoor.enabled=true` renders a pinned Casdoor from **first-party**
templates: a Deployment, a **ClusterIP** Service, two Secrets — one holding its
DSN, one holding its seed — an Ingress, and a NetworkPolicy. First-party rather
than the upstream `casdoor-helm` subchart, whose QA shipped a release that
ignored its Postgres values and silently fell back to SQLite. Owning the
templates means owning their lifecycle — image tag, database, seed, CVE tracking.

```bash
--set casdoor.enabled=true \
--set casdoor.ingress.host=idp.example.com \
--set casdoor.ingress.tls.secretName=idp-tls \
--set casdoor.adminPassword=$(openssl rand -hex 24) \
--set casdoor.console.clientSecret=$(openssl rand -hex 24) \
--set 'casdoor.console.redirectURIs[0]=https://console.example.com/api/auth/callback' \
--set console.enabled=true \
--set console.publicOrigin=https://console.example.com \
--set identity.oidc.clientId=map-console \
--set identity.mode=oidc \
--set identity.oidc.issuer=https://idp.example.com \
--set identity.oidc.audience=map-console \
--set identity.claims.roles=groups \
--set 'identity.roleMap.map/platform-admins=admin' \
--set 'identity.roleMap.map/platform-devs=developer' \
--set 'identity.roleMap.map/platform-read=user'
```

Four of those values are load-bearing in ways a plausible guess gets backwards,
each measured against a running 3.152.0 rather than read off its structs:

- **`identity.claims.roles` is `groups`, not `roles`.** Casdoor's `roles` claim
  carries role **objects**, and the platform collects only string values out of a
  claim. Mapping `roles` leaves new principals at user, which reads nothing.
  `groups` arrives as strings spelled `organization/name`, which is
  why the map keys carry the seeded organization, `map`.
- **The audience is the application's client id**, because that is what Casdoor
  puts in `aud`.
- **The issuer is `https://` + `casdoor.ingress.host`, byte for byte**, because
  the chart configures that as Casdoor's `origin` and Casdoor stamps it into
  every token as `iss`, which the verifier compares exactly.
- **The host must be served over HTTPS**, by `tls.secretName` or by the
  controller's own default certificate, for the reason above.

The last two are the pair the chart owns both sides of, so a mismatch on either
**fails the render** rather than leaving every login to end in the same uniform
401 a forged token gets. So do a missing `casdoor.ingress.host`, `adminPassword`,
`console.clientSecret`, `console.clientId` or `console.redirectURIs`; any of those
credentials written unquoted, so YAML read it as a number or a bool; and a missing
`casdoor.database.dataSourceName` when the bundled Postgres is off.

**Hardened by default**, because of CERT/CC VU#780781 — nine Casdoor CVEs, no
vendor statement and no named fixed version:

- The image is **pinned** (`casbin/casdoor:3.152.0`) past the release that
  silently fixed the worst of them, and bumping it is a deliberate change.
- The seed configures **zero upstream providers** (the binding path two
  9.1-severity ones live on), **one populated organization** beside Casdoor's own
  `built-in` (which voids the cross-org escalation), **no self-service signup**,
  and a grant list **without token exchange** (CVE-2026-9097, 9.8).
- The **Ingress refuses the SAML and CAS surfaces** — `/api/acs`,
  `/api/get-saml-login`, `/api/saml/metadata`, `/api/saml/redirect`, `/cas` — by
  routing them to a Service with no endpoints. They cannot be turned off in
  Casdoor: its router registers them whatever is configured, and one process
  serves the API and the login UI from one port, so "keep it internal" is not
  available as a control. CI reads that path list out of the compose proxy's
  config, so the two enforcement points cannot drift.
- The **NetworkPolicy admits pod ingress only from the ingress controller**,
  which is what makes those refusals a control rather than advice — reach the pod
  another way and they are simply not on the path. Its default peer names the
  namespace `ingress-nginx`; point `casdoor.networkPolicy.from` at your own
  controller, or set `enabled: false` if your CNI does not enforce policy.

Two operational facts worth knowing before you turn it on. **The chart owns
Casdoor's own administrator**: `casdoor.adminPassword` replaces the documented
default `123` on the `built-in/admin` account, which Casdoor creates itself
before reading the seed — that account is a Casdoor global administrator, so
treat the value as a bootstrap credential and rotate it by changing your values
and upgrading — **not** at first login, because the seed restores this account on
the next restart and a password changed in the UI would quietly come back. It
rides the seed Secret in plaintext (Casdoor hashes it on ingest and the plaintext
never reaches its database), next to `console.clientSecret`, which is there on the
same terms — anyone who can read this release's Secrets can read both. And **the seed is re-applied on every restart**, which is the only
setting under which it can own that password: entities the seed names — the
organization, the `map-console` application, the three groups, that account — are
restored from your values on each boot, so change them in values rather than in
the admin UI. Accounts you create for your people are not named by the seed and
survive.

The three groups the seed creates — `map/platform-admins`, `map/platform-devs`,
`map/platform-read` — are what `identity.roleMap` keys on. Create your operators
in the `map` organization and put each in one of them; the compose bundle's three
demo accounts are deliberately **not** seeded here, since they carry documented
passwords and this IdP is published. `platform-read` keeps its legacy group name;
the example maps it to user, which cannot read. Use developer for readers.

## Security notes

- **Sandbox Pod network isolation.** The sandbox namespace separates Pod permissions.
  Apply any sandbox network policy in that namespace. `executor.gateImage` is
  required. Every cloud session (`limited` and `unrestricted`, with or without
  vaults) gets an egress gate sidecar. It enforces `allowed_hosts` plus
  whatever `allow_mcp_servers` and `allow_package_managers` open on `limited` sessions, and
  enforces the address floor (`dialguard.IPAllowed` — blocking cloud metadata / link-local,
  loopback, unspecified, multicast, and IPv6 transition targets) on `unrestricted` sessions
  too. Because `dialguard.IPAllowed` deliberately admits RFC 1918 addresses for on-prem /
  in-VPC operation and the chart ships **no NetworkPolicy**, an `unrestricted` session can
  still reach RFC 1918 in-cluster services unless you apply a NetworkPolicy denying sandbox
  Pods (label `app.kubernetes.io/part-of: managed-agent-platform` is **not** set on them;
  select by the provider's `dev.opensdlc.managed-agent-platform.session-id` label) egress
  to the control-plane and Postgres Services, or use `networking.type: limited`.
- **Pod Security Admission.** The gate needs `NET_ADMIN` to install its firewall.
  A namespace enforcing `baseline` or `restricted` rejects every sandbox Pod.

## Managing your own Secret

To keep credentials out of Helm values, pre-create a Secret with keys
`database-url`, and `model-providers.json` with `modelgateway.enabled=false` (plus the
`blob-*` keys for object storage and, for the credential cipher if used, the
`secrets-backend` key plus that backend's own — `bao-*` for OpenBao, `secrets-*`
for the local cipher, `gcpkms-key-name` for Cloud KMS), then set
`existingSecret=<name>`. In
this mode the chart creates no Secret and does not manage in-cluster backing
services (`postgresql.enabled`, `minio.enabled`, and `openbao.enabled` must be
false).

## Observability

Set `otlp.endpoint` (OTLP/gRPC) to ship traces, metrics, and logs from every
process; `otlp.insecure=true` to export without TLS.

## Values

[`values.yaml`](./values.yaml) documents every key beside the key itself — what it
does, whether it is REQUIRED, what it conflicts with, and what it costs to get
wrong. It is the reference; this section is only the shape of the decisions it
asks you to make.

Four decisions. The database and native identity are mandatory. Object storage
and the credential cipher can be omitted under the conditions below:

| Decision | Options | Choosing none | If you pick two |
|---|---|---|---|
| Database | bundled Postgres · `externalDatabase.url` | not an option | `postgresql.enabled` **wins silently** — the external URL is only read when it is false |
| Object storage | bundled MinIO · any S3-compatible endpoint · `gcsObjectStorage` (Google Cloud Storage natively) | supported: no `blob-*` keys, and the features that need object storage are unavailable | the render **fails**, naming the pair |
| Credential cipher | bundled OpenBao · an external one · `gcpKMS.keyName` · `localCipher.masterKey` | supported with `modelgateway.enabled=false`: no `secrets-*` keys, and vault credential storage is unavailable; with the gateway on, the render fails | the render **fails**, naming the pair |
| Identity | `identity.mode=oidc` · `identity.mode=trusted_proxy` · development-only `identity.mode=password` — with the bundled Casdoor as an optional IdP | not an option; also requires `console.publicOrigin` | not expressible: `mode` is one string |

The Cloud SQL Auth Proxy (`cloudSQLProxy.*`) is not a third database option but a
transport for the **external** one. It is incompatible with `postgresql.enabled`
and the render says so, because one `database-url` cannot name both the bundled
Postgres and the proxy's loopback socket — so enabling it means
`postgresql.enabled=false` plus a DSN through `externalDatabase.url` or
`existingSecret`. Being a native sidecar, it also needs Kubernetes ≥ 1.29.

The Google-native backends authenticate with **Workload Identity**, which is a
ServiceAccount annotation and no key material: `gcsObjectStorage` needs that
annotation on the controlplane, brain and executor, the three that reach object
storage, while `gcpKMS` needs it on the controlplane, executor and model gateway.

Four things worth understanding before you turn them on:

- **Test the runtime with the gate.** `sandboxRuntimeClass.name` applies to the
  entire Pod. [GKE Sandbox](../../../docs/deploy-gcp.md#gvisor) cannot install
  the gate's firewall, so cloud sandboxes cannot start on that runtime.
- **Sandbox Pods are not the executor's Pod.** `sandboxPlacement.*` places the
  per-session sandboxes; `executor.nodeSelector`/`.tolerations` place the executor
  Deployment. A dedicated, tainted sandbox node pool needs both, aimed at different
  pools. The executor validates these at startup against the API server's own
  rules, but it cannot know whether your cluster enables the alpha
  `TaintTolerationComparisonOperators` gate — so the `Lt`/`Gt` toleration operators
  are accepted here and refused at pod-create by any cluster (GKE included) that
  has it off.
- **Two limits the sandbox backends do not share.** There is no per-pod pids knob
  in this chart, because Kubernetes has none — it is the kubelet's `podPidsLimit`,
  set on the nodes, where the Docker backend caps pids per container.
  `ephemeralStorageBytes` is the asymmetry pointing the other way, and Kubernetes
  enforces it by **evicting the pod** rather than failing the write, so a cap set
  too low ends sessions mid-call
  ([docs/DIVERGENCES.md](../../../docs/DIVERGENCES.md),
  [docs/self-hosted-security.md](../../../docs/self-hosted-security.md) §3).
- **There is no single spelling for turning a `sandboxHardening` knob off.** Numeric caps
  take `0`, `capDrop` takes `none`, `readOnlyRootfs` takes `false` or empty — and
  `runAsUser` takes **empty only**, because `0` there is a valid uid meaning **root**.
  That last one is the one to remember: every other wrong value fails executor startup,
  while `runAsUser: 0` succeeds and quietly gives every sandbox a root process.
  `values.yaml` carries the per-field table beside the keys.

Nothing here is auto-generated: every secret-shaped value you must supply yourself —
`postgresql.password`, the MinIO pair (`minio.rootUser` /
`minio.rootPassword`, whose password needs at least 8 characters, and which the
**default** object-storage option requires), the OpenBao pair, and the Casdoor pair.
The chart refuses to render without one rather than inventing a credential you did
not choose.

