package acceptance

import (
	"strings"
	"testing"

	sdk "github.com/anthropics/anthropic-sdk-go"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/provider"
)

// Adapted from CMA_prompt_versioning_and_rollback.ipynb, tickets TKT-1001 and TKT-1006.
func TestScenarioPromptRollback(t *testing.T) {
	const instructions = "You classify support tickets. Return exactly one lowercase label from billing, auth, api-platform. No explanation.\nSSO login problems => auth\nAPI usage invoice disputes => "
	const v1 = instructions + "billing"
	const v2 = instructions + "api-platform"
	const invoice = "My API usage invoice lists double the requests we made."
	const login = "SSO login redirects to a blank page."
	s := newScenario(t)
	if p := s.scripted; p != nil {
		// Classify from the actual model request, independent of session creation order.
		p.mu.Lock()
		p.respond = func(req provider.Request) []provider.Chunk {
			team := "unknown"
			if len(req.Messages) == 1 && req.Messages[0].Role == "user" {
				ticket := string(req.Messages[0].Content)
				switch {
				case strings.Contains(ticket, login) && (req.System == v1 || req.System == v2):
					team = "auth"
				case strings.Contains(ticket, invoice) && req.System == v1:
					team = "billing"
				case strings.Contains(ticket, invoice) && req.System == v2:
					team = "api-platform"
				}
			}
			return []provider.Chunk{textChunk(0, team), doneChunk("end_turn", 3)}
		}
		p.mu.Unlock()
	}
	id := s.agent(sdk.BetaAgentNewParams{Name: "triage", System: sdk.String(v1)})
	score := func(version int64) int {
		t.Helper()
		pin := sdk.BetaSessionNewParamsAgentUnion{OfBetaManagedAgentsAgents: &sdk.BetaManagedAgentsAgentParams{Type: "agent", ID: id, Version: sdk.Int(version)}}
		hits := 0
		for _, ticket := range []struct{ text, team string }{{invoice, "billing"}, {login, "auth"}} {
			session := s.startAgent(pin)
			snapshot, err := s.client.Beta.Sessions.Get(s.ctx, session.id, sdk.BetaSessionGetParams{})
			if err != nil {
				t.Fatal(err)
			}
			if snapshot.Agent.ID != id || snapshot.Agent.Version != version {
				t.Fatalf("expected triage v%d, got %s v%d", version, snapshot.Agent.ID, snapshot.Agent.Version)
			}
			got := session.turn(message("Classify this ticket according to your routing table. Reply with the label alone.\n"+ticket.text), "end_turn").answer
			if got == ticket.team {
				hits++
				continue
			}
			if version != 2 || ticket.text != invoice || got != "api-platform" {
				t.Fatalf("v%d routed %q to %q", version, ticket.text, got)
			}
		}
		return hits
	}
	before := score(1)
	updated, err := s.client.Beta.Agents.Update(s.ctx, id, sdk.BetaAgentUpdateParams{Version: sdk.Int(1), System: sdk.String(v2)})
	if err != nil {
		t.Fatal(err)
	}
	if updated.Version != 2 {
		t.Fatalf("updated agent version %d, want 2", updated.Version)
	}
	after := score(2)
	rollback := score(1)
	if before != 2 || after != 1 || rollback != 2 {
		t.Fatalf("ticket scores before update, after update and after rollback = %d, %d, %d (out of 2)", before, after, rollback)
	}
	latest, err := s.client.Beta.Agents.Get(s.ctx, id, sdk.BetaAgentGetParams{})
	if err != nil {
		t.Fatal(err)
	}
	if latest.Version != 2 || latest.System != v2 {
		t.Fatal("pinning the rollback changed the latest agent version")
	}
}
