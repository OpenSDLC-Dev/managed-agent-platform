package main

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"strings"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/dialguard"
)

// Only deployment configuration can grant private access. Kubernetes service
// links reveal individual addresses, not all Services or direct Pod routes.
func mcpProbePolicy(env []string) (dialguard.MCPProbePolicy, error) {
	var p dialguard.MCPProbePolicy
	var services, pods []netip.Prefix
	var kubeHost string
	for _, entry := range env {
		key, value, _ := strings.Cut(entry, "=")
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		switch key {
		case "MCP_OAUTH_VALIDATE_PRIVATE_CIDRS", "KUBERNETES_SERVICE_CIDRS", "KUBERNETES_POD_CIDRS":
			var prefixes []netip.Prefix
			for part := range strings.SplitSeq(value, ",") {
				prefix, err := netip.ParsePrefix(strings.TrimSpace(part))
				if err != nil || prefix.Addr().Is4In6() || prefix != prefix.Masked() {
					return p, fmt.Errorf("%s must contain canonical CIDRs", key)
				}
				prefixes = append(prefixes, prefix)
			}
			switch key {
			case "MCP_OAUTH_VALIDATE_PRIVATE_CIDRS":
				p.PrivateCIDRs = prefixes
			case "KUBERNETES_SERVICE_CIDRS":
				services = prefixes
			case "KUBERNETES_POD_CIDRS":
				pods = prefixes
			}
		case "BAO_ADDR", "CONTROLPLANE_URL", "CONSOLE_PUBLIC_ORIGIN", "IDENTITY_OIDC_ISSUER",
			"IDENTITY_OIDC_JWKS_URL", "IDENTITY_PROXY_KEYS_URL", "BLOB_ENDPOINT", "OTEL_EXPORTER_OTLP_ENDPOINT":
			if !strings.Contains(value, "://") {
				value = "//" + value
			}
			u, err := url.Parse(value)
			if err != nil || u.Hostname() == "" {
				return p, fmt.Errorf("cannot determine service host for %s", key)
			}
			p.ServiceHosts = append(p.ServiceHosts, u.Hostname())
		case "CONTROLPLANE_ADDR":
			host, _, err := net.SplitHostPort(value)
			if err != nil {
				return p, errors.New("invalid CONTROLPLANE_ADDR")
			}
			if host != "" {
				p.ServiceHosts = append(p.ServiceHosts, host)
			}
		default:
			if strings.HasSuffix(key, "_SERVICE_HOST") {
				p.ServiceHosts = append(p.ServiceHosts, value)
			}
			if key == "KUBERNETES_SERVICE_HOST" {
				kubeHost = value
			}
		}
	}
	if kubeHost != "" && len(p.PrivateCIDRs) > 0 {
		a, err := netip.ParseAddr(kubeHost)
		covered := false
		for _, prefix := range services {
			covered = covered || prefix.Contains(a.Unmap())
		}
		if err != nil || !covered || len(pods) == 0 {
			return p, errors.New("private MCP validation requires KUBERNETES_SERVICE_CIDRS covering KUBERNETES_SERVICE_HOST and KUBERNETES_POD_CIDRS")
		}
	}
	p.ClusterCIDRs = append(services, pods...)
	return p, nil
}
