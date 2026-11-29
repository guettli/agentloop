# Multi-stage build for the agentloop binary. The runtime stage installs
# the acpx CLI pinned in pnpm-lock.yaml and the Gemini CLI (acpx auto-installs
# the Claude/Codex adapters but not the gemini binary). Because both are pinned
# in package.json and installed via `pnpm install --frozen-lockfile`, they are
# baked into this image and available on the worker PATH via
# `/agentloop/node_modules/.bin`. A worker that runs a different image (for
# example a devcontainer: true loop, which uses an envbuilder-built image)
# does not get the Gemini CLI and so cannot run the review step. Such a worker
# does still get acpx, from the agentloop devcontainer Feature
# (contrib/devcontainer-feature/src/agentloop/install.sh), which installs acpx
# but deliberately not gemini.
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

# Client stage: the small agentloop (login, ssh-proxy, version) for developer
# machines, which the daemon offers at /downloads/agentloop/<os>/<arch>
# (#1516 B4). It does not depend on the target platform, so BuildKit builds
# it once for a multi-arch image. About 7 MB per binary.
FROM --platform=$BUILDPLATFORM golang:1.26 AS clients
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN set -e; for t in linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64 windows/arm64; do \
      os=${t%/*}; arch=${t#*/}; ext=; [ "$os" = windows ] && ext=.exe; \
      CGO_ENABLED=0 GOOS=$os GOARCH=$arch go build -trimpath -ldflags="-s -w" \
        -o /out/clients/agentloop-$os-$arch$ext ./cmd/agentloop-client; \
    done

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
#
# build-essential provides gcc, g++, make, and libc-dev for cgo builds.
# This is the shared worker/daemon image, so the toolchain is available to
# both worker pods (agent runs) and the daemon pod.
RUN apt-get update && apt-get install -y --no-install-recommends \
        build-essential \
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

# clickhouse-client and grpcurl are the query CLIs the agent uses to read the
# production observability stack live (issue #1132): clickhouse-client speaks
# the native protocol to otelhouse's ClickHouse (logs + traces), and grpcurl
# drives Parca's ConnectRPC profile API. VictoriaMetrics needs no extra client
# — its Prometheus-compatible HTTP API is reached with the curl installed above.
# Both are single static binaries fetched at a pinned version (tracked by the
# Renovate customManagers in renovate.json5). ClickHouse ships one multi-call
# binary that dispatches on argv[0], so `clickhouse-client` is a symlink to it.
# Like rg/fd/gh above, both are enforced by `agentloop doctor --profile worker`
# so a missing one is a loud preflight failure, not a silent ENOENT mid-run.
ARG GRPCURL_VERSION=1.9.3
ARG CLICKHOUSE_VERSION=24.8.14.39
RUN set -eux; \
    deb_arch="$(dpkg --print-architecture)"; \
    case "$deb_arch" in \
        amd64) grpc_arch=x86_64 ;; \
        arm64) grpc_arch=arm64 ;; \
        *) echo "unsupported arch: $deb_arch" >&2; exit 1 ;; \
    esac; \
    curl -fsSL "https://github.com/fullstorydev/grpcurl/releases/download/v${GRPCURL_VERSION}/grpcurl_${GRPCURL_VERSION}_linux_${grpc_arch}.tar.gz" \
        | tar -xz -C /usr/local/bin grpcurl; \
    curl -fsSL "https://packages.clickhouse.com/tgz/stable/clickhouse-common-static-${CLICKHOUSE_VERSION}-${deb_arch}.tgz" \
        | tar -xz -C /tmp "clickhouse-common-static-${CLICKHOUSE_VERSION}/usr/bin/clickhouse"; \
    mv "/tmp/clickhouse-common-static-${CLICKHOUSE_VERSION}/usr/bin/clickhouse" /usr/local/bin/clickhouse; \
    rm -rf "/tmp/clickhouse-common-static-${CLICKHOUSE_VERSION}"; \
    ln -s /usr/local/bin/clickhouse /usr/local/bin/clickhouse-client; \
    chmod +x /usr/local/bin/grpcurl /usr/local/bin/clickhouse; \
    grpcurl --version; \
    clickhouse-client --version

# prek is the preferred git-hook runner (internal/clone/precommit.go). A repo
# whose only hook config is prek.toml cannot be served by pre-commit, so
# without prek every start on such a repo failed and the whole loop stalled
# (issue #1576, guettli/konmon). Prebuilt glibc binary at a pinned version,
# tracked by the Renovate customManager in renovate.json5.
ARG PREK_VERSION=0.5.11
RUN set -eux; \
    case "$(dpkg --print-architecture)" in \
        amd64) prek_arch=x86_64 ;; \
        arm64) prek_arch=aarch64 ;; \
        *) echo "unsupported arch: $(dpkg --print-architecture)" >&2; exit 1 ;; \
    esac; \
    curl -fsSL "https://github.com/j178/prek/releases/download/v${PREK_VERSION}/prek-${prek_arch}-unknown-linux-gnu.tar.gz" \
        | tar -xz -C /usr/local/bin --strip-components=1 "prek-${prek_arch}-unknown-linux-gnu/prek"; \
    chmod +x /usr/local/bin/prek; \
    prek --version

RUN mkdir -m 0755 /agentloop && chown node:node /agentloop

# Enable corepack as root first
RUN corepack enable

USER node
ENV USER=node

WORKDIR /agentloop
COPY package.json pnpm-lock.yaml ./
RUN pnpm install --frozen-lockfile
COPY --from=build /out/agentloop /usr/local/bin/agentloop
COPY --from=clients /out/clients /agentloop/clients
ENV PATH=/agentloop/node_modules/.bin:$PATH
ENTRYPOINT ["/usr/bin/tini", "--"]
CMD ["agentloop"]
