package api

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
)

// Read stored declarations directly, including those predating validation.
func TestTheGatesMCPEndpointsRefuseWhatWouldWiden(t *testing.T) {
	limited := domain.Networking{Type: domain.NetLimited, AllowMCPServers: true}
	declared := []byte(`[
		{"url":"https://good.example/mcp"},
		{"url":"ftp://ftp.example/mcp"},
		{"url":"://not-a-url"},
		{"url":"https:///no-host"},
		{"url":""},
		{"url":"https://*.example.com/mcp"},
		{"url":"http://[::1]:9000/mcp"},
		{"url":"https://[2606:4700:4700::1111]/mcp"},
		{"url":"http://169.254.169.254/latest/meta-data/"},
		{"url":"http://127.0.0.1:8080/mcp"},
		{"url":"http://[64:ff9b::a9fe:a9fe]/mcp"},
		{"url":"https://user:pw@SECOND.example:8443/mcp"},
		{"url":"http://fourth.example:0443/mcp"},
		{"url":"https://.example.com/mcp"},
		{"url":"https://a..b.example/mcp"},
		{"url":"https://999.999.999.999/mcp"},
		{"url":"https://port.example:0/mcp"},
		{"url":"https://port.example:99999/mcp"},
		{"url":"https://trailing.example./mcp"},
		{"url":"http://third.example/mcp"}]`)

	got, refused := mcpGateEndpoints(limited, declared)
	// The port is part of the endpoint, defaulted from the scheme when the URL
	// names none, and the host is lowercased the way a host set matches.
	want := []string{"good.example:443", "second.example:8443", "fourth.example:443", "third.example:80"}
	if !slices.Equal(got, want) {
		t.Errorf("endpoints = %v, want %v", got, want)
	}
	// Every refusal is counted, because a refusal is invisible to the sandbox —
	// it sees the same 403 any unadmitted host gets — so the count is the only
	// thing an operator has to correlate with.
	if want := len(got) + refused; want != 20 {
		t.Errorf("endpoints + refused = %d, want one per declaration (20)", want)
	}
	// Each refusal for its own reason:
	//   the wildcard, which a host set reads as a suffix rule;
	//   the two IPv6 literals, which the gate cannot match consistently over
	//     both CONNECT (bracket-stripped) and plain HTTP (bracketed) — one of
	//     them a routable address, so it is refused by this rule and not by the
	//     address floor;
	//   the three addresses the platform's own MCP client refuses — link-local
	//     (cloud metadata), loopback, and the same metadata address hidden in a
	//     NAT64 wrapper;
	//   the empty DNS labels, the malformed dotted-numeric address, and the
	//     trailing dot, all of which an operator's allowed_hosts grammar refuses
	//     too — this reader asks that grammar rather than restating it;
	//   the two impossible ports;
	//   and the userinfo and path, which never leave this function.
	// The one that is normalized rather than refused is `:0443`, which is the
	// port the dialer would resolve it to.
}

// A declared array that will not decode leaves the gate with no MCP endpoints
// rather than failing the fetch it is blocking on. A resolved agent with no
// mcp_servers key projects to SQL NULL, which pgx scans into a nil []byte; a
// key whose value is JSON null is the separate `null` row.
func TestTheGatesMCPEndpointsFailClosedOnAnUnreadableArray(t *testing.T) {
	limited := domain.Networking{Type: domain.NetLimited, AllowMCPServers: true}
	for name, declared := range map[string][]byte{
		"a truncated array": []byte(`[{"url":`),
		"a JSON null":       []byte(`null`),
		"an object":         []byte(`{"url":"https://good.example/mcp"}`),
		"nothing at all":    nil,
	} {
		t.Run(name, func(t *testing.T) {
			got, refused := mcpGateEndpoints(limited, declared)
			if len(got) != 0 || refused != 0 {
				t.Errorf("endpoints = %v, refused = %d, want neither", got, refused)
			}
		})
	}
}

func TestMCPResolutionMetadataDoesNotExtendTheAllowList(t *testing.T) {
	raw := []byte(`[
        {"url":"https://one.example:8443/mcp"},
        {"url":"http://two.example./mcp"},
        {"url":"http://other.test:8080/"},
        {"url":"http://short/"},
        {"url":"http://[2001:db8::1]:8080/"}]`)
	listed := domain.Networking{Type: domain.NetLimited, AllowedHosts: []string{"*.example"}}
	got, _ := mcpGateEndpoints(listed, raw)
	if !slices.Equal(got, []string{"one.example:8443", "two.example:80"}) {
		t.Errorf("listed DNS endpoints: %v", got)
	}
	got, _ = mcpGateEndpoints(domain.Networking{Type: domain.NetUnrestricted}, raw)
	if !slices.Equal(got, []string{"one.example:8443", "two.example:80", "other.test:8080"}) {
		t.Errorf("unrestricted DNS endpoints: %v", got)
	}
	listed.AllowMCPServers = true
	got, _ = mcpGateEndpoints(listed, raw)
	if !slices.Equal(got, []string{"one.example:8443", "two.example:80", "other.test:8080"}) {
		t.Errorf("flag changed address classes: %v", got)
	}
}

func TestMCPStoredAgentNeedsAQualifiedName(t *testing.T) {
	for _, cfg := range []string{
		`{"type":"self_hosted"}`,
		`{"type":"cloud","networking":{"type":"unrestricted"}}`,
		`{"type":"cloud","networking":{"type":"limited","allow_mcp_servers":true}}`,
	} {
		if err := admitMCPServers([]byte(cfg), []json.RawMessage{json.RawMessage(`{"name":"docs","url":"http://docs/mcp"}`)}); err == nil {
			t.Errorf("accepted stored short name under %s", cfg)
		}
	}
}

func TestMCPGatePreservesDNSWithoutExtendingPolicy(t *testing.T) {
	raw := []byte(`[
  {"url":"https://%E2%84%AA.example:8443/mcp"},
  {"url":"http://b%C3%BCcher.EXAMPLE./"},
  {"url":"https://x%E3%80%82example/mcp"}]`)
	cfg := domain.Networking{Type: domain.NetLimited, AllowedHosts: []string{"k.example", "xn--bcher-kva.example", "x.example"}}
	// Existing sessions can still have these declarations after upgrade.
	// The sandbox can already dial the decoded hosts via allowed_hosts.
	want := []string{"k.example:8443", "xn--bcher-kva.example:80", "x.example:443"}
	if got, _ := mcpGateEndpoints(cfg, raw); !slices.Equal(got, want) {
		t.Errorf("lost absolute DNS metadata on refresh: %v", got)
	}
	if got, _ := mcpGateEndpoints(cfg, []byte(`[{"url":"https://K.example:8443"}]`)); len(got) != 0 {
		t.Errorf("stored literal Unicode host selected an endpoint: %v", got)
	}
	cfg.AllowMCPServers = true
	if got, _ := mcpGateEndpoints(cfg, raw); !slices.Equal(got, want) {
		t.Errorf("already reachable with the flag: %v", got)
	}
	cfg.AllowedHosts = nil
	if got, refused := mcpGateEndpoints(cfg, raw); len(got) != 0 || refused != 3 {
		t.Errorf("encoded names cannot expand the sandbox grant: %v, refused %d", got, refused)
	}
	cfg.AllowMCPServers = false
	if got, _ := mcpGateEndpoints(cfg, raw); len(got) != 0 {
		t.Errorf("no independent access: %v", got)
	}
	cfg.AllowedHosts = []string{"*.example"}
	if got, _ := mcpGateEndpoints(cfg, raw); !slices.Equal(got, want) {
		t.Errorf("wildcard DNS endpoints: %v", got)
	}
}
