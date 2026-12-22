package egress_test

import (
	"net"
	"testing"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/egress"
)

// The policy's type decides, not the environment's kind: a self_hosted config
// with no networking has nothing to apply, a block found anywhere is a policy
// somebody meant, and one naming no recognized type admits nothing.
func TestMCPServerAdmitted(t *testing.T) {
	limited := func(allowMCP bool, hosts ...string) domain.Networking {
		return domain.Networking{Type: domain.NetLimited, AllowedHosts: hosts, AllowMCPServers: allowMCP}
	}
	for _, tc := range []struct {
		name string
		cfg  domain.EnvironmentConfig
		host string
		want bool
	}{
		{"short, self hosted", domain.EnvironmentConfig{Type: domain.EnvSelfHosted}, "docs", false},
		{"short, flagged", domain.EnvironmentConfig{Type: domain.EnvCloud, Networking: limited(true)}, "docs", false},
		{"short, listed", domain.EnvironmentConfig{Type: domain.EnvCloud, Networking: limited(false, "docs")}, "docs", false},
		{"short, unrestricted", domain.EnvironmentConfig{Type: domain.EnvCloud, Networking: domain.Networking{Type: domain.NetUnrestricted}}, "docs", false},
		{"IPv6 literal", domain.EnvironmentConfig{Type: domain.EnvCloud, Networking: limited(true)}, "2001:db8::1", true},
		{"absolute", domain.EnvironmentConfig{Type: domain.EnvCloud, Networking: limited(false, "docs.example")}, "docs.example.", true},
		{"self_hosted, no block", domain.EnvironmentConfig{Type: domain.EnvSelfHosted}, "mcp.example", true},
		{"self_hosted, a limited block", domain.EnvironmentConfig{Type: domain.EnvSelfHosted, Networking: limited(false)}, "mcp.example", false},
		{"unrestricted", domain.EnvironmentConfig{Type: domain.EnvCloud, Networking: domain.Networking{Type: domain.NetUnrestricted}}, "mcp.example", true},
		{"limited, the flag", domain.EnvironmentConfig{Type: domain.EnvCloud, Networking: limited(true)}, "mcp.example", true},
		{"limited, exact host", domain.EnvironmentConfig{Type: domain.EnvCloud, Networking: limited(false, "mcp.example")}, "mcp.example", true},
		{"limited, wildcard", domain.EnvironmentConfig{Type: domain.EnvCloud, Networking: limited(false, "*.example")}, "mcp.example", true},
		{"limited, wildcard apex", domain.EnvironmentConfig{Type: domain.EnvCloud, Networking: limited(false, "*.example")}, "example", false},
		{"limited, not listed", domain.EnvironmentConfig{Type: domain.EnvCloud, Networking: limited(false, "other.example")}, "mcp.example", false},
		{"cloud, no type", domain.EnvironmentConfig{Type: domain.EnvCloud}, "mcp.example", false},
		{"unrecognized type", domain.EnvironmentConfig{Type: domain.EnvCloud, Networking: domain.Networking{Type: "open"}}, "mcp.example", false},
	} {
		_, host, err := egress.ParseMCPURL("https://" + net.JoinHostPort(tc.host, "443") + "/mcp")
		if err != nil {
			t.Fatal(err)
		}
		if got := egress.MCPServerAdmitted(tc.cfg, host); got != tc.want {
			t.Errorf("%s: MCPServerAdmitted(%q) = %v, want %v", tc.name, tc.host, got, tc.want)
		}
	}
}

func TestMCPEscapedAuthority(t *testing.T) {
	for _, tc := range []struct {
		raw, written, decoded, allowed string
		want                           bool
	}{
		{"https://user:p%40ss@b%c3%bccher.EXAMPLE.:8443/mcp?return=@other.test#more", "b%c3%bccher.EXAMPLE.", "bücher.EXAMPLE.", "*.example", true},
		{"https://%E2%84%AA.example/mcp", "%E2%84%AA.example", "K.example", "k.example", false},
		{"https://%E2%84%AA.example/mcp", "%E2%84%AA.example", "K.example", "*.example", true},
		{"https://x%E3%80%82example/mcp", "x%E3%80%82example", "x。example", "*.example", false},
		{"https://a.%E2%84%AA.example", "a.%E2%84%AA.example", "a.K.example", "*.k.example", false},
		{"https://docs.example/%E2%84%AA?q=@other.test", "docs.example", "docs.example", "docs.example", true},
		{"https://xn--bcher-kva.example", "xn--bcher-kva.example", "xn--bcher-kva.example", "xn--bcher-kva.example", true},
	} {
		u, h, err := egress.ParseMCPURL(tc.raw)
		if err != nil {
			t.Fatal(err)
		}
		cfg := domain.EnvironmentConfig{Type: domain.EnvCloud, Networking: domain.Networking{
			Type: domain.NetLimited, AllowedHosts: []string{tc.allowed},
		}}
		if !h.Valid() || h.String() != tc.written || u.Hostname() != tc.decoded || egress.MCPServerAdmitted(cfg, h) != tc.want {
			t.Errorf("%q: host %q, decoded %q, list %s expected match %t", tc.raw, h, u.Hostname(), tc.allowed, tc.want)
		}
	}
}

func TestMCPStoredLiteralHost(t *testing.T) {
	for _, raw := range []string{"https://K.example", "https://bücher.example/%C3%BC", "https://K.%C3%BC.example"} {
		_, h, err := egress.ParseMCPURL(raw)
		if err != nil {
			t.Fatal(err)
		}
		if h.Valid() {
			t.Errorf("accepted a literal non-ASCII host in %q", raw)
		}
		for _, flag := range []bool{false, true} {
			cfg := domain.EnvironmentConfig{Type: domain.EnvCloud, Networking: domain.Networking{
				Type: domain.NetLimited, AllowedHosts: []string{"k.example", "*.example"}, AllowMCPServers: flag,
			}}
			if egress.MCPServerAdmitted(cfg, h) {
				t.Errorf("admitted %q, flag=%t", raw, flag)
			}
		}
	}
}
