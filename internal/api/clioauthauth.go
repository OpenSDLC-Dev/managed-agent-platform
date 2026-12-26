package api

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/clioauth"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/federation"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/identity"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/workspace"
	"github.com/jackc/pgx/v5/pgxpool"
)

type cliOAuthContextKey struct{}

func cliBearer(r *http.Request) bool {
	for _, value := range r.Header.Values("Authorization") {
		if strings.HasPrefix(value, "Bearer "+clioauth.AccessPrefix) {
			return true
		}
	}
	return false
}

func requireCLIOAuth(pool *pgxpool.Pool, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token, ok := bearerToken(r)
		if len(r.Header.Values("Authorization")) != 1 || !ok {
			writeError(w, r, errAuth("invalid OAuth token"))
			return
		}
		if federation.IsAccess(token) {
			a, err := federation.Authenticate(r.Context(), pool, token)
			if errors.Is(err, federation.ErrDenied) {
				err = errAuth("invalid OAuth token")
			}
			if err != nil {
				writeError(w, r, err)
				return
			}
			req, err := workloadRequest(r, a)
			if err != nil {
				writeError(w, r, err)
				return
			}
			markVerified(req.Context())
			next.ServeHTTP(w, req)
			return
		}
		authority, err := clioauth.Authenticate(r.Context(), pool, token)
		if errors.Is(err, clioauth.ErrInvalidGrant) {
			err = errAuth("invalid OAuth token")
		}
		if err != nil {
			writeError(w, r, err)
			return
		}
		if !workspace.Matches(r.Header.Values("anthropic-workspace-id"), authority.WorkspaceID) {
			writeError(w, r, errForbidden("workspace is not served by this platform"))
			return
		}
		// The recorded CLI workspace list is private on both success and
		// scope denial. Invalid credentials and workspace hints exit above.
		if r.Method == http.MethodGet && r.URL.Path == cliWorkspacesPath {
			w.Header().Set("Cache-Control", "private, no-store")
		}
		if err := cliResourceScope(r, authority); err != nil {
			switch r.Method + " " + r.URL.Path {
			case "GET " + cliWorkspacesPath, "GET /v1/files", "GET /v1/skills":
				err = noRetry(err)
			case "GET /v1/agents", "POST /v1/agents", "GET /v1/sessions":
				err = uncachedError(err)
			}
			writeError(w, r, err)
			return
		}
		markVerified(r.Context())
		ctx := context.WithValue(workspace.WithID(r.Context(), authority.WorkspaceKey), cliOAuthContextKey{}, authority)
		role := authority.WorkspaceRole.ResourceRole()
		if cliAuditPath(r) {
			role = authority.Role
		}
		ctx = context.WithValue(ctx, ctxKeyIdentity, identityPrincipal{ID: authority.PrincipalID, Role: role})
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func cliAuditPath(r *http.Request) bool {
	return r.URL.Path == cliWorkspacesPath || r.URL.Path == adminAPIKeysPath || strings.HasPrefix(r.URL.Path, adminAPIKeysPath+"/")
}

func cliResourceScope(r *http.Request, a clioauth.Authority) error {
	if cliAuditPath(r) {
		if !a.Has(clioauth.OrgAdmin) || a.Role != identity.RoleAdmin {
			return errForbidden("Authentication method not allowed for this endpoint.")
		}
		return nil
	}
	if a.Has(clioauth.Developer) {
		return nil
	}
	switch {
	case r.URL.Path == "/v1/files" || strings.HasPrefix(r.URL.Path, "/v1/files/"):
		return errForbidden("OAuth token does not meet scope requirement any_of(org:file_upload, user:developer, user:file_upload, user:managed_agents, workspace:developer)")
	case r.URL.Path == "/v1/skills" || strings.HasPrefix(r.URL.Path, "/v1/skills/"):
		return errForbidden("OAuth token does not meet scope requirement any_of(org:skills, user:developer, user:managed_agents, user:skills, workspace:developer, workspace:skills)")
	default:
		return errAuth("OAuth token lacks a scope this endpoint accepts")
	}
}

// Owned admin keys do not grant organization audits. Only an OAuth grant
// with the organization scope can reach the registered reads.
func cliAdminRead(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if a, ok := workloadFrom(r.Context()); ok && workloadAllows(a, r.Pattern, identity.RoleAdmin) {
			next(w, r)
			return
		}
		a, _ := r.Context().Value(cliOAuthContextKey{}).(clioauth.Authority)
		if !a.Has(clioauth.OrgAdmin) || a.Role != identity.RoleAdmin {
			writeError(w, r, errForbidden("Authentication method not allowed for this endpoint."))
			return
		}
		next(w, r)
	}
}
