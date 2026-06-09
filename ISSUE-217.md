## Goal

When a push to `main` only touches docs (README/markdown/LICENSE), still bump the tag (so Go module versions stay monotonic) but do **not** publish a new `:latest` digest — so keel does not roll the leader Pod mid-tick.

## Approach

Keep the `bump` job unconditional. Split the `image` job into two mutually exclusive paths driven by a `docs_only` output:

- **Code changed** (current behaviour): build + push `:vX.Y.Z` and `:latest`. keel rolls.
- **Docs-only**: do not rebuild. Attach the new `:vX.Y.Z` tag to the **existing** `:latest` manifest digest using `docker buildx imagetools create`. `:latest` itself is left untouched, so keel sees no digest change and does not roll.

This matches the issue's "still tags but reuses the prior image digest" option, keeps every monotonic tag mapped to a pullable image, and avoids any "no-op patch tag with no image" surprise for downstream consumers.

## Changes — `.github/workflows/version-bump.yml`

### 1. `bump` job: detect docs-only and expose as output

The job already checks out with `fetch-depth: 0`, so it has the history to diff `${{ github.event.before }}..HEAD`.

Add a new step after the existing `skip if HEAD already tagged` guard, gated on `steps.guard.outputs.skip != 'true'`:

```yaml
- name: detect docs-only push
  id: docs
  env:
    BEFORE: ${{ github.event.before }}
  run: |
    set -euo pipefail
    # First push on a branch / force-push sentinel → treat as code change.
    if [ -z "$BEFORE" ] || [ "$BEFORE" = "0000000000000000000000000000000000000000" ]; then
      echo "docs_only=false" >> "$GITHUB_OUTPUT"
      exit 0
    fi
    # Make sure BEFORE is reachable (push events normally include it).
    git cat-file -e "$BEFORE^{commit}" 2>/dev/null || {
      echo "docs_only=false" >> "$GITHUB_OUTPUT"; exit 0; }

    mapfile -t changed < <(git diff --name-only "$BEFORE" "$GITHUB_SHA")
    if [ "${#changed[@]}" -eq 0 ]; then
      echo "docs_only=true" >> "$GITHUB_OUTPUT"
      exit 0
    fi

    docs_only=true
    for f in "${changed[@]}"; do
      case "$f" in
        *.md|LICENSE) ;;            # docs allowlist
        *) docs_only=false; break ;;
      esac
    done
    echo "docs_only=$docs_only" >> "$GITHUB_OUTPUT"
    {
      echo "Changed files:"
      printf '  - %s\n' "${changed[@]}"
      echo "docs_only=$docs_only"
    } >> "$GITHUB_STEP_SUMMARY"
```

Expose it from the job:

```yaml
outputs:
  tag:       ${{ steps.next.outputs.next }}
  skip:      ${{ steps.guard.outputs.skip }}
  docs_only: ${{ steps.docs.outputs.docs_only }}
```

Allowlist rationale: the Dockerfile's runtime stage only contains the Go binary + node modules + apt deps; `*.md` and `LICENSE` are never read by `go build` or copied into the runtime layer. `.github/**`, `docker/**`, `*.go`, `go.mod`, `go.sum`, `package.json`, `pnpm-lock.yaml`, `Taskfile.yaml`, etc. all fall through to the default `docs_only=false` branch. A conservative allowlist is correct here: false-positive "treat as code change" only wastes one rebuild; a false-negative would skip a real image change.

### 2. Rename `image` → `image-build` and gate it

```yaml
image-build:
  name: build and push container image
  needs: bump
  if: needs.bump.outputs.skip != 'true' && needs.bump.outputs.docs_only != 'true'
  # … unchanged body …
```

Body is the existing job verbatim. It still pushes both `:vX.Y.Z` and `:latest`, so keel rolls — desired for code changes.

### 3. New `image-retag` job for docs-only

```yaml
image-retag:
  name: retag latest as new patch (docs-only)
  needs: bump
  if: needs.bump.outputs.skip != 'true' && needs.bump.outputs.docs_only == 'true'
  runs-on: ubuntu-latest
  permissions:
    contents: read
    packages: write
  defaults:
    run:
      shell: bash
  steps:
    - name: compute image reference
      id: image
      env:
        REPO: ${{ github.repository }}
        TAG: ${{ needs.bump.outputs.tag }}
      run: |
        set -euo pipefail
        name="ghcr.io/${REPO,,}"
        {
          echo "name=$name"
          echo "src=$name:latest"
          echo "dst=$name:$TAG"
        } >> "$GITHUB_OUTPUT"

    - uses: docker/setup-buildx-action@v3

    - uses: docker/login-action@v3
      with:
        registry: ghcr.io
        username: ${{ github.actor }}
        password: ${{ secrets.GITHUB_TOKEN }}

    # Fallback: if :latest does not exist yet (first ever run, or registry
    # was wiped), we cannot retag from it — fail loudly so the operator can
    # re-run with a code change, rather than silently skipping the image.
    - name: ensure :latest exists
      env:
        SRC: ${{ steps.image.outputs.src }}
      run: |
        set -euo pipefail
        if ! docker buildx imagetools inspect "$SRC" >/dev/null 2>&1; then
          echo "::error::$SRC missing; docs-only retag needs an existing :latest"
          exit 1
        fi

    # Adds the new vX.Y.Z tag to the SAME manifest digest as :latest.
    # Does NOT touch :latest, so keel sees no digest change and does not roll.
    - name: retag latest as new patch tag
      env:
        SRC: ${{ steps.image.outputs.src }}
        DST: ${{ steps.image.outputs.dst }}
      run: |
        set -euo pipefail
        docker buildx imagetools create --tag "$DST" "$SRC"
        {
          echo "Retagged \`$SRC\` → \`$DST\` (no rebuild; \`:latest\` digest unchanged)."
        } >> "$GITHUB_STEP_SUMMARY"
```

## Why this works for keel

`keel.sh/policy: force` rolls the Deployment when the digest behind `:latest` changes (see `KUBERNETES.md` "Auto-deploy with keel"). `imagetools create --tag :vX.Y.Z :latest` only writes the `:vX.Y.Z` ref; the `:latest` ref still resolves to the same digest, so keel's poll comparison reports no change and the leader Pod is left alone.

## Documentation update — `KUBERNETES.md`

In the "Auto-deploy with keel" section, add a short note after the existing paragraph:

> Docs-only pushes (changes confined to `*.md` / `LICENSE`) still get a
> monotonic `vX.Y.Z` tag, but the workflow retags the existing `:latest`
> digest instead of rebuilding. keel sees no digest change and does not
> roll the Pod, so leader ticks are not interrupted by README edits.

No source-code changes needed.

## Non-goals / explicitly out of scope

- Changing `keel.sh/policy` (keel config stays as documented).
- Making the bump itself conditional — Go module consumers need monotonic tags on every commit.
- Broader allowlist (e.g. `.github/**`, `contrib/**`). They do not affect the image, but a conservative `*.md | LICENSE` rule covers the issue's stated pain (README/docs-only PRs) with zero risk of skipping a real image change. Can be widened later by editing the `case` arm.
- Multi-arch images (Dockerfile is amd64-only by design).

## Verification plan

1. Open a docs-only PR (edit only `README.md`). After merge, confirm in the workflow run:
   - `bump` job tags `vX.Y.(Z+1)`.
   - `image-retag` runs; `image-build` is skipped.
   - `docker buildx imagetools inspect ghcr.io/guettli/agentloop:latest` digest equals the digest **before** the merge.
   - `docker buildx imagetools inspect ghcr.io/guettli/agentloop:vX.Y.(Z+1)` resolves to the same digest as `:latest`.
   - keel logs in the cluster show no roll; `kubectl -n agentloop get pod -l app=agentloop` shows uninterrupted age.
2. Open a code PR (touch any `*.go` file). After merge, confirm `image-build` runs (not `image-retag`), `:latest` digest changes, and keel rolls within ~1 minute as documented.
3. Edge: simulate `github.event.before = 000…0` by reading the detection step's logic — it falls through to `docs_only=false`, i.e. a full build, which is the safe default.
