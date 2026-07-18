package main

import (
	"errors"

	"github.com/spf13/cobra"
)

// errInitRemoved is the operator-facing message printed when someone runs
// `agentloop init` after the file layout was removed in issue #839. Kept as a
// package-level sentinel so tests can assert on it without duplicating the
// wording.
var errInitRemoved = errors.New(
	"`agentloop init` was removed (issue #839): the repo/ layout and config.yaml " +
		"are no longer used — provision repos through the Web UI " +
		"(`agentloop webui`, \"Add repo\" flow, issue #700)")

// newInitCmd registers the deprecated init subcommand as a hard-fail stub so
// operators running old scripts see the migration message instead of a bare
// "unknown command" error. The flags are accepted silently for the same
// reason: an argv left over from a pre-#839 script would otherwise fail with
// a flag-parse error before the user sees the migration hint.
func newInitCmd() *cobra.Command {
	var outDir, dataDir string
	cmd := &cobra.Command{
		Use:           "init [repo-url]",
		Short:         "Removed in issue #839 — provision repos through the Web UI",
		Args:          cobra.ArbitraryArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			return errInitRemoved
		},
	}
	cmd.Flags().StringVar(&outDir, "out", "repo", "removed; kept for legacy scripts")
	cmd.Flags().StringVar(&dataDir, "repo-data", "", "removed; kept for legacy scripts")
	_ = cmd.Flags().MarkHidden("out")
	_ = cmd.Flags().MarkHidden("repo-data")
	return cmd
}
