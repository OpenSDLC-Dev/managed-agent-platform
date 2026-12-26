package api

import (
	"net/http"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/identity"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/login"
)

// A status describes role eligibility at this read. Individual objects can
// still be protected, owned by someone else, archived or otherwise unavailable.
type accountPermission struct {
	Permission string `json:"permission"`
	Status     string `json:"status"`
}

func permission(name string, allowed bool) accountPermission {
	status := "blocked_by_role"
	if allowed {
		status = "available"
	}
	return accountPermission{name, status}
}

func organizationPermissions(s login.Session) []accountPermission {
	admin := s.Role.AtLeast(identity.RoleAdmin)
	return []accountPermission{
		permission("members:manage", admin),
		permission("service_accounts:manage", admin),
		permission("federation:manage", admin),
		permission("workspaces:create", admin),
		permission("workspaces:archive", admin),
		permission("gateway:view", s.Role.AtLeast(identity.RoleDeveloper)),
		permission("gateway:manage", admin),
		permission("spend_limit:manage", admin),
		permission("organization_usage:view", s.Role.CanReadOrganizationUsage()),
	}
}

func workspacePermissions(s login.Session) []accountPermission {
	role := s.WorkspaceRole
	admin := role.ResourceRole().AtLeast(identity.RoleAdmin)
	keys := keyManagerRole(s)
	get := func(path string) bool { return consoleResourceAllowed(role, http.MethodGet, "/v1/"+path) }
	manage := func(path string) bool { return consoleResourceAllowed(role, http.MethodPost, "/v1/"+path) }
	return []accountPermission{
		permission("workspace:edit", admin),
		permission("workspace_members:manage", admin),
		permission("scoped_api_keys:manage", keys.AtLeast(identity.RoleDeveloper)),
		permission("scoped_api_keys:manage_all", keys.AtLeast(identity.RoleAdmin)),
		permission("environment_keys:manage", admin),
		permission("webhooks:manage", admin),
		permission("playground:use", s.PlaygroundAccess),
		permission("workspace_usage:view", role.CanReadUsageSummary()),
		permission("usage_requests:view", role.ResourceRole().AtLeast(identity.RoleDeveloper)),
		permission("agents:manage", manage("agents")),
		permission("agents:overview", get("sessions")),
		permission("environments:manage", manage("environments")),
		permission("work_items:manage", manage("environments/{id}/work/{work_id}")),
		permission("sessions:manage", manage("sessions")),
		permission("deployments:manage", manage("deployments")),
		permission("deployment_runs:view", get("deployment_runs")),
		permission("deployment_initiator:manage", s.Role.AtLeast(identity.RoleAdmin)),
		permission("vaults:manage", manage("vaults")),
		permission("skills:manage", manage("skills")),
		permission("memory_stores:manage", manage("memory_stores")),
		permission("memory_versions:redact", admin && manage("memory_stores")),
		permission("dreams:manage", manage("dreams")),
		permission("files:view", get("files")),
		permission("files:upload", manage("files")),
		permission("files:download", get("files/{id}/content")),
		permission("files:delete", consoleResourceAllowed(role, http.MethodDelete, "/v1/files/{id}")),
	}
}

func accountPermissions(s login.Session) []accountPermission {
	org := organizationPermissions(s)
	// The legacy default workspace fields can still be present while the
	// resource routes require an explicit selection.
	if s.SelectionRequired || s.WorkspaceID == "" {
		return org
	}
	return append(org, workspacePermissions(s)...)
}
