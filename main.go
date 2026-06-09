// Command agentloop runs agents on issues.
//
// It is meant to be invoked periodically (e.g. from cron). On each invocation
// it acquires a global lock, then for every loop/*/config.yaml it runs the
// reconcile and for-each steps described in README.md ("Loop").
//
// Configuration lives in the git-tracked loop/ directory; runtime state (clones
// and per-issue metadata) lives in loop-data/.
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/guettli/agentloop/internal/agent"
	"github.com/guettli/agentloop/internal/buildinfo"
	"github.com/guettli/agentloop/internal/config"
	"github.com/guettli/agentloop/internal/gitcred"
	"github.com/guettli/agentloop/internal/lock"
	"github.com/guettli/agentloop/internal/loop"
	"github.com/guettli/agentloop/internal/notify"
	"github.com/guettli/agentloop/internal/tracker"
)

// globalLockFile is the lock ensuring only one agentloop runs at a time.
const globalLockFile = "agentloop.lock"

// dataDirFlagHelp is the trailing default-clause shown in --loop-data flag help.
// Kept short so flag usage lines stay readable.
const dataDirFlagHelp = "$XDG_CACHE_HOME/agentloop/<name> (name derived from the loop dir's parent)"

func main() {
	log.SetFlags(0)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := newRootCmd().ExecuteContext(ctx); err != nil {
		log.Fatalf("agentloop: %v", err)
	}
}

// newRootCmd returns the top-level "agentloop" command. With no subcommand it
// runs one tick (the same behaviour the cron job uses), so existing scheduled
// invocations keep working unchanged.
func newRootCmd() *cobra.Command {
	var loopDir, dataDir string
	cmd := &cobra.Command{
		Use:   "agentloop",
		Short: "Run agents on issues",
		// Cobra would otherwise print the usage block and a duplicate "Error:"
		// line for every RunE failure. main()'s log.Fatalf already reports the
		// error, and most failures are not usage errors.
		SilenceUsage:  true,
		SilenceErrors: true,
		Args:          cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			resolvedData, err := resolveDataDir(loopDir, dataDir)
			if err != nil {
				return err
			}
			return runAll(cmd.Context(), loopDir, resolvedData)
		},
	}
	cmd.Flags().StringVar(&loopDir, "loop-dir", "loop", "path to the (git-tracked) config directory")
	cmd.Flags().StringVar(&dataDir, "loop-data", "", "path to the runtime data directory (clones, metadata); default: "+dataDirFlagHelp)

	cmd.AddCommand(
		newInitCmd(),
		newStatusCmd(),
		newServeCmd(),
		newCronCmd(),
		newPasskeyCmd(),
		newGitCredentialCmd(),
		newDaemonCmd(),
		newVersionCmd(),
		newSchedulerCmd(),
		newRunIssueCmd(),
		newWebhookCmd(),
		newPreflightCmd(),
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
// single-quoted so a path with spaces still parses. Returns "" if the binary
// path cannot be resolved (credential help is then disabled).
func helperCmd() string {
	exe, err := os.Executable()
	if err != nil {
		log.Printf("cannot resolve agentloop path for git credential helper: %v", err)
		return ""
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

// runAll acquires the global lock and runs every loop concurrently. It returns
// nil (and does nothing) when another agentloop already holds the lock.
func runAll(ctx context.Context, loopDir, dataDir string) error {
	self, err := lock.Self()
	if err != nil {
		return err
	}
	globalLock := filepath.Join(dataDir, globalLockFile)
	acquired, err := lock.TryAcquire(globalLock, self)
	if err != nil {
		return err
	}
	if !acquired {
		log.Println("another agentloop is running; exiting")
		return nil
	}
	defer func() { _ = lock.Release(globalLock) }()

	configs, err := filepath.Glob(filepath.Join(loopDir, "*", "config.yaml"))
	if err != nil {
		return err
	}

	// Run every loop, even if some fail: one repo's error must not prevent the
	// others from being processed. Collect the errors, log each as it happens,
	// and return them joined so the command exits non-zero (cron surfaces the
	// failure) without skipping any repo.
	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		errs []error
	)
	for _, cfgPath := range configs {
		configDir := filepath.Dir(cfgPath)
		wg.Add(1)
		go func(configDir string) {
			defer wg.Done()
			if err := runLoop(ctx, configDir, dataDir); err != nil {
				name := filepath.Base(configDir)
				log.Printf("loop %s: %v", name, err)
				mu.Lock()
				errs = append(errs, fmt.Errorf("loop %s: %w", name, err))
				mu.Unlock()
			}
		}(configDir)
	}
	wg.Wait()
	return errors.Join(errs...)
}

// runLoop loads the config from loop/REPO-NAME and runs it, with runtime state
// under loop-data/REPO-NAME.
func runLoop(ctx context.Context, configDir, dataDir string) error {
	l, err := config.LoadLoop(configDir)
	if err != nil {
		return err
	}
	acpxCfg, err := agent.LoadConfig(filepath.Join(configDir, "acpx-config"))
	if err != nil {
		return err
	}
	tr, err := tracker.New(ctx, l.Config.RepoURL)
	if err != nil {
		return err
	}
	notifier, err := notify.New(l.Config.SupervisorNotifyURLs)
	if err != nil {
		return fmt.Errorf("notifier: %w", err)
	}
	r := &loop.Runner{
		Loop:      l,
		Acpx:      acpxCfg,
		Tracker:   tr,
		Notifier:  notifier,
		IssuesDir: filepath.Join(dataDir, l.Name, "issues"),
		HelperCmd: helperCmd(),
	}
	return r.Run(ctx)
}
