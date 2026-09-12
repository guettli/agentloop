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

## Adding a repo via automation

New repos are provisioned through the same `POST /api/v1/repos` operation the
Web UI's **Add repo** flow calls: it persists the config row and then runs
onboarding (installs the forge webhook, ensures the `loop/*` labels exist,
verifies the bot has write access), rolling the row back on any onboarding
failure so a caller never lands on a half-configured repo. Two automation-
friendly entry points sit on top of it.

### Ways to automate (trade-offs)

| approach | pro | con |
| -------- | --- | --- |
| **`curl` the REST API** (below) | zero extra tooling; language-agnostic; runs the full validated onboarding path | multi-step (mint a token, hand-assemble the JSON body) |
| **`agentloop repo add` CLI** (below) | one ergonomic command; same server-side validation + onboarding + rollback | needs a reachable running daemon and an `act`-scoped token |
| **write `config.db` directly** (e.g. `configdb` from a script) | works offline / in-cluster with no running server | bypasses onboarding entirely (no webhook, labels or bot invite), so the repo does not function until onboarding runs some other way — the divergence [#839][2] deliberately removed |

The first two share the exact code path as the UI and are the recommended
options; writing the DB directly is documented only so its downside is explicit.

### Via `curl`

Mint a token with the `act` scope (mutating endpoints require it), then post
the repo body:

```bash
TOKEN='agl_…'   # from POST /api/v1/tokens with {"scopes":["act"]}
curl -sS -X POST https://agentloop.example.com/api/v1/repos \
  -H "Authorization: Bearer $TOKEN" \
  -H 'Content-Type: application/json' \
  -d '{
        "name": "my-repo",
        "identity": {
          "repoURL": "https://github.com/owner/my-repo",
          "usernames": ["alice"],
          "botUsernames": [],
          "exclusionLabels": [],
          "botUsername": ""
        },
        "alerts": {"idleAlertWindowSeconds": 0, "stuckAlertWindowSeconds": 0, "supervisorNotifyURLs": []},
        "infra": {"workerImage": "", "devcontainer": false}
      }' | jq .
```

A `201` returns the created repo; `409` means the name is taken, `502` names the
onboarding step that failed (the row was rolled back), and `503` means the
daemon was started without `--config-db`.

### Via the CLI

`agentloop repo add` wraps the same call so a script does not have to
hand-assemble the JSON. It reads the server URL and token from `--server` /
`--token` or the `AGENTLOOP_SERVER` / `AGENTLOOP_TOKEN` environment variables
(keeping the token out of shell history):

```bash
export AGENTLOOP_SERVER=https://agentloop.example.com
export AGENTLOOP_TOKEN=agl_…   # act scope

agentloop repo add my-repo \
  --repo-url https://github.com/owner/my-repo \
  --username alice
```

Optional flags mirror the Web UI form: `--bot-username` (repeatable),
`--mention-bot`, `--exclusion-label` (repeatable), `--worker-image`,
`--devcontainer`, `--webhook-secret`, `--acpx-config-file` and
`--no-seed-prompts`. Any field left unset takes the server's default, exactly
like the UI's minimal form. On failure the command exits non-zero and prints the
daemon's own error message.

## Error shape

Every non-`2xx` response carries a single-field JSON body:

```json
{ "error": "human-readable explanation" }
```

This is captured in the spec as the `Error` component and reused by every
operation's `4xx`/`5xx` responses.

[1]: https://github.com/guettli/agentloop/issues/255
[2]: https://github.com/guettli/agentloop/issues/839
