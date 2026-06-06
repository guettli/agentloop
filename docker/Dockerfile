# Multi-stage build for the agentloop binary. The runtime stage installs
# the acpx CLI pinned in pnpm-lock.yaml; the agent CLI itself (Claude,
# Codex, Gemini, …) is launched by acpx and is not baked into this image.
# See KUBERNETES.md for the Kubernetes deployment that consumes the image.

# Build stage. Pin to the build host's native arch (BUILDPLATFORM) and
# cross-compile to the target arch so the Go toolchain never runs under
# QEMU emulation — only the lightweight runtime stage does.
FROM --platform=$BUILDPLATFORM golang:1.26 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG TARGETOS TARGETARCH
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -o /out/agentloop .

# Runtime stage
FROM node:22-slim
RUN apt-get update && apt-get install -y --no-install-recommends \
        git ca-certificates tini python3-pre-commit && rm -rf /var/lib/apt/lists/*
WORKDIR /agentloop
COPY package.json pnpm-lock.yaml ./
RUN corepack enable && pnpm install --frozen-lockfile
COPY --from=build /out/agentloop /usr/local/bin/agentloop
ENV PATH=/agentloop/node_modules/.bin:$PATH
ENTRYPOINT ["/usr/bin/tini", "--"]
CMD ["agentloop"]
