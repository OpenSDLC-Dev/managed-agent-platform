package api_test

import (
	"encoding/json"
	"maps"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/login"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/version"
)

type permissionSession struct {
	login.Session
	PlatformVersion string `json:"platform_version"`
	Permissions     []struct {
		Permission string `json:"permission"`
		Status     string `json:"status"`
	} `json:"account_permissions"`
}

func readPermissions(t *testing.T, s *nativeServer, h http.Header) (permissionSession, map[string]bool) {
	t.Helper()
	res, raw := s.request("GET", "/api/auth/session?include=account_permissions", "", h)
	var out permissionSession
	if res.StatusCode != 200 || json.Unmarshal(raw, &out) != nil || len(out.Permissions) == 0 {
		t.Fatalf("session status %d, expected permissions", res.StatusCode)
	}
	if !out.SignedIn || out.ID == "" || out.CSRFToken == "" || out.PlatformVersion != version.Version || res.Header.Get("Cache-Control") != "no-store" || len(res.Cookies()) != 0 {
		t.Fatal("changed session fields, cache policy or cookie")
	}
	got := make(map[string]bool)
	for _, p := range out.Permissions {
		if _, ok := got[p.Permission]; ok || p.Permission == "" {
			t.Fatalf("empty or duplicate permission %q", p.Permission)
		}
		if p.Status != "blocked_by_role" && p.Status != "available" {
			t.Fatalf("%s status %q", p.Permission, p.Status)
		}
		got[p.Permission] = p.Status == "available"
	}
	return out, got
}

func TestAccountPermissionsOnlyOnRequest(t *testing.T) {
	s := newNativeServer(t, login.ModePassword)
	cookie, _ := s.issue(s.seedLocal("include", "developer", "active"))
	h := nativeHeaders(cookie, "")
	const path = "/api/auth/session"
	const requested = "?include=account_permissions"
	read := func(query string, want bool) map[string]json.RawMessage {
		t.Helper()
		response, raw := s.request("GET", path+query, "", h)
		var fields map[string]json.RawMessage
		if response.StatusCode != http.StatusOK || json.Unmarshal(raw, &fields) != nil || response.Header.Get("Cache-Control") != "no-store" || len(response.Cookies()) > 0 {
			t.Fatalf("session %q: status %d or changed caching/cookie", query, response.StatusCode)
		}
		permission, set := fields["account_permissions"]
		if set != want || set && (len(permission) <= 2 || permission[0] != '[') {
			t.Fatalf("session %q includes permissions %t, want %t", query, set, want)
		}
		delete(fields, "account_permissions")
		return fields
	}
	baseline := read("", false)
	for _, tc := range []struct {
		query   string
		include bool
	}{
		{requested, true},
		{"", false},
		{"?include=", false},
		{"?include=account_permissions_extra", false},
		{"?other=account_permissions", false},
		{requested + "&include=other", false},
		{requested + "&include=account_permissions", false},
		{"?include=other&include=account_permissions", false},
		{requested + "&tab=billing", true},
		{"?tab=workspace&include=account%5fpermissions", true},
		{"", false},
	} {
		got := read(tc.query, tc.include)
		if !reflect.DeepEqual(baseline, got) {
			t.Fatalf("session %q changed the existing response", tc.query)
		}
	}
	if response, _ := s.request("GET", path+requested, "", nativeHeaders("", "")); response.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unsigned session status: %d", response.StatusCode)
	}
}

func TestAccountPermissionsMatchConsole(t *testing.T) {
	platform := newTestServer(t)
	s := &nativeServer{tserver: platform, manager: login.New(platform.pool, login.Config{Mode: login.ModePassword, PublicOrigin: nativeOrigin, Development: true})}

	gateway := &nativeServer{tserver: &tserver{t: t, url: cliGatewayFixture(t, platform)}}
	const console = "/api/console/organizations/default/workspaces/default/"
	const org = "/api/console/organizations/default/"
	// Malformed writes and absent fixtures distinguish role admission from a
	// successful operation without creating or mutating resources.
	checks := []struct {
		permission, method, path string
		admitted                 int
	}{
		{"agents:overview", "GET", console + "agents/overview", 200},
		{"scoped_api_keys:manage", "GET", consoleAPIKeysPath, 200},
		{"members:manage", "GET", membersPath, 200},
		{"webhooks:manage", "GET", hooksPath, 200},
		{"webhooks:manage", "POST", hooksPath, 400},
		{"service_accounts:manage", "GET", serviceAccountsPath, 200},
		{"federation:manage", "GET", issuerPath, 200},
		{"workspace_members:manage", "GET", console + "members", 200},
		{"workspaces:create", "POST", org + "workspaces", 400},
		{"workspace:edit", "POST", strings.TrimSuffix(console, "/"), 400},
		{"workspaces:archive", "POST", console + "archive", 400},
		{"deployment_initiator:manage", "GET", org + "deployments/depl_00000000000000000000000000/initiator", 404},
		{"environment_keys:manage", "GET", "/api/oauth/organizations/default/environments/env_00000000000000000000000000/tokens", 404},
	}
	for _, tc := range []struct{ org, grant string }{
		{"admin", ""}, {"billing", ""}, {"user", "admin"}, {"user", "developer"}, {"developer", "limited_developer"}, {"user", "user"},
	} {
		t.Run(tc.org+"-"+tc.grant, func(t *testing.T) {
			id := s.seedLocal("perm-"+tc.org+"-"+tc.grant, tc.org, "active")
			if tc.grant != "" {
				_, err := s.pool.Exec(t.Context(), `INSERT INTO workspace_memberships(workspace_id,principal_id,role) VALUES('default',$1,$2) ON CONFLICT(workspace_id,principal_id) DO UPDATE SET role=EXCLUDED.role`, id, tc.grant)
				if err != nil {
					t.Fatal(err)
				}
			}
			cookie, sess := s.issue(id)
			h := nativeHeaders(cookie, "")
			out, got := readPermissions(t, s, h)
			if out.ID != sess.ID || out.Role != sess.Role || out.WorkspaceRole != sess.WorkspaceRole || out.WorkspaceID != "default" || out.SelectionRequired {
				t.Fatal("changed session scope")
			}
			checkPermissionRoutes(t, s, cookie, sess.CSRFToken, got)
			for _, c := range checks {
				allowed, set := got[c.permission]
				body := ""
				if c.method == "POST" {
					body = "{"
				}
				res, _ := s.request(c.method, c.path, body, nativeHeaders(cookie, sess.CSRFToken))
				want := 403
				if allowed {
					want = c.admitted
				}
				if !set || res.StatusCode != want {
					t.Errorf("%s (%s) present %t available %t, %s status %d want %d", c.permission, c.path, set, allowed, c.method, res.StatusCode, want)
				}
			}
			for _, c := range []struct {
				name, method, path string
				admitted           int
			}{
				{"gateway:view", "GET", "profiles", 200},
				{"gateway:manage", "PUT", "session-tariff", 400},
				{"spend_limit:manage", "GET", "spend-limit", 200},
				{"spend_limit:manage", "PUT", "spend-limit", 400},
				{"workspace_usage:view", "GET", "usage/daily", 200},
				{"usage_requests:view", "GET", "usage/requests", 200},
			} {
				hdr := nativeHeaders(cookie, sess.CSRFToken)
				hdr.Set("X-Workspace-ID", "default")
				body := ""
				if c.method == "PUT" {
					body = "{"
				}
				res, _ := gateway.request(c.method, "/admin/v1/"+c.path, body, hdr)
				want := 403
				if got[c.name] {
					want = c.admitted
				}
				if res.StatusCode != want {
					t.Errorf("%s expected %d, got %d", c.name, want, res.StatusCode)
				}
			}
			full := tc.grant == "admin" || tc.org == "admin" || tc.grant == "developer"
			workspaceAdmin := tc.grant == "admin" || tc.org == "admin"
			for name, want := range map[string]bool{
				"work_items:manage": full,
				"files:upload":      full || tc.grant == "limited_developer", "files:delete": full, "files:download": full,
				"workspace_members:manage": workspaceAdmin, "workspace:edit": workspaceAdmin,
				"webhooks:manage":         workspaceAdmin,
				"environment_keys:manage": workspaceAdmin, "memory_versions:redact": workspaceAdmin, "scoped_api_keys:manage_all": workspaceAdmin,
				"organization_usage:view": tc.org == "billing" || tc.org == "admin", "gateway:view": tc.org == "developer" || tc.org == "admin",
				"gateway:manage": tc.org == "admin", "spend_limit:manage": tc.org == "admin",
				"deployment_initiator:manage": tc.org == "admin",
				"workspaces:create":           tc.org == "admin", "workspaces:archive": tc.org == "admin", "workspace_usage:view": tc.grant != "user",
				"usage_requests:view": full || tc.grant == "limited_developer", "playground:use": out.PlaygroundAccess,
			} {
				if actual, ok := got[name]; !ok || actual != want {
					t.Errorf("%s available %t present %t, want %t", name, actual, ok, want)
				}
			}
		})
	}
}

func blockedOrganizationPermissions() map[string]bool {
	return map[string]bool{
		"members:manage":          false,
		"service_accounts:manage": false,
		"federation:manage":       false,
		"workspaces:create":       false,
		"workspaces:archive":      false,
		"gateway:view":            false,
		"gateway:manage":          false,
		"spend_limit:manage":      false,
		"organization_usage:view": false,
	}
}

func TestAccountPermissionsSelectedWorkspace(t *testing.T) {
	s := newNativeServer(t, login.ModePassword)
	id := s.seedLocal("permissions", "developer", "active")
	const research = "wrkspc_00000000000000000000000002"
	secondWorkspace(t, s.tserver)
	if _, err := s.pool.Exec(t.Context(), `INSERT INTO workspace_memberships(workspace_id,principal_id,role) VALUES ('research',$1,'admin')`, id); err != nil {
		t.Fatal(err)
	}
	cookie, issued := s.issue(id)
	h := nativeHeaders(cookie, "")
	pending, org := readPermissions(t, s, h)
	if !pending.SelectionRequired || pending.WorkspaceID != "default" || pending.WorkspaceRole != issued.WorkspaceRole || pending.PlaygroundAccess != issued.PlaygroundAccess || pending.ID != issued.ID {
		t.Fatalf("legacy fields changed with selection pending: workspace %q, role %q, selection %t", pending.WorkspaceID, pending.WorkspaceRole, pending.SelectionRequired)
	}
	expectedOrg := blockedOrganizationPermissions()
	expectedOrg["gateway:view"] = true
	if !maps.Equal(org, expectedOrg) {
		t.Fatalf("unselected workspace should only report organization permissions: %v", org)
	}
	h.Set("X-Workspace-ID", research)
	out, got := readPermissions(t, s, h)
	if len(got) <= len(org) || out.WorkspaceID != research || out.SelectionRequired || !got["environment_keys:manage"] || got["members:manage"] || !got["sessions:manage"] {
		t.Fatal("workspace admin must remain separate from organization admin")
	}
	h.Set("X-Workspace-ID", "default")
	out, got = readPermissions(t, s, h)
	if out.WorkspaceID != "default" || got["environment_keys:manage"] || !got["sessions:manage"] {
		t.Fatal("workspace selection changed authority in another tab")
	}
	h.Set("X-Workspace-ID", research)
	if _, err := s.pool.Exec(t.Context(), `UPDATE workspace_memberships SET role='limited_developer' WHERE principal_id=$1 AND workspace_id='research'`, id); err != nil {
		t.Fatal(err)
	}
	out, got = readPermissions(t, s, h)
	if out.WorkspaceID != research || got["environment_keys:manage"] || got["sessions:manage"] || !got["agents:manage"] {
		t.Fatal("stale grant on the same cookie")
	}
	if _, err := s.pool.Exec(t.Context(), `DELETE FROM workspace_memberships WHERE principal_id=$1 AND workspace_id='research'`, id); err != nil {
		t.Fatal(err)
	}
	if res, _ := s.request("GET", "/api/auth/session?include=account_permissions", "", h); res.StatusCode != 404 {
		t.Fatalf("withdrawn workspace status %d", res.StatusCode)
	}
}

func proxyPermission(r matrixRoute) string {
	family, _, _ := strings.Cut(strings.TrimPrefix(r.path, "/v1/"), "/")
	switch {
	case family == "environments" && strings.Contains(r.path, "/work/"):
		return "work_items:manage"
	case family == "deployment_runs":
		return "deployment_runs:view"
	case family == "files":
		switch {
		case r.method == http.MethodPost:
			return "files:upload"
		case r.method == http.MethodDelete:
			return "files:delete"
		case strings.HasSuffix(r.path, "/content"):
			return "files:download"
		default:
			return "files:view"
		}
	case strings.HasSuffix(r.path, "/redact"):
		return "memory_versions:redact"
	default:
		return family + ":manage"
	}
}

func checkPermissionRoutes(t *testing.T, s *nativeServer, cookie, csrf string, got map[string]bool) {
	t.Helper()
	for _, route := range roleMatrix() {
		name := proxyPermission(route)
		allowed, listed := got[name]
		if !listed {
			t.Errorf("permission missing for %s", route.pattern())
			continue
		}
		body := ""
		if route.method == http.MethodPost {
			body = "{"
		}
		path := privateProxy + strings.TrimPrefix(route.request(), "/v1")
		res, _ := s.request(route.method, path, body, nativeHeaders(cookie, csrf))
		// Nonexistent resources and incomplete bodies reach the handler only after admission.
		switch res.StatusCode {
		case http.StatusOK, http.StatusBadRequest, http.StatusNotFound:
			if !allowed {
				t.Errorf("%s blocked but %s returned %d", name, route.pattern(), res.StatusCode)
			}
		case http.StatusForbidden:
			if allowed {
				t.Errorf("%s available but %s refused", name, route.pattern())
			}
		default:
			t.Errorf("%s unexpected status %d", route.pattern(), res.StatusCode)
		}
	}
}

func TestAccountPermissionsChangeWithAuthority(t *testing.T) {
	s := newNativeServer(t, login.ModePassword)
	id := s.seedLocal("authority", "user", "active")
	cookie, _ := s.issue(id)
	h := nativeHeaders(cookie, "")
	out, got := readPermissions(t, s, h)
	if out.WorkspaceID != "" || out.WorkspaceRole != "" || !maps.Equal(got, blockedOrganizationPermissions()) {
		t.Fatalf("unassigned account should receive only organization permissions: %v", got)
	}
	if _, err := s.pool.Exec(t.Context(), `UPDATE principals SET role='admin' WHERE id=$1`, id); err != nil {
		t.Fatal(err)
	}
	out, got = readPermissions(t, s, h)
	if !got["members:manage"] || !got["gateway:manage"] || !got["spend_limit:manage"] || !got["organization_usage:view"] || !got["memory_versions:redact"] || out.WorkspaceRole != "admin" {
		t.Fatal("promotion did not apply on the same cookie")
	}
	if _, err := s.pool.Exec(t.Context(), `UPDATE principals SET role='billing' WHERE id=$1`, id); err != nil {
		t.Fatal(err)
	}
	out, got = readPermissions(t, s, h)
	if out.WorkspaceRole != "billing" || got["members:manage"] || got["gateway:view"] || got["spend_limit:manage"] || got["usage_requests:view"] || !got["workspace_usage:view"] || !got["organization_usage:view"] {
		t.Fatal("billing is summary-only")
	}
	// A billing role overrides ordinary workspace grants. Only an explicit
	// workspace admin grant adds resource access, limited to that workspace.
	for _, grant := range []string{"developer", "admin", "limited_developer"} {
		if _, err := s.pool.Exec(t.Context(), `INSERT INTO workspace_memberships(workspace_id,principal_id,role)
 VALUES ('default',$1,$2) ON CONFLICT(workspace_id,principal_id) DO UPDATE SET role=EXCLUDED.role`, id, grant); err != nil {
			t.Fatal(err)
		}
		out, got = readPermissions(t, s, h)
		admin := grant == "admin"
		if (out.WorkspaceRole == "admin") != admin || got["workspace:edit"] != admin || got["usage_requests:view"] != admin ||
			got["sessions:manage"] != admin || got["members:manage"] || got["spend_limit:manage"] || got["gateway:view"] || !got["organization_usage:view"] {
			t.Fatalf("billing with %s grant returned %s and %v", grant, out.WorkspaceRole, got)
		}
	}
}
