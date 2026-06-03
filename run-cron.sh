#!/bin/bash
set -euo pipefail
export PATH="$HOME/.npm-global/bin:$HOME/.nix-profile/bin:$HOME/go/bin:/usr/local/bin:/usr/bin:/bin"
# Codeberg token — also stored in ~/.config/forge/config but explicit for cron's stripped env
export GITEA_TOKEN="e0878ce536487fba6788243afd94b5a92602ba36"

LOCK=/tmp/agentloop.lock
exec 9>"$LOCK"
flock -n 9 || { echo "[$(date -Iseconds)] agentloop already running, skipping"; exit 0; }

cd "$HOME/agentloop"
LOG="$HOME/.sharedinbox-agent-logs/agentloop-cron.log"
mkdir -p "$(dirname "$LOG")"
echo "[$(date -Iseconds)] starting agentloop" >> "$LOG"
./agentloop >> "$LOG" 2>&1
echo "[$(date -Iseconds)] done" >> "$LOG"
