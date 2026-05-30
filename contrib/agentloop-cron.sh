#!/usr/bin/env bash
# agentloop cron wrapper.
#
# cron runs with a minimal environment (no nix profile on PATH, no direnv), so
# this script reconstructs enough PATH for `./run` to find direnv. `./run` then
# loads the flake dev shell (go, forge) and the repo's .env (which may hold
# GITHUB_TOKEN) via direnv's dotenv_if_exists, and runs one agentloop tick.
#
# The global lock in loop-data/ makes overlapping ticks exit immediately, so a
# short cron interval is safe.
#
# Install (every 5 minutes), adjusting the path to this script:
#   */5 * * * * /path/to/agentloop/contrib/agentloop-cron.sh
#
# Override defaults via the environment in the crontab line if needed:
#   AGENTLOOP_REPO   repo checkout (default: this script's parent dir)
#   AGENTLOOP_LOG    log file      (default: $AGENTLOOP_REPO/loop-data/cron.log)
#   AGENTLOOP_HOME   HOME to use   (default: the invoking user's HOME)
set -Eeuo pipefail

# Default the repo to this script's parent directory so the wrapper is portable.
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO="${AGENTLOOP_REPO:-$(dirname "$SCRIPT_DIR")}"
HOME="${AGENTLOOP_HOME:-$HOME}"
LOG="${AGENTLOOP_LOG:-$REPO/loop-data/cron.log}"
export HOME

# Make direnv, node/acpx and the default nix tools reachable from cron's minimal
# PATH. The user's nix profile and ~/.local/bin cover direnv, node and acpx.
export PATH="$HOME/.nix-profile/bin:$HOME/.local/bin:/nix/var/nix/profiles/default/bin:/usr/bin:/bin:${PATH:-}"

cd "$REPO"

{
    echo "===== agentloop tick $(date -Is) ====="
    # ./run loads the flake (go, forge) and .env (e.g. GITHUB_TOKEN) via direnv.
    # Build a stable binary, then run it — NOT `go run`, whose temp binary is
    # deleted when the tick exits. The detached coding agent calls back into
    # `agentloop git-credential` to authenticate its git push long after this
    # tick has returned, so the binary must persist at a fixed path (issue #5).
    ./run go build -o "$REPO/agentloop" .
    ./run "$REPO/agentloop"
    echo "----- exit $? -----"
} >>"$LOG" 2>&1
