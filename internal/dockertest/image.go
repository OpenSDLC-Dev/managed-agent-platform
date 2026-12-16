package dockertest

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"strings"
	"testing"
)

// ImageFrom builds an image from a Dockerfile, read from stdin with no build
// context, for one test, and removes it when the test is done. The tag is
// "map-<name>-test:<nonce>", this call's alone: two tests or two parallel
// runs building the same Dockerfile share its layers through the build cache
// and never its name, so one removing its tag cannot take an image another is
// still running containers from — docker rmi only untags while another tag
// holds the image.
func ImageFrom(t testing.TB, name, dockerfile string) string {
	t.Helper()
	var nonce [6]byte
	_, _ = rand.Read(nonce[:])
	image := "map-" + name + "-test:" + hex.EncodeToString(nonce[:])
	build := CLI(context.Background(), "build", "-q", "-t", image, "-")
	build.Stdin = strings.NewReader(dockerfile)
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build %s: %v\n%s", image, err, out)
	}
	t.Cleanup(func() {
		if out, err := CLI(context.Background(), "rmi", image).CombinedOutput(); err != nil {
			t.Errorf("remove %s: %v\n%s", image, err, out)
		}
	})
	return image
}
