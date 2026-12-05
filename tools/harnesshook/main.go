// Compatibility entry point for clients with a previously loaded registration.
package main

import "github.com/OpenSDLC-Dev/managed-agent-platform/tools/internal/harnesslaunch"

func main() {
	harnesslaunch.Run("hook", "pre-tool-use")
}
