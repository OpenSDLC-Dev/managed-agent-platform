package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/egress"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/gateconfig"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/gatetoken"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/queue"

	sdk "github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
)

// decodeBody reads and JSON-decodes a raw response body into an object (nil if
// the body is not a JSON object), closing the body.
func decodeBody(t *testing.T, res *http.Response) map[string]any {
	t.Helper()
	raw, err := io.ReadAll(res.Body)
	_ = res.Body.Close()
	if err != nil {
		t.Fatalf("read response body: %v", err)
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil
	}
	return obj
}

// gatedSession creates an agent, a limited-networking environment, a vault with
// one header-injected environment_variable credential, and a session attached to
// that vault. It returns the session id and the environment's allowed host.
func gatedSession(t *testing.T, s *tserver) (sessionID, allowedHost, secret string) {
	t.Helper()
	allowedHost = "api.example.com"
	secret = "s3cr3t-value"

	agent := createAgent(t, s, map[string]any{"name": "task-agent", "model": "claude-opus-4-8", "system": "base"})
	env := createEnvironment(t, s, map[string]any{
		"name": "gated-env",
		"config": map[string]any{
			"type":       "cloud",
			"networking": map[string]any{"type": "limited", "allowed_hosts": []any{allowedHost}},
		},
	})
	vaultID := createVault(t, s, "creds")
	createCredential(t, s, vaultID, map[string]any{
		"type": "environment_variable", "secret_name": "API_KEY", "secret_value": secret,
		"networking":         map[string]any{"type": "limited", "allowed_hosts": []any{allowedHost}},
		"injection_location": map[string]any{"header": true, "body": false},
	})
	sess := createSession(t, s, map[string]any{
		"agent": agent["id"], "environment_id": env["id"], "vault_ids": []any{vaultID},
	})
	return sess["id"].(string), allowedHost, secret
}

// mintGateToken issues and stores a live gate token for the session.
func mintGateToken(t *testing.T, s *tserver, sessionID string) string {
	t.Helper()
	token := gatetoken.Mint()
	if err := gatetoken.Ensure(context.Background(), s.pool, sessionID, token); err != nil {
		t.Fatalf("Ensure gate token: %v", err)
	}
	return token
}

func TestGateConfigServesNetworkingAndCredentials(t *testing.T) {
	s := newTestServer(t)
	sessionID, allowedHost, secret := gatedSession(t, s)
	token := mintGateToken(t, s, sessionID)

	cfg, err := gateconfig.NewClient(s.url, token, nil).Fetch(context.Background())
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}

	// Environment (level-1) policy.
	if cfg.Networking.Type != "limited" ||
		len(cfg.Networking.AllowedHosts) != 1 || cfg.Networking.AllowedHosts[0] != allowedHost {
		t.Errorf("networking = %+v", cfg.Networking)
	}

	// The one resolved credential, decrypted, with its placeholder derived the
	// same way the executor injects it into the sandbox.
	if len(cfg.Credentials) != 1 {
		t.Fatalf("credentials = %d, want 1", len(cfg.Credentials))
	}
	cr := cfg.Credentials[0]
	if want := egress.Placeholder(sessionID, "API_KEY"); cr.Placeholder != want {
		t.Errorf("placeholder = %q, want %q", cr.Placeholder, want)
	}
	if cr.Secret != secret {
		t.Errorf("secret not decrypted: got %q, want %q", cr.Secret, secret)
	}
	if cr.CredentialID == "" {
		t.Error("credential_id is empty")
	}
	if cr.Networking.Type != "limited" ||
		len(cr.Networking.AllowedHosts) != 1 || cr.Networking.AllowedHosts[0] != allowedHost {
		t.Errorf("credential networking = %+v", cr.Networking)
	}
	if !cr.InjectionLocation.Header || cr.InjectionLocation.Body {
		t.Errorf("injection_location = %+v, want header-only", cr.InjectionLocation)
	}
}

// A declared endpoint needs an absolute DNS lookup even when the
// environment already authorizes the connection on another basis.
func TestGateConfigServesDeclaredMCPNamesForResolution(t *testing.T) {
	for name, tc := range map[string]struct {
		networking map[string]any
		want       []string
	}{
		"limited with the flag": {
			map[string]any{"type": "limited", "allowed_hosts": []string{"api.example.com"},
				"allow_mcp_servers": true},
			[]string{"mcp.example:443"},
		},
		"limited without it": {
			map[string]any{"type": "limited", "allowed_hosts": []string{"api.example.com", "mcp.example"}},
			[]string{"mcp.example:443"},
		},
		"unrestricted": {map[string]any{"type": "unrestricted"}, []string{"mcp.example:443"}},
	} {
		t.Run(name, func(t *testing.T) {
			s := newTestServer(t)
			agent := createAgent(t, s, map[string]any{
				"name": "task-agent", "model": "claude-opus-4-8", "system": "base",
				"mcp_servers": []any{mcpServer("docs")},
				"tools":       []any{mcpToolset("docs")},
			})
			env := createEnvironment(t, s, map[string]any{
				"name":   "gated-env",
				"config": map[string]any{"type": "cloud", "networking": tc.networking},
			})
			sess := createSession(t, s, map[string]any{
				"agent": agent["id"], "environment_id": env["id"],
			})
			sessionID := sess["id"].(string)

			cfg, err := gateconfig.NewClient(s.url, mintGateToken(t, s, sessionID), nil).
				Fetch(context.Background())
			if err != nil {
				t.Fatalf("Fetch: %v", err)
			}
			if !slices.Equal(cfg.MCPServerEndpoints, tc.want) {
				t.Errorf("mcp_server_endpoints = %v, want %v", cfg.MCPServerEndpoints, tc.want)
			}
			// Whatever the flag says, the operator's own list is served as written.
			if want, _ := tc.networking["allowed_hosts"].([]string); tc.networking["type"] == "limited" &&
				!slices.Equal(cfg.Networking.AllowedHosts, want) {
				t.Errorf("allowed_hosts = %v, want the configured list untouched (%v)", cfg.Networking.AllowedHosts, want)
			}
		})
	}
}

func TestGateConfigUnrestrictedCredential(t *testing.T) {
	s := newTestServer(t)
	agent := createAgent(t, s, map[string]any{"name": "a", "model": "claude-opus-4-8", "system": "base"})
	env := createEnvironment(t, s, map[string]any{"name": "env"})
	vaultID := createVault(t, s, "creds")
	createCredential(t, s, vaultID, map[string]any{
		"type": "environment_variable", "secret_name": "TOKEN", "secret_value": "v",
		"networking":         map[string]any{"type": "unrestricted"},
		"injection_location": map[string]any{"header": true, "body": false},
	})
	sess := createSession(t, s, map[string]any{
		"agent": agent["id"], "environment_id": env["id"], "vault_ids": []any{vaultID},
	})
	token := mintGateToken(t, s, sess["id"].(string))

	cfg, err := gateconfig.NewClient(s.url, token, nil).Fetch(context.Background())
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if len(cfg.Credentials) != 1 {
		t.Fatalf("credentials = %d, want 1", len(cfg.Credentials))
	}
	// The unrestricted arm of toGateCredentials must render type "unrestricted"
	// with no fabricated allowed_hosts — a secret usable against any host.
	cr := cfg.Credentials[0]
	if cr.Networking.Type != "unrestricted" {
		t.Errorf("credential networking type = %q, want unrestricted", cr.Networking.Type)
	}
	if len(cr.Networking.AllowedHosts) != 0 {
		t.Errorf("unrestricted credential carries allowed_hosts = %v, want none", cr.Networking.AllowedHosts)
	}
}

func TestGateConfigNoVaultsIsEmptyCredentials(t *testing.T) {
	s := newTestServer(t)
	agentID, envID := fixture(t, s) // unrestricted env, no vaults
	sess := createSession(t, s, map[string]any{"agent": agentID, "environment_id": envID})
	token := mintGateToken(t, s, sess["id"].(string))

	cfg, err := gateconfig.NewClient(s.url, token, nil).Fetch(context.Background())
	if err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if cfg.Networking.Type != "unrestricted" {
		t.Errorf("networking = %+v, want unrestricted", cfg.Networking)
	}
	if len(cfg.Credentials) != 0 {
		t.Errorf("credentials = %d, want 0", len(cfg.Credentials))
	}
}

// unreachableErrors lists the session's credential_host_unreachable_error
// session.error events as seen on the management events wire.
func unreachableErrors(t *testing.T, s *tserver, sessionID string) []map[string]any {
	t.Helper()
	status, res := s.do(http.MethodGet, "/v1/sessions/"+sessionID+"/events", nil)
	if status != http.StatusOK {
		t.Fatalf("list events: status %d", status)
	}
	var out []map[string]any
	for _, e := range res["data"].([]any) {
		ev := e.(map[string]any)
		if ev["type"] != "session.error" {
			continue
		}
		errObj, _ := ev["error"].(map[string]any)
		if errObj["type"] == "credential_host_unreachable_error" {
			out = append(out, ev)
		}
	}
	return out
}

func TestIdleSessionWarnsBeforeAnyGateFetch(t *testing.T) {
	s := newTestServer(t)
	agent := createAgent(t, s, map[string]any{"name": "a", "model": "claude-opus-4-8", "system": "base"})
	env := createEnvironment(t, s, map[string]any{
		"name": "gated-env",
		"config": map[string]any{
			"type":       "cloud",
			"networking": map[string]any{"type": "limited", "allowed_hosts": []any{"env.example.com"}},
		},
	})
	vaultID := createVault(t, s, "creds")
	cred := createCredential(t, s, vaultID, map[string]any{
		"type": "environment_variable", "secret_name": "API_KEY", "secret_value": "v",
		// env.example.com is reachable; blocked.example.com is outside the
		// environment's policy — the credential can never be used there.
		"networking":         map[string]any{"type": "limited", "allowed_hosts": []any{"env.example.com", "blocked.example.com"}},
		"injection_location": map[string]any{"header": true, "body": false},
	})
	sess := createSession(t, s, map[string]any{
		"agent": agent["id"], "environment_id": env["id"], "vault_ids": []any{vaultID},
	})
	sessionID := sess["id"].(string)
	if sess["status"] != "idle" || s.liveWork(sessionID, queue.ModelTurn) != 0 {
		t.Fatal("warning started an idle session")
	}
	evs := unreachableErrors(t, s, sessionID)
	if len(evs) != 1 {
		t.Fatalf("at creation got %d warnings, want one", len(evs))
	}
	ev := evs[0]
	if id, _ := ev["id"].(string); len(id) < 6 || id[:5] != "sevt_" {
		t.Errorf("event id = %v, want an sevt_ id", ev["id"])
	}
	if ev["processed_at"] == nil {
		t.Error("event has no processed_at")
	}
	errObj := ev["error"].(map[string]any)
	if errObj["credential_id"] != cred["id"] {
		t.Errorf("credential_id = %v, want %v", errObj["credential_id"], cred["id"])
	}
	if errObj["vault_id"] != vaultID {
		t.Errorf("vault_id = %v, want %v", errObj["vault_id"], vaultID)
	}
	msg, _ := errObj["message"].(string)
	if !strings.Contains(msg, "blocked.example.com") {
		t.Errorf("message %q does not name the conflicting entry", msg)
	}
	rs, _ := errObj["retry_status"].(map[string]any)
	if rs["type"] != "retrying" {
		t.Errorf("retry_status = %v, want {type: retrying}", errObj["retry_status"])
	}

	if len(errObj) != 5 || strings.Contains(msg, "env.example.com") || !strings.Contains(msg, `credential "API_KEY"`) || !strings.Contains(msg, "create a new session") {
		t.Errorf("unexpected advisory: %v", errObj)
	}
	clientSDK := sdk.NewClient(option.WithoutEnvironmentDefaults(), option.WithBaseURL(s.url), option.WithAPIKey(s.managementKey()), option.WithMaxRetries(0))
	page, err := clientSDK.Beta.Sessions.Events.List(t.Context(), sessionID, sdk.BetaSessionEventListParams{})
	if err != nil || len(page.Data) != 1 {
		t.Fatalf("list initial warning: %v", err)
	}
	warning := page.Data[0].AsSessionError().Error.AsCredentialHostUnreachableError()
	if warning.CredentialID != cred["id"] || warning.VaultID != vaultID || warning.Message != msg || warning.RetryStatus.Type != "retrying" {
		t.Error("SDK did not decode the credential warning")
	}
	// Neither credential changes nor later work should add another warning.
	token := mintGateToken(t, s, sessionID)
	client := gateconfig.NewClient(s.url, token, nil)
	for range 2 {
		if _, err := client.Fetch(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if status, _ := s.do(http.MethodPost, "/v1/vaults/"+vaultID+"/credentials/"+cred["id"].(string)+"/archive", nil); status != http.StatusOK {
		t.Fatalf("archive: %d", status)
	}
	added := createCredential(t, s, vaultID, envVarAuth("LATER"))
	sendEvents(t, s, sessionID, userMessage("hello"))
	cfg, err := client.Fetch(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Credentials) != 1 || cfg.Credentials[0].CredentialID != added["id"] {
		t.Error("gate did not pick up live credential changes")
	}
	if evs := unreachableErrors(t, s, sessionID); len(evs) != 1 || evs[0]["id"] != ev["id"] {
		t.Errorf("warnings changed after creation: %v", evs)
	}
}

func TestRunningSessionWarnsOncePerEffectiveCredential(t *testing.T) {
	s := newTestServer(t)
	agent, _ := fixture(t, s)
	env := envWith(t, s, limited([]string{"api.example.com"}, false))
	vault, shadow := createVault(t, s, "first"), createVault(t, s, "second")
	createCredential(t, s, vault, envVarAuth("COVERED"))
	makeCred := func(v, name string, hosts ...string) string {
		t.Helper()
		auth := envVarAuth(name)
		auth["networking"] = map[string]any{"type": "limited", "allowed_hosts": hosts}
		return createCredential(t, s, v, auth)["id"].(string)
	}
	one := makeCred(vault, "WILD", "*.example.com")
	two := makeCred(vault, "OTHER", "one.example.org", "two.example.org")
	makeCred(shadow, "COVERED", "hidden.example.org")
	sid := createSession(t, s, map[string]any{
		"agent": agent, "environment_id": env, "vault_ids": []string{vault, shadow},
		"initial_events": []any{userMessage("start")},
	})["id"].(string)
	want := []string{"session.status_running", "session.error", "session.error", "session.thread_status_running", "user.message"}
	if got := s.eventTypes(sid); !slices.Equal(got, want) {
		t.Fatalf("event order %v, want %v", got, want)
	}
	warnings := unreachableErrors(t, s, sid)
	if len(warnings) != 2 {
		t.Fatalf("got %d warnings", len(warnings))
	}
	seen := map[string]string{}
	for _, ev := range warnings {
		detail := ev["error"].(map[string]any)
		if detail["vault_id"] != vault || ev["session_thread_id"] != nil {
			t.Errorf("unexpected scope %v", ev)
		}
		seen[detail["credential_id"].(string)] = detail["message"].(string)
		if strings.Contains(detail["message"].(string), "s3cr3t-") {
			t.Fatal("secret in warning")
		}
	}
	if !strings.Contains(seen[one], "*.example.com") || !strings.Contains(seen[two], "one.example.org") || !strings.Contains(seen[two], "two.example.org") {
		t.Errorf("wrong host coverage: %v", seen)
	}
	if s.liveWork(sid, queue.ModelTurn) != 1 {
		t.Error("expected one model turn")
	}
	sendEvents(t, s, sid, userMessage("next"))
	if len(unreachableErrors(t, s, sid)) != 2 {
		t.Error("new message changed the warning count")
	}
}

// A session has no deployment-style vault count cap. At 8,192 conflicts
// one INSERT with eight arguments per event exceeds the bind parameter limit.
func TestCreationWarningsBeyondBindLimit(t *testing.T) {
	s := newTestServer(t)
	agent, _ := fixture(t, s)
	env := envWith(t, s, limited([]string{}, false))
	const count = 8192
	ids := make([]string, (count+19)/20)
	for i := range ids {
		ids[i] = "vlt_bulk" + strconv.Itoa(i)
	}
	if _, err := s.pool.Exec(t.Context(), `INSERT INTO vaults (id, display_name)
        SELECT id, id FROM unnest($1::text[]) AS v(id)`, ids); err != nil {
		t.Fatal(err)
	}
	if _, err := s.pool.Exec(t.Context(), `INSERT INTO vault_credentials
        (id, vault_id, auth_type, auth, secret_ciphertext, cred_key)
    SELECT 'vcrd_'||i, 'vlt_bulk'||(i/20), 'environment_variable',
        jsonb_build_object('secret_name','KEY_'||i,'networking',
          '{"type":"limited","allowed_hosts":["blocked.example"]}'::jsonb),
        'unused'::bytea, 'name:KEY_'||i
    FROM generate_series(0,$1::integer-1) i`, count); err != nil {
		t.Fatal(err)
	}

	for _, mode := range []string{"idle", "running"} {
		t.Run(mode, func(t *testing.T) {
			body := map[string]any{"agent": agent, "environment_id": env, "vault_ids": ids}
			var want []string
			turns := 0
			if mode == "running" {
				initial := []any{defineOutcome("finish", nil)}
				for len(initial) < 50 {
					initial = append(initial, userMessage("start"))
				}
				body["initial_events"] = initial
				want = append(want, "session.status_running")
				turns = 1
			}
			sid := createSession(t, s, body)["id"].(string)
			for range count {
				want = append(want, "session.error")
			}
			if mode == "running" {
				want = append(want, "session.thread_status_running", "user.define_outcome")
				for range 49 {
					want = append(want, "user.message")
				}
			}
			var got []string
			var distinct int
			if err := s.pool.QueryRow(t.Context(), `SELECT array_agg(type ORDER BY seq),
       count(DISTINCT payload->'error'->>'credential_id')
           FROM events WHERE session_id=$1`, sid).Scan(&got, &distinct); err != nil {
				t.Fatal(err)
			}
			if distinct != count || !slices.Equal(got, want) {
				t.Errorf("unexpected order or count: %d events, %d distinct warnings", len(got), distinct)
			}
			if s.liveWork(sid, queue.ModelTurn) != turns || len(sessionOutcomes(t, s, sid)) != turns {
				t.Error("unexpected initial work or outcome count")
			}
		})
	}
}

func TestGateReadsSessionNetworking(t *testing.T) {
	s := newTestServer(t)
	agent, _ := fixture(t, s)
	original := limited([]string{"old.example.com"}, true)
	original["networking"].(map[string]any)["allow_package_managers"] = true
	env := envWith(t, s, original)
	start := func() string {
		t.Helper()
		sid := createSession(t, s, map[string]any{"agent": agent, "environment_id": env})["id"].(string)
		return mintGateToken(t, s, sid)
	}
	edit := func(config map[string]any) {
		t.Helper()
		if status, res := s.do(http.MethodPost, "/v1/environments/"+env, map[string]any{"config": config}); status != http.StatusOK {
			t.Fatalf("edit policy: %d %v", status, res)
		}
	}
	first := start()
	closed := limited([]string{}, false)
	closed["networking"].(map[string]any)["allow_package_managers"] = false
	edit(closed)
	second := start()
	edit(map[string]any{"type": "cloud", "networking": map[string]any{"type": "unrestricted"}})
	third := start()
	// Even a gate's first fetch can be later than both edits.
	for i, token := range []string{first, second, third} {
		cfg, err := gateconfig.NewClient(s.url, token, nil).Fetch(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		net := cfg.Networking
		want := []string{"limited", "limited", "unrestricted"}[i]
		var hosts []string
		if i == 0 {
			hosts = []string{"old.example.com"}
		}
		if string(net.Type) != want || !slices.Equal(net.AllowedHosts, hosts) || net.AllowMCPServers != (i == 0) || net.AllowPackageManagers != (i == 0) {
			t.Errorf("session %d: networking %+v", i, net)
		}
	}
}

func TestCredentialWarningsIncludeGateGrants(t *testing.T) {
	s := newTestServer(t)
	vault := createVault(t, s, "restricted")
	for name, host := range map[string]string{"MCP": "mcp.deepwiki.com", "PKG": egress.PackageRegistryHosts()[0]} {
		auth := envVarAuth(name)
		auth["networking"] = map[string]any{"type": "limited", "allowed_hosts": []string{host}}
		createCredential(t, s, vault, auth)
	}
	plain, _ := fixture(t, s)
	mcp := mcpAgent(t, s, [2]string{"docs", deepwiki})
	for _, tc := range []struct {
		agent    string
		packages bool
		want     int
	}{
		{plain, false, 2}, {mcp, false, 1}, {plain, true, 1}, {mcp, true, 0},
	} {
		cfg := limited([]string{}, true)
		cfg["networking"].(map[string]any)["allow_package_managers"] = tc.packages
		sid := createSession(t, s, map[string]any{"agent": tc.agent, "environment_id": envWith(t, s, cfg), "vault_ids": []string{vault}})["id"].(string)
		if got := len(unreachableErrors(t, s, sid)); got != tc.want {
			t.Errorf("MCP=%v packages=%v: %d warnings, want %d", tc.agent == mcp, tc.packages, got, tc.want)
		}
	}
}

// TestGateConfigNoConflictEmitsNothing: a credential wholly inside the
// environment's policy — or on an unrestricted environment, or itself
// unrestricted — is not a conflict.
func TestGateConfigNoConflictEmitsNothing(t *testing.T) {
	s := newTestServer(t)

	// gatedSession: credential allowed_hosts == environment allowed_hosts.
	sessionID, _, _ := gatedSession(t, s)
	token := mintGateToken(t, s, sessionID)
	if _, err := gateconfig.NewClient(s.url, token, nil).Fetch(context.Background()); err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if evs := unreachableErrors(t, s, sessionID); len(evs) != 0 {
		t.Errorf("aligned credential emitted %d unreachable errors, want 0", len(evs))
	}

	// Unrestricted environment: everything is permitted, nothing conflicts.
	agent := createAgent(t, s, map[string]any{"name": "b", "model": "claude-opus-4-8", "system": "base"})
	env := createEnvironment(t, s, map[string]any{"name": "open-env"})
	vaultID := createVault(t, s, "creds2")
	createCredential(t, s, vaultID, map[string]any{
		"type": "environment_variable", "secret_name": "TOKEN", "secret_value": "v",
		"networking":         map[string]any{"type": "limited", "allowed_hosts": []any{"anywhere.example.com"}},
		"injection_location": map[string]any{"header": true, "body": false},
	})
	sess := createSession(t, s, map[string]any{
		"agent": agent["id"], "environment_id": env["id"], "vault_ids": []any{vaultID},
	})
	token2 := mintGateToken(t, s, sess["id"].(string))
	if _, err := gateconfig.NewClient(s.url, token2, nil).Fetch(context.Background()); err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if evs := unreachableErrors(t, s, sess["id"].(string)); len(evs) != 0 {
		t.Errorf("unrestricted environment emitted %d unreachable errors, want 0", len(evs))
	}

	// Unrestricted credential on a limited environment: it has no allowed_hosts
	// of its own, so the SDK's trigger sentence cannot apply — how far it
	// reaches is the environment policy's call, not a conflict.
	agent2 := createAgent(t, s, map[string]any{"name": "c", "model": "claude-opus-4-8", "system": "base"})
	env2 := createEnvironment(t, s, map[string]any{
		"name": "narrow-env",
		"config": map[string]any{
			"type":       "cloud",
			"networking": map[string]any{"type": "limited", "allowed_hosts": []any{"only.example.com"}},
		},
	})
	vaultID2 := createVault(t, s, "creds3")
	createCredential(t, s, vaultID2, map[string]any{
		"type": "environment_variable", "secret_name": "WIDE", "secret_value": "v",
		"networking":         map[string]any{"type": "unrestricted"},
		"injection_location": map[string]any{"header": true, "body": false},
	})
	sess2 := createSession(t, s, map[string]any{
		"agent": agent2["id"], "environment_id": env2["id"], "vault_ids": []any{vaultID2},
	})
	token3 := mintGateToken(t, s, sess2["id"].(string))
	if _, err := gateconfig.NewClient(s.url, token3, nil).Fetch(context.Background()); err != nil {
		t.Fatalf("Fetch: %v", err)
	}
	if evs := unreachableErrors(t, s, sess2["id"].(string)); len(evs) != 0 {
		t.Errorf("unrestricted credential emitted %d unreachable errors, want 0", len(evs))
	}
}

func TestGateConfigArchivedSessionFailsClosed(t *testing.T) {
	s := newTestServer(t)
	sessionID, _, _ := gatedSession(t, s)
	token := mintGateToken(t, s, sessionID)

	if status, _ := s.do(http.MethodPost, "/v1/sessions/"+sessionID+"/archive", nil); status != http.StatusOK {
		t.Fatalf("archive session: status %d", status)
	}
	// An archived session's gate must stop being served: 401, surfaced as the
	// client's unambiguous fail-closed sentinel.
	if _, err := gateconfig.NewClient(s.url, token, nil).Fetch(context.Background()); !errors.Is(err, gateconfig.ErrUnauthorized) {
		t.Fatalf("Fetch on archived session = %v, want ErrUnauthorized", err)
	}
}

func TestGateConfigAuthLane(t *testing.T) {
	s := newTestServer(t)

	// No Authorization header → 401 with the wire error envelope.
	res := s.doRaw(http.MethodGet, gateconfig.Path, nil, nil)
	body := decodeBody(t, res)
	wantErr(t, res.StatusCode, body, http.StatusUnauthorized, "authentication_error")

	// A management x-api-key does not open the gate lane (path-selected) → 401.
	res = s.doRaw(http.MethodGet, gateconfig.Path, nil, map[string]string{"x-api-key": testKey})
	body = decodeBody(t, res)
	wantErr(t, res.StatusCode, body, http.StatusUnauthorized, "authentication_error")

	// An unknown gate token → 401.
	res = s.doRaw(http.MethodGet, gateconfig.Path, nil, map[string]string{"Authorization": "Bearer " + gatetoken.Mint()})
	body = decodeBody(t, res)
	wantErr(t, res.StatusCode, body, http.StatusUnauthorized, "authentication_error")

	// A non-GET method under a valid token passes auth (auth precedes routing)
	// and hits the method-less fallback, keeping the wire error envelope (405).
	sessionID, _, _ := gatedSession(t, s)
	token := mintGateToken(t, s, sessionID)
	res = s.doRaw(http.MethodPost, gateconfig.Path, nil, map[string]string{"Authorization": "Bearer " + token})
	body = decodeBody(t, res)
	wantErr(t, res.StatusCode, body, http.StatusMethodNotAllowed, "invalid_request_error")

	// Lane isolation, both directions. A valid gate token must not authenticate
	// a management or a worker route (it is neither an x-api-key nor an
	// environment key), and a valid environment key must not open the gate lane.
	gateBearer := map[string]string{"Authorization": "Bearer " + token}
	res = s.doRaw(http.MethodGet, "/v1/agents", nil, gateBearer) // management route
	body = decodeBody(t, res)
	wantErr(t, res.StatusCode, body, http.StatusUnauthorized, "authentication_error")

	res = s.doRaw(http.MethodGet, "/v1/environments/env_x/work/poll", nil, gateBearer) // worker route
	body = decodeBody(t, res)
	wantErr(t, res.StatusCode, body, http.StatusUnauthorized, "authentication_error")

	env := createEnvironment(t, s, map[string]any{"name": "worker-env"})
	envKey := issueKey(t, s.pool, env["id"].(string), "ek-reverse")
	res = s.doRaw(http.MethodGet, gateconfig.Path, nil, map[string]string{"Authorization": "Bearer " + envKey})
	body = decodeBody(t, res)
	wantErr(t, res.StatusCode, body, http.StatusUnauthorized, "authentication_error")

	// A percent-encoded slash does not forge the gate path: it fails the exact
	// isGateConfigPath match, falls to management auth, and 401s under a gate
	// token (never routing to the handler).
	res = s.doRaw(http.MethodGet, "/internal/v1/gate%2Fconfig", nil, gateBearer)
	body = decodeBody(t, res)
	wantErr(t, res.StatusCode, body, http.StatusUnauthorized, "authentication_error")
}
