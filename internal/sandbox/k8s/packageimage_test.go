package k8s

import (
	"context"
	"errors"
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sandbox"
)

func TestPackageImageProvision(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		gate                     bool
		reason                   string
		retireError, deleteError bool
		want                     []string
	}{
		{"available", true, "", false, false, []string{"prepared"}},
		{"ungated miss", false, "ErrImagePull", false, false, []string{"prepared", "base"}},
		{"gated miss", true, "ImagePullBackOff", false, false, []string{"prepared", "base"}},
		{"gated revoke failed", true, "ErrImagePull", true, false, []string{"prepared"}},
		{"pod changed", true, "ErrImagePull", false, true, []string{"prepared"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := fakeProvider()
			m := &mintRecorder{}
			spec := sandbox.Spec{SessionID: domain.NewID(domain.PrefixSession), Image: "base", PackageImage: "prepared", Networking: domain.Networking{Type: domain.NetLimited}}
			spec.StartPackageImage = func(context.Context) (string, error) { return "pending", nil }
			block := errors.New("blocked")
			if tc.gate {
				spec.Gate = gateSpecFixture(m)
			}
			if tc.retireError {
				m.retireErr = block
			}
			cs := p.client.cs.(*fake.Clientset)
			var images []string
			cs.PrependReactor("create", "pods", func(a k8stesting.Action) (bool, runtime.Object, error) {
				pod := a.(k8stesting.CreateAction).GetObject().(*corev1.Pod)
				image := sandboxContainer(pod).Image
				if got := pod.Labels[sandbox.PackageImageLabel]; (image == "prepared") != (got == "pending") {
					t.Fatalf("incorrect intent %q for %s", got, image)
				}
				images = append(images, image)
				if hasNetSetup(pod) != !tc.gate || hasGateSidecar(pod) != tc.gate {
					t.Fatal("lost the sandbox network policy")
				}
				pod.UID = types.UID("pod-" + image)
				pod.ResourceVersion = "15"
				pod.Status = corev1.PodStatus{
					Phase:                 corev1.PodRunning,
					ContainerStatuses:     []corev1.ContainerStatus{{Name: containerName, Ready: true}},
					InitContainerStatuses: []corev1.ContainerStatus{{Name: gateContainerName, Ready: true}},
				}
				if image == "prepared" && tc.reason != "" {
					pod.Status.Phase = corev1.PodPending
					pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: containerName, State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: tc.reason}}}}
				}
				return false, nil, nil
			})
			cs.PrependReactor("delete", "pods", func(a k8stesting.Action) (bool, runtime.Object, error) {
				guard := a.(k8stesting.DeleteAction).GetDeleteOptions().Preconditions
				if guard == nil || guard.UID == nil || *guard.UID != "pod-prepared" || guard.ResourceVersion == nil || *guard.ResourceVersion != "15" {
					t.Fatal("unprotected fallback delete")
				}
				if tc.gate && !slices.Equal(m.retired, m.persisted) {
					t.Fatal("gate token still live at delete")
				}
				if tc.deleteError {
					return true, nil, block
				}
				return false, nil, nil
			})
			sb, err := p.Provision(t.Context(), spec)
			if !slices.Equal(images, tc.want) {
				t.Fatalf("attempts %v want %v, error %v", images, tc.want, err)
			}
			if tc.retireError || tc.deleteError {
				if !errors.Is(err, block) || sb != nil {
					t.Fatalf("unexpected fallback: %v", err)
				}
				return
			}
			if err != nil || sb.Image() != tc.want[len(tc.want)-1] {
				t.Fatalf("wrong provisioned image: %v", err)
			}
			if got := sb.(sandbox.PreparedInstance).PackageImageIntent(); (sb.Image() == "prepared") != (got == "pending") {
				t.Fatalf("incorrect observed intent %q for %s", got, sb.Image())
			}
			again, err := p.Provision(t.Context(), spec)
			if err != nil || again.Image() != sb.Image() || again.InstanceID() != sb.InstanceID() || !slices.Equal(images, tc.want) {
				t.Fatalf("replaced workspace: %v", err)
			}
			if tc.gate && (m.generated != len(images) || len(m.persisted) != len(images) || len(m.retired) != len(images)-1) {
				t.Fatal("wrong number of gate token operations")
			}
		})
	}
}

func TestFailedPackagePullOnlyBeforeFirstStart(t *testing.T) {
	pod := readyPod(domain.NewID(domain.PrefixSession))
	pod.Status.Phase = corev1.PodPending
	image := sandboxContainer(pod).Image
	wait := &corev1.ContainerStateWaiting{Reason: "ErrImagePull"}
	cs := corev1.ContainerStatus{Name: containerName, State: corev1.ContainerState{Waiting: wait}}
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{cs}
	if !failedPackagePull(pod, image) || failedPackagePull(pod, "other") || failedPackagePull(pod, "") {
		t.Fatal("incorrect pull identity")
	}
	for name, change := range map[string]func(*corev1.ContainerStatus){
		"gate":       func(c *corev1.ContainerStatus) { c.Name = gateContainerName },
		"restarted":  func(c *corev1.ContainerStatus) { c.RestartCount++ },
		"identified": func(c *corev1.ContainerStatus) { c.ContainerID = "existing" },
		"running":    func(c *corev1.ContainerStatus) { c.Ready = true },
		"finished": func(c *corev1.ContainerStatus) {
			c.LastTerminationState.Terminated = &corev1.ContainerStateTerminated{}
		},
		"application failure": func(c *corev1.ContainerStatus) {
			c.State.Waiting = &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}
		},
	} {
		cur := cs
		change(&cur)
		pod.Status.ContainerStatuses = []corev1.ContainerStatus{cur}
		if failedPackagePull(pod, image) {
			t.Errorf("accepted %s", name)
		}
	}
}

// A second executor may pull the intended image while the first is
// falling back to the base. Losing the create must preserve the winner.
func TestPackageImageFallbackRace(t *testing.T) {
	for _, winner := range []string{"base", "prepared", "other"} {
		t.Run(winner, func(t *testing.T) {
			p := fakeProvider()
			cs := p.client.cs.(*fake.Clientset)
			spec := sandbox.Spec{SessionID: domain.NewID(domain.PrefixSession), Image: "base", PackageImage: "prepared"}
			other := readyFromSpec(p, sandbox.DefaultWorkdir, spec)
			sandboxContainer(other).Image = winner
			var attempts []string
			cs.PrependReactor("create", "pods", func(a k8stesting.Action) (bool, runtime.Object, error) {
				pod := a.(k8stesting.CreateAction).GetObject().(*corev1.Pod)
				attempts = append(attempts, sandboxContainer(pod).Image)
				if len(attempts) == 1 {
					pod.UID, pod.ResourceVersion = "first", "1"
					pod.Status.Phase = corev1.PodPending
					wait := &corev1.ContainerStateWaiting{Reason: "ErrImagePull"}
					pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: containerName, State: corev1.ContainerState{Waiting: wait}}}
					return false, nil, nil
				}
				// Let the normal fake client create return AlreadyExists.
				if err := cs.Tracker().Create(a.GetResource(), other, a.GetNamespace()); err != nil {
					t.Fatal(err)
				}
				return false, nil, nil
			})
			sb, err := p.Provision(t.Context(), spec)
			if !slices.Equal(attempts, []string{"prepared", "base"}) {
				t.Fatalf("unexpected attempts %v, err %v", attempts, err)
			}
			if winner == "other" {
				if sb != nil || !errors.Is(err, sandbox.ErrSpecMismatch) {
					t.Fatalf("adopted unrelated pod: %v", err)
				}
			} else if err != nil || sb.Image() != winner || sb.InstanceID() != "k8s:"+string(other.UID) {
				t.Fatalf("wrong race winner: %v", err)
			}
			if id, err := p.ExistingInstanceID(t.Context(), spec.SessionID); err != nil || id != "k8s:"+string(other.UID) {
				t.Fatalf("lost winner: %s, %v", id, err)
			}
		})
	}
}

// The API server returns the admitted pod. Use its observed identity and
// image, even if they differ from the original create request.
func TestPackagePodAdmission(t *testing.T) {
	for _, tc := range []struct {
		name   string
		gated  bool
		change func(*corev1.Pod)
		want   string
	}{
		{"base", false, func(p *corev1.Pod) { sandboxContainer(p).Image = "base" }, "base"},
		{"other image", false, func(p *corev1.Pod) { sandboxContainer(p).Image = "other" }, ""},
		{"other session", false, func(p *corev1.Pod) { p.Labels[sessionLabel] = "sesn_other" }, ""},
		{"gated base", true, func(p *corev1.Pod) { sandboxContainer(p).Image = "base" }, "base"},
		{"gated other image", true, func(p *corev1.Pod) { sandboxContainer(p).Image = "other" }, ""},
		{"gated other session", true, func(p *corev1.Pod) { p.Labels[sessionLabel] = "sesn_other" }, ""},
		{"lost gate", true, func(p *corev1.Pod) { p.Spec.InitContainers = nil }, ""},
		{"lost guard", true, func(p *corev1.Pod) { p.Spec.Volumes = nil }, ""},
		{"lost credential", true, func(p *corev1.Pod) { p.Spec.InitContainers[0].Env = nil }, ""},
		{"changed credential", true, func(p *corev1.Pod) {
			p.Spec.InitContainers[0].Env = []corev1.EnvVar{{Name: "GATE_TOKEN", Value: "different"}}
		}, ""},
		{"duplicate credential", true, func(p *corev1.Pod) {
			c := &p.Spec.InitContainers[0]
			// Repeating the right value must still fail, independent of
			// whether the first or last occurrence would otherwise win.
			for _, env := range c.Env {
				if env.Name == "GATE_TOKEN" {
					c.Env = append(c.Env, env)
					return
				}
			}
		}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := fakeProvider()
			spec := sandbox.Spec{SessionID: domain.NewID(domain.PrefixSession), Image: "base", PackageImage: "prepared"}
			m := &mintRecorder{}
			if tc.gated {
				spec.Gate = gateSpecFixture(m)
			}
			cs := p.client.cs.(*fake.Clientset)
			cs.PrependReactor("create", "pods", func(a k8stesting.Action) (bool, runtime.Object, error) {
				pod := a.(k8stesting.CreateAction).GetObject().(*corev1.Pod)
				pod.UID = "admitted"
				pod.Status = readyPod(spec.SessionID).Status
				if tc.gated {
					pod.Status.InitContainerStatuses = []corev1.ContainerStatus{{Name: gateContainerName, Ready: true}}
				}
				tc.change(pod)
				return false, nil, nil
			})
			sb, err := p.Provision(t.Context(), spec)
			if tc.want == "" {
				if err == nil || sb != nil || len(m.persisted) != 0 {
					t.Fatalf("accepted changed pod or activated token: %v", err)
				}
				return
			}
			if err != nil || sb.Image() != tc.want || (tc.gated && len(m.persisted) != 1) {
				t.Fatalf("lost admission result: %v", err)
			}
		})
	}
}

func TestPackageImageRetiredPod(t *testing.T) {
	s := sandbox.Spec{SessionID: domain.NewID(domain.PrefixSession), Image: "base", PackageImage: "retired"}
	pod := readyFromSpec(fakeProvider(), sandbox.DefaultWorkdir, s)
	p := fakeProvider(pod)
	s.PreviousPackageImage = sandbox.InstanceImage{InstanceID: "k8s:" + string(pod.UID), Image: s.PackageImage}
	s.PackageImage = "replacement"
	sb, err := p.Provision(t.Context(), s)
	if err != nil || sb.InstanceID() != s.PreviousPackageImage.InstanceID || sb.Image() != "retired" {
		t.Fatalf("adopting a retired mapping: %v", err)
	}
	s.PreviousPackageImage.InstanceID = "k8s:other"
	if _, err := p.Provision(t.Context(), s); !errors.Is(err, sandbox.ErrSpecMismatch) {
		t.Fatalf("wrong pod UID: %v", err)
	}
}

func TestPackageImagePending(t *testing.T) {
	s := sandbox.Spec{SessionID: domain.NewID(domain.PrefixSession), Image: "base", PackageImage: "retired"}
	pod := readyFromSpec(fakeProvider(), sandbox.DefaultWorkdir, s)
	pod.Labels[sandbox.PackageImageLabel] = "first"
	p := fakeProvider(pod)
	s.PackageImage = ""
	s.PendingPackageImages = map[string]string{"first": "retired"}
	sb, err := p.Provision(t.Context(), s)
	if err != nil || sb.InstanceID() != "k8s:"+string(pod.UID) || sb.(sandbox.PreparedInstance).PackageImageIntent() != "first" {
		t.Fatalf("matching selection: %v", err)
	}
	s.PendingPackageImages = map[string]string{"other": "retired"}
	if _, err := p.Provision(t.Context(), s); !errors.Is(err, sandbox.ErrSpecMismatch) {
		t.Fatalf("mismatched selection: %v", err)
	}
}
