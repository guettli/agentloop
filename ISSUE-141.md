## Goal
Cap the number of run accordion items rendered initially on `GET /loop/{name}/issue/{number}` so the page paints quickly even for issues with dozens of retries. Older runs stay accessible via a one-click "Show older runs" button that lazy-loads them.

## UX
- The page renders the **5 most recent** runs (constant `DefaultRunPageSize = 5` in `internal/webui/data.go`). The first item stays expanded; the others stay collapsed — same behavior as today.
- If `TotalRuns > DefaultRunPageSize`, render a button below the accordion:
  > `Show older runs (N more)`
  using htmx — `hx-get="/loop/{name}/issue/{number}/runs?offset=5&limit=20"`, `hx-target` pointing at a sibling `<div id="older-runs">`, `hx-swap="beforeend"`, `hx-swap-oob="true"` to remove the button after the last batch.
- Each "Show older runs" click appends another batch of up to 20 (constant `RunPageSize = 20`). The button updates its remaining count or removes itself when no more runs are left.
- No JS beyond htmx (already in the layout) and Bootstrap (already loaded for the accordion).

## Data layer changes (`internal/webui/data.go`)

1. Extend `IssueDetail`:
   ```go
   type IssueDetail struct {
       IssueView
       Runs       []RunView // bounded to at most DefaultRunPageSize
       TotalRuns  int       // unbounded count, used to drive the "show older" button
   }
   ```
2. Change `Data.Issue` (currently reads `agent.ReadResult` for every run) to:
   - List all run starts as today, sort newest-first.
   - Set `TotalRuns = len(starts)`.
   - Only iterate and `agent.ReadResult` over the first `DefaultRunPageSize` entries.
3. Add a new method:
   ```go
   func (d *Data) IssueRuns(loopName string, number, offset, limit int) ([]RunView, int, error)
   ```
   Returns the requested slice (sorted newest-first to match) plus the total count, so the partial can decide whether to keep the "Show older" button.
4. Add the two constants (`DefaultRunPageSize = 5`, `MaxRunPageSize = 50`) at package scope. Clamp `limit` server-side to `MaxRunPageSize` to keep one bad query from reading every run dir.

## Server changes (`internal/webui/server.go`)

1. Register a new route in `routes()`:
   ```go
   s.mux.HandleFunc("GET /loop/{name}/issue/{number}/runs", s.requireAuth(s.handleIssueRuns))
   ```
2. Implement `handleIssueRuns`:
   - Parse `name`, `number`, plus `offset` and `limit` query params (defaults: `offset=0`, `limit=20`; reject negatives, clamp limit at `MaxRunPageSize`).
   - Call `Data.IssueRuns`.
   - Render a new `"runs-batch"` partial defined in `issue.html` that emits the next set of `<div class="accordion-item">` blocks **and** (out-of-band via `hx-swap-oob`) an updated/removed `#show-older-runs` button. Use the same template-clone pattern `handleLoopIssues` uses.
3. Plumb `TotalRuns` and the loop+issue identifiers into the `issuePage` struct so the template can construct the button URL.

## Template changes (`internal/webui/templates/issue.html`)

1. Move the per-run accordion item markup into a `{{define "run-item"}}` block parameterised by `(run, index, isFirst)`. The current `{{range $i, $run := .Detail.Runs}}` loop calls into it.
2. After the closing `</div>` of `#runs`, add:
   ```html
   <div id="older-runs"></div>
   {{if gt .Detail.TotalRuns (len .Detail.Runs)}}
     {{template "show-older-button" .}}
   {{end}}
   ```
3. Define `{{define "show-older-button"}}` rendering a Bootstrap-styled `<button>` with:
   - `id="show-older-runs"`
   - `hx-get="/loop/{{.LoopName}}/issue/{{.Detail.Number}}/runs?offset={{len .Detail.Runs}}&limit=20"`
   - `hx-target="#older-runs"`, `hx-swap="beforeend"`
   - Label `Show older runs ({{sub .Detail.TotalRuns (len .Detail.Runs)}} more)` — register a `sub` template func in `server.go` next to `build`.
4. Define `{{define "runs-batch"}}` for the partial response: a series of `{{template "run-item" …}}` calls, followed by an OOB-swapped `<button id="show-older-runs" hx-swap-oob="outerHTML">…</button>` when more remain, or `<span id="show-older-runs" hx-swap-oob="outerHTML"></span>` (empty replacement) when none do.
5. The `<script>` tag that pulls in Bootstrap JS stays where it is so accordion toggles keep working for both initial and lazily-loaded items. htmx executes scripts in swapped fragments by default, but we don't add any new scripts — Bootstrap's data-API auto-binds via event delegation.

## Tests (`internal/webui/server_test.go`)

Add three tests using the existing `newTestServer` helper:

1. `TestIssuePageBoundsRuns` — create 12 run dirs under a meta dir (each with a small `result.json` so `agent.ReadResult` succeeds), assert the rendered body contains exactly 5 `accordion-item` blocks and a `Show older runs (7 more)` button.
2. `TestIssuePageNoOlderButtonWhenSmall` — create 3 runs, assert the button is absent.
3. `TestIssueRunsPartial` — create 12 runs, call `GET /loop/demo/issue/42/runs?offset=5&limit=20`, assert 7 accordion items in the body and the OOB-swapped empty `#show-older-runs` replacement is included so the button is removed.

To create run dirs in the test, reuse `meta.Store.CreateRun` (already used elsewhere) so timestamps align with `runDirName`.

## Out of scope
- Pagination of the issues table on the loop page (separate concern in #129).
- Changing the "first run is auto-expanded" behavior.
- Persisting "show all" preference across reloads.
- Search/filter across runs.
