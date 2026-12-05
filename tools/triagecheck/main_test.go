package main

import (
	"encoding/json"
	"testing"
)

func TestTriageReplyContract(t *testing.T) {
	for _, tt := range []struct {
		name  string
		plan  bool
		patch map[string]any
		valid bool
	}{
		{"localized work", false, map[string]any{"direct_tasks": []string{"update the command"}}, true},
		{"wire decision", true, map[string]any{"plan_scope_suggestion": "Settle the wire format."}, true},
		{"plan lacks scope", true, nil, false},
		{"localized work lacks tasks", false, nil, false},
		{"conflicting outputs", true, map[string]any{"plan_scope_suggestion": "wire format", "direct_tasks": []string{"implement"}}, false},
		{"unknown field", false, map[string]any{"direct_tasks": []string{"implement"}, "extra": true}, false},
		{"invalid complexity", true, map[string]any{"plan_scope_suggestion": "scope", "complexity": "maybe"}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			reply := map[string]any{"issue": 42, "needs_plan": tt.plan, "reasoning": "The interface is the boundary.",
				"complexity": "low", "dependencies": []string{}, "open_questions": []string{}}
			for k, v := range tt.patch {
				reply[k] = v
			}
			buf, err := json.Marshal(reply)
			if err != nil {
				t.Fatal(err)
			}
			if err := validate(buf); (err == nil) != tt.valid {
				t.Fatalf("validate = %v, want valid = %t", err, tt.valid)
			}
		})
	}
}
