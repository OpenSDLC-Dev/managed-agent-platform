package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func writeSources(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for name, body := range files {
		file := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(file), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestProductionImportsAcrossBuilds(t *testing.T) {
	root := t.TempDir()
	const helper = "example.local/project/internal/modeltest"
	samples := map[string]string{
		"internal/app/main.go":            "package app\nimport _ \"" + helper + "\"",
		"internal/app/main_plan9.go":      "package app\nimport _ \"" + helper + "\"",
		"internal/app/_scratch.go":        "package app\nimport _ \"" + helper + "\"",
		"internal/app/.scratch.go":        "package app\nimport _ \"" + helper + "\"",
		"internal/app/feature.go":         "//go:build future\n\npackage app\nimport _ \"" + helper + "\"",
		"internal/app/main_test.go":       "package app\nimport _ \"" + helper + "\"",
		"internal/app/testdata/sample.go": "fixture text",
		"internal/modeltest/fixture.go":   "package modeltest\nimport _ \"" + helper + "\"",
		"cmd/app/main.go":                 "package main\nimport _ \"example.net/foreign/modeltest\"",
	}
	writeSources(t, root, samples)
	got, err := violations(root, "example.local/project", map[string]bool{"internal/modeltest": true})
	if err != nil {
		t.Fatal(err)
	}
	want := "internal/app/feature.go\ninternal/app/main.go\ninternal/app/main_plan9.go"
	var names []string
	for _, hit := range got {
		name, path, _ := strings.Cut(hit, ": ")
		if path != helper {
			t.Errorf("unexpected import %q", path)
		}
		names = append(names, name)
	}
	if strings.Join(names, "\n") != want {
		t.Fatalf("violations = %v", got)
	}
}

func TestWorkspaceChecksImportsAndCoverageInTheCurrentModule(t *testing.T) {
	root := t.TempDir()
	exe := filepath.Join(root, "testimports.exe")
	if out, err := exec.Command("go", "build", "-o", exe, ".").CombinedOutput(); err != nil {
		t.Fatalf("build testimports: %v\n%s", err, out)
	}
	const module = "example.test/platform"
	writeSources(t, root, map[string]string{
		"go.work":                            "go 1.26.0\nuse (\n ./platform\n ./peer\n)\n",
		"peer/go.mod":                        "module example.test/peer\ngo 1.26.0\n",
		"platform/go.mod":                    "module " + module + "\ngo 1.26.0\n",
		"platform/cmd/app/main.go":           "package main\nimport _ \"" + module + "/internal/pgtest\"\nfunc main() {}\n",
		"platform/internal/domain/model.go":  "package domain\n",
		"platform/internal/pgtest/helper.go": "package pgtest\n",
	})
	t.Setenv("GOWORK", filepath.Join(root, "go.work"))
	run := func(args ...string) (string, error) {
		cmd := exec.Command(exe, args...)
		cmd.Dir = filepath.Join(root, "platform")
		out, err := cmd.CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}
	if out, err := run(); err == nil || !strings.Contains(out, "cmd/app/main.go: "+module+"/internal/pgtest") {
		t.Errorf("test-helper import: %q, %v", out, err)
	}
	if out, err := run("-cover"); err != nil || out != module+"/internal/domain" {
		t.Errorf("coverage packages: %q, %v", out, err)
	}
}
