package k8s_test

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sandbox"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sandbox/k8s"
)

// Each sample pairs a fresh session's Provision with a second call for
// that session. Image staging, the workspace check and teardown are untimed.
// Use -benchtime=1x -count=5 for individual paired observations.
func BenchmarkK8sProvision(b *testing.B) {
	for _, tc := range []struct {
		name string
		mode domain.NetworkingType
		gate bool
	}{
		{"unrestricted", domain.NetUnrestricted, false},
		{"unrestricted-gated", domain.NetUnrestricted, true},
		{"limited", domain.NetLimited, true},
	} {
		b.Run(tc.name, func(b *testing.B) {
			spec := sandbox.Spec{Image: testImage, Workdir: "/workspace", Networking: domain.Networking{Type: tc.mode}}
			if tc.gate {
				spec.Gate = gateFixture(b, tc.mode).Spec
			}
			var create, reuse time.Duration
			for b.Loop() {
				b.StopTimer()
				first, second := measureProvision(b, spec)
				create += first
				reuse += second
				b.StartTimer()
			}
			b.ReportMetric(float64(create.Nanoseconds())/float64(b.N), "ns/create")
			b.ReportMetric(float64(reuse.Nanoseconds())/float64(b.N), "ns/reuse")
		})
	}
}

func measureProvision(b *testing.B, spec sandbox.Spec) (time.Duration, time.Duration) {
	b.Helper()
	ctx, cancel := context.WithTimeout(b.Context(), 2*time.Minute)
	defer cancel()
	// Give each pair its own client so earlier samples and untimed cleanup
	// cannot consume its API request budget. Both calls use the same provider.
	p, err := k8s.New(k8s.Config{Context: os.Getenv("MAP_K8S_CONTEXT"), Namespace: os.Getenv("MAP_K8S_NAMESPACE")})
	if err != nil {
		b.Fatal(err)
	}
	spec.SessionID = domain.NewID("sesn")
	if _, err := p.ExistingInstanceID(ctx, spec.SessionID); !errors.Is(err, sandbox.ErrNotFound) {
		b.Fatalf("fresh session already present or lookup failed: %v", err)
	}
	// Retire the fresh session even when creation succeeded but the
	// reply was lost. Wait for deletion outside the measured interval.
	defer func() {
		cleanup, stop := context.WithTimeout(context.Background(), 30*time.Second)
		defer stop()
		if err := p.Reap(cleanup, spec.SessionID); err != nil {
			b.Error(err)
		}
	}()
	b.StartTimer()
	start := time.Now()
	first, err := p.Provision(ctx, spec)
	create := time.Since(start)
	b.StopTimer()
	if err != nil {
		b.Fatal(err)
	}
	const file = "/workspace/provision-marker"
	if err := first.WriteFile(ctx, file, []byte(spec.SessionID)); err != nil {
		b.Fatal(err)
	}
	b.StartTimer()
	start = time.Now()
	again, err := p.Provision(ctx, spec)
	reuse := time.Since(start)
	b.StopTimer()
	if err != nil {
		b.Fatal(err)
	}
	if first.InstanceID() == "" || again.InstanceID() != first.InstanceID() {
		b.Fatal("repeated provision replaced the pod")
	}
	data, err := again.ReadFile(ctx, file)
	if err != nil || string(data) != string(spec.SessionID) {
		b.Fatalf("session marker did not survive adoption: %v", err)
	}
	return create, reuse
}
