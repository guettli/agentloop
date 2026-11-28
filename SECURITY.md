# Security policy

## Reporting a vulnerability

Please **do not open a public issue** for a security problem.

Report it privately through GitHub: on the repository page open
**Security → Report a vulnerability**. That creates a private advisory that
only the maintainers can see. Include what you found, how to reproduce it,
and what an attacker gains.

You can expect a first answer within a week. Fixes land on `main` and ship in
the next `v0.0.N` release. Once a fix is released, the advisory is published
and you are credited unless you ask not to be.

## Supported versions

Only the latest release tag is supported. AgentLoop is a continuously
deployed service, so fixes are not backported.

## Security model

AgentLoop runs an AI coding agent on issues and pushes its work as pull
requests. What it protects, and what it does not:

**Trust is anchored on an author allowlist.** Each repo config lists
`usernames` (humans) and `bot_usernames`. Login names are compared
case-insensitively. Only text and PRs from those accounts steer AgentLoop:

- Issues are picked up only if an allowlisted user opened them.
- Comments, PR reviews and review comments from other users are filtered out
  before they reach a prompt.
- A PR counts as an issue's PR only if an allowlisted account opened it.
  Auto-merge merges only the exact commit that was reviewed (#1596).
- A stranger's issue or PR that a maintainer @-mentions the bot on is linked,
  not quoted. The prompt marks it as untrusted.

**The agent itself is not trusted.** It reads repository contents,
dependencies, web pages and CI logs, any of which can carry a prompt
injection. Treat everything inside a worker Pod as readable by the agent:

- The worker runs as a Kubernetes Job under a ServiceAccount with no RBAC and
  no mounted token.
- Its RunStore identity is a short-lived, Pod-bound token that is scoped to
  its own run (#1540).
- Leader-only secrets (the config DB encryption key, the webhook secret, the
  ClickHouse DSN) never reach workers. `agentloop doctor --profile worker`
  checks this.
- With the model proxy (#1585), the model provider's API key stays in the
  daemon. The worker only holds a Pod-bound token that is worthless once the
  Pod is gone.

**Known limits.** These are accepted for now and documented in #1540:

- Workers have open outbound network access. A prompt-injected agent can
  send whatever its Pod holds anywhere.
- The forge token a worker uses to push and open PRs is fleet-wide, not
  scoped to one repo.
- Without the model proxy, the worker holds the Claude subscription
  credential.
- AgentLoop does not protect against a malicious operator or a compromised
  leader.

Reports that break the allowlist, let one run read or change another run's
data, or get leader-only secrets into a worker are especially welcome.
