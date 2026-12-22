package api

import (
	"encoding/json"
	"errors"
	"log/slog"
	stdnet "net"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/dialguard"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/egress"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/gateconfig"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/vaultresolve"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/workspace"
	"github.com/jackc/pgx/v5"
)

// getGateConfig serves GET /internal/v1/gate/config to a session's egress gate,
// authenticated by its per-session gate token (requireGateToken has already put
// the session id in the context). It returns the session's request-level
// networking policy and the session's resolved, decrypted vault credentials —
// the two inputs internal/gate needs. The plaintext secrets exist only in this
// response body and the resolving process's memory; the resolution error carries
// credential ids, never secret bytes (vaultresolve.Credentials).
func (s *server) getGateConfig(r *http.Request) (any, error) {
	ctx := r.Context()
	sessionID := sessionFrom(ctx)

	// The session read and the credential resolution run in one transaction that
	// holds a FOR SHARE lock on the session row, so a session archive (an UPDATE
	// on that row) cannot commit between the archived_at check and the credential
	// read. Without the shared lock the two autocommit reads leave a window in
	// which a session archived mid-request could still be served one last config
	// with live secrets; with it, an archived (or raced-deleted) session fails
	// closed. Mirrors the executor's FOR UPDATE OF s session read. The guard is
	// also re-applied here, not only in requireGateToken's gatetoken.Authenticate.
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var spaceID, publicID string
	var configJSON, mcpServersJSON []byte
	var vaultIDs []string
	err = tx.QueryRow(ctx,
		// Only the declared servers of the resolved agent, not the whole document:
		// a gate re-fetches this every poll for the life of a session, and the
		// rest of an agent spec — system prompt, tools, skills — is bytes nothing
		// here reads.
		`SELECT session_environment_config(e.config, s.networking), s.resolved_agent->'mcp_servers', s.vault_ids, w.id, w.public_id
		   FROM sessions s JOIN environments e ON e.id = s.environment_id
		  JOIN workspaces w ON w.id = s.workspace_id AND w.archived_at IS NULL
		  WHERE s.id = $1 AND s.archived_at IS NULL
		  FOR SHARE OF s, w`,
		sessionID).Scan(&configJSON, &mcpServersJSON, &vaultIDs, &spaceID, &publicID)
	if errors.Is(err, pgx.ErrNoRows) {
		// Authenticated, but the session was archived or deleted between auth and
		// this read — re-auth (fail-closed), never a partial config.
		return nil, errAuth("gate token no longer valid")
	}
	if err != nil {
		return nil, err
	}
	if !workspace.Matches(r.Header.Values("anthropic-workspace-id"), publicID) {
		return nil, errForbidden("workspace is not served by this platform")
	}
	ctx = workspace.WithID(ctx, spaceID)

	var cfg domain.EnvironmentConfig
	if err := json.Unmarshal(configJSON, &cfg); err != nil {
		return nil, err
	}
	// Every live child thread's declared servers too (plan 35 decision 14):
	// each roster member dials its own agent's list, and a sidecar that knew
	// only the coordinator's would 403 a child's dial.
	declared := [][]byte{mcpServersJSON}
	rows, err := tx.Query(ctx,
		`SELECT agent->'mcp_servers' FROM session_threads
		  WHERE session_id = $1 AND parent_thread_id IS NOT NULL AND archived_at IS NULL`, sessionID)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			rows.Close()
			return nil, err
		}
		declared = append(declared, raw)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	creds, err := vaultresolve.Credentials(ctx, tx, s.cipher, sessionID, vaultIDs)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}

	var endpoints []string
	var refused int
	seen := map[string]bool{}
	for _, raw := range declared {
		eps, n := mcpGateEndpoints(cfg.Networking, raw)
		refused += n
		for _, e := range eps {
			if !seen[e] {
				seen[e] = true
				endpoints = append(endpoints, e)
			}
		}
	}
	if refused > 0 {
		// The declaration is dropped silently on the wire — there is no session
		// event for it, and the sandbox only ever sees the ordinary 403 the gate
		// gives any host it does not admit. So the count is said here, where an
		// operator holding a 403 and a server the platform's own catalog listed
		// can find the reason. The urls themselves are not logged: an
		// mcp_servers url may carry a credential in its userinfo or query
		// (internal/mcp redacts one for exactly that reason).
		slog.WarnContext(ctx, "gateconfig: MCP server declarations cannot widen the sandbox's egress",
			"session", sessionID, "refused", refused, "admitted", len(endpoints))
	}

	return gateconfig.Config{
		Networking:         cfg.Networking,
		MCPServerEndpoints: endpoints,
		Credentials:        toGateCredentials(creds),
	}, nil
}

// The gate needs the exact endpoint even under unrestricted networking
// or an explicit allowed_hosts entry. Only allow_mcp_servers adds access.
// Keep the existing host grammar and address floor for that grant.
func mcpGateEndpoints(net domain.Networking, declared []byte) ([]string, int) {
	if net.Type != domain.NetLimited && net.Type != domain.NetUnrestricted {
		return nil, 0
	}
	var servers []struct {
		URL string `json:"url"`
	}
	if err := json.Unmarshal(declared, &servers); err != nil {
		return nil, 0
	}
	allowed := egress.NewHostSet(net.AllowedHosts)
	var endpoints []string
	refused := 0
	for _, s := range servers {
		u, declaredHost, err := egress.ParseMCPURL(s.URL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || !declaredHost.Valid() {
			refused++
			continue
		}
		host := u.Hostname()
		port, ok := endpointPort(u)
		if !ok {
			refused++
			continue
		}
		// Existing reach only needs DNS metadata. A literal needs no
		// search suffix handling. The flag still admits IPv4 only.
		var existing bool
		switch {
		case net.Type == domain.NetUnrestricted:
			existing = true
		case net.AllowMCPServers:
			// The declaration is already admitted. The decoded host determines
			// whether it needs an additional sandbox grant.
			existing = allowed.Match(host)
		default:
			existing = declaredHost.Matches(allowed)
		}
		if ip := stdnet.ParseIP(host); ip != nil {
			if existing && !net.AllowMCPServers {
				continue
			}
			if strings.Contains(host, ":") || dialguard.IPAllowed(ip) != nil {
				refused++
				continue
			}
		}
		if !existing {
			if !net.AllowMCPServers {
				continue
			}
			if egress.ValidateHostEntry(host) != nil {
				refused++
				continue
			}
		}
		endpoints = append(endpoints, egress.CanonicalLookup(host)+":"+port)
	}
	return endpoints, refused
}

func endpointPort(u *url.URL) (string, bool) {
	raw := u.Port()
	if raw == "" {
		if u.Scheme == "https" {
			return "443", true
		}
		return "80", true
	}
	n, err := strconv.ParseUint(raw, 10, 16)
	if err != nil || n == 0 {
		return "", false
	}
	return strconv.FormatUint(n, 10), true
}

// hostsOf drops the port from each endpoint, for the one consumer that asks a
// host-shaped question: a credential's allowed_hosts carry no ports.
func hostsOf(endpoints []string) []string {
	hosts := make([]string, 0, len(endpoints))
	for _, e := range endpoints {
		host, _, _ := strings.Cut(e, ":")
		hosts = append(hosts, host)
	}
	return hosts
}

// toGateCredentials projects resolved credentials onto the gate wire shape. The
// credential's networking arm is unrestricted or limited{allowed_hosts}; the
// environment-level widening flags are not a credential concern.
func toGateCredentials(creds []vaultresolve.Credential) []gateconfig.Credential {
	out := make([]gateconfig.Credential, 0, len(creds))
	for _, c := range creds {
		netType := domain.NetLimited
		if c.Unrestricted {
			netType = domain.NetUnrestricted
		}
		out = append(out, gateconfig.Credential{
			CredentialID: c.CredentialID,
			Placeholder:  c.Placeholder,
			Secret:       c.Secret,
			Networking: gateconfig.CredentialNetworking{
				Type:         netType,
				AllowedHosts: c.AllowedHosts,
			},
			InjectionLocation: gateconfig.InjectionLocation{
				Header: c.Header,
				Body:   c.Body,
			},
		})
	}
	return out
}
