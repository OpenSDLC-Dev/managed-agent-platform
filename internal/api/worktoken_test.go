package api_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/provider"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/queue"
)

// The sessions token (plan 36 decision 15): a per-item bearer minted when a
// polled item's session attaches a memory store, carried as the work item's
// `secret`, and accepted on the routes the reference worker calls with it.
// storeWorker plants the attachment through a test seam — the stored element,
// written into the session's resources directly, the way plan 35's slice 3
// landed its substrate — a shortcut from before slice 6 lifted the
// self_hosted refusal; waitingStoreSession attaches through the API.

// storeWorker provisions a self_hosted environment with its worker key, an
// agent, a session with a store attached through the seam, and one queued
// tool_exec item for the session.
func storeWorker(t *testing.T, s *tserver, name string) (agentID, envID, sessionID, storeID, key string) {
	t.Helper()
	agent := createAgent(t, s, map[string]any{"name": "w-" + name, "model": "claude-opus-4-8"})
	agentID = agent["id"].(string)
	env := createEnvironment(t, s, map[string]any{"name": "wh-" + name, "config": map[string]any{"type": "self_hosted"}})
	envID = env["id"].(string)
	sess := createSession(t, s, map[string]any{"agent": agentID, "environment_id": envID})
	sessionID = sess["id"].(string)
	storeID = attachStoreBySeam(t, s, sessionID, "Notes "+name)
	enqueueOn(t, s, envID, sessionID)
	return agentID, envID, sessionID, storeID, issueKey(t, s.pool, envID, name)
}

// attachStoreBySeam creates a store and appends its stored resource element
// (memoryResourceJSON's shape) to the session's resources.
func attachStoreBySeam(t *testing.T, s *tserver, sessionID, name string) string {
	t.Helper()
	storeID := createMemoryStore(t, s, name)
	elem, _ := json.Marshal([]map[string]any{{
		"type": "memory_store", "memory_store_id": storeID, "access": "read_write",
		"description": "", "instructions": nil, "mount_path": "/mnt/memory/notes", "name": name,
	}})
	if _, err := s.pool.Exec(context.Background(),
		`UPDATE sessions SET resources = resources || $2::jsonb WHERE id = $1`, sessionID, elem); err != nil {
		t.Fatalf("attach store by seam: %v", err)
	}
	return storeID
}

func enqueueOn(t *testing.T, s *tserver, envID, sessionID string) {
	t.Helper()
	if _, err := queue.New(s.pool).Enqueue(context.Background(), s.pool, domain.ID(envID), domain.ID(sessionID), queue.ToolExec); err != nil {
		t.Fatalf("enqueue tool_exec: %v", err)
	}
}

func asBearer(token string) map[string]string {
	return map[string]string{"Authorization": "Bearer " + token}
}

// pollItem polls with the environment key and returns the item handed out —
// its id, its raw secret (nil when null) and the sessions token decoded from
// it ("" when there is none).
func pollItem(t *testing.T, s *tserver, envID, key string) (workID string, secret any, token string) {
	t.Helper()
	item, token := pollWorkItem(t, s, envID, key)
	workID, _ = item["id"].(string)
	return workID, item["secret"], token
}

func wantNoVaultValues(t *testing.T, raw []byte, values []string) {
	t.Helper()
	for _, value := range values {
		if bytes.Contains(raw, []byte(value)) {
			t.Fatal("work response exposed a vault credential")
		}
	}
}

func pollWorkItem(t *testing.T, s *tserver, envID, key string, vaultValues ...string) (map[string]any, string) {
	t.Helper()
	res, body := s.poll(t, envID, asBearer(key))
	if res.StatusCode != http.StatusOK {
		t.Fatalf("poll status = %d, want 200", res.StatusCode)
	}
	if cc := res.Header.Get("Cache-Control"); cc != "no-store" {
		t.Errorf("the poll's Cache-Control = %q, want no-store (its secret is a credential)", cc)
	}
	raw := []byte(body)
	wantNoVaultValues(t, raw, vaultValues)
	var item map[string]any
	if err := json.Unmarshal(raw, &item); err != nil || item == nil {
		t.Fatal("expected a work item in the poll response")
	}
	if item["secret"] == nil {
		return item, ""
	}
	secret, ok := item["secret"].(string)
	if !ok {
		t.Fatal("expected a string or null secret")
	}
	return item, sessionsTokenFromSecret(t, secret, vaultValues)
}

// The local poll envelope exposes only the sessions token (#78, #165).
func sessionsTokenFromSecret(t *testing.T, secret string, vaultValues []string) string {
	t.Helper()
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(secret, "="))
	if err != nil {
		t.Fatalf("secret is not URL-safe base64: %v", err)
	}
	wantNoVaultValues(t, raw, vaultValues)
	var env map[string]any
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatalf("secret is not a JSON object: %v", err)
	}
	wantExactFields(t, env, "sessions_token")
	token, ok := env["sessions_token"].(string)
	if !ok || token == "" {
		t.Fatal("missing or invalid sessions token")
	}
	return token
}

func status(t *testing.T, s *tserver, method, path string, body any, headers map[string]string) int {
	t.Helper()
	res := s.doRaw(method, path, body, headers)
	io.Copy(io.Discard, res.Body)
	res.Body.Close()
	return res.StatusCode
}

// Only a poll for a session with a store carries a token here.
// The worker receives the token and the database stores its hash.
func TestPollMintsASessionsTokenForAStoreSession(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()

	envID, sessionID, key := selfHostedWorker(t, s, "storeless")
	enqueueOn(t, s, envID, sessionID)
	if _, secret, _ := pollItem(t, s, envID, key); secret != nil {
		t.Error("expected a null secret for a session without stores")
	}
	var rows int
	if err := s.pool.QueryRow(ctx, `SELECT count(*) FROM work_session_tokens`).Scan(&rows); err != nil || rows != 0 {
		t.Errorf("%d token rows after a storeless poll (%v); want none", rows, err)
	}

	_, envID, sessionID, _, key = storeWorker(t, s, "stored")
	item, token := pollWorkItem(t, s, envID, key)
	wantWorkSession(t, item["data"], sessionID)
	workID, _ := item["id"].(string)
	if !domain.ID(workID).HasPrefix("work") {
		t.Errorf("work id = %q, want a work_ id", workID)
	}
	if !strings.HasPrefix(token, "wtk_") || len(token) < 40 {
		t.Fatal("expected a wtk_ token")
	}
	var hash, rowWork, rowSession string
	if err := s.pool.QueryRow(ctx, `SELECT token_hash, work_id, session_id FROM work_session_tokens`).Scan(&hash, &rowWork, &rowSession); err != nil {
		t.Fatalf("token row: %v", err)
	}
	sum := sha256.Sum256([]byte(token))
	if hash != hex.EncodeToString(sum[:]) {
		t.Errorf("token_hash = %s; want the token's sha256", hash)
	}
	if rowWork != workID || rowSession != sessionID {
		t.Errorf("token row names (%s, %s); want (%s, %s)", rowWork, rowSession, workID, sessionID)
	}
	wantWorkReadsWithoutSecret(t, s, envID, key, workID, sessionID)
}

func wantWorkReadsWithoutSecret(t *testing.T, s *tserver, envID, key, workID, sessionID string, vaultValues ...string) {
	t.Helper()
	work := "/v1/environments/" + envID + "/work"
	read := func(path string, headers map[string]string) map[string]any {
		t.Helper()
		res := s.doRaw(http.MethodGet, path, nil, headers)
		defer res.Body.Close()
		raw, err := io.ReadAll(res.Body)
		if err != nil || res.StatusCode != http.StatusOK {
			t.Fatalf("work read returned %d, read error %v", res.StatusCode, err)
		}
		// Inspect the whole response, including the page and fields outside secret.
		wantNoVaultValues(t, raw, vaultValues)
		if bytes.Contains(raw, []byte("sessions_token")) || bytes.Contains(raw, []byte("wtk_")) {
			t.Fatal("work read exposed a sessions token")
		}
		var obj map[string]any
		if json.Unmarshal(raw, &obj) != nil || obj == nil {
			t.Fatal("expected a work response object")
		}
		return obj
	}
	single := read(work+"/"+workID, map[string]string{"x-api-key": s.managementKey()})
	list := read(work, asBearer(key))
	wantExactFields(t, list, "data", "next_page")
	items, ok := list["data"].([]any)
	if !ok || len(items) != 1 || list["next_page"] != nil {
		t.Fatal("expected one work item on a final page")
	}
	listed, _ := items[0].(map[string]any)
	for _, item := range []map[string]any{single, listed} {
		wantWorkerPayload(t, item, sessionID)
		if item["id"] != workID || item["secret"] != nil {
			t.Error("expected the polled item with a null secret")
		}
	}
}

func wantWorkerPayload(t *testing.T, item map[string]any, sessionID string) {
	t.Helper()
	wantExactFields(t, item, workKeys...)
	wantWorkSession(t, item["data"], sessionID)
	if m, ok := item["metadata"].(map[string]any); !ok || len(m) != 0 || item["actor"] != nil {
		t.Error("expected empty metadata and a null actor")
	}
}

// A vault attachment grants no delivery rights to a self-hosted worker.
// The only supported poll secret is the token for a memory attachment.
func TestPollKeepsVaultCredentialsOutOfWork(t *testing.T) {
	s := newTestServer(t)
	agentID := createAgent(t, s, map[string]any{"name": "vault-worker", "model": "claude-opus-4-8"})["id"]
	vault := createVault(t, s, "attached")
	env := envVarAuth("EXAMPLE_TOKEN")
	const bearerValue, accessValue = "example-bearer", "example-access"
	vaultValues := []string{env["secret_value"].(string), bearerValue, accessValue}
	createCredential(t, s, vault, env)
	createCredential(t, s, vault, map[string]any{
		"type": "static_bearer", "mcp_server_url": "https://tools.example.com/sse", "token": bearerValue,
	})
	createCredential(t, s, vault, map[string]any{
		"type": "mcp_oauth", "mcp_server_url": "https://other.example.com/sse", "access_token": accessValue,
	})

	for _, tc := range []struct {
		name  string
		store bool
	}{{"vault-only", false}, {"vault-and-store", true}} {
		t.Run(tc.name, func(t *testing.T) {
			envID := createEnvironment(t, s, map[string]any{"name": tc.name, "config": map[string]any{"type": "self_hosted"}})["id"].(string)
			params := map[string]any{"agent": agentID, "environment_id": envID, "vault_ids": []any{vault}}
			if tc.store {
				params["resources"] = []any{memoryElement(createMemoryStore(t, s, "Notes"), nil)}
			}
			session := createSession(t, s, params)
			if ids, ok := session["vault_ids"].([]any); !ok || len(ids) != 1 || ids[0] != vault {
				t.Fatal("expected the vault to be attached")
			}
			id := session["id"].(string)
			enqueueOn(t, s, envID, id)
			key := issueKey(t, s.pool, envID, tc.name)
			item, token := pollWorkItem(t, s, envID, key, vaultValues...)
			wantWorkerPayload(t, item, id)
			wantWorkReadsWithoutSecret(t, s, envID, key, item["id"].(string), id, vaultValues...)
			// pollWorkItem checks the exact keys of every non-null envelope.
			if (token != "") != tc.store {
				t.Fatal("expected a sessions token only with a memory store")
			}
			for _, bearer := range []string{key, token} {
				if bearer == "" {
					continue
				}
				if st := status(t, s, http.MethodGet, "/v1/vaults/"+vault+"/credentials", nil, asBearer(bearer)); st != http.StatusUnauthorized {
					t.Errorf("credential list with a worker credential returned %d, want 401", st)
				}
			}
		})
	}
}

// TestSessionsTokenAdmissionMatrix pins where the token is a credential — the
// reference worker's calls, scoped to its own item, session and stores — and
// where it is not.
func TestSessionsTokenAdmissionMatrix(t *testing.T) {
	s := newTestServer(t)
	agentID, envID, sessionID, storeID, key := storeWorker(t, s, "matrix")
	workID, _, token := pollItem(t, s, envID, key)
	tok := asBearer(token)
	work := "/v1/environments/" + envID + "/work/" + workID
	// The reference poller acks with the environment key before the per-item
	// flow runs; a heartbeat before ack is the lifecycle's 412, not the lane's.
	if st := status(t, s, http.MethodPost, work+"/ack", nil, asBearer(key)); st != http.StatusOK {
		t.Fatalf("ack = %d", st)
	}

	// Its own item's heartbeat; its own session's read, events list, and
	// user.tool_result send. Management-only event types (such as user.message)
	// are refused 403 permission_error under the sessions token.
	if st := status(t, s, http.MethodPost, work+"/heartbeat?expected_last_heartbeat=NO_HEARTBEAT", nil, tok); st != http.StatusOK {
		t.Errorf("heartbeat with the token = %d, want 200", st)
	}
	useID := appendToolUse(t, s, sessionID, domain.EventAgentToolUse)
	for _, probe := range []struct {
		method, path string
		body         any
	}{
		{http.MethodGet, "/v1/sessions/" + sessionID, nil},
		{http.MethodGet, "/v1/sessions/" + sessionID + "/events", nil},
		{http.MethodPost, "/v1/sessions/" + sessionID + "/events", map[string]any{"events": []any{map[string]any{
			"type": "user.tool_result", "tool_use_id": useID,
			"content": []any{map[string]any{"type": "text", "text": "from the worker"}},
		}}}},
	} {
		if st := status(t, s, probe.method, probe.path, probe.body, tok); st != http.StatusOK {
			t.Errorf("%s %s with the token = %d, want 200", probe.method, probe.path, st)
		}
	}
	st, body := readJSON(t, s.doRaw(http.MethodPost, "/v1/sessions/"+sessionID+"/events",
		map[string]any{"events": []any{userMessage("from the worker")}}, tok))
	wantErrMsg(t, st, body, http.StatusForbidden, "permission_error", managementOnlyRefusal(0, "user.message"))
	// The skill reads, workspace-global as they are for the environment key.
	skill := s.createSkill(t)
	if st := status(t, s, http.MethodGet, "/v1/skills/"+skill["id"].(string), nil, tok); st != http.StatusOK {
		t.Errorf("skill read with the token = %d, want 200", st)
	}
	// The memories of a store its session attaches — the five calls the
	// worker's sync makes; the store's own read is not among them.
	store := "/v1/memory_stores/" + storeID
	if st := status(t, s, http.MethodGet, store, nil, tok); st != http.StatusUnauthorized {
		t.Errorf("store read with the token = %d, want 401", st)
	}
	res := s.doRaw(http.MethodPost, store+"/memories", map[string]any{"path": "/a.md", "content": "one"}, tok)
	_, created := readJSON(t, res)
	mid, _ := created["id"].(string)
	if mid == "" {
		t.Fatalf("memory create with the token: %v", created)
	}
	vid := created["memory_version_id"].(string)
	// The worker's write is the session's version, as the executor's sync
	// pushes are — never an api_actor.
	if _, version := s.do(http.MethodGet, store+"/memory_versions/"+vid, nil); version["created_by"] == nil {
		t.Errorf("the worker's version has no actor: %v", version)
	} else if by := version["created_by"].(map[string]any); by["type"] != "session_actor" || by["session_id"] != sessionID {
		t.Errorf("the worker's version is by %v; want session_actor %s", by, sessionID)
	}
	for _, probe := range []struct {
		method, path string
		body         any
	}{
		{http.MethodGet, store + "/memories", nil},
		{http.MethodGet, store + "/memories/" + mid, nil},
		{http.MethodPost, store + "/memories/" + mid, map[string]any{"content": "two"}},
		{http.MethodDelete, store + "/memories/" + mid, nil},
	} {
		if st := status(t, s, probe.method, probe.path, probe.body, tok); st/100 != 2 {
			t.Errorf("%s %s with the token = %d, want 2xx", probe.method, probe.path, st)
		}
	}

	// Not-found, never a leak: a store the session does not attach, and a
	// sibling session in the same environment.
	other := createMemoryStore(t, s, "unattached")
	if st := status(t, s, http.MethodGet, "/v1/memory_stores/"+other+"/memories", nil, tok); st != http.StatusNotFound {
		t.Errorf("an unattached store with the token = %d, want 404", st)
	}
	sibling := createSession(t, s, map[string]any{"agent": agentID, "environment_id": envID})["id"].(string)
	if st := status(t, s, http.MethodGet, "/v1/sessions/"+sibling, nil, tok); st != http.StatusNotFound {
		t.Errorf("a sibling session with the token = %d, want 404", st)
	}

	// Refused: the rest of the work API, the store's own read, versions and
	// lifecycle, every management route, another environment's item, and an
	// escaped path that only decodes to an admitted one.
	otherEnv, _, _ := selfHostedWorker(t, s, "elsewhere")
	for _, probe := range []struct {
		method, path string
	}{
		{http.MethodPost, work + "/ack"},
		{http.MethodGet, work},
		{http.MethodPost, work},
		{http.MethodGet, "/v1/environments/" + envID + "/work"},
		{http.MethodGet, "/v1/environments/" + envID + "/work/poll"},
		{http.MethodPost, "/v1/environments/" + otherEnv + "/work/" + workID + "/heartbeat?expected_last_heartbeat=NO_HEARTBEAT"},
		{http.MethodGet, store + "/memory_versions"},
		{http.MethodGet, store + "/memory_versions/" + vid},
		{http.MethodPost, store + "/memory_versions/" + vid + "/redact"},
		{http.MethodPatch, store + "/memories/" + mid},
		{http.MethodGet, store + "/memories/"},
		{http.MethodGet, store + "%2Fmemories"},
		{http.MethodGet, "/v1/sessions/" + sessionID + "/%65vents"},
		{http.MethodPost, store + "/archive"},
		{http.MethodPost, store},
		{http.MethodDelete, store},
		{http.MethodGet, "/v1/memory_stores"},
		{http.MethodPost, "/v1/memory_stores"},
		{http.MethodPost, "/v1/sessions"},
		{http.MethodGet, "/v1/sessions"},
		{http.MethodPost, "/v1/sessions/" + sessionID + "/archive"},
	} {
		if st := status(t, s, probe.method, probe.path, map[string]any{}, tok); st != http.StatusUnauthorized {
			t.Errorf("%s %s with the token = %d, want 401", probe.method, probe.path, st)
		}
	}

	// On the memory routes the environment key is refused and a management
	// key admitted.
	if st := status(t, s, http.MethodGet, store+"/memories", nil, asBearer(key)); st != http.StatusUnauthorized {
		t.Errorf("the environment key on a memory route = %d, want 401", st)
	}
	if st, _ := s.do(http.MethodGet, store+"/memories", nil); st != http.StatusOK {
		t.Errorf("the management key on a memory route = %d, want 200", st)
	}

	// Its own item's stop. A graceful stop parks the active item in stopping
	// with a lease the heartbeat no longer extends; the token keeps its reach
	// for a minute from the request, the lease aside — the wind-down and the
	// post-stop memory flush — after which a stopping item's token reaches
	// only its heartbeat and stop and a stopped item's is dead.
	if st := status(t, s, http.MethodPost, work+"/stop", map[string]any{}, tok); st != http.StatusOK {
		t.Errorf("graceful stop with the token = %d, want 200", st)
	}
	var state string
	if err := s.pool.QueryRow(context.Background(), `SELECT state FROM work_items WHERE id = $1`, workID).Scan(&state); err != nil || state != "stopping" {
		t.Fatalf("after the graceful stop: state=%q, %v; want stopping", state, err)
	}
	if st := status(t, s, http.MethodPost, store+"/memories", map[string]any{"path": "/b.md", "content": "while stopping"}, tok); st/100 != 2 {
		t.Errorf("a memory write while stopping = %d, want 2xx", st)
	}
	if _, err := s.pool.Exec(context.Background(), `UPDATE work_items SET lease_expires_at = now() - interval '1 second' WHERE id = $1`, workID); err != nil {
		t.Fatal(err)
	}
	if st := status(t, s, http.MethodPost, store+"/memories", map[string]any{"path": "/b2.md", "content": "the frozen lease lapsed"}, tok); st/100 != 2 {
		t.Errorf("a memory write while stopping, the frozen lease lapsed = %d, want 2xx", st)
	}
	if st := status(t, s, http.MethodPost, work+"/stop", map[string]any{"force": true}, tok); st != http.StatusOK {
		t.Errorf("force-stop with the token = %d, want 200", st)
	}
	if st := status(t, s, http.MethodPost, store+"/memories", map[string]any{"path": "/c.md", "content": "the flush"}, tok); st/100 != 2 {
		t.Errorf("a memory write in the post-stop grace = %d, want 2xx", st)
	}
	if _, err := s.pool.Exec(context.Background(), `UPDATE work_items SET stop_requested_at = now() - interval '61 seconds' WHERE id = $1`, workID); err != nil {
		t.Fatal(err)
	}
	if st := status(t, s, http.MethodGet, "/v1/sessions/"+sessionID, nil, tok); st != http.StatusUnauthorized {
		t.Errorf("the token a minute after its item's stop was requested = %d, want 401", st)
	}
}

// One token can pull from both stores, but only the matching attachment
// can grant permission to write.
func TestSessionsTokenMemoryAccess(t *testing.T) {
	s := newTestServer(t)
	agentID, envID := selfHostedFixture(t, s)
	readOnly := createMemoryStore(t, s, "Reference")
	readWrite := createMemoryStore(t, s, "Notes")
	session := createSession(t, s, map[string]any{
		"agent": agentID, "environment_id": envID,
		"resources": []any{
			memoryElement(readOnly, map[string]any{"access": "read_only"}),
			memoryElement(readWrite, map[string]any{"access": "read_write"}),
		},
	})
	enqueueOn(t, s, envID, session["id"].(string))
	_, _, token := pollItem(t, s, envID, issueKey(t, s.pool, envID, "access"))
	tok := asBearer(token)

	for _, tc := range []struct {
		access, store string
		wantWrite     int
	}{
		{"read_only", readOnly, http.StatusForbidden},
		{"read_write", readWrite, http.StatusOK},
	} {
		t.Run(tc.access, func(t *testing.T) {
			seed := createMemory(t, s, tc.store, "/existing.md", "original")
			list := "/v1/memory_stores/" + tc.store + "/memories"
			item := list + "/" + seed["id"].(string)
			for _, op := range []struct {
				method, path string
				body         any
			}{
				{http.MethodPost, list, map[string]any{"path": "/new.md", "content": "new"}},
				{http.MethodPost, item, map[string]any{"content": "changed"}},
				{http.MethodDelete, item, nil},
			} {
				if st := status(t, s, op.method, op.path, op.body, tok); st != tc.wantWrite {
					t.Errorf("%s %s = %d, want %d", op.method, op.path, st, tc.wantWrite)
				}
			}
			if tc.store == readOnly {
				if st, body := readJSON(t, s.doRaw(http.MethodGet, list, nil, tok)); st != http.StatusOK || len(memoryRows(t, body)) != 1 {
					t.Errorf("list after refused writes = %d %v, want only the original memory", st, body)
				}
				if st, body := readJSON(t, s.doRaw(http.MethodGet, item+"?view=full", nil, tok)); st != http.StatusOK || body["content"] != "original" {
					t.Errorf("get after refused writes = %d %v, want original content", st, body)
				}
			}
		})
	}
}

// Session creation stores an explicit default. An incomplete or unknown
// stored value must never grant write access.
func TestSessionsTokenRequiresStoredReadWrite(t *testing.T) {
	s := newTestServer(t)
	_, envID, sessionID, storeID, key := storeWorker(t, s, "access")
	_, _, token := pollItem(t, s, envID, key)
	for _, resource := range []map[string]any{
		memoryElement(storeID, nil),
		memoryElement(storeID, map[string]any{"access": "unknown"}),
	} {
		if _, err := s.pool.Exec(t.Context(), `UPDATE sessions SET resources = $2 WHERE id = $1`, sessionID, []map[string]any{resource}); err != nil {
			t.Fatal(err)
		}
		st, body := readJSON(t, s.doRaw(http.MethodPost, "/v1/memory_stores/"+storeID+"/memories",
			map[string]any{"path": "/new.md", "content": "new"}, asBearer(token)))
		wantErr(t, st, body, http.StatusForbidden, "permission_error")
	}
}

// TestSessionsTokenJoinConditions: the token authenticates only while the row
// it names is a live item — ack keeps it, a lapsed lease ends it, a re-hand-out
// supersedes it, an archived session ends it.
func TestSessionsTokenJoinConditions(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	_, envID, sessionID, _, key := storeWorker(t, s, "joins")
	workID, _, token := pollItem(t, s, envID, key)
	session := "/v1/sessions/" + sessionID
	work := "/v1/environments/" + envID + "/work/" + workID

	if st := status(t, s, http.MethodPost, work+"/ack", nil, asBearer(key)); st != http.StatusOK {
		t.Fatalf("ack = %d", st)
	}
	if st := status(t, s, http.MethodGet, session, nil, asBearer(token)); st != http.StatusOK {
		t.Errorf("the token after ack = %d, want 200 (ack is the entry transition)", st)
	}
	// A heartbeat's renewal is what carries the token through a long run.
	if _, err := s.pool.Exec(ctx, `UPDATE work_items SET lease_expires_at = now() + interval '2 seconds' WHERE id = $1`, workID); err != nil {
		t.Fatal(err)
	}
	if st := status(t, s, http.MethodPost, work+"/heartbeat?expected_last_heartbeat=NO_HEARTBEAT", nil, asBearer(token)); st != http.StatusOK {
		t.Fatalf("heartbeat with the token = %d, want 200", st)
	}
	var renewed bool
	if err := s.pool.QueryRow(ctx, `SELECT lease_expires_at > now() + interval '10 seconds' FROM work_items WHERE id = $1`, workID).Scan(&renewed); err != nil || !renewed {
		t.Errorf("the heartbeat did not renew the lease (renewed=%v, %v)", renewed, err)
	}
	if st := status(t, s, http.MethodGet, session, nil, asBearer(token)); st != http.StatusOK {
		t.Errorf("the token after the renewal = %d, want 200", st)
	}
	if _, err := s.pool.Exec(ctx, `UPDATE work_items SET lease_expires_at = now() - interval '1 second' WHERE id = $1`, workID); err != nil {
		t.Fatal(err)
	}
	if st := status(t, s, http.MethodGet, session, nil, asBearer(token)); st != http.StatusUnauthorized {
		t.Errorf("the token after its lease lapsed = %d, want 401", st)
	}
	// The re-hand-out mints a fresh item id and a fresh token; the old token's
	// work id names nothing live.
	workID2, _, token2 := pollItem(t, s, envID, key)
	if workID2 == workID || token2 == token || token2 == "" {
		t.Fatalf("re-hand-out: item %s → %s, token reissued = %v", workID, workID2, token2 != token)
	}
	if st := status(t, s, http.MethodGet, session, nil, asBearer(token)); st != http.StatusUnauthorized {
		t.Errorf("the superseded token = %d, want 401", st)
	}
	if st := status(t, s, http.MethodGet, session, nil, asBearer(token2)); st != http.StatusOK {
		t.Errorf("the re-hand-out's token = %d, want 200", st)
	}
	// An abandoned wind-down: a graceful stop parks the item in stopping and
	// its lease lapses with its worker. Inside WindDown no poll settles it —
	// a live worker stops heartbeating once it learns of the stop and may
	// still be flushing — and the token works; past it the poll settles the
	// item stopped, and the token is dead by the same window.
	work2 := "/v1/environments/" + envID + "/work/" + workID2
	if st := status(t, s, http.MethodPost, work2+"/ack", nil, asBearer(key)); st != http.StatusOK {
		t.Fatalf("ack of the re-hand-out = %d", st)
	}
	if st := status(t, s, http.MethodPost, work2+"/heartbeat?expected_last_heartbeat=NO_HEARTBEAT", nil, asBearer(token2)); st != http.StatusOK {
		t.Fatalf("heartbeat of the re-hand-out = %d", st)
	}
	if st := status(t, s, http.MethodPost, work2+"/stop", map[string]any{}, asBearer(token2)); st != http.StatusOK {
		t.Fatalf("graceful stop of the re-hand-out = %d", st)
	}
	if _, err := s.pool.Exec(ctx, `UPDATE work_items SET lease_expires_at = now() - interval '1 second' WHERE id = $1`, workID2); err != nil {
		t.Fatal(err)
	}
	if st := status(t, s, http.MethodGet, session, nil, asBearer(token2)); st != http.StatusOK {
		t.Errorf("the token of a wind-down whose lease lapsed = %d, want 200 (the minute runs from the request)", st)
	}
	s.pollQuery(t, envID, "?block_ms=1", asBearer(key)) // inside the window: nothing to settle
	var state string
	if err := s.pool.QueryRow(ctx, `SELECT state FROM work_items WHERE id = $1`, workID2).Scan(&state); err != nil || state != "stopping" {
		t.Errorf("a wind-down inside its window after a poll: state=%q, %v; want still stopping", state, err)
	}
	if _, err := s.pool.Exec(ctx, `UPDATE work_items SET stop_requested_at = now() - interval '61 seconds' WHERE id = $1`, workID2); err != nil {
		t.Fatal(err)
	}
	s.pollQuery(t, envID, "?block_ms=1", asBearer(key)) // past it: settled
	if err := s.pool.QueryRow(ctx, `SELECT state FROM work_items WHERE id = $1`, workID2).Scan(&state); err != nil || state != "stopped" {
		t.Errorf("a wind-down past its window after a poll: state=%q, %v; want stopped", state, err)
	}
	if st := status(t, s, http.MethodGet, session, nil, asBearer(token2)); st != http.StatusUnauthorized {
		t.Errorf("the token past its item's window = %d, want 401", st)
	}
	// A fresh item for the archived-session condition.
	enqueueOn(t, s, envID, sessionID)
	_, _, token3 := pollItem(t, s, envID, key)
	if st := status(t, s, http.MethodGet, session, nil, asBearer(token3)); st != http.StatusOK {
		t.Fatalf("the fresh item's token = %d, want 200", st)
	}
	if _, err := s.pool.Exec(ctx, `UPDATE sessions SET archived_at = now() WHERE id = $1`, sessionID); err != nil {
		t.Fatal(err)
	}
	if st := status(t, s, http.MethodGet, session, nil, asBearer(token3)); st != http.StatusUnauthorized {
		t.Errorf("the token after its session archived = %d, want 401", st)
	}
}

// TestSessionsTokenOutlivesWindDownWhileStopping: the reference worker beats
// and force-stops with its item's sessions token (checked against
// anthropic-sdk-go v1.70.1 — worker.go EnvironmentWorker.handleItem), and a
// claim can reach stopping work past WindDown: the recorded one was answered
// 60.06 s after its stop, and its force stop sent at 60.11 s (2026-09-19
// custom-mixed-tools #23, #44 and #47). So the token lives while the item is
// stopping. Force stop settles the item and re-arms a read once. Past WindDown the
// stop is all it has left to finish, so it reaches the item's heartbeat and
// stop alone: an item nothing polls must not keep a decommissioned worker in
// its session and memories. Once stopped, the token keeps only the minute from
// the request, whoever stopped the item.
func TestSessionsTokenOutlivesWindDownWhileStopping(t *testing.T) {
	t.Run("read", func(t *testing.T) { checkWindDownSessionToken(t, retryableReadCall) })
	t.Run("command", func(t *testing.T) { checkWindDownSessionToken(t, allowBashCall) })
}

func checkWindDownSessionToken(t *testing.T, call string) {
	s := newTestServer(t)
	ctx := context.Background()
	envID, sessionID, key := selfHostedWorker(t, s, "late-claim")
	memories := "/v1/memory_stores/" + attachStoreBySeam(t, s, sessionID, "Notes late-claim") + "/memories"
	skill := "/v1/skills/" + s.createSkill(t)["id"].(string)
	use := appendOn(t, s, sessionID, "", false, domain.EventAgentToolUse, call)
	enqueueOn(t, s, envID, sessionID)
	workID, _, token := pollItem(t, s, envID, key)
	if token == "" {
		t.Fatal("the store session's item carried no sessions token")
	}
	work := "/v1/environments/" + envID + "/work/" + workID
	session := "/v1/sessions/" + sessionID
	backdate := func(id, assign string) {
		t.Helper()
		if _, err := s.pool.Exec(ctx, `UPDATE work_items SET `+assign+` WHERE id = $1`, id); err != nil {
			t.Fatal(err)
		}
	}
	if st := status(t, s, http.MethodPost, work+"/ack", nil, asBearer(key)); st != http.StatusOK {
		t.Fatalf("ack = %d", st)
	}
	if st := status(t, s, http.MethodPost, work+"/stop", map[string]any{}, asBearer(key)); st != http.StatusOK {
		t.Fatalf("graceful stop = %d", st)
	}
	// Inside WindDown, the startup lease lapsed, the whole matrix still works.
	reads := []string{session, session + "/events", skill, memories}
	backdate(workID, `stop_requested_at = now() - interval '45 seconds', lease_expires_at = now() - interval '1 second'`)
	for _, path := range reads {
		if st := status(t, s, http.MethodGet, path, nil, asBearer(token)); st != http.StatusOK {
			t.Errorf("GET %s with the token inside WindDown = %d, want 200", path, st)
		}
	}
	// Past WindDown and the startup lease, and no poll has settled it: every
	// route but the item's heartbeat and stop refuses the token.
	backdate(workID, `stop_requested_at = now() - interval '61 seconds', lease_expires_at = now() - interval '1 second'`)
	for _, path := range reads {
		if st := status(t, s, http.MethodGet, path, nil, asBearer(token)); st != http.StatusUnauthorized {
			t.Errorf("GET %s with the token past WindDown = %d, want 401", path, st)
		}
	}
	for path, body := range map[string]any{
		session + "/events": map[string]any{"events": []any{map[string]any{"type": "user.tool_result", "tool_use_id": "sevt_late"}}},
		memories:            map[string]any{"path": "/late.md", "content": "late"},
	} {
		if st := status(t, s, http.MethodPost, path, body, asBearer(token)); st != http.StatusUnauthorized {
			t.Errorf("POST %s with the token past WindDown = %d, want 401", path, st)
		}
	}

	res, beat, raw := s.workReq(t, http.MethodPost, work+"/heartbeat?expected_last_heartbeat=NO_HEARTBEAT", token, nil)
	if res.StatusCode != http.StatusOK || beat["state"] != "stopping" {
		t.Fatalf("the token's claim past WindDown = %d %s, want 200 stopping", res.StatusCode, raw)
	}
	res, stopped, raw := s.workReq(t, http.MethodPost, work+"/stop", token, map[string]any{"force": true})
	if res.StatusCode != http.StatusOK || stopped["state"] != "stopped" {
		t.Fatalf("the token's force stop past WindDown = %d %s, want 200 stopped", res.StatusCode, raw)
	}
	var others int
	if err := s.pool.QueryRow(ctx,
		`SELECT count(*) FROM work_items WHERE session_id = $1 AND id <> $2 AND kind <> 'model_turn'`, sessionID, workID).Scan(&others); err != nil {
		t.Fatal(err)
	}
	want := 1
	if call == allowBashCall {
		want = 0
	}
	if live := s.liveWork(sessionID, queue.ToolExec); others != want || live != want {
		t.Errorf("after force stop got %d other exec items and %d live, want %d of each", others, live, want)
	}
	for _, probe := range []struct{ method, path string }{
		{http.MethodGet, session},
		{http.MethodPost, work + "/heartbeat?expected_last_heartbeat=NO_HEARTBEAT"},
		{http.MethodPost, work + "/stop"},
	} {
		if st := status(t, s, probe.method, probe.path, map[string]any{}, asBearer(token)); st != http.StatusUnauthorized {
			t.Errorf("%s %s with the token once its item stopped past WindDown = %d, want 401", probe.method, probe.path, st)
		}
	}

	if call == allowBashCall {
		lease := workerLease{s: s, env: envID, sid: sessionID, key: key, id: workID}
		lease.checkLost(t, use)
		lease.poll(t, "")
		if s.liveWork(sessionID, queue.ModelTurn) != 0 {
			t.Fatal("a late stop must leave the uncertain command paused")
		}
		return
	}

	// The re-armed item, stopped outright by the control plane, which re-arms
	// the session at once: its token keeps the minute from the request beside
	// the session's next item, and not a moment past it.
	workID2, _, token2 := pollItem(t, s, envID, key)
	work2 := "/v1/environments/" + envID + "/work/" + workID2
	if st := status(t, s, http.MethodPost, work2+"/stop", map[string]any{"force": true}, asBearer(key)); st != http.StatusOK {
		t.Fatalf("force stop of the re-armed item = %d", st)
	}
	if st, live := status(t, s, http.MethodGet, session, nil, asBearer(token2)), s.liveWork(sessionID, queue.ToolExec); st != http.StatusOK || live != 1 {
		t.Errorf("the token of a just-stopped item = %d beside %d live exec items, want 200 beside 1", st, live)
	}
	backdate(workID2, `stop_requested_at = now() - interval '61 seconds'`)
	if st := status(t, s, http.MethodGet, session, nil, asBearer(token2)); st != http.StatusUnauthorized {
		t.Errorf("the token of an item stopped past WindDown = %d, want 401", st)
	}
}

// TestSessionsTokenInsertFailureLeavesTheItemUnclaimed: the token row is
// inserted in the claim's own transaction, so an insert that fails rolls the
// claim back — the poll is a 500 and the item is still queued for the next.
func TestSessionsTokenInsertFailureLeavesTheItemUnclaimed(t *testing.T) {
	s := newTestServer(t)
	ctx := context.Background()
	_, envID, sessionID, _, key := storeWorker(t, s, "fault")
	if _, err := s.pool.Exec(ctx, `
		CREATE FUNCTION map_test_refuse_token() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN RAISE EXCEPTION 'token insert refused by the test'; END $$;
		CREATE TRIGGER map_test_refuse_token BEFORE INSERT ON work_session_tokens
		FOR EACH ROW EXECUTE FUNCTION map_test_refuse_token()`); err != nil {
		t.Fatal(err)
	}
	res, body := s.poll(t, envID, asBearer(key))
	if res.StatusCode != http.StatusInternalServerError {
		t.Fatalf("poll with the insert refused = %d %s; want 500", res.StatusCode, body)
	}
	var unclaimed bool
	if err := s.pool.QueryRow(ctx,
		`SELECT state = 'queued' AND lease_expires_at IS NULL FROM work_items WHERE session_id = $1`, sessionID).Scan(&unclaimed); err != nil || !unclaimed {
		t.Errorf("the item was claimed under a failed token insert (%v)", err)
	}
	if _, err := s.pool.Exec(ctx, `DROP TRIGGER map_test_refuse_token ON work_session_tokens; DROP FUNCTION map_test_refuse_token()`); err != nil {
		t.Fatal(err)
	}
	if _, _, token := pollItem(t, s, envID, key); token == "" {
		t.Error("the next poll did not hand the item out with a token")
	}
}

// TestPollDoesNotDeadlockAgainstTheSessionLock: a worker's poll meeting a
// delete, or an interrupt, of the session it would claim for (#643), in each
// order the two can take their locks: the delete (the interrupt) holds the
// session row and then needs the item, to cascade into it (to cancel it), and
// the claim holds the item while it mints the session's token. Each order is
// pinned by parking one side on an advisory lock, not raced for, and every
// side is the real code: the handlers, and a raw DELETE FROM sessions — what
// a replica still on the previous build, or any future path, does.
//
// Session first: the holder parks with the session row held — the delete at
// its tombstone, the interrupt at its event — and the poll must hand the item
// out, token and all, without waiting for that row. Item first: the claim
// parks at its token insert, the item already taken, while the holder goes
// for the item; released, the claim finishes and the holder after it. A
// delete leaves none of the session's tokens behind either way; item first is
// the order where that depends on the cleanup running only after the cascade
// into the item has waited the claim out.
func TestPollDoesNotDeadlockAgainstTheSessionLock(t *testing.T) {
	for _, h := range []struct {
		name string
		// parkAt is the table the holder inserts into while it holds the
		// session row; "" runs no session-first case.
		parkAt  string
		deletes bool
		start   func(s *tserver, sessionID string) <-chan reply
	}{
		{"delete", "deleted_sessions", true, func(s *tserver, sessionID string) <-chan reply {
			return s.sendAsync(http.MethodDelete, "/v1/sessions/"+sessionID, nil, map[string]string{"x-api-key": testKey})
		}},
		{"interrupt", "events", false, func(s *tserver, sessionID string) <-chan reply {
			return s.sendAsync(http.MethodPost, "/v1/sessions/"+sessionID+"/events",
				map[string]any{"events": []any{map[string]any{"type": "user.interrupt"}}}, map[string]string{"x-api-key": testKey})
		}},
		{"raw_delete", "", true, func(s *tserver, sessionID string) <-chan reply {
			done := make(chan reply, 1)
			go func() {
				_, err := s.pool.Exec(context.Background(), `DELETE FROM sessions WHERE id = $1`, sessionID)
				done <- reply{code: http.StatusOK, err: err}
			}()
			return done
		}},
	} {
		check := func(t *testing.T, s *tserver, logs func() string, sessionID string, held, polled reply) {
			t.Helper()
			if held.err != nil || held.code != http.StatusOK {
				t.Errorf("the %s = %d %s (%v)", h.name, held.code, held.body, held.err)
			}
			wantItemWithToken(t, polled)
			if h.deletes {
				var left int
				if err := s.pool.QueryRow(context.Background(),
					`SELECT count(*) FROM work_session_tokens WHERE session_id = $1`, sessionID).Scan(&left); err != nil || left != 0 {
					t.Errorf("%d sessions token(s) outlived their session's delete (%v)", left, err)
				}
			}
			if strings.Contains(logs(), "40P01") {
				t.Errorf("aborted as a deadlock:\n%s", logs())
			}
		}

		if h.parkAt != "" {
			t.Run(h.name+"/session_first", func(t *testing.T) {
				s := newTestServer(t)
				logs := captureWarnings(t)
				envID, key, sessionID := waitingStoreSession(t, s)
				gate, release := parkInsert(t, s, h.parkAt)
				held := h.start(s, sessionID)
				waitUntilBlockedOnALock(t, s.pool, gate, held)
				polled := s.sendAsync(http.MethodGet, "/v1/environments/"+envID+"/work/poll", nil, asBearer(key))
				var answer reply
				answered := false
				select {
				case answer = <-polled:
					answered = true
				case <-time.After(15 * time.Second):
					t.Errorf("the poll waited for the session row the %s holds", h.name)
				}
				release()
				heldReply := awaitReply(t, held)
				if !answered {
					answer = awaitReply(t, polled)
				}
				check(t, s, logs, sessionID, heldReply, answer)
			})
		}

		t.Run(h.name+"/item_first", func(t *testing.T) {
			s := newTestServer(t)
			logs := captureWarnings(t)
			envID, key, sessionID := waitingStoreSession(t, s)
			gate, release := parkInsert(t, s, "work_session_tokens")
			polled := s.sendAsync(http.MethodGet, "/v1/environments/"+envID+"/work/poll", nil, asBearer(key))
			claim := waitUntilBlockedOnALock(t, s.pool, gate, polled)
			held := h.start(s, sessionID)
			waitUntilBlockedOnALock(t, s.pool, claim, held)
			release()
			check(t, s, logs, sessionID, awaitReply(t, held), awaitReply(t, polled))
		})
	}
}

// wantItemWithToken asserts a poll's reply is an item carrying a secret — a
// sessions token minted for its store session.
func wantItemWithToken(t *testing.T, r reply) {
	t.Helper()
	var item struct {
		ID     string  `json:"id"`
		Secret *string `json:"secret"`
	}
	if r.err != nil || r.code != http.StatusOK || json.Unmarshal([]byte(r.body), &item) != nil || item.ID == "" || item.Secret == nil {
		t.Errorf("poll = %d %s (%v); want the item, with its sessions token", r.code, r.body, r.err)
	}
}

// waitingStoreSession reaches #643's state the way production does: a
// self_hosted session with a memory store, whose turn called a worker's tool —
// idle on requires_action, its tool_exec queued. It returns the environment,
// its worker key and the session.
func waitingStoreSession(t *testing.T, s *tserver) (envID, key, sessionID string) {
	t.Helper()
	agent := createAgent(t, s, map[string]any{"name": "wait", "model": "claude-opus-4-8",
		"tools": []any{map[string]any{"type": "agent_toolset_20260401"}}})
	envID = createEnvironment(t, s, map[string]any{"name": "wait", "config": map[string]any{"type": "self_hosted"}})["id"].(string)
	key = issueKey(t, s.pool, envID, "wait")
	storeID := createMemoryStore(t, s, "wait")
	sessionID = createSession(t, s, map[string]any{"agent": agent["id"], "environment_id": envID,
		"resources": []any{map[string]any{"type": "memory_store", "memory_store_id": storeID}}})["id"].(string)
	sendEvents(t, s, sessionID, userMessage("run bash"))
	turn := []provider.Chunk{
		{Kind: provider.KindToolUse, ToolUse: &provider.ToolUse{ID: "toolu_bash", Name: "bash", Input: json.RawMessage(`{"command":"true"}`)}},
		{Kind: provider.KindDone, StopReason: "tool_use", Usage: &domain.ModelUsage{InputTokens: 1, OutputTokens: 1}},
	}
	if found, err := newScriptedBrain(t, s.pool, turn).RunOnce(context.Background()); err != nil || !found {
		t.Fatalf("brain: %v %v", found, err)
	}
	if st, live := s.sessionStatus(sessionID), s.liveWork(sessionID, queue.ToolExec); st != "idle" || live != 1 {
		t.Fatalf("session %s with %d live tool_exec; want idle with 1", st, live)
	}
	return envID, key, sessionID
}

// parkInsert makes every insert into table wait until release is called — a
// trigger takes an advisory lock that gate, a backend of this test, holds — so
// whatever makes one stops there, holding what it has already locked.
func parkInsert(t *testing.T, s *tserver, table string) (gate int, release func()) {
	t.Helper()
	ctx := context.Background()
	if _, err := s.pool.Exec(ctx, `
		CREATE FUNCTION map_test_park() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN PERFORM pg_advisory_xact_lock(643); RETURN NEW; END $$;
		CREATE TRIGGER map_test_park BEFORE INSERT ON `+table+`
		FOR EACH ROW EXECUTE FUNCTION map_test_park()`); err != nil {
		t.Fatal(err)
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `SELECT pg_backend_pid() FROM pg_advisory_xact_lock(643)`).Scan(&gate); err != nil {
		t.Fatal(err)
	}
	release = func() { _ = tx.Rollback(ctx) }
	t.Cleanup(release)
	return gate, release
}
