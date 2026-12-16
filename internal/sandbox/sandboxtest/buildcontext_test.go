package sandboxtest

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/dockertest"
)

// Only the ignore rules come from the checkout. The build uses synthetic files.
func TestDockerContextExcludesLocalArtifacts(t *testing.T) {
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot locate the repo root")
	}
	ignore, err := os.ReadFile(filepath.Join(filepath.Dir(file), "..", "..", "..", ".dockerignore"))
	if err != nil {
		t.Fatal(err)
	}
	contextDir, outputDir := t.TempDir(), t.TempDir()
	const marker = "synthetic public context marker\n"
	const cache = ".impeccable/hook.cache.json"
	const proof = ".verify/proof/run/full.log"
	excluded := []string{cache, ".verify/.verify-stamp.json", proof}
	kept := []string{"context-marker.txt", ".impeccable/keep.txt", "nested/" + cache, "nested/" + proof, ".verify-example/keep.txt"}
	files := map[string]string{
		"Dockerfile":    "FROM scratch\nCOPY . /context/\n",
		".dockerignore": string(ignore),
	}
	for _, name := range excluded {
		files[name] = marker
	}
	for _, name := range kept {
		files[name] = marker
	}
	for name, body := range files {
		path := filepath.Join(contextDir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// FROM scratch and a local export need no base image, container or tag.
	// A successful COPY, not a missing source or failed build, proves exclusion.
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	cmd := dockertest.CLI(ctx, "build", "--no-cache", "--network=none",
		"--progress=plain", "--output", "type=local,dest="+outputDir, contextDir)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("build synthetic Docker context: %v\n%s", err, out)
	}
	t.Logf("synthetic Docker context %s exported to %s\n%s", contextDir, outputDir, out)
	for _, name := range excluded {
		if _, err := os.Lstat(filepath.Join(outputDir, "context", filepath.FromSlash(name))); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("COPY included %s or could not check its absence: %v", name, err)
		}
	}
	for _, name := range kept {
		got, err := os.ReadFile(filepath.Join(outputDir, "context", filepath.FromSlash(name)))
		if err != nil || string(got) != marker {
			t.Errorf("COPY must retain %s: read error %v, marker matches %v", name, err, string(got) == marker)
		}
	}
}
