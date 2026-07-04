// Command agentloop runs agents on issues inside a Kubernetes cluster.
//
// agentloop is invoked as a long-lived process (`daemon` or `scheduler`
// subcommands) running inside a Pod. Configuration lives in the git-tracked
// loop/ directory; runtime state (clones and per-issue metadata) lives in
// loop-data/.
package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/guettli/agentloop/internal/buildinfo"
	"github.com/guettli/agentloop/internal/gitcred"
)

// dataDirFlagHelp is the trailing default-clause shown in --loop-data flag help.
// Kept short so flag usage lines stay readable.
const dataDirFlagHelp = "$XDG_CACHE_HOME/agentloop/<name> (name derived from the loop dir's parent)"

// globalLockFile is the basename of the historical single-tick lockfile
// under loop-data/. The K8s deployment uses a Lease for cross-replica
// exclusion, so nothing in this binary creates the file any more — but
// `agentloop status` still surfaces a stale one if it is present in the data
// directory (e.g. left over from a previous local run).
const globalLockFile = "agentloop.lock"

func main() {
	log.SetFlags(0)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := newRootCmd().ExecuteContext(ctx); err != nil {
		log.Fatalf("agentloop: %v", err)
	}
}

// newRootCmd returns the top-level "agentloop" command. It requires a
// subcommand: the runtime model is Kubernetes-only, so there is no bare-tick
// mode — operators run `agentloop daemon` or `agentloop scheduler`.
func newRootCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "agentloop",
		Short: "Run agents on issues (Kubernetes only)",
		// Cobra would otherwise print the usage block and a duplicate "Error:"
		// line for every RunE failure. main()'s log.Fatalf already reports the
		// error, and most failures are not usage errors.
		SilenceUsage:  true,
		SilenceErrors: true,
		Args:          cobra.NoArgs,
	}

	cmd.AddCommand(
		newInitCmd(),
		newStatusCmd(),
		newClusterStatusCmd(),
		newServeCmd(),
		newPasskeyCmd(),
		newGitCredentialCmd(),
		newDaemonCmd(),
		newVersionCmd(),
		newSchedulerCmd(),
		newRunIssueCmd(),
		newWebhookCmd(),
		newDoctorCmd(),
		newConfigCmd(),
	)
	return cmd
}

// newVersionCmd prints the build version, commit and start time of this
// binary. The same data is exposed in the Web UI footer, but a CLI flag is
// useful when the operator is shelled into the container.
func newVersionCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print build version, commit and start time",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			_, err := fmt.Fprintln(cmd.OutOrStdout(), buildinfo.Get().String())
			return err
		},
	}
}

// newGitCredentialCmd implements the git credential-helper protocol. Git
// invokes us as "agentloop git-credential <get|store|erase>" via the
// credential.helper value installed by helperCmd().
func newGitCredentialCmd() *cobra.Command {
	return &cobra.Command{
		Use:           "git-credential <get|store|erase>",
		Short:         "Git credential helper (invoked by git, not by users)",
		Args:          cobra.ExactArgs(1),
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			return gitcred.Run(args[0], os.Stdin, os.Stdout)
		},
	}
}

// helperCmd is the credential.helper value installed into each clone. The
// leading "!" tells git to run it as a shell command; the agentloop path is
// single-quoted so a path with spaces still parses.
//
// os.Executable() on Linux returns an absolute path (readlink of
// /proc/self/exe), and we validate that: a bare name would be resolved by git
// through $PATH and drift silently the moment the resolving directory changes
// (issue #603). A failure here is fatal because every authenticated git op on
// a private repo depends on the resulting helper — silently returning "" would
// let the worker start and abort during git setup, exactly the empty-output /
// watchdog-restart loop the issue is fixing.
func helperCmd() string {
	exe, err := os.Executable()
	if err != nil {
		log.Fatalf("agentloop: resolve own path for git credential helper: %v", err)
	}
	if !filepath.IsAbs(exe) {
		log.Fatalf("agentloop: own binary path %q is not absolute; git credential helper needs an absolute path", exe)
	}
	return "!'" + exe + "' git-credential"
}

// resolveDataDir returns the runtime data dir to use. An explicit dataDir is
// returned as-is; an empty dataDir is derived from loopDir via defaultDataDir.
func resolveDataDir(loopDir, dataDir string) (string, error) {
	if dataDir != "" {
		return dataDir, nil
	}
	return defaultDataDir(loopDir)
}

// defaultDataDir derives the runtime data directory from loopDir following the
// XDG cache convention. The result is "$XDG_CACHE_HOME/agentloop/<name>"
// (falling back to "$HOME/.cache/agentloop/<name>" when XDG_CACHE_HOME is
// unset), where <name> is the absolute parent directory of loopDir with the
// $HOME prefix stripped and remaining slashes replaced by underscores.
//
// Example: loopDir="/home/u/foo/loop" → "/home/u/.cache/agentloop/foo".
func defaultDataDir(loopDir string) (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve $HOME: %w", err)
	}
	abs, err := filepath.Abs(loopDir)
	if err != nil {
		return "", fmt.Errorf("resolve absolute loop dir: %w", err)
	}
	parent := filepath.Dir(abs)
	sep := string(filepath.Separator)
	if parent == home {
		return "", fmt.Errorf("cannot derive data dir: loop dir %q sits directly in $HOME; pass --loop-data explicitly", loopDir)
	}
	prefix := home + sep
	if !strings.HasPrefix(parent, prefix) {
		return "", fmt.Errorf("cannot derive data dir: loop dir %q is not under $HOME (%q); pass --loop-data explicitly", loopDir, home)
	}
	name := strings.ReplaceAll(parent[len(prefix):], sep, "_")
	cache := os.Getenv("XDG_CACHE_HOME")
	if cache == "" {
		cache = filepath.Join(home, ".cache")
	}
	return filepath.Join(cache, "agentloop", name), nil
}
