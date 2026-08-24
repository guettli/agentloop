package main

import (
	"encoding/json"
	"fmt"
	"io"

	"github.com/spf13/cobra"

	"github.com/guettli/agentloop/internal/agent"
	"github.com/guettli/agentloop/internal/doctor"
)

// newDoctorCmd implements: agentloop doctor --profile {worker,scheduler,ci}
//
// The command validates the ambient environment against the doctor catalogue
// (see internal/doctor) and exits non-zero on any StatusFail. It is designed
// to be safe to run as a worker Pod initContainer, as an agentloop CI step,
// and as a gitops pre-merge check against a rendered worker image — the same
// contract in the same code path.
func newDoctorCmd() *cobra.Command {
	var (
		profile        string
		hosts          []string
		agents         []string
		tools          []string
		shadowRoots    []string
		homeDir        string
		format         string
		binPath        string
		acpxConfigPath string
	)
	cmd := &cobra.Command{
		Use:   "doctor",
		Short: "Validate the worker/scheduler environment contract",
		Long: `Doctor runs a catalogue of assertions against the container's
current environment: are the agent CLIs on PATH; is the git credential helper
returning a token for each configured forge; is HOME writable; does a mutable
PATH prefix shadow a required binary?

Exit code is non-zero on any failure so an initContainer or CI job can gate on
it. Passing --format=json prints a stable machine-readable report.`,
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			p, err := parseProfile(profile)
			if err != nil {
				return err
			}
			if acpxConfigPath != "" {
				cfg, err := agent.LoadConfig(acpxConfigPath)
				if err != nil {
					return fmt.Errorf("doctor: load --acpx-config: %w", err)
				}
				configAgents := cfg.AllAgents()
				if cmd.Flags().Changed("agent") {
					seen := make(map[string]bool)
					var combined []string
					for _, a := range agents {
						if !seen[a] {
							seen[a] = true
							combined = append(combined, a)
						}
					}
					for _, a := range configAgents {
						if !seen[a] {
							seen[a] = true
							combined = append(combined, a)
						}
					}
					agents = combined
				} else {
					agents = configAgents
				}
			}
			opts := doctor.Options{
				Hosts:        hosts,
				Agents:       agents,
				Tools:        tools,
				ShadowRoots:  shadowRoots,
				HomeDir:      homeDir,
				AgentloopBin: binPath,
			}
			rep := doctor.Run(cmd.Context(), p, opts)
			if err := writeReport(cmd.OutOrStdout(), rep, format); err != nil {
				return err
			}
			if !rep.OK() {
				return fmt.Errorf("doctor: one or more checks failed")
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&profile, "profile", "worker", "which contract to assert: worker, scheduler, or ci")
	cmd.Flags().StringSliceVar(&hosts, "host", []string{"github.com"},
		"forge hosts the credential helper must return a credential for (repeat or comma-separate)")
	cmd.Flags().StringSliceVar(&agents, "agent", []string{"claude"},
		"agent CLI base names that must resolve on PATH (repeat or comma-separate); ignored under --profile scheduler")
	cmd.Flags().StringSliceVar(&tools, "tool", doctor.DefaultTools(),
		"basic CLI tool names that must resolve on PATH (repeat or comma-separate); ignored under --profile scheduler")
	cmd.Flags().StringSliceVar(&shadowRoots, "shadow-root", nil,
		"directory prefixes that must NOT resolve any required binary on PATH (e.g. /data/bin); disabled when empty")
	cmd.Flags().StringVar(&homeDir, "home", "", "directory the writability check probes; default $HOME")
	cmd.Flags().StringVar(&format, "format", "text", "output format: text or json")
	cmd.Flags().StringVar(&binPath, "agentloop-bin", "",
		"explicit path to the agentloop binary the bin.agentloop check probes; default os.Executable()")
	cmd.Flags().StringVar(&acpxConfigPath, "acpx-config", "",
		"path to acpx-config file; if set, extracts and validates all base and tool agent binaries")
	return cmd
}

func parseProfile(s string) (doctor.Profile, error) {
	switch doctor.Profile(s) {
	case doctor.ProfileWorker, doctor.ProfileScheduler, doctor.ProfileCI:
		return doctor.Profile(s), nil
	}
	return "", fmt.Errorf("unknown profile %q: expected worker, scheduler or ci", s)
}

func writeReport(w io.Writer, rep doctor.Report, format string) error {
	switch format {
	case "text", "":
		_, err := fmt.Fprint(w, doctor.FormatText(rep))
		return err
	case "json":
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(rep)
	}
	return fmt.Errorf("unknown --format %q: expected text or json", format)
}
