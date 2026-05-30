# AgentLoop

You create issues, agents do it.

Uses:

- [forge](https://github.com/git-pkgs/forge) to access issue trackers (Github, Gitlab, Forgejo, ...)
- [ACPX](https://github.com/openclaw/acpx) to access agents (Claude, Codex, Gemini, ...)
- Golang

We recommend to run AgentLoop in a seperate user account.

Structure:

- loops/REPO-NAME/config.yaml
- loops/REPO-NAME/issues/NNNN
- loops/REPO-NAME/prompts/some-name.md

loops/REPO-NAME/config.yaml:

- Configures the repo-repo URL (like https://github.com/guettli/agentloop)
- Configures a global issue selector. Required: Usernames, otherwise everybody could give
  instructions to agents by creating issues!

loops/REPO-NAME/issues:
- Directory, for each issue there is a git clone in sub-directory. Example directory 1234 is the git
  clone for solving issue 1234

loops/REPO-NAME/prompts/some-name.md:
- Markdown prompt for agent.
- InputLabelSelector: At the top is a declaration which defines which issues get this prompt. Must not be empty.
- ProcessingLabels: Labels which are set during processing
- OutputLabels: Labels which are set when the process is done.
- By default only open issues are selected. Can be overwritten.
- New labels: When an agent gets this issue, the list of new labels.
- Concurrency level can be defined. By default 1.

# Loop

Every N minutes a Cron Job (`crontab -e` on Linux) executes `go run github.com/guettli/agentloop`.

It checks if there is still one agentloop running (lock in ./loops). If yes, then terminates.

for every loops/*/config.yaml file it starts a goroutine.

For each config:

for-each-1: Check if there are matching (open) issues. If yes, then check that no agent is active
for that issue (should not happen in the happy-path). then ensure clone in
loops/REPO-NAME/issues/NNNN exists and is on main. The directory might already exist. Set
ProcessingLabels. Start `acpx` with the prompt.

for-each-2: Check if agents are finished. If "yes", then set OutputLabels.

# Validation

for one loops/REPO-NAME directory, all InputLabelSelectors must be unique. It is invalid when two
would match.

ProcessingLabels must not match InputLabelSelectors. Otherwise a second agent would start when the
first agent starts to process an issue.

# Rate-Limit

Avoid continous starting of agents. For one issue, do not start an agent more often then 10 times
per hour.
