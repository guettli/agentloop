# Web UI

`agentloop serve` (or `agentloop daemon`) ships a Svelte SPA embedded in
the binary at `/`: a dashboard of repo health over SSE, per-issue
transitions and feedback comments as buttons. Sign-in is a WebAuthn
passkey approved out-of-band by the operator
(`agentloop passkey approve <name>`). Each signed-in user connects
their own forge PAT so mutations are attributed to the real user rather
than the daemon's bot account (see [Forge identities](#forge-identities)
below).

The dashboard opens on a cross-loop "Last issues" strip: the most
recently active issues across every repo, sorted by time rather than
grouped by loop. The first seven rows show immediately; a "…" affordance
expands the strip to the full server-side cap so operators can scan
recent movement without paging into individual loops.

## Forge identities

Every mutation the Web UI performs on the forge (transitioning an
issue, posting a comment, retrying a run) is attributed to the
signed-in user via *their* Personal Access Token, not the daemon's bot
account. To hold those PATs at rest the server needs a symmetric
encryption key set as the `AGENTLOOP_TOKEN_ENC_KEY` env var — a
base64-encoded 32-byte value, e.g. from `openssl rand -base64 32`. The
key seals each user's PAT in the store and is used to unseal it when
the daemon acts on their behalf.

Leaving `AGENTLOOP_TOKEN_ENC_KEY` unset disables per-user forge
actions: the "Connect forge" flow returns a 400 with the message
*"forge identities are not enabled on this server"*, and the interactive
per-user buttons stay disabled. The read-only dashboard still works.

Rotating the key invalidates every stored PAT — users need to
reconnect. See [`KUBERNETES.md`][k8s-secrets] for the Kubernetes
secret layout the leader Deployment expects.

[k8s-secrets]: https://github.com/guettli/agentloop/blob/main/KUBERNETES.md#auth-handover

## API documentation

The Web UI's HTTP API is described by an OpenAPI spec served from the
same origin, unauthenticated:

- `/api/v1/docs` — interactive Swagger UI.
- `/api/v1/openapi.yaml` and `/api/v1/openapi.json` — the raw spec.

See
[`docs/api.md`](https://github.com/guettli/agentloop/blob/main/docs/api.md)
in the repository for the versioning and stability policy.
