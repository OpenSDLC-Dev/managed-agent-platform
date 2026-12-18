package acceptance

import (
	"strings"
	"testing"

	sdk "github.com/anthropics/anthropic-sdk-go"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/provider"
)

// Adapted from CMA_watch_subagents_live.ipynb and cwc-workshops/production-ready-agent's thread route.
func TestScenarioSpecialistStream(t *testing.T) {
	const result = "PHY-742"
	s := newScenario(t,
		[]provider.Chunk{
			toolUseChunk("toolu_assign", "create_agent", `{"agent_name":"specialist","message":"Find the class code."}`),
			toolUseChunk("toolu_wait", "wait_for_agents", `{}`), doneChunk("tool_use", 10),
		},
		[]provider.Chunk{toolUseChunk("toolu_lookup", "lookup", `{}`), doneChunk("tool_use", 6)},
		[]provider.Chunk{textChunk(0, "PHY-"), textChunk(0, "742"), toolUseChunk("toolu_submit", "submit_result", `{"result":"PHY-742"}`), doneChunk("tool_use", 8)},
		[]provider.Chunk{textChunk(0, result), doneChunk("end_turn", 6)},
	)
	specialist := s.agent(sdk.BetaAgentNewParams{
		Name:   "specialist",
		System: sdk.String("Call lookup exactly once to find the class code. When it returns, write a short plain text sentence announcing the code before the submit_result tool call. For submit_result, use only the exact code from lookup."),
		Tools: []sdk.BetaAgentNewParamsToolUnion{{OfCustom: &sdk.BetaManagedAgentsCustomToolParams{
			Type: "custom", Name: "lookup", Description: "Get today's class code.",
			InputSchema: sdk.BetaManagedAgentsCustomToolInputSchemaParam{Properties: map[string]any{}},
		}}},
	})
	coordinator := s.agent(sdk.BetaAgentNewParams{
		Name:       "coordinator",
		System:     sdk.String("You coordinate one agent named specialist. It alone can call lookup to retrieve today's class code. Use create_agent with agent_name specialist and message Find today's class code. Use wait_for_agents until it submits the code, and return only the code verbatim."),
		Tools:      []sdk.BetaAgentNewParamsToolUnion{},
		Multiagent: sdk.BetaManagedAgentsMultiagentParams{Type: "coordinator", Agents: []sdk.BetaManagedAgentsMultiagentRosterEntryParamsUnion{{OfString: sdk.String(specialist)}}},
	})
	session := s.start(coordinator)
	wait := session.turn(message("Ask specialist for today's class code. Reply with only the exact result."), "requires_action")
	call := wait.pendingTool(t, "lookup")
	tid := call.SessionThreadID
	if tid == "" {
		t.Fatal("lookup was not cross-posted from a child thread")
	}
	threads := s.client.Beta.Sessions.Threads
	thread, err := threads.Get(s.ctx, tid, sdk.BetaSessionThreadGetParams{SessionID: session.id})
	if err != nil {
		t.Fatal(err)
	}
	if thread.ID != tid || thread.Agent.ID != specialist || thread.ParentThreadID == "" {
		t.Fatal("lookup came from the wrong thread")
	}

	// Subscribe while the specialist is waiting for our answer, before its next turn can start.
	stream := threads.Events.StreamEvents(s.ctx, tid, sdk.BetaSessionThreadEventStreamParams{SessionID: session.id, EventDeltas: []sdk.BetaManagedAgentsDeltaType{"agent.message"}})
	defer stream.Close()
	resumed := session.answerTool(call.ID, result)
	var received string
	for _, e := range resumed.events {
		if e.Type == "agent.thread_message_received" {
			r := e.AsAgentThreadMessageReceived()
			if r.FromSessionThreadID == tid && len(r.Content) == 1 {
				received = r.Content[0].Text
			}
		}
	}
	if !strings.Contains(received, result) || resumed.answer != result {
		t.Fatalf("coordinator received=%q answer=%q", received, resumed.answer)
	}

	matchesReport := func(sent sdk.BetaManagedAgentsAgentThreadMessageSentEvent) bool {
		return sent.ToSessionThreadID == thread.ParentThreadID && len(sent.Content) == 1 && sent.Content[0].Text == received
	}
	var previewID, preview, sentID string
	var delivered, reconciled bool
	for stream.Next() {
		e := stream.Current()
		switch e.Type {
		case "user.custom_tool_result":
			r := e.AsUserCustomToolResult()
			delivered = r.CustomToolUseID == call.ID && !r.IsError && len(r.Content) == 1 && r.Content[0].Text == result
		case "event_start":
			previewID = e.AsEventStart().Event.ID
			preview = ""
		case "event_delta":
			d := e.AsEventDelta()
			if previewID == "" || d.EventID != previewID {
				t.Fatal("orphaned specialist delta")
			}
			preview += d.Delta.Content.Text
		case "agent.message":
			m := e.AsAgentMessage()
			var text strings.Builder
			for _, block := range m.Content {
				text.WriteString(block.Text)
			}
			if m.ID != previewID || preview == "" || !strings.HasPrefix(text.String(), preview) || (s.scripted != nil && preview != result) {
				t.Fatal("specialist preview did not match the buffered message")
			}
			reconciled = true
		case "agent.thread_message_sent":
			sent := e.AsAgentThreadMessageSent()
			if !matchesReport(sent) {
				t.Fatal("specialist reported to the wrong thread or sent the wrong result")
			}
			sentID = sent.ID
		}
		if sentID != "" || e.Type == "session.thread_status_idle" {
			break
		}
	}
	if !delivered || !reconciled || sentID == "" {
		t.Fatalf("specialist stream: delivered=%t reconciled=%t sent=%q err=%v", delivered, reconciled, sentID, stream.Err())
	}
	log := threads.Events.ListAutoPaging(s.ctx, tid, sdk.BetaSessionThreadEventListParams{SessionID: session.id})
	var persisted bool
	for log.Next() {
		e := log.Current()
		if e.Type == "event_start" || e.Type == "event_delta" {
			t.Fatal("history contains transient previews")
		}
		if e.Type == "agent.thread_message_sent" && e.ID == sentID {
			if !matchesReport(e.AsAgentThreadMessageSent()) {
				t.Fatal("specialist report changed in history")
			}
			persisted = true
		}
	}
	if log.Err() != nil || !persisted {
		t.Fatalf("missing specialist report in history: %v", log.Err())
	}
}
