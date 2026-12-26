package api_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/clioauth"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/federation"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/identity/identitytest"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/login"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/pgtest"
)

// Configure a local signing key through the Console and exchange a fresh
// assertion for each rule. Keep the assertion and token out of diagnostics.
func workloadIssuer(t *testing.T, s *nativeServer, h http.Header) (string, func(string, string) http.Header) {
	t.Helper()
	idp := identitytest.NewIdP(t)
	res, err := idp.Client().Get(idp.JWKSURL())
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var keys struct{ Keys json.RawMessage }
	if err := json.NewDecoder(res.Body).Decode(&keys); err != nil {
		t.Fatal(err)
	}
	const url = "https://issuer.example/ci"
	raw := expectManagement(t, s, "POST", issuerPath, fmt.Sprintf(`{"name":"idp","issuer_url":%q,"jwks":{"type":"inline","keys":%s}}`, url, keys.Keys), h, 200)
	var issuer struct{ ID string }
	if json.Unmarshal(raw, &issuer) != nil || issuer.ID == "" {
		t.Fatal("missing issuer")
	}
	serial := 0
	return issuer.ID, func(rule, scope string) http.Header {
		t.Helper()
		serial++
		now := time.Now()
		claims := map[string]any{"iss": url, "aud": "fleet", "sub": "runner", "iat": now.Unix() - 10, "exp": now.Unix() + 300, "jti": fmt.Sprint(serial)}
		body, err := json.Marshal(map[string]string{"organization_id": clioauth.OrganizationID, "federation_rule_id": rule, "assertion": idp.Mint(t, claims), "grant_type": "urn:ietf:params:oauth:grant-type:jwt-bearer"})
		if err != nil {
			t.Fatal(err)
		}
		res, raw := s.request("POST", "/v1/oauth/token", string(body), http.Header{"Content-Type": {"application/json"}})
		var token struct {
			Access string `json:"access_token"`
			Scope  string
			Expiry int `json:"expires_in"`
		}
		if res.StatusCode != 200 || !strings.Contains(res.Header.Get("Cache-Control"), "no-store") || json.Unmarshal(raw, &token) != nil || token.Scope != scope || token.Expiry != 600 || token.Access == "" {
			t.Fatalf("invalid %s grant: HTTP %d", scope, res.StatusCode)
		}
		return http.Header{"Content-Type": {"application/json"}, "Authorization": {"Bearer " + token.Access}}
	}
}

func workloadRule(t *testing.T, s *nativeServer, h http.Header, issuer, account, scope string, envs ...string) string {
	t.Helper()
	b := map[string]any{"name": "fixture", "issuer_id": issuer, "target": map[string]string{"type": "service_account", "service_account_id": account}, "match": map[string]string{"audience": "fleet", "subject_prefix": "runner"}, "workspace_id": "default", "oauth_scope": scope, "token_lifetime_seconds": 600}
	if len(envs) > 0 {
		b["environment_ids"] = envs
	}
	data, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	raw := expectManagement(t, s, "POST", rulePath, string(data), h, 200)
	var r struct{ ID string }
	if json.Unmarshal(raw, &r) != nil || r.ID == "" {
		t.Fatal("missing workload rule")
	}
	return r.ID
}

// Replacing an inherited Default grant with an explicit one in the
// same account update preserves uninterrupted workspace authority.
func TestWorkloadGrantContinuity(t *testing.T) {
	s := newNativeServer(t, login.ModePassword)
	h, _ := federationAccount(t, s)
	raw := expectManagement(t, s, "POST", serviceAccountsPath, `{"name":"inherited","organization_role":"admin"}`, h, 200)
	var owner struct{ ID string }
	if json.Unmarshal(raw, &owner) != nil || owner.ID == "" {
		t.Fatal("missing account")
	}
	path := serviceAccountsPath + "/" + owner.ID
	_, env := pgtest.NewSession(t, s.pool, "self_hosted")
	issuer, exchange := workloadIssuer(t, s, h)
	issue := func(scope string, envs ...string) http.Header {
		t.Helper()
		return exchange(workloadRule(t, s, h, issuer, owner.ID, scope, envs...), scope)
	}
	fleet := issue("org:admin", string(env))
	audit := issue("org:admin")
	dev := issue("workspace:developer")
	model := issue("workspace:inference")
	endpoint := "/v1/organizations/environments/" + string(env) + "/tokens"
	work := "/v1/environments/" + string(env) + "/work"
	res, raw := s.request("POST", endpoint, `{"name":"runner"}`, fleet)
	var key struct {
		Token string `json:"access_token"`
	}
	if res.StatusCode != 200 || json.Unmarshal(raw, &key) != nil || key.Token == "" {
		t.Fatal("worker key issuance")
	}
	worker := http.Header{"Authorization": {"Bearer " + key.Token}}
	check := func(auditStatus, workerStatus int) {
		t.Helper()
		for _, tc := range []struct {
			path string
			hdr  http.Header
			want int
		}{
			{"/v1/organizations/api_keys", audit, auditStatus}, {work, worker, workerStatus}, {"/v1/agents", dev, 200},
		} {
			resp, _ := s.request("GET", tc.path, "", tc.hdr)
			if resp.StatusCode != tc.want {
				t.Errorf("GET %s returned %d, want %d", tc.path, resp.StatusCode, tc.want)
			}
		}
		for _, tc := range []struct {
			name  string
			token http.Header
			want  bool
		}{
			{"fleet", fleet, workerStatus == 200}, {"inference", model, true},
		} {
			a, err := federation.Authenticate(t.Context(), s.pool, strings.TrimPrefix(tc.token.Get("Authorization"), "Bearer "))
			if tc.want && (err != nil || !a.CanExchange()) || !tc.want && !errors.Is(err, federation.ErrDenied) {
				t.Errorf("%s grant: want live=%t, err=%v", tc.name, tc.want, err)
			}
		}
	}
	check(200, 200)
	expectManagement(t, s, "POST", path, `{"organization_role":"developer","default_workspace_role":"admin"}`, h, 200)
	check(401, 200)
	expectManagement(t, s, "POST", path, `{"organization_role":"admin"}`, h, 200)
	check(401, 200)
	expectManagement(t, s, "POST", path, `{"organization_role":"developer","default_workspace_role":"developer"}`, h, 200)
	check(401, 401)
	expectManagement(t, s, "POST", path, `{"default_workspace_role":"admin"}`, h, 200)
	check(401, 401)
}

// The same service account can write with an owned key and a workload
// grant. Only the grant creates service_account_actor versions.
func TestWorkloadMemoryVersionActors(t *testing.T) {
	ns := newNativeServer(t, login.ModePassword)
	s := ns.tserver
	h, account := federationAccount(t, ns)
	issuer, exchange := workloadIssuer(t, ns, h)
	const scope = "workspace:developer"
	grant := exchange(workloadRule(t, ns, h, issuer, account, scope), scope)
	auth := map[string]string{"Authorization": grant.Get("Authorization")}
	admin, keyID := issueOwnedHTTP(t, ns, h, "admin", nil)
	service, serviceID := issueOwnedHTTP(t, ns, h, "same owner", &account)
	s.key = admin
	store := createMemoryStore(t, s, "different actors")
	base := "/v1/memory_stores/" + store
	created := ownedMemoryRequest(t, s, "POST", base+"/memories", map[string]any{"path": "/owned.md", "content": "one"}, auth)
	version := created["memory_version_id"].(string)
	path := base + "/memory_versions/" + version
	ownedMemoryRequest(t, s, "POST", base+"/memories/"+created["id"].(string), map[string]any{"content": "two"}, ownedHeaders("x-api-key", service))

	rows := listVersions(t, s, store, "service_account_id="+account)
	if len(rows) != 1 || rows[0]["id"] != version {
		t.Fatalf("service account filter returned %d rows or the wrong version", len(rows))
	}
	assertMemoryActor(t, rows[0], "created_by", "service_account_actor", "service_account_id", account)
	if got := listVersions(t, s, store, "service_account_id=svac_other"); len(got) != 0 {
		t.Fatalf("foreign account matched %d versions", len(got))
	}
	own := listVersions(t, s, store, "api_key_id="+serviceID)
	if len(own) != 1 || own[0]["id"] == version {
		t.Fatal("incorrect direct-key filter")
	}
	assertMemoryActor(t, own[0], "created_by", "api_actor", "api_key_id", serviceID)
	assertOwnedResponse(t, s.doRaw("POST", path+"/redact", nil, auth), http.StatusForbidden)
	before := ownedMemoryRequest(t, s, "GET", path, nil, auth)
	if before["redacted_by"] != nil || before["content"] != "one" {
		t.Fatal("developer changed a version")
	}
	ownedMemoryRequest(t, s, "POST", path+"/redact", nil, ownedHeaders("x-api-key", admin))
	after := ownedMemoryRequest(t, s, "GET", path, nil, auth)
	assertMemoryActor(t, after, "created_by", "service_account_actor", "service_account_id", account)
	assertMemoryActor(t, after, "redacted_by", "api_actor", "api_key_id", keyID)
}
