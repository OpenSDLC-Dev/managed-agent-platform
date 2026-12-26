package dialguard

import (
	"context"
	"errors"
	"net"
	"testing"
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
