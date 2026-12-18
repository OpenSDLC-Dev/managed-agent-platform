package acceptance

import (
	"context"
	"strings"
	"testing"
	"time"

	sdk "github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
	"github.com/anthropics/anthropic-sdk-go/packages/ssestream"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/provider"
)

type scenario struct {
	t      *testing.T
	ctx    context.Context
	client sdk.Client
	envID  string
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
	return &scenario{t: t, ctx: ctx, client: client, envID: env.ID}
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
	session, err := s.client.Beta.Sessions.New(s.ctx, sdk.BetaSessionNewParams{
		Agent: sdk.BetaSessionNewParamsAgentUnion{OfString: sdk.String(agent)}, EnvironmentID: s.envID, Resources: resources,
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

// Match a successful result to the call for this path, even with overlapping calls.
func (turn scenarioTurn) requireFileTool(t *testing.T, name, path, evidence string) {
	t.Helper()
	pending := map[string]bool{}
	for _, e := range turn.events {
		switch e.Type {
		case "agent.tool_use":
			call := e.AsAgentToolUse()
			if call.ID != "" && call.Name == name && call.Input["file_path"] == path {
				pending[call.ID] = true
			}
		case "agent.tool_result":
			r := e.AsAgentToolResult()
			if !pending[r.ToolUseID] {
				continue
			}
			delete(pending, r.ToolUseID)
			if !r.IsError {
				for _, block := range r.Content {
					if strings.Contains(block.Text, evidence) {
						return
					}
				}
			}
		}
	}
	t.Fatalf("no successful %s result for %s with expected content", name, path)
}
