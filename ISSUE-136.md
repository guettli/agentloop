## Goal
Replace absolute UTC timestamps in the Web UI with relative labels (e.g. `5 min ago`, `2 h ago`, `yesterday`) and reveal the exact UTC and the viewer's local time on hover. Issue [#129](https://github.com/guettli/agentloop/issues/129) parent.

## Current timestamps that need updating

Two render sites — both server-side Go templates:

- `internal/webui/templates/loop.html:48` — issues table "Latest run" cell. Currently `<span title="{{.LatestRunStart}}">{{.LatestRun}}</span>`, where `LatestRun` is the run directory name (e.g. `run-20260101T...`) and the tooltip is Go's default `time.Time` format.
- `internal/webui/templates/issue.html:40` — accordion header for each run. Currently `{{$run.Start.UTC.Format "2006-01-02 15:04:05 UTC"}}`.

Source fields: `IssueView.LatestRunStart` and `RunView.Start` in `internal/webui/data.go:46,64`. Both are `time.Time` already in UTC. No other timestamps are surfaced in the UI today (dashboard/lock blocks show no time).

## Approach

Render a semantic `<time datetime="…Z">label</time>` element. The label is server-rendered relative text; the `datetime` attribute holds the canonical ISO-8601 UTC; the `title` attribute (tooltip) holds both the human-readable UTC and the viewer's local time. Local time is filled in by a tiny inline script on page load, since the server cannot know the browser's timezone.

The existing 15 s htmx poll on `#issues` (`loop.html:13`) already refreshes the loop page's relative labels naturally. The issue detail page has no auto-refresh; a small client-side updater that walks `<time data-relative>` elements every 30 s keeps it fresh without server round-trips.

## Steps

1. **Add template helpers in `internal/webui/server.go`.** Register a `FuncMap` on the parsed templates with:
   - `relTime(t time.Time, now time.Time) string` — returns `just now`, `42 sec ago`, `5 min ago`, `2 h ago`, `yesterday`, `3 days ago`, `5 weeks ago`, etc. Buckets: <10 s → "just now"; <60 s → "Ns ago"; <60 min → "N min ago"; <24 h → "N h ago"; <48 h → "yesterday"; <30 days → "N days ago"; else fall back to `2006-01-02`. Symmetric "in N min" for future times (defensive — clock skew).
   - `utcStamp(t time.Time) string` — returns `2026-01-15 12:34:56 UTC` (the format we render today; reused inside the tooltip).
   - `isoStamp(t time.Time) string` — returns `t.UTC().Format(time.RFC3339)` for the `datetime` attribute.
   - Plumb `s.now()` into template data (already passed for issues; add to `RunView` rendering by including `Now time.Time` in `issuePage`). Alternatively wire `now` into the FuncMap via a closure built per-request (cleaner, avoids threading `now` into every template context).

2. **Add a shared partial `{{define "ago"}}…{{end}}`** in a small new template file `internal/webui/templates/_ago.html`. Body:
   ```html
   {{define "ago"}}<time datetime="{{isoStamp .T}}" data-relative="{{isoStamp .T}}" title="{{utcStamp .T}}">{{relTime .T .Now}}</time>{{end}}
   ```
   It takes a struct `{T time.Time; Now time.Time}`. Update `renderPage` and `handleLoopIssues` so `_ago.html` is included in every `ParseFS` glob (already covered by `templates/*.html`).

3. **Update `loop.html`.** Replace the latest-run cell with two lines: the run identifier on the first line (existing `.LatestRun`) and the relative time on the second line via `{{template "ago" (dict "T" .LatestRunStart "Now" $.Now)}}`. Add a `dict` helper to the FuncMap (small inline `func(kv ...any) map[string]any`) — Go templates don't ship one. Pass `Now` down by extending `loopPage` with `Now time.Time` (set in `handleLoop` and `handleLoopIssues` to `s.now()`).

4. **Update `issue.html`.** Replace `{{$run.Start.UTC.Format …}}` with `{{template "ago" (dict "T" $run.Start "Now" $.Now)}}`. Extend `issuePage` with `Now time.Time`, set in `handleIssue`.

5. **Add a tiny client script** in `templates/layout.html` (inline `<script>`, no CDN), reading all `<time[data-relative]>` on `DOMContentLoaded` and on htmx `htmx:afterSwap`:
   - Parse `datetime`, compute the viewer's local string via `toLocaleString()`, append it to the `title` attribute as `\nLocal: <local string>` so the tooltip shows both UTC and local.
   - Optionally re-compute relative text every 30 s by re-running the same bucket logic in JS (mirrors the Go function). Keep it ~20 lines; if it grows, drop the JS refresh and rely on htmx polls / page reloads. For the issue detail page (no poll), JS refresh is the only thing keeping it live, so include it.

6. **Tests in `internal/webui/server_test.go`.**
   - Unit-test `relTime` directly with a frozen `now` across each bucket boundary (5 s, 30 s, 59 min, 23 h, 47 h, 5 days, 40 days).
   - Extend `TestDashboardAfterLoginShowsLoops` (or add a sibling) to assert the loop page emits `<time datetime="2026-…Z"` and `title="…UTC"` rather than the raw `time.Time` string. Seed a `loop-data/demo/123.meta/run-…` directory with a known start time so `LatestRunStart` is non-zero, set `s.SetClock` to a fixed `now`, and assert the rendered relative label.
   - Same for `/loop/{name}/issue/{number}` covering the accordion header.

## Out of scope / non-goals

- Per-user timezone preference (we render UTC server-side and let the browser handle local time client-side).
- Live "tick the seconds" updates — 30 s refresh granularity is enough.
- Changing the `run-NNNNNNNN` directory-name label visible in the loop table; it stays as the identifier next to the relative time. (Issue #129 may further dedupe.)
- Touching the lock/dashboard blocks — they don't currently surface timestamps.

## Risk / verification

- Template rendering errors are silent in production today (logged only). The new tests close the gap by asserting concrete HTML strings.
- htmx `afterSwap` event name and the inline script must be checked against htmx 1.9.12 (already pinned in `layout.html:8`).
- No new dependencies. Pure stdlib `time` math on the server, ~20 lines of inline JS on the client.
