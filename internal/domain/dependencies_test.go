package domain

import (
	"fmt"
	"go/build"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func productionSource(file string) bool {
	name := filepath.Base(file)
	return !strings.HasPrefix(name, ".") && !strings.HasPrefix(name, "_") && !strings.HasSuffix(name, "_test.go")
}

// Inspect imports in inactive OS and build-tag variants as well as today's build.
func standardDomainImport(name, dir string) bool {
	parts := strings.Split(name, "/")
	if name == "builtin" || parts[0] == "cmd" || slices.Contains(parts, "internal") || slices.Contains(parts, "vendor") || slices.Contains(parts, "testdata") {
		return false
	}
	pkg, err := build.Default.Import(name, dir, build.FindOnly)
	if err != nil || !pkg.Goroot {
		return false
	}
	files, _ := filepath.Glob(filepath.Join(pkg.Dir, "*.go"))
	for _, file := range files {
		if !productionSource(file) {
			continue
		}
		header, err := parser.ParseFile(token.NewFileSet(), file, nil, parser.PackageClauseOnly)
		if err == nil && header.Name.Name != "main" && header.Name.Name != "documentation" {
			return true
		}
	}
	return false
}

func domainImportViolations(dir string) ([]string, error) {
	files, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil {
		return nil, err
	}
	standard := make(map[string]bool)
	var violations []string
	for _, file := range files {
		if !productionSource(file) {
			continue
		}
		f, err := parser.ParseFile(token.NewFileSet(), file, nil, parser.ImportsOnly)
		if err != nil {
			return nil, err
		}
		for _, spec := range f.Imports {
			path, err := strconv.Unquote(spec.Path.Value)
			if err != nil {
				return nil, err
			}
			isStandard, known := standard[path]
			if !known {
				isStandard = standardDomainImport(path, dir)
				standard[path] = isStandard
			}
			if !isStandard {
				violations = append(violations, fmt.Sprintf("%s imports %q", filepath.Base(file), path))
			}
		}
	}
	return violations, nil
}

func TestDomainImportsOnlyStandardPackages(t *testing.T) {
	violations, err := domainImportViolations(".")
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range violations {
		t.Error(v)
	}
}

func TestDomainImportBoundaryAcrossBuilds(t *testing.T) {
	dir := t.TempDir()
	for name, source := range map[string]string{
		"foreign.go":       "package domain\nimport _ \"example.net/external\"",
		"fixture_plan9.go": "package domain\nimport _ \"go/build/testdata/other/file\"",
		"command_plan9.go": "package domain\nimport _ \"cmd/go\"",
		"vendor_plan9.go":  "package domain\nimport _ \"vendor/golang.org/x/crypto/chacha20\"",
		"normal.go":        "package domain\nimport _ \"math/bits\"",
		"normal_test.go":   "package domain_test\nimport _ \"example.net/helper\"",
		"fixed_plan9.go":   "package domain\nimport _ \"example.net/vendorlib\"",
		"tagged.go":        "//go:build future\n\npackage domain\nimport _ \"localpkg\"",
		"within.go":        "package domain\nimport _ \"github.com/OpenSDLC-Dev/managed-agent-platform/internal/mimetab\"",
		"valid_tagged.go":  "//go:build future\n\npackage domain\nimport _ \"unicode/utf8\"",
		"wasm_only.go":     "//go:build wasm\n\npackage domain\nimport _ \"syscall/js\"",
		"_scratch.go":      "package domain\nimport _ \"example.net/ignored\"",
		".scratch.go":      "package domain\nimport _ \"example.net/ignored\"",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(source), 0600); err != nil {
			t.Fatal(err)
		}
	}
	got, err := domainImportViolations(dir)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		`command_plan9.go imports "cmd/go"`,
		`fixed_plan9.go imports "example.net/vendorlib"`,
		`fixture_plan9.go imports "go/build/testdata/other/file"`,
		`foreign.go imports "example.net/external"`,
		`tagged.go imports "localpkg"`,
		`vendor_plan9.go imports "vendor/golang.org/x/crypto/chacha20"`,
		`within.go imports "github.com/OpenSDLC-Dev/managed-agent-platform/internal/mimetab"`,
	}
	if !slices.Equal(got, want) {
		t.Errorf("violations %v, want %v", got, want)
	}
}
