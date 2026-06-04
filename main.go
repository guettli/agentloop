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
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"

	"github.com/guettli/agentloop/internal/agent"
	"github.com/guettli/agentloop/internal/config"
	"github.com/guettli/agentloop/internal/gitcred"
	"github.com/guettli/agentloop/internal/lock"
	"github.com/guettli/agentloop/internal/loop"
	"github.com/guettli/agentloop/internal/tracker"
)

// globalLockFile is the lock ensuring only one agentloop runs at a time.
const globalLockFile = "agentloop.lock"

func main() {
	log.SetFlags(0)

	if len(os.Args) > 1 && os.Args[1] == "init" {
		if err := runInit(os.Args[2:]); err != nil {
			log.Fatalf("agentloop init: %v", err)
		}
		return
	}

	if len(os.Args) > 1 && os.Args[1] == "status" {
		if err := runStatus(os.Args[2:]); err != nil {
			log.Fatalf("agentloop status: %v", err)
		}
		return
	}

	if len(os.Args) > 1 && os.Args[1] == "serve" {
		if err := runServe(os.Args[2:]); err != nil {
			log.Fatalf("agentloop serve: %v", err)
		}
		return
	}

	if len(os.Args) > 1 && os.Args[1] == "passkey" {
		if err := runPasskey(os.Args[2:]); err != nil {
			log.Fatalf("agentloop passkey: %v", err)
		}
		return
	}

	if len(os.Args) > 1 && os.Args[1] == "cron" {
		if err := runCron(os.Args[2:]); err != nil {
			// Error already logged to the log file by runCron.
			os.Exit(1)
		}
		return
	}

	// git credential-helper protocol: git invokes us as
	// "agentloop git-credential <get|store|erase>". Resolve the token from the
	// same source as forge (see internal/gitcred). Keep output to stdout clean.
	if len(os.Args) > 1 && os.Args[1] == "git-credential" {
		op := ""
		if len(os.Args) > 2 {
			op = os.Args[2]
		}
		if err := gitcred.Run(op, os.Stdin, os.Stdout); err != nil {
			log.Fatalf("agentloop git-credential: %v", err)
		}
		return
	}

	if err := run(); err != nil {
		log.Fatalf("agentloop: %v", err)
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

func run() error {
	loopDir := flag.String("loop", "loop", "path to the (git-tracked) config directory")
	dataDir := flag.String("loop-data", "", "path to the runtime data directory (clones, metadata); default: "+dataDirFlagHelp)
	flag.Parse()

	resolvedData, err := resolveDataDir(*loopDir, *dataDir)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	return runAll(ctx, *loopDir, resolvedData)
}

// dataDirFlagHelp is the trailing default-clause shown in -loop-data flag help.
// Kept short so flag usage lines stay readable.
const dataDirFlagHelp = "$XDG_CACHE_HOME/agentloop/<name> (name derived from the loop dir's parent)"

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
		return "", fmt.Errorf("cannot derive data dir: loop dir %q sits directly in $HOME; pass -loop-data explicitly", loopDir)
	}
	prefix := home + sep
	if !strings.HasPrefix(parent, prefix) {
		return "", fmt.Errorf("cannot derive data dir: loop dir %q is not under $HOME (%q); pass -loop-data explicitly", loopDir, home)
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
	r := &loop.Runner{
		Loop:      l,
		Acpx:      acpxCfg,
		Tracker:   tr,
		IssuesDir: filepath.Join(dataDir, l.Name, "issues"),
		HelperCmd: helperCmd(),
	}
	return r.Run(ctx)
}
