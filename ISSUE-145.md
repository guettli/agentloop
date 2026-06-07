Now I have enough context to write the plan.

## Goal

Add a color-coded status badge to each loop entry on `/` (dashboard) so the user can triage which loops need attention without clicking into each one. The badge shows a status color plus the count that drove that color.

## Status model

A loop's badge is computed by inspecting every `loop-data/<loop>/issues/NNNN.meta/` directory under the loop. Precedence (first matching wins):

| Color | Label | Condition | Count shown |
|-------|-------|-----------|-------------|
| **red** | `failing` | At least one issue's latest run completed with `Result.Success == false` (or `Result.Crashed == true`) within the last 24h | number of such issues |
| **blue** | `active` | At least one issue holds a live agent lock | number of live locks |
| **green** | `idle` | At least one run started within the last 24h, no recent failures | number of issues with a run in the last 24h |
| **grey** | `stale` | No run started in the last 7 days (or loop has no issue meta dirs at all) | days since last activity (or `—` if never) |

Tunables (24h, 7d) live as named constants in `internal/webui/data.go` so they're easy to adjust; not exposed via config in this PR. Precedence is red → blue → green → grey because the dashboard is a triage tool — failures matter most.

## Implementation

### 1. `internal/webui/data.go`

- Add a `LoopStatus` type:
  ```go
  type LoopStatus struct {
      Kind  string // "failing" | "active" | "idle" | "stale"
      Count int    // count that drove the color (or days-since for stale)
      // optional: Tooltip string for a hover summary
  }
  ```
- Extend `LoopView` with `Status LoopStatus`.
- Add a package-private helper `computeLoopStatus(loopName string, now time.Time) (LoopStatus, error)` that:
  - Iterates `NNNN.meta` dirs under `DataDir/<loopName>/issues/` (reuse `Issues` logic, or factor out a lighter walker that skips the rate-limit accounting and parsing of `prompt`).
  - For each issue, reads `agent.lock` (via `lock.Read` + `lock.Live`) and the latest run's `Result` (via `meta.LatestRunDir` + `agent.ReadResult`) plus its start time.
  - Aggregates the counts described above and returns the highest-precedence status.
- In `Data.Loops()`, after building each `LoopView`, call the helper and attach the result. Tolerate missing `loop-data/<loopName>/issues/` (treat as `stale`/no-activity).

Keep the helper cheap: one `ReadDir` per loop + a `stat` + small file reads per issue. The dashboard is already O(loops × issues) via the loop page; doing it once on `/` is fine and matches the doc-comment about per-tick recomputation.

### 2. `internal/webui/templates/dashboard.html`

Inside the `range .Loops` block, render the badge next to the existing right-hand "N prompt(s)" small text:

```html
<small>
  <span class="badge loop-badge loop-badge-{{.Status.Kind}}"
        title="{{.Status.Kind}} ({{.Status.Count}})">
    {{.Status.Kind}} · {{.Status.Count}}
  </span>
</small>
```

For `stale`, render the count as `Ns days` / `idle` when activity exists but is stale; for no-activity-ever, render `never`. Choose wording in the template, not in Go, so future tweaks don't touch the data layer.

### 3. `internal/webui/templates/layout.html`

Add the badge color CSS next to the existing `.lock-live` / `.run-success` rules — Bootstrap badge base plus four overrides:

```css
.loop-badge { font-weight: 600; }
.loop-badge-failing { background-color: #dc3545; color: #fff; }
.loop-badge-active  { background-color: #0d6efd; color: #fff; }
.loop-badge-idle    { background-color: #198754; color: #fff; }
.loop-badge-stale   { background-color: #6c757d; color: #fff; }
```

(Avoids relying on Bootstrap's `bg-*` utility class name lookups inside a Go template.)

### 4. Auto-refresh

The dashboard is currently static (no htmx). Out of scope for this PR — keep the page rendered server-side; the user refreshes manually like they already do. Mention in the PR description that polling can be added later mirroring the `/loop/<name>/issues` partial pattern, if wanted.

## Tests

In `internal/webui/server_test.go` (or a new `data_test.go`):

1. **Stale**: fresh tempdir loop with no `loop-data/<loop>/issues/` → `Status.Kind == "stale"`, count = 0.
2. **Active**: write a `NNNN.meta/agent.lock` for the current PID via `lock.Write` so `lock.Live` returns true → `active`, count = 1, and verify it wins over a stale failing run from yesterday.
3. **Failing**: create a run dir via `meta.New(...).CreateRun(now)` and write an `OutputFile` containing a JSON-RPC error → `failing`, count = 1.
4. **Idle**: create a run dir within 24h whose `OutputFile` parses to `Success=true` → `idle`, count = 1.
5. **Precedence**: a loop with both a failing latest run and a live lock on a different issue → `failing` wins (per the table above).
6. **Dashboard rendering**: extend `TestDashboardAfterLoginShowsLoops` (the test already issues a session out-of-band) to assert the badge HTML for at least one of the above states appears in the body.

Use `s.SetClock` to pin `now` for the 24h/7d boundaries.

## Out of scope

- Config knobs for the 24h/7d thresholds (constants for now; revisit if #129 asks for it).
- htmx auto-refresh of the dashboard.
- Aggregating status across loops into a global header indicator.
- Surfacing per-prompt or per-issue status on the dashboard (already on `/loop/<name>`).
