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
		filepath.Join(dest, "config.yaml"):    configYAML(repoURL, owner),
		filepath.Join(dest, "acpx-config"):    acpxConfig(),
		filepath.Join(promptsDir, "plan.md"):  planPromptMD(),
		filepath.Join(promptsDir, "code.md"):  codePromptMD(),
		filepath.Join(promptsDir, "merge.md"): mergePromptMD(),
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
// recommended naming convention (loop/<name>, -in-process, -done).
func promptMD(name, extraFrontMatter, body string) string {
	base := config.LabelNamespace + name
	return fmt.Sprintf(`---
inputLabel: %s
inProcessLabel: %s
outputLabel: %s
%s---
%s`,
		base, base+config.InProcessSuffix, base+config.DoneSuffix, extraFrontMatter, body)
}

func planPromptMD() string {
	return promptMD("plan", "concurrency: 3\n", `You are a planning agent.

Read the issue description and write a concise, concrete implementation plan.
Your final message is posted back to the issue as a comment.

Do not change any code and do not open a pull request.
`)
}

func codePromptMD() string {
	return promptMD("code", "concurrency: 1\nroutes:\n  merge: loop/merge\n", `You are a coding agent working inside a clean checkout of this repository.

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
you did and link the pull request. End the message with the following marker
on its own line so agentloop hands the issue off to the merge prompt, which
will get CI green and merge the PR:

<!-- loop-route: merge -->
`)
}

func mergePromptMD() string {
	return promptMD("merge", "concurrency: 1\ntimeout: 2h\nroutes:\n  escalate: NeedSupervisor\n", `You are a merging agent. A coding agent has already opened a pull request that
closes this issue. Your job is to get its CI green and then merge it.

Work only from the issue title and body and the pull request that references
this issue — there are no other instructions to read.

Steps:

- Find the open pull request that closes this issue.
- If the PR branch is behind the configured head branch (typically `+"`main`"+`),
  bring it up to date by rebasing onto that head branch and force-pushing the
  branch. Prefer rebase over a merge commit so history stays linear; fall
  back to "merge the head branch into the PR branch" only if the project's
  merge strategy requires it (read the repo's merge settings if unsure).
- If the rebase has conflicts you cannot resolve mechanically, escalate
  rather than guessing. Likewise, if the branch contains commits whose author
  is not the agentloop user, escalate instead of force-pushing — a human may
  be collaborating on the branch.
- Check the pull request's CI status. If checks are still running, wait for
  them to finish (poll periodically) within your timeout budget.
- If CI passes, merge the pull request and you are done.
- If CI fails, check out the pull request's branch in the local clone, read
  the failing job logs, fix the underlying problem, commit the fix on the same
  branch and push. Then re-check CI.
- If the head branch has advanced again while you were fixing CI, repeat the
  rebase step before re-checking CI.
- Do not open a second pull request: keep working on the existing one.

If CI cannot be made green after a reasonable effort (the failure is outside
your control — flaky infrastructure, a required external service, or a problem
you do not know how to fix), end your final message with the following marker
on its own line so the issue is escalated to a human:

<!-- loop-route: escalate -->

Your final message is posted back to the issue as a comment, so summarise what
you did and whether the pull request was merged.
`)
}
