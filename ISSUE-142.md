## Goal

On the issue detail page (`GET /loop/{name}/issue/{number}`), show **Previous** / **Next** links matching the order of the loop's issues table, plus a "Issue X of Y" position indicator, plus `←` / `→` keyboard shortcuts.

## Ordering source of truth

`Data.Issues(loopName, now)` at `internal/webui/data.go:156` already returns issues sorted ascending by number — the same order rendered by `templates/loop.html`'s `issues-table`. We reuse that ordering. No new sort logic; no new config knob.

## Data layer — `internal/webui/data.go`

Add a lightweight helper that only needs directory names (avoids re-reading every issue's meta on every detail page load):

```go
// IssueNumbers returns the issue numbers for the loop in the same order as Issues().
func (d *Data) IssueNumbers(loopName string) ([]int, error)
```

Implementation: mirror `Issues()` lines 156–180 (ReadDir + `metaDirNumber` + `sort.Ints`) but stop before the per-issue `readIssue` loop. Then have `Issues()` call this helper to keep the ordering provably identical.

## Handler — `internal/webui/server.go`

Extend `issuePage` (line 257):

```go
type issuePage struct {
    Title, User, Flash, LoopName string
    Detail   *IssueDetail
    PrevNum  int   // 0 when none
    NextNum  int   // 0 when none
    Position int   // 1-based; 0 if current not in list
    Total    int
}
```

In `handleIssue` (line 314), after `s.cfg.Data.Issue(...)` succeeds, call `IssueNumbers(name)`, locate `n` in the slice, and fill `PrevNum`/`NextNum`/`Position`/`Total`. If `n` is not found (race with directory removal), leave all four zero — UI degrades gracefully.

No new route. Navigation uses existing `GET /loop/{name}/issue/{number}` URLs, so back/forward and bookmarks still work.

## Template — `internal/webui/templates/issue.html`

Insert a nav strip right after the breadcrumb (line 8), before the `<h1>`:

```html
<nav class="d-flex justify-content-between align-items-center mb-3" aria-label="Issue navigation">
  {{if .PrevNum}}
    <a id="prev-issue" class="btn btn-sm btn-outline-secondary"
       href="/loop/{{.LoopName}}/issue/{{.PrevNum}}"
       accesskey="p">&larr; Previous (#{{.PrevNum}})</a>
  {{else}}
    <span class="btn btn-sm btn-outline-secondary disabled">&larr; Previous</span>
  {{end}}

  {{if .Total}}<span class="text-muted small">Issue {{.Position}} of {{.Total}}</span>{{end}}

  {{if .NextNum}}
    <a id="next-issue" class="btn btn-sm btn-outline-secondary"
       href="/loop/{{.LoopName}}/issue/{{.NextNum}}"
       accesskey="n">Next (#{{.NextNum}}) &rarr;</a>
  {{else}}
    <span class="btn btn-sm btn-outline-secondary disabled">Next &rarr;</span>
  {{end}}
</nav>
```

`accesskey="p"`/`"n"` gives a free modifier-prefixed shortcut as a bonus.

## Keyboard shortcuts (← / →)

Add a tiny inline script at the bottom of `issue.html`'s `content` block:

```html
<script>
(function () {
  document.addEventListener('keydown', function (e) {
    if (e.altKey || e.ctrlKey || e.metaKey || e.shiftKey) return;
    var t = e.target;
    if (t && (t.tagName === 'INPUT' || t.tagName === 'TEXTAREA' || t.isContentEditable)) return;
    var sel = e.key === 'ArrowLeft' ? '#prev-issue' : e.key === 'ArrowRight' ? '#next-issue' : null;
    if (!sel) return;
    var a = document.querySelector(sel);
    if (a) { e.preventDefault(); window.location.assign(a.href); }
  });
})();
</script>
```

Reasons for inline + vanilla: matches the repo's existing pattern (no JS bundler, Bootstrap+HTMX from CDN, one tiny inline clipboard script in `layout.html:61`). Listener is scoped to the issue page because the script lives in the issue template's content block.

## Behavior at boundaries

- First issue → Previous disabled; ← key is a no-op.
- Last issue → Next disabled; → key is a no-op.
- Single-issue loop → both disabled, indicator shows "Issue 1 of 1".
- No wraparound. (Open question for reviewers: do you want wraparound? Default: no.)
- Current issue not in `IssueNumbers` (rare race) → whole nav hides since `.Total == 0`.

## Tests — `internal/webui/server_test.go`

Extend the existing test at line 300 (`/loop/demo/issue/42`) and add new cases asserting the response body:

1. With three issues `[10, 42, 99]`, requesting `/loop/demo/issue/42` contains:
   - `href="/loop/demo/issue/10"` and the text `Previous (#10)`
   - `href="/loop/demo/issue/99"` and the text `Next (#99)`
   - `Issue 2 of 3`
2. First issue (`#10`) — Previous button is disabled (no `<a id="prev-issue"`).
3. Last issue (`#99`) — Next button is disabled.
4. Single-issue loop — both disabled, "Issue 1 of 1" present.

Also add a small unit test for `IssueNumbers` confirming it returns the same ordering as `Issues()`.

## Out of scope

- Filtering / sort options on the table (still ascending-by-number only).
- Server-Sent Events or live re-fetch of the prev/next pair on the detail page; the page is already rendered server-side per navigation, and the 15s HTMX refresh only targets the table on the loop page.
- "Open in new tab" / middle-click is already covered because we use real `<a href>` elements.

## Files touched

- `internal/webui/data.go` — add `IssueNumbers`; have `Issues` reuse it.
- `internal/webui/server.go` — extend `issuePage`, populate in `handleIssue`.
- `internal/webui/templates/issue.html` — nav strip + keyboard script.
- `internal/webui/server_test.go` — new assertions and boundary cases.
