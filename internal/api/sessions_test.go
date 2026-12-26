package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/api"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/blob"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/blob/blobtest"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/events"
)

// sessionRequiredFields is the BetaManagedAgentsSession wire surface; all
// fields are api:"required" except deployment_id (nullable but present).
// The reference renders a null budget for sessions created without one.
var sessionRequiredFields = []string{
	"id", "type", "agent", "environment_id", "status", "title", "metadata",
	"usage", "stats", "outcome_evaluations", "resources", "vault_ids",
	"deployment_id", "budget", "created_at", "updated_at", "archived_at",
}

// sessionAgentRequiredFields is the resolved-agent snapshot embedded in a
// session (BetaManagedAgentsSessionAgent) — all api:"required".
var sessionAgentRequiredFields = []string{
	"id", "type", "name", "version", "model", "system", "description",
	"tools", "mcp_servers", "skills", "multiagent",
}

// Slice 3: a session attaches vaults at create time (top-level vault_ids). The
// ids must name existing, unarchived vaults; the list round-trips on the
// response and on GET; update still rejects vault_ids changes (create-only).
func TestSessionVaultAttachment(t *testing.T) {
	s := newTestServer(t)
	agentID, envID := fixture(t, s)
	vaultA := createVault(t, s, "attach-a")
	vaultB := createVault(t, s, "attach-b")

	res := createSession(t, s, map[string]any{
		"agent": agentID, "environment_id": envID, "vault_ids": []any{vaultA, vaultB}})
	got := res["vault_ids"].([]any)
	if len(got) != 2 || got[0] != vaultA || got[1] != vaultB {
		t.Fatalf("vault_ids not round-tripped in order: %v", got)
	}
	sid := res["id"].(string)
	_, fetched := s.do(http.MethodGet, "/v1/sessions/"+sid, nil)
	if got := fetched["vault_ids"].([]any); len(got) != 2 || got[0] != vaultA || got[1] != vaultB {
		t.Fatalf("GET did not echo vault_ids in order: %v", got)
	}

	// Empty/omitted vault_ids is fine and echoes an empty array.
	res2 := createSession(t, s, map[string]any{"agent": agentID, "environment_id": envID})
	if len(res2["vault_ids"].([]any)) != 0 {
		t.Fatalf("omitted vault_ids should echo []: %v", res2["vault_ids"])
	}

	// An archived vault fails the create with the standard error envelope.
	s.do(http.MethodPost, "/v1/vaults/"+vaultB+"/archive", nil)
	status, body := s.do(http.MethodPost, "/v1/sessions", map[string]any{
		"agent": agentID, "environment_id": envID, "vault_ids": []any{vaultA, vaultB}})
	wantErr(t, status, body, http.StatusBadRequest, "invalid_request_error")
	// The unarchived vault alone still succeeds.
	createSession(t, s, map[string]any{"agent": agentID, "environment_id": envID, "vault_ids": []any{vaultA}})
}

// A session's resolved agent answers to the same whole-spec caps as a stored
// agent (#66): an agent_with_overrides that swaps in an over-cap or
// inconsistent tools/mcp_servers set must reject at create, not become a
// session whose every turn the provider refuses (#287).
func TestSessionOverridesValidateAgentSpec(t *testing.T) {
	s := newTestServer(t)
	agentID, envID := fixture(t, s)
	withOverrides := func(extra map[string]any) map[string]any {
		agent := map[string]any{"type": "agent_with_overrides", "id": agentID}
		for k, v := range extra {
			agent[k] = v
		}
		return map[string]any{"agent": agent, "environment_id": envID}
	}
	wantRejected := func(body map[string]any, frag string) {
		t.Helper()
		status, res := s.do(http.MethodPost, "/v1/sessions", body)
		wantErr(t, status, res, http.StatusBadRequest, "invalid_request_error")
		inner, _ := res["error"].(map[string]any)
		if msg, _ := inner["message"].(string); !strings.Contains(msg, frag) {
			t.Errorf("error message %q does not mention %q", msg, frag)
		}
	}

	tools := make([]any, 0, 129)
	for i := 0; i < 129; i++ {
		tools = append(tools, customTool(fmt.Sprintf("t%03d", i)))
	}
	wantRejected(withOverrides(map[string]any{"tools": tools}), "128")
	createSession(t, s, withOverrides(map[string]any{"tools": tools[:128]}))

	servers := make([]any, 0, 21)
	toolsets := make([]any, 0, 21)
	for i := 0; i < 21; i++ {
		name := fmt.Sprintf("srv%02d", i)
		servers = append(servers, mcpServer(name))
		toolsets = append(toolsets, mcpToolset(name))
	}
	wantRejected(withOverrides(map[string]any{
		"mcp_servers": servers, "tools": toolsets}), "20")
	wantRejected(withOverrides(map[string]any{
		"mcp_servers": []any{mcpServer("srv"), mcpServer("srv")},
		"tools":       []any{mcpToolset("srv")}}), "srv")
	wantRejected(withOverrides(map[string]any{
		"mcp_servers": []any{mcpServer("srv")}}), "srv")
	wantRejected(withOverrides(map[string]any{
		"tools": []any{customTool("dup"), customTool("dup")}}), "dup")

	// The check runs on every resolve, not only when overrides are present: a
	// stored spec that predates #66's enforcement can violate the caps, and a
	// plain reference to it fails at session create, not on every turn.
	pre := createAgent(t, s, map[string]any{
		"name": "pre-66", "model": "claude-opus-4-8", "system": "base system"})["id"].(string)
	planted, err := json.Marshal([]any{mcpServer("srv")})
	if err != nil {
		t.Fatalf("marshal servers: %v", err)
	}
	if _, err := s.pool.Exec(context.Background(),
		`UPDATE agents SET spec = jsonb_set(spec, '{mcp_servers}', $1::jsonb) WHERE id = $2`,
		string(planted), pre); err != nil {
		t.Fatalf("plant pre-validation spec: %v", err)
	}
	wantRejected(map[string]any{"agent": pre, "environment_id": envID}, "srv")
}

// Session update validates the resulting resolved agent as agent update
// validates the merged spec, less the MCP pairing (see
// TestSessionUpdateTakesAPatchThatStrandsAServer and
// TestSessionUpdateTakesAPatchThatStrandsAToolset): a patch that grows tools
// past the cap rejects, and one within the caps lands (#287).
func TestSessionUpdateValidatesResultingAgent(t *testing.T) {
	s := newTestServer(t)
	agentID, envID := fixture(t, s)
	created := createSession(t, s, map[string]any{
		"agent": map[string]any{"type": "agent_with_overrides", "id": agentID,
			"mcp_servers": []any{mcpServer("srv")},
			"tools":       []any{mcpToolset("srv")}},
		"environment_id": envID,
	})
	sid := created["id"].(string)

	tools := make([]any, 0, 129)
	for i := 0; i < 129; i++ {
		tools = append(tools, customTool(fmt.Sprintf("t%03d", i)))
	}
	status, res := s.do(http.MethodPost, "/v1/sessions/"+sid, map[string]any{
		"agent": map[string]any{"tools": tools, "mcp_servers": []any{}}})
	wantRejected(t, status, res, "tools lists at most 128 entries")

	// The rejected update left the stored snapshot intact — compared whole,
	// so a partial write (servers cleared, tools kept) cannot pass.
	status, got := s.do(http.MethodGet, "/v1/sessions/"+sid, nil)
	if status != http.StatusOK {
		t.Fatalf("get after the rejected update: %d", status)
	}
	if !reflect.DeepEqual(got["agent"], created["agent"]) {
		t.Errorf("agent snapshot changed across the rejected update:\n got  %v\nwant %v",
			got["agent"], created["agent"])
	}

	// A patch within the caps lands.
	if status, res := s.do(http.MethodPost, "/v1/sessions/"+sid, map[string]any{
		"agent": map[string]any{"tools": []any{}, "mcp_servers": []any{}}}); status != http.StatusOK {
		t.Fatalf("clearing both: status %d (body %v)", status, res)
	}
}

// A patch may leave a declared server with no mcp_toolset (#1018). The reference
// answered 200 to this body on a rescheduling session, read the server back, and
// took the clear of the servers as a second update (2026-10-31-mcp-listing
// `null-retry.attempt.1.tools.update`, `.mcp.before`, `.mcp.update`). The SDK
// states the rule on agent create and update, not on this route's params. Idle
// is an inference from that sample (docs/DIVERGENCES.md, the session-update
// edges under INFERRED): nothing here commits rescheduling, so a rule held to
// that status would change nothing.
func TestSessionUpdateTakesAPatchThatStrandsAServer(t *testing.T) {
	s := newTestServer(t)
	agentID, envID := fixture(t, s)
	withServer := map[string]any{"type": "agent_with_overrides", "id": agentID,
		"mcp_servers": []any{mcpServer("srv")}, "tools": []any{mcpToolset("srv")}}
	serverNames := func(agent any) []string {
		t.Helper()
		var names []string
		servers, _ := agent.(map[string]any)["mcp_servers"].([]any)
		for _, srv := range servers {
			names = append(names, srv.(map[string]any)["name"].(string))
		}
		return names
	}

	for _, stored := range []domain.SessionStatus{domain.SessionIdle, domain.SessionRescheduling} {
		sid := createSession(t, s, map[string]any{"agent": withServer, "environment_id": envID})["id"].(string)
		setSessionStatus(t, s, sid, string(stored))
		if _, err := s.pool.Exec(context.Background(),
			`INSERT INTO mcp_catalogs (session_id, server_name, url, tools, status)
			 VALUES ($1, 'srv', 'https://mcp.example/srv', '[]'::jsonb, 'ready')`, sid); err != nil {
			t.Fatalf("%s: seed the listing: %v", stored, err)
		}
		status, res := s.do(http.MethodPost, "/v1/sessions/"+sid,
			map[string]any{"agent": map[string]any{"tools": []any{}}})
		if status != http.StatusOK {
			t.Fatalf("%s: clearing tools: status %d (body %v)", stored, status, res)
		}
		_, got := s.do(http.MethodGet, "/v1/sessions/"+sid, nil)
		agent, _ := got["agent"].(map[string]any)
		if types := toolTypes(t, agent["tools"]); len(types) != 0 {
			t.Errorf("%s: agent.tools = %v, want none", stored, types)
		}
		if names := serverNames(got["agent"]); !slices.Equal(names, []string{"srv"}) {
			t.Errorf("%s: server names = %v, want the stored server", stored, names)
		}
		// The server is still declared, so its listing stays, which lets a later
		// patch restore the toolset without a second dial.
		if rows := catalogRows(t, s, sid); !slices.Equal(rows, []string{"srv"}) {
			t.Errorf("%s: catalog rows = %v, want the listing kept", stored, rows)
		}

		if status, res := s.do(http.MethodPost, "/v1/sessions/"+sid,
			map[string]any{"agent": map[string]any{"mcp_servers": []any{}}}); status != http.StatusOK {
			t.Fatalf("%s: clearing the servers after: status %d (body %v)", stored, status, res)
		}
		_, got = s.do(http.MethodGet, "/v1/sessions/"+sid, nil)
		if names := serverNames(got["agent"]); len(names) != 0 {
			t.Errorf("%s: server names = %v, want none", stored, names)
		}
		if rows := catalogRows(t, s, sid); len(rows) != 0 {
			t.Errorf("%s: catalog rows = %v, want the listing gone with the server", stored, rows)
		}
	}

	// The same state by the other door: a patch adds a server and no toolset.
	sid := createSession(t, s, map[string]any{"agent": agentID, "environment_id": envID})["id"].(string)
	if status, res := s.do(http.MethodPost, "/v1/sessions/"+sid,
		map[string]any{"agent": map[string]any{"mcp_servers": []any{mcpServer("added")}}}); status != http.StatusOK {
		t.Fatalf("adding a server alone: status %d (body %v)", status, res)
	}
	_, got := s.do(http.MethodGet, "/v1/sessions/"+sid, nil)
	if names := serverNames(got["agent"]); !slices.Equal(names, []string{"added"}) {
		t.Errorf("server names = %v, want the added server", names)
	}

	// Session create's overrides keep the rung: only this route was recorded
	// without it.
	status, res := s.do(http.MethodPost, "/v1/sessions", map[string]any{"environment_id": envID,
		"agent": map[string]any{"type": "agent_with_overrides", "id": agentID,
			"mcp_servers": []any{mcpServer("srv")}, "tools": []any{}}})
	wantRejected(t, status, res, `mcp_servers entry "srv" is not referenced`)
}

// A patch may leave an mcp_toolset that names no declared server (#1028). The
// reference answered 200 to this body on an idle session whose one toolset named
// the cleared server, and its response and the GET after it kept the toolset
// (2026-11-07-empty-tools-followup `control.clear-mcp-servers`, `control.after`).
// Rescheduling is an inference from that sample (docs/DIVERGENCES.md, the
// session-update edges under INFERRED). A toolset the patch sends is still held
// to the rung, because the SDK states it on the toolset param this route embeds;
// TestSessionDanglingMCPToolsetRejected pins a tools patch alone.
func TestSessionUpdateTakesAPatchThatStrandsAToolset(t *testing.T) {
	s := newTestServer(t)
	agentID, envID := fixture(t, s)
	strandedToolset := func(what string, agent any, server string) {
		t.Helper()
		obj, _ := agent.(map[string]any)
		if servers, _ := obj["mcp_servers"].([]any); len(servers) != 0 {
			t.Errorf("%s: mcp_servers = %v, want none", what, servers)
		}
		tools, _ := obj["tools"].([]any)
		if len(tools) != 1 {
			t.Fatalf("%s: tools = %v, want the one toolset", what, tools)
		}
		tool, _ := tools[0].(map[string]any)
		if tool["type"] != "mcp_toolset" || tool["mcp_server_name"] != server {
			t.Errorf("%s: tools[0] = %v, want the mcp_toolset naming %q", what, tool, server)
		}
	}

	for _, stored := range []domain.SessionStatus{domain.SessionIdle, domain.SessionRescheduling} {
		sid := createSession(t, s, map[string]any{"environment_id": envID,
			"agent": map[string]any{"type": "agent_with_overrides", "id": agentID,
				"mcp_servers": []any{mcpServer("srv")}, "tools": []any{mcpToolset("srv")}}})["id"].(string)
		setSessionStatus(t, s, sid, string(stored))
		if _, err := s.pool.Exec(context.Background(),
			`INSERT INTO mcp_catalogs (session_id, server_name, url, tools, status)
			 VALUES ($1, 'srv', 'https://mcp.example/srv', '[]'::jsonb, 'ready')`, sid); err != nil {
			t.Fatalf("%s: seed the listing: %v", stored, err)
		}
		status, res := s.do(http.MethodPost, "/v1/sessions/"+sid,
			map[string]any{"agent": map[string]any{"mcp_servers": []any{}}})
		if status != http.StatusOK {
			t.Fatalf("%s: clearing the servers: status %d (body %v)", stored, status, res)
		}
		strandedToolset(string(stored)+": the response", res["agent"], "srv")
		_, got := s.do(http.MethodGet, "/v1/sessions/"+sid, nil)
		strandedToolset(string(stored)+": the GET after", got["agent"], "srv")
		// The listing goes with the server, as it does when the toolset goes too.
		if rows := catalogRows(t, s, sid); len(rows) != 0 {
			t.Errorf("%s: catalog rows = %v, want the listing gone with the server", stored, rows)
		}
	}

	// The same state is refused when the patch sends the toolset beside the
	// cleared servers.
	sid := createSession(t, s, map[string]any{"environment_id": envID,
		"agent": map[string]any{"type": "agent_with_overrides", "id": agentID,
			"mcp_servers": []any{mcpServer("srv")}, "tools": []any{mcpToolset("srv")}}})["id"].(string)
	status, res := s.do(http.MethodPost, "/v1/sessions/"+sid, map[string]any{
		"agent": map[string]any{"mcp_servers": []any{}, "tools": []any{mcpToolset("srv")}}})
	wantRejected(t, status, res, `mcp_toolset references mcp_server "srv"`)
}

// The SDK documents session metadata with the same sentence as agents and
// vaults — 16 pairs, 64-char keys, 512-char values (checked against
// anthropic-sdk-go v1.70.1 — betasession.go BetaSessionNewParams.Metadata) — so
// sessions run the same shared check, counted in runes like the others (#289).
func TestSessionMetadataCaps(t *testing.T) {
	s := newTestServer(t)
	agentID, envID := fixture(t, s)
	base := func(md map[string]any) map[string]any {
		return map[string]any{"agent": agentID, "environment_id": envID, "metadata": md}
	}
	wantRejected := func(md map[string]any, frag string) {
		t.Helper()
		status, res := s.do(http.MethodPost, "/v1/sessions", base(md))
		wantErr(t, status, res, http.StatusBadRequest, "invalid_request_error")
		inner, _ := res["error"].(map[string]any)
		if msg, _ := inner["message"].(string); !strings.Contains(msg, frag) {
			t.Errorf("error message %q does not mention %q", msg, frag)
		}
	}

	over := map[string]any{}
	for i := 0; i < 17; i++ {
		over[fmt.Sprintf("k%02d", i)] = "v"
	}
	wantRejected(over, "16")
	wantRejected(map[string]any{strings.Repeat("键", 65): "v"}, "64")
	wantRejected(map[string]any{"k": strings.Repeat("值", 513)}, "512")

	// The documented boundary is accepted, counted in runes: 16 pairs, one
	// carrying a 64-rune CJK key and a 512-rune CJK value.
	atCap := map[string]any{strings.Repeat("键", 64): strings.Repeat("值", 512)}
	for i := 0; i < 15; i++ {
		atCap[fmt.Sprintf("k%02d", i)] = "v"
	}
	sid := createSession(t, s, base(atCap))["id"].(string)

	// Update binds the resulting stored bag, exactly as agents and vaults: a
	// 17th key rejects, an upsert and a delete-one-add-one stay within it.
	status, res := s.do(http.MethodPost, "/v1/sessions/"+sid,
		map[string]any{"metadata": map[string]any{"k16": "v"}})
	wantErr(t, status, res, http.StatusBadRequest, "invalid_request_error")
	if status, res := s.do(http.MethodPost, "/v1/sessions/"+sid,
		map[string]any{"metadata": map[string]any{"k00": "changed"}}); status != http.StatusOK {
		t.Fatalf("upsert within cap: status %d (body %v)", status, res)
	}
	if status, res := s.do(http.MethodPost, "/v1/sessions/"+sid,
		map[string]any{"metadata": map[string]any{"k01": nil, "k16": "v"}}); status != http.StatusOK {
		t.Fatalf("delete-and-add within cap: status %d (body %v)", status, res)
	}
}

// The SDK bounds an agent_with_overrides replacement system prompt at 100,000
// characters (checked against anthropic-sdk-go v1.70.1 — betasession.go
// BetaManagedAgentsAgentWithOverridesParams.System), the number the agent
// params bound their own system at too (#665). Counted in runes — code points,
// the unit the 2026-09-02 recording showed for this override (#291).
func TestSessionOverrideSystemCap(t *testing.T) {
	s := newTestServer(t)
	agentID, envID := fixture(t, s)
	withSystem := func(sys string) map[string]any {
		return map[string]any{
			"agent":          map[string]any{"type": "agent_with_overrides", "id": agentID, "system": sys},
			"environment_id": envID,
		}
	}
	// In the reference's words (2026-09-02 batch2
	// `session.create.overrides.system-100001-ascii`, #540).
	wantRejected := func(sys string) {
		t.Helper()
		status, res := s.do(http.MethodPost, "/v1/sessions", withSystem(sys))
		wantErrMsg(t, status, res, http.StatusBadRequest, "invalid_request_error",
			"agent.agent_with_overrides.config.system: must be at most 100000 characters")
	}

	// The documented boundary is accepted; one rune past it rejects.
	createSession(t, s, withSystem(strings.Repeat("a", 100_000)))
	wantRejected(strings.Repeat("a", 100_001))

	// 100,000 CJK runes are 300,000 bytes — counted as runes, accepted; one
	// more rune rejects.
	createSession(t, s, withSystem(strings.Repeat("界", 100_000)))
	wantRejected(strings.Repeat("界", 100_001))

	// Recorded 2026-09-02, and the probe that settles the unit: 50,001 astral
	// characters, 100,002 UTF-16 units, are accepted — code points.
	createSession(t, s, withSystem(strings.Repeat("😀", 50_001)))

	// The bound binds what the override supplies, never the preserved value: an
	// agent stored over it — which agent create has refused since #665, so it
	// is planted here as one written before then sits — still resolves, via a
	// plain reference and via an override that omits system (omit preserves),
	// with the preserved value intact.
	big := createAgent(t, s, map[string]any{"name": "big-sys",
		"model": "claude-opus-4-8", "system": "base system"})["id"].(string)
	over := strings.Repeat("b", 100_001)
	plantAgent(t, s, big, map[string]string{"system": over})
	resolvedSystem := func(agent any) string {
		t.Helper()
		res := createSession(t, s, map[string]any{"agent": agent, "environment_id": envID})
		sys, _ := res["agent"].(map[string]any)["system"].(string)
		return sys
	}
	for _, agent := range []any{big, map[string]any{"type": "agent_with_overrides", "id": big}} {
		if got := resolvedSystem(agent); got != over {
			t.Errorf("agent %v resolved a system of %d characters, want the preserved %d", agent, len(got), len(over))
		}
	}
	// system:null (clear) is never counted, even over an over-cap stored system.
	if got := resolvedSystem(map[string]any{"type": "agent_with_overrides", "id": big, "system": nil}); got != "" {
		t.Errorf("system:null resolved a system of %d characters, want it cleared", len(got))
	}
}

// fixture creates an agent and an environment and returns their ids.
func fixture(t *testing.T, s *tserver) (agentID, envID string) {
	t.Helper()
	a := createAgent(t, s, map[string]any{"name": "task-agent", "model": "claude-opus-4-8", "system": "base system"})
	e := createEnvironment(t, s, map[string]any{"name": "task-env"})
	return a["id"].(string), e["id"].(string)
}

// readableFixture is fixture with an agent whose toolset leaves read enabled,
// the one a session needs before a file resource can be added to it
// (requireReadTool).
func readableFixture(t *testing.T, s *tserver) (agentID, envID string) {
	t.Helper()
	a := createAgent(t, s, map[string]any{"name": "task-agent", "model": "claude-opus-4-8", "system": "base system",
		"tools": []any{map[string]any{"type": "agent_toolset_20260401"}}})
	e := createEnvironment(t, s, map[string]any{"name": "task-env"})
	return a["id"].(string), e["id"].(string)
}

// selfHostedFixture is fixture with a self_hosted environment: the kind whose
// key a worker holds, and so the one whose key reaches a session, a mounted
// file or a skill (#820).
func selfHostedFixture(t *testing.T, s *tserver) (agentID, envID string) {
	t.Helper()
	a := createAgent(t, s, map[string]any{"name": "task-agent", "model": "claude-opus-4-8", "system": "base system"})
	e := createEnvironment(t, s, map[string]any{"name": "task-env", "config": map[string]any{"type": "self_hosted"}})
	return a["id"].(string), e["id"].(string)
}

func createSession(t *testing.T, s *tserver, body map[string]any) map[string]any {
	t.Helper()
	status, res := s.do(http.MethodPost, "/v1/sessions", body)
	if status != http.StatusOK {
		t.Fatalf("create session: status %d, body %v", status, res)
	}
	return res
}

// The unknown-field rejection covers every API path that accepts a tools array,
// not just agent create: a misspelled permission_policy in a session's inline
// agent_with_overrides tools, or in a session-update agent.tools patch, is a 400
// before the malformed toolset is stored on the session snapshot (issue #26).
func TestSessionToolsetRejectsUnknownField(t *testing.T) {
	s := newTestServer(t)
	agentID, envID := fixture(t, s)
	badTools := []any{map[string]any{
		"type":           "agent_toolset_20260401",
		"default_config": map[string]any{"permission_polciy": map[string]any{"type": "always_ask"}},
	}}

	// Session create, via agent_with_overrides.tools.
	status, body := s.do(http.MethodPost, "/v1/sessions", map[string]any{
		"agent":          map[string]any{"type": "agent_with_overrides", "id": agentID, "tools": badTools},
		"environment_id": envID,
	})
	wantErr(t, status, body, http.StatusBadRequest, "invalid_request_error")
	// The rejected session was not stored.
	_, list := s.do(http.MethodGet, "/v1/sessions", nil)
	if entries := listData(t, list); len(entries) != 0 {
		t.Errorf("sessions after rejected create = %d, want 0 (not persisted)", len(entries))
	}

	// Session update, via the agent.tools patch on an existing session.
	id := createSession(t, s, map[string]any{"agent": agentID, "environment_id": envID})["id"].(string)
	status, body = s.do(http.MethodPost, "/v1/sessions/"+id, map[string]any{
		"agent": map[string]any{"tools": badTools},
	})
	wantErr(t, status, body, http.StatusBadRequest, "invalid_request_error")
}

func TestSessionCreateWithAgentString(t *testing.T) {
	s := newTestServer(t)
	agentID, envID := fixture(t, s)
	res := createSession(t, s, map[string]any{"agent": agentID, "environment_id": envID})

	wantFields(t, res, sessionRequiredFields...)
	id, _ := res["id"].(string)
	if !strings.HasPrefix(id, "sesn_") {
		t.Errorf("id = %q, want sesn_ prefix", id)
	}
	if res["type"] != "session" || res["status"] != "idle" {
		t.Errorf("type/status = %v/%v, want session/idle", res["type"], res["status"])
	}
	if res["environment_id"] != envID {
		t.Errorf("environment_id = %v", res["environment_id"])
	}
	if res["title"] != "" {
		t.Errorf("title = %v, want empty string", res["title"])
	}

	agent, _ := res["agent"].(map[string]any)
	wantFields(t, agent, sessionAgentRequiredFields...)
	if agent["id"] != agentID || agent["version"] != float64(1) || agent["type"] != "agent" {
		t.Errorf("agent snapshot = %v", agent)
	}
	if agent["system"] != "base system" || agent["name"] != "task-agent" {
		t.Errorf("agent snapshot content = %v", agent)
	}

	usage, _ := res["usage"].(map[string]any)
	wantFields(t, usage, "input_tokens", "output_tokens", "cache_read_input_tokens", "cache_creation", "active_seconds")
	cc, _ := usage["cache_creation"].(map[string]any)
	wantFields(t, cc, "ephemeral_1h_input_tokens", "ephemeral_5m_input_tokens")
	if cc["ephemeral_5m_input_tokens"] != float64(0) || cc["ephemeral_1h_input_tokens"] != float64(0) {
		t.Errorf("new session cache writes = %v, want zero in both buckets", cc)
	}
	if usage["input_tokens"] != float64(0) || usage["active_seconds"] != float64(0) {
		t.Errorf("usage.input_tokens/active_seconds = %v/%v, want 0/0", usage["input_tokens"], usage["active_seconds"])
	}
	stats, _ := res["stats"].(map[string]any)
	wantFields(t, stats, "active_seconds", "duration_seconds")
	for _, k := range []string{"outcome_evaluations", "resources", "vault_ids"} {
		if arr, ok := res[k].([]any); !ok || len(arr) != 0 {
			t.Errorf("%s = %v, want []", k, res[k])
		}
	}
	if res["deployment_id"] != nil || res["archived_at"] != nil || res["budget"] != nil {
		t.Errorf("deployment_id/archived_at/budget = %v/%v/%v, want null/null/null", res["deployment_id"], res["archived_at"], res["budget"])
	}
	for _, k := range []string{"created_at", "updated_at"} {
		ts, _ := res[k].(string)
		if _, err := time.Parse(time.RFC3339, ts); err != nil {
			t.Errorf("%s = %q not RFC3339: %v", k, ts, err)
		}
		if !strings.HasSuffix(ts, "Z") {
			t.Errorf("%s = %q must be UTC (Z suffix), not a local offset", k, ts)
		}
	}
}

// usage.active_seconds is the session's stored running time (plan 68),
// rendered to the millisecond as the reference renders it, on GET and in the
// list; stats keeps its zeroed shape. A running session adds its open
// interval up to the read; an idle one ignores an interval left open on its
// row.
func TestSessionUsageRendersActiveSeconds(t *testing.T) {
	s := newTestServer(t)
	agentID, envID := fixture(t, s)
	id := createSession(t, s, map[string]any{"agent": agentID, "environment_id": envID})["id"].(string)
	if _, err := s.pool.Exec(context.Background(),
		`UPDATE sessions SET active_seconds = 4.2504 WHERE id = $1`, id); err != nil {
		t.Fatalf("set active_seconds: %v", err)
	}
	_, got := s.do(http.MethodGet, "/v1/sessions/"+id, nil)
	usage, _ := got["usage"].(map[string]any)
	if counters, ok := usage["server_tool_use"].(map[string]any); !ok || counters["web_fetch_requests"] != float64(0) || counters["web_search_requests"] != float64(0) {
		t.Errorf("unused server tools = %v", counters)
	}
	if usage["active_seconds"] != 4.25 {
		t.Errorf("GET usage.active_seconds = %v, want 4.25", usage["active_seconds"])
	}
	if stats, _ := got["stats"].(map[string]any); stats["active_seconds"] != float64(0) {
		t.Errorf("stats.active_seconds = %v, want the zeroed shape", stats["active_seconds"])
	}
	_, list := s.do(http.MethodGet, "/v1/sessions", nil)
	entries := listData(t, list)
	if len(entries) != 1 {
		t.Fatalf("listed %d sessions, want 1", len(entries))
	}
	if usage, _ := entries[0]["usage"].(map[string]any); usage["active_seconds"] != 4.25 {
		t.Errorf("listed usage.active_seconds = %v, want 4.25", usage["active_seconds"])
	}

	// The open interval is read on the database's clock, so the stamp is
	// taken on it too: ten seconds before, plus at most the time the
	// statements below take.
	start := time.Now()
	if _, err := s.pool.Exec(context.Background(),
		`UPDATE sessions SET running_since = clock_timestamp() - interval '10 seconds' WHERE id = $1`, id); err != nil {
		t.Fatalf("set running_since: %v", err)
	}
	_, got = s.do(http.MethodGet, "/v1/sessions/"+id, nil)
	if usage, _ := got["usage"].(map[string]any); usage["active_seconds"] != 4.25 {
		t.Errorf("idle with an interval open: active_seconds = %v, want 4.25", usage["active_seconds"])
	}
	if _, err := s.pool.Exec(context.Background(),
		`UPDATE sessions SET status = 'running' WHERE id = $1`, id); err != nil {
		t.Fatalf("set running: %v", err)
	}
	_, got = s.do(http.MethodGet, "/v1/sessions/"+id, nil)
	took := time.Since(start).Seconds()
	usage, _ = got["usage"].(map[string]any)
	if v, _ := usage["active_seconds"].(float64); v < 14.25 || v > 14.252+took {
		t.Errorf("running: active_seconds = %v, want 4.25 + 10 s + at most the %.3f s the reads took", usage["active_seconds"], took)
	}
}

// The public trace in #78 has two reschedules before the first visible
// running interval. Only that interval contributes to local active time.
func TestSessionUsageAfterRepeatedRescheduling(t *testing.T) {
	s := newTestServer(t)
	agentID, envID := fixture(t, s)
	id := createSession(t, s, map[string]any{"agent": agentID, "environment_id": envID})["id"].(string)
	log := events.NewLog(s.pool)
	at := time.Date(2026, time.October, 31, 13, 25, 0, 0, time.UTC)
	emit := func(typ domain.EventType, status domain.SessionStatus, ms int) {
		t.Helper()
		stamp := at.Add(time.Duration(ms) * time.Millisecond)
		ev := events.NewEvent{Type: typ, ProcessedAt: &stamp}
		if status == domain.SessionIdle {
			ev.Payload = json.RawMessage(`{"stop_reason":{"type":"end_turn"}}`)
		}
		if _, err := log.AppendWith(t.Context(), domain.ID(id), []events.NewEvent{ev}, events.AppendOptions{SetStatus: &status}); err != nil {
			t.Fatal(err)
		}
	}
	check := func(label string, obj map[string]any, want float64) {
		t.Helper()
		usage, _ := obj["usage"].(map[string]any)
		if usage["active_seconds"] != want {
			t.Errorf("%s active_seconds = %v, want %v", label, usage["active_seconds"], want)
		}
	}
	for _, ms := range []int{9785, 13201} {
		emit(domain.EventSessionStatusRescheduled, domain.SessionRescheduling, ms)
		code, got := s.do(http.MethodGet, "/v1/sessions/"+id, nil)
		if code != http.StatusOK || got["status"] != "rescheduling" {
			t.Fatalf("rescheduling GET: %d %v", code, got)
		}
		check("rescheduling", got, 0)
	}
	emit(domain.EventSessionStatusRunning, domain.SessionRunning, 15450)
	emit(domain.EventSessionStatusIdle, domain.SessionIdle, 17713)
	const want = 2.263
	code, got := s.do(http.MethodGet, "/v1/sessions/"+id, nil)
	if code != http.StatusOK || got["status"] != "idle" {
		t.Fatalf("idle GET: %d %v", code, got)
	}
	check("idle", got, want)
	code, page := s.do(http.MethodGet, "/v1/sessions", nil)
	if code != http.StatusOK {
		t.Fatalf("list sessions: %d %v", code, page)
	}
	rows := listData(t, page)
	if len(rows) != 1 || rows[0]["id"] != id || rows[0]["status"] != "idle" {
		t.Fatalf("sessions: %v", rows)
	}
	check("list", rows[0], want)
	snapshots := 0
	for _, ev := range eventList(t, s, id) {
		if ev["type"] == "session.usage" {
			check("event", ev, want)
			snapshots++
		}
	}
	if snapshots != 1 {
		t.Fatalf("got %d usage events, want one", snapshots)
	}
}

func TestSessionCreatePinsAgentVersionAndSupportsOverrides(t *testing.T) {
	s := newTestServer(t)
	agentID, envID := fixture(t, s)
	// Bump the agent so v1 and v2 differ.
	status, _ := s.do(http.MethodPost, "/v1/agents/"+agentID, map[string]any{"version": 1, "system": "v2 system"})
	if status != http.StatusOK {
		t.Fatalf("agent update: %d", status)
	}

	// Plain string pins the latest version.
	latest := createSession(t, s, map[string]any{"agent": agentID, "environment_id": envID})
	if a, _ := latest["agent"].(map[string]any); a["version"] != float64(2) || a["system"] != "v2 system" {
		t.Errorf("latest snapshot = %v", latest["agent"])
	}

	// {type:"agent", version:1} pins the old snapshot.
	pinned := createSession(t, s, map[string]any{
		"agent":          map[string]any{"type": "agent", "id": agentID, "version": 1},
		"environment_id": envID,
	})
	if a, _ := pinned["agent"].(map[string]any); a["version"] != float64(1) || a["system"] != "base system" {
		t.Errorf("pinned snapshot = %v", pinned["agent"])
	}

	// agent_with_overrides overlays fields; id/version still reference the base.
	tools := []any{map[string]any{"type": "agent_toolset_20260401"}, customTool("mine")}
	over := createSession(t, s, map[string]any{
		"agent": map[string]any{
			"type": "agent_with_overrides", "id": agentID,
			"system": "override system",
			"model":  map[string]any{"id": "claude-haiku-4-5"},
			"tools":  tools,
		},
		"environment_id": envID,
	})
	a, _ := over["agent"].(map[string]any)
	if a["system"] != "override system" || a["id"] != agentID || a["version"] != float64(2) {
		t.Errorf("override snapshot = %v", a)
	}
	if m, _ := a["model"].(map[string]any); m["id"] != "claude-haiku-4-5" {
		t.Errorf("override model = %v", a["model"])
	}
	// The override replaced the tool list. Materialization adds resolved config
	// to the toolset entry (pinned by TestToolsetConfigsEchoResolved), so this
	// cannot deep-compare the whole list any more — but every field an entry
	// identifies itself by has to survive the render, so those are asserted.
	if got := toolTypes(t, a["tools"]); !reflect.DeepEqual(got, []string{"agent_toolset_20260401", "custom"}) {
		t.Errorf("override tools = %v", a["tools"])
	}
	if custom, _ := a["tools"].([]any)[1].(map[string]any); custom["name"] != "mine" ||
		custom["description"] != "d" || custom["input_schema"] == nil {
		t.Errorf("custom tool lost its own fields in the override snapshot: %v", custom)
	}
	// The base agent resource is untouched by overrides.
	_, base := s.do(http.MethodGet, "/v1/agents/"+agentID, nil)
	if base["system"] != "v2 system" {
		t.Errorf("base agent mutated by overrides: %v", base["system"])
	}

	// A skills override is capped at 500 like the agent's own list.
	many := make([]any, 501)
	for i := range many {
		many[i] = map[string]any{"type": "custom", "skill_id": fmt.Sprintf("skill_%022d", i)}
	}
	status, obj := s.do(http.MethodPost, "/v1/sessions", map[string]any{
		"agent":          map[string]any{"type": "agent_with_overrides", "id": agentID, "skills": many},
		"environment_id": envID,
	})
	wantErr(t, status, obj, http.StatusBadRequest, "invalid_request_error")

	// system:null explicitly clears the system prompt (SDK-documented).
	cleared := createSession(t, s, map[string]any{
		"agent":          map[string]any{"type": "agent_with_overrides", "id": agentID, "system": nil},
		"environment_id": envID,
	})
	if a, _ := cleared["agent"].(map[string]any); a["system"] != "" {
		t.Errorf("system:null override should clear, got %v", a["system"])
	}
}

func TestSessionCreateValidation(t *testing.T) {
	s := newTestServer(t)
	agentID, envID := fixture(t, s)

	// Archived referents are rejected.
	archAgent := createAgent(t, s, map[string]any{"name": "aa", "model": "m"})
	s.do(http.MethodPost, "/v1/agents/"+archAgent["id"].(string)+"/archive", nil)
	archEnv := createEnvironment(t, s, map[string]any{"name": "ae"})
	s.do(http.MethodPost, "/v1/environments/"+archEnv["id"].(string)+"/archive", nil)

	for name, tc := range map[string]struct {
		body       any
		wantStatus int
		wantType   string
	}{
		"missing environment":  {map[string]any{"agent": agentID}, 400, "invalid_request_error"},
		"unknown agent":        {map[string]any{"agent": "agent_missing", "environment_id": envID}, 404, "not_found_error"},
		"unknown agent object": {map[string]any{"agent": map[string]any{"type": "agent", "id": "agent_missing"}, "environment_id": envID}, 404, "not_found_error"},
		"unknown version":      {map[string]any{"agent": map[string]any{"type": "agent", "id": agentID, "version": 99}, "environment_id": envID}, 404, "not_found_error"},
		"bad agent union type": {map[string]any{"agent": map[string]any{"type": "wizard", "id": agentID}, "environment_id": envID}, 400, "invalid_request_error"},
		"unknown environment":  {map[string]any{"agent": agentID, "environment_id": "env_missing"}, 404, "not_found_error"},
		"archived environment": {map[string]any{"agent": agentID, "environment_id": archEnv["id"]}, 400, "invalid_request_error"},
		"github resource missing token": {map[string]any{"agent": agentID, "environment_id": envID,
			"resources": []any{map[string]any{"type": "github_repository", "url": "https://github.com/x/y"}}}, 400, "invalid_request_error"},
		"unknown memory store": {map[string]any{"agent": agentID, "environment_id": envID,
			"resources": []any{map[string]any{"type": "memory_store", "memory_store_id": "memstore_" + strings.Repeat("0", 23) + "1"}}}, 404, "not_found_error"},
		"unknown vault": {map[string]any{"agent": agentID, "environment_id": envID,
			"vault_ids": []any{"vlt_missing0000000000000000"}}, 400, "invalid_request_error"},
		"malformed vault id": {map[string]any{"agent": agentID, "environment_id": envID,
			"vault_ids": []any{"env_wrongprefix"}}, 400, "invalid_request_error"},
		"malformed json": {`{"agent": `, 400, "invalid_request_error"},
	} {
		status, body := s.do(http.MethodPost, "/v1/sessions", tc.body)
		if status != tc.wantStatus {
			t.Errorf("%s: status %d, want %d (%v)", name, status, tc.wantStatus, body)
			continue
		}
		wantErr(t, status, body, tc.wantStatus, tc.wantType)
	}

	// The refusals the reference was recorded wording, in its words whole
	// (#540), on ids this server minted.
	ghostEnv := domain.NewID(domain.PrefixEnvironment).String()
	archAgentID := archAgent["id"].(string)
	for name, tc := range map[string]struct {
		body       any
		wantStatus int
		wantType   string
		wantMsg    string
	}{
		// 2026-09-05 batch8 `item1.create.session-foreign-env.no-agent-field`.
		"missing agent": {map[string]any{"environment_id": envID}, 400, "invalid_request_error",
			"agent: value is required"},
		// 2026-09-05 batch8 `probe.session.selector-enum`, and the
		// agent-object probes beside it.
		"agent object without a type": {map[string]any{"agent": map[string]any{"id": agentID}, "environment_id": envID},
			400, "invalid_request_error", "Failed to parse request: agent.selector.type: Field required"},
		// 2026-09-03 batch2 `sess.create.mcp-initial-events`: its agent object
		// carried agent_id and no id, so the type is judged first.
		"agent object of an unknown type": {map[string]any{"agent": map[string]any{"agent_id": agentID, "type": "agent_id"}, "environment_id": envID},
			400, "invalid_request_error", `Failed to parse request: agent.selector.type: "agent_id" is not a valid value`},
		"bad agent union type": {map[string]any{"agent": map[string]any{"type": "wizard", "id": agentID}, "environment_id": envID},
			400, "invalid_request_error", `Failed to parse request: agent.selector.type: "wizard" is not a valid value`},
		// 2026-09-05 batch8 `item1.create.session-absent-env` and
		// `item1.create.session-foreign-env` (single-tenant here: absent).
		"absent environment": {map[string]any{"agent": agentID, "environment_id": ghostEnv},
			404, "not_found_error", "Environment " + ghostEnv + " not found."},
		// 2026-09-02 batch2 `session.create.archived-agent`.
		"archived agent": {map[string]any{"agent": archAgentID, "environment_id": envID},
			400, "invalid_request_error", "agent " + archAgentID + " is archived and cannot be used to create a session"},
	} {
		status, body := s.do(http.MethodPost, "/v1/sessions", tc.body)
		if status != tc.wantStatus {
			t.Errorf("%s: status %d, want %d (%v)", name, status, tc.wantStatus, body)
			continue
		}
		wantErrMsg(t, status, body, tc.wantStatus, tc.wantType, tc.wantMsg)
	}
}

func TestSessionGetAcceptsAltSessionPrefix(t *testing.T) {
	s := newTestServer(t)
	agentID, envID := fixture(t, s)
	created := createSession(t, s, map[string]any{"agent": agentID, "environment_id": envID, "title": "alt"})
	id := created["id"].(string)

	// The wire accepts session_… as an alternate spelling of sesn_….
	alt := "session_" + strings.TrimPrefix(id, "sesn_")
	status, got := s.do(http.MethodGet, "/v1/sessions/"+alt, nil)
	if status != http.StatusOK || got["id"] != id {
		t.Fatalf("get with session_ prefix: %d %v", status, got)
	}

	// A malformed id is the 404 an absent one gets, in the same words
	// (2026-09-05 batch3 `rec84.session.get.after-delete`, #540).
	status, body := s.do(http.MethodGet, "/v1/sessions/sesn_missing", nil)
	wantErrMsg(t, status, body, http.StatusNotFound, "not_found_error", "Session not found: sesn_missing")
}

func TestSessionUpdate(t *testing.T) {
	s := newTestServer(t)
	agentID, envID := fixture(t, s)
	created := createSession(t, s, map[string]any{
		"agent": agentID, "environment_id": envID,
		"metadata": map[string]any{"keep": "1", "drop": "2"},
	})
	id := created["id"].(string)

	// The pair a session means to use: a server and the mcp_toolset that offers
	// its tools.
	tools := []any{
		map[string]any{"type": "agent_toolset_20260401"},
		map[string]any{"type": "mcp_toolset", "mcp_server_name": "docs"},
	}
	mcp := []any{map[string]any{"type": "url", "name": "docs", "url": "https://mcp.example.com"}}
	// tools belongs under agent (2026-11-01-cloud-read-range, setup 7).
	status, refused := s.uncachedSessionRefusal(http.MethodPost, "/v1/sessions/"+id, map[string]any{"tools": tools})
	wantErrMsg(t, status, refused, http.StatusBadRequest, "invalid_request_error", `Failed to parse request body: unknown field "tools"`)
	status, updated := s.do(http.MethodPost, "/v1/sessions/"+id, map[string]any{
		"title":    "titled",
		"metadata": map[string]any{"drop": nil, "new": "3"},
		"agent":    map[string]any{"tools": tools, "mcp_servers": mcp},
	})
	if status != http.StatusOK {
		t.Fatalf("update: %d %v", status, updated)
	}
	if updated["title"] != "titled" {
		t.Errorf("title = %v", updated["title"])
	}
	if md, _ := updated["metadata"].(map[string]any); !reflect.DeepEqual(md, map[string]any{"keep": "1", "new": "3"}) {
		t.Errorf("metadata = %v", updated["metadata"])
	}
	a, _ := updated["agent"].(map[string]any)
	if got := toolTypes(t, a["tools"]); !reflect.DeepEqual(got,
		[]string{"agent_toolset_20260401", "mcp_toolset"}) {
		t.Errorf("agent.tools = %v", a["tools"])
	}
	// mcp_server_name is the field the brain's MCP expansion reads to pick a
	// server, and materialization rebuilds the entry around it, so the patched
	// snapshot is asserted to still carry it rather than only its type.
	if mcp, _ := a["tools"].([]any)[1].(map[string]any); mcp["mcp_server_name"] != "docs" {
		t.Errorf("patched mcp_toolset lost mcp_server_name: %v", mcp)
	}
	if !reflect.DeepEqual(jsonNorm(t, a["mcp_servers"]), jsonNorm(t, mcp)) {
		t.Errorf("agent.mcp_servers = %v", a["mcp_servers"])
	}
	// The rest of the snapshot is untouched.
	if a["system"] != "base system" || a["version"] != float64(1) {
		t.Errorf("snapshot fields changed: %v", a)
	}

	// vault_ids on update matches the reference server: not yet supported. Any
	// presence is rejected — an array or an explicit null.
	status, body := s.do(http.MethodPost, "/v1/sessions/"+id, map[string]any{"vault_ids": []any{"vlt_x"}})
	wantErr(t, status, body, http.StatusBadRequest, "invalid_request_error")
	status, body = s.do(http.MethodPost, "/v1/sessions/"+id, map[string]any{"vault_ids": nil})
	wantErr(t, status, body, http.StatusBadRequest, "invalid_request_error")

	// Only tools/mcp_servers are updatable inside agent.
	status, body = s.do(http.MethodPost, "/v1/sessions/"+id, map[string]any{"agent": map[string]any{"system": "sneaky"}})
	wantErr(t, status, body, http.StatusBadRequest, "invalid_request_error")

	status, body = s.do(http.MethodPost, "/v1/sessions/sesn_missing", map[string]any{"title": "x"})
	wantErr(t, status, body, http.StatusNotFound, "not_found_error")
}

func TestSessionListFiltersAndBidirectionalPagination(t *testing.T) {
	s := newTestServer(t)
	agentID, envID := fixture(t, s)
	other := createAgent(t, s, map[string]any{"name": "other", "model": "m"})
	otherID := other["id"].(string)

	var ids []string
	for i := 0; i < 3; i++ {
		res := createSession(t, s, map[string]any{"agent": agentID, "environment_id": envID})
		ids = append(ids, res["id"].(string))
	}
	stampCreatedAt(t, s, "sessions", ids...)
	createSession(t, s, map[string]any{"agent": otherID, "environment_id": envID})

	// agent_id filter.
	status, list := s.do(http.MethodGet, "/v1/sessions?agent_id="+agentID, nil)
	if status != http.StatusOK || len(listData(t, list)) != 3 {
		t.Errorf("agent_id filter: %d %v", status, list)
	}
	// agent_version filter (all fixture sessions pin version 1).
	status, list = s.do(http.MethodGet, "/v1/sessions?agent_id="+agentID+"&agent_version=2", nil)
	if status != http.StatusOK || len(listData(t, list)) != 0 {
		t.Errorf("agent_version filter: %d %v", status, list)
	}
	// statuses[] filter, bracket style as the SDK sends it.
	status, list = s.do(http.MethodGet, "/v1/sessions?statuses[]=idle&statuses[]=running", nil)
	if status != http.StatusOK || len(listData(t, list)) != 4 {
		t.Errorf("statuses filter: %d %v", status, list)
	}
	status, list = s.do(http.MethodGet, "/v1/sessions?statuses[]=terminated", nil)
	if status != http.StatusOK || len(listData(t, list)) != 0 {
		t.Errorf("terminated filter: %d %v", status, list)
	}
	status, body := s.do(http.MethodGet, "/v1/sessions?statuses[]=zombie", nil)
	wantErr(t, status, body, http.StatusBadRequest, "invalid_request_error")

	// A shape-valid deployment_id no deployment holds filters to the published
	// empty page (the real filter's own tests live in deploymentruns_test.go).
	status, list = s.do(http.MethodGet, "/v1/sessions?deployment_id=depl_x", nil)
	if status != http.StatusOK || len(listData(t, list)) != 0 {
		t.Errorf("deployment_id: %d %v", status, list)
	}

	// Bidirectional pagination, default order desc.
	status, page1 := s.do(http.MethodGet, "/v1/sessions?agent_id="+agentID+"&limit=2", nil)
	if status != http.StatusOK {
		t.Fatalf("page 1: %d", status)
	}
	d1 := listData(t, page1)
	if len(d1) != 2 || d1[0]["id"] != ids[2] || d1[1]["id"] != ids[1] {
		t.Errorf("page 1 = %v, want newest first", d1)
	}
	wantNoFields(t, page1, "prev_page")
	status, page2 := s.do(http.MethodGet, "/v1/sessions?agent_id="+agentID+"&limit=2&page="+wantCursor(t, page1), nil)
	if status != http.StatusOK {
		t.Fatalf("page 2: %d", status)
	}
	d2 := listData(t, page2)
	if len(d2) != 1 || d2[0]["id"] != ids[0] {
		t.Errorf("page 2 = %v", d2)
	}
	if prev, _ := page2["prev_page"].(string); prev == "" {
		t.Errorf("page 2 prev_page = %v, want a cursor", page2["prev_page"])
	}

	// Following prev_page from page 2 returns exactly page 1 again.
	prev, _ := page2["prev_page"].(string)
	status, back := s.do(http.MethodGet, "/v1/sessions?agent_id="+agentID+"&limit=2&page="+prev, nil)
	if status != http.StatusOK {
		t.Fatalf("prev page: %d", status)
	}
	db := listData(t, back)
	if len(db) != 2 || db[0]["id"] != ids[2] || db[1]["id"] != ids[1] {
		t.Errorf("prev page = %v, want page 1 content", db)
	}
	// Walking backwards from page 2 there is nothing before page 1, and the
	// forward cursor must lead back to page 2.
	wantNoFields(t, back, "prev_page")
	next2, _ := back["next_page"].(string)
	if next2 == "" {
		t.Fatalf("next_page after backwards walk missing: %v", back)
	}
	status, fwd := s.do(http.MethodGet, "/v1/sessions?agent_id="+agentID+"&limit=2&page="+next2, nil)
	if status != http.StatusOK || listData(t, fwd)[0]["id"] != ids[0] {
		t.Errorf("forward after backwards walk: %d %v", status, fwd)
	}

	// order=asc flips it.
	status, list = s.do(http.MethodGet, "/v1/sessions?agent_id="+agentID+"&order=asc&limit=1", nil)
	if status != http.StatusOK || listData(t, list)[0]["id"] != ids[0] {
		t.Errorf("order=asc: %d %v", status, list)
	}
	status, body = s.do(http.MethodGet, "/v1/sessions?order=sideways", nil)
	wantErr(t, status, body, http.StatusBadRequest, "invalid_request_error")
}

func (s *tserver) uncachedSessionRefusal(method, path string, body any) (int, map[string]any) {
	s.t.Helper()
	res := s.doRaw(method, path, body, map[string]string{"x-api-key": s.managementKey()})
	checkRefusalHeaders(s.t, res, "", "no-store")
	return s.decode(res)
}

func TestSessionArchiveAndDelete(t *testing.T) {
	s := newTestServer(t)
	agentID, envID := fixture(t, s)
	sess := createSession(t, s, map[string]any{"agent": agentID, "environment_id": envID})
	id := sess["id"].(string)

	status, archived := s.do(http.MethodPost, "/v1/sessions/"+id+"/archive", nil)
	if status != http.StatusOK {
		t.Fatalf("archive: %d %v", status, archived)
	}
	if ts, _ := archived["archived_at"].(string); ts == "" {
		t.Fatalf("archived_at = %v", archived["archived_at"])
	}
	_, list := s.do(http.MethodGet, "/v1/sessions", nil)
	if entries := listData(t, list); len(entries) != 0 {
		t.Errorf("default list shows archived session: %v", entries)
	}
	_, list = s.do(http.MethodGet, "/v1/sessions?include_archived=true", nil)
	if entries := listData(t, list); len(entries) != 1 {
		t.Errorf("include_archived = %v", entries)
	}

	status, deleted := s.do(http.MethodDelete, "/v1/sessions/"+id, nil)
	if status != http.StatusOK {
		t.Fatalf("delete: %d %v", status, deleted)
	}
	if deleted["id"] != id || deleted["type"] != "session_deleted" {
		t.Errorf("delete response = %v", deleted)
	}
	// The reference's words for a deleted session's GET (2026-09-05 batch3
	// `rec84.session.get.after-delete`, #540).
	status, body := s.uncachedSessionRefusal(http.MethodGet, "/v1/sessions/"+id, nil)
	wantErrMsg(t, status, body, http.StatusNotFound, "not_found_error", "Session not found: "+id)
	status, body = s.do(http.MethodDelete, "/v1/sessions/sesn_missing", nil)
	wantErr(t, status, body, http.StatusNotFound, "not_found_error")
}

// A deleted session's workspace checkpoint goes with the record, by the same
// route as its deliverables: enqueued in the deleting transaction and removed
// by the sweeper (plan 50). It used to be a best-effort delete on the request
// path, excused by the reaper's deleted tier being a second remover — but a
// reap pass visits only what provider.Owned() still returns, so a session whose
// sandbox the idle tier already destroyed had no second remover at all (#320).
func TestDeleteSessionRemovesCheckpointBlob(t *testing.T) {
	s := newTestServer(t)
	agentID, envID := fixture(t, s)
	sess := createSession(t, s, map[string]any{"agent": agentID, "environment_id": envID})
	id := sess["id"].(string)
	ctx := context.Background()
	key := blob.SessionCheckpointKey(id)
	if err := s.blobs.Put(ctx, key, strings.NewReader("tar"), 3, "application/gzip"); err != nil {
		t.Fatalf("put checkpoint: %v", err)
	}
	if _, err := s.pool.Exec(ctx,
		`INSERT INTO session_checkpoints (session_id, blob_key, state) VALUES ($1, $2, 'ready')`,
		id, key); err != nil {
		t.Fatalf("seed marker: %v", err)
	}
	if status, body := s.do(http.MethodDelete, "/v1/sessions/"+id, nil); status != http.StatusOK {
		t.Fatalf("delete: %d %v", status, body)
	}
	// The bytes are owed by the delete and paid by the sweeper, so the rung
	// runs one rather than waiting for whichever replica gets there first.
	startSweeper(t, s, s.blobs).Wake()
	awaitDrained(t, s.pool, "the delete's enqueued checkpoint")
	if _, _, err := s.blobs.Get(ctx, key); !errors.Is(err, blob.ErrNotFound) {
		t.Errorf("checkpoint after delete: %v, want ErrNotFound", err)
	}
	// The marker row dies inside the deleting transaction — the reaper can
	// never own it, because a session whose sandbox was already idle-reaped
	// never reappears in Owned (found by plan 24's acceptance run).
	var markers int
	if err := s.pool.QueryRow(ctx,
		`SELECT count(*) FROM session_checkpoints WHERE session_id = $1`, id).Scan(&markers); err != nil {
		t.Fatal(err)
	}
	if markers != 0 {
		t.Error("the deleting transaction left the checkpoint marker row")
	}
	// The tombstone rides the deleting transaction — it is the reaper's
	// deleted-tier evidence, and its recorded kind is what keeps the tier
	// cloud-only (plan 24).
	var deadKind string
	if err := s.pool.QueryRow(ctx,
		`SELECT environment_kind FROM deleted_sessions WHERE id = $1`, id).Scan(&deadKind); err != nil {
		t.Fatalf("deleted session left no tombstone: %v", err)
	}
	if deadKind != "cloud" {
		t.Errorf("tombstone environment_kind = %q, want cloud", deadKind)
	}
}

// TestDeleteSessionRemovesTheFilesItProduced pins the reference's rule for
// which files a session delete takes with it: "Files you uploaded through the
// Files API are also unaffected, but files the session itself produced are
// scoped to it and are permanently deleted along with its filesystem"
// (platform.claude.com, Session operations → Deleting a session).
//
// Session-produced is exactly scope_type='session' here: internal/executor's
// harvest is the only writer of those rows, a plain upload writes neither scope
// column, and a dream's files carry dream_id instead — three inserts that do not
// overlap, and no production UPDATE moves a row between them.
//
// The rows that can share a filename do, on purpose. Scoped rows are unique per
// (scope_id, filename) and a plain upload is free to repeat a name, so a cleanup
// that keyed on the name rather than the scope would take the wrong rows and
// this would catch it.
//
// The fourth row is one nothing writes: a non-session scope carrying this
// session's id. It is here because `scope_type` is otherwise an unpinned clause
// — dropping it from the delete changes no behavior today, since no writer pairs
// a scope_id with another type, so nothing would fail. It is deliberately not a
// prediction of docs/plan/42's workspace-scoped upload path, which would put
// workspace ids in that column rather than session ids; it is the minimal row
// that makes the clause load-bearing. 0036 now pairs the two columns, so this
// row must carry both to be writable at all — but the type's value is still
// unpinned, deliberately, since plan 42 means to widen it, which is exactly why
// the clause is worth keeping.
func TestDeleteSessionRemovesTheFilesItProduced(t *testing.T) {
	s := newTestServer(t)
	agentID, envID := fixture(t, s)
	doomed := createSession(t, s, map[string]any{"agent": agentID, "environment_id": envID})["id"].(string)
	bystander := createSession(t, s, map[string]any{"agent": agentID, "environment_id": envID})["id"].(string)
	ctx := context.Background()

	// The column lists are the producers': internal/executor/harvest.go writes
	// the scoped shape, internal/api/files.go the unscoped one. scopeType "" is
	// a plain upload, which writes neither scope column.
	seed := func(name, scopeType, scopeID string) string {
		t.Helper()
		id := domain.NewID("file").String()
		var err error
		if scopeType == "" {
			_, err = s.pool.Exec(ctx,
				`INSERT INTO files (id, filename, mime_type, size_bytes, downloadable)
				 VALUES ($1, $2, 'text/markdown', 5, false)`, id, name)
		} else {
			_, err = s.pool.Exec(ctx,
				`INSERT INTO files (id, filename, mime_type, size_bytes, downloadable, scope_type, scope_id)
				 VALUES ($1, $2, 'text/markdown', 5, true, $3, $4)`, id, name, scopeType, scopeID)
		}
		if err != nil {
			t.Fatalf("seed a %q file row: %v", scopeType, err)
		}
		if err := s.blobs.Put(ctx, blob.FilesKey(id), strings.NewReader("bytes"), 5, "text/markdown"); err != nil {
			t.Fatalf("seed the object for %s: %v", id, err)
		}
		return id
	}
	// Two for the doomed session, so a cleanup that stops after the first row
	// fails rather than passing on a set of one.
	harvested := seed("report.md", "session", doomed)
	alsoHarvested := seed("summary.md", "session", doomed)
	bystandersHarvest := seed("report.md", "session", bystander)
	uploaded := seed("report.md", "", "")
	// A distinct name only because (scope_id, filename) is unique among scoped
	// rows and this one shares the doomed session's scope_id by design.
	otherScope := seed("notes.md", "workspace", doomed)

	// Archiving first, on the session that survives: the reference archives "while
	// preserving its history", so this is the half of the split that must not
	// delete anything. It runs before the delete so a cleanup wired to the wrong
	// verb has already done its damage by the time the survivor is checked.
	if status, body := s.do(http.MethodPost, "/v1/sessions/"+bystander+"/archive", nil); status != http.StatusOK {
		t.Fatalf("archive: %d %v", status, body)
	}
	if status, body := s.do(http.MethodDelete, "/v1/sessions/"+doomed, nil); status != http.StatusOK {
		t.Fatalf("delete: %d %v", status, body)
	}
	// The rows went with the transaction; the bytes are owed rather than gone,
	// because the request path stopped deleting objects (plan 50). Draining
	// here keeps this rung about which files a delete takes and which it leaves
	// — the question it was written for — rather than about when.
	startSweeper(t, s, s.blobs).Wake()
	awaitDrained(t, s.pool, "the delete's enqueued objects")

	rows := func(id string) int {
		t.Helper()
		var n int
		if err := s.pool.QueryRow(ctx, `SELECT count(*) FROM files WHERE id = $1`, id).Scan(&n); err != nil {
			t.Fatalf("count file %s: %v", id, err)
		}
		return n
	}
	hasObject := func(id string) bool {
		t.Helper()
		rc, _, err := s.blobs.Get(ctx, blob.FilesKey(id))
		if errors.Is(err, blob.ErrNotFound) {
			return false
		}
		if err != nil {
			t.Fatalf("get object for %s: %v", id, err)
		}
		rc.Close()
		return true
	}

	for _, gone := range []string{harvested, alsoHarvested} {
		if rows(gone) != 0 {
			t.Errorf("harvested file %s outlived the session that produced it", gone)
		}
		if hasObject(gone) {
			t.Errorf("harvested file %s lost its row but kept its bytes", gone)
		}
	}
	for _, kept := range []struct {
		what string
		id   string
	}{
		{"an archived session's harvested file", bystandersHarvest},
		{"a plain upload, which the reference leaves alone", uploaded},
		{"a file scoped to something other than a session", otherScope},
	} {
		if rows(kept.id) != 1 {
			t.Errorf("%s was deleted with the session", kept.what)
		}
		if !hasObject(kept.id) {
			t.Errorf("%s kept its row but lost its bytes", kept.what)
		}
	}
}

// TestDeleteSessionSurvivesABrokenObjectStore: a store that is down changes
// nothing about what a delete does. It used to change two things — the response
// was still a 200, but the bytes were gone for good, and the only evidence the
// delete had ever owed them was gone with it. Now the request path never asks
// the store at all: the rows go, the debt is recorded, and the outage is the
// sweeper's problem (TestASweepRemovesWhatADeleteCouldNot pays it).
//
// The session harvests a file first, deliberately. Without one the delete owes
// only a checkpoint and the rung could not tell the registry rows going from
// there being none to go.
func TestDeleteSessionSurvivesABrokenObjectStore(t *testing.T) {
	store := newRefusingStore()
	store.setRefusing(true)
	s := newTestServerWithStore(t, store)
	agentID, envID := fixture(t, s)
	sess := createSession(t, s, map[string]any{"agent": agentID, "environment_id": envID})
	id := sess["id"].(string)
	fileID := seedDeliverable(t, s, id, "report.md")

	status, body := s.do(http.MethodDelete, "/v1/sessions/"+id, nil)
	if status != http.StatusOK {
		t.Fatalf("delete with a broken object store: %d %v", status, body)
	}
	if body["id"] != id || body["type"] != "session_deleted" {
		t.Errorf("delete response = %v, want {id: %s, type: session_deleted}", body, id)
	}
	// The rows went, and they went without the store being consulted: a delete
	// that still reached for the bytes here would be back to failing, or
	// silently not failing, on someone else's outage.
	var left int
	if err := s.pool.QueryRow(context.Background(),
		`SELECT count(*) FROM files WHERE scope_id = $1`, id).Scan(&left); err != nil {
		t.Fatal(err)
	}
	if left != 0 {
		t.Errorf("a broken object store left %d registry row(s) behind", left)
	}
	if got := store.attempts(); len(got) != 0 {
		t.Errorf("the delete asked the broken store for %v; it should ask it for nothing", got)
	}
	// And the debt outlived the outage, which is the whole of #645: without the
	// row there is nothing left to say the object was ever owed.
	if !slices.Contains(pendingKeys(t, s.pool), blob.FilesKey(fileID)) {
		t.Error("the delete left no record of the deliverable's object: it is orphaned")
	}
}

// TestDeleteSessionBroadcastsAfterTheClientDisconnects: the delete commits and
// then broadcasts the terminal frames its subscribers are waiting for, the same
// pair TestSessionDeleteEndsLiveChildren pins on a delete nobody interrupts. A
// client that gives up in between must not decide what everyone else sees:
// there is no republishing these, the rows they would have been appended to
// having cascaded away with the session.
//
// Two assertions carry it, because the two kinds of frame are owed
// differently. The child's termination has no second source anywhere, so on
// the request's context it is simply absent and its arrival proves the
// publish. session.deleted does have one — the stream loop's own gone-check,
// which TestStreamDeletionBackstopViaPing covers — so its type proves nothing,
// and the shared broadcast id is what tells the publish from the stand-in.
func TestDeleteSessionBroadcastsAfterTheClientDisconnects(t *testing.T) {
	pool := newPoolWithKey(t)
	okSrv := httptest.NewServer(api.NewHandler(pool, blobtest.Mem(), nil, nil))
	t.Cleanup(okSrv.Close)
	s := &tserver{t: t, url: okSrv.URL, pool: pool}
	sid := eventsFixture(t, s)
	child := insertChild(t, s, sid, "idle")

	// The subscribers the hang-up must not reach. They watch through the
	// undisconnected server, because the middleware below cancels every
	// request it serves and would otherwise cut these two off itself.
	childStream := s.stream(t, "/v1/sessions/"+sid+"/threads/"+child+"/stream")
	sessionStream := s.stream(t, "/v1/sessions/"+sid+"/events/stream")

	// The seam stops the handler in the one window that matters — after the
	// commit, before the broadcasts — so the disconnect lands there and not,
	// as any timing-based cancel would, on either side of it.
	held, resume := make(chan struct{}), make(chan struct{})
	t.Cleanup(api.SetDeleteSessionAfterCommitHookForTest(func() {
		close(held)
		<-resume
	}))

	// The disconnect stands in for the client or proxy going away, as the skill
	// delete's own hang-up test does: it cancels the very context the handler
	// runs on, and reports back so the broadcasts resume only once it truly is
	// cancelled.
	disconnect, cancelled := make(chan struct{}), make(chan struct{})
	inner := api.NewHandler(pool, blobtest.Mem(), nil, nil)
	gateSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithCancel(r.Context())
		defer cancel()
		go func() {
			<-disconnect
			cancel()
			close(cancelled)
		}()
		inner.ServeHTTP(w, r.WithContext(ctx))
	}))
	t.Cleanup(gateSrv.Close)

	// The status rides a defer so that do's own t.Fatalf, which unwinds this
	// goroutine rather than the test's, still reports rather than stranding the
	// receives below on a value nobody will send.
	done := make(chan int, 1)
	go func() {
		status := 0
		defer func() { done <- status }()
		gated := &tserver{t: t, url: gateSrv.URL, pool: pool}
		status, _ = gated.do(http.MethodDelete, "/v1/sessions/"+sid, nil)
	}()
	// A delete that answered without reaching the seam never committed, so the
	// window this test is about did not happen — say so rather than blocking on
	// a hook that will not fire now. The disconnect still closes, so the
	// middleware's goroutine ends with the test instead of outliving it.
	select {
	case <-held:
	case status := <-done:
		close(disconnect)
		t.Fatalf("delete = %d without reaching the post-commit seam", status)
	}
	close(disconnect)
	<-cancelled
	close(resume)
	if status := <-done; status != http.StatusOK {
		t.Fatalf("delete = %d, want 200", status)
	}

	deleted := map[string]string{}
	for name, st := range map[string]*sseStream{"child": childStream, "session": sessionStream} {
		f := st.next(t)
		if f.name != "session.thread_status_terminated" || f.data["session_thread_id"] != child {
			t.Errorf("%s stream first frame = %s %v, want the live child's termination: "+
				"the broadcast followed the disconnecting client out", name, f.name, f.data)
		}
		f = st.next(t)
		if f.name != "session.deleted" {
			t.Errorf("%s stream second frame = %s, want session.deleted", name, f.name)
			continue
		}
		deleted[name], _ = f.data["id"].(string)
	}
	// One broadcast carries one id to both streams. The gone-check backstop
	// mints a fresh id per stream, so it cannot forge this: two ids that differ
	// say each stream synthesized its own terminator and the third publish
	// never landed — which the frame's type alone cannot tell you, and which a
	// setup slow enough to reach a ping tick would otherwise let pass.
	if a, b := deleted["child"], deleted["session"]; a == "" || a != b {
		t.Errorf("session.deleted ids = %q (child) and %q (session), want one shared "+
			"broadcast id rather than a terminator each stream made for itself", a, b)
	}
}

// #710: the reference reports an archived session `terminated`, and no
// settlement here produces that value, so the status is projected at read time
// and the column keeps whatever the fold last left. Three controls stand around
// the archived session, because the projection is only right if it is a
// rendering: a live session keeps its own status, an archive out of
// `rescheduling` reads `terminated` just the same, and a stored `terminated`
// — the status #577 would produce — is surfaced rather than masked.
func TestAnArchivedSessionReadsTerminated(t *testing.T) {
	s := newTestServer(t)
	agentID, envID := fixture(t, s)
	newSession := func() string {
		t.Helper()
		sess := createSession(t, s, map[string]any{"agent": agentID, "environment_id": envID})
		if sess["status"] != "idle" {
			t.Fatalf("a fresh session reads %v, want idle", sess["status"])
		}
		return sess["id"].(string)
	}
	setStatus := func(id, status string) {
		t.Helper()
		if _, err := s.pool.Exec(context.Background(),
			`UPDATE sessions SET status = $2 WHERE id = $1`, id, status); err != nil {
			t.Fatal(err)
		}
	}
	storedStatus := func(id string) string {
		t.Helper()
		var got string
		if err := s.pool.QueryRow(context.Background(),
			`SELECT status FROM sessions WHERE id = $1`, id).Scan(&got); err != nil {
			t.Fatal(err)
		}
		return got
	}
	archive := func(id string) map[string]any {
		t.Helper()
		code, body := s.do(http.MethodPost, "/v1/sessions/"+id+"/archive", nil)
		if code != http.StatusOK {
			t.Fatalf("archiving %s = %d, want 200: %v", id, code, body)
		}
		return body
	}
	listIDs := func(query string) []string {
		t.Helper()
		_, body := s.do(http.MethodGet, "/v1/sessions?"+query, nil)
		out := []string{}
		for _, e := range listData(t, body) {
			out = append(out, e["id"].(string))
		}
		slices.Sort(out)
		return out
	}
	want := func(ids ...string) []string {
		slices.Sort(ids)
		return ids
	}

	// requireNotRunning refuses only `running`, so archiving out of
	// `rescheduling` is reachable; a stored `terminated` has no producer yet.
	id, live, resch, term := newSession(), newSession(), newSession(), newSession()
	setStatus(resch, "rescheduling")
	setStatus(term, "terminated")

	if got := archive(id)["status"]; got != "terminated" {
		t.Errorf("the archive response reads %v, want terminated", got)
	}
	_, got := s.do(http.MethodGet, "/v1/sessions/"+id, nil)
	if got["status"] != "terminated" {
		t.Errorf("GET after the archive reads %v, want terminated", got["status"])
	}
	if s := storedStatus(id); s != "idle" {
		t.Errorf("stored status = %q, want the idle the fold left", s)
	}

	// The projection does not depend on what the column held.
	if got := archive(resch)["status"]; got != "terminated" {
		t.Errorf("an archived rescheduling session reads %v, want terminated", got)
	}
	if s := storedStatus(resch); s != "rescheduling" {
		t.Errorf("stored status = %q, want the rescheduling the fold left", s)
	}

	// The filter selects rows before any of them is rendered, so it has to
	// agree with the projection on every one of them.
	if got, w := listIDs("include_archived=true&statuses[]=terminated"), want(id, resch, term); !slices.Equal(got, w) {
		t.Errorf("statuses[]=terminated with include_archived = %v, want %v", got, w)
	}
	if got, w := listIDs("include_archived=true&statuses[]=idle"), want(live); !slices.Equal(got, w) {
		t.Errorf("statuses[]=idle with include_archived = %v, want only the live session %v", got, w)
	}
	if got := listIDs("include_archived=true&statuses[]=rescheduling"); len(got) != 0 {
		t.Errorf("statuses[]=rescheduling returned a session the wire reads terminated: %v", got)
	}
	// The archived sessions read `terminated` and still stay out of the
	// default listing, which drops them by archive rather than by status: only
	// the stored one is named there.
	if got, w := listIDs("statuses[]=terminated"), want(term); !slices.Equal(got, w) {
		t.Errorf("the default listing's statuses[]=terminated = %v, want only the stored one %v", got, w)
	}
}

// #574: the reference's default `GET /v1/sessions` hides a `terminated` session
// as well as an archived one. The sweep that recorded it, and what is inferred
// rather than recorded, are in listSessions' own comment; what this pins is the
// shape — hidden by default, returned when `statuses[]` names it, and always
// reachable by id.
func TestTerminatedIsHiddenFromTheDefaultListing(t *testing.T) {
	s := newTestServer(t)
	agentID, envID := fixture(t, s)
	newSession := func() string {
		t.Helper()
		sess := createSession(t, s, map[string]any{"agent": agentID, "environment_id": envID})
		return sess["id"].(string)
	}
	listIDs := func(query string) []string {
		t.Helper()
		_, body := s.do(http.MethodGet, "/v1/sessions?"+query, nil)
		out := []string{}
		for _, e := range listData(t, body) {
			out = append(out, e["id"].(string))
		}
		slices.Sort(out)
		return out
	}

	want := func(ids ...string) []string {
		slices.Sort(ids)
		return ids
	}
	terminate := func(id string) {
		t.Helper()
		if _, err := s.pool.Exec(context.Background(),
			`UPDATE sessions SET status = 'terminated' WHERE id = $1`, id); err != nil {
			t.Fatal(err)
		}
	}

	live, term := newSession(), newSession()
	terminate(term)

	// Both are unarchived, so what hides one of them is its status.
	if got, w := listIDs(""), want(live); !slices.Equal(got, w) {
		t.Errorf("the default listing = %v, want only the live session %v", got, w)
	}
	// An explicit statuses[] replaces that restriction rather than being
	// narrowed by it — which is the half of #574 the sweep never probed.
	if got, w := listIDs("statuses[]=terminated"), want(term); !slices.Equal(got, w) {
		t.Errorf("statuses[]=terminated = %v, want the terminated session %v", got, w)
	}
	// Naming another status still does not surface it.
	if got, w := listIDs("statuses[]=idle"), want(live); !slices.Equal(got, w) {
		t.Errorf("statuses[]=idle = %v, want only the live session %v", got, w)
	}
	// include_archived widens the scope on its own, with no filter at all.
	if got, w := listIDs("include_archived=true"), want(live, term); !slices.Equal(got, w) {
		t.Errorf("include_archived=true = %v, want both %v", got, w)
	}
	// And the session itself is untouched.
	code, got := s.do(http.MethodGet, "/v1/sessions/"+term, nil)
	if code != http.StatusOK || got["status"] != "terminated" {
		t.Errorf("GET on the hidden session = %d %v, want 200 terminated", code, got["status"])
	}

	// The filters compose, which is what the reading above is worth: a
	// deployment whose run ended drops out of the listing that reconciles it —
	// the blind spot this issue is about — and naming the status gets it back,
	// rather than `include_archived=true` returning every archived session with
	// it.
	depl := createDeployment(t, s, deploymentBody(agentID, envID))["id"].(string)
	fired := runDeployment(t, s, depl)["session_id"].(string)
	terminate(fired)
	if got := listIDs("deployment_id=" + depl); len(got) != 0 {
		t.Errorf("the deployment's default listing = %v, want nothing once its run ended", got)
	}
	if got, w := listIDs("deployment_id="+depl+"&statuses[]=terminated"), want(fired); !slices.Equal(got, w) {
		t.Errorf("deployment_id with statuses[]=terminated = %v, want the fired session %v", got, w)
	}
}

// Plan 24 slice 1: the reference documents that a running session cannot be
// archived or deleted (an interrupt must land first). Both refusals are the
// reference's, status and words (2026-09-02 batch2 `sessT.archive.while-running`
// and `sessT.delete.while-running`, #540).
func TestRunningSessionArchiveAndDeleteRejected(t *testing.T) {
	s := newTestServer(t)
	agentID, envID := fixture(t, s)
	sess := createSession(t, s, map[string]any{"agent": agentID, "environment_id": envID})
	id := sess["id"].(string)

	if _, err := s.pool.Exec(context.Background(),
		`UPDATE sessions SET status = 'running' WHERE id = $1`, id); err != nil {
		t.Fatalf("set running: %v", err)
	}

	status, body := s.do(http.MethodPost, "/v1/sessions/"+id+"/archive", nil)
	wantErrMsg(t, status, body, http.StatusBadRequest, "invalid_request_error",
		"Session "+id+` cannot be archived while its status is "running". Only pending or idle sessions may be archived.`)
	status, body = s.do(http.MethodDelete, "/v1/sessions/"+id, nil)
	wantErrMsg(t, status, body, http.StatusBadRequest, "invalid_request_error",
		"Cannot delete session while it is running. Send an interrupt event or wait for the session to complete.")

	// Neither refusal mutated the session: still listed, still unarchived.
	status, got := s.do(http.MethodGet, "/v1/sessions/"+id, nil)
	if status != http.StatusOK {
		t.Fatalf("get after refusals: %d %v", status, got)
	}
	if got["archived_at"] != nil {
		t.Errorf("archived_at after refused archive = %v, want null", got["archived_at"])
	}

	// Once the session settles (the interrupt path's end state), both succeed.
	if _, err := s.pool.Exec(context.Background(),
		`UPDATE sessions SET status = 'idle' WHERE id = $1`, id); err != nil {
		t.Fatalf("set idle: %v", err)
	}
	status, body = s.do(http.MethodPost, "/v1/sessions/"+id+"/archive", nil)
	if status != http.StatusOK {
		t.Fatalf("archive after idle: %d %v", status, body)
	}
	status, body = s.do(http.MethodDelete, "/v1/sessions/"+id, nil)
	if status != http.StatusOK {
		t.Fatalf("delete after idle: %d %v", status, body)
	}
}

// The 2026-10-31 lifecycle recording used a separate rescheduling
// session for each operation. Deleting after archive would miss this case.
func TestReschedulingSessionArchiveAndDelete(t *testing.T) {
	s := newTestServer(t)
	agent, env := fixture(t, s)
	for _, op := range []string{"archive", "delete"} {
		t.Run(op, func(t *testing.T) {
			session := createSession(t, s, map[string]any{"agent": agent, "environment_id": env})
			id := session["id"].(string)
			path := "/v1/sessions/" + id
			if _, err := s.pool.Exec(t.Context(), `UPDATE sessions SET status = 'rescheduling' WHERE id = $1`, id); err != nil {
				t.Fatal(err)
			}
			status, before := s.do(http.MethodGet, path, nil)
			if status != http.StatusOK || before["status"] != "rescheduling" || before["archived_at"] != nil {
				t.Fatalf("before: %d %v", status, before)
			}
			if op == "delete" {
				status, body := s.do(http.MethodDelete, path, nil)
				if status != http.StatusOK || body["type"] != "session_deleted" || body["id"] != id {
					t.Fatalf("delete: %d %v", status, body)
				}
				status, body = s.do(http.MethodGet, path, nil)
				wantErr(t, status, body, http.StatusNotFound, "not_found_error")
				return
			}
			status, body := s.do(http.MethodPost, path+"/archive", nil)
			if status != http.StatusOK || body["id"] != id || body["status"] != "terminated" || body["archived_at"] == nil {
				t.Fatalf("archive: %d %v", status, body)
			}
			status, after := s.do(http.MethodGet, path, nil)
			if status != http.StatusOK || after["status"] != "terminated" || after["archived_at"] == nil || after["id"] != id {
				t.Fatalf("after archive: %d %v", status, after)
			}
		})
	}
}

// #312: what an update may change depends on the session's status, field by
// field — the rule the reference was recorded applying, not the "must be idle"
// its guide states. Running refuses an agent patch and takes title and
// metadata (2026-10-18-session-update-running); rescheduling takes all four
// (2026-10-31-mcp-listing); an unarchived terminated session refuses all four
// (2026-10-18-session-update-terminal). Each refusal is the reference's status
// and words, and changes nothing. Set each status directly to isolate the
// patch rules. TestAnInterruptLetsARefusedAgentPatchThrough covers a running
// session and acceptance.TestContextOverflowTerminatesAndReaps reaches a
// stored terminal state before exercising the separate resource routes.
func TestSessionUpdateFollowsTheSessionsStatus(t *testing.T) {
	s := newTestServer(t)
	// The toolset gives a refused patch something to change, so the comparison
	// in refuses can see one that slipped through.
	agentID, envID := readableFixture(t, s)
	inStatus := func(status string) string {
		t.Helper()
		id := createSession(t, s, map[string]any{"agent": agentID, "environment_id": envID})["id"].(string)
		if _, err := s.pool.Exec(context.Background(),
			`UPDATE sessions SET status = $2 WHERE id = $1`, id, status); err != nil {
			t.Fatalf("set %s: %v", status, err)
		}
		return id
	}
	const docsURL, movedURL = "https://mcp.example.com", "https://moved.example.com"
	server := func(url string) []any {
		return []any{map[string]any{"type": "url", "name": "docs", "url": url}}
	}
	clearTools := map[string]any{"agent": map[string]any{"tools": []any{}}}
	// The fixture declares no servers, so this patch would change nothing, and
	// the reference refuses it anyway.
	clearServers := map[string]any{"agent": map[string]any{"mcp_servers": []any{}}}
	addServer := map[string]any{"agent": map[string]any{
		"tools":       []any{map[string]any{"type": "mcp_toolset", "mcp_server_name": "docs"}},
		"mcp_servers": server(docsURL),
	}}
	agentPatches := []map[string]any{clearTools, clearServers, addServer}
	const title = "renamed"
	propertyPatches := []map[string]any{
		{"title": title},
		{"metadata": map[string]any{"probe": "accepted"}},
	}
	refuses := func(id string, patches []map[string]any, msg, cache string) {
		t.Helper()
		_, before := s.do(http.MethodGet, "/v1/sessions/"+id, nil)
		for _, p := range patches {
			res := s.doRaw(http.MethodPost, "/v1/sessions/"+id, p, map[string]string{"x-api-key": s.managementKey()})
			checkRefusalHeaders(t, res, "", cache)
			status, body := s.decode(res)
			wantErrMsg(t, status, body, http.StatusBadRequest, "invalid_request_error", msg)
		}
		_, after := s.do(http.MethodGet, "/v1/sessions/"+id, nil)
		for _, k := range []string{"agent", "title", "metadata", "updated_at"} {
			if !reflect.DeepEqual(after[k], before[k]) {
				t.Errorf("%s after refused updates = %v, want %v", k, after[k], before[k])
			}
		}
	}
	// applies sends each patch and answers the session they leave behind.
	applies := func(id string, patches []map[string]any) map[string]any {
		t.Helper()
		for _, p := range patches {
			if status, body := s.do(http.MethodPost, "/v1/sessions/"+id, p); status != http.StatusOK {
				t.Errorf("update %v: %d %v", p, status, body)
			}
		}
		_, got := s.do(http.MethodGet, "/v1/sessions/"+id, nil)
		if got["title"] != title {
			t.Errorf("title = %v, want %q", got["title"], title)
		}
		if md, _ := got["metadata"].(map[string]any); md["probe"] != "accepted" {
			t.Errorf("metadata = %v, want probe=accepted", got["metadata"])
		}
		return got
	}
	all := append(slices.Clone(agentPatches), propertyPatches...)

	const whileRunning = "Cannot update agent while session is running. Send a `user.interrupt` event first."
	running := inStatus(string(domain.SessionRunning))
	refuses(running, agentPatches, whileRunning, "no-store")
	// Past the recordings, which sent each of these fields alone: any other
	// agent value is an agent update too, refused before its own checks run, and
	// it takes the fields beside it down with it (docs/DIVERGENCES.md, the
	// session-update edges under INFERRED).
	refuses(running, []map[string]any{
		{"agent": map[string]any{}},
		{"agent": "raw"},
		{"agent": map[string]any{"system": "sneaky"}},
		{"title": title, "agent": map[string]any{"tools": []any{}}},
	}, whileRunning, "no-store")
	// JSON null is no patch at all, here as on an idle session.
	_, before := s.do(http.MethodGet, "/v1/sessions/"+running, nil)
	got := applies(running, append([]map[string]any{{"agent": nil}}, propertyPatches...))
	if !reflect.DeepEqual(got["agent"], before["agent"]) {
		t.Errorf("agent after title and metadata = %v, want %v", got["agent"], before["agent"])
	}

	for _, status := range []domain.SessionStatus{domain.SessionRescheduling, domain.SessionIdle} {
		id := inStatus(string(status))
		// Each patch is read back as it lands, because the next one overwrites
		// what it wrote, so a handler that drops one field alone cannot hide.
		for _, step := range []struct {
			patch map[string]any
			tools []string
			urls  []string
		}{
			{clearTools, nil, nil},
			{clearServers, nil, nil},
			{addServer, []string{"mcp_toolset"}, []string{docsURL}},
			{map[string]any{"agent": map[string]any{"mcp_servers": server(movedURL)}},
				[]string{"mcp_toolset"}, []string{movedURL}},
		} {
			if code, body := s.do(http.MethodPost, "/v1/sessions/"+id, step.patch); code != http.StatusOK {
				t.Fatalf("%s: update %v: %d %v", status, step.patch, code, body)
			}
			_, got := s.do(http.MethodGet, "/v1/sessions/"+id, nil)
			a, _ := got["agent"].(map[string]any)
			if types := toolTypes(t, a["tools"]); !slices.Equal(types, step.tools) {
				t.Errorf("%s: after %v agent.tools = %v, want %v", status, step.patch, types, step.tools)
			}
			var urls []string
			servers, _ := a["mcp_servers"].([]any)
			for _, srv := range servers {
				urls = append(urls, srv.(map[string]any)["url"].(string))
			}
			if !slices.Equal(urls, step.urls) {
				t.Errorf("%s: after %v server urls = %v, want %v", status, step.patch, urls, step.urls)
			}
		}
		applies(id, propertyPatches)
	}

	// Past the recordings again: a terminated session refuses a body that would
	// change nothing as well.
	const ended = "Cannot modify archived session"
	terminated := inStatus(string(domain.SessionTerminated))
	refuses(terminated, append(slices.Clone(all), map[string]any{}, map[string]any{"agent": nil}), ended, "no-store")

	// The checks that read no row answer ahead of both status refusals.
	for _, id := range []string{running, terminated} {
		refuses(id, []map[string]any{{"vault_ids": []any{}, "agent": clearTools["agent"]}},
			"vault_ids updates are not yet supported", "")
		refuses(id, []map[string]any{{"nonsense": 1, "agent": clearTools["agent"]}},
			`Failed to parse request body: unknown field "nonsense"`, "no-store")
	}

	// An archived session renders terminated, so it answers the same whatever its
	// stored status is. No recording updates one.
	archived := inStatus(string(domain.SessionIdle))
	if status, body := s.do(http.MethodPost, "/v1/sessions/"+archived+"/archive", nil); status != http.StatusOK {
		t.Fatalf("archive: %d %v", status, body)
	}
	refuses(archived, all, ended, "no-store")
	// Archiving refuses a running session, so this row is forged.
	archivedRunning := inStatus(string(domain.SessionRunning))
	if _, err := s.pool.Exec(context.Background(),
		`UPDATE sessions SET archived_at = now() WHERE id = $1`, archivedRunning); err != nil {
		t.Fatalf("archive the running row: %v", err)
	}
	refuses(archivedRunning, all, ended, "no-store")
}

// The refusal's own advice, on a session that really runs: its title still
// updates and is announced, and the interrupt it names settles the session so
// that the same patch applies (#312).
func TestAnInterruptLetsARefusedAgentPatchThrough(t *testing.T) {
	s := newTestServer(t)
	agentID, envID := readableFixture(t, s)
	created := createSession(t, s, map[string]any{"agent": agentID, "environment_id": envID,
		"initial_events": []any{userMessage("go")}})
	sid := created["id"].(string)
	if created["status"] != "running" {
		t.Fatalf("session status = %v, want running", created["status"])
	}
	clearTools := map[string]any{"agent": map[string]any{"tools": []any{}}}

	status, body := s.do(http.MethodPost, "/v1/sessions/"+sid, clearTools)
	wantErrMsg(t, status, body, http.StatusBadRequest, "invalid_request_error",
		"Cannot update agent while session is running. Send a `user.interrupt` event first.")

	if status, body := s.do(http.MethodPost, "/v1/sessions/"+sid, map[string]any{"title": "renamed"}); status != http.StatusOK {
		t.Fatalf("title while running: %d %v", status, body)
	}
	_, list := s.do(http.MethodGet, "/v1/sessions/"+sid+"/events", nil)
	announced := false
	for _, ev := range listData(t, list) {
		announced = announced || (ev["type"] == "session.updated" && ev["title"] == "renamed")
	}
	if !announced {
		t.Errorf("no session.updated carries the new title: %v", list)
	}

	sendEvents(t, s, sid, map[string]any{"type": "user.interrupt"})
	if _, got := s.do(http.MethodGet, "/v1/sessions/"+sid, nil); got["status"] != "idle" {
		t.Fatalf("status after the interrupt = %v, want idle", got["status"])
	}
	status, body = s.do(http.MethodPost, "/v1/sessions/"+sid, clearTools)
	if status != http.StatusOK {
		t.Fatalf("the refused patch after the interrupt: %d %v", status, body)
	}
	a, _ := body["agent"].(map[string]any)
	if got := toolTypes(t, a["tools"]); len(got) != 0 {
		t.Errorf("agent.tools after the patch = %v, want none", got)
	}
}

// The guard's row lock is what closes the check-then-act window: a flip to
// running committed while the archive is in flight must be observed, not
// raced past. The concurrent writer here holds the session row exclusively
// (as a confirmation dispatch flipping the session to running would), commits
// after the archive has reached the guard, and the archive must answer 400 —
// without FOR UPDATE the guard's plain SELECT reads the pre-flip snapshot,
// sails past, and the archive lands on a running session.
func TestArchiveObservesConcurrentRunningFlip(t *testing.T) {
	status, body := postDuringRunningFlip(t, "/archive", "")
	wantErr(t, status, body, http.StatusBadRequest, "invalid_request_error")
}

// The update reads the status under the same lock (#312), so an agent patch
// raced against the flip is refused rather than written onto a running session.
func TestAgentPatchObservesConcurrentRunningFlip(t *testing.T) {
	status, body := postDuringRunningFlip(t, "", `{"agent":{"tools":[]}}`)
	wantErrMsg(t, status, body, http.StatusBadRequest, "invalid_request_error",
		"Cannot update agent while session is running. Send a `user.interrupt` event first.")
}

// postDuringRunningFlip posts to the session's route plus suffix while another
// transaction holds the row with a flip to running, commits that flip once the
// request is waiting on the lock, and returns the answer.
func postDuringRunningFlip(t *testing.T, suffix, payload string) (int, map[string]any) {
	t.Helper()
	s := newTestServer(t)
	agentID, envID := fixture(t, s)
	sess := createSession(t, s, map[string]any{"agent": agentID, "environment_id": envID})
	id := sess["id"].(string)
	ctx := context.Background()

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `UPDATE sessions SET status = 'running' WHERE id = $1`, id); err != nil {
		t.Fatalf("flip to running: %v", err)
	}

	// The goroutine speaks plain net/http: tserver.do fatals on transport
	// errors, and t.Fatalf must not run outside the test goroutine — an
	// error is sent back instead, so the receives below can never hang.
	type resp struct {
		status int
		body   map[string]any
		err    error
	}
	ch := make(chan resp, 1)
	go func() {
		req, err := http.NewRequest(http.MethodPost, s.url+"/v1/sessions/"+id+suffix, strings.NewReader(payload))
		if err != nil {
			ch <- resp{err: err}
			return
		}
		req.Header.Set("x-api-key", testKey)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			ch <- resp{err: err}
			return
		}
		defer res.Body.Close()
		var body map[string]any
		if err := json.NewDecoder(res.Body).Decode(&body); err != nil {
			ch <- resp{err: err}
			return
		}
		ch <- resp{status: res.StatusCode, body: body}
	}()

	// Commit only once the guard's SELECT … FOR UPDATE is observably
	// waiting on the held row lock. A fixed sleep would leave a scheduling
	// window in which a lockless guard reads the post-commit row and
	// answers 400 for the wrong reason; a guard without FOR UPDATE never
	// waits at its SELECT, so this poll timing out is exactly how that
	// mutant fails. (The poll's own query never matches: its
	// wait_event_type is null, not Lock.)
	waitSQL := `SELECT EXISTS (
		SELECT 1 FROM pg_stat_activity
		WHERE datname = current_database()
		  AND wait_event_type = 'Lock'
		  AND query LIKE '%FROM sessions%FOR UPDATE%')`
	for deadline := time.Now().Add(10 * time.Second); ; {
		select {
		case r := <-ch:
			t.Fatalf("request answered (%d, err %v) before the running flip committed", r.status, r.err)
		default:
		}
		var waiting bool
		if err := s.pool.QueryRow(ctx, waitSQL).Scan(&waiting); err != nil {
			t.Fatalf("poll pg_stat_activity: %v", err)
		}
		if waiting {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("guard never blocked on the held session row lock")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit: %v", err)
	}
	r := <-ch
	if r.err != nil {
		t.Fatalf("request: %v", r.err)
	}
	return r.status, r.body
}

// Console session creation recordings from October 13 and 15 (repository
// inputs), October 22 and 31 (budgets) and November 7 (MCP hosts).
// Public errors inherit no-store. The Console also marks them private.
func TestSessionCreateRefusalHeaders(t *testing.T) {
	s := newTestServer(t)
	agent, env := fixture(t, s)
	before := sessionCount(t, s)
	repo := func(path string) map[string]any { return repoBody("local-test", map[string]any{"mount_path": path}) }
	input := func(repos ...any) map[string]any {
		return map[string]any{"agent": agent, "environment_id": env, "resources": repos}
	}
	declared := mcpAgent(t, s, [2]string{"unicode", "https://b%C3%BCcher.example/mcp"})
	restricted := envWith(t, s, limited([]string{"other.example"}, false))
	for name, body := range map[string]map[string]any{
		"empty":    input(repo("")),
		"escape":   input(repo("../x")),
		"overlap":  input(repo("/tmp"), repo("/workspace/tmp")),
		"nested":   input(repo("/tmp"), repo("/workspace/tmp/sub")),
		"network":  {"agent": declared, "environment_id": restricted},
		"checkout": input(repoBody("local-test", map[string]any{"checkout": "local-test-private"})),
		"budget": {"agent": agent, "environment_id": env, "budget": map[string]any{
			"type": "limit", "max_list_cost": map[string]any{"amount": "0.5", "currency": "USD"},
		}},
	} {
		t.Run(name, func(t *testing.T) {
			check := func(resp *http.Response, cache string) {
				t.Helper()
				status, obj := s.decode(resp)
				wantErr(t, status, obj, http.StatusBadRequest, "invalid_request_error")
				checkRefusalHeaders(t, resp, "", cache)
				if name == "budget" && !strings.Contains(errMessage(obj), "CNY fen") {
					t.Error("missing whole-fen requirement")
				}
				if name == "checkout" && errMessage(obj) != "checkout must be an object" {
					t.Error("unexpected checkout message")
				}
				if strings.Contains(errMessage(obj), "local-test") {
					t.Error("input credential in refusal")
				}
			}
			check(s.doRaw(http.MethodPost, "/v1/sessions", body, map[string]string{"x-api-key": s.managementKey()}), "no-store")
			check(s.doRaw(http.MethodPost, "/api/organizations/default/proxy/v1/sessions", body, s.cookieHeaders()), "no-store, private")
		})
	}
	if sessionCount(t, s) != before {
		t.Fatal("rejected create added a session")
	}
}

// Browser rows 14–16 and 18–20 in the October 31 rescheduling lifecycle
// trace reject "undefined" on these three routes. A Worker still sees
// the same 404 for malformed, missing and foreign sessions.
func TestSessionPathRefusals(t *testing.T) {
	s := newTestServer(t)
	_, env, own, _, key := storeWorker(t, s, "path-reader")
	_, _, token := pollItem(t, s, env, key)
	_, foreign, _ := selfHostedWorker(t, s, "path-other")
	workers := []map[string]string{asBearer(key), asBearer(token)}
	for _, auth := range workers {
		for _, id := range []string{strings.Replace(own, "_", "%5F", 1), "session_" + strings.TrimPrefix(own, "sesn_")} {
			resp := s.doRaw(http.MethodGet, "/v1/sessions/"+id, nil, auth)
			status, body := s.decode(resp)
			if status != http.StatusOK || body["id"] != own {
				t.Fatalf("worker session spelling: %d, %v", status, body["id"])
			}
		}
	}
	for _, tc := range []struct {
		method, suffix string
		body           any
	}{
		{"GET", "", nil},
		{"POST", "/events", map[string]any{"events": []any{userMessage("test")}}},
		{"GET", "/events/stream", nil},
	} {
		t.Run(tc.method+tc.suffix, func(t *testing.T) {
			request := func(prefix, id string, auth map[string]string) *http.Response {
				return s.doRaw(tc.method, prefix+"/v1/sessions/"+id+tc.suffix, tc.body, auth)
			}
			for _, via := range []struct {
				prefix, cache string
				auth          map[string]string
			}{
				{"", "no-store", map[string]string{"x-api-key": s.managementKey()}},
				{"/api/organizations/default/proxy", "no-store, private", s.cookieHeaders()},
			} {
				for _, id := range []string{"undefined", "agent_01abcdef", "sesn_", "sesn_bad.id"} {
					resp := request(via.prefix, id, via.auth)
					status, body := s.decode(resp)
					want := "The request was invalid"
					if tc.suffix == "/events/stream" {
						want = "Invalid session ID: " + id
					}
					wantErrMsg(t, status, body, http.StatusBadRequest, "invalid_request_error", want)
					checkRefusalHeaders(t, resp, "", via.cache)
				}
				for _, id := range []string{"sesn_01aaaaaaaaaaaaaaaaaaaaaa", "session_missing"} {
					status, body := s.decode(request(via.prefix, id, via.auth))
					wantErr(t, status, body, http.StatusNotFound, "not_found_error")
				}
			}
			for _, auth := range workers {
				for _, id := range []string{"undefined", own + "%2F", "sesn_%00", "sesn_%FF", "sesn_01aaaaaaaaaaaaaaaaaaaaaa", foreign} {
					status, body := s.decode(request("", id, auth))
					wantErr(t, status, body, http.StatusNotFound, "not_found_error")
				}
			}
		})
	}
	// The event list is a different route with no matching recording.
	status, body := s.do("GET", "/v1/sessions/undefined/events", nil)
	wantErr(t, status, body, http.StatusNotFound, "not_found_error")
}
