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
        git ca-certificates tini pre-commit curl xz-utils && rm -rf /var/lib/apt/lists/*

RUN mkdir -m 0755 /nix && chown node:node /nix
RUN mkdir -m 0755 /agentloop && chown node:node /agentloop

# Enable corepack as root first
RUN corepack enable

# Disable sandbox syscall filtering to support building under QEMU emulation
RUN mkdir -p /etc/nix && echo "filter-syscalls = false" > /etc/nix/nix.conf

USER node
ENV USER=node
RUN curl -L https://nixos.org/nix/install | sh -s -- --no-daemon
RUN mkdir -p /home/node/.config/nix && ( \
    echo "experimental-features = nix-command flakes" && \
    echo "filter-syscalls = false" \
    ) >> /home/node/.config/nix/nix.conf

WORKDIR /agentloop
COPY package.json pnpm-lock.yaml ./
RUN pnpm install --frozen-lockfile
COPY --from=build /out/agentloop /usr/local/bin/agentloop
ENV PATH=/home/node/.nix-profile/bin:/nix/var/nix/profiles/default/bin:/agentloop/node_modules/.bin:$PATH
ENTRYPOINT ["/usr/bin/tini", "--"]
CMD ["agentloop"]
