#!/usr/bin/env bash
# Idempotent, best-effort bootstrap of the local dev/agent toolchain so the CI
# `task check` gate can be reproduced BEFORE pushing (issue #1216).
#
# Design:
#   * Idempotent and fast — a near no-op once everything is provisioned.
#   * NON-FATAL — a missing/unsupported/flaky install logs a warning and never
#     fails the caller. CI remains the backstop. This is why it does not use
#     `set -e`: one tool's failure must not abort the rest, nor the agent that
#     invokes it from the worker preflight.
#   * Environment-aware — installs what the current box can support:
#       - mise present            -> task, golangci-lint, prek, node, pnpm (prebuilt, no Go)
#       - Go toolchain present     -> deadcode (go install; it has no release)
#       - the .pre-commit hook is activated via prek (fallback: pre-commit)
#     In the Go-less worker image the Go tools are simply skipped.
#   * Single source of truth for versions — golangci-lint from .dagger/main.go,
#     deadcode from scripts/deadcode.sh; no third place to bump.
set -uo pipefail

log()  { printf '[ensure-env] %s\n' "$*" >&2; }
have() { command -v "$1" >/dev/null 2>&1; }

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)" || exit 0
cd "$repo_root" || exit 0

# --- mise-managed prebuilt tools: task, golangci-lint, prek -------------------
if have mise; then
  mise trust --quiet "$repo_root/mise.toml" >/dev/null 2>&1 || true
  if mise install >/dev/null 2>&1; then
    log "mise tools ready (go, gh, task, golangci-lint, prek, shellcheck, node, pnpm)"
  else
    log "WARN: 'mise install' reported problems; some tools may be missing"
  fi
else
  log "mise not found; skipping task/golangci-lint/prek (worker image relies on CI)"
fi

# --- deadcode: no prebuilt release, needs a Go toolchain ----------------------
# `grep -m1` stops after the first match without the early pipe close that a
# trailing `| head -1` would cause -- under `pipefail` that close can SIGPIPE
# the producing `grep` (exit 141); harmless here (no `set -e`, value capture),
# but kept consistent with the version-bump fix.
deadcode_ver="$(grep -oE 'DEADCODE_VERSION="v[0-9.]+"' scripts/deadcode.sh 2>/dev/null \
                 | grep -m1 -oE 'v[0-9.]+')"
deadcode_ver="${deadcode_ver:-v0.48.0}"
if have go; then
  if ! have deadcode; then
    if go install "golang.org/x/tools/cmd/deadcode@${deadcode_ver}" >/dev/null 2>&1; then
      log "deadcode ${deadcode_ver} installed"
    else
      log "WARN: go install deadcode failed (network?); run scripts/deadcode.sh uses 'go run' as a fallback"
    fi
  fi
else
  log "no Go toolchain; skipping deadcode (Go checks run in CI)"
fi

# --- activate the pre-commit hook so commits are checked locally --------------
# A global core.hooksPath (e.g. from dotfiles) makes git ignore this repo's
# hooks and makes prek refuse to install. Scope it back to this repo's own hooks
# dir with a LOCAL setting (repo-only, reversible) so the hook actually fires.
if have prek || have pre-commit; then
  if git rev-parse --git-dir >/dev/null 2>&1; then
    if [ -n "$(git config --get core.hooksPath 2>/dev/null || true)" ] \
       && [ -z "$(git config --local --get core.hooksPath 2>/dev/null || true)" ]; then
      gitdir="$(git rev-parse --git-dir)"
      git config --local core.hooksPath "$gitdir/hooks" \
        && log "scoped core.hooksPath to this repo (was set globally)"
    fi
  fi
fi
if have prek; then
  if prek install >/dev/null 2>&1; then
    log "prek hook installed"
  else
    log "WARN: 'prek install' failed"
  fi
elif have pre-commit; then
  if pre-commit install >/dev/null 2>&1; then
    log "pre-commit hook installed"
  else
    log "WARN: 'pre-commit install' failed"
  fi
else
  log "no prek/pre-commit; commit hook not activated"
fi

# --- summary (never fails) ----------------------------------------------------
missing=()
for t in task golangci-lint deadcode; do have "$t" || missing+=("$t"); done
if [ "${#missing[@]}" -eq 0 ]; then
  log "toolchain ready — reproduce CI with: task check"
else
  log "note: not provisioned here: ${missing[*]} (expected in the Go-less worker; CI covers them)"
fi
exit 0
