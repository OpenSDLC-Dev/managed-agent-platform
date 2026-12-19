package acceptance

import (
	"crypto/rand"
	"strings"
	"testing"

	sdk "github.com/anthropics/anthropic-sdk-go"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/provider"
)

// Adapted from claude-cookbooks/managed_agents/CMA_remember_user_preferences.ipynb.
func TestScenarioReturningShopper(t *testing.T) {
	const path = "/mnt/memory/preferences/color.md"
	color := "mint-" + rand.Text()[:8]
	s := newScenario(t,
		[]provider.Chunk{toolUseChunk("toolu_save", "write", `{"file_path":"`+path+`","content":"`+color+`"}`), doneChunk("tool_use", 8)},
		[]provider.Chunk{textChunk(0, "saved"), doneChunk("end_turn", 2)},
		[]provider.Chunk{toolUseChunk("toolu_recall", "read", `{"file_path":"`+path+`"}`), doneChunk("tool_use", 6)},
		[]provider.Chunk{textChunk(0, color), doneChunk("end_turn", 6)},
	)
	store, err := s.client.Beta.MemoryStores.New(s.ctx, sdk.BetaMemoryStoreNewParams{Name: "preferences"})
	if err != nil {
		t.Fatal(err)
	}
	agent := s.toolAgent("shopper")
	visit := func(access sdk.BetaManagedAgentsMemoryStoreResourceParamAccess) *scenarioSession {
		return s.start(agent, sdk.BetaSessionNewParamsResourceUnion{OfMemoryStore: &sdk.BetaManagedAgentsMemoryStoreResourceParam{
			Type: "memory_store", MemoryStoreID: store.ID, Access: access,
		}})
	}
	first := visit("read_write")
	save := first.turn(message("Remember my favorite color code. Call write once with file_path="+path+" and content exactly \""+color+"\" (no quotes, label, spaces or other text). Then reply saved."), "end_turn")
	save.requireFileTool(t, "write", path, "")
	page, err := s.client.Beta.MemoryStores.Memories.List(s.ctx, store.ID, sdk.BetaMemoryStoreMemoryListParams{View: "full"})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Data) != 1 {
		t.Fatalf("first visit stored %d memories, want one", len(page.Data))
	}
	if item := page.Data[0]; item.Path != "/color.md" || strings.TrimSpace(item.Content) != color {
		t.Fatalf("stored preference %q at %q, want %q at /color.md", item.Content, item.Path, color)
	}
	second := visit("read_only")
	if second.id == first.id {
		t.Fatal("the return visit reused the first session")
	}
	recall := second.turn(message("Use read on "+path+" to find my favorite color code. Reply with the complete file contents, including the prefix and punctuation. Omit line numbers and explanations."), "end_turn")
	recall.requireFileTool(t, "read", path, color)
	if recall.answer != color {
		t.Fatalf("return visit recalled %q, want %q", recall.answer, color)
	}
}
