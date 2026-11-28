# Dev environment

Every per-issue worker runs the agent against a fresh clone of the target
repo. Anything the agent needs on `PATH` — language runtimes, private
package installs, `prek` (or `pre-commit`), containers for tests,
project-specific linters — must be present on that worker.

Baking every toolchain into the shared agentloop image does not scale
across a fleet where each repo has its own stack. Instead, each repo
declares its own build environment through one of two mechanisms below
and agentloop picks it up on every run.

This page is the **end-user spec**. Some mechanisms already ship; some are
planned. Each section calls out its status.

## Why not "just use the default image"?

The default worker image ships the agentloop service and the agent
runtimes (Claude/Codex/Gemini) — enough for agentloop to execute at all,
but not enough for the agent to actually build, test or push the repo.
When the agent shells out to a build command and the toolchain is missing,
the run reports success (the agent "tried") but produces broken commits,
or the agent works around the missing toolchain in ways that look correct
on paper but fail in CI.

Silently missing tools is one of the most expensive failure modes agentloop
has. The two mechanisms below let the repo make its own declaration, so
the failure surfaces at worker start rather than deep inside the agent run.

## Choosing a mechanism

| Mechanism      | Best for                                | Cold-start cost | Status  |
|----------------|-----------------------------------------|-----------------|---------|
| devcontainer   | polyglot repos, VS Code / Codespaces parity | one image build | ships   |
| setup script   | small repos, quick bootstrap            | every issue     | planned |

Pick one — agentloop does not chain fallbacks. `.devcontainer/` plus a
setup script in the same repo is fine (both exist for their own
reasons), but agentloop only follows whichever mechanism the loop config
selects; the other is ignored.

The default is "no mechanism": the worker runs the default image as-is.
This is the right choice for a repo whose default worker image already
carries the toolchain (override with a custom `workerImage` on the repo).

## Configuration

Each repo's config (a row in the SQLite config DB, edited through the
Web UI's **Add repo** flow) selects the mechanism. `devcontainer: true`
selects Mechanism 1 below; future mechanisms are planned to piggyback
on the same field or a new `devEnvironment:` selector, and the exact
key name will be finalised when that work lands. This page tracks the
target UX.

## Mechanism 1 — devcontainer (ships)

Set `devcontainer: true` on the repo via the Web UI's **Add repo**
form. The dispatcher then swaps the worker for
[`coder/envbuilder`](https://github.com/coder/envbuilder), which reads
`.devcontainer/devcontainer.json` from the fresh clone and builds an OCI
image **inside the worker** — daemonless. The agent then runs inside
that just-built image.

To avoid rebuilding the whole image on every run, envbuilder can push the
built layers to a registry cache (`ENVBUILDER_CACHE_REPO`) and pull them
back on the next run. The cache is off by default; set
`--envbuilder-cache-repo` to a registry repo you own to enable the cache.
The cache key is content-addressed over the `.devcontainer` definition, so
a repo whose devcontainer is unchanged reuses layers instead of building
from scratch, and differing definitions never collide across repos. A
fresh build is forced by changing the cache-repo ref. Push/pull auth uses
the `--envbuilder-cache-secret` Secret (default: the operator's `ghcr-pull`
credential, see KUBERNETES.md), so that token must be able to push to the
cache repo.

Shipping `.devcontainer/devcontainer.json` in git is **not** on its own
enough: for security the worker is only built from a repo-supplied
devcontainer once an operator opts in by turning on the `devcontainer:
true` toggle. Until then the file is ignored and the plain worker image
is used. So an operator does not miss a waiting opt-in, agentloop warns
once (a log line plus a supervisor notification, if `supervisorNotifyURLs`
is configured) when a repo's git carries `.devcontainer/devcontainer.json`
while the toggle is still off.

This page covers only the repo-side story; the deployment-side plumbing
that wires envbuilder into the worker sits in the repository, not in
these UI-served docs.

### Making a repo agentloop-ready

The repo needs two things:

1. A `.devcontainer/devcontainer.json` that works locally (in VS Code,
   Codespaces, or `devcontainer build`). Any base image supported by
   envbuilder works; glibc-based bases (debian, ubuntu) are the safest
   because the injected `agentloop` binary is glibc.

2. The agentloop devcontainer Feature, which installs the agent runner
   and (by default) `pre-commit`:

   ```jsonc
   // .devcontainer/devcontainer.json
   {
     "image": "mcr.microsoft.com/devcontainers/base:debian",
     "features": {
       "ghcr.io/devcontainers/features/node:1": {},
       "ghcr.io/guettli/agentloop/agentloop:0": {
         "installPreCommit": true
       }
     }
   }
   ```

   See [`contrib/devcontainer-feature/src/agentloop/README.md`](https://github.com/guettli/agentloop/tree/main/contrib/devcontainer-feature/src/agentloop)
   for the full Feature reference.

The `agentloop` binary itself is **not** installed by the Feature —
an init container injects it into every worker Pod via a per-Pod volume.
The same devcontainer therefore works unchanged as a local IDE
environment.

### Agent credentials

Worker Pods are PV-free: their `$HOME` is ephemeral. The fleet-global
agent credential lives under the leader's `$HOME` on its `repo-data`
PVC, and each worker pulls it from the leader's RunStore at startup
(pushing any in-run refresh back), so the built devcontainer sees the
same login as the leader. The devcontainer image itself is stateless —
rebuilding it does not lose the login.

### Failure modes

- **Build timeout** — envbuilder's build eats into the agent's run
  budget; the dispatcher already adds a build margin on top of the
  prompt's `timeout`, but a very slow first build on a fresh cache can
  still trip. Bump the prompt's `timeout` if this hits repeatedly.
- **Missing agentloop Feature** — the build succeeds but the agent runner
  is missing on `PATH`, and the run fails immediately. Add the Feature
  (see above).
- **Alpine/musl base** — the injected `agentloop` binary refuses to
  execute on musl. Switch to a glibc base image.

## Mechanism 2 — Setup script (planned)

**Status: not yet implemented.**

The quickest bootstrap: the repo ships a shell script at a well-defined
path and agentloop runs it before invoking the agent.

### Target UX

Repo layout:

```
.agentloop/
  setup.sh                # executable, POSIX sh or bash
```

The repo's Web UI form would grow a matching `devEnvironment: script`
selector (name TBD).

The worker then executes `.agentloop/setup.sh` once per per-issue clone,
before invoking the agent. Contract:

- **CWD** — the fresh per-issue clone.
- **Env** — same as the agent (including `GITHUB_TOKEN` for private
  package fetches). Setup runs inside the same worker environment, so it
  inherits the same env variables.
- **Exit code** — non-zero fails the run loudly (agentloop treats it the
  same as a crash: escalates to `NeedSupervisor` after the retry budget
  rather than silently producing an empty `output.json`).
- **Output** — stdout and stderr are captured into `run-XXXX/setup.log`
  on shared storage so the failure is inspectable after the fact.

### Example

```bash
#!/usr/bin/env bash
set -euo pipefail
apt-get update
apt-get install -y --no-install-recommends libpq-dev
```

### Open questions

- **Path.** `.agentloop/setup.sh` (namespaced), `./setup.sh` at repo root
  (visible), or reuse the devcontainer convention of
  `.devcontainer/on-create.sh` / `scripts/setup.sh`?
- **Cache.** Should the script's effect be cached across runs on a shared
  tools volume, or run fresh every issue for reproducibility?

## Debugging

- **Worker is stuck.** The Web UI's per-run page surfaces the worker's
  captured stderr, the worker log tail and the recent worker events —
  enough to distinguish an envbuilder build failure from an agent hang
  without needing shell access to the worker.
- **Agent runs but the toolchain is wrong.** Inspect the run's transcript
  and captured stderr on the run detail page. Missing binaries usually
  surface there before the run fails.
- **envbuilder logs.** The build log is captured to the worker log
  sidecar alongside the agent's stdout+stderr and rendered inline on the
  run detail page.
- **`agentloop doctor`** validates a fixed catalogue of assertions
  against the ambient environment at worker startup. It runs once
  envbuilder is done, so it catches missing binaries in the built
  environment too.

## Non-goals

- **No autodetection.** agentloop does not scan the repo for
  `.devcontainer/` and `.agentloop/setup.sh` and pick one.
  The operator selects explicitly in the loop config — silence beats
  guessing (see AGENTS.md).
- **No fallback chain.** Selecting `script` and shipping a broken script
  does not fall back to devcontainer. The failure is loud.
- **No secrets in the setup contract.** The setup script inherits the
  worker's env (which includes the forge token). It does **not** see
  agent credentials or the encryption key — those stay under `$HOME` on
  shared storage and in the operator's secret store respectively.
