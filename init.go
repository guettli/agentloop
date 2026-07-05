package main

import (
	"fmt"
	"os"
	"path/filepath"

	forges "github.com/git-pkgs/forge"
	"github.com/spf13/cobra"

	"github.com/guettli/agentloop/internal/config"
	"github.com/guettli/agentloop/internal/loop"
)

// newInitCmd implements: agentloop init [--out dir] [--loop-data dir] <repo-url>
//
// Scaffolds a loops/<repo>/ directory on disk (config.yaml, acpx-config,
// prompts/) that an operator loads into the config DB via
// `agentloop config import <dir>`. The daemon itself never reads --out at
// runtime any more (issue #687: the config DB is the sole source of truth).
func newInitCmd() *cobra.Command {
	var outDir, dataDir string
	cmd := &cobra.Command{
		Use:           "init <repo-url>",
		Short:         "Scaffold a loop directory ready for `agentloop config import`",
		Args:          cobra.ExactArgs(1),
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			resolvedData, err := resolveDataDir(dataDir)
			if err != nil {
				return err
			}
			return initLoop(outDir, resolvedData, args[0])
		},
	}
	cmd.Flags().StringVar(&outDir, "out", "loop", "directory to scaffold the loop into")
	cmd.Flags().StringVar(&dataDir, "loop-data", "", "runtime data directory to create; default: "+dataDirFlagHelp)
	return cmd
}

// runInit lets tests exercise the init command without constructing the full
// root command tree. It mirrors what main() does for a real invocation.
func runInit(args []string) error {
	cmd := newInitCmd()
	cmd.SetArgs(args)
	return cmd.Execute()
}

// initLoop scaffolds loopDir/<repo> (config.yaml, acpx-config, prompts/) and
// creates dataDir. It refuses to overwrite an existing loop directory.
func initLoop(loopDir, dataDir, repoURL string) error {
	_, owner, repo, err := forges.ParseRepoURL(repoURL)
	if err != nil {
		return fmt.Errorf("parse repo URL: %w", err)
	}

	dest := filepath.Join(loopDir, repo)
	if _, err := os.Stat(dest); err == nil {
		return fmt.Errorf("%s already exists", dest)
	} else if !os.IsNotExist(err) {
		return err
	}

	promptsDir := filepath.Join(dest, "prompts")
	if err := os.MkdirAll(promptsDir, 0o755); err != nil {
		return err
	}
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return err
	}

	files := map[string]string{
		filepath.Join(dest, "config.yaml"): configYAML(repoURL, owner),
		filepath.Join(dest, "acpx-config"): acpxConfig(),
	}
	for path, content := range files {
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			return err
		}
	}

	fmt.Printf("Created %s (commit it in git) and %s (runtime, git-ignored).\n", dest, dataDir)
	fmt.Printf("Edit %s to set the allowed usernames, then run agentloop.\n", filepath.Join(dest, "config.yaml"))
	fmt.Printf("The default plan/code workflow is built in; drop files into %s to customize it.\n",
		promptsDir)
	return nil
}

func configYAML(repoURL, owner string) string {
	return fmt.Sprintf(`%s
repoURL: %s
usernames:
  - %s
exclusionLabels:
  - %s
headBranch: main
`, config.SchemaHeader, repoURL, owner, loop.SupervisorLabel)
}

func acpxConfig() string {
	return `agent: claude
# The agent runs non-interactively (no TTY), so permission prompts have no one
# to answer them and default to "deny" — the agent then cannot run any tool.
# --approve-all auto-approves tool requests so the agent can actually work.
globalArgs: [--approve-all]
# Other optional acpx flags:
# globalArgs: [--approve-all, --json-strict]   # acpx-global flags, before the agent
# promptArgs: [--model, sonnet]                 # agent-scoped flags, after the agent name
#
# Routing through OpenRouter instead of Anthropic/OpenAI directly:
# OpenRouter is wire-compatible with both APIs, so the same agent CLIs work
# unchanged — set the matching env vars on the worker and pick a slug from
# https://openrouter.ai/models. agentloop never reads the API key; the agent
# CLI does. See KUBERNETES.md § "Routing through OpenRouter" for the full recipe.
#   agent: claude  + env ANTHROPIC_BASE_URL=https://openrouter.ai/api/v1,
#                    ANTHROPIC_AUTH_TOKEN=<openrouter-key>
#                  + promptArgs: [--model, anthropic/claude-3.7-sonnet]
#   agent: codex   + env OPENAI_BASE_URL=https://openrouter.ai/api/v1,
#                    OPENAI_API_KEY=<openrouter-key>
#                  + promptArgs: [--model, openai/gpt-4o]
#
# A free-text label distinguishing this agent login (e.g. "personal", "work",
# "openrouter") from your other accounts. agentloop appends it to every issue
# summary so two accounts on the same host are easy to tell apart.
# account: personal
`
}
