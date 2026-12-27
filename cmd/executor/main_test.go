package main

import (
	"bytes"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sandbox/backend"
)

func TestBackendCommandRequiresExplicitSwitch(t *testing.T) {
	t.Setenv("DATABASE_URL", "")
	for _, s := range []string{
		"", "status", "backend", "backend status extra", "backend switch",
		"backend switch --from old", "backend switch --to new",
		"backend switch --from old --from new", "backend switch --from old --to old",
		"backend switch --from old --to new --force", "backend switch --from  --to new",
	} {
		var out bytes.Buffer
		if err := backendCommand(t.Context(), strings.Split(s, " "), &out); !errors.Is(err, errBackendUsage) || out.Len() != 0 {
			t.Errorf("invalid %q returned %q, %v", s, out.String(), err)
		}
	}
	for _, s := range []string{"backend status", "backend switch --from docker:old --to k8s:boxes:new"} {
		var out bytes.Buffer
		if err := backendCommand(t.Context(), strings.Fields(s), &out); err == nil || !strings.Contains(err.Error(), "DATABASE_URL is required") || out.Len() != 0 {
			t.Errorf("%q did not require a database: %q, %v", s, out.String(), err)
		}
	}
}

// The third allowed-hosts list goes through the front end the two API lists
// share, and alone still converts a Unicode name to its A-label (plan 43, #609).
// The API lists refuse one, as the reference does (#614).
func TestSplitDomainsStoresTheALabel(t *testing.T) {
	got, err := splitDomains("b\u00fccher.example, *.B\u00dcCHER.example ,API.example.com")
	if err != nil {
		t.Fatalf("splitDomains: %v", err)
	}
	want := []string{"xn--bcher-kva.example", "*.xn--bcher-kva.example", "API.example.com"}
	if len(got) != len(want) {
		t.Fatalf("splitDomains = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("splitDomains[%d] = %q, want %q", i, got[i], want[i])
		}
	}
	if _, err := splitDomains("\u00e4-.example"); err == nil {
		t.Error("a Unicode name IDNA refuses must still fail startup")
	}
}

// The deployed executor must reject an incomplete gate before opening the
// database, for either backend. An invalid DSN prevents any real connection.
func TestExecutorRequiresGate(t *testing.T) {
	const image, url = "registry.example/gate:1", "http://controlplane:8080"
	t.Setenv("DATABASE_URL", "postgres://%")
	t.Setenv("EXECUTOR_GATE_IMAGE", image)
	t.Setenv("CONTROLPLANE_URL", url)
	if err := run(t.Context()); err == nil || !strings.Contains(err.Error(), "parse dsn") {
		t.Fatalf("complete configuration should reach the database, got %v", err)
	}
	for _, tc := range []struct{ name, image, url, missing string }{
		{"both absent", "", "", "EXECUTOR_GATE_IMAGE"},
		{"image absent", "", url, "EXECUTOR_GATE_IMAGE"},
		{"url absent", image, "", "CONTROLPLANE_URL"},
		{"blank image", " \t", url, "EXECUTOR_GATE_IMAGE"},
		{"blank url", image, " \t", "CONTROLPLANE_URL"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("EXECUTOR_GATE_IMAGE", tc.image)
			t.Setenv("CONTROLPLANE_URL", tc.url)
			err := run(t.Context())
			if err == nil || !strings.Contains(err.Error(), tc.missing+" is required") {
				t.Fatalf("startup error = %v, want missing %s", err, tc.missing)
			}
		})
	}
}

func TestExecutorPackageImageSettings(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://%")
	t.Setenv("EXECUTOR_GATE_IMAGE", "registry.example/gate:1")
	t.Setenv("CONTROLPLANE_URL", "http://controlplane:8080")
	key := strings.Repeat("a", 64)
	base := "acme/base@sha256:" + strings.Repeat("b", 64)
	image := "acme/ready@sha256:" + strings.Repeat("c", 64)
	for _, tc := range []struct{ base, images, want string }{
		{"debian:stable-slim", "", "parse dsn"},
		{"debian:stable-slim", key + "=" + image, "EXECUTOR_IMAGE"},
		{base, key + "=acme/ready:latest", "EXECUTOR_PACKAGE_IMAGES"},
		{base, key + "=" + image, "parse dsn"},
	} {
		t.Setenv("EXECUTOR_IMAGE", tc.base)
		t.Setenv("EXECUTOR_PACKAGE_IMAGES", tc.images)
		if err := run(t.Context()); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("startup = %v, want %s", err, tc.want)
		}
	}
}

func TestExecutorGateNetworkSettings(t *testing.T) {
	id := strings.Repeat("a", 64)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.Path != "/networks/bridge" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"Id":"` + id + `","Driver":"bridge","Name":"bridge","Containers":{}}`))
	}))
	defer server.Close()
	for _, tc := range []struct{ membership, pin, want string }{
		{"", "", ""}, {"false", id, ""}, {"true", "", "attached"}, {"", "another", "SANDBOX_DOCKER_GATE_NETWORK_ID"}, {"invalid", "", "SANDBOX_DOCKER_GATE_REQUIRE_MEMBER"},
	} {
		t.Setenv("SANDBOX_DOCKER_GATE_REQUIRE_MEMBER", tc.membership)
		t.Setenv("SANDBOX_DOCKER_GATE_NETWORK_ID", tc.pin)
		p, err := backend.New(backend.Config{DockerHost: "tcp://" + strings.TrimPrefix(server.URL, "http://")})
		if err != nil {
			t.Fatal(err)
		}
		err = checkGateNetwork(t.Context(), p)
		if (err == nil) != (tc.want == "") || err != nil && !strings.Contains(err.Error(), tc.want) {
			t.Errorf("membership %q pin %q: %v, want %q", tc.membership, tc.pin, err, tc.want)
		}
	}
	// The non-Docker control must work without a developer kubeconfig.
	kubeconfig := filepath.Join(t.TempDir(), "kubeconfig")
	if err := os.WriteFile(kubeconfig, []byte(`apiVersion: v1
kind: Config
clusters: [{name: test, cluster: {server: "http://127.0.0.1:1"}}]
contexts: [{name: test, context: {cluster: test}}]
current-context: test
`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SANDBOX_DOCKER_GATE_REQUIRE_MEMBER", "invalid")
	k, err := backend.New(backend.Config{Backend: "k8s", K8sKubeconfig: kubeconfig})
	if err != nil {
		t.Fatal(err)
	}
	if err := checkGateNetwork(t.Context(), k); err != nil {
		t.Fatalf("Docker settings affected Kubernetes: %v", err)
	}
}
