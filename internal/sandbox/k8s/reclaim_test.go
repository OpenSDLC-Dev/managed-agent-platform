package k8s

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/gaterun/uidguard"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sandbox"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/workspace"
)

// The Gate can finish between two cleanup reads of a refused sandbox.
// A retry with a corrected user must not find the old pod again.
func TestRefusedPodCompletesDuringReclaim(t *testing.T) {
	for _, tc := range []struct {
		name            string
		replaceAt       int
		pending, retire bool
	}{
		{name: "sidecar stopped", retire: true},
		{name: "replacement during first check", replaceAt: 4},
		{name: "replacement during recheck", replaceAt: 5},
		{name: "termination no longer reported", pending: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			p, m, spec, pod := refusedPodFixture(t)
			pods := p.client.cs.CoreV1().Pods("default")
			if _, err := pods.Create(ctx, pod, metav1.CreateOptions{}); err != nil {
				t.Fatal(err)
			}

			// Provision looks up the pod, waits for admission, then reads it
			// again to begin reclaim. Advance its status at the confirmation.
			reads := 0
			client := p.client.cs.(*fake.Clientset)
			client.PrependReactor("get", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
				reads++
				if reads != 4 && reads != tc.replaceAt {
					return false, nil, nil
				}
				updated := pod.DeepCopy()
				updated.ResourceVersion = "2"
				updated.Status.Phase = corev1.PodFailed
				if reads == tc.replaceAt {
					updated.UID = "replacement"
					updated.ResourceVersion = "3"
				}
				if tc.pending {
					updated.Status = corev1.PodStatus{Phase: corev1.PodPending}
				}
				if err := client.Tracker().Update(corev1.SchemeGroupVersion.WithResource("pods"), updated, "default"); err != nil {
					t.Fatal(err)
				}
				return true, updated, nil
			})
			sb, err := p.Provision(ctx, spec)
			if sb != nil || err == nil || !strings.Contains(err.Error(), "reserved gate UID") {
				t.Fatalf("expected identity refusal, got %v, %v", sb, err)
			}
			if reads < max(4, tc.replaceAt) {
				t.Fatalf("only %d reads before cleanup ended", reads)
			}
			got, err := pods.Get(ctx, pod.Name, metav1.GetOptions{})
			if tc.retire {
				if !apierrors.IsNotFound(err) || !slices.Equal(m.retired, []string{"gtk_refused"}) {
					t.Fatalf("refused pod still present: get=%v, retired=%d", err, len(m.retired))
				}
				return
			}
			if err != nil || len(m.retired) != 0 {
				t.Fatalf("retired changed pod: get=%v, retired=%d", err, len(m.retired))
			}
			if tc.replaceAt != 0 && got.UID != "replacement" {
				t.Fatalf("unexpected pod %q", got.UID)
			}
		})
	}
}

// Reclaim has already confirmed the original version and retired the
// Gate when the final sidecar transitions race with the guarded DELETE.
func TestRefusedPodCompletesAtDelete(t *testing.T) {
	for _, tc := range []struct {
		name     string
		failures int
		change   func(*corev1.Pod)
		remove   bool
	}{
		{"finished", 1, func(p *corev1.Pod) { p.Status.Phase = corev1.PodFailed }, true},
		{"multiple status changes", 2, nil, true},
		{"continuous changes", 5, nil, false},
		{"replaced", 1, func(p *corev1.Pod) { p.UID = "replacement" }, false},
		{"new owner", 1, func(p *corev1.Pod) { delete(p.Labels, sessionLabel) }, false},
		{"missing version", 1, func(p *corev1.Pod) { p.ResourceVersion = "" }, false},
		{"same version", 1, func(p *corev1.Pod) { p.ResourceVersion = "1" }, false},
		{"could restart", 1, func(p *corev1.Pod) { p.Spec.RestartPolicy = corev1.RestartPolicyOnFailure }, false},
		{"running", 1, func(p *corev1.Pod) {
			p.Status.ContainerStatuses[0].State = corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}
		}, false},
		{"status missing", 1, func(p *corev1.Pod) { p.Status.ContainerStatuses = nil }, false},
		{"different exit", 1, func(p *corev1.Pod) { p.Status.ContainerStatuses[0].State.Terminated.ExitCode = 1 }, false},
		{"recovered", 2, func(p *corev1.Pod) { p.Status.ContainerStatuses[0].Ready = true }, false},
		{"missing guard", 1, func(p *corev1.Pod) { p.Spec.Volumes = nil }, false},
		{"changed token", 1, func(p *corev1.Pod) {
			for i := range p.Spec.InitContainers {
				for j := range p.Spec.InitContainers[i].Env {
					e := &p.Spec.InitContainers[i].Env[j]
					if e.Name == "GATE_TOKEN" {
						e.Value = "gtk_other"
					}
				}
			}
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, m, spec, pod := refusedPodFixture(t)
			ctx := t.Context()
			client := p.client.cs.(*fake.Clientset)
			pods := client.CoreV1().Pods("default")
			if _, err := pods.Create(ctx, pod, metav1.CreateOptions{}); err != nil {
				t.Fatal(err)
			}
			deletes := 0
			conflict := apierrors.NewConflict(corev1.Resource("pods"), pod.Name, errors.New("version changed"))
			client.PrependReactor("delete", "pods", func(a k8stesting.Action) (bool, runtime.Object, error) {
				deletes++
				guard := a.(k8stesting.DeleteAction).GetDeleteOptions().Preconditions
				if guard == nil || guard.UID == nil || *guard.UID != pod.UID || guard.ResourceVersion == nil || *guard.ResourceVersion != strconv.Itoa(deletes) {
					t.Fatal("delete must pin the last observed version and UID")
				}
				if deletes > tc.failures {
					return false, nil, nil
				}
				next := pod.DeepCopy()
				next.ResourceVersion = strconv.Itoa(deletes + 1)
				if deletes == tc.failures && tc.change != nil {
					tc.change(next)
				}
				if err := client.Tracker().Update(a.GetResource(), next, a.GetNamespace()); err != nil {
					t.Fatal(err)
				}
				return true, nil, conflict
			})
			sb, err := p.Provision(ctx, spec)
			if sb != nil || err == nil || !strings.Contains(err.Error(), "reserved gate UID") {
				t.Fatalf("expected identity refusal, got %v", err)
			}
			if !slices.Equal(m.retired, []string{"gtk_refused"}) {
				t.Fatal("must retire only the original credential, once")
			}
			_, getErr := pods.Get(ctx, pod.Name, metav1.GetOptions{})
			if tc.remove {
				if !apierrors.IsNotFound(getErr) || deletes != tc.failures+1 || errors.Is(err, conflict) {
					t.Fatalf("incomplete cleanup: get=%v deletes=%d err=%v", getErr, deletes, err)
				}
			} else if getErr != nil || deletes != tc.failures || !errors.Is(err, conflict) {
				t.Fatalf("expected unresolved conflict: get=%v deletes=%d err=%v", getErr, deletes, err)
			}
		})
	}
}

func refusedPodFixture(t *testing.T) (*Provider, *mintRecorder, sandbox.Spec, *corev1.Pod) {
	t.Helper()
	p := fakeProvider()
	m := &mintRecorder{}
	spec := sandbox.Spec{SessionID: domain.NewID("sesn"), Image: "img",
		Networking: domain.Networking{Type: domain.NetLimited}, Gate: gateSpecFixture(m)}
	pod := p.podSpec(podName(spec.SessionID), sandbox.DefaultWorkdir, spec, "gtk_refused")
	pod.UID = "refused"
	pod.ResourceVersion = "1"
	pod.Status.Phase = corev1.PodRunning
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{
		Name:  containerName,
		State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: uidguard.Refused}},
	}}

	return p, m, spec, pod
}

func TestRefusedPodRestartPolicies(t *testing.T) {
	restart := func(action corev1.ContainerRestartRuleAction, exit int32, op corev1.ContainerRestartRuleOnExitCodesOperator) []corev1.ContainerRestartRule {
		return []corev1.ContainerRestartRule{{Action: action, ExitCodes: &corev1.ContainerRestartRuleOnExitCodes{
			Operator: op, Values: []int32{exit},
		}}}
	}
	in, notIn := corev1.ContainerRestartRuleOnExitCodesOpIn, corev1.ContainerRestartRuleOnExitCodesOpNotIn
	never, again := corev1.ContainerRestartPolicyNever, corev1.ContainerRestartRuleActionRestart
	for _, tc := range []struct {
		name             string
		podPolicy        corev1.RestartPolicy
		policy           corev1.ContainerRestartPolicy
		rules, gateRules []corev1.ContainerRestartRule
		retire           bool
	}{
		{name: "explicit never", policy: never, retire: true},
		{name: "inherit on failure", podPolicy: corev1.RestartPolicyOnFailure},
		{name: "inherit always", podPolicy: corev1.RestartPolicyAlways},
		{name: "override on failure", podPolicy: corev1.RestartPolicyOnFailure, policy: never, retire: true},
		{name: "override always", podPolicy: corev1.RestartPolicyAlways, policy: never, retire: true},
		{name: "override with nonmatching rule", podPolicy: corev1.RestartPolicyAlways, policy: never, rules: restart(again, 1, in), retire: true},
		{name: "override with matching rule", podPolicy: corev1.RestartPolicyOnFailure, policy: never, rules: restart(again, uidguard.Refused, in)},
		{name: "override with restart all", podPolicy: corev1.RestartPolicyAlways, policy: never, gateRules: restart(corev1.ContainerRestartRuleActionRestartAllContainers, 1, in)},
		{name: "restart failed sandbox", policy: corev1.ContainerRestartPolicyOnFailure},
		{name: "restart refused exit", policy: never, rules: restart(again, uidguard.Refused, in)},
		{name: "restart unrelated exit", policy: never, rules: restart(again, 1, in), retire: true},
		{name: "except refusal", policy: never, rules: restart(again, uidguard.Refused, notIn), retire: true},
		{name: "except unrelated exit", policy: never, rules: restart(again, 1, notIn)},
		{name: "restart only sidecar", gateRules: restart(again, 1, in), retire: true},
		{name: "restart from sidecar", gateRules: restart(corev1.ContainerRestartRuleActionRestartAllContainers, 1, in)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			p, m, spec, pod := refusedPodFixture(t)
			if tc.podPolicy != "" {
				pod.Spec.RestartPolicy = tc.podPolicy
			}
			for i := range pod.Spec.Containers {
				c := &pod.Spec.Containers[i]
				if c.Name == containerName && tc.policy != "" {
					c.RestartPolicy = &tc.policy
					c.RestartPolicyRules = tc.rules
				}
			}
			for i := range pod.Spec.InitContainers {
				c := &pod.Spec.InitContainers[i]
				if c.Name == gateContainerName {
					c.RestartPolicyRules = tc.gateRules
				}
			}
			pods := p.client.cs.CoreV1().Pods("default")
			if _, err := pods.Create(ctx, pod, metav1.CreateOptions{}); err != nil {
				t.Fatal(err)
			}
			sb, err := p.Provision(ctx, spec)
			if sb != nil || err == nil || !strings.Contains(err.Error(), "reserved gate UID") {
				t.Fatalf("expected identity refusal, got %v, %v", sb, err)
			}
			_, err = pods.Get(ctx, pod.Name, metav1.GetOptions{})
			if tc.retire {
				if !apierrors.IsNotFound(err) || !slices.Equal(m.retired, []string{"gtk_refused"}) {
					t.Fatalf("retained terminal pod: get=%v retired=%d", err, len(m.retired))
				}
			} else if err != nil || len(m.retired) != 0 {
				t.Fatalf("removed restartable sandbox: get=%v retired=%d", err, len(m.retired))
			}
		})
	}
}

// Each row supplies the observations at discovery, readiness and cleanup.
// Hold the final version stable to exercise the ordinary deletion path.
func TestRefusedPodChangesBeforeReclaim(t *testing.T) {
	type observation string
	const (
		missing    observation = "missing"
		refused    observation = "refused"
		backoff    observation = "backoff"
		failedRead observation = "read error"
	)
	for _, tc := range []struct {
		name   string
		create bool
		states []observation
	}{
		{"adopted waiting to restart", false, []observation{missing, refused, backoff}},
		{"created waiting to restart", true, []observation{missing, refused, backoff}},
		{"status not yet reported", false, []observation{missing, refused, missing}},
		{"last refusal after read error", false, []observation{missing, failedRead, backoff}},
		{"initial refusal before read error", false, []observation{refused, failedRead, missing}},
		{"history only before read error", false, []observation{missing, backoff, failedRead, missing}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			p, m, spec, pod := refusedPodFixture(t)
			client := p.client.cs.(*fake.Clientset)
			pods := client.CoreV1().Pods("default")
			onFailure := corev1.ContainerRestartPolicyOnFailure
			pod.Spec.Containers[0].RestartPolicy = &onFailure
			if tc.create {
				client.PrependReactor("create", "pods", func(a k8stesting.Action) (bool, runtime.Object, error) {
					created := a.(k8stesting.CreateAction).GetObject().(*corev1.Pod)
					created.UID = pod.UID
					created.Spec.Containers[0].RestartPolicy = &onFailure
					// Use the token minted for this create in the following reads.
					pod.Spec = created.DeepCopy().Spec
					return false, nil, nil
				})
			} else if _, err := pods.Create(ctx, pod, metav1.CreateOptions{}); err != nil {
				t.Fatal(err)
			}
			reads := 0
			client.PrependReactor("get", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
				reads++
				if reads > len(tc.states) || (reads == 1 && tc.create) {
					return false, nil, nil
				}
				result := pod.DeepCopy()
				index := reads - 1
				result.ResourceVersion = strconv.Itoa(reads)
				switch tc.states[index] {
				case failedRead:
					return true, nil, apierrors.NewServiceUnavailable("readiness read failed")
				case refused: // The fixture already contains the refusal.
				case missing:
					result.Status.ContainerStatuses = nil
				case backoff:
					cs := &result.Status.ContainerStatuses[0]
					cs.LastTerminationState = cs.State
					cs.State = corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}}
				}
				if err := client.Tracker().Update(corev1.SchemeGroupVersion.WithResource("pods"), result, "default"); err != nil {
					t.Fatal(err)
				}
				return true, result, nil
			})
			sb, err := p.Provision(ctx, spec)
			want := "reserved gate UID"
			if slices.Contains(tc.states, failedRead) {
				want = "readiness read failed"
			}
			if sb != nil || err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("expected %s, got %v, %v", want, sb, err)
			}
			list, err := pods.List(ctx, metav1.ListOptions{})
			if err != nil || len(list.Items) != 1 || list.Items[0].UID != pod.UID || len(m.retired) != 0 {
				t.Fatalf("lost pod during restart: reads=%d err=%v retired=%d", reads, err, len(m.retired))
			}
		})
	}
}

func TestReadyPodAfterRefusal(t *testing.T) {
	p, m, spec, pod := refusedPodFixture(t)
	onFailure := corev1.ContainerRestartPolicyOnFailure
	pod.Spec.Containers[0].RestartPolicy = &onFailure
	cs := &pod.Status.ContainerStatuses[0]
	cs.LastTerminationState = cs.State
	cs.State = corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}
	cs.Ready = true
	pod.Status.InitContainerStatuses = []corev1.ContainerStatus{{Name: gateContainerName, Ready: true}}
	if _, err := p.client.cs.CoreV1().Pods("default").Create(t.Context(), pod, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if sb, err := p.Provision(t.Context(), spec); sb == nil || err != nil || len(m.retired) != 0 {
		t.Fatalf("adoption after restart: sandbox=%v err=%v retired=%d", sb, err, len(m.retired))
	}
}

// A rule may have restarted the sandbox after a refusal. It cannot
// restart a completed Pod, even if its last exit still shows the refusal.
func TestRefusedPodAfterFinalExit(t *testing.T) {
	for _, tc := range []struct {
		name  string
		phase corev1.PodPhase
		exit  int32
	}{
		{"failed again", corev1.PodFailed, 137},
		{"succeeded", corev1.PodSucceeded, 0},
		{"final refusal", corev1.PodFailed, uidguard.Refused},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, m, spec, pod := refusedPodFixture(t)
			never := corev1.ContainerRestartPolicyNever
			c := &pod.Spec.Containers[0]
			c.RestartPolicy = &never
			c.RestartPolicyRules = []corev1.ContainerRestartRule{{
				Action: corev1.ContainerRestartRuleActionRestart,
				ExitCodes: &corev1.ContainerRestartRuleOnExitCodes{
					Operator: corev1.ContainerRestartRuleOnExitCodesOpIn, Values: []int32{uidguard.Refused},
				},
			}}
			pod.Status.Phase = tc.phase
			cs := &pod.Status.ContainerStatuses[0]
			if tc.exit != uidguard.Refused {
				cs.RestartCount = 1
				cs.LastTerminationState = cs.State
			}
			cs.State = corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: tc.exit}}
			ctx := t.Context()
			pods := p.client.cs.CoreV1().Pods("default")
			if _, err := pods.Create(ctx, pod, metav1.CreateOptions{}); err != nil {
				t.Fatal(err)
			}
			sb, err := p.Provision(ctx, spec)
			want := string(tc.phase)
			if tc.exit == uidguard.Refused {
				want = "reserved gate UID"
			}
			if sb != nil || err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("expected current Pod result, got %v, %v", sb, err)
			}
			if _, err := pods.Get(ctx, pod.Name, metav1.GetOptions{}); !apierrors.IsNotFound(err) || !slices.Equal(m.retired, []string{"gtk_refused"}) {
				t.Fatalf("terminal pod retained: get=%v retired=%d", err, len(m.retired))
			}
		})
	}
}

func TestGateRecoveryAfterRefusal(t *testing.T) {
	for _, answer := range []string{"idle", "busy", "unknown"} {
		t.Run(answer, func(t *testing.T) {
			var probes atomic.Int32
			p := gateRecoveryProvider(t, func() string {
				if probes.Add(1) == 1 {
					return "idle"
				}
				return answer
			})
			_, m, spec, pod := refusedPodFixture(t)
			policy := corev1.ContainerRestartPolicyOnFailure
			pod.Spec.Containers[0].RestartPolicy = &policy
			cs := &pod.Status.ContainerStatuses[0]
			cs.LastTerminationState = cs.State
			cs.RestartCount = 1
			cs.State = corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}
			cs.Ready = true
			pod.Status.InitContainerStatuses = []corev1.ContainerStatus{{Name: gateContainerName, Ready: false}}
			ctx := t.Context()
			pods := p.client.cs.CoreV1().Pods("default")
			if _, err := pods.Create(ctx, pod, metav1.CreateOptions{}); err != nil {
				t.Fatal(err)
			}
			// The UID check happens before the first activity probe.
			failedPoll := false
			p.client.cs.(recoveryClient).PrependReactor("get", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
				if probes.Load() == 1 && !failedPoll {
					failedPoll = true
					return true, nil, apierrors.NewServiceUnavailable("readiness unavailable")
				}
				return false, nil, nil
			})
			sb, err := p.Provision(ctx, spec)
			if sb != nil || err == nil || !strings.Contains(err.Error(), "readiness unavailable") || errors.Is(err, sandbox.ErrSandboxBusy) != (answer == "busy") || probes.Load() != 2 {
				t.Fatalf("expected a fresh activity check: probes=%d err=%v", probes.Load(), err)
			}
			current, err := pods.Get(ctx, pod.Name, metav1.GetOptions{})
			if answer == "idle" {
				if !apierrors.IsNotFound(err) || !slices.Equal(m.retired, []string{"gtk_refused"}) {
					t.Fatalf("idle pod: get=%v retired=%d", err, len(m.retired))
				}
			} else if err != nil || current.UID != pod.UID || len(m.retired) != 0 {
				t.Fatalf("retired a possible writer: get=%v retired=%d", err, len(m.retired))
			}
		})
	}
}

// A pending package pull can succeed between the last activity check and
// DELETE. The pod then has the same UID but a different resource version.
func TestReclaimPreservesAPodThatBecomesReadyAtDelete(t *testing.T) {
	for _, mode := range []string{"gated", "ungated"} {
		t.Run(mode, func(t *testing.T) {
			spec := sandbox.Spec{SessionID: domain.NewID(domain.PrefixSession), Image: "base", PackageImage: "prepared"}
			m := &mintRecorder{}
			if mode == "gated" {
				spec.Gate = gateSpecFixture(m)
			}
			p := fakeProvider()
			cs := p.client.cs.(*fake.Clientset)
			var pod *corev1.Pod
			cs.PrependReactor("create", "pods", func(a k8stesting.Action) (bool, runtime.Object, error) {
				created := a.(k8stesting.CreateAction).GetObject().(*corev1.Pod)
				created.UID, created.ResourceVersion = "same-pod", "1"
				pod = created.DeepCopy()
				return false, nil, nil
			})
			// The readiness read fails while the image is still being pulled.
			// Reclaim must check the latest version, not the create response.
			lost := errors.New("lost readiness read")
			cs.PrependReactor("get", "pods", func(a k8stesting.Action) (bool, runtime.Object, error) {
				if pod == nil || pod.ResourceVersion != "1" {
					return false, nil, nil
				}
				pod.ResourceVersion = "2"
				pod.Status.Phase = corev1.PodPending
				pod.Status.ContainerStatuses = []corev1.ContainerStatus{{
					Name:  containerName,
					State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff"}},
				}}
				if err := cs.Tracker().Update(a.GetResource(), pod, a.GetNamespace()); err != nil {
					t.Fatal(err)
				}
				return true, nil, lost
			})
			deletes := 0
			cs.PrependReactor("delete", "pods", func(a k8stesting.Action) (bool, runtime.Object, error) {
				deletes++
				if spec.Gate != nil && (len(m.persisted) != 1 || !slices.Equal(m.retired, m.persisted)) {
					t.Fatal("delete before retiring the pod's gate token")
				}
				ready := pod.DeepCopy()
				ready.ResourceVersion = "3"
				ready.Status.Phase = corev1.PodRunning
				ready.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: containerName, Ready: true}}
				if spec.Gate != nil {
					ready.Status.InitContainerStatuses = []corev1.ContainerStatus{{Name: gateContainerName, Ready: true}}
				}
				if err := cs.Tracker().Update(a.GetResource(), ready, a.GetNamespace()); err != nil {
					t.Fatal(err)
				}
				// The fake client does not enforce delete preconditions.
				guard := a.(k8stesting.DeleteAction).GetDeleteOptions().Preconditions
				if guard == nil || guard.UID == nil || *guard.UID != pod.UID {
					t.Fatal("delete must name the observed pod")
				}
				if guard.ResourceVersion == nil {
					return false, nil, nil
				}
				if *guard.ResourceVersion != pod.ResourceVersion {
					t.Fatalf("expected last observed version %q, got %q", pod.ResourceVersion, *guard.ResourceVersion)
				}
				return true, nil, apierrors.NewConflict(corev1.Resource("pods"), pod.Name, errors.New("version changed"))
			})
			sb, err := p.Provision(t.Context(), spec)
			if sb != nil || deletes != 1 || !errors.Is(err, lost) || !apierrors.IsConflict(err) {
				t.Fatalf("deletes=%d, want one attempt and both failures, got %v", deletes, err)
			}
			got, err := cs.CoreV1().Pods("default").Get(t.Context(), pod.Name, metav1.GetOptions{})
			if err != nil || got.UID != pod.UID || !podReady(got, spec.Gate != nil) {
				t.Fatalf("lost the recovered pod: %v", err)
			}
			p.revoker = m
			for _, op := range []string{"provision", "attach"} {
				if op == "provision" {
					sb, err = p.Provision(t.Context(), spec)
				} else {
					sb, err = p.Attach(t.Context(), spec.SessionID)
				}
				if spec.Gate != nil {
					if sb != nil || !errors.Is(err, sandbox.ErrGateShapeMismatch) || !errors.Is(err, sandbox.ErrSpecMismatch) {
						t.Errorf("%s accepted a retired Gate or missed checkpoint migration: %v", op, err)
					}
				} else if err != nil || sb == nil || sb.InstanceID() != "k8s:"+string(got.UID) {
					t.Errorf("%s lost an ungated Pod: %v", op, err)
				}
			}
			if sb, err := p.AttachLocal(t.Context(), spec.SessionID); err != nil || sb == nil || sb.InstanceID() != "k8s:"+string(got.UID) {
				t.Fatalf("lost guarded file access after conflict: %v", err)
			}
			if deletes != 1 || m.generated != len(m.persisted) || len(m.persisted) > 1 || !slices.Equal(m.persisted, m.retired) {
				t.Fatal("retry changed the Pod or its credentials")
			}
		})
	}
}

// A missing version cannot authorize deletion or retiring a gate token.
func TestReclaimRequiresAnObservedVersion(t *testing.T) {
	for _, missingAt := range []int{1, 2} {
		t.Run("read-"+strconv.Itoa(missingAt), func(t *testing.T) {
			p, m, spec, pod := refusedPodFixture(t)
			cs := p.client.cs.(*fake.Clientset)
			reads := 0
			cs.PrependReactor("get", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
				reads++
				current := pod.DeepCopy()
				if reads > missingAt {
					t.Fatal("kept polling after an unversioned read")
				}
				if reads == missingAt {
					current.ResourceVersion = ""
				}
				return true, current, nil
			})
			if err := p.reclaimUnready(t.Context(), pod, spec, refusalHistory{}); err != nil {
				t.Fatal(err)
			}
			if reads != missingAt || len(m.retired) != 0 {
				t.Fatalf("reads=%d retired=%d", reads, len(m.retired))
			}
			for _, action := range cs.Actions() {
				if action.GetVerb() != "get" {
					t.Fatalf("unexpected action %q", action.GetVerb())
				}
			}
		})
	}
}

func TestUngatedReclaimReturnsWhenDeletionIsAccepted(t *testing.T) {
	spec := sandbox.Spec{SessionID: domain.NewID(domain.PrefixSession), Image: "img"}
	instance := readyFromSpec(fakeProvider(), sandbox.DefaultWorkdir, spec)
	instance.Status = corev1.PodStatus{Phase: corev1.PodPending}
	instance.ResourceVersion = "final"
	p := fakeProvider(instance)
	cs := p.client.cs.(*fake.Clientset)
	accepted := false
	cs.PrependReactor("delete", "pods", func(a k8stesting.Action) (bool, runtime.Object, error) {
		guard := a.(k8stesting.DeleteAction).GetDeleteOptions().Preconditions
		if guard == nil || guard.UID == nil || *guard.UID != instance.UID || guard.ResourceVersion == nil || *guard.ResourceVersion != instance.ResourceVersion {
			t.Fatal("missing conditional delete")
		}
		accepted = true
		return true, nil, nil // a finalizer still holds the name
	})
	cs.PrependReactor("get", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		if accepted {
			t.Fatal("waited for a finalizer after the server accepted deletion")
		}
		return false, nil, nil
	})
	if err := p.reclaimUnready(t.Context(), instance, spec, refusalHistory{}); err != nil || !accepted {
		t.Fatalf("accepted=%t, cleanup=%v", accepted, err)
	}
}

// A sidecar can stop passing its probe after the conflict. Neither this
// transition nor a retry after a lost readiness response permits deletion
// of a running workspace whose Gate was retired.
func TestRetiredGateSurvivesLossOfReadiness(t *testing.T) {
	m := &mintRecorder{retired: []string{"retired"}}
	sid := domain.NewID(domain.PrefixSession)
	spec := sandbox.Spec{SessionID: sid, Image: "base", Gate: gateSpecFixture(m)}
	p := gateRecoveryProvider(t, func() string { return "idle" })
	resource := p.podSpec(podName(sid), sandbox.DefaultWorkdir, spec, "retired")
	resource.UID, resource.ResourceVersion = "original", "12"
	resource.Status = readyPod(sid).Status
	resource.Status.InitContainerStatuses = []corev1.ContainerStatus{{Name: gateContainerName, Ready: false}}
	pods := p.client.cs.CoreV1().Pods("default")
	if _, err := pods.Create(t.Context(), resource, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	ctx := workspace.WithID(t.Context(), "research")
	m.checkContext = func(bound context.Context) {
		if workspace.ID(bound) != "research" || bound.Err() != nil {
			t.Fatal("gate check needs the original workspace and a live context")
		}
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err := p.reclaimUnready(canceled, resource, spec, refusalHistory{}); !errors.Is(err, sandbox.ErrGateShapeMismatch) {
		t.Fatalf("cleanup: %v", err)
	}
	if got, err := p.Provision(ctx, spec); got != nil || !errors.Is(err, sandbox.ErrGateShapeMismatch) {
		t.Fatalf("adoption: %v", err)
	}
	spec.Image = "different"
	if got, err := p.Provision(ctx, spec); got != nil || !errors.Is(err, sandbox.ErrSpecMismatch) || errors.Is(err, sandbox.ErrGateShapeMismatch) {
		t.Fatalf("migration of incompatible workspace: %v", err)
	}
	if got, err := pods.Get(t.Context(), resource.Name, metav1.GetOptions{}); err != nil || got.UID != resource.UID || len(m.retired) != 1 || m.generated != 0 {
		t.Fatalf("changed the retired workspace: %v", err)
	}
}

func TestReadyPodWithoutAPersistedTokenCannotRun(t *testing.T) {
	sid := domain.NewID(domain.PrefixSession)
	m := &mintRecorder{unpersisted: true}
	spec := sandbox.Spec{SessionID: sid, Image: "base", Gate: gateSpecFixture(m)}
	resource := fakeProvider().podSpec(podName(sid), sandbox.DefaultWorkdir, spec, "pending")
	resource.UID, resource.Namespace = "initial", "default"
	resource.Status = readyPod(sid).Status
	resource.Status.InitContainerStatuses = []corev1.ContainerStatus{{Name: gateContainerName, Ready: true}}
	p := fakeProvider(resource)
	p.revoker = m
	if sb, err := p.Attach(t.Context(), sid); sb != nil || !errors.Is(err, errGateUnpersisted) {
		t.Fatalf("attach: %v", err)
	}
	if sb, err := p.Provision(t.Context(), spec); sb != nil || !errors.Is(err, errGateUnpersisted) {
		t.Fatalf("provision: %v", err)
	}
	m.unpersisted = false
	if sb, err := p.Provision(t.Context(), spec); err != nil || sb.InstanceID() != "k8s:initial" || m.generated != 0 {
		t.Fatalf("missed the winner's grant: %v", err)
	}
}
