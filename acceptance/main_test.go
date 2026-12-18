// Package acceptance drives the platform through the public API and the Go SDK.
// The default scenarios use real worker loops and scripted model turns.
// See the README test tiers for the separate live model opt-ins.
package acceptance

import (
	"os"
	"testing"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/pgtest"
)

// TestMain starts pgtest's Postgres unconditionally: unlike evals, whose live
// tier gates its setup, the rehearsal here runs on every ordinary `go test`,
// so the container is never paid for a suite that then skips everything.
func TestMain(m *testing.M) { os.Exit(pgtest.Main(m)) }
