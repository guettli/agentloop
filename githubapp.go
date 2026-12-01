package main

import (
	"fmt"
	"os"
	"sort"
	"strings"

	"github.com/spf13/cobra"

	"github.com/guettli/agentloop/internal/ghapp"
)

// Environment variables that configure the GitHub App whose installation
// tokens workers get instead of a shared PAT (issue #1623).
const (
	envGitHubAppID      = "AGENTLOOP_GITHUB_APP_ID"
	envGitHubAppKeyFile = "AGENTLOOP_GITHUB_APP_KEY_FILE"
)

// newGitHubAppCmd groups operator commands for the worker GitHub App.
func newGitHubAppCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "github-app",
		Short: "Check the GitHub App that mints per-repo worker tokens",
		Args:  cobra.NoArgs,
	}
	cmd.AddCommand(newGitHubAppCheckCmd())
	return cmd
}

// newGitHubAppCheckCmd mints one worker token for --repo and prints what it
// grants, never the token itself. Run it after configuring the App to see
// that the token is limited to that one repo and has no workflows/packages.
func newGitHubAppCheckCmd() *cobra.Command {
	var appID, keyFile, repo, baseURL string
	cmd := &cobra.Command{
		Use:           "check --repo owner/name",
		Short:         "Mint a worker token for one repo and show what it grants",
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			owner, name, ok := strings.Cut(repo, "/")
			if !ok {
				return fmt.Errorf("--repo must be owner/name, got %q", repo)
			}
			if appID == "" || keyFile == "" {
				return fmt.Errorf("set --app-id/%s and --key-file/%s", envGitHubAppID, envGitHubAppKeyFile)
			}
			m, err := ghapp.NewFromFile(appID, keyFile, ghapp.WithBaseURL(baseURL))
			if err != nil {
				return err
			}
			t, err := m.Token(cmd.Context(), owner, name)
			if err != nil {
				return err
			}
			w := cmd.OutOrStdout()
			_, _ = fmt.Fprintf(w, "token for %s: OK, expires %s\n", repo, t.Expires.Format("2006-01-02T15:04:05Z07:00"))
			_, _ = fmt.Fprintf(w, "repositories: %s\n", strings.Join(t.Repositories, ", "))
			keys := make([]string, 0, len(t.Permissions))
			for k := range t.Permissions {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				_, _ = fmt.Fprintf(w, "permission %s: %s\n", k, t.Permissions[k])
			}
			// The token was only minted to look at it; do not leave it live.
			if err := m.Revoke(cmd.Context(), t); err != nil {
				return err
			}
			_, _ = fmt.Fprintln(w, "token revoked")
			return nil
		},
	}
	cmd.Flags().StringVar(&appID, "app-id", os.Getenv(envGitHubAppID), "GitHub App ID (env "+envGitHubAppID+")")
	cmd.Flags().StringVar(&keyFile, "key-file", os.Getenv(envGitHubAppKeyFile), "PEM private key of the App (env "+envGitHubAppKeyFile+")")
	cmd.Flags().StringVar(&repo, "repo", "", "repository the token is for, owner/name")
	cmd.Flags().StringVar(&baseURL, "api-url", ghapp.DefaultBaseURL, "GitHub REST API root")
	return cmd
}
