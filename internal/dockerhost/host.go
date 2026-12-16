// Package dockerhost resolves the address shared by the provider and test fixtures.
package dockerhost

import (
	"cmp"
	"os"
)

// Resolve ignores Docker CLI contexts. A client and its CLI fixtures
// must agree even when a different context is active.
func Resolve(explicit string) string {
	return cmp.Or(explicit, os.Getenv("DOCKER_HOST"), "unix:///var/run/docker.sock")
}
