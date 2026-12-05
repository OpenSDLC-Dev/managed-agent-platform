// Command testimports checks production imports and selects the coverage denominator.
package main

import (
	_ "embed"
	"flag"
	"fmt"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strconv"
	"strings"
)

//go:embed packages.txt
var helpers string

func violations(root, module string, support map[string]bool) ([]string, error) {
	var hits []string
	for _, top := range []string{"cmd", "internal"} {
		err := filepath.WalkDir(filepath.Join(root, top), func(file string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			rel, err := filepath.Rel(root, file)
			if err != nil {
				return err
			}
			rel = filepath.ToSlash(rel)
			name := entry.Name()
			ignored := strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_")
			if entry.IsDir() {
				if ignored || name == "testdata" || name == "vendor" {
					return fs.SkipDir
				}
				return nil
			}
			if ignored || support[path.Dir(rel)] || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
				return nil
			}
			parsed, err := parser.ParseFile(token.NewFileSet(), file, nil, parser.ImportsOnly)
			if err != nil {
				return err
			}
			for _, spec := range parsed.Imports {
				pkg, err := strconv.Unquote(spec.Path.Value)
				if err != nil {
					return err
				}
				if local, ok := strings.CutPrefix(pkg, module+"/"); ok && support[local] {
					hits = append(hits, rel+": "+pkg)
				}
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return hits, nil
}

func run() error {
	cover := flag.Bool("cover", false, "print production internal packages for go test -coverpkg")
	flag.Parse()
	listModule := exec.Command("go", "list", "-m")
	// Only the module identity is local. Package resolution below still uses go.work.
	listModule.Env = append(listModule.Environ(), "GOWORK=off")
	module, err := listModule.Output()
	if err != nil {
		return err
	}
	prefix := strings.TrimSpace(string(module))
	support := make(map[string]bool)
	for _, p := range strings.Fields(helpers) {
		support[p] = true
	}
	if *cover {
		output, err := exec.Command("go", "list", "./internal/...").Output()
		if err != nil {
			return err
		}
		var packages []string
		for _, p := range strings.Fields(string(output)) {
			if !support[strings.TrimPrefix(p, prefix+"/")] {
				packages = append(packages, p)
			}
		}
		fmt.Println(strings.Join(packages, ","))
		return nil
	}
	hits, err := violations(".", prefix, support)
	if err != nil {
		return err
	}
	if len(hits) != 0 {
		return fmt.Errorf("production code imports test support:\n%s", strings.Join(hits, "\n"))
	}
	fmt.Println("production import boundary: OK")
	return nil
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
