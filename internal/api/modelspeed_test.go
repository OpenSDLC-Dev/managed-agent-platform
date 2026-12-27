package api_test

import (
	"net/http"
	"testing"
)

func wantModelSpeed(t *testing.T, agent map[string]any, want string) {
	t.Helper()
	model, _ := agent["model"].(map[string]any)
	if model["speed"] != want {
		t.Errorf("model = %v, want speed %q", model, want)
	}
}

func TestDefaultSpeedIsResponseOnly(t *testing.T) {
	s := newTestServer(t)
	a := createAgent(t, s, map[string]any{"name": "speed", "model": map[string]any{"id": "custom", "effort": "high"}})
	id := a["id"].(string)
	wantModelSpeed(t, a, "standard")
	wantEffort(t, a, "high")
	_, versions := s.do(http.MethodGet, "/v1/agents/"+id+"/versions", nil)
	wantModelSpeed(t, listData(t, versions)[0], "standard")
	env := createEnvironment(t, s, map[string]any{"name": "speed"})["id"]
	session := createSession(t, s, map[string]any{"agent": id, "environment_id": env})
	sid := session["id"].(string)
	wantModelSpeed(t, session["agent"].(map[string]any), "standard")
	child := insertChild(t, s, sid, "running")
	threads := listThreads(t, s, sid)
	if len(threads) != 2 {
		t.Fatalf("got %d threads", len(threads))
	}
	for _, th := range threads {
		wantModelSpeed(t, th["agent"].(map[string]any), "standard")
	}
	for _, tc := range []struct{ query, id string }{
		{`SELECT spec->'model' FROM agents WHERE id=$1`, id},
		{`SELECT spec->'model' FROM agent_versions WHERE agent_id=$1 AND version=1`, id},
		{`SELECT resolved_agent->'model' FROM sessions WHERE id=$1`, sid},
		{`SELECT agent->'model' FROM session_threads WHERE id=$1`, child},
	} {
		var stored map[string]any
		if err := s.pool.QueryRow(t.Context(), tc.query, tc.id).Scan(&stored); err != nil {
			t.Fatal(err)
		}
		if _, exists := stored["speed"]; exists || stored["id"] == nil {
			t.Errorf("stored model changed: %v", stored)
		}
	}
	wantSpeedAfterToolsUpdate(t, s, sid, "standard")
	var model map[string]any
	if err := s.pool.QueryRow(t.Context(), `SELECT resolved_agent->'model' FROM sessions WHERE id=$1`, sid).Scan(&model); err != nil {
		t.Fatal(err)
	}
	if _, exists := model["speed"]; exists || model["id"] != "custom" {
		t.Errorf("tools-only update changed the stored model: %v", model)
	}

	// Historical event payloads are immutable even when a fresh read
	// of the same agent projects a default.
	eventID := appendEvent(t, s, sid, "session.updated", `{"agent":{"model":{"id":"custom"},"tools":[]}}`)
	_, events := s.do(http.MethodGet, "/v1/sessions/"+sid+"/events", nil)
	for _, ev := range listData(t, events) {
		if ev["id"] == eventID {
			model := ev["agent"].(map[string]any)["model"].(map[string]any)
			if _, exists := model["speed"]; exists || model["id"] != "custom" {
				t.Errorf("historical event changed: %v", model)
			}
			return
		}
	}
	t.Fatal("missing historical event")
}

func TestSessionSpeedOverride(t *testing.T) {
	s := newTestServer(t)
	id, env := fixture(t, s)
	session := createSession(t, s, map[string]any{"agent": map[string]any{
		"type": "agent_with_overrides", "id": id, "model": map[string]any{"id": "custom", "speed": "fast"},
	}, "environment_id": env})
	sid := session["id"].(string)
	wantModelSpeed(t, session["agent"].(map[string]any), "fast")
	wantModelSpeed(t, listThreads(t, s, sid)[0]["agent"].(map[string]any), "fast")
	wantSpeedAfterToolsUpdate(t, s, sid, "fast")
}

func wantSpeedAfterToolsUpdate(t *testing.T, s *tserver, sid, want string) {
	t.Helper()
	status, updated := s.do(http.MethodPost, "/v1/sessions/"+sid, map[string]any{"agent": map[string]any{"tools": []any{map[string]any{"type": "agent_toolset_20260401"}}}})
	if status != http.StatusOK {
		t.Fatalf("session update: %d %v", status, updated)
	}
	wantModelSpeed(t, updated["agent"].(map[string]any), want)
	_, events := s.do(http.MethodGet, "/v1/sessions/"+sid+"/events", nil)
	for _, ev := range listData(t, events) {
		if ev["type"] == "session.updated" {
			wantModelSpeed(t, ev["agent"].(map[string]any), want)
			return
		}
	}
	t.Fatal("missing session.updated")
}
