package gate

import (
	"net/http"
	"strings"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/egress"
)

// policy is the environment's request-level networking gate — which hosts a
// sandbox may reach at all, independent of any credential. It is the first of
// the two-level gate; a credential's own allowed_hosts (egress.Engine) is the
// second. "limited" admits the configured allowed_hosts, plus — each under its
// own flag — the *endpoints* the agent declares MCP servers at
// (allow_mcp_servers) and the curated package registries
// (allow_package_managers); "unrestricted" admits every *host* and still holds
// every resolved *address* to the platform's floor, which is what a recording
// of the reference shows it doing (#570): 403 on `169.254.169.254`, 200 on
// `example.com`, one environment. An unknown type fails closed (admits
// nothing).
//
// Environment developers can configure exact hosts and wildcard suffixes in
// allowed_hosts. The MCP set matches the agent's declared host and port, and
// the package-registry set matches curated hosts. All admissions are subject
// to the same address floor at dial time.
type policy struct {
	admitAll bool
	allowed  *egress.HostSet
	mcp      map[string]struct{} // endpointKey values
	packages *egress.HostSet     // nil unless allow_package_managers is set
}

// packageRegistries is the curated set, built once and shared by every policy
// that opens it — it is immutable after construction and only ever matched
// against.
//
// It is a package-level variable rather than a call inside newPolicy so that an
// internal test can point it at an origin a test can actually serve: the real
// set names public registries, which a proxy test can neither resolve nor dial,
// and the arm worth proving end to end is the one where the request goes
// through. The seam exists only under `go test` (helpers_internal_test.go);
// production has no way to reach it, which is the same reason the gate offers
// no seam for its dialer.
var packageRegistries = egress.NewHostSet(egress.PackageRegistryHosts())

// An MCP declaration selects absolute resolution for its exact endpoint.
// It can authorize a new destination only with allow_mcp_servers.
func newPolicy(net domain.Networking, mcpEndpoints []string) *policy {
	p := &policy{}
	switch net.Type {
	case domain.NetUnrestricted:
		p.admitAll = true
	case domain.NetLimited:
		p.allowed = egress.NewHostSet(net.AllowedHosts)
		if net.AllowPackageManagers {
			p.packages = packageRegistries
		}
	default:
		return p
	}
	if len(mcpEndpoints) > 0 {
		p.mcp = make(map[string]struct{}, len(mcpEndpoints))
		for _, e := range mcpEndpoints {
			host, port, ok := strings.Cut(strings.TrimSpace(e), ":")
			if !ok || !egress.ValidMCPHost(host) || strings.Contains(port, ":") {
				continue
			}
			if p.admitAll || net.AllowMCPServers || p.allowed.Match(host) {
				p.mcp[endpointKey(host, port)] = struct{}{}
			}
		}
	}
	return p
}

// Keep the registry class on overlaps. A declared MCP endpoint takes
// precedence over the general resolver behavior on the same host and port.
func (p *policy) admit(host, port string) admission {
	// An authority naming no host is refused before any set is consulted,
	// because admitAll would otherwise answer before a host is examined at all:
	// `CONNECT :443` and `http://:80/x` came back admitted, and ":443" is Go's
	// documented "local system" form, so the gate dialled loopback in the
	// namespace it shares with the sandbox. Found in #596's review, closed
	// here (#570). It lives in admit rather than in the two handlers so a
	// caller added later inherits it, and so the policy tests can drive it.
	if host == "" {
		return admitNone
	}
	if p.packages.Match(host) && !p.allowed.Match(host) {
		return admitRegistry
	}
	if len(p.mcp) > 0 {
		if _, declared := p.mcp[endpointKey(host, port)]; declared {
			return admitMCP
		}
	}
	if p.admitAll {
		return admitUnrestricted
	}
	if p.allowed.Match(host) {
		return admitAllowedHost
	}
	return admitNone
}

// admission identifies the matching policy for the dialer.
type admission uint8

const (
	admitNone         admission = iota // refused
	admitUnrestricted                  // every host, under `unrestricted`
	admitAllowedHost                   // the environment's allowed_hosts
	admitMCP                           // an endpoint the session's agent declared
	admitRegistry                      // a package registry this platform curates
)

func (a admission) rooted() bool { return a == admitMCP || a == admitRegistry }

// Match declared endpoints by canonical host and port. Dialing :0443
// connects to the same port as :443.
func endpointKey(host, port string) string {
	return egress.CanonicalLookup(host) + ":" + strings.TrimLeft(port, "0")
}

// hopByHop are the connection-scoped headers a forwarding proxy must not pass
// on (RFC 7230 §6.1, plus the proxy-specific Proxy-Connection).
var hopByHop = map[string]struct{}{
	"connection": {}, "proxy-connection": {}, "keep-alive": {},
	"proxy-authenticate": {}, "proxy-authorization": {}, "te": {},
	"trailer": {}, "transfer-encoding": {}, "upgrade": {},
}

func isHopByHop(k string) bool {
	_, ok := hopByHop[strings.ToLower(k)]
	return ok
}

// removeHopByHop strips the hop-by-hop headers, including any named in a
// Connection header, from a request or response the proxy is about to forward.
// RFC 7230 §6.1 permits Connection to appear as several field lines, so every
// value is consulted, not just the first.
func removeHopByHop(h http.Header) {
	for _, conn := range h.Values("Connection") {
		for _, name := range strings.Split(conn, ",") {
			if name = strings.TrimSpace(name); name != "" {
				h.Del(name)
			}
		}
	}
	for k := range h {
		if isHopByHop(k) {
			h.Del(k)
		}
	}
}
