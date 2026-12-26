package api_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/api"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/apikey"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/clioauth"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/identity/identitytest"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/login"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/pgtest"
)

func TestFleetCredentialLifecycle(t *testing.T) {
	s := newNativeServer(t, login.ModePassword)
	ctx := t.Context()
	h, account := federationAccount(t, s)
	_, env := pgtest.NewSession(t, s.pool, "self_hosted")
	_, other := pgtest.NewSession(t, s.pool, "self_hosted")
	_, cloud := pgtest.NewSession(t, s.pool, "cloud")
	manual := issueKey(t, s.pool, string(env), "manual")
	idp := identitytest.NewIdP(t)
	res, err := idp.Client().Get(idp.JWKSURL())
	if err != nil {
		t.Fatal(err)
	}
	var keys struct{ Keys json.RawMessage }
	defer res.Body.Close()
	if err := json.NewDecoder(res.Body).Decode(&keys); err != nil {
		t.Fatal(err)
	}
	// Never print assertion or credential response bodies, including on failure.
	call := func(method, path, body string, headers http.Header, want int) map[string]any {
		t.Helper()
		res, raw := s.request(method, path, body, headers)
		if res.StatusCode != want {
			t.Fatalf("%s %s: HTTP %d want %d", method, path, res.StatusCode, want)
		}
		if want != 200 {
			return nil
		}
		var out map[string]any
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatal(err)
		}
		if out["access_token"] != nil && !strings.Contains(res.Header.Get("Cache-Control"), "no-store") {
			t.Fatal("cacheable token")
		}
		return out
	}
	as := func(token string) http.Header {
		return http.Header{"Content-Type": {"application/json"}, "Authorization": {"Bearer " + token}}
	}
	const issuerURL = "https://issuer.example/ci"
	issuer := call("POST", issuerPath, fmt.Sprintf(`{"name":"idp","issuer_url":%q,"jwks":{"type":"inline","keys":%s}}`, issuerURL, keys.Keys), h, 200)["id"].(string)
	create := func(ids string, want int) string {
		t.Helper()
		resp := call("POST", rulePath, fmt.Sprintf(`{"name":"automation","issuer_id":%q,"target":{"type":"service_account","service_account_id":%q},"match":{"audience":"fleet","subject_prefix":"runner"},"workspace_id":"default","oauth_scope":"org:admin","environment_ids":%s,"token_lifetime_seconds":600}`, issuer, account, ids), h, want)
		rid, _ := resp["id"].(string)
		return rid
	}
	targets := fmt.Sprintf(`[%q]`, env)
	create(targets, 400)
	setRole := func(role string) {
		t.Helper()
		call("POST", serviceAccountsPath+"/"+account, fmt.Sprintf(`{"default_workspace_role":%q}`, role), h, 200)
	}
	setRole("admin")
	create(fmt.Sprintf(`[%q]`, cloud), 400)
	create(fmt.Sprintf(`[%q,%q]`, env, env), 400)
	create(`["env_missing"]`, 400)
	rule := create(targets, 200)
	serial := 0
	exchange := func(id string) http.Header {
		t.Helper()
		serial++
		now := time.Now()
		claims := map[string]any{"iss": issuerURL, "aud": "fleet", "sub": "runner", "iat": now.Unix() - 10, "exp": now.Unix() + 300, "jti": fmt.Sprint(serial)}
		body, _ := json.Marshal(map[string]string{"organization_id": clioauth.OrganizationID, "federation_rule_id": id, "assertion": idp.Mint(t, claims), "grant_type": "urn:ietf:params:oauth:grant-type:jwt-bearer"})
		res := call("POST", "/v1/oauth/token", string(body), http.Header{"Content-Type": {"application/json"}}, 200)
		if res["scope"] != "org:admin" || res["expires_in"] != float64(600) {
			t.Fatal("token scope or lifetime")
		}
		return as(res["access_token"].(string))
	}
	path := func(id string) string { return "/v1/organizations/environments/" + id + "/tokens" }
	endpoint := path(string(env))
	work := "/v1/environments/" + string(env) + "/work"
	fleet := exchange(rule)
	const body = `{"name":"runner"}`
	call("POST", endpoint, body, h, 401)
	s.cookie, s.csrf = h.Get("Cookie"), h.Get("X-CSRF-Token")
	owned := issueAPIKey(t, s.tserver, map[string]any{"name": "control"})["raw_key"].(string)
	call("POST", endpoint, body, http.Header{"X-Api-Key": {owned}, "Content-Type": {"application/json"}}, 403)
	cli := issueCLITokens(t, s.tserver, "user:profile user:inference user:developer org:admin")["access_token"].(string)
	call("POST", endpoint, body, as(cli), 403)
	call("POST", path(string(other)), body, fleet, 403)
	call("POST", path(string(cloud)), body, fleet, 403)
	call("GET", "/v1/organizations/api_keys", "", fleet, 403)
	call("GET", "/v1/agents", "", fleet, 403)
	call("GET", work, "", fleet, 401)
	call("POST", endpoint, `{"name":"job","expires_in":3600}`, fleet, 400)
	call("POST", endpoint, `{"name":"job","name":"other"}`, fleet, 400)
	mint := func() http.Header {
		t.Helper()
		res := call("POST", endpoint, body, fleet, 200)
		secret := res["access_token"].(string)
		if n := res["expires_in"].(float64); n <= 0 || n > 600 {
			t.Fatal("reported lifetime")
		}
		var exact bool
		err := s.pool.QueryRow(ctx, `SELECT k.expires_at=t.expires_at AND k.expires_at>clock_timestamp()
			FROM environment_keys k JOIN federation_tokens t ON t.access_hash=$2
			WHERE k.environment_id=$3 AND k.key_hash=$1`, apikey.Hash(secret), apikey.Hash(strings.TrimPrefix(fleet.Get("Authorization"), "Bearer ")), env).Scan(&exact)
		if err != nil || !exact {
			t.Fatalf("environment and access expiry mismatch: %v", err)
		}
		worker := as(secret)
		call("GET", work, "", worker, 200)
		return worker
	}
	stale := func(key http.Header) {
		t.Helper()
		call("GET", work, "", key, 401)
		call("POST", endpoint, body, fleet, 401)
		call("GET", work, "", as(manual), 200)
		fleet = exchange(rule)
	}
	mismatch := fleet.Clone()
	mismatch.Set("Anthropic-Workspace-Id", "wrkspc_00000000000000000000000002")
	call("POST", endpoint, body, mismatch, 403)
	duplicate := fleet.Clone()
	duplicate["Anthropic-Workspace-Id"] = []string{"default", "default"}
	call("POST", endpoint, body, duplicate, 403)
	for _, change := range []string{"expire", "rule", "issuer"} {
		t.Run("blocked_"+change, func(t *testing.T) {
			testFleetWithdrawal(t, s, fleet, change, endpoint, body, string(env), rule, issuer)
		})
		call("POST", endpoint, body, fleet, 401)
		fleet = exchange(rule)
	}
	key := mint()
	setRole("developer")
	setRole("admin")
	stale(key)
	for _, config := range []string{rulePath + "/" + rule, issuerPath + "/" + issuer} {
		key = mint()
		call("POST", config, `{"enabled":false}`, h, 200)
		call("POST", config, `{"enabled":true}`, h, 200)
		stale(key)
	}
	call("POST", serviceAccountsPath+"/"+account, `{"organization_role":"admin"}`, h, 200)
	fleet = exchange(rule)
	call("GET", "/v1/organizations/api_keys", "", fleet, 403)
	audit := exchange(create("[]", 200))
	call("GET", "/v1/organizations/api_keys", "", audit, 200)
	call("POST", endpoint, body, audit, 403)
	call("GET", issuerPath, "", audit, 401)
	key = mint()
	if _, err := s.pool.Exec(ctx, `UPDATE environments SET archived_at=clock_timestamp() WHERE id=$1`, env); err != nil {
		t.Fatal(err)
	}
	call("POST", endpoint, body, fleet, 403)
	call("GET", work, "", key, 401)
	create(targets, 400)
}

// A fleet may have authenticated before waiting on the target. Withdraw
// authority during that actual database wait and check for durable writes.
func testFleetWithdrawal(t *testing.T, s *nativeServer, headers http.Header, change, path, body, env, rule, issuer string) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	holder, err := credentialFenceConnection(t, ctx, s).Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Rollback(context.Background())
	observer := credentialFenceConnection(t, ctx, s)
	var pid int
	if err := holder.QueryRow(ctx, `SELECT pg_backend_pid() FROM environments WHERE id=$1 FOR UPDATE`, env).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	keyCount := func() int {
		t.Helper()
		var count int
		if err := observer.QueryRow(ctx, `SELECT count(*) FROM environment_keys WHERE federation_rule_id=$1`, rule).Scan(&count); err != nil {
			t.Fatal(err)
		}
		return count
	}
	n := keyCount()
	h := api.NewHandler(s.pool, nil, nil, nil)
	call := startCredentialRequest(t, ctx, h, "POST", path, io.NopCloser(strings.NewReader(body)), headers)
	waitCredentialWrite(t, ctx, observer, pid, "%SELECT id FROM environments%", call)
	switch change {
	case "expire":
		_, err = observer.Exec(ctx, `UPDATE federation_tokens SET expires_at=clock_timestamp() WHERE access_hash=$1`, apikey.Hash(strings.TrimPrefix(headers.Get("Authorization"), "Bearer ")))
	case "rule":
		_, err = observer.Exec(ctx, `UPDATE federation_rules SET name='replaced' WHERE id=$1`, rule)
	case "issuer":
		_, err = observer.Exec(ctx, `UPDATE federation_issuers SET name='replaced' WHERE id=$1`, issuer)
	}
	if err != nil {
		t.Fatal(err)
	}
	if err := holder.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case <-call.done:
		if call.rr.Code != 403 || strings.Contains(call.rr.Body.String(), "access_token") || keyCount() != n {
			t.Fatalf("withdrawal failed: HTTP %d", call.rr.Code)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}
