# Multi-stage build for the agentloop binary. The runtime stage installs
# the acpx CLI pinned in pnpm-lock.yaml; the agent CLI itself (Claude,
# Codex, Gemini, …) is launched by acpx and is not baked into this image.
# See KUBERNETES.md for the Kubernetes deployment that consumes the image.

# SPA stage. The Web UI bundle is a build artifact (not committed — see
# internal/webui/spa/embed.go), so it is built here with the pinned pnpm/Vite
# toolchain and handed to the Go stage to embed. Kept separate so the Go build
# stage needs no Node toolchain. Native-arch only: Vite output is
# platform-independent, so there is no reason to run it under QEMU per target.
FROM --platform=$BUILDPLATFORM node:22-slim AS spa
RUN corepack enable
WORKDIR /src
COPY package.json pnpm-lock.yaml ./
RUN pnpm install --frozen-lockfile
# The exact inputs `vite build` reads. Naming them (rather than `COPY . .`)
# keeps this layer's cache keyed to the frontend, so a Go-only change does not
# rebuild the SPA.
COPY vite.config.ts tsconfig.json ./
COPY frontend ./frontend
RUN pnpm run build:spa

# Build stage. Pin to the build host's native arch (BUILDPLATFORM) and
# cross-compile to the target arch so the Go toolchain never runs under
# QEMU emulation — only the lightweight runtime stage does.
FROM --platform=$BUILDPLATFORM golang:1.26 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
# Overlay the freshly built SPA bundle so `//go:embed all:dist` embeds a real
# UI. This lands after `COPY . .` so it wins over the tracked README.md
# placeholder that keeps the embed compilable when no bundle is present.
COPY --from=spa /src/internal/webui/spa/dist ./internal/webui/spa/dist
# Bake the git log into the binary via //go:embed. Runs before `go build` so
# the embedded file reflects the checkout that produced this image; the
# script writes an empty file if `.git` is missing or jq is not installed,
# which keeps a plain `go build` outside Docker working. golang:1.26 base
# already ships git; jq is needed only for this one step so drop the apt
# lists afterwards to keep the layer thin.
RUN apt-get update && apt-get install -y --no-install-recommends jq \
    && rm -rf /var/lib/apt/lists/*
RUN scripts/dump-changelog.sh internal/buildinfo/changelog.jsonl
ARG TARGETOS TARGETARCH
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -o /out/agentloop .

# Runtime stage
FROM node:22-slim
# pre-commit is installed via pip, not apt: Debian's package is pinned to an
# old release (< 3.2.0) that rejects the `pre-commit` build stage emitted by
# modern hook manifests (pre-commit-hooks v5.0.0), which makes every agent
# commit fail with InvalidManifestError. The pin is tracked by the Renovate
# customManager in renovate.json5.
#
# openssh-client is included so operators can pick the SSH deploy-key
# alternative to the HTTPS-token credential helper (see KUBERNETES.md
# "Auth handover"). Taking the credential helper out of the git auth path
# eliminates the failure class tracked by issue #603 (a helper string in
# ~/.gitconfig that pointed at a bare-name binary the PVC no longer carried).
# sqlite3 and jq are on-cluster debug tools: sqlite3 inspects the mirror
# forge.db in place (dirty_queue, comments, forge_etags) without kubectl cp,
# and jq reads the JSON the daemon writes across the PV (run-stats.json,
# output.json, timeline.json). Both are tiny and read-only in practice.
# ripgrep, fd-find and gh round out the "basic tools" contract enforced by
# `agentloop doctor --profile worker` and the worker Pod's preflight (see
# issue #705): agent prompts routinely shell out to rg/fd/gh, and a missing
# one produced a silent "the agent tried something and got ENOENT" failure
# rather than a loud preflight error. Debian names the fd binary `fdfind`,
# so we symlink it to `fd` to match every other distribution.
RUN apt-get update && apt-get install -y --no-install-recommends \
        git openssh-client ca-certificates tini python3-pip curl xz-utils \
        sqlite3 jq ripgrep fd-find gnupg \
    && install -d -m 0755 /etc/apt/keyrings \
    && curl -fsSL https://cli.github.com/packages/githubcli-archive-keyring.gpg \
        | tee /etc/apt/keyrings/githubcli-archive-keyring.gpg > /dev/null \
    && chmod go+r /etc/apt/keyrings/githubcli-archive-keyring.gpg \
    && echo "deb [arch=$(dpkg --print-architecture) signed-by=/etc/apt/keyrings/githubcli-archive-keyring.gpg] https://cli.github.com/packages stable main" \
        > /etc/apt/sources.list.d/github-cli.list \
    && apt-get update && apt-get install -y --no-install-recommends gh \
    && ln -s /usr/bin/fdfind /usr/local/bin/fd \
    && pip install --break-system-packages --no-cache-dir pre-commit==4.5.1 \
    && rm -rf /var/lib/apt/lists/*

RUN mkdir -m 0755 /agentloop && chown node:node /agentloop

# Enable corepack as root first
RUN corepack enable

USER node
ENV USER=node

WORKDIR /agentloop
COPY package.json pnpm-lock.yaml ./
RUN pnpm install --frozen-lockfile
COPY --from=build /out/agentloop /usr/local/bin/agentloop
ENV PATH=/agentloop/node_modules/.bin:$PATH
ENTRYPOINT ["/usr/bin/tini", "--"]
CMD ["agentloop"]
