package executor

import (
	"context"
	"encoding/json"
	"net/url"
	"path"
	"strings"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/egress"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/toolset"
)

// Resolve the tools of the agent that issued the call. The primary lives
// on the session and a child uses its own agent snapshot.
func (e *Executor) threadWebPolicies(ctx context.Context, sid, thread domain.ID) (map[string]toolset.WebOptions, error) {
	var raw []byte
	var err error
	if thread == "" {
		err = e.pool.QueryRow(ctx, `SELECT resolved_agent->'tools' FROM sessions WHERE id=$1`, sid.String()).Scan(&raw)
	} else {
		err = e.pool.QueryRow(ctx, `SELECT agent->'tools' FROM session_threads WHERE session_id=$1 AND id=$2`, sid.String(), thread.String()).Scan(&raw)
	}
	if err != nil {
		return nil, err
	}
	var tools []json.RawMessage
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &tools); err != nil {
			return nil, err
		}
	}
	return toolset.WebPolicies(tools)
}

// A bare domain includes its subdomains. Search may also restrict the
// result to a path or a descendant. Query parameters never select a path.
func matchWebDomain(names []string, host, requestPath string) bool {
	for _, entry := range names {
		pattern, suffix, withPath := strings.Cut(entry, "/")
		pattern = strings.ToLower(pattern)
		if host != pattern && !strings.HasSuffix(host, "."+pattern) {
			continue
		}
		if !withPath {
			return true
		}
		// URL.Path has already been decoded once. Match that representation,
		// keeping a literal percent sign when the entry is plain text.
		if decoded, err := url.PathUnescape(suffix); err == nil {
			suffix = decoded
		}
		prefix := path.Clean("/" + suffix)
		if prefix == "/" || requestPath == prefix || strings.HasPrefix(requestPath, prefix+"/") {
			return true
		}
	}
	return false
}

// webRefusal returns the setting that fenced this URL. The operator
// restriction and the fetch provenance check apply independently.
func webRefusal(cfg toolset.WebOptions, u *url.URL) string {
	host := egress.CanonicalLookup(u.Hostname())
	p := path.Clean(u.Path)
	if len(cfg.AllowedDomains) > 0 && !matchWebDomain(cfg.AllowedDomains, host, p) {
		return "allowed_domains"
	}
	if len(cfg.BlockedDomains) > 0 && matchWebDomain(cfg.BlockedDomains, host, p) {
		return "blocked_domains"
	}
	return ""
}
