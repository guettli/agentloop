package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"

	forges "github.com/git-pkgs/forge"

	"github.com/guettli/agentloop/internal/loop"
)

// runInit implements: agentloop init [-loop dir] [-loop-data dir] <repo-url>
func runInit(args []string) error {
	fs := flag.NewFlagSet("init", flag.ContinueOnError)
	loopDir := fs.String("loop", "loop", "config directory to create")
	dataDir := fs.String("loop-data", "", "runtime data directory to create; default: "+dataDirFlagHelp)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return fmt.Errorf("usage: agentloop init [-loop dir] [-loop-data dir] <repo-url>")
	}
	resolvedData, err := resolveDataDir(*loopDir, *dataDir)
	if err != nil {
		return err
	}
	return initLoop(*loopDir, resolvedData, fs.Arg(0))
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
	fmt.Printf("The default plan/code/merge workflow is built in; drop files into %s to customize it.\n",
		promptsDir)
	return nil
}

func configYAML(repoURL, owner string) string {
	return fmt.Sprintf(`repoURL: %s
usernames:
  - %s
exclusionLabels:
  - %s
headBranch: main
`, repoURL, owner, loop.SupervisorLabel)
}

func acpxConfig() string {
	return `agent: claude
# The agent runs non-interactively (no TTY), so permission prompts have no one
# to answer them and default to "deny" — the agent then cannot run any tool.
# --approve-all auto-approves tool requests so the agent can actually work.
globalArgs: [--approve-all]
# Other optional acpx flags:
# globalArgs: [--approve-all, --json-strict]   # acpx-global flags, before the agent
# execArgs: [--model, sonnet]                   # exec-scoped flags, after "exec"
`
}
