package main

import (
	"github.com/spf13/cobra"

	"github.com/guettli/agentloop/internal/envbuilderrun"
)

// newEnvbuilderBuildCmd is the build step of a devcontainer prebuild Pod:
// it runs envbuilder and cuts short the hang envbuilder can fall into after
// a successful push (see package envbuilderrun). Internal; the daemon puts it
// into the Pods it creates.
func newEnvbuilderBuildCmd() *cobra.Command {
	return &cobra.Command{
		Use:    "envbuilder-build -- ENVBUILDER [ARGS...]",
		Short:  "Run envbuilder for a devcontainer prebuild (internal)",
		Hidden: true,
		Args:   cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return envbuilderrun.Run(cmd.Context(), args, envbuilderrun.Options{
				Stdout: cmd.OutOrStdout(),
				Stderr: cmd.ErrOrStderr(),
			})
		},
	}
}
