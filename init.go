package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"

	forges "github.com/git-pkgs/forge"

	"github.com/guettli/agentloop/internal/config"
	"github.com/guettli/agentloop/internal/loop"
)

// runInit implements: agentloop init [-loop dir] [-loop-data dir] <repo-url>
func runInit(args []string) error {
	fs := flag.NewFlagSet("init", flag.ContinueOnError)
	loopDir := fs.String("loop", "loop", "config directory to create")
	dataDir := fs.String("loop-data", "loop-data", "runtime data directory to create")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return fmt.Errorf("usage: agentloop init [-loop dir] [-loop-data dir] <repo-url>")
	}
	return initLoop(*loopDir, *dataDir, fs.Arg(0))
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
		filepath.Join(dest, "config.yaml"):   configYAML(repoURL, owner),
		filepath.Join(dest, "acpx-config"):   acpxConfig(),
		filepath.Join(promptsDir, "plan.md"): planPromptMD(),
		filepath.Join(promptsDir, "code.md"): codePromptMD(),
	}
	for path, content := range files {
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			return err
		}
	}

	fmt.Printf("Created %s (commit it in git) and %s (runtime, git-ignored).\n", dest, dataDir)
	fmt.Printf("Edit %s to set the allowed usernames, then run agentloop.\n", filepath.Join(dest, "config.yaml"))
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

// promptMD builds a prompt file declaring all three labels explicitly from the
// recommended naming convention (loop/<name>, -in-progress, -done).
func promptMD(name, extraFrontMatter, body string) string {
	base := config.LabelNamespace + name
	return fmt.Sprintf(`---
inputLabel: %s
processingLabel: %s
outputLabel: %s
%s---
%s`,
		base, base+config.InProgressSuffix, base+config.DoneSuffix, extraFrontMatter, body)
}

func planPromptMD() string {
	return promptMD("plan", "concurrency: 3\n", `You are a planning agent.

Read the issue description and write a concise, concrete implementation plan.
Your final message is posted back to the issue as a comment.

Do not change any code and do not open a pull request.
`)
}

func codePromptMD() string {
	return promptMD("code", "concurrency: 1\n", `You are a coding agent working inside a clean checkout of this repository.

Implement the change requested in the issue description. Work only from the
issue title and body — there are no other instructions to read.

Guidelines:

- Keep the change focused: implement exactly what the issue asks, nothing more.
- Match the surrounding code's style, naming and structure. Read neighbouring
  files before writing new code.
- Add or update tests when you change behaviour, and make sure the existing
  checks pass.

When the work is done:

- Commit your work on a new branch named after the issue (for example
  issue-<NNNN>-short-description).
- Open a pull request that references the issue (e.g. "Closes #<NNNN>") with a
  short description of what changed and how you verified it.

Your final message is posted back to the issue as a comment, so summarise what
you did and link the pull request.
`)
}
