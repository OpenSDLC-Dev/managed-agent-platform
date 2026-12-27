// This file is the gate-fixture support for backends (and binaries) that test
// against the real egress-gate image. The pieces are exported separately —
// image build, host address, stand-in controlplane — because cmd/gate's own
// real-firewall test composes them differently from the Docker provider's
// contract harness.

package sandboxtest

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/dockertest"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/gateconfig"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sandbox"
)

// GateImageTag is the tag BuildGateImage builds the repo's gate image under.
const GateImageTag = "map-gate:sandboxtest"

var (
	gateImageOnce sync.Once
	gateImageErr  error
)

// BuildGateImage builds the repo's gate image (docker build --target gate)
// once per test process and returns its tag. A build failure is a hard test
// failure — the repo convention for a missing daemon, not a skip.
func BuildGateImage(t testing.TB) string {
	t.Helper()
	gateImageOnce.Do(func() {
		_, file, _, ok := runtime.Caller(0)
		if !ok {
			gateImageErr = fmt.Errorf("cannot locate the repo root")
			return
		}
		root := filepath.Join(filepath.Dir(file), "..", "..", "..")
		out, err := dockertest.CLI(context.Background(), "build", "--target", "gate", "-t", GateImageTag, root).CombinedOutput()
		if err != nil {
			gateImageErr = fmt.Errorf("docker build --target gate: %v\n%s", err, out)
		}
	})
	if gateImageErr != nil {
		t.Fatal(gateImageErr)
	}
	return GateImageTag
}

// DockerHostAddr returns an address of the test host reachable from a
// container on Docker's default bridge network: host.docker.internal under
// Docker Desktop for Mac, this host's own routable address under Docker
// Desktop on Windows/WSL, and the bridge gateway IP when the daemon shares
// this process's network namespace. MAP_DOCKER_HOST_ADDR overrides all three,
// as MAP_K8S_HOST_ADDR does for the Kubernetes harness. Listeners meant to be
// reached this way must bind all interfaces, not loopback.
func DockerHostAddr(t testing.TB) string {
	t.Helper()
	if addr := os.Getenv("MAP_DOCKER_HOST_ADDR"); addr != "" {
		return addr
	}
	if runtime.GOOS == "darwin" {
		return "host.docker.internal"
	}
	if DockerDesktop(t) {
		// Desktop on Windows: the daemon is a VM of its own, so the bridge
		// gateway belongs to a namespace this process is not in. Desktop's
		// host.docker.internal does reach this host from a container, but it is
		// not one address — it carries both families, and which of them a lookup
		// even sees differs by lookup (getent ahosts answers IPv4 here, getent
		// hosts answers IPv6, ahostsv6 answers nothing). A dial walks them in
		// turn, yet reports only the last attempt's error, so a failure anywhere
		// in the chain is described by whichever address happened to be tried
		// last. An address resolved here is one address, and a failure through
		// it says what actually happened.
		return outboundAddr(t)
	}
	out, err := dockertest.CLI(context.Background(), "network", "inspect", "bridge",
		"--format", "{{(index .IPAM.Config 0).Gateway}}").Output()
	if err != nil {
		t.Fatalf("docker network inspect bridge: %v", err)
	}
	addr := strings.TrimSpace(string(out))
	if addr == "" {
		t.Fatal("docker bridge network reports no gateway")
	}
	return addr
}

// DockerDesktop reports whether the daemon under test is Docker Desktop, which
// runs the engine inside its own VM. That — not GOOS — is what decides how a
// container addresses the test process. On macOS the two agree, which is why a
// compile-time check served; under WSL they part company, because the test
// binary is GOOS=linux while the daemon is still a Desktop VM, so the bridge
// gateway names a namespace this process is not in and nothing answers there.
// A daemon that cannot be asked is treated as sharing this namespace: that is
// the pre-existing behaviour, and the caller's own error is the better one.
func DockerDesktop(t testing.TB) bool {
	t.Helper()
	out, err := dockertest.CLI(context.Background(), "info", "--format", "{{.OperatingSystem}}").Output()
	if err != nil {
		return false
	}
	return strings.Contains(string(out), "Docker Desktop")
}

// outboundAddr is this host's IPv4 address on the route out — the one a
// container in another namespace can address it by. The UDP "dial" sends
// nothing; it only asks the kernel which local address that route would use,
// so it needs no reachable destination. A source-address heuristic, not a
// reachability proof: a VPN or a host with several default routes can pick an
// address the VM cannot reach. The rows then fail loudly rather than passing
// for the wrong reason — the gate rows poll for a proxied 200 and the firewall
// test asserts a gate-uid dial succeeds — and MAP_DOCKER_HOST_ADDR is the way
// out.
func outboundAddr(t testing.TB) string {
	t.Helper()
	c, err := net.Dial("udp4", "192.0.2.1:9")
	if err != nil {
		t.Fatalf("no outbound route to address this host by: %v", err)
	}
	defer func() { _ = c.Close() }()
	return c.LocalAddr().(*net.UDPAddr).IP.String()
}

// GateStub is a stand-in controlplane and egress origin on one host listener:
// it serves the gate's config fetch (gateconfig.Path, bearer-authenticated
// with Token) and an /echo endpoint reflecting the Authorization header and
// body that egress delivered to the origin. Only limited mode has a credential
// and an allowlist. Unrestricted models an environment without a vault.
type GateStub struct {
	// Addr is host:port reachable from a container on the default bridge.
	Addr        string
	Token       string
	Placeholder string
	Secret      string
}

// StartGateStub starts the stub addressed for a container on the default
// bridge, cleaned up with the test.
func StartGateStub(t *testing.T, mode domain.NetworkingType) *GateStub {
	t.Helper()
	return StartGateStubAt(t, DockerHostAddr(t), mode)
}

// StartGateStubAt starts the stub with an explicit host address — the one the
// backend under test's containers can reach the test host at (the Docker
// bridge gateway, a kind network gateway, ...). The listener always binds
// 0.0.0.0; hostAddr only decides how the served config and the fixture name it.
func StartGateStubAt(t testing.TB, hostAddr string, mode domain.NetworkingType) *GateStub {
	t.Helper()
	// The direct and proxied probes must dial the same IP even where the
	// sandbox has no DNS. Only the gate could resolve Docker Desktop's alias.
	if hostAddr == "host.docker.internal" {
		hostAddr = outboundAddr(t)
	}
	if net.ParseIP(hostAddr) == nil {
		t.Fatalf("use a numeric MAP_DOCKER_HOST_ADDR or MAP_K8S_HOST_ADDR for the gate probe, got %q", hostAddr)
	}
	ln, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatalf("gate stub listen: %v", err)
	}
	s := &GateStub{
		Addr:        net.JoinHostPort(hostAddr, strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)),
		Token:       stubToken,
		Placeholder: "vltph_sandboxtest",
		Secret:      "sandboxtest-secret-value",
	}
	cfg := gateconfig.Config{Networking: domain.Networking{Type: mode}}
	switch mode {
	case domain.NetLimited:
		cfg.Networking.AllowedHosts = []string{hostAddr}
		cfg.Credentials = []gateconfig.Credential{{
			CredentialID:      "vcrd_sandboxtest",
			Placeholder:       s.Placeholder,
			Secret:            s.Secret,
			Networking:        gateconfig.CredentialNetworking{Type: mode, AllowedHosts: []string{hostAddr}},
			InjectionLocation: gateconfig.InjectionLocation{Header: true, Body: true},
		}}
	case domain.NetUnrestricted:
	default:
		_ = ln.Close()
		t.Fatalf("unknown gate fixture mode %q", mode)
	}
	mux := http.NewServeMux()
	mux.HandleFunc(gateconfig.Path, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+s.Token {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(cfg)
	})
	mux.HandleFunc("/echo", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		fmt.Fprintf(w, "authorization=%s\nbody=%s\n", r.Header.Get("Authorization"), body)
	})
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return s
}

// Minter returns a GateTokenMinter minting the stub's fixed token; Persist is
// a no-op — the stub itself is the token's verifier.
func (s *GateStub) Minter() sandbox.GateTokenMinter { return stubMinter{token: s.Token} }

const stubToken = "gtk_sandboxtest"

// GateStubRevoker uses the same fixed token as the contract server.
func GateStubRevoker() sandbox.GateTokenRevoker              { return stubMinter{token: stubToken} }
func (m stubMinter) Revoke(context.Context, domain.ID) error { return nil }

type stubMinter struct{ token string }

func (m stubMinter) GateTokenState(_ context.Context, _ domain.ID, token string) (domain.GateTokenState, error) {
	if token == m.token {
		return domain.GateTokenActive, nil
	}
	return domain.GateTokenUnpersisted, nil
}
func (m stubMinter) Generate() string                                         { return m.token }
func (m stubMinter) Persist(context.Context, domain.ID, string) error         { return nil }
func (m stubMinter) RevokeIfCurrent(context.Context, domain.ID, string) error { return nil }
