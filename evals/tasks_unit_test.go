package evals

import (
	"slices"
	"strings"
	"testing"
)

// IDs also key the grader's output files. Preserve their names and order.
func TestTaskSetIsPinned(t *testing.T) {
	want := []string{
		"fib-quickstart", "echo-notool", "shell-state",
		"edit-config", "needle-search", "perm-allow", "perm-deny",
		"exit-code", "journal-multiturn", "view-range", "skill-answer",
		"file-answer", "repo-answer", "mcp-answer", "outcome-satisfy", "outcome-revise",
		"coordinator-team", "memory-recall", "memory-write",
	}

	got := make([]string, 0, len(want))
	seen := map[string]int{}
	for _, task := range tasks() {
		got = append(got, task.ID)
		seen[task.ID]++
	}
	for _, id := range got {
		if seen[id] > 1 {
			t.Errorf("trial ID %q is registered %d times; an ID keys the report's rows "+
				"and its transcript file, so duplicates merge two trials' evidence", id, seen[id])
			seen[id] = 1 // reported once
		}
	}
	if !slices.Equal(got, want) {
		t.Fatalf("registered task IDs %v, want %v", got, want)
	}
	t.Logf("%d registered tasks: %s", len(got), strings.Join(got, ", "))
}

func TestRegisteredTrialsHaveGraders(t *testing.T) {
	for _, task := range tasks() {
		t.Run(task.ID, func(t *testing.T) {
			if len(task.Graders) == 0 {
				t.Fatal("registered task has no task-specific grader")
			}
			for _, grader := range task.Graders {
				if grader.Name == "" || grader.Check == nil {
					t.Errorf("incomplete grader %q", grader.Name)
				}
				switch grader.Class {
				case Platform, Model, Either:
				default:
					t.Errorf("unknown failure class %q for %q", grader.Class, grader.Name)
				}
			}
		})
	}
}
