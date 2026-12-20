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
  Auto-merge merges only the head commit that passed CI and the review gate,
  pinned at the forge (#1596).
- A stranger's issue or PR that a maintainer @-mentions the bot on is linked,
  not quoted. The prompt marks it as untrusted.

**The agent itself is not trusted.** It reads repository contents,
dependencies, web pages and CI logs, any of which can carry a prompt
injection. Treat everything inside a worker Pod as readable by the agent.
That includes the forge token, every `agentloop-worker-*` and
`agentloop-repo-<loop>-*` Secret, and the model credential (see below).

What limits a worker:

- It runs as a Kubernetes Job under a ServiceAccount with no RBAC and no
  Kubernetes API token.
- It reaches the leader's RunStore with a projected token for the RunStore
  audience only. The token is bound to the Pod and lives about as long as the
  Job deadline. The RunStore only lets it read and write its own loop and
  issue, and its own run where the Pod carries the run binding.
- Leader-only secrets (the config DB encryption key, the webhook secret, the
  admin forge tokens) are not handed to workers. The shipped job template runs
  `agentloop doctor --profile worker`, which fails on leader-only env vars or
  a mounted API token.
- The model proxy (#1585) keeps the provider API key in the daemon. It is
  off by default and works with an API key only (not a Claude subscription).
  Enable it with `--model-proxy-addr`, `--model-proxy-upstream`,
  `--model-proxy-worker-url` and `MODEL_PROXY_API_KEY`; only then does no
  worker get the Claude credential.

**Known limits.** These are accepted for now and tracked in #1540:

- Without the model proxy, a worker holds the fleet-wide Claude credential
  and can replace it for later runs (`PutCredential`).
- The forge token a worker uses to push and open PRs is fleet-wide, not
  scoped to one repo.
- Workers have open outbound network access. A prompt-injected agent can
  send whatever its Pod holds anywhere.
- Worker-to-RunStore traffic is not encrypted (no TLS); it is meant to stay
  inside the cluster or a private network.
- AgentLoop does not protect against a malicious operator or a compromised
  leader.

Reports that break the allowlist, let one run read or change another run's
data, or get leader-only secrets into a worker are especially welcome.
