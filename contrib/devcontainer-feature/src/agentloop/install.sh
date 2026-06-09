#!/usr/bin/env bash
# agentloop devcontainer Feature installer.
#
# Runs as root during the devcontainer image build (envbuilder or any
# devcontainer builder). It installs the agent toolchain the agentloop worker
# needs at runtime:
#   - acpx (the CLI agentloop calls; it in turn launches Claude/Codex/Gemini)
#   - git (almost always present, installed if missing)
#   - pre-commit (optional, so agents can run the project's git hooks)
#
# It does NOT install the agentloop binary: under Kubernetes that binary is
# injected into the worker Pod from a shared volume by agentloop's
# init-container, independent of the repo's base image.
set -euo pipefail

ACPX_VERSION="${ACPXVERSION:-0.10.0}"
INSTALL_PRECOMMIT="${INSTALLPRECOMMIT:-true}"

echo "agentloop feature: installing acpx@${ACPX_VERSION} (installPreCommit=${INSTALL_PRECOMMIT})"

# --- package manager detection (Debian/Ubuntu or Alpine) ------------------
apt_get_install() {
  export DEBIAN_FRONTEND=noninteractive
  apt-get update -y
  apt-get install -y --no-install-recommends "$@"
  rm -rf /var/lib/apt/lists/*
}

pkg_install() {
  if command -v apt-get >/dev/null 2>&1; then
    apt_get_install "$@"
  elif command -v apk >/dev/null 2>&1; then
    apk add --no-cache "$@"
  else
    echo "agentloop feature: no supported package manager (apt-get/apk) found" >&2
    return 1
  fi
}

# --- git ------------------------------------------------------------------
if ! command -v git >/dev/null 2>&1; then
  echo "agentloop feature: installing git"
  pkg_install git ca-certificates
fi

# --- node / npm -----------------------------------------------------------
# acpx is an npm package; node must be present. We rely on the devcontainer's
# base image or the node Feature (see installsAfter) rather than installing a
# node toolchain ourselves, so the repo controls its node version.
if ! command -v npm >/dev/null 2>&1; then
  echo "agentloop feature: ERROR: npm not found." >&2
  echo "Add a node toolchain to your devcontainer, e.g. a node base image or" >&2
  echo '  "features": { "ghcr.io/devcontainers/features/node:1": {} }' >&2
  echo "ordered before this feature (it is listed in installsAfter)." >&2
  exit 1
fi

# --- acpx -----------------------------------------------------------------
echo "agentloop feature: installing acpx@${ACPX_VERSION} globally"
npm install -g "acpx@${ACPX_VERSION}"
# Sanity check that the CLI resolves on PATH for the worker.
if ! command -v acpx >/dev/null 2>&1; then
  echo "agentloop feature: ERROR: acpx not on PATH after install" >&2
  exit 1
fi
acpx --version || true

# --- pre-commit (optional) ------------------------------------------------
if [ "${INSTALL_PRECOMMIT}" = "true" ]; then
  if command -v pre-commit >/dev/null 2>&1; then
    echo "agentloop feature: pre-commit already present"
  elif command -v pip3 >/dev/null 2>&1 || command -v pip >/dev/null 2>&1; then
    echo "agentloop feature: installing pre-commit via pip"
    PIP="$(command -v pip3 || command -v pip)"
    "${PIP}" install --break-system-packages --no-cache-dir pre-commit || \
      "${PIP}" install --no-cache-dir pre-commit
  else
    echo "agentloop feature: installing python3-pip for pre-commit"
    if pkg_install python3-pip; then
      pip3 install --break-system-packages --no-cache-dir pre-commit || \
        pip3 install --no-cache-dir pre-commit
    else
      echo "agentloop feature: WARNING: could not install pre-commit (no pip)" >&2
    fi
  fi
fi

echo "agentloop feature: done"
