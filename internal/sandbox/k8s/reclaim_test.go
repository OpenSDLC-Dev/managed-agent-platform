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
