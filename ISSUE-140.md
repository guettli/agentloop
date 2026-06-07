## Goal

Make the loop dashboard's issues table sortable by clicking column headers, with an active-column/direction indicator, persisted in the browser so sort survives the 15s htmx re-poll and page reloads.

## Approach

Server-side sort driven by `?sort=&dir=` query params, with the active sort persisted in `localStorage` and replayed on each htmx poll via `hx-vals`. No new client-side framework — small inline JS only.

## Files to change

- `internal/webui/data.go` — add sort logic.
- `internal/webui/server.go` — parse + pass sort params; carry them through to the template.
- `internal/webui/templates/loop.html` — clickable `<th>` links, indicator glyphs, `hx-vals` on the polling container.
- `internal/webui/data_test.go` — unit tests for the sort function.
- `internal/webui/server_test.go` — handler test that `?sort=...&dir=...` reorders rows.
- `internal/webui/templates/layout.html` (or a small new asset) — tiny JS helper that stores chosen sort to `localStorage` per loop.

## Detailed changes

### 1. Sort model (`data.go`)

- Define a small enum of allowed sort keys: `number`, `prompt`, `lock`, `latest-run`, `result`, `rate-limit`. Anything else falls back to `number`.
- Define directions `asc` / `desc`; default direction is `asc` for `number`/`prompt` and `desc` for the rest (loud-on-top matches the issue's "newest first / failures on top / loudest first").
- Add `func SortIssues(issues []IssueView, sortBy, dir string)` that does a `sort.SliceStable` with the issue number as a stable tiebreaker. Comparator per field:
  - `number`: numeric.
  - `prompt`: case-insensitive string; empty sorts last regardless of direction.
  - `lock`: bucket order — live → stale → none — direction flips the bucket order.
  - `latest-run`: by `LatestRunStart` time; missing runs sort last regardless of direction.
  - `result`: bucket order — incomplete → success → none; direction flips.
  - `rate-limit`: by `RateLimitCount`.
- Leave `Issues()` itself unchanged; call `SortIssues` from the handlers.

### 2. Handlers (`server.go`)

- Add a helper `parseSort(r *http.Request) (sortBy, dir string)` that reads query params, validates, applies defaults.
- In both `handleLoop` (line 265) and `handleLoopIssues` (line 287), after `s.cfg.Data.Issues(...)`, call `SortIssues(issues, sortBy, dir)`.
- Extend `loopPage` with `SortBy string` and `SortDir string`, populate before render, so the template can render indicators and build header links.

### 3. Template (`loop.html`)

- Replace each `<th>` with a clickable element:
  ```
  <th><a href="?sort=latest-run&dir=desc"
         hx-get="/loop/{{$.Loop.Name}}/issues?sort=latest-run&dir=desc"
         hx-target="#issues" hx-swap="innerHTML"
         onclick="agSetSort('{{$.Loop.Name}}','latest-run','desc')">
       Latest run {{if eq $.SortBy "latest-run"}}{{if eq $.SortDir "desc"}}▼{{else}}▲{{end}}{{end}}
      </a></th>
  ```
  For the currently active column, swap the direction in `href`/`hx-get` so a second click toggles `asc` ↔ `desc`.
- Change the polling container to thread the sort through every poll:
  ```
  <div id="issues"
       hx-get="/loop/{{.Loop.Name}}/issues"
       hx-trigger="every 15s"
       hx-vals='js:agSortVals("{{.Loop.Name}}")'>
  ```
- Mark active header with a Bootstrap class (`fw-bold`/`text-primary`) plus the arrow glyph.

### 4. Tiny JS helper (in `layout.html` `<script>` block)

```js
function agSortVals(loop) {
  return {
    sort: localStorage.getItem('agSort:'+loop) || '',
    dir:  localStorage.getItem('agDir:'+loop)  || '',
  };
}
function agSetSort(loop, sort, dir) {
  localStorage.setItem('agSort:'+loop, sort);
  localStorage.setItem('agDir:'+loop, dir);
}
```

On full page load, the URL's `?sort=&dir=` already drives the initial render server-side; `agSetSort` ensures subsequent polls send the same values, so the table doesn't snap back at the 15s tick.

### 5. Tests

- `data_test.go`: table-driven cases asserting order for each `(sortBy, dir)` pair, including the empty/missing-value tiebreakers.
- `server_test.go`: existing test pattern for `handleLoopIssues` extended with `?sort=latest-run&dir=desc` and `?sort=rate-limit&dir=desc`, asserting row order in the rendered HTML.

## Out of scope

- No new dependency, no Alpine/Vue, no server-side persistence of per-user preference.
- No multi-column sort.
- No filter UI (only sort), per the issue.
