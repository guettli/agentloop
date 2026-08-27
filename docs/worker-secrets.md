# Worker secrets

AgentLoop hands each worker (and the agent inside it) a set of **convention-named
Secrets** — as env vars, as files, or both. The operator creates the Secrets
out-of-band (`kubectl`/GitOps); AgentLoop only references them **by name**, so no
secret value ever passes through the config DB or the leader process. Every
reference is **optional**, so an absent Secret at any level is a plain no-op.

## The three levels

Injected in order, most-specific last:

| Secret name | scope |
|---|---|
| `agentloop-worker-secrets` | instance-wide (every worker) |
| `agentloop-repo-<loop>-secrets` | one repo (loop) |
| `agentloop-repo-<loop>-issue-<n>-secrets` | one issue |

`<loop>` is the loop name run through dns1123. The repo/issue levels are only
added when the loop name is non-empty.

## Two ways each Secret is consumed

Pick per key, by where you want it to land.

### As env vars — `envFrom`

Every data key becomes an environment variable on the worker verbatim, which the
agent inherits. On a duplicate key the more-specific level wins
(issue > repo > instance), and container env still wins over all of them.

Use for tokens, API keys, base URLs.

### As files — volume mount

Every data key becomes a file, read-only, under:

```
/run/agentloop/secrets/instance/<key>
/run/agentloop/secrets/repo/<key>
/run/agentloop/secrets/issue/<key>
```

Use for **file-shaped** credentials that a tool wants as a path, not an env var:
a kubeconfig, a TLS client cert, an SSH key, an `.npmrc`.

Each level is a separate subdirectory (not one merged directory), so two levels
may reuse the same key without colliding, and precedence stays explicit.

> **Not available in devcontainer mode.** Workers built by envbuilder rebuild
> `/` and temp-remount every existing mount, which fails on read-only Secret
> volumes (`temp remount: … permission denied`). So the **file** mounts are
> skipped for devcontainer repos; their Secrets still arrive as **env vars**.
> File-shaped secrets in devcontainer mode need envbuilder ignore-path support.

## Example: a read-only kubeconfig, per repo

A tenant who owns a cluster grants a coding agent read-only access **without
handing AgentLoop any cluster access** — the credential is just data in their
own repo Secret.

1. Against **their** cluster (where they have admin, the operator does not):

   ```sh
   go run github.com/syself/readonly-kubernetes-service-account@latest \
     kubeconfig --apply --long-lived -o kubeconfig agent-readonly
   ```

2. Store it under key `kubeconfig` in their repo Secret:

   ```sh
   kubectl -n agentloop create secret generic agentloop-repo-<repo>-secrets \
     --from-file=kubeconfig=./kubeconfig
   ```

3. Their workers mount it at `/run/agentloop/secrets/repo/kubeconfig`. Point the
   agent at it, e.g. via the repo Secret's env side too:

   ```
   KUBECONFIG=/run/agentloop/secrets/repo/kubeconfig
   ```

The agent can now `kubectl get ...` against that cluster, scoped to that repo's
workers only. See the read-only role notes in the syself tool for what
`read-all-except-secrets` allows (everything read except Secrets and
exec/attach/port-forward/proxy).
