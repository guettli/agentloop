# Shared dev / CI image. Used by:
#
#   - VS Code Dev Containers / `devcontainer up` for local development.
#   - The Dagger CI pipeline at .dagger (`dagger call check --source=.`),
#     which builds this image once and runs every check inside it so the
#     dev box and CI use the identical toolchain.
#
# Versions of Go / task / Node / pnpm / redocly / oapi-codegen are pulled from
# versions.env so the Dockerfile and the Dagger module stay in lockstep. To
# bump a version, edit versions.env only.
#
# golangci-lint is deliberately NOT installed here: the Dagger module fetches
# it via dag.HTTP() (see .dagger/main.go), so the binary is content-addressed
# in the engine cache and a transient GitHub Releases outage no longer blocks
# CI once the cache is warm (see #570). VS Code dev container users invoke
# `dagger call lint --source=.` (or `task ci`) rather than running
# golangci-lint bare, which materialises the pinned binary on demand.

# syntax=docker/dockerfile:1.7

ARG GO_VERSION=1.26.3
ARG TASK_VERSION=3.53.1
ARG NODE_VERSION=22
ARG PNPM_VERSION=10.33.2
ARG REDOCLY_VERSION=2.7.0

# The Go SDK image already ships build-essential-ish layers; layering Node on
# top keeps the image to a single tagged base.
FROM golang:${GO_VERSION}-bookworm

ARG TASK_VERSION
ARG NODE_VERSION
ARG PNPM_VERSION
ARG REDOCLY_VERSION

ENV DEBIAN_FRONTEND=noninteractive \
    PNPM_HOME=/root/.local/share/pnpm \
    PATH=/root/.local/share/pnpm:/usr/local/go/bin:/root/go/bin:$PATH

# `Acquire::Retries=10` makes apt ride out transient 5xx / TLS resets from
# deb.debian.org and deb.nodesource.com the same way #569's curl block did
# for GitHub Releases — a short outage no longer fails the whole image
# build.
RUN apt-get -o Acquire::Retries=10 update \
    && apt-get -o Acquire::Retries=10 install -y --no-install-recommends \
        git ca-certificates curl xz-utils jq make shellcheck \
    && rm -rf /var/lib/apt/lists/*

# Node + corepack-managed pnpm. NodeSource ships Debian packages so we avoid a
# nvm install dance.
RUN curl -fsSL --retry 10 --retry-all-errors --retry-max-time 300 \
        https://deb.nodesource.com/setup_${NODE_VERSION}.x | bash - \
    && apt-get -o Acquire::Retries=10 install -y --no-install-recommends nodejs \
    && rm -rf /var/lib/apt/lists/* \
    && corepack enable \
    && corepack prepare pnpm@${PNPM_VERSION} --activate

# go-task, the canonical build/test/lint entrypoint (`task check`, `task build`)
# the README and AGENTS.md mandate. Install the pinned release onto /usr/local/bin
# via the official install script (`--retry-all-errors` rides out transient
# GitHub Releases 5xx the same way the NodeSource step above does).
RUN curl -fsSL --retry 10 --retry-all-errors --retry-max-time 300 \
        https://taskfile.dev/install.sh \
    | sh -s -- -b /usr/local/bin "v${TASK_VERSION}" \
    && task --version

# Redocly CLI for `redocly lint api/openapi.yaml`. Installing globally via
# pnpm keeps the binary on PATH without each Dagger call paying for `pnpm dlx`.
RUN pnpm add -g @redocly/cli@${REDOCLY_VERSION}

# Pre-warm the Go module cache directory so the cache mount in Dagger has a
# real owner. The mount itself is wired up by .dagger/main.go.
RUN mkdir -p /root/.cache/go-build /root/go/pkg/mod /root/.cache/golangci-lint

WORKDIR /workspace
