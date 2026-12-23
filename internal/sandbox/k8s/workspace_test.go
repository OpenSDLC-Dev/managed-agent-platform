package k8s

import (
	"errors"
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sandbox"
)

// Grading without a blob store only inspects the identity. A Pod object
// can outlive its sandbox, including after an OOM kill.
func TestPodWorkspaceAfterExit(t *testing.T) {
	exit := corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 137}}
	for _, tc := range []struct {
		name                string
		phase               corev1.PodPhase
		current, last, gate corev1.ContainerState
		lost                bool
	}{
		{name: "failed", phase: corev1.PodFailed, current: exit, lost: true},
		{name: "completed", phase: corev1.PodSucceeded, current: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{}}, lost: true},
		{name: "starting", phase: corev1.PodPending},
		{name: "between restarts", phase: corev1.PodRunning, current: exit},
		{name: "previous exit", phase: corev1.PodFailed, last: exit},
		{name: "only sidecar", phase: corev1.PodFailed, gate: exit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			sid := domain.NewID("sesn")
			obj := readyPod(sid)
			p := fakeProvider(obj)
			before, err := p.ExistingInstanceID(ctx, sid)
			if err != nil || before == "" {
				t.Fatalf("initial identity %q: %v", before, err)
			}
			obj.Status.Phase = tc.phase
			obj.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: containerName, State: tc.current, LastTerminationState: tc.last}}
			obj.Status.InitContainerStatuses = []corev1.ContainerStatus{{Name: gateContainerName, State: tc.gate}}
			pods := p.client.cs.CoreV1().Pods("default")
			if _, err := pods.UpdateStatus(ctx, obj, metav1.UpdateOptions{}); err != nil {
				t.Fatal(err)
			}
			got, err := p.ExistingInstanceID(ctx, sid)
			if tc.lost {
				if got != "" || !errors.Is(err, sandbox.ErrNotFound) {
					t.Errorf("returned lost workspace %q: %v", got, err)
				}
			} else if got != before || err != nil {
				t.Errorf("lost possibly recoverable workspace %q: %v", got, err)
			}
			if pod, err := pods.Get(ctx, obj.Name, metav1.GetOptions{}); err != nil || pod.UID != obj.UID {
				t.Fatal("inspection changed the pod")
			}
		})
	}
}

func TestProvisionAfterWorkspaceExit(t *testing.T) {
	for _, tc := range []struct {
		name              string
		hadGate, wantGate bool
	}{
		{name: "ungated"},
		{name: "enable gate", wantGate: true},
		{name: "remove gate", hadGate: true},
		{name: "keep gate", hadGate: true, wantGate: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			p, m, spec, obj := refusedPodFixture(t)
			if !tc.hadGate {
				obj = readyPod(spec.SessionID)
			}
			if !tc.wantGate {
				spec.Gate = nil
			}
			spec.GateTokenRetirer = m
			obj.UID = "ended"
			obj.Status.Phase = corev1.PodFailed
			obj.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: containerName, State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 137}}}}
			pods := p.client.cs.CoreV1().Pods("default")
			if _, err := pods.Create(ctx, obj, metav1.CreateOptions{}); err != nil {
				t.Fatal(err)
			}
			markPodsReadyOnCreate(p)
			deletes := 0
			p.client.cs.(*fake.Clientset).PrependReactor("delete", "pods", func(a k8stesting.Action) (bool, runtime.Object, error) {
				deletes++
				guard := a.(k8stesting.DeleteAction).GetDeleteOptions().Preconditions
				if guard == nil || guard.UID == nil || *guard.UID != obj.UID {
					t.Fatal("deletion was not pinned to the finished pod")
				}
				if tc.hadGate && !slices.Equal(m.retired, []string{"gtk_refused"}) {
					t.Fatal("deleted before retiring the old gate token")
				}
				return false, nil, nil
			})
			sb, err := p.Provision(ctx, spec)
			// Gated adoption reports a readiness failure before the next
			// claim can use the name. It must have retired this exact Pod.
			if tc.hadGate && tc.wantGate && err != nil && sb == nil && deletes == 1 {
				sb, err = p.Provision(ctx, spec)
			}
			if err != nil || sb == nil || sb.InstanceID() == "k8s:ended" || deletes != 1 {
				t.Fatalf("replacement %v, deletes=%d: %v", sb, deletes, err)
			}
			again, err := p.Provision(ctx, spec)
			if err != nil || again == nil || again.InstanceID() != sb.InstanceID() || deletes != 1 || len(m.revoked) != 0 || (!tc.hadGate && len(m.retired) != 0) {
				t.Fatalf("repeated replacement or revoked a successor: %v", err)
			}
		})
	}
}

func TestFinishedPodCleanupRequiresIdentity(t *testing.T) {
	for _, fault := range []string{"read", "uid", "not terminal", "owner", "guard", "shape", "missing token", "no revoker", "retire error"} {
		t.Run(fault, func(t *testing.T) {
			ctx := t.Context()
			p, m, spec, obj := refusedPodFixture(t)
			obj.Status.Phase = corev1.PodFailed
			spec.Gate = nil
			spec.GateTokenRetirer = m
			if fault == "no revoker" {
				spec.GateTokenRetirer = nil
			}
			if fault == "retire error" {
				m.retireErr = errors.New("store unavailable")
			}
			if fault == "missing token" {
				for i := range obj.Spec.InitContainers {
					if obj.Spec.InitContainers[i].Name == gateContainerName {
						obj.Spec.InitContainers[i].Env = nil
					}
				}
			}
			if _, err := p.client.cs.CoreV1().Pods("default").Create(ctx, obj, metav1.CreateOptions{}); err != nil {
				t.Fatal(err)
			}
			cs := p.client.cs.(*fake.Clientset)
			cs.ClearActions()
			reads := 0
			cs.PrependReactor("get", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
				reads++
				if reads != 2 {
					return false, nil, nil
				}
				current := obj.DeepCopy()
				switch fault {
				case "read":
					return true, nil, errors.New("cannot confirm termination")
				case "uid":
					current.UID = "successor"
				case "not terminal":
					current.Status.Phase = corev1.PodRunning
				case "owner":
					current.Labels[sessionLabel] = "foreign"
				case "guard":
					current.Spec.Containers[0].StartupProbe = nil
				case "shape":
					current.Spec.InitContainers = nil
				}
				return true, current, nil
			})
			if sb, err := p.Provision(ctx, spec); err == nil || sb != nil || reads != 2 {
				t.Fatalf("admission %v, reads=%d: %v", sb, reads, err)
			}
			for _, a := range cs.Actions() {
				if a.GetVerb() != "get" {
					t.Fatalf("unexpected action %s", a.GetVerb())
				}
			}
			wantRetired := 0
			if fault == "retire error" {
				wantRetired = 1
			}
			if len(m.retired) != wantRetired || len(m.revoked) != 0 || m.generated != 0 {
				t.Fatalf("unexpected token changes retired=%d revoked=%d generated=%d", len(m.retired), len(m.revoked), m.generated)
			}
		})
	}
}

func TestDestroyConfirmsUIDConflict(t *testing.T) {
	for _, after := range []string{"replaced", "gone", "same", "no uid", "get error"} {
		t.Run(after, func(t *testing.T) {
			ctx := t.Context()
			obj := readyPod(domain.NewID("sesn"))
			obj.UID = "original"
			p := fakeProvider(obj)
			sb := &pod{client: p.client, name: obj.Name, uid: obj.UID}
			cs := p.client.cs.(*fake.Clientset)
			conflict := apierrors.NewConflict(corev1.Resource("pods"), obj.Name, errors.New("conflict"))
			readErr := errors.New("failed to check identity")
			deletes, reads := 0, 0
			cs.PrependReactor("delete", "pods", func(a k8stesting.Action) (bool, runtime.Object, error) {
				deletes++
				guard := a.(k8stesting.DeleteAction).GetDeleteOptions().Preconditions
				if guard == nil || guard.UID == nil || *guard.UID != "original" {
					t.Fatal("delete did not pin original UID")
				}
				return true, nil, conflict
			})
			cs.PrependReactor("get", "pods", func(a k8stesting.Action) (bool, runtime.Object, error) {
				reads++
				if a.(k8stesting.GetAction).GetName() != obj.Name {
					t.Fatal("read a different name")
				}
				current := obj.DeepCopy()
				switch after {
				case "replaced":
					current.UID = "successor"
				case "gone":
					return true, nil, apierrors.NewNotFound(corev1.Resource("pods"), obj.Name)
				case "get error":
					return true, nil, readErr
				case "no uid":
					current.UID = ""
				}
				return true, current, nil
			})
			err := sb.Destroy(ctx)
			gone := after == "replaced" || after == "gone"
			if (err == nil) != gone || reads != 1 || deletes != 1 || !gone && !errors.Is(err, conflict) || after == "get error" && !errors.Is(err, readErr) {
				t.Errorf("delete=%d confirm=%d: %v", deletes, reads, err)
			}
		})
	}
}
