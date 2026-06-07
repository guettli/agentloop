## Goal

Add a search input and status-filter toggles above the per-loop issues table at `/loop/{name}` so users can narrow the visible rows live. Filtering happens client-side so it is instant and survives the 15s htmx poll.

## Status semantics

Defined once and used both for filter logic and for any badges added later. Computed per row from existing `IssueView` fields:

| Token | Condition |
| --- | --- |
| `running` | `HasLock && LockLive` |
| `locked` | `HasLock` (live **or** stale — running rows match both `running` and `locked`) |
| `done` | `Result != nil && Result.Success` |
| `failed` | `Result != nil && !Result.Success` |

A row may belong to several tokens (e.g. a stale lock on a failed run is `locked + failed`). Toggles combine with OR: selecting `running` and `failed` shows rows that are either. With no toggle active, no status filter is applied.

## Template changes — `internal/webui/templates/loop.html`

1. **Move the filter controls outside `#issues`.** They must survive the htmx `outerHTML`-equivalent swap. New block sits between the `<h2>` and the polling div:

   ```html
   <form id="issues-filter" class="row g-2 mb-2" onsubmit="return false">
     <div class="col-md-5">
       <input type="search" id="issues-search" class="form-control form-control-sm"
              placeholder="Filter by # or prompt…" autocomplete="off">
     </div>
     <div class="col-md-auto btn-group btn-group-sm" role="group" aria-label="Status filters">
       <input type="checkbox" class="btn-check" id="f-running" data-status="running">
       <label class="btn btn-outline-danger" for="f-running">running</label>

       <input type="checkbox" class="btn-check" id="f-failed"  data-status="failed">
       <label class="btn btn-outline-warning" for="f-failed">failed</label>

       <input type="checkbox" class="btn-check" id="f-done"    data-status="done">
       <label class="btn btn-outline-success" for="f-done">done</label>

       <input type="checkbox" class="btn-check" id="f-locked"  data-status="locked">
       <label class="btn btn-outline-secondary" for="f-locked">locked</label>
     </div>
     <div class="col-md-auto ms-auto">
       <span id="issues-count" class="text-muted small"></span>
       <button type="button" id="issues-clear" class="btn btn-sm btn-link">Clear</button>
     </div>
   </form>
   ```

2. **Annotate each `<tr>`** in the `issues-table` template so the JS can match without re-parsing cells:

   ```html
   <tr data-number="{{.Number}}"
       data-prompt="{{.Prompt}}"
       data-status="{{template "issue-status-tokens" .}}">
   ```

3. **Add a tiny named template** at the bottom of `loop.html` that emits the space-separated status tokens. Keeping the truth in Go-template logic (not JS) so server tests can assert it:

   ```html
   {{define "issue-status-tokens"}}
   {{- if and .HasLock .LockLive}}running {{end -}}
   {{- if .HasLock}}locked {{end -}}
   {{- if .Result}}{{if .Result.Success}}done{{else}}failed{{end}}{{end -}}
   {{end}}
   ```

4. **Empty-match row** rendered hidden so JS can reveal it when the filter zeroes out:

   ```html
   <tr id="issues-no-match" hidden><td colspan="6" class="text-muted text-center">No issues match filter.</td></tr>
   ```

## Filter script — inline `<script>` in `loop.html`

Pure vanilla JS, no new deps. Single function `applyIssueFilters()`:

- Read `#issues-search` value (`q`, lowercased, trimmed).
- Collect active status tokens from checked `.btn-check[data-status]`.
- For each `tbody tr[data-number]`:
  - text match: `q` is empty, or `data-number` contains `q`, or `data-prompt` lowercased contains `q`.
  - status match: no toggles active, or `data-status.split(/\s+/)` shares ≥1 token with active set.
  - Toggle `hidden` attribute accordingly.
- Update `#issues-count` text (`"N of M"`).
- Show `#issues-no-match` iff visible count is 0 and total > 0.

Hooks:

- `input` on the search box (live as you type), `change` on each `.btn-check`, `click` on `#issues-clear` (resets fields then re-applies).
- After every htmx swap of `#issues`, re-run: `document.body.addEventListener('htmx:afterSwap', e => { if (e.detail.target.id === 'issues') applyIssueFilters(); });`
- On initial load, parse `location.search` for `?q=`, `?status=running,failed` and pre-populate the controls so links are shareable.
- On any change, `history.replaceState` the query string so reload/back works without remounting htmx.

## Test — `internal/webui/server_test.go`

Add one HTTP test asserting the partial render contains the new structure. Cheap to write and locks in the data attributes the JS depends on:

- Build a fake `Data` with one issue that has a live lock + failed result, fetch `GET /loop/foo/issues`, assert the response body contains `data-status="running locked failed"` (or whatever order the template emits) and `data-number="42"`.
- A second issue with a successful result and no lock asserts `data-status="done"`.

No new Go production code is required — only template + JS. The `IssueView` fields already supply everything the tokens need.

## Out of scope

- Server-side filtering / pagination. The dataset is bounded (hundreds, per the issue) and client-side is instant. Revisit only if a real loop pushes past a few thousand rows.
- Persisting filter state per-user on the server.
- Sorting controls — separate request, not implied by this issue.
