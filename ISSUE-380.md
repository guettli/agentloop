## Goal

Add a second loop config so the running agentloop instance also services the new repository `https://github.com/guettli/gitops`, acting from the `guettlibot` GitHub account and re-using the existing agentloop `GITHUB_TOKEN` for both regular and admin-scoped operations.

## Background discovered while planning

- A "loop" in this codebase is a single sub-directory of `loop/` (or `example/loop/`) containing `config.yaml`, `acpx-config`, and optionally a `prompts/` directory. Multiple loops are processed concurrently in every tick — adding a repo is purely a config change, no Go code changes are required.
- `guettlibot` exists on github.com (id 288619862) and has previously been used as the agent identity (see `internal/loop/snapshot_test.go:39-46` which already special-cases author=`guettlibot` self-comments). agentloop acts as whichever account owns the token in `GITHUB_TOKEN`; the bot identity is therefore selected purely by the PAT loaded into the `agentloop-secrets` Secret.
- `internal/auth/auth.go:42-47` already implements the "admin token equals normal token" behaviour by default: if `GITHUB_ADMIN_TOKEN` is unset, `AdminTokenForDomain("github.com")` falls back to `GITHUB_TOKEN`. So "admin token identical to the agentloop token" requires **no** new env var — it is the default. We will only document this.
- `https://github.com/guettli/gitops` currently returns 404. The loop will fail clone/fetch until the repo is created. This is a prerequisite outside this PR's scope but must be called out.

## Changes

### 1. New loop config: `example/loop/gitops/`

Add these three files, mirroring the structure of `example/loop/agentloop/`:

- `example/loop/gitops/config.yaml`
  ```yaml
  repoURL: https://github.com/guettli/gitops
  usernames:
    - guettli
  exclusionLabels:
    - NeedSupervisor
  headBranch: main
  ```
  Keep the file minimal — rate-limit, idle-alert, and webhook fields are left at defaults so the file matches `example/loop/agentloop/config.yaml`. No prompts/ directory is shipped: `defaultPrompts` defaults to `true`, so the built-in `plan` / `code` prompts apply automatically.

- `example/loop/gitops/acpx-config` — byte-for-byte copy of `example/loop/agentloop/acpx-config` (same agent: `claude`, same `--approve-all` global flag). The comments about OpenRouter routing apply identically; leave them as-is so users have one reference example.

- No `prompts/` directory. Rely on the built-in `plan` and `code` prompts. (Once we have repo-specific guidance for gitops, override only the prompts that diverge — keeping the rest defaulted.)

### 2. README updates

In `README.md`, add a short sub-section under the existing loop/config description (after the `loop/REPO-NAME/config.yaml` documentation block, around line 67) titled **"Servicing multiple repositories"** with three points:

1. The `loop/` directory can hold any number of repo sub-directories; every tick reconciles all of them concurrently.
2. The same `agentloop-secrets` Secret (specifically `GITHUB_TOKEN`) is sufficient for every repo whose forge is the same host (e.g. github.com), provided the underlying PAT has push + label + comment scopes on all repos served. agentloop acts as whichever account owns that PAT.
3. `GITHUB_ADMIN_TOKEN` only needs to be set when admin-scoped operations (auto-installing webhooks via `admin:repo_hook`) need a different PAT than the day-to-day loop token. When the loop PAT already has admin scope (the guettli/guettlibot setup), leave `GITHUB_ADMIN_TOKEN` unset and `auth.AdminTokenForDomain` will fall back to `GITHUB_TOKEN` (see `internal/auth/auth.go:42-47`).

Cross-link from the `botUsernames` comment in `example/loop/agentloop/config.yaml` to this new section so newcomers find it.

### 3. Kubernetes manifest annotation

In `contrib/k8s/agentloop.yaml`, update only the comments around the `agentloop-loop` ConfigMap volume (`mountPath: /loop`) to note that the ConfigMap can carry multiple `<repo-name>/` sub-trees (e.g. `agentloop/` and `gitops/`) and they will all be scheduled. No spec changes are required — `--loop=/loop` already discovers every sub-directory.

Mention in the comment near the `agentloop-secrets` Secret (around line 75) that for the `guettli/{agentloop,gitops}` setup `GITHUB_TOKEN` alone is sufficient because the same `guettlibot` PAT carries the scopes needed for both the day-to-day loop and webhook admin operations.

### 4. Prerequisite call-out (in the PR description, not the code)

The PR description must state:

- `https://github.com/guettli/gitops` does not yet exist; until it is created (and the `guettlibot` PAT has push access to it) the new loop will log clone failures every tick. Create the repo and grant `guettlibot` push + admin:repo_hook before merging the deployment config that includes this loop.
- No agentloop-side change is needed to "use the guettlibot account": the identity is whichever account owns `GITHUB_TOKEN`. If the deployment's secret currently holds a `guettli` PAT and the goal is to switch to a `guettlibot` PAT, that is a Secret/ops change in the deployment repo, outside this PR.

## Out of scope (deliberately)

- Creating the `guettli/gitops` GitHub repo, the `guettlibot` PAT, or pushing the loop config into the production `agentloop-loop` ConfigMap. Those are deployment-time actions in the user's ops repo, not source-tree changes.
- Repo-specific prompt customization for gitops. We ship with the built-in `plan` / `code` prompts; new prompt files can be added incrementally once the repo's workflows are understood.
- Code changes to support per-loop bot identities. The current "one token = one bot account per forge host" model is sufficient because both repos sit under github.com and share the same bot.

## Verification

- `go test ./...` continues to pass (no Go code touched).
- `agentloop init --dry-run` (or whichever init/validate flag is current) loads `example/loop/gitops/config.yaml` without strict-YAML errors.
- Manual sanity-check by pointing a local `agentloop scheduler --loop=example/loop` at the tree with `GITHUB_TOKEN` set to a `guettlibot` PAT and observing that both loops register in the tick summary log line.
