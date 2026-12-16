package mcp

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/dialguard"
)

type endpointProbe struct{ called bool }

func (p *endpointProbe) RoundTrip(*http.Request) (*http.Response, error) {
	p.called = true
	return nil, errors.New("test transport")
}

func TestMCPRejectsSearchNamesBeforeHTTP(t *testing.T) {
	for _, raw := range []string{"http://local:9090/mcp", "https://docs.tools.svc/mcp", "https://host./mcp"} {
		probe := &endpointProbe{}
		conn, err := Connect(t.Context(), Config{URL: raw, HTTPClient: &http.Client{Transport: probe}})
		if conn != nil {
			conn.Close()
		}
		if probe.called || err == nil || !strings.Contains(err.Error(), "fully qualified") {
			t.Errorf("%s: sent=%v err=%v", raw, probe.called, err)
		}
	}
}

// The test certificate covers example.com. Route its absolute lookup
// to this process and have the TLS server echo the original authority.
func TestMCPAbsoluteDNSPreservesAuthority(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, r.Host+" "+r.TLS.ServerName)
	}))
	defer server.Close()
	origin, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	authority := "example.com:" + origin.Port()
	for _, timeout := range []time.Duration{DialTimeout, CallTimeout} {
		t.Run(timeout.String(), func(t *testing.T) {
			dialer := &dialguard.Dialer{
				Timeout: time.Second * 5,
				Lookup: func(_ context.Context, host string) ([]net.IPAddr, error) {
					if host != "example.com." {
						return nil, errors.New("expected an absolute DNS query")
					}
					return []net.IPAddr{{IP: net.ParseIP(origin.Hostname())}}, nil
				},
				Allow: func(_ context.Context, ip net.IP) error {
					if !ip.Equal(net.ParseIP(origin.Hostname())) {
						return errors.New("expected the local test server")
					}
					return nil
				},
			}
			client := clientWithDialer(timeout, dialer)
			defer client.CloseIdleConnections()
			client.Transport.(*http.Transport).TLSClientConfig = server.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://"+authority+"/mcp", nil)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			if err != nil || string(body) != authority+" example.com" {
				t.Fatalf("response %q err %v", body, err)
			}
		})
	}
}
