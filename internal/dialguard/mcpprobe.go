package dialguard

import (
	"context"
	"net"
	"net/netip"
	"strings"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/egress"
)

// MCPProbePolicy applies only to control-plane credential verification.
// The zero value permits public destinations. ServiceHosts are trusted
// deployment names or literal addresses, never supplied by a credential.
type MCPProbePolicy struct {
	PrivateCIDRs []netip.Prefix
	ClusterCIDRs []netip.Prefix
	ServiceHosts []string

	// Connect opens a socket to a checked numeric address. Nil selects
	// the system dialer. Tests can route that address to a local fixture.
	Connect func(context.Context, string, string) (net.Conn, error)
}

func (p MCPProbePolicy) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	return p.dialer(net.DefaultResolver.LookupIPAddr).DialContext(ctx, network, addr)
}

func (p MCPProbePolicy) dialer(resolve func(context.Context, string) ([]net.IPAddr, error)) *Dialer {
	// Each dial gets a fresh view of local interfaces and service addresses.
	// A failed lookup cannot turn a protected service into a permitted alias.
	var denied map[netip.Addr]bool
	allow := func(ctx context.Context, ip net.IP) error {
		a, ok := netip.AddrFromSlice(ip)
		a = a.Unmap()
		// Transition mechanisms could translate into a protected service.
		if !ok || inPrefixes(a, p.ClusterCIDRs) || len(embeddedIPv4(ip)) != 0 {
			return ErrRefused
		}
		if a.IsPrivate() {
			if IPAllowed(ip) != nil || !inPrefixes(a, p.PrivateCIDRs) {
				return ErrRefused
			}
		} else if !publicIP(ip) {
			return ErrRefused
		}
		if denied == nil {
			var err error
			denied, err = p.serviceAddresses(ctx, resolve)
			if err != nil {
				return ErrRefused
			}
		}
		if denied[a] {
			return ErrRefused
		}
		return nil
	}
	return &Dialer{
		Timeout: 10 * time.Second,
		dialOne: p.Connect,
		Allow:   allow,
		Lookup: func(ctx context.Context, host string) ([]net.IPAddr, error) {
			name := strings.TrimSuffix(egress.CanonicalHost(host), ".")
			if strings.HasSuffix(name, ".svc") || strings.Contains(name, ".svc.") ||
				name == "cluster.local" || strings.HasSuffix(name, ".cluster.local") ||
				name == "kubernetes.default" || name == "metadata.google.internal" ||
				strings.HasSuffix(name, ".localhost") || !egress.ValidMCPHost(host) {
				return nil, ErrRefused
			}
			for _, service := range p.ServiceHosts {
				if name == strings.TrimSuffix(egress.CanonicalHost(service), ".") {
					return nil, ErrRefused
				}
			}
			// Absolute queries suppress Kubernetes search paths. Reject mixed
			// answers before Dialer races any of the checked numeric addresses.
			ips, err := resolve(ctx, name+".")
			if err != nil {
				return nil, err
			}
			for _, ip := range ips {
				if ip.Zone != "" || allow(ctx, ip.IP) != nil {
					return nil, ErrRefused
				}
			}
			return ips, nil
		},
	}
}

func inPrefixes(addr netip.Addr, prefixes []netip.Prefix) bool {
	for _, prefix := range prefixes {
		if prefix.Contains(addr) {
			return true
		}
	}
	return false
}

func (p MCPProbePolicy) serviceAddresses(ctx context.Context, resolve func(context.Context, string) ([]net.IPAddr, error)) (map[netip.Addr]bool, error) {
	local, err := net.InterfaceAddrs()
	if err != nil {
		return nil, err
	}
	denied := make(map[netip.Addr]bool)
	for _, addr := range local {
		if n, ok := addr.(*net.IPNet); ok {
			a, _ := netip.AddrFromSlice(n.IP)
			denied[a.Unmap()] = true
		}
	}
	for _, host := range p.ServiceHosts {
		if a, err := netip.ParseAddr(host); err == nil {
			denied[a.Unmap()] = true
			continue
		}
		// Match the application's normal resolution, including short
		// service names configured by the Helm chart.
		ips, err := resolve(ctx, host)
		if err != nil || len(ips) == 0 {
			return nil, ErrRefused
		}
		for _, ip := range ips {
			a, ok := netip.AddrFromSlice(ip.IP)
			if !ok {
				return nil, ErrRefused
			}
			denied[a.Unmap()] = true
		}
	}
	return denied, nil
}
