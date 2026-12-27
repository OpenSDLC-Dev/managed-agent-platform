package api_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/api"
	"github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
	"github.com/jackc/pgx/v5/pgxpool"
)

// agentRequiredFields is the full BetaManagedAgentsAgent wire surface; every
// field is api:"required" and must be present in every agent response.
var agentRequiredFields = []string{
	"id", "type", "name", "version", "model", "system", "description",
	"tools", "mcp_servers", "skills", "metadata", "multiagent",
	"created_at", "updated_at", "archived_at",
}

// absentAgentID is well-formed and names no agent: a malformed one is the
// reference's 400 (TestAgentPathRefusesAMalformedID), not the 404 an absent
// agent gets.
var absentAgentID = "agent_" + strings.Repeat("0", 23) + "1"

func createAgent(t *testing.T, s *tserver, body map[string]any) map[string]any {
	t.Helper()
	status, res := s.do(http.MethodPost, "/v1/agents", body)
	if status != http.StatusOK {
		t.Fatalf("create agent: status %d, body %v", status, res)
	}
	return res
}

// An agent_toolset entry is validated at create time: a malformed enable flag
// or permission_policy is a 400 here, not an agent that wedges every turn when
// the brain resolves the toolset.
func TestAgentToolsetValidatedAtCreate(t *testing.T) {
	s := newTestServer(t)
	toolset := func(cfg map[string]any) map[string]any {
		return map[string]any{"name": "a", "model": "claude-opus-4-8",
			"tools": []any{map[string]any{"type": "agent_toolset_20260401", "default_config": cfg}}}
	}
	for _, bad := range []map[string]any{
		{"permission_policy": map[string]any{"type": "allways_ask"}}, // typo
		{"permission_policy": map[string]any{"type": ""}},
		{"enabled": "yes"}, // wrong type
	} {
		if status, body := s.do(http.MethodPost, "/v1/agents", toolset(bad)); status != http.StatusBadRequest {
			t.Errorf("malformed toolset %v: status %d, want 400 (body %v)", bad, status, body)
		}
	}
	// A valid policy is accepted.
	if status, body := s.do(http.MethodPost, "/v1/agents",
		toolset(map[string]any{"permission_policy": map[string]any{"type": "always_ask"}})); status != http.StatusOK {
		t.Errorf("valid permission_policy: status %d, want 200 (body %v)", status, body)
	}
}

// A misspelled or otherwise unknown key inside an agent_toolset config is rejected
// at create with a 400 and never persisted: encoding/json would silently drop it,
// and for a typo'd permission_policy that means the tool falls back to the
// always_allow default instead of the intended gate (issue #26). The rejection
// error names the offending field so a client can find the typo.
func TestAgentToolsetRejectsUnknownField(t *testing.T) {
	s := newTestServer(t)
	misspelled := map[string]any{"name": "a", "model": "claude-opus-4-8",
		"tools": []any{map[string]any{
			"type":           "agent_toolset_20260401",
			"default_config": map[string]any{"permission_polciy": map[string]any{"type": "always_ask"}},
		}}}
	status, body := s.do(http.MethodPost, "/v1/agents", misspelled)
	wantErr(t, status, body, http.StatusBadRequest, "invalid_request_error")
	inner, _ := body["error"].(map[string]any)
	if msg, _ := inner["message"].(string); !strings.Contains(msg, "permission_polciy") {
		t.Errorf("error message %q does not name the misspelled field", msg)
	}
	// The rejected agent was not stored.
	_, list := s.do(http.MethodGet, "/v1/agents", nil)
	if entries := listData(t, list); len(entries) != 0 {
		t.Errorf("agents after rejected create = %d, want 0 (not persisted)", len(entries))
	}
}

// A client may put the per-tool `type` discriminator beside `name` (checked
// against anthropic-sdk-go v1.66.0 — betaagent.go
// BetaManagedAgentsAgentToolConfigParamsUnion) — the SDK's own generated
// example does, and `ant beta:agents create` passes `--tool` JSON through raw —
// so a create carrying it must not 400. The echo renders `type` on every
// built-in entry whether the request sent one or not, because the response
// union marks it required on all eight variants.
func TestAgentToolConfigTypeDiscriminator(t *testing.T) {
	s := newTestServer(t)
	agent := createAgent(t, s, agentBody(map[string]any{
		"tools": []any{map[string]any{
			"type": "agent_toolset_20260401",
			"configs": []any{
				map[string]any{"name": "bash", "type": "bash",
					"permission_policy": map[string]any{"type": "always_ask"}},
				map[string]any{"name": "web_fetch", "type": "web_fetch", "enabled": false},
				map[string]any{"name": "grep"}, // no discriminator sent
			},
		}},
	}))
	assertDiscriminators := func(where string, tools []any) {
		t.Helper()
		ts, _ := tools[0].(map[string]any)
		configs, _ := ts["configs"].([]any)
		if len(configs) != 3 {
			t.Fatalf("%s: configs = %v, want three entries", where, ts["configs"])
		}
		for i, c := range configs {
			entry, _ := c.(map[string]any)
			if entry["type"] == nil || entry["type"] != entry["name"] {
				t.Errorf("%s: configs[%d] = %v, want type equal to name", where, i, entry)
			}
		}
	}
	assertDiscriminators("create", agent["tools"].([]any))
	_, got := s.do(http.MethodGet, "/v1/agents/"+agent["id"].(string), nil)
	assertDiscriminators("get", got["tools"].([]any))

	// A discriminator naming a different tool than the entry it sits on is a
	// 400: the union has no variant that reads it.
	wantAgentRejected(t, s, agentBody(map[string]any{
		"tools": []any{map[string]any{"type": "agent_toolset_20260401",
			"configs": []any{map[string]any{"name": "bash", "type": "read"}}}},
	}), "configs[0].type")
}

// The configs[] refusals the reference was recorded answering on agent create
// carry its words, the path bare on create and opened by "agent." on update,
// the reference's update prefix for this layer (2026-09-12/batch1.json idx 67
// rec91.web.config.fetch-empty) (#540). Recording: managed-agents-wire-recordings
// 2026-09-02/batch2.json, the idx and probe each case names. The tools[] index
// is the entry's own, so each request puts a custom tool first.
func TestAgentToolConfigRefusalsAreTheReferences(t *testing.T) {
	s := newTestServer(t)
	id := createAgent(t, s, agentBody(nil))["id"].(string)
	for _, tc := range []struct {
		name   string
		config map[string]any
		want   string
	}{
		{"idx 131 agent.create.config-unknown-key", map[string]any{"name": "bash", "bogus": 1},
			`tools[1].configs[0].bogus: Extra inputs are not permitted for name "bash"`},
		{"idx 129 agent.create.config-type-only", map[string]any{"type": "bash"},
			`tools[1].configs[0].name: must be "bash" on a config of type "bash"`},
		{"idx 130 agent.create.config-name-type-mismatch", map[string]any{"name": "bash", "type": "grep"},
			`tools[1].configs[0].type: "grep" does not match name "bash"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tools := []any{customTool("mine"), map[string]any{"type": "agent_toolset_20260401", "configs": []any{tc.config}}}
			status, res := s.do(http.MethodPost, "/v1/agents", agentBody(map[string]any{"tools": tools}))
			wantErrMsg(t, status, res, http.StatusBadRequest, "invalid_request_error", "Failed to parse request: "+tc.want)
			wantUpdateRejected(t, s, id, map[string]any{"tools": tools}, "Failed to parse request: agent."+tc.want)
		})
	}

	// Type errors outside the recorded refusals retain the local message.
	for _, tc := range []struct{ tool, field string }{
		{"web_fetch", "allowed_domains"}, {"web_fetch", "blocked_domains"}, {"web_fetch", "max_content_tokens"},
		{"web_search", "allowed_domains"}, {"web_search", "blocked_domains"}, {"web_search", "user_location"},
	} {
		t.Run(tc.tool+"."+tc.field, func(t *testing.T) {
			config := map[string]any{"name": tc.tool, "type": tc.tool, tc.field: "example.com"}
			tools := []any{map[string]any{"type": "agent_toolset_20260401", "configs": []any{config}}}
			want := `agent_toolset_20260401: unknown field "` + tc.field + `" in configs[0]`
			status, res := s.do(http.MethodPost, "/v1/agents", agentBody(map[string]any{"tools": tools}))
			wantErrMsg(t, status, res, http.StatusBadRequest, "invalid_request_error", want)
			wantUpdateRejected(t, s, id, map[string]any{"tools": tools}, want)
		})
	}
	// Two unknown keys name the byte-order-least one, every time, as every
	// other unknown-key refusal here does.
	for range 20 {
		tools := []any{map[string]any{"type": "agent_toolset_20260401",
			"configs": []any{map[string]any{"name": "bash", "zeta": 1, "alpha": 1}}}}
		status, res := s.do(http.MethodPost, "/v1/agents", agentBody(map[string]any{"tools": tools}))
		wantErrMsg(t, status, res, http.StatusBadRequest, "invalid_request_error",
			`Failed to parse request: tools[0].configs[0].alpha: Extra inputs are not permitted for name "bash"`)
	}
}

// An MCP server's name is at most 255 characters, as the SDK documents ("1-255
// characters") and the reference was recorded answering on agent create: 255
// accepted, 257 refused in these words (managed-agents-wire-recordings
// 2026-10-22-mcp-name-ceiling/setup.json idx 5 `server255.agent.create`, idx 58
// `server256.agent.create`; #980). Every route that takes mcp_servers[] from a
// request refuses it, in the words and path that route was recorded refusing a
// custom tool name's length in (2026-10-24-tool-name-page-tokens setup.json
// idx 9, 10, 13; #987) — for the server name an inference (docs/DIVERGENCES.md).
func TestAgentMCPServerNameIsCapped(t *testing.T) {
	s := newTestServer(t)
	server := func(name string) map[string]any {
		return map[string]any{"type": "url", "name": name, "url": "https://mcp.example.com/mcp"}
	}
	maxName := strings.Repeat("s", 255)
	createAgent(t, s, agentBody(map[string]any{
		"mcp_servers": []any{server(maxName)},
		"tools":       []any{map[string]any{"type": "mcp_toolset", "mcp_server_name": maxName}},
	}))
	// The case labelled server256 has 257 characters in the saved request.
	// Check the adjacent boundary too.
	for _, n := range []int{256, 257} {
		wantAgentRejected(t, s, agentBody(map[string]any{"mcp_servers": []any{server(strings.Repeat("s", n))}}),
			"mcp_servers.0.name: maximum string length is 255")
	}
	long := server(strings.Repeat("s", 256))

	id := createAgent(t, s, agentBody(nil))["id"].(string)
	wantUpdateRejected(t, s, id, map[string]any{"mcp_servers": []any{server("docs"), long}},
		"mcp_servers.1.name: maximum string length is 255")

	agentID, envID := fixture(t, s)
	status, res := s.do(http.MethodPost, "/v1/sessions", map[string]any{"environment_id": envID, "agent": map[string]any{
		"type": "agent_with_overrides", "id": agentID, "mcp_servers": []any{long}}})
	wantErrMsg(t, status, res, http.StatusBadRequest, "invalid_request_error",
		"agent.agent_with_overrides.config.mcp_servers.0.name: must be at most 255 characters")
	sid := createSession(t, s, map[string]any{"environment_id": envID, "agent": agentID})["id"].(string)
	status, res = s.do(http.MethodPost, "/v1/sessions/"+sid, map[string]any{
		"agent": map[string]any{"mcp_servers": []any{long}}})
	wantErrMsg(t, status, res, http.StatusBadRequest, "invalid_request_error",
		"session.agent.config.mcp_servers.0.name: must be at most 255 characters")
}

// An MCP server url carrying a non-ASCII character is refused in the
// reference's words on each route that takes one, under that route's path
// (managed-agents-wire-recordings 2026-11-07-empty-tools-followup/setup.json
// idx 25 for agent create; 2026-11-07-unicode-session-alternatives/setup.json
// idx 6, 10 and 23 for agent update, a session create's override and a session
// update; #614). The same host percent-encoded is a valid URI: the reference
// accepted it and echoed it as written (the second recording's idx 16), and so
// does this platform.
func TestAnMCPServerURLWithAUnicodeHostIsRefused(t *testing.T) {
	s := newTestServer(t)
	servers := []any{map[string]any{"type": "url", "name": "unicode", "url": "https://b\u00fccher.example/mcp"}}
	tools := []any{mcpToolset("unicode")}

	status, res := s.do(http.MethodPost, "/v1/agents", agentBody(map[string]any{
		"mcp_servers": servers, "tools": tools}))
	wantErrMsg(t, status, res, http.StatusBadRequest, "invalid_request_error",
		"mcp_servers.0.url: must be a valid URI")

	id := createAgent(t, s, agentBody(nil))["id"].(string)
	wantUpdateRejected(t, s, id, map[string]any{"mcp_servers": servers, "tools": tools},
		"agent.mcp_servers.0.url: must be a valid URI")

	agentID, envID := fixture(t, s)
	status, res = s.do(http.MethodPost, "/v1/sessions", map[string]any{"environment_id": envID, "agent": map[string]any{
		"type": "agent_with_overrides", "id": agentID, "mcp_servers": servers, "tools": tools}})
	wantErrMsg(t, status, res, http.StatusBadRequest, "invalid_request_error",
		"agent.agent_with_overrides.config.mcp_servers.0.url: must be a valid URI")
	sid := createSession(t, s, map[string]any{"environment_id": envID, "agent": agentID})["id"].(string)
	status, res = s.do(http.MethodPost, "/v1/sessions/"+sid, map[string]any{
		"agent": map[string]any{"mcp_servers": servers, "tools": tools}})
	wantErrMsg(t, status, res, http.StatusBadRequest, "invalid_request_error",
		"session.agent.config.mcp_servers.0.url: must be a valid URI")

	// The captures only put the URL first. Check the inferred index and
	// refusal policy when a valid server precedes it.
	pair := map[string]any{
		"mcp_servers": []any{mcpServer("first"), servers[0]},
		"tools":       []any{mcpToolset("first"), tools[0]},
	}
	const second = "mcp_servers.1.url: must be a valid URI"
	checkPostRefusal(t, s, "/v1/agents", agentBody(pair), second, "no-store")
	checkPostRefusal(t, s, "/v1/agents/"+id, pair, "agent."+second, "no-store")
	checkPostRefusal(t, s, "/v1/sessions/"+sid, map[string]any{"agent": pair}, "session.agent.config."+second, "no-store")
	override := map[string]any{"type": "agent_with_overrides", "id": agentID, "mcp_servers": pair["mcp_servers"], "tools": pair["tools"]}
	checkPostRefusal(t, s, "/v1/sessions", map[string]any{"environment_id": envID, "agent": override},
		"agent.agent_with_overrides.config."+second, "no-store")

	// The check is on the whole url, not the host alone: an inference past the
	// recorded case, pinned so that narrowing it is a decision, not an accident.
	status, res = s.do(http.MethodPost, "/v1/agents", agentBody(map[string]any{
		"mcp_servers": []any{map[string]any{"type": "url", "name": "unicode", "url": "https://example.com/mcp/caf\u00e9"}},
		"tools":       tools}))
	wantErrMsg(t, status, res, http.StatusBadRequest, "invalid_request_error",
		"mcp_servers.0.url: must be a valid URI")

	const encoded = "https://b%C3%BCcher.example/mcp"
	created := createAgent(t, s, agentBody(map[string]any{
		"mcp_servers": []any{map[string]any{"type": "url", "name": "unicode", "url": encoded}},
		"tools":       tools}))
	if got := created["mcp_servers"].([]any)[0].(map[string]any)["url"]; got != encoded {
		t.Errorf("a percent-encoded url came back as %v, want %q as written", got, encoded)
	}
}

// A custom tool cannot take a name in the frame an MCP tool is offered under,
// refused in the reference's words: the create body has the recorded one's
// shape (managed-agents-wire-recordings 2026-09-03/batch2.json idx 57
// agent.create.mcp-name-collision; #573), whose verbatim body
// TestXShouldRetryFollowsTheRecordings sends. The update's "agent." prefix is
// the one the reference's schema layer was recorded using on update
// (agentUpdatePath).
func TestAgentCustomToolMCPPrefixIsReserved(t *testing.T) {
	s := newTestServer(t)
	impostor := customTool("mcp__deepwiki__ask_question")
	status, res := s.do(http.MethodPost, "/v1/agents", agentBody(map[string]any{
		"mcp_servers": []any{map[string]any{"type": "url", "name": "deepwiki", "url": "https://mcp.deepwiki.com/mcp"}},
		"tools":       []any{map[string]any{"type": "mcp_toolset", "mcp_server_name": "deepwiki"}, impostor},
	}))
	const want = `tools.1.custom.name: custom tool name "mcp__deepwiki__ask_question" uses reserved MCP tool prefix`
	wantErrMsg(t, status, res, http.StatusBadRequest, "invalid_request_error", want)

	id := createAgent(t, s, agentBody(nil))["id"].(string)
	wantUpdateRejected(t, s, id, map[string]any{"tools": []any{customTool("mine"), impostor}}, "agent."+want)

	// The reservation is the prefix, not a declared server's tools. Nothing
	// else is reserved: none of these is a name the composition can produce.
	wantAgentRejected(t, s, agentBody(map[string]any{"tools": []any{customTool("mcp__nowhere__x")}}),
		`tools.0.custom.name: custom tool name "mcp__nowhere__x" uses reserved MCP tool prefix`)
	for _, name := range []string{"mcp_search", "my__mcp__search", "MCP__docs__search"} {
		createAgent(t, s, agentBody(map[string]any{"tools": []any{customTool(name)}}))
	}

	// Both session routes take tools[] from the request too, so both refuse,
	// each path opened as that route was recorded opening a custom tool's name
	// (2026-10-24 tool-name-page-tokens idx 10 and 13; this refusal itself is
	// unrecorded there, docs/DIVERGENCES.md): a create's tool override and a
	// mid-session agent.tools update. The refused update leaves the session's
	// agent as it was.
	agentID, envID := fixture(t, s)
	status, res = s.do(http.MethodPost, "/v1/sessions", map[string]any{"environment_id": envID, "agent": map[string]any{
		"type": "agent_with_overrides", "id": agentID, "tools": []any{customTool("mcp__docs__search")}}})
	wantErrMsg(t, status, res, http.StatusBadRequest, "invalid_request_error",
		`agent.agent_with_overrides.config.tools.0.custom.name: custom tool name "mcp__docs__search" uses reserved MCP tool prefix`)
	sid := createSession(t, s, map[string]any{"environment_id": envID, "agent": agentID})["id"].(string)
	_, before := s.do(http.MethodGet, "/v1/sessions/"+sid, nil)
	status, res = s.do(http.MethodPost, "/v1/sessions/"+sid, map[string]any{
		"agent": map[string]any{"tools": []any{customTool("mine"), customTool("mcp__docs__fetch")}}})
	wantErrMsg(t, status, res, http.StatusBadRequest, "invalid_request_error",
		`session.agent.config.tools.1.custom.name: custom tool name "mcp__docs__fetch" uses reserved MCP tool prefix`)
	if _, after := s.do(http.MethodGet, "/v1/sessions/"+sid, nil); !reflect.DeepEqual(after["agent"], before["agent"]) {
		t.Errorf("refused update changed the session's agent: %v, was %v", after["agent"], before["agent"])
	}

	// A stored tools[] is not parsed again: an agent stored with such a name
	// before the check starts a session and takes an update that leaves its
	// tools alone, and the brain gives the custom tool the name
	// (internal/brain TestAnMCPToolLosesAContestedName).
	legacy := createAgent(t, s, agentBody(nil))["id"].(string)
	planted, err := json.Marshal([]any{customTool("mcp__docs__search")})
	if err != nil {
		t.Fatalf("marshal tools: %v", err)
	}
	if _, err := s.pool.Exec(context.Background(),
		`UPDATE agents SET spec = jsonb_set(spec, '{tools}', $1::jsonb) WHERE id = $2`,
		string(planted), legacy); err != nil {
		t.Fatalf("plant a pre-#573 spec: %v", err)
	}
	createSession(t, s, map[string]any{"environment_id": envID, "agent": legacy})
	if status, res := s.do(http.MethodPost, "/v1/agents/"+legacy, map[string]any{"version": 1, "name": "renamed"}); status != http.StatusOK {
		t.Errorf("rename of an agent stored with an mcp__ custom tool: status %d (%v), want 200", status, res)
	}
}

func TestAgentCreateMinimal(t *testing.T) {
	s := newTestServer(t)
	res := createAgent(t, s, map[string]any{"name": "helper", "model": "claude-opus-4-8"})

	wantFields(t, res, agentRequiredFields...)
	id, _ := res["id"].(string)
	if !strings.HasPrefix(id, "agent_") {
		t.Errorf("id = %q, want agent_ prefix", id)
	}
	if res["type"] != "agent" {
		t.Errorf(`type = %v, want "agent"`, res["type"])
	}
	if res["name"] != "helper" {
		t.Errorf("name = %v", res["name"])
	}
	if res["version"] != float64(1) {
		t.Errorf("version = %v, want 1", res["version"])
	}
	model, _ := res["model"].(map[string]any)
	if model == nil || model["id"] != "claude-opus-4-8" {
		t.Errorf("model = %v, want object with id", res["model"])
	}
	if model["speed"] != "standard" {
		t.Errorf("model.speed should default to standard: %v", model)
	}
	if res["system"] != "" || res["description"] != "" {
		t.Errorf("system/description should default to empty strings: %v / %v", res["system"], res["description"])
	}
	for _, k := range []string{"tools", "mcp_servers", "skills"} {
		if arr, ok := res[k].([]any); !ok || len(arr) != 0 {
			t.Errorf("%s = %v, want []", k, res[k])
		}
	}
	if md, ok := res["metadata"].(map[string]any); !ok || len(md) != 0 {
		t.Errorf("metadata = %v, want {}", res["metadata"])
	}
	if res["multiagent"] != nil {
		t.Errorf("multiagent = %v, want null", res["multiagent"])
	}
	if res["archived_at"] != nil {
		t.Errorf("archived_at = %v, want null", res["archived_at"])
	}
	for _, k := range []string{"created_at", "updated_at"} {
		ts, _ := res[k].(string)
		if _, err := time.Parse(time.RFC3339, ts); err != nil {
			t.Errorf("%s = %q is not RFC3339: %v", k, ts, err)
		}
		if !strings.HasSuffix(ts, "Z") {
			t.Errorf("%s = %q must be UTC (Z suffix), not a local offset", k, ts)
		}
	}
}

func TestAgentCreateModelObjectAndFullConfig(t *testing.T) {
	s := newTestServer(t)
	tools := []any{
		map[string]any{
			"type":           "agent_toolset_20260401",
			"default_config": map[string]any{"enabled": true, "permission_policy": map[string]any{"type": "always_allow"}},
			"configs": []any{
				map[string]any{"name": "bash", "enabled": true, "permission_policy": map[string]any{"type": "always_ask"}},
			},
		},
		map[string]any{
			"type":         "custom",
			"name":         "lookup_order",
			"description":  "Look up an order by id",
			"input_schema": map[string]any{"type": "object", "properties": map[string]any{"order_id": map[string]any{"type": "string"}}},
		},
		map[string]any{
			"type":            "mcp_toolset",
			"mcp_server_name": "docs",
		},
	}
	// Every value the client supplied comes back exactly as it was sent; only
	// the omitted ones are filled in, because both toolset kinds echo their
	// configuration resolved (plan 29 slice 1 — the rule itself is pinned by
	// TestToolsetConfigsEchoResolved). The first entry set every knob but the
	// per-tool `type` discriminator the response union requires (checked
	// against anthropic-sdk-go v1.66.0 — betaagent.go
	// BetaManagedAgentsAgentToolConfigUnion), so its echo grows one; the bare
	// mcp_toolset gains the MCP default.
	wantTools := []any{
		map[string]any{
			"type":           "agent_toolset_20260401",
			"default_config": map[string]any{"enabled": true, "permission_policy": map[string]any{"type": "always_allow"}},
			"configs": []any{
				map[string]any{"name": "bash", "type": "bash", "enabled": true,
					"permission_policy": map[string]any{"type": "always_ask"}},
			},
		},
		tools[1],
		map[string]any{
			"type":            "mcp_toolset",
			"mcp_server_name": "docs",
			"configs":         []any{},
			"default_config": map[string]any{
				"enabled": true, "permission_policy": map[string]any{"type": "always_ask"},
			},
		},
	}
	body := map[string]any{
		"name":        "full",
		"model":       map[string]any{"id": "claude-opus-4-8", "speed": "fast"},
		"system":      "be careful",
		"description": "a fully configured agent",
		"tools":       tools,
		"mcp_servers": []any{map[string]any{"type": "url", "name": "docs", "url": "https://mcp.example.com"}},
		"skills":      []any{map[string]any{"type": "anthropic", "skill_id": "alpha-notes", "version": "latest"}},
		"metadata":    map[string]any{"team": "sre"},
	}
	// An anthropic skills entry must name a skill the catalog holds
	// (checkAnthropicSkillRefs), so the operator import provisions two.
	if _, err := api.ImportAnthropicSkills(t.Context(), s.pool, s.blobs, importDirs("alpha-notes", "beta-notes"), "20260101"); err != nil {
		t.Fatalf("import the anthropic fixtures: %v", err)
	}
	res := createAgent(t, s, body)

	model, _ := res["model"].(map[string]any)
	if model["id"] != "claude-opus-4-8" || model["speed"] != "fast" {
		t.Errorf("model = %v", res["model"])
	}
	if res["system"] != "be careful" || res["description"] != "a fully configured agent" {
		t.Errorf("system/description = %v / %v", res["system"], res["description"])
	}
	if !reflect.DeepEqual(jsonNorm(t, res["tools"]), jsonNorm(t, wantTools)) {
		t.Errorf("tools did not round-trip:\ngot  %v\nwant %v", res["tools"], wantTools)
	}
	if !reflect.DeepEqual(jsonNorm(t, res["mcp_servers"]), jsonNorm(t, body["mcp_servers"])) {
		t.Errorf("mcp_servers did not round-trip: %v", res["mcp_servers"])
	}
	if !reflect.DeepEqual(jsonNorm(t, res["skills"]), jsonNorm(t, body["skills"])) {
		t.Errorf("skills did not round-trip: %v", res["skills"])
	}
	if md, _ := res["metadata"].(map[string]any); md["team"] != "sre" {
		t.Errorf("metadata = %v", res["metadata"])
	}

	// An omitted skill version is normalized to "latest": the response-side
	// skill carries a required version on the wire.
	bare := createAgent(t, s, map[string]any{
		"name": "bare-skill", "model": "m",
		"skills": []any{map[string]any{"type": "anthropic", "skill_id": "beta-notes"}},
	})
	if sk, _ := bare["skills"].([]any); len(sk) != 1 {
		t.Fatalf("skills = %v", bare["skills"])
	} else if entry, _ := sk[0].(map[string]any); entry["version"] != "latest" {
		t.Errorf(`omitted skill version = %v, want "latest"`, entry["version"])
	}

	// At most 500 skills per session (the reference's published cap); a v1
	// session resolves exactly one agent, so the cap binds at the skills list.
	many := make([]any, 501)
	for i := range many {
		many[i] = map[string]any{"type": "custom", "skill_id": fmt.Sprintf("skill_%022d", i)}
	}
	status, obj := s.do(http.MethodPost, "/v1/agents", map[string]any{
		"name": "too-many", "model": "m", "skills": many,
	})
	wantErr(t, status, obj, http.StatusBadRequest, "invalid_request_error")

	// The stored resource survives a GET unchanged.
	status, got := s.do(http.MethodGet, "/v1/agents/"+res["id"].(string), nil)
	if status != http.StatusOK {
		t.Fatalf("get: %d", status)
	}
	if !reflect.DeepEqual(jsonNorm(t, got["tools"]), jsonNorm(t, wantTools)) {
		t.Errorf("tools changed across GET: %v", got["tools"])
	}
}

// jsonNorm round-trips a value through JSON so numeric types compare equal.
func jsonNorm(t *testing.T, v any) any {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var out any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	return out
}

func TestAgentCreateValidation(t *testing.T) {
	s := newTestServer(t)
	cases := []struct {
		name string
		body any
	}{
		{"missing name", map[string]any{"model": "claude-opus-4-8"}},
		{"missing model", map[string]any{"name": "x"}},
		{"unknown tool type", map[string]any{"name": "x", "model": "m", "tools": []any{map[string]any{"type": "bogus"}}}},
		{"custom tool without name", map[string]any{"name": "x", "model": "m", "tools": []any{map[string]any{"type": "custom", "description": "d", "input_schema": map[string]any{"type": "object"}}}}},
		{"mcp_toolset without server name", map[string]any{"name": "x", "model": "m", "tools": []any{map[string]any{"type": "mcp_toolset"}}}},
		{"multiagent member missing", map[string]any{"name": "x", "model": "m", "multiagent": map[string]any{"type": "coordinator", "agents": []any{"agent_0000000000000000000000000"}}}},
		{"malformed json", `{"name": `},
		{"non-object body", `"just a string"`},
	}
	for _, tc := range cases {
		status, body := s.do(http.MethodPost, "/v1/agents", tc.body)
		if status != http.StatusBadRequest {
			t.Errorf("%s: status %d, want 400 (body %v)", tc.name, status, body)
			continue
		}
		wantErr(t, status, body, http.StatusBadRequest, "invalid_request_error")
	}
}

func TestAgentGet(t *testing.T) {
	s := newTestServer(t)
	created := createAgent(t, s, map[string]any{"name": "g", "model": "m1"})
	id := created["id"].(string)

	status, got := s.do(http.MethodGet, "/v1/agents/"+id, nil)
	if status != http.StatusOK || got["id"] != id {
		t.Fatalf("get: %d %v", status, got)
	}
	wantFields(t, got, agentRequiredFields...)

	status, body := s.do(http.MethodGet, "/v1/agents/"+absentAgentID, nil)
	wantErrMsg(t, status, body, http.StatusNotFound, "not_found_error", "agent "+absentAgentID+" not found")
}

// A malformed agent path id is the reference's 400, not the 404 an absent
// agent gets (2026-09-02 batch2 #115 `agent.get.coordinator.after-member-update`:
// GET /v1/agents/undefined, #841). Malformed is domain.WellFormedID's: no
// prefix, as recorded, another resource's, or a token carrying what neither
// this platform's ids nor the reference's do — the I the reference refused in
// an agent id (#123 `agent.create.roster.unknown-agent`), a NUL. Recorded on
// the get; the other three agent routes share the check (INFERRED,
// docs/DIVERGENCES.md). A reference-format id — batch2 #136 read
// `agent_01UreT9PZKHtpNLgeSGzPCQh` — and the runner's fixed agent_dreamrunner
// are well-formed, so absent they are the 404.
func TestAgentPathRefusesAMalformedID(t *testing.T) {
	s := newTestServer(t)
	routes := func(id string) map[string]struct {
		method, path string
		body         any
	} {
		return map[string]struct {
			method, path string
			body         any
		}{
			"get":      {http.MethodGet, "/v1/agents/" + id, nil},
			"update":   {http.MethodPost, "/v1/agents/" + id, map[string]any{"name": "x"}},
			"versions": {http.MethodGet, "/v1/agents/" + id + "/versions", nil},
			"archive":  {http.MethodPost, "/v1/agents/" + id + "/archive", nil},
		}
	}
	for _, id := range []string{
		"undefined",
		"sesn_" + strings.Repeat("0", 24),
		"agent_01UnknownAgentIdXXXXXXXX",
		"agent_",
		"agent_%00",
	} {
		for name, tc := range routes(id) {
			status, body := s.do(tc.method, tc.path, tc.body)
			if status != http.StatusBadRequest {
				t.Errorf("%s %s: status %d, want 400 (%v)", name, id, status, body)
				continue
			}
			wantErrMsg(t, status, body, http.StatusBadRequest, "invalid_request_error", "Invalid agent ID.")
		}
	}
	for _, id := range []string{"agent_01UreT9PZKHtpNLgeSGzPCQh", "agent_dreamrunner", absentAgentID} {
		for name, tc := range routes(id) {
			status, body := s.do(tc.method, tc.path, tc.body)
			if status != http.StatusNotFound {
				t.Errorf("%s %s: status %d, want 404 (%v)", name, id, status, body)
				continue
			}
			wantErr(t, status, body, http.StatusNotFound, "not_found_error")
		}
	}
}

// The two agent_id list filters read an id as the agent routes do
// (domain.WellFormedID, #841): the reference's own format and the runner's
// fixed agent_dreamrunner filter to a page, empty here, rather than the 400 a
// malformed id gets.
func TestAgentIDFiltersReadIDsAsTheAgentRoutesDo(t *testing.T) {
	s := newTestServer(t)
	for _, list := range []string{"/v1/sessions", "/v1/deployments"} {
		for _, id := range []string{"agent_dreamrunner", "agent_01UreT9PZKHtpNLgeSGzPCQh", absentAgentID} {
			status, body := s.do(http.MethodGet, list+"?agent_id="+id, nil)
			if status != http.StatusOK || len(listData(t, body)) != 0 {
				t.Errorf("%s?agent_id=%s: %d %v, want an empty page", list, id, status, body)
			}
		}
		for _, id := range []string{"undefined", "sesn_" + strings.Repeat("0", 24), "agent_01UnknownAgentIdXXXXXXXX", "agent_%00"} {
			status, body := s.do(http.MethodGet, list+"?agent_id="+id, nil)
			if status != http.StatusBadRequest {
				t.Errorf("%s?agent_id=%s: status %d, want 400 (%v)", list, id, status, body)
				continue
			}
			wantErrMsg(t, status, body, http.StatusBadRequest, "invalid_request_error", "agent_id must be a valid agent id")
		}
	}
}

func TestAgentUpdateOptimisticVersioning(t *testing.T) {
	s := newTestServer(t)
	created := createAgent(t, s, map[string]any{"name": "v", "model": "m1", "system": "keep me"})
	id := created["id"].(string)

	// version must be at least 1 when supplied.
	status, body := s.do(http.MethodPost, "/v1/agents/"+id, map[string]any{"version": 0, "name": "v2"})
	wantErr(t, status, body, http.StatusBadRequest, "invalid_request_error")

	// An explicit null IS omission. A 2026-09-02 recording of the reference
	// answered {"version": null} with 200 and an unchanged version (#78), which
	// reversed the argument this test used to make from param.Opt's null-vs-omitted
	// distinction. Carrying another field alongside it, the update applies
	// unconditionally — the null simply asks for no concurrency check.
	status, updated := s.do(http.MethodPost, "/v1/agents/"+id, map[string]any{"version": nil, "name": "v2"})
	if status != http.StatusOK {
		t.Fatalf("null version: %d %v", status, updated)
	}
	if updated["version"] != float64(2) || updated["name"] != "v2" {
		t.Errorf("null version = %v/%v, want 2/v2", updated["version"], updated["name"])
	}

	// Happy path: version 2 → 3; omitted fields preserved.
	status, updated = s.do(http.MethodPost, "/v1/agents/"+id, map[string]any{"version": 2, "name": "renamed"})
	if status != http.StatusOK {
		t.Fatalf("update: %d %v", status, updated)
	}
	if updated["version"] != float64(3) || updated["name"] != "renamed" {
		t.Errorf("version/name = %v/%v, want 3/renamed", updated["version"], updated["name"])
	}
	if updated["system"] != "keep me" {
		t.Errorf("omitted system was not preserved: %v", updated["system"])
	}

	// Stale version → 409 with the error envelope, in the reference's words
	// (2026-09-02 recording, batch2.json idx 126 `agent.update.stale-version`,
	// whose request carried a mutating field too). The sentence names neither
	// version, so the operator's log line carries both (#540).
	logs := captureLogs(t, slog.LevelInfo)
	status, body = s.do(http.MethodPost, "/v1/agents/"+id, map[string]any{"version": 1, "name": "loser"})
	wantErrMsg(t, status, body, http.StatusConflict, "invalid_request_error",
		"Concurrent modification detected. Please fetch the latest version and retry.")
	line := ""
	for _, l := range strings.Split(logs(), "\n") {
		if strings.Contains(l, "agent update refused: stale version") {
			line = l
		}
	}
	for _, want := range []string{"agent_id=" + id, "expected_version=1", "current_version=3",
		"request_id=" + body["request_id"].(string)} {
		if !strings.Contains(line, want) {
			t.Errorf("stale-version log line %q lacks %q", line, want)
		}
	}

	// The conflicting update changed nothing.
	_, got := s.do(http.MethodGet, "/v1/agents/"+id, nil)
	if got["name"] != "renamed" || got["version"] != float64(3) {
		t.Errorf("state changed after 409: %v", got)
	}

	// An omitted version applies the update unconditionally — the reference's
	// optimistic-concurrency check is opt-in, not mandatory.
	status, updated = s.do(http.MethodPost, "/v1/agents/"+id, map[string]any{"name": "unconditional"})
	if status != http.StatusOK {
		t.Fatalf("update without version: %d %v", status, updated)
	}
	if updated["version"] != float64(4) || updated["name"] != "unconditional" {
		t.Errorf("version/name = %v/%v, want 4/unconditional", updated["version"], updated["name"])
	}

	// A body that names no mutating field is a true no-op: 200, and version,
	// updated_at and the snapshot list are all left alone. Recorded on the
	// reference 2026-09-02 for both {} and {"version": null} (#78) — it used to
	// bump the version and write a snapshot for each such call.
	before := updated["updated_at"]
	status, updated = s.do(http.MethodPost, "/v1/agents/"+id, map[string]any{})
	if status != http.StatusOK {
		t.Fatalf("empty update: %d %v", status, updated)
	}
	if updated["version"] != float64(4) || updated["name"] != "unconditional" {
		t.Errorf("version/name = %v/%v, want 4/unconditional (no bump)", updated["version"], updated["name"])
	}
	if updated["updated_at"] != before {
		t.Errorf("empty update rewrote updated_at: %v, want %v", updated["updated_at"], before)
	}

	// The recorded shape of that no-op is {"version": null} on its own — the
	// exact request the reference answered with an unchanged version and
	// updated_at. Asserted separately from the {"version": null, "name": …}
	// case above, which exercises the *inferred* half (null means omission, so
	// a body that also mutates still applies).
	status, updated = s.do(http.MethodPost, "/v1/agents/"+id, map[string]any{"version": nil})
	if status != http.StatusOK {
		t.Fatalf("null-only update: %d %v", status, updated)
	}
	if updated["version"] != float64(4) || updated["updated_at"] != before {
		t.Errorf("null-only update = version %v / updated_at %v, want 4 / %v (no bump)",
			updated["version"], updated["updated_at"], before)
	}

	// A version-only body carries a precondition and no mutation, so it is the
	// same no-op. The recording pins this for the null value above; a matching
	// integer is ours by the same reasoning (docs/DIVERGENCES.md).
	status, updated = s.do(http.MethodPost, "/v1/agents/"+id, map[string]any{"version": 4})
	if status != http.StatusOK || updated["version"] != float64(4) {
		t.Errorf("version-only update: %d %v, want 200 and version 4", status, updated)
	}

	// ...and it still honours the precondition it carries.
	status, body = s.do(http.MethodPost, "/v1/agents/"+id, map[string]any{"version": 1})
	wantErr(t, status, body, http.StatusConflict, "invalid_request_error")

	// Four versions, not seven: the three no-op requests above each used to bump
	// the version and write a snapshot, and now write none.
	_, versions := s.do(http.MethodGet, "/v1/agents/"+id+"/versions", nil)
	if entries := listData(t, versions); len(entries) != 4 {
		t.Errorf("snapshots = %d, want 4 (the three no-ops wrote none)", len(entries))
	}

	// Unknown agent → 404.
	status, body = s.do(http.MethodPost, "/v1/agents/"+absentAgentID, map[string]any{"version": 1})
	wantErr(t, status, body, http.StatusNotFound, "not_found_error")
}

func TestAgentUpdatePatchSemantics(t *testing.T) {
	s := newTestServer(t)
	created := createAgent(t, s, map[string]any{
		"name": "p", "model": "m1", "system": "sys", "description": "desc",
		"metadata": map[string]any{"keep": "1", "drop": "2"},
	})
	id := created["id"].(string)

	status, updated := s.do(http.MethodPost, "/v1/agents/"+id, map[string]any{
		"version":     1,
		"description": nil, // explicit null clears
		"metadata":    map[string]any{"drop": nil, "new": "3"},
		"model":       map[string]any{"id": "m2"},
		"tools":       []any{map[string]any{"type": "agent_toolset_20260401"}},
	})
	if status != http.StatusOK {
		t.Fatalf("update: %d %v", status, updated)
	}
	if updated["description"] != "" {
		t.Errorf("null description should clear it, got %v", updated["description"])
	}
	if updated["system"] != "sys" {
		t.Errorf("omitted system changed: %v", updated["system"])
	}
	md, _ := updated["metadata"].(map[string]any)
	if !reflect.DeepEqual(md, map[string]any{"keep": "1", "new": "3"}) {
		t.Errorf("metadata patch = %v, want keep+new only", md)
	}
	if m, _ := updated["model"].(map[string]any); m["id"] != "m2" {
		t.Errorf("model = %v", updated["model"])
	}
	if tools, _ := updated["tools"].([]any); len(tools) != 1 {
		t.Errorf("tools = %v, want the replacement toolset", updated["tools"])
	}

	// Tools are a full replacement: sending [] clears them.
	status, updated = s.do(http.MethodPost, "/v1/agents/"+id, map[string]any{"version": 2, "tools": []any{}})
	if status != http.StatusOK {
		t.Fatalf("clear tools: %d", status)
	}
	if tools, _ := updated["tools"].([]any); len(tools) != 0 {
		t.Errorf("tools = %v, want []", updated["tools"])
	}
}

// The two first pages in the October 31 cursor recording both end at
// version 3. Each Agent was created before either received an update.
func TestAgentVersionCursorPositions(t *testing.T) {
	s := newTestServer(t)
	ctx := t.Context()
	key := issueAPIKey(t, s, map[string]any{"name": "version-reader"})["raw_key"].(string)
	client := anthropic.NewClient(option.WithoutEnvironmentDefaults(), option.WithBaseURL(s.url), option.WithAPIKey(key), option.WithMaxRetries(0))
	makeAgent := func(name string) string {
		t.Helper()
		return createAgent(t, s, map[string]any{"name": name, "model": "m1"})["id"].(string)
	}
	a, b := makeAgent("first"), makeAgent("second")
	for _, id := range []string{a, b} {
		for v := 1; v <= 2; v++ {
			if st, _ := s.do(http.MethodPost, "/v1/agents/"+id, map[string]any{"version": v, "name": fmt.Sprintf("version-%d", v+1)}); st != http.StatusOK {
				t.Fatalf("update %d returned %d", v, st)
			}
		}
	}

	// Control microsecond ordering independently of request scheduling.
	// The first six write times are A1, B1, A2, A3, B2, B3.
	setTimes := func(id string, offsets [3]int) {
		t.Helper()
		tag, err := s.pool.Exec(ctx, `UPDATE agent_versions
			SET created_at = '2026-10-31 14:26:00+00'::timestamptz + ($2::int[])[version] * interval '1 microsecond'
			WHERE agent_id=$1`, id, offsets[:])
		if err != nil || tag.RowsAffected() != 3 {
			t.Fatalf("set version times: %d rows, %v", tag.RowsAffected(), err)
		}
	}
	setTimes(a, [3]int{1, 3, 4})
	setTimes(b, [3]int{2, 5, 6})
	page := func(id, cursor string, limit int64, more bool, want ...int64) string {
		t.Helper()
		params := anthropic.BetaAgentVersionListParams{Limit: anthropic.Int(limit)}
		if cursor != "" {
			params.Page = anthropic.String(cursor)
		}
		p, err := client.Beta.Agents.Versions.List(ctx, id, params)
		if err != nil {
			t.Fatal(err)
		}
		var got []int64
		for _, row := range p.Data {
			if row.ID != id {
				t.Fatal("version came from a different agent")
			}
			got = append(got, row.Version)
		}
		if !reflect.DeepEqual(got, want) || (p.NextPage != "") != more {
			t.Errorf("got versions %v (more=%t), want %v (more=%t)", got, p.NextPage != "", want, more)
		}
		return p.NextPage
	}
	pa, pb := page(a, "", 1, true, 3), page(b, "", 1, true, 3)
	page(a, pa, 1, true, 2)
	page(b, pb, 1, true, 2)
	page(a, pa, 2, false, 2, 1)
	page(b, pa, 1, false, 1)
	next := page(a, pb, 1, true, 3)
	page(a, next, 2, false, 2, 1)

	legacy := base64.RawURLEncoding.EncodeToString([]byte("k3|default|agent_versions|n|v|3"))
	page(b, legacy, 2, false, 2, 1)
	// Equal times do not hide an earlier version on the same Agent.
	setTimes(a, [3]int{1, 4, 4})
	setTimes(b, [3]int{2, 4, 6})
	page(a, pa, 2, false, 2, 1)
	page(b, pa, 2, false, 1)
	page(a, page(b, "", 2, true, 3, 2), 3, false, 1)

	// A blocked writer in a historical database could have started
	// before a lower version was written and retain its older timestamp.
	setTimes(a, [3]int{1, 3, 4})
	setTimes(b, [3]int{1, 6, 3})
	page(b, pa, 3, false, 3, 1)
	pShort := page(b, pa, 1, true, 3)
	page(b, pShort, 2, false, 1)
	// A fresh transfer uses B3's own time (3), not A3's cutoff (4).
	page(a, pShort, 3, false, 1)
	page(b, "", 3, false, 3, 2, 1)
	page(b, legacy, 2, false, 2, 1)

	// Dropping the cursor would include B2 despite the time bound from A.
	pinQueryCeiling(t)
	path := "/v1/agents/" + b + "/versions"
	st, filtered := s.doQuery(http.MethodGet, path, "page="+pa+strings.Repeat("&x=1", queryCeiling-1))
	if st != http.StatusOK {
		t.Fatalf("valid query at the pair limit: %d", st)
	}
	if rows := listData(t, filtered); len(rows) != 2 || rows[0]["version"] != float64(3) || rows[1]["version"] != float64(1) {
		t.Fatal("valid query at the pair limit lost the cursor")
	}
	for name, raw := range malformedQueries("page", pa) {
		st, body := s.doQuery(http.MethodGet, path, raw)
		if st != http.StatusBadRequest {
			t.Errorf("%s: status %d, want 400", name, st)
			continue
		}
		wantMalformedQuery(t, name, st, body)
	}

	other := secondWorkspace(t, s)
	target := createAgent(t, other, map[string]any{"name": "other", "model": "m1"})["id"].(string)
	for _, token := range []string{pa, pShort, legacy} {
		if st, _ := other.do(http.MethodGet, "/v1/agents/"+target+"/versions?page="+token, nil); st != http.StatusBadRequest {
			t.Errorf("other workspace accepted the cursor, HTTP %d", st)
		}
	}
}

// A version cannot precede a cursor issued while its write is still
// waiting for an Agent or roster lock. Observe the wait in PostgreSQL
// so the two snapshots are ordered without relying on client timing.
func TestAgentVersionCursorAfterLockWait(t *testing.T) {
	for _, kind := range []string{"update", "create"} {
		t.Run(kind, func(t *testing.T) {
			s := newTestServer(t)
			ctx := t.Context()
			makeAgent := func(name string) string {
				t.Helper()
				return createAgent(t, s, map[string]any{"name": name, "model": "m1"})["id"].(string)
			}
			source, held := makeAgent("source"), makeAgent("held")
			path, body := "/v1/agents/"+held, map[string]any{"name": "later"}
			want := 1
			if kind == "create" {
				path = "/v1/agents"
				body = map[string]any{
					"name": "coordinator", "model": "m1",
					"multiagent": map[string]any{"type": "coordinator", "agents": []any{held}},
				}
				want = 0
			}
			tx, err := s.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(ctx) }()
			var pid int
			if err := tx.QueryRow(ctx, `SELECT pg_backend_pid() FROM agents WHERE id=$1 FOR UPDATE`, held).Scan(&pid); err != nil {
				t.Fatal(err)
			}
			done := s.sendAsync(http.MethodPost, path, body, map[string]string{"x-api-key": s.managementKey()})
			waitUntilBlockedOnALock(t, s.pool, pid, done)
			status, _ := s.do(http.MethodPost, "/v1/agents/"+source, map[string]any{"name": "earlier"})
			if status != http.StatusOK {
				t.Fatalf("update source: %d", status)
			}
			status, page := s.do(http.MethodGet, "/v1/agents/"+source+"/versions?limit=1", nil)
			if status != http.StatusOK {
				t.Fatalf("source versions: %d", status)
			}
			cursor := wantCursor(t, page)
			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			reply := awaitReply(t, done)
			if reply.err != nil || reply.code != http.StatusOK {
				t.Fatalf("waiting write: %d %v", reply.code, reply.err)
			}
			var written struct {
				ID        string    `json:"id"`
				UpdatedAt time.Time `json:"updated_at"`
			}
			if err := json.Unmarshal([]byte(reply.body), &written); err != nil {
				t.Fatal(err)
			}
			var sameStamp bool
			err = s.pool.QueryRow(ctx, `SELECT a.updated_at = v.created_at AND v.created_at = $2
				AND (v.version <> 1 OR a.created_at = v.created_at)
				FROM agents a JOIN agent_versions v ON v.agent_id = a.id AND v.version = a.version
				WHERE a.id = $1`, written.ID, written.UpdatedAt).Scan(&sameStamp)
			if err != nil || !sameStamp {
				t.Fatalf("snapshot timestamp match = %v, err = %v", sameStamp, err)
			}
			status, page = s.do(http.MethodGet, "/v1/agents/"+written.ID+"/versions?page="+cursor, nil)
			if status != http.StatusOK {
				t.Fatalf("destination versions: %d", status)
			}
			rows := listData(t, page)
			if len(rows) != want || (want == 1 && rows[0]["version"] != float64(1)) {
				t.Fatalf("got versions %v, want only the %d written before the source snapshot", rows, want)
			}
		})
	}
}

func TestAgentArchiveAfterWaitingForRosterUpdate(t *testing.T) {
	s := newTestServer(t)
	ctx := t.Context()
	id := member(t, s, "coordinator")
	worker := member(t, s, "worker")
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	var pid int
	if err := tx.QueryRow(ctx, `SELECT pg_backend_pid() FROM agents WHERE id=$1 FOR UPDATE`, worker).Scan(&pid); err != nil {
		t.Fatal(err)
	}

	// Hold the member while the roster update holds the coordinator.
	// Start the archive only once the update is waiting for that member.
	headers := map[string]string{"x-api-key": s.managementKey()}
	path := "/v1/agents/" + id
	update := s.sendAsync(http.MethodPost, path, map[string]any{
		"multiagent": map[string]any{"type": "coordinator", "agents": []any{worker}},
	}, headers)
	updater := waitUntilBlockedOnALock(t, s.pool, pid, update)
	archive := s.sendAsync(http.MethodPost, path+"/archive", nil, headers)
	waitUntilBlockedOnALock(t, s.pool, updater, archive)
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	read := func(done <-chan reply) map[string]any {
		t.Helper()
		r := awaitReply(t, done)
		if r.err != nil || r.code != http.StatusOK {
			t.Fatalf("agent write: %d %v", r.code, r.err)
		}
		var agent map[string]any
		if err := json.Unmarshal([]byte(r.body), &agent); err != nil {
			t.Fatal(err)
		}
		if agent["version"] != float64(2) || agent["id"] != id {
			t.Fatalf("unexpected version: %v", agent["version"])
		}
		return agent
	}
	updated, archived := read(update), read(archive)
	written := wantTime(t, updated, "updated_at")
	at := wantTime(t, archived, "archived_at")
	if at.Before(written) || !wantTime(t, archived, "updated_at").Equal(at) {
		t.Errorf("archive %v updated %v, latest write %v", at, archived["updated_at"], written)
	}
	status, current := s.do(http.MethodGet, path, nil)
	if status != http.StatusOK || current["updated_at"] != archived["updated_at"] || current["archived_at"] != archived["archived_at"] {
		t.Error("agent read disagrees with archive")
	}
	status, history := s.do(http.MethodGet, path+"/versions", nil)
	if status != http.StatusOK {
		t.Fatalf("read versions: %d", status)
	}
	rows := listData(t, history)
	if len(rows) != 2 || rows[0]["version"] != float64(2) || rows[0]["updated_at"] != updated["updated_at"] || rows[0]["archived_at"] != archived["archived_at"] {
		t.Error("latest version lost its write or archive time")
	}
	status, again := s.do(http.MethodPost, path+"/archive", nil)
	if status != http.StatusOK || again["archived_at"] != archived["archived_at"] || again["updated_at"] != archived["updated_at"] {
		t.Error("repeated archive changed timestamps")
	}
}

func TestAgentVersionsSnapshotHistory(t *testing.T) {
	s := newTestServer(t)
	created := createAgent(t, s, map[string]any{"name": "h1", "model": "m1"})
	id := created["id"].(string)
	for i := 1; i <= 2; i++ {
		status, _ := s.do(http.MethodPost, "/v1/agents/"+id, map[string]any{"version": i, "name": fmt.Sprintf("h%d", i+1)})
		if status != http.StatusOK {
			t.Fatalf("update %d failed", i)
		}
	}

	// Pinned reads return the immutable snapshots.
	status, v1 := s.do(http.MethodGet, "/v1/agents/"+id+"?version=1", nil)
	if status != http.StatusOK || v1["name"] != "h1" || v1["version"] != float64(1) {
		t.Errorf("version=1: %d %v", status, v1)
	}
	wantFields(t, v1, agentRequiredFields...)
	status, body := s.do(http.MethodGet, "/v1/agents/"+id+"?version=9", nil)
	wantErr(t, status, body, http.StatusNotFound, "not_found_error")

	// The versions list has all three snapshots, newest first.
	status, list := s.do(http.MethodGet, "/v1/agents/"+id+"/versions", nil)
	if status != http.StatusOK {
		t.Fatalf("versions: %d", status)
	}
	entries := listData(t, list)
	if len(entries) != 3 {
		t.Fatalf("versions = %d entries, want 3", len(entries))
	}
	for i, wantV := range []float64{3, 2, 1} {
		if entries[i]["version"] != wantV {
			t.Errorf("entry %d version = %v, want %v", i, entries[i]["version"], wantV)
		}
		wantFields(t, entries[i], agentRequiredFields...)
	}

	// Versions of an unknown agent → 404.
	status, body = s.do(http.MethodGet, "/v1/agents/"+absentAgentID+"/versions", nil)
	wantErr(t, status, body, http.StatusNotFound, "not_found_error")

	// Version lists paginate on the version number.
	status, page1 := s.do(http.MethodGet, "/v1/agents/"+id+"/versions?limit=2", nil)
	if status != http.StatusOK {
		t.Fatalf("versions page 1: %d", status)
	}
	if entries := listData(t, page1); len(entries) != 2 || entries[0]["version"] != float64(3) {
		t.Fatalf("versions page 1 = %v", entries)
	}
	status, page2 := s.do(http.MethodGet, "/v1/agents/"+id+"/versions?limit=2&page="+wantCursor(t, page1), nil)
	if status != http.StatusOK {
		t.Fatalf("versions page 2: %d", status)
	}
	if entries := listData(t, page2); len(entries) != 1 || entries[0]["version"] != float64(1) {
		t.Errorf("versions page 2 = %v, want just version 1", entries)
	}
	if got := nextPage(t, page2); got != "" {
		t.Errorf("versions final page next_page = %q, want none", got)
	}
}

func TestAgentListPagination(t *testing.T) {
	s := newTestServer(t)
	var ids []string
	for i := 0; i < 3; i++ {
		res := createAgent(t, s, map[string]any{"name": fmt.Sprintf("a%d", i), "model": "m"})
		ids = append(ids, res["id"].(string))
	}
	stampCreatedAt(t, s, "agents", ids...)

	status, page1 := s.do(http.MethodGet, "/v1/agents?limit=2", nil)
	if status != http.StatusOK {
		t.Fatalf("list: %d", status)
	}
	d1 := listData(t, page1)
	if len(d1) != 2 {
		t.Fatalf("page 1 = %d entries, want 2", len(d1))
	}
	// Newest first.
	if d1[0]["id"] != ids[2] || d1[1]["id"] != ids[1] {
		t.Errorf("order = %v,%v want %v,%v", d1[0]["id"], d1[1]["id"], ids[2], ids[1])
	}
	cursor := wantCursor(t, page1)

	status, page2 := s.do(http.MethodGet, "/v1/agents?limit=2&page="+cursor, nil)
	if status != http.StatusOK {
		t.Fatalf("page 2: %d", status)
	}
	d2 := listData(t, page2)
	if len(d2) != 1 || d2[0]["id"] != ids[0] {
		t.Errorf("page 2 = %v", d2)
	}
	if got := nextPage(t, page2); got != "" {
		t.Errorf("next_page on final page = %q, want none", got)
	}

	// Limit bounds: 0 and 101 are invalid; a bogus cursor is invalid.
	for _, q := range []string{"limit=0", "limit=101", "page=@@@"} {
		status, body := s.do(http.MethodGet, "/v1/agents?"+q, nil)
		wantErr(t, status, body, http.StatusBadRequest, "invalid_request_error")
	}
}

func TestAgentListCreatedAtFilters(t *testing.T) {
	s := newTestServer(t)
	createAgent(t, s, map[string]any{"name": "old", "model": "m"})

	// A gte filter far in the future excludes everything.
	future := time.Now().Add(24 * time.Hour).UTC().Format(time.RFC3339)
	status, list := s.do(http.MethodGet, "/v1/agents?created_at[gte]="+future, nil)
	if status != http.StatusOK {
		t.Fatalf("filtered list: %d %v", status, list)
	}
	if entries := listData(t, list); len(entries) != 0 {
		t.Errorf("future gte filter returned %d entries", len(entries))
	}
	// An lte filter in the future includes it.
	status, list = s.do(http.MethodGet, "/v1/agents?created_at[lte]="+future, nil)
	if status != http.StatusOK || len(listData(t, list)) != 1 {
		t.Errorf("lte filter: %d %v", status, list)
	}
	// Malformed timestamp → 400.
	status, body := s.do(http.MethodGet, "/v1/agents?created_at[gte]=yesterday", nil)
	wantErr(t, status, body, http.StatusBadRequest, "invalid_request_error")
}

func TestAgentArchive(t *testing.T) {
	s := newTestServer(t)
	kept := createAgent(t, s, map[string]any{"name": "kept", "model": "m"})
	arch := createAgent(t, s, map[string]any{"name": "arch", "model": "m"})
	id := arch["id"].(string)

	status, archived := s.do(http.MethodPost, "/v1/agents/"+id+"/archive", nil)
	if status != http.StatusOK {
		t.Fatalf("archive: %d %v", status, archived)
	}
	first, _ := archived["archived_at"].(string)
	if _, err := time.Parse(time.RFC3339, first); err != nil {
		t.Fatalf("archived_at = %v: %v", archived["archived_at"], err)
	}

	// Archiving again is idempotent and keeps the original timestamp.
	status, again := s.do(http.MethodPost, "/v1/agents/"+id+"/archive", nil)
	if status != http.StatusOK || again["archived_at"] != first {
		t.Errorf("second archive: %d, archived_at %v (want %v)", status, again["archived_at"], first)
	}

	// Hidden from the default list, visible with include_archived, still GETtable.
	_, list := s.do(http.MethodGet, "/v1/agents", nil)
	if entries := listData(t, list); len(entries) != 1 || entries[0]["id"] != kept["id"] {
		t.Errorf("default list = %v, want only the kept agent", entries)
	}
	_, list = s.do(http.MethodGet, "/v1/agents?include_archived=true", nil)
	if entries := listData(t, list); len(entries) != 2 {
		t.Errorf("include_archived list = %d entries, want 2", len(entries))
	}
	status, got := s.do(http.MethodGet, "/v1/agents/"+id, nil)
	if status != http.StatusOK || got["archived_at"] == nil {
		t.Errorf("get archived: %d %v", status, got["archived_at"])
	}

	// An archived agent refuses an update, in the reference's words (#540).
	// Recording: managed-agents-wire-recordings 2026-09-02/batch2.json idx 147
	// agent.update.archived.
	status, body := s.do(http.MethodPost, "/v1/agents/"+id, map[string]any{"description": "x"})
	wantErrMsg(t, status, body, http.StatusBadRequest, "invalid_request_error", "Cannot modify archived agent")

	// Archive of an unknown agent → 404.
	status, body = s.do(http.MethodPost, "/v1/agents/"+absentAgentID+"/archive", nil)
	wantErr(t, status, body, http.StatusNotFound, "not_found_error")
}

// An agent is archived, never deleted, here as on the reference, and its
// DELETE takes the reference's answer: a 404 in words of its own, "not found",
// recorded on each of the sixteen live agents a teardown sweep tried to delete
// (managed-agents-wire-recordings 2026-09-03/batch2.json idx 209–224
// `sweep.del.agent.*`, #592). No agent is looked up, so an archived, an absent
// or a malformed id answers alike (INFERRED, docs/DIVERGENCES.md). The agent's
// other unsupported methods, and a DELETE on the agent routes around it, keep
// the 405 no recording reaches.
func TestAgentDeleteIsTheReferencesNotFound(t *testing.T) {
	s := newTestServer(t)
	id := createAgent(t, s, map[string]any{"name": "kept", "model": "m"})["id"].(string)

	for _, target := range []string{id, absentAgentID, "undefined"} {
		status, body := s.do(http.MethodDelete, "/v1/agents/"+target, nil)
		wantErrMsg(t, status, body, http.StatusNotFound, "not_found_error", "not found")
	}
	status, got := s.do(http.MethodGet, "/v1/agents/"+id, nil)
	if archivedAt, present := got["archived_at"]; status != http.StatusOK || !present || archivedAt != nil {
		t.Errorf("get after delete: %d, archived_at %v (present %t); want the agent untouched", status, archivedAt, present)
	}

	for _, tc := range []struct{ method, path string }{
		{http.MethodPut, "/v1/agents/" + id},
		{http.MethodPatch, "/v1/agents/" + id},
		{http.MethodDelete, "/v1/agents"},
		{http.MethodDelete, "/v1/agents/" + id + "/versions"},
		{http.MethodDelete, "/v1/agents/" + id + "/archive"},
	} {
		status, body := s.do(tc.method, tc.path, nil)
		wantErrMsg(t, status, body, http.StatusMethodNotAllowed, "invalid_request_error", "Method Not Allowed")
	}

	if status, body := s.do(http.MethodPost, "/v1/agents/"+id+"/archive", nil); status != http.StatusOK {
		t.Fatalf("archive: %d %v", status, body)
	}
	status, body := s.do(http.MethodDelete, "/v1/agents/"+id, nil)
	wantErrMsg(t, status, body, http.StatusNotFound, "not_found_error", "not found")
}

// Plan 37 decision 7 protects live deployments from an irreversible archive.
func TestAgentArchiveRefusedWhileADeploymentPinsIt(t *testing.T) {
	s := newTestServer(t)
	agentID, envID := fixture(t, s)
	d := createDeployment(t, s, scheduledBody(agentID, envID, "0 9 * * *", "UTC"))
	deploymentID := d["id"].(string)

	status, body := s.do(http.MethodPost, "/v1/agents/"+agentID+"/archive", nil)
	wantErr(t, status, body, http.StatusBadRequest, "invalid_request_error")
	if msg, _ := body["error"].(map[string]any)["message"].(string); !strings.Contains(msg, deploymentID) {
		t.Errorf("refusal message %q does not name the blocking deployment %s", msg, deploymentID)
	}

	// Refused means refused: the agent is untouched, not archived-then-rolled-back.
	status, got := s.do(http.MethodGet, "/v1/agents/"+agentID, nil)
	if status != http.StatusOK || got["archived_at"] != nil {
		t.Errorf("after a refused archive: %d, archived_at %v — want the agent untouched", status, got["archived_at"])
	}

	checkScheduledDeploymentAfterRefusal(t, s, d, agentID)

	// The refusal is about *this* agent, not about a deployment existing
	// somewhere. Without this, dropping `agent_id = $1` from the query — which
	// would block every archive in the database while any deployment lives —
	// passes every other assertion here.
	bystander := createAgent(t, s, map[string]any{"name": "unpinned", "model": "m"})["id"].(string)
	if status, res := s.do(http.MethodPost, "/v1/agents/"+bystander+"/archive", nil); status != http.StatusOK {
		t.Errorf("archiving an agent no deployment pins: %d %v", status, res)
	}

	// An archived deployment never blocks. It is terminal and can never fire,
	// and blocking on one would build the dead end §8.3 names — an agent no
	// operator could ever archive, because nothing clears the deployment.
	if status, res := s.do(http.MethodPost, "/v1/deployments/"+deploymentID+"/archive", nil); status != http.StatusOK {
		t.Fatalf("archive deployment: %d %v", status, res)
	}
	status, archived := s.do(http.MethodPost, "/v1/agents/"+agentID+"/archive", nil)
	if status != http.StatusOK {
		t.Fatalf("archive after the deployment was archived: %d %v", status, archived)
	}
	if archived["archived_at"] == nil {
		t.Error("the agent archived with a null archived_at")
	}
}

func TestAgentArchiveAfterRepointingDeployment(t *testing.T) {
	s := newTestServer(t)
	original, envID := fixture(t, s)
	replacement := createAgent(t, s, map[string]any{"name": "replacement", "model": "m"})["id"].(string)
	d := createDeployment(t, s, scheduledBody(original, envID, "0 9 * * *", "UTC"))
	id := d["id"].(string)

	// Moving the pin frees the original agent without retiring the schedule.
	status, updated := s.do(http.MethodPost, "/v1/deployments/"+id, map[string]any{"agent": replacement})
	if status != http.StatusOK {
		t.Fatalf("repoint deployment: %d %v", status, updated)
	}
	status, archived := s.do(http.MethodPost, "/v1/agents/"+original+"/archive", nil)
	if status != http.StatusOK || archived["archived_at"] == nil {
		t.Fatalf("archive previous agent: %d %v", status, archived)
	}
	status, refusal := s.do(http.MethodPost, "/v1/agents/"+replacement+"/archive", nil)
	wantErr(t, status, refusal, http.StatusBadRequest, "invalid_request_error")
	checkScheduledDeploymentAfterRefusal(t, s, updated, replacement)
}

func checkScheduledDeploymentAfterRefusal(t *testing.T, s *tserver, d map[string]any, agentID string) {
	t.Helper()
	id := d["id"].(string)
	status, after := s.do(http.MethodGet, "/v1/deployments/"+id, nil)
	if status != http.StatusOK || after["status"] != "active" || after["archived_at"] != nil || after["updated_at"] != d["updated_at"] {
		t.Fatalf("deployment changed after refused archive: %d %v", status, after)
	}
	// The recorded cascade left status active even after it cleared all five occurrences.
	schedule, _ := after["schedule"].(map[string]any)
	upcoming, _ := schedule["upcoming_runs_at"].([]any)
	if schedule["type"] != "cron" || schedule["expression"] != "0 9 * * *" || schedule["timezone"] != "UTC" || len(upcoming) != 5 {
		t.Errorf("schedule after refused archive = %v, want daily at 09:00 UTC with five occurrences", schedule)
	}
	run := runDeployment(t, s, id)
	sessionID, _ := run["session_id"].(string)
	if run["error"] != nil || sessionID == "" {
		t.Fatalf("manual run after refused archive = %v, want a session", run)
	}
	status, session := s.do(http.MethodGet, "/v1/sessions/"+sessionID, nil)
	agent, _ := session["agent"].(map[string]any)
	if status != http.StatusOK || session["deployment_id"] != id || agent["id"] != agentID {
		t.Errorf("session after refused archive: status %d, deployment %v, agent %v", status, session["deployment_id"], agent)
	}
}

// The refusal names up to five deployments that pin the agent.
// An agent with no deployment cap on it could be pinned by hundreds, and a
// message that spelled them all out would be unreadable in a terminal — so the
// count carries the size and the names carry the starting point.
func TestAgentArchiveRefusalNamesTheDeploymentsUpToFive(t *testing.T) {
	s := newTestServer(t)
	agentID, envID := fixture(t, s)

	var created []string
	for i := range 6 {
		d := createDeployment(t, s, deploymentBody(agentID, envID))
		created = append(created, d["id"].(string))

		_, body := s.do(http.MethodPost, "/v1/agents/"+agentID+"/archive", nil)
		msg, _ := body["error"].(map[string]any)["message"].(string)
		switch i {
		case 0:
			// Singular: one deployment, named, and "it" rather than "them".
			if !strings.Contains(msg, "pinned by deployment "+created[0]) || !strings.Contains(msg, "archive it first") {
				t.Errorf("one blocking deployment: %q", msg)
			}
		case 1:
			// Plural, with every id spelled out and no "and N more".
			if !strings.Contains(msg, "pinned by 2 deployments") || strings.Contains(msg, "more") {
				t.Errorf("two blocking deployments: %q", msg)
			}
			for _, id := range created {
				if !strings.Contains(msg, id) {
					t.Errorf("message %q omits %s", msg, id)
				}
			}
		case 5:
			// Capped: five named, the sixth left to the count. Which five is
			// the query's business and not asserted here — six rows created in
			// the same second can share a created_at.
			if !strings.Contains(msg, "pinned by 6 deployments") || !strings.Contains(msg, "and 1 more") {
				t.Errorf("six blocking deployments: %q", msg)
			}
			n := 0
			for _, id := range created {
				if strings.Contains(msg, id) {
					n++
				}
			}
			if n != 5 {
				t.Errorf("message %q names %d of the six deployments, want the five the cap allows", msg, n)
			}
		}
	}
}

// The refusal guards the transition, not the state: an agent that is already
// archived re-archives idempotently even while a live deployment pins it. That
// pairing is unreachable through the API — create and update both refuse an
// archived agent — so the test writes it directly, which is also the only way
// it can arise: a row from before this rule existed. Refusing there would be a
// 400 no operator could clear by archiving the agent, because it already is.
func TestAgentArchiveStaysIdempotentAgainstAPinFromBeforeTheRule(t *testing.T) {
	s := newTestServer(t)
	agentID, envID := fixture(t, s)
	createDeployment(t, s, deploymentBody(agentID, envID))

	// What the pre-rule handler did: stamp the agent and leave the deployment
	// live beside it.
	if _, err := s.pool.Exec(t.Context(),
		`UPDATE agents SET archived_at = now() WHERE id = $1`, agentID); err != nil {
		t.Fatalf("archive the agent behind the handler's back: %v", err)
	}

	status, first := s.do(http.MethodPost, "/v1/agents/"+agentID+"/archive", nil)
	if status != http.StatusOK {
		t.Fatalf("re-archiving an already-archived agent: %d %v", status, first)
	}
	status, second := s.do(http.MethodPost, "/v1/agents/"+agentID+"/archive", nil)
	if status != http.StatusOK || second["archived_at"] != first["archived_at"] {
		t.Errorf("second call: %d, archived_at %v — want the stable %v",
			status, second["archived_at"], first["archived_at"])
	}
}

// The check and the write are one transaction, and that is what makes the
// refusal race-free rather than usually right: a deployment committed while the
// archive waits for the agent row must still block it.
//
// Deterministic rather than timed. The test takes the FOR SHARE a deployment
// create holds while it resolves its agent, waits until the archive is provably
// blocked on a lock instead of sleeping and hoping, and only then commits the
// pin. What catches a regression is the status code, not the wait: an archive
// that reads the deployments before locking still blocks a moment later, on its
// own UPDATE, so it reaches the assertion below having read the wrong snapshot
// and answers 200. The wait is what makes that ordering observable at all.
func TestAgentArchiveCannotReadPastAConcurrentDeployment(t *testing.T) {
	s := newTestServer(t)
	agentID, envID := fixture(t, s)
	// Created and archived, so the row is there to revive below and this test
	// need not spell out every NOT NULL column of `deployments`.
	deploymentID := createDeployment(t, s, deploymentBody(agentID, envID))["id"].(string)
	if status, res := s.do(http.MethodPost, "/v1/deployments/"+deploymentID+"/archive", nil); status != http.StatusOK {
		t.Fatalf("archive deployment: %d %v", status, res)
	}

	ctx := t.Context()
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var one int
	if err := tx.QueryRow(ctx, `SELECT 1 FROM agents WHERE id = $1 FOR SHARE`, agentID).Scan(&one); err != nil {
		t.Fatalf("FOR SHARE on the agent: %v", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE deployments SET archived_at = NULL WHERE id = $1`, deploymentID); err != nil {
		t.Fatalf("revive the deployment: %v", err)
	}

	done := s.sendAsync(http.MethodPost, "/v1/agents/"+agentID+"/archive", nil, map[string]string{"x-api-key": testKey})

	waitUntilBlockedOnALock(t, s.pool, 0, done)

	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit the revived deployment: %v", err)
	}
	if r := awaitReply(t, done); r.err != nil || r.code != http.StatusBadRequest {
		t.Errorf("the archive answered %d (%v), want 400 — it read the deployments before taking the agent lock", r.code, r.err)
	}
}

// waitUntilBlockedOnALock returns the pid of a backend on this test's database
// that is waiting on a lock blocker holds, and fails if done answers first — a
// request that should have been waiting. With blocker 0 any waiting backend
// will do, which is enough where, as for the archive request above, nothing
// else on the database ever waits: a pgtest database is private to one test,
// and the poller and the transaction holding the locks never wait.
// internal/queue/keeperbudget_test.go polls the same broad way for the same
// reason. A test with more than one waiter names the blocker.
//
// The two failure exits are diagnostics for a request that answered or died
// early, not the mechanism that catches a broken ordering — that is the
// caller's assertion. 15s is generous by roughly fifty times: the archive's
// wait was measured at under 300ms even under a verified 2.6x host slowdown.
func waitUntilBlockedOnALock(t *testing.T, pool *pgxpool.Pool, blocker int, done <-chan reply) int {
	t.Helper()
	// Its own deadline, so a pool that could not hand out a connection fails
	// here rather than hanging until the package's timeout.
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	for ctx.Err() == nil {
		var waiter int
		if err := pool.QueryRow(ctx,
			`SELECT COALESCE(min(pid), 0) FROM pg_stat_activity
			  WHERE datname = current_database() AND wait_event_type = 'Lock'
			    AND pid <> pg_backend_pid()
			    AND ($1::int = 0 OR $1::int = ANY(pg_blocking_pids(pid)))`, blocker).Scan(&waiter); err != nil {
			t.Fatalf("read pg_stat_activity: %v", err)
		}
		if waiter != 0 {
			return waiter
		}
		select {
		case r := <-done:
			t.Fatalf("answered %d %s (%v) before ever waiting on a lock", r.code, r.body, r.err)
		case <-time.After(20 * time.Millisecond):
		}
	}
	t.Fatalf("no backend waited on a lock held by %d within 15s (0 is any)", blocker)
	return 0
}

// Recorded updates in 2026-09-12/batch1.json [68,77,81] accepted null
// and omitted the corresponding fields on the resolved configs (#481).
func TestNullWebOptionsAreAbsent(t *testing.T) {
	s := newTestServer(t)
	tools := []any{map[string]any{
		"type": "agent_toolset_20260401",
		"configs": []any{
			map[string]any{"name": "web_fetch", "enabled": false, "allowed_domains": nil, "max_content_tokens": nil},
			// Multiple objects for one tool still merge by field.
			map[string]any{"name": "web_search", "enabled": false, "user_location": nil},
			map[string]any{"name": "web_search", "type": "web_search",
				"permission_policy": map[string]any{"type": "always_ask"}},
		},
	}}
	want := []any{
		map[string]any{"name": "web_fetch", "type": "web_fetch", "enabled": false, "permission_policy": map[string]any{"type": "always_allow"}},
		map[string]any{"name": "web_search", "type": "web_search", "enabled": false, "permission_policy": map[string]any{"type": "always_ask"}},
	}
	check := func(where string, got any) {
		t.Helper()
		list, _ := got.([]any)
		if len(list) != 1 {
			t.Fatalf("%s: tools = %v", where, got)
		}
		tool, _ := list[0].(map[string]any)
		if !reflect.DeepEqual(tool["configs"], want) {
			t.Errorf("%s: configs = %v, want %v", where, tool["configs"], want)
		}
	}
	agent := createAgent(t, s, agentBody(map[string]any{"tools": tools}))
	check("create", agent["tools"])
	id := createAgent(t, s, agentBody(nil))["id"].(string)
	status, updated := s.do(http.MethodPost, "/v1/agents/"+id, map[string]any{"tools": tools})
	if status != http.StatusOK {
		t.Fatalf("update: %d %v", status, updated)
	}
	check("update", updated["tools"])
	env := createEnvironment(t, s, map[string]any{"name": "e"})
	session := createSession(t, s, map[string]any{"agent": id, "environment_id": env["id"]})
	check("session", session["agent"].(map[string]any)["tools"])
}

func TestDuplicateBuiltinFieldsAreRejected(t *testing.T) {
	s := newTestServer(t)
	id, envID := fixture(t, s)
	sid := createSession(t, s, map[string]any{"environment_id": envID, "agent": id})["id"].(string)
	session := "/v1/sessions/" + sid
	status, before := s.do(http.MethodGet, session, nil)
	if status != http.StatusOK {
		t.Fatalf("get session: %d %v", status, before)
	}
	for _, tc := range []struct {
		name, fields, want string
	}{
		{"toolset", `"type":"agent_toolset_20260401"`, `"type"`},
		{"configs", `"configs":[{"name":"web_fetch","enabled":false}],"configs":[{"name":"web_search","user_location":null,"permission_policy":{"type":"bad"}}]`, `"configs"`},
		{"default config", `"default_config":{"enabled":false},"default_config":{},"configs":[{"name":"web_search","user_location":null,"permission_policy":{"type":"bad"}}]`, `"default_config"`},
		{"default flag", `"default_config":{"enabled":true,"enabled":true}`, `"enabled" in default_config`},
		{"default policy", `"default_config":{"permission_policy":{"type":"always_ask","type":null}}`, `"type" in default_config.permission_policy`},
		{"permission policy", `"configs":[{"name":"web_search","user_location":null,"permission_policy":{"type":"always_ask"},"permission_policy":{}}]`, `"permission_policy" in configs[0]`},
		{"inner type", `"configs":[{"name":"web_search","user_location":null,"permission_policy":{"type":"always_ask","type":null}}]`, `"type" in configs[0].permission_policy`},
		{"escaped field", `"configs":[{"name":"web_search","user_location":null,"permission_policy":{"type":"always_ask"},"permission\u005fpolicy":{}}]`, `"permission_policy" in configs[0]`},
		{"repeated null", `"configs":[{"name":"read"},{"name":"web_fetch","allowed_domains":null,"allowed_domains":null}]`, `"allowed_domains" in configs[1]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Keep the repeated members intact on the wire.
			tools := json.RawMessage(`[{"type":"agent_toolset_20260401",` + tc.fields + `}]`)
			in := map[string]any{"tools": tools}
			want := "agent_toolset_20260401: duplicate field " + tc.want
			status, out := s.do(http.MethodPost, "/v1/agents", agentBody(in))
			wantErrMsg(t, status, out, http.StatusBadRequest, "invalid_request_error", want)
			wantUpdateRejected(t, s, id, in, want)

			status, out = s.do(http.MethodPost, "/v1/sessions", map[string]any{"environment_id": envID, "agent": map[string]any{
				"type": "agent_with_overrides", "id": id, "tools": tools}})
			wantErrMsg(t, status, out, http.StatusBadRequest, "invalid_request_error", want)
			status, out = s.do(http.MethodPost, session, map[string]any{"agent": in})
			wantErrMsg(t, status, out, http.StatusBadRequest, "invalid_request_error", want)
			if code, after := s.do(http.MethodGet, session, nil); code != http.StatusOK || !reflect.DeepEqual(after["agent"], before["agent"]) {
				t.Errorf("session after refused update: %d %v, want unchanged agent %v", code, after["agent"], before["agent"])
			}
		})
	}
}

// The reference uses bracketed paths for empty lists, schema paths for
// limits, and unprefixed paths for individual hosts even on update.
// 2026-09-03/batch2 [28–30] and 2026-09-12/batch1 [67, 69–76, 79].
func TestAgentWebOptionErrors(t *testing.T) {
	s := newTestServer(t)
	id := createAgent(t, s, agentBody(nil))["id"].(string)
	hosts := make([]string, 65)
	for i := range hosts {
		hosts[i] = fmt.Sprintf("site%d.example.com", i)
	}
	const parse = "Failed to parse request: "
	const empty = "tools[1].configs[1].blocked_domains: Empty list of domains is ambiguous. Provide at least one domain or null."
	const schema = "tools.1.agent_toolset_20260401.tool_configs.1.web_fetch"
	const host = "tools.1.agent_toolset_20260401.configs.1.allowed_domains.1: "
	const invalidHost = host + `entry is not a plain hostname; the host component must be ASCII letters, digits, hyphens, underscores, and dots only (no scheme, port, userinfo, brackets, wildcards, whitespace, or leading/trailing dot; use the xn-- punycode form for internationalized names) — provide a plain hostname like "example.com"`
	for _, tc := range []struct {
		name   string
		config map[string]any
		want   string
	}{
		{"empty", map[string]any{"name": "web_search", "allowed_domains": nil, "blocked_domains": []string{}}, parse + empty},
		{"exclusive", map[string]any{"name": "web_fetch", "allowed_domains": hosts[:1], "blocked_domains": hosts[1:2]}, schema + ": Only one of allowed_domains or blocked_domains may be set."},
		{"over-limit", map[string]any{"name": "web_fetch", "blocked_domains": hosts}, schema + ".blocked_domains: must contain no more than 64 item(s)"},
		{"zero", map[string]any{"name": "web_fetch", "max_content_tokens": 0}, schema + ".max_content_tokens: must be greater than 0"},
		{"negative", map[string]any{"name": "web_fetch", "max_content_tokens": -1}, schema + ".max_content_tokens: must be greater than 0"},
		{"wildcard", map[string]any{"name": "web_fetch", "allowed_domains": []string{hosts[0], "*.example.com"}}, invalidHost},
		{"port", map[string]any{"name": "web_fetch", "allowed_domains": []string{hosts[0], "example.com:443"}}, invalidHost},
		{"scheme", map[string]any{"name": "web_fetch", "allowed_domains": []string{hosts[0], "https://example.com"}}, host + `entry includes a URL scheme; provide a plain hostname like "example.com"`},
		{"path", map[string]any{"name": "web_fetch", "allowed_domains": []string{hosts[0], "example.com/path"}}, host + `entry contains a path; the web_fetch hostname matcher compares bare hostnames only, provide a plain hostname like "example.com"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			configs := []any{map[string]any{"name": "read"}, tc.config}
			tools := []any{customTool("mine"), map[string]any{"type": "agent_toolset_20260401", "configs": configs}}
			in := map[string]any{"tools": tools}
			status, out := s.do(http.MethodPost, "/v1/agents", agentBody(in))
			wantErrMsg(t, status, out, http.StatusBadRequest, "invalid_request_error", tc.want)
			update := tc.want
			switch {
			case strings.HasPrefix(tc.want, parse):
				update = parse + "agent." + strings.TrimPrefix(tc.want, parse)
			case strings.HasPrefix(tc.want, schema):
				update = "agent." + tc.want
			}
			wantUpdateRejected(t, s, id, in, update)
		})
	}
}

// The 2026-09-12 follow-ups exercised both lists at 64 on both tools.
// A nullable field is absent in the response. Separate entries still merge.
func TestAgentWebDomains(t *testing.T) {
	s := newTestServer(t)
	env := createEnvironment(t, s, map[string]any{"name": "web"})
	domains := make([]any, 64)
	for i := range domains {
		domains[i] = fmt.Sprintf("d%d.example.com", i)
	}
	for _, tool := range []string{"web_fetch", "web_search"} {
		for _, list := range []string{"allowed_domains", "blocked_domains"} {
			t.Run(tool+"/"+list, func(t *testing.T) {
				values := append([]any(nil), domains...)
				if tool == "web_search" {
					values[0] = "example.com/docs"
				}
				configs := []any{map[string]any{"name": tool, list: []any{"first.example"}},
					map[string]any{"name": tool, "type": tool, list: values},
					map[string]any{"name": tool, list: nil, "permission_policy": map[string]any{"type": "always_ask"}}}
				tools := []any{map[string]any{"type": "agent_toolset_20260401", "configs": configs}}
				want := []any{map[string]any{"type": tool, "name": tool, "enabled": true, list: values, "permission_policy": map[string]any{"type": "always_ask"}}}
				key, val := "max_content_tokens", any(float64(100))
				if tool == "web_search" {
					key, val = "user_location", map[string]any{"city": "Test City", "country": "US", "region": "West", "timezone": "UTC", "type": "approximate"}
				}
				configs[0].(map[string]any)[key] = val
				configs[2].(map[string]any)[key] = nil
				want[0].(map[string]any)[key] = val
				check := func(where string, v any) {
					t.Helper()
					set := v.([]any)[0].(map[string]any)
					if !reflect.DeepEqual(set["configs"], want) {
						t.Errorf("%s: configs %v, want %v", where, set["configs"], want)
					}
				}
				a := createAgent(t, s, agentBody(map[string]any{"tools": tools}))
				check("create", a["tools"])
				path := "/v1/agents/" + a["id"].(string)
				status, update := s.do(http.MethodPost, path, map[string]any{"tools": tools})
				if status != http.StatusOK {
					t.Fatalf("%d %v", status, update)
				}
				check("update", update["tools"])
				status, got := s.do(http.MethodGet, path, nil)
				if status != http.StatusOK {
					t.Fatalf("%d %v", status, got)
				}
				check("read", got["tools"])
				session := createSession(t, s, map[string]any{"environment_id": env["id"], "agent": a["id"]})
				check("session", session["agent"].(map[string]any)["tools"])
			})
		}
	}
	for _, tool := range []string{"web_fetch", "web_search"} {
		for _, first := range []string{"allowed_domains", "blocked_domains"} {
			second := "blocked_domains"
			if first == second {
				second = "allowed_domains"
			}
			tools := []any{map[string]any{"type": "agent_toolset_20260401", "configs": []any{
				map[string]any{"name": tool, first: domains}, map[string]any{"name": tool, second: domains}}}}
			status, out := s.do(http.MethodPost, "/v1/agents", agentBody(map[string]any{"tools": tools}))
			if status != http.StatusBadRequest || !strings.Contains(fmt.Sprint(out), "Only one of allowed_domains or blocked_domains may be set.") {
				t.Fatalf("merged conflict: %d %v", status, out)
			}
		}
	}
}

func TestSDKWebToolConfiguration(t *testing.T) {
	s := newTestServer(t)
	c := anthropic.NewClient(option.WithoutEnvironmentDefaults(), option.WithBaseURL(s.url), option.WithAPIKey(testKey), option.WithMaxRetries(0))
	tools := anthropic.BetaManagedAgentsAgentToolset20260401Params{Type: "agent_toolset_20260401", Configs: []anthropic.BetaManagedAgentsAgentToolConfigParamsUnion{
		{OfWebFetch: &anthropic.BetaManagedAgentsWebFetchToolConfigParams{AllowedDomains: []string{"docs.example.com"}, MaxContentTokens: anthropic.Int(100)}},
		{OfWebSearch: &anthropic.BetaManagedAgentsWebSearchToolConfigParams{BlockedDomains: []string{"example.org/guide"}, UserLocation: anthropic.BetaManagedAgentsUserLocationParam{
			City: anthropic.String("Test City"), Country: anthropic.String("US"), Region: anthropic.String("West"), Timezone: anthropic.String("UTC"),
		}}},
	}}
	a, err := c.Beta.Agents.New(t.Context(), anthropic.BetaAgentNewParams{Name: "web", Model: anthropic.BetaManagedAgentsModelConfigParams{ID: "meter"}, Tools: []anthropic.BetaAgentNewParamsToolUnion{{OfAgentToolset20260401: &tools}}})
	if err != nil {
		t.Fatal(err)
	}
	got, err := c.Beta.Agents.Get(t.Context(), a.ID, anthropic.BetaAgentGetParams{})
	if err != nil {
		t.Fatal(err)
	}
	for _, agent := range []*anthropic.BetaManagedAgentsAgent{a, got} {
		if len(agent.Tools) != 1 {
			t.Fatalf("echoed tools: %d", len(agent.Tools))
		}
		configs := agent.Tools[0].AsAgentToolset20260401().Configs
		if len(configs) != 2 {
			t.Fatalf("echoed configs: %d", len(configs))
		}
		f, s := configs[0].AsWebFetch(), configs[1].AsWebSearch()
		if f.MaxContentTokens != 100 || !reflect.DeepEqual(f.AllowedDomains, []string{"docs.example.com"}) || !reflect.DeepEqual(s.BlockedDomains, []string{"example.org/guide"}) {
			t.Fatalf("configs: %+v", configs)
		}
		if l := s.UserLocation; l.City != "Test City" || l.Country != "US" || l.Region != "West" || l.Timezone != "UTC" || l.Type != "approximate" {
			t.Errorf("location: %+v", l)
		}
	}
}
