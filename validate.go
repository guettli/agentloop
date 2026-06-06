package main

import (
	"errors"
	"fmt"
	"path/filepath"

	"github.com/spf13/cobra"

	"github.com/guettli/agentloop/internal/agent"
	"github.com/guettli/agentloop/internal/config"
)

// newValidateCmd implements: agentloop validate [--loop dir]
//
// It loads every loop/*/config.yaml, prompts/*.md and acpx-config under
// loopDir, exercising the strict YAML decoder so unknown fields and missing
// required fields are surfaced as errors. The command does not contact the
// tracker, acquire the global lock or spawn agents — it is safe to run from a
// pre-commit hook or CI step.
func newValidateCmd() *cobra.Command {
	var loopDir string
	cmd := &cobra.Command{
		Use:           "validate",
		Short:         "Validate every config file in the loop directory (side-effect-free)",
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			configs, err := filepath.Glob(filepath.Join(loopDir, "*", "config.yaml"))
			if err != nil {
				return err
			}
			if len(configs) == 0 {
				return fmt.Errorf("no loops found in %s", loopDir)
			}
			if err := validateLoops(configs); err != nil {
				return err
			}
			fmt.Printf("agentloop: %d loop(s) in %s validated OK\n", len(configs), loopDir)
			return nil
		},
	}
	cmd.Flags().StringVar(&loopDir, "loop", "loop", "path to the (git-tracked) config directory")
	return cmd
}

// validateLoops loads and validates every loop pointed at by the glob output
// of filepath.Glob(loopDir/*/config.yaml). It runs the same parsers the real
// cron tick uses (config.LoadLoop plus agent.LoadConfig), so any failure here
// is exactly the failure the runtime would hit later — only earlier and
// without partial side-effects.
//
// On success returns nil. On failure returns the joined errors of every
// invalid loop so the operator sees every problem at once instead of
// discovering them one fix at a time.
func validateLoops(configPaths []string) error {
	var errs []error
	for _, cfgPath := range configPaths {
		configDir := filepath.Dir(cfgPath)
		if err := validateLoop(configDir); err != nil {
			errs = append(errs, fmt.Errorf("loop %s: %w", filepath.Base(configDir), err))
		}
	}
	return errors.Join(errs...)
}

// validateLoop exercises the same loader runLoop uses so this check is the
// authoritative answer to "would the real cron tick reject this config".
func validateLoop(configDir string) error {
	if _, err := config.LoadLoop(configDir); err != nil {
		return err
	}
	if _, err := agent.LoadConfig(filepath.Join(configDir, "acpx-config")); err != nil {
		return err
	}
	return nil
}
