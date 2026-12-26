package federation

import (
	"testing"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/identity"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/workspace"
)

func TestAuthoritySeparatesWorkloadScopes(t *testing.T) {
	const env = "env_A"
	scopes := []Scope{Inference, Developer, OrgAdmin, "workspace:manage_tunnels", "user:developer", "user:inference", "workspace:developer org:admin", ""}
	for _, scope := range scopes {
		for _, role := range []identity.Role{identity.RoleNone, identity.RoleUser, identity.RoleBilling, identity.RoleDeveloper, identity.RoleAdmin} {
			for _, grant := range []workspace.Role{"", workspace.User, workspace.LimitedDeveloper, workspace.Developer, workspace.Admin, workspace.Billing} {
				a := Authority{Scope: scope, Role: role, WorkspaceRole: grant}
				service := role == identity.RoleAdmin || role == identity.RoleDeveloper
				developer := grant == workspace.Developer || grant == workspace.LimitedDeveloper || grant == workspace.Admin
				for _, target := range scopes {
					want := scope == target && ((target == Inference || target == Developer) && service && developer || target == OrgAdmin && role == identity.RoleAdmin)
					if a.Allows(target) != want {
						t.Fatalf("scope=%q role=%q workspace=%q target=%q, expected %t", scope, role, grant, target, want)
					}
				}
				if a.MayIssueKey(env) || a.CanExchange() != a.Allows(scope) {
					t.Fatalf("non-fleet scope=%q role=%q workspace=%q", scope, role, grant)
				}
				a.Environments = []string{env}
				wantKey := service && scope == OrgAdmin && grant == workspace.Admin
				if a.CanExchange() != wantKey || a.MayIssueKey(env) != wantKey || a.MayIssueKey("env_B") || a.MayIssueKey("") {
					t.Fatalf("fleet scope=%q role=%q workspace=%q", scope, role, grant)
				}
				for _, target := range scopes {
					if a.Allows(target) {
						t.Fatalf("fleet scope=%q role=%q workspace=%q also grants %q", scope, role, grant, target)
					}
				}
			}
		}
	}
}
