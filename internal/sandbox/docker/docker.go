// Package docker is the v1 sandbox backend: one disposable container per
// session, driven over the Docker Engine API. The image must carry /bin/bash
// at that exact path (the plan's image contract) and a POSIX userland. A `stat`
// accepting `-c` (GNU or BusyBox) is wanted rather than required: the write path
// reads the target's mode with it, and an image without one still writes — it
// lands the file 0644, as every write did before #204. The k8s backend asks for
// more, and asks harder (internal/sandbox/k8s/client.go).
package docker

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math"
	gopath "path"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/gaterun"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/gaterun/uidguard"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sandbox"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sandbox/internal/execgroup"
)

// sessionLabel tags every container we own, so an operator can find and reap
// sandboxes this platform created without guessing from names.
const sessionLabel = "dev.opensdlc.managed-agent-platform.session-id"

// execWrapper kills the command when its deadline passes. Docker has no API to
// kill a running exec, so this has to happen inside the container. $1 is the
// command, $2 the timeout in whole seconds ("0" = no limit), $3 the per-exec
// state path whose `.killed` suffix the watchdog marks when it fires.
//
// The command runs via `exec`, so it *becomes* this process — the pid Docker
// reports for the exec is the command itself, not a shell wrapping it. That is
// what lets Exec judge the deadline from outside by watching one pid: there is
// no separate wrapper pid for the command to kill in order to look finished
// while it keeps running (it cannot kill itself and continue). That process
// leads a process group of its own — Docker's runtime starts every exec as the
// leader of a session (measured: its pid, group and session agree, with `set
// -m` or without) — so the watchdog's `kill -9 -"$self"` takes the command's
// children with it. A process group, not a tree: a child that calls setsid
// still escapes and outlives the deadline (Exec's own bound, and the
// container's eventual teardown, are what bound that), and so does every job of
// a shell with job control on, which forks each into a group of its own.
//
// So the command's shell must start with job control off, and the `set -m`
// that gives the backgrounded watchdog a group of its own (below) is undone by
// `set +m` before the `exec` (#866). An image that sets SHELLOPTS — to
// anything, even nothing — has bash export it and keep it in step with the
// shell's options: `set -m` added monitor to it, the command's `bash -c` read
// monitor back, and the group kill took that shell and missed its children. An
// image that names monitor there itself starts this shell with job control on,
// and `set +m` takes that out too; the rest of the image's SHELLOPTS still
// reaches the command. Job control the command's own shell turns on once it has
// started — its BASH_ENV file, or the command running `set -m` — is the
// command's own, as a setsid is.
//
// The watchdog is best effort by construction, and the sandbox never trusts it.
// It is a process inside the container, where the command can find and kill it:
// nothing in here is out of the agent's reach. What it buys is
// that an honest command's runaway loop stops burning the sandbox's CPU the
// moment its deadline passes, and that the sandbox learns the real exit code.
// Whether a call actually timed out is decided outside the container, by Exec.
//
// The watchdog polls `kill -0 "$self"` — the wrapper's own pid, captured before
// the exec, which the exec keeps — rather than sleeping the whole deadline: an
// honest command that finishes early takes its watchdog with it within one
// poll, so no stray `sleep` piles up across a session's thousands of quick
// commands. ($$ is captured into a variable because bash freezes both $$ and
// $PPID at the parent's values inside a subshell, and $PPID there is the
// wrapper's parent, not the wrapper.) The final kill re-checks `kill -0
// "$self"` first: the command may have exited during the last `sleep`, and a
// blind `kill -9 -"$self"` would then signal whatever group has since been
// assigned that pid. The watchdog's own output is discarded; the command's
// stderr is the exec's, untouched, so a SIGKILL leaves no shell "Killed" line
// in the tool result to begin with.
//
// The watchdog marks `$3.killed` between that final `kill -0` and the `kill -9`.
// Why the classification needs a mark at all — and why weighing state written
// inside the container is safe here, which this backend spent its whole life
// avoiding — is argued once at classifyTimeout, where the decision is made. What
// belongs here is how it is written, and when.
//
// **When: before the signal, and not because the watchdog dies with it.** An
// earlier draft of this comment said the watchdog is inside the group it kills
// and so could never write a mark afterwards. That is measurably untrue: `set -m`
// is job control, which gives the *background* subshell its own process group, and
// a `mkdir` placed after `kill -9 -"$self"` runs and leaves its directory (checked
// on a real container by the verifier, and reproduced on a plain host). The
// ordering is still the right one, for the reason that survives measurement: the
// mark must not depend on the watchdog outliving a signal it aimed at its own
// process group. Whether it does is a bash job-control detail that varies with
// how the shell was started, and resting a classification on it would be resting
// on an accident. Written first, the mark is unconditional under either topology.
//
// **How: `mkdir`, and that is the point rather than an oddity.** The mark must
// never be able to hold the kill back. A redirect cannot promise that: `: >
// "$3.killed"` opens the path, and a tenant who plants a FIFO there — the state
// path is its own parent's argv, so it is readable from /proc — blocks that open
// forever. The watchdog would hang before `kill -9` and the runaway would never
// die, which is strictly worse than the misclassification this fixes. `mkdir` is
// the one creation primitive that cannot block: it creates the path or fails
// immediately, whatever already sits there. Nor is it a shell special builtin,
// so a failure cannot abort the subshell under a POSIX-mode bash. A tenant can
// still make the `mkdir` fail and suppress its own mark — that only returns the
// classification to where it stood before this existed, which is the direction
// this trade is allowed to fail in.
//
// The wrapper is `bash -c`, so an image's BASH_ENV file runs in its shell first,
// and the watchdog subshell inherits what that file sets. One that turns errexit
// on would end the watchdog at the first command that fails (#860): a `mkdir`
// the tenant made fail, and the runaway is never killed — the deadline is still
// called from outside, but the command runs on. So the watchdog's `sleep` and
// `mkdir` carry `|| :`, and errexit is left as the file set it: the command's
// own `bash -c` sources the same file and gets it as before. The rest cannot be
// ended that way — `set -m` and `set +m`, an assignment, conditions and an `||`
// errexit ignores, a backgrounded subshell, and `exec`, whose failure ends the
// shell whatever its options — and the exec's exit code is the command's own,
// read from the daemon.
const execWrapper = `
set -m
self=$$
if [ "$2" != "0" ]; then
  (
    n=0
    while [ "$n" -lt "$2" ]; do
      kill -0 "$self" 2>/dev/null || exit 0
      sleep 1 || :
      n=$((n + 1))
    done
    if kill -0 "$self" 2>/dev/null; then
      mkdir "$3.killed" 2>/dev/null || :
      kill -9 -"$self" 2>/dev/null
    fi
  ) >/dev/null 2>&1 &
fi
set +m
exec /bin/bash -c "$1"
`

// sigkillExit is what bash reports for a job killed by SIGKILL (128 + 9).
const sigkillExit = 137

const (
	// defaultKillGrace is how long Exec waits past a command's deadline for the
	// in-container watchdog to finish the kill. Past that it stops waiting and
	// reports the timeout on its own authority, so a command that disabled the
	// watchdog buys itself this much wall clock and no more.
	defaultKillGrace = 2 * time.Second
	// defaultOverrunSlop is how much of the measured time Exec charges to itself
	// rather than to the command: the daemon round trips and the poll interval
	// below both blur the moment a command exited. Beyond that, a command that
	// outlived its deadline and still chose its own exit code can only have
	// disabled the watchdog, and the answer is a timeout whatever the command
	// says. It must stay under killGrace, or Exec stops waiting before it could
	// ever notice.
	defaultOverrunSlop = 500 * time.Millisecond
	// defaultExitBudget bounds the wait for the daemon to publish an exit code
	// once the exec's output has closed. It is normally instant; the budget is
	// there so a daemon that never stops calling the exec "running" fails
	// loudly instead of hanging.
	defaultExitBudget = 5 * time.Second
	// defaultProbeLead is how far before the deadline Exec asks whether the
	// command is still alive. It has to be before, not at, the deadline: the
	// watchdog fires at the deadline, and a command already killed by it looks
	// exactly like one that was never there. The cost is that a command which
	// SIGKILLs itself within this much of its deadline reads as a timeout — and,
	// when the probe goes unanswered altogether, one that SIGKILLs itself any time
	// before the deadline and leaves the stream open past it (see alive).
	defaultProbeLead = 50 * time.Millisecond
)

// Config configures the backend. Host is a Docker daemon address
// (unix:///... or tcp://host:port); empty falls back to DOCKER_HOST and then
// to the well-known socket.
type Config struct {
	Host string
	// GateNetwork is the Docker network a session's egress-gate container joins
	// — the deploy network that carries real egress and reaches the control
	// plane. The sandbox does not join it; it shares the gate's netns and reaches
	// the world only through the gate's proxy. Empty defaults to "bridge". Unused
	// for callers without a gate, such as the BYOC worker.
	GateNetwork string
	// GateTokenRevoker, when non-nil, is called by Reap before it removes a
	// session's containers, so a gate token never outlives its gate (#197). It
	// lives on the provider — not on a Spec — because Reap has no Spec: the
	// reaper works from a session id alone. The executor supplies the same
	// pool-backed implementation it puts on every Spec; the BYOC worker, which
	// has no database, leaves it nil and Reap skips revocation.
	GateTokenRevoker sandbox.GateTokenRevoker
	// StallTimeout bounds how long a single Docker transport call may move zero
	// bytes before failing with sandbox.ErrStalled (#395). Zero or less takes
	// sandbox.DefaultStallTimeout.
	StallTimeout time.Duration
}

// Provider provisions per-session containers.
type Provider struct {
	api         *apiClient
	gateNetwork string
	revoker     sandbox.GateTokenRevoker
	// cpus caches the daemon's CPU count, read on the first provision that needs
	// it (New deliberately contacts no daemon) and 0 until then. See daemonCPUs.
	cpus atomic.Int64
	// diskWarnOnce keeps warnUnenforceableEphemeralStorage to one line per
	// provider rather than one per provisioned sandbox.
	diskWarnOnce sync.Once
}

// warnUnenforceableEphemeralStorage says once that a configured disk cap is
// being ignored. Docker's writable-layer quota is only as good as the daemon's
// storage driver, and the daemons disagree: some enforce it, classic overlay2
// without XFS pquota refuses the option outright, and Docker Desktop's
// overlayfs accepts it and enforces nothing (measured on 29.6.2 — the container
// still sees the whole host filesystem). Passing it through blindly would
// therefore fail provisioning on one daemon and report a cap that does not
// exist on another; honouring it properly means reading the daemon's storage
// driver and branching on it, which this cap's plan scopes to Kubernetes. So
// this backend ignores it — the mirror of Kubernetes ignoring PidsLimit, and
// warned about for the same reason: an operator who capped a sandbox and
// silently got nothing believes it is capped.
func (p *Provider) warnUnenforceableEphemeralStorage(ctx context.Context, h sandbox.Hardening) {
	if h.EphemeralStorageBytes <= 0 {
		return
	}
	p.diskWarnOnce.Do(func() {
		slog.WarnContext(ctx, "docker: sandbox ephemeral storage limit is ignored on this backend; "+
			"whether a writable-layer quota is enforced depends on the daemon's storage driver, "+
			"so the platform does not report a cap it cannot vouch for — bound the disk at the host",
			"configured", h.EphemeralStorageBytes)
	})
}

func New(cfg Config) (*Provider, error) {
	api, err := newAPIClient(cfg.Host, cfg.StallTimeout)
	if err != nil {
		return nil, err
	}
	gateNetwork := cfg.GateNetwork
	if gateNetwork == "" {
		gateNetwork = "bridge"
	}
	return &Provider{api: api, gateNetwork: gateNetwork, revoker: cfg.GateTokenRevoker}, nil
}

// CheckEmpty also counts stopped sandboxes, orphan gates and attached
// guards, even when their session label is empty.
func (p *Provider) CheckEmpty(ctx context.Context) error {
	containers, err := p.api.listContainers(ctx, sessionLabel)
	if err != nil {
		return err
	}
	if len(containers) != 0 {
		return errors.New("docker: target has Platform sandbox or gate containers")
	}
	if containers == nil {
		return errors.New("docker: missing target container inventory")
	}
	return p.api.checkNoGuards(ctx)
}

// Owned finds sessions through their containers or a guard volume left after
// both containers disappeared. A failed volume release remains discoverable.
func (p *Provider) Owned(ctx context.Context) ([]domain.ID, error) {
	list, err := p.api.listContainers(ctx, sessionLabel)
	if err != nil {
		return nil, err
	}
	volumes, err := p.api.listUnusedGuards(ctx, guardSessionLabel)
	if err != nil {
		return nil, err
	}
	seen := make(map[domain.ID]struct{}, len(list)+len(volumes))
	var out []domain.ID
	add := func(label string) {
		id := domain.ID(label)
		if id == "" {
			return
		}
		if _, dup := seen[id]; dup {
			return
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	for _, c := range list {
		add(c.Labels[sessionLabel])
	}
	for _, v := range volumes {
		add(v.Labels[guardSessionLabel])
	}
	return out, nil
}

// Reap destroys everything this daemon owns for the session: the sandbox
// container, its gate when the session is gated, and their anonymous volumes
// (removeContainer passes v=1). The gate token is revoked first when the
// provider has a revoker (#197 — and revoke-before-teardown keeps a partial
// failure retryable: a re-run re-revokes a no-op and finishes the removals).
// The sandbox goes before the gate, as Destroy orders it — the sandbox lives in
// the gate's network namespace — and every removal is attempted even when an
// earlier one fails, so one stuck container never strands the rest. A session
// owning nothing is a no-op.
func (p *Provider) Reap(ctx context.Context, sessionID domain.ID) error {
	if p.revoker != nil {
		if err := p.revoker.Revoke(ctx, sessionID); err != nil {
			return fmt.Errorf("docker: revoke gate token for session %s: %w", sessionID, err)
		}
	}
	list, err := p.api.listContainers(ctx, sessionLabel+"="+string(sessionID))
	if err != nil {
		return err
	}
	gate := "/" + gateName(sessionID)
	var errs error
	for pass := 0; pass < 2; pass++ {
		for _, c := range list {
			if (pass == 1) != slices.Contains(c.Names, gate) {
				continue
			}
			errs = errors.Join(errs, removeWaitingGone(ctx, p.api, c.ID))
		}
	}
	volumes, err := p.api.listUnusedGuards(ctx, guardSessionLabel+"="+string(sessionID))
	if err != nil {
		return errors.Join(errs, err)
	}
	for _, v := range volumes {
		errs = errors.Join(errs, p.api.releaseGuard(ctx, sessionID, v.Name))
	}
	return errs
}

// reapRemoveTimeout bounds how long Reap waits for a removal another actor
// already started to finish — the Docker analogue of the K8s backend's
// reclaimTimeout-bounded wait for a pod to be gone.
const reapRemoveTimeout = 15 * time.Second

// removeWaitingGone removes a container for Reap. A 404 is success, and so —
// after waiting it out — is the daemon's 409 "removal ... is already in
// progress": that in-progress window, not the 404 one, is where a racing
// reaper on another executor (or a concurrent provision unwinding the same
// pair) actually lands, and it lasts the whole force-removal where the
// list-to-delete gap is milliseconds. Waiting keeps Reap's promise that the
// container is gone when it returns, where blanket-tolerating the 409 would
// not; concurrent reapers converge instead of surfacing each other as errors.
// Any other failure is the caller's.
func removeWaitingGone(ctx context.Context, api *apiClient, id string) error {
	err := api.removeContainer(ctx, id)
	if err == nil || statusIs(err, 404) {
		return nil
	}
	if !statusIs(err, 409) || !strings.Contains(err.Error(), "already in progress") {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, reapRemoveTimeout)
	defer cancel()
	for {
		_, ierr := api.inspectContainer(ctx, id)
		if statusIs(ierr, 404) {
			return nil
		}
		if ierr != nil && ctx.Err() == nil {
			return ierr
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("docker: removal of %s still in progress: %w", id, ctx.Err())
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// Export streams one root out of the session's container as the daemon's
// archive tar — members under one top-level directory named after the root's
// base name, the endpoint's native shape. GET /archive works on a stopped
// container, which is exactly the checkpoint path's case: the TTL reap reads
// a sandbox it is about to destroy (plan 24). The label is verified before
// the read (`ours`) so a name collision from another deployment never leaks
// its filesystem into this session's checkpoint.
func (p *Provider) Export(ctx context.Context, sessionID domain.ID, instanceID, root string) (io.ReadCloser, error) {
	info, err := p.api.inspectContainer(ctx, containerName(sessionID))
	if statusIs(err, 404) {
		return nil, sandbox.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if err := ours(info, sessionID); err != nil {
		return nil, err
	}
	if info.ID == "" || instanceID != "docker:"+info.ID {
		return nil, sandbox.ErrNotFound
	}
	rc, err := p.api.getArchive(ctx, info.ID, root)
	if containerGone(err) {
		return nil, sandbox.ErrNotFound
	}
	if statusIs(err, 404) {
		return nil, sandbox.ErrFileNotExist
	}
	if err != nil {
		return nil, err
	}
	return rc, nil
}

func containerName(sessionID domain.ID) string { return "map-" + string(sessionID) }

// Provision returns the session's container, creating and starting it only if
// none exists. Two executors racing on the same session converge: the loser of
// the create race adopts the winner's container.
//
// When spec.Gate is set the sandbox is one half of a pair: the gate container is
// ensured first (it owns the network namespace the sandbox joins and enforces
// its egress), and only once it is healthy is the sandbox created inside its
// netns. A healthy gate is already visible to concurrent provisions. A retry
// can reuse it, and the session reaper collects it if no sandbox follows.
func (p *Provider) Provision(ctx context.Context, spec sandbox.Spec) (sb sandbox.Sandbox, err error) {
	if spec.SessionID.IsZero() {
		return nil, errors.New("docker: provision needs a session id")
	}
	if spec.Image == "" {
		return nil, errors.New("docker: provision needs an image")
	}
	if err := sandbox.ValidateEnv(spec.Env); err != nil {
		return nil, err
	}
	if err := spec.Hardening.Validate(spec.Gate != nil); err != nil {
		return nil, err
	}
	p.warnUnenforceableEphemeralStorage(ctx, spec.Hardening)
	workdir, err := spec.EffectiveWorkdir()
	if err != nil {
		return nil, err
	}
	name := containerName(spec.SessionID)

	var gateID, volume, mintedToken string
	if spec.Gate != nil {
		beforeCreate := func() error {
			existing, eerr := p.api.inspectContainer(ctx, name)
			switch {
			case statusIs(eerr, 404):
				return nil
			case eerr != nil:
				return eerr
			}
			if oerr := ours(existing, spec.SessionID); oerr != nil {
				return oerr
			}
			if strings.HasPrefix(existing.HostConfig.NetworkMode, "container:") {
				// A legacy gated workspace never passed UID-guard admission;
				// refuse it intact with plain ErrSpecMismatch rather than
				// triggering automatic migration.
				if err := guardedSandbox(existing, borrowedGuard(existing.Mounts)); err != nil {
					return err
				}
			}
			return fmt.Errorf("docker: sandbox %s gate shape (%q) does not match requested gate: %w (%w)",
				existing.ID, existing.HostConfig.NetworkMode, sandbox.ErrGateShapeMismatch, sandbox.ErrSpecMismatch)
		}
		gate, token, gerr := p.ensureGate(ctx, spec, beforeCreate)
		if gerr != nil {
			return nil, gerr
		}
		gateID, mintedToken = gate.ID, token
		volume, err = guardVolume(gate)
		if err != nil {
			return nil, err
		}
	}

	info, ierr := p.api.inspectContainer(ctx, name)
	switch {
	case ierr == nil:
		if oerr := ours(info, spec.SessionID); oerr != nil {
			return nil, oerr
		}
		if pairedWithGate(info, gateID) {
			// Adopt: ungated, or already paired with this session's current gate —
			// but only a container created from the spec this call is asking for,
			// checked before it is started or anything runs in it.
			if aerr := adoptable(info, spec, workdir, gateID); aerr != nil {
				return nil, aerr
			}
			sb, _, err := p.startSandbox(ctx, info, workdir, gateID, volume, !info.State.Running)
			return sb, err
		}
		// The sandbox's egress path no longer matches the session's shape:
		// refuse intact rather than deleting an existing workspace inside
		// Provision. The caller owns checkpointing, reaping (which also revokes
		// any old gate token), re-provisioning, and restoring.
		oldGuard := borrowedGuard(info.Mounts)
		if gateID != "" && strings.HasPrefix(info.HostConfig.NetworkMode, "container:") {
			// A legacy workspace has never passed UID-guard admission; refuse
			// it intact with plain ErrSpecMismatch even if its gate died.
			if err := guardedSandbox(info, oldGuard); err != nil {
				return nil, err
			}
		}
		return nil, fmt.Errorf("docker: sandbox %s gate shape (%q) does not match requested gate %q: %w (%w)",
			info.ID, info.HostConfig.NetworkMode, gateID, sandbox.ErrGateShapeMismatch, sandbox.ErrSpecMismatch)
	case !statusIs(ierr, 404):
		return nil, ierr
	}

	cfg := sandboxConfig(spec, workdir, gateID, volume, p.clampCPU(ctx, spec.Hardening.CPUMillis))
	id, cerr := p.api.createContainer(ctx, name, cfg)
	if statusIs(cerr, 404) && cfg.Image != spec.Image {
		// Only a confirmed miss allows fallback. A create conflict or
		// an uncertain outcome must take the normal path below.
		if err := p.api.pullImage(ctx, cfg.Image); err == nil {
			id, cerr = p.api.createContainer(ctx, name, cfg)
		}
		if statusIs(cerr, 404) {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			cfg.Image = spec.Image
			id, cerr = p.api.createContainer(ctx, name, cfg)
		}
	}
	if statusIs(cerr, 404) { // the base image is not on this host yet
		if perr := p.api.pullImage(ctx, spec.Image); perr != nil {
			return nil, perr
		}
		id, cerr = p.api.createContainer(ctx, name, cfg)
	}
	createdSandbox := cerr == nil
	if statusIs(cerr, 409) { // another executor created it first
		winner, werr := p.api.inspectContainer(ctx, name)
		if werr != nil {
			return nil, werr
		}
		if oerr := ours(winner, spec.SessionID); oerr != nil {
			return nil, oerr
		}
		if !pairedWithGate(winner, gateID) {
			// The race winner is not paired with this session's gate. Fail closed
			// rather than adopt a sandbox with the wrong egress path; the retry's
			// adoption above removes and rebuilds the stale winner.
			return nil, fmt.Errorf("docker: raced sandbox %s for session %s is not paired with gate %s",
				winner.ID, spec.SessionID, gateID)
		}
		if aerr := adoptable(winner, spec, workdir, gateID); aerr != nil {
			return nil, aerr
		}
		// Adopted as created, hardening included (adoptable): the root is
		// read-only if the winner's is, whatever this spec asked for.
		info, cerr = winner, nil
	}
	if cerr != nil {
		return nil, cerr
	}
	if createdSandbox {
		info = containerInfo{ID: id}
		info.Config.Image = cfg.Image
		if gateID != "" {
			// Inspect the actual mounts before starting any image code: an
			// image may itself declare a volume below the guard directory.
			info, err = p.api.inspectContainer(ctx, id)
			if err != nil {
				return nil, err
			}
		}
	}
	sb, discard, err := p.startSandbox(ctx, info, workdir, gateID, volume, true)
	if createdSandbox && discard {
		if mintedToken != "" {
			return nil, errors.Join(err, p.releaseFailedPair(ctx, spec, gateID, mintedToken, info.ID))
		}
		p.removeDetached(ctx, info.ID)
	}
	return sb, err
}

// discard permits the creator to remove its stopped container. An inconclusive
// post-start inspection leaves the workspace to a concurrent adopter or retry.
func (p *Provider) startSandbox(ctx context.Context, info containerInfo, workdir, gateID, volume string, start bool) (sb sandbox.Sandbox, discard bool, err error) {
	if gateID != "" {
		if err := guardedSandbox(info, volume); err != nil {
			return nil, true, err
		}
	}
	if start {
		if err := p.api.startContainer(ctx, info.ID); err != nil {
			var daemonErr *apiError
			return nil, errors.As(err, &daemonErr), err
		}
	}
	if gateID != "" && (start || info.State.Health.Status != healthStatusHealthy) {
		observed, err := p.waitHealthy(ctx, info.ID, "sandbox")
		if err != nil {
			return nil, observed.ID == info.ID && !observed.State.Running, err
		}
	}
	return p.attachInfo(info, workdir, gateID, volume), false, nil
}

// The immutable startup command and healthcheck must both enter the launcher's
// read-only gate volume. An unguarded legacy container keeps its workspace.
func guardedSandbox(info containerInfo, volume string) error {
	mounted := false
	for _, m := range info.Mounts {
		if strings.HasPrefix(m.Destination, uidguard.Dir+"/") {
			return fmt.Errorf("docker: mount %s shadows the sandbox UID guard: %w", m.Destination, sandbox.ErrSpecMismatch)
		}
		if m.Destination == uidguard.Dir {
			mounted = volume != "" && m.Type == "volume" && m.Name == volume && !m.RW
		}
	}
	if mounted && len(info.Config.Entrypoint) > 0 && info.Config.Entrypoint[0] == uidguard.Path &&
		info.Config.Healthcheck != nil && slices.Equal(info.Config.Healthcheck.Test, []string{"CMD", uidguard.Path}) {
		return nil
	}
	return fmt.Errorf("docker: sandbox %s has no verified gate UID launcher: %w", info.ID, sandbox.ErrSpecMismatch)
}

// pairedWithGate reports whether an existing sandbox's egress path matches the
// session's current shape: a gated session's sandbox must be networked through
// its current gate (never a stale gate reference or a pre-gate `bridge`
// sandbox), and an ungated session's (gateID == "") must not be gate-networked
// at all — a still-gated pair is dismantled and its token revoked, not adopted
// (#197).
func pairedWithGate(info containerInfo, gateID string) bool {
	if gateID == "" {
		return !strings.HasPrefix(info.HostConfig.NetworkMode, "container:")
	}
	return info.HostConfig.NetworkMode == "container:"+gateID
}

// sandboxConfig is the session container's create config. It applies
// spec.Hardening — cgroup limits, capability drops, a uid, a read-only root with
// writable volumes over the paths the sandbox writes — and, when gateID is set, joins the
// gate's network namespace (container:<gateID>) and points HTTP(S)_PROXY at the
// gate's loopback proxy, where egress is filtered and vault credentials are
// substituted. With no gate it networks directly per its Networking
// (unrestricted, or none — fail-closed — for limited).
//
// A gated sandbox always drops NET_RAW (no raw or AF_PACKET socket that would
// bypass the OUTPUT hook) and SETUID/SETGID (so even a root process cannot
// setuid to the gate's uid and match the owner-ACCEPT rule) whatever the
// Hardening says — sandbox.Hardening.EffectiveCapDrop owns that union, so the
// two backends cannot drift on it. no-new-privileges travels with any drop set:
// dropping a capability while leaving setuid-binary escalation available would
// hand it straight back.
// clampCPU bounds a CPU cap by the daemon's own CPU count. The daemon rejects a
// create whose NanoCpus exceeds the host's CPUs outright, so the platform's
// default of two would fail every provision on a one-CPU host — a per-session
// 400 rather than a startup error, and on a backend whose whole point is being
// easy to run locally. Clamping *down* to the only value the host can express is
// not a silent policy change: the operator asked for at least this much
// containment and gets the most the machine allows. A daemon that will not
// answer leaves the configured value alone, so a probe failure can never widen
// the cap.
func (p *Provider) clampCPU(ctx context.Context, millis int64) int64 {
	if millis <= 0 {
		return millis
	}
	cpus := p.daemonCPUs(ctx)
	if cpus <= 0 || millis <= cpus*1000 {
		return millis
	}
	slog.WarnContext(ctx, "docker: sandbox CPU cap exceeds the host's CPUs; clamping",
		"configured_millis", millis, "host_cpus", cpus)
	return cpus * 1000
}

// daemonCPUs asks the daemon for its CPU count once and caches the answer, or
// returns 0 for a daemon that would not answer. Only a *success* is cached: a
// failed probe is retried on the next provision, since caching it would let one
// transient error pin a host smaller than the cap into a rejected create per
// session until the executor restarts — the very failure clampCPU exists to
// prevent. Racing provisions may each probe once before the first answer lands,
// which costs a redundant /info and nothing else.
func (p *Provider) daemonCPUs(ctx context.Context) int64 {
	if n := p.cpus.Load(); n > 0 {
		return n
	}
	n, err := p.api.hostCPUs(ctx)
	if err != nil {
		slog.WarnContext(ctx, "docker: could not read the daemon's CPU count; leaving the sandbox CPU cap unclamped", "err", err)
		return 0
	}
	p.cpus.Store(int64(n))
	return int64(n)
}

func sandboxConfig(spec sandbox.Spec, workdir, gateID, volume string, cpuMillis int64) containerConfig {
	// Tools background processes and orphan them; an init process reaps them
	// instead of letting them pile up as zombies for the session's whole life.
	host := hostConfig{Init: true}
	env := spec.Env
	if gateID != "" {
		host.NetworkMode = "container:" + gateID
		env = withProxyEnv(env)
	} else {
		host.NetworkMode = networkMode(spec.Networking)
	}
	h := spec.Hardening
	if host.CapDrop = h.EffectiveCapDrop(gateID != ""); len(host.CapDrop) > 0 {
		host.SecurityOpt = []string{"no-new-privileges"}
	}
	host.PidsLimit = h.PidsLimit
	// The daemon takes CPU as nanoCPUs (its `--cpus`) and turns it into the
	// cgroup's cpu.max quota; a millicore is a million of them. cpuMillis is the
	// host-clamped value, and HardeningFromEnv has already refused one large
	// enough to wrap this multiplication.
	host.NanoCpus = cpuMillis * 1_000_000
	host.Memory = h.MemoryBytes
	if h.ReadOnlyRootfs {
		// Everything the platform itself writes inside the sandbox — see
		// sandbox.WritablePaths, which both backends share so neither can forget
		// one. The `mount` type says why these are volumes and not tmpfs.
		host.ReadonlyRootfs = true
		for _, path := range sandbox.WritablePaths(workdir) {
			host.Mounts = append(host.Mounts, mount{Type: "volume", Target: path})
		}
	}
	cfg := containerConfig{
		Image: spec.CreationImage(),
		Env:   envSlice(env),
		// Hold the container open and guarantee the workdir exists. Nothing
		// else runs here: every tool call is its own exec.
		Entrypoint: []string{"/bin/bash", "-c",
			"mkdir -p " + shellQuote(workdir) + " && while :; do sleep 3600; done"},
		Cmd:        []string{},
		WorkingDir: workdir,
		Labels:     map[string]string{sessionLabel: string(spec.SessionID)},
		HostConfig: host,
	}
	if h.RunAsUser != nil {
		cfg.User = strconv.FormatInt(*h.RunAsUser, 10)
	}
	if gateID != "" {
		cfg.Entrypoint = uidguard.Command(cfg.Entrypoint)
		cfg.Healthcheck = &healthcheck{
			Test: []string{"CMD", uidguard.Path}, Interval: 2 * time.Second,
			Timeout: 2 * time.Second, Retries: 1, StartPeriod: time.Second, StartInterval: time.Second,
		}
		cfg.HostConfig.Mounts = append(cfg.HostConfig.Mounts, mount{
			Type: "volume", Source: volume, Target: uidguard.Dir, ReadOnly: true,
			VolumeOptions: &volumeOptions{NoCopy: true},
		})
	}
	return cfg
}

// withProxyEnv returns a copy of env with the sandbox's egress-proxy variables
// set to the gate's loopback proxy — upper and lower case, for the Go net/http
// and the curl conventions both. The platform's proxy vars win over any
// collision, but there is none to win: the executor has already dropped every
// vault credential whose secret_name is a reserved name (sandbox.ReservedEnvName,
// which includes these). The address is the gate's, so it lives here in the
// provider that runs the gate rather than leaking into the backend-agnostic
// executor.
func withProxyEnv(env map[string]string) map[string]string {
	out := make(map[string]string, len(env)+6)
	for k, v := range env {
		out[k] = v
	}
	proxyURL := "http://" + gaterun.DefaultProxyAddr
	for _, k := range []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy"} {
		out[k] = proxyURL
	}
	// Force NO_PROXY empty, overriding anything the base image baked in (a
	// `NO_PROXY=*` or an internal-domain exclusion): a proxy-aware client that
	// honored it would bypass the loopback gate and hit the owner-match firewall's
	// DROP, failing even a policy-allowed request. Everything goes through the gate.
	for _, k := range []string{"NO_PROXY", "no_proxy"} {
		out[k] = ""
	}
	return out
}

// ours refuses a container that merely wears this session's name. The name is
// derived from the session id, so anything else on the daemon can hold it: a
// container left by an earlier deployment, or one that happens to collide.
// Adopting it would hand the agent's commands to a filesystem, an image, and —
// because a container's network mode is fixed when it is created — an egress
// policy that are not the ones this session asked for; a `limited` session must
// never inherit a `bridge` container's route out. The label answers only who
// created the container; whether its fixed-at-create config matches this call's
// spec is `adoptable`'s check (#29). This is not a trust boundary
// against a hostile daemon co-tenant: the label is world-readable and
// world-writable, and anyone with access to the daemon can forge it — but that
// actor already controls every sandbox on the host. It defends against the
// accidents, which are the realistic failure on a single-tenant daemon.
func ours(info containerInfo, sessionID domain.ID) error {
	if info.Config.Labels[sessionLabel] != string(sessionID) {
		return fmt.Errorf("docker: container %s is not this platform's sandbox for session %s",
			info.ID, sessionID)
	}
	return nil
}

// adoptable refuses an owned container whose fixed-at-create configuration is
// not what this call's spec asks for. `ours` answers "was this container
// created for this session?"; this answers "was it created from the spec being
// requested?" — a limited request must never ride a `bridge` container's route
// out, and a different image or workdir is a different sandbox, not this one
// found again. Both adoption paths (the existing container and the lost create
// race) make the same check, before the container is started or anything runs
// in it. A mismatch fails closed with sandbox.ErrSpecMismatch and removes
// nothing: the platform has no replacement lifecycle for a live session's
// sandbox, and deleting on a caller-supplied spec would hand a caller's bug the
// container's filesystem (#29). A gated container's network mode is not
// re-checked here — pairedWithGate has already pinned it to container:<gateID> —
// and Spec.Env and Spec.Hardening, equally fixed at create, are deliberately
// not compared: a changed Env silently keeps the created value by contract
// (sandboxtest's SpecEnvBoundAtProvision — the gate's placeholder stability
// rides on it), and hardening follows the same adopt-as-created rule.
func adoptable(info containerInfo, spec sandbox.Spec, workdir, gateID string) error {
	if gateID == "" {
		if want := networkMode(spec.Networking); info.HostConfig.NetworkMode != want {
			return fmt.Errorf("docker: container %s has network mode %q where session %s asked for %q: %w",
				info.ID, info.HostConfig.NetworkMode, spec.SessionID, want, sandbox.ErrSpecMismatch)
		}
	}
	if !spec.AcceptsImage(info.Config.Image) {
		return fmt.Errorf("docker: container %s was created from image %q where session %s asked for %q: %w",
			info.ID, info.Config.Image, spec.SessionID, spec.Image, sandbox.ErrSpecMismatch)
	}
	if info.Config.WorkingDir != workdir {
		return fmt.Errorf("docker: container %s was created with workdir %q where session %s asked for %q: %w",
			info.ID, info.Config.WorkingDir, spec.SessionID, workdir, sandbox.ErrSpecMismatch)
	}
	return nil
}

// attach builds the sandbox handle. gateID is the session's egress-gate
// container when the sandbox is half of a pair, "" otherwise; Destroy uses it to
// tear the gate down alongside the sandbox.
// Attach is Provision's read-only half: the session's running container, or
// ErrNotFound. It inspects and nothing else — a stopped container is a miss
// rather than something to start, a stale gate pairing is not rebuilt, and no
// image is pulled — so a caller holding a handle for a write cannot cost the
// session the container it is working in.
//
// The handle's workdir and gate come from the container itself rather than from
// a spec, because there is no spec here: both are fixed at create, which is what
// makes reading them back sound.
func (p *Provider) Attach(ctx context.Context, sessionID domain.ID) (sandbox.Sandbox, error) {
	if sessionID.IsZero() {
		return nil, errors.New("docker: attach needs a session id")
	}
	info, err := p.api.inspectContainer(ctx, containerName(sessionID))
	switch {
	case statusIs(err, 404):
		return nil, sandbox.ErrNotFound
	case err != nil:
		return nil, err
	}
	if aerr := ours(info, sessionID); aerr != nil {
		return nil, aerr
	}
	if !info.State.Running {
		return nil, sandbox.ErrNotFound
	}
	gateID, gated := strings.CutPrefix(info.HostConfig.NetworkMode, "container:")
	if !gated {
		return p.attachInfo(info, info.Config.WorkingDir, "", ""), nil
	}
	volume := borrowedGuard(info.Mounts)
	if err := guardedSandbox(info, volume); err != nil {
		return nil, err
	}
	// An archive revokes the gate token before local output is harvested.
	// Its former sandbox still runs, and every exec still enters the guard.
	gate, err := p.api.inspectContainer(ctx, gateName(sessionID))
	switch {
	case err != nil && !statusIs(err, 404):
		return nil, err
	case err == nil && gate.ID == gateID:
		if err := ours(gate, sessionID); err != nil {
			return nil, err
		}
		donor, err := guardVolume(gate)
		if err != nil {
			return nil, err
		}
		if donor != volume {
			return nil, fmt.Errorf("docker: sandbox %s guard volume differs from its gate's: %w", info.ID, sandbox.ErrSpecMismatch)
		}
	default:
		// The original donor disappeared. Its session label survives on the
		// borrowed volume. Destroy has no authority over a replacement gate.
		owned, err := p.api.ownsGuard(ctx, sessionID, volume)
		if err != nil {
			return nil, err
		}
		if !owned {
			return nil, fmt.Errorf("docker: sandbox %s guard volume does not belong to its session: %w", info.ID, sandbox.ErrSpecMismatch)
		}
		gateID = ""
	}
	if info.State.Health.Status != healthStatusHealthy {
		return nil, fmt.Errorf("docker: gated sandbox %s is waiting for UID admission", info.ID)
	}
	return p.attachInfo(info, info.Config.WorkingDir, gateID, volume), nil
}

func (p *Provider) attachInfo(info containerInfo, workdir, gateID, volume string) *container {
	c := p.attach(info.ID, workdir, gateID)
	c.image = info.Config.Image
	if volume != "" {
		c.sessionID = domain.ID(info.Config.Labels[sessionLabel])
		c.guardVolume = volume
	}
	return c
}

func (p *Provider) attach(id, workdir, gateID string) *container {
	return &container{
		api: p.api, id: id, workdir: workdir, gateID: gateID,
		killGrace: defaultKillGrace, overrunSlop: defaultOverrunSlop,
		exitBudget: defaultExitBudget, probeLead: defaultProbeLead,
	}
}

// An ungated provider cannot enforce allowed_hosts, so limited sandboxes
// get no network. The cloud executor always supplies a gate.
func networkMode(net domain.Networking) string {
	if net.Type == domain.NetLimited {
		return "none"
	}
	return "bridge"
}

// envSlice renders Spec.Env as the Docker API's KEY=value list, key-sorted so a
// given spec always produces the same container config. Returns nil for an empty
// map so the config omits Env entirely and the image's own environment stands.
func envSlice(env map[string]string) []string {
	if len(env) == 0 {
		return nil
	}
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]string, 0, len(env))
	for _, k := range keys {
		out = append(out, k+"="+env[k])
	}
	return out
}

type container struct {
	image       string
	api         *apiClient
	id          string
	workdir     string
	gateID      string // original gate when verified and still present
	sessionID   domain.ID
	guardVolume string // the admitted sandbox's guard, including after its gate exits
	killGrace   time.Duration
	overrunSlop time.Duration
	exitBudget  time.Duration
	probeLead   time.Duration
}

func (c *container) Image() string      { return c.image }
func (c *container) ID() string         { return c.id }
func (c *container) InstanceID() string { return "docker:" + c.id }

// verdict is what the sandbox saw of a command's life from outside the
// container, at the only two instants that decide a timeout.
type verdict struct {
	// aliveAtDeadline: still running as the deadline arrived, so a SIGKILL that
	// follows is the watchdog's and not the command's own.
	aliveAtDeadline bool
	// overran: still running once the deadline and the sandbox's measurement
	// slop had both passed, so no exit code it later reports can be believed.
	overran bool
}

// probeDeadline answers those two questions and nothing else.
//
// It cannot use the exec's output stream, whose close a backgrounded straggler
// defers long past the command's death, nor the daemon's `Running` flag, which
// tracks that same stream. It asks whether the exec's process is in the
// container's process list — `ps` on the daemon's host, which the sandboxed
// command can neither reach nor forge.
//
// The two instants are watched independently, each on its own timer, because
// the overrun check is the guarantee and nothing may delay it: run in sequence,
// a first `top` that stalls on a slow daemon would still be waiting when the
// command overran and exited, and the stream's close would then cancel the wait
// before it ever reached the overrun instant — the overrun unmeasured, read as
// a clean finish.
//
// They run on two contexts. sleepCtx times the waits and is cancelled the moment
// the output stream closes: a probe still sleeping then never mattered, and the
// close is what unblocks it. confirmCtx times only the overrun `top` — a probe
// that has already reached the overrun instant and is mid-request. That request
// must not be cancelled by the stream closing: a command that overran and then
// exited during its own confirming probe would otherwise have the cancellation
// read as "process gone" and its overrun erased. confirmCtx outlives the stream
// close and dies only on Exec's own bound or the caller giving up.
//
// A probe whose *wait* is cut short answers false, and correctly: the stream
// cannot close while the process that owns it is alive, so a close before an
// instant is a command that had already finished by it. A probe cut short
// mid-request is a different question, and alive reads it against the deadline.
func (c *container) probeDeadline(sleepCtx, confirmCtx context.Context, pid int, deadline time.Duration, start time.Time) <-chan verdict {
	answer := make(chan verdict, 1)
	var atDeadline, overran bool
	var wg sync.WaitGroup
	wg.Add(2)
	// Alive as the deadline arrived, so a SIGKILL that follows is the watchdog's?
	go func() {
		defer wg.Done()
		if sleepUntil(sleepCtx, start.Add(deadline-c.probeLead)) {
			atDeadline = c.alive(sleepCtx, pid, start.Add(deadline))
		}
	}()
	// Still alive once the deadline and the slop had both passed? The guarantee,
	// so it keeps its own clock and never waits on the probe above.
	go func() {
		defer wg.Done()
		if sleepUntil(sleepCtx, start.Add(deadline+c.overrunSlop)) {
			overran = c.aliveOrTimedOut(confirmCtx, pid)
		}
	}()
	go func() {
		wg.Wait()
		answer <- verdict{aliveAtDeadline: atDeadline, overran: overran}
	}()
	return answer
}

// sleepUntil reports whether it got there.
func sleepUntil(ctx context.Context, t time.Time) bool {
	timer := time.NewTimer(time.Until(t))
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// alive answers the pre-deadline probe. Its context is the one the stream close
// cancels, and what that cancellation is worth depends on when Exec sees it —
// its own host-side reading, needing nothing from inside the container. Seen
// before the deadline it settles the question: nothing that held the stream is
// left, so the command was gone by the deadline. Seen at or after it the close
// says nothing about the deadline, because the watchdog's punctual kill is itself
// what closes the stream, and so is a straggler outliving a command that finished
// early — an unanswered probe, which is the same thing as a daemon that would not
// answer, and takes the same fail-open answer below.
//
// Seen, not recorded: the cancellation is noticed a scheduling hop after the
// close, so this reads the later case for a close within a hop of the deadline —
// like the probe lead itself, a cost paid in the direction of the label rather
// than away from it. What it costs in full is a command that SIGKILLs itself
// before the deadline, leaves something backgrounded holding its stream past it,
// and gets no answer out of the daemon: that reads as a timeout. The overrun
// probe's own fail-open rule already did this to the same command a slop later;
// this brings it forward to the deadline, and only ever adds a timeout.
func (c *container) alive(ctx context.Context, pid int, deadlineAt time.Time) bool {
	for range 2 {
		alive, err := c.api.processAlive(ctx, c.id, pid)
		if err == nil {
			return alive
		}
		if ctx.Err() != nil {
			if time.Now().Before(deadlineAt) {
				// The stream closed before the deadline, so the process it was
				// holding is gone, and nobody is waiting on this answer.
				return false
			}
			break
		}
	}
	// The daemon would not say. Assume the command is still running: hiding an
	// overrun breaks the deadline's guarantee, while mislabelling one costs a
	// tool call.
	return true
}

// aliveOrTimedOut answers the overrun probe, which has already reached the
// overrun instant and only needs the daemon to confirm what it saw. Its context
// is not the one the stream close cancels, so — unlike alive — a cancellation
// here is Exec running out of its own bound, not the process finishing; that,
// and a daemon that will not answer, both read as still running. Erasing an
// overrun would break the guarantee; over-reporting one costs a tool call.
func (c *container) aliveOrTimedOut(ctx context.Context, pid int) bool {
	for range 2 {
		alive, err := c.api.processAlive(ctx, c.id, pid)
		if err == nil {
			return alive
		}
		if ctx.Err() != nil {
			break
		}
	}
	return true
}

// Exec waits at most Timeout + killGrace for the command itself; the daemon
// round trips around it (create the exec, collect its code) are bounded by ctx
// and exitBudget instead.
//
// The deadline is enforced twice, and only the second one is a guarantee. The
// watchdog inside the container does the killing, but it is a process the
// command can find and kill; Exec therefore stops waiting on its own clock, and
// treats any command that outlived its deadline as timed out no matter what
// exit code it chose. The one thing a command buys by killing its watchdog is
// overrunSlop of unnoticed overrun.
func (c *container) Exec(ctx context.Context, req sandbox.ExecRequest) (result sandbox.ExecResult, err error) {
	if err := sandbox.CheckCommand(req.Command); err != nil {
		return sandbox.ExecResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return sandbox.ExecResult{}, err
	}
	seconds := 0
	if req.Timeout > 0 {
		seconds = int(math.Ceil(req.Timeout.Seconds()))
	}
	// The watchdog can only sleep whole seconds, so its deadline — not the
	// caller's unrounded request — is the one a kill has to have arrived after.
	deadline := time.Duration(seconds) * time.Second

	state := execgroup.State()
	argv := []string{"/bin/bash", "-c", execWrapper,
		"map-exec", req.Command, strconv.Itoa(seconds), state}
	execID, err := c.createExec(ctx, argv, false, state)
	if err != nil {
		return sandbox.ExecResult{}, c.wrap(err)
	}

	runCtx := ctx
	if seconds > 0 {
		var cancel context.CancelFunc
		runCtx, cancel = context.WithTimeout(ctx, deadline+c.killGrace)
		defer cancel()
	}

	// Start the clock before the request that starts the command, so the round
	// trip is charged to the sandbox and never shortens the command's measured
	// life. Untimed execs stay silence-guarded through stream EOF; timed execs
	// guard only the HTTP handshake because the command may legitimately run
	// silently up to ExecRequest.Timeout (which runCtx already bounds).
	start := time.Now()
	defer c.cancelOnError(ctx, state, &err)
	stream, err := c.api.execStart(runCtx, execID, seconds == 0)
	if err != nil {
		return sandbox.ExecResult{}, c.wrap(err)
	}
	defer stream.Close()

	probeCtx, stopProbing := context.WithCancel(runCtx)
	defer stopProbing()
	var probed <-chan verdict
	if seconds == 0 {
		// No deadline: nothing to hit, nothing to hide.
		none := make(chan verdict, 1)
		none <- verdict{}
		probed = none
	} else {
		pid, err := c.execPid(ctx, execID)
		if err != nil {
			return sandbox.ExecResult{}, c.wrap(err)
		}
		// probeCtx times the sleeps and dies when the stream closes; runCtx
		// carries the overrun confirmation, which the stream close must not
		// cancel, and which runCtx's own Timeout+killGrace still bounds.
		probed = c.probeDeadline(probeCtx, runCtx, pid, deadline, start)
	}

	// Drain in the background: a command blocks on a full pipe, so nothing may
	// wait on the command before reading what it wrote.
	type output struct {
		stdout, stderr []byte
		cut            streamsCut
		err            error
	}
	drained := make(chan output, 1)
	go func() {
		stdout, stderr, cut, err := demux(stream, sandbox.MaxOutputBytes)
		drained <- output{stdout, stderr, cut, err}
	}()

	var out output
	var abandoned bool
	select {
	case out = <-drained:
		if out.err != nil {
			return sandbox.ExecResult{}, out.err
		}
	case <-runCtx.Done():
		if ctx.Err() != nil {
			return sandbox.ExecResult{}, ctx.Err()
		}
		// Our own deadline, not the caller's. Stop reading and take what came.
		abandoned = true
		stream.Close()
		out = <-drained
	}

	// The command is over, or has been given up on. Either way both probes have
	// run or been overtaken by the stream closing, which cannot happen while the
	// process holding it is alive.
	stopProbing()
	v := <-probed

	if abandoned && v.overran {
		// The command outlived the watchdog that should have killed it — it can
		// kill that watchdog — so the timeout is called here instead. Its exit
		// code is not ours to collect: it has not exited. Whatever is still
		// running dies with the session's container.
		return sandbox.ExecResult{
			Stdout: string(out.stdout), Stderr: string(out.stderr),
			ExitCode: sigkillExit, TimedOut: true,
			StdoutTruncated: out.cut.stdout, StderrTruncated: out.cut.stderr,
		}, nil
	}

	// Inspect on the caller's context: runCtx is spent by definition on any
	// command that ran to its deadline.
	code, err := c.exitCode(ctx, execID)
	if err != nil {
		return sandbox.ExecResult{}, err
	}

	// Two ways a finished command can have hit its deadline.
	//
	// One: the watchdog killed it — SIGKILL, and the command was alive to receive
	// it, which a command cannot survive SIGKILL to fake. A command that SIGKILLs
	// itself is normally excluded by that same aliveness, the probe having found
	// it already gone. Two such commands are not excluded, and both read as the
	// watchdog's, erring toward the timeout label rather than away from it: one
	// that kills itself inside the probe's short lead, the deliberate cost of
	// sampling a lead ahead of the deadline; and one whose probe went unanswered,
	// where all that is left to read is an exec stream held open past the deadline
	// by something the command backgrounded, and that says nothing about the
	// command (see alive).
	//
	// Two: it was still running after the deadline and the slop, and exited
	// anyway, which on the honest path is impossible, because the watchdog would
	// have killed it first. (A command the kernel OOM-kills past its deadline
	// reads as a timeout. It hit a limit and produced nothing; the label is close
	// enough, and the alternative is to guess.)
	//
	// Three, since #390: the watchdog says it fired. Asked only when the other two
	// have already come back false and the exit code still says SIGKILL, which is
	// exactly the state the misclassification lives in — so the extra round trip
	// is paid on the rare path rather than on every command.
	timedOut := classifyTimeout(seconds > 0, code, c.watchdogFired(ctx, seconds, code, v, state), v)
	return sandbox.ExecResult{
		Stdout:          string(out.stdout),
		Stderr:          string(out.stderr),
		ExitCode:        code,
		TimedOut:        timedOut,
		StdoutTruncated: out.cut.stdout,
		StderrTruncated: out.cut.stderr,
	}, nil
}

// classifyTimeout decides TimedOut from the three things Exec can know about a
// finished command, and nothing else — no clock, so what it decides is testable
// without one. It is the k8s backend's function, case for case: the two backends
// share a contract suite, and a shared suite is worth little if they disagree
// about what a timeout is. The k8s one also weighs its wrapper's record of how
// long the command ran (#832), a witness this backend cannot keep: its wrapper
// execs the command in place, so nothing outlives the command to time it.
//
// An exit code of 137 is evidence, not proof: bash reports it for a job
// SIGKILLed out from under it, and a command is free to choose it. What it rules
// out is a command that reports some other code and calls itself killed.
//
// The witnesses it is read against, in the order they were added. The command
// was still alive when the pre-deadline probe looked, so a SIGKILL after that is
// the watchdog's — but the probe is a `top` against the daemon, and on a loaded
// host it can be scheduled past the kill it was sent to see, at which point it
// answers, honestly, that the process is gone (#390; the k8s backend lost the
// same classification to the same race in #95 and #110). Or it outlived the
// deadline and the slop and exited anyway, which needs no exit code, since none
// it chose could be believed. Or — the answer to that race — the watchdog
// reports having fired, the one witness that is not a guess about timing.
//
// The mark is not quite proof of authorship: the watchdog marks after `kill -0`
// says the command is there, and a command that exits between that look and the
// signal is marked without having been killed. Requiring a SIGKILL alongside is
// what makes that harmless — the command's own exit code is whatever it chose —
// except for the one command that chooses 137 inside that window, which is the
// same unconditional cost the probe lead has always paid.
//
// **Every term only ever adds a timeout, and that is what lets this backend
// weigh in-container state at all.** Keeping the verdict out of the container was
// deliberate here, and remains the rule for everything the sandbox *guarantees*:
// the watchdog is a process the command can find and kill, so the deadline is
// enforced from outside, by Exec's own clock, and none of that changes. What
// changes is that one more piece of evidence may now *raise* a verdict. A tenant
// who forges the mark mislabels its own tool call as a timeout, having also had
// to exit 137 to be believed.
//
// Suppressing it is the residual limitation, and worth stating plainly rather
// than filing under "monotonic and therefore safe". A command can read $3 out of
// its watchdog's argv in /proc and pre-create the directory, so the `mkdir` fails
// EEXIST and the watchdog kills anyway; or delete it after the mark is written
// and before the daemon is asked. Either way this term goes back to false and a
// punctual timeout of that command reads as a plain SIGKILL — which is exactly
// what it did before this existed. So the accurate claim is that suppression
// costs the *tenant's own* call its timeout label and restores the pre-#390
// behaviour, not that erasure is harmless: the mark is a fix for probes that were
// scheduled late, which is a race, and it is best effort against a command that
// is actively hostile to its own label. What no tenant can do is hide an overrun
// or survive the deadline: `overran` is measured from outside, never reads the
// mark, and the kill is not conditional on any of this.
func classifyTimeout(deadlined bool, code int, watchdogFired bool, v verdict) bool {
	// A command with no deadline was never given a watchdog, so nothing can
	// honestly have marked it and no probe ever ran. Saying so here rather than
	// trusting the terms to come out false keeps a planted mark from labelling an
	// untimed command as timed out.
	if !deadlined {
		return false
	}
	return (code == sigkillExit && (watchdogFired || v.aliveAtDeadline)) || v.overran
}

// watchdogFired asks the daemon whether the watchdog left its mark, and only
// when the answer can still change the verdict: a deadlined command whose exit
// code says SIGKILL and whose two probes both came back false. Everywhere else
// classifyTimeout has already decided, and this is a round trip that would buy
// nothing.
//
// The read is out-of-band — a HEAD against the archive endpoint, the daemon
// answering for the container's filesystem — so it needs no second exec, cannot
// be delayed by whatever the command left running, and asks nothing of the
// container's userland.
//
// A daemon that will not answer reads as "not fired", which is the one place
// this file deliberately does *not* fail toward the timeout label: the mark
// exists to add precision, so an unreadable mark leaves the classification
// exactly where it stood before the mark existed, rather than turning a daemon
// hiccup into a timeout on a command that finished early and chose 137.
//
// Nothing removes the mark. It is an empty directory under /tmp, written only by
// a watchdog that actually fired — so at most one per timed-out command — inside
// a container that is per-session and disposable. The alternative is an exec per
// timeout purely to `rmdir`, spending a round trip on the path that is already
// the slow one, in a container the session's end throws away.
func (c *container) watchdogFired(ctx context.Context, seconds, code int, v verdict, state string) bool {
	if seconds == 0 || code != sigkillExit || v.aliveAtDeadline || v.overran {
		return false
	}
	fired, err := c.api.pathExists(ctx, c.id, state+".killed")
	return err == nil && fired
}

// pollExec inspects the exec until ready is satisfied, giving up after
// exitBudget so a daemon that never reaches the state fails loudly rather than
// hanging; stuck is that give-up error. The daemon round trips here are bounded
// by exitBudget rather than by a command's deadline.
func (c *container) pollExec(ctx context.Context, execID string, ready func(execInfo) bool, stuck string) (execInfo, error) {
	giveUp := time.Now().Add(c.exitBudget)
	for {
		info, err := c.api.execInspect(ctx, execID)
		if err != nil {
			return execInfo{}, err
		}
		if ready(info) {
			return info, nil
		}
		if time.Now().After(giveUp) {
			return execInfo{}, errors.New(stuck)
		}
		select {
		case <-ctx.Done():
			return execInfo{}, ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// execPid is the exec's process as the daemon's host numbers it. A zero pid
// would silently disarm the deadline probes — every later question about the
// command's life would answer "gone" — so it is retried, and then it is fatal.
func (c *container) execPid(ctx context.Context, execID string) (int, error) {
	info, err := c.pollExec(ctx, execID, func(i execInfo) bool { return i.Pid != 0 },
		fmt.Sprintf("docker: exec %s never reported a pid", execID))
	if err != nil {
		return 0, err
	}
	return info.Pid, nil
}

// exitCode polls the finished exec. The stream closes when the process exits,
// but the daemon publishes the code a moment later.
func (c *container) exitCode(ctx context.Context, execID string) (int, error) {
	info, err := c.pollExec(ctx, execID, func(i execInfo) bool { return !i.Running },
		fmt.Sprintf("docker: exec %s still running after its output closed", execID))
	if err != nil {
		return 0, c.wrap(err)
	}
	return info.ExitCode, nil
}

func (c *container) ReadFile(ctx context.Context, path string) ([]byte, error) {
	stream, entry, err := c.openFile(ctx, path, sandbox.MaxFileBytes)
	if err != nil {
		return nil, err
	}
	defer stream.Close()
	data := make([]byte, entry.size)
	if _, err := io.ReadFull(entry.reader, data); err != nil {
		return nil, fmt.Errorf("docker: read %s: %w", path, err)
	}
	return data, nil
}

func (c *container) ReadFileRange(ctx context.Context, path string, lines sandbox.LineRange) ([]byte, error) {
	stream, _, err := c.ReadFileStream(ctx, path, math.MaxInt64)
	if err != nil {
		return nil, err
	}
	defer stream.Close()
	return lines.Read(ctx, stream)
}

// ReadFileStream hands the archive entry's bytes through as they arrive from
// the daemon, so a harvest-scale file never buffers here; closing the returned
// reader closes the archive stream.
func (c *container) ReadFileStream(ctx context.Context, path string, maxBytes int64) (io.ReadCloser, int64, error) {
	stream, entry, err := c.openFile(ctx, path, maxBytes)
	if err != nil {
		return nil, 0, err
	}
	return struct {
		io.Reader
		io.Closer
	}{entry.reader, stream}, entry.size, nil
}

// fileEntry is an opened archive entry: the tar-framed reader positioned at
// the file's bytes, and the size its header declared.
type fileEntry struct {
	reader io.Reader
	size   int64
}

// openFile fetches path from the container's archive endpoint and classifies
// what came back, refusing anything but a regular file of at most maxBytes.
// On success the caller owns the returned stream and must close it; every
// failure path closes it here.
func (c *container) openFile(ctx context.Context, path string, maxBytes int64) (io.ReadCloser, fileEntry, error) {
	stream, err := c.api.getArchive(ctx, c.id, path)
	if err != nil {
		if statusIs(err, 404) && !containerGone(err) {
			return nil, fileEntry{}, fmt.Errorf("%s: %w", path, sandbox.ErrFileNotExist)
		}
		if !containerGone(err) && !errors.Is(err, sandbox.ErrStalled) {
			// The daemon reports a path blocked by a non-directory as a plain 500
			// carrying its own lstat message, so what the read hit is asked in the
			// sandbox rather than parsed out of that message. It is the read's
			// *parent* chain that is in question — the file itself being a regular
			// file is the normal case here — and only a read that already failed
			// asks, so nothing is spent on the path that works.
			if fault := c.pathFault(ctx, gopath.Dir(path)); fault != nil {
				return nil, fileEntry{}, fmt.Errorf("%s: %w", path, fault)
			}
		}
		return nil, fileEntry{}, c.wrap(err)
	}

	archive := tar.NewReader(stream)
	header, err := archive.Next()
	if err != nil {
		stream.Close()
		return nil, fileEntry{}, fmt.Errorf("docker: read %s: %w", path, err)
	}
	switch header.Typeflag {
	case tar.TypeDir:
		stream.Close()
		return nil, fileEntry{}, fmt.Errorf("%s: %w", path, sandbox.ErrIsDirectory)
	case tar.TypeReg:
	default:
		stream.Close()
		return nil, fileEntry{}, fmt.Errorf("%s is not a regular file: %w", path, sandbox.ErrNotRegularFile)
	}
	if header.Size > maxBytes {
		stream.Close()
		return nil, fileEntry{}, fmt.Errorf("%s is %d bytes: %w", path, header.Size, sandbox.ErrFileTooLarge)
	}
	return stream, fileEntry{reader: archive, size: header.Size}, nil
}

func (c *container) WriteFile(ctx context.Context, path string, data []byte) error {
	return c.WriteFileStream(ctx, path, bytes.NewReader(data), int64(len(data)))
}

func (c *container) WriteFileResolved(ctx context.Context, path string, data []byte) (string, error) {
	return c.fileWriter().WriteFileResolved(ctx, path, data)
}

func (c *container) WriteFileStream(ctx context.Context, path string, src io.Reader, size int64) error {
	return c.fileWriter().WriteFileStream(ctx, path, src, size)
}

func (c *container) WriteFiles(ctx context.Context, files []sandbox.FileWrite) error {
	return c.fileWriter().WriteFiles(ctx, files)
}

func (c *container) WaitIdle(ctx context.Context) error {
	return sandbox.CheckIdle(ctx, c.onlyInitSession, c.fileCommand)
}

// Managed commands start in a different session from the container's
// init. Only skip the in-container check when the daemon sees init and
// no other session. An ambiguous reply leaves time for the normal check.
func (c *container) onlyInitSession(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	info, err := c.api.inspectContainer(ctx, c.id)
	if err != nil || info.ID != c.id || !info.State.Running || info.State.PID <= 0 || len(info.ExecIDs) > 0 {
		return false
	}
	// The daemon can omit a parent that exits during top, before
	// listing its child. Bracket the cgroup task count with identical
	// sets of init-session PIDs. Any extra task requires the full check.
	before := c.initSessionPIDs(ctx, info.State.PID)
	if len(before) == 0 {
		return false
	}
	var stats struct {
		ID   string `json:"id"`
		PIDs struct {
			Current int `json:"current"`
		} `json:"pids_stats"`
	}
	if err := c.api.getJSON(ctx, "/containers/"+c.id+"/stats?stream=false&one-shot=true", &stats); err != nil || stats.PIDs.Current != len(before) {
		return false
	}
	// Moby 28.5.2 omits the ID from successful one-shot responses.
	if stats.ID != "" && stats.ID != c.id {
		return false
	}
	return maps.Equal(before, c.initSessionPIDs(ctx, info.State.PID)) && ctx.Err() == nil
}

func (c *container) initSessionPIDs(ctx context.Context, initPID int) map[int]struct{} {
	var top processList
	if err := c.api.getJSON(ctx, "/containers/"+c.id+"/top?ps_args=-eo+pid,sid", &top); err != nil || !slices.Equal(top.Titles, []string{"PID", "SID"}) {
		return nil
	}
	init := strconv.Itoa(initPID)
	pids := make(map[int]struct{}, len(top.Processes))
	for _, row := range top.Processes {
		if len(row) != 2 || row[1] != init {
			return nil
		}
		pid, err := strconv.Atoi(row[0])
		if err != nil || pid <= 0 {
			return nil
		}
		pids[pid] = struct{}{}
	}
	if _, seen := pids[initPID]; !seen || len(pids) != len(top.Processes) {
		return nil
	}
	return pids
}

func (c *container) fileWriter() sandbox.ExecFileWriter {
	return sandbox.ExecFileWriter{Backend: "docker", StallTimeout: c.api.stallTimeout, TempDir: c.workdir, Exec: c.fileExec}
}

// pathFault asks the sandbox whether a non-directory is what blocked path,
// returning ErrNotDirectory when it is and nil when it is not. Nil is also what a
// probe that could not run itself returns — an image's startup that ended the
// shell first among them (sandbox.ExecStatus): the caller has a real failure to
// report already, and a guess about it would be worse than the daemon's own
// message.
func (c *container) pathFault(ctx context.Context, path string) error {
	res, err := sandbox.ExecStatus(ctx, c, "pathfault", "the path probe of "+path, sandbox.ExecRequest{Command: sandbox.PathFaultShell +
		fmt.Sprintf("__map_path_fault %s\nexit 0", shellQuote(path))})
	if err == nil && res.ExitCode == sandbox.ExitPathNotDirectory {
		return sandbox.ErrNotDirectory
	}
	return nil
}

// Destroy removes the sandbox and, when it is half of a pair, its egress gate.
// Any 404 is success, not just containerGone's: removal has one way to miss, and
// the container's absence is the outcome asked for. No path travels this
// endpoint, so no message can be spoofed into it. The gate is removed after the
// sandbox — the sandbox shares the gate's netns, so the gate must outlive it —
// and both removals are attempted even if the first errors, so a stuck sandbox
// never strands its gate. When both fail, both errors surface (errors.Join) so a
// stuck gate is never masked by the sandbox error.
func (c *container) Destroy(ctx context.Context) error {
	err := removeIgnoring404(ctx, c.api, c.id)
	if c.gateID != "" {
		err = errors.Join(err, removeIgnoring404(ctx, c.api, c.gateID))
	}
	return errors.Join(err, c.api.releaseGuard(ctx, c.sessionID, c.guardVolume))
}

// removeIgnoring404 removes a container, treating its absence as success.
func removeIgnoring404(ctx context.Context, api *apiClient, id string) error {
	if err := api.removeContainer(ctx, id); err != nil && !statusIs(err, 404) {
		return err
	}
	return nil
}

// wrap turns "the container is gone" into the contract's sentinel; every other
// failure keeps the daemon's own message — including a 404 for a stale exec id,
// which is a lost exec, not a lost sandbox.
func (c *container) wrap(err error) error {
	if containerGone(err) {
		return c.gone()
	}
	return err
}

func (c *container) gone() error { return fmt.Errorf("%s: %w", c.id, sandbox.ErrNotFound) }

// shellQuote makes a path a single, literal shell word.
func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// BackendID comes from the server. Two different sockets may reach the same
// engine, and the same socket path can mean different engines on two hosts.
func (p *Provider) BackendID(ctx context.Context) (string, error) {
	var info struct{ ID string }
	if err := p.api.getJSON(ctx, "/info", &info); err != nil {
		return "", fmt.Errorf("inspect Docker engine: %w", err)
	}
	if info.ID == "" || strings.TrimSpace(info.ID) != info.ID {
		return "", errors.New("missing or invalid Docker engine ID")
	}
	return "docker:" + info.ID, nil
}

func (p *Provider) ExistingInstanceID(ctx context.Context, sid domain.ID) (string, error) {
	if sid.IsZero() {
		return "", errors.New("docker: inspect workspace needs a session id")
	}
	info, err := p.api.inspectContainer(ctx, containerName(sid))
	if statusIs(err, 404) {
		return "", sandbox.ErrNotFound
	}
	if err != nil {
		return "", err
	}
	if err := ours(info, sid); err != nil {
		return "", err
	}
	if info.ID == "" {
		return "", errors.New("docker: missing workspace container ID")
	}
	return "docker:" + info.ID, nil
}
