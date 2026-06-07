Now I have enough to write a tight plan.

# Plan: Web UI for approving pending passkey registrations

## Goal
Let any already-approved user approve or reject pending passkey registrations from the browser, eliminating the out-of-band `agentloop passkey approve <name>` step. Authorization model: **any approved user is an operator**. This matches the existing trust model (operators already share CLI access to the data dir) and keeps the change small; a designated-operator role can be layered on later if `#129` calls for it.

## Scope
- New admin page at `GET /admin/passkeys` listing pending registrations + already-approved users.
- New JSON endpoints `POST /admin/passkeys/approve` and `POST /admin/passkeys/reject` taking `{username}`; htmx-driven so each row updates in place.
- Dashboard banner + nav link surfacing the pending count so operators notice without polling for it.
- Update the registration success message to say "an existing operator can approve it from the UI" instead of pointing only at the CLI.
- Tests covering: auth gating, list rendering, approve happy path, reject happy path, idempotent 404 when the username is gone, and self-rejection guard (see below).

Out of scope (call out, do not build): deleting approved users from the UI (CLI-only per `passkey.go:194`), a separate operator role, email/webhook notification of new registrations, audit log.

## Implementation steps

### 1. Backend: handlers in `internal/webui/server.go`
- Register three new routes inside `routes()` (server.go:147), all behind `requireAuth`:
  - `GET /admin/passkeys` → `handleAdminPasskeys`
  - `POST /admin/passkeys/approve` → `handleAdminPasskeyApprove`
  - `POST /admin/passkeys/reject` → `handleAdminPasskeyReject`
- `handleAdminPasskeys`: call `s.cfg.Store.ListPending()` and `ListUsers()`, render new `admin_passkeys.html` template through `renderPage`. Page struct carries `Pending []*store.Pending`, `Users []*store.User`, and `Self string` (the current username).
- Approve/reject handlers:
  - Parse form value `username` (htmx posts form-encoded by default). Validate via `store.ValidateUsername`.
  - **Self-rejection guard**: if `username == currentUser`, return 400. Avoid an operator accidentally bricking their own session — irrelevant for approve (you cannot have a pending entry under your own approved name; `store.SavePending` already blocks it at `store.go:234`), but applies to reject in case the same operator just registered a second device.
  - Approve: call `s.cfg.Store.Approve(username)`. Map `fs.ErrNotExist` → 404.
  - Reject: call `s.cfg.Store.RejectPending(username)`. Map `fs.ErrNotExist` → 404.
  - On success, re-render the pending-table partial (`{{define "pending-table"}}` inside `admin_passkeys.html`) so htmx swaps the table in place. Cap response to the partial, not the whole page.
- Add a `pendingCount` helper used by the dashboard handler (`handleDashboard`, server.go:221) to populate a new `PendingCount int` field on `dashboardPage`. Surfacing the count avoids a second round-trip from the dashboard.

### 2. Template: `internal/webui/templates/admin_passkeys.html`
- Bootstrap card with two sections: "Pending registrations" and "Approved users".
- Pending rows show: username, display name, remote address, `created` (formatted UTC), and two buttons:
  - Approve: `<button hx-post="/admin/passkeys/approve" hx-vals='{"username":"…"}' hx-target="#pending-table" hx-swap="outerHTML" hx-confirm="Approve {{.User.Name}}?">`
  - Reject: same shape, points at `/admin/passkeys/reject`, red styling, confirm text "Reject and delete the registration request from {{.User.Name}}?".
- Approved-user rows are read-only (no UI for delete — that's the CLI's job).
- Wrap the pending list inside `{{define "pending-table"}}…{{end}}` so the partial can be re-rendered by htmx.
- Empty state for pending: friendly "No pending registrations" message.

### 3. Navbar/dashboard hooks
- `internal/webui/templates/layout.html`: add an `Admin` dropdown / link (visible only when `.User` is set) pointing at `/admin/passkeys`. Show a badge with the pending count when > 0. To keep `layout.html` data-shape-clean, add a `pendingCount` template func registered in `New()` (alongside `build`) that reads the store; it returns 0 on error so a transient I/O issue does not break rendering.
- `dashboard.html`: if `PendingCount > 0`, render an info alert: "N passkey registration(s) awaiting your approval — [Review](…)". This is the primary callout; the navbar badge is the persistent reminder.

### 4. Update register success message
- `internal/webui/templates/register.html` line 83: change the success copy from "Ask the operator to approve it: `agentloop passkey approve …`" to "Your passkey is pending. An existing operator can approve it from the UI under Admin → Passkeys, or via `agentloop passkey approve <username>`." Keep both paths documented; not all instances have an approved user yet (bootstrap case).

### 5. Tests (`internal/webui/server_test.go`)
Add:
- `TestAdminPasskeysRequiresAuth`: unauthenticated `GET /admin/passkeys` → 303 to `/login`.
- `TestAdminPasskeysListsPending`: seed two pending entries via `Store.SavePending`, sign in, assert both usernames + remote addrs render.
- `TestAdminPasskeyApprovePromotes`: seed one pending, POST approve, assert 200 + partial body, then assert `Store.GetUser` finds the new user and `GetPending` returns false.
- `TestAdminPasskeyRejectRemoves`: same shape with reject; assert pending file gone and user not created.
- `TestAdminPasskeyApprove404OnMissing`: POST approve for nonexistent name → 404.
- `TestAdminPasskeyRejectRejectsSelf`: POST reject with `username == current session user` → 400.
- `TestDashboardShowsPendingCount`: seed pending, GET `/`, assert alert text + nav badge.
- `TestRegisterPageMentionsUIApproval`: assert the new copy on `/register`.

## Decisions worth flagging
- **Authorization == "any approved user"**: simplest model that matches today's CLI trust. If `#129` later introduces an explicit operator role, the gate becomes a one-line check in the three handlers.
- **CSRF**: the existing POST endpoints (`/logout`, `/auth/*`) don't have CSRF tokens either. Adding tokens here only would be inconsistent; treat CSRF as a separate, project-wide follow-up issue rather than scope-creeping it into this PR.
- **No "bulk approve" button** in v1 — pending lists are expected to be 1–5 entries during onboarding. Revisit if telemetry shows otherwise.
- **Partial re-rendering** (htmx outerHTML swap) instead of full page reload keeps the page snappy and matches the existing `loop.html` pattern at `loop.html:13`.

## Files touched
- `internal/webui/server.go` — 3 new handlers, 1 new route block, `pendingCount` helper, dashboard field plumbing.
- `internal/webui/templates/admin_passkeys.html` — new.
- `internal/webui/templates/layout.html` — admin nav link + badge.
- `internal/webui/templates/dashboard.html` — pending-count alert.
- `internal/webui/templates/register.html` — updated success copy.
- `internal/webui/server_test.go` — new tests listed above.

No changes to `passkey.go`, `store/store.go`, or the CLI — the store already has every primitive the UI needs.
