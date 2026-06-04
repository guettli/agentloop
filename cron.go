package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/guettli/agentloop/internal/auth"
)

func runCron(args []string) error {
	fs := flag.NewFlagSet("cron", flag.ContinueOnError)
	loopFlag := fs.String("loop-dir", "", "loop config dir (default: <binary-dir>/loop)")
	dataFlag := fs.String("loop-data", "", "loop data dir (default: <binary-dir>/loop-data)")
	logFlag := fs.String("log", "", "log file (default: $HOME/.sharedinbox-agent-logs/agentloop-cron.log)")
	if err := fs.Parse(args); err != nil {
		return err
	}

	// Resolve installation directory from the binary path so loop/ and
	// loop-data/ are found regardless of the working directory cron uses.
	instDir, err := binaryDir()
	if err != nil {
		return fmt.Errorf("resolve binary dir: %w", err)
	}

	loopDir := *loopFlag
	if loopDir == "" {
		loopDir = filepath.Join(instDir, "loop")
	}
	dataDir := *dataFlag
	if dataDir == "" {
		dataDir = filepath.Join(instDir, "loop-data")
	}

	home, _ := os.UserHomeDir()

	// Replace PATH with a known-good set; cron strips the environment.
	_ = os.Setenv("PATH", strings.Join([]string{
		filepath.Join(home, ".npm-global", "bin"),
		filepath.Join(home, ".nix-profile", "bin"),
		filepath.Join(home, "go", "bin"),
		"/usr/local/bin",
		"/usr/bin",
		"/bin",
	}, ":"))

	// Populate GITEA_TOKEN from the forge config file if absent from the env.
	if os.Getenv("GITEA_TOKEN") == "" {
		if tok := auth.TokenForDomain("codeberg.org"); tok != "" {
			_ = os.Setenv("GITEA_TOKEN", tok)
		}
	}

	logPath := *logFlag
	if logPath == "" {
		logPath = filepath.Join(home, ".sharedinbox-agent-logs", "agentloop-cron.log")
	}
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		return fmt.Errorf("create log dir: %w", err)
	}
	lf, err := os.OpenFile(logPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return fmt.Errorf("open log: %w", err)
	}
	// Not deferred: keep open so that any log.Fatalf in main can still write.
	// The OS closes the fd on exit.
	log.SetOutput(lf)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	log.Printf("[%s] starting agentloop", time.Now().Format(time.RFC3339))
	runErr := runAll(ctx, loopDir, dataDir)
	if runErr != nil {
		log.Printf("[%s] error: %v", time.Now().Format(time.RFC3339), runErr)
	} else {
		log.Printf("[%s] done", time.Now().Format(time.RFC3339))
	}
	return runErr
}

// binaryDir returns the directory containing the running executable,
// resolving symlinks, so callers can locate loop/ and loop-data/ alongside it.
func binaryDir() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	exe, err = filepath.EvalSymlinks(exe)
	if err != nil {
		return "", err
	}
	return filepath.Dir(exe), nil
}
