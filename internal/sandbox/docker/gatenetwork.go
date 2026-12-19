package docker

import (
	"context"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"time"
)

type gateNetworkInfo struct {
	ID         string
	Name       string
	Driver     string
	Scope      string
	Attachable bool
	Internal   bool
	ConfigOnly bool
	Containers map[string]struct{}
}

// ResolveGateNetwork runs once before the executor starts. Pin the inspected
// ID so another network cannot take the configured name between checks and use.
// Standalone executors need not share the gate's network.
func (p *Provider) ResolveGateNetwork(ctx context.Context, expectedID, member string) error {
	ref := p.gateNetwork
	if ref == "." || ref == ".." || strings.TrimSpace(ref) == "" || strings.Contains(ref, "/") {
		return fmt.Errorf("invalid Docker network %q", ref)
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var n gateNetworkInfo
	if err := p.api.getJSON(ctx, "/networks/"+url.PathEscape(ref), &n); err != nil {
		return fmt.Errorf("inspect Docker network %q: %w", ref, err)
	}
	if err := n.check(ref, expectedID, member); err != nil {
		return fmt.Errorf("Docker network %q: %w", ref, err)
	}
	p.gateNetwork = n.ID
	slog.InfoContext(ctx, "Docker gate network verified", "name", n.Name, "id", n.ID)
	return nil
}

func (n gateNetworkInfo) check(ref, expectedID, member string) error {
	// Swarm network IDs can be shorter than local network IDs and use
	// the full lowercase alphabet. Container membership still uses engine IDs.
	if len(n.ID) < 12 || strings.Trim(n.ID, "0123456789abcdefghijklmnopqrstuvwxyz") != "" || n.Name == "" || n.Driver == "" {
		return fmt.Errorf("incomplete network inspection")
	}
	if n.Name != ref && !strings.HasPrefix(n.ID, ref) {
		return fmt.Errorf("daemon returned %q (%s)", n.Name, n.ID)
	}
	if expectedID != "" && expectedID != n.ID {
		return fmt.Errorf("ID %s does not match SANDBOX_DOCKER_GATE_NETWORK_ID", n.ID)
	}
	if n.Internal || n.ConfigOnly || n.Driver == "host" || n.Driver == "null" || n.Scope == "swarm" && !n.Attachable {
		return fmt.Errorf("%s cannot provide a standalone egress network (driver %s, internal %t, config-only %t, scope %s, attachable %t)", n.ID, n.Driver, n.Internal, n.ConfigOnly, n.Scope, n.Attachable)
	}
	if member != "" {
		// Compose uses Docker's default hostname, the short container ID.
		matches := 0
		for id := range n.Containers {
			if len(id) == 64 && (len(member) == 12 || len(member) == 64) && strings.HasPrefix(id, member) {
				matches++
			}
		}
		if matches != 1 {
			return fmt.Errorf("cannot confirm executor %q is attached to %s, check the Compose project and container hostname", member, n.ID)
		}
	}
	return nil
}
