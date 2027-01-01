package main

import (
	"os/exec"
	"strings"
	"testing"
)

// A change to the model client must never change the worker's HTTP behavior.
func TestWorkerDoesNotLinkAnthropicSDK(t *testing.T) {
	out, err := exec.Command("go", "list", "-deps", "-f", "{{with .Module}}{{.Path}}{{end}}", ".").CombinedOutput()
	if err != nil {
		t.Fatalf("list worker dependencies: %v: %s", err, out)
	}
	for _, m := range strings.Fields(string(out)) {
		if m == "github.com/anthropics/anthropic-sdk-go" || strings.HasPrefix(m, "github.com/anthropics/anthropic-sdk-go/") {
			t.Fatalf("worker depends on %s", m)
		}
	}
}
