## Goal

Make a forge admin token available to agentloop for future repo-admin actions (e.g. installing forge webhooks automatically). The tick loop does not consume it yet; this issue only plumbs the value through, the Kubernetes-native way.

## Design (Kubernetes-only)

Because agentloop now only runs on Kubernetes, the admin token lives in a `Secret` and is projected into the leader Pod as an environment variable — same shape as the existing forge token. There is **no** `config.yaml` field, **no** inline literal, and **no** new path on disk.

### Resolution: a sibling of the regular forge token

The regular forge token is resolved by `internal/auth.TokenForDomain` from domain-specific env vars (`GITHUB_TOKEN`, `GITLAB_TOKEN`, `GITEA_TOKEN`, `BITBUCKET_TOKEN`) and a `FORGE_TOKEN` fallback. The admin token mirrors that with an `_ADMIN_TOKEN` suffix:

| Domain | Domain-specific env | Fallback |
|---|---|---|
| github.com / GHE | `GITHUB_ADMIN_TOKEN` | `FORGE_ADMIN_TOKEN` |
| gitlab.com | `GITLAB_ADMIN_TOKEN` | `FORGE_ADMIN_TOKEN` |
| codeberg.org / Gitea / Forgejo | `GITEA_ADMIN_TOKEN` | `FORGE_ADMIN_TOKEN` |
| bitbucket.org | `BITBUCKET_ADMIN_TOKEN` | `FORGE_ADMIN_TOKEN` |

Unlike `TokenForDomain`, there is **no** fallback to `~/.config/forge/config`: the forge CLI has no notion of an admin token, and on Kubernetes the canonical store is the `Secret` projected via `envFrom`. Reading the file would only add a quietly-shadowing surface.

The token is **leader-only**. It is intentionally not added to the worker Pod template's `envFrom`, so the agent CLI running inside a worker Pod cannot pick it up via the git-credential helper or via the agent's shell tool. This matches the existing caveat in README that webhook installation needs repo-admin scope — that scope must not leak into agent-controlled execution.

## Implementation

### 1. `internal/auth/auth.go`

Add `AdminTokenForDomain(domain string) string`:

```go
// AdminTokenForDomain returns the admin-scoped forge token for domain, or ""
// if none is configured. Resolution is env-only (no forge-config-file
// fallback): GITHUB_ADMIN_TOKEN / GITLAB_ADMIN_TOKEN / GITEA_ADMIN_TOKEN /
// BITBUCKET_ADMIN_TOKEN per domain, then FORGE_ADMIN_TOKEN as a cross-forge
// fallback. On Kubernetes the operator projects these from the
// agentloop-secrets Secret via envFrom.
func AdminTokenForDomain(domain string) string { ... }
```

Implementation is a near-copy of `envToken`, suffixed with `_ADMIN_TOKEN`. No new exported types; no change to `TokenForDomain` so existing callers (`gitcred`, the loop) are untouched.

### 2. `internal/auth/auth_test.go`

Table-driven test for `AdminTokenForDomain`:
- Each domain-specific env var resolves correctly via `t.Setenv`.
- `FORGE_ADMIN_TOKEN` is used when no domain-specific var is set.
- A domain-specific var beats `FORGE_ADMIN_TOKEN` when both are set.
- All env vars unset → returns `""`.
- Confirm there is no `~/.config/forge/config` read (set `XDG_CONFIG_HOME` to a temp dir holding a `forge/config` with a stray `token=` line and assert the result is still `""`).

### 3. KUBERNETES.md

- Extend the example `agentloop-secrets` `Secret` to include a commented-out `FORGE_ADMIN_TOKEN` / `GITHUB_ADMIN_TOKEN` line, with a one-line note explaining what it is for.
- Add a short subsection under "Auth handover" titled e.g. "Admin token (optional)" stating:
  - What scope to provision (repo-admin / equivalent), kept distinct from the regular token's least-privilege scope.
  - That it is referenced from the **leader** (scheduler) Deployment via `envFrom`, **not** from the worker PodSpec template — and why (do not grant admin scope to agent-executed code).
  - Rotation = `kubectl apply` on the Secret; no clone rewrite, no Deployment rollout.
- Update the auth-handover table to mention the admin token alongside `GITHUB_TOKEN` / `FORGE_TOKEN`.

### 4. README.md

- Near the existing forge-token paragraph (~line 1029): add a 3-4 line note that an optional admin-scoped token can be provided via `*_ADMIN_TOKEN` / `FORGE_ADMIN_TOKEN`, separately from the regular forge token, and that the current code base does not consume it yet — it is plumbing for future features such as automatic webhook installation.
- In the webhooks section (~line 1166, where it currently reads "agentloop never installs webhooks itself — it would need repo-admin scope and an ownership model for deletion"): leave the current behaviour text but add a forward-pointing sentence that the admin-token plumbing is now in place; an ownership model still has to be built before auto-installation lands.
- Cross-link to KUBERNETES.md for the Secret recipe.

## Non-goals

- No `config.yaml` schema change. No `forgeAdminToken` / `forgeAdminTokenEnv` field.
- No consumer of the admin token in this PR. No webhook installer, no API call, no log line at startup.
- No change to `internal/auth.TokenForDomain`, `internal/gitcred`, or the worker PodSpec/dispatcher.
- No global / cluster-wide token store. One Secret per agentloop install, exactly like today; per-loop scoping would only matter once a consumer ships.

## Files touched

- `internal/auth/auth.go` — `AdminTokenForDomain` (~25 lines).
- `internal/auth/auth_test.go` — coverage for the new function.
- `KUBERNETES.md` — Secret example + "Admin token (optional)" subsection + auth-handover table row.
- `README.md` — short doc paragraph near the existing forge-token section and a forward-pointing sentence in the webhooks section.
