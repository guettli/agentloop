# Web UI

`agentloop serve` (or `agentloop daemon`) ships a Svelte SPA embedded in
the binary at `/`: a dashboard of loop health over SSE, per-issue
transitions and feedback comments as buttons. Sign-in is a WebAuthn
passkey approved out-of-band by the operator
(`agentloop passkey approve <name>`). Each signed-in user connects
their own forge PAT so mutations are attributed to the real user rather
than the daemon's bot account (`AGENTLOOP_TOKEN_ENC_KEY` is required to
store PATs).

## API documentation

The Web UI's HTTP API is described by an OpenAPI spec served from the
same origin, unauthenticated:

- `/api/v1/docs` — interactive Swagger UI.
- `/api/v1/openapi.yaml` and `/api/v1/openapi.json` — the raw spec.

See
[`docs/api.md`](https://github.com/guettli/agentloop/blob/main/docs/api.md)
in the repository for the versioning and stability policy.
