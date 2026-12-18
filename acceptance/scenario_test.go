package acceptance

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	sdk "github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
	"github.com/anthropics/anthropic-sdk-go/packages/ssestream"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/provider"
)

type scenario struct {
	t        *testing.T
	ctx      context.Context
	client   sdk.Client
	envID    string
	scripted *scriptedModel
}

func newScenario(t *testing.T, scripts ...[]provider.Chunk) *scenario {
	t.Helper()
	stack := modelStack(t, "RUN_LIVE_SCENARIOS", scripts)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	t.Cleanup(cancel)
	client := sdk.NewClient(option.WithoutEnvironmentDefaults(), option.WithBaseURL(stack.url), option.WithAPIKey(stack.key), option.WithMaxRetries(0))
	env, err := client.Beta.Environments.New(ctx, sdk.BetaEnvironmentNewParams{Name: "workshop"})
	if err != nil {
		t.Fatal(err)
	}
	return &scenario{t: t, ctx: ctx, client: client, envID: env.ID, scripted: stack.scripted}
}

func (s *scenario) agent(p sdk.BetaAgentNewParams) string {
	s.t.Helper()
	p.Model.ID = "scenario-model"
	agent, err := s.client.Beta.Agents.New(s.ctx, p)
	if err != nil {
		s.t.Fatal(err)
	}
	return agent.ID
}

type scenarioSession struct {
	*scenario
	id     string
	stream *ssestream.Stream[sdk.BetaManagedAgentsStreamSessionEventsUnion]
}

func (s *scenario) start(agent string, resources ...sdk.BetaSessionNewParamsResourceUnion) *scenarioSession {
	s.t.Helper()
	return s.startAgent(sdk.BetaSessionNewParamsAgentUnion{OfString: sdk.String(agent)}, resources...)
}

func (s *scenario) startAgent(agent sdk.BetaSessionNewParamsAgentUnion, resources ...sdk.BetaSessionNewParamsResourceUnion) *scenarioSession {
	s.t.Helper()
	session, err := s.client.Beta.Sessions.New(s.ctx, sdk.BetaSessionNewParams{
		Agent: agent, EnvironmentID: s.envID, Resources: resources,
	})
	if err != nil {
		s.t.Fatal(err)
	}
	stream := s.client.Beta.Sessions.Events.StreamEvents(s.ctx, session.ID, sdk.BetaSessionEventStreamParams{})
	s.t.Cleanup(func() { stream.Close() })
	return &scenarioSession{scenario: s, id: session.ID, stream: stream}
}

func message(text string) sdk.BetaManagedAgentsEventParamsUnion {
	return sdk.BetaManagedAgentsEventParamsUnion{OfUserMessage: &sdk.BetaManagedAgentsUserMessageEventParams{
		Type: "user.message", Content: []sdk.BetaManagedAgentsUserMessageEventParamsContentUnion{{OfText: &sdk.BetaManagedAgentsTextBlockParam{Type: "text", Text: text}}},
	}}
}

func (s *scenarioSession) send(input sdk.BetaManagedAgentsEventParamsUnion) error {
	_, err := s.client.Beta.Sessions.Events.Send(s.ctx, s.id, sdk.BetaSessionEventSendParams{Events: []sdk.BetaManagedAgentsEventParamsUnion{input}})
	return err
}

type scenarioTurn struct {
	events  []sdk.BetaManagedAgentsStreamSessionEventsUnion
	pending []string
	answer  string
}

func (s *scenarioSession) turn(input sdk.BetaManagedAgentsEventParamsUnion, wantStop string) scenarioTurn {
	s.t.Helper()
	if err := s.send(input); err != nil {
		s.t.Fatal(err)
	}
	var turn scenarioTurn
	for s.stream.Next() {
		e := s.stream.Current()
		turn.events = append(turn.events, e)
		switch e.Type {
		case "agent.message":
			var b strings.Builder
			for _, block := range e.AsAgentMessage().Content {
				b.WriteString(block.Text)
			}
			turn.answer = strings.TrimSpace(b.String())
		case "session.status_idle":
			stop := e.AsSessionStatusIdle().StopReason
			if stop.Type != wantStop {
				s.t.Fatalf("session stopped with %q, want %q", stop.Type, wantStop)
			}
			turn.pending = stop.EventIDs
			return turn
		case "session.error", "session.status_terminated":
			s.t.Fatalf("unexpected %s", e.Type)
		}
	}
	s.t.Fatalf("stream ended before idle: %v", s.stream.Err())
	return turn
}

func (s *scenario) toolAgent(name string) string {
	s.t.Helper()
	return s.agent(sdk.BetaAgentNewParams{
		Name:  name,
		Tools: []sdk.BetaAgentNewParamsToolUnion{{OfAgentToolset20260401: &sdk.BetaManagedAgentsAgentToolset20260401Params{Type: "agent_toolset_20260401"}}},
	})
}

type toolStep struct {
	name, target, evidence string
	failed                 bool
}

func (turn scenarioTurn) requireFileTool(t *testing.T, name, path, evidence string) {
	t.Helper()
	turn.requireSteps(t, toolStep{name: name, target: path, evidence: evidence})
}

// A step must start after the preceding result, even if tools run in parallel.
func (turn scenarioTurn) requireSteps(t *testing.T, steps ...toolStep) {
	t.Helper()
nextStep:
	for _, step := range steps {
		field := "file_path"
		if step.name == "bash" {
			field = "command"
		}
		pending := map[string]bool{}
		for i, e := range turn.events {
			switch e.Type {
			case "agent.tool_use":
				call := e.AsAgentToolUse()
				if call.ID != "" && call.Name == step.name && call.Input[field] == step.target {
					pending[call.ID] = true
				}
			case "agent.tool_result":
				r := e.AsAgentToolResult()
				if !pending[r.ToolUseID] {
					continue
				}
				delete(pending, r.ToolUseID)
				if r.IsError != step.failed {
					continue
				}
				for _, block := range r.Content {
					if strings.Contains(block.Text, step.evidence) {
						turn.events = turn.events[i+1:]
						continue nextStep
					}
				}
			}
		}
		t.Fatalf("missing %s result for %s (is_error=%t, want %q)", step.name, step.target, step.failed, step.evidence)
	}
}

func (turn scenarioTurn) pendingTool(t *testing.T, name string) sdk.BetaManagedAgentsAgentCustomToolUseEvent {
	t.Helper()
	var calls []sdk.BetaManagedAgentsAgentCustomToolUseEvent
	for _, e := range turn.events {
		if e.Type == "agent.custom_tool_use" {
			calls = append(calls, e.AsAgentCustomToolUse())
		}
	}
	if len(calls) != 1 || calls[0].Name != name || calls[0].ID == "" || len(turn.pending) != 1 || turn.pending[0] != calls[0].ID {
		t.Fatalf("expected one pending %s, got %d calls and %v", name, len(calls), turn.pending)
	}
	return calls[0]
}

func (s *scenarioSession) answerTool(id, result string) scenarioTurn {
	s.t.Helper()
	reply := sdk.BetaManagedAgentsEventParamsOfUserCustomToolResult(id)
	reply.OfUserCustomToolResult.Type = "user.custom_tool_result"
	reply.OfUserCustomToolResult.Content = []sdk.BetaManagedAgentsUserCustomToolResultEventParamsContentUnion{
		{OfText: &sdk.BetaManagedAgentsTextBlockParam{Type: "text", Text: result}},
	}
	turn := s.turn(reply, "end_turn")
	if s.scripted != nil {
		s.scripted.requireToolReply(s.t, id, result)
	}
	return turn
}

// The script can give the right answer even when replay loses the tool result.
func (p *scriptedModel) requireToolReply(t *testing.T, id, result string) {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, msg := range p.inputs {
		var blocks []struct {
			Type      string
			ToolUseID string `json:"tool_use_id"`
			IsError   bool   `json:"is_error"`
			Content   json.RawMessage
		}
		if msg.Role != "user" || json.Unmarshal(msg.Content, &blocks) != nil {
			continue
		}
		for _, b := range blocks {
			if b.Type == "tool_result" && b.ToolUseID == id && !b.IsError {
				var content []sdk.BetaManagedAgentsTextBlock
				if json.Unmarshal(b.Content, &content) == nil && len(content) == 1 && content[0].Text == result {
					return
				}
			}
		}
	}
	t.Fatalf("model never received the expected tool result for %s", id)
}
