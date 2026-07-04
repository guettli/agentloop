package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/guettli/agentloop/internal/agent"
	"github.com/guettli/agentloop/internal/config"
	"github.com/guettli/agentloop/internal/configdb"
	"github.com/guettli/agentloop/internal/gitcred"
)

// preflightErrorKind is the error.data.errorKind tag ParseResult observes on
// output.json when preflight fails. It lets the loop runner (and the Web UI,
// once #602 lands) tell "the worker's environment was broken before the agent
// ever started" apart from "the agent produced a normal failure".
const preflightErrorKind = "worker_preflight_failed"

// preflightExitCode is the non-zero exit code the worker returns after a
// preflight failure. Distinct from acpx's own non-zero codes so operators can
// grep for it in Job logs.
const preflightExitCode = 78

// newRunIssueCmd is the foreground worker mode used inside per-issue Pods
// created by the Kubernetes JobDispatcher (internal/k8s.JobDispatcher.Start).
//
// The worker reads the acpx-config that the leader copied alongside the
// prompt — or, when --acpx-config is omitted, falls back to the loop's own
// acpx-config — and invokes acpx synchronously: the worker process IS the
// agent's parent and exits when acpx exits, so the Job's status is the lock's
// liveness signal.
//
// Forge tokens and agent CLI credentials are mounted into the Pod by the
// Job template (Secret envFrom / volumeMounts), not passed from the leader,
// so there is no auth-handover step here.
//
// Before invoking acpx the worker runs a preflight (workerPreflight) that
// verifies git is installed, the agentloop binary path resolves, and the
// per-clone credential.helper points at a file that actually exists on this
// Pod. A failure writes a structured JSON-RPC error message to --output and
// exits with preflightExitCode — the loop runner then reads output.json and
// escalates the issue with the specific reason rather than looping on the
// "empty output" watchdog restart the way issue #597 did.
func newRunIssueCmd() *cobra.Command {
	var (
		loopDir, dataDir string
		configDB         string
		acpxConfigPath   string
		issueNumber      int
		session          string
		cloneDir         string
		promptPath       string
		outputPath       string
		stderrPath       string
	)
	cmd := &cobra.Command{
		Use:           "run-issue",
		Short:         "Run one agent invocation foreground (used by the Kubernetes worker Pod)",
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if issueNumber <= 0 {
				return fmt.Errorf("--issue is required and must be > 0")
			}
			if session == "" || cloneDir == "" || promptPath == "" || outputPath == "" || stderrPath == "" {
				return fmt.Errorf("--session, --clone-dir, --prompt, --output and --stderr are all required")
			}
			if err := workerPreflight(cmd.Context(), cloneDir); err != nil {
				if wErr := writePreflightFailure(outputPath, stderrPath, err); wErr != nil {
					fmt.Fprintf(os.Stderr, "run-issue: write preflight failure: %v\n", wErr)
				}
				os.Exit(preflightExitCode)
			}
			cfgPath := acpxConfigPath
			if cfgPath == "" {
				resolvedData, err := resolveDataDir(loopDir, dataDir)
				if err != nil {
					return err
				}
				cfgPath, err = inferAcpxConfig(cmd.Context(), loopDir, resolvedData, cloneDir, configDB)
				if err != nil {
					return err
				}
			}
			acpxConfig, err := agent.LoadConfig(cfgPath)
			if err != nil {
				return fmt.Errorf("run-issue: load acpx-config: %w", err)
			}
			spec := agent.StartSpec{
				Config:     acpxConfig,
				CloneDir:   cloneDir,
				Session:    session,
				PromptPath: promptPath,
				OutputPath: outputPath,
				StderrPath: stderrPath,
			}
			return agent.Run(cmd.Context(), spec)
		},
	}
	cmd.Flags().StringVar(&loopDir, "loop-dir", "loop", "path to the (git-tracked) config directory")
	cmd.Flags().StringVar(&dataDir, "loop-data", "", "path to the runtime data directory; default: "+dataDirFlagHelp)
	cmd.Flags().StringVar(&configDB, "config-db", "", "path to the v2 config SQLite database; consulted for --acpx-config fallback when --loop-dir is not mounted")
	cmd.Flags().StringVar(&acpxConfigPath, "acpx-config", "", "explicit acpx-config path (default: derive from --loop-dir)")
	cmd.Flags().IntVar(&issueNumber, "issue", 0, "issue number this worker is running")
	cmd.Flags().StringVar(&session, "session", "", "acpx session name (stable per issue)")
	cmd.Flags().StringVar(&cloneDir, "clone-dir", "", "per-issue clone directory (working directory for acpx)")
	cmd.Flags().StringVar(&promptPath, "prompt", "", "absolute path to the rendered prompt file")
	cmd.Flags().StringVar(&outputPath, "output", "", "where to write the acpx JSON output stream")
	cmd.Flags().StringVar(&stderrPath, "stderr", "", "where to write acpx stderr")
	return cmd
}

// workerPreflight verifies the environment the worker Pod needs before it
// starts the agent. See issue #603: a broken credential helper on the shared
// PVC used to abort the worker during git setup, before acpx ever ran, which
// looked like "empty output.json" and drove the watchdog restart loop.
//
// The checks are cheap and specific — each failure names the exact thing that
// is missing so the escalated issue is diagnosable without kubectl.
func workerPreflight(ctx context.Context, cloneDir string) error {
	// git is used for every subsequent step (pre-commit install, agent's own
	// commits, push). A missing git binary is the loudest of the failure modes
	// and is checked first.
	if _, err := exec.LookPath("git"); err != nil {
		return fmt.Errorf("worker preflight: git not found on PATH: %w", err)
	}
	if err := exec.CommandContext(ctx, "git", "--version").Run(); err != nil {
		return fmt.Errorf("worker preflight: git --version failed: %w", err)
	}
	// The worker's own binary is what the credential helper on the LEADER
	// installed as `credential.helper` for each clone. When the leader and
	// worker share an image (the shipped default) the paths match; when they
	// diverge the mismatch surfaces here rather than silently as a git prompt
	// at push time.
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("worker preflight: resolve own binary path: %w", err)
	}
	if !filepath.IsAbs(exe) {
		return fmt.Errorf("worker preflight: own binary path %q is not absolute", exe)
	}
	// The per-clone credential.helper is a "!<abs-path> git-credential" shell
	// callback. Extract the path and verify it exists and is executable on
	// this Pod. An absent path is the exact incident from issue #597: the
	// helper referenced a bare `auth` name that no longer resolved on the PVC.
	helper, err := readCredentialHelper(ctx, cloneDir)
	if err != nil {
		return fmt.Errorf("worker preflight: read credential.helper for %s: %w", cloneDir, err)
	}
	if helper != "" {
		if err := gitcred.ValidateHelper(helper); err != nil {
			return fmt.Errorf("worker preflight: %w", err)
		}
		binPath := helperBinaryPath(helper)
		if binPath == "" {
			return fmt.Errorf("worker preflight: cannot extract binary path from credential.helper %q", helper)
		}
		info, statErr := os.Stat(binPath)
		if statErr != nil {
			return fmt.Errorf("worker preflight: credential.helper binary %q not found: %w", binPath, statErr)
		}
		if info.Mode()&0o111 == 0 {
			return fmt.Errorf("worker preflight: credential.helper binary %q is not executable (mode %v)", binPath, info.Mode())
		}
	}
	return nil
}

// readCredentialHelper returns the value git-config reports for
// credential.helper in dir, or "" if no local value is set. A tests-friendly
// missing-key exit (5) is silently mapped to "".
func readCredentialHelper(ctx context.Context, dir string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", "-C", dir, "config", "--local", "--get", "credential.helper")
	out, err := cmd.Output()
	if err != nil {
		var ee *exec.ExitError
		// `git config --get` exits 1 when the key is absent; that is not
		// an error for our purposes — a clone without a helper is fine.
		if errors.As(err, &ee) && ee.ExitCode() == 1 {
			return "", nil
		}
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// helperBinaryPath extracts the absolute path of the binary the shell-callback
// credential.helper invokes. Mirrors ValidateHelper's parse. Empty result means
// the callback shape is not one this preflight can inspect.
func helperBinaryPath(helper string) string {
	rest, ok := strings.CutPrefix(helper, "!")
	if !ok {
		return ""
	}
	rest = strings.TrimLeft(rest, " \t")
	if q, ok := strings.CutPrefix(rest, "'"); ok {
		if end := strings.IndexByte(q, '\''); end >= 0 {
			return q[:end]
		}
		return ""
	}
	if i := strings.IndexAny(rest, " \t"); i >= 0 {
		return rest[:i]
	}
	return rest
}

// writePreflightFailure writes a JSON-RPC error line to outputPath (matching
// the shape ParseResult reads from real acpx output) plus a plain-text one-liner
// to stderrPath. The error.data.errorKind is preflightErrorKind so #602 can
// render "worker environment broken" distinct from "agent errored".
func writePreflightFailure(outputPath, stderrPath string, cause error) error {
	msg := cause.Error()
	rec := map[string]any{
		"jsonrpc": "2.0",
		"error": map[string]any{
			"message": msg,
			"data": map[string]any{
				"errorKind": preflightErrorKind,
			},
		},
	}
	line, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(outputPath), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(outputPath, append(line, '\n'), 0o644); err != nil {
		return err
	}
	if stderrPath != "" {
		if err := os.MkdirAll(filepath.Dir(stderrPath), 0o755); err != nil {
			return err
		}
		_ = os.WriteFile(stderrPath, []byte(msg+"\n"), 0o644)
	}
	return nil
}

// inferAcpxConfig finds the right acpx-config for the run, given that the
// worker is given clone-dir but not the loop name directly: the clone path
// always looks like <data>/<loop>/issues/<NNNN>/, so the loop name is the
// segment two levels above the clone.
//
// The fallback is only reached when the dispatcher did not pass --acpx-config
// (the leader always does, so this path exists for manual `run-issue` runs).
// When configDB is set, we ask the v2 config store for the loop's stored Dir
// and load acpx-config from there — a Pod that mounts a config DB but not a
// loop/ tree can still resolve the file.
func inferAcpxConfig(ctx context.Context, loopDir, dataDir, cloneDir, configDB string) (string, error) {
	rel := strings.TrimPrefix(cloneDir, dataDir+string(os.PathSeparator))
	parts := strings.Split(rel, string(os.PathSeparator))
	if len(parts) < 3 {
		return "", fmt.Errorf("run-issue: cannot infer loop name from clone-dir %q (expected <data>/<loop>/issues/<NNNN>)", cloneDir)
	}
	loopName := parts[0]
	if configDB != "" {
		if path, ok, err := acpxConfigFromDB(ctx, configDB, loopName); err != nil {
			return "", err
		} else if ok {
			return path, nil
		}
	}
	// Confirm the repo config exists, then return its acpx-config.
	cfgDir := loopDir + string(os.PathSeparator) + loopName
	if _, err := config.LoadRepo(cfgDir); err != nil {
		return "", fmt.Errorf("run-issue: load repo %q: %w", loopName, err)
	}
	return cfgDir + string(os.PathSeparator) + "acpx-config", nil
}

// acpxConfigFromDB looks the loop up in the config DB and returns
// <repo.Dir>/acpx-config if the row exists. A missing repo (ErrNotFound) is
// not an error — we fall through to the file loader so an operator can run a
// worker against an out-of-DB loop dir during a v1→v2 transition.
func acpxConfigFromDB(ctx context.Context, dbPath, loopName string) (string, bool, error) {
	store, err := configdb.Open(dbPath)
	if err != nil {
		return "", false, fmt.Errorf("run-issue: open config-db %s: %w", dbPath, err)
	}
	defer func() { _ = store.Close() }()
	repo, err := store.LoadOne(ctx, loopName)
	if err != nil {
		if errors.Is(err, configdb.ErrNotFound) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("run-issue: load repo %q from config-db: %w", loopName, err)
	}
	return filepath.Join(repo.Dir, "acpx-config"), true, nil
}
