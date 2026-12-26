package api

import (
	"context"
	"net/http"
	"strings"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/federation"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/identity"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/workspace"
)

type workloadContextKey struct{}

func workloadFrom(ctx context.Context) (federation.Authority, bool) {
	a, ok := ctx.Value(workloadContextKey{}).(federation.Authority)
	return a, ok
}

// Bind a verified service account to its token's workspace, independently
// of the human CLI, browser, worker and API key contexts.
func workloadRequest(r *http.Request, a federation.Authority) (*http.Request, error) {
	if a.PrincipalID == "" || a.WorkspaceKey == "" || a.WorkspaceID == "" {
		return nil, errAuth("invalid OAuth token")
	}
	if !a.MatchesWorkspace(r.Header.Values("anthropic-workspace-id")) {
		return nil, errForbidden("workspace is not served by this platform")
	}
	ctx := context.WithValue(workspace.WithID(r.Context(), a.WorkspaceKey), workloadContextKey{}, a)
	return r.WithContext(ctx), nil
}

// Classify the matched registration. Use the same developer floor as
// workspace resources, with no administrative or Worker privileges.
func workloadAllows(a federation.Authority, pattern string, min identity.Role) bool {
	switch pattern {
	case "GET " + cliWorkspacesPath, "GET " + adminAPIKeysPath, "GET " + adminAPIKeysPath + "/{id}":
		return min == identity.RoleAdmin && a.Allows(federation.OrgAdmin)
	}
	_, path, _ := strings.Cut(pattern, " ")
	return min == identity.RoleDeveloper && strings.HasPrefix(path, "/v1/") &&
		!strings.HasPrefix(path, "/v1/organizations/") && a.Allows(federation.Developer)
}
