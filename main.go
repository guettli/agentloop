// Command agentloop runs agents on issues.
//
// It is meant to be invoked periodically (e.g. from cron). On each invocation
// it acquires a global lock, then for every loops/*/config.yaml it runs the
// reconcile and for-each steps described in README.md ("Loop").
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"

	"github.com/guettli/agentloop/internal/agent"
	"github.com/guettli/agentloop/internal/config"
	"github.com/guettli/agentloop/internal/lock"
	"github.com/guettli/agentloop/internal/loop"
	"github.com/guettli/agentloop/internal/tracker"
)

// forgeTokenEnv holds the API token agentloop passes to the forge client.
const forgeTokenEnv = "AGENTLOOP_FORGE_TOKEN"

// globalLockFile is the lock (inside the loops directory) ensuring only one
// agentloop runs at a time.
const globalLockFile = "agentloop.lock"

func main() {
	log.SetFlags(0)
	if err := run(); err != nil {
		log.Fatalf("agentloop: %v", err)
	}
}

func run() error {
	loopsDir := flag.String("loops", "loops", "path to the loops directory")
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	return runAll(ctx, *loopsDir, os.Getenv(forgeTokenEnv))
}

// runAll acquires the global lock and runs every loop concurrently. It returns
// nil (and does nothing) when another agentloop already holds the lock.
func runAll(ctx context.Context, loopsDir, token string) error {
	self, err := lock.Self()
	if err != nil {
		return err
	}
	globalLock := filepath.Join(loopsDir, globalLockFile)
	acquired, err := lock.TryAcquire(globalLock, self)
	if err != nil {
		return err
	}
	if !acquired {
		log.Println("another agentloop is running; exiting")
		return nil
	}
	defer func() { _ = lock.Release(globalLock) }()

	if token == "" {
		return fmt.Errorf("%s is not set", forgeTokenEnv)
	}

	configs, err := filepath.Glob(filepath.Join(loopsDir, "*", "config.yaml"))
	if err != nil {
		return err
	}

	var wg sync.WaitGroup
	for _, cfgPath := range configs {
		dir := filepath.Dir(cfgPath)
		wg.Add(1)
		go func(dir string) {
			defer wg.Done()
			if err := runLoop(ctx, dir, token); err != nil {
				log.Printf("loop %s: %v", filepath.Base(dir), err)
			}
		}(dir)
	}
	wg.Wait()
	return nil
}

// runLoop loads and runs one loops/REPO-NAME directory.
func runLoop(ctx context.Context, dir, token string) error {
	l, err := config.LoadLoop(dir)
	if err != nil {
		return err
	}
	acpxCfg, err := agent.LoadConfig(filepath.Join(dir, "acpx-config"))
	if err != nil {
		return err
	}
	tr, err := tracker.New(ctx, l.Config.RepoURL, token)
	if err != nil {
		return err
	}
	r := &loop.Runner{
		Loop:      l,
		Acpx:      acpxCfg,
		Tracker:   tr,
		IssuesDir: filepath.Join(dir, "issues"),
	}
	return r.Run(ctx)
}
