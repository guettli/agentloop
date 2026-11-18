// Command agentloop-client is the small agentloop for developer machines
// (#1516 B4): only `login`, `ssh-proxy` and `version`, built for
// linux/darwin/windows and offered for download by the daemon
// (/downloads/agentloop/<os>/<arch>). Installed as `agentloop`, so the
// ~/.ssh/config block is the same as with the full binary.
package main

import (
	"fmt"
	"os"

	"github.com/spf13/cobra"

	"github.com/guettli/agentloop/internal/buildinfo"
	"github.com/guettli/agentloop/internal/devclient"
)

func main() {
	root := &cobra.Command{
		Use:           "agentloop",
		Short:         "AgentLoop client: sign in and reach IDE workspaces over SSH",
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	root.AddCommand(
		devclient.NewLoginCmd(),
		devclient.NewSSHProxyCmd(),
		&cobra.Command{
			Use:   "version",
			Short: "Print build version and commit",
			Args:  cobra.NoArgs,
			RunE: func(cmd *cobra.Command, _ []string) error {
				_, err := fmt.Fprintln(cmd.OutOrStdout(), buildinfo.Get().String())
				return err
			},
		},
	)
	if err := root.Execute(); err != nil {
		fmt.Fprintln(os.Stderr, "agentloop:", err)
		os.Exit(1)
	}
}
