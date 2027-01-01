package main

import (
	"os/exec"
	"strings"
	"testing"
)

// The Managed Agents compatibility suite keeps its own SDK generation.
// Production model turns must link only the Messages adapter's generation.
func TestBrainLinksOnlyAnthropicSDKV2(t *testing.T) {
	const sdk = "github.com/anthropics/anthropic-sdk-go"
	out, err := exec.Command("go", "list", "-deps", "-f", "{{with .Module}}{{.Path}}{{end}}", ".").CombinedOutput()
	if err != nil {
		t.Fatalf("list brain dependencies: %v: %s", err, out)
	}
	found := false
	for _, module := range strings.Fields(string(out)) {
		switch {
		case module == sdk+"/v2":
			found = true
		case module == sdk || strings.HasPrefix(module, sdk+"/"):
			t.Fatalf("brain links unexpected SDK module %s", module)
		}
	}
	if !found {
		t.Fatal("brain does not link the Anthropic v2 Messages client")
	}
}
