package dockertest

import (
	"context"
	"os/exec"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/dockerhost"
)

// CLI pins the fixture daemon even when a different Docker context is active.
func CLI(ctx context.Context, args ...string) *exec.Cmd {
	return exec.CommandContext(ctx, "docker", append([]string{"--host", dockerhost.Resolve("")}, args...)...)
}
