## Scope

This is the umbrella tracking issue for the htmx → Svelte 5 SPA + OpenAPI `v1` rewrite. No code lands here directly; the work is split across sub-issues **#255 → #262**. This plan locks in cross-cutting choices, defines the umbrella-level acceptance bar, and sequences the rollout so the binary keeps building at every step.

## Cross-cutting decisions to lock before #255 starts

These must be answered once, in this issue, so the sub-issues don't relitigate them:

1. **Toolchain pins** (write into `AGENTS.md` + `package.json` once #260 lands, but decide now):
   - Svelte `5.x` (runes), Vite `5.x`, TypeScript `5.x`, pnpm (already in repo per `pnpm-lock.yaml`).
   - Codegen: `oapi-codegen` (Go server types + `ServerInterface`), `openapi-typescript` (TS types) + `openapi-fetch` (typed client). Both pinned and run via `go generate ./...` + a `pnpm` script.
   - Spec format: OpenAPI **3.1**, single root file `api/openapi.yaml`, no `$ref` to remote URLs.
2. **Versioning rule**: path-based `/api/v1`. `v1` is frozen at the moment of the #258 publish (API tokens + docs). After that, additive only — breaking changes go to `/api/v2`. CI drift check enforces this by failing on incompatible spec diffs (use `oasdiff` in a check).
3. **Auth model on the wire**:
   - Browser SPA → existing same-origin session cookie (WebAuthn unchanged from `passkey.go`).
   - Programmatic → `Authorization: Bearer <token>`. Tokens are opaque, stored hashed, scoped per-user, revocable. Issued via the admin surface (#258).
   - All `/api/v1/*` responses are JSON; 401 returns `{error: "unauthorized"}` — never an HTML redirect. The SPA owns route-to-login.
4. **SSE contract** (#259): one stream `/api/v1/events`, server-sent `event:` types declared in the spec as an enum, payloads schema-checked. Heartbeat every 15s. Reconnect with `Last-Event-ID`. No WebSocket.
5. **Removal scope for #255**: delete `internal/webui/templates/`, all htmx handlers, `_ago.html` and friends; keep `internal/webui/store/` and the data layer (`data.go`, `tail.go`) since they'll back the JSON handlers in #257. The binary serves only `/auth/...` + a stub `/api/v1/healthz` between #255 landing and #257 landing.
6. **Embed boundary**: a single `internal/webui/spa/embed.go` with `//go:embed dist` — the Vite build output is checked in *only* on release tags, not on every commit; CI builds it. (Decide explicitly in #260 — recommend: not committed, built in CI/Docker.)

## Sequencing and acceptance per sub-issue

The ordering in the issue is correct. Umbrella-level acceptance for each:

| # | Acceptance gate the umbrella enforces |
|---|---|
| #255 | `internal/webui/templates/` gone; binary still boots; `/auth/*` still works; `/api/v1/healthz` returns 200 JSON. No htmx string remains in the repo (grep check in CI). |
| #256 | `api/openapi.yaml` exists; `go generate ./...` produces `internal/api/v1/gen_*.go`; `pnpm run gen:api` produces `web/src/lib/api/`; CI fails if either is stale. Spec validates with `redocly lint`. |
| #257 | Every operation in the spec is implemented; the generated `ServerInterface` is satisfied (compile-enforced); table-tested against the spec. Read endpoints back the current dashboard/issue/run/loop views. Action endpoints cover what the templates' POST handlers did. |
| #258 | Token CRUD endpoints + admin page (later in #261, but backend ready); `/api/v1/docs` serves Redoc against the embedded spec; `/api/v1/openapi.yaml` + `.json` published. Bearer auth middleware applied to all `/api/v1/*` except `healthz` + `docs` + `openapi.*`. |
| #259 | One SSE endpoint; events declared in spec; emitter wired into loop/issue/run/lock change sites; reconnect-with-`Last-Event-ID` works; documented in spec. |
| #260 | `web/` Vite project; `pnpm build` produces `dist/`; Go binary embeds it; SPA-fallback to `index.html` for non-`/api`, non-`/auth` paths; Dockerfile multi-stage (node build → go build); CI runs `pnpm typecheck` + `pnpm lint` + `pnpm build`. |
| #261 | Page parity with the deleted templates (dashboard, issue, loop, run, login, register, admin/passkeys) **plus** live updates via the SSE store. No `fetch()` call that isn't routed through the generated client. |
| #262 | Cutover note in `README.md` + `AGENTS.md`; supersedes-list (#138, #140, #142, #147, #220 web-ui half) closed with link to the implementing commit; release notes drafted. |

## Risks and how each is handled

- **SSE behind reverse proxies**: documented requirement (`X-Accel-Buffering: no`, no response buffering); heartbeat keeps idle connections alive. Tested in #259.
- **Codegen drift**: a single CI job runs both generators and `git diff --exit-code`. If anyone edits the generated files or forgets to regenerate, build fails.
- **API surface churn during build-out**: `v1` is *not* frozen until #258 publishes docs. Between #256 and #258 the spec is mutable; the freeze is the gate to merging #258.
- **Single-binary deploy preservation**: enforced by #260's Docker stage — release artifact is unchanged in shape (one image, one binary). Add a CI assertion that `docker run …--help` exits 0 from the built image.
- **Login/register UX gap during #255 → #261**: between htmx removal and SPA login page, `/auth/*` JSON endpoints are unusable from a browser. Document this in #255 — the dev workflow during the gap is `curl` + `pnpm dev` once #260 lands. No user-facing release happens in this window.

## Umbrella "done" definition

- All eight sub-issues closed.
- `api/openapi.yaml` is the only place an endpoint is declared; both Go and TS code are generated from it; CI enforces this.
- A fresh `docker build` produces one image that serves the Svelte SPA + `/api/v1` + `/auth` + `/api/v1/events` + `/api/v1/docs`.
- The five superseded issues are closed with cross-links.
- `AGENTS.md` documents: how to edit the spec, regenerate code, run the SPA in dev (`pnpm dev` with `vite` proxy to the Go binary), and add a new endpoint.

## Open questions for the issue thread

1. **Should the built `dist/` be committed?** Recommend no (CI builds it, smaller diffs, no merge conflicts on bundles). Confirm before #260.
2. **Token scopes** — single global scope per token, or per-resource (read/write/admin)? Recommend single scope at `v1`, extend in `v2`. Confirm before #258.
3. **SSE vs WebSocket** — sticking with SSE per the issue text; flag if anyone wants to revisit before #259.
4. **`oapi-codegen` vs `ogen`** — both are viable; recommend `oapi-codegen` (more mature, simpler stdlib output). Confirm before #256.
