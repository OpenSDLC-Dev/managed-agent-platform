package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestProductionImportsAcrossBuilds(t *testing.T) {
	root := t.TempDir()
	const helper = "example.local/project/internal/modeltest"
	samples := map[string]string{
		"internal/app/main.go":            "package app\nimport _ \"" + helper + "\"",
		"internal/app/main_plan9.go":      "package app\nimport _ \"" + helper + "\"",
		"internal/app/feature.go":         "//go:build future\n\npackage app\nimport _ \"" + helper + "\"",
		"internal/app/main_test.go":       "package app\nimport _ \"" + helper + "\"",
		"internal/app/testdata/sample.go": "fixture text",
		"internal/modeltest/fixture.go":   "package modeltest\nimport _ \"" + helper + "\"",
		"cmd/app/main.go":                 "package main\nimport _ \"example.net/foreign/modeltest\"",
	}
	for name, body := range samples {
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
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
