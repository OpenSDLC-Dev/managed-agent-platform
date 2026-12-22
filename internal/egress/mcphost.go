package egress

import (
	"net"
	"net/url"
	"strings"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
)

// ValidMCPHost accepts literal addresses and complete DNS names. Service
// names must include the cluster domain. A trailing root dot is optional.
func ValidMCPHost(host string) bool {
	if net.ParseIP(host) != nil {
		return true
	}
	name := strings.TrimSuffix(CanonicalHost(host), ".")
	if len(name) > 253 || !strings.Contains(name, ".") || strings.HasSuffix(name, ".svc") ||
		strings.Contains(name, "*") || net.ParseIP(name) != nil || ValidateHostEntry(name) != nil {
		return false
	}
	for label := range strings.SplitSeq(name, ".") {
		if len(label) > 63 {
			return false
		}
	}
	return true
}

// AbsoluteDialAddress disables search suffixes for multi-label DNS names
// only at the dial boundary. Leave IP literals, zones and the caller's HTTP
// authority and TLS server name alone.
func AbsoluteDialAddress(addr string) string {
	host, port, err := net.SplitHostPort(addr)
	if err != nil || !strings.Contains(host, ".") || strings.HasSuffix(host, ".") ||
		strings.Contains(host, ":") || net.ParseIP(host) != nil {
		return addr
	}
	return net.JoinHostPort(host+".", port)
}

// MCPHost keeps the policy spelling separate from the decoded DNS name.
// Both always come from the same declaration.
type MCPHost struct {
	decoded string
	written string
}

func ParseMCPURL(raw string) (*url.URL, MCPHost, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, MCPHost{}, err
	}
	host := u.Hostname()
	h := MCPHost{decoded: host, written: host}
	if !isASCII(host) && strings.Contains(raw, "%") {
		// net/url exposes no raw host. Quote the percent signs for a second
		// parse so the same parser removes userinfo, port, path and query.
		literal, err := url.Parse(strings.ReplaceAll(raw, "%", "%25"))
		if err != nil {
			return nil, MCPHost{}, err
		}
		h.written = literal.Hostname()
	}
	return u, h, nil
}

func (h MCPHost) String() string { return h.written }

// Stored declarations must pass the same ASCII host rule as new URLs
// before IDNA normalization. Percent-encoded labels are ASCII on the wire.
func (h MCPHost) Valid() bool { return isASCII(h.written) && ValidMCPHost(h.decoded) }

func (h MCPHost) matches(allowed *HostSet) bool {
	if !allowed.Match(h.decoded) {
		return false
	}
	if h.written == h.decoded {
		return true
	}
	// An encoded label cannot be a literal allowed_hosts entry. Match a
	// wildcard at a written dot, never one that only IDNA creates. A percent
	// here is an escape, not the zone delimiter CanonicalHost understands.
	return allowed.matchWildcard(foldASCII(strings.TrimSuffix(h.written, ".")))
}

// Self-hosted environments normally omit networking. A policy found on
// either environment kind must have a recognized type, even on stored rows.
func MCPServerAdmitted(cfg domain.EnvironmentConfig, host MCPHost) bool {
	if !host.Valid() {
		return false
	}
	if cfg.Type == domain.EnvSelfHosted && cfg.Networking.Type == "" {
		return true
	}
	switch cfg.Networking.Type {
	case domain.NetUnrestricted:
		return true
	case domain.NetLimited:
		if cfg.Networking.AllowMCPServers {
			return true
		}
		return host.matches(NewHostSet(cfg.Networking.AllowedHosts))
	default:
		return false
	}
}
