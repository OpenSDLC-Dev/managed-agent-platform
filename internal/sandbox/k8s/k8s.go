package k8s

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	gopath "path"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/gaterun"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/gaterun/uidguard"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sandbox"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sandbox/internal/execgroup"
)

// sessionLabel tags every pod we own, so an operator (and Provision's adoption
// check) can tell this platform's sandboxes from anything else wearing the same
// derived name.
const sessionLabel = "dev.opensdlc.managed-agent-platform.session-id"

// containerName is the sandbox container in every sandbox pod.
const containerName = "sandbox"

// netSetupContainerName is the limited-networking init container in an ungated
// limited pod. Its presence is fixed at pod create, so it is also how adoption
// reads an existing pod's networking shape (adoptable, #296).
const netSetupContainerName = "netsetup"

// gateContainerName is the egress-gate sidecar in a gated pod (plan 12 slice
// 4d) — a native sidecar: an init container with restartPolicy Always, so the
// kubelet starts it (and waits out its startup probe — the admission signal,
// the Docker HEALTHCHECK's analogue) before the sandbox container runs, and
// restarts it independently for the pod's life. On a cluster too old for
// native sidecars the gate never leaves the init phase and the pod never
// starts — fail-closed, not fail-open.
const gateContainerName = "gate"

const guardVolumeName = "sandbox-uidguard"

// readyTimeout bounds how long Provision waits for a freshly-created pod to
// schedule and start. A pull of a cold image is the slow case.
const readyTimeout = 2 * time.Minute

// execErrProbeTimeout bounds the existence check execErr does to reclassify a
// vanished pod, so a diagnostic Get cannot hang a call whose context has no
// deadline of its own.
const execErrProbeTimeout = 10 * time.Second

// reclaimTimeout bounds the detached cleanup of a pod that never became ready,
// which runs off the caller's context so a cancelled caller still triggers it.
const reclaimTimeout = 15 * time.Second

// defaultNetSetupImage carries an `ip` command for the limited-networking init
// container; the sandbox image is only guaranteed /bin/bash.
const defaultNetSetupImage = "busybox"

// Provider provisions per-session pods.
type Provider struct {
	client           *client
	netSetupImage    string
	runtimeClass     string
	nodeSelector     map[string]string
	tolerations      []corev1.Toleration
	imagePullSecrets []corev1.LocalObjectReference
	revoker          sandbox.GateTokenRevoker
	// pidsWarnOnce keeps warnUnenforceablePidsLimit to one line per provider
	// rather than one per provisioned pod.
	pidsWarnOnce sync.Once
}

func New(cfg Config) (*Provider, error) {
	// Placement and pull secrets are parsed before the cluster is reached,
	// deliberately: a malformed value is wrong whether or not the cluster
	// answers, and putting the parse first means the executor's startup fails
	// on the value itself rather than on whatever the connection attempt
	// happened to say (placement.go, pullsecrets.go).
	sel, err := parseNodeSelector(cfg.NodeSelector)
	if err != nil {
		return nil, err
	}
	tol, err := parseTolerations(cfg.Tolerations)
	if err != nil {
		return nil, err
	}
	pull, err := parseImagePullSecrets(cfg.ImagePullSecrets)
	if err != nil {
		return nil, err
	}
	cl, err := newClient(cfg)
	if err != nil {
		return nil, err
	}
	img := cfg.NetSetupImage
	if img == "" {
		img = defaultNetSetupImage
	}
	return &Provider{
		client:           cl,
		netSetupImage:    img,
		runtimeClass:     cfg.RuntimeClass,
		nodeSelector:     sel,
		tolerations:      tol,
		imagePullSecrets: pull,
		revoker:          cfg.GateTokenRevoker,
	}, nil
}

// podName derives a DNS-1123 pod name from the session id. Session ids carry one
// '_' (the "sesn_" prefix separator) which pod names disallow, so it becomes '-';
// the id is otherwise lowercase alphanumeric. The real id lives in a label for
// the adoption check, so this only has to be stable and collision-free.
func podName(sessionID domain.ID) string {
	return "map-" + strings.ReplaceAll(strings.ToLower(string(sessionID)), "_", "-")
}

// Provision returns the session's pod, creating and starting it only if none
// exists. Two executors racing on the same session converge: the loser of the
// create race adopts the winner's pod.
func (p *Provider) Provision(ctx context.Context, spec sandbox.Spec) (sandbox.Sandbox, error) {
	return p.provision(ctx, spec, spec.PackageImage)
}

// A failed pull changes the next create only. A concurrent winner may
// still have successfully pulled the approved package image.
func (p *Provider) provision(ctx context.Context, spec sandbox.Spec, packageImage string) (sandbox.Sandbox, error) {
	if spec.SessionID.IsZero() {
		return nil, errors.New("k8s: provision needs a session id")
	}
	if spec.Image == "" {
		return nil, errors.New("k8s: provision needs an image")
	}
	if err := sandbox.ValidateEnv(spec.Env); err != nil {
		return nil, err
	}
	if err := spec.Hardening.Validate(spec.Gate != nil); err != nil {
		return nil, err
	}
	p.warnUnenforceablePidsLimit(ctx, spec.Hardening)
	workdir, err := spec.EffectiveWorkdir()
	if err != nil {
		return nil, err
	}
	name := podName(spec.SessionID)
	gated := spec.Gate != nil
	pods := p.client.cs.CoreV1().Pods(p.client.namespace)

	var history refusalHistory
	existing, err := pods.Get(ctx, name, metav1.GetOptions{})
	switch {
	case err == nil:
		if aerr := ours(existing, spec.SessionID); aerr != nil {
			return nil, aerr
		}
		if err := checkGuard(existing); err != nil {
			return nil, err
		}
		hadGate := hasGateSidecar(existing)
		// Matching gated pods already have a guarded reclaim path below
		// that also reports identity refusals. Other finished pods cannot
		// come back up or provide a checkpoint for a change of Gate.
		if (!gated || !hadGate) && sandboxFinished(existing) {
			if err := p.removeFinished(ctx, existing, spec); err != nil {
				return nil, err
			}
			break
		}
		if hadGate == gated {
			// A restarting gate does not stop a running sandbox. Report a
			// previous writer before waiting for the sidecar's full timeout.
			if gated && podReady(existing, false) && !podReady(existing, true) {
				if err := p.checkLocalActivity(ctx, existing); err != nil {
					return nil, err
				}
				// A retired Gate cannot recover by waiting for its probe.
				if err := checkWorkspaceGate(ctx, existing, spec); err != nil {
					return nil, err
				}
			}
			ready, err := p.waitReady(ctx, name, gated, existing.UID, &history, "")
			if err != nil {
				if gated {
					// A gated pod that never turns ready may be wedged for good: an
					// executor that crashed between the pod create and the token
					// Persist left a gate that can only ever 401, terminate, and
					// crash-loop — its startup probe never passes, so without this
					// reclaim every retry would re-adopt the same dead pod forever.
					// (The Docker twin rebuilds a stopped gate instead; a native
					// sidecar never presents as stopped.) Reclaim checks readiness
					// again and deletes only the unready version it observed.
					return nil, errors.Join(err, p.reclaimUnready(ctx, existing, spec, history))
				}
				return nil, err
			}
			// A gate wedged before the sandbox starts still needs the
			// guarded reclaim above, even for a mismatched spec (#198).
			return p.admit(ctx, ready, spec, workdir)
		}
		// The pod's gate shape no longer matches the session's (a pre-gate pod
		// for a now-gated session, or the reverse) — refuse intact rather than
		// deleting an existing workspace inside Provision. The caller owns
		// checkpointing, reaping (which revokes any gate token), re-provisioning,
		// and restoring. A legacy gated pod lacking the UID guard still surfaces
		// plain ErrSpecMismatch so it is never auto-migrated.
		return nil, fmt.Errorf("k8s: pod %s has gate sidecar %v where session %s asked for %v: %w (%w)",
			existing.Name, hadGate, spec.SessionID, gated, sandbox.ErrGateShapeMismatch, sandbox.ErrSpecMismatch)
	case !apierrors.IsNotFound(err):
		return nil, fmt.Errorf("k8s: get pod %s: %w", name, err)
	}

	// The gate token is minted in memory before the create (the pod spec must
	// carry it) and persisted only after winning it — an adoption never mints,
	// so it never revokes the token a running gate is authenticating with.
	var gateToken string
	if gated {
		gateToken = spec.Gate.TokenMinter.Generate()
	}
	createSpec := spec
	createSpec.PackageImage = packageImage
	requested := p.podSpec(name, workdir, createSpec, gateToken)
	if err := checkGuard(requested); err != nil {
		return nil, err
	}
	if err := createSpec.LabelPackageImage(ctx, requested.Labels); err != nil {
		return nil, err
	}
	created, createErr := pods.Create(ctx, requested, metav1.CreateOptions{})
	if apierrors.IsAlreadyExists(createErr) { // another executor created it first
		existing, gerr := pods.Get(ctx, name, metav1.GetOptions{})
		if gerr != nil {
			return nil, fmt.Errorf("k8s: get pod %s: %w", name, gerr)
		}
		if aerr := ours(existing, spec.SessionID); aerr != nil {
			return nil, aerr
		}
		if hasGateSidecar(existing) != gated {
			// The race winner has the wrong gate shape; fail closed and let the
			// next attempt replace it rather than serve a mismatched sandbox.
			return nil, fmt.Errorf("k8s: pod %s raced into a mismatched gate shape", name)
		}
		if err := checkGuard(existing); err != nil {
			return nil, err
		}
		if aerr := adoptable(existing, spec, workdir); aerr != nil {
			return nil, aerr
		}
		// The loser's generated token is discarded unpersisted; the winner's stays.
		created = existing
		packageImage = "" // never retire another creator's pod on a pull failure
	} else if createErr != nil {
		return nil, fmt.Errorf("k8s: create pod %s: %w", name, createErr)
	}
	if createErr == nil && gated {
		// Validate the admission result before activating the token.
		if !hasGateSidecar(created) {
			return nil, fmt.Errorf("k8s: admitted pod %s lost its gate: %w", name, sandbox.ErrSpecMismatch)
		}
		if err := checkGuard(created); err != nil {
			return nil, err
		}
		if err := adoptable(created, spec, workdir); err != nil {
			return nil, err
		}
		token, err := podGateToken(created)
		if err != nil {
			return nil, err
		}
		if token != gateToken {
			return nil, fmt.Errorf("k8s: admitted pod %s changed its gate credential: %w", name, sandbox.ErrSpecMismatch)
		}
		if perr := spec.Gate.TokenMinter.Persist(ctx, spec.SessionID, gateToken); perr != nil {
			// A lost commit reply leaves persistence uncertain. Retire this
			// exact token before dropping the pod that makes it discoverable.
			cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), reclaimTimeout)
			defer cancel()
			return nil, errors.Join(fmt.Errorf("k8s: persist gate token for %s: %w", name, perr),
				p.discardFailedGate(cleanupCtx, created, spec))
		}
	}
	ready, err := p.waitReady(ctx, name, gated, created.UID, &history, packageImage)
	if errors.Is(err, errPackagePull) {
		if err := p.retirePackageAttempt(ctx, ready, spec, gateToken); err != nil {
			return nil, err
		}
		return p.provision(ctx, spec, "")
	}
	if err != nil {
		if createErr == nil {
			// We created this pod and it never came up — a bad image wedges it in
			// ImagePullBackOff, and RestartPolicyNever never retries. Reclaim it so
			// a later attempt on this session starts clean instead of re-adopting
			// the wedged pod. reclaimUnready deletes only the exact pod we created
			// and only while it is still not ready, so it cannot delete a
			// same-named replacement or one another executor has since adopted.
			return nil, errors.Join(err, p.reclaimUnready(ctx, created, spec, history))
		}
		return nil, err
	}
	return p.admit(ctx, ready, spec, workdir)
}

// A sidecar can still report Ready after a failed cleanup retired its
// token. Check the actual Pod, including after losing a create race.
func (p *Provider) admit(ctx context.Context, ready *corev1.Pod, spec sandbox.Spec, workdir string) (sandbox.Sandbox, error) {
	if err := adoptable(ready, spec, workdir); err != nil {
		return nil, err
	}
	if spec.Gate != nil {
		if err := checkGateToken(ctx, ready, spec.SessionID, spec.Gate.TokenMinter); err != nil {
			return nil, err
		}
	}
	return p.attachPod(ready, workdir), nil
}

// A pod created with an image-selected entrypoint cannot supply evidence of
// admission when a later executor adopts it or reaches it for a checkpoint.
func checkGuard(pod *corev1.Pod) error {
	if !hasGateSidecar(pod) {
		return nil
	}
	privateVolume := slices.ContainsFunc(pod.Spec.Volumes, func(v corev1.Volume) bool {
		return v.Name == guardVolumeName && v.EmptyDir != nil
	})
	gateMount := slices.ContainsFunc(pod.Spec.InitContainers, func(c corev1.Container) bool {
		return c.Name == gateContainerName && hasGuardMount(c.VolumeMounts, false)
	})
	if !privateVolume || !gateMount {
		return fmt.Errorf("k8s: pod %s lacks the gate's private launcher volume: %w", pod.Name, sandbox.ErrSpecMismatch)
	}
	for _, c := range pod.Spec.Containers {
		probe := c.StartupProbe
		if c.Name == containerName && len(c.Command) > 0 && c.Command[0] == uidguard.Path &&
			probe != nil && probe.Exec != nil && slices.Equal(probe.Exec.Command, []string{uidguard.Path}) &&
			hasGuardMount(c.VolumeMounts, true) {
			return nil
		}
	}
	return fmt.Errorf("k8s: pod %s lacks gated sandbox identity admission: %w", pod.Name, sandbox.ErrSpecMismatch)
}

func hasGuardMount(mounts []corev1.VolumeMount, readOnly bool) bool {
	mounted := false
	for _, m := range mounts {
		if strings.HasPrefix(m.MountPath, uidguard.Dir+"/") {
			return false
		}
		if m.MountPath == uidguard.Dir || m.Name == guardVolumeName {
			if m.Name != guardVolumeName || m.MountPath != uidguard.Dir || m.ReadOnly != readOnly || m.SubPath != "" || m.SubPathExpr != "" {
				return false
			}
			mounted = true
		}
	}
	return mounted
}

// hasGateSidecar reports whether the pod carries the egress-gate sidecar — the
// shape check behind adopt-or-replace when a session's gate need changes.
func hasGateSidecar(pod *corev1.Pod) bool {
	for _, c := range pod.Spec.InitContainers {
		if c.Name == gateContainerName {
			return true
		}
	}
	return false
}

// hasNetSetup reports whether the pod carries the limited-networking init
// container — the fixed-at-create mark of an ungated limited pod.
func hasNetSetup(pod *corev1.Pod) bool {
	for _, c := range pod.Spec.InitContainers {
		if c.Name == netSetupContainerName {
			return true
		}
	}
	return false
}

func sandboxContainer(pod *corev1.Pod) *corev1.Container {
	for i := range pod.Spec.Containers {
		if c := &pod.Spec.Containers[i]; c.Name == containerName {
			return c
		}
	}
	return nil
}

// adoptable checks session ownership again and compares the observed
// pod with the requested spec. A mismatch cannot be
// reconciled by adopting — the pod would keep the containment it was created
// with, not the one this call asks for. Checked on both adoption paths before
// the pod is handed to a tool run; a mismatch fails closed with
// sandbox.ErrSpecMismatch and removes nothing, exactly as the docker backend's
// adoptable does (#296, the k8s twin of #29): the platform has no replacement
// lifecycle for a live session's sandbox, and deleting on a caller-supplied
// spec would hand a caller's bug the pod's filesystem. A gated pod's
// networking is not re-checked here — hasGateSidecar has already matched the
// gate shape, and the sidecar pins the egress path — and Spec.Env and
// Spec.Hardening, equally fixed at create, are deliberately not compared
// either, matching docker (sandboxtest's SpecEnvBoundAtProvision pins the Env
// half).
func adoptable(pod *corev1.Pod, spec sandbox.Spec, workdir string) error {
	if err := ours(pod, spec.SessionID); err != nil {
		return err
	}
	if spec.Gate == nil {
		// An ungated pod's networking was fixed at create by whether the
		// netsetup init container flushed its routes: present means limited,
		// absent means unrestricted.
		if want, got := spec.Networking.Type == domain.NetLimited, hasNetSetup(pod); got != want {
			return fmt.Errorf("k8s: pod %s has limited networking %v where session %s asked for %v: %w",
				pod.Name, got, spec.SessionID, want, sandbox.ErrSpecMismatch)
		}
	}
	sb := sandboxContainer(pod)
	if sb == nil {
		return fmt.Errorf("k8s: pod %s carries no %s container: %w", pod.Name, containerName, sandbox.ErrSpecMismatch)
	}
	if !spec.CanAdoptImage(sb.Image, podInstanceID(pod.UID), pod.Labels[sandbox.PackageImageLabel]) {
		// Verbatim: the API server stores the image string exactly as created.
		// A mutating admission webhook that rewrites image references would
		// make every adoption mismatch here; the platform does not
		// special-case that — configure the post-rewrite reference.
		return fmt.Errorf("k8s: pod %s was created from image %q where session %s asked for %q: %w",
			pod.Name, sb.Image, spec.SessionID, spec.Image, sandbox.ErrSpecMismatch)
	}
	if sb.WorkingDir != workdir {
		return fmt.Errorf("k8s: pod %s was created with workdir %q where session %s asked for %q: %w",
			pod.Name, sb.WorkingDir, spec.SessionID, workdir, sandbox.ErrSpecMismatch)
	}
	return nil
}

// CheckEmpty includes terminating pods and pods with an empty session label.
func (p *Provider) CheckEmpty(ctx context.Context) error {
	pods, err := p.client.cs.CoreV1().Pods(p.client.namespace).List(ctx,
		metav1.ListOptions{LabelSelector: sessionLabel, Limit: 1})
	if err != nil {
		return fmt.Errorf("k8s: check target namespace: %w", err)
	}
	if len(pods.Items) != 0 || pods.Continue != "" {
		return errors.New("k8s: target namespace has Platform sandbox pods")
	}
	return nil
}

// Owned lists the distinct session ids of every pod in this namespace carrying
// the ownership label — the gate rides inside the sandbox pod here, so one pod
// is a session's entire holding.
func (p *Provider) Owned(ctx context.Context) ([]domain.ID, error) {
	pods, err := p.client.cs.CoreV1().Pods(p.client.namespace).List(ctx,
		metav1.ListOptions{LabelSelector: sessionLabel})
	if err != nil {
		return nil, fmt.Errorf("k8s: list owned pods: %w", err)
	}
	seen := make(map[domain.ID]struct{}, len(pods.Items))
	var out []domain.ID
	for i := range pods.Items {
		id := domain.ID(pods.Items[i].Labels[sessionLabel])
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out, nil
}

// Reap destroys everything this namespace owns for the session — its pod, gate
// sidecar included — revoking the session's gate token first when the provider
// has a revoker (#197; revoke-before-teardown keeps a partial failure
// retryable). It selects by label rather than deriving the pod name, needs no
// live handle, and waits for each pod object to be gone from the API
// (deleteAndWaitGone) — never returning success, or failure, on a pod that is
// merely terminating. The delete is grace-0, so "gone" carries Destroy's own
// bound: the API object is final at once, while a partitioned node's kubelet
// may lag stopping the containers. A session owning nothing is a no-op.
func (p *Provider) Reap(ctx context.Context, sessionID domain.ID) error {
	if p.revoker != nil {
		if err := p.revoker.Revoke(ctx, sessionID); err != nil {
			return fmt.Errorf("k8s: revoke gate token for session %s: %w", sessionID, err)
		}
	}
	return p.reap(ctx, sessionID, nil)
}

func (p *Provider) ReapLocked(ctx context.Context, sessionID domain.ID, guard sandbox.ReapGuard) error {
	return p.reap(ctx, sessionID, &guard)
}

func (p *Provider) reap(ctx context.Context, sessionID domain.ID, guard *sandbox.ReapGuard) error {
	pods, err := p.client.cs.CoreV1().Pods(p.client.namespace).List(ctx,
		metav1.ListOptions{LabelSelector: sessionLabel + "=" + string(sessionID)})
	if err != nil {
		return fmt.Errorf("k8s: list session %s pods: %w", sessionID, err)
	}
	if guard != nil {
		var instance string
		for i := range pods.Items {
			pod := &pods.Items[i]
			if pod.UID == "" {
				return errors.New("k8s: missing Pod identity during teardown")
			}
			if pod.Name == podName(sessionID) {
				instance = "k8s:" + string(pod.UID)
			}
		}
		if err := guard.Authorize(ctx, instance); err != nil {
			return fmt.Errorf("k8s: authorize sandbox teardown: %w", err)
		}
	}
	var errs error
	for i := range pods.Items {
		errs = errors.Join(errs, p.deleteAndWaitGone(ctx, pods.Items[i].Name, pods.Items[i].UID))
	}
	return errs
}

// Export streams one root out of the session's pod as a tar via an in-pod
// `tar -cf - -C <parent> <base>` exec — members under one top-level directory
// named after the root's base name, matching the Docker archive endpoint's
// shape so the checkpoint engine reads one contract. The pod is selected by
// label, never by derived name, and must be running: a K8s exec has no
// stopped-container path, so an unexecable pod surfaces its error and the
// caller degrades to reap-without-checkpoint (plan 24 D8). tar is the image
// contract's one guaranteed archiver.
func (p *Provider) Export(ctx context.Context, sessionID domain.ID, instanceID, root string) (io.ReadCloser, error) {
	pods, err := p.client.cs.CoreV1().Pods(p.client.namespace).List(ctx,
		metav1.ListOptions{LabelSelector: sessionLabel + "=" + string(sessionID)})
	if err != nil {
		return nil, fmt.Errorf("k8s: list session %s pods: %w", sessionID, err)
	}
	i := slices.IndexFunc(pods.Items, func(obj corev1.Pod) bool {
		return obj.UID != "" && "k8s:"+string(obj.UID) == instanceID
	})
	if i < 0 {
		return nil, sandbox.ErrNotFound
	}
	obj := &pods.Items[i]
	name := obj.Name
	if err := checkGuard(obj); err != nil {
		return nil, err
	}
	client := p.client.forSandbox(hasGateSidecar(obj), obj.UID)
	// A three-way probe, not a bare `test -e`: an exit-1 there conflates a
	// genuinely missing root with one an unsearchable ancestor hides (an
	// agent chmod-000ing a directory it owns), and skipping the latter would
	// mark a PARTIAL checkpoint ready as if complete. Missing is believed
	// only when the deepest existing ancestor is searchable — an ancestor
	// that denies search makes the question unanswerable and the capture
	// fails loudly instead (a root whose whole ancestor chain is absent, the
	// shell root before any bash call, is an ordinary miss). `-e` follows
	// symlinks, so the `-L` arm keeps a root an agent replaced with a
	// dangling symlink: the entry exists and tar archives the link itself.
	//
	// The answer is read from inside the probe's frame (sandbox.Frame), so
	// what prints around it — `sh` reads no BASH_ENV, but a library an image's
	// LD_PRELOAD names prints in it as in any process — is not taken for it
	// (#860). One that did not reach the output whole is unanswerable, and
	// fails the capture as an ancestor that denies search does.
	f := sandbox.NewFrame("export")
	out, cut, _, err := client.execOutput(ctx, name, containerName, []string{"sh", "-c", f.Wrap(exportProbe), "probe", root})
	if err != nil {
		return nil, fmt.Errorf("k8s: probe %s in pod %s: %w", root, name, err)
	}
	answer, framed, short := f.Cut(out, cut)
	if !framed || short {
		return nil, fmt.Errorf("k8s: probe %s in pod %s: its answer did not reach the output whole", root, name)
	}
	switch strings.TrimSpace(answer) {
	case "P":
	case "M":
		return nil, sandbox.ErrFileNotExist
	default:
		return nil, fmt.Errorf("k8s: root %s in pod %s is unanswerable (an ancestor denies search?)", root, name)
	}
	clean := gopath.Clean(root)
	exportCtx, cancelExport := context.WithCancel(ctx)
	pr, pw := io.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		errOut := &cappedBuffer{limit: 4096}
		res, err := client.execWork(exportCtx, name, execgroup.State(),
			[]string{"tar", "-cf", "-", "-C", gopath.Dir(clean), gopath.Base(clean)}, nil, pw, errOut)
		if err == nil && res.code != 0 {
			msg, _ := errOut.finish()
			err = fmt.Errorf("k8s: tar exited %d exporting %s from pod %s: %s",
				res.code, root, name, strings.TrimSpace(string(msg)))
		}
		pw.CloseWithError(err)
	}()
	return &cancelReadCloser{ReadCloser: pr, cancel: cancelExport, done: done}, nil
}

type cancelReadCloser struct {
	io.ReadCloser
	cancel context.CancelFunc
	done   <-chan struct{}
}

func (r *cancelReadCloser) Close() error {
	r.cancel()
	// Unblock any outstanding write before waiting for tar cleanup.
	err := r.ReadCloser.Close()
	select {
	case <-r.done:
	case <-time.After(execgroup.Budget + 500*time.Millisecond):
	}
	return err
}

// exportProbe answers Export's three-way question about $1: P present, M
// missing, E unanswerable (Export).
const exportProbe = `if [ -e "$1" ] || [ -L "$1" ]; then echo P; exit 0; fi
p=$(dirname "$1")
while :; do
  if [ -e "$p" ]; then
    if [ -d "$p" ] && [ ! -x "$p" ]; then echo E; else echo M; fi
    exit 0
  fi
  [ "$p" = "/" ] && { echo M; exit 0; }
  p=$(dirname "$p")
done`

// deleteAndWaitGone removes a pod (UID-guarded, no grace) and waits for the
// name to free up, so the caller can immediately recreate it — a pod delete is
// asynchronous and a too-early create answers 409.
func (p *Provider) deleteAndWaitGone(ctx context.Context, name string, uid types.UID) error {
	return p.deletePodVersion(ctx, name, uid, nil)
}

func (p *Provider) requestDelete(ctx context.Context, name string, uid types.UID, version *string) error {
	pods := p.client.cs.CoreV1().Pods(p.client.namespace)
	zero := int64(0)
	err := pods.Delete(ctx, name, metav1.DeleteOptions{
		GracePeriodSeconds: &zero,
		Preconditions:      &metav1.Preconditions{UID: &uid, ResourceVersion: version},
	})
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("k8s: remove pod %s: %w", name, err)
	}
	return nil
}

func (p *Provider) deletePodVersion(ctx context.Context, name string, uid types.UID, version *string) error {
	if err := p.requestDelete(ctx, name, uid, version); err != nil {
		return err
	}
	return p.waitGone(ctx, name, uid)
}

func (p *Provider) waitGone(ctx context.Context, name string, uid types.UID) error {
	pods := p.client.cs.CoreV1().Pods(p.client.namespace)
	ctx, cancel := context.WithTimeout(ctx, reclaimTimeout)
	defer cancel()
	for {
		got, gerr := pods.Get(ctx, name, metav1.GetOptions{})
		if apierrors.IsNotFound(gerr) || (gerr == nil && got.UID != uid) {
			return nil // gone, or the name already belongs to a successor
		}
		if gerr != nil {
			return fmt.Errorf("k8s: remove pod %s: %w", name, gerr)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("k8s: remove pod %s: %w", name, ctx.Err())
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// Recheck ownership and termination before retiring a credential.
// Delete only the observed UID. A later create can still lose to a
// concurrent replacement and must go through the usual adoption checks.
func (p *Provider) removeFinished(ctx context.Context, initial *corev1.Pod, spec sandbox.Spec) error {
	pod, err := p.client.cs.CoreV1().Pods(p.client.namespace).Get(ctx, initial.Name, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("k8s: confirm finished pod %s: %w", initial.Name, err)
	}
	if pod.UID == "" || pod.UID != initial.UID || !sandboxFinished(pod) || hasGateSidecar(pod) != hasGateSidecar(initial) {
		return fmt.Errorf("k8s: pod %s changed during cleanup", initial.Name)
	}
	if err := ours(pod, spec.SessionID); err != nil {
		return err
	}
	if err := checkGuard(pod); err != nil {
		return err
	}
	if hasGateSidecar(pod) {
		return p.discardFailedGate(ctx, pod, spec)
	}
	return p.deleteAndWaitGone(ctx, pod.Name, pod.UID)
}

func (p *Provider) discardFailedGate(ctx context.Context, pod *corev1.Pod, spec sandbox.Spec) error {
	if _, err := retirePodGate(ctx, pod, spec); err != nil {
		return err
	}
	return p.deleteAndWaitGone(ctx, pod.Name, pod.UID)
}

// Retire only this Pod's credential. Keep the Pod visible to a retry
// and the session reaper if the store cannot confirm retirement.
func retirePodGate(ctx context.Context, pod *corev1.Pod, spec sandbox.Spec) (string, error) {
	if pod.UID == "" {
		return "", fmt.Errorf("k8s: cannot identify the failed gate in pod %s", pod.Name)
	}
	token, err := podGateToken(pod)
	if err != nil {
		return "", err
	}
	retirer := spec.GateTokenRetirer
	if spec.Gate != nil {
		retirer = spec.Gate.TokenMinter
	}
	if retirer == nil {
		return "", fmt.Errorf("k8s: cannot retire gate token for pod %s", pod.Name)
	}
	if err := retirer.RevokeIfCurrent(ctx, spec.SessionID, token); err != nil {
		return "", fmt.Errorf("k8s: revoke failed gate for pod %s: %w", pod.Name, err)
	}
	return token, nil
}

// Use the same admission checks as Attach. A pod that never started
// has no writer. If the running sandbox cannot be inspected, keep it.
func (p *Provider) checkLocalActivity(ctx context.Context, existing *corev1.Pod) error {
	sb, err := p.localSandbox(existing)
	if errors.Is(err, sandbox.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := sb.WaitIdle(ctx); err != nil {
		return fmt.Errorf("k8s: check activity in pod %s: %w", existing.Name, err)
	}
	return nil
}

// reclaimUnready deletes a pod that could not be brought to readiness — one
// this call created, or a gated one it adopted (possibly created by an executor
// that has since crashed) — so a retry of the session is not poisoned by
// re-adopting a wedged pod. It guards three ways against deleting the wrong
// thing:
//   - a fresh timeout that preserves the caller's workspace even when the
//     readiness wait ended in cancellation;
//   - a re-Get that skips a name now holding a different pod (UID mismatch) or
//     one that has since become ready (another executor may be using it);
//   - UID and resource version preconditions on DELETE. Even the same pod
//     can become ready after the final check, including during token retirement.
func (p *Provider) reclaimUnready(parent context.Context, initial *corev1.Pod, spec sandbox.Spec, history refusalHistory) error {
	name, uid := initial.Name, initial.UID
	if uid == "" {
		return nil // no identity to guard the delete with; leave it for an operator
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), reclaimTimeout)
	defer cancel()
	pods := p.client.cs.CoreV1().Pods(p.client.namespace)
	pod, err := pods.Get(ctx, name, metav1.GetOptions{})
	if err != nil || pod.UID != uid || pod.ResourceVersion == "" || podReady(pod, spec.Gate != nil) {
		return nil
	}
	if spec.Gate != nil {
		// Follow a refusal across discovery, readiness and cleanup. The
		// sandbox could be between restarts even if the current read
		// no longer reports the original exit.
		history.observe(initial)
		for {
			refused, preserve := history.observe(pod)
			if preserve {
				return nil
			}
			if err := p.checkLocalActivity(ctx, pod); err != nil {
				return err
			}
			// A probe can take two seconds. Never use its observation
			// after a change of version, identity or readiness.
			current, err := pods.Get(ctx, name, metav1.GetOptions{})
			if err != nil || ctx.Err() != nil || current.UID != uid || current.ResourceVersion == "" || podReady(current, true) {
				return nil
			}
			if current.ResourceVersion == pod.ResourceVersion {
				break
			}
			// A non-restarting sandbox was refused. Its sidecar can
			// finish between the reads. Repeat the checks on the new
			// version so the next provision can use a corrected identity.
			if !refused {
				return nil
			}
			pod = current
		}
		if podReady(pod, false) {
			// The Gate may have lost readiness during the wait. A running
			// workspace paired to a retired Gate needs a checkpoint.
			if err := checkWorkspaceGate(ctx, pod, spec); err != nil {
				return err
			}
		}
		return p.discardUnreadyGate(ctx, pod, spec, history)
	}
	// No immediate recreation on this path. Do not wait for finalizers.
	return p.requestDelete(ctx, name, uid, &pod.ResourceVersion)
}

func (p *Provider) discardUnreadyGate(ctx context.Context, pod *corev1.Pod, spec sandbox.Spec, history refusalHistory) error {
	if err := ours(pod, spec.SessionID); err != nil {
		return err
	}
	token, err := retirePodGate(ctx, pod, spec)
	if err != nil {
		return err
	}
	// A refused sandbox and its sidecar can finish in separate status
	// updates during retirement or DELETE. Follow only that same refusal
	// under the original reclaim deadline. Never retry token retirement.
	pods := p.client.cs.CoreV1().Pods(p.client.namespace)
	const maxAttempts = 5
	for attempt := 1; ; attempt++ {
		err := p.requestDelete(ctx, pod.Name, pod.UID, &pod.ResourceVersion)
		if err == nil {
			return p.waitGone(ctx, pod.Name, pod.UID)
		}
		if attempt >= maxAttempts || !apierrors.IsConflict(err) || ctx.Err() != nil {
			return err
		}
		if refused, keep := history.observe(pod); !refused || keep || podReady(pod, false) {
			return err
		}
		next, readErr := pods.Get(ctx, pod.Name, metav1.GetOptions{})
		if readErr != nil {
			return errors.Join(err, readErr)
		}
		if next.UID != pod.UID || next.ResourceVersion == "" || next.ResourceVersion == pod.ResourceVersion ||
			podReady(next, false) || ours(next, spec.SessionID) != nil {
			return err
		}
		if refused, keep := history.observe(next); !refused || keep {
			return err
		}
		if current, tokenErr := podGateToken(next); tokenErr != nil || current != token {
			return err
		}
		if activityErr := p.checkLocalActivity(ctx, next); activityErr != nil {
			return errors.Join(err, activityErr)
		}
		if ctx.Err() != nil {
			return errors.Join(err, ctx.Err())
		}
		pod = next
	}
}

func podGateToken(pod *corev1.Pod) (string, error) {
	var token string
	for _, c := range pod.Spec.InitContainers {
		if c.Name != gateContainerName {
			continue
		}
		for _, e := range c.Env {
			if e.Name != "GATE_TOKEN" {
				continue
			}
			if e.Value == "" || e.ValueFrom != nil || token != "" {
				return "", fmt.Errorf("k8s: ambiguous gate credential on pod %s: %w", pod.Name, sandbox.ErrSpecMismatch)
			}
			token = e.Value
		}
	}
	if token == "" {
		return "", fmt.Errorf("k8s: pod %s has no gate token: %w", pod.Name, sandbox.ErrSpecMismatch)
	}
	return token, nil
}

var errGateUnpersisted = errors.New("k8s: gate token has not been persisted")

// A crashed creator's unpersisted Gate must still time out and be
// reclaimed, even after a change of image. Only a verified retirement
// allows a checkpoint migration. Check its workspace before requesting it.
func checkWorkspaceGate(ctx context.Context, pod *corev1.Pod, spec sandbox.Spec) error {
	err := checkGateToken(ctx, pod, spec.SessionID, spec.Gate.TokenMinter)
	if errors.Is(err, errGateUnpersisted) {
		return nil
	}
	if !errors.Is(err, sandbox.ErrGateShapeMismatch) {
		return err
	}
	workdir, dirErr := spec.EffectiveWorkdir()
	if dirErr != nil {
		return dirErr
	}
	if mismatch := adoptable(pod, spec, workdir); mismatch != nil {
		return mismatch
	}
	return err
}

func checkGateToken(ctx context.Context, pod *corev1.Pod, sid domain.ID, checker sandbox.GateTokenChecker) error {
	token, err := podGateToken(pod)
	if err != nil {
		return err
	}
	if checker == nil {
		return fmt.Errorf("k8s: cannot verify gate for pod %s", pod.Name)
	}
	state, err := checker.GateTokenState(ctx, sid, token)
	if err != nil {
		return fmt.Errorf("k8s: check gate for pod %s: %w", pod.Name, err)
	}
	switch state {
	case domain.GateTokenActive:
		return nil
	case domain.GateTokenUnpersisted:
		return errGateUnpersisted
	case domain.GateTokenRetired:
		return fmt.Errorf("k8s: retired gate on pod %s: %w (%w)", pod.Name, sandbox.ErrGateShapeMismatch, sandbox.ErrSpecMismatch)
	default:
		return fmt.Errorf("k8s: unknown gate status for pod %s", pod.Name)
	}
}

type refusalHistory struct {
	refused, restartable bool
}

// Only a current refusal can fail admission. Also report whether a
// current or previous refusal prevents reclaiming the unready Pod.
func (h *refusalHistory) observe(pod *corev1.Pod) (refused, preserve bool) {
	for i := range pod.Status.ContainerStatuses {
		c := &pod.Status.ContainerStatuses[i]
		if c.Name != containerName {
			continue
		}
		now, last := c.State.Terminated, c.LastTerminationState.Terminated
		refused = now != nil && now.ExitCode == uidguard.Refused
		if refused || (last != nil && last.ExitCode == uidguard.Refused) {
			h.refused = h.refused || refused
			h.restartable = h.restartable || sandboxMayRestart(pod)
		}
		// The kubelet cannot restart a terminal Pod. Require the
		// sandbox's own termination as well as the final phase.
		if now != nil && podFinished(pod) {
			return refused, false
		}
		// An admitted sandbox can have a wedged Gate. Its previous
		// exit must not bypass the activity check.
		if !h.refused && c.Ready && c.State.Running != nil {
			return false, false
		}
		break
	}
	return refused, h.restartable || (h.refused && !refused)
}

func podFinished(pod *corev1.Pod) bool {
	return pod.Status.Phase == corev1.PodFailed || pod.Status.Phase == corev1.PodSucceeded
}

// An old exit or the Gate exiting alone does not establish workspace
// loss. A terminal Pod cannot restart its terminated sandbox.
func sandboxFinished(pod *corev1.Pod) bool {
	return podFinished(pod) && slices.ContainsFunc(pod.Status.ContainerStatuses, func(c corev1.ContainerStatus) bool {
		return c.Name == containerName && c.State.Terminated != nil
	})
}

// The platform sets Never, but admission can override a container's
// restart behavior. Only a rule that restarts the entire Pod lets
// another container restart the sandbox. The Gate itself uses Always.
func sandboxMayRestart(pod *corev1.Pod) bool {
	policy := corev1.ContainerRestartPolicy(pod.Spec.RestartPolicy)
	for _, group := range [][]corev1.Container{pod.Spec.Containers, pod.Spec.InitContainers} {
		for i := range group {
			c := &group[i]
			if c.Name == containerName && c.RestartPolicy != nil {
				policy = *c.RestartPolicy
			}
			for _, rule := range c.RestartPolicyRules {
				if c.Name == containerName {
					if matchesRefusal(rule.ExitCodes) {
						return true
					}
				} else if rule.Action == corev1.ContainerRestartRuleActionRestartAllContainers {
					return true
				}
			}
		}
	}
	return policy != corev1.ContainerRestartPolicyNever
}

func matchesRefusal(codes *corev1.ContainerRestartRuleOnExitCodes) bool {
	if codes != nil {
		switch codes.Operator {
		case corev1.ContainerRestartRuleOnExitCodesOpIn:
			return slices.Contains(codes.Values, uidguard.Refused)
		case corev1.ContainerRestartRuleOnExitCodesOpNotIn:
			return !slices.Contains(codes.Values, uidguard.Refused)
		}
	}
	// Preserve the Pod if a future condition is not understood.
	return true
}

// podReady reports whether the sandbox is ready. Provisioning a gated pod
// also requires a ready gate sidecar. The sidecar's readiness
// probe is the gate's own healthcheck, so a gated pod is never handed to a
// tool run while its egress gate is down (the Docker provider's adopt-only-
// healthy rule). A native sidecar reports in InitContainerStatuses.
func podReady(pod *corev1.Pod, gated bool) bool {
	sandboxReady := false
	for _, cs := range pod.Status.ContainerStatuses {
		if cs.Name == containerName && cs.Ready {
			sandboxReady = true
		}
	}
	if !sandboxReady {
		return false
	}
	if !gated {
		return true
	}
	for _, cs := range pod.Status.InitContainerStatuses {
		if cs.Name == gateContainerName && cs.Ready {
			return true
		}
	}
	return false
}

// ours refuses a pod that merely wears this session's derived name — one left by
// an earlier deployment, or a collision. Adopting it would hand the agent's
// commands to a filesystem and an egress policy that are not this session's. As
// with the docker backend the label is not a trust boundary (anyone with API
// access can forge it), only a guard against the realistic single-tenant
// accident. The label answers only who created the pod; whether its
// fixed-at-create config matches this call's spec is adoptable's check (#296).
func ours(pod *corev1.Pod, sessionID domain.ID) error {
	if pod.Labels[sessionLabel] != string(sessionID) {
		return fmt.Errorf("k8s: pod %s is not this platform's sandbox for session %s", pod.Name, sessionID)
	}
	return nil
}

func (p *Provider) podSpec(name, workdir string, spec sandbox.Spec, gateToken string) *corev1.Pod {
	// The sandbox runs untrusted tool commands and never calls the Kubernetes
	// API, so it must not receive the namespace default ServiceAccount's token:
	// were that account granted any RBAC, the agent's commands would inherit it.
	// The provider drives the cluster with its own credentials, not the pod's.
	noAutomount := false
	env := spec.Env
	if spec.Gate != nil {
		// The sandbox reaches the network only through the gate: the proxy env
		// steers well-behaved clients to the sidecar's loopback proxy, and the
		// capability drops securityContext adds for a gated pod are what make
		// the gate's owner-match firewall hold — without CAP_SETUID/SETGID (and
		// no privilege escalation) a tool cannot become the gate's UID, and
		// without CAP_NET_RAW it cannot AF_PACKET past the netfilter OUTPUT
		// hook. Mirrors the Docker provider's gated hardening.
		env = withProxyEnv(env)
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:   name,
			Labels: map[string]string{sessionLabel: string(spec.SessionID)},
		},
		Spec: corev1.PodSpec{
			RestartPolicy:                corev1.RestartPolicyNever,
			AutomountServiceAccountToken: &noAutomount,
			RuntimeClassName:             runtimeClassName(p.runtimeClass),
			SecurityContext:              podSecurityContext(),
			// All three nil unless configured, so an unplaced deployment produces
			// the pod it produced before these existed. Pull secrets sit on the
			// pod, not a container, so one knob covers every container the pod's
			// shape includes — sandbox, net-setup, or gate sidecar.
			NodeSelector:     p.nodeSelector,
			Tolerations:      p.tolerations,
			ImagePullSecrets: p.imagePullSecrets,
			Containers: []corev1.Container{{
				Name:            containerName,
				Image:           spec.CreationImage(),
				ImagePullPolicy: corev1.PullIfNotPresent,
				// Hold the pod open and guarantee the workdir exists. Nothing else
				// runs here: every tool call is its own exec. Unlike the docker
				// backend, which sets HostConfig.Init to reap orphaned tool
				// subprocesses, a pod has no runtime-level init to inject and the
				// arbitrary sandbox image cannot be assumed to bundle one; PID 1 is
				// this bash. Orphans it does not reap linger as zombies until the
				// pod is destroyed — cheap, but a divergence noted for a later fix.
				Command: []string{"/bin/bash", "-c",
					"mkdir -p " + shellQuote(workdir) + " && while :; do sleep 3600; done"},
				WorkingDir:      workdir,
				Env:             envVars(env),
				SecurityContext: securityContext(spec.Hardening, spec.Gate != nil),
				Resources:       resourceRequirements(spec.Hardening),
			}},
		},
	}
	if spec.Hardening.ReadOnlyRootfs {
		// A read-only root still has to leave the sandbox somewhere to write.
		// The set is sandbox.WritablePaths, shared with the Docker backend so
		// neither can forget one — the persistent shell's state root especially,
		// without which the first bash call faults instead of answering. The
		// kubelet creates an emptyDir world-writable, so the mounts work whatever
		// uid the container runs as.
		for _, path := range sandbox.WritablePaths(workdir) {
			name := volumeName(path)
			pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{
				Name: name, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}},
			})
			pod.Spec.Containers[0].VolumeMounts = append(pod.Spec.Containers[0].VolumeMounts,
				corev1.VolumeMount{Name: name, MountPath: path})
		}
	}
	switch {
	case spec.Gate != nil:
		// The gate sidecar replaces the route flush: the pod keeps its routes
		// (the gate needs them) and the owner-match firewall the gate installs
		// is the isolation. The flush would strand the gate.
		pod.Spec.InitContainers = []corev1.Container{gateSidecar(spec.Gate, gateToken)}
		pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{Name: guardVolumeName,
			VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}})
		sb := &pod.Spec.Containers[0]
		sb.VolumeMounts = append(sb.VolumeMounts, corev1.VolumeMount{Name: guardVolumeName, MountPath: uidguard.Dir, ReadOnly: true})
		sb.Command = uidguard.Command(sb.Command)
		sb.StartupProbe = &corev1.Probe{
			ProbeHandler:  corev1.ProbeHandler{Exec: &corev1.ExecAction{Command: uidguard.Command(nil)}},
			PeriodSeconds: 1, TimeoutSeconds: 3, FailureThreshold: 30,
		}
	case spec.Networking.Type == domain.NetLimited:
		pod.Spec.InitContainers = []corev1.Container{p.netSetup()}
	}
	return pod
}

// volumeName derives a pod-unique, DNS-1123 volume name from a writable mount
// path ("/var/lib/map-shell" → "map-w-var-lib-map-shell-<hash>"). All but one
// of the paths are the platform's own (sandbox.WritablePaths); the other is the
// configured workdir, which is an operator's string and so cannot be assumed
// short, lowercase, or free of the characters folded to '-' here. The readable
// stem alone would therefore not do: it can exceed the 63-character label limit,
// and two distinct paths can fold onto it ("/w_1" and "/w-1"). The suffix is
// taken from the exact path, so the name is unique whenever the path is and the
// pod is never rejected for a name this function chose.
func volumeName(path string) string {
	sum := sha256.Sum256([]byte(path))
	suffix := "-" + hex.EncodeToString(sum[:4])
	var b strings.Builder
	b.WriteString("map-w")
	for _, r := range strings.ToLower(path) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			continue
		}
		b.WriteByte('-')
	}
	stem := b.String()
	if max := dns1123MaxLen - len(suffix); len(stem) > max {
		stem = stem[:max]
	}
	return strings.TrimRight(stem, "-") + suffix
}

// dns1123MaxLen is the label length Kubernetes enforces on a volume name.
const dns1123MaxLen = 63

// warnUnenforceablePidsLimit says once, per provider, that a configured pids
// limit does nothing here. The Pod API carries no per-pod process limit (it is
// the kubelet's `podPidsLimit`), and an operator who set SANDBOX_PIDS_LIMIT
// otherwise gets silence — documented in docs/DIVERGENCES.md, but a log line is
// what reaches them at the moment it matters.
func (p *Provider) warnUnenforceablePidsLimit(ctx context.Context, h sandbox.Hardening) {
	if h.PidsLimit <= 0 {
		return
	}
	p.pidsWarnOnce.Do(func() {
		slog.WarnContext(ctx, "k8s: sandbox pids limit is not expressible on Kubernetes and is ignored; "+
			"set the kubelet's podPidsLimit on the nodes instead", "configured", h.PidsLimit)
	})
}

// runtimeClassName is the pod's RuntimeClass, or nil for the cluster default —
// the field is a *string, and an empty one is not the same as unset.
func runtimeClassName(name string) *string {
	if name == "" {
		return nil
	}
	return &name
}

// podSecurityContext is what the whole pod gets whatever the session asked
// for. Without it a sandbox runs under the runtime's *unconfined* default with
// every syscall the kernel offers, while the Docker backend's containers get
// the runtime's curated filter for free — so this brings the two backends to
// the same posture. RuntimeDefault is the container runtime's own profile, not
// one the platform authors.
//
// It does open a compatibility question rather than avoiding one, and the
// platform answers it the same way for everybody: the profile varies by
// runtime and runtime version, so a sandbox image or tool that needs a syscall
// its node's profile blocks now fails, and there is no in-platform exception
// to grant it. That is the cost accepted for the guarantee.
//
// Deliberately unconditional, and deliberately pod-level. Unconditional
// because a knob nobody turns on cannot carry a responsibility the platform is
// claiming; pod-level because it then covers the gate sidecar and the netsetup
// init container without either growing a securityContext of its own, and
// leaves the container-level helper below returning nil for an unhardened pod
// exactly as it always has.
//
// Two consequences worth naming rather than discovering. A cluster whose
// kubelet already runs with --seccomp-default was applying this profile
// anyway, so there this is a no-op; and an operator can no longer choose
// Unconfined for a sandbox, which is a capability removed, not just added.
func podSecurityContext() *corev1.PodSecurityContext {
	return &corev1.PodSecurityContext{
		SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
	}
}

// securityContext is the sandbox container's hardening: the configured
// capability drops (unioned with the gate's mandatory three when the pod is
// gated — sandbox.Hardening.EffectiveCapDrop owns that union so the two backends
// cannot drift), a read-only root, and a uid. allowPrivilegeEscalation travels
// with any drop set, since dropping a capability while leaving setuid-binary
// escalation available would hand it back. It returns nil when nothing is asked
// for, so an unhardened pod spec is what it always was.
func securityContext(h sandbox.Hardening, gated bool) *corev1.SecurityContext {
	drop := h.EffectiveCapDrop(gated)
	if len(drop) == 0 && !h.ReadOnlyRootfs && h.RunAsUser == nil {
		return nil
	}
	sc := &corev1.SecurityContext{}
	if len(drop) > 0 {
		caps := make([]corev1.Capability, len(drop))
		for i, c := range drop {
			caps[i] = corev1.Capability(c)
		}
		noEscalation := false
		sc.Capabilities = &corev1.Capabilities{Drop: caps}
		sc.AllowPrivilegeEscalation = &noEscalation
	}
	if h.ReadOnlyRootfs {
		readOnly := true
		sc.ReadOnlyRootFilesystem = &readOnly
	}
	if h.RunAsUser != nil {
		uid := *h.RunAsUser
		sc.RunAsUser = &uid
	}
	return sc
}

// cpuRequestFloorMillis bounds the CPU a sandbox pod *reserves*. Kubernetes
// copies a limit into the request when none is given, so a two-CPU sandbox would
// reserve two CPUs and could be unschedulable on a small node — turning
// containment into a capacity decision nobody made. The limit is the
// containment; the request stays out of the scheduler's way.
const cpuRequestFloorMillis = 100

// resourceRequirements turns the hardening's CPU, memory and ephemeral-storage
// caps into the sandbox container's resources. Memory and ephemeral storage keep
// request = limit, which is the right posture for resources that cannot be
// throttled — and both are opt-in, so the reservation is one an operator asked
// for. sandbox.Hardening.PidsLimit has
// no counterpart here: the Pod API carries no per-pod pids limit (it is the
// kubelet's `podPidsLimit`), a divergence recorded in docs/DIVERGENCES.md.
func resourceRequirements(h sandbox.Hardening) corev1.ResourceRequirements {
	var r corev1.ResourceRequirements
	if h.CPUMillis > 0 {
		r.Limits = corev1.ResourceList{
			corev1.ResourceCPU: *resource.NewMilliQuantity(h.CPUMillis, resource.DecimalSI),
		}
		r.Requests = corev1.ResourceList{
			corev1.ResourceCPU: *resource.NewMilliQuantity(min(h.CPUMillis, cpuRequestFloorMillis), resource.DecimalSI),
		}
	}
	if h.MemoryBytes > 0 {
		if r.Limits == nil {
			r.Limits, r.Requests = corev1.ResourceList{}, corev1.ResourceList{}
		}
		mem := *resource.NewQuantity(h.MemoryBytes, resource.BinarySI)
		r.Limits[corev1.ResourceMemory] = mem
		r.Requests[corev1.ResourceMemory] = mem
	}
	if h.EphemeralStorageBytes > 0 {
		// The same nil guard, and not a formality: with the CPU cap turned off
		// (SANDBOX_CPU_MILLIS=0, documented as how to do that) and no memory
		// cap, neither list above exists and assigning into one would panic
		// every provision.
		if r.Limits == nil {
			r.Limits, r.Requests = corev1.ResourceList{}, corev1.ResourceList{}
		}
		// Request equals limit, the shape memory already takes and the opposite
		// of CPU's small request. The kubelet decides evictions by comparing a
		// pod's usage against its *request*, so a limit the scheduler never
		// reserved would leave enforcement landing on whichever pod happened to
		// exceed its own request — the arbitrary victim this cap exists to make
		// targeted. It also means a generous cap is a real reservation, so the
		// node pool has to be sized for it.
		disk := *resource.NewQuantity(h.EphemeralStorageBytes, resource.BinarySI)
		r.Limits[corev1.ResourceEphemeralStorage] = disk
		r.Requests[corev1.ResourceEphemeralStorage] = disk
	}
	return r
}

// gateCPURequestFloorMillis keeps the gate sidecar's CPU scheduling request
// small while its CPU limit enforces the quota, matching resourceRequirements.
const gateCPURequestFloorMillis = 50

// gateResourceRequirements builds explicit container-scoped Requests and Limits
// for the egress gate sidecar independently of the sandbox container's
// Hardening settings (plan 70 slice 2). Memory requests match limits so
// container OOM containment is deterministic. Ephemeral storage is added only
// when explicitly requested on GateResources: Kubernetes includes restartable
// init-container ephemeral-storage limits in PodLimits, so a default gate disk
// cap would unexpectedly evict pods whose sandbox left EphemeralStorageBytes=0.
func gateResourceRequirements(res sandbox.GateResources) corev1.ResourceRequirements {
	r := res.Effective()
	cpuLimit := *resource.NewMilliQuantity(r.CPUMillis, resource.DecimalSI)
	cpuReq := *resource.NewMilliQuantity(min(r.CPUMillis, gateCPURequestFloorMillis), resource.DecimalSI)
	mem := *resource.NewQuantity(r.MemoryBytes, resource.BinarySI)
	reqs := corev1.ResourceRequirements{
		Limits: corev1.ResourceList{
			corev1.ResourceCPU:    cpuLimit,
			corev1.ResourceMemory: mem,
		},
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    cpuReq,
			corev1.ResourceMemory: mem,
		},
	}
	if r.EphemeralStorageBytes > 0 {
		disk := *resource.NewQuantity(r.EphemeralStorageBytes, resource.BinarySI)
		reqs.Limits[corev1.ResourceEphemeralStorage] = disk
		reqs.Requests[corev1.ResourceEphemeralStorage] = disk
	}
	return reqs
}

// gateSidecar is the egress-gate native sidecar (an init container with
// restartPolicy Always): CAP_NET_ADMIN to install its owner-match firewall
// before it drops privileges, the gate binary's env contract (cmd/gate), and
// probes that both run the binary's own `-healthcheck` (a TCP dial of the
// loopback proxy port — an exec probe, because the kubelet cannot reach a
// loopback listener with a tcpSocket probe). The startup probe is the
// admission gate: the kubelet does not start the sandbox container until it
// passes, and it passes only after the firewall is applied, verified, and
// privileges dropped — Docker's HEALTHCHECK-gated admission, exactly. The
// token rides pod-spec env like every other gate input; the pod spec is as
// readable as the Docker container config carrying the same token.
func gateSidecar(g *sandbox.GateSpec, token string) corev1.Container {
	restartAlways := corev1.ContainerRestartPolicyAlways
	env := []corev1.EnvVar{
		{Name: "CONTROLPLANE_URL", Value: g.ControlplaneURL},
		{Name: "GATE_TOKEN", Value: token},
		// Stated for the same reason the Docker gate states it: the platform
		// depends on knowing the uid the gate's owner-match rule ACCEPTs, since
		// Hardening.Validate refuses a sandbox running as it.
		{Name: "GATE_UID", Value: strconv.Itoa(gaterun.DefaultGateUID)},
		{Name: uidguard.StageEnv, Value: "1"},
	}
	// Only when a collector is configured; an empty endpoint runs the gate
	// without an exporter, matching the Docker wiring and telemetry.Run.
	if g.OTelEndpoint != "" {
		env = append(env, corev1.EnvVar{Name: "OTEL_EXPORTER_OTLP_ENDPOINT", Value: g.OTelEndpoint})
		if g.OTelInsecure {
			env = append(env, corev1.EnvVar{Name: "OTEL_EXPORTER_OTLP_INSECURE", Value: "true"})
		}
	}
	healthcheck := corev1.ProbeHandler{
		Exec: &corev1.ExecAction{Command: []string{"/gate", "-healthcheck"}},
	}
	return corev1.Container{
		Name:            gateContainerName,
		Image:           g.Image,
		ImagePullPolicy: corev1.PullIfNotPresent,
		RestartPolicy:   &restartAlways,
		VolumeMounts:    []corev1.VolumeMount{{Name: guardVolumeName, MountPath: uidguard.Dir}},
		Env:             env,
		Resources:       gateResourceRequirements(g.Resources),
		SecurityContext: &corev1.SecurityContext{
			Capabilities: &corev1.Capabilities{Add: []corev1.Capability{"NET_ADMIN"}},
		},
		StartupProbe: &corev1.Probe{
			ProbeHandler:     healthcheck,
			PeriodSeconds:    1,
			FailureThreshold: 60,
		},
		ReadinessProbe: &corev1.Probe{
			ProbeHandler:  healthcheck,
			PeriodSeconds: 5,
		},
	}
}

// withProxyEnv returns a copy of env with the sandbox's egress-proxy variables
// pointed at the gate sidecar's loopback proxy (the pod's containers share
// localhost), and NO_PROXY forced empty so nothing the base image baked in
// bypasses the gate. The Docker provider's identical helper explains the
// reasoning; the reserved-name filter has already kept vault credentials off
// these keys.
func withProxyEnv(env map[string]string) map[string]string {
	out := make(map[string]string, len(env)+6)
	for k, v := range env {
		out[k] = v
	}
	proxyURL := "http://" + gaterun.DefaultProxyAddr
	for _, k := range []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy"} {
		out[k] = proxyURL
	}
	for _, k := range []string{"NO_PROXY", "no_proxy"} {
		out[k] = ""
	}
	return out
}

// envVars renders Spec.Env as the pod container's Env list, key-sorted so a given
// spec always produces the same pod. Returns nil for an empty map, leaving the
// image's own environment untouched; a non-empty map adds these variables on top.
//
// Unlike the docker backend, which injects KEY=value verbatim, Kubernetes
// expands `$(VAR)` references inside an EnvVar.Value (and un-escapes `$$` to
// `$`). Env values here are opaque — a placeholder or a proxy URL, never a
// template — so every `$` is doubled, which makes Kubernetes emit the value
// literally and keeps the two backends byte-identical.
func envVars(env map[string]string) []corev1.EnvVar {
	if len(env) == 0 {
		return nil
	}
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]corev1.EnvVar, 0, len(env))
	for _, k := range keys {
		out = append(out, corev1.EnvVar{Name: k, Value: strings.ReplaceAll(env[k], "$", "$$")})
	}
	return out
}

// netSetup fails closed like the docker backend's `NetworkMode: none`: `limited`
// means "only AllowedHosts", which needs the egress proxy the plan reserves;
// until it exists, a limited sandbox gets no egress at all. An init container
// flushes the pod netns's routing table (the containers share it), so the
// sandbox is left with no route out — enforced before the sandbox container
// starts, and independent of a NetworkPolicy-capable CNI.
//
// The flush is not assumed to have worked: an `ip` that silently no-ops, a CNI
// that keeps routes out of the main table, or a NET_ADMIN cap that is granted
// but ineffective would otherwise leave the default route intact while the init
// container still exited 0 (the old trailing `; true`), starting a "limited"
// sandbox with full egress. So the container re-reads the routing table it just
// flushed and exits non-zero if any IPv4 route survives — with RestartPolicy
// Never that fails the pod, and Provision surfaces the failure rather than
// handing the agent a route out. This is not equivalent to `NetworkMode: none`
// for every cluster: it does not remove the interface, so raw (AF_PACKET)
// sockets can still reach the segment, and it only inspects the main IPv4 table,
// so a policy-routing CNI or dual-stack IPv6 egress needs the reserved egress
// proxy for a complete cutoff. It closes the common, and previously silent,
// fail-open path.
func (p *Provider) netSetup() corev1.Container {
	const cutEgress = `
ip route flush table main 2>/dev/null
ip -6 route flush 2>/dev/null
routes=$(grep -c -v '^Iface' /proc/net/route)
if [ "$routes" != "0" ]; then
  echo "netsetup: $routes IPv4 route(s) survived the flush; refusing egress" >&2
  exit 1
fi
`
	return corev1.Container{
		Name:            netSetupContainerName,
		Image:           p.netSetupImage,
		ImagePullPolicy: corev1.PullIfNotPresent,
		Command:         []string{"sh", "-c", cutEgress},
		SecurityContext: &corev1.SecurityContext{
			Capabilities: &corev1.Capabilities{Add: []corev1.Capability{"NET_ADMIN"}},
		},
	}
}

// waitReady blocks until the pod's container is running and ready, or the pod
// fails, or the deadline passes. A newly-created pod schedules and pulls
// asynchronously, so unlike the docker backend the sandbox is not usable the
// moment Provision's create call returns.
func (p *Provider) waitReady(ctx context.Context, name string, gated bool, uid types.UID, history *refusalHistory, optionalImage string) (*corev1.Pod, error) {
	if uid == "" {
		return nil, errors.New("k8s: missing workspace pod UID")
	}
	ctx, cancel := context.WithTimeout(ctx, readyTimeout)
	defer cancel()
	pods := p.client.cs.CoreV1().Pods(p.client.namespace)
	for {
		pod, err := pods.Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return nil, fmt.Errorf("k8s: wait ready %s: %w", name, err)
		}
		if pod.UID != uid {
			return nil, fmt.Errorf("k8s: pod %s was replaced during admission: %w", name, sandbox.ErrNotFound)
		}
		if gated {
			if refused, _ := history.observe(pod); refused {
				return nil, fmt.Errorf("k8s: sandbox in pod %s exited before admission with status %d (possible reserved gate UID %d refusal)", name, uidguard.Refused, uidguard.GateUID)
			}
		}
		if podFinished(pod) {
			return nil, fmt.Errorf("k8s: pod %s is %s before it became ready", name, pod.Status.Phase)
		}
		if podReady(pod, gated) {
			if hasGateSidecar(pod) != gated {
				return nil, fmt.Errorf("k8s: ready pod %s has a different gate configuration: %w", name, sandbox.ErrSpecMismatch)
			}
			return pod, checkGuard(pod)
		}
		if failedPackagePull(pod, optionalImage) {
			return pod, errPackagePull
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("k8s: pod %s not ready: %w", name, ctx.Err())
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// Attach checks the current credential without waiting, creating or
// reclaiming a Pod. Archive and checkpoint readers use AttachLocal because
// the Gate may have been retired before their last file read.
func (p *Provider) Attach(ctx context.Context, sessionID domain.ID) (sandbox.Sandbox, error) {
	return p.attachExisting(ctx, sessionID, false)
}

func (p *Provider) AttachLocal(ctx context.Context, sessionID domain.ID) (sandbox.Sandbox, error) {
	return p.attachExisting(ctx, sessionID, true)
}

func (p *Provider) attachExisting(ctx context.Context, sessionID domain.ID, local bool) (sandbox.Sandbox, error) {
	if sessionID.IsZero() {
		return nil, errors.New("k8s: attach needs a session id")
	}
	name := podName(sessionID)
	existing, err := p.client.cs.CoreV1().Pods(p.client.namespace).Get(ctx, name, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
		return nil, sandbox.ErrNotFound
	case err != nil:
		return nil, fmt.Errorf("k8s: attach %s: %w", name, err)
	}
	if aerr := ours(existing, sessionID); aerr != nil {
		return nil, aerr
	}
	sb, err := p.localSandbox(existing)
	if err != nil {
		return nil, err
	}
	if !local && hasGateSidecar(existing) {
		checker, _ := p.revoker.(sandbox.GateTokenChecker)
		if err := checkGateToken(ctx, existing, sessionID, checker); err != nil {
			return nil, err
		}
	}
	return sb, nil
}

func (p *Provider) localSandbox(existing *corev1.Pod) (sandbox.Sandbox, error) {
	if existing.UID == "" {
		return nil, errors.New("k8s: missing workspace pod UID")
	}
	name := existing.Name
	gated := hasGateSidecar(existing)
	if err := checkGuard(existing); err != nil {
		return nil, err
	}
	// An archive revokes the gate before the final file harvest. The admitted
	// sandbox can still serve guarded local commands after its proxy stops.
	if !podReady(existing, false) {
		if gated {
			for _, cs := range existing.Status.ContainerStatuses {
				if cs.Name == containerName && cs.State.Running != nil {
					return nil, fmt.Errorf("k8s: running sandbox in pod %s is waiting for its startup probe", name)
				}
			}
		}
		return nil, sandbox.ErrNotFound
	}
	c := sandboxContainer(existing)
	if c == nil || c.WorkingDir == "" {
		return nil, fmt.Errorf("k8s: pod %s carries no %s container: %w",
			name, containerName, sandbox.ErrSpecMismatch)
	}
	return p.attachPod(existing, c.WorkingDir), nil
}

func (p *Provider) attachPod(observed *corev1.Pod, workdir string) *pod {
	pd := p.attach(observed.Name, workdir, hasGateSidecar(observed), observed.UID)
	if c := sandboxContainer(observed); c != nil {
		pd.image = c.Image
		pd.intent = observed.Labels[sandbox.PackageImageLabel]
	}
	return pd
}

func (p *Provider) attach(name, workdir string, gated bool, uid types.UID) *pod {
	return &pod{uid: uid,
		client: p.client.forSandbox(gated, uid), name: name, workdir: workdir,
		killGrace: defaultKillGrace, overrunSlop: defaultOverrunSlop, probeLead: defaultProbeLead,
	}
}

// The client also checks this UID on every exec connection.
type pod struct {
	image       string
	intent      string
	uid         types.UID
	client      *client
	name        string
	workdir     string
	killGrace   time.Duration
	overrunSlop time.Duration
	probeLead   time.Duration
}

func (pd *pod) PackageImageIntent() string { return pd.intent }
func (pd *pod) Image() string              { return pd.image }
func (pd *pod) ID() string                 { return pd.name }
func (pd *pod) InstanceID() string         { return podInstanceID(pd.uid) }

func podInstanceID(uid types.UID) string {
	if uid == "" {
		return ""
	}
	return "k8s:" + string(uid)
}

// Destroy removes only this Pod. A same-named successor may already be
// using the name when a caller retries a successful delete. A zero grace
// period removes the API object without waiting for kubelet confirmation.
func (pd *pod) Destroy(ctx context.Context) error {
	zero := int64(0)
	pods := pd.client.cs.CoreV1().Pods(pd.client.namespace)
	err := pods.Delete(ctx, pd.name, metav1.DeleteOptions{GracePeriodSeconds: &zero, Preconditions: &metav1.Preconditions{UID: &pd.uid}})
	if err == nil || apierrors.IsNotFound(err) {
		return nil
	}
	if apierrors.IsConflict(err) {
		current, checkErr := pods.Get(ctx, pd.name, metav1.GetOptions{})
		if apierrors.IsNotFound(checkErr) || (checkErr == nil && pd.uid != "" && current.UID != "" && current.UID != pd.uid) {
			return nil
		}
		err = errors.Join(err, checkErr)
	}
	return fmt.Errorf("k8s: delete pod %s: %w", pd.name, err)
}

// gone maps a vanished pod to the contract's sentinel.
func (pd *pod) gone() error { return fmt.Errorf("%s: %w", pd.name, sandbox.ErrNotFound) }

// execErr turns "the pod is gone" into ErrNotFound; every other failure keeps
// its own message. remotecommand wraps a missing-pod 404 in a
// connection-upgrade error that IsNotFound cannot see, so when the error is not
// already a structured NotFound this confirms the pod's absence with a cheap
// existence check before deciding. That check is bounded on its own timeout so a
// diagnostic Get cannot hang Exec/ReadFile/WriteFile when the caller's context
// carries no deadline: past the bound, the original error is what surfaces.
func (pd *pod) execErr(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, sandbox.ErrStalled) || errors.Is(err, sandbox.ErrNotFound) {
		return err
	}
	if apierrors.IsNotFound(err) {
		return pd.gone()
	}
	gctx, cancel := context.WithTimeout(ctx, execErrProbeTimeout)
	defer cancel()
	if _, gerr := pd.client.cs.CoreV1().Pods(pd.client.namespace).Get(gctx, pd.name, metav1.GetOptions{}); apierrors.IsNotFound(gerr) {
		return pd.gone()
	}
	return err
}

// Exec runs the command through the in-pod wrapper and enforces its deadline
// twice, only the second of which is a guarantee — mirroring the docker backend.
// The watchdog inside the pod does the killing, but it is a process the command
// can find and kill; Exec therefore watches the command's pid from outside and
// treats any command that outlived its deadline as timed out no matter what exit
// code it chose.
//
// Where it does not mirror docker is what says a timeout happened when the
// liveness probes answer too late to: docker asks its daemon out of band, this
// backend has the watchdog mark its own firing (#95, #110) and the wrapper record
// how long the command ran (#832, #838). classifyTimeout is where both are
// weighed and argued.
//
// One axis is weaker than the docker backend. The state Exec reads — the pid it
// watches, the watchdog's mark and the wrapper's exit line — lives inside the
// sandbox, since Kubernetes exposes no out-of-band handle on a running exec the
// way Docker's exec-inspect does. So a command that kills its watchdog and
// overwrites the pid file to look dead can still hide an overrun — by still
// running when Exec gives up on it, or by killing the wrapper so that nothing
// records how long it ran — and one that writes its own exit line, or plants the
// mark and contrives a SIGKILL, can claim a timeout it never hit. Both are
// deliberately malicious commands, the same case the derived-name adoption check
// (`ours`) does not defend, and the second only mislabels the tenant's own tool
// call. The honest runaway the deadline exists for forges nothing: its real pid
// stays in the file, the wrapper records its run, and killing its watchdog alone
// buys only overrunSlop of unnoticed overrun.
//
// The command runs in a background goroutine because it may block: a straggler
// the command backgrounds inherits the exec's stdout and holds the stream open
// long after the command itself exited, so nothing may wait on the stream to
// learn the command finished. The wrapper records the exit code to a file
// instead — the Kubernetes analogue of docker's exec-inspect — which the stream
// close cannot delay.
func (pd *pod) Exec(ctx context.Context, req sandbox.ExecRequest) (result sandbox.ExecResult, err error) {
	if err := sandbox.CheckCommand(req.Command); err != nil {
		return sandbox.ExecResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return sandbox.ExecResult{}, err
	}
	deadline := watchdogDeadline(req.Timeout)
	seconds := int(deadline / time.Second)

	runCtx := ctx
	if seconds > 0 {
		var cancel context.CancelFunc
		runCtx, cancel = context.WithTimeout(ctx, deadline+pd.killGrace)
		defer cancel()
	}

	state := execgroup.State()
	defer pd.client.cancelOnError(ctx, pd.name, state, &err)
	// Image startup can block before setsid creates the command group.
	// Cancellation must still target the command, never this wrapper.
	argv := execgroup.Label(execgroup.Wrapper+state, []string{"/bin/bash", "-c", execWrapper, "map-exec", req.Command, strconv.Itoa(seconds), state})

	var stdout, stderr cappedBuffer
	stdout.limit, stderr.limit = sandbox.MaxOutputBytes, sandbox.MaxOutputBytes

	// Start the clock before the request that starts the command, so the round
	// trip is charged to the sandbox and never shortens the command's measured
	// life. The command runs in the background; done carries its stream's fate.
	start := time.Now()
	done := make(chan error, 1)
	go func() {
		_, err := pd.client.execStream(runCtx, pd.name, containerName, argv, nil, &stdout, &stderr, seconds == 0)
		done <- err
	}()

	probeCtx, stopProbing := context.WithCancel(runCtx)
	defer stopProbing()
	var probed <-chan verdict
	if seconds == 0 {
		none := make(chan verdict, 1)
		none <- verdict{}
		probed = none
	} else {
		// probeCtx times the sleeps and dies when the stream closes; runCtx
		// carries the overrun confirmation, which the stream close must not
		// cancel, and which runCtx's own Timeout+killGrace still bounds.
		probed = pd.probeDeadline(probeCtx, runCtx, state, deadline, start)
	}

	var streamErr error
	var abandoned bool
	select {
	case streamErr = <-done:
	case <-runCtx.Done():
		if ctx.Err() != nil {
			return sandbox.ExecResult{}, ctx.Err()
		}
		// Our own deadline, not the caller's. Stop waiting and take what came.
		abandoned = true
		streamErr = <-done
	}
	stopProbing()
	v := <-probed

	if abandoned && v.overran {
		// The command outlived the watchdog that should have killed it — it can
		// kill that watchdog — so the timeout is called here. Its exit code is
		// not ours to collect: it has not exited. Whatever is still running dies
		// with the pod. This path skips readExit, so this exec's state files are
		// not cleaned — but only an overrunning command reaches it, and its pod is
		// being abandoned, so the residue dies with the pod rather than accruing.
		result = streams(&stdout, &stderr, sigkillExit)
		result.TimedOut = true
		return result, nil
	}
	// The stream closed on its own. A non-nil error that is not our own deadline
	// is a real failure (a vanished pod), not a finished command.
	if streamErr != nil && !abandoned {
		return sandbox.ExecResult{}, pd.execErr(ctx, streamErr)
	}

	code, watchdogFired, rec, err := pd.readExit(ctx, state)
	if err != nil {
		return sandbox.ExecResult{}, pd.execErr(ctx, err)
	}

	result = streams(&stdout, &stderr, code)
	result.TimedOut = pd.classifyTimeout(req.Timeout, code, watchdogFired, rec, v)
	return result, nil
}

// watchdogDeadline is the deadline the watchdog enforces for a requested
// timeout, 0 for none. The watchdog can only sleep whole seconds, so it is the
// request rounded up to one — and it, not the caller's unrounded request, is the
// one a kill has to have arrived after.
func watchdogDeadline(timeout time.Duration) time.Duration {
	if timeout <= 0 {
		return 0
	}
	return time.Duration(math.Ceil(timeout.Seconds())) * time.Second
}

// classifyTimeout decides TimedOut from what Exec knows about a finished
// command — the timeout it was given, its exit code, the watchdog's mark, how
// long the wrapper recorded it ran, and the probes' verdict — and reads no clock
// of its own, so what it decides is testable without one.
//
// Three ways a finished command can have hit its deadline, and an exit code of
// 137 is what two of them are read against. It is evidence, not proof: bash
// reports it for a job SIGKILLed out from under it, and a command is free to
// choose it. What it rules out is a command that reports some other code and
// calls itself killed. The watchdog reports having fired, which is why the mark
// exists: the pre-deadline probe is a second in-pod exec, so its answer
// describes the pod an apiserver round trip after it was asked, and on a loaded
// cluster that lands past the kill it was sent to see (#95, #110). Or the
// command was still alive at the deadline less probeLead, which covers a
// SIGKILL the watchdog did not deliver — the tenant killed the watchdog, or the
// node did the killing — and so left no mark. Or it outlived the deadline and
// the slop and exited anyway, which on the honest path the watchdog would have
// prevented; that one needs no exit code, since none it chose can be believed.
//
// Those last two instants have two witnesses each, and this is the one place
// the reason is argued. The probe at each is an in-pod exec too, and on a
// loaded cluster its answer lands past the end of the command it was sent to
// see alive: an overrun that then finished read as finishing on time (#832), a
// SIGKILL past the deadline as the command's own (#838). The wrapper's record
// of how long the command ran answers both questions with no round trip in it.
// It ends with a reading just after the wrapper reaps the command, and reaping
// is the moment `kill -0` stops finding a command too. It starts from a
// different reading for each question, because the two must not fail the same
// way:
//
//   - the overrun's run counts from just after the command's launch. It must
//     not under-measure without bound, and the wrapper can be held up for any
//     time after that launch: a FIFO planted at the pid file holds it at its
//     first write. From there it misses only the launch gap of the command's
//     run, and Exec's clock the exec's start latency besides.
//   - the kill's run counts from just after the watchdog's launch, the later
//     of the two. So a SIGKILL it calls the deadline's came at least the
//     deadline less probeLead after both launches, bar the stall below, and a
//     wrapper held up between them only shortens it.
//
// Both start after Exec's own clock does, so each adds only a timeout an
// instantly answered probe would also have given, with two bounded exceptions,
// both paid in the direction of the label and both taken by #832 for the
// overrun first. A wrapper that stalls between the reap and its last reading,
// for longer than it took from Exec's start to that record's first reading,
// over-reports by no more than the stall, plus /proc/uptime's hundredth of a
// second. And /proc/uptime is CLOCK_BOOTTIME, which counts time the node spends
// suspended, where Exec's deadline (Go's monotonic clock) does not: a node
// suspended mid-command over-reports by the suspension.
//
// That is all the kill's record claims, and it is not a new definition of the
// deadline's kill. It does not say the kill came after the watchdog would
// itself have fired, which nothing outside the watchdog can see: its countdown
// starts after its first `kill -0` and the fork of its first `sleep`, and it
// can be descheduled for any time after. Nor does the probe, whose origin is
// earlier still — Exec's start. Both stand for the shared contract's line
// (ExecSelfInflictedKillIsNotATimeout): a kill at the deadline and not before
// it, the probe's lead aside.
//
// The mark is not quite proof of authorship: the watchdog marks after `kill -0`
// says the command is there, and a command that exits in the moment between
// that look and the signal is marked without having been killed. Requiring a
// SIGKILL alongside the mark is what makes that harmless — the command's own
// exit code is whatever it chose — except for the one command that chooses 137
// inside that window, which is the same unconditional cost the probe lead has
// always paid.
//
// Every term only ever adds a timeout. That is what lets the mark and the record
// be in-pod state at all — the thing docker keeps out of its container on purpose
// (docs/history/2026-07.md § "`internal/sandbox` — the hands (slice 6, first part)").
// Kubernetes exposes no out-of-band handle on a running exec, so this backend's
// verdict already rested on in-pod state (the pid file) before either existed. A
// tenant that forges them mislabels its own tool call — the record makes that
// as cheap as writing its own exit line, with no mark or SIGKILL needed — while
// one that erases them is back to the probes, exactly where this backend stood
// before.
func (pd *pod) classifyTimeout(timeout time.Duration, code int, watchdogFired bool, rec runRecord, v verdict) bool {
	// A command with no deadline was never given a watchdog, so nothing can
	// honestly have marked it, no probe ever ran, and no run of it is too long.
	// Saying so here rather than trusting the terms to come out false keeps a
	// planted mark or a forged record from labelling an untimed command as timed
	// out.
	deadline := watchdogDeadline(timeout)
	if deadline == 0 {
		return false
	}
	aliveAtDeadline := v.aliveAtDeadline || rec.sinceWatchdog > deadline-pd.probeLead
	overran := v.overran || rec.sinceLaunch > deadline+pd.overrunSlop
	return (code == sigkillExit && (watchdogFired || aliveAtDeadline)) || overran
}

// runRecord is the wrapper's record of how long a command ran, up to its reap:
// since its launch, which the overrun is read against, and since its
// watchdog's launch, which a SIGKILL is (classifyTimeout says why each). The
// zero value is no record.
type runRecord struct {
	sinceLaunch, sinceWatchdog time.Duration
}

// readExit reads the line the wrapper recorded once the command finished, and
// reports the exit code, whether the watchdog marked itself the killer, and how
// long the command ran (the zero record when the line carries none).
func (pd *pod) readExit(ctx context.Context, state string) (int, bool, runRecord, error) {
	f := sandbox.NewFrame("exit")
	out := cappedBuffer{limit: sandbox.MaxOutputBytes}
	msg := cappedBuffer{limit: sandbox.MaxOutputBytes}
	res, err := pd.client.exec(ctx, pd.name, containerName,
		[]string{"/bin/bash", "-c", f.Wrap(exitScript), "map-exit", state}, nil, &out, &msg)
	if err != nil {
		return 0, false, runRecord{}, err
	}
	record := streams(&out, &msg, res.code)
	return readExitRecord(f, record.Stdout, record.Stderr, record.StdoutTruncated, record.StderrTruncated, res.code)
}

// readExitRecord reads exitScript's answer from inside its frame (f), so what
// an image's startup prints around it — a BASH_ENV file's banner, an EXIT
// trap's words — is not parsed as part of it (#860); before the frame such a
// banner made every exec on that image fail here.
//
// What the cap cut (truncated) is no record: one it cut before the begin line
// was pushed out whole, and one it cut after it, before the end line, may be
// cut inside a number — `K 137 12.3 12.4 15.9` kept as `K 13`, a killed command
// read as exiting 13 on time — so it is not read at all, as aliveVerdict does
// not read a verdict cut short. Both mean a startup printed close to the cap
// ahead of the script, which no retry changes: a *sandbox.StartupOutputError,
// whose command had run.
//
// Where neither stream (msg is stderr) carries the begin line, the image's
// startup ended the reader before the script began (#942): its status, and
// what it printed, are the startup's, which is no record — a
// *sandbox.StartupExitError whose command may have run, where reading it as
// no record would answer with the kill's 137 for a command that may have
// exited 7, its state files left behind. Whether it ran is the startup's to
// say too: the command's own shell ran it first. Where the cap cut stderr
// (msgCut) there, a startup filled it ahead of the script: a
// *sandbox.StartupOutputError, as Frame.Unanswered says.
//
// What a lost stream drops, short of the cap, is a suffix of whole writes
// (exitScript prints its record in one), so an answer whose end line never
// arrived is read as far as it got, and parseExit makes of it what it makes of
// any record cut short. A stdout with no begin line, where either stream shows
// the script began (Frame.Began), is the same loss one step earlier: no
// record, as an empty stream always was. The command has run, so reading the
// loss as a fault the executor retries would run it again (plan 67). But a
// reader that exited non-zero (code) is no record to parse: an error naming
// what reached the output.
func readExitRecord(f sandbox.Frame, out, msg string, truncated, msgCut bool, code int) (int, bool, runRecord, error) {
	line, framed, short := f.Cut(out, true)
	switch {
	case truncated && (!framed || short), msgCut && !framed && !f.Began(out) && !f.Began(msg):
		return 0, false, runRecord{}, &sandbox.StartupOutputError{What: "the command's exit record", Ran: true}
	case !framed && !f.Began(out) && !f.Began(msg):
		return 0, false, runRecord{}, &sandbox.StartupExitError{What: "the command's exit record", Status: code, MayHaveRun: true}
	case !framed && code != 0:
		return 0, false, runRecord{}, fmt.Errorf("k8s: the exit record's reader exited %d before its frame began: %q", code, headOf(out))
	}
	return parseExit(line)
}

// headOf is the start of what a reader printed, for an error that names it:
// a banner's first words, not a flood's megabyte.
func headOf(out string) string {
	out = strings.TrimSpace(out)
	if len(out) > 200 {
		out = out[:200] + "…"
	}
	return out
}

// parseExit reads exitScript's output: killedMark if the watchdog fired, then
// the exit code, then the three /proc/uptime readings the wrapper took around
// the command. No code means the wrapper was killed before it could record one
// (its own $PPID sabotage) — the command left no honest code, so it reads as
// the kill's, and the mark, which the watchdog left independently, still says
// whose.
//
// The readings are evidence that only ever adds a timeout, so anything short of
// three that parse, in order, is no record rather than an error: a pod whose
// /proc/uptime would not read, a stream that lost its tail, and a tenant who
// rewrote the line all leave the decision to the probes, where it stood before
// the record existed.
func parseExit(out string) (int, bool, runRecord, error) {
	fields := strings.Fields(out)
	watchdogFired := len(fields) > 0 && fields[0] == killedMark
	if watchdogFired {
		fields = fields[1:]
	}
	if len(fields) == 0 {
		return sigkillExit, watchdogFired, runRecord{}, nil
	}
	code, err := strconv.Atoi(fields[0])
	if err != nil {
		return 0, false, runRecord{}, fmt.Errorf("k8s: unparseable exit code %q: %w", fields[0], err)
	}
	return code, watchdogFired, recordOf(fields[1:]), nil
}

// recordOf is the run the three /proc/uptime readings the wrapper took make —
// at the command's launch, at its watchdog's, and at its reap — or no record
// when they do not.
func recordOf(readings []string) runRecord {
	if len(readings) != 3 {
		return runRecord{}
	}
	t0, ok0 := uptime(readings[0])
	tw, okw := uptime(readings[1])
	t1, ok1 := uptime(readings[2])
	if !ok0 || !okw || !ok1 || tw < t0 || t1 < tw {
		return runRecord{}
	}
	return runRecord{sinceLaunch: t1 - t0, sinceWatchdog: t1 - tw}
}

// uptime parses one /proc/uptime reading: decimal seconds, digits with an
// optional fraction, and nothing else — no sign, no exponent, no unit.
func uptime(reading string) (time.Duration, bool) {
	whole, frac, dotted := strings.Cut(reading, ".")
	if !decimalDigits(whole) || (dotted && !decimalDigits(frac)) {
		return 0, false
	}
	d, err := time.ParseDuration(reading + "s")
	return d, err == nil
}

// decimalDigits reports whether s is one or more ASCII digits.
func decimalDigits(s string) bool {
	return s != "" && strings.Trim(s, "0123456789") == ""
}

// ReadFile returns a file's bytes, distinguishing the reasons a read is not a
// plain success so the toolset can hand the model a recoverable error.
func (pd *pod) ReadFile(ctx context.Context, path string) ([]byte, error) {
	return pd.readFileMax(ctx, path, sandbox.MaxFileBytes)
}

// ReadFileStream matches the interface's streaming shape, but this backend
// buffers the file first: the read frames its stdout (sandbox.Frame), and the
// frame's end line — the proof the stream did not end early — can only be
// checked once the whole stream has arrived. maxBytes, and the room beside
// it (readRoom), bound the buffer.
func (pd *pod) ReadFileStream(ctx context.Context, path string, maxBytes int64) (io.ReadCloser, int64, error) {
	data, err := pd.readFileMax(ctx, path, maxBytes)
	if err != nil {
		return nil, 0, err
	}
	return io.NopCloser(bytes.NewReader(data)), int64(len(data)), nil
}

// readRoom is what a read's buffer holds beyond the file's own cap: the
// frame's two lines, and what an image's startup prints ahead of them — a
// BASH_ENV file's banner — up to the cap Exec keeps of a stream.
const readRoom = sandbox.MaxOutputBytes

// readFileMax runs one probe-and-cat script: the exit code classifies the
// path, and on success stdout carries the raw bytes (binary included) inside
// this call's frame (readArgv).
func (pd *pod) readFileMax(ctx context.Context, path string, maxBytes int64) ([]byte, error) {
	f := sandbox.NewFrame("read")
	return pd.readFramed(ctx, path, f, maxBytes, readArgv(f, path, maxBytes))
}

// Select lines in the pod. Only the bounded selection crosses the API
// server, with the same stream-completeness check as a whole file.
func (pd *pod) ReadFileRange(ctx context.Context, path string, lines sandbox.LineRange) ([]byte, error) {
	f := sandbox.NewFrame("read")
	argv := readRangeArgv(f, path, lines, sandbox.MaxRangeScanBytes, sandbox.MaxFileBytes)
	// One extra byte records whether the scan was bounded before EOF.
	b, err := pd.readFramed(ctx, path, f, sandbox.MaxFileBytes+1, argv)
	if err != nil {
		return nil, err
	}
	return readRangeData(b, lines)
}

func readRangeArgv(f sandbox.Frame, path string, lines sandbox.LineRange, scanLimit, outputLimit int64) []string {
	first, count := lines.Bounds()
	number := func(n int64) string { return strconv.FormatInt(n, 10) }
	// No scan of N bytes can supply a line beyond N. Keep even extreme
	// int64 request values within the range of the image's utilities.
	return []string{"/bin/bash", "-c", f.Wrap(readRangeScript), "map-read-range", path,
		number(scanLimit), number(min(first, scanLimit+1)), number(min(count, scanLimit+1)), number(outputLimit + 1)}
}

func readRangeData(b []byte, lines sandbox.LineRange) ([]byte, error) {
	if len(b) == 0 {
		return nil, sandbox.ErrOutputLost
	}
	data, more := b[:len(b)-1], b[len(b)-1]
	switch more {
	case '0':
	case '1':
		_, count := lines.Bounds()
		if int64(bytes.Count(data, []byte{'\n'})) < count {
			return nil, sandbox.ErrRangeScanLimit
		}
	default:
		return nil, sandbox.ErrOutputLost
	}
	return data, nil
}

func (pd *pod) readFramed(ctx context.Context, path string, f sandbox.Frame, maxBytes int64, argv []string) ([]byte, error) {
	// Room for a file at the cap and what prints around it (readRoom); what
	// the cap then makes of a stream is readStdout's to read.
	out := cappedBuffer{limit: int(maxBytes) + readRoom}
	msg := cappedBuffer{limit: sandbox.MaxOutputBytes}
	res, err := pd.client.execWork(ctx, pd.name, execgroup.State(), argv, nil, &out, &msg)
	if err != nil {
		return nil, pd.execErr(ctx, err)
	}
	return readAnswer(path, f, maxBytes, res.code, &out, &msg)
}

// readAnswer is what the read's exit code and streams (msg is stderr) say of
// path. readScript prints its begin line before it classifies the path and
// exits only through close_frame, so a stdout that carries no frame holds no
// file, and its status is the script's only where stderr carries the whole
// frame (sandbox.Frame.UnframeStatus): a refusal read through a stdout the cap
// cut, which StatPresence answers through (#860). Elsewhere it is no answer,
// whatever the status (sandbox.Frame.Unanswered): an image's startup that
// flooded stdout, or ended the shell before the script began, its status its
// own (#942) — read as missing, a present .git was cloned over (#941) — or a
// stream lost on its way (#105).
func readAnswer(path string, f sandbox.Frame, maxBytes int64, code int, out, msg *cappedBuffer) ([]byte, error) {
	data, cut := out.finish()
	b, framed, short := f.CutBytesWithin(data, cut, readRoom)
	// A refusal prints nothing but the frame, so one whose stdout the cap cut
	// before the end line shows the script began, not that it chose the status:
	// it answers as an unframed one does, through stderr's whole frame.
	if !framed || (short && code != 0) {
		raw := streams(out, msg, code)
		if answer, ok := f.UnframeStatus(raw); ok && answer.ExitCode != 0 {
			return nil, readRefusal(path, answer.ExitCode)
		}
		// No refusal: the script gave no answer, or ran to its end and read the
		// file, which did not arrive — what the cap cut or the transport lost
		// is in stdout.
		return nil, f.Unanswered("the read of "+path, raw)
	}
	if code != 0 {
		return nil, readRefusal(path, code)
	}
	return readStdout(path, maxBytes, b, short)
}

// readRefusal is the refusal readScript's exit code names.
func readRefusal(path string, code int) error {
	switch code {
	case readNotExist:
		return fmt.Errorf("%s: %w", path, sandbox.ErrFileNotExist)
	case readIsDir:
		return fmt.Errorf("%s: %w", path, sandbox.ErrIsDirectory)
	case readNotRegular:
		return fmt.Errorf("%s is not a regular file: %w", path, sandbox.ErrNotRegularFile)
	case readTooLarge:
		return fmt.Errorf("%s: %w", path, sandbox.ErrFileTooLarge)
	case readRangeUnsupported:
		return fmt.Errorf("%s: %w", path, sandbox.ErrRangeUnsupported)
	case sandbox.ExitPathNotDirectory:
		return fmt.Errorf("%s: %w", path, sandbox.ErrNotDirectory)
	default:
		return fmt.Errorf("k8s: read %s: exit %d", path, code)
	}
}

// readArgv is the exec that reads path: readScript framed by f, given the path
// and the byte cap.
func readArgv(f sandbox.Frame, path string, maxBytes int64) []string {
	return []string{"/bin/bash", "-c", f.Wrap(readScript), "map-read", path, strconv.FormatInt(maxBytes, 10)}
}

// readStdout turns what a successful readScript sent into the file's bytes:
// b, what lies between the frame's lines, looked for within readRoom of each
// end of the stream (sandbox.Frame.CutBytesWithin), so an image's startup
// output around them is no part of the file (#860) and a large file is not
// scanned for them. The frame is the only place a short read can be caught.
// Nothing else in the path can notice one: client-go hands a failed stdout copy
// to runtime.HandleError and never to the caller, so a stream that ended early
// is byte-for-byte a shorter file (issue #105). The harm is why a hazard never
// seen firing is still worth a guard — `edit` reads a file and writes back
// what it read, so a truncation handed to the model is a truncation committed
// to disk. readAnswer has answered a stream with no frame (Unanswered).
//
// Size is decided by the length of what the frame holds: past the cap, the
// file grew between readScript's stat and its cat, whether the bytes arrived
// whole (the room beside the cap took them) or the cap cut them. A stream the
// cap cut short that still holds no more than the cap lost its end to what
// printed ahead of the script, not to the file, and says so rather than
// guessing at a size: a *sandbox.StartupOutputError, which every read on that
// image meets again.
func readStdout(path string, maxBytes int64, b []byte, short bool) ([]byte, error) {
	switch {
	case int64(len(b)) > maxBytes:
		return nil, fmt.Errorf("%s: %w", path, sandbox.ErrFileTooLarge)
	case short:
		return nil, &sandbox.StartupOutputError{What: "the end of the read of " + path}
	default:
		// Clipped, so a caller that appends cannot write over the end line.
		return b[:len(b):len(b)], nil
	}
}

// WriteFile writes data, creating parents and overwriting. The bytes go in over
// stdin so no shell round-trip touches them, and the script is told how many to
// expect so a stream that delivered fewer cannot pass as a success.
func (pd *pod) WriteFile(ctx context.Context, path string, data []byte) error {
	return pd.WriteFileStream(ctx, path, bytes.NewReader(data), int64(len(data)))
}

func (pd *pod) WriteFileResolved(ctx context.Context, path string, data []byte) (string, error) {
	return pd.fileWriter().WriteFileResolved(ctx, path, data)
}

func (pd *pod) WriteFileStream(ctx context.Context, path string, src io.Reader, size int64) error {
	return pd.fileWriter().WriteFileStream(ctx, path, src, size)
}

func (pd *pod) WriteFiles(ctx context.Context, files []sandbox.FileWrite) error {
	return pd.fileWriter().WriteFiles(ctx, files)
}

func (pd *pod) WaitIdle(ctx context.Context) error {
	return sandbox.CheckIdle(ctx, nil, pd.fileCommand)
}

func (pd *pod) fileWriter() sandbox.ExecFileWriter {
	return sandbox.ExecFileWriter{Backend: "k8s", StallTimeout: pd.client.stallTimeout, TempDir: pd.workdir, Exec: pd.fileExec}
}

// execWork includes the file transport's actual commands, which may outlive
// stdin or the API connection. Cancellation itself uses exec directly.
func (c *client) execWork(ctx context.Context, pod, state string, argv []string, stdin io.Reader, stdout, stderr io.Writer) (res streamResult, err error) {
	if err := ctx.Err(); err != nil {
		return streamResult{}, err
	}
	argv = execgroup.Label(state, argv)
	defer c.cancelOnError(ctx, pod, state, &err)
	return c.exec(ctx, pod, containerName, argv, stdin, stdout, stderr)
}

func (c *client) cancelOnError(ctx context.Context, pod, state string, err *error) {
	if *err == nil || ctx.Err() == nil {
		return
	}
	*err = ctx.Err()
	execgroup.Cancel(ctx, state, func(cleanup context.Context, argv []string) {
		_, _ = c.exec(cleanup, pod, containerName, argv, nil, io.Discard, io.Discard)
	})
}

func (pd *pod) fileExec(ctx context.Context, argv []string, stdin io.Reader) (sandbox.ExecResult, error) {
	return pd.fileCommand(ctx, argv, stdin, execgroup.State())
}

func (pd *pod) fileCommand(ctx context.Context, argv []string, stdin io.Reader, state string) (sandbox.ExecResult, error) {
	out := &cappedBuffer{limit: sandbox.MaxOutputBytes}
	msg := &cappedBuffer{limit: sandbox.MaxOutputBytes}
	res, err := pd.client.execWork(ctx, pd.name, state, argv, stdin, out, msg)
	if err != nil {
		return sandbox.ExecResult{}, pd.execErr(ctx, err)
	}
	return streams(out, msg, res.code), nil
}

// shellQuote makes a path a single, literal shell word.
func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// Keep the read statuses separate from the shared file operation
// codes in sandbox/filefault.go and sandbox/execwrite.go.
const (
	readNotExist         = 10
	readIsDir            = 11
	readNotRegular       = 12
	readTooLarge         = 13
	readRangeUnsupported = 22
)

// readScript classifies $1 and cats it on success, inside the read's frame
// (readArgv), whose end line marks the end of what it sent. $2 is the byte cap.
// ($0 is the "map-read" label, so the real args start at $1 — bash -c's
// convention.)
//
// A symlink is rejected up front, as the docker backend rejects a non-regular
// tar entry: `stat -c %s` on a link reports the link's own tiny size while `cat`
// would follow it to a target of any size, so following one here would let a
// short link past the size gate and read its large target. The `-h` test is
// lstat, so it catches the link before the size and regular-file checks (which
// follow it) ever run.
//
// The end line is the read-side half of writeScript's guard (issue #105), and
// says the same thing from the other end: only the pod knows what it sent. The
// `sz` above cannot say it — that is the size of the file, not the length of
// the stream, and here the difference is not a fine point. A file rewritten
// between the `stat` and the `cat` would fail a read that returned exactly what
// the file then held, and every procfs entry reports a `stat` size of 0 while
// `cat` streams real content, so /proc/meminfo would stop being readable. The
// end line rides the same stream as the bytes, so it measures the delivery and
// nothing else.
//
// An end line rather than a byte count because every loss this transport can
// suffer is a suffix: client-go copies stdout with a single io.Copy, which stops
// at its first error, so the stream can end early but cannot arrive with a hole
// in it. A stream that still carries the end line therefore lost nothing in
// transit. That is read out of client-go's stream protocol, not instrumented —
// nobody induced a hole, and there is no way to. The begin line is what keeps
// out what else writes to stdout: an image's BASH_ENV file printing a banner
// ahead of the `cat` used to corrupt every read in this backend, and an EXIT
// trap printing after it failed every one as short (#860).
//
// The frame rides in argv, so a process inside the pod can read it out of /proc
// and plant it. That is the deliberately-malicious-command case the derived-name
// adoption check (`ours`) and Exec's pid file do not defend either; against the
// transport failure this guards, a per-call crypto/rand nonce is what keeps a
// file's own bytes from holding the end line by accident.
//
// `cat` is not exec'd, so the script outlives it — a reason of its own, not
// the one #103 had for dropping `exec` on the write side: `|| exit 1`
// collapses every `cat` failure onto a code that means nothing else. Codes
// 10-14 are one flat namespace shared with writeScript, and the filesystem is
// agent-controlled, so a `cat` left to exit 13 on its own would be reported to
// the model as a file too large.
//
// A path that does not exist is asked *why* before it is reported as missing: a
// non-directory somewhere above it is a different answer, and the model can act on
// it. Only this branch pays for the walk, and it hands over `$f` itself rather
// than a parent computed here: the leaf not existing is this branch's premise, so
// the walk steps over it either way — and a `$(dirname "$f")` would have eaten the
// trailing newlines of a path that ends in one, asking about a different file (#71).
const readFileProbe = sandbox.PathFaultShell + `
f="$1"
if [ -h "$f" ]; then exit 12; fi
if [ ! -e "$f" ]; then __map_path_fault "$f"; exit 10; fi
if [ -d "$f" ]; then exit 11; fi
if [ ! -f "$f" ]; then exit 12; fi
`

const readScript = readFileProbe + `
sz=$(stat -c %s "$f") || exit 1
if [ "$sz" -gt "$2" ]; then exit 13; fi
cat "$f" || exit 1
`

// Limit input before skipping lines and output before transport. Upstream
// writers may receive SIGPIPE (141) when a later head has all it needs.
// Any other failure, including failure of the final writer, fails the read.
const readRangeScript = readFileProbe + `
if [ "$4" -eq 0 ]; then printf 0; exit 0; fi
export LC_ALL=C
# Observe EOF and the lookahead in one stream. A second read of the
# file could see a later append or truncation. Unlike head, dd in
# full-block mode leaves the lookahead in the pipe on all supported hosts.
__map_range() {
    local scan="$1" first="$2" count="$3" limit="$4"
    command head -c "$((scan + 1))" | (
        block=32768
        while (( scan % block )); do block=$((block / 2)); done
        command dd bs="$block" count="$((scan / block))" iflag=fullblock 2>/dev/null |
            command tail -n "+$first" | command head -n "$count" | command head -c "$limit"
        stages=("${PIPESTATUS[@]}")
        [ "${stages[3]}" = 0 ] || exit 1
        for code in "${stages[@]:0:3}"; do
            case "$code" in 0|141) ;; *) exit 1 ;; esac
        done
        more=$(set -o pipefail; command head -c 1 | command wc -c) || exit 1
        printf '%d' "$more" || exit 1
    )
    stages=("${PIPESTATUS[@]}")
    [ "${stages[1]}" = 0 ] || return 1
    case "${stages[0]}" in 0|141) return 0 ;; *) return 1 ;; esac
}
__map_range "$2" "$3" "$4" "$5" <"$f" && exit 0
# Diagnose only a failed pipeline. Never reopen the requested file.
sample=$(printf 'a\nb\nc' | __map_range 4 2 1 4) || exit 22
[ "$sample" = $'b\n1' ] || exit 22
exit 1
`

func streams(out, msg *cappedBuffer, code int) sandbox.ExecResult {
	stdout, outCut := out.finish()
	stderr, errCut := msg.finish()
	return sandbox.ExecResult{Stdout: string(stdout), Stderr: string(stderr), ExitCode: code,
		StdoutTruncated: outCut, StderrTruncated: errCut}
}

// client-go can return on cancellation while its stream copier is still
// writing. Finish the bytes and the truncation flag together. Late writes
// are consumed without changing the result or waiting for a remote EOF.
type cappedBuffer struct {
	mu        sync.Mutex
	finished  bool
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.finished {
		return len(p), nil
	}
	if room := c.limit - c.buf.Len(); room > 0 {
		if len(p) <= room {
			return c.buf.Write(p)
		}
		_, _ = c.buf.Write(p[:room])
		c.truncated = true
		return len(p), nil
	}
	if len(p) > 0 {
		c.truncated = true
	}
	return len(p), nil
}

func (c *cappedBuffer) finish() ([]byte, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.finished = true
	return c.buf.Bytes(), c.truncated
}

// BackendID identifies the namespace object across replicas and distinguishes
// an identically named replacement, even on the same cluster.
func (p *Provider) BackendID(ctx context.Context) (string, error) {
	name := p.client.namespace
	if name == "" {
		return "", errors.New("missing sandbox namespace")
	}
	ns, err := p.client.cs.CoreV1().Namespaces().Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return "", fmt.Errorf("identify sandbox namespace %q: %w", name, err)
	}
	if ns.Name != name || ns.UID == "" || ns.DeletionTimestamp != nil || ns.Status.Phase == corev1.NamespaceTerminating {
		return "", fmt.Errorf("invalid or terminating sandbox namespace %q", name)
	}
	return "k8s:" + name + ":" + string(ns.UID), nil
}

func (p *Provider) ExistingInstanceID(ctx context.Context, sid domain.ID) (string, error) {
	if sid.IsZero() {
		return "", errors.New("k8s: inspect workspace needs a session id")
	}
	obj, err := p.client.cs.CoreV1().Pods(p.client.namespace).Get(ctx, podName(sid), metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return "", sandbox.ErrNotFound
	}
	if err != nil {
		return "", err
	}
	if err := ours(obj, sid); err != nil {
		return "", err
	}
	if obj.UID == "" {
		return "", errors.New("k8s: missing workspace pod UID")
	}
	if sandboxFinished(obj) {
		return "", sandbox.ErrNotFound
	}
	return "k8s:" + string(obj.UID), nil
}
