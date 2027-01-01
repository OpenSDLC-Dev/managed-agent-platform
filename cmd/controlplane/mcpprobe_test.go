package main

import (
	"slices"
	"testing"
)

func TestMCPProbePolicyFromEnvironment(t *testing.T) {
	const allow = "MCP_OAUTH_VALIDATE_PRIVATE_CIDRS=10.0.0.0/8, fd00::/8"
	const kube = "KUBERNETES_SERVICE_HOST=10.96.0.1"
	const services = "KUBERNETES_SERVICE_CIDRS=10.96.0.0/12,fd12::/48"
	const pods = "KUBERNETES_POD_CIDRS=10.244.0.0/16"
	for _, env := range [][]string{
		{"MCP_OAUTH_VALIDATE_PRIVATE_CIDRS=10.0.0.1/8"}, {"MCP_OAUTH_VALIDATE_PRIVATE_CIDRS=bad"},
		{"KUBERNETES_SERVICE_CIDRS=::ffff:10.0.0.0/104"}, {"KUBERNETES_POD_CIDRS=10.0.0.0/8,"},
		{allow, kube, services}, {allow, kube, pods}, {allow, kube, pods, "KUBERNETES_SERVICE_CIDRS=10.1.0.0/16"},
		{"BAO_ADDR=http://"}, {"BLOB_ENDPOINT=broken:port"},
	} {
		if _, err := mcpProbePolicy(env); err == nil {
			t.Errorf("accepted malformed or incomplete policy %v", env)
		}
	}
	if p, err := mcpProbePolicy([]string{kube}); err != nil || len(p.PrivateCIDRs) != 0 {
		t.Fatalf("default: %+v, %v", p, err)
	}
	if p, err := mcpProbePolicy([]string{allow}); err != nil || len(p.PrivateCIDRs) != 2 {
		t.Fatalf("VPC: %+v, %v", p, err)
	}
	p, err := mcpProbePolicy([]string{allow, kube, services, pods, "PLATFORM_CASDOOR_SERVICE_HOST=10.96.1.8",
		"BAO_ADDR=http://map-openbao:8200", "BLOB_ENDPOINT=map-minio:9000",
		"IDENTITY_OIDC_ISSUER=https://casdoor.example/auth", "CONTROLPLANE_ADDR=[fd01::1234]:8080",
		"CONSOLE_PUBLIC_ORIGIN=https://app.example", "CONTROLPLANE_URL=http://api.internal:8080"})
	if err != nil || len(p.PrivateCIDRs) != 2 || len(p.ClusterCIDRs) != 3 {
		t.Fatalf("cluster: %+v, %v", p, err)
	}
	for _, host := range []string{"10.96.0.1", "10.96.1.8", "map-openbao", "map-minio", "casdoor.example", "fd01::1234", "app.example", "api.internal"} {
		if !slices.Contains(p.ServiceHosts, host) {
			t.Errorf("missing protected service %s", host)
		}
	}
}
