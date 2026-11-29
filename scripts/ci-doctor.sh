#!/usr/bin/env bash
# Exercise the worker environment contract (internal/doctor) with the binaries
# a worker Pod expects: the built agentloop itself, acpx from pnpm-lock.yaml,
# and git. Run by the Dagger Doctor step and by the doctor job in ci.yml.
#
# BIN_DIR is where the agentloop binary goes (default: a temp dir). The Web UI
# bundle must already be built (task build:spa) so the doctor probes the binary
# CI ships.
set -euo pipefail

cleanup=()
trap 'rm -rf "${cleanup[@]}"' EXIT
if [ -z "${BIN_DIR:-}" ]; then
  BIN_DIR="$(mktemp -d)"
  cleanup+=("$BIN_DIR")
fi

# Build every package with the binary's flags first; it shares the build cache
# and covers the other main packages, e.g. cmd/agentloop-client.
CGO_ENABLED=0 go build ./...
CGO_ENABLED=0 go build -o "$BIN_DIR/agentloop" ./

# Install acpx from pnpm-lock.yaml so bin.acpx resolves, mirroring the worker
# image's install step.
pnpm install --frozen-lockfile
export PATH="$PWD/node_modules/.bin:$BIN_DIR:$PATH"

# The env.required check asserts XDG_CACHE_HOME is set, as the shipped worker
# manifest sets it.
export XDG_CACHE_HOME="${XDG_CACHE_HOME:-$HOME/.cache}"

# Doctor gets the profile=ci contract: everything worker asserts, but the
# credential helper accepts an injected marker token so this runs without a
# real forge secret. Agent CLIs and the basic tools contract (rg/fd/gh/...)
# live in the worker image, not here; --agent "" and --tool "" disable
# bin.agent and bin.tools while every other check still runs. --shadow-root
# points at an empty dir so the no-shadow check passes while still exercising
# the code path.
shadow="$(mktemp -d)"
cleanup+=("$shadow")
agentloop doctor \
  --profile ci \
  --host github.com \
  --agent "" \
  --tool "" \
  --shadow-root "$shadow" \
  --home "$HOME" \
  --format text
