package egress_test

import (
	"strings"
	"testing"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/egress"
)

func TestPublicHTTPSDestination(t *testing.T) {
	for _, raw := range []string{"https://example.org", "https://hooks.example.org:443/?x=%2F", "https://idp.example.org/a%20path"} {
		if !egress.ValidPublicHTTPSURL(raw) {
			t.Errorf("rejected %q", raw)
		}
	}
	for _, raw := range []string{"", "http://hooks.example.org", "https://service", "https://s.namespace.svc",
		"https://ip.test:443:443", "https://x.test:", "https://x.test:8443", "https://x.test#part",
		"https://127.0.0.1", "https://1.1.1.1", "https://1.2.3.999", "https://[2606:4700::1]",
		"https://user:pw@example.org", "https://user@example.org", "https://*.example.org", "https://%61.example.org",
		"https://" + strings.Repeat("a", 64) + ".example.org", "https://example.org/a b", "https://example.org/%xx"} {
		if egress.ValidPublicHTTPSURL(raw) {
			t.Errorf("accepted %q", raw)
		}
	}
}
