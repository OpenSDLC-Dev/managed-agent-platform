package dialguard

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"testing"
	"testing/synctest"
	"time"
)

func TestPublicDestinations(t *testing.T) {
	for _, host := range []string{"", "0.1.2.3", "10.1.2.3", "100.64.12.34", "127.0.0.1", "169.254.169.254", "168.63.129.16", "192.168.1.1", "172.31.0.1", "192.0.0.1", "192.0.2.20", "192.88.99.1", "198.18.0.1", "198.51.100.1", "203.0.113.1", "225.1.2.3", "240.1.2.3", "255.255.255.255", "::", "::1", "fe80::1", "fd00::1", "::ffff:10.0.0.2", "64:ff9b::a00:1", "2001::12", "2001:db8::1", "2002:a00:1::", "3fff::1", "2600::5efe:a00:1"} {
		if publicIP(net.ParseIP(host)) {
			t.Errorf("accepted %q", host)
		}
	}
	for _, host := range []string{"8.8.8.8", "::ffff:1.1.1.1", "2606:4700:4700::1111"} {
		if !publicIP(net.ParseIP(host)) {
			t.Errorf("rejected %q", host)
		}
	}
	if _, err := PublicDialContext(t.Context(), "tcp", "127.0.0.1:443"); !errors.Is(err, ErrRefused) {
		t.Fatal(err)
	}
}

func TestPublicDialUsesOnlyCheckedAnswers(t *testing.T) {
	ctx := t.Context()
	called, dialed := 0, 0
	sentinel := errors.New("test dial")
	d := publicDialer(func(_ context.Context, host string) ([]net.IPAddr, error) {
		if host != "hooks.example.org." {
			t.Errorf("non-absolute lookup %q", host)
		}
		called++
		answers := []net.IPAddr{{IP: net.ParseIP("8.8.8.8")}}
		switch called {
		case 2:
			answers = append(answers, net.IPAddr{IP: net.ParseIP("fd00::1")})
		case 3:
			answers[0].Zone = "test"
		case 4:
			return nil, sentinel
		}
		return answers, nil
	})
	d.dialOne = func(_ context.Context, _, addr string) (net.Conn, error) {
		dialed++
		if addr != "8.8.8.8:443" {
			t.Errorf("dial address %q", addr)
		}
		return nil, sentinel
	}
	for i, want := range []error{sentinel, ErrRefused, ErrRefused, sentinel} {
		if _, err := d.DialContext(ctx, "tcp", "hooks.example.org:443"); !errors.Is(err, want) {
			t.Errorf("attempt %d: %v", i, err)
		}
	}
	if called != 4 || dialed != 1 {
		t.Fatalf("lookups=%d dials=%d", called, dialed)
	}
}

func TestPublicDialFallsBackWithinBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, tc := range []struct{ budget, share time.Duration }{
			{15 * time.Second, 5 * time.Second}, {5 * time.Second, 2500 * time.Millisecond},
		} {
			started := time.Now()
			ctx, cancel := context.WithTimeout(t.Context(), tc.budget)
			d := publicDialer(func(ctx context.Context, name string) ([]net.IPAddr, error) {
				if _, ok := ctx.Deadline(); !ok {
					t.Fatal("unbounded lookup")
				}
				return []net.IPAddr{{IP: net.ParseIP("8.8.8.8")}, {IP: net.ParseIP("1.1.1.1")}}, nil
			})
			d.dialOne = func(ctx context.Context, _, addr string) (net.Conn, error) {
				if addr == "8.8.8.8:443" {
					<-ctx.Done()
					return nil, ctx.Err()
				}
				if addr != "1.1.1.1:443" || ctx.Err() != nil {
					t.Fatal("unexpected fallback")
				}
				conn, peer := net.Pipe()
				peer.Close()
				return conn, nil
			}
			c, err := d.DialContext(ctx, "tcp", "hooks.example.org:443")
			cancel()
			if err != nil {
				t.Fatal(err)
			}
			c.Close()
			if elapsed := time.Since(started); elapsed != tc.share {
				t.Errorf("fallback after %v, want %v", elapsed, tc.share)
			}
		}
	})
}

func TestPublicTransportRefusesOtherRoutes(t *testing.T) {
	tr := NewPublicTransport(nil)
	tr.DialContext = func(context.Context, string, string) (net.Conn, error) {
		t.Fatal("dialed an invalid target")
		return nil, ErrRefused
	}
	for _, address := range []string{"http://example.com", "https://example.com:444", "https://user@example.com", "https:///path", "https://example.com"} {
		if address == "https://example.com" {
			tr.Proxy = http.ProxyURL(&url.URL{Host: "proxy.example.com"})
		}
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, address, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = tr.RoundTrip(req); !errors.Is(err, ErrRefused) {
			t.Fatal(err)
		}
	}
}

func TestPublicCheckedWrite(t *testing.T) {
	for _, mode := range []string{"denied", "blocked", "success"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client, peer := net.Pipe()
				defer client.Close()
				defer peer.Close()
				var starts, ends int
				conn := &checkedConn{Conn: client, begin: func() (func(), error) {
					starts++
					if mode == "denied" {
						return nil, ErrRefused
					}
					return func() { ends++ }, nil
				}}
				if n, err := conn.Write(nil); n != 0 || err != nil || starts != 0 {
					t.Fatal("empty write acquired guard")
				}
				if mode == "success" {
					go func() {
						var buf [2]byte
						if _, err := io.ReadFull(peer, buf[:]); err != nil || string(buf[:]) != "ab" {
							t.Errorf("wire data %q: %v", buf, err)
						}
					}()
				}
				start := time.Now()
				for _, b := range []byte("ab") {
					n, err := conn.Write([]byte{b})
					switch mode {
					case "success":
						if err != nil || n != 1 || ends != 1 {
							t.Fatalf("sent %d releases %d: %v", n, ends, err)
						}
					case "denied":
						if !errors.Is(err, ErrRefused) || n != 0 || ends != 0 {
							t.Fatalf("denial: %v", err)
						}
					case "blocked":
						if !errors.Is(err, os.ErrDeadlineExceeded) || n != 0 || ends != 1 || time.Since(start) != 2*time.Second {
							t.Fatalf("timeout after %s, releases %d: %v", time.Since(start), ends, err)
						}
					}
				}
				if starts != 1 {
					t.Fatalf("acquired guard %d times", starts)
				}
			})
		})
	}
}
