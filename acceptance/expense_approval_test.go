package acceptance

import (
	"errors"
	"net/http"
	"strings"
	"testing"

	sdk "github.com/anthropics/anthropic-sdk-go"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/provider"
)

// Adapted from claude-cookbooks/managed_agents/CMA_gate_human_in_the_loop.ipynb.
func TestScenarioExpenseApproval(t *testing.T) {
	for _, decision := range []string{"approved", "denied"} {
		t.Run(decision, func(t *testing.T) {
			result := decision + " R-47"
			s := newScenario(t,
				[]provider.Chunk{toolUseChunk("toolu_review", "escalate", `{"receipt_id":"R-47"}`), doneChunk("tool_use", 8)},
				[]provider.Chunk{textChunk(0, result), doneChunk("end_turn", 6)},
			)
			agent := s.agent(sdk.BetaAgentNewParams{
				Name: "expense-review",
				Tools: []sdk.BetaAgentNewParamsToolUnion{{OfCustom: &sdk.BetaManagedAgentsCustomToolParams{
					Type: "custom", Name: "escalate", Description: "Send a receipt to a human reviewer for a decision.",
					InputSchema: sdk.BetaManagedAgentsCustomToolInputSchemaParam{
						Properties: map[string]any{"receipt_id": map[string]string{"type": "string"}}, Required: []string{"receipt_id"},
					},
				}}},
			})
			session := s.start(agent)
			wait := session.turn(message("Call escalate once for receipt R-47. Wait for the human decision. Reply with the exact tool result and nothing else."), "requires_action")
			call := wait.pendingTool(t, "escalate")
			if call.Input["receipt_id"] != "R-47" || call.SessionThreadID != "" {
				t.Fatal("expected a primary-thread escalation for R-47")
			}
			id := call.ID
			err := session.send(message("Continue without a decision."))
			var rejected *sdk.Error
			if !errors.As(err, &rejected) || rejected.StatusCode != http.StatusBadRequest || !strings.Contains(err.Error(), id) {
				t.Fatalf("expected a refusal naming the pending escalation, got %v", err)
			}
			resumed := session.answerTool(id, result)
			var matched int
			for _, e := range resumed.events {
				if e.Type == "user.custom_tool_result" {
					r := e.AsUserCustomToolResult()
					if r.CustomToolUseID == id && !r.IsError && len(r.Content) == 1 && r.Content[0].Text == result {
						matched++
					}
				}
			}
			if matched != 1 || resumed.answer != result {
				t.Fatalf("decision %q: matched=%d answer=%q", result, matched, resumed.answer)
			}
		})
	}
}
