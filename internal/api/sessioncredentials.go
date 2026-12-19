package api

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/egress"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/events"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/vaultresolve"
	"github.com/jackc/pgx/v5"
)

// Called once under the environment and vault locks taken for creation.
// The gate continues to resolve active credentials on every fetch.
func credentialWarnings(ctx context.Context, tx pgx.Tx, config []byte, servers []json.RawMessage, vaultIDs []string) ([]events.NewEvent, error) {
	if len(vaultIDs) == 0 {
		return nil, nil
	}
	var env struct {
		Networking domain.Networking `json:"networking"`
	}
	if err := json.Unmarshal(config, &env); err != nil {
		return nil, err
	}
	net := env.Networking
	if net.Type != domain.NetLimited {
		return nil, nil
	}
	restrictions, err := vaultresolve.HostRestrictions(ctx, tx, vaultIDs)
	if err != nil {
		return nil, err
	}
	endpoints, _ := mcpGateEndpoints(net, mustJSON(servers))
	return unreachableCredentials(net, hostsOf(endpoints), restrictions), nil
}

// Credential entries have no ports. Include the same declared hosts and
// package registries as the gate, and require coverage of whole wildcards.
func unreachableCredentials(net domain.Networking, mcpHosts []string, creds []vaultresolve.HostRestriction) []events.NewEvent {
	var registries []string
	if net.AllowPackageManagers {
		registries = egress.PackageRegistryHosts()
	}
	policy := egress.NewHostSet(slices.Concat(net.AllowedHosts, mcpHosts, registries))
	var warnings []events.NewEvent
	for _, c := range creds {
		var blocked []string
		for _, host := range c.AllowedHosts {
			if !policy.CoversEntry(host) {
				blocked = append(blocked, host)
			}
		}
		if len(blocked) == 0 {
			continue
		}
		msg := fmt.Sprintf("credential %q (%s) is configured for hosts [%s] that the environment's network policy does not permit; "+
			"add them to the environment's `allowed_hosts` and create a new session (a session's network policy is captured at creation and is not affected by later environment changes), or remove those hosts from the credential",
			c.SecretName, c.CredentialID, strings.Join(blocked, ", "))
		warnings = append(warnings, events.NewEvent{Type: domain.EventSessionError, Payload: mustJSON(map[string]any{
			"error": map[string]any{
				"type":          "credential_host_unreachable_error",
				"credential_id": c.CredentialID,
				"vault_id":      c.VaultID,
				"message":       msg,
				"retry_status":  map[string]any{"type": "retrying"},
			},
		})})
	}
	return warnings
}
