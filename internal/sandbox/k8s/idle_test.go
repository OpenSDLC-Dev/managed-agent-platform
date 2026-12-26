package k8s

import (
	"errors"
	"io"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/httpstream"
	"k8s.io/client-go/kubernetes/fake"
	typedcore "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/rest"
	k8stesting "k8s.io/client-go/testing"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/gaterun/uidguard"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sandbox"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sandbox/sandboxtest"
)

// Use the normal pod tracker with the real exec transport over loopback.
type recoveryClient struct {
	*fake.Clientset
	exec rest.Interface
}

type recoveryCore struct {
	typedcore.CoreV1Interface
	exec rest.Interface
}

func (c recoveryClient) CoreV1() typedcore.CoreV1Interface {
	return recoveryCore{c.Clientset.CoreV1(), c.exec}
}
func (c recoveryCore) RESTClient() rest.Interface { return c.exec }

func gateRecoveryProvider(t *testing.T, answer func() string) *Provider {
	t.Helper()
	p, _ := startFakeKubeletSPDY(t, 5*time.Second, time.Second, func(w http.ResponseWriter, r *http.Request) {
		acceptSPDYExec(t, w, r, time.Second, func(s *spdyStreams, _ httpstream.Connection) {
			if len(s.argv) < 2 || s.argv[0] != uidguard.Path {
				t.Error("missing identity guard")
				s.finish(t, 1)
				return
			}
			argv := sandboxtest.Launched(s.argv[1:])
			if len(argv) != 5 || argv[4] != "map-idle" {
				t.Error("expected only an activity check")
				s.finish(t, 1)
				return
			}
			_, f, ok := sandboxtest.Unwrap(argv[3])
			if !ok {
				t.Error("unframed activity check")
				s.finish(t, 1)
				return
			}
			res := sandboxtest.Framed(f, sandbox.ExecResult{Stdout: answer()})
			_, _ = io.WriteString(s.stdout, res.Stdout)
			s.finish(t, 0)
		})
	})
	p.client.cs = recoveryClient{fake.NewClientset(), p.client.cs.CoreV1().RESTClient()}
	return p
}

func TestGateRecoveryProtectsAWriter(t *testing.T) {
	interrupted := errors.New("readiness unavailable")
	for _, tc := range []struct {
		name                      string
		answers                   []string
		changed, waitFailed, busy bool
	}{
		{name: "active at adoption", answers: []string{"busy"}, busy: true},
		{name: "active before deletion", answers: []string{"idle", "busy"}, waitFailed: true, busy: true},
		{name: "inconclusive before deletion", answers: []string{"idle", ""}, waitFailed: true},
		{name: "pod changed while checking", answers: []string{"idle", "idle"}, waitFailed: true, changed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var probes atomic.Int32
			p := gateRecoveryProvider(t, func() string {
				i := int(probes.Add(1)) - 1
				if i >= len(tc.answers) {
					t.Error("extra probe")
					return ""
				}
				return tc.answers[i]
			})
			m := &mintRecorder{}
			sid := domain.NewID("sesn")
			spec := sandbox.Spec{SessionID: sid, Image: "img", Networking: domain.Networking{Type: domain.NetLimited}, Gate: gateSpecFixture(m)}
			pod := p.podSpec(podName(sid), sandbox.DefaultWorkdir, spec, "gtk_existing")
			pod.UID, pod.ResourceVersion = "original", "1"
			pod.Status = corev1.PodStatus{
				Phase:                 corev1.PodRunning,
				ContainerStatuses:     []corev1.ContainerStatus{{Name: containerName, Ready: true}},
				InitContainerStatuses: []corev1.ContainerStatus{{Name: gateContainerName, Ready: false}},
			}
			pods := p.client.cs.CoreV1().Pods("default")
			if _, err := pods.Create(t.Context(), pod, metav1.CreateOptions{}); err != nil {
				t.Fatal(err)
			}

			// Fail the readiness poll after the first activity probe,
			// leaving the identity check before each command intact.
			failedPoll := false
			p.client.cs.(recoveryClient).PrependReactor("get", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
				if probes.Load() == 1 && !failedPoll {
					failedPoll = true
					return true, nil, interrupted
				}
				if probes.Load() == 2 && tc.changed {
					updated := pod.DeepCopy()
					updated.ResourceVersion = "2"
					return true, updated, nil
				}
				return false, nil, nil
			})
			_, err := p.Provision(t.Context(), spec)
			if err == nil || errors.Is(err, interrupted) != tc.waitFailed || errors.Is(err, sandbox.ErrSandboxBusy) != tc.busy {
				t.Errorf("adoption error: %v", err)
			}
			if int(probes.Load()) != len(tc.answers) {
				t.Errorf("observations %d, want %d", probes.Load(), len(tc.answers))
			}
			kept, err := pods.List(t.Context(), metav1.ListOptions{})
			if err != nil || len(kept.Items) != 1 || kept.Items[0].UID != pod.UID || len(m.retired) != 0 {
				t.Fatalf("retired an active sandbox: list %v, retirements %d", err, len(m.retired))
			}
		})
	}
}
