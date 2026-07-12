#!/usr/bin/env bash
# Point the Dagger CLI at the remote engine on the private network instead of
# provisioning a local one.
#
# Why: on the self-hosted agentloop-arc runners, letting the CLI provision its
# own engine inside the Docker-in-Docker sidecar deadlocks — the engine
# container comes up but the CLI's `docker` attach never returns, so `dagger
# check` hangs until the job times out. sharedinbox hit the same wall and
# solved it this way (see its scripts/setup_dagger_remote.sh, which also
# decrypts a pile of sops secrets we do not need here).
#
# Requires (repo secrets, exported into the environment by the workflow):
#   DAGGER_ENGINE_HOST  host running dagger-engine.service
#   DAGGER_SSH_KEY      private key for the `dagger` user on that host
#
# The engine is reachable only from inside the private network, i.e. only from
# the self-hosted runners. That is deliberate: there is no github-hosted escape
# hatch, so if this ever runs elsewhere the tunnel fails loudly rather than
# silently falling back to a local engine.
set -euo pipefail

: "${DAGGER_ENGINE_HOST:?DAGGER_ENGINE_HOST must be set (repo secret)}"
: "${DAGGER_SSH_KEY:?DAGGER_SSH_KEY must be set (repo secret)}"

# ::add-mask:: covers one line at a time, so a multiline key must be masked
# line-by-line or the rest of it leaks into the log.
printf '::add-mask::%s\n' "$DAGGER_ENGINE_HOST"
while IFS= read -r line; do
    [ -n "$line" ] && printf '::add-mask::%s\n' "$line"
done <<< "$DAGGER_SSH_KEY"

mkdir -p ~/.ssh
chmod 700 ~/.ssh
rm -f ~/.ssh/dagger_key
echo "$DAGGER_SSH_KEY" > ~/.ssh/dagger_key
chmod 600 ~/.ssh/dagger_key

timeout 30 ssh-keyscan -H "$DAGGER_ENGINE_HOST" >> ~/.ssh/known_hosts 2>/dev/null

# Forward local TCP 8080 straight to the engine's Unix socket on the remote
# host; no socat bridge needed on the server side.
echo "Establishing SSH tunnel to the Dagger engine..."
timeout 30 ssh -i ~/.ssh/dagger_key -o StrictHostKeyChecking=no \
    -f -N -L 8080:/run/dagger/engine.sock "dagger@$DAGGER_ENGINE_HOST"

echo "_EXPERIMENTAL_DAGGER_RUNNER_HOST=tcp://localhost:8080" >> "$GITHUB_ENV"

# Fail here, with a readable message, rather than letting a dead tunnel surface
# later as an opaque `dagger check` hang.
if ! timeout 10 bash -c 'until (exec 3<>/dev/tcp/localhost/8080) 2>/dev/null; do sleep 1; done'; then
    echo "::error::SSH tunnel to the Dagger engine is not accepting connections on localhost:8080."
    echo "::error::Check dagger-engine on the remote host (gitops: ansible/p16/systemd/system/dagger-engine.service)."
    exit 1
fi

echo "Dagger tunnel up: _EXPERIMENTAL_DAGGER_RUNNER_HOST=tcp://localhost:8080"

# The CLI and engine must be the exact same version -- a mismatch makes the
# engine look unreachable even though the tunnel is healthy, because what fails
# is the protocol handshake, not the network. There is no fallback. Keep
# DAGGER_VERSION in ci.yml in lock-step with the engine tag pinned in
# gitops: ansible/p16/systemd/system/dagger-engine.service.
