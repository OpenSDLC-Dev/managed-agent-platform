package k8s

import (
	"slices"
	"strings"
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
		policy           corev1.ContainerRestartPolicy
		rules, gateRules []corev1.ContainerRestartRule
		retire           bool
	}{
		{name: "explicit never", policy: never, retire: true},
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
			if err := p.reclaimUnready(pod.Name, pod.UID, spec); err != nil {
				t.Fatal(err)
			}
			_, err := pods.Get(ctx, pod.Name, metav1.GetOptions{})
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
