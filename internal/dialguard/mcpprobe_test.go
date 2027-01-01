package dialguard

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
)

func TestMCPProbeDestinations(t *testing.T) {
	p := MCPProbePolicy{
		PrivateCIDRs: []netip.Prefix{netip.MustParsePrefix("0.0.0.0/0"), netip.MustParsePrefix("::/0")},
		ClusterCIDRs: []netip.Prefix{netip.MustParsePrefix("10.96.0.0/12"), netip.MustParsePrefix("fd12::/48"), netip.MustParsePrefix("8.8.4.0/24")},
		ServiceHosts: []string{"10.0.0.1", "bao.internal", "minio", "casdoor.internal", "api.example"},
	}
	resolve := func(_ context.Context, host string) ([]net.IPAddr, error) {
		ip := map[string]string{
			"bao.internal": "10.5.0.2", "minio": "10.5.0.3", "casdoor.internal": "10.5.0.4",
			"api.example": "8.8.4.5", "alias.test.": "::ffff:10.5.0.2",
		}[host]
		if ip == "" {
			t.Fatalf("unexpected DNS lookup for %q", host)
		}
		return []net.IPAddr{{IP: net.ParseIP(ip)}}, nil
	}
	check := func(policy MCPProbePolicy, host string, wantAllowed bool) {
		t.Helper()
		d := policy.dialer(resolve)
		sentinel := errors.New("checked dial")
		d.dialOne = func(context.Context, string, string) (net.Conn, error) { return nil, sentinel }
		_, err := d.DialContext(t.Context(), "tcp", net.JoinHostPort(host, "443"))
		want := ErrRefused
		if wantAllowed {
			want = sentinel
		}
		if !errors.Is(err, want) {
			t.Errorf("%s: got %v, want %v", host, err, want)
		}
	}
	for _, host := range []string{
		"openbao", "minio.", "kubernetes.default", "foo.ns.svc", "foo.ns.SVC.", "foo.ns.svc.example",
		"x.Svc.ClUsTeR.LOCAL.", "foo.cluster.local", "cluster.local", "metadata.google.internal",
		"BAO.INTERNAL.", "casdoor.internal", "api.example", "alias.test", "10.5.0.2", "::ffff:10.5.0.3",
		"10.5.0.4", "10.0.0.1", "10.96.0.7", "::ffff:10.96.0.7", "fd12::9", "8.8.4.6",
		"127.0.0.1", "::1", "::ffff:127.0.0.1", "169.254.169.254", "::ffff:169.254.169.254",
		"fe80::1", "fe80::2%eth0", "fd00:ec2::254", "fd20:ce::254", "fd00:ec2::23", "100.100.100.200", "100.96.0.96", "168.63.129.16",
		"0.0.0.0", "::", "224.0.0.1", "ff02::1", "100.64.0.1", "192.0.2.1", "64:ff9b::a00:1",
		"2002:a60:7::", "2001::5601:5601", "fd00::5efe:a60:7",
	} {
		check(p, host, false)
	}
	for _, host := range []string{"10.1.2.3", "192.168.5.5", "172.16.9.9", "::ffff:10.1.2.3", "fd01::2"} {
		check(MCPProbePolicy{}, host, false)
		check(p, host, true)
	}
	check(MCPProbePolicy{}, "93.184.216.34", true)
	p.PrivateCIDRs = []netip.Prefix{netip.MustParsePrefix("10.1.2.3/32")}
	check(p, "10.1.2.4", false)
}

func TestMCPProbeAllowlistedServer(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != "mcp.vpc.test" || r.Method != http.MethodPost {
			t.Errorf("unexpected request %s %s", r.Method, r.Host)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	p := MCPProbePolicy{PrivateCIDRs: []netip.Prefix{netip.MustParsePrefix("10.8.1.4/32")}}
	calls := 0
	resolve := func(_ context.Context, host string) ([]net.IPAddr, error) {
		if host != "mcp.vpc.test." {
			t.Errorf("non-absolute query %q", host)
		}
		calls++
		good := net.IPAddr{IP: net.ParseIP("::ffff:10.8.1.4")}
		bad := net.IPAddr{IP: net.ParseIP("::ffff:10.8.1.5")}
		switch calls {
		case 1:
			return []net.IPAddr{good}, nil
		case 2:
			return []net.IPAddr{bad}, nil
		case 3:
			return []net.IPAddr{good, bad}, nil
		default:
			good.Zone = "eth0"
			return []net.IPAddr{good}, nil
		}
	}
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
		d := p.dialer(resolve)
		d.dialOne = func(ctx context.Context, network, addr string) (net.Conn, error) {
			if addr != "10.8.1.4:80" {
				t.Errorf("unexpected socket address %q", addr)
			}
			return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
		}
		return d.DialContext(ctx, network, addr)
	}}}
	for i := 1; i <= 4; i++ {
		resp, err := client.Post("http://mcp.vpc.test", "application/json", nil)
		if resp != nil {
			resp.Body.Close()
		}
		if calls != i || (i == 1 && (err != nil || resp.StatusCode != 204)) || (i > 1 && !errors.Is(err, ErrRefused)) {
			t.Fatalf("attempt %d: %d lookups, response %v, error %v", i, calls, resp, err)
		}
	}
}

func TestMCPProbeRefusesResolvableServiceName(t *testing.T) {
	p := MCPProbePolicy{PrivateCIDRs: []netip.Prefix{netip.MustParsePrefix("10.8.1.4/32")}}
	lookups := 0
	d := p.dialer(func(context.Context, string) ([]net.IPAddr, error) {
		lookups++
		return []net.IPAddr{{IP: net.ParseIP("10.8.1.4")}}, nil
	})
	connected := errors.New("reached allowed address")
	d.dialOne = func(context.Context, string, string) (net.Conn, error) { return nil, connected }
	if _, err := d.DialContext(t.Context(), "tcp", "mcp.vpc.test:80"); !errors.Is(err, connected) {
		t.Fatalf("private control never reached the dialer: %v", err)
	}
	for _, host := range []string{"openbao.default.svc", "OpenBao.Default.SVC."} {
		if _, err := d.DialContext(t.Context(), "tcp", host+":80"); !errors.Is(err, ErrRefused) || lookups != 1 {
			t.Errorf("expected %s to be refused before resolution, got %v with %d total lookups", host, err, lookups)
		}
	}
}
