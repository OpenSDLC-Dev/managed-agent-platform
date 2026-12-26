package egress

import (
	"net"
	"net/url"
	"strings"
)

// ValidPublicHTTPSURL checks the syntax of an outbound HTTPS destination.
// Pair it with dialguard.PublicDialContext for the DNS check on every dial.
func ValidPublicHTTPSURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Opaque != "" || strings.ContainsAny(raw, "# \t\r\n") {
		return false
	}
	name := u.Hostname()
	if u.Host != name && u.Host != name+":443" {
		return false
	}
	return net.ParseIP(name) == nil && ValidateHostEntry(name) == nil && ValidMCPHost(name)
}
