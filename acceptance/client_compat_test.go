//go:build clientcompat

package acceptance

import (
	_ "embed"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/modeltest"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/provider"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/provider/anthropic"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/provider/openai"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sandbox/docker"
)

//go:embed testdata/client.go
var clientSource string

func TestClientCompatibility(t *testing.T) {
	for _, pair := range []struct{ sdk, cli string }{
		{"v1.70.1", "v1.30.0"},
		{"v1.84.0", "v1.44.0"},
		{"v2.24.0", "v2.21.0"},
	} {
		t.Run("sdk-"+pair.sdk+"/ant-"+pair.cli, func(t *testing.T) {
			dir := buildClients(t, pair.sdk, pair.cli)
			s := clientStack(t)
			cmd := exec.CommandContext(t.Context(), filepath.Join(dir, "client"))
			cmd.Dir = dir
			cmd.Env = []string{"HOME=" + dir, "ANTHROPIC_BASE_URL=" + s.url, "ANTHROPIC_API_KEY=" + s.key}
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("client: %v\n%s", err, strings.ReplaceAll(string(out), s.key, "[redacted]"))
			}
		})
	}
}

func clientStack(t *testing.T) *stack {
	t.Helper()
	const live = "RUN_LIVE_CLIENTS"
	if !modeltest.TierEnabled(live) {
		return newStack(t, [][]provider.Chunk{
			{
				toolUseChunk("toolu_log", "read", `{"file_path":"/mnt/session/uploads/app.log","view_range":[1,1]}`),
				toolUseChunk("toolu_other", "read", `{"file_path":"/mnt/session/uploads/app.log","view_range":[2,2]}`),
				doneChunk("tool_use", 10),
			},
			{textChunk(0, `{"team":"billing","deploy":"a3f9c21"}`), doneChunk("end_turn", 8)},
		})
	}
	cfg := modeltest.Endpoint(t, live)
	registry, err := provider.NewRegistry([]provider.Route{{Model: "*", Config: provider.Config{
		Protocol: cfg.Protocol, Model: cfg.Model, BaseURL: cfg.BaseURL, APIKey: cfg.APIKey,
	}}}, map[string]provider.Factory{"anthropic": anthropic.New, "openai": openai.New})
	if err != nil {
		t.Fatal(err)
	}
	sbx, err := docker.New(docker.Config{})
	if err != nil {
		t.Fatal(err)
	}
	return newStackWithRegistry(t, registry, sbx)
}

// Each client has its own module graph. Only the import path changes for Go v2.
func buildClients(t *testing.T, sdk, cli string) string {
	t.Helper()
	dir := t.TempDir()
	const sdkPath = "github.com/anthropics/anthropic-sdk-go"
	module := func(path, version string) string {
		if strings.HasPrefix(version, "v2.") {
			return path + "/v2"
		}
		return path
	}
	sdkModule := module(sdkPath, sdk)
	mod := fmt.Sprintf("module clientprobe\n\ngo 1.26.0\nrequire %s %s\n", sdkModule, sdk)
	source := strings.ReplaceAll(clientSource, sdkPath, sdkModule)
	for name, data := range map[string]string{"go.mod": mod, "main.go": source} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	goCommand := func(args ...string) {
		cmd := exec.CommandContext(t.Context(), "go", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GOWORK=off", "GOBIN="+dir)
		// setup-go sets GOTOOLCHAIN=local. A standalone CLI may require a newer patch.
		if args[0] == "install" {
			cmd.Env = append(cmd.Env, "GOTOOLCHAIN=auto")
		}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("go %v: %v\n%s", args, err, out)
		}
	}
	goCommand("build", "-mod=mod", "-o", "client", ".")
	goCommand("install", module("github.com/anthropics/anthropic-cli", cli)+"/cmd/ant@"+cli)
	return dir
}
