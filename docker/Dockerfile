# Multi-stage build for the agentloop binary. The runtime stage installs
# the acpx CLI pinned in pnpm-lock.yaml; the agent CLI itself (Claude,
# Codex, Gemini, …) is launched by acpx and is not baked into this image.
# See KUBERNETES.md for the Kubernetes deployment that consumes the image.

# Frontend build stage. Pin to the build host's native arch so the Vite
# build runs natively even when the final image targets a different arch.
FROM --platform=$BUILDPLATFORM node:22-slim AS frontend
RUN corepack enable
WORKDIR /frontend
COPY package.json pnpm-lock.yaml pnpm-workspace.yaml ./
COPY internal/webui/frontend/package.json internal/webui/frontend/package.json
RUN pnpm install --frozen-lockfile
COPY internal/webui/frontend internal/webui/frontend
COPY api/openapi.yaml api/openapi.yaml
COPY frontend/src/lib/api frontend/src/lib/api
RUN pnpm --filter agentloop-webui run build

# Go build stage. Pin to the build host's native arch (BUILDPLATFORM) and
# cross-compile to the target arch so the Go toolchain never runs under
# QEMU emulation — only the lightweight runtime stage does.
FROM --platform=$BUILDPLATFORM golang:1.26 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
# Layer the freshly built SPA dist/ on top of the source tree so the
# //go:embed directive in internal/webui has something to pick up.
COPY --from=frontend /frontend/internal/webui/frontend/dist internal/webui/frontend/dist
ARG TARGETOS TARGETARCH
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -o /out/agentloop .

# Runtime stage
FROM node:22-slim
# pre-commit is installed via pip, not apt: Debian's package is pinned to an
# old release (< 3.2.0) that rejects the `pre-commit` build stage emitted by
# modern hook manifests (pre-commit-hooks v5.0.0), which makes every agent
# commit fail with InvalidManifestError. The pin is tracked by the Renovate
# customManager in renovate.json5.
RUN apt-get update && apt-get install -y --no-install-recommends \
        git ca-certificates tini python3-pip curl xz-utils \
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
