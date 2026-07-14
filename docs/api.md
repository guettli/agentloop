# AgentLoop Web UI v1 API

The `v1` Web UI API is the contract that backs both the browser SPA and any
external/programmatic client (CLI, automation, scrapers). The contract below
lives under `/api/v1`, alongside the related WebAuthn auth routes under
`/auth` (documented in the Authentication section); older HTML routes were
removed in [#255][1].

## Where the contract lives

- `api/openapi.yaml` — the source of truth. The server-side interface
  (`internal/webui/apiv1/zz_generated.go`) and the TypeScript client
  (`frontend/src/lib/api/openapi.d.ts`) are regenerated from it via `task
  generate`; CI fails if the regenerated output diverges from what is
  committed.
- `/api/v1/openapi.json` and `/api/v1/openapi.yaml` — the live spec served by
  the running daemon. Same bytes that produced the codegen above; safe to
  point a downstream codegen pipeline at this URL.
- `/api/v1/docs` — interactive Swagger UI viewer. Renders the JSON spec.

The published spec and docs are intentionally **unauthenticated** so external
clients can introspect the API before they have a token. The data endpoints
underneath are not.

## Versioning + stability policy

Path-based versioning. Every operation lives under `/api/v1`.

- **`v1` is frozen.** Once a path or schema ships under `/api/v1`, it never
  changes shape. We add fields and add operations; we do not rename, retype
  or remove them.
- **Additive-only changes are safe.** Adding an optional field, a new
  endpoint, or a new value to an enum is allowed within `v1`. Generated
  clients regenerate cleanly.
- **Breaking changes go to `/api/v2`.** Renaming a field, retyping a field,
  tightening an enum, removing an operation — any of these spawn a new
  version path. `v1` and `v2` are then served side by side until the SPA and
  any in-tree client have migrated.
- **Deprecation is communicated in-spec.** Endpoints and fields slated for
  removal get an `x-deprecated` note in `api/openapi.yaml` before the next
  major bump, so clients regenerating against the new spec see it.

The spec carries `info.version`. We bump the patch number on additive changes
and the major number on a `v2` cut.

## Authentication

Two interchangeable schemes:

- **Cookie** (`agentloop_session`) — minted by the WebAuthn login flow
  (`POST /auth/login/finish`). Set as `HttpOnly`; default 24 h lifetime. The
  SPA uses this.
- **Bearer token** (`Authorization: Bearer <token>`) — minted via
  `POST /api/v1/tokens`. The plaintext starts with `agl_` and is shown to
  the operator **exactly once** at creation; only the SHA-256 hash is
  persisted on disk. Tokens are listed/revoked via `GET /api/v1/tokens` and
  `DELETE /api/v1/tokens/{id}`.

### Scopes

Bearer tokens carry one or more scopes:

| scope  | grants                                                       |
| ------ | ------------------------------------------------------------ |
| `read` | every `GET` under `/api/v1`                                  |
| `act`  | additionally, every mutating endpoint (`POST`/`DELETE`/…)    |

Cookie sessions always behave as if both scopes are granted.

Missing-credential responses are `401`; scope-mismatch responses are `403`.
Revoked and expired tokens are indistinguishable from unknown tokens — both
return `401` so timing cannot be used to enumerate live IDs.

## A quick `curl` walkthrough

Mint a token in the SPA (Admin → API tokens) or via cookie-authenticated
`curl`:

```bash
curl -sS -X POST https://agentloop.example.com/api/v1/tokens \
  -H 'Content-Type: application/json' \
  -b agentloop_session=<your-session-cookie> \
  -d '{"name":"ci ingest","scopes":["read"]}'
```

Response (truncated):

```json
{
  "token": { "id": "Rg8h…", "name": "ci ingest", "scopes": ["read"], "createdAt": "…" },
  "plaintext": "agl_…"
}
```

Then drive the read API as that token:

```bash
TOKEN='agl_…'
curl -sS https://agentloop.example.com/api/v1/dashboard \
  -H "Authorization: Bearer $TOKEN" | jq .
curl -sS https://agentloop.example.com/api/v1/repos \
  -H "Authorization: Bearer $TOKEN" | jq .
```

A read-only token rejected on a mutating endpoint:

```bash
curl -sS -X POST https://agentloop.example.com/api/v1/passkeys/pending/bob/approve \
  -H "Authorization: Bearer $TOKEN"
# {"error":"token is missing required scope \"act\""}
```

## Error shape

Every non-`2xx` response carries a single-field JSON body:

```json
{ "error": "human-readable explanation" }
```

This is captured in the spec as the `Error` component and reused by every
operation's `4xx`/`5xx` responses.

[1]: https://github.com/guettli/agentloop/issues/255
