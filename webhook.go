package main

import (
	"errors"
	"fmt"

	"github.com/spf13/cobra"

	"github.com/guettli/agentloop/internal/configdb"
	"github.com/guettli/agentloop/internal/redact"
)

// newWebhookCmd implements: agentloop webhook info <loop>
//
// In daemon mode agentloop auto-installs hooks when a webhook secret is
// configured (see daemon.go's tracker.EnsureWebhook wiring). This subcommand
// prints the URL, secret and event list so the operator can paste them into
// the forge's "Add webhook" UI on providers without auto-install.
func newWebhookCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:           "webhook",
		Short:         "Print webhook setup info for a loop",
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	cmd.AddCommand(newWebhookInfoCmd())
	return cmd
}

func newWebhookInfoCmd() *cobra.Command {
	var configDB, baseURL string
	cmd := &cobra.Command{
		Use:           "info <loop>",
		Short:         "Print the URL, secret and event list to register in the forge UI",
		Args:          cobra.ExactArgs(1),
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			name := args[0]
			dbPath, err := resolveConfigDBPath(configDB)
			if err != nil {
				return err
			}
			store, err := configdb.Open(dbPath)
			if err != nil {
				return err
			}
			defer func() { _ = store.Close() }()
			repo, err := store.LoadOne(cmd.Context(), name)
			if err != nil {
				if errors.Is(err, configdb.ErrNotFound) {
					return fmt.Errorf("no repo %q in %s", name, dbPath)
				}
				return err
			}
			c := repo.Config
			secret := c.WebhookSecret
			secretLine := secret
			if secretLine == "" {
				secretLine = "(unset — set the webhookSecret via the Web UI or `agentloop config` before delivery)"
			}
			out := cmd.OutOrStdout()
			_, _ = fmt.Fprintf(out, "URL:          %s/webhooks/%s\n", baseURL, name)
			_, _ = fmt.Fprintf(out, "Content type: application/json\n")
			_, _ = fmt.Fprintf(out, "Secret:       %s\n", secretLine)
			_, _ = fmt.Fprintf(out, "Repo URL:     %s\n", redact.URLCredentials(c.RepoURL))
			_, _ = fmt.Fprintln(out, "Events to enable in the forge UI:")
			_, _ = fmt.Fprintln(out, "  - Issues (labeled / unlabeled / edited)")
			_, _ = fmt.Fprintln(out, "  - Issue comments")
			_, _ = fmt.Fprintln(out, "  - Pull requests / Merge requests (opened, synced, labeled, closed, merged)")
			_, _ = fmt.Fprintln(out, "  - Check runs / Statuses / Workflow runs (or Pipelines on GitLab)")
			_, _ = fmt.Fprintln(out)
			_, _ = fmt.Fprintln(out, "Push, watch and fork events are ignored. agentloop also responds 200 to the forge's")
			_, _ = fmt.Fprintln(out, "test 'ping' delivery without queuing a tick, so the forge UI reports a green test.")
			return nil
		},
	}
	cmd.Flags().StringVar(&configDB, "config-db", "", "path to the v2 config SQLite database; default: "+configDBFlagHelp)
	cmd.Flags().StringVar(&baseURL, "base-url", "http://127.0.0.1:8080", "public base URL the daemon's Web UI is reachable at")
	return cmd
}
