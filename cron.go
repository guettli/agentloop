package main

import (
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/guettli/agentloop/internal/auth"
)

// newCronCmd implements: agentloop cron [--loop-dir dir] [--loop-data dir] [--log file]
//
// Unlike the other subcommands, cron's --loop-dir defaults to the empty string
// so runCron can fall back to <binary-dir>/loop — the path cron's stripped
// environment knows nothing about.
func newCronCmd() *cobra.Command {
	var loopFlag, dataFlag, logFlag string
	cmd := &cobra.Command{
		Use:           "cron",
		Short:         "Run one tick under cron, with a fixed PATH and a log file",
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := runCronTick(cmd, loopFlag, dataFlag, logFlag); err != nil {
				// runCronTick has already written the error to the log file;
				// exit non-zero without going through main()'s log.Fatalf so
				// the message is not duplicated.
				os.Exit(1)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&loopFlag, "loop-dir", "", "loop config dir (default: <binary-dir>/loop)")
	cmd.Flags().StringVar(&dataFlag, "loop-data", "", "loop data dir (default: "+dataDirFlagHelp+")")
	cmd.Flags().StringVar(&logFlag, "log", "", "log file (default: $HOME/.sharedinbox-agent-logs/agentloop-cron.log)")
	return cmd
}

// runCronTick is the cron command's body, split out so it can return an error
// (which the RunE wrapper converts to os.Exit(1) after the log file is
// already populated).
func runCronTick(cmd *cobra.Command, loopFlag, dataFlag, logFlag string) error {
	// Resolve installation directory from the binary path so loop/ and
	// loop-data/ are found regardless of the working directory cron uses.
	instDir, err := binaryDir()
	if err != nil {
		return fmt.Errorf("resolve binary dir: %w", err)
	}

	loopDir := loopFlag
	if loopDir == "" {
		loopDir = filepath.Join(instDir, "loop")
	}
	dataDir, err := resolveDataDir(loopDir, dataFlag)
	if err != nil {
		return err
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

	logPath := logFlag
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

	log.Printf("[%s] starting agentloop", time.Now().Format(time.RFC3339))
	runErr := runAll(cmd.Context(), loopDir, dataDir)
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
