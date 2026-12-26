package api_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/login"
)

const (
	issuerPath = "/api/console/organizations/default/federation_issuers"
	rulePath   = "/api/console/organizations/default/federation_rules"
)

func federationAccount(t *testing.T, s *nativeServer) (http.Header, string) {
	t.Helper()
	admin := seedMember(t, s, "admin", "admin", "console")
	cookie, session := s.issue(admin)
	h := nativeHeaders(cookie, session.CSRFToken)
	raw := expectManagement(t, s, "POST", serviceAccountsPath, `{"name":"ci-federated","default_workspace_role":"developer"}`, h, 200)
	var a struct{ ID string }
	if json.Unmarshal(raw, &a) != nil || !strings.HasPrefix(a.ID, "svac_") {
		t.Fatal("missing service account")
	}
	return h, a.ID
}

func TestConsoleFederation(t *testing.T) {
	s := newNativeServer(t, login.ModePassword)
	h, account := federationAccount(t, s)
	cookie, session := s.issue(seedMember(t, s, "developer", "developer", "console"))
	for _, path := range []string{issuerPath, rulePath} {
		expectManagement(t, s, "GET", path, "", nativeHeaders(cookie, session.CSRFToken), 403)
		expectManagement(t, s, "POST", path, `{}`, nativeHeaders(cookie, session.CSRFToken), 403)
		expectManagement(t, s, "GET", path, "", http.Header{"Authorization": {"Bearer unrelated"}}, 401)
		expectManagement(t, s, "POST", path, `{}`, nativeHeaders(cookie, ""), 403)
	}
	read := func(method, path, body string) map[string]any {
		t.Helper()
		res, raw := s.request(method, path, body, h)
		var obj map[string]any
		if res.StatusCode != 200 || !strings.Contains(res.Header.Get("Cache-Control"), "no-store") || json.Unmarshal(raw, &obj) != nil {
			t.Fatalf("%s %s: HTTP %d cache=%q", method, path, res.StatusCode, res.Header.Get("Cache-Control"))
		}
		return obj
	}
	input := `{"name":"ci","issuer_url":"https://issuer.example"}`
	issuer := read("POST", issuerPath, input)
	id := issuer["id"].(string)
	if !strings.HasPrefix(id, "fdis_") || issuer["type"] != "federation_issuer" || issuer["check_jti"] != true || issuer["max_jwt_lifetime_seconds"] != float64(3600) || issuer["jwks"].(map[string]any)["type"] != "discovery" {
		t.Fatal("bad issuer defaults")
	}
	expectManagement(t, s, "POST", issuerPath, input, h, 409)
	for _, body := range []string{
		`{"name":"a","name":"b"}`, `{"name":"a","n\u0061me":"b"}`, `{"Name":"a"}`,
		`{"check_jti":null}`, `{"jwks":{}}`, `{"max_jwt_lifetime_seconds":0}`,
		`{"jwks":{"type":"discovery","type":"inline"}}`,
		`{"jwks":{"type":"discovery","url":"https://keys.example"}}`,
		`{"jwks":{"type":"discovery","typo":true}}`,
		`{"jwks":{"type":"inline","keys":[]}}`,
		`{"issuer_url":"http://issuer.example"}`,
	} {
		expectManagement(t, s, "POST", issuerPath+"/"+id, body, h, 400)
	}
	rule := func(name string) string {
		return fmt.Sprintf(`{"issuer_id":%q,"name":%q,"target":{"type":"service_account","service_account_id":%q},"workspace_id":"default","oauth_scope":"workspace:developer","match":{"audience":"https://platform.example","subject_prefix":"repo:acme/*","claims":{"ref":"refs/heads/main"}}}`, id, name, account)
	}
	one := read("POST", rulePath, rule("ci-develop"))
	rid := one["id"].(string)
	if !strings.HasPrefix(rid, "fdrl_") || one["type"] != "federation_rule" || one["token_lifetime_seconds"] != float64(3600) || !strings.HasPrefix(one["workspace_id"].(string), "wrkspc_") || one["target"].(map[string]any)["service_account_id"] != account {
		t.Fatal("bad rule defaults")
	}
	item := rulePath + "/" + rid
	for _, body := range []string{
		`{"match":{"subject_prefix":"ci"}}`, `{"match":{"audience":" " ,"subject_prefix":"repo"}}`,
		`{"match":{"audience":"acme"}}`, `{"match":{"audience":"acme","subject_prefix":"*"}}`,
		`{"match":{"audience":"acme","subject_prefix":"r*po"}}`,
		`{"match":{"audience":"acme","subject_prefix":"repo","condition":"false"}}`,
		`{"match":{"audience":"acme","claims":{"a":"repo","a":"foo"}}}`,
		`{"match":{"audience":"acme","claims":{"a":null}}}`,
		`{"match":{"audience":"acme","claims":{"ref":{"x":true}}}}`,
		`{"workspace_id":"wrkspc_missing"}`, `{"applies_to_all_workspaces":true}`,
		`{"oauth_scope":"workspace:manage_tunnels"}`, `{"oauth_scope":"org:admin"}`,
		`{"environment_ids":["env_other"]}`, `{"token_lifetime_seconds":59}`, `{"token_lifetime_seconds":86401}`,
		`{"target":{"type":"service_account","service_account_id":"svac_missing"}}`,
		`{"target":{"type":"user","service_account_id":"user_wrong"}}`,
	} {
		expectManagement(t, s, "POST", item, body, h, 400)
	}
	if row := read("GET", item, ""); row["name"] != one["name"] || row["updated_at"] != one["updated_at"] {
		t.Fatal("failed edit changed rule")
	}
	read("POST", rulePath, rule("ci-two"))
	list := read("GET", rulePath+"?limit=1", "")
	page := list["next_page"].(string)
	next := read("GET", rulePath+"?limit=1&page="+page, "")
	if list["has_more"] != true || next["has_more"] != false || next["data"].([]any)[0].(map[string]any)["id"] != rid {
		t.Fatal("rule paging")
	}
	expectManagement(t, s, "GET", issuerPath+"?page="+page, "", h, 400)
	changed := read("POST", item, `{"enabled":false,"match":{"audience":"another","claims":{"job":"build"}}}`)
	if changed["enabled"] != false || len(changed["match"].(map[string]any)) != 2 {
		t.Fatal("match was not replaced as a unit")
	}
	if read("POST", issuerPath+"/"+id, `{"enabled":false}`)["enabled"] != false {
		t.Fatal("issuer remained enabled")
	}
	if read("GET", issuerPath+"/"+id, "")["name"] != "ci" {
		t.Fatal("unexpected issuer")
	}
}

func TestMissingFederationConfig(t *testing.T) {
	s := newNativeServer(t, login.ModePassword)
	h, _ := federationAccount(t, s)
	for _, p := range []struct{ path, prefix string }{{issuerPath, "fdis"}, {rulePath, "fdrl"}} {
		for _, suffix := range []string{domain.NewID(p.prefix).String(), "bad", "%00", "%FF"} {
			for _, m := range []string{"GET", "POST"} {
				body := ""
				if m == "POST" {
					body = `{"enabled":false}`
				}
				resp, raw := s.request(m, p.path+"/"+suffix, body, h)
				var v struct {
					Error struct{ Type, Message string }
				}
				if json.Unmarshal(raw, &v) != nil || resp.StatusCode != http.StatusNotFound || v.Error.Type != "not_found_error" || v.Error.Message != "Not found" || resp.Header.Get("X-Should-Retry") != "false" {
					t.Errorf("%s %s (%s): HTTP %d type=%q retry=%q", m, p.prefix, suffix, resp.StatusCode, v.Error.Type, resp.Header.Get("X-Should-Retry"))
				}
			}
		}
	}
}
