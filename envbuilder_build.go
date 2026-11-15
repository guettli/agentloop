package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/guettli/agentloop/internal/envbuilderrun"
)

// envbuilderBuildCmd is the first argument that selects the build step of a
// devcontainer prebuild Pod (internal; the daemon writes it into the Pods it
// creates): `agentloop envbuilder-build -- ENVBUILDER [ARGS...]` runs
// envbuilder and cuts short the hang it can fall into after a successful
// push (see package envbuilderrun).
//
// main dispatches it before cobra and before logging and tracing setup: the
// step must end with envbuilder's own exit code, and it has nothing to
// export (the prebuild Pod has the OTLP endpoint, not its credential).
const envbuilderBuildCmd = envbuilderrun.Command

// runEnvbuilderBuild runs the step for args (what follows the command name)
// and returns the process exit code.
func runEnvbuilderBuild(args []string) int {
	if len(args) > 0 && args[0] == "--" {
		args = args[1:]
	}
	if len(args) == 0 {
		fmt.Fprintf(os.Stderr, "usage: agentloop %s -- ENVBUILDER [ARGS...]\n", envbuilderBuildCmd)
		return 2
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	code, err := envbuilderrun.Run(ctx, args, envbuilderrun.Options{})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
	}
	return code
}
