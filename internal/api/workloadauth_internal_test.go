package api

import (
	"context"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/apikey"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/federation"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/identity"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/pgtest"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/principal"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/workspace"
)

func workloadAccount() federation.Authority {
	return federation.Authority{PrincipalID: domain.NewID(domain.PrefixPrincipal).String(), WorkspaceID: "wrkspc_one", WorkspaceKey: "one", Role: identity.RoleAdmin, WorkspaceRole: workspace.Admin, Scope: federation.Developer}
}

func TestWorkloadManagementScopes(t *testing.T) {
	mux := http.NewServeMux()
	ok := func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) }
	mux.HandleFunc("GET /v1/environments/{id}/work/poll", roleGate(identity.RoleNone, ok))
	mux.HandleFunc("GET /v1/environments/{id}/work/{work_id}", roleGate(identity.RoleDeveloper, ok))
	mux.HandleFunc("POST /v1/memory_stores/{id}/memory_versions/{vid}/redact", roleGate(identity.RoleAdmin, ok))
	mux.HandleFunc("GET /v1/organizations/workspaces", cliAdminRead(roleGate(identity.RoleAdmin, ok)))
	mux.HandleFunc("GET /v1/organizations/api_keys", cliAdminRead(roleGate(identity.RoleAdmin, ok)))
	mux.HandleFunc("GET /v1/organizations/api_keys/{id}", cliAdminRead(roleGate(identity.RoleAdmin, ok)))
	mux.HandleFunc("POST /v1/organizations/api_keys", roleGate(identity.RoleAdmin, ok))
	mux.HandleFunc("POST /v1/agents", roleGate(identity.RoleDeveloper, ok))
	mux.HandleFunc("GET /api/auth/session", roleGate(identity.RoleUser, ok))
	for _, tc := range []struct {
		method, path string
		scope        federation.Scope
	}{
		{"GET", "/v1/environments/env/work/poll", ""},
		{"GET", "/v1/environments/env/%77ork/%70oll", ""},
		{"GET", "/v1/environments/env/work/item", federation.Developer},
		{"POST", "/v1/memory_stores/store/memory_versions/ver/redact", ""},
		{"GET", "/v1/organizations/workspaces", federation.OrgAdmin},
		{"HEAD", "/v1/organizations/api_keys", federation.OrgAdmin},
		{"GET", "/v1/%6frganizations/api_keys/key", federation.OrgAdmin},
		{"POST", "/v1/organizations/api_keys", ""},
		{"POST", "/v1/agents", federation.Developer},
		{"GET", "/api/auth/session", ""},
	} {
		for _, scope := range []federation.Scope{federation.Inference, federation.Developer, federation.OrgAdmin, "workspace:manage_tunnels"} {
			a := workloadAccount()
			a.Scope = scope
			r, err := workloadRequest(httptest.NewRequest(tc.method, tc.path, nil), a)
			if err != nil {
				t.Fatal(err)
			}
			result := httptest.NewRecorder()
			mux.ServeHTTP(result, r)
			want := http.StatusForbidden
			if scope == tc.scope {
				want = http.StatusNoContent
			}
			if result.Code != want {
				t.Errorf("%s %s scope %s: %d want %d", tc.method, tc.path, scope, result.Code, want)
			}
		}
	}
}

func TestWorkloadAttribution(t *testing.T) {
	a := workloadAccount()
	for _, ids := range [][]string{nil, {a.WorkspaceID}, {"elsewhere"}, {a.WorkspaceID, a.WorkspaceID}, {""}} {
		req := httptest.NewRequest("POST", "/v1/agents", nil)
		for _, id := range ids {
			req.Header.Add("anthropic-workspace-id", id)
		}
		r, err := workloadRequest(req, a)
		if len(ids) > 1 || len(ids) == 1 && ids[0] != a.WorkspaceID {
			if err == nil || r != nil {
				t.Fatalf("accepted %q", ids)
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		ctx := r.Context()
		if workspace.ID(ctx) != a.WorkspaceKey || principalFrom(ctx) != a.PrincipalID {
			t.Errorf("wrong workspace or attribution for %q", ids)
		}
		if _, ok := identityFrom(ctx); ok {
			t.Error("treated as human")
		}
		if _, ok := ownedKeyFrom(ctx); ok {
			t.Error("treated as API key")
		}
		want := map[string]string{"type": "service_account_actor", "service_account_id": principal.PublicID(a.PrincipalID, "service_account")}
		if got := memoryActor(ctx); !maps.Equal(got, want) {
			t.Errorf("memory actor=%v want %v", got, want)
		}
		ctx = context.WithValue(ctx, ctxKeyWorkSession, "sesn_worker")
		if got := memoryActor(ctx); got["session_id"] != "sesn_worker" {
			t.Errorf("worker precedence %v", got)
		}
	}
}

func TestWorkloadWritesAreMeteredAndRecheckMembership(t *testing.T) {
	ctx := t.Context()
	s := server{pool: pgtest.NewPool(t)}
	a := workloadAccount()
	a.WorkspaceKey = workspace.Default
	a.Role, a.WorkspaceRole = identity.RoleDeveloper, workspace.Developer
	if err := s.pool.QueryRow(ctx, `SELECT public_id FROM workspaces WHERE id='default'`).Scan(&a.WorkspaceID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.pool.Exec(ctx, `INSERT INTO principals(id,issuer,subject,kind,role)
        VALUES ($1,'test','federated','service_account','developer')`, a.PrincipalID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.pool.Exec(ctx, `INSERT INTO workspace_memberships(workspace_id,principal_id,role)
        VALUES ('default',$1,'developer') ON CONFLICT (workspace_id,principal_id) DO UPDATE SET role='developer'`, a.PrincipalID); err != nil {
		t.Fatal(err)
	}
	token := federation.AccessPrefix + strings.Repeat("a", 43)
	if _, err := s.pool.Exec(ctx, `INSERT INTO federation_issuers(id,name,issuer_url,jwks)
		VALUES ('i','CI','https://ci.example.org','{}')`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.pool.Exec(ctx, `INSERT INTO federation_rules(id,name,issuer_id,principal_id,workspace_id,scope,matcher)
		VALUES ('r','test','i',$1,'default','workspace:developer','{"audience":"jobs","subject_prefix":"job"}')`, a.PrincipalID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.pool.Exec(ctx, `INSERT INTO federation_tokens(access_hash,rule_id,rule_revision,issuer_revision,expires_at)
		VALUES ($1,'r',1,1,clock_timestamp()+interval '5 minutes')`, apikey.Hash(token)); err != nil {
		t.Fatal(err)
	}
	a, err := federation.Authenticate(ctx, s.pool, token)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/agents", s.handle(identity.RoleDeveloper, func(r *http.Request) (any, error) {
		tx, err := s.beginResourceWrite(r.Context())
		if err != nil {
			return nil, err
		}
		return struct{}{}, tx.Commit(r.Context())
	}))
	post := func(want int, remaining string) {
		t.Helper()
		r, err := workloadRequest(httptest.NewRequestWithContext(ctx, "POST", "/v1/agents", nil), a)
		if err != nil {
			t.Fatal(err)
		}
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		got := w.Header().Get("anthropic-ratelimit-requests-remaining")
		if w.Code != want || got != remaining {
			t.Fatalf("write returned %d with remaining %q, want %d and %q: %s", w.Code, got, want, remaining, w.Body.String())
		}
	}
	a.Scope = federation.Inference
	post(http.StatusForbidden, "")
	a.Scope = federation.Developer
	post(http.StatusOK, "299")
	// The HTTP dispatcher took its snapshot before this grant was withdrawn.
	if _, err := s.pool.Exec(ctx, `DELETE FROM workspace_memberships WHERE principal_id=$1 AND workspace_id='default'`, a.PrincipalID); err != nil {
		t.Fatal(err)
	}
	post(http.StatusForbidden, "298")
}

func TestWorkloadDefaultWorkspaceAlias(t *testing.T) {
	for _, def := range []bool{false, true} {
		a := workloadAccount()
		if def {
			a.WorkspaceKey = workspace.Default
			a.WorkspaceID = workspace.DefaultPublicID
		}
		for _, headers := range [][]string{nil, {a.WorkspaceID}, {"default"}, {"default", "default"}, {a.WorkspaceID, "default"}, {"Default"}, {"default,default"}, {""}} {
			r := httptest.NewRequest("GET", "/v1/agents", nil)
			for _, value := range headers {
				r.Header.Add("anthropic-workspace-id", value)
			}
			want := len(headers) == 0 || len(headers) == 1 && (headers[0] == a.WorkspaceID || def && headers[0] == "default")
			got, err := workloadRequest(r, a)
			if want != (err == nil) || want && workspace.ID(got.Context()) != a.WorkspaceKey {
				t.Errorf("default=%t headers=%q want=%t err=%v", def, headers, want, err)
			}
		}
	}
}
