# agentloop agent toolchain (devcontainer Feature)

Installs the [`acpx`](https://www.npmjs.com/package/acpx) CLI — which agentloop
calls to launch the coding agent (Claude/Codex/Gemini) — plus `git` and,
optionally, `pre-commit`, into any devcontainer. This makes a repo's
`.devcontainer/devcontainer.json` "agentloop-ready" so it can be used as the
per-issue worker environment when the repo runs with `devcontainer: true`
(see [issue #197](https://github.com/guettli/agentloop/issues/197) and
`KUBERNETES.md`).

The `agentloop` binary itself is **not** installed by this Feature. Under
Kubernetes agentloop injects it into the worker Pod from a shared volume via an
init-container, independent of the repo's base image, so the same devcontainer
also works unchanged in VS Code / Codespaces.

## Usage

```jsonc
// .devcontainer/devcontainer.json
{
  "image": "mcr.microsoft.com/devcontainers/base:debian",
  "features": {
    "ghcr.io/devcontainers/features/node:1": {},
    "ghcr.io/guettli/agentloop/agentloop:0": {
      "acpxVersion": "0.10.0",
      "installPreCommit": true
    }
  }
}
```

`node`/`npm` must be available (from the base image or the node Feature, which
this Feature is ordered after). Debian/Ubuntu and Alpine bases are supported.

## Options

| Option | Type | Default | Description |
|--------|------|---------|-------------|
| `acpxVersion` | string | `0.10.0` | acpx npm version to install globally. Keep in sync with your agentloop release. |
| `installPreCommit` | boolean | `true` | Also install `pre-commit` (via pip) so agents can run the project's git hooks. |

## Notes

- The injected `agentloop` binary is built for glibc; prefer a glibc base image
  (debian/ubuntu). Alpine/musl works for the agent toolchain but the injected
  binary will not run on it.
- Agent credentials (Claude auth, acpx sessions) are mounted at runtime from the
  agentloop data volume via `HOME`/`XDG_CACHE_HOME`, not baked into the image.
