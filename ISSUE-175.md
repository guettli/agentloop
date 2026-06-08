## Constraint analysis

The init container exists because the main container's PVC subPath mount over `/nix` hides the image's baked nix store. To make the image's nix contents available at the persistent `/nix` location, *something* has to copy them while `/nix` is not yet overlaid — i.e., before the main container starts. That "something" can be an init container, a JobOnce, or nothing.

The user's update — "avoid a `cp -a` and an init-container, except there are good reasons against that" — invites us to weigh those reasons explicitly.

**Where the cached `/nix` is actually used.** `internal/agent/agent.go:171-184` wraps every command in `nix develop --command` when the target repo ships a `flake.nix`, and the workspace-setup hook does the same (`agent.go:255-264`). So *every* tick against a flake-using repo populates `/nix/store/` with that flake's closure. Without a persistent `/nix`, every pod restart pays the full `nix develop` rebuild cost on the first tick against each flake repo.

**Cost of the current setup.** The init container's `cp -a` runs *once per PVC lifetime* (`if [ ! -d /data/nix/store ]`), seeding the small nix-install closure baked into the image. It does *not* run on every pod restart. On subsequent restarts the initContainer's check exits immediately, the PVC's `/nix` is reused, and warm flake closures stay hot. So the `cp -a` itself is cheap; the only ongoing cost is the extra Pod spec block.

## Options

| # | What | cp -a? | init container? | Code change | Cold-pod cost |
|---|------|---|---|---|---|
| A | Drop the `/nix` PVC overlay entirely | no | no | none | every pod restart pays `nix develop` cold |
| B | Move the seed copy into Go at `daemon` startup | yes (once per PVC) | no | small | unchanged from today |
| C | Replace seed with `nix.conf` substituter pointing at a small per-PVC binary cache, populated by a post-build-hook; `/nix` stays ephemeral | no upfront cp | no | none (Dockerfile + manifest only) | first build of any derivation per pod fetches from local cache (decompress to `/nix`); cold cache only after PVC reset |
| D | Bake a tarball into the image and untar-on-first-boot in Go | technically yes, but streaming | no | medium | identical to B with faster first seed |

## Recommendation: **Option C** — let nix do the caching nix was designed to do

Mechanism:

1. **Dockerfile** (`docker/Dockerfile:36-39`): extend the global `/etc/nix/nix.conf` written at build time with
   ```
   substituters = file:///data/nix-cache https://cache.nixos.org
   trusted-substituters = file:///data/nix-cache
   trusted-public-keys = cache.nixos.org-1:6NCHdD59X431o0gWypbMrAURkbJ16ZPMQFGspcDShjY=
   build-users-group =
   post-build-hook = /etc/nix/upload-to-cache.sh
   ```
   and ship the post-build-hook script:
   ```sh
   #!/bin/sh
   set -eu
   exec nix copy --to "file:///data/nix-cache" $OUT_PATHS
   ```
   No `cp -a`, no init container.

2. **gitops manifest** (`k8s/plain/agentloop.yaml`, in the gitops repo — separate PR):
   - Remove the `init-nix-store` initContainer.
   - Remove the `subPath: nix` mount over `/nix` in the main container. `/nix` stays writable inside the container's ephemeral overlay.
   - Keep the `/data` PVC mount. `/data/nix-cache/` is the new persisted cache location (created lazily by the post-build-hook on first write).

3. **Go**: nothing. The cache is entirely nix-native.

What this gives:

- No init container.
- No `cp -a`.
- First `nix develop` of each derivation after a pod restart fetches `.nar` files from `/data/nix-cache` (local filesystem) and unpacks into the ephemeral `/nix`. This is incremental, on-demand, and only touches paths the current ticks actually need — instead of bulk-copying the entire image baseline up front.
- Cache survives pod restart and grows organically.
- Image is the only source of truth for the nix-install baseline (no PVC-baked duplicate).

Trade-offs to surface for the user:

- Every pod restart re-fetches/decompresses the closure of each *used* flake into the ephemeral `/nix`. For a daily-keel-roll cadence, that's a few seconds to ~30 s per flake per pod-life, vs ~zero with the PVC overlay. If that is unacceptable, fall back to **Option B**.
- `/data/nix-cache` grows monotonically. Add a periodic `nix store gc --max-free` (or `nix-collect-garbage --delete-older-than 30d`) via a sidecar/cron, or accept that the PVC will eventually fill — same operational concern as today's `/data/nix`.
- Public closures get fetched from `cache.nixos.org` on the very first use per PVC. Same as today on first init.

## Fallback plan (Option B) — keep this in the PR description as the "if Option C is too cold" path

If the user rejects Option C because the per-restart hydration is too slow:

1. `docker/Dockerfile`: after `curl -L https://nixos.org/nix/install | sh -s -- --no-daemon` (line 43), stash a copy of `/nix` at `/opt/nix-seed/` (`cp -a /nix /opt/nix-seed && chown -R node:node /opt/nix-seed`). The seed survives the main container's PVC overlay because `/opt/nix-seed` is not a mount point.
2. New package `internal/nixseed`, single function `Ensure(ctx, src, dst string) error`:
   - No-op if `src` does not exist (dev / non-k8s).
   - No-op if `<dst>/.agentloop-seeded` sentinel exists.
   - Else walk `src` and copy regular files, directories, and symlinks into `dst`, preserving mode and link targets; write the sentinel last.
   - Unit-tested against `t.TempDir()`: fresh dst seeds, second call no-ops, missing sentinel re-seeds, symlinks preserved verbatim, missing src returns nil.
3. `daemon.go` (`newDaemonCmd`): add `--nix-seed` (default `""`) and `--nix-target` (default `/nix`) flags. If `--nix-seed != ""`, call `nixseed.Ensure(ctx, seed, target)` before `resolveDataDir`; crash-loop loudly on error so a half-seeded `/nix` is never used.
4. Gitops manifest (separate PR): drop the initContainer, add `--nix-seed=/opt/nix-seed` to the daemon args; keep the `/nix` PVC subPath mount.

This still has the `cp -a` (the user's explicit objection), but eliminates the init container and moves the logic into testable Go.

## Files touched (Option C, this PR only)

- `docker/Dockerfile` — extend `nix.conf` block, add the post-build-hook script (~10 lines).
- `KUBERNETES.md` — short subsection "Persisting the Nix cache" explaining the local-substituter approach and pointing at the gitops manifest as an example.

(The gitops manifest change is intentionally not in this repo's PR — it lives in `guettli/gitops` and ships once the new image is published. A follow-up comment on `guettli/gitops#17` should track it.)

## Out of scope

- Bind-mount / OverlayFS / fuse-overlayfs schemes: all require capabilities the unprivileged Pod (runAsUser 1000) does not have.
- `cp --reflink` / hard-link copies: image overlay and PVC are different filesystems.
- Cache GC policy: defer until the PVC actually fills (mirrors today's behaviour for `/data/nix`).

## Decision needed from the reviewer

Pick **A**, **B**, or **C** by leaving an inline comment on this plan. Default if no feedback: **C**, because it is the only one that honours both halves of the update ("no cp, no init container") and the only one that pushes the cache responsibility to the layer that owns caching (nix itself).
