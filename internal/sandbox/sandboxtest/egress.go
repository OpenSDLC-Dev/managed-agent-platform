package sandboxtest

import (
	"context"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sandbox"
)

// GateFixture is what a gate-declaring backend's Harness.Gate returns: the
// GateSpec its gated rows provision with, plus the egress targets and a test
// credential served only under the limited policy.
type GateFixture struct {
	// SandboxImage builds a fixture image and makes it available to this backend.
	SandboxImage func(*testing.T, string) string
	// Spec is the gate the provisioned sandbox pairs with.
	Spec *sandbox.GateSpec
	// AllowedAddr is the host:port — reachable from the gate container — of an
	// origin whose /echo endpoint reflects the Authorization header and body it
	// received. Its host is the limited policy's only allowed host.
	AllowedAddr string
	// DeniedHost is a host the policy does not admit.
	DeniedHost string
	// Placeholder and Secret are the fixture's one env-var credential: the gate
	// substitutes Placeholder → Secret on plain-HTTP egress to AllowedAddr, and
	// must pass Placeholder through a CONNECT tunnel untouched.
	Placeholder string
	Secret      string
}

func gateRows(t *testing.T, newHarness func(t *testing.T) Harness) {
	t.Run("GatedSandboxImageIdentity", func(t *testing.T) {
		h := newHarness(t)
		fx := h.Gate(t, domain.NetLimited)
		ctx := context.Background()
		for _, tc := range []struct {
			user string
			uid  int
		}{{"65532", 65532}, {"gatecollision", 65532}, {"sandboxuser", 2048}} {
			t.Run(tc.user, func(t *testing.T) {
				tag := domain.NewID("sesn")
				image := fx.SandboxImage(t, fmt.Sprintf(
					"FROM %s\nRUN useradd -u 65532 gatecollision && useradd -u 2048 sandboxuser\nLABEL map.fixture=%s\nUSER %s\n", h.Image, tag, tc.user))
				spec := sandbox.Spec{SessionID: domain.NewID("sesn"), Image: image, Workdir: "/tmp", Gate: fx.Spec,
					Networking: domain.Networking{Type: domain.NetLimited}}
				t.Cleanup(func() {
					if err := h.Provider.Reap(ctx, spec.SessionID); err != nil {
						t.Errorf("reap identity fixture: %v", err)
					}
				})
				sb, err := h.Provider.Provision(ctx, spec)
				if tc.uid == 65532 {
					if sb != nil || err == nil || !strings.Contains(err.Error(), "reserved gate UID") {
						t.Fatalf("image user %s: handle present = %v, err = %v, want reserved gate UID refusal", tc.user, sb != nil, err)
					}
					override := int64(2048)
					spec.Hardening.RunAsUser = &override
					sb, err = h.Provider.Provision(ctx, spec)
				}
				if err != nil {
					t.Fatalf("admit safe identity: %v", err)
				}
				adopted, err := h.Provider.Provision(ctx, spec)
				if err != nil {
					t.Fatalf("adopt: %v", err)
				}
				attached, err := h.Provider.Attach(ctx, spec.SessionID)
				if err != nil {
					t.Fatalf("attach: %v", err)
				}
				for _, handle := range []sandbox.Sandbox{sb, adopted, attached} {
					res, err := handle.Exec(ctx, sandbox.ExecRequest{Command: "id -u"})
					if err != nil || res.ExitCode != 0 || strings.TrimSpace(res.Stdout) != "2048" {
						t.Fatalf("effective uid = %+v, %v, want 2048", res, err)
					}
				}
				if tc.user == "sandboxuser" {
					t.Run("Cancel", func(t *testing.T) {
						execCancellation(attached).check(t, attached)
					})
				}
			})
		}
	})

	t.Run("GatedLimitedEgressOnlyThroughGate", func(t *testing.T) {
		sb, fx, out := gatedEgress(t, newHarness(t), domain.NetLimited)
		// Plain HTTP is where the platform holds the request plaintext: the
		// origin's echo shows the substituted secret, never the placeholder.
		if !strings.Contains(out, "authorization="+fx.Secret) {
			t.Errorf("plain-HTTP echo did not show the substituted secret:\n%s", out)
		}
		if strings.Contains(out, fx.Placeholder) {
			t.Errorf("plain-HTTP egress delivered the literal placeholder:\n%s", out)
		}

		// A CONNECT tunnel is opaque — admitted on the target host but never
		// rewritten — so the same request through the tunnel reaches the origin
		// with its placeholder intact (the documented #166 gap). The inner
		// request rides pipelined behind the CONNECT; the gate forwards bytes
		// buffered past the CONNECT line.
		tunneled := proxyExchange(t, sb,
			`CONNECT `+fx.AllowedAddr+` HTTP/1.1\r\nHost: `+fx.AllowedAddr+`\r\n\r\n`+
				`GET /echo HTTP/1.1\r\nHost: `+fx.AllowedAddr+`\r\nAuthorization: `+fx.Placeholder+
				`\r\nConnection: close\r\n\r\n`)
		if !strings.Contains(tunneled, "authorization="+fx.Placeholder) {
			t.Errorf("CONNECT tunnel did not deliver the literal placeholder:\n%s", tunneled)
		}
		if strings.Contains(tunneled, fx.Secret) {
			t.Errorf("CONNECT tunnel substituted inside an opaque stream:\n%s", tunneled)
		}

		// A host outside allowed_hosts is refused on both proxy paths. The
		// Connection: close on the CONNECT keeps the refusal prompt — an
		// admitted CONNECT hijacks before connection management ever sees it.
		refusedPlain := proxyExchange(t, sb,
			`GET http://`+fx.DeniedHost+`/ HTTP/1.1\r\nHost: `+fx.DeniedHost+
				`\r\nConnection: close\r\n\r\n`)
		if !strings.Contains(refusedPlain, "HTTP/1.1 403") {
			t.Errorf("plain-HTTP request to a non-allowed host was not refused:\n%s", refusedPlain)
		}
		refusedTunnel := proxyExchange(t, sb,
			`CONNECT `+fx.DeniedHost+`:443 HTTP/1.1\r\nHost: `+fx.DeniedHost+
				`:443\r\nConnection: close\r\n\r\n`)
		if !strings.Contains(refusedTunnel, "HTTP/1.1 403") {
			t.Errorf("CONNECT to a non-allowed host was not refused:\n%s", refusedTunnel)
		}
	})

	t.Run("GatedUnrestrictedWithoutVault", func(t *testing.T) {
		sb, fx, out := gatedEgress(t, newHarness(t), domain.NetUnrestricted)
		if !strings.Contains(out, "authorization="+fx.Placeholder) || strings.Contains(out, fx.Secret) {
			t.Errorf("vault-less request changed credentials:\n%s", out)
		}
		for _, req := range []string{
			`GET http://127.0.0.1/ HTTP/1.1\r\nHost: 127.0.0.1\r\n`,
			`CONNECT 169.254.169.254:9 HTTP/1.1\r\nHost: 169.254.169.254:9\r\n`,
		} {
			got := proxyExchange(t, sb, req+`Connection: close\r\n\r\n`)
			if !strings.HasPrefix(got, "HTTP/1.1 403 ") || !strings.Contains(got, "Destination IP is in a private/reserved range") {
				t.Errorf("expected address refusal for %q, got:\n%s", req, got)
			}
		}
	})
}

// Prove that the policy is loaded and the same origin is reachable only
// through the gate before interpreting any refusal as a policy decision.
func gatedEgress(t *testing.T, h Harness, mode domain.NetworkingType) (sandbox.Sandbox, GateFixture, string) {
	t.Helper()
	fx := h.Gate(t, mode)
	allowedHost, allowedPort, err := net.SplitHostPort(fx.AllowedAddr)
	if err != nil {
		t.Fatalf("GateFixture.AllowedAddr %q: %v", fx.AllowedAddr, err)
	}
	networking := domain.Networking{Type: mode}
	if mode == domain.NetLimited {
		networking.AllowedHosts = []string{allowedHost}
	}
	ctx := context.Background()
	sid := domain.NewID("sesn")
	t.Cleanup(func() {
		if err := h.Provider.Reap(ctx, sid); err != nil {
			t.Errorf("reap: %v", err)
		}
	})
	sb, err := h.Provider.Provision(ctx, sandbox.Spec{
		SessionID: sid, Image: h.Image, Workdir: workdir,
		Networking: networking,
		Gate:       fx.Spec,
	})
	if err != nil {
		t.Fatalf("provision: %v", err)
	}
	t.Cleanup(func() {
		if err := sb.Destroy(context.Background()); err != nil {
			t.Errorf("destroy: %v", err)
		}
	})

	// An allowed host is reachable through the proxy the provider injected.
	// Polled: the gate serves deny-all (403) until its first config fetch
	// lands, so the row waits for the policy, then holds it to account.
	plainReq := `GET http://` + fx.AllowedAddr + `/echo HTTP/1.1\r\n` +
		`Host: ` + fx.AllowedAddr + `\r\nAuthorization: ` + fx.Placeholder +
		`\r\nConnection: close\r\n\r\n`
	var out string
	for deadline := time.Now().Add(45 * time.Second); ; {
		out = proxyExchange(t, sb, plainReq)
		if strings.Contains(out, "HTTP/1.1 200") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("allowed host never became reachable through the gate; last response:\n%s", out)
		}
		time.Sleep(500 * time.Millisecond)
	}

	// Egress that bypasses the proxy is dropped by the gate's owner-match
	// firewall. The target is the same origin the gate just reached, so a
	// pass here can only mean the firewall blocked the sandbox's own dial —
	// not an unreachable fixture.
	res, err := sb.Exec(ctx, sandbox.ExecRequest{
		Command: `timeout 3 bash -c 'exec 3<>"/dev/tcp/` + allowedHost + `/` + allowedPort + `"' 2>/dev/null
case $? in
  1|124) echo BLOCKED ;;
  0) echo OPEN ;;
  *) echo BAD-PROBE ;;
esac`,
		Timeout: 30 * time.Second,
	})
	if err != nil {
		t.Fatalf("direct-dial probe: %v", err)
	}
	if res.ExitCode != 0 || strings.TrimSpace(res.Stdout) != "BLOCKED" {
		t.Errorf("direct egress bypassing the proxy was not blocked: %q", res.Stdout)
	}
	return sb, fx, out
}

// proxyExchange writes one raw request — \r\n escapes rendered by printf %b —
// through the proxy address the provider injected as HTTP_PROXY, and returns
// everything read back until the peer closes (bounded so a regression that
// keeps the connection open fails instead of hanging).
func proxyExchange(t *testing.T, sb sandbox.Sandbox, rawEscaped string) string {
	t.Helper()
	res, err := sb.Exec(context.Background(), sandbox.ExecRequest{
		Command: `hp=${HTTP_PROXY#http://}; hp=${hp%/}
exec 3<>"/dev/tcp/${hp%%:*}/${hp##*:}" || { echo PROXY-UNREACHABLE; exit 9; }
printf '%b' '` + rawEscaped + `' >&3
timeout 15 cat <&3`,
		Timeout: 45 * time.Second,
	})
	if err != nil {
		t.Fatalf("proxy exchange: %v", err)
	}
	return res.Stdout
}
