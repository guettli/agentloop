# Shared dev / CI image. Used by:
#
#   - VS Code Dev Containers / `devcontainer up` for local development.
#   - The Dagger CI pipeline at .dagger (`dagger call check --source=.`),
#     which builds this image once and runs every check inside it so the
#     dev box and CI use the identical toolchain.
#
# Versions of Go / Node / pnpm / golangci-lint / redocly / oapi-codegen are
# pulled from versions.env so the Dockerfile and the Dagger module stay in
# lockstep. To bump a version, edit versions.env only.

# syntax=docker/dockerfile:1.7

ARG GO_VERSION=1.26.3
ARG NODE_VERSION=22
ARG PNPM_VERSION=10.33.2
ARG GOLANGCI_VERSION=2.12.2
ARG REDOCLY_VERSION=2.7.0

# The Go SDK image already ships build-essential-ish layers; layering Node and
# golangci-lint on top keeps the image to a single tagged base.
FROM golang:${GO_VERSION}-bookworm

ARG NODE_VERSION
ARG PNPM_VERSION
ARG GOLANGCI_VERSION
ARG REDOCLY_VERSION
ARG TARGETARCH

ENV DEBIAN_FRONTEND=noninteractive \
    PNPM_HOME=/root/.local/share/pnpm \
    PATH=/root/.local/share/pnpm:/usr/local/go/bin:/root/go/bin:$PATH

RUN apt-get update && apt-get install -y --no-install-recommends \
        git ca-certificates curl xz-utils jq make \
    && rm -rf /var/lib/apt/lists/*

# Node + corepack-managed pnpm. NodeSource ships Debian packages so we avoid a
# nvm install dance.
RUN curl -fsSL https://deb.nodesource.com/setup_${NODE_VERSION}.x | bash - \
    && apt-get install -y --no-install-recommends nodejs \
    && rm -rf /var/lib/apt/lists/* \
    && corepack enable \
    && corepack prepare pnpm@${PNPM_VERSION} --activate

# golangci-lint v2.x must match `version: "2"` in .golangci.yaml.
RUN curl -fsSL https://raw.githubusercontent.com/golangci/golangci-lint/master/install.sh \
    | sh -s -- -b /usr/local/bin v${GOLANGCI_VERSION}

# Redocly CLI for `redocly lint api/openapi.yaml`. Installing globally via
# pnpm keeps the binary on PATH without each Dagger call paying for `pnpm dlx`.
RUN pnpm add -g @redocly/cli@${REDOCLY_VERSION}

# Pre-warm the Go module cache directory so the cache mount in Dagger has a
# real owner. The mount itself is wired up by .dagger/main.go.
RUN mkdir -p /root/.cache/go-build /root/go/pkg/mod /root/.cache/golangci-lint

WORKDIR /workspace
