package api

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/egress"
)

// Validate both incoming declarations and stored agents from earlier versions.
func declaredMCPHost(raw, prefix string, index int) (egress.MCPHost, error) {
	_, host, err := egress.ParseMCPURL(raw)
	if err != nil || !host.Valid() {
		return egress.MCPHost{}, errInvalid("%smcp_servers.%d.url: use a fully qualified domain name or an explicit IP address", prefix, index)
	}
	return host, nil
}

// admitMCPServers is the reference's check on the hosts an agent declares MCP
// servers at (#571): a session whose environment's networking does not admit one
// is refused with a 400 and never exists, where the dial-time check alone would
// have created it to fail one work cycle at a time. A session update that names
// servers runs the same check (#1017). The predicate is the executor's own
// (egress.MCPServerAdmitted), which still runs before every dial: roster members
// and hosts stored before #1017 meet no check here.
//
// Creation keeps the recorded single-server message. We join several blocked
// hosts in declaration order and add recovery guidance on Cloud updates. The
// reference judges the host independently of the transport scheme.
// Check stored names under every policy, including older declarations.
// Only a limited policy adds the environment allow-list check.
func admitMCPServers(config []byte, servers []json.RawMessage) error {
	return checkMCPServers(config, servers, false)
}

func checkMCPServers(config []byte, servers []json.RawMessage, updating bool) error {
	if len(servers) == 0 {
		return nil
	}
	var judged struct {
		Type       domain.EnvironmentKind `json:"type"`
		Networking domain.Networking      `json:"networking"`
	}
	limited := json.Unmarshal(config, &judged) == nil && judged.Networking.Type == domain.NetLimited
	cfg := domain.EnvironmentConfig{Type: judged.Type, Networking: judged.Networking}
	var blocked []string
	for i, raw := range servers {
		var server struct {
			Name string `json:"name"`
			URL  string `json:"url"`
		}
		if json.Unmarshal(raw, &server) != nil {
			return classified("mcp_egress_blocked_error", errInvalid("mcp_servers.%d: expected an MCP server", i))
		}
		host, err := declaredMCPHost(server.URL, "", i)
		if err != nil {
			// Old deployment pins must settle a failed run and pause
			// scheduled fires even after a corrected agent is published.
			return classified("mcp_egress_blocked_error", err)
		}
		if !limited {
			continue
		}
		if !egress.MCPServerAdmitted(cfg, host) {
			blocked = append(blocked, fmt.Sprintf("%q (%s)", server.Name, host))
		}
	}
	if len(blocked) == 0 {
		return nil
	}
	var recovery string
	if updating && judged.Type == domain.EnvCloud {
		recovery = " Then create a new Cloud session to use the updated network policy."
	}
	refusal := errInvalid(
		"MCP server host(s) blocked by environment network policy: %s. "+
			"Add these hosts to the environment's allowed_hosts, or set allow_mcp_servers=true.%s",
		strings.Join(blocked, ", "), recovery)
	return classified("mcp_egress_blocked_error", uncachedError(refusal))
}
