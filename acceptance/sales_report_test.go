package acceptance

import (
	"context"
	"io"
	"strings"
	"testing"
	"time"

	sdk "github.com/anthropics/anthropic-sdk-go"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/provider"
)

// Adapted from claude-cookbooks/managed_agents/data_analyst_agent.ipynb and
// cwc-workshops/ship-your-first-managed-agent/solutions/agent.py (download_outputs).
func TestScenarioSalesReport(t *testing.T) {
	const csv = "region,units\nnorth,19\nsouth,7\nnorth,23\n"
	const input = "/mnt/session/uploads/sales.csv"
	const output = "/mnt/session/outputs/summary.txt"
	s := newScenario(t,
		[]provider.Chunk{toolUseChunk("toolu_data", "read", `{"file_path":"`+input+`"}`), doneChunk("tool_use", 6)},
		[]provider.Chunk{toolUseChunk("toolu_report", "write", `{"file_path":"`+output+`","content":"north=42\nsouth=7\n"}`), doneChunk("tool_use", 8)},
		[]provider.Chunk{textChunk(0, "done"), doneChunk("end_turn", 2)},
	)
	file, err := s.client.Beta.Files.Upload(s.ctx, sdk.BetaFileUploadParams{
		File: sdk.File(strings.NewReader(csv), "sales.csv", "text/csv"),
	})
	if err != nil {
		t.Fatal(err)
	}
	agent := s.toolAgent("sales-analyst")
	session := s.start(agent, sdk.BetaSessionNewParamsResourceUnion{OfFile: &sdk.BetaManagedAgentsFileResourceParams{
		Type: "file", FileID: file.ID, MountPath: sdk.String("sales.csv"),
	}})
	turn := session.turn(message("Use read on "+input+". Sum units by region. Use write to create "+output+" with one region=total per line in alphabetical order. No header or spaces. Then reply done."), "end_turn")
	for _, row := range strings.Split(strings.TrimSpace(csv), "\n") {
		// The read tool prefixes each line with its number and a tab.
		turn.requireFileTool(t, "read", input, "\t"+row+"\n")
	}
	turn.requireFileTool(t, "write", output, "")
	report := session.output("summary.txt")
	if strings.TrimSpace(report) != "north=42\nsouth=7" {
		t.Fatalf("unexpected sales totals: %q", report)
	}
	other := s.start(agent)
	if files := other.files(s.ctx); len(files) != 0 {
		t.Fatalf("another session listed %d files", len(files))
	}
}

func (s *scenarioSession) files(ctx context.Context) []sdk.BetaFileMetadata {
	s.t.Helper()
	page, err := s.client.Beta.Files.List(ctx, sdk.BetaFileListParams{
		ScopeID: sdk.String(s.id), Betas: []sdk.AnthropicBeta{sdk.AnthropicBetaManagedAgents2026_04_01},
	})
	if err != nil {
		s.t.Fatal(err)
	}
	return page.Data
}

func (s *scenarioSession) output(name string) string {
	s.t.Helper()
	// Idle schedules the output harvest. It can finish after the idle event.
	ctx, cancel := context.WithTimeout(s.ctx, 30*time.Second)
	defer cancel()
	for {
		for _, file := range s.files(ctx) {
			if file.Filename != name {
				continue
			}
			if file.Scope.Type != "session" || file.Scope.ID != s.id || !file.Downloadable {
				s.t.Fatalf("wrong scope or availability for %s", name)
			}
			resp, err := s.client.Beta.Files.Download(ctx, file.ID, sdk.BetaFileDownloadParams{})
			if err != nil {
				s.t.Fatal(err)
			}
			defer resp.Body.Close()
			data, err := io.ReadAll(resp.Body)
			if err != nil || int64(len(data)) != file.SizeBytes {
				s.t.Fatalf("download %s: %v, got %d bytes, want %d", name, err, len(data), file.SizeBytes)
			}
			return string(data)
		}
		select {
		case <-ctx.Done():
			s.t.Fatalf("missing session output %s", name)
		case <-time.After(100 * time.Millisecond):
		}
	}
}
