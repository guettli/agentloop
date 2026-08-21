package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/guettli/agentloop/internal/config"
	"github.com/guettli/agentloop/internal/configdb"
	"github.com/guettli/agentloop/internal/k8s"
)

// defaultConfigDBInCluster is the path used for --config-db when the process
// runs inside a Kubernetes Pod. It sits next to the repo-data PVC mount so
// operators reach the SQLite file with a single `kubectl exec sqlite3`.
const defaultConfigDBInCluster = "/data/config.db"

// configDBFlagHelp is the trailing default-clause shown in --config-db flag
// help. Kept short so flag usage lines stay readable.
const configDBFlagHelp = "/data/config.db in a Pod; $XDG_CONFIG_HOME/agentloop/config.db otherwise"

// errConfigImportRemoved is the operator-facing message printed when someone
// runs `agentloop config import` after the file layout was removed in issue
// #839. The corresponding `export` companion has its own sentinel below.
var errConfigImportRemoved = errors.New(
	"`agentloop config import` was removed (issue #839): the repo/ layout and " +
		"config.yaml are no longer used — provision repos through the Web UI " +
		"(`agentloop webui`, \"Add repo\" flow, issue #700)")

// errConfigExportRemoved mirrors errConfigImportRemoved for the export
// companion. Export used to reconstitute the file layout from the DB; with no
// file layout to write back to, the command has no target.
var errConfigExportRemoved = errors.New(
	"`agentloop config export` was removed (issue #839): the repo/ layout and " +
		"config.yaml are no longer used — back the config DB up directly (e.g. " +
		"`sqlite3 config.db .dump`) or use the Web UI to inspect repos")

// newConfigCmd implements: agentloop config <list|show> plus removed stubs
// for `import` and `export`.
//
// The v2 "config in DB" surface (issue #661) is now the sole way to populate
// the store; the file-loader companions were removed in issue #839 and only
// survive as hard-fail stubs so an operator running an old script sees the
// migration message.
func newConfigCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:           "config",
		Short:         "Inspect the config database",
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	cmd.AddCommand(
		newConfigImportCmd(),
		newConfigListCmd(),
		newConfigShowCmd(),
		newConfigExportCmd(),
	)
	return cmd
}

// newConfigImportCmd registers the removed `import` subcommand as a hard-fail
// stub. Arguments and flags are accepted silently so a pre-#839 script sees
// the migration message instead of a flag-parse error.
func newConfigImportCmd() *cobra.Command {
	var configDB string
	cmd := &cobra.Command{
		Use:           "import [dir]",
		Short:         "Removed in issue #839 — provision repos through the Web UI",
		Args:          cobra.ArbitraryArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			return errConfigImportRemoved
		},
	}
	cmd.Flags().StringVar(&configDB, "config-db", "", "removed; kept for legacy scripts")
	_ = cmd.Flags().MarkHidden("config-db")
	return cmd
}

// newConfigListCmd implements: agentloop config list [--config-db path]
func newConfigListCmd() *cobra.Command {
	var configDB string
	cmd := &cobra.Command{
		Use:           "list",
		Short:         "List repos currently in the config database",
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			path, err := resolveConfigDBPath(configDB)
			if err != nil {
				return err
			}
			return configList(cmd.Context(), cmd.OutOrStdout(), path)
		},
	}
	cmd.Flags().StringVar(&configDB, "config-db", "", "path to the config SQLite database; default: "+configDBFlagHelp)
	return cmd
}

// newConfigExportCmd registers the removed `export` subcommand as a hard-fail
// stub. See errConfigExportRemoved for the migration message.
func newConfigExportCmd() *cobra.Command {
	var configDB string
	cmd := &cobra.Command{
		Use:           "export [dir]",
		Short:         "Removed in issue #839 — no file layout to write back to",
		Args:          cobra.ArbitraryArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			return errConfigExportRemoved
		},
	}
	cmd.Flags().StringVar(&configDB, "config-db", "", "removed; kept for legacy scripts")
	_ = cmd.Flags().MarkHidden("config-db")
	return cmd
}

// newConfigShowCmd implements: agentloop config show <repo> [--config-db path]
func newConfigShowCmd() *cobra.Command {
	var configDB string
	cmd := &cobra.Command{
		Use:           "show <repo>",
		Short:         "Print one repo's config and prompts from the database",
		Args:          cobra.ExactArgs(1),
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			path, err := resolveConfigDBPath(configDB)
			if err != nil {
				return err
			}
			return configShow(cmd.Context(), cmd.OutOrStdout(), path, args[0])
		},
	}
	cmd.Flags().StringVar(&configDB, "config-db", "", "path to the config SQLite database; default: "+configDBFlagHelp)
	return cmd
}

// resolveConfigDBPath returns the flag value verbatim if set, otherwise the
// platform default: /data/config.db in a Kubernetes Pod (next to the repo-data
// PVC), $XDG_CONFIG_HOME/agentloop/config.db otherwise.
func resolveConfigDBPath(explicit string) (string, error) {
	if explicit != "" {
		return explicit, nil
	}
	if k8s.InCluster() {
		return defaultConfigDBInCluster, nil
	}
	return xdgConfigDBPath()
}

// reseedBuiltinPrompts refreshes every builtin=1 prompt in store from the
// embedded defaults and logs one line per prompt that actually drifted, so an
// operator can see on a rollout which repos picked up new built-in text (issue
// #1029). A store already in sync logs nothing. Only the long-lived daemon
// commands call this; the one-shot read commands must not mutate config.db.
func reseedBuiltinPrompts(ctx context.Context, store *configdb.Store, component string) error {
	changes, err := store.ReseedBuiltinPrompts(ctx)
	if err != nil {
		return err
	}
	for _, c := range changes {
		if c.Added {
			slog.InfoContext(ctx, "added missing built-in prompt from embedded defaults",
				"component", component, "repo", c.Repo, "prompt", c.Prompt)
			continue
		}
		slog.InfoContext(ctx, "refreshed built-in prompt from embedded defaults",
			"component", component, "repo", c.Repo, "prompt", c.Prompt, "fields", c.Fields)
	}
	return nil
}

// xdgConfigDBPath returns $XDG_CONFIG_HOME/agentloop/config.db, falling back
// to $HOME/.config/agentloop/config.db when XDG_CONFIG_HOME is unset. The
// enclosing directory is not created here — Open creates the file, and the
// caller is expected to have a writable parent (either from a prior import
// or from an operator running `mkdir -p ~/.config/agentloop`).
func xdgConfigDBPath() (string, error) {
	dir := os.Getenv("XDG_CONFIG_HOME")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("resolve $HOME for default config-db path: %w", err)
		}
		dir = filepath.Join(home, ".config")
	}
	return filepath.Join(dir, "agentloop", "config.db"), nil
}

// configList prints the names of every repo in the store, one per line, in
// stable alphabetical order.
func configList(ctx context.Context, out io.Writer, dbPath string) error {
	store, err := configdb.Open(dbPath)
	if err != nil {
		return err
	}
	defer func() { _ = store.Close() }()

	repos, err := store.LoadAll(ctx)
	if err != nil {
		return err
	}
	if len(repos) == 0 {
		_, _ = fmt.Fprintf(out, "(no repos in %s)\n", dbPath)
		return nil
	}
	for _, r := range repos {
		_, _ = fmt.Fprintf(out, "%s\t%s\n", r.Name, r.Config.RepoURL)
	}
	return nil
}

// configShow prints one repo's config and prompts from the store. The output
// is text (not YAML) so the format is stable across schema changes and cheap
// to eyeball; a machine-readable format can be added when a caller needs it.
func configShow(ctx context.Context, out io.Writer, dbPath, name string) error {
	store, err := configdb.Open(dbPath)
	if err != nil {
		return err
	}
	defer func() { _ = store.Close() }()

	repo, err := store.LoadOne(ctx, name)
	if err != nil {
		if errors.Is(err, configdb.ErrNotFound) {
			return fmt.Errorf("no repo %q in %s", name, dbPath)
		}
		return err
	}
	printRepo(out, repo)
	return nil
}

// printRepo formats a *config.Repo for `config show`. Kept compact and stable
// so scripts can grep for a specific field; the source of truth for round-
// tripping is the store itself, not this human-facing dump.
func printRepo(out io.Writer, r *config.Repo) {
	c := r.Config
	_, _ = fmt.Fprintf(out, "Repo:        %s\n", r.Name)
	_, _ = fmt.Fprintf(out, "RepoURL:     %s\n", c.RepoURL)
	_, _ = fmt.Fprintf(out, "Usernames:   %s\n", strings.Join(c.Usernames, ", "))
	if len(c.BotUsernames) > 0 {
		_, _ = fmt.Fprintf(out, "BotUsernames: %s\n", strings.Join(c.BotUsernames, ", "))
	}
	if c.BotUsername != "" {
		_, _ = fmt.Fprintf(out, "BotUsername: %s\n", c.BotUsername)
	}
	if len(c.ExclusionLabels) > 0 {
		_, _ = fmt.Fprintf(out, "ExclusionLabels: %s\n", strings.Join(c.ExclusionLabels, ", "))
	}
	_, _ = fmt.Fprintf(out, "HeadBranch:  %s\n", c.HeadBranch)
	_, _ = fmt.Fprintf(out, "RateLimit:   %d per %s\n", c.RateLimitMax, c.RateLimitWindow)
	_, _ = fmt.Fprintf(out, "DefaultPrompts: %t\n", c.DefaultPrompts)
	if len(c.SupervisorNotifyURLs) > 0 {
		_, _ = fmt.Fprintf(out, "SupervisorNotifyURLs: %d configured\n", len(c.SupervisorNotifyURLs))
	}
	_, _ = fmt.Fprintf(out, "IdleAlertWindow:  %s\n", c.IdleAlertWindow)
	_, _ = fmt.Fprintf(out, "StuckAlertWindow: %s\n", c.StuckAlertWindow)
	if c.WebhookSecret != "" {
		_, _ = fmt.Fprintf(out, "WebhookSecret: (set, %d chars)\n", len(c.WebhookSecret))
	}
	if c.WorkerImage != "" {
		_, _ = fmt.Fprintf(out, "WorkerImage: %s\n", c.WorkerImage)
	}
	_, _ = fmt.Fprintf(out, "Devcontainer: %t\n", c.Devcontainer)
	_, _ = fmt.Fprintf(out, "Prompts (%d):\n", len(r.Prompts))
	for _, p := range r.Prompts {
		builtin := ""
		if r.Builtin[p.Name] {
			builtin = " (builtin)"
		}
		_, _ = fmt.Fprintf(out, "  - %s%s\n", p.Name, builtin)
		_, _ = fmt.Fprintf(out, "      input=%s in-process=%s output=%s\n",
			p.InputLabel, p.InProcessLabel, p.OutputLabel)
	}
}
