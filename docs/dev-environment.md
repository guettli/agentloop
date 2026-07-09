# Dev environment

Every per-issue worker Pod runs the agent CLI against a fresh clone of
the target repo. Anything the agent needs on `PATH` — Go, Node, Python,
Ruby, a private-registry `pnpm` install, `pre-commit`, `docker` for
tests, project-specific linters — must be present in that Pod.

Baking every toolchain into the shared agentloop image does not scale
across a fleet where each repo has its own stack. Instead, each repo
declares its own build environment through one of three mechanisms
below and agentloop picks it up on every run.

This page is the **end-user spec**. Some mechanisms already ship; some
are planned. Each section calls out its status.

## Why not "just use the default image"?

The default worker image (`ghcr.io/guettli/agentloop:latest`) ships
`agentloop`, `acpx` and the agent CLIs (Claude/Codex/Gemini) — enough
for agentloop to execute at all, but not enough for the agent to
actually build, test or push the repo. When the agent shells out to
`go build` and Go is missing, the run reports success (the agent
"tried") but produces broken commits, or the agent works around the
missing toolchain in ways that look correct on paper but fail in CI.

Silently missing tools is one of the most expensive failure modes
agentloop has. The three mechanisms below let the repo make its own
declaration, so the failure surfaces at Pod start rather than deep
inside the agent run.

## Choosing a mechanism

| Mechanism      | Best for                                | Cold-start cost | Status  |
|----------------|-----------------------------------------|-----------------|---------|
| devcontainer   | polyglot repos, VS Code / Codespaces parity | one image build | ships   |
| flake.nix      | Nix shops, hermetically pinned toolchains | first-run only  | planned |
| setup script   | small repos, quick bootstrap            | every issue     | planned |

Pick one — agentloop does not chain fallbacks. `.devcontainer/` plus a
`flake.nix` in the same repo is fine (both files exist for their own
reasons), but agentloop only follows whichever mechanism the loop
config selects; the other is ignored.

The default is "no mechanism": the worker runs
`containers[0].image` from the Job template as-is. This is the right
choice for a repo whose default worker image already carries the
toolchain (a custom `workerImage` per repo, see
[Deployment](/docs/deployment)).

## Configuration

Each repo's config (in the config DB, or authored as
`repo/<name>/config.yaml` and imported with `agentloop config import`)
selects the mechanism:

```yaml
devcontainer: true    # ships today — see Mechanism 1 below
```

Future mechanisms are planned to piggyback on the same field or a new
`devEnvironment:` selector; the exact key name will be finalised when
that work lands. This page tracks the target UX; the JSON schema at
[`api/config.schema.json`](https://github.com/guettli/agentloop/blob/main/api/config.schema.json)
is the source of truth for what actually validates today.

## Mechanism 1 — devcontainer (ships)

Set `devcontainer: true` on the repo (via the Web UI, or in
`repo/<name>/config.yaml` before `agentloop config import`). The
dispatcher then swaps the worker container for [`coder/envbuilder`](https://github.com/coder/envbuilder),
which reads `.devcontainer/devcontainer.json` from the fresh clone and
builds an OCI image **inside the worker Pod** — daemonless, no
`docker.sock` mount, no external registry writes. The agent CLI then
runs inside that just-built image.

The Kubernetes plumbing (envbuilder image reference, PodSpec overlay,
`--worker-binary` injection) is documented in
[Deployment](/docs/deployment) under "Worker image". This page covers
only the repo-side story.

### Making a repo agentloop-ready

The repo needs two things:

1. A `.devcontainer/devcontainer.json` that works locally (in VS Code,
   Codespaces, or `devcontainer build`). Any base image supported by
   envbuilder works; glibc-based bases (debian, ubuntu) are the
   safest because the injected `agentloop` binary is glibc.

2. The agentloop devcontainer Feature, which installs `acpx` and (by
   default) `pre-commit`:

   ```jsonc
   // .devcontainer/devcontainer.json
   {
     "image": "mcr.microsoft.com/devcontainers/base:debian",
     "features": {
       "ghcr.io/devcontainers/features/node:1": {},
       "ghcr.io/devcontainers/features/go:1": {},
       "ghcr.io/guettli/agentloop/agentloop:0": {
         "acpxVersion": "0.10.0",
         "installPreCommit": true
       }
     }
   }
   ```

   See [`contrib/devcontainer-feature/src/agentloop/README.md`](https://github.com/guettli/agentloop/tree/main/contrib/devcontainer-feature/src/agentloop)
   for the full Feature reference.

The `agentloop` binary itself is **not** installed by the Feature —
agentloop injects it into every worker Pod from a shared volume via an
init-container. Same devcontainer therefore works unchanged as a
local IDE environment.

### Agent credentials

Agent credentials (Claude auth, acpx sessions) live under `$HOME` on
the shared PVC, mounted onto the built devcontainer at runtime. The
devcontainer image itself is stateless — rebuilding it does not lose
the login. See "Agent authentication" in
[Deployment](/docs/deployment) for the full model.

### Failure modes

- **Build timeout** — envbuilder's build eats into the agent's
  `activeDeadlineSeconds`; the dispatcher already adds a build margin
  on top of the prompt's `timeout` (see `internal/k8s/dispatcher.go`),
  but a very slow first build on a fresh cache can still trip. Bump
  the prompt's `timeout` if this hits repeatedly.
- **Missing agentloop Feature** — the build succeeds but `acpx` is
  missing on `PATH`, and the agent run fails immediately. Add the
  Feature (see above).
- **Alpine/musl base** — the injected `agentloop` binary refuses to
  execute on musl. Switch to a glibc base image.

## Mechanism 2 — flake.nix (planned)

**Status: not yet implemented.**

Repos that pin their toolchain with Nix ship a `flake.nix` with a
`devShell`. Every dependency version is content-addressed, so a
CI run in April and an agentloop run in November of the same commit
resolve to the exact same tools.

### Target UX

```yaml
# repo/<name>/config.yaml (import format)
devEnvironment: flake   # selector name TBD; see current schema
```

The worker Pod would run:

```
nix develop --command agentloop run-issue <flags>
```

Every process the agent forks (`go build`, `pytest`, `pre-commit`,
`git`) then inherits the devShell environment.

### Example flake

```nix
# flake.nix
{
  inputs.nixpkgs.url = "github:NixOS/nixpkgs/nixos-24.05";
  outputs = { self, nixpkgs }:
    let pkgs = nixpkgs.legacyPackages.x86_64-linux;
    in {
      devShells.x86_64-linux.default = pkgs.mkShell {
        packages = [
          pkgs.go_1_22
          pkgs.nodejs_20
          pkgs.pre-commit
        ];
      };
    };
}
```

### Open questions (design decisions before implementation)

- **Ephemeral vs. baked.** Build a Nix-derived image once (like
  envbuilder does for devcontainer) or invoke `nix develop --command`
  on every run? Baked caches better; on-demand is simpler.
- **Nix in the worker image.** The worker image needs a working Nix
  installation. Ship a separate `-nix` worker image tag, or expect the
  operator to point `workerImage:` at their own?
- **Store persistence.** Reuse a `/nix` PVC across runs so the first
  run pays the fetch cost and subsequent runs are instant.

## Mechanism 3 — Setup script (planned)

**Status: not yet implemented.**

The quickest bootstrap: the repo ships a shell script at a
well-defined path and agentloop runs it before invoking `acpx`.

### Target UX

Repo layout:

```
.agentloop/
  setup.sh                # executable, POSIX sh or bash
```

Repo config (import format):

```yaml
# repo/<name>/config.yaml
devEnvironment: script   # selector name TBD
```

The worker then executes `.agentloop/setup.sh` once per per-issue
clone, before invoking `acpx`. Contract:

- **CWD** — the fresh per-issue clone.
- **Env** — same as `acpx` (including `GITHUB_TOKEN` for private
  module fetches). Setup runs inside the same PodSpec, so it inherits
  `envFrom` on the template.
- **Exit code** — non-zero fails the run loudly (agentloop treats it
  the same as a crash: escalates to `NeedSupervisor` after the retry
  budget rather than silently producing an empty `output.json`).
- **Output** — stdout and stderr are captured into
  `run-XXXX/setup.log` on the shared PVC so the failure is
  inspectable after the fact.

### Example

```bash
#!/usr/bin/env bash
set -euo pipefail
apt-get update
apt-get install -y --no-install-recommends libpq-dev
go mod download
```

### Open questions

- **Path.** `.agentloop/setup.sh` (namespaced), `./setup.sh` at repo
  root (visible), or reuse the devcontainer convention of
  `.devcontainer/on-create.sh` / `scripts/setup.sh`?
- **Cache.** Should the script's effect be cached across runs on the
  same PVC (mount a subPath for `/opt/tools`), or run fresh every
  issue for reproducibility?

## Debugging

- **Pod is stuck.** `kubectl -n agentloop describe pod <worker>`
  distinguishes envbuilder build failures (init-container events)
  from agent hangs (`Running` until deadline).
- **Agent runs but the toolchain is wrong.** `kubectl exec -it
  <worker> -- <tool> --version` while the Pod is alive. In scheduler
  mode, worker Pods are short-lived — inspect via a fresh Pod that
  mounts the same PVC.
- **envbuilder logs.** The build log is on the worker Pod's stdout
  until the agent takes over: `kubectl -n agentloop logs <worker> -f`.
- **`agentloop doctor`** validates a fixed catalogue of assertions
  against the ambient environment at Pod startup (see "Guarding the
  worker environment" in [Deployment](/docs/deployment)). It runs
  once envbuilder is done, so it catches missing binaries in the
  built environment too.

## Non-goals

- **No autodetection.** agentloop does not scan the repo for
  `.devcontainer/`, `flake.nix` and `.agentloop/setup.sh` and pick
  one. The operator selects explicitly in the loop config — silence
  beats guessing (see AGENTS.md).
- **No fallback chain.** Selecting `script` and shipping a broken
  script does not fall back to devcontainer. The failure is loud.
- **No secrets in the setup contract.** The setup script inherits the
  worker Pod's env (which includes the forge token). It does **not**
  see agent credentials or the encryption key — those stay under
  `$HOME` on the PVC and in `agentloop-secrets` respectively.
