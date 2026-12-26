package dialguard

import (
	"context"
	"net"
	"net/netip"
	"strings"
	"time"
)

// PublicDialContext is for destinations that must be on the public Internet.
// Unlike MCP, one non-public answer rejects the entire set. Dialer connects
// to a checked IP directly, so TLS still gets the original name without a
// second lookup or a search-domain expansion.
func PublicDialContext(ctx context.Context, network, address string) (net.Conn, error) {
	return publicDialer(net.DefaultResolver.LookupIPAddr).DialContext(ctx, network, address)
}

func publicDialer(resolve func(context.Context, string) ([]net.IPAddr, error)) *Dialer {
	return &Dialer{
		Timeout: 10 * time.Second,
		Lookup: func(ctx context.Context, host string) ([]net.IPAddr, error) {
			ips, err := resolve(ctx, strings.TrimSuffix(host, ".")+".")
			if err != nil {
				return nil, err
			}
			for _, ip := range ips {
				if ip.Zone != "" || !publicIP(ip.IP) {
					return nil, ErrRefused
				}
			}
			return ips, nil
		},
		Allow: func(_ context.Context, ip net.IP) error {
			if !publicIP(ip) {
				return ErrRefused
			}
			return nil
		},
	}
}

// IsGlobalUnicast includes private, shared, documentation and reserved space.
// In addition to the common metadata floor, exclude special-use networks
// from the IANA registries and Azure's platform virtual IP.
var specialNetworks = [...]netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"), netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("168.63.129.16/32"), netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"), netip.MustParsePrefix("192.88.99.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"), netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"), netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("2001::/23"), netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("2002::/16"), netip.MustParsePrefix("3fff::/20"),
}

var globalV6 = netip.MustParsePrefix("2000::/3")

func publicIP(ip net.IP) bool {
	a, ok := netip.AddrFromSlice(ip)
	if !ok || IPAllowed(ip) != nil {
		return false
	}
	a = a.Unmap()
	if !a.IsGlobalUnicast() || a.IsPrivate() || a.Is6() && !globalV6.Contains(a) {
		return false
	}
	for _, p := range specialNetworks {
		if p.Contains(a) {
			return false
		}
	}
	for _, v4 := range embeddedIPv4(ip) {
		if !publicIP(v4) {
			return false
		}
	}
	return true
}
