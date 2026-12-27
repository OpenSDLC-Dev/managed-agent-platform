// Package sandbox is the "hands" boundary: a disposable per-session container
// where the built-in toolset executes. Cattle, not pets — a sandbox dying is
// one tool-call error, never a lost session, because all durable state lives
// in the event log.
//
// The surface is deliberately small. Higher-level tools (glob, grep, edit) are
// pure functions of Exec and the file primitives below, so they live once in
// the toolset layer instead of being re-implemented by every backend.
//
// Divergence from the plan, since amended: Attach exists but returns a handle
// only. Provision is idempotent per session — it returns the session's existing
// sandbox when one is running — and for a long time that was the only thing an
// executor needed, so there was no Attach at all. What it does not do is nothing
// else: Provision heals, and healing creates, replaces and restores. A caller
// that only wants to write a file into a sandbox the session already has must
// not be able to bring one into being, nor to have a merely slow one reclaimed
// out from under a running turn. Attach and AttachLocal make that distinction
// for runnable and local-only access. Neither takes a sandbox id: the
// session id derives the name on both backends, so there is still nothing to
// persist.
package sandbox

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sandbox/internal/execgroup"
)

// DefaultWorkdir is where a sandbox runs commands and where the toolset's
// relative paths resolve when Spec.Workdir is empty. It is one constant so
// those two can never disagree.
const DefaultWorkdir = "/workspace"

// MaxOutputBytes caps what Exec keeps from each of stdout and stderr. It is a
// memory guard on the executor, not the tool-result limit: a command that
// writes a gigabyte must not be able to kill the process that ran it. The
// command still runs to completion — the excess is drained and discarded.
const MaxOutputBytes = 1 << 20

// MaxFileBytes caps ReadFile. The sandbox's filesystem is agent-controlled, so
// a read is an untrusted-length allocation: refuse rather than truncate, since
// a silently half-read file is worse than a failed tool call.
const MaxFileBytes = 4 << 20

var (
	// ErrNotFound reports that the sandbox is gone (destroyed, or reaped by
	// the host). The caller's tool call fails; the session does not.
	ErrNotFound = errors.New("sandbox: no such sandbox")
	// ErrSpecMismatch reports a session's existing sandbox that was created from
	// a different spec than the one this provision asks for. The mismatched
	// settings are fixed at create (networking, image, workdir), so the sandbox
	// cannot be adopted; the provision fails closed rather than silently serving
	// the wrong containment, and removes nothing — replacement is an explicit
	// lifecycle the platform does not have. Both backends produce it, from
	// their twin `adoptable` checks (#29 docker, #296 k8s).
	ErrSpecMismatch = errors.New("sandbox: existing sandbox does not match the requested spec")
	// ErrGateShapeMismatch reports an existing owned sandbox whose egress-gate
	// shape (ungated vs gated, or paired with a different/retired gate) does not
	// match the requested Spec.Gate. Both backends refuse to delete an intact
	// sandbox inside Provision and return an error matching both
	// ErrGateShapeMismatch and ErrSpecMismatch so the caller can perform a safe
	// migration (sync memory, capture a workspace checkpoint, Reap, Provision,
	// and restore) or fail closed with the existing sandbox untouched.
	ErrGateShapeMismatch = errors.New("sandbox: existing sandbox gate shape does not match the requested spec")
	// ErrFileNotExist reports a read of a path that does not exist.
	ErrFileNotExist = errors.New("sandbox: no such file")
	// ErrIsDirectory reports a file read of a directory, or a write onto one.
	ErrIsDirectory = errors.New("sandbox: path is a directory")
	// ErrNotDirectory reports a path blocked by something that is not a directory
	// — a write to `/a/file/child`, or a read of it — the kernel's ENOTDIR. Like
	// ErrIsDirectory it describes the path the caller asked for, so a tool hands
	// it to the model, which can pick another path; left unclassified it would
	// reach the executor as a sandbox fault and the same doomed call would be
	// retried until the lease ran out (#71).
	ErrNotDirectory = errors.New("sandbox: path is not a directory")
	// ErrNotRegularFile reports a file read of a device, FIFO, socket, or other
	// non-regular file. Like ErrIsDirectory it describes the path the caller
	// asked for, not the sandbox failing, so a tool surfaces it to the model
	// rather than to the executor.
	ErrNotRegularFile = errors.New("sandbox: not a regular file")
	// ErrNotReplaceable reports a write onto a target that cannot be renamed
	// onto: a device node, or a file bind-mounted into the sandbox (/etc/hosts).
	// The write path is atomic by rename, and there the rename either fails —
	// rename(2) refuses a mount point with EBUSY — or, worse, succeeds and
	// *supplants* the node with a regular file instead of writing through it.
	// Both backends refuse instead and say why. Like ErrIsDirectory it
	// describes the target the caller asked for — the model can choose another
	// target, and a session with bash can write through this one by
	// redirection — so a tool hands it over as a tool
	// result rather than letting it reach the executor as a sandbox fault and
	// be retried until the lease runs out (#205).
	ErrNotReplaceable = errors.New("sandbox: target cannot be replaced")
	// ErrNotWritable reports a write refused because the temporary file cannot
	// be created — or a missing parent cannot be made, or the rename refused
	// where the temporary was the daemon's to create and the move the sandbox
	// user's to make — next to the target: a read-only root outside the
	// writable mounts, a root-owned parent under a non-root uid, a full disk. Like ErrIsDirectory it describes the path the
	// caller asked for, so a tool hands it to the model — which is exactly how
	// the reference toolset answers every write failure (plan 23) — rather
	// than letting it reach the executor as a sandbox fault and be retried
	// until the lease runs out (#306). It usually travels inside a
	// PathNotWritableError carrying the sandbox's own strerror text as the
	// reason.
	ErrNotWritable = errors.New("sandbox: target cannot be written")
	// ErrFileTooLarge reports a read of a file above MaxFileBytes.
	ErrFileTooLarge = errors.New("sandbox: file too large")
	// ErrSizeNotALength reports a streaming write whose declared size is not a
	// byte count at all. It exists because the one caller that could produce
	// one — a download with no Content-Length, which Go reports as -1 (#386) —
	// was blaming the stream for a number it had chosen itself.
	ErrSizeNotALength = errors.New("sandbox: size is not a length")
	// ErrUnframedStatus marks an exit status that came with no frame of the
	// script's (Frame) in an output the cap did not cut, so an image's startup
	// that ended the shell before the script began could have chosen it. A
	// *StartupExitError matches it (errors.Is), so a caller that would act on
	// a refusal takes it for no answer: StatPresence, whose Absent clones over
	// a checkout (#941).
	ErrUnframedStatus = errors.New("sandbox: the exit status came with no frame of the script's")
	// ErrOutputLost is a platform script that began, as its begin line on
	// either stream shows, and whose frame no stream carried whole: a stream
	// lost on its way, as client-go drops a failed stdout copy without a word
	// (#105). It is the transport's fault, not the image's (Frame.Unanswered).
	ErrOutputLost = errors.New("sandbox: the script began, and its output did not arrive whole")
	// ErrImageStartup is matched (errors.Is) by each error that says the
	// sandbox image's startup file kept a platform script from answering — a
	// *StartupOutputError and a *StartupExitError — so a caller that takes
	// either for the image's fault, never for an answer, asks once.
	ErrImageStartup = errors.New("sandbox: the image's startup file kept a platform script from answering")
)

// CheckWriteSize refuses a declared size that is not a byte count, and is the
// first thing every WriteFileStream does — before the target's directory is
// created and before a single byte is carried to the sandbox, so the refusal
// costs the caller nothing and leaves nothing behind. One implementation
// because it is one rule: left to each backend, both arrived at a refusal by
// accident and by different routes (a count nothing could equal; an archive
// writer's own complaint), each of them after the work was already done.
func CheckWriteSize(size int64) error {
	if size < 0 {
		return fmt.Errorf("%w (%d)", ErrSizeNotALength, size)
	}
	return nil
}

// PathNotWritableError gives the reason for ErrNotWritable. It carries a
// temporary path length diagnostic or the shell's raw strerror text, such as
// "Read-only file system". The toolset normalizes shell errors using the
// reference toolset's fsErrorMessage rules.
type PathNotWritableError struct {
	Path   string
	Reason string
}

func (e *PathNotWritableError) Error() string {
	if e.Reason == "" {
		return e.Path + ": " + ErrNotWritable.Error()
	}
	return e.Path + ": " + ErrNotWritable.Error() + ": " + e.Reason
}

// Is makes errors.Is(err, ErrNotWritable) answer for the wrapped form.
func (e *PathNotWritableError) Is(target error) bool { return target == ErrNotWritable }

// InstanceImage permits adoption of one previously prepared writable layer.
// It cannot select an image for a new container or Pod.
type InstanceImage struct {
	InstanceID string
	Image      string
}

// Spec is what a session's sandbox is made of. Image is a platform deployment
// choice (the wire's environment config has no image field); Networking comes
// from the environment.
type Spec struct {
	// SessionID is the sandbox's whole identity: both backends derive the
	// container or pod name from it, which is why no sandbox id is ever
	// persisted and any executor can find a session's sandbox again from the
	// session alone. Provision refuses a zero id.
	SessionID domain.ID
	// Image is what the sandbox is created from; Provision refuses an empty
	// one. It and Workdir are what every adoption compares, joined by
	// Networking only when the sandbox has no gate — a gated one's egress path
	// is already pinned by the pairing, so both backends skip that leg. What
	// selects this set is not that it is fixed at create (Env and Hardening are
	// too, and are deliberately adopted as created) but what a mismatch would
	// mean: a different image or workdir is a different sandbox rather than
	// this one found again, and a different network mode is a route out the
	// session never asked for. A mismatch is refused with ErrSpecMismatch
	// rather than served as if it matched — the one path that refuses for a
	// different reason being a gated K8s pod that never turns ready, whose
	// readiness error and reclaim deliberately precede the comparison so a pod
	// both wedged and mismatched is removed rather than stranded (k8s.go).
	Image string
	// PackageImage is an optional administrator-provided image containing
	// the environment's packages. A failed pull can leave a normal base
	// sandbox. The executor checks the actual Image before skipping installs.
	PackageImage         string
	PreviousPackageImage InstanceImage
	// StartPackageImage records a selection under the session lock just
	// before creating a prepared layer. Existing layers only consult the
	// durable selections left by interrupted creates.
	StartPackageImage    func(context.Context) (string, error)
	PendingPackageImages map[string]string
	// Workdir is where commands run and where the toolset's relative paths
	// resolve. Empty means DefaultWorkdir, resolved by the provider before the
	// adoption comparison, so an empty spec and an explicit "/workspace" are
	// the same sandbox rather than a mismatch.
	Workdir string
	// Networking is the session's egress policy. What a backend does with it
	// depends on Gate: with a gate the gate enforces it and the backend leaves
	// the sandbox's own networking to the pairing, without one the backend
	// applies its own fail-closed containment (Docker's NetworkMode, the K8s
	// route-flush init container) — which is what the adoption compares in that
	// ungated case, each backend reading back its own expression of it.
	Networking domain.Networking
	// Env is injected at provision time and visible to every tool exec (nil =
	// none). What the executor puts here is the vault env-var placeholders and
	// only those (sandboxEnv, internal/executor) — the egress-proxy variables
	// are the gate's, injected by whichever backend runs it and reserved
	// against callers below, so a sandbox's secrets and its route out arrive by
	// different doors. Both backends thread Env in the same way, so the
	// behavior is identical across Docker and Kubernetes.
	//
	// Keys must be valid environment-variable names (ValidateEnv); an invalid
	// key fails provisioning on both backends rather than diverging (Docker
	// would fold a '=' into the value, Kubernetes would reject the pod). Values
	// are unconstrained opaque strings.
	//
	// That check is the grammar and nothing else. A name the platform reserves
	// passes it — PATH, the loader and shell hooks, the proxy variables the
	// sandbox's route to its gate depends on (ReservedEnvName) — because being
	// reserved is not a grammar rule and the platform's own trusted injections
	// go through the same check. A caller filling Env from an untrusted source
	// (a vault credential's secret_name is the one that exists) therefore drops
	// those keys itself rather than letting them reach ValidateEnv: a rejected
	// map fails the whole provision, so one bad credential would reclaim-loop
	// the session.
	//
	// Env is bound when the sandbox is first created. Provision is idempotent
	// and adopts a session's existing sandbox without re-applying a changed Env
	// — fixed at create, as Networking is, though the two part ways on a
	// mismatch: a changed Networking is refused at adoption (ErrSpecMismatch,
	// #29/#296) where a changed Env is silently kept. A caller
	// that re-provisions a session must therefore keep its Env stable; the
	// egress gate relies on this by minting stable per-session placeholders and
	// resolving their live values at egress rather than re-injecting them.
	Env map[string]string
	// Hardening is the containment the provider applies when it creates the
	// sandbox — cgroup limits, capability drops, a non-root uid, a read-only
	// root filesystem. The zero value applies none of it, which is what a
	// provider did before the field existed; the platform's own defaults are
	// resolved by HardeningFromEnv in the binaries that provision sandboxes.
	// Like Env it is bound at create and not re-applied to an adopted sandbox.
	// See Hardening for what each backend can express.
	Hardening Hardening
	// Gate, when non-nil, tells the provider to run a per-session egress gate
	// sidecar: a gate container (Gate.Image, on the deploy network, holding
	// CAP_NET_ADMIN) that owns the network namespace and installs owner-match
	// iptables, with the sandbox joining that namespace and reaching the network
	// only through the gate's loopback proxy (the provider points the sandbox's
	// HTTP_PROXY there — a deployment detail it owns, not the caller's env). nil =
	// ungated fallback when no gate image is configured. The executor sets it
	// for every cloud session (both `limited` and `unrestricted`, with or
	// without vaults) whenever configured; both backends consume it — Docker as
	// a gate-pair the sandbox joins, K8s as a native sidecar in the sandbox's pod.
	Gate *GateSpec
	// A finished Pod may still carry a Gate even if its replacement
	// does not. Retire only that Pod's token before removing it.
	GateTokenRetirer GateTokenRetirer
}

// CreationImage prefers the matching package image on a fresh provision.
func (s Spec) CreationImage() string {
	if s.PackageImage != "" {
		return s.PackageImage
	}
	return s.Image
}

// PackageImageLabel links an interrupted create to its durable selection.
// It grants no access and is ignored after the instance ID has been bound.
const PackageImageLabel = "dev.opensdlc.managed-agent-platform.package-image-id"

// PreparedInstance reports the provider's observed label, including on
// adoption or a create conflict. A sandbox using the base needs no label.
type PreparedInstance interface {
	PackageImageIntent() string
}

// LabelPackageImage must run after the absence check and before create.
// The provider may retry the same request with the same label.
func (s Spec) LabelPackageImage(ctx context.Context, labels map[string]string) error {
	if s.PackageImage == "" || s.StartPackageImage == nil {
		return nil
	}
	intent, err := s.StartPackageImage(ctx)
	if err != nil {
		return fmt.Errorf("record package image selection: %w", err)
	}
	if intent == "" {
		return errors.New("empty package image selection")
	}
	labels[PackageImageLabel] = intent
	return nil
}

// CanAdoptImage also recognizes an interrupted create. A pending image
// never changes CreationImage or relaxes an already-bound identity.
func (s Spec) CanAdoptImage(actual, instance, intent string) bool {
	if s.AcceptsImage(actual, instance) {
		return true
	}
	return instance != "" && actual != "" && intent != "" && s.PendingPackageImages[intent] == actual
}

// AcceptsImage applies to existing instances and the winner of a create race.
func (s Spec) AcceptsImage(actual, instance string) bool {
	return actual != "" && (actual == s.Image || actual == s.PackageImage ||
		(instance != "" && s.PreviousPackageImage == (InstanceImage{InstanceID: instance, Image: actual})))
}

// Default resource limits applied to every egress-gate sidecar container
// independently of the sandbox's own Hardening caps (plan 70 slice 2). The
// gate buffers plain-HTTP bodies outside the sandbox's cgroup, so it always
// receives explicit bounds on memory, CPU, and PIDs (Docker). Kubernetes
// ephemeral storage is intentionally opt-in (0 by default) because Kubernetes
// folds restartable init-container ephemeral-storage limits into PodLimits,
// which would otherwise cap an unbounded sandbox's own disk usage.
const (
	DefaultGateMemoryBytes int64 = 256 << 20 // 256 MiB
	DefaultGateCPUMillis   int64 = 500       // 0.5 CPU
	DefaultGatePidsLimit   int64 = 128
)

// GateResources configures the resource limits for a session's egress-gate
// container. Non-positive MemoryBytes, CPUMillis, and PidsLimit select the
// corresponding DefaultGate* value so a gate container is never provisioned
// without memory/CPU/PID bounds. EphemeralStorageBytes is applied on
// Kubernetes only when positive.
type GateResources struct {
	MemoryBytes           int64
	CPUMillis             int64
	PidsLimit             int64
	EphemeralStorageBytes int64
}

// Effective returns r with any non-positive MemoryBytes, CPUMillis, or
// PidsLimit filled from the platform defaults and CPUMillis capped so NanoCpus
// conversion cannot overflow int64. EphemeralStorageBytes stays 0 when unset.
func (r GateResources) Effective() GateResources {
	if r.MemoryBytes <= 0 {
		r.MemoryBytes = DefaultGateMemoryBytes
	}
	if r.CPUMillis <= 0 {
		r.CPUMillis = DefaultGateCPUMillis
	} else if r.CPUMillis > maxCPUMillis {
		r.CPUMillis = maxCPUMillis
	}
	if r.PidsLimit <= 0 {
		r.PidsLimit = DefaultGatePidsLimit
	}
	if r.EphemeralStorageBytes < 0 {
		r.EphemeralStorageBytes = 0
	}
	return r
}

const maxCPUMillis = (1<<63 - 1) / 1_000_000

// GateSpec configures a session's egress-gate sidecar. The provider mints the
// gate's per-session token via TokenMinter, and only when it creates the pair
// (never when it adopts an existing one) — so a re-provision, which is the normal
// path for every tool call after the first, does not revoke the token a
// still-running gate is using. The token is therefore not carried here.
type GateSpec struct {
	Image           string // the gate container image (built with `docker build --target gate`)
	ControlplaneURL string // the gate fetches its per-session config from here
	// TokenMinter mints the gate's per-session token in two steps — generated in
	// memory before the create, persisted only once this provider has won it, so
	// an adoption never revokes the token a running gate is using (the full
	// argument is on GateTokenMinter). It must be non-nil wherever a GateSpec is:
	// both backends call it unconditionally on the create path.
	TokenMinter GateTokenMinter
	// OTelEndpoint and OTelInsecure carry the deployment's OTLP collector config
	// into the gate container so its egress_request spans export to the same
	// collector as the rest of the platform (observability is built in, not bolted
	// on). The gate is a separate process that does not inherit the executor's
	// environment, so its telemetry endpoint must be handed to it explicitly. Empty
	// OTelEndpoint means no collector configured — the gate runs without an
	// exporter, exactly as the executor does with an empty endpoint.
	OTelEndpoint string
	OTelInsecure bool
	// Resources bounds the gate sidecar container independently of
	// Spec.Hardening. Zero fields take the DefaultGate* values.
	Resources GateResources
}

// GateTokenMinter mints a per-session gate token in two steps so the provider can
// persist it only after it wins the create race for the gate container. Generate
// returns a fresh plaintext token in memory without any durable effect; the
// provider puts it in the new container's GATE_TOKEN and, only once the create
// succeeds, calls Persist to record its hash as the session's live token. A
// provider that instead adopts an existing gate (the normal path for every tool
// call after the first) never calls either method, so it never revokes the token
// the running gate is already authenticating with — and a create that loses the
// race (409) discards its generated token unpersisted, leaving the winner's
// intact. The executor binds Persist to the session lock connection
// for the lifetime of this Provision call.
type GateTokenMinter interface {
	// Generate returns a fresh gate token in memory, with no durable effect.
	Generate() string
	// Persist records token as sessionID's live gate token (by hash). The provider
	// calls it only after creating the gate container with that token.
	Persist(ctx context.Context, sessionID domain.ID, token string) error
	GateTokenRetirer
	GateTokenChecker
}

// GateTokenChecker verifies one exact credential for a session.
type GateTokenChecker interface {
	GateTokenState(ctx context.Context, sessionID domain.ID, token string) (domain.GateTokenState, error)
}

// GateTokenRetirer invalidates one credential. A replacement Gate may
// already have persisted a different token for the same session.
type GateTokenRetirer interface {
	RevokeIfCurrent(ctx context.Context, sessionID domain.ID, token string) error
}

// ReapGuard fences an executor's teardown. Snapshot immutable provider IDs
// first, then call Retire on the session lock connection. A lost lock must
// prevent retirement. A lock lost after retirement must leave any successor
// outside the snapshot. InstanceID binds a migration to the exported source.
type ReapGuard struct {
	InstanceID string
	Retire     func(context.Context) error
}

func (g ReapGuard) Authorize(ctx context.Context, instance string) error {
	if g.Retire == nil {
		return errors.New("missing sandbox teardown authority")
	}
	if g.InstanceID != "" && g.InstanceID != instance {
		return errors.New("sandbox changed before teardown")
	}
	return g.Retire(ctx)
}

// GateTokenRevoker revokes a session's live gate token — the teardown half of
// GateTokenMinter, split into its own interface because it must be reachable
// from an ungated Spec (Gate == nil, so there is no GateSpec to carry it).
// Revoke is idempotent: a session with no live token is a no-op, which lets a
// provider revoke before tearing a stale gate pair down and safely retry both
// if the teardown fails partway. The executor's implementation backs both
// interfaces with internal/gatetoken over the same pool.
type GateTokenRevoker interface {
	Revoke(ctx context.Context, sessionID domain.ID) error
}

// ValidateEnv reports whether every key in a Spec.Env map is a valid
// environment-variable name — [A-Za-z_][A-Za-z0-9_]* — the portable grammar
// both backends inject unchanged. Both call it before rendering so a bad key is
// one clear error, not a silent Docker mis-parse or an opaque Kubernetes pod
// rejection. Values are never constrained.
func ValidateEnv(env map[string]string) error {
	for k := range env {
		if !ValidEnvName(k) {
			return fmt.Errorf("sandbox: invalid environment variable name %q", k)
		}
	}
	return nil
}

// reservedEnvNames are variables an untrusted source must not be allowed to set
// in a sandbox: injecting an opaque value over one of these breaks the sandbox
// or subverts how it launches processes. PATH governs binary resolution for the
// bootstrap (`/bin/bash -c "mkdir … && sleep …"`, unqualified) and every tool
// exec, so overriding it with a placeholder makes the container exit before it
// serves work — a reclaim-loop. LD_PRELOAD/LD_LIBRARY_PATH/LD_AUDIT are dynamic
// loader hooks and BASH_ENV/ENV are shell-startup hooks — process-injection
// surfaces. The egress-proxy variables the gate injects (HTTP_PROXY/HTTPS_PROXY/
// NO_PROXY, upper- and lower-case) are the platform's own, set after this filter;
// they are reserved here so a vault credential's secret_name cannot shadow them
// and divert or cut the sandbox's route to its gate.
var reservedEnvNames = map[string]struct{}{
	execgroup.Name: {},
	"PATH":         {}, "LD_PRELOAD": {}, "LD_LIBRARY_PATH": {}, "LD_AUDIT": {},
	"BASH_ENV": {}, "ENV": {}, "IFS": {},
	"HTTP_PROXY": {}, "HTTPS_PROXY": {}, "NO_PROXY": {},
	"http_proxy": {}, "https_proxy": {}, "no_proxy": {},
}

// ReservedEnvName reports whether k is an environment variable the platform
// reserves — one a caller must not let an untrusted source (a vault credential's
// secret_name) set, because injecting over it would break or subvert the
// sandbox. Such a name is skipped like a name that fails ValidEnvName; it is not
// a grammar rule, so ValidateEnv (which the platform's own trusted injections
// also pass through) does not enforce it.
func ReservedEnvName(k string) bool {
	_, ok := reservedEnvNames[k]
	return ok
}

// ValidEnvName reports whether k is a valid environment-variable name —
// [A-Za-z_][A-Za-z0-9_]*. A caller assembling Spec.Env from an external source
// whose keys are not guaranteed valid (vault credential secret_names) uses it to
// drop the keys ValidateEnv would reject, rather than fault the whole provision
// on one bad name.
func ValidEnvName(k string) bool {
	if k == "" {
		return false
	}
	for i, r := range k {
		switch {
		case r == '_':
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z':
		case i > 0 && r >= '0' && r <= '9':
		default:
			return false
		}
	}
	return true
}

// ExecRequest runs Command through /bin/bash -c inside the sandbox's workdir.
// A zero Timeout means "no limit", and then only the context bounds the call.
type ExecRequest struct {
	Command string
	Timeout time.Duration
}

// MaxCommandBytes bounds an ExecRequest's Command. Each backend hands the
// command to its exec wrapper as one execve argument, which Linux caps near
// 128 KiB (MAX_ARG_STRLEN, 32 pages); past that the exec would fail before
// anything ran ("argument list too long"), which a backend could only report
// as a fault. The bound sits below the ceiling with room for the wrapper, and
// every backend's Exec refuses a Command past it before anything runs, with a
// *CommandTooLongError (CheckCommand). The toolset answers that refusal with a
// tool error — naming what the model can shorten where its input made the
// command long (glob's and grep's searches carry its pattern and path), and
// the platform otherwise — and the package-install pass, whose command grows
// with a client's list, refuses one past the bound itself, terminally and
// before its probe, as it refuses an invalid entry.
const MaxCommandBytes = 120 << 10

// CommandTooLongError is Exec's refusal of a Command past MaxCommandBytes:
// nothing ran.
type CommandTooLongError struct{ Bytes int }

func (e *CommandTooLongError) Error() string {
	return fmt.Sprintf("sandbox: a %d-byte command is over the %d bytes one exec argument can carry", e.Bytes, MaxCommandBytes)
}

// CheckCommand is the bound every backend's Exec applies before it runs
// anything (MaxCommandBytes).
func CheckCommand(command string) error {
	if len(command) > MaxCommandBytes {
		return &CommandTooLongError{Bytes: len(command)}
	}
	return nil
}

// ScriptPreamble opens every script the platform itself runs in a sandbox's
// shell. That shell is `bash -c`, so an image's BASH_ENV file runs in it first
// and can leave settings on that the platform's scripts are not written for.
// The preamble puts bash's defaults back for two kinds of them, and touches
// nothing else:
//
//   - errexit and an ERR trap, which set +e leaves on. A `chmod` or an `rm`
//     the scripts let fail on purpose, a status they read after the command
//     that set it, would end the script before it can classify a refusal.
//   - Settings that change what a glob matches, or its order: noglob,
//     GLOBIGNORE, GLOBSORT (bash 5.3), and the shopt options dotglob,
//     extglob, failglob, globstar, nocaseglob and nullglob. Under noglob the
//     outputs harvest lists nothing and the glob tool finds nothing; under
//     failglob a glob that matches nothing is an error. A script that wants
//     dotglob, nullglob or globstar turns it on itself. Privileged mode goes
//     first, since in it bash 5 keeps the ignore list of a GLOBIGNORE set
//     before it; turning it off sets the effective ids to the real ones,
//     which in a sandbox's shell they already are. Other settings that bear
//     on a match stay as the image left them: the locale, which a script
//     whose order depends on it sets itself, and the options bash turns on by
//     default (globskipdots, globasciiranges).
//
// The trap and privileged mode are reset under bash alone: dash calls ERR a
// bad trap, and BusyBox's sh exits on `set +p`. The shopt line is bash's too,
// and a POSIX sh, or a bash without one of its options (bash 3.2 has no
// globstar), passes over it without a word. A script framed by Frame.Open
// has the preamble already. It is the platform's scripts' alone: the model's
// commands do not run through it, and run under the image's glob options —
// though in the bash tool's own shell they run without the image's errexit
// and ERR trap, that shell turning both off before it restores its option
// snapshot (internal/sandbox/shell's template), while the image's nounset and
// pipefail carry there, and a `set -e` the model runs there carries from call
// to call. A bash the model starts itself (`bash -c`, a `#!/bin/bash` script)
// reads the startup file again, and runs under the image's errexit and ERR
// trap.
const ScriptPreamble = "set +e +f\n" +
	"if [ -n \"${BASH_VERSION-}\" ]; then trap - ERR; set +p; fi\n" +
	"unset GLOBIGNORE GLOBSORT\n" +
	"shopt -u dotglob extglob failglob globstar nocaseglob nullglob 2>/dev/null\n"

// Script is script as the platform runs it in a sandbox's shell, its preamble
// first (ScriptPreamble).
func Script(script string) string { return ScriptPreamble + script }

// CheckStatusScript is CheckCommand of script as ExecStatus runs it under
// label: the bound measured on the command Exec is handed, frame and preamble
// and all, for a caller that must know before it runs anything — the
// package-install pass refuses a list past it terminally, before its probe.
// Every frame's nonce has the same length, so a frame of its own measures the
// one ExecStatus makes.
func CheckStatusScript(label, script string) error {
	return CheckCommand(NewFrame(label).Wrap(script))
}

// ExecScript runs req's command in sb as a script of the platform's own
// (Script), refusing one past the bound (CheckCommand) before anything runs, as
// Exec would. Its status is no answer where an image's startup ended the shell
// before the script began, which it does not ask (#942): a script whose
// answer is its status belongs in ExecStatus, and one whose answer is its
// output in ExecFramed, and this one in neither, so neither the preamble nor
// its bytes can be left out of one.
func ExecScript(ctx context.Context, sb Sandbox, req ExecRequest) (ExecResult, error) {
	req.Command = Script(req.Command)
	if err := CheckCommand(req.Command); err != nil {
		return ExecResult{}, err
	}
	return sb.Exec(ctx, req)
}

// StartupOutputError is a backend's failure to read back what one of its own
// scripts answered because the sandbox printed past the output cap
// (MaxOutputBytes) ahead of it: an image's startup file — `ENV BASH_ENV`,
// which every shell the sandbox starts runs first — printing that much
// (#860). What names the answer that was lost. Ran says the call's command
// had already run when it was — an Exec whose exit record was pushed out — so
// running the call again runs the command again.
//
// The image prints the same in every shell, so a retry meets the same: the
// toolset answers it as a tool error, never a backend fault, which the
// executor would leave to a reclaim that re-runs the command, forever.
type StartupOutputError struct {
	What string
	Ran  bool
}

// Is matches ErrImageStartup: the image's startup kept the script from
// answering.
func (e *StartupOutputError) Is(target error) bool { return target == ErrImageStartup }

func (e *StartupOutputError) Error() string {
	s := fmt.Sprintf("sandbox: %s did not reach the output: the sandbox printed past the %d-byte output cap ahead of it, as an image's startup file printing in every shell does", e.What, MaxOutputBytes)
	if e.Ran {
		s += "; the command had run"
	}
	return s
}

// StartupExitError is a platform script that gave no answer because an
// image's startup file — `ENV BASH_ENV`, which every shell the sandbox starts
// runs first — ended the shell before the script began, or silenced the
// script: neither stream carries the script's begin line (Frame.Unanswered),
// so nothing shows the exec's status is the script's (#942). What names the
// answer asked for, and Status the status the shell left, which answers
// nothing. MayHaveRun says the call's command may have run before: an exit
// record's reader the startup ended follows a command whose own shell that
// startup ran first too, and may have ended as well.
//
// The image's startup does the same in every shell, so a retry meets the same:
// the toolset answers it as a tool error, never a backend fault. It matches
// ErrUnframedStatus and ErrImageStartup (errors.Is).
type StartupExitError struct {
	What       string
	Status     int
	MayHaveRun bool
}

func (e *StartupExitError) Error() string {
	s := fmt.Sprintf("sandbox: %s got no answer: %s", e.What, e.Ended())
	if e.MayHaveRun {
		s += "; the command may have run"
	}
	return s
}

// Ended says what ended the shell: the image's startup file, with the status
// it left — or, for a status past 128, a signal, which the startup sent or a
// kill from outside did, as the OOM killer's does, unless the startup exited
// with that status itself.
func (e *StartupExitError) Ended() string {
	if e.Status > 128 {
		return fmt.Sprintf("the shell exited with status %d: killed by signal %d, by the sandbox image's startup file (BASH_ENV) or from outside, as the OOM killer kills, or ended by that file with the status", e.Status, e.Status-128)
	}
	return fmt.Sprintf("the sandbox image's startup file (BASH_ENV) ended the shell with status %d before the platform's script began, or silenced the script", e.Status)
}

// Is matches ErrUnframedStatus — the status came with no frame of the
// script's — and ErrImageStartup.
func (e *StartupExitError) Is(target error) bool {
	return target == ErrUnframedStatus || target == ErrImageStartup
}

// ExecResult is a finished command. TimedOut means the command itself outlived
// its deadline: the sandbox stopped it, or stopped waiting for it, or caught it
// still running past the deadline and exiting later on its own terms. TimedOut
// is the authoritative field — ExitCode may be the kill's code, or the code a
// command that dodged the kill chose for itself — and the output is whatever
// arrived. Each stream is capped at MaxOutputBytes on its own, its tail past
// the cap discarded: StdoutTruncated and StderrTruncated say which stream the
// cap cut, and Truncated that either did.
//
// A backend must decide TimedOut where the sandboxed command cannot reach the
// decision. Anything inside the sandbox is the agent's to tamper with, so a
// deadline enforced only in there is a deadline the command can lift.
//
// The command's own life is what a deadline is measured against, not the life
// of what it leaves behind: a process the command backgrounds inherits its
// output stream and can hold it open long after the command has exited.
type ExecResult struct {
	Stdout   string
	Stderr   string
	ExitCode int
	TimedOut bool

	StdoutTruncated, StderrTruncated bool
}

// Truncated says the cap cut either stream. It is derived from the two
// per-stream flags rather than set beside them, so it cannot disagree with
// them.
func (r ExecResult) Truncated() bool { return r.StdoutTruncated || r.StderrTruncated }

// Sandbox is one session's execution environment.
type Sandbox interface {
	// WaitIdle waits briefly for earlier command groups before another
	// owner changes the workspace. It never stops or restarts a command.
	WaitIdle(ctx context.Context) error

	// ID identifies the sandbox to the backend (a container id, a pod name).
	ID() string
	// InstanceID identifies this writable layer across adoptions. Unlike ID,
	// a reused pod name must not identify a replacement.
	InstanceID() string
	// Image returns the image reference of the actual sandbox. The executor
	// uses it to distinguish a prepared image from the normal install path.
	Image() string
	// Exec runs one command to completion and reports what it did (ExecRequest,
	// ExecResult). A command that fails is not an error here: a non-zero exit,
	// output on stderr, and a command killed at its deadline are all a finished
	// ExecResult, because each is something the model reads and answers. The
	// error return is the sandbox failing the caller instead — gone
	// (ErrNotFound), unreachable, the context cancelled — which the toolset
	// carries up as a backend fault rather than folding into a tool result;
	// and a Command past MaxCommandBytes, refused before anything runs with a
	// *CommandTooLongError, which the toolset answers as a tool error.
	//
	// When caller cancellation interrupts a command, Exec returns ctx.Err()
	// with TimedOut false. Before returning, both backends make a bounded,
	// best-effort attempt to stop the command's process group. The same
	// cleanup applies to commands used for file transfers. A disconnected
	// sandbox or a child in another session may keep running.
	Exec(ctx context.Context, req ExecRequest) (ExecResult, error)
	// ReadFile returns a file's bytes verbatim, binary included.
	ReadFile(ctx context.Context, path string) ([]byte, error)
	// ReadFileRange checks the same file type as ReadFile and caps the
	// returned lines at MaxFileBytes independently of the scan budget.
	ReadFileRange(ctx context.Context, path string, lines LineRange) ([]byte, error)
	// ReadFileStream returns a regular file's bytes as a stream together with
	// their exact count, refusing a file larger than maxBytes with
	// ErrFileTooLarge and answering the same path sentinels as ReadFile. The
	// caller closes the reader.
	//
	// It exists for reads above the fixed ReadFile cap — the deliverables
	// harvest moves files up to its own per-file cap out of the sandbox — so
	// the ceiling is the caller's to name per read. The docker backend
	// streams the bytes through; the k8s backend buffers up to maxBytes
	// internally, because its exec transport frames stdout (Frame), and the
	// frame's end line can only be verified once the stream has ended.
	ReadFileStream(ctx context.Context, path string, maxBytes int64) (io.ReadCloser, int64, error)
	// WriteFile writes data, creating parent directories and overwriting any
	// existing file.
	//
	// The write is atomic: the bytes land under a temporary name in the target's
	// own directory (WriteTempPath) and are renamed into place, so a transfer that
	// fails part way through leaves the target holding what it held before — or
	// nothing, where there was nothing — never a truncated file. The path itself
	// is answered rather than the sandbox blamed: a path blocked by a
	// non-directory is ErrNotDirectory, a target that is a directory is
	// ErrIsDirectory (the directory is left intact, never replaced), and a
	// target a rename cannot replace — a device node, or a file bind-mounted
	// into the sandbox — is ErrNotReplaceable (the node or mount is left what
	// it was, neither supplanted nor written through; #205).
	//
	// An overlong temporary path is refused before creating directories or
	// transferring bytes. That refusal carries ErrNotWritable.
	//
	// Being a rename, it replaces the *name*, and four consequences follow that a
	// write-through would not have had:
	//   - A symlink at the target is supplanted by a regular file; what it pointed
	//     at is untouched. A symlink to a *directory* is a directory here, as it is
	//     to every other question asked of a path, and is refused as one.
	//   - The parent directory must be writable, even where the target itself
	//     already is.
	//   - The target's permission bits would go with the name, so they are put
	//     back first: the temporary file is chmod'd to the target's mode before the
	//     move, and a script made executable in bash survives being rewritten
	//     (#204). Only an existing *regular* target has bits worth carrying: one
	//     that does not exist lands 0644 on either backend. Both backends
	//     explicitly set the mode on a temporary owned by the sandbox user,
	//     including under a default ACL. The SDK's host-side toolset uses a
	//     fixed 0644 (checked against anthropic-sdk-go v1.70.1 — fs.go execWrite and execEdit).
	//   - A file bind-mounted into the sandbox cannot be renamed onto at all, and
	//     a device node could only be *supplanted*, never written through — so
	//     both are refused with ErrNotReplaceable before the move, identically on
	//     both backends, by the shared __map_unreplaceable probe (#205). A write
	//     to a bind-mounted file fails where the pre-#71 k8s backend used to
	//     write through it; the model is told why, and in a session with bash,
	//     redirection still reaches it.
	WriteFile(ctx context.Context, path string, data []byte) error
	// WriteFileStream writes exactly size bytes read from src to path, creating
	// parent directories and overwriting any existing file, atomically and with
	// the same path sentinels as WriteFile. Unlike WriteFile it never buffers the
	// whole payload in the caller, so a large mounted file (up to the Files API's
	// 500 MB cap) streams straight through from object storage. size must equal
	// the number of bytes src yields: a short or long stream is an error, not a
	// silently truncated file. It must also be a length — a caller holding an
	// unknown count (a download with no Content-Length reads as -1) has to
	// measure the bytes before calling, because a negative size is refused
	// rather than read as "however many arrive" (#386). That refusal is
	// CheckWriteSize, taken before the target's directory is created and before
	// any byte is carried to the sandbox, so it costs nothing and leaves
	// nothing — not a stray parent directory, and not a 500 MB body pushed into
	// a container that was always going to reject it. On interruption the writer
	// may close an io.Closer source to release a blocked read.
	WriteFileStream(ctx context.Context, path string, src io.Reader, size int64) error
	// WriteFiles writes a whole set of files, each exactly as WriteFile writes
	// one — creating parent directories, overwriting, landing under a temporary
	// name in the target's own directory and renaming into place, carrying an
	// existing target's mode over, and answering the same path sentinels — save
	// ErrNotReplaceable, which only the single writes answer: the bulk path
	// carries no unreplaceable probe, deliberately, because its one caller
	// (skill materialization) writes under the workdir, where a bind-mounted or
	// device target does not arise (#205). An empty batch writes nothing. A member's Path must be absolute and clean; a
	// batch naming the same target twice lands them in order, so the last wins.
	//
	// Both backends stream the batch into one exec for extraction and rename.
	// When neither the workdir nor /tmp can hold the bookkeeping, the directory
	// of the first target holds the manifest and directory list.
	// The retry and cleanup paths use the same sandbox identity.
	//
	// The batch is NOT a transaction, and deliberately not: the first failure
	// stops the run, the members that already landed stay landed, and the rest
	// are never written. That is what a loop of WriteFile calls did, and the one
	// caller of either — materializing a skill — re-runs the whole skill next
	// time rather than reasoning about what got through. Every member is still
	// atomic on its own, so a failure leaves each target holding what it held,
	// never a truncated file. The single exception is a delivery that arrived
	// short, which lands nothing at all: every member is checked to be present
	// before any of them is moved.
	//
	// A batch that reached the sandbox and failed there sheds its temporary
	// files. One whose exec could not be run, or whose shell was killed before it
	// could clean up, leaves what it had delivered — as a single write in the
	// same position already does, at one file rather than N.
	//
	// The error names the member it stopped on, with two honest limits. Where
	// more than one member would have failed it names one of them, and a path
	// blocked by a non-directory is preferred over the delivery's own failure
	// because it is the one a caller can act on. And the naming rides a marker on
	// the sandbox's stderr, which the sandbox can flood or forge: it is a
	// diagnostic, not a guarantee, and it degrades to naming no member rather
	// than the wrong one where the marker is unusable. The error's *class* — the
	// sentinels below — does not depend on it.
	WriteFiles(ctx context.Context, files []FileWrite) error
	// Destroy removes the sandbox. It is idempotent: destroying an already
	// destroyed sandbox is not an error.
	Destroy(ctx context.Context) error
}

// Provider makes sandboxes. Every backend passes the same contract suite
// (internal/sandbox/sandboxtest).
type Provider interface {
	// BackendID identifies the shared container or pod namespace, independent
	// of a replica's connection settings. Only Cloud binds it to a database.
	BackendID(ctx context.Context) (string, error)

	// ExistingInstanceID identifies a workspace without starting it or
	// creating a replacement. A stopped Docker container still owns its files.
	// Only an absent workspace returns ErrNotFound.
	ExistingInstanceID(ctx context.Context, sessionID domain.ID) (string, error)

	// Provision returns the session's sandbox, creating it only if none is
	// running. Concurrent executors provisioning the same session converge on
	// one sandbox rather than racing to create two.
	Provision(ctx context.Context, spec Spec) (Sandbox, error)
	// Attach inspects the session's running sandbox without starting,
	// replacing or restoring it. Absent and stopped sandboxes return
	// ErrNotFound. Ownership failures and a Gate known to need replacement
	// return errors so callers can avoid promising access to temporary files.
	Attach(ctx context.Context, sessionID domain.ID) (Sandbox, error)
	// AttachLocal is only for guarded file access, checkpoints and activity
	// checks. The Gate may already be retired, as it is during archive.
	// Never use this handle to run an agent's tools.
	AttachLocal(ctx context.Context, sessionID domain.ID) (Sandbox, error)
	// Owned lists the distinct session ids from labels on this endpoint's
	// sandbox assets. Docker includes running and stopped containers and any
	// unused guard volume. Kubernetes lists the pods in one namespace.
	// This local scope lets the reaper run on every executor with no
	// coordination (plan 24). Not a partition — the chart's replicas share a
	// namespace and so list each other's pods; what makes that safe is that
	// Reap is idempotent and the reaper serializes on a per-session lock.
	Owned(ctx context.Context) ([]domain.ID, error)
	// Reap destroys everything the endpoint owns for the session — sandbox,
	// gate, anonymous volumes — revoking the session's gate token first when
	// the provider was built with a revoker (#197: a token must not outlive
	// its gate). It needs no live handle, waits out asynchronous deletion so
	// the assets are gone — at the orchestrator's level — when it returns: a
	// terminating pod or an in-progress removal is waited on, never reported
	// as success or as failure. The bound is the same one Destroy already
	// has: on K8s "gone" is the API object (a partitioned node's kubelet may
	// lag the force delete). Idempotent: reaping a session that owns nothing
	// is a no-op.
	Reap(ctx context.Context, sessionID domain.ID) error
	// ReapLocked uses the caller's guard in place of the standalone revoker.
	ReapLocked(context.Context, domain.ID, ReapGuard) error
	// Export streams one root from the specified instance. A replacement
	// returns ErrNotFound. The uncompressed tar has a single top-level
	// directory named after the root's base name (Docker's archive endpoint
	// shapes it so; the K8s backend matches it) — the checkpoint engine
	// strips that prefix and re-roots members itself (plan 24). It needs no
	// live handle; on Docker it works on a stopped container, on K8s the pod
	// must be running (a sandbox that cannot be read surfaces its error, and
	// the caller degrades to reap-without-checkpoint). A root that does not
	// exist answers ErrFileNotExist — a session that never used a root is
	// normal, not an error; a sandbox that does not exist answers
	// ErrNotFound. The caller owns the stream and must close it; a transfer
	// that dies mid-stream surfaces on Read, not here.
	Export(ctx context.Context, sessionID domain.ID, instanceID, root string) (io.ReadCloser, error)
}
