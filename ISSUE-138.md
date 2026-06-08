## Goal

Make `/loop/{name}/issue/{number}` self-refresh the same way `/loop/{name}` does today (htmx `every 15s` poll), so an in-flight run's lock state, run list, and latest result update without a manual reload.

## Approach

Mirror the existing loop-page pattern (`internal/webui/server.go:150` + `internal/webui/templates/loop.html:13`):
1. Carve out the dynamic part of `issue.html` into a named partial template.
2. Add a partial-only handler + route that renders the same template fragment.
3. Wrap the dynamic block in a `<div hx-get="…" hx-trigger="every 15s">`.

## Changes

### 1. `internal/webui/templates/issue.html`

- Wrap the dynamic content (the `<dl>` body for Prompt/Lock/Rate limit and the entire Runs section) in a polling container:
  ```html
  <div id="issue-detail"
       hx-get="/loop/{{.LoopName}}/issue/{{.Detail.Number}}/partial"
       hx-trigger="every 15s">
    {{template "issue-detail" .}}
  </div>
  ```
- Keep the breadcrumb, page `<h1>`, and Bootstrap accordion `<script>` tag *outside* the polled div so they are not re-injected on every tick.
- Define a new `{{define "issue-detail"}}…{{end}}` block containing the `<dl>` + the runs accordion. The `issuePage` struct already carries everything the partial needs (`LoopName`, `Detail`), so the partial can reuse the page data shape — no new template data type.

### 2. `internal/webui/server.go`

- Register a new route alongside the existing issue handler (after `server.go:151`):
  ```go
  s.mux.HandleFunc("GET /loop/{name}/issue/{number}/partial", s.requireAuth(s.handleIssuePartial))
  ```
- Add `handleIssuePartial`, modeled on `handleLoopIssues` (`server.go:288`): resolve loop+number, call `s.cfg.Data.Issue(name, n, s.now())`, clone the template set, and `ExecuteTemplate(w, "issue-detail", issuePage{LoopName: name, Detail: detail})`. Return 404 on missing loop/issue and 500 on render error, matching the loop partial's behavior.

### 3. Accordion-state UX note

The current template opens the newest run by default (`{{if not $i}}show{{end}}` at `issue.html:53`). A 15 s swap will reset any older run the user expanded. Two options:

- **A (recommended, simplest, matches loop page):** accept the reset. Document with a one-line `<!-- -->` comment? Skip — no comment needed.
- **B (defer to a follow-up):** add `hx-preserve` per accordion item or switch to idiomorph swap. Out of scope for this issue.

Going with A: keeps the change minimal and parallel to the loop-page poll.

### 4. Tests in `internal/webui/server_test.go`

Add `TestIssuePartial` mirroring `TestLoopPartial` (`server_test.go:217`):
- Create `<dataDir>/demo/issues/42.meta`.
- GET `/loop/demo/issue/42/partial` with a valid session cookie.
- Assert `200`, non-empty `Content-Type`, body contains a runs-section marker (e.g. `"Runs"` heading or the empty-state `"No runs recorded yet"`), and that it does **not** contain the breadcrumb `"Dashboard"` (proving it's a partial, not the full layout).

Also extend `TestIssueEmptyStateNoRuns` (`server_test.go:288`) with a one-line check that the full page now contains `hx-get="/loop/demo/issue/42/partial"` and `hx-trigger="every 15s"`, so the wiring stays connected.

## Non-goals

- No conditional/adaptive poll cadence (no "stop polling once the run finishes"). The loop page polls unconditionally; consistency wins.
- No client-side accordion-state preservation across swaps. Note in commit/PR body that this is a known minor UX trade-off; revisit only if it becomes annoying.
- No changes to `Data.Issue` or the underlying meta store — it's already recomputed on every call (see `data.go:79`).

## Verification

- `go test ./internal/webui/...` passes (new partial test + updated empty-state test).
- Manual: run a loop, open the detail page of an in-flight issue, watch the lock badge flip from "live" to "—" and a new run row appear within ~15 s without reloading.
