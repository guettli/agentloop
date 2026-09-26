# Worker environment: completeness without re-downloading

Status: design (no code yet — this page defines the model and links the
issues that implement it)

Companion to [dev-environment.md](dev-environment.md), which specifies **how a
repo declares** its environment (devcontainer ships, setup script planned).
This page covers the layer underneath: **how that environment is provisioned
and cached** so a worker has everything it needs *and* does not re-download it
on every run.

## Problem

Two requirements that pull in opposite directions:

1. **The env must be complete.** dev-environment.md already names the cost of
   getting this wrong: "silently missing tools is one of the most expensive
   failure modes agentloop has" — the agent reports success but produces
   commits that fail CI.
2. **It must not re-download every run.** Worker pods are ephemeral by design
   (PV-free, guettli/agentloop#1378): `data`, `home` and `bin` are all
   `emptyDir`. `XDG_CACHE_HOME=/data/cache` therefore dies with the pod, and
   no `GOMODCACHE`/`GOPROXY` is configured at all. Every run re-clones and
   re-fetches Go modules and npm packages from the internet.

The second requirement is the unsolved one. dev-environment.md's own
"cold-start cost" column states it plainly — devcontainer costs "one image
build", setup script costs "every issue" — but nothing currently makes those
costs *amortise*.

Worked example (guettli/parca#174, 2026-09-26): the planning agent could not
proceed because the sandbox has "no Go toolchain, no gcc, and no `make`", and
had to stop and ask the operator how to obtain one. That is requirement 1
failing; had it fetched Go itself, it would have done so on every subsequent
run — requirement 2 failing.

## What already exists

Most of the machinery is in place; it is the dependency-cache tier that is
missing.

| Piece | Purpose | Status |
|-------|---------|--------|
| zot pull-through mirror | image layers served from the mesh, not the internet | ships (gitops#549/#574/#581) |
| `gitops-toolchain` mise OCI artifact | pinned fleet tools (`claude`, `kubectl`) mounted read-only at `/toolchain` | ships (gitops#413/#515) |
| devcontainer mechanism | per-repo env declaration | ships |
| envbuilder + registry cache credential | builds a devcontainer in-pod, layer-cached to a registry | partly wired (gitops#589) |
| RunStore snapshot | persists worker session/HOME across runs | ships (#1378) |
| **dependency caches** | **Go modules, build cache, pnpm store, git objects** | **missing — all on `emptyDir`** |

## The model: three tiers

No single mechanism gives both properties. Split by mutability.

### Tier 1 — Fleet-wide toolchains → the image

Tools that *every* worker needs regardless of repo belong in an immutable,
content-addressed layer: the mise `gitops-toolchain` artifact (already carries
`claude` + `kubectl`), plus OS build dependencies in the worker base image.
Pulled once per node by containerd, mirrored by zot, then never fetched again.

**Tension worth naming:** dev-environment.md deliberately rejects "bake every
toolchain into the shared image", and that stance is right — a shared image
that grows one toolchain per repo does not scale. Tier 1 is therefore
explicitly a *thin baseline*, not a dumping ground. The admission test is
"would essentially every repo in this fleet use it?" Today that is Go (nearly
every repo here is Go) and a C toolchain (`gcc`/`make`/`musl-dev`, needed for
cgo — parca's duckdb backend via `marcboeker/go-duckdb`). Anything repo-shaped
goes to Tier 3 instead.

### Tier 2 — Dependency and build caches → a persistent cache

Go module cache, Go build cache, pnpm store and git objects are *mutable* and
repo-specific, so they do not belong in an image — but they must survive the
pod. Mount a cache that outlives the job at those paths:

```
GOMODCACHE, GOCACHE, pnpm store, git clone cache
  → per-node hostPath (simplest on the single-node vps), or an RWX cache PVC
```

Populated once, reused by every subsequent worker. This is the ordinary CI
cache pattern, and it is the single change that removes most repeat downloads.
It keeps the PV-free *workspace* model (#1378) intact: the workspace stays
ephemeral, only the caches persist.

As a backstop for cold misses, point package managers at local mirrors the way
images already point at zot — `GOPROXY` at a Go module proxy, npm at a caching
registry.

### Tier 3 — Per-repo environments → devcontainer, layer-cached

The scalable answer to "complete" is the one dev-environment.md already
specifies: each repo declares its own env. What makes it *cheap* is caching the
build — envbuilder writing layers to the registry (the `ghcr-pull` cache
credential in gitops#589 is the start of this), so the "one image build"
cold-start is paid once per change, not per issue. This is the same idea as
Codespaces/Gitpod/Coder **prebuilds**.

Tier 3 is the long-term home for anything repo-specific; Tier 1 stays thin.

## Alternatives considered

- **One fat prebuilt image with dependencies baked in.** Rejected: deps change
  per repo and over time, so the image is simultaneously huge and stale.
  Toolchains are stable and belong in an image; dependencies are not.
- **Re-platform workers onto Dagger.** Dagger's BuildKit content-addressed
  caching and named **cache volumes** are exactly the right primitive, and the
  fleet already runs an engine for CI ([dagger.md](dagger.md)). But Dagger's
  model is batch, functional pipelines, while an agent needs a long-lived,
  interactive, mutable workspace — a genuine impedance mismatch. Dagger's own
  answer for agents (`container-use`) is purpose-built but young, and adopting
  it would replace the worker-pod model, RunStore snapshots and the
  devcontainer path at once. **Verdict: keep Dagger for CI, copy its
  cache-volume idea into Tier 2, do not re-platform.**
- **Managed agent sandboxes** (E2B, Modal, Daytona, Northflank) restore warm
  microVM snapshots in well under a second. Excellent, but a platform bet and
  lock-in for a self-hosted fleet. The RunStore snapshot is a lightweight
  cousin of the same idea.
- **Nix / devenv.** A shared `/nix` store gives "everything declared, never
  re-downloaded" almost by construction and is the strongest fit for this exact
  complaint — but the fleet has standardised on mise, and switching is a much
  larger change than Tier 2.

## Rollout

1. **Tier 1 baseline** — Go in the mise toolchain; `gcc`/`make`/`musl-dev` in
   the worker image.
2. **Tier 2 cache** — persistent cache volume wired to `GOMODCACHE`, `GOCACHE`,
   the pnpm store and the git clone cache.
3. **Tier 3** — finish the envbuilder layer-cache path so devcontainer
   cold-starts amortise; migrate repo-specific toolchains there.

Tiers 1 and 2 are tracked now; Tier 3 follows once they land.

## Non-goals

- Making the *workspace* persistent. The per-issue clone stays ephemeral
  (#1378); only caches and toolchains persist.
- Turning Tier 1 into a per-repo toolchain store — that is Tier 3's job.
