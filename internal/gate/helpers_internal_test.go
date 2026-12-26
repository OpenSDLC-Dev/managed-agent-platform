package gate

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/dialguard"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/egress"
)

// An absolute HTTPS URI in a proxy request leaves the request readable by
// the gate. TLS on the outbound hop starts after substitution.
func TestGateAbsoluteHTTPSSubstitutesBeforeOriginTLS(t *testing.T) {
	const marker, value = "vltph_absolute_demo", "fixture-only"
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || r.TLS == nil || string(body) != value || r.Header.Get("Authorization") != "Bearer "+value {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer origin.Close()
	host, _, err := net.SplitHostPort(origin.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	g := New(Config{
		Networking: domain.Networking{Type: domain.NetLimited, AllowedHosts: []string{host}},
		IPAllowed: func(ip net.IP) error {
			if ip.IsLoopback() {
				return nil
			}
			return errors.New("expected a local test origin")
		},
		Credentials: []egress.Credential{{
			Placeholder: marker, Secret: value, Hosts: egress.NewHostSet([]string{host}), Header: true, Body: true,
		}},
	})
	// Trust the fixture's certificate only on this gate's transport.
	tr := g.transport.(*http.Transport)
	tr.TLSClientConfig = origin.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	defer tr.CloseIdleConnections()
	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, origin.URL+"/", strings.NewReader(marker))
	r.TLS = nil // The client-to-gate hop carries plain HTTP.
	r.Header.Set("Authorization", "Bearer "+marker)
	w := httptest.NewRecorder()
	g.ServeHTTP(w, r)
	if w.Code != http.StatusNoContent {
		t.Fatalf("expected substitution on an absolute-form proxy request, got %d", w.Code)
	}
}

func TestDefaultTransportConfig(t *testing.T) {
	g := New(Config{})
	tr, ok := g.transport.(*http.Transport)
	if !ok {
		t.Fatalf("default transport is %T, want *http.Transport", g.transport)
	}
	// A transparent forward proxy must not negotiate/undo compression itself, and
	// must bound a stalled origin's time-to-response-headers.
	if !tr.DisableCompression {
		t.Error("default transport must set DisableCompression so responses forward verbatim")
	}
	if tr.ResponseHeaderTimeout != 60*time.Second {
		t.Errorf("default ResponseHeaderTimeout = %v, want 60s", tr.ResponseHeaderTimeout)
	}
}

// The connect phase has a bound of its own. The transport's timeouts start
// after it, and the gate owns its dialer outright, so nothing else can supply
// one: a dial to an address that blackholes packets would otherwise be bounded
// only by the request context, which the sandbox controls.
func TestTheGatesDialerBoundsTheConnectPhase(t *testing.T) {
	d := newDialer(dialguard.IPAllowed)
	if d.Timeout <= 0 {
		t.Errorf("dialer Timeout = %v, want a finite bound on the connect phase", d.Timeout)
	}
	if d.Allow == nil {
		t.Error("dialer has no Allow, so the address floor never runs")
	}
}

func TestDefaultTunnelIdleTimeout(t *testing.T) {
	g := New(Config{})
	if g.tunnelIdle != defaultTunnelIdleTimeout {
		t.Errorf("default tunnel idle timeout = %v, want %v", g.tunnelIdle, defaultTunnelIdleTimeout)
	}
	// The default must tolerate quiet stretches of a long-lived interactive TLS
	// session; a sub-minute cut would sever them.
	if defaultTunnelIdleTimeout < time.Minute {
		t.Errorf("defaultTunnelIdleTimeout = %v is too aggressive for long-lived TLS", defaultTunnelIdleTimeout)
	}
}

func TestHostOnly(t *testing.T) {
	cases := map[string]string{
		"example.com:443": "example.com",
		"example.com":     "example.com", // no port
		"10.1.2.3:8080":   "10.1.2.3",
	}
	for in, want := range cases {
		if got := hostOnly(in); got != want {
			t.Errorf("hostOnly(%q) = %q, want %q", in, got, want)
		}
	}
}

// The port a plain-HTTP request is admitted on when its absolute-form url
// carries none. handleConnect hard-codes 443, so https here is reachable only
// through an absolute-form `GET https://host/` — which is why it has a test of
// its own rather than riding one of the proxy-client tests.
func TestDefaultPort(t *testing.T) {
	cases := map[string]string{"https": "443", "HTTPS": "443", "http": "80", "": "80"}
	for scheme, want := range cases {
		if got := defaultPort(scheme); got != want {
			t.Errorf("defaultPort(%q) = %q, want %q", scheme, got, want)
		}
	}
}

func TestPortOnly(t *testing.T) {
	cases := map[string]string{
		"example.com:443": "443",
		// A url written `http://h:/` reaches the handler with an empty port that
		// SplitHostPort accepts, so this is a request shape and not an
		// impossible state: it must not read as some default.
		"example.com:": "",
		"example.com":  "",
	}
	for in, want := range cases {
		if got := portOnly(in); got != want {
			t.Errorf("portOnly(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestAddrWithPort(t *testing.T) {
	if got := addrWithPort("example.com", "443"); got != "example.com:443" {
		t.Errorf("addrWithPort default port = %q", got)
	}
	if got := addrWithPort("example.com:8443", "443"); got != "example.com:8443" {
		t.Errorf("addrWithPort existing port = %q, want it kept", got)
	}
}

func TestRemoveHopByHop(t *testing.T) {
	h := http.Header{}
	h.Set("Connection", "X-Custom, Keep-Alive")
	h.Set("X-Custom", "drop-me")      // named in Connection → hop-by-hop for this hop
	h.Set("Proxy-Connection", "1")    // always hop-by-hop
	h.Set("Authorization", "keep-me") // end-to-end
	removeHopByHop(h)
	for _, gone := range []string{"Connection", "X-Custom", "Proxy-Connection"} {
		if h.Get(gone) != "" {
			t.Errorf("%s should have been stripped", gone)
		}
	}
	if h.Get("Authorization") != "keep-me" {
		t.Error("Authorization is end-to-end and must survive forwarding")
	}
}

// The MCP set answers a host the way an operator's allowed_hosts does — case and
// a trailing dot are not what tells two names apart — so a declaration and the
// request that uses it need not be spelled identically. Driven at the policy,
// because a proxy test reaches an httptest origin by address and an address has
// neither case nor a trailing dot.
func TestTheMCPSetNormalizesAHostLikeTheOperatorsList(t *testing.T) {
	p := newPolicy(
		domain.Networking{Type: domain.NetLimited, AllowMCPServers: true},
		[]string{"MCP.Example.com.:8443"})

	for _, host := range []string{"mcp.example.com", "MCP.Example.com", "mcp.example.com."} {
		if got := p.admit(host, "8443"); got != admitMCP {
			t.Errorf("admit(%q, 8443) = %v, want %v", host, got, admitMCP)
		}
	}
	// The port is canonical on both sides for the same reason: Go's dialer
	// resolves `08443` to 8443, so a request written that way goes exactly where
	// the declaration says.
	if got := p.admit("mcp.example.com", "08443"); got != admitMCP {
		t.Errorf("a leading-zero spelling of the declared port gave %v", got)
	}
	// The port is still exact, and a neighbouring name is still not the name.
	if got := p.admit("mcp.example.com", "22"); got != admitNone {
		t.Errorf("a second port on the declared host gave %v", got)
	}
	if got := p.admit("evil.mcp.example.com", "8443"); got != admitNone {
		t.Errorf("a subdomain of the declared host gave %v", got)
	}
}

// UsePackageRegistries points the curated allow-set at hosts a test can serve,
// for the duration of the test. The real set names public registries, which a
// proxy test can neither resolve nor dial, and the arm worth driving through the
// proxy is the one where the request goes through — so the seam exists, but only
// under `go test`: this is a _test.go file, and the shipped gate has no way to
// reach it. Install it before gate.New, which is where newPolicy reads the set.
//
// Swapping a package-level variable is safe only while this package's tests run
// sequentially, which today they all do. A test that calls t.Parallel() and one
// that calls this would race, and the loser would be judged against the other's
// set — so give such a test its own policy through newPolicy instead.
func UsePackageRegistries(t *testing.T, hosts ...string) {
	t.Helper()
	saved := packageRegistries
	packageRegistries = egress.NewHostSet(hosts)
	t.Cleanup(func() { packageRegistries = saved })
}

// allow_package_managers opens the curated package-registry set beyond the
// operator's own allowed_hosts. Driven at the policy for the same reason the MCP
// set's normalization is — the set names real public registries, which a proxy
// test can neither resolve nor dial. What the proxy does with the answer is
// TestGateAdmitsAPackageRegistryOnlyUnderItsFlag's.
func TestThePackageRegistrySetOpensOnlyUnderItsFlag(t *testing.T) {
	limited := func(flag bool) domain.Networking {
		return domain.Networking{Type: domain.NetLimited, AllowPackageManagers: flag}
	}
	for name, tc := range map[string]struct {
		net        domain.Networking
		host, port string
		want       admission
	}{
		"the flag opens the index":             {limited(true), "pypi.org", "443", admitRegistry},
		"and the wheel CDN beside it":          {limited(true), "files.pythonhosted.org", "443", admitRegistry},
		"without the flag the index is shut":   {limited(false), "pypi.org", "443", admitNone},
		"nor is the CDN open without it":       {limited(false), "files.pythonhosted.org", "443", admitNone},
		"a control host is refused either way": {limited(true), "example.com", "443", admitNone},
		// Host-shaped, not endpoint-shaped: the recording's probes say which
		// hosts the flag opens and nothing about a port, and an operator's own
		// entry opens every port on its host. The MCP set is the port-scoped one,
		// because an agent author declares an endpoint.
		"the registry is open on any port": {limited(true), "pypi.org", "8080", admitRegistry},
		// Exact hosts, no suffix rule: `files.pythonhosted.org` is an entry, not
		// evidence that `*.pythonhosted.org` is one.
		"a subdomain of a registry is not the registry": {limited(true), "evil.pypi.org", "443", admitNone},
		"nor is the CDN's parent domain":                {limited(true), "pythonhosted.org", "443", admitNone},
		// The set reaches past package registries, and the two groups that do
		// are classified like the rest — floored and resolved absolutely, not
		// waved through because they are famous.
		"a source forge is the registry class too": {limited(true), "github.com", "443", admitRegistry},
		"and so is a container registry":           {limited(true), "ghcr.io", "443", admitRegistry},
		// A widening flag cannot make an unrecognized policy recognized, and
		// `unrestricted` already admits every host.
		"an unknown policy stays closed": {
			domain.Networking{Type: "bogus", AllowPackageManagers: true}, "pypi.org", "443", admitNone},
		"unrestricted admits it": {
			domain.Networking{Type: domain.NetUnrestricted, AllowPackageManagers: true}, "pypi.org", "443", admitUnrestricted},
		"an explicit entry takes precedence over the registry": {
			domain.Networking{Type: domain.NetLimited, AllowPackageManagers: true,
				AllowedHosts: []string{"pypi.org"}}, "pypi.org", "443", admitAllowedHost},
	} {
		t.Run(name, func(t *testing.T) {
			if got := newPolicy(tc.net, nil).admit(tc.host, tc.port); got != tc.want {
				t.Errorf("admit(%q, %q) = %v, want %v", tc.host, tc.port, got, tc.want)
			}
		})
	}
}

// The golden list in internal/egress compares strings, and the table above spot-
// checks four of the thirty. Neither would notice an entry HostSet can never
// match — an empty label, a stray leading dot — added to the list and to the
// golden literal alike: it would be silently dead, admitting nothing, while both
// tests stayed green and the refusal test never looked at it. So every entry is
// driven through the policy that actually consults it.
func TestEveryPackageRegistryEntryReallyAdmits(t *testing.T) {
	p := newPolicy(domain.Networking{Type: domain.NetLimited, AllowPackageManagers: true}, nil)
	for _, host := range egress.PackageRegistryHosts() {
		if got := p.admit(host, "443"); got != admitRegistry {
			t.Errorf("admit(%q) = %v, want admitRegistry — the entry is in the list but matches nothing", host, got)
		}
	}
}

// Every host below was probed in the recording that sized the set and observed
// gate-refused — most of them one label away from an admitted sibling. They are
// asserted rather than left to the list's own reading because each is exactly
// what a later contributor would add for symmetry: the apex under an admitted
// pair, the test instance beside the real one, the other distribution's mirror,
// the ecosystem whose neighbours are all open. A guessed entry widens a
// `limited` sandbox past the reference, which is the one direction this gate
// must not err in (#594).
func TestThePackageRegistrySetStillRefusesWhatTheRecordingSawRefused(t *testing.T) {
	p := newPolicy(domain.Networking{Type: domain.NetLimited, AllowPackageManagers: true}, nil)
	for _, host := range []string{
		// Apexes and test instances beside an admitted name.
		"test.pypi.org", "test-files.pythonhosted.org", "pypi.python.org",
		"npmjs.org", "www.npmjs.com", "registry.npmjs.com", "yarnpkg.com",
		"golang.org",
		// Siblings on a shared domain: raw. and objects. are open, these are not.
		"gist.githubusercontent.com", "pkg-containers.githubusercontent.com",
		// The alias a client is redirected away from, where the target is open.
		"index.docker.io",
		// apt is Ubuntu's alone, and not all of Ubuntu's.
		"deb.debian.org", "ftp.debian.org", "cdn-aws.deb.debian.org",
		"ports.ubuntu.com", "azure.archive.ubuntu.com", "esm.ubuntu.com",
		"changelogs.ubuntu.com", "keyserver.ubuntu.com",
		// Whole ecosystems whose neighbours are open.
		"api.nuget.org", "pub.dev", "hex.pm", "cdn.cocoapods.org", "deno.land",
		"cran.r-project.org", "metacpan.org", "dl-cdn.alpinelinux.org",
		"conda.anaconda.org", "clojars.org", "search.maven.org", "oss.sonatype.org",
		"cdn.jsdelivr.net", "unpkg.com", "sourceforge.net",
	} {
		if got := p.admit(host, "443"); got != admitNone {
			t.Errorf("admit(%q) = %v, but the recording saw it refused — the flag must fail closed on it (#594)", host, got)
		}
	}
}

// Admission is the step that gates everything after it, which is what made the
// Unicode fold worth fixing before this set shipped rather than after. A request
// to an IDN alias of a curated host normalized onto that host, so the gate
// admitted it — and only an admitted request reaches the substitution engine,
// where a credential scoped to the ASCII name would then be handed to a dial Go
// resolves, via IDNA, to a wholly different and registerable domain. The alias
// must be refused outright (#606).
func TestAnIDNAliasOfACuratedHostIsNotAdmitted(t *testing.T) {
	p := newPolicy(domain.Networking{Type: domain.NetLimited, AllowPackageManagers: true}, nil)
	for _, alias := range []string{
		"g\u0130thub.com", // U+0130 folds to "i" under Unicode, not under DNS
		"pyp\u0130.org",
		"crates.\u0130o",
	} {
		if got := p.admit(alias, "443"); got != admitNone {
			t.Errorf("admit(%q) = %v, want admitNone — it is not the ASCII host it folds to (#606)", alias, got)
		}
	}

	// The ASCII spellings, upper-cased and dotted, still resolve to the entry.
	for _, real := range []string{"GitHub.com", "PyPI.org.", "crates.io"} {
		if got := p.admit(real, "443"); got != admitRegistry {
			t.Errorf("admit(%q) = %v, want admitRegistry — ASCII folding must still work", real, got)
		}
	}
}

// String names the class in a failure message. It lives in the test file because
// only a test ever formats an admission: the gate switches on it, never prints
// it, and a Stringer no production path can reach would be dead weight in
// policy.go.
func (a admission) String() string {
	switch a {
	case admitNone:
		return "admitNone"
	case admitUnrestricted:
		return "admitUnrestricted"
	case admitAllowedHost:
		return "admitAllowedHost"
	case admitMCP:
		return "admitMCP"
	case admitRegistry:
		return "admitRegistry"
	}
	return "admission(" + strconv.Itoa(int(a)) + ")"
}

// TestTheRefusalCarriesTheRecordedWording pins the constant itself. Every other
// assertion in this package matches a substring of it, which would survive a
// change to the clause around it — and the wording is the whole point: it is
// what a recording of the reference produced (#570, 2026-09-03), quoted rather
// than composed.
func TestTheRefusalCarriesTheRecordedWording(t *testing.T) {
	const recorded = "Destination IP is in a private/reserved range"
	if refusedBody != recorded {
		t.Errorf("refusedBody = %q, want the reference's own wording %q", refusedBody, recorded)
	}
}

// TestOnlyTheFloorsOwnRefusalGetsTheFloorsAnswer. dialguard.ErrRefused is wider
// than the floor: it also wraps an authority the dialler could not split and a
// lookup that returned no address of a usable family. The second is raised
// before Allow runs at all. Only the floor's refusal of a resolved address
// produces the floor's 403 response.
func TestOnlyTheFloorsOwnRefusalGetsTheFloorsAnswer(t *testing.T) {
	for name, tc := range map[string]struct {
		err        error
		wantStatus int
		wantBody   string
	}{
		"the floor refused an address it read": {
			fmt.Errorf("%w: %w", errFloorRefused, dialguard.ErrRefused),
			http.StatusForbidden, refusedBody,
		},
		"an authority the dialler could not read": {
			fmt.Errorf("dial target is not a usable address: %w", dialguard.ErrRefused),
			http.StatusBadGateway, "cannot reach host",
		},
		"a lookup with no address of a usable family": {
			fmt.Errorf("dial target has no suitable address: %w", dialguard.ErrRefused),
			http.StatusBadGateway, "cannot reach host",
		},
		"an ordinary dial failure": {
			errors.New("connection refused"),
			http.StatusBadGateway, "cannot reach host",
		},
	} {
		t.Run(name, func(t *testing.T) {
			w := httptest.NewRecorder()
			refusedOrUnreachable(w, tc.err)
			if w.Code != tc.wantStatus {
				t.Errorf("status = %d, want %d", w.Code, tc.wantStatus)
			}
			if got := strings.TrimSpace(w.Body.String()); got != tc.wantBody {
				t.Errorf("body = %q, want %q", got, tc.wantBody)
			}
		})
	}
}

// TestAnAuthorityWithNoHostIsRefusedByThePolicy drives the empty authority where
// it is now decided. admitAll answered before any host was examined, so
// `CONNECT :443` came back admitted and ":443" is Go's local-system dial form.
// Refusing it in admit rather than in the two handlers is what makes a caller
// added later inherit it — and what lets it be driven here rather than only
// through a raw listener.
func TestAnAuthorityWithNoHostIsRefusedByThePolicy(t *testing.T) {
	for name, p := range map[string]*policy{
		"unrestricted": newPolicy(domain.Networking{Type: domain.NetUnrestricted}, nil),
		"limited":      newPolicy(domain.Networking{Type: domain.NetLimited, AllowedHosts: []string{"ok.example"}}, nil),
	} {
		if got := p.admit("", "443"); got != admitNone {
			t.Errorf("%s: admit(\"\", 443) = %v, want admitNone", name, got)
		}
	}
	// And the host half is untouched: unrestricted still admits a name nobody
	// listed, which is the reference's own answer.
	if got := newPolicy(domain.Networking{Type: domain.NetUnrestricted}, nil).admit("anything.example", "443"); got != admitUnrestricted {
		t.Errorf("admit of a named host under unrestricted = %v, want admitUnrestricted", got)
	}
}

// Use a local resolver stub for refused dials and check public admission
// directly so the positive control never opens a socket.
func TestAllowedHostsAddressFloor(t *testing.T) {
	for _, tc := range []struct {
		name, entry, host, ip string
		refused               bool
	}{
		{"link-local literal", "169.254.0.42", "169.254.0.42", "169.254.0.42", true},
		{"wildcard resolving to loopback", "*.example.com", "api.example.com", "127.0.0.1", true},
		{"public host", "example.com", "example.com", "93.184.216.34", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newPolicy(domain.Networking{Type: domain.NetLimited, AllowedHosts: []string{tc.entry}}, nil)
			how := p.admit(tc.host, "443")
			if how != admitAllowedHost {
				t.Fatalf("admit(%q) = %v, want allowed_hosts match", tc.host, how)
			}
			ctx := withAdmission(t.Context(), how)
			d := newDialer(dialguard.IPAllowed)
			if !tc.refused {
				if err := d.Allow(ctx, net.ParseIP(tc.ip)); err != nil {
					t.Errorf("floor(%s) = %v, want public address admitted", tc.ip, err)
				}
				return
			}
			var lookedUp string
			d.Lookup = func(_ context.Context, host string) ([]net.IPAddr, error) {
				lookedUp = host
				return []net.IPAddr{{IP: net.ParseIP(tc.ip)}}, nil
			}
			conn, err := d.DialContext(ctx, "tcp", net.JoinHostPort(tc.host, "443"))
			if conn != nil {
				conn.Close()
			}
			if net.ParseIP(tc.host) == nil && lookedUp != tc.host {
				t.Errorf("looked up %q, want %q", lookedUp, tc.host)
			}
			if !errors.Is(err, errFloorRefused) {
				t.Errorf("DialContext(%s) = %v, want floor refusal", tc.host, err)
			}
		})
	}
}

// egress.AbsoluteDialAddress is applied to a dial address and to nothing else, so every address
// shape that is not a resolvable multi-label DNS name has to come back byte for
// byte — for those a trailing dot can only break the dial, and the gate opens
// every socket through this one wrapper.
func TestRootedNameLeavesEverythingThatIsNotADNSNameAlone(t *testing.T) {
	for _, tc := range []struct{ addr, want string }{
		// The one shape that changes: a multi-label name, which is all the
		// curated set holds.
		{"pypi.org:443", "pypi.org.:443"},
		{"files.pythonhosted.org:80", "files.pythonhosted.org.:80"},
		// A spelling the host set admits (CanonicalLookup lowercases) and the
		// resolver answers case-insensitively, so it must root like any other.
		{"PYPI.ORG:443", "PYPI.ORG.:443"},
		// Already absolute — so this is idempotent, and a request the sandbox
		// spelled with the dot itself is not double-rooted.
		{"pypi.org.:443", "pypi.org.:443"},
		// An address literal has no name to resolve: a colon catches the IPv6
		// spellings, including a zone-scoped one net.ParseIP rejects, and ParseIP
		// catches the IPv4 one that a dot would otherwise send through.
		{"127.0.0.1:443", "127.0.0.1:443"},
		{"[::1]:443", "[::1]:443"},
		{"[fe80::1%eth0]:443", "[fe80::1%eth0]:443"},
		// Not host:port at all: the double-bracketed form addrWithPort makes of an
		// already-bracketed host, and an address carrying no port.
		{"[[::1]]:443", "[[::1]]:443"},
		{"no-port", "no-port"},
		// No host at all — caught by the same no-dot rule as a single label.
		{":443", ":443"},
		// A short name is no longer a valid MCP declaration.
		{"nexus:8080", "nexus:8080"},
	} {
		if got := egress.AbsoluteDialAddress(tc.addr); got != tc.want {
			t.Errorf("egress.AbsoluteDialAddress(%q) = %q, want %q", tc.addr, got, tc.want)
		}
	}
}

// errSpyDial is what the spy dialler below answers with; it opens no socket, so
// the rooting is observed on the address it was handed rather than on a
// connection.
var errSpyDial = errors.New("the spy dialler opens no sockets")

// Only the admitted dial address changes. The original request stays intact.
func TestRegistryAndMCPDialsAreRooted(t *testing.T) {
	var saw string
	dial := rootedDial(func(_ context.Context, _, addr string) (net.Conn, error) {
		saw = addr
		return nil, errSpyDial
	})
	marked := func(a admission) context.Context {
		return withAdmission(context.Background(), a)
	}

	for name, tc := range map[string]struct {
		ctx  context.Context
		want string
	}{
		"a registry dial is rooted":                {marked(admitRegistry), "pypi.org.:443"},
		"an MCP dial is rooted":                    {marked(admitMCP), "pypi.org.:443"},
		"nor is an operator's own host":            {marked(admitAllowedHost), "pypi.org:443"},
		"nor is unrestricted":                      {marked(admitUnrestricted), "pypi.org:443"},
		"and an unmarked context asks for nothing": {context.Background(), "pypi.org:443"},
	} {
		t.Run(name, func(t *testing.T) {
			saw = ""
			if _, err := dial(tc.ctx, "tcp", "pypi.org:443"); !errors.Is(err, errSpyDial) {
				t.Fatalf("dial error = %v, want the spy's", err)
			}
			if saw != tc.want {
				t.Errorf("the base dialler saw %q, want %q", saw, tc.want)
			}
		})
	}
}

// The wiring rung: the gate has two dial paths — handleConnect calls g.dial and
// handlePlain goes through the transport — and the rooting has to be on both.
// One wrapper covers them because they are the same function value, which is
// asserted here as well as exercised: a transport handed the unwrapped dialler
// would still serve every existing test.
//
// The first label is one byte past the 63 a DNS label may hold, so no query
// can encode it: Go's own resolver refuses the name before sending one, and a C
// resolver's compressor fails the same way, which is what keeps this off the
// network and off a build machine's DNS. What comes back is the resolver naming
// what it was asked to look up, and that is the rooted spelling if and only if
// the wrapper ran.
//
// The pointer check beside it identifies the function, not the closure, which
// is all that is needed: an unwrapped net.Dialer.DialContext in either field is
// a different function and shows up here.
func TestBothDialPathsCarryTheRooting(t *testing.T) {
	g := New(Config{})
	if reflect.ValueOf(g.dial).Pointer() !=
		reflect.ValueOf(g.transport.(*http.Transport).DialContext).Pointer() {
		t.Error("the transport dials through a different function than handleConnect does")
	}

	name := strings.Repeat("a", 64) + ".invalid"
	ctx := withAdmission(context.Background(), admitRegistry)
	_, err := g.dial(ctx, "tcp", name+":80")
	var dnsErr *net.DNSError
	if !errors.As(err, &dnsErr) {
		t.Fatalf("dial error = %v (%T), want a *net.DNSError naming what was looked up", err, err)
	}
	if dnsErr.Name != name+"." {
		t.Errorf("the resolver was asked for %q, want %q", dnsErr.Name, name+".")
	}
}

// Registry and MCP admissions both use absolute DNS names.
func TestARegistryAnAgentAlsoDeclaresIsStillTheRegistrys(t *testing.T) {
	p := newPolicy(
		domain.Networking{Type: domain.NetLimited, AllowMCPServers: true, AllowPackageManagers: true},
		[]string{"pypi.org:443", "mcp.example.com:443"})

	if got := p.admit("pypi.org", "443"); got != admitRegistry {
		t.Errorf("a declared registry host admitted as %v, want %v", got, admitRegistry)
	}
	// And the precedence takes nothing from the MCP set: a host only it names is
	// still its own.
	if got := p.admit("mcp.example.com", "443"); got != admitMCP {
		t.Errorf("a declared endpoint admitted as %v, want %v", got, admitMCP)
	}
}

// roundTripperFunc lets a test stand in for the gate's transport, which is the
// only way to watch what handlePlain hands its dial: that path never calls
// Gate.dial itself.
type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// Observe the admission each handler passes to its dialer.
func TestEachHandlerMarksTheAdmissionItFound(t *testing.T) {
	UsePackageRegistries(t, "pypi.org")
	g := New(Config{
		Networking: domain.Networking{
			Type:                 domain.NetLimited,
			AllowedHosts:         []string{"listed.example.com"},
			AllowMCPServers:      true,
			AllowPackageManagers: true,
		},
		MCPServerEndpoints: []string{"mcp.example.com:443"},
	})

	var saw admission
	g.dial = func(ctx context.Context, _, _ string) (net.Conn, error) {
		saw = admissionOf(ctx)
		return nil, errSpyDial
	}
	g.transport = roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		saw = admissionOf(r.Context())
		return nil, errSpyDial
	})

	// One port throughout: the MCP set is the port-scoped one, and 443 is what
	// the declaration above names on both paths.
	paths := map[string]struct {
		serve   func(http.ResponseWriter, *http.Request)
		request func(host string) *http.Request
	}{
		"CONNECT": {g.handleConnect, func(h string) *http.Request {
			// handleConnect reads the authority off r.Host, and httptest's CONNECT
			// form wants an authority rather than a URL — so set it outright
			// instead of spelling the request line two ways.
			r := httptest.NewRequest(http.MethodGet, "http://"+h+":443/", nil)
			r.Method, r.Host = http.MethodConnect, h+":443"
			return r
		}},
		"plain": {g.handlePlain, func(h string) *http.Request {
			return httptest.NewRequest(http.MethodGet, "http://"+h+":443/", nil)
		}},
	}
	for name, tc := range map[string]struct {
		host string
		want admission
	}{
		"the operator's own host":    {"listed.example.com", admitAllowedHost},
		"an agent's MCP endpoint":    {"mcp.example.com", admitMCP},
		"a curated package registry": {"pypi.org", admitRegistry},
	} {
		t.Run(name, func(t *testing.T) {
			for path, p := range paths {
				saw = admitNone
				p.serve(httptest.NewRecorder(), p.request(tc.host))
				if saw != tc.want {
					t.Errorf("the %s dial carried %v, want %v", path, saw, tc.want)
				}
			}
		})
	}
}

// Exercise both handlers with names. Loopback IPs would hide a missing
// absolute lookup, since the dialer leaves literals alone.
func TestRegistryAndMCPRequestsLeaveBothHandlersRooted(t *testing.T) {
	const registry = "registry.example.com"
	UsePackageRegistries(t, registry)
	g := New(Config{Networking: domain.Networking{
		Type:                 domain.NetLimited,
		AllowedHosts:         []string{"listed.example.com", "both.example.com"},
		AllowPackageManagers: true,
		AllowMCPServers:      true,
	}, MCPServerEndpoints: []string{"docs.example.com:443", "both.example.com:443"}})

	var saw, forwarded string
	spy := rootedDial(func(_ context.Context, _, addr string) (net.Conn, error) {
		saw = addr
		return nil, errSpyDial
	})
	g.dial = spy
	// The production transport, under a recorder: the rooting has to reach the
	// socket without reaching the request, and both halves of that are only
	// visible if the real RoundTrip runs on the way to the real dial.
	plain := &http.Transport{DialContext: spy}
	g.transport = roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		forwarded = r.Host + " " + r.URL.Host
		return plain.RoundTrip(r)
	})

	for name, tc := range map[string]struct{ host, want string }{
		"a curated registry is rooted on the way out": {registry, registry + ".:443"},
		"an MCP endpoint":                          {"docs.example.com", "docs.example.com.:443"},
		"an MCP endpoint also on the allowed list": {"both.example.com", "both.example.com.:443"},
		"the operator's own host is not":           {"listed.example.com", "listed.example.com:443"},
	} {
		t.Run(name, func(t *testing.T) {
			connect := httptest.NewRequest(http.MethodGet, "http://"+tc.host+":443/", nil)
			connect.Method, connect.Host = http.MethodConnect, tc.host+":443"
			for path, req := range map[string]*http.Request{
				"CONNECT": connect,
				"plain":   httptest.NewRequest(http.MethodGet, "http://"+tc.host+":443/", nil),
			} {
				saw = ""
				if path == "CONNECT" {
					g.handleConnect(httptest.NewRecorder(), req)
				} else {
					g.handlePlain(httptest.NewRecorder(), req)
				}
				if saw != tc.want {
					t.Errorf("the %s dial reached the socket as %q, want %q", path, saw, tc.want)
				}
				// Nothing the origin sees may move: the rooted spelling belongs to
				// the dial alone, or a virtual-hosted origin answers the wrong site
				// and a certificate stops matching.
				if path == "plain" {
					if want := tc.host + ":443 " + tc.host + ":443"; forwarded != want {
						t.Errorf("the forwarded request carried %q, want %q", forwarded, want)
					}
				}
			}
		})
	}
}

// handleConnect admits a host by its canonical name, so it has to dial that
// name: the two can differ by a whole name rather than by case, and dialling
// what the sandbox typed would leave every widening the canonical comparison
// buys a promise the connection does not keep. handlePlain has no equivalent
// row because it never calls Gate.dial with the request's authority —
// net/http canonicalizes the address before the gate's dialler sees it, which
// TestRegistryAndMCPRequestsLeaveBothHandlersRooted already drives through both paths.
func TestConnectDialsTheNameItAdmitted(t *testing.T) {
	g := New(Config{Networking: domain.Networking{
		Type: domain.NetLimited,
		// The scoped entries carry the zone exactly as the request spells it:
		// a zone names a local interface and is case-sensitive, so neither the
		// admission nor the dial folds it. They are a *stored* configuration,
		// not one a create could write — CanonicalEntry refuses an entry holding
		// a ":" — so what these rows pin is the path a row from before plan 43
		// takes, which parseNetworking carries through unchanged.
		AllowedHosts: []string{"xn--bcher-kva.example", "example.com",
			"fe80::1%Eth0", "fe80::1%25Eth0"},
	}})
	var saw string
	g.dial = rootedDial(func(_ context.Context, _, addr string) (net.Conn, error) {
		saw = addr
		return nil, errSpyDial
	})

	for name, tc := range map[string]struct{ authority, want string }{
		"a U-label is dialled as the A-label that admitted it": {
			"b\u00fccher.example:443", "xn--bcher-kva.example:443"},
		"a soft hyphen is dropped rather than looked up": {
			"exa\u00admple.com:443", "example.com:443"},
		"an ideographic full stop is dialled as a dot": {
			"example\u3002com:443", "example.com:443"},
		"an ASCII host is dialled exactly as it was typed": {
			"example.com:443", "example.com:443"},
		// A zone identifier names a local interface and is case-sensitive, so
		// the canonical name of a scoped address keeps it byte for byte — and,
		// since the same function decides admission, an entry naming %Eth0 no
		// longer admits a request for %eth0 either. Both spellings a CONNECT
		// authority can carry are driven: hostOnly splits the brackets off but
		// decodes nothing, so the "%25" of a URI-form zone reaches the dial as
		// written too.
		"a scoped address keeps its zone exactly": {
			"[fe80::1%Eth0]:443", "[fe80::1%Eth0]:443"},
		"a percent-encoded zone is not decoded either": {
			"[fe80::1%25Eth0]:443", "[fe80::1%25Eth0]:443"},
	} {
		t.Run(name, func(t *testing.T) {
			saw = ""
			r := httptest.NewRequest(http.MethodGet, "http://example.com/", nil)
			r.Method, r.Host = http.MethodConnect, tc.authority
			w := httptest.NewRecorder()
			g.handleConnect(w, r)
			if w.Code != http.StatusBadGateway {
				t.Fatalf("CONNECT %s answered %d, want %d — the request never reached the dial",
					tc.authority, w.Code, http.StatusBadGateway)
			}
			if saw != tc.want {
				t.Errorf("CONNECT %s dialled %q, want %q", tc.authority, saw, tc.want)
			}
		})
	}
}

// A CONNECT authority made only of code points UTS46 deletes canonicalizes to
// the empty string, and net.JoinHostPort("", "443") is ":443" — an address Go's
// resolver reads as the unspecified one, so the dial would leave for a
// destination the policy never saw and, on this host, a local service. The
// authority goes out as written instead, and fails to resolve as it did before
// there was a canonical dial at all. Driven under `unrestricted`, the only
// policy that admits such a host: `limited` refuses an empty canonical name at
// the matcher.
func TestAnAuthorityThatCanonicalizesAwayIsDialledAsWritten(t *testing.T) {
	g := New(Config{Networking: domain.Networking{Type: domain.NetUnrestricted}})
	var saw string
	g.dial = rootedDial(func(_ context.Context, _, addr string) (net.Conn, error) {
		saw = addr
		return nil, errSpyDial
	})

	r := httptest.NewRequest(http.MethodGet, "http://example.com/", nil)
	r.Method, r.Host = http.MethodConnect, "\u00ad:443"
	w := httptest.NewRecorder()
	g.handleConnect(w, r)

	if w.Code != http.StatusBadGateway {
		t.Fatalf("CONNECT answered %d, want %d — the request never reached the dial",
			w.Code, http.StatusBadGateway)
	}
	if want := "\u00ad:443"; saw != want {
		t.Errorf("dialled %q, want %q — an empty canonical host is the unspecified address", saw, want)
	}
}

// The MCP endpoint map answers a host the way the HostSet does, and it is not a
// no-op for it to do so: admit hands endpointKey the host the sandbox wrote,
// which never passed the control plane's entry grammar. A declaration and a
// request that name one host in two alphabets have to meet.
func TestTheMCPSetAnswersAHostByItsCanonicalName(t *testing.T) {
	p := newPolicy(
		domain.Networking{Type: domain.NetLimited, AllowMCPServers: true},
		[]string{"xn--bcher-kva.example:8443"})

	for _, host := range []string{
		"xn--bcher-kva.example", "b\u00fccher.example", "B\u00dcCHER.example", "b\u00fccher.example.",
	} {
		if got := p.admit(host, "8443"); got != admitMCP {
			t.Errorf("admit(%q, 8443) = %v, want %v", host, got, admitMCP)
		}
	}
	// A different name is still a different name.
	if got := p.admit("b\u00fccher.example.evil", "8443"); got != admitNone {
		t.Errorf("a neighbouring name gave %v", got)
	}
}

func TestMCPResolutionDoesNotGrantAccess(t *testing.T) {
	const host = "docs.tools.svc.cluster.local"
	for _, tc := range []struct {
		name        string
		network     domain.Networking
		want, other admission
	}{
		{"unrestricted", domain.Networking{Type: domain.NetUnrestricted}, admitMCP, admitUnrestricted},
		{"explicit", domain.Networking{Type: domain.NetLimited, AllowedHosts: []string{"*.tools.svc.cluster.local"}}, admitMCP, admitAllowedHost},
		{"only the flag", domain.Networking{Type: domain.NetLimited, AllowMCPServers: true}, admitMCP, admitNone},
		{"flag off", domain.Networking{Type: domain.NetLimited}, admitNone, admitNone},
		{"invalid policy", domain.Networking{Type: "other", AllowMCPServers: true}, admitNone, admitNone},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newPolicy(tc.network, []string{host + ":8443"})
			if got := p.admit(host+".", "08443"); got != tc.want || got.rooted() != (tc.want == admitMCP) {
				t.Fatalf("declared port: got %v, want %v", got, tc.want)
			}
			if got := p.admit(host, "443"); got != tc.other || got.rooted() {
				t.Fatalf("other port: got %v, want %v", got, tc.other)
			}
		})
	}
	p := newPolicy(domain.Networking{Type: domain.NetLimited, AllowMCPServers: true}, []string{"local:443", "[2001:db8::2]:443"})
	for _, host := range []string{"local", "2001:db8::2"} {
		if got := p.admit(host, "443"); got != admitNone {
			t.Errorf("unexpected grant on %q: %v", host, got)
		}
	}
}

func TestMCPResolutionAcrossPolicyChanges(t *testing.T) {
	const host = "docs.example"
	listed := Config{Networking: domain.Networking{Type: domain.NetLimited, AllowedHosts: []string{host}}}
	declared := listed
	declared.MCPServerEndpoints = []string{host + ":443"}
	for _, tc := range []struct {
		name          string
		before, after Config
	}{
		{"added", listed, declared},
		{"removed but still listed", declared, listed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := New(tc.before)
			ctx := withDialTarget(t.Context(), dialTarget{host: host, port: "443"})
			ctx = withAdmission(ctx, g.snap.Load().policy.admit(host, "443"))
			g.Update(tc.after)
			// Use an invalid DNS label to observe the lookup name locally.
			name := strings.Repeat("a", 64) + ".invalid"
			_, err := g.dial(ctx, "tcp", name+":443")
			var dnsErr *net.DNSError
			if !errors.As(err, &dnsErr) || dnsErr.Name != name+"." {
				t.Fatalf("expected absolute lookup across refresh, got %v", err)
			}
		})
	}
}
