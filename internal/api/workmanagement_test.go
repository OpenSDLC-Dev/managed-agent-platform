package api_test

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/workspace"
	sdk "github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
)

const recordedWorkScopeRefusal = "OAuth token does not meet scope requirement any_of(org:sessions:claude_code, user:developer, user:sessions:claude_code, workspace:developer)"

func TestWorkManagementRoutes(t *testing.T) {
	s := newTestServer(t)
	env, sid, key := selfHostedWorker(t, s, "work-management")
	id := s.enqueueAndPoll(t, env, sid, key)
	work := "/v1/environments/" + env + "/work"
	item := work + "/" + id
	// The live environment key was refused before validation, including
	// on an update with no metadata (2026-09-02 batch2, #550).
	for _, path := range []string{item, strings.Replace(item, "/work/", "/%77ork/", 1), work + "/work_missing"} {
		for _, method := range []string{"GET", "POST"} {
			res, body, _ := s.workReq(t, method, path, key, nil)
			wantErrMsg(t, res.StatusCode, body, 403, "permission_error", recordedWorkScopeRefusal)
			res, body, _ = s.workReq(t, method, path, "unissued", nil)
			wantErr(t, res.StatusCode, body, 401, "authentication_error")
		}
	}
	other := secondWorkspace(t, s)
	for _, tc := range []struct{ method, path string }{
		{"GET", item}, {"POST", item}, {"GET", work + "/stats"},
	} {
		status, body := other.do(tc.method, tc.path, map[string]any{"metadata": map[string]string{"owner": "other"}})
		wantErr(t, status, body, 404, "not_found_error")
	}
	// The management credential only reaches the two item operations and stats.
	for _, tc := range []struct{ method, path string }{
		{"GET", work}, {"GET", work + "/poll"}, {"GET", work + "/%70oll"},
		{"POST", item + "/ack"}, {"POST", item + "/stop"}, {"POST", item + "/tool-start"},
		{"GET", item + "/stop-status?session_id=" + sid}, {"POST", item + "/heartbeat"},
	} {
		status, body := s.do(tc.method, tc.path, nil)
		wantErr(t, status, body, 401, "authentication_error")
	}
	client := sdk.NewClient(option.WithoutEnvironmentDefaults(), option.WithBaseURL(s.url), option.WithAPIKey(s.managementKey()), option.WithMaxRetries(0))
	w := client.Beta.Environments.Work
	check, err := w.Get(t.Context(), id, sdk.BetaEnvironmentWorkGetParams{EnvironmentID: env})
	if err != nil || check.ID != id || check.Data.ID != sid || check.Secret != "" || len(check.Metadata) != 0 {
		t.Fatalf("read work: %v, unexpected original item", err)
	}
	updated, err := w.Update(t.Context(), id, sdk.BetaEnvironmentWorkUpdateParams{
		EnvironmentID:                   env,
		BetaSelfHostedWorkUpdateRequest: sdk.BetaSelfHostedWorkUpdateRequestParam{Metadata: map[string]string{"owner": "test"}},
	})
	if err != nil || updated.ID != id || updated.Secret != "" || updated.Metadata["owner"] != "test" {
		t.Fatalf("update work: %v, unexpected result", err)
	}
	stats, err := w.Stats(t.Context(), env, sdk.BetaEnvironmentWorkStatsParams{})
	if err != nil || stats.Pending != 1 {
		t.Fatalf("stats: %v, %v", stats, err)
	}
	token := issueCLITokens(t, s, "user:profile user:developer", workspace.DefaultPublicID)["access_token"].(string)
	res, body, _ := s.workReq(t, http.MethodGet, item, token, nil)
	if res.StatusCode != 200 || body["id"] != id || body["secret"] != nil {
		t.Fatalf("CLI read: status %d", res.StatusCode)
	}
	seedQuota(t, s, "other", 1200)
	for _, tc := range []struct{ method, path string }{{"GET", item}, {"POST", item}, {"GET", work + "/stats"}} {
		status, _ := s.do(tc.method, tc.path, nil)
		if status != 429 {
			t.Errorf("management %s %s at limit: %d", tc.method, tc.path, status)
		}
	}
	if res, _, _ := s.workReq(t, "GET", work+"/stats", key, nil); res.StatusCode != 200 || res.Header.Get("anthropic-ratelimit-requests-limit") != "" {
		t.Fatalf("worker stats at limit: %d", res.StatusCode)
	}
}

func TestWorkConsoleManagement(t *testing.T) {
	s := newPrivateServer(t)
	env, sid, key := selfHostedWorker(t, s.tserver, "console-work")
	id := s.enqueueAndPoll(t, env, sid, key)
	work := privateProxy + "/environments/" + env + "/work"
	item := work + "/" + id
	dev := seedMember(t, s, "work-dev", "developer", "console")
	cookie, session := s.issue(dev)
	h := nativeHeaders(cookie, session.CSRFToken)
	for _, path := range []string{item, work + "/stats", work + "/%73tats"} {
		expectManagement(t, s, "GET", path, "", h, 200)
	}
	expectManagement(t, s, "POST", item, `{"metadata":{"from":"developer"}}`, h, 200)
	res, body, _ := s.managedWorkReq(t, "GET", "/v1/environments/"+env+"/work/"+id, nil)
	if res.StatusCode != 200 || body["metadata"].(map[string]any)["from"] != "developer" || body["secret"] != nil {
		t.Fatalf("management read after console update: %d", res.StatusCode)
	}
	expectManagement(t, s, "GET", work+"/%70oll", "", h, 404)
	expectManagement(t, s, "PUT", work+"/poll", "", h, 404)
	expectManagement(t, s, "POST", work+"/poll", `{}`, h, 400)
	expectManagement(t, s, "POST", work+"/poll", `{"metadata":{"probe":"rec91"}}`, h, 400)
	expectManagement(t, s, "POST", item+"/ack", "", h, 404)
	expectManagement(t, s, "GET", item+"/stop-status?session_id="+sid, "", h, 404)
}

// Limited developers have public resource access. The Console does not
// let them view session work, even for a workspace they belong to.
func TestWorkLimitedDeveloper(t *testing.T) {
	s := newPrivateServer(t)
	env, sid, worker := selfHostedWorker(t, s.tserver, "work-limited")
	id := s.enqueueAndPoll(t, env, sid, worker)
	limited := seedOrganizationMember(t, s, "limited", "developer", "console")
	grantFixture(t, s.pool, limited, "limited_developer")
	cookie, session := s.issue(limited)
	headers := nativeHeaders(cookie, session.CSRFToken)
	key, _ := issueOwnedHTTP(t, s, headers, "work limited fixture", nil)
	work := "/environments/" + env + "/work/"
	for _, tc := range []struct{ method, suffix, body string }{
		{"GET", id, ""},
		{"GET", "stats", ""},
		{"POST", id, `{"metadata":{"from":"public"}}`},
	} {
		expectManagement(t, s, tc.method, privateProxy+work+tc.suffix, tc.body, headers, 403)
		expectManagement(t, s, tc.method, "/v1"+work+tc.suffix, tc.body, http.Header{"X-Api-Key": {key}}, 200)
	}
}

func TestWorkMetadataRechecksAuthority(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	s, h := newCredentialHandler(t)
	env, sid, key := selfHostedWorker(t, s.tserver, "work-recheck")
	id := s.enqueueAndPoll(t, env, sid, key)
	path := "/v1/environments/" + env + "/work/" + id
	body := newCredentialBody(ctx, `{"metadata":{"unexpected":"yes"}}`)
	defer body.unblock()
	call := startCredentialRequest(t, ctx, h, "POST", path, body, http.Header{"X-Api-Key": []string{s.managementKey()}})
	call.await(t, body.entered, "work update reached body")
	if tag, err := s.pool.Exec(ctx, `UPDATE api_keys SET status='archived' WHERE name='test'`); err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("revoke management key: %v %v", tag, err)
	}
	body.unblock()
	if res := call.result(t); res.Code != http.StatusForbidden {
		t.Fatalf("update after withdrawal: %d %s", res.Code, res.Body)
	}
	var unchanged bool
	if err := s.pool.QueryRow(ctx, `SELECT metadata='{}'::jsonb FROM work_items WHERE id=$1`, id).Scan(&unchanged); err != nil || !unchanged {
		t.Fatalf("metadata unchanged: %v, %v", unchanged, err)
	}
}
