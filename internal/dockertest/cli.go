package dockertest

import (
	"context"
	"os/exec"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/dockerhost"
)

// CLI passes --host because DOCKER_CONTEXT overrides DOCKER_HOST.
func CLI(ctx context.Context, args ...string) *exec.Cmd {
	return exec.CommandContext(ctx, "docker", append([]string{"--host", dockerhost.Resolve("")}, args...)...)
}
