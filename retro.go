package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/spf13/cobra"

	"github.com/guettli/agentloop/internal/configdb"
	"github.com/guettli/agentloop/internal/retro"
)

// defaultRetroSince is the fallback --since window the retro command applies
// when the operator does not specify one. Three days matches the length of
// the ad-hoc walk described in issue #937 that motivated this command.
const defaultRetroSince = 3 * 24 * time.Hour

// newRetroCmd implements: agentloop retro [--since 3d] [--limit 10]
// [--config-db path] [--repo-data dir] [--format text|json]
//
// The command aggregates every finished run whose run-stats.json sidecar
// carries an EndTime inside the window and prints a summary keyed by issue:
// counts, cost, tokens, context peak, top-N most retried issues and most
// expensive successful runs, plus a failure-class breakdown so an operator
// can pick something to improve on the next round.
func newRetroCmd() *cobra.Command {
	var (
		configDB, dataDir string
		since             string
		limit             int
		format            string
	)
	cmd := &cobra.Command{
		Use:           "retro",
		Short:         "Summarise recent runs across every loop (read-only)",
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			window, err := retro.ParseSince(since, defaultRetroSince)
			if err != nil {
				return err
			}
			dbPath, err := resolveConfigDBPath(configDB)
			if err != nil {
				return err
			}
			resolvedData, err := resolveDataDir(dataDir)
			if err != nil {
				return err
			}
			now := time.Now().UTC()
			opts := retro.Options{
				Since: now.Add(-window),
				Until: now,
				Limit: limit,
			}
			return runRetro(cmd.Context(), cmd.OutOrStdout(), dbPath, resolvedData, opts, format)
		},
	}
	cmd.Flags().StringVar(&configDB, "config-db", "", "path to the v2 config SQLite database; default: "+configDBFlagHelp)
	cmd.Flags().StringVar(&dataDir, "repo-data", "", "path to the runtime data directory; default: "+dataDirFlagHelp)
	cmd.Flags().StringVar(&since, "since", "", "window to summarise; e.g. \"3d\", \"1w\", \"72h\" (default 3d)")
	cmd.Flags().IntVar(&limit, "limit", retro.DefaultLimit, "top-N cap for the most-retried / most-expensive tables")
	cmd.Flags().StringVar(&format, "format", "text", "output format: text or json")
	return cmd
}

// runRetro opens the config store, builds the report and writes it out. Split
// out from newRetroCmd so tests can drive the same path without going through
// cobra.
func runRetro(ctx context.Context, w io.Writer, dbPath, dataDir string, opts retro.Options, format string) error {
	store, err := configdb.Open(dbPath)
	if err != nil {
		return err
	}
	defer func() { _ = store.Close() }()
	// A data dir that is not there produces a perfectly formatted report
	// claiming zero runs, which reads as "the cluster did nothing" rather than
	// "you are looking in the wrong place" (issue #971). Fail instead.
	if err := checkDataDir(dataDir); err != nil {
		return err
	}
	rep, err := retro.Build(ctx, store, dataDir, opts)
	if err != nil {
		return err
	}
	return writeRetroReport(w, rep, format)
}

// checkDataDir returns an actionable error when the resolved --repo-data
// directory does not exist or is not a directory. Read-only reporting commands
// call this before building a report so a mis-resolved path is an error rather
// than an empty result.
func checkDataDir(dataDir string) error {
	info, err := os.Stat(dataDir)
	if errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("repo-data directory %q does not exist; pass --repo-data (default: %s)", dataDir, dataDirFlagHelp)
	}
	if err != nil {
		return fmt.Errorf("repo-data directory %q: %w", dataDir, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("repo-data path %q is not a directory", dataDir)
	}
	return nil
}

// writeRetroReport dispatches to the requested format. The text format is the
// interactive default; json is stable across schema changes so it is the
// format a script or CI would use.
func writeRetroReport(w io.Writer, rep *retro.Report, format string) error {
	switch format {
	case "", "text":
		return retro.FormatText(w, rep)
	case "json":
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(rep)
	}
	return fmt.Errorf("unknown --format %q: expected text or json", format)
}
