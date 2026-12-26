package federation

import (
	"slices"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/clioauth"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/identity"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/workspace"
)

// A service account token has exactly one scope. A developer credential
// cannot double as a model credential even for the same service account.
type Scope string

const (
	Inference    Scope = "workspace:inference"
	Developer    Scope = "workspace:developer"
	OrgAdmin     Scope = "org:admin"
	AccessPrefix       = clioauth.AccessPrefix + "wif_"
)

// Authority is rebuilt from the live principal, workspace and rule for
// each request. It is never a browser or human CLI session.
type Authority struct {
	RuleID        string
	PrincipalID   string
	WorkspaceKey  string
	WorkspaceID   string
	Role          identity.Role
	WorkspaceRole workspace.Role
	Scope         Scope
	Environments  []string
	ExpiresAt     time.Time
	accessHash    string
}

// The SDK can put "default" in the exchange. The CLI sends it on the
// resource request. Neither spelling lets a token change workspaces.
func (a Authority) MatchesWorkspace(values []string) bool {
	if len(values) == 1 && values[0] == workspace.Default {
		return a.WorkspaceKey == workspace.Default && a.WorkspaceID == workspace.DefaultPublicID
	}
	return workspace.Matches(values, a.WorkspaceID)
}

func (a Authority) Allows(scope Scope) bool {
	if len(a.Environments) != 0 || a.Scope != scope || !a.Role.AtLeast(identity.RoleDeveloper) {
		return false
	}
	switch scope {
	case Inference, Developer:
		return a.WorkspaceRole.CanUseResources()
	case OrgAdmin:
		return a.Role == identity.RoleAdmin
	}
	return false
}

// MayIssueKey is the authorization half. The issuer must also lock the
// environment and verify live self-hosted status in this workspace.
func (a Authority) MayIssueKey(environmentID string) bool {
	return a.Scope == OrgAdmin && a.Role.AtLeast(identity.RoleDeveloper) &&
		a.WorkspaceRole == workspace.Admin && environmentID != "" && slices.Contains(a.Environments, environmentID)
}

// CanExchange rejects rules whose target currently has no matching grant.
func (a Authority) CanExchange() bool {
	if len(a.Environments) > 0 {
		return a.MayIssueKey(a.Environments[0])
	}
	return a.Allows(a.Scope)
}
