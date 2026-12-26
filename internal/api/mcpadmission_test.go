package api_test

import (
	"context"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/api"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
)

// mcpAgent creates an agent declaring one MCP server per {name, url} pair, in
// order, each with its toolset.
func mcpAgent(t *testing.T, s *tserver, servers ...[2]string) string {
	t.Helper()
	var decl, tools []any
	for _, sv := range servers {
		decl = append(decl, map[string]any{"type": "url", "name": sv[0], "url": sv[1]})
		tools = append(tools, mcpToolset(sv[0]))
	}
	return createAgent(t, s, map[string]any{
		"name": "mcp-agent", "model": "claude-opus-4-8", "mcp_servers": decl, "tools": tools,
	})["id"].(string)
}

func envWith(t *testing.T, s *tserver, config map[string]any) string {
	t.Helper()
	return createEnvironment(t, s, map[string]any{"name": "mcp-env", "config": config})["id"].(string)
}

func limited(allowed []string, allowMCP bool) map[string]any {
	return map[string]any{"type": "cloud", "networking": map[string]any{
		"type": "limited", "allowed_hosts": allowed, "allow_mcp_servers": allowMCP,
	}}
}

func sessionCount(t *testing.T, s *tserver) int {
	t.Helper()
	var n int
	if err := s.pool.QueryRow(context.Background(), `SELECT count(*) FROM sessions`).Scan(&n); err != nil {
		t.Fatalf("count sessions: %v", err)
	}
	return n
}

const deepwiki = "https://mcp.deepwiki.com/mcp"

// A session whose agent declares an MCP server its environment's `limited`
// policy does not admit is refused at create, and never exists: the recorded
// 400, byte for byte (2026-09-03 batch2.json `sess.create.mcp-egress-blocked`,
// sent with initial_events as here).
func TestSessionCreateRefusesAnMCPHostItsEnvironmentBlocks(t *testing.T) {
	s := newTestServer(t)
	agentID := mcpAgent(t, s, [2]string{"deepwiki", deepwiki})
	envID := envWith(t, s, limited([]string{}, false))

	status, res := s.do(http.MethodPost, "/v1/sessions", map[string]any{
		"agent": agentID, "environment_id": envID,
		"initial_events": []any{map[string]any{"type": "user.message",
			"content": []any{map[string]any{"type": "text", "text": "hello"}}}},
	})
	wantErr(t, status, res, http.StatusBadRequest, "invalid_request_error")
	want := `MCP server host(s) blocked by environment network policy: "deepwiki" (mcp.deepwiki.com). ` +
		`Add these hosts to the environment's allowed_hosts, or set allow_mcp_servers=true.`
	if msg := res["error"].(map[string]any)["message"]; msg != want {
		t.Errorf("message = %q\nwant      %q", msg, want)
	}
	if n := sessionCount(t, s); n != 0 {
		t.Errorf("%d sessions exist after the refusal, want none", n)
	}
}

// Simulate a row written before URLs were checked on the wire (#614).
// Reading a declaration and using it for a new session are separate decisions.
func TestMCPStoredUnicodeHostRemainsReadable(t *testing.T) {
	s := newTestServer(t)
	agent := mcpAgent(t, s, [2]string{"docs", "https://k.example/mcp"})
	env := envWith(t, s, limited([]string{"k.example"}, false))
	req := map[string]any{"agent": agent, "environment_id": env}
	sid := createSession(t, s, req)["id"].(string)
	const raw = "https://K.example/mcp"
	if _, err := s.pool.Exec(t.Context(), `WITH changed AS (
		    UPDATE agents SET spec = jsonb_set(spec, '{mcp_servers,0,url}', to_jsonb($1::text))
		     WHERE id = $2 RETURNING id, spec, version
		), saved AS (
		    UPDATE agent_versions v SET spec = c.spec FROM changed c
		     WHERE v.agent_id = c.id AND v.version = c.version
		)
		UPDATE sessions SET resolved_agent = jsonb_set(resolved_agent, '{mcp_servers,0,url}', to_jsonb($1::text))
		 WHERE id = $3`, raw, agent, sid); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/v1/agents/" + agent, "/v1/sessions/" + sid} {
		code, row := s.do(http.MethodGet, path, nil)
		if code != http.StatusOK {
			t.Fatalf("GET %s: %d %v", path, code, row)
		}
		if strings.HasPrefix(path, "/v1/sessions/") {
			row = row["agent"].(map[string]any)
		}
		if got := row["mcp_servers"].([]any)[0].(map[string]any)["url"]; got != raw {
			t.Fatalf("GET %s returned %q", path, got)
		}
	}
	code, res := s.do(http.MethodPost, "/v1/sessions", req)
	wantErr(t, code, res, http.StatusBadRequest, "invalid_request_error")
	if n := sessionCount(t, s); n != 1 {
		t.Fatalf("sessions after refusal: %d", n)
	}
}

// The flag-off cases follow 2026-11-07-unicode-session-alternatives.
// With the flag enabled, preserve both existing admission paths.
func TestPercentEncodedMCPHostAtSessionAdmission(t *testing.T) {
	s := newTestServer(t)
	plain, _ := fixture(t, s)
	for _, tc := range []struct{ encoded, exact string }{
		{"%E2%84%AA.example", "k.example"},
		{"b%C3%BCcher.example", "xn--bcher-kva.example"},
	} {
		endpoint := "https://" + tc.encoded + "/mcp"
		declared := mcpAgent(t, s, [2]string{"unicode", endpoint})
		patch := map[string]any{"agent": map[string]any{"mcp_servers": []any{map[string]any{"type": "url", "name": "unicode", "url": endpoint}}}}
		for _, policy := range []struct {
			name   string
			config map[string]any
			admits bool
		}{
			{tc.exact, limited([]string{tc.exact}, false), false},
			{"other.example", limited([]string{"other.example"}, false), false},
			{"*.example", limited([]string{"*.example"}, false), true},
			{"allow_mcp_servers", limited([]string{}, true), true},
		} {
			t.Run(tc.encoded+"/"+policy.name, func(t *testing.T) {
				env := envWith(t, s, policy.config)
				sid := createSession(t, s, map[string]any{"agent": plain, "environment_id": env})["id"].(string)
				check := func(path string, body any) {
					t.Helper()
					resp := s.doRaw(http.MethodPost, path, body, map[string]string{"x-api-key": s.managementKey()})
					status, res := s.decode(resp)
					if policy.admits {
						if status != http.StatusOK {
							t.Fatalf("POST %s: %d %v", path, status, res)
						}
						return
					}
					msg := `MCP server host(s) blocked by environment network policy: "unicode" (` + tc.encoded +
						`). Add these hosts to the environment's allowed_hosts, or set allow_mcp_servers=true.`
					if path != "/v1/sessions" {
						msg += " Then create a new Cloud session to use the updated network policy."
					}
					checkRefusalHeaders(t, resp, "", "no-store")
					wantErrMsg(t, status, res, http.StatusBadRequest, "invalid_request_error", msg)
				}
				check("/v1/sessions", map[string]any{"agent": declared, "environment_id": env})
				check("/v1/sessions/"+sid, patch)
			})
		}
	}
}

// Both paths the message names admit the session, the flag still false — an
// exact host and a wildcard over it, as recorded (`sess.create.mcp-host-exact-gate`,
// `sess.create.mcp-host-wildcard-gate`) — and so does the flag itself. A policy
// with nothing to check is no gate: `unrestricted`, and `self_hosted`, whose
// config carries no networking at all (recorded admitted, FINDINGS2 §D).
func TestSessionCreateAdmitsAnMCPHostItsEnvironmentAdmits(t *testing.T) {
	for name, config := range map[string]map[string]any{
		"exact host":   limited([]string{"mcp.deepwiki.com"}, false),
		"wildcard":     limited([]string{"*.deepwiki.com"}, false),
		"the flag":     limited([]string{}, true),
		"unrestricted": {"type": "cloud", "networking": map[string]any{"type": "unrestricted"}},
		"self_hosted":  {"type": "self_hosted"},
	} {
		t.Run(name, func(t *testing.T) {
			s := newTestServer(t)
			agentID := mcpAgent(t, s, [2]string{"deepwiki", deepwiki})
			createSession(t, s, map[string]any{"agent": agentID, "environment_id": envWith(t, s, config)})
		})
	}
}

// The wildcard admits a subdomain and nothing else — not its apex, not a
// lookalike domain — as recorded (`sess.create.wild-apex`,
// `sess.create.wild-other-domain`), and the matcher is the one allowed_hosts
// already uses. The message names only what was blocked, each server beside
// its host, in declaration order; how the reference joins several is unrecorded
// (docs/DIVERGENCES.md).
func TestSessionCreateNamesEveryBlockedMCPHost(t *testing.T) {
	for name, tc := range map[string]struct {
		servers [][2]string
		allowed []string
		blocked string
	}{
		"apex under a wildcard": {
			[][2]string{{"srv", "https://deepwiki.com/mcp"}}, []string{"*.deepwiki.com"},
			`"srv" (deepwiki.com)`,
		},
		"another domain": {
			[][2]string{{"srv", "https://mcp.notdeepwiki.com/mcp"}}, []string{"*.deepwiki.com"},
			`"srv" (mcp.notdeepwiki.com)`,
		},
		// The host is judged whatever the scheme: whether the dial can use it
		// is the dial's question, not the policy's.
		"a scheme the dial cannot use": {
			[][2]string{{"x", "wss://mcp.blocked.example/mcp"}}, []string{},
			`"x" (mcp.blocked.example)`,
		},
		"two of three": {
			[][2]string{{"a", "https://a.example/mcp"}, {"ok", "https://ok.example:8443/mcp"}, {"c", "https://c.example/mcp"}},
			[]string{"ok.example"},
			`"a" (a.example), "c" (c.example)`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := newTestServer(t)
			agentID := mcpAgent(t, s, tc.servers...)
			envID := envWith(t, s, limited(tc.allowed, false))

			status, res := s.do(http.MethodPost, "/v1/sessions", map[string]any{"agent": agentID, "environment_id": envID})
			wantErr(t, status, res, http.StatusBadRequest, "invalid_request_error")
			want := "MCP server host(s) blocked by environment network policy: " + tc.blocked +
				". Add these hosts to the environment's allowed_hosts, or set allow_mcp_servers=true."
			if msg := res["error"].(map[string]any)["message"]; msg != want {
				t.Errorf("message = %q\nwant      %q", msg, want)
			}
		})
	}
}

// The check reads only what it judges by, and only when there is something to
// judge: a stored config whose packages will not decode — a tolerated corrupt
// row (TestEnvironmentPackagesTypeEchoSkipsACorruptRow) — still admits a
// session, with an MCP server or without one, and still refuses a blocked host
// under a `limited` block beside it. The executor handles an unrecognized
// policy type before any dial.
func TestSessionCreateJudgesOnlyWhatItCanRead(t *testing.T) {
	s := newTestServer(t)
	storeConfig := func(envID, config string) {
		t.Helper()
		if _, err := s.pool.Exec(context.Background(), "UPDATE environments SET config = $2 WHERE id = $1",
			envID, []byte(config)); err != nil {
			t.Fatalf("store config: %v", err)
		}
	}
	mcp := mcpAgent(t, s, [2]string{"deepwiki", deepwiki})

	open := envWith(t, s, map[string]any{"type": "cloud", "networking": map[string]any{"type": "unrestricted"}})
	storeConfig(open, `{"type":"cloud","networking":{"type":"unrestricted"},"packages":"not-an-object"}`)
	plain, _ := fixture(t, s)
	createSession(t, s, map[string]any{"agent": plain, "environment_id": open})
	createSession(t, s, map[string]any{"agent": mcp, "environment_id": open})

	closed := envWith(t, s, limited([]string{}, false))
	storeConfig(closed, `{"type":"cloud","networking":{"type":"limited","allowed_hosts":[]},"packages":"not-an-object"}`)
	status, res := s.do(http.MethodPost, "/v1/sessions", map[string]any{"agent": mcp, "environment_id": closed})
	wantErr(t, status, res, http.StatusBadRequest, "invalid_request_error")

	unknown := envWith(t, s, limited([]string{}, false))
	storeConfig(unknown, `{"type":"cloud","networking":{"type":"open","allowed_hosts":["mcp.deepwiki.com"]}}`)
	createSession(t, s, map[string]any{"agent": mcp, "environment_id": unknown})
}

// A deployment fire goes through the same create, so a blocked host settles the
// run on the reference's own run-error type for it rather than rolling back.
func TestDeploymentRunRecordsABlockedMCPHost(t *testing.T) {
	s := newTestServer(t)
	agentID := mcpAgent(t, s, [2]string{"deepwiki", deepwiki})
	envID := envWith(t, s, limited([]string{}, false))
	deployment := createDeployment(t, s, deploymentBody(agentID, envID))["id"].(string)

	run := runDeployment(t, s, deployment)
	if run["session_id"] != nil {
		t.Errorf("session_id = %v, want null on failure", run["session_id"])
	}
	re, _ := run["error"].(map[string]any)
	if re["type"] != "mcp_egress_blocked_error" {
		t.Errorf("error.type = %v, want mcp_egress_blocked_error (message %v)", re["type"], re["message"])
	}
	if msg, _ := re["message"].(string); !strings.Contains(msg, `"deepwiki" (mcp.deepwiki.com)`) {
		t.Errorf("error.message = %q, want it to name the blocked server and host", msg)
	}
}

// Keep the recorded rejection (2026-10-18-session-update-running,
// `idle.agent_mcp_servers`, #1017). A Cloud update adds one sentence
// because editing the environment cannot change this session's policy.
// The list a patch sends is judged whole. A patch that names no server judges
// none: the recording sent mcp_servers alone, so that half is ours, and the dial
// still refuses (docs/DIVERGENCES.md, the session-update edges under INFERRED).
func TestSessionUpdateRefusesAnMCPHostItsEnvironmentBlocks(t *testing.T) {
	s := newTestServer(t)
	agentID, _ := fixture(t, s)
	server := map[string]any{"type": "url", "name": "rec32_context7", "url": "https://mcp.context7.com/mcp"}
	naming := map[string]any{"agent": map[string]any{"mcp_servers": []any{server}}}
	const recorded = `MCP server host(s) blocked by environment network policy: "rec32_context7" (mcp.context7.com). ` +
		`Add these hosts to the environment's allowed_hosts, or set allow_mcp_servers=true.`
	const blocked = recorded + " Then create a new Cloud session to use the updated network policy."
	inStatus := func(envID string, status domain.SessionStatus) string {
		t.Helper()
		sid := createSession(t, s, map[string]any{"agent": agentID, "environment_id": envID})["id"].(string)
		setSessionStatus(t, s, sid, string(status))
		return sid
	}
	refused := func(sid, msg string) {
		t.Helper()
		_, before := s.do(http.MethodGet, "/v1/sessions/"+sid, nil)
		status, res := s.uncachedSessionRefusal(http.MethodPost, "/v1/sessions/"+sid, naming)
		wantErrMsg(t, status, res, http.StatusBadRequest, "invalid_request_error", msg)
		_, after := s.do(http.MethodGet, "/v1/sessions/"+sid, nil)
		for _, k := range []string{"agent", "updated_at"} {
			if !reflect.DeepEqual(after[k], before[k]) {
				t.Errorf("%s after the refusal = %v, want %v", k, after[k], before[k])
			}
		}
	}

	envID := envWith(t, s, limited([]string{}, false))
	refused(inStatus(envID, domain.SessionIdle), blocked)
	refused(inStatus(envID, domain.SessionRescheduling), blocked)
	// Self-hosted normally has no policy. Even a stored limited policy
	// on that path must not suggest creating a Cloud session.
	self := envWith(t, s, map[string]any{"type": "self_hosted"})
	selfSession := inStatus(self, domain.SessionIdle)
	if _, err := s.pool.Exec(t.Context(), `UPDATE environments SET config=config ||
  '{"networking":{"type":"limited","allowed_hosts":[]}}'::jsonb WHERE id=$1`, self); err != nil {
		t.Fatal(err)
	}
	refused(selfSession, recorded)

	// The status refusals answer first (`running.agent_mcp_servers`).
	refused(inStatus(envID, domain.SessionRunning),
		"Cannot update agent while session is running. Send a `user.interrupt` event first.")
	refused(inStatus(envID, domain.SessionTerminated), "Cannot modify archived session")
	// The merged-result check answers ahead of it, in the order create runs them.
	status, res := s.do(http.MethodPost, "/v1/sessions/"+inStatus(envID, domain.SessionIdle),
		map[string]any{"agent": map[string]any{"mcp_servers": []any{server}, "tools": []any{mcpToolset("ghost")}}})
	wantErrMsg(t, status, res, http.StatusBadRequest, "invalid_request_error",
		`mcp_toolset references mcp_server "ghost", which is not declared in mcp_servers`)

	// A cleared list has no host to judge (`idle.mcp_empty`, on this same policy).
	if status, res := s.do(http.MethodPost, "/v1/sessions/"+inStatus(envID, domain.SessionIdle),
		map[string]any{"agent": map[string]any{"mcp_servers": []any{}}}); status != http.StatusOK {
		t.Errorf("clearing the servers: status %d (body %v)", status, res)
	}

	// Each path the message names admits the same patch, and so does no policy.
	for _, config := range []map[string]any{
		limited([]string{"mcp.context7.com"}, false),
		limited([]string{"*.context7.com"}, false),
		limited([]string{}, true),
		{"type": "cloud", "networking": map[string]any{"type": "unrestricted"}},
	} {
		sid := inStatus(envWith(t, s, config), domain.SessionIdle)
		if status, res := s.do(http.MethodPost, "/v1/sessions/"+sid, naming); status != http.StatusOK {
			t.Errorf("config %v: status %d (body %v)", config, status, res)
		}
	}

	// An environment change affects only a session created after the edit.
	tightens := envWith(t, s, limited([]string{"mcp.context7.com"}, false))
	sid := createSession(t, s, map[string]any{"environment_id": tightens,
		"agent": map[string]any{"type": "agent_with_overrides", "id": agentID,
			"mcp_servers": []any{server}, "tools": []any{mcpToolset("rec32_context7")}}})["id"].(string)
	if status, res := s.do(http.MethodPost, "/v1/environments/"+tightens,
		map[string]any{"config": limited([]string{}, false)}); status != http.StatusOK {
		t.Fatalf("tighten the policy: status %d (body %v)", status, res)
	}
	if status, res := s.do(http.MethodPost, "/v1/sessions/"+sid,
		map[string]any{"agent": map[string]any{"tools": []any{}}}); status != http.StatusOK {
		t.Errorf("a patch to tools alone: status %d (body %v)", status, res)
	}
	if status, res := s.do(http.MethodPost, "/v1/sessions/"+sid, naming); status != http.StatusOK {
		t.Fatalf("original session lost its grant: %d %v", status, res)
	}
	later := inStatus(tightens, domain.SessionIdle)
	refused(later, blocked)
	if status, res := s.do(http.MethodPost, "/v1/environments/"+tightens,
		map[string]any{"config": limited([]string{}, true)}); status != http.StatusOK {
		t.Fatalf("loosen the policy: %d %v", status, res)
	}
	refused(later, blocked)
	if status, res := s.do(http.MethodPost, "/v1/sessions/"+inStatus(tightens, domain.SessionIdle), naming); status != http.StatusOK {
		t.Fatalf("new session missed its grant: %d %v", status, res)
	}
}

func TestMCPHostMustBeQualified(t *testing.T) {
	s := newTestServer(t)
	agentID, envID := fixture(t, s)
	sid := createSession(t, s, map[string]any{"environment_id": envID, "agent": agentID})["id"].(string)
	for _, bad := range []string{"https://intranet:8443/mcp", "http://docs.tools.svc/mcp", "http://host./", "http://:443", "https://*.example", "https://a..b", "https://" + strings.Repeat("x", 64) + ".example", "http://999.99.1.2"} {
		t.Run(bad, func(t *testing.T) {
			servers := []any{map[string]any{"type": "url", "name": "docs", "url": bad}}
			tools := []any{mcpToolset("docs")}
			msg := "mcp_servers.0.url: use a fully qualified domain name or an explicit IP address"
			patch := map[string]any{"mcp_servers": servers, "tools": tools}
			status, res := s.do(http.MethodPost, "/v1/agents", agentBody(patch))
			wantErrMsg(t, status, res, http.StatusBadRequest, "invalid_request_error", msg)
			wantUpdateRejected(t, s, agentID, patch, "agent."+msg)
			status, res = s.do(http.MethodPost, "/v1/sessions", map[string]any{
				"environment_id": envID, "agent": map[string]any{"type": "agent_with_overrides", "id": agentID, "mcp_servers": servers, "tools": tools}})
			wantErrMsg(t, status, res, http.StatusBadRequest, "invalid_request_error", "agent.agent_with_overrides.config."+msg)
			status, res = s.do(http.MethodPost, "/v1/sessions/"+sid, map[string]any{"agent": patch})
			wantErrMsg(t, status, res, http.StatusBadRequest, "invalid_request_error", "session.agent.config."+msg)
		})
	}
	for _, endpoint := range []string{"https://docs.tools.svc.cluster.local/mcp", "https://Docs.Example.:8443/mcp", "https://192.0.2.10", "https://[2001:db8::2]:8443"} {
		id := mcpAgent(t, s, [2]string{"docs", endpoint})
		createSession(t, s, map[string]any{"agent": id, "environment_id": envID})
	}
}

func TestSDKMCPQualifiedURLRoundTrip(t *testing.T) {
	s := newTestServer(t)
	c := anthropic.NewClient(option.WithoutEnvironmentDefaults(), option.WithBaseURL(s.url), option.WithAPIKey(testKey))
	for _, addr := range []string{"https://docs.tools.svc.cluster.local:8443/mcp", "http://192.0.2.44/mcp", "https://[2001:db8::1]:9443/mcp", "https://b%C3%BCcher.example/mcp"} {
		created, err := c.Beta.Agents.New(t.Context(), anthropic.BetaAgentNewParams{
			Name: "docs", Model: anthropic.BetaManagedAgentsModelConfigParams{ID: "claude-opus-4-8"},
			MCPServers: []anthropic.BetaManagedAgentsURLMCPServerParams{{
				Name: "server", Type: anthropic.BetaManagedAgentsURLMCPServerParamsTypeURL, URL: addr,
			}},
			Tools: []anthropic.BetaAgentNewParamsToolUnion{{OfMCPToolset: &anthropic.BetaManagedAgentsMCPToolsetParams{
				MCPServerName: "server", Type: anthropic.BetaManagedAgentsMCPToolsetParamsTypeMCPToolset,
			}}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(created.MCPServers) != 1 || created.MCPServers[0].URL != addr {
			t.Errorf("server URL did not round trip: %+v", created.MCPServers)
		}
	}
}

// Deployments pin a version. Publishing a corrected agent does not change
// what an existing deployment will resolve on its next run.
func TestMCPStoredDeploymentRecordsShortNameFailure(t *testing.T) {
	testMCPStoredDeploymentFailure(t, "https://docs/mcp")
}

func TestMCPStoredDeploymentRecordsUnicodeFailure(t *testing.T) {
	testMCPStoredDeploymentFailure(t, "https://bücher.example/mcp")
}

func testMCPStoredDeploymentFailure(t *testing.T, raw string) {
	t.Helper()
	s := newTestServer(t)
	agentID := mcpAgent(t, s, [2]string{"docs", "https://docs.example/mcp"})
	envID := envWith(t, s, limited(nil, true))
	manual := createDeployment(t, s, deploymentBody(agentID, envID))["id"].(string)
	scheduled := createDeployment(t, s, scheduledBody(agentID, envID, "0 9 * * *", "UTC"))["id"].(string)
	if code, res := s.do(http.MethodPost, "/v1/agents/"+agentID, map[string]any{"system": "v2"}); code != http.StatusOK {
		t.Fatalf("publish v2: %d %v", code, res)
	}
	if _, err := s.pool.Exec(t.Context(),
		`UPDATE agent_versions SET spec = jsonb_set(spec, '{mcp_servers,0,url}', to_jsonb($2::text))
		  WHERE agent_id = $1 AND version = 1`, agentID, raw); err != nil {
		t.Fatal(err)
	}

	const message = "mcp_servers.0.url: use a fully qualified domain name or an explicit IP address"
	const failure = "mcp_egress_blocked_error"
	code, res := s.do(http.MethodPost, "/v1/sessions", map[string]any{
		"agent": map[string]any{"type": "agent", "id": agentID, "version": 1}, "environment_id": envID,
	})
	wantErrMsg(t, code, res, http.StatusBadRequest, "invalid_request_error", message)

	t.Run("manual", func(t *testing.T) {
		run := runDeployment(t, s, manual)
		detail, _ := run["error"].(map[string]any)
		if run["session_id"] != nil || detail["type"] != failure || detail["message"] != message {
			t.Fatalf("manual run did not record the invalid MCP name: %v", run)
		}
		if ids := runIDs(t, listRuns(t, s, "deployment_id="+manual+"&has_error=true")); len(ids) != 1 || ids[0] != run["id"] {
			t.Fatalf("recorded failures = %v", ids)
		}
	})
	t.Run("scheduled", func(t *testing.T) {
		at := time.Date(2026, 3, 12, 9, 0, 10, 0, time.UTC)
		setResumedAt(t, s, scheduled, at.Add(-time.Hour))
		for _, tick := range []time.Time{at, at.Add(time.Minute)} {
			if err := api.SchedulerTick(t.Context(), s.pool, tick); err != nil {
				t.Errorf("tick: %v", err)
			}
		}
		runs := scheduledRuns(t, s, scheduled)
		if len(runs) != 1 || runs[0].sessionID != nil || runs[0].errType == nil || *runs[0].errType != failure {
			t.Fatalf("want one settled MCP failure, got %+v", runs)
		}
		if code, d := s.do(http.MethodGet, "/v1/deployments/"+scheduled, nil); code != http.StatusOK || d["status"] != "paused" {
			t.Errorf("deployment did not pause: %d %v", code, d)
		}
	})
	if n := sessionCount(t, s); n != 0 {
		t.Fatalf("started %d sessions for a rejected host", n)
	}
	if code, res := s.do(http.MethodPost, "/v1/deployments/"+manual, map[string]any{"agent": agentID}); code != http.StatusOK {
		t.Fatalf("repin: %d %v", code, res)
	}
	if run := runDeployment(t, s, manual); run["session_id"] == nil || run["error"] != nil {
		t.Fatalf("run after repinning: %v", run)
	}
}
