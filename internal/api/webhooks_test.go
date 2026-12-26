package api_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/login"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/secrets"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/secrets/local"
)

const hooksPath = privateProxy + "/webhooks"
const createHook = `{"url":"https://hooks.example.org/path?source=eval","name":"Evaluation","description":"Notify the service","enabled_events":["session.outcome_evaluation_ended"]}`

func TestConsoleOutcomeWebhooks(t *testing.T) {
	s := newTestServer(t)
	n := &nativeServer{tserver: s}
	headers := nativeHeaders(s.cookie, s.csrf)
	res, raw := n.request("POST", hooksPath+"?beta=true", createHook, headers)
	if res.StatusCode != 200 || !strings.Contains(res.Header.Get("Cache-Control"), "no-store") {
		t.Fatalf("create HTTP %d cache %q", res.StatusCode, res.Header.Get("Cache-Control"))
	}
	var created map[string]any
	if err := json.Unmarshal(raw, &created); err != nil {
		t.Fatal(err)
	}
	secret, _ := created["signing_secret"].(string)
	id, _ := created["id"].(string)
	key, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(secret, "whsec_"))
	if err != nil || !strings.HasPrefix(secret, "whsec_") || len(key) != 32 || !strings.HasPrefix(id, "wep_") || created["state"] != "enabled" || created["disabled_reason"] != "" || len(created) != 10 {
		t.Fatal("unexpected endpoint or signing secret")
	}
	if created["created_at"] != created["updated_at"] {
		t.Fatal("initial timestamps differ")
	}
	if _, err = time.Parse("2006-01-02T15:04:05.000000Z", created["created_at"].(string)); err != nil {
		t.Fatal(err)
	}
	var ciphertext []byte
	if err = s.pool.QueryRow(t.Context(), `SELECT signing_secret FROM webhook_endpoints WHERE id=$1`, id).Scan(&ciphertext); err != nil || len(ciphertext) == 0 || bytes.Contains(ciphertext, []byte(secret)) || bytes.Contains(ciphertext, key) {
		t.Fatalf("signing secret was not sealed: %v", err)
	}
	path := hooksPath + "/" + id
	for _, tc := range []struct{ method, path, body, state string }{
		{"GET", hooksPath, "", "enabled"},
		{"GET", path, "", "enabled"},
		{"POST", path, `{"state":"disabled"}`, "disabled"},
		{"POST", path, `{"state":"enabled"}`, "enabled"},
	} {
		data := expectManagement(t, n, tc.method, tc.path, tc.body, headers, 200)
		if bytes.Contains(data, []byte("signing_secret")) || bytes.Contains(data, []byte(secret)) {
			t.Fatal("secret exposed again")
		}
		var row map[string]any
		if err = json.Unmarshal(data, &row); err != nil {
			t.Fatal(err)
		}
		if tc.path == hooksPath {
			row = listData(t, row)[0]
		}
		if row["id"] != id || row["name"] != "Evaluation" || row["description"] != "Notify the service" || row["state"] != tc.state || row["url"] != created["url"] || len(row) != 9 {
			t.Fatal("endpoint metadata did not round-trip")
		}
		events, ok := row["enabled_events"].([]any)
		if !ok || len(events) != 1 || events[0] != "session.outcome_evaluation_ended" {
			t.Fatal("wrong event subscription")
		}
	}
	expectManagement(t, n, "POST", path, `{"state":"enabled","url":"https://elsewhere.example"}`, headers, 400)
	secondWorkspace(t, s)
	expectManagement(t, n, "GET", hooksPath, "", headers, 400)
	other := headers.Clone()
	other.Set("X-Workspace-Id", "wrkspc_00000000000000000000000002")
	if list := expectManagement(t, n, "GET", hooksPath, "", other, 200); bytes.Contains(list, []byte(id)) {
		t.Fatal("other workspace saw endpoint")
	}
	expectManagement(t, n, "GET", path, "", other, 404)
	expectManagement(t, n, "POST", path, `{"state":"disabled"}`, other, 404)
	expectManagement(t, n, "DELETE", path, "", other, 404)
	headers.Set("X-Workspace-Id", "default")
	gone := expectManagement(t, n, "DELETE", path+"?beta=true", "", headers, 200)
	var result map[string]string
	if json.Unmarshal(gone, &result) != nil || len(result) != 2 || result["id"] != id || result["type"] != "webhook_endpoint_deleted" {
		t.Fatal("wrong delete response")
	}
	expectManagement(t, n, "GET", path, "", headers, 404)
}

func TestWebhookConsoleAuthority(t *testing.T) {
	s := newPrivateServer(t)
	dev, session := s.issue(seedMember(t, s, "developer", "developer", "console"))
	admin := nativeHeaders(s.cookie, s.csrf)
	for _, path := range []string{hooksPath, privateProxy + "/%77ebhooks", hooksPath + "/wep_any"} {
		for _, method := range []string{"GET", "POST", "DELETE"} {
			if method == "DELETE" && !strings.Contains(path, "wep_") {
				continue
			}
			t.Run(method+path, func(t *testing.T) {
				for _, h := range []http.Header{nil, {"X-Api-Key": {testKey}}, {"Authorization": {"Bearer " + testKey}}, {"Cookie": {s.cookie}, "X-Api-Key": {testKey}}} {
					expectManagement(t, s, method, path, createHook, h, 401)
				}
				expectManagement(t, s, method, path, createHook, nativeHeaders(dev, session.CSRFToken), 403)
				if method != "GET" {
					expectManagement(t, s, method, path, createHook, nativeHeaders(s.cookie, ""), 403)
				}
			})
		}
	}
	expectManagement(t, s, "POST", hooksPath, createHook, admin, 500)
	expectManagement(t, s, "POST", strings.Replace(hooksPath, "default", "elsewhere", 1), createHook, admin, 400)
	for _, method := range []string{"GET", "POST", "DELETE"} {
		if code, _ := s.do(method, "/v1/webhooks", createHook); code != 404 && code != 403 {
			t.Fatalf("public %s returned %d", method, code)
		}
	}
}

func TestWebhookRegistrationInput(t *testing.T) {
	s := newTestServer(t)
	for _, body := range []string{
		`{}`, strings.Replace(createHook, "Evaluation", "", 1),
		strings.Replace(createHook, "https:", "http:", 1),
		strings.Replace(createHook, "hooks.example.org", "hooks.example.org:8443", 1),
		strings.Replace(createHook, "hooks.example.org", "127.0.0.1", 1),
		strings.Replace(createHook, "hooks.example.org", "private", 1),
		strings.Replace(createHook, "session.outcome_evaluation_ended", "session.status_idled", 1),
		strings.Replace(createHook, "session.outcome_evaluation_ended", "", 1),
		strings.Replace(createHook, "name", "unknown", 1),
		strings.Replace(createHook, `"Notify the service"`, "1", 1),
	} {
		if code, _ := s.doCookie("POST", hooksPath, body); code != 400 {
			t.Errorf("bad registration HTTP %d", code)
		}
	}
}

func TestWebhookInterruptedOutcome(t *testing.T) {
	s := newTestServer(t)
	sid := eventsFixture(t, s)
	status, hook := s.doCookie("POST", hooksPath, createHook)
	if status != 200 {
		t.Fatal(status)
	}
	sendEvents(t, s, sid, defineOutcome("first", nil))
	sendEvents(t, s, sid, map[string]any{"type": "user.interrupt"}, defineOutcome("next", nil))
	var n int
	if err := s.pool.QueryRow(t.Context(), `SELECT count(*) FROM webhook_deliveries d
        JOIN events e ON e.session_id=d.session_id AND e.created_at=d.created_at
        WHERE d.endpoint_id=$1 AND d.session_id=$2 AND e.type='span.outcome_evaluation_end'`, hook["id"], sid).Scan(&n); err != nil || n != 1 {
		t.Fatalf("interrupt deliveries: %d %v", n, err)
	}
	if status, _ = s.doCookie("DELETE", hooksPath+"/"+hook["id"].(string), nil); status != 200 {
		t.Fatal(status)
	}
	if err := s.pool.QueryRow(t.Context(), `SELECT count(*) FROM webhook_deliveries`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("after delete: %d %v", n, err)
	}
}

func TestWorkspaceArchiveCancelsWebhooks(t *testing.T) {
	s := newTestServer(t)
	research := secondWorkspace(t, s)
	headers := s.cookieHeaders()
	const id = "wrkspc_00000000000000000000000002"
	headers["X-Workspace-Id"] = id
	if status, _ := s.decode(s.doRaw("POST", hooksPath, createHook, headers)); status != 200 {
		t.Fatalf("subscribe: %d", status)
	}
	sid := eventsFixture(t, research)
	key := map[string]string{"x-api-key": research.managementKey()}
	sendEventsAs(t, research, key, sid, defineOutcome("first", nil))
	sendEventsAs(t, research, key, sid, map[string]any{"type": "user.interrupt"}, defineOutcome("next", nil))
	check := func(ends, queued int, state string) {
		t.Helper()
		var n, q int
		var got string
		if err := s.pool.QueryRow(t.Context(), `SELECT
			(SELECT count(*) FROM events WHERE session_id=$1 AND type='span.outcome_evaluation_end'),
			(SELECT count(*) FROM webhook_deliveries WHERE session_id=$1),state
			FROM webhook_endpoints WHERE workspace_id='research'`, sid).Scan(&n, &q, &got); err != nil || n != ends || q != queued || got != state {
			t.Fatalf("evaluations=%d queued=%d state=%s: %v", n, q, got, err)
		}
	}
	check(1, 1, "enabled")
	if status, _ := s.doCookie("POST", "/api/console/organizations/default/workspaces/"+id+"/archive", nil); status != 200 {
		t.Fatalf("archive: %d", status)
	}
	// Workspace archive retires the pending notification and preserves the event.
	check(1, 0, "disabled")
}

func TestWebhookListCursorAndQuota(t *testing.T) {
	s := newTestServer(t)
	n := &nativeServer{tserver: s}
	h := nativeHeaders(s.cookie, s.csrf)
	ids := map[string]bool{}
	for range 2 {
		status, created := s.doCookie("POST", hooksPath, createHook)
		if status != 200 {
			t.Fatal(status)
		}
		ids[created["id"].(string)] = true
	}
	page := ""
	var cursor string
	for i := range 2 {
		status, list := s.doCookie("GET", hooksPath+"?limit=1&page="+page, nil)
		if status != 200 {
			t.Fatalf("page %d: %d", i, status)
		}
		data := listData(t, list)
		if len(data) != 1 || !ids[data[0]["id"].(string)] {
			t.Fatal("wrong page")
		}
		delete(ids, data[0]["id"].(string))
		page, _ = list["next_page"].(string)
		if (i == 0) != (page != "") {
			t.Fatal("wrong next page")
		}
		if i == 0 {
			cursor = page
		}
	}
	for _, query := range []string{"limit=1&limit=1", "page=bad", "limit=0"} {
		expectManagement(t, n, "GET", hooksPath+"?"+query, "", h, 400)
	}
	secondWorkspace(t, s)
	h.Set("X-Workspace-Id", "wrkspc_00000000000000000000000002")
	expectManagement(t, n, "GET", hooksPath+"?page="+cursor, "", h, 400)
	seedQuota(t, s, "create", 300)
	expectManagement(t, n, "POST", hooksPath, createHook, h, 429)
	seedQuota(t, s, "other", 1200)
	expectManagement(t, n, "GET", hooksPath, "", h, 429)
}

type webhookCipher struct {
	secrets.Cipher
	before func(context.Context) error
}

func (c *webhookCipher) Encrypt(ctx context.Context, b []byte) ([]byte, string, error) {
	if err := c.before(ctx); err != nil {
		return nil, "", err
	}
	return c.Cipher.Encrypt(ctx, b)
}

func TestWebhookRechecksAuthorityAfterEncryption(t *testing.T) {
	cipher, err := local.New(local.Config{KeyID: "test", Key: make([]byte, 32)})
	if err != nil {
		t.Fatal(err)
	}
	c := &webhookCipher{Cipher: cipher}
	s := newTestServerWithCipher(t, c)
	n := &nativeServer{tserver: s, manager: login.New(s.pool, login.Config{Mode: login.ModePassword, PublicOrigin: nativeOrigin, Development: true})}
	id := seedOrganizationMember(t, n, "team-owner", "user", "console")
	grantFixture(t, s.pool, id, "admin")
	cookie, session := n.issue(id)
	h := nativeHeaders(cookie, session.CSRFToken)
	expectManagement(t, n, "GET", hooksPath, "", h, 200)
	c.before = func(context.Context) error { return errors.New("private upstream diagnostic") }
	if raw := expectManagement(t, n, "POST", hooksPath, createHook, h, 500); bytes.Contains(raw, []byte("private upstream")) {
		t.Fatal("cipher failure leaked")
	}
	c.before = func(ctx context.Context) error {
		tag, err := s.pool.Exec(ctx, `UPDATE workspace_memberships SET role='developer'
            WHERE principal_id=$1 AND workspace_id='default'`, id)
		if err != nil || tag.RowsAffected() != 1 {
			return errors.New("fixture role change failed")
		}
		return nil
	}
	expectManagement(t, n, "POST", hooksPath, createHook, h, 403)
	expectManagement(t, n, "GET", hooksPath, "", h, 403)
	if status, list := s.doCookie("GET", hooksPath, nil); status != 200 || len(listData(t, list)) != 0 {
		t.Fatal("failed registration persisted")
	}
}
