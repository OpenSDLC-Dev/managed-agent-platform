package modelgateway_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/api"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/apikey"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/clioauth"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/federation"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/modelgateway/store"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/workspace"
)

func TestServiceWorkloadBoundaries(t *testing.T) {
	e := newEnv(t)
	exec := func(sql string, args ...any) { t.Helper(); _, err := e.pool.Exec(e.ctx, sql, args...); e.must(err) }
	exec(`INSERT INTO federation_issuers(id,name,issuer_url,jwks)
        VALUES ('issued','CI','https://ci.example.org','{}');
 INSERT INTO principals(id,issuer,subject,kind,role) VALUES('principal_synthetic','fixture','svc','service_account','admin');
 INSERT INTO workspace_memberships(workspace_id,principal_id,role) VALUES ('default','principal_synthetic','admin') ON CONFLICT(workspace_id,principal_id) DO UPDATE SET role='admin';`)
	scopes := []federation.Scope{federation.Inference, federation.Developer, federation.OrgAdmin}
	tokens := map[federation.Scope]string{}
	for i, s := range scopes {
		token := federation.AccessPrefix + strings.Repeat(string(rune('A'+i)), 43)
		if !federation.IsAccess(token) || federation.IsAccess(token[:len(clioauth.AccessPrefix)+43]) {
			t.Fatal("credential dispatch")
		}
		tokens[s] = token
		exec(`INSERT INTO federation_rules(id,name,issuer_id,principal_id,workspace_id,scope,matcher)
			VALUES($1,'Test','issued','principal_synthetic','default',$1,'{"audience":"job","subject_prefix":"build"}')`, s)
		exec(`INSERT INTO federation_tokens(access_hash,rule_id,rule_revision,issuer_revision,expires_at)
			VALUES($1,$2,1,1,clock_timestamp()+interval '1 hour')`, apikey.Hash(token), s)
	}
	var calls atomic.Int32
	guard := func(next func(http.ResponseWriter, *http.Request, fakeCall)) *fake {
		return newFake(t, func(w http.ResponseWriter, r *http.Request, c fakeCall) {
			calls.Add(1)
			if strings.Contains(c.Header.Get("Authorization"), federation.AccessPrefix) || c.Header.Get("anthropic-workspace-id") != "" || strings.Contains(c.Header.Get("x-api-key"), federation.AccessPrefix) {
				t.Error("leaked a workload header")
			}
			next(w, r, c)
		})
	}
	up := e.provider(guard(message("done")).URL)
	e.credential(up, "test-credential", 1)
	e.alias("fast", target(e.deployment(up, "fixture"), 0))
	p := onOpenAI(e, "gitee", guard(vectors).URL)
	e.alias("text", target(e.deployment(p, "embedding-endpoint", func(d *store.Deployment) { d.Kind = store.KindEmbedding }), 0))
	e.alias("ranker", target(e.deployment(p, "ranking-endpoint", func(d *store.Deployment) { d.Kind = store.KindRerank }), 0))
	e.start()
	control := api.NewHandler(e.pool, nil, nil, nil)
	var checks int
	request := func(handler http.Handler, method, path, token string, headers []string, want int) {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader("{}"))
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("Content-Type", "application/json")
		for _, v := range headers {
			r.Header.Add("anthropic-workspace-id", v)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		checks++
		if w.Code != want {
			t.Errorf("case=%d %s %s %d, expected %d", checks, method, path, w.Code, want)
		}
	}
	for _, s := range scopes {
		for _, hdr := range [][]string{nil, {"default"}, {workspace.DefaultPublicID}, {"wrkspc_missing"}, {"default", "default"}} {
			allowed := len(hdr) == 0 || len(hdr) == 1 && (hdr[0] == "default" || hdr[0] == workspace.DefaultPublicID)
			code := func(target federation.Scope, ok int) int {
				if allowed && s == target {
					return ok
				}
				return 403
			}
			for _, p := range []string{"/v1/models", "/anthropic/v1/models", "/openai/v1/models"} {
				request(e.handler, "GET", p, tokens[s], hdr, code(federation.Inference, 200))
			}
			for _, p := range []string{
				"/v1/messages", "/anthropic/v1/messages/count_tokens", "/v1/chat/completions", "/openai/v1/responses",
				"/v1/responses/input_tokens", "/openai/v1/responses/input_tokens", "/v1/embeddings", "/v1/rerank",
			} {
				request(e.handler, "POST", p, tokens[s], hdr, code(federation.Inference, 400))
			}
			for _, p := range []string{"/v1/agents", "/v1/environments", "/v1/sessions"} {
				request(control, "GET", p, tokens[s], hdr, code(federation.Developer, 200))
			}
			for _, p := range []string{"/v1/organizations/workspaces", "/v1/organizations/api_keys"} {
				request(control, "GET", p, tokens[s], hdr, code(federation.OrgAdmin, 200))
			}
			request(control, "GET", "/v1/environments/env_test/%77ork/%70oll", tokens[s], hdr, 403)
		}
	}
	for _, pair := range []struct{ path, body string }{
		{"/anthropic/v1/messages", `{"model":"fast","max_tokens":4,"messages":[]}`},
		{"/v1/responses/input_tokens", `{"model":"fast","input":"hello"}`},
		{"/openai/v1/responses/input_tokens", `{"model":"fast","input":"hello"}`},
		{"/openai/v1/embeddings", clientText},
		{"/v1/rerank", clientRerank},
	} {
		for _, s := range scopes {
			want := 403
			if s == federation.Inference {
				want = 200
			}
			res, _ := e.do("POST", pair.path, pair.body, map[string]string{"Authorization": "Bearer " + tokens[s], "anthropic-workspace-id": "default"})
			if res.StatusCode != want {
				t.Errorf("scope %s route %s response %d want %d", s, pair.path, res.StatusCode, want)
			}
			if res.StatusCode == 200 {
				row := e.row(res.Header.Get("request-id"))
				if strings.HasSuffix(pair.path, "/input_tokens") && (row.Endpoint != "count_tokens" || row.Cost != nil || row.Tokens != nil) {
					t.Errorf("unexpected charge or endpoint for %s", pair.path)
				}
				if row.PrincipalID != "principal_synthetic" || row.APIKeyID != "" || row.WorkspaceID != workspace.Default || row.Status != 200 {
					t.Errorf("incorrect ledger binding for %s", pair.path)
				}
			}
			checks++
		}
	}
	if calls.Load() != 5 {
		t.Errorf("wanted 5 actual upstream requests, got %d", calls.Load())
	}

	exec(`UPDATE federation_tokens SET expires_at=clock_timestamp() WHERE rule_id='workspace:inference'`)
	request(e.handler, "GET", "/v1/models", tokens[federation.Inference], nil, 401)
	exec(`UPDATE federation_rules SET enabled=false WHERE scope='workspace:developer'`)
	request(control, "GET", "/v1/agents", tokens[federation.Developer], nil, 401)
	request(control, "GET", "/v1/organizations/api_keys", tokens[federation.OrgAdmin], nil, 200)
	exec(`UPDATE federation_issuers SET enabled=false`)
	request(control, "GET", "/v1/organizations/api_keys", tokens[federation.OrgAdmin], nil, 401)
	t.Logf("checked %d route and authorization cases", checks)
}
