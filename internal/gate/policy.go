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

// newPolicy builds the policy. mcpEndpoints are the agent's declared MCP
// endpoints as `host:port`. Both widenings are `limited`'s alone and each is
// its own flag's: an unrecognized type must stay closed to them like everything
// else, and `unrestricted` already admits them along with every other host.
//
// The package-registry set is opened by the flag alone, never by what
// `config.packages` lists — the recorded environment that opened `pypi.org`
// declared no packages at all (its stored block was the six empty lists the
// reference synthesizes), so the flag is the whole condition.
func newPolicy(net domain.Networking, mcpEndpoints []string) *policy {
	switch net.Type {
	case domain.NetUnrestricted:
		return &policy{admitAll: true}
	case domain.NetLimited:
		p := &policy{allowed: egress.NewHostSet(net.AllowedHosts)}
		if net.AllowMCPServers {
			p.mcp = make(map[string]struct{}, len(mcpEndpoints))
			for _, e := range mcpEndpoints {
				if host, port, ok := strings.Cut(strings.TrimSpace(e), ":"); ok {
					p.mcp[endpointKey(host, port)] = struct{}{}
				}
			}
		}
		if net.AllowPackageManagers {
			p.packages = packageRegistries
		}
		return p
	default:
		return &policy{} // fail closed: neither admitAll nor an allow-list
	}
}

// admit reports which set admits host:port. Explicit allowed_hosts entries
// (including wildcards) keep their normal resolver behavior. A curated registry
// takes precedence over an MCP endpoint so the agent cannot disable the
// registry's absolute DNS lookup by declaring an endpoint at the same host.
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
	if p.admitAll {
		return admitUnrestricted
	}
	if p.allowed.Match(host) {
		return admitAllowedHost
	}
	if p.packages.Match(host) {
		return admitRegistry
	}
	if _, declared := p.mcp[endpointKey(host, port)]; declared {
		return admitMCP
	}
	return admitNone
}

// admission identifies the matching policy so the dialer can root registry names.
type admission uint8

const (
	admitNone         admission = iota // refused
	admitUnrestricted                  // every host, under `unrestricted`
	admitAllowedHost                   // the environment's allowed_hosts
	admitMCP                           // an endpoint the session's agent declared
	admitRegistry                      // a package registry this platform curates
)

// rooted reports whether the gate resolves the name absolutely — appending the
// trailing dot that makes a resolver skip its `search` list (#596).
//
// Only the registry class. The distinction is not fussiness: it is where the
// vulnerability actually lives. `allow_package_managers` admits a *fixed list
// this platform authors*, so a search-domain collision — `pypi.org` answering
// as `pypi.org.svc.cluster.local` on an RFC 1918 address the floor admits by
// design — is the one way that flag can be turned into reach the list never
// granted. Rooting closes it outright, and cannot cost anything: every entry is
// a public multi-label FQDN.
//
// The other two classes are left resolving as they always did. For
// `allow_mcp_servers` that is a narrowing rather than a clean answer, and it is
// #601's to settle. The host it admits is one an agent author *names*, so a
// search answer wins that author nothing they could not have by naming the
// internal host outright — but a *credential* is a different matter, and that
// is the part the narrowing leaves open. Two paths carry one, by two different
// rules, and both match on a **name** while the socket goes to an address: the
// gate substitutes on plain HTTP when the request host matches a credential's
// own allowed_hosts (internal/egress; a CONNECT tunnel is opaque, so HTTPS
// keeps its placeholder), and the executor dials the declared URL itself under
// a bearer matched by the credential's mcp_server_url
// (internal/vaultresolve). Either way the secret is chosen for the declared
// host and then delivered wherever the search list sends the dial — and
// declaring the internal host outright would not have obtained it, because
// neither matching rule would have matched. What it can also cross is an
// operator who reads a declaration's public-looking spelling as where the
// session will connect.
//
// The reason to leave it here rather than root it anyway is that rooting breaks
// a configuration this platform permits — not the single-label declaration, which
// rootedName leaves alone whatever the class, but the *relative* multi-label
// name only a resolver's search list completes, such as the Kubernetes
// `<service>.<namespace>` spelling `nexus.infra:8080` that
// egress.ValidateHostEntry accepts like any other entry. Telling that apart
// from a public name is what `ndots` exists to guess at, so it is a policy
// decision and not a predicate.
//
// Environment allowed_hosts also support relative names. Their resolved
// addresses are checked by the same dialer.
func (a admission) rooted() bool { return a == admitRegistry }

// endpointKey is how one host and port are spelled in the MCP set, on the way in
// and on the way out, so a declaration and the request that uses it need not be
// spelled identically.
//
// The host goes through egress.CanonicalLookup — the very function an operator's
// allowed_hosts are matched by, not a copy of it — so the two lists cannot drift
// apart on what makes two names one. That is why it moved with them in plan 43:
// a HostSet that compares canonical names beside a map that compares folded ones
// would answer a U-label request differently depending on which list held the
// host. The port drops leading zeros because that
// is what the connection will do: a URL may carry `:0443`, and Go's dialer
// resolves it to 443, so keying on the digits as written would refuse a request
// on the strength of a spelling that changes nothing about where it goes.
//
// The set stays an exact-match map rather than a second HostSet: a HostSet reads
// a `*.`-prefixed entry as a suffix rule, and this list comes from the agent
// spec. mcpEndpoint refuses a wildcard today, and a map cannot become one
// however that changes.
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
