package federation

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/dialguard"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/identity"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/identity/identitytest"
)

func readKeys(t *testing.T, p *identitytest.IdP) []byte {
	t.Helper()
	res, err := p.Client().Get(p.JWKSURL())
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestIssuerModes(t *testing.T) {
	p := identitytest.NewIdP(t)
	var set JWKS
	if err := json.Unmarshal(readKeys(t, p), &set); err != nil {
		t.Fatal(err)
	}
	set.Type = "inline"
	mk := func(s JWKS) Issuer {
		return Issuer{URL: "https://private:8443/issuer", Source: s, CheckJTI: true, MaxLifetime: 3600}
	}
	inline := mk(set)
	if err := inline.Normalize(); err != nil {
		t.Fatal(err)
	}
	r := NewResolver()
	r.transport = func(*tls.Config) http.RoundTripper { panic("inline made an outbound request") }
	if _, err := r.resolve(t.Context(), inline); err != nil {
		t.Fatal(err)
	}
	public := "https://example.com/keys"
	for _, src := range []JWKS{
		{Type: "explicit_url", URL: public}, {Type: "discovery", DiscoveryBase: "https://example.com/issuer/"},
	} {
		i := mk(src)
		if err := i.Normalize(); err != nil {
			t.Errorf("%s: %v", src.Type, err)
		}
	}
	for _, src := range []JWKS{
		{}, {Type: "discovery"}, {Type: "discovery", DiscoveryBase: public + "?key=value"}, {Type: "discovery", URL: public},
		{Type: "unknown", URL: public}, {Type: "explicit_url"}, {Type: "explicit_url", URL: "http://example.com/keys"},
		{Type: "explicit_url", URL: "https://localhost/keys"}, {Type: "explicit_url", URL: "https://169.254.169.254/"},
		{Type: "explicit_url", URL: public, CA: "missing"}, {Type: "explicit_url", URL: public, Keys: set.Keys},
		{Type: "explicit_url", URL: public, DiscoveryBase: public}, {Type: "inline"}, {Type: "inline", Keys: json.RawMessage("[]")},
		{Type: "inline", URL: public, Keys: set.Keys}, {Type: "inline", Keys: set.Keys, CA: "x"},
	} {
		i := mk(src)
		if i.Normalize() == nil {
			t.Errorf("invalid %q accepted", src.Type)
		}
	}
	for _, url := range []string{"", "issuer", "http://example.com", "https://user@example.com", "https://example.com?ignored", "https://example.com#"} {
		i := mk(set)
		i.URL = url
		if i.Normalize() == nil {
			t.Errorf("accepted issuer %q", url)
		}
	}
	for _, v := range []int{0, 1, 176400, 176401} {
		i := mk(set)
		i.MaxLifetime = v
		if (i.Normalize() == nil) != (v >= 1 && v <= 176400) {
			t.Errorf("lifetime %d", v)
		}
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (fn roundTrip) RoundTrip(req *http.Request) (*http.Response, error) { return fn(req) }

func TestWorkloadDiscovery(t *testing.T) {
	p := identitytest.NewIdP(t)
	keys := readKeys(t, p)
	var gets atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		gets.Add(1)
		if req.Method != "GET" || req.Header.Get("Authorization") != "" || req.Header.Get("Cookie") != "" || req.Host != "example.com" {
			t.Error("unexpected request to provider")
		}
		switch req.URL.Path {
		case "/provider/.well-known/openid-configuration":
			fmt.Fprint(w, `{"issuer":"https://internal:8443/auth","jwks_uri":"https://example.com/keys"}`)
		case "/keys":
			w.Write(keys)
		case "/bad-issuer/.well-known/openid-configuration":
			fmt.Fprint(w, `{"issuer":"https://internal:8443/auth/","jwks_uri":"https://example.com/keys"}`)
		case "/bad-url/.well-known/openid-configuration":
			fmt.Fprint(w, `{"issuer":"https://internal:8443/auth","jwks_uri":"https://127.0.0.1/keys"}`)
		case "/redirect":
			http.Redirect(w, req, "/keys", 302)
		case "/oversize":
			w.Write(append(keys, bytes.Repeat([]byte(" "), maxDocument)...))
		default:
			t.Errorf("unexpected request %s", req.URL.Path)
		}
	}))
	defer srv.Close()
	r := NewResolver()
	makeTransport := r.transport
	r.transport = func(cfg *tls.Config) http.RoundTripper {
		tr := makeTransport(cfg).(*dialguard.PublicTransport)
		if tr.Proxy != nil || tr.DialContext == nil || !tr.DisableKeepAlives {
			t.Error("unsafe remote transport")
		}
		tr.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
			if address != "example.com:443" {
				t.Error("destination escaped validation")
				return nil, ErrDenied
			}
			return (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
		}
		return tr
	}
	ca := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}))
	// A user can accidentally paste a whole identity bundle. The private
	// Console returns these fields, so accept certificates exclusively.
	other := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: []byte("fixture")}))
	for _, b := range []string{ca + other, other + ca, "extra\n" + ca, ca + "extra", ca + strings.Repeat(" ", 8192), strings.Replace(ca, "CERTIFICATE-----\n", "CERTIFICATE-----\nX-Note: ignored\n\n", 1)} {
		i := Issuer{URL: "https://example.com", Source: JWKS{Type: "discovery", CA: b}, MaxLifetime: 3600}
		if i.Normalize() == nil {
			t.Error("accepted non-certificate content in a trust bundle")
		}
	}
	i := Issuer{URL: "https://example.com", Source: JWKS{Type: "discovery", CA: strings.ReplaceAll(ca, "\n", "\r\n") + "\n" + ca}, MaxLifetime: 3600}
	if err := i.Normalize(); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		mode, path string
		ok         bool
		count      int32
	}{
		{"discovery", "provider/", true, 2}, {"discovery", "bad-issuer", false, 1}, {"discovery", "bad-url", false, 1},
		{"explicit_url", "keys", true, 1}, {"explicit_url", "redirect", false, 1}, {"explicit_url", "oversize", false, 1},
	} {
		t.Run(tc.path, func(t *testing.T) {
			src := JWKS{Type: tc.mode, CA: ca}
			if tc.mode == "discovery" {
				src.DiscoveryBase = "https://example.com/" + tc.path
			} else {
				src.URL = "https://example.com/" + tc.path
			}
			i := Issuer{URL: "https://internal:8443/auth", Source: src, MaxLifetime: 3600}
			if err := i.Normalize(); err != nil {
				t.Fatal(err)
			}
			before := gets.Load()
			for range 2 {
				ks, err := r.resolve(t.Context(), i)
				if (err == nil && ks != nil) != tc.ok {
					t.Errorf("resolve: %v", err)
				}
			}
			if n := gets.Load() - before; n != tc.count {
				t.Errorf("%d fetches, want %d", n, tc.count)
			}
		})
	}
}

func TestWorkloadRotation(t *testing.T) {
	clock := identitytest.NewClock(time.Now())
	p := identitytest.NewIdP(t)
	a, err := identity.ParseWorkloadAssertion(p.Mint(t, p.Claims("worker", clock.Now())))
	if err != nil {
		t.Fatal(err)
	}
	body := readKeys(t, p)
	p.Rotate(t)
	b, err := identity.ParseWorkloadAssertion(p.Mint(t, p.Claims("worker", clock.Now())))
	if err != nil {
		t.Fatal(err)
	}
	replacement := readKeys(t, p)
	i := Issuer{URL: "https://example.org/issuer", Source: JWKS{Type: "explicit_url", URL: "https://example.org/keys"}, MaxLifetime: 3600}
	var count atomic.Int32
	started, permit := make(chan struct{}), make(chan struct{})
	r := NewResolver()
	r.now = clock.Now
	r.transport = func(*tls.Config) http.RoundTripper {
		return roundTrip(func(req *http.Request) (*http.Response, error) {
			reply := replacement
			switch count.Add(1) {
			case 1:
				close(started)
				select {
				case <-permit:
				case <-req.Context().Done():
					return nil, req.Context().Err()
				}
				reply = body
			case 2:
				return nil, errors.New("provider diagnostic")
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(reply))}, nil
		})
	}
	var group sync.WaitGroup
	for range 20 {
		group.Go(func() {
			set, err := r.resolve(t.Context(), i)
			if err != nil || !set.HasKey(a) || set.HasKey(b) {
				t.Error("initial cache")
			}
		})
	}
	<-started
	c, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err = r.resolve(c, i); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	close(permit)
	group.Wait()
	if n := count.Load(); n != 1 {
		t.Fatalf("parallel fetches %d", n)
	}
	clock.Advance(time.Minute)
	for range 3 {
		set, err := r.resolve(t.Context(), i)
		if set != nil || !errors.Is(err, ErrDenied) || strings.Contains(err.Error(), "diagnostic") {
			t.Fatal("failed refresh served a stale key or leaked a diagnostic")
		}
	}
	if n := count.Load(); n != 2 {
		t.Fatalf("outage fetches %d", n)
	}
	clock.Advance(5 * time.Second)
	ks, err := r.resolve(t.Context(), i)
	if err != nil || !ks.HasKey(b) {
		t.Fatal("rotated key unavailable")
	}
	i.Source.URL = "https://example.org/new"
	if _, err = r.resolve(t.Context(), i); err != nil || count.Load() != 4 {
		t.Fatal("shared cache after configuration change")
	}
}
