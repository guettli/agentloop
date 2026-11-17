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
#
# Establishing the tunnel and confirming the engine accepts connections can fail
# on a transient WireGuard/SSH blip (a dead tunnel otherwise surfaces later as an
# opaque `dagger check` hang). A single such flake should not fail the whole CI
# job, so retry with linear backoff, mirroring goModDownloadWithRetry in
# .dagger/main.go. ExitOnForwardFailure makes ssh return non-zero instead of
# lingering if it cannot bind the forward, and any half-open tunnel from a failed
# attempt is killed before the next one so it can re-bind localhost:8080.
establish_tunnel() {
    timeout 30 ssh -i ~/.ssh/dagger_key -o StrictHostKeyChecking=no \
        -o ExitOnForwardFailure=yes \
        -f -N -L 8080:/run/dagger/engine.sock "dagger@$DAGGER_ENGINE_HOST"
}

tunnel_ready() {
    timeout 10 bash -c 'until (exec 3<>/dev/tcp/localhost/8080) 2>/dev/null; do sleep 1; done'
}

echo "Establishing SSH tunnel to the Dagger engine..."
for attempt in 1 2 3 4 5; do
    if establish_tunnel && tunnel_ready; then
        echo "Dagger tunnel up on attempt $attempt."
        break
    fi
    if [ "$attempt" -eq 5 ]; then
        echo "::error::SSH tunnel to the Dagger engine is not accepting connections on localhost:8080."
        echo "::error::Check dagger-engine on the remote host (gitops: k8s/plain/tc/dagger/dagger/apps_Deployment/dagger-engine.yaml)."
        exit 1
    fi
    echo "::warning::tunnel attempt $attempt failed; retrying in $((attempt * 5))s"
    # Drop any half-open tunnel from this attempt so the next one can re-bind 8080.
    pkill -f '8080:/run/dagger/engine.sock' 2>/dev/null || true
    sleep $((attempt * 5))
done

echo "_EXPERIMENTAL_DAGGER_RUNNER_HOST=tcp://localhost:8080" >> "$GITHUB_ENV"
echo "Dagger tunnel up: _EXPERIMENTAL_DAGGER_RUNNER_HOST=tcp://localhost:8080"

# The CLI and engine must be the exact same version, and a mismatch is not
# reported as one: the tunnel is healthy, the session handshake succeeds, and
# the run fails later on whatever API only one of the two sides knows about. A
# v1.0.0-beta.27 CLI against the v0.21.11 engine connected, logged both
# versions, and then aborted module loading with `Cannot query field
# "asCollection" on type "TypeDef"` (#1518) -- which reads like a broken module,
# not a version pin. There is no fallback. Keep DAGGER_VERSION in ci.yml in
# lock-step with the engine tag pinned in
# gitops: k8s/plain/tc/dagger/dagger/apps_Deployment/dagger-engine.yaml.
