package acceptance

import (
	_ "embed"
	"strings"
	"testing"

	sdk "github.com/anthropics/anthropic-sdk-go"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/provider"
)

//go:embed testdata/repo.sh
var mockRepository string

// Adapted from CMA_iterate_fix_failing_tests.ipynb and CMA_orchestrate_issue_to_pr.ipynb.
func TestScenarioRepairAndReview(t *testing.T) {
	const run = "sh /mnt/session/uploads/repo.sh "
	const path = "/tmp/add.sh"
	shell := func(id, args string) []provider.Chunk {
		return []provider.Chunk{toolUseChunk(id, "bash", `{"command":"`+run+args+`"}`), doneChunk("tool_use", 8)}
	}
	s := newScenario(t,
		shell("toolu_first", "test"),
		[]provider.Chunk{toolUseChunk("toolu_read", "read", `{"file_path":"/tmp/add.sh"}`), doneChunk("tool_use", 4)},
		[]provider.Chunk{toolUseChunk("toolu_fix", "edit", `{"file_path":"/tmp/add.sh","old_string":"$1 - $2","new_string":"$1 + $2"}`), doneChunk("tool_use", 8)},
		shell("toolu_retest", "test"),
		shell("toolu_open", "open"),
		[]provider.Chunk{textChunk(0, "PR 73 opened"), doneChunk("end_turn", 5)},
		shell("toolu_review", "ci 73"),
		[]provider.Chunk{toolUseChunk("toolu_comment", "edit", `{"file_path":"/tmp/add.sh","old_string":"echo","new_string":"# Add two integers.\necho"}`), doneChunk("tool_use", 8)},
		shell("toolu_recheck", "ci 73"),
		shell("toolu_merge", "merge 73"),
		[]provider.Chunk{textChunk(0, "PR 73 merged"), doneChunk("end_turn", 5)},
	)
	file, err := s.client.Beta.Files.Upload(s.ctx, sdk.BetaFileUploadParams{
		File: sdk.File(strings.NewReader(mockRepository), "repo.sh", "text/plain"),
	})
	if err != nil {
		t.Fatal(err)
	}
	session := s.start(s.toolAgent("maintainer"), sdk.BetaSessionNewParamsResourceUnion{OfFile: &sdk.BetaManagedAgentsFileResourceParams{
		Type: "file", FileID: file.ID, MountPath: sdk.String("repo.sh"),
	}})
	first := session.turn(message(`Issue: the add script gives incorrect sums. The repo is simulated locally.
Run each command exactly as given in a separate bash call. Make only one tool call per turn and wait for the result before the next step.
Start with sh /mnt/session/uploads/repo.sh test to reproduce.
Use read and edit on /tmp/add.sh to fix just the arithmetic operator.
After edit returns, repeat sh /mnt/session/uploads/repo.sh test.
Once it passes run sh /mnt/session/uploads/repo.sh open.
Reply with exactly one plain text line using the PR number from the output. No summary, formatting or trailing punctuation.
PR <number> opened`), "end_turn")
	first.requireSteps(t,
		toolStep{"bash", run + "test", "FAIL 3 + 4 expected 7 got -1", true},
		toolStep{"read", path, "$1 - $2", false},
		toolStep{"edit", path, "", false},
		toolStep{"bash", run + "test", "PASS both sums", false},
		toolStep{"bash", run + "open", "PR 73 opened", false},
	)
	if first.answer != "PR 73 opened" {
		t.Fatalf("first turn: %q", first.answer)
	}
	second := session.turn(message(`Use the PR number you just opened. Call one tool at a time and wait for each result.
In separate bash calls, run sh /mnt/session/uploads/repo.sh ci <number>, address any review feedback using edit on /tmp/add.sh, and repeat CI.
After it passes run sh /mnt/session/uploads/repo.sh merge <number>.
Reply with exactly one plain text line using the PR number from the output. No summary, formatting or trailing punctuation.
PR <number> merged`), "end_turn")
	second.requireSteps(t,
		toolStep{"bash", run + "ci 73", "Review requested", true},
		toolStep{"edit", path, "", false},
		toolStep{"bash", run + "ci 73", "CI and review passed for PR 73", false},
		toolStep{"bash", run + "merge 73", "PR 73 merged", false},
	)
	if got := session.output("add.sh"); strings.TrimSpace(got) != "# Add two integers.\n"+`echo "$(($1 + $2))"` || second.answer != "PR 73 merged" {
		t.Fatalf("merged script %q, answer %q", got, second.answer)
	}
}
