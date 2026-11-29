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
- **Bootstrap token** — the same kind of bearer token, but *declared* in the
  daemon's environment instead of minted. For any consumer that cannot perform
  a WebAuthn ceremony; see [Bootstrap tokens](#bootstrap-tokens) below.

### Scopes

Bearer tokens carry one or more scopes:

| scope    | grants                                                                 |
| -------- | ---------------------------------------------------------------------- |
| `read`   | every `GET` under `/api/v1`                                            |
| `act`    | additionally, every mutating endpoint (`POST`/`DELETE`/…)               |
| `config` | a narrow slice of `act`: the acpx-config and prompt endpoints only      |
| `ssh`    | the SSH tunnel to the token owner's IDE workspaces (`agentloop ssh-proxy`; `agentloop login` mints one) |

The hand-registered routes outside the generated surface follow the same
rule (#1532): the Claude and Gemini credential endpoints
(`/api/v1/claude-auth/…`, `/api/v1/gemini-auth/…`) and attachment uploads
need `act` for anything that changes state, and the setup-token captures
need `act` even to read, since they can hold a credential.

`config` exists for automation that should edit loop configuration and nothing
else. `act` still gates 28 endpoints, three of which escalate — it mints successor tokens,
it approves pending passkey registrations, and a passkey buys a cookie session
that skips scope checks entirely — so an `act` token handed to an unattended
consumer is effectively permanent operator access. A `config` token covers:

| operation | endpoint |
| --------- | -------- |
| `getRepoAcpxConfig` | `GET /api/v1/repos/{name}/acpx-config` |
| `updateRepoAcpxConfig` | `PATCH /api/v1/repos/{name}/acpx-config` |
| `updateRepoPrompt` | `PUT /api/v1/repos/{name}/prompts/{prompt}` |
| `deleteRepoPrompt` | `DELETE /api/v1/repos/{name}/prompts/{prompt}` |

`act` implies `config`, so tokens minted before this scope existed keep working
on those endpoints. `config` does **not** imply `act`.

What `config` still reaches, stated plainly: an acpx-config carries `agent`,
`globalArgs`, `promptArgs` and `env` — the command line and environment of the
process a worker runs — so writing one is indirect code execution in a Pod with
that repo's Secret mounted, on the next tick. It bounds the blast radius
substantially; it does not remove it. A credential that must not reach a worker's
secrets at all needs a scope over the prompt endpoints alone.

`ssh` is for the token `agentloop ssh-proxy` keeps on a developer's machine
(the Web UI's Workspaces tab mints one). A token minted with `ssh` alone does
not get `read`, and authenticates on
`GET /api/v1/repos/{name}/workspaces/{workspace}/ssh` and nowhere else, so a
stolen copy reaches the owner's workspaces (which also need the owner's SSH
key) and nothing in AgentLoop itself. `act` implies `ssh`.

Cookie sessions always behave as if every scope is granted, except on the SSH
tunnel, which refuses them: a web page could otherwise open it with a user's
cookie.

Missing-credential responses are `401`; scope-mismatch responses are `403`.
Revoked and expired tokens are indistinguishable from unknown tokens — both
return `401` so timing cannot be used to enumerate live IDs.

### Bootstrap tokens

Minting requires a credential you already have: `POST /api/v1/tokens` accepts a
cookie session or an `act` token, and a cookie session comes only from a WebAuthn
ceremony. So the first token of a deployment is necessarily a human at a browser,
and — because minting is session-gated — there is no way to build a rotator for
one either. That makes an unattended consumer (a coding-agent seat, a cron job)
impossible to provision declaratively.

A **bootstrap token** closes that gap. The deployment declares the token in
`AGENTLOOP_BOOTSTRAP_TOKENS` and delivers the plaintext to the consumer by
whatever already delivers its other secrets; both halves are then configuration,
so provisioning and rotation are a commit rather than a ceremony.

There are two forms, and the difference is operational:

| variable | read | rotation / revocation |
| -------- | ---- | --------------------- |
| `AGENTLOOP_BOOTSTRAP_TOKENS` | once, at startup | needs a daemon restart |
| `AGENTLOOP_BOOTSTRAP_TOKENS_FILE` | re-read, at most once per 30s | takes effect on its own |

Prefer the **file** form for anything you expect to rotate. Environment variables
are injected when the container starts and Kubernetes never updates them in a
running container, so an inline declaration is frozen for the life of the Pod; a
Secret mounted as a *volume* is refreshed in place by the kubelet, so the file
form picks up a change with no restart and no reloader. Set one or the other —
both together is a startup error rather than a precedence rule nobody remembers.

Failure handling for the file is deliberate:

| state | at startup | while running |
| ----- | ---------- | ------------- |
| parses | tokens live | tokens live |
| **empty** | accepted, no tokens | no tokens, quietly — this is how you revoke |
| **absent** | **daemon fails to start** | no tokens, logged once |
| unreadable / unparseable | daemon fails to start | no tokens, logged (fails closed) |

A configured path that does not exist is fatal at startup on purpose: it is far
more often a typo than an intended empty state, and the silent version of that is
every request returning 401 with nothing to grep for. To declare *no* tokens,
present an empty file.

Unparseable contents fail **closed** — a typo is not a revocation, and serving a
half-understood declaration is worse than denying a machine credential. The error
log is rate-limited to once per TTL, and **the file's contents are never logged**:
the likeliest mistake is pasting the token plaintext where the digest belongs, and
that must not end up in a log.

**Publish the file atomically** — write a temporary file and rename it over the
target, which is what a Kubernetes Secret volume does (it swaps a symlink). A
publisher that truncates before writing leaves a window where the file is empty,
which reads as a revocation; a failed read is retried within a second to keep that
window short, but atomic replacement avoids it entirely.

Only the **hash** is declared, so neither form is itself a usable credential:

```bash
# Generate a token and its digest. Use printf, not echo: a trailing newline
# would be hashed but not sent, and the token would simply never authenticate.
TOKEN="agl_$(openssl rand -hex 32)"
printf %s "$TOKEN" | sha256sum        # -> <hash>

# Declare it (entries separated by whitespace or commas):
AGENTLOOP_BOOTSTRAP_TOKENS='codeN-seats:config:<hash>:codeN'
```

Each entry is `name:scopes:sha256hex` with an optional fourth field:

| field | meaning |
| ----- | ------- |
| `name` | label in listings; also forms the token id, `bootstrap-<name>` |
| `scopes` | `+`-separated (`read`, `config`, `read+act`); `read` is always included. Prefer the narrowest that works — `config` over `act` for a credential that only edits loop config |
| `sha256hex` | hex SHA-256 of the plaintext, `agl_` prefix included |
| `username` | optional principal, defaulting to `name`. It drives forge attribution and the action allowlist. **It must not name a registered passkey operator** — the daemon refuses to start if it does, and refuses to authenticate the token if such a user is created later. A forge credential is resolved from this string alone, so naming a real user would let the token act with their decrypted forge PAT |

A malformed value fails daemon startup rather than being skipped, so a typo
cannot surface later as an unexplained `401`.

Three properties worth knowing before relying on them:

- **Not revocable through the API.** There is no file to delete, so
  `DELETE /api/v1/tokens/bootstrap-<name>` returns `409` rather than pretending
  to succeed. Revoking means removing the entry from the environment, which needs
  a daemon restart — the variable is read once at startup. Where a fast revoke
  matters, mint a short-lived token instead.
- **They never expire.** Rotation is the deployment's job, not the token's.
- **They are listed** by `GET /api/v1/tokens`, so the listing stays a complete
  inventory of everything that can authenticate. `lastUsedAt` is tracked for them
  too — the only detection signal available for a credential that cannot be
  revoked here — but in memory, so it resets on restart: empty means "unused
  since this process started", not "never used".

Scope enforcement is identical to a minted token; declaring a credential in the
environment is not a way around scopes — nor around identity: a declaration may
not name a registered operator (see `username` above).

## A quick `curl` walkthrough

Mint a token with a cookie-authenticated `curl` — there is no token screen in
the SPA, so this (or a bootstrap token, below) is how one is created:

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
