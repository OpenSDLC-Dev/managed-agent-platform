// Package harnesslaunch forwards registrations loaded before the Python migration.
package harnesslaunch

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
)

// Run leaves interpreter discovery and every policy decision to the project launcher.
func Run(prefix ...string) {
	const alias = `alias.map-python=!f() { launcher="$PWD/.harness/launch"; cd -- "${GIT_PREFIX:-.}" && sh "$launcher" "$@"; }; f`
	argv := append([]string{"-c", alias, "map-python"}, prefix...)
	cmd := exec.Command("git", append(argv, os.Args[1:]...)...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		switch strings.ToUpper(key) {
		case "GIT_DIR", "GIT_WORK_TREE", "GIT_COMMON_DIR", "GIT_INDEX_FILE", "GIT_OBJECT_DIRECTORY",
			"GIT_ALTERNATE_OBJECT_DIRECTORIES", "GIT_PREFIX", "GIT_CEILING_DIRECTORIES":
			continue
		}
		cmd.Env = append(cmd.Env, entry)
	}
	if err := cmd.Run(); err != nil {
		if exit, ok := err.(*exec.ExitError); ok {
			os.Exit(exit.ExitCode())
		}
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
