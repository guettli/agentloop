package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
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

// newConfigCmd implements: agentloop config <import|list|show>
//
// The v2 "config in DB" surface (issue #661): the store built in #681 is
// exposed here as a small CLI so operators can walk an existing repo/ tree
// into the DB, list what is inside, and inspect one repo. Later steps will
// wire the daemon and the Web UI to read from the same store.
func newConfigCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:           "config",
		Short:         "Inspect and populate the config database (v2)",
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

// newConfigImportCmd implements: agentloop config import <dir> [--config-db path]
//
// It walks <dir> for */config.yaml, LoadRepo's each subdirectory, and
// UpsertRepo's the result. Idempotent: rerunning against the same tree
// replaces each repo's rows in place so an operator can re-import after
// editing a file.
func newConfigImportCmd() *cobra.Command {
	var configDB string
	cmd := &cobra.Command{
		Use:           "import <dir>",
		Short:         "Import every loop/*/ subdirectory into the config database",
		Args:          cobra.ExactArgs(1),
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			path, err := resolveConfigDBPath(configDB)
			if err != nil {
				return err
			}
			return configImport(cmd.Context(), cmd.OutOrStdout(), args[0], path)
		},
	}
	cmd.Flags().StringVar(&configDB, "config-db", "", "path to the config SQLite database; default: "+configDBFlagHelp)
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

// newConfigExportCmd implements: agentloop config export <dir> [--config-db path]
//
// The v2 escape hatch (issue #687 §8.4): after the file loader and the
// git-sync sidecar go away, `export` reconstitutes the old loops/*/ layout
// (config.yaml, acpx-config, prompts/*.md for user-authored prompts) so an
// operator can back the DB up, diff it against git, or seed a fresh Pod.
func newConfigExportCmd() *cobra.Command {
	var configDB string
	cmd := &cobra.Command{
		Use:           "export <dir>",
		Short:         "Export every repo from the config database as a loop/*/ tree",
		Args:          cobra.ExactArgs(1),
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			path, err := resolveConfigDBPath(configDB)
			if err != nil {
				return err
			}
			return configExport(cmd.Context(), cmd.OutOrStdout(), args[0], path)
		},
	}
	cmd.Flags().StringVar(&configDB, "config-db", "", "path to the config SQLite database; default: "+configDBFlagHelp)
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

// configImport walks dir for */config.yaml entries, LoadRepo's each and
// UpsertRepo's it into the store at dbPath. The store is opened in
// read-write mode (Open creates the file if missing); the parent directory of
// dbPath is created up-front so the caller only needs a writable ancestor.
func configImport(ctx context.Context, out io.Writer, dir, dbPath string) error {
	configs, err := filepath.Glob(filepath.Join(dir, "*", "config.yaml"))
	if err != nil {
		return fmt.Errorf("scan %s: %w", dir, err)
	}
	if len(configs) == 0 {
		return fmt.Errorf("no loops found in %s", dir)
	}
	sort.Strings(configs)

	if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
		return fmt.Errorf("create parent of %s: %w", dbPath, err)
	}
	store, err := configdb.Open(dbPath)
	if err != nil {
		return err
	}
	defer func() { _ = store.Close() }()

	for _, cfgPath := range configs {
		configDir := filepath.Dir(cfgPath)
		repo, err := config.LoadRepo(configDir)
		if err != nil {
			return fmt.Errorf("load %s: %w", configDir, err)
		}
		if err := store.UpsertRepo(ctx, repo); err != nil {
			return err
		}
		_, _ = fmt.Fprintf(out, "imported %s (%d prompt(s))\n", repo.Name, len(repo.Prompts))
	}
	_, _ = fmt.Fprintf(out, "wrote %d repo(s) to %s\n", len(configs), dbPath)
	return nil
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

// configExport writes every repo in the store at dbPath into dir, re-creating
// the loops/*/ layout the file loader used to accept: config.yaml, acpx-config
// and prompts/*.md (user-authored prompts only — the built-ins are re-seeded
// by DefaultPrompts on a subsequent re-import, so writing them out would just
// duplicate the embedded copy). Refuses to write into an existing repo
// subdirectory so a rerun does not silently clobber an operator edit; the
// operator is expected to point export at a fresh directory.
func configExport(ctx context.Context, out io.Writer, dir, dbPath string) error {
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
		return fmt.Errorf("no repos in %s", dbPath)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create export dir %s: %w", dir, err)
	}
	for _, repo := range repos {
		repoDir := filepath.Join(dir, repo.Name)
		if _, err := os.Stat(repoDir); err == nil {
			return fmt.Errorf("refusing to overwrite %s (delete it or pick a fresh --dir)", repoDir)
		} else if !os.IsNotExist(err) {
			return fmt.Errorf("stat %s: %w", repoDir, err)
		}
		if err := os.MkdirAll(filepath.Join(repoDir, "prompts"), 0o755); err != nil {
			return fmt.Errorf("create %s: %w", repoDir, err)
		}
		cfgBytes, err := repo.Config.Marshal()
		if err != nil {
			return fmt.Errorf("marshal %s config: %w", repo.Name, err)
		}
		if err := os.WriteFile(filepath.Join(repoDir, "config.yaml"), cfgBytes, 0o644); err != nil {
			return fmt.Errorf("write %s config.yaml: %w", repo.Name, err)
		}
		if repo.AcpxConfigYAML != "" {
			if err := os.WriteFile(filepath.Join(repoDir, config.AcpxConfigFilename), []byte(repo.AcpxConfigYAML), 0o644); err != nil {
				return fmt.Errorf("write %s acpx-config: %w", repo.Name, err)
			}
		}
		userPrompts := 0
		for _, p := range repo.Prompts {
			if repo.Builtin[p.Name] {
				continue
			}
			data, err := p.Marshal()
			if err != nil {
				return fmt.Errorf("marshal %s prompt %q: %w", repo.Name, p.Name, err)
			}
			if err := os.WriteFile(filepath.Join(repoDir, "prompts", p.Name+".md"), data, 0o644); err != nil {
				return fmt.Errorf("write %s prompt %q: %w", repo.Name, p.Name, err)
			}
			userPrompts++
		}
		_, _ = fmt.Fprintf(out, "exported %s (%d user prompt(s))\n", repo.Name, userPrompts)
	}
	_, _ = fmt.Fprintf(out, "wrote %d repo(s) to %s\n", len(repos), dir)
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
