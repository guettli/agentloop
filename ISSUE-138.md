## Goal

Make `/loop/{name}/issue/{number}` self-refresh the same way `/loop/{name}` does today (htmx `every 15s` poll), so an in-flight run's lock state, run list, and latest result update without a manual reload.

## Context: Svelte migration on the horizon

Per maintainer feedback, the Web UI will move to Svelte in the future. That makes this change deliberately small and unambitious: copy the existing htmx pattern from `loop.html` verbatim, no new abstractions, no template-layout refactor. When the Svelte rewrite lands it will replace `loop.html` and `issue.html` together — the goal here is just to remove a current pain point with the minimum amount of code that will later get thrown away.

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
- Define a new `{{define "issue-detail"}}…{{end}}` block containing the `<dl>` + the runs accordion. The `issuePage` struct already carries everything the partial needs (`LoopName`, `Detail`), so the partial reuses the page data shape — no new template data type.

### 2. `internal/webui/server.go`

- Register a new route alongside the existing issue handler (after `server.go:151`):
  ```go
  s.mux.HandleFunc("GET /loop/{name}/issue/{number}/partial", s.requireAuth(s.handleIssuePartial))
  ```
- Add `handleIssuePartial`, modeled directly on `handleLoopIssues` (`server.go:288`): resolve loop+number, call `s.cfg.Data.Issue(name, n, s.now())`, clone the template set, and `ExecuteTemplate(w, "issue-detail", issuePage{LoopName: name, Detail: detail})`. Return 404 on missing loop/issue and 500 on render error, matching the loop partial's behavior.

### 3. Accordion-state UX trade-off — accept it

The current template opens the newest run by default (`{{if not $i}}show{{end}}` at `issue.html:53`). A 15 s swap will reset any older run the user expanded. We accept this:
- It matches how the loop-page poll behaves (full table replacement).
- The Svelte rewrite will solve fine-grained state preservation properly with reactive components — no point inventing a half-measure (per-item `hx-preserve`, idiomorph swap) for code we'll discard.

### 4. Tests in `internal/webui/server_test.go`

Add `TestIssuePartial` mirroring `TestLoopPartial` (`server_test.go:217`):
- Create `<dataDir>/demo/issues/42.meta`.
- GET `/loop/demo/issue/42/partial` with a valid session cookie.
- Assert `200`, non-empty `Content-Type`, body contains a runs-section marker (e.g. `"Runs"` heading or the empty-state `"No runs recorded yet"`), and that it does **not** contain the breadcrumb `"Dashboard"` (proving it's a partial, not the full layout).

Also extend `TestIssueEmptyStateNoRuns` (`server_test.go:288`) with a one-line check that the full page now contains `hx-get="/loop/demo/issue/42/partial"` and `hx-trigger="every 15s"`, so the wiring stays connected.

## Non-goals

- No conditional/adaptive poll cadence (no "stop polling once the run finishes"). The loop page polls unconditionally; consistency wins and the Svelte rewrite can do this properly later.
- No client-side accordion-state preservation across swaps (see §3).
- No changes to `Data.Issue` or the underlying meta store — it's already recomputed on every call (see `data.go:79`).
- No template-system refactor or shared-layout cleanup in anticipation of Svelte — leave the htmx code as-is until the rewrite replaces it wholesale.

## Verification

- `go test ./internal/webui/...` passes (new partial test + updated empty-state test).
- Manual: run a loop, open the detail page of an in-flight issue, watch the lock badge flip from "live" to "—" and a new run row appear within ~15 s without reloading.
