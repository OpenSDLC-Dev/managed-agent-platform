package sandboxtest

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"k8s.io/client-go/util/cert"
)

func fixtureCA(t *testing.T) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ca, err := cert.NewSelfSignedCACert(cert.Config{CommonName: "kubernetes"}, key)
	if err != nil {
		t.Fatal(err)
	}
	data, err := cert.EncodeCertificates(ca)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestKindImportChecksEveryNodeBeforeLoading(t *testing.T) {
	dir := t.TempDir()
	write := func(name string, data []byte, mode os.FileMode) string {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, data, mode); err != nil {
			t.Fatal(err)
		}
		return p
	}
	trusted, other := fixtureCA(t), fixtureCA(t)
	write("ca.crt", trusted, 0600)
	cfg := fmt.Sprintf(`apiVersion: v1
kind: Config
current-context: kind-other
contexts:
- name: kind-local
  context: {cluster: target}
- name: kind-other
  context: {cluster: other}
clusters:
- name: target
  cluster: {certificate-authority: ca.crt}
- name: other
  cluster: {certificate-authority-data: %s}
`, base64.StdEncoding.EncodeToString(other))
	t.Setenv("KUBECONFIG", write("config", []byte(cfg), 0600))
	t.Setenv("DOCKER_HOST", "unix:///fixture.sock")
	t.Setenv("PATH", dir)
	t.Setenv("FIXTURE", dir)
	write("kind", []byte(`#!/bin/sh
set -eu
case "$1 $2" in
"get nodes") echo "$NODES" ;;
"load image-archive") echo loaded >> "$FIXTURE/imports" ;;
*) exit 2 ;;
esac
`), 0700)
	write("docker", []byte(`#!/bin/sh
set -eu
test "$1 $2 $3" = "--host unix:///fixture.sock exec"
test "$5 $6" = "cat /etc/kubernetes/pki/ca.crt"
/bin/cat "$FIXTURE/$4.crt"
`), 0700)
	load := func(name string) error {
		roots, err := kindRoots("kind-" + name)
		if err != nil {
			return err
		}
		return (&KindLoad{cluster: name, roots: roots}).importArchive("archive")
	}
	imports := filepath.Join(dir, "imports")
	write("first.crt", trusted, 0600)
	write("last.crt", other, 0600)
	t.Setenv("NODES", "first last")
	if err := load("local"); err == nil || !strings.Contains(err.Error(), "last") {
		t.Fatalf("wrong second node: %v", err)
	}
	write("last.crt", []byte("missing"), 0600)
	if err := load("local"); err == nil {
		t.Fatal("import accepted invalid node CA")
	}
	t.Setenv("NODES", "")
	if err := load("local"); err == nil {
		t.Fatal("import without nodes")
	}
	if _, err := kindRoots("kind-absent"); err == nil {
		t.Fatal("unknown context")
	}
	if _, err := os.Stat(imports); !os.IsNotExist(err) {
		t.Fatalf("import ran before identity was confirmed: %v", err)
	}
	t.Setenv("NODES", "first last")
	write("last.crt", trusted, 0600)
	if err := load("local"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NODES", "last")
	write("last.crt", other, 0600)
	if err := load("other"); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(imports); err != nil || string(data) != "loaded\nloaded\n" {
		t.Fatalf("imports: %q %v", data, err)
	}
}
