package main

import (
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/guettli/agentloop/internal/agent"
	"github.com/guettli/agentloop/internal/config"
)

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
func newRunIssueCmd() *cobra.Command {
	var (
		loopDir, dataDir string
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
			cfgPath := acpxConfigPath
			if cfgPath == "" {
				resolvedData, err := resolveDataDir(loopDir, dataDir)
				if err != nil {
					return err
				}
				cfgPath, err = inferAcpxConfig(loopDir, resolvedData, cloneDir)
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
	cmd.Flags().StringVar(&acpxConfigPath, "acpx-config", "", "explicit acpx-config path (default: derive from --loop-dir)")
	cmd.Flags().IntVar(&issueNumber, "issue", 0, "issue number this worker is running")
	cmd.Flags().StringVar(&session, "session", "", "acpx session name (stable per issue)")
	cmd.Flags().StringVar(&cloneDir, "clone-dir", "", "per-issue clone directory (working directory for acpx)")
	cmd.Flags().StringVar(&promptPath, "prompt", "", "absolute path to the rendered prompt file")
	cmd.Flags().StringVar(&outputPath, "output", "", "where to write the acpx JSON output stream")
	cmd.Flags().StringVar(&stderrPath, "stderr", "", "where to write acpx stderr")
	return cmd
}

// inferAcpxConfig finds the right acpx-config for the run, given that the
// worker is given clone-dir but not the loop name directly: the clone path
// always looks like <data>/<loop>/issues/<NNNN>/, so the loop name is the
// segment two levels above the clone.
func inferAcpxConfig(loopDir, dataDir, cloneDir string) (string, error) {
	rel := strings.TrimPrefix(cloneDir, dataDir+string(os.PathSeparator))
	parts := strings.Split(rel, string(os.PathSeparator))
	if len(parts) < 3 {
		return "", fmt.Errorf("run-issue: cannot infer loop name from clone-dir %q (expected <data>/<loop>/issues/<NNNN>)", cloneDir)
	}
	loopName := parts[0]
	// Confirm the loop exists, then return its acpx-config.
	cfgDir := loopDir + string(os.PathSeparator) + loopName
	if _, err := config.LoadLoop(cfgDir); err != nil {
		return "", fmt.Errorf("run-issue: load loop %q: %w", loopName, err)
	}
	return cfgDir + string(os.PathSeparator) + "acpx-config", nil
}
