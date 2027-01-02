# Self-hosted security: the shared-responsibility model

Self-hosting inverts the usual SaaS security split. In a hosted product the
vendor owns almost the entire perimeter; here **you run every process and own
the infrastructure they run on**, so most of the perimeter is yours. This
document draws the line precisely: what the platform enforces in code — behaviour
you get for free the moment you deploy — versus what you, the operator, must
configure to run it safely in production.

It is scoped to a self-hosted deployment of this platform. It is a *deployment
security model*, not a vulnerability-disclosure policy, and not a substitute for
your own threat model. Where the platform does **not** yet enforce something this
model would ideally own, this document says so plainly and links the tracking
issue, rather than implying coverage that does not exist. The design-level
invariants it builds on are stated in
[docs/ARCHITECTURE.md → Security invariants](./ARCHITECTURE.md#security-invariants);
deliberate divergences from the reference are in
[docs/DIVERGENCES.md](./DIVERGENCES.md).

## The split at a glance

| Concern | Platform enforces (in code) | You (the operator) own |
|---|---|---|
| **Sandbox image** | Requires `/bin/bash` + a POSIX userland — bash 4.0 or newer for the `bash` tool and `glob` — and wants a `stat` accepting `-c`; pulls the image you name | Building and pinning a hardened, minimal image; keeping it patched |
| **Resource limits** | **By default** caps every sandbox at 2 CPUs (`SANDBOX_CPU_MILLIS`) and every **Docker** sandbox at 512 processes (`SANDBOX_PIDS_LIMIT`); an optional memory cap, plus an optional **Kubernetes-only** disk cap (`SANDBOX_EPHEMERAL_STORAGE_BYTES`, enforced by evicting the pod). The gap runs both ways: Kubernetes has no per-pod process limit to set, so `SANDBOX_PIDS_LIMIT` does nothing there, and whether a Docker daemon enforces a disk quota depends on its storage driver, so the disk cap does nothing there rather than sometimes-nothing | Tuning the caps; on Kubernetes, the kubelet's `podPidsLimit`; on Docker, bounding the disk at the host |
| **Non-root execution** | Runs the image's default user, or the uid `SANDBOX_RUN_AS_USER` names | Shipping an image whose default user is unprivileged, and whose workdir that user can reach |
| **Linux capabilities** | **By default** drops `NET_RAW`/`SETUID`/`SETGID` from every sandbox and forbids privilege escalation (`SANDBOX_CAP_DROP`, `ALL` accepted); a **gated** sandbox drops those three whatever the config says — only the gate gets `NET_ADMIN` in cloud sandboxes | Widening or narrowing the drop set; AppArmor/SELinux profiles |
| **Syscall filtering** | On **Kubernetes**, sets `seccompProfile: RuntimeDefault` on every sandbox pod, always — covering the sandbox container and its gate sidecar. Not configurable, and it is the runtime's own curated filter, not one the platform authors. Docker containers already receive their runtime's default | Not disabling it out of band (a node whose runtime has no default profile refuses the pod); AppArmor/SELinux, which are still yours |
| **Read-only root filesystem** | Set on request (`SANDBOX_READONLY_ROOTFS`), with writable mounts arranged over every path the platform itself writes (workdir, `/workspace` where repositories mount, `/tmp`, the shell state root, the file-resource mount root) | Deciding to turn it on, and shipping an image that tolerates one |
| **Sandbox egress** | The gate checks destination addresses for every cloud session. `limited` also enforces `allowed_hosts` and its two widening flags (§5). | Firewalling or `NetworkPolicy` for sensitive destinations, including private services |
| **Runtime isolation** | Sets `runtimeClassName` on sandbox pods (`SANDBOX_K8S_RUNTIME_CLASS`; the chart's `sandboxRuntimeClass`) | Selecting a runtime that supports the gate firewall; on Docker, a daemon-level runtime or userns-remap |
| **Sandbox placement** | On **Kubernetes**, puts your `nodeSelector` and `tolerations` on every sandbox pod (`SANDBOX_K8S_NODE_SELECTOR` / `SANDBOX_K8S_TOLERATIONS`; the chart's `sandboxPlacement`), and refuses a malformed one at startup | Building the node pool, labelling and tainting it, and keeping the platform's own workloads off it |
| **Environment-key lifecycle** | Server-generated secrets, hash-only storage, one year for manual keys, workload token expiry for fleet keys, individual revocation, per-environment scope | Provisioning keys, rotation cadence, transport secrecy |
| **Management-key lifecycle** | Server-generated secrets, hash-only storage, a masked hint as the only surviving trace; a reversible `inactive` and a permanent `archived`; an expiry the caller sets and the database's clock enforces, derived and never stored; current-owner authorization on every request | Choosing an expiry at all (absent means never), one key per consumer, rotation cadence, and configuring SSO if "which human issued this" must have an answer |
| **Model / tool credentials** | Never enter the sandbox; redacted from error events | Securing the brain's provider config and any egress-time secrets |
| **Auth transport** | Hashes `x-api-key` and environment keys at rest; scopes each | Terminating TLS; keeping keys off logs and out of images |
| **Single-tenant daemon trust** | The `ours` label guards *accidents*, not a hostile co-tenant | Treating the Docker daemon / cluster as a single trust domain |
| **Mounted-repository skills** | Announces the skills in a mounted repository's `.claude/skills` to the agent, as the reference does, with no review step | Deciding which repositories and branches sessions may mount |

The rest of this document expands each row: first what the platform enforces,
then what you own.

## What the platform enforces

These hold without any operator action. They are the invariants the codebase
tests and the reference design commits to.

- **Credentials never enter the sandbox.** Model API keys live sealed in the model
  gateway's catalogue, or in the brain's provider config where it routes past the
  gateway; the sandbox — where untrusted tool commands run — never sees
  them. Provider adapters redact the credentials they were configured with (the
  API key, a `base_url` userinfo password, an auth header) out of any error that
  quotes an endpoint (`internal/provider/redact.go`), so an endpoint that echoes
  the request's auth header back cannot land the key in a `session.error` event
  (which is append-only and re-served to clients). A model's *successful* output
  is a trusted boundary and is never redacted — it is the content the session
  exists to record. Cloud sandboxes receive opaque `vltph_` placeholders
  for vault environment variables. The per-session gate substitutes values
  in admitted HTTP requests it can read, including absolute-form `https://`
  requests sent without CONNECT. It cannot substitute inside a CONNECT
  tunnel. See the
  [HTTPS and self-hosted worker limits](#reserved-seams-and-tracked-gaps).

- **Auth is scoped and hashed at rest.** Public management calls take owned keys
  as `x-api-key` or Bearer; unowned keys are refused.
  Workers carry an environment key as `Authorization: Bearer`. Both are stored as
  SHA-256 hashes, never in the clear (`internal/api/auth.go`,
  `internal/api/envauth.go`; `environment_keys.key_hash` in migration `0001`). An
  environment key resolves to exactly one environment's work queue: a worker can
  neither drive another environment's queue nor read or write another
  environment's sessions. A worker probing a session id it does not own gets the
  **same 404** as a nonexistent id (`requireEnvironmentKeyForSession`), so it
  cannot even learn that another environment's sessions exist. What the work
  queue does disclose, since 2026-09-02, is that a key is genuine: a live key
  aimed at an environment it does not cover answers **403** `permission_error`
  where a garbage bearer answers 401, because the reference answers that way on
  `/work/poll` — the one route a recording covered — and this platform matches it
  there and, by one shared scope check, on every other work route too, which is
  an extrapolation the registry records as such
  ([#78](https://github.com/OpenSDLC-Dev/managed-agent-platform/issues/78)).
  Which environments exist is still withheld — a real-but-uncovered id and a
  nonexistent one return the identical message, pinned verbatim by a test — and
  a caller holding a live key already learns it is genuine from the environment
  it does cover.

- **The sandbox is minimally privileged toward the orchestrator.** On
  Kubernetes the sandbox pod is created with `automountServiceAccountToken:
  false` — the agent's commands cannot inherit any RBAC, because the pod holds no
  ServiceAccount token; the provider drives the cluster with its own credentials,
  not the pod's (`internal/sandbox/k8s/k8s.go`). The pod uses `restartPolicy:
  Never`. Preserve this policy in admission controllers. A restarted sandbox
  container can lose its writable layer while keeping the same Pod UID.
  The [executor Role](../deploy/helm/managed-agent-platform/templates/executor-rbac.yaml)
  allows `create`, `get`, `list` and `delete` on sandbox Pods and `create` on
  `pods/exec`. The reaper lists owned Pods by label (plan 24). To check the
  namespace UID at startup, the executor can also `get` that namespace by name.
  The Role grants no namespace listing or access to other namespaces. One
  consequence to place deliberately: the ownership label is what authorizes the
  reap — `Reap` deletes every pod in the namespace carrying the session's
  label, by design (a renamed or manually recreated pod is still the session's
  to reap). Within the executor's namespace, authority to set pod labels is
  therefore authority to have a pod deleted; the namespace is a single trust
  domain, and a principal who may patch labels there but must not delete pods
  is a boundary this platform does not draw. On Docker
  the sandbox runs with `HostConfig.Init: true` so orphaned tool subprocesses are
  reaped rather than piling up as zombies (`internal/sandbox/docker/docker.go`).

- **Every cloud sandbox requires an egress gate.** The executor requires
  `CONTROLPLANE_URL` and `EXECUTOR_GATE_IMAGE` at startup. Compose and Helm
  configure both. The sandbox shares a network namespace with its
  per-session gate (on Docker a paired container the sandbox's netns joins, on
  Kubernetes a native sidecar in the sandbox pod whose startup probe blocks
  the sandbox container until the firewall is verified), egress rides the
  injected `HTTP(S)_PROXY` through it, and an iptables
  **owner-match** ruleset lets only the gate's dropped-to UID leave the
  namespace — traffic that ignores the proxy is dropped, not routed. The
  ruleset lives in a chain the gate owns (`MAP-GATE-EGRESS`), jumped to first
  from `OUTPUT`, applied by *reconciling* rather than flushing — pre-existing
  rules (a CNI's or service mesh's, in a shared Kubernetes pod netns) survive
  below the jump, where the chain's terminal verdicts make them unreachable.
  The gate checks resolved addresses in both networking modes. For `limited`
  it also checks CONNECT and plain HTTP against the host policy (§5).

- **The container is the boundary.** Tools run inside the per-session sandbox
  with no host filesystem access. The built-in file and search tools do **no**
  lexical path confinement — an absolute path or glob is accepted — because the
  container itself is the wall, and a lexical check a `bash` call could walk
  around would be theatre. This is only sound because the sandbox is genuinely
  isolated; hardening that isolation (below) is therefore load-bearing, not
  optional polish.

- **A sandbox is capped when it is created.** Every sandbox gets cgroup limits
  and capability drops at provision time, with no operator action:
  512 processes, 2 CPUs, and `NET_RAW`/`SETUID`/`SETGID` dropped with privilege
  escalation forbidden. This is not tidiness — the exec deadline kills a
  timed-out command by SIGKILLing its process *group*, so a child that calls
  `setsid` escapes the kill and outlives the deadline, and abandoning the exec's
  stream is not a kill primitive. The cgroup limits are the containment for
  exactly that process, and the cap on the process pressure a command would need
  to stall the daemon probe the deadline labels an overrun with. Every value is
  configurable (`SANDBOX_*`, §2–4 below), including off, and a malformed one
  fails startup rather than silently reverting to the default. One asymmetry:
  the process cap is Docker-only, because Kubernetes has no per-pod process
  limit ([docs/DIVERGENCES.md](./DIVERGENCES.md)).

## What you own

Self-hosting means you supply the sandbox image, run the container runtime, and
place the deployment on your network. The platform sets what it can at provision
time (§2–4 are configuration, not seams); what remains below lives at those
layers, where only you can decide it.

### 1. Sandbox image hardening

The sandbox image is **your** choice, not baked into the platform: the executor
and worker launch whatever image `EXECUTOR_IMAGE` / `WORKER_IMAGE` names, defaulting
to `debian:stable-slim` for local development (`cmd/executor/main.go`,
`cmd/worker/main.go`). The contract the platform imposes is a POSIX userland with
`/bin/bash`, and that bash **4.0 or newer** for two tools, which use what 4.0
added: the `bash` tool's shell carries its state from one call to the next
with an associative array (`declare -A`), so on bash 3.2 every call after the
first fails, and `glob` expands its pattern with `globstar`, which 3.2 does
not have — there every `glob` is a tool error naming the bash it needs.
`grep`'s scripts need only 3.2 (below). Two of the platform's scripts want GNU
coreutils, which a BusyBox userland does not provide, and neither want is new:
`glob` stamps each match with GNU `stat --printf`, so on BusyBox it is a tool
error, and the memory sync hashes a store with GNU `sha256sum -z`, so on
BusyBox its listing of a store that holds files fails. Kubernetes `read` with
`view_range` also needs `head -c`, `head -n`, `tail -n +N`, `wc -c` and
`dd iflag=fullblock` in the image.
What the image's
environment sets for a shell — an `ENV BASH_ENV` startup file, exported
functions, `SHELLOPTS` — applies to every script that runs in the sandbox,
the model's commands and the platform's own alike, so an image whose `PATH`
or options come from that file works for both — errexit (`set -e`) and an
`ERR` trap aside: the platform's scripts turn both off as they start, and the
`bash` tool's own shell turns them off before the model's first command, so
what the model runs in that shell runs without the image's errexit or `ERR`
trap, while its `nounset` and `pipefail` carry (and a `set -e` the model runs
there carries from call to call). A bash the model starts itself — `bash -c`,
a `#!/bin/bash` script — reads the startup file again, as every
non-interactive bash does, and runs under the image's errexit and `ERR` trap.
A second exception, for the platform's scripts
alone, is a set of settings that change what a glob matches, or its order.
Those scripts put bash's defaults back as they start for noglob (`set -f`),
`GLOBIGNORE`, `GLOBSORT`, privileged mode (`set -p`, in which bash keeps a
`GLOBIGNORE`'s ignore list) and the `shopt` options `dotglob`, `extglob`,
`failglob`, `globstar`, `nocaseglob` and `nullglob`. So none of these
settings changes what the outputs harvest, `glob` or the repository-skills
listing finds, while the model's commands run under what the file set. Job
control (`monitor`) is the third exception: a command's deadline is enforced
by killing its process group, and a shell with
job control forks each of its jobs into a group of its own, so both backends'
exec wrappers turn it off before the command starts, whatever `SHELLOPTS`
says, and the rest of `SHELLOPTS` carries
([#866](https://github.com/OpenSDLC-Dev/managed-agent-platform/issues/866)).
A startup file or command that turns it back on (`set -m`) takes its jobs out
of that kill's reach, as a `setsid` does. What the startup file
*prints* does not corrupt the scripts whose answers the platform parses —
a bulk write's report aside, below:
`glob` and `grep`, the outputs harvest's listing, the repository-skills
listing, the memory sync's tree hash, the package-install probe, a file mount's presence probe, a repository's presence and vacancy probes, Docker's refused-write reasons and, on
Kubernetes, every file read, an exec's exit record and liveness probe, a
refused write's reason and the checkpoint's root probe each print their
answer between a begin and an end line carrying a nonce of its own, and only
what lies between them is read. A banner on either stream, ending its line or
not, falls outside, and each script clears an `EXIT` trap the file set as its
frame closes, so the trap neither prints after the script nor replaces its
status ([#942](https://github.com/OpenSDLC-Dev/managed-agent-platform/issues/942)); the
scripts name every path whole, so a `cd` in the file moves none of them; and
errexit (`set -e`) in the file ends none of the platform's own scripts, each
of which turns it off as it starts, nor the Kubernetes exec wrapper before it
records a command's exit code, nor either backend's watchdog before it kills
a command past its deadline
([#860](https://github.com/OpenSDLC-Dev/managed-agent-platform/issues/860)).
A startup file that ends a presence probe's shell before the begin line
leaves the probe unanswered, whatever status it exits with
([#941](https://github.com/OpenSDLC-Dev/managed-agent-platform/pull/941)). A
repository's presence probe then asks through the file API. The same holds
for every platform script whose exit status is its answer
([#942](https://github.com/OpenSDLC-Dev/managed-agent-platform/issues/942)):

- a file write and a batch write's steps, on both backends;
- a file read, on Kubernetes;
- the `grep` tool's two ripgrep install steps;
- a checkpoint's restore, the package install, a repository's extraction,
  and the memory sync's removals.

Each takes its status only where one stream carries its frame
whole: stdout's, or stderr's under a flood that pushes stdout's out. Where
neither stream shows the script began, the call fails with an error that
names the image's startup, and the step fails with it: a tool call answers a
tool error; the packages are not recorded as installed; a repository lands
only where a stat then finds its checkout whole; a memory store keeps its
baseline for the next sync; and a checkpoint stays unconsumed, its restore
failing the sandbox's setup, which the work item's lease retries — without
end, on an image whose startup does this to every shell, as for any restore
that cannot succeed. A memory store whose marker read the startup ended is
neither landed nor synced that pass. A script that began and whose output was lost on
its way fails as a transport fault, which a retry can clear; a stdout the cap
cut is the startup's flood, as below. A batch refusal probe interrupted by startup leaves the extraction error intact. On
Kubernetes, an
exec's exit record whose reader the startup ended fails with an error that
names the image's startup, rather than read as no record.
The room for what the file prints is 1 MiB a stream around each script: the
cap an exec keeps of a stream, and the room a Kubernetes read keeps beside
the file. A file that prints more pushes the scripts' answers out of the
output. On Kubernetes every exec then fails, its exit record pushed out,
and so does a read once the file and the banner together pass the read's
cap and room: each tool answers such a call with an error naming the image
(and saying, of a command, that it ran), never a fault a retry would meet
again, and the package-install pass, its probe's answer pushed out,
installs nothing. A file mount the sandbox already holds is kept when its
presence probe's answer is pushed out, not re-streamed over the agent's
edits; a repository's presence, and whether its clone landed, are read from
a stat whose answer is the read exec's own exit status, so it is cloned once
and then kept. A repository mounted outside the platform's directories, its
vacancy probe's answer pushed out, is fetched, and the extraction's `rmdir`
decides whether it lands. A memory store works in neither direction: its listing pushed
out, it neither lands in the sandbox nor syncs back, logged only. On either
backend the outputs harvest, its listing pushed out, settles without a new
snapshot, as one that finds no sandbox does. A bulk write reports a failed member or directory by index on
stderr inside its frame. If a startup banner fills the output buffer, the
platform may lose the diagnostic. After a failed transfer, cleanup receives
the platform's own list of staged paths and runs as the sandbox user.
What a few scripts print is
relayed, not parsed: the package install's output, as the session error's
message; the stderr of a checkpoint's restore and of a repository's
extraction, in the error each fails with; the memory sync's removals', in the
warning when they fail; and a failed ripgrep install step's, in its tool
error. It is what the script printed inside its frame, or, of a run its
deadline stopped first, after the frame opened. Only a memory removal that
got no answer — the startup kept it from answering, or its output was lost
on its way — logs its warning with what the exec printed, banner and all.
The `bash` tool's output is the model's own command's, which the startup
file reaches as it reaches any command.
What the file *changes* still applies — a function an image exports under
the name of a command the scripts call answers for that command — and one
channel prints inside the frame, where no line can keep it out: a library an
`ENV LD_PRELOAD` or `/etc/ld.so.preload` names, printing from its constructor
in every process it loads into, the scripts' children included. The image
must do neither: a script either reaches can fail, and on Kubernetes a file
read takes a child's banner in with the file's bytes.
Both backends require `tee` and `wc` for single-file writes and `tar` for batch
delivery of skills, memory and package material. Batches use the workdir for
bookkeeping and fall back to `/tmp` if the sandbox user cannot write there.
If both directories are unavailable, the first target's directory holds the bookkeeping.
Kubernetes also requires `setsid` for command
execution and `stat -c` for reads. On Docker, preserving an existing file's
permissions requires `stat -c`.
The `grep` built-in needs no search tool from the image: it runs a
static ripgrep the executor and worker carry, which it writes to
`/tmp/.map-ripgrep/` the first time a sandbox greps. So it needs a **Linux
x86_64 or aarch64** sandbox whose `/tmp` the sandbox user can write and
**execute from** — not mounted `noexec`, which both backends' own `/tmp` mounts
under a read-only root are not, and which an install checks with an empty probe
before it carries the 5 MB binary in — and `mkdir`, `cat`, `chmod`, `mv` and
`rm` to install it, `head`, `tail` and `cat` for `head_limit` and `offset`; glibc,
musl and busybox userlands alike. Where any of that is missing, grep is a tool error
naming it, not degraded behaviour. Its scripts use no bash feature newer than
3.2.

A cloud environment's `config.packages` adds a contract of its own, and only for
the managers it names: the executor runs `apt`, `cargo`, `gem`, `go`, `npm` and
`pip` as **your** image supplies them and installs none of them, so a list naming
a manager the image does not carry is a `session.error` with reason
`manager_missing` rather than an install. The `debian:stable-slim` default
carries `apt-get` and none of the other five.

Unless a [prebuilt image](#prebuilt-package-images) matches, budget installation
time and registry access for each new sandbox, including restores. Sessions in one environment can have different network policies.
Each sandbox tracks its own installs and retries. A successful install is
reused while that sandbox and the manager's package list stay unchanged.
Changing a registry credential makes the executor try the new list again.

A package entry may embed a credential — a private registry URL such as
`pip: ["git+https://user:token@host/repo"]`, or the same nested in pip's
`name @ url` or npm's `name@url` syntax — and it is **not** put on the install's
command line. The executor lifts the credential out of the entry, writes it into
the file that manager's fetcher reads (a netrc for pip, npm and go, whose
fetches go through pip's own client or git; npm's per-host pair as well for
npm), points that one install's `HOME` at a scratch directory holding them, and
hands the manager a credential-free URL. So the credential is not in the process
argv, and on **Kubernetes** it is therefore not in the exec request the
apiserver audit log records for `pods/exec` — the exposure that reached cluster
operators, outside the session entirely. The `packages_digest` on the install's
`session.error` is taken over the credential-free entries too, so that event —
readable with an *environment* key, while the config it digests needs a
*management* key — is no longer an offline oracle for a weak credential. (The
`/tmp` sentinel inside the sandbox deliberately still digests the list as
written: that is what makes a rotated credential a changed list rather than the
same one with an exhausted retry count, and it never leaves the sandbox.)

The scratch directory is removed twice over: by the install command's own
`trap … EXIT` when the group ends of its own accord, and by the executor after
the install returns — which is the one that matters when an install **times
out**, since both backends kill it with SIGKILL to its process group and no trap
survives that. Neither survives the executor itself dying in between; the
directory then lives as long as the sandbox does.

What this does not make private is the **sandbox itself**. An install needs root,
and the agent's own tool calls run in that same sandbox as the same user, so the
credential file is exactly as readable there as the argv it replaced, for the
length of the install — the files are written `0600`, which keeps out any *other*
user the image carries but not the one the agent already is. The sandbox is one trust domain; prefer high-entropy
deploy tokens over reusable passwords, and scope them to the repository or
registry path the session needs.

Six entry shapes keep the exposure they had, unchanged rather than newly created
— **and for these the digest is not stripped either**, so both halves of the old
exposure remain: a credential in a **query parameter** (`?token=…`), which
nothing can tell from an ordinary parameter; a **transport that reads neither
file** — `ssh` takes no password from a URL at all, and `hg`, `svn` and `bzr`
authenticate from their own stores; a **manager that reads neither file**, which
is `apt`, `cargo` and `gem` (their credential stores are `auth.conf.d`,
`credentials.toml` and `~/.gem/credentials`); **one hostname the list disagrees
about**, since a netrc line matches the hostname alone, case-insensitively, and
is therefore sent to every URL in the list naming that host — so two entries
carrying different credentials would send one service the other's secret, and a
second URL naming the host with *no* credential (another port, or plain `http`)
would start receiving one it never had; a value a
**bare netrc cannot carry** — whitespace, a quote, a backslash, a `#`, a control
character (a netrc *may* be quoted, and this deliberately does not, because
Python's `netrc` module did not strip quotes before 3.11 and pip reads the file
through it: on an image shipping Python 3.10 a quoted file makes pip send the
quotes); and a userinfo **Go's URL grammar refuses** where a package manager
would not, such as an unescaped `^` or a malformed `%`. All but the first are
named in a warn line rather than left silent.

Two more costs of the `HOME` swap, for the one install that carries a
credential: the image's own `~/.netrc` and `~/.npmrc` are not read, and neither
is anything else rooted there — `~/.config/pip/pip.conf` and `$CARGO_HOME`
included — so an image that bakes a private index into pip.conf loses it for
that install; and every `HOME`-rooted cache is cold.

One shape is made worse, and it is the only one: **npm 6 and older**. That npm
sends no credential for a non-registry fetch from any `.npmrc` key (measured):
its fetcher derives auth from the configured registry and sends it only where
the host matches, so a credentialed tarball URL now authenticates with nothing
and fails where it used to succeed. npm 7 and later are unaffected, and there is
no `.npmrc` shape that restores it — an `_authToken` or `username`/`_password`
for the tarball host is exactly what npm 6 will not send. So the fallbacks are
elsewhere: publish the package to a registry npm is configured for, where npm 6
authenticates normally; upgrade npm; or keep the credential in the entry by
using a shape this pass does not lift — and accept the exec-audit exposure that
then remains.

Single-file writes create files with mode `0644`. Batch writes honor the
requested permission bits, which default to `0644`. Both backends apply the
mode explicitly so that a directory's default POSIX ACL cannot change it.
Rewriting an existing regular file preserves its mode when `stat -c %a` and
`chmod` succeed. The sandbox user owns the replacement file, including on a
non-root Docker image. Directories created for single files use the image's
umask and batch extraction sets a `022` umask. [File ownership](https://github.com/OpenSDLC-Dev/managed-agent-platform/issues/209)

A directory
the write or the batch creates inherits its parent's default ACL and takes the
ACL's bits rather than the umask's, on both backends and all the way down the tree
as the ACL propagates: measured, under `setfacl -d -m u::rwx,g::rwx,o::rwx` a
hardened `077` image gets `0777` parents, not the `0700` the umask alone would have
given. So where a default ACL is in play, set it to what you want those directories
to be; the image's umask will not answer for them.

For production, build a minimal, pinned image: only the interpreters and tools
your agents actually need, a non-root default user (below), no build toolchain or
package manager left in the final layer, and a patch cadence you control. The
platform will pull and run exactly what you specify — its security is your
responsibility.

#### Prebuilt package images

To reuse a Cloud environment's packages across sessions, build a dedicated
image from your pinned sandbox base. Install every package in each nonempty list.
Keep credentials, logs, workspace files and package sentinels out of every
layer. The executor trusts the contents of the image. It never builds or
pushes images and never shares a session's writable layer.

1. Upgrade all executors before enabling this option. Pin `EXECUTOR_IMAGE`
   to the base image by digest. Changing the base uses the usual
   [image rollout procedure](#rolling-out-a-change-to-any-of-this).
2. Save the active environment's GET response as `environment.json`.
   Treat it as sensitive. Using the same base as the executor, run
   `EXECUTOR_IMAGE="$BASE" /executor package-image-key < environment.json`
   in the platform image. The command reads stdin offline and prints one key.
3. Set `EXECUTOR_PACKAGE_IMAGES` on every executor to
   `$KEY=$PREBUILT`, substituting the printed key and a pullable image
   reference such as `registry.example.org/team/tools@sha256:<digest>`.
   Separate additional pairs with commas. Each image must have a different
   digest from the base. Leave the setting empty to disable new selections.

The key covers the environment ID, the session's network policy, the base
digest and the six ordered package lists. Recompute it after a change.
An older session can retain its original policy. npm registry aliases such as
`cli@npm:@org/tool@^2` count as written, including the alias and selector.
URL sources and npm Git shortcuts such as `gist:` and `owner/repo` use
ordinary installation. A missing mapping or unavailable package image also
uses the base and its normal installer. That path needs the package managers,
a root user and a writable root filesystem.

Keep the same pinned base when removing or replacing a mapping. Existing
workspaces keep their files and use the regular installer for changed package
lists. New sandboxes, including checkpoint restores, select from the current
mappings.

Older executors cannot adopt prepared sandboxes after a downgrade. Remove
the mappings and finish those sessions on the current version. To keep an
active workspace, back it up before idle reaping. Checkpoint recovery
requires object storage, a positive `EXECUTOR_SANDBOX_IDLE_TTL` and readable
files within `EXECUTOR_CHECKPOINT_MAX_BYTES`. A sandbox can disappear
without a checkpoint if files are unreadable or over budget. Before
downgrading, verify a `ready` entry in `session_checkpoints` and a readable
checkpoint object for each workspace to restore. Otherwise keep the current
executor until the affected sessions have finished.

### 2. Non-root execution

The sandbox runs as **your image's default user** unless you name a uid:
`SANDBOX_RUN_AS_USER=10001` sets it on both backends (Docker's container `User`,
Kubernetes' `securityContext.runAsUser`). It is numeric because that is all both
backends can express — a Kubernetes securityContext takes no user name.
`debian:stable-slim` defaults to root; a hardened image does not have to.

A [prebuilt package image](#prebuilt-package-images) can supply packages to
a non-root sandbox. Make the workspace and other writable directories
accessible to the configured uid. If the executor needs to install packages
at runtime, it records `session.error` with reason `sandbox_not_root` and
skips all managers. The session continues. Invalid entries also report
`invalid`.

Docker and Kubernetes stage files, rename them and clean up with the configured
sandbox user's credentials. Directory permissions apply when the bytes are first
written. A refused write leaves a protected directory untouched. On a gated
Docker sandbox, file execs also pass the same UID admission check as commands.
[Docker write permissions](https://github.com/OpenSDLC-Dev/managed-agent-platform/issues/863)

The catch is the **workdir**. The container's entrypoint runs `mkdir -p
<workdir>` as whatever user the container runs as, and a uid the image did not
plan for usually cannot create a directory at the root of the filesystem — so the
sandbox dies at startup. Two ways out, and the first is still the better one:

- **Ship the workdir in the image**, owned by an unprivileged default user (a
  `USER 10001` layer plus a `chown`ed `/workspace`). This is the one hardening
  dimension you can fully own through the image alone, with no platform
  configuration at all — so do it.
- **Turn on the read-only root filesystem** (§4) alongside the uid. It mounts
  writable space over the workdir, so the directory exists whatever the uid.
  On Kubernetes the kubelet creates that `emptyDir` world-writable, so the uid
  can write it too; on Docker the mount is an anonymous volume, which inherits
  the image directory's ownership when the image ships one and is otherwise
  root-owned — so on **Docker the image still decides** whether a non-root uid
  can write the workdir.

### 3. Capability drops and cgroup limits

The platform drops capabilities from **every** sandbox, not only a gated one:
`NET_RAW`, `SETUID` and `SETGID` by default, with privilege escalation forbidden
alongside them (Docker `no-new-privileges`, Kubernetes
`allowPrivilegeEscalation: false`) so a setuid binary cannot hand a dropped
capability straight back. `SANDBOX_CAP_DROP` changes the set: a comma-separated
list of bare capability names, `ALL` to drop everything, `none` to drop nothing
and run with the runtime's default set. A name that is not a Linux capability
fails the executor's (or worker's) startup rather than every container create, so
a typo is a process that will not start, not a deployment that starts and cannot
provision a session.

What the default costs, so it is not a surprise: a tool that changes uid loses
the ability. `apt-get` is the one worth knowing — it drops its download methods
to `_apt`, and under the default set that drop fails outright (`setgroups 65534
failed`, `Method http has died unexpectedly`) rather than warning and continuing
as root. The platform's own `config.packages` install (plan 40) therefore runs
both `apt-get` calls with `-o APT::Sandbox::User=root`; an agent that runs
`apt-get` itself in a `bash` tool needs the same option. `su` and `sudo` fail
outright.

A **gated** sandbox (plan 12) drops those same three whatever `SANDBOX_CAP_DROP`
says — they are what keeps a tool from crafting raw packets past the gate's
owner-match firewall or becoming the gate's UID *at runtime*, so they are not
configurable away. Docker and Kubernetes also check the actual user before
starting image code and before executing sandbox commands. The gate image
supplies a static launcher in a read-only sandbox mount at
`/map-sandbox-guard`. Keep the workdir outside that mount.
UID 65532 is reserved for the gate. A gated image whose
numeric or named `USER` resolves to it fails provisioning. Choose a different
image user or set `SANDBOX_RUN_AS_USER` to a UID that can use the image and
workdir.

For gated sandboxes, Docker replaces the image's `HEALTHCHECK` with the
platform's identity check. Kubernetes runs that check as a startup probe.
Set `EXECUTOR_GATE_IMAGE` to the matching gate image.
During rollout, drain and recreate old gated sandboxes and any gate left alone
for a session. An executor refuses to adopt a workspace created without the
launcher and preserves its files.
Only the gate gets `NET_ADMIN` in a cloud sandbox. It installs the firewall
and then drops privileges.

Alongside the drops, cgroup limits — the containment for a process that escaped
the exec deadline's process-group kill:

| Variable | Default | Docker | Kubernetes |
|---|---|---|---|
| `SANDBOX_PIDS_LIMIT` | `512` | `HostConfig.PidsLimit` | **not expressible** — see below |
| `SANDBOX_CPU_MILLIS` | `2000` (2 CPUs) | `HostConfig.NanoCpus` | `resources.limits.cpu`, with a 100m request so a limit does not become a per-pod reservation |
| `SANDBOX_MEMORY_BYTES` | off | `HostConfig.Memory` | `resources.limits.memory` (request = limit) |
| `SANDBOX_EPHEMERAL_STORAGE_BYTES` | off | **ignored** — storage-driver dependent, see below | `resources.limits.ephemeral-storage` (request = limit) |

`0` turns one off. A malformed value fails executor/worker startup rather than
falling back to the default — a deployment that meant to cap a sandbox must not
run believing it had.

One row there is not a cgroup limit despite the heading, and behaves unlike the
rest. `SANDBOX_EPHEMERAL_STORAGE_BYTES` caps the node-local disk a sandbox may
consume — its writable layer and every `emptyDir` mounted over it — and
Kubernetes enforces it by **eviction**, not by refusing the write: a tool that
fills the disk does not get `ENOSPC`, the kubelet notices the pod is over its
allowance and kills the whole pod, ending the session's sandbox mid-call.

It enforces it only where it can measure it, which is a property of your nodes
rather than of this setting. The kubelet measures local ephemeral storage on the
three node layouts it supports — a single filesystem, a separate runtime
filesystem, or a split image filesystem — and on any other layout it *"does not
apply resource limits for ephemeral local storage"*: the pod accepts the fields
and can exceed them without ever being evicted. Check your nodes' layout before
treating this as a bound. What still fires there is node-pressure eviction — a node short
on local storage stops accepting new pods and the kubelet starts terminating
running ones to reclaim space, chosen by usage against their requests and by
priority, never by which pod filled the disk — which is the arbitrary-victim
outcome this cap exists to replace. That
is why this cap is off by default where the CPU cap is not, and why the request
is set equal to the limit — the kubelet ranks eviction candidates by usage
against the *request*, so a limit the scheduler never reserved would push the
enforcement onto whichever pod is over its own. Set it in **bytes**:
`21474836480`, never `20Gi` — a Kubernetes quantity string is a malformed value
like any other and fails startup.

Two runtime-shaped edges are worth knowing before you tune these, both Docker's:

- The daemon refuses a container whose CPU cap exceeds the host's CPU count, so
  the provider **clamps** the cap to what the daemon reports, and logs when it
  does. Without that the two-CPU default would fail every provision on a
  one-CPU host — per session, not at startup. Kubernetes has no such ceiling: a
  limit above the node's capacity simply never throttles.
- The daemon's minimum memory limit is 6 MB, so a smaller `SANDBOX_MEMORY_BYTES`
  is refused at provision. The knob is off by default, so only setting it
  reaches this.

What is still yours at the runtime layer:

- **A process cap on Kubernetes.** The Pod API has no per-pod pids limit; it is
  the kubelet's `podPidsLimit` node setting, so it is node configuration, not
  chart or platform configuration
  ([docs/DIVERGENCES.md](./DIVERGENCES.md)).
- **A disk cap on Docker.** The Engine API takes a writable-layer quota, but
  whether it means anything depends on the daemon's storage driver, and the
  daemons disagree: btrfs, zfs and overlay2 over XFS with `pquota` can enforce
  it, classic overlay2 without `pquota` refuses the option outright, and Docker
  Desktop's `overlayfs` driver accepts it and enforces nothing (measured — the
  container's rootfs still reports the whole host filesystem). Passing it
  through blindly would therefore break provisioning on one daemon and report a
  cap that does not exist on another, so the Docker backend ignores
  `SANDBOX_EPHEMERAL_STORAGE_BYTES` and warns once in the executor's log
  ([docs/DIVERGENCES.md](./DIVERGENCES.md)). Bound the disk at the host — a
  dedicated filesystem or volume behind the daemon's data root — or, if your
  daemon is one of the drivers that can enforce a quota, at the daemon's own
  default (`dockerd --storage-opt`).
- **AppArmor/SELinux.** The platform authors no profile for either; keep the
  runtime's defaults enabled, and never run sandboxes `--privileged` or with
  `--security-opt seccomp=unconfined`. **Seccomp is no longer in this list on
  Kubernetes** — see the *Syscall filtering* row in the shared-responsibility
  table above.
- **Pod Security Admission.** Namespaces enforcing `baseline` or `restricted`
  reject all cloud sandbox pods because admission checks include the native
  sidecar, which requires `NET_ADMIN`. Tuning `SANDBOX_CAP_DROP` or setting
  `SANDBOX_RUN_AS_USER` only changes the sandbox container.

### 4. Read-only root filesystem

`SANDBOX_READONLY_ROOTFS=true` mounts the sandbox's root filesystem read-only on
both backends and — the part that used to make this a runtime-level change
rather than a flag — arranges the writable space the sandbox still needs itself.
That set is every path the platform writes inside a sandbox, and it is one list
in the code (`sandbox.WritablePaths`) precisely so neither backend can forget one:

- the **session workdir**;
- **`/tmp`**, where the Kubernetes backend keeps each exec's state file and
  `grep` installs and runs its ripgrep — so neither mount is `noexec`;
- **`/var/lib/map-shell`**, where the persistent shell keeps each session's cwd
  and environment — without it the *first* `bash` call of every session fails,
  and fails as a backend fault rather than an answer the model can see;
- **`/mnt`**, the parent of the mount point for a session's file resources
  (`/mnt/session/uploads/…`, and `/mnt/session/uploads/<file_id>` when the
  caller supplies no `mount_path`) — since #323 every resolved mount path is
  under it, not just the default-placed ones;
- **`/workspace`**, where every repository mounts whatever the workdir
  (#922) — the workdir itself by default, and a mount of its own only when
  the workdir is configured elsewhere. There, on Kubernetes, its `emptyDir`
  hides whatever the image ships under `/workspace`; Docker copies that
  content into its volume. A repository stored before #922 keeps the
  literal path it was given, which can fall outside every path here. The
  executor refuses to clone one at `/workspace`, the uploads or outputs
  directory, `/mnt/memory` or the shell state root, or at a directory
  holding one. Below a path here, a clone replaces what it finds whole.
  Outside every path here, it takes only an absent path or an empty
  directory the sandbox user can remove (#930). At a path that holds
  anything, such as `/usr`, it fails with a clone error and leaves the path
  as it was.

Kubernetes mounts an `emptyDir` over each; Docker an anonymous volume, which its
existing container removal takes away with the container.

A [prebuilt package image](#prebuilt-package-images) works with a read-only
root. If runtime installation is needed, the probe finds `/usr` and `/var`
unwritable and reports `session.error` with reason `rootfs_read_only`.
No manager runs.

The kernel enforces the read-only root and the writable mounts for single files
and batches. A batch can span multiple writable mounts in one exec.

What is still yours: an **image that tolerates a read-only root elsewhere**. A
tool that writes outside the set above — a package manager, a language runtime
with a cache under `$HOME` — fails. That is the "where the image allows" half of
this dimension, and only you can judge it. One platform-shaped case used to fall
the same way and now mostly does not: since #323 every `mount_path` **is resolved
under `/mnt/session/uploads` at create/add time**, so a resource created from now
on always names a path inside `/mnt` — inside the writable set — instead of
wherever the caller spelled.

Two limits on that, both worth knowing before you rely on it. **It is not
retroactive:** resolution happens when the resource is created, and both
materialization halves write the *stored* value verbatim, so a session created
before the upgrade keeps a literal `mount_path` like `/workspace/in.txt` and
still fails to materialize under a read-only root (logged, and the session
continues without the file). There is deliberately no backfill — re-rooting a
live session's mount would move a file the agent's system prompt has already been
told about. **And containment here is lexical**, over the stored string: the
uploads directory is agent-writable, so a symlink a tool plants inside it can
still point a later mount's bytes elsewhere. That is the same accepted
single-tenant tampering residual the mount sentinel carries
([docs/DIVERGENCES.md](./DIVERGENCES.md)), not a boundary this resolution claims
to enforce against a hostile in-sandbox actor.

### Rolling out a change to any of this

Existing sandboxes keep their hardening until recreated. Cloud sessions keep
their network policy even across sandbox recreation. Migration 0083 captures
the current policy for existing sessions. Keep environment networking unchanged
from before migration until all old API and executor replicas have retired.
Old replicas read live policy and can repeat a credential warning on a Gate
refresh. If a policy changed during rollout, an existing Gate may still hold
a different policy. Confirm a successful refresh from the upgraded API or
replace the Gate before relying on the captured policy. Vault credentials
continue to refresh.

After rollout, changes to environment networking apply only to new Cloud sessions.
Create a new session to use newly allowed MCP hosts. Retire old sessions
when tightening access.

Before enabling the gate on a deployment with ungated sandboxes, finish
those sessions or configure object storage for a checkpoint. Without storage,
the executor preserves the workspace and refuses further sandbox tools for
that session.

Drain running sessions before changing the sandbox image or workdir. Both
backends refuse to adopt a sandbox with a different image or workdir
(`ErrSpecMismatch`, #29 and #296). Only providers running without a gate also
check the fixed networking mode. A mismatch leaves the workspace intact.
Rolling the setting back restores access.

### 5. Egress restriction

For a `limited` environment the gate enforces `allowed_hosts` plus any
destinations enabled by the two widening flags. `allow_mcp_servers` is the one place an *agent author* rather
than you widens a `limited` environment, so it is scoped to the exact
`host:port` each declaration names. `allow_package_managers` widens by a list
neither of you wrote — the platform's own, thirty hosts each observed admitted
by the reference under this flag and refused without it
([#594](https://github.com/OpenSDLC-Dev/managed-agent-platform/issues/594)).

**Read that list before deciding the flag is narrow.** It is not confined to
package registries. It opens **source forges** — `github.com`,
`api.github.com`, `codeload.github.com`, `raw.githubusercontent.com`,
`objects.githubusercontent.com`, `gitlab.com`, `bitbucket.org` — and
**container registries** — `ghcr.io`, `registry-1.docker.io`,
`auth.docker.io`, `download.docker.com`. An agent under `limited` with this
flag set reaches every one of those hosts — reach neither the flag's name nor
the reference's own wording ("public package registries (such as PyPI and
npm)") suggests. Other forges are not open: `sourceforge.net` was probed and
refused.

Take the forge half as **measured host reach, not a demonstrated `git clone`**.
GitHub's pack host `codeload.github.com` and object host
`objects.githubusercontent.com` are admitted beside the apex, so a clone is very
likely whole; but no probe ran one, and for GitLab and Bitbucket only the apex
was probed at all. Plan for the reach, and verify the workflow yourself if you
are relying on it.

The container registries are the narrower half, and worth reading precisely.
`ghcr.io` and `registry-1.docker.io` answer authentication and manifests, but
the hosts they redirect *layer* downloads to are outside the set —
`pkg-containers.githubusercontent.com`, where GHCR sends them, was probed and
refused, and Docker Hub's blob hosts are not in the list either. No probe ran an
actual `docker pull`, so treat "how far does a pull get" as unmeasured; what is
measured is that the layer host is refused. `quay.io` is absent entirely.

**A second port-shaped surprise.** The set matches by **host, on any port** —
that is this platform's reading of the reference, which widens by "registries"
where it widens the MCP set by "endpoints", and a CONNECT tunnel is admitted on
whatever port its authority names. So the flag does not merely permit `git
clone` over HTTPS: a sandbox can open a raw TCP tunnel to `github.com:22`, or to
any other port on any of the thirty. Size the outbound channel by that, not by
what a package manager would use.

If that is more reach than you want, the way out is **not** simply clearing the
flag: an environment whose `config.packages` has any non-empty list is refused
at create *and update* under `limited` networking without it, with `packages
require networking.allow_package_managers to be true under limited networking`
— and because the check runs on the merged config, even a patch touching only
`allowed_hosts` is refused. Empty `config.packages` first, then clear the flag,
then list the registry hosts your builds actually need in `allowed_hosts`, where
they are yours to choose.

The rest is Python, npm, Rust, Ruby, Go, PHP, Java and apt, and two details
there will bite a build. Matching is by **exact host**: `test.pypi.org` and the
`pythonhosted.org` apex are refused where `files.pythonhosted.org` is admitted,
and there is no suffix rule anywhere in the list. And apt is **Ubuntu's alone**
— `archive.ubuntu.com`, `security.ubuntu.com`, `ppa.launchpad.net` — so
`apt-get` on a Debian base image reaches no mirror at all, and neither
`ports.ubuntu.com` (non-amd64) nor `esm.ubuntu.com` is open.

**That collides with this platform's own default**, and it is the first thing
most operators will hit. The default sandbox image is `debian:stable-slim` —
`EXECUTOR_IMAGE`, `executor.sandboxImage` in the chart, and the compose stack
all ship it — whose `sources.list` points at `deb.debian.org`, which the set
refuses. So a stock `limited` environment declaring `packages.apt` fails every
install, and it fails in a way the API pushes you toward: declaring `packages`
under `limited` *requires* `allow_package_managers`, so the flag will be on and
still buy nothing for apt. Two remedies, both yours: run an Ubuntu base image
instead, or add the Debian mirrors to `allowed_hosts`, which needs no flag.

`internal/egress/registries.go` is the list. Several groups carry the refusals
that bound them in place; the rest are in that file's header comment, which is
where the exact-host evidence lives.

Thirty is a **lower bound**, not parity: eighty hosts were probed and these
thirty answered, so a host nobody has probed stays out. That asymmetry is
deliberate — omitting a host the reference admits costs a build, while adding
one it refuses widens your sandbox past the thing this platform exists to
match.

**MCP endpoint names**

Use a fully qualified domain name or an explicit IP address. For example,
use `https://docs.tools.svc.cluster.local/mcp` with your actual cluster
domain. Before upgrading, replace short names and literal Unicode hostnames
in stored agents and session overrides. Use the ASCII A-label for an
internationalized name. Update deployments to pin the corrected agent
version. A run with an invalid pinned host records an MCP error and a
scheduled deployment pauses. The executor checks the name again before
discovery and calls.

The executor and gate resolve declared MCP names as absolute DNS names
even when the environment already allows the destination. The URL, HTTP
Host and TLS server name stay unchanged. The gate applies this rule to the
declared port. Other ports still follow the environment's policy. Package
registry grants also use absolute lookups.

For `allow_mcp_servers` to grant sandbox access, use an ASCII hostname
without a final dot or an IPv4 literal. The executor can use IPv6 literals
directly. Declaring an IPv6 address adds no sandbox permission.

All these connections remain subject to the platform's address checks.
Absolute lookups skip DNS search suffixes. Private answers from your
resolver remain possible, including split-horizon DNS.

**The default `unrestricted` policy admits all hosts.** The gate still
blocks loopback, link-local and other reserved destinations, including the
metadata address `169.254.169.254`. RFC 1918 services remain reachable.
For tighter restrictions, use `limited` or add network controls.

- **Kubernetes:** apply a default-deny egress `NetworkPolicy` (plus explicit
  allows) to the namespace the sandbox pods run in. The platform ships none.
- **Docker / hosts:** firewall the sandbox network, or front outbound traffic
  with an egress proxy you control.

The built-in `web_fetch` /
`web_search` tools are the deliberate exception: their egress originates in the
**executor process**, not the sandbox, and deliberately not through the gate —
the reference documents that the environment's networking policy does not
govern these tools — so firewalling the sandbox network never constrains them;
bound them with `WEBTOOL_ALLOWED_DOMAINS` on the executor (a comma-separated
allowlist in the wire's allowed_hosts grammar, entries validated at startup; a
bare entry admits only the apex and `*.example.com` only subdomains — list
both to get both —
`web_fetch` refuses hosts outside it and search hits from outside it are
dropped; note it judges the URL the model *names*, not where the reader
backend's server-side fetch or an allowed host's redirect ultimately lands),
at the executor's own network, or by the backend endpoints you configure
(`WEBSEARCH_BASE_URL`/`WEBFETCH_BASE_URL` — point them at a proxy you control)
([#47](https://github.com/OpenSDLC-Dev/managed-agent-platform/issues/47),
[#225](https://github.com/OpenSDLC-Dev/managed-agent-platform/issues/225)).

Before enabling per-agent web settings, upgrade every control plane, brain
and executor replica. Wait for the old processes to exit. Older executors
can claim queued web calls and ignore the new settings. Older control planes
and brains can reject agents that use them. Before rolling back, drain those
sessions and their queued calls, and keep agents with these settings off
older replicas.

An agent can narrow that policy with `allowed_domains` or `blocked_domains`
on each web tool. A bare agent entry covers the named host and its subdomains.
Search can also match a path and its descendants. The executor applies these
filters to the returned hits. A blocked fetch never reaches the reader.
Of the optional `user_location` fields, only a supported country is forwarded
to the search service. The original query stays unchanged.

**MCP is the second egress path that does not leave the sandbox, and it is the
one most easily missed.** A session's MCP servers are dialled **from the
executor process**, with no sandbox involved, on `cloud` and `self_hosted`
environments alike — so a firewall or `NetworkPolicy` around the sandbox network
constrains none of it. `allow_mcp_servers` is what the environment's networking
policy is consulted for on that path: under a `limited` policy the executor
admits a declared server's host only if the flag is set (or the host is in
`allowed_hosts`), and it is asked only about servers the agent itself declared.
The same check runs on the session's own agent at session create and on a
session update that names `agent.mcp_servers`, where a server a `limited` policy
does not admit refuses the request with a 400. The dial stays the enforcement
point: a coordinator's roster members are not checked, and the environment's
policy can change after either check.
Read the asymmetry deliberately — a `self_hosted` environment carries no
networking block at all by construction, so on that kind the dial is not
policy-restricted here in the first place. What the platform guarantees
here is a floor and not a policy: every such dial is checked against the
resolved IP at connect time and refused for loopback, link-local (cloud
metadata included), unspecified and multicast addresses, and redirects are not
followed — but **RFC 1918 private ranges are deliberately allowed**, because
reaching an MCP server on your own private network is the on-prem deployment
model this platform exists for. So the reachable set for a declared MCP server
is your executor's network, and bounding it is yours: run the executor where its
egress is governed the way you want, and treat `allow_mcp_servers` on an
environment as the grant that it is.

#### Control-plane MCP OAuth verification

`mcp_oauth_validate` checks the token endpoint and MCP server separately.
By default both must resolve exclusively to public IP addresses. To verify a
private VPC endpoint, set **`MCP_OAUTH_VALIDATE_PRIVATE_CIDRS`** on the control
plane to a comma-separated list of canonical networks. Only RFC 1918 and IPv6
unique-local addresses can be added. Prefer individual `/32` or `/128` entries.
Every workspace with vault access can probe any port on those addresses.

On Kubernetes supply **all** Service and Pod networks, including both families
on dual-stack clusters. Use `KUBERNETES_SERVICE_CIDRS` and `KUBERNETES_POD_CIDRS`.
These exclusions apply even to public ranges. Private access in a pod requires
both lists and the Service ranges must cover `KUBERNETES_SERVICE_HOST`.
For example, replace the following Helm values with your deployment's addresses.

```yaml
controlplane:
  mcpOAuthValidatePrivateCIDRs: ["10.8.1.4/32", "10.8.1.5/32"]
  kubernetesServiceCIDRs: ["10.96.0.0/12"]
  kubernetesPodCIDRs: ["10.244.0.0/16"]
```

The exclusions always win. They include Kubernetes service names and service
link addresses, local interfaces, configured platform hosts and their IPs
(including the application origin, database, OpenBao, object store and identity
provider), metadata, loopback, link-local, multicast and unspecified addresses.
Keep those hostnames resolvable from the control plane. If a protected host
cannot be resolved, verification fails closed. Use network policies to cover
additional infrastructure, ingress aliases and custom translation routes.

Each outbound connection uses an absolute DNS query and only checked addresses.
A denied answer rejects the entire set. Neither POST follows redirects. Blocked
requests have a null `http_response`. For approved private connections all roles
receive the HTTP status with empty `body` and `content_type` and
`body_truncated: true`. Token rotation still works. This setting does not grant
an executor permission to contact the server.

### 6. Environment-key lifecycle

The platform owns the *primitive*; you own the *lifecycle*. `IssueEnvironmentKey`
mints a worker credential for an environment: the platform **generates** the
secret (256 bits of CSPRNG behind an `sk-map-env01-` prefix), returns it once,
and stores only its SHA-256 hash — nothing can render the value again, so a lost
key is reissued rather than recovered. A manually issued key carries a **name** and expires
**one year** after issue. Fleet keys expire with the workload token below.
Issue one key per host so `RevokeEnvironmentKey` retires that host alone. Revocation is immediate (it takes effect on the
worker's next request), idempotent, and scoped to the owning environment — a key
id cannot be revoked, or even confirmed to exist, through another environment.
A key value is bound to one environment for life: `key_hash` is UNIQUE, so the
same secret can never authenticate two queues.

An **expired** key fails exactly as an unknown one does — the same 401 with the
same message — so the auth lane leaks nothing about which it was. A **revoked**
key the platform minted gets a 401 of its own, the reference's "OAuth access
token has been revoked.", on the worker routes and the management routes alike,
and a key both revoked and expired answers as revoked; a revoked grandfathered
key (below) keeps the 401 every dead key shares. Why the two differ is
docs/DIVERGENCES.md's *Environment key revocation and expiry*. Deleting an
environment deletes its keys with it. Keys
minted before expiries existed (before migration 0021) carry no expiry and stay
live until revoked; the migration deliberately does not backfill one, which
would have retro-expired credentials already in use. Treat those as a migration
debt rather than a supported state: such a key is a value **you** chose, so it
never had the platform's 256-bit generation guarantee, and it now never expires
either. Issue a replacement for each host and revoke the old key — the list
shows them with an empty name and no expiry, which is how you find them.

Public worker-facing routes no longer treat JWT-shaped Bearers as human sign-in.
On dual-auth resource reads, `sk-map-api01-` selects owned-key authentication.
**Before upgrading, reissue any grandfathered environment key whose value starts
with this reserved prefix.** Such a key is refused on skill, file-content and
session/event reads even though work polling still accepts it through environment-key authentication.
Work and gate routes keep their existing credential boundaries. Reissue grandfathered
keys to remove their guessable values and missing expiry, not to enable SSO.

What you own:

- **Manual provisioning.** Sign in to the Console as an administrator of
  the target workspace. Select that workspace, open the self-hosted
  environment and generate a named key. Copy the `access_token` once
  into the Worker's secret store. For automated issuance, use a fleet
  rule as described below.

  The private Console API uses
  `/api/oauth/organizations/default/environments/{environment_id}/tokens`.
  It requires the browser session cookie. Omit `x-api-key` and
  `Authorization`, even with a valid session. When several workspaces
  are available, send the selected workspace ID in `X-Workspace-Id`.
  Both POST requests require the configured `Origin` and the session's
  `X-CSRF-Token`.

  | Request relative to the environment | Result |
  | --- | --- |
  | `POST /tokens` with `{"name":"build-host-1"}` | Returns `access_token` and `expires_in` once |
  | `GET /tokens` | Lists IDs, names and timestamps of unrevoked keys without secrets |
  | `POST /tokens/{token_id}/revoke` | Revokes that key and returns 204 |

  Use these same private endpoints to list and revoke keys for a `cloud`
  environment. The private API permits manual issuance even for Cloud
  and archived environments. A Cloud key can read workspace skills
  but cannot poll, list work or access Cloud sessions, events and
  mounted files. Work statistics return zero counts.

  A manual key for an archived `self_hosted` environment still permits
  polling and access to sessions, files and skills so workers can drain
  queued work. Archiving an environment revokes its fleet keys.
- **Manual rotation.** Rotate each host's key before the one-year expiry
  and immediately on suspected compromise. Issue a replacement, restart
  the worker with its new `ANTHROPIC_ENVIRONMENT_KEY` and revoke the old
  key. Other workers can keep running.
- **Transport secrecy.** Use TLS. Keep the Worker key out of images, logs
  and shell history. Keep administrator cookies and CSRF tokens in the
  browser.

#### Workload identity for service accounts

Upgrade the control plane and gateway together before enabling federation.
An organization administrator can use the private Console API with a browser
session and the usual CSRF header. Under `/api/console/organizations/default/`,
`GET` lists or reads an item and `POST` creates or updates one. Append the ID
for item operations. Send `{"enabled":false}` to disable an issuer or rule.

1. Create a `federation_issuers` entry, for example
   `{"name":"build","issuer_url":"https://id.example.org"}`.
   The issuer's `max_jwt_lifetime_seconds` limits the incoming assertion's
   `exp - iat` to 3600 seconds by default (range 1–176400). A two-hour
   assertion exceeds that default even if you exchange it immediately.
   Discovery uses the issuer's published keys. Alternatively set `jwks.type`
   to `explicit_url` with `url`, or `inline` with public `keys`. Fetches use
   public DNS names on HTTPS port 443. A custom `ca_cert_pem` replaces system
   roots for this issuer. Allow a minute for cached signing keys to expire.
2. Create a `federation_rules` entry using the returned issuer ID and an
   existing service account. Replace both ID placeholders and the audience
   with your installation's values.

   ```json
   {
     "name": "build",
     "issuer_id": "fdis_…",
     "target": {"type": "service_account", "service_account_id": "svac_…"},
     "workspace_id": "default",
     "oauth_scope": "workspace:inference",
     "match": {"audience": "https://platform.example.org", "subject_prefix": "repo:team/build:*", "claims": {"ref": "main"}}
   }
   ```

   Every condition must match. A trailing `*` selects a prefix. Other subjects
   match exactly. An update replaces each supplied `match`, `target` or `jwks`
   object in full. The rule's `token_lifetime_seconds` sets the lifetime of
   the issued access token in seconds (range 60–86400, default 3600).
3. Configure the [SDK or CLI](https://platform.claude.com/docs/en/manage-claude/wif-reference)
   with the installation base URL, `ANTHROPIC_ORGANIZATION_ID` set to the
   organization UUID from CLI login (`OrganizationID` in
   [oauth.go](../internal/clioauth/oauth.go)), `ANTHROPIC_FEDERATION_RULE_ID`
   and `ANTHROPIC_IDENTITY_TOKEN_FILE`. Route `POST /v1/oauth/token` to the
   control plane and model requests to the gateway on the same origin.
   Refresh the file with a fresh signed assertion before exchange. By default a `jti`
   can be used once per issuer while valid. The provider must include it for
   replay protection.

| Rule | Effective access |
| --- | --- |
| `workspace:inference` | Gateway requests in the bound workspace, including embeddings and rerank |
| `workspace:developer` | Developer resource routes in the bound workspace |
| `org:admin` without environments | Organization administrators can read workspace and API key metadata |
| `org:admin` with `environment_ids` | Workspace administrators can only issue Worker keys for those active self-hosted environments |

For fleet issuance send `POST /v1/organizations/environments/{id}/tokens`
with the workload Bearer and `{"name":"runner-1"}`. Provision the Worker
with the returned `access_token`. Every key issued with the same workload
token expires when that token expires. Before the key's `expires_in` elapses,
exchange a fresh assertion for a new workload token, use that token to issue
a replacement key and restart the Worker with the replacement. The workload
token itself cannot run Worker operations.
Editing the issuer or rule, or losing the required role, permanently
invalidates the affected tokens and fleet keys. Archiving an environment
revokes its fleet keys. After restoring a grant,
exchange a fresh assertion and replace those keys. Manually issued keys
keep their usual lifecycle.

**Before rolling back to binaries without federation**, pause automation
that exchanges assertions or issues fleet keys. Switch Workers that must
keep running to manual keys and restart them. While the newer control
plane is still available, disable every federation issuer with
`{"enabled":false}`. Confirm that the old fleet keys now return 401 and
the replacements can list work.
Keep migration 0089 in place and roll back the control plane and gateway
together. Older binaries accept unrevoked Worker keys until expiry but
cannot renew them through federation or disable an issuer.

### 7. Credential-cipher key material and backup pairing

The vaults feature ([#50](https://github.com/OpenSDLC-Dev/managed-agent-platform/issues/50),
docs/plan/12_vaults-credentials.md — landing incrementally, cipher and deployment
first) encrypts vault credential material through `internal/secrets`: ciphertext
lives in Postgres, but the key that decrypts it lives **outside** — in your
OpenBao/Vault's own storage (`SECRETS_BACKEND=openbao`, the transit engine), in
Cloud KMS (`SECRETS_BACKEND=gcpkms`, where it never leaves the service at all), or
in the `SECRETS_MASTER_KEY` you configured (`SECRETS_BACKEND=local`). That split is
the point — a Postgres dump alone cannot leak secrets — and it is also a
restore-ordering constraint you own:

- **Back up the pair together.** A Postgres backup restores ciphertext that only
  the matching transit key (or master key) can open. Back up the bao storage
  backend alongside Postgres — and, for the bundled instances, the static seal
  key too (compose `BAO_STATIC_KEY` / helm `openbao.staticSealKey` live outside
  the data volume, and a restored bao cannot unseal without the exact key it was
  sealed with); for `local`, escrow the master key.
- **Restore bao before anything that must decrypt.** Metadata CRUD works without
  the cipher; egress substitution, credential validation, updating a
  credential's `auth` (which unseals and re-seals), `github_repository` clones
  and vault-credentialed MCP dials do not.
- **Losing the key loses every secret encrypted under it.** There is no recovery
  path; credential metadata survives and secrets must be re-entered.
- **The bundled dev instances store their own bootstrap material.** The compose
  `openbao` service and the chart's `openbao.enabled` StatefulSet self-initialize
  and keep the root token beside the data (compose `baoinit` volume / the chart's
  data PVC) — a documented dev-grade convenience. Production points
  `externalOpenBao` / `BAO_ADDR` at an instance whose unseal and audit story you
  run yourself.
- **Under `gcpkms` the pairing is the same shape with a sharper edge.** There is
  no key material to back up and none in the release — authentication is Workload
  Identity, and the CryptoKey resource name is not a secret — but what replaces
  a lost key file is a lost key *version*, and the two failure modes are not the
  same. **Disabling** a CryptoKeyVersion is a reversible outage: decryption fails
  until you re-enable it. **Destroying** one is not — after the
  scheduled-destruction window elapses the version reaches `DESTROYED`, its key
  material is gone, and every credential sealed under it is unrecoverable. Note
  what the boundary is NOT: Cloud KMS does not let you delete a key ring or a
  CryptoKey at all, so no `terraform destroy` can take them; only a version
  destruction can, which is why the scheduled-destruction window is the thing to
  watch and why the key belongs **outside** the lifecycle of anything you rebuild
  routinely.
- **Cloud KMS credential upgrades.** Each new v2 record uses a fresh data key
  wrapped by Cloud KMS. The API request and field limits still apply. The
  reader also accepts direct v1 ciphertext. Retain key versions required by
  backups of either format. Before resuming writes, [stop and upgrade every
  reader and writer](../deploy/helm/managed-agent-platform/README.md#google-cloud-kms-gcpkmskeyname)
  across releases. A v1-only binary cannot open v2 records.

#### Rehearse a cold restore

From the repository root, run the [local drill](../acceptance/restore_test.go)
with Docker and a separate check against the in-process Cloud KMS test server.
Both use synthetic data and scripted or local services.

```sh
go test -count=1 -v -timeout 6m -run '^TestDisasterRecovery$' ./acceptance
go test -count=1 -v -run '^TestLegacyAndEnvelopeCoexist$' ./internal/secrets/gcpkms
```

1. Pause writes and let active processes finish or stop. Record the UTC
   recovery point while all writers are idle. Capture Postgres, the objects
   it references and the matching key material at that point. Protect the
   seal key and privileged bootstrap credentials separately.
2. Restore into empty, isolated storage. Keep traffic and workers off.
   For the bundled Compose setup, restore OpenBao data and `baoinit` with
   the original static seal key and verify unsealing before bootstrap.
   For Cloud KMS, verify access to the key versions needed by both ciphertext
   formats. A working new key under the same name in the test double cannot
   read the backup.
3. Restore the database and objects. Check event replay up to the cut,
   byte-for-byte file content and a known credential without logging it.
   The drill deliberately writes one later event on the source and checks
   that it stays out of the restored history.
4. Resume a safe queued task with the source stopped. Check for one claim,
   one tool result and a completed response. Reconcile any external side
   effects before resuming traffic.

The drill logs the recovery point and elapsed time from starting the empty
restore through task completion. Measure these again with your backup sizes
and infrastructure. This small fixture exercises a quiescent snapshot and
a queued read. It does not simulate a crash during an external write.

### 8. Principal retention

Human identities have a `principals` row with the person's issuer, subject,
profile, role, role source and status. Deactivation lasts: a later sign-in is
refused, not provisioned afresh.

**Upgrade: replace the old retention DELETE with a scrub.** The database now
refuses every `DELETE` and `TRUNCATE` on `principals`, even a DELETE matching no
rows. Old retention jobs fail loudly. The platform offers no hard delete.
No retention timer ships; choose a schedule for your audit and erasure duties:

```sql
-- Scrub only deactivated principals. Pick your own retention interval.
WITH scrubbed AS (
    UPDATE principals
    SET email = '', display_name = '', description = ''
    WHERE status = 'deactivated'
      AND last_seen_at < now() - interval '180 days'
    RETURNING id
)
DELETE FROM local_accounts
USING scrubbed
WHERE local_accounts.principal_id = scrubbed.id;
```

Only the same qualifying principals lose their `local_accounts` credential row.
The local login name stays on `principals` as the subject under its local issuer;
removing the credential row erases the stored password hash.
Successful local password login updates `last_seen_at` with database time, atomically
with session issuance. Cookie reads do not extend this activity time.

An erasure request instead targets the principal it names, clearing the same
profile fields and removing its local credential row, if present. It need not
wait for the scheduled job's deactivation or age criteria. An active person's
next IdP sign-in can restore profile fields; ordinary cookie reads do not.
The scheduled job must not scrub active members or service accounts merely
because they use keys rather than sign in.

A scrub keeps the id, role, role source, deactivation status, issuer and subject.
The last two prevent a removed person from returning as a new active principal.
They can themselves identify someone, so this is not complete anonymization.
The stable id preserves the link from `created_by` to the initiator, though
cleared profile fields no longer supply a name. `sessions.created_by` remains
plain text, not a foreign key; scrubbing changes no session history.

### 9. Single sign-on and the bundled identity provider

The platform is a **relying party and never an identity provider**: it verifies a
token against the issuer you name and mints none of its own. So the IdP is yours to
choose, and there are two shapes. Point `IDENTITY_OIDC_ISSUER` at the provider your
organization already runs — Keycloak, Entra ID, Cognito, Okta, `accounts.google.com`,
anything standards-compliant — or, for a deployment that has no IdP at all, run the
**bundled Casdoor** the compose `iam` profile ships
([deploy/compose/README.md](../deploy/compose/README.md)).

**If you already have an IdP, point the platform straight at it.** The bundled Casdoor
is a *local-account* IdP — users, groups, MFA, an admin UI, an OIDC OP — and
deliberately **not a federation hub**. Casdoor can federate to around a hundred
upstream OAuth/OIDC/SAML/LDAP providers, and this bundle configures **zero**. Adding
your corporate IdP as an upstream provider inside it would route every one of your
users through the exact code path the posture below exists to avoid; naming that IdP
as the platform's issuer routes them through none of it.

**One transport rule applies to whichever you pick.** `internal/identity` requires an
`https` key-set URL, and the guarded dialer beneath it then refuses loopback addresses
outright — so a plain-HTTP IdP cannot be wired to this platform at all, and there is no
flag to relax it. Terminate TLS in front of your IdP, and if that certificate comes
from a private CA, give the control plane `SSL_CERT_FILE` pointing at the root — and
know what that variable does, because it is narrower than it reads: it **replaces** Go's
default certificate-FILE list rather than adding to it, and public roots keep working
only because the separate scan of the certificate DIRECTORY still runs. On an image
whose roots live only in a file, setting it would drop every public CA. Set it when you
have a private CA to trust, and leave it unset otherwise — which is why the compose
bundle makes it part of the `iam` profile rather than a default. One failure
mode to recognize: Go ignores a CA file it cannot open without saying so, so a
`SSL_CERT_FILE` the control plane's user cannot read surfaces as a hard boot error out
of the verifier's warming key fetch, never as a permissions message.

#### Stored roles and first-admin setup

Roles are `user`, `developer` and `admin`. There is no read-only role: someone
who only needs to read must get `developer`, which can also write. A first
sign-in with no matching mapping gets `user`. The role reaches session routes
and setup redemption. An admin can also enable Playground access for the member.
The mapping rules are below. Native browser login is available
when `CONSOLE_PUBLIC_ORIGIN` is set. Member and service-account management
requires a human admin cookie. Public owned-key admission enforces the owner's
current stored role. Human developers issue and manage their own owned keys;
admins may also assign service accounts and manage other keys. Unowned keys
are refused. Public resource routes reject human JWTs and raw assertions.
Send a signed workload assertion only to `POST /v1/oauth/token` for exchange.

Descriptive email and name claims lose NUL before UTF-8-safe byte bounding.
A subject containing NUL is an authentication failure, never normalized into
a different identity.

**The setup code is privileged local material, not a log secret.** With OIDC
or trusted-proxy mode configured, startup mints a code only if the install
has never had an admin and no mapping grants admin. Empty or disabled login
modes refuse startup. The database stores only a SHA-256 hash. Each replica has
its own code, valid for one hour from database mint time after lock acquisition.
Redeeming any one spends them all. A new mint prunes expired hashes but keeps
other replicas' unexpired codes.

Enabling an admin-granting map invalidates outstanding codes at startup. A
server using that map also refuses redemption by unmatched people, even with
an older replica's valid code. It returns 409 `invalid_request_error`,
"the identity provider's mapping supplies administrators". All replicas must
use consistent identity configuration.

The control plane creates a fresh `0700` directory under its process temporary
directory and an exclusive `0600` file named `setup-code` inside it. Ordinary
logs contain only `setup_code_file` (the retrieval path) and `expires_in: 1h`,
never the code. Failed delivery stops startup. The process removes its own
file and directory when it returns, including after a later startup failure.
A crash can leave the file until container or temporary-directory cleanup;
expiry or redemption still invalidates its code.

Choose one specific control-plane container or pod. Read **that replica's**
startup log for the path, then retrieve the file there in a private terminal.
Set the variables below to that container or pod and the exact logged path;
do not use a load-balanced Deployment target or another replica's path:

```sh
# Docker: CONTROLPLANE_CONTAINER is the specific container, not the service.
docker exec "$CONTROLPLANE_CONTAINER" cat "$SETUP_CODE_FILE"
# Kubernetes: choose the specific pod and its controlplane container.
kubectl -n "$NAMESPACE" exec "$CONTROLPLANE_POD" -c controlplane -- cat "$SETUP_CODE_FILE"
```

Do not copy the value into shared logs, tickets or command arguments. Redeem
it promptly as the JSON `code` field at
`POST /api/console/organizations/default/setup_code/redeem`. Native OIDC and
trusted-proxy installs require the browser cookie, exact Origin and CSRF token.
A management key cannot redeem it. Only an active `kind=user` principal whose
role source is not `idp` qualifies for identity promotion. Same-UID processes,
root and other file readers can claim admin with such a sign-in. File
permissions do not eliminate that risk; log access alone does not reveal the code.

Development password setup instead takes `{code,login_name,password}` without
prior authentication. It requires exact Origin and JSON Content-Type. It creates
a new local admin and session, and is throttled before hashing. It opens only
when no active local human principal holds admin, regardless of bootstrap history.
A missing password row does not reopen it. A deactivated principal does not count,
but its login name remains reserved. Identity and password codes cannot cross modes.

An open setup attempt locks principals before setup codes and rechecks
eligibility inside the transaction. One concurrent redemption wins. Every
first admin grant, including a mapped admin or SQL recovery, records a
permanent bootstrap flag. Later demotion or deactivation never reopens identity
setup; development password setup has the local-admin exception above.
Once flagged, identity redemption returns 409 `invalid_request_error` without those
table locks, even with a spent or malformed code. A valid code also gets 409
when the caller's role comes from the mapping. The exact response and error
shapes are in [DIVERGENCES.md](./DIVERGENCES.md).

**Recovery is a database edit, not another setup code.** If no admin can sign
in, identify the existing person's row by issuer and subject. Check the row
before changing it. Through your controlled database connection, use its id:

```sql
-- Replace principal_REPLACE_ME with the verified person's existing id.
UPDATE principals
SET role = 'admin', role_source = 'console', status = 'active'
WHERE id = 'principal_REPLACE_ME' AND kind = 'user'
RETURNING id, role, role_source, status;
```

This promotes an active person or deliberately reactivates a removed one.
It retains the id, issuer and subject; never delete their tombstone. If a
mapping matches them, first change it to grant admin or stop matching them,
or the next request will overwrite this recovery role. Repair an unavailable
IdP or lost local password separately: promotion does not bypass credential verification.

#### Member and service-account management

The private `/api/console/organizations/default/members` and
`service_accounts` routes require a human admin cookie. API keys and Bearer
credentials are refused, including beside a valid cookie. Unsafe methods
require exact Origin and CSRF. A waiting mutation rechecks the caller's
session, role and status inside its database transaction.

Only active human admins count for the last-admin guard. Manual role changes
and removals cannot eliminate the last one. An admin service account does
not count. IdP mapping can still demote the last human admin; use the database
recovery procedure above if that leaves no admin able to sign in.
A mapping-owned member role cannot be changed here, but the member can be removed.

Local accounts can be created only in development password mode. Names are
immutable and never linked by email. Member removal and service-account archival
are lasting deactivations. Tombstones preserve IDs and issuer/subject pairs;
archival keeps the service-account name reserved. No restoration endpoint exists.
These routes issue no API keys. Slice 3's preparatory database guard archives
any owned keys when their principal is deactivated; restoring the principal restores no key.
Existing keys remain unowned and are not archived merely because their issuer is removed.
Owned keys are issued through the separate private key routes. Revoke
manual environment keys separately. Archiving a service account also
invalidates its workload tokens and fleet keys (see [section 6](#6-environment-key-lifecycle)).

#### Native browser login

Set `CONSOLE_PUBLIC_ORIGIN` to a canonical browser-serialized HTTPS origin,
with no path, query, fragment or userinfo. Scheme and DNS host must be lowercase;
omit default ports. For example, use `https://console.example`, not
`https://CONSOLE.example:443`. DNS hosts use ASCII labels or validated punycode.
IP addresses use canonical IPv4 or compressed lowercase, non-mapped IPv6.
Aliases and unsupported spellings fail startup; the server does not rewrite them.
Literal loopback HTTP requires `DEVELOPMENT_MODE=true`. Use `http://localhost`,
not `http://localhost:80`. Password mode also requires that flag, even with HTTPS. Every login mode requires an origin; empty or disabled login refuses startup.
Native OIDC needs `IDENTITY_OIDC_CLIENT_ID` equal to `IDENTITY_OIDC_AUDIENCE`.
Only the control plane reads the optional `IDENTITY_OIDC_CLIENT_SECRET`.

Compose's `console` profile and Helm's `console.enabled` add the published Console
and a Caddy application edge. Helm enables both by default.
The edge sends native login/private paths to CP, admin paths to the gateway,
and pages/assets/health to Console. Console renders pages and holds no credentials.
Compose defaults to development password login; Helm requires a native login mode and origin.
Staging uses Google OIDC at its HTTPS origin.
Use the [upgrade note](./UPGRADING_PLAN69.md) for the two-phase retirement and rollback boundary.
Use [the Compose guide](../deploy/compose/README.md#one-origin-console-optional) or
[the chart guide](../deploy/helm/managed-agent-platform/README.md#one-origin-console-consoleenabled)
for RP secrets, CA trust and the CP-owned `/api/auth/callback` registration.

With IAP, protect human pages, `/oauth/authorize`, `/api/auth/*`, private `/api/console/*`,
`/api/organizations/*`, `/api/oauth/*` and gateway `/admin/v1/*` before the edge.
Only required infrastructure health may be anonymous. Give SDK `/v1/*` a separate
IAP-bypass route or listener; it still requires platform API authentication.
Gateway inference retains its own authenticated listener. Do not put a whole-host
IAP rule in front of the only SDK endpoint. Signed assertions must reach CP unchanged.
No chart object here takes ownership of an existing staging IAP deployment.

The private `/api/auth/` routes expose mode configuration, login, callback,
session and logout. Only the exact mode-specific login/start/callback routes
and GET config admit anonymous requests; the subtree is not a bypass.
OIDC uses browser-bound state, nonce and PKCE, then redirects only to `/`.
With a valid browser binding, a parsed, unambiguous callback spends its attempt
before code/provider validation.
Query-parse and duplicate-parameter failures clear the pending cookie, but retain
the server attempt. A client that restores its original binding can retry it.
Discovery, JWKS and token requests propagate the current W3C trace context.
Trusted-proxy login verifies the signed assertion. Password login takes JSON
`{login_name,password}` with exact Origin.

The host-only `map_session` cookie is HttpOnly, SameSite=Lax and Secure, except
on declared loopback HTTP. PostgreSQL stores only its SHA-256 hash and imposes
a fixed 12-hour absolute expiry. Lookup reads the current active human principal,
without replaying IdP mappings or updating profile and last-seen fields.
The session DTO returns a derived CSRF token, never the session bearer.
Unsafe cookie-authenticated requests require exact Origin and `X-CSRF-Token`.
Cross-site Fetch Metadata is refused. Session/logout reject API-key and
Authorization headers, even beside a valid cookie. POST logout revokes the
shared session and expires the cookie; it does not sign out of the IdP.
Invalid sessions return 401 with `x-platform-signed-out: 1`; a recognized
removed person gets 403 with that marker, including during native login.
If authority disappears before session issuance, login returns 401 with the marker.
Real database failures stay 500 without it. Bad credentials and role refusals do
not sign anyone out.

Private key-management routes and gateway administration accept browser sessions only.
An offered API-key or Authorization header is refused, even beside a valid cookie.
Incidental proxy assertions cannot establish identity outside login.
Gateway reads require developer; writes require admin. API-key routes admit developer
under the owner rules in §10; environment-key routes retain their admin floor.

The new `/api/organizations/{org}/proxy/v1/...` resource proxy takes cookies only.
API-key and Authorization headers are refused, even beside a valid cookie.
An incidental signed edge assertion cannot replace the cookie or replay a sign-in.
The proxy retains each resource's role floor, audit actor and trace context.
Private resource responses and native gateway administration use `Cache-Control: no-store, private`.
The proxy enforces this after downstream headers, including binary downloads.
Session and thread event streams add `no-transform` on both paths.
The public API sends `no-cache, no-transform` and the Console proxy sends
`no-store, private, no-transform`.
The Console policy forbids storage. The public API requires revalidation before reuse.
The shipped Caddy edge does not cache responses.
The CP resource proxy serves no worker, gate, internal or inference route.
The edge routes the two exact Playground paths to the gateway.
Streams recheck the session every 5 seconds, with a 5-second lookup timeout.
Revocation, expiry, deactivation, loss of developer authority or a store error
cancels the stream within 15 seconds, without creating resource events.
Cancellation can truncate the HTTP response; the next request determines sign-out status.
Request completion cancels pending lookups and stops the watcher.
Public `/v1`, worker, gate and public gateway inference routes never accept cookies.

Local login names are immutable lowercase subjects in
`urn:managed-agent-platform:local`, never selected or linked by email.
Passwords must contain 12–1024 UTF-8 bytes and no NUL. Fixed Argon2id parameters
allow at most eight concurrent derivations per process. PostgreSQL limits login
and password setup to 20 attempts per peer and 5 per normalized name per five
minutes. Caller-supplied forwarded address headers (`X-Forwarded-For`,
`Forwarded`, `X-Real-IP`) cannot split the peer bucket. When deployed behind
the supported `app-edge` proxy with `APP_EDGE_CLIENT_IP_TOKEN` configured on
both `app-edge` and `controlplane`, `app-edge` overwrites `X-Platform-Client-IP`
with its observed transport client IP and attaches `X-Platform-Edge-Token`, so
unrelated clients through the same edge receive independent peer buckets while
direct requests stay keyed on transport `RemoteAddr`. Without that token,
requests through a proxy share its peer bucket. Origin checks never trust
forwarded host or protocol headers.

#### Outcome webhooks

Workspace admins can use the Console session and its CSRF token to `POST` to
`/api/organizations/default/proxy/v1/webhooks` in the selected workspace.

```json
{"name":"Reviews","url":"https://hooks.example.com/outcomes","enabled_events":["session.outcome_evaluation_ended"]}
```

Save the returned `signing_secret` once. Configure the control plane's secrets
cipher and allow outbound HTTPS to the public receiver on port 443. Anyone
who can read endpoint metadata can read the URL. Keep credentials out of it.
Verify the signature over the raw request with the SDK before processing,
deduplicate by `webhook-id` and return a 2xx response. Fetch the session for
details. Delivery can be duplicated, delayed or lost.

Use `GET` on the collection or `/{id}` to check `state` and `disabled_reason`.
A redirect or non-public DNS answer disables the endpoint immediately.
Other failures allow up to three attempts per event. A failure after 24 hours
without a successful delivery disables the endpoint. To resume, `POST`
`{"state":"enabled"}` to `/{id}`. Disabling or deleting cancels pending
deliveries. New and re-enabled endpoints receive only new events.
Archiving a workspace disables its endpoints and cancels queued notifications
in the same transaction. Requests already sent can finish without a retry.

#### Playground

In Members, an admin can enable or withdraw Playground access for a `user`.
An IdP mapping to `user` leaves this setting unchanged. The setting defaults
to off. Developers and admins can already use models and get Playground access.
The gateway checks the stored authority on each request. Active prompts recheck
the session every five seconds. Withdrawal or a browser Stop cancels upstream inference.

Playground Models and Messages use the private `/api/organizations/default/proxy/v1/`
prefix. They require the native session cookie. Messages also requires same-origin
CSRF validation. Prompts use named chat aliases from the model list. The gateway records usage against the principal and applies its
configured organization and model limits. Vendor credentials stay in the gateway.
When the gateway is disabled, the application edge marks the session response and
Console omits its Playground entry and approval controls.

#### CLI OAuth

Use `ant auth login` with the public management API and the Console origin.
The browser uses the current native session. Approval requires a same-origin
form submission with a session-bound CSRF token. The CLI uses a loopback
callback or, with `--no-browser`, accepts the displayed code and state.
Keep `/v1/oauth/token` reachable by the CLI without IAP.

The authorization code binds the client, callback, state and S256 challenge.
It expires in five minutes and can be redeemed once. The database stores SHA-256
hashes of the code and tokens. An access token lasts at most eight hours. The
grant expires 30 days after redemption. Refresh replaces both tokens. Replay of
a spent refresh token revokes the grant. Removing a principal revokes that
principal's grants, and restoring the principal does not restore its grants.

Send the access token as `Authorization: Bearer`. Management and Anthropic
inference both check the granted scopes and the current stored role. Inference
uses the gateway base URL. Signing out of the browser ends the browser session.
The CLI grant has its own lifecycle. Private routes retain their cookie rule.

#### Audit archived API keys

Use a CLI profile with `org:admin` and a current administrator account.
Set `PLATFORM_URL` to the public control-plane origin and `CONSOLE_URL` to
the Console origin. With those values, log in and list the archived keys.

```sh
ant auth login --profile key-audit --base-url "$PLATFORM_URL" \
  --console-url "$CONSOLE_URL" --scope org:admin
ant --profile key-audit beta:organization:api-keys list --status archived
```

Set `KEY_ID` to an `apikey_…` ID from the result to retrieve its metadata.

```sh
ant --profile key-audit beta:organization:api-keys retrieve --api-key-id "$KEY_ID"
```

These commands read `GET /v1/organizations/api_keys?status=archived` and
`GET /v1/organizations/api_keys/{id}`. An archived key keeps its ID and
status for auditing. New requests authenticated with the archived key receive
HTTP 401. Issue, disable and delete keys through Console.

#### The CERT/CC VU#780781 posture, stated plainly

Casdoor is bundled with its security record priced in rather than hidden. CERT/CC
VU#780781 (published 2026-05-28) covers **nine CVEs affecting versions ≤ 2.362.0**;
coordination with the vendor failed — *"we have not received a statement from the
vendor"* — and the advisories name no fixed version. So for eight of the nine it is the
**configuration**, not a patch note, that answers them, and that is why the hardening
is not optional decoration. Verified against Casdoor's source at v3.152.0:

| CVE | Where it lives | What answers it here |
|---|---|---|
| **CVE-2026-9090** (9.1) — signing certificate taken from the incoming `SAMLResponse` | SAML service provider | **The pinned version fixes it.** Patched silently upstream in v2.387.0 (commit `d14674e6`, 2026-04-05, seven weeks before disclosure); the bundle pins `casbin/casdoor:3.152.0`, far past it |
| **CVE-2026-9093 / 9095 / 9096 / 9098** — no audience check, no replay protection, time bounds ignored, unsolicited responses accepted | SAML service provider | **Voided twice over.** The path is reached only through a configured SAML upstream provider, and there are none; and the SP routes are **refused outright at the proxy**, so the code is not reachable over the network either |
| **CVE-2026-9091** (MFA bypass) and **CVE-2026-9092** (9.1, unverified-email account takeover) | The **upstream-provider binding** path — *any* social or OAuth upstream, not only SAML | **Voided by zero upstream providers.** Nothing else mitigates these two; they are unpatched and they are the reason the next paragraph is a requirement |
| **CVE-2026-9094** — cross-organization escalation | Multi-organization deployments | **Voided by keeping one populated organization.** The seed creates exactly one organization for people, and public signup is off, so there is no second tenant to escalate across. A Casdoor always also has its own `built-in`, which holds only Casdoor's administrator — see the organization note below, and the account note on why the seed owns that administrator's password rather than leaving Casdoor's documented default on it |
| **CVE-2026-9097** (9.8) — a revoked JWT accepted in token exchange | The token-exchange grant | **Voided by not enabling the grant.** The seeded application's `grantTypes` lists `authorization_code` and `refresh_token` and nothing else; token lifetime is a second bound (`expireInHours`, seeded at 24) |

**Zero upstream providers is a security requirement, not a default nobody got around
to changing.** Configuring one — a "sign in with Google" button, your corporate SAML —
re-opens CVE-2026-9091 and CVE-2026-9092, the highest-severity pair still unpatched, on
a path nothing in the deployment can then close. If you want corporate identity, use it
as the platform's issuer directly rather than federating it through Casdoor.

**The SAML and CAS surfaces are refused, not merely unused.** Casdoor serves its API
and its login UI from one port, so the browser must be able to reach it and
"keep it on an internal network" is not available as a control — which is why the
bundle publishes only a reverse proxy and leaves Casdoor's own port unpublished. The
proxy answers 404 to `/api/get-saml-login`, `/api/acs`, `/api/saml/metadata`,
`/api/saml/redirect/*` and the whole `/cas/*` tree, taken verbatim from Casdoor's
router; the authorization-code routes this deployment actually uses
(`/login/oauth/*`, `/api/login/oauth/*`) are deliberately left alone. If you front the
bundle with your own ingress instead, carry that block list across — it is the second
half of the SAML mitigation above.

**The organization those people live in is a security choice, not a label.** The seed
creates one of its own, `map`, and puts every human there rather than in Casdoor's
`built-in` — a user in `built-in` is a Casdoor **global administrator**, so the separate
organization is the whole difference between a platform `user` and someone who can
reconfigure the identity provider. It is also why every `IDENTITY_ROLE_MAP` key is
spelled `map/platform-admins` and friends: a Casdoor group reaches the token as
`organization/name`, so the organization's name is part of the authorization policy, and
renaming it without updating the map unmaps every human at once.

#### What rides inside a Casdoor token

Worth knowing before you decide where those tokens are allowed to travel, and measured
on a real token from the seeded stack rather than read off a struct. Casdoor's **`JWT`
token format embeds the user record** in the payload, and the bundle must use that
format: the alternative `JWT-Standard` drops `groups` from the token, and `groups` is
where the roles this platform maps actually ride. A JWT payload is base64url, not
encrypted, so whoever holds the token can read all of it.

What that record contains is better than the description sounds and not nothing:
`password`, `totpSecret` and `hash` all come back **blanked**, but `passwordSalt`
**does** ride in the token. A salt is not a secret the way a password is — its job is
to defeat precomputation across users, and it buys an attacker nothing without the hash
that is not there — but it is a per-user value out of the IdP's own user table that
leaves the IdP with every token issued. So treat one of these tokens as *the user
record*, not as a handful of claims: keep it out of logs and proxy traces, keep the
lifetime short, and do not hand it to a third party the way an opaque access token
could be handed over.

#### What you own

- **Bumping the image.** The bundle pins a version; keeping it current is yours.
  Casdoor ships several releases a week, and the posture above is version-sensitive —
  re-read it when you bump, because the mitigation for eight of the nine CVEs is
  configuration that a future release could rename or restructure.
- **Everything dev-shaped about the compose profile.** It seeds **well-known dev
  accounts**, publishes the proxy on loopback only, and keeps the IdP's users in a
  second database inside the same bundled Postgres — so `docker compose down -v`
  destroys the user store along with the platform's data, and the regenerated signing
  certificate invalidates every token issued before the wipe. None of that is a
  production posture; it is a laptop's. Real accounts, real secrets, and a database
  lifecycle you actually chose are the price of running this bundle for real.
- **Editing what the seed created — and knowing which edits survive.** The compose bundle
  keeps `initDataNewOnly=false` deliberately, because it is the only setting under which
  the seed owns Casdoor's own `built-in/admin`: Casdoor creates that global administrator,
  with its publicly documented default password, *before* it reads the seed file, so
  `true` would leave that credential in place on every boot. The cost is that every
  entity the seed **names** is re-applied on restart, so an edit to those four accounts,
  to the `map-console` application (its 24-hour token lifetime included) or to the three
  groups reverts. Entities the seed does not name are untouched, so a user you add in the
  admin UI survives. Change a seeded value in the seed file, not in the UI; change
  anything else wherever you like. The Helm chart shares that seed byte for byte and makes
  the same choice for the same reason, with two differences that follow from a cluster IdP
  being *published* where a laptop's is not: the three demo accounts above are dropped from
  the render entirely, and `built-in/admin`'s password comes from the required
  `casdoor.adminPassword` rather than this file — so on Kubernetes there is no committed
  credential to replace, only one you supply.
- **The optional role mapping.** `IDENTITY_ROLE_MAP` applies on each admitted IdP
  sign-in in both OIDC and trusted-proxy modes. A match sets the stored role and
  makes the IdP its source. A formerly mapped person with no match returns to
  `user`; a never-mapped person keeps the stored role. Legacy `viewer` entries
  now mean `user`, so map people to `developer` if they must read. A wrong claim
  name can therefore demote mapped people to `user`. The IdP reaches the platform
  only at native sign-in. Public `/v1` never signs a human in. A still-valid older
  proxy assertion can reapply its mapped role at a later sign-in. IdP changes
  take effect when the platform receives updated claims. Local deactivation refuses the
  principal regardless of mapping. There is no automatic IdP synchronization.

### 10. Management-key lifecycle

Numbered last because it shipped last (plan 32,
[#378](https://github.com/OpenSDLC-Dev/managed-agent-platform/issues/378)); read it
beside §6, whose environment-key lifecycle it parallels.

Plan 69 slice 3 separates key ownership from the issuer's audit identity.
New human-issued keys belong to the caller, or an active service account an admin
names with a browser cookie. Omitted or null `principal_id` means the human caller,
which is authenticated by the native browser session. Historical rows are not
backfilled. Owned digests remain separate from historical authentication columns.
Unowned credentials cannot authenticate, issue keys or delegate model work.

Public owned-key admission now reads the active owner's current stored role.
Both `x-api-key` and issued-prefix Bearer work on public management `/v1` routes.
Owned keys cannot enter private key/member/service-account/proxy routes or gateway administration.
From slice 4, gateway inference admits an active developer or admin owner without a grant.
Demotion changes new requests' permissions; a removed or foreign-organization owner gets 401.
Already-open public streams keep their existing lifetime; key withdrawal does not
close them. The private cookie proxy's 15-second withdrawal bound is separate.
API-key use never refreshes IdP mapping, profile or last-seen fields.
Migration 0061 refuses new human-unowned INSERTs from old replicas, including
prepared statements. Historical rows and allowed metadata updates survive.
Removing an owner archives every owned key; restoring the owner restores no key.
Removing a human issuer does not archive keys owned by a service account.
Compose and Helm pin the published native-only Console image.

#### Organization spending limit

An organization admin can read `GET /admin/v1/spend-limit` with a native browser
session. Send `PUT /admin/v1/spend-limit` with the same cookie, Origin, CSRF and
`{"limit_minor":10000}` for a monthly cap of 100 yuan. Use `0` to pause model
calls until an admin changes the limit, even across monthly resets. Use `null`
to disable the cap. Disabling the cap preserves settled usage.

The response shows `currency` (CNY), `limit_minor` (whole fen), `settled_cny`
(exact yuan as a decimal string), `reached` and `resets_at` (the next UTC month).
The gateway checks the total across all workspaces at admission. At the cap,
generation and token counting return HTTP 400. Model lists stay available.
Calls already admitted can finish above the cap.

Set all four per-million token prices in CNY on each deployment before enabling
the cap. Zero rates are valid. The gateway skips incomplete and foreign
quotes, including prices that change between routing and dispatch. With both
limits active, each model in the session roster needs at least one eligible
target. Runtime and search prices still apply to the session budget.
If you turn off the organization cap, the next turn of a session with a CNY
budget needs complete prices on every eligible target again. A missing price
pauses the affected thread and preserves its budget. Restore all missing
prices, or re-enable the cap if every required model still has at least one
eligible target with a complete CNY price. Then send a new message to that thread.

If the organization has no remaining allowance or no eligible price exists,
a session gets a `session.error`. The affected thread pauses with
`budget_reached` and incurs no model charge for the refused call. Grading
leaves the outcome open. Restore the price or allowance and send a new
`user.message` to continue. For a paused child, include its
`session_thread_id`. Editing a limit alone does not resume these threads.
Missing usage after an actual upstream call still leaves its cost unknown.

Each attempt locks its own rates before dispatch. Settlement uses the model
usage reported at completion, including session calls and paid deployment
tests. Token counts, sandbox time and web searches do not add charges to this
total.

The gateway saves priced CNY usage in `modelgateway.pending_usage` before
posting the ledger and rollups. Recovery preserves the price and completion
time. If the receipt insert fails before commit, the gateway tries the
ledger directly only while the recording context remains active. The gateway
skips this fallback on cancellation or timeout. It also skips it after a lost
commit reply to avoid double billing. An outage before either write succeeds
can leave usage unrecorded.
Never retry a model call to repair the ledger.

The gateway retries pending receipts at startup and hourly. With an active
limit it also reconciles them before admitting new calls. If settlement still
fails, new model requests return HTTP 400 and affected session threads wait
for a new message. Uncapped organizations can continue making requests.

Drain old gateway and brain replicas before enabling the cap. Older brains
can terminate a session after a refusal. Migration 0087 leaves
earlier usage unclassified. Only calls with complete CNY quotes recorded by
updated replicas enter the monthly total, including while the cap is disabled.
Deleting expired request rows does not lower that total.

In `GET /admin/v1/usage/requests`, `cost_currency` identifies the currency
recorded at settlement. It is `null` for historical rows, missing usage or
incomplete prices. Daily sums can combine currencies. Use the spend limit
endpoint for the monthly CNY total.

#### Gateway model budgets and usage

Organization budgets apply to each public model alias across keys and protocols.
All wildcard matches share `*`. Unowned keys have no admission; per-key grants and budgets are retired.
Use a native admin cookie with Origin and CSRF to replace a budget at
`POST /admin/v1/rate_limits/{model}`. Encode the alias in the URL, including slashes.
The body must name `requests_per_minute`, `input_tokens_per_minute` and
`output_tokens_per_minute`. Each value is a positive integer, or `null` for unlimited.
Each field name must appear exactly once, with the spelling shown above.
`GET /admin/v1/rate_limits` lists budgets for a human developer or admin cookie.
Only native browser sessions can use these routes.
Proxy assertions attached to native browser requests supply no authority here;
the cookie still requires current membership, Origin and CSRF for writes.

The database uses fixed minute windows. Token counts arrive when the response ends;
requests already in flight can exceed the token limit. Cache writes count as input;
cache reads do not. A refusal returns 429 and `Retry-After`. Limits share one
organization budget: no workspace boundary protects one credential from another.
Published-model calls, including token counting, use these budgets. Deployment
diagnostics address a deployment directly and have no public-alias budget.
TPM counts only usage parsed from a supported upstream response shape. Missing
or unsupported usage adds no tokens; RPM still applies.

Usage requests retain `api_key_id` and add nullable `principal_id`. Daily reads
combine a principal's keys unless `api_key_id` is explicitly filtered. Both usage
routes accept `principal_id`. Historical calls remain attributed to their original key.
Before starting the first updated platform service, pause new gateway inference
and deployment diagnostics, then drain accepted calls. Migration 0062 holds
exclusive locks on usage tables while it indexes and backfills retained totals.
A long backfill can exceed live writers' ten-second ledger deadline and lose usage.
Keep traffic paused until startup migrations finish. Mixed old/new writers are
compatible after that schema expansion.
Keep migrations 0062/0063 during binary rollback. Old gateway replicas refuse owned
keys and do not enforce organization budgets; drain them before relying on those budgets.

#### Initiators and delegated inference

A session keeps the initiator that authorized its creation. Removing that member
or archiving its service account stops the next model turn, including grading and
direct-provider calls. Demotion alone does not stop it. Already queued tool calls
can finish. Session history stays readable under the existing resource permissions.
No route changes a session's initiator. Start long-lived work under a service account
when it must outlive a person's membership.

Native administrators can read or replace a deployment initiator at
`/api/console/organizations/default/deployments/{id}/initiator` with a browser cookie.
POST requires Origin and CSRF, and a body containing `principal_id` with an active
`svac_...` ID. Only future scheduled sessions inherit that setting. Manual runs use
their caller. A removed scheduled initiator produces `unknown_error` and pauses the
deployment; selecting a service account does not unpause it. Dreams retain their
creator and fail through their session's normal `internal_error` path.

The brain mints one `itk_` bearer per admitted model-turn claim. Its hash is stored
separately from API keys. Claim completion, expiry or reclaim invalidates it; timely
lease renewal preserves it. The gateway rechecks membership on every call and binds
usage to the claim's session. Its only scope is inference, including model listings
and token counting. Management and worker routes refuse it. It shares public-alias
organization budgets. The default gateway route sends it through
`delegated_inference: true`. Direct routes retain their vendor credentials and
never receive the claim token. A delegated route refuses static keys and auth headers.

Migration 0064 backfills initiators from `created_by`. Historical unowned IDs remain
for audit but authorize no new model turn or scheduled run. Outstanding legacy tokens
are also refused. Missing initiators fail their next turn; deployments auto-pause.
Role changes alone do not stop existing member-owned work.
Keep the historical columns and migrations during binary rollback.
See the [upgrade note](./UPGRADING_PLAN69.md) before retiring compatibility data.

#### Owned-key rollout and rollback

Deploy and validate slice 2's native cookie routing before removing public human
admission. A legacy SSO resource BFF forwards an IdP token to public `/v1`; that
path no longer works. Verify login and private resource access on the deployed
origin. Source support alone is not deployment evidence. No key fallback is added.

- Old native Console requests that omit `principal_id` create self-owned keys on
  the new control plane. New explicit-owner forms receive 404 from an old receiver;
  they do not retry without ownership.
- Old control-plane replicas cannot authenticate owned digests. Migration 0061
  also refuses their human-unowned issuer. Use a coordinated maintenance or drain
  window: safe refusal is not uninterrupted availability.
- Keep migrations 0060/0061 during binary rollback. Never copy owned digests to
  `key_hash`, clear owners, undo tombstones or restore archived keys. An old binary
  is not a working owned-key service or human-issuance rollback. Restore the
  corrected new control plane to recover that functionality.
- Every unowned credential is refused. Before upgrading, configure login and issue
  replacement owned keys in Console. Do not copy owned digests into historical columns.

#### Issued API credentials

All API keys are issued through Console. Administrators can read the unowned
historical rows retained after [upgrade cleanup](./UPGRADING_PLAN69.md#cleanup-after-acceptance).
Those credentials cannot authenticate. The platform generates each secret —
256 bits of CSPRNG behind an `sk-map-api01-` prefix — returns it exactly once in
the issuing response, and stores only its SHA-256 hash. Nothing can render the
value again, so a lost key is reissued, never recovered; what survives is a
`partial_key_hint`, masked by anchoring on the known prefix rather than on the
value's last separator, because base64url's alphabet contains `-` and a
last-separator rule would publish most of a minted key. Several live keys may
share a name here, matching the reference.

A key has three settable states and one derived one. `active` authenticates.
`inactive` is a **disable you can undo** — the reversible state, and the one to
reach for when you are not certain. `archived` is **permanent**, and permanent
here means an archived key cannot be patched at all: not un-archived, not
renamed, not archived a second time, and not even with an empty body. A retried
archive is an error rather than a no-op, which is worth knowing if you script
against this surface — as is the fact that an empty patch, which succeeds
harmlessly on a live key, becomes an error once the row is archived or lapsed.
`expired` is not settable — it is computed at read time from `expires_at`
**against the database's clock**, so new requests cannot authenticate a lapsed
key. No sweeper is involved. Already-open public streams are not reauthenticated.

Where those overlap, the precedence is **`archived` > `expired` > what you set**.
A key you disabled and then let lapse reads `expired`, not `inactive` — the clock
outranks your own action. A key you archived after it had already lapsed reads
`archived`, because retirement is the more final fact and the one you chose.

Expiry itself is the caller's choice: an absolute instant supplied at issue, with
no duration vocabulary, and **absent means never**. An instant already in the
past is accepted and mints a key that is born `expired` — useless, but refused by
the credential path from its first request, so it is inert rather than dangerous.
Once a key has lapsed, the **only** operation left is archiving it: re-activating,
disabling, renaming and the empty patch are all refused. So a lapsed key cannot
be tidied up by renaming it — retire it and issue a replacement.

Every rule in these two paragraphs was measured against the reference console
rather than inferred ([#389](https://github.com/OpenSDLC-Dev/managed-agent-platform/issues/389)).
Three of them contradict what this platform shipped first, which is why they are
stated this precisely.

What you own:

- **Who may mint and manage one.** Human developers see and manage only their
  owned keys, not historical unowned keys they merely created. Admins see every
  row and manage keys issued by a principal. Historical preset rows remain immutable; `can_manage` is a
  list-only permission hint, not permission to bypass lifecycle guards.
  These are conservative local rules; lower-human-role reference behavior is
  still unconfirmed. The four private key routes require developer, while workspace
  reads, environment-key administration and Memory redaction retain admin.
  An admin cookie may name an active service account, never another human.
  Issuing and updating management API keys requires a browser session.
- **Withdrawal during a key mutation.** The body is read before any authority
  lock. The transaction then locks principals, rechecks current human authority
  and any selected browser session, and holds these locks through commit.
  Target key locks come last, followed by a separate database-clock expiry check.
  A removal that commits first prevents issuance. If issuance commits first,
  removal waits and then archives the newly owned key. Invalid update bodies
  disclose their error only for a currently visible target, without locking it.
- **Provisioning.** The operator surface is the console API — off the `/v1` wire,
  under `/api/console/organizations/default/workspaces/{workspace}/api_keys`.
  Note the prefix: `/api/console/`, not the `/api/oauth/` the environment-key
  surface uses. Both mirror the reference, which runs two dialects on two
  surfaces, and each of ours keeps the one it was recorded under.

  Use Console to issue, disable or archive a key. The raw secret appears only in
  the issuance response. Keep it out of recordings and logs.

- **Rotation cadence.** Rotate a key by issuing its replacement, rolling that value out, and
  archiving the old one — in that order, so nothing is ever without a live
  credential. Issue one key per consumer (a CI runner, a service, an
  operator's laptop) rather than sharing one, for the same reason environment
  keys are per-host: the blast radius of a leak is then one consumer, and
  archiving is a rolling operation.
- **Management key expiry.** A management key expires only if you set an
  expiration date. Set one on each key you issue to a machine unless you
  already rotate it independently of its expiry.
- **Transport secrecy.** Terminate TLS in front of the control plane, and keep
  the value out of images, logs, and shell history. `raw_key` appears in exactly
  one response body and nowhere else, which makes the issuing call the one to
  keep out of a terminal recording.

### Host and runtime isolation

The sandbox runs untrusted, model-directed commands, so the strength of the
container boundary is the strength of your isolation. The platform does not pin a
hardened runtime, so choose one: a sandboxing runtime such as **gVisor** or
**Kata Containers**, or at minimum user-namespace remapping alongside the
hardening in §2–4.

On **Kubernetes** this is a `RuntimeClass` decision, and the platform wires it:
`SANDBOX_K8S_RUNTIME_CLASS` puts a `runtimeClassName` on every sandbox pod, and
the Helm chart exposes it as `sandboxRuntimeClass.name` — with an opt-in
`sandboxRuntimeClass.create` that also creates the cluster-scoped `RuntimeClass`
object. Naming a RuntimeClass the cluster does not define makes the kubelet
refuse the pod, which is the fail-closed direction. What remains yours is running
the handler on the nodes (gVisor's `runsc`, Kata's) — nothing the chart can do
for you. On **Docker** there is no per-container equivalent: the runtime is a
daemon-level choice (`--default-runtime`, or userns-remap).

The RuntimeClass applies to the entire pod. Every cloud sandbox requires
a gate sidecar that uses `CAP_NET_ADMIN` to install an iptables owner-match
ruleset. [GKE Sandbox](deploy-gcp.md#gvisor) cannot install that ruleset.
Test your runtime with a real sandbox before rolling it out.

### Sandbox node placement (Kubernetes)

A hardened runtime bounds what a sandbox can do on its node. Which node it lands
on is a separate question, and on a shared cluster it is the one that decides
what a container escape reaches: a sandbox scheduled beside the control plane, a
database, or a CI runner is a sandbox one bug away from them.

The platform puts your placement on every sandbox pod —
`SANDBOX_K8S_NODE_SELECTOR` (comma-separated `key=value`) and
`SANDBOX_K8S_TOLERATIONS` (a JSON array of Kubernetes `Toleration` objects), the
chart's `sandboxPlacement.nodeSelector` / `.tolerations`, which take ordinary
Kubernetes shapes and encode them for you. Empty applies nothing, which is the
default and today's behaviour.

Building the pool is yours, and the isolating configuration is the **pair**: a
node pool labelled so the selector finds it, **and** tainted so other workloads
do not land there. A label alone keeps sandboxes on the pool but does not keep
anything else off it; a taint alone keeps others off but then needs the matching
toleration here, or the sandboxes cannot schedule onto the pool either. Note what
a taint is and is not: it repels pods that carry no matching toleration, so a
workload with a cluster-wide wildcard toleration still lands on the pool. Keeping
those off it is yours as much as the taint is. Keep the platform's own Deployments elsewhere — the chart's
`executor.nodeSelector`/`executor.tolerations` place the executor, and are
deliberately a different setting from `sandboxPlacement`.

Both values are parsed when the executor (or BYOC worker) starts, against the
rules the API server itself applies at pod-create time, and a value that would
fail there **fails that startup** instead — an ill-formed selector entry, a label
key or value outside the syntax, a toleration the pod-create validator refuses.
Left to the pod, each of those fails every session's Provision for the life of
the deployment rather than once at boot.

Three boundaries on that, stated rather than left to be discovered. A
*well-formed* selector naming a label no node carries is accepted: its pods stay
`Pending`, and only the cluster could have answered, which the parse runs too
early to ask. The `Lt` and `Gt` toleration operators are accepted although a
cluster without the alpha `TaintTolerationComparisonOperators` feature gate — the
default, including GKE — refuses them at pod create; they are real fields of the
pinned Kubernetes type, so refusing them here would break a cluster that turns
the gate on. Their *values* are held to the server's rule even so: a canonical decimal
integer that fits in 64 bits, so `5`, `0` and `-5` pass while `0100`, `+5` and
`-0` do not. And placement binds when a sandbox pod is **created** — like `RuntimeClass` and the
`SANDBOX_*` containment, it is not re-applied to a pod the executor adopts, so
sandboxes already running when you enable a pool stay where they are until their
sessions end.

### Single-tenant daemon trust (Docker backend)

The Docker backend drives the host daemon to run sibling sandbox containers, which
means the executor mounts the Docker socket (`/var/run/docker.sock`) — **full
daemon access**. This is a local-development convenience; the production path is
the Kubernetes backend. The `ours` label the provider checks when adopting an
existing container guards against *accidents* on a single-tenant daemon (a
name collision, a container left by an earlier deployment); it is explicitly
**not** a trust boundary against a hostile actor with daemon access, who already
controls every sandbox on the host. If you run the Docker backend, treat the
daemon and every container on it as one trust domain.

### Mounted-repository skills

A session that mounts a `github_repository` gets the skills in the
checkout's `.claude/skills` directory, and those in a subdirectory's
`.claude/skills` once the agent reads a file below it. The agent is told of
each one, and it reads and follows a skill's `SKILL.md` as an instruction. The reference does
the same, and neither asks anyone to review those skills first (plan 65).

So mounting a repository trusts its skills. Anyone who can push to the
mounted branch can change what the agent does in the sessions that mount it.
The platform adds no gate here: what a session mounts is its creator's
choice. You own that choice. Mount repositories whose push access you
control, and pin a commit when a session must not follow a branch that
moves.

## Reserved seams and tracked gaps

This model is honest about what is not yet enforced. These are reserved seams
with tracking issues, not silent omissions:

- **`web_fetch` / `web_search` egress** — implemented (executor-process
  execution, deliberately outside the session gate — see §5 above), and
  in-platform bounding now exists: `WEBTOOL_ALLOWED_DOMAINS` (#225) fences the
  URL the model *names*, with entries validated at startup. What it cannot
  judge is where the reader backend's own fetch lands — a remote reader
  resolves the target and any redirects server-side (our adapters refuse to
  follow 3xx themselves), so an open redirect on an allowed host can still
  return a fenced-off domain's content. Neither Jina nor the platform's reader
  contract (one GET, the target in the path) has a per-request way to refuse a
  redirect or a field naming where the fetch landed, so the platform can
  neither enforce nor verify it. An operator running a self-hosted reader can
  configure that reader to refuse redirects — a mitigation the platform cannot
  check.
  Network-layer controls remain the hard boundary, and for where a
  fetch lands they sit on the reader's own egress — for a self-hosted reader,
  its egress policy — not on the executor's.
  [#47](https://github.com/OpenSDLC-Dev/managed-agent-platform/issues/47),
  [#225](https://github.com/OpenSDLC-Dev/managed-agent-platform/issues/225),
  [#831](https://github.com/OpenSDLC-Dev/managed-agent-platform/issues/831)
- **Console-issued Worker keys.** The [August 2026 acceptance runs](./HISTORY.md)
  verified per-host revocation with `ant beta:worker` on August 10
  ([#43](https://github.com/OpenSDLC-Dev/managed-agent-platform/issues/43))
  and tool execution on August 11
  ([#363](https://github.com/OpenSDLC-Dev/managed-agent-platform/issues/363)).
  See [section 6](#6-environment-key-lifecycle) for current permissions and rotation.
- **Sandbox `securityContext` / `runtimeClassName`** — **closed (#65).** The
  platform now sets cgroup limits and capability drops on every sandbox by
  default, and non-root, a read-only root filesystem and a hardened
  `runtimeClassName` on request (§2–4 above), and on Kubernetes a
  `seccompProfile` of `RuntimeDefault` on every sandbox pod (plan 20 slice 2 —
  the runtime's own filter, selected by the platform; it still authors none).
  Three limits remain, stated rather than papered over: Kubernetes has no
  per-pod process limit to set (the kubelet's `podPidsLimit`), Docker has no
  disk quota the platform can rely on across storage drivers (so the opt-in
  `SANDBOX_EPHEMERAL_STORAGE_BYTES` is Kubernetes-only), and AppArmor/SELinux
  profiles are still the runtime's defaults.
- **HTTPS from Cloud sandboxes** ([#166](https://github.com/OpenSDLC-Dev/managed-agent-platform/issues/166)).
  On Docker and Kubernetes, the gate checks the CONNECT destination and
  preserves end-to-end TLS inside the tunnel. A CLI using CONNECT sends
  placeholders in headers and bodies literally to the service. Expect
  authentication to fail. An absolute-form `https://` request sent to the
  proxy without CONNECT is different. The gate can read the request and
  substitute matching credentials before it opens TLS to the destination.
  Keep end-to-end TLS enabled. Switching to HTTP would expose the credential
  between the gate and the destination.
- **Self-hosted workers** ([#165](https://github.com/OpenSDLC-Dev/managed-agent-platform/issues/165)).
  Attaching a vault does not deliver its credentials to a worker. A poll can
  carry a `sessions_token` in `work.secret` when the session uses a memory
  store. Keep the poll response out of logs. Listing work or fetching a
  single item returns a null `secret`.

## See also

- [docs/ARCHITECTURE.md → Security invariants](./ARCHITECTURE.md#security-invariants)
  — the design-level invariants this model rests on.
- [docs/DIVERGENCES.md](./DIVERGENCES.md) — the single registry of deliberate
  divergences from the reference, including the egress, issuance, and K8s-fidelity
  entries cited above.
