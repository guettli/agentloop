## Goal

Add a colored summary strip to the dashboard and a per-loop summary header so a glance answers "what is happening right now?". Aggregate across all loops; show the same buckets per loop.

## Buckets (all derivable from current on-disk state)

For each issue meta dir we already compute `IssueView` via `Data.readIssue` (`internal/webui/data.go:227`). Classify each issue into exactly one current bucket and additionally tally one historical bucket.

| Bucket | Disk signal |
| --- | --- |
| **Running** | `HasLock && LockLive` |
| **Stale lock** | `HasLock && !LockLive` (process gone with lock held) |
| **Awaiting CI** | latest run `Result.Success == true` AND the loop's prompt for this issue defines a `CIGateLabel` AND `sessionKey` is still present in the meta store (the runner clears it only on CI-pass cleanup). Comment the inference. |
| **Failed (24h)** | latest `Result != nil` and (`!Result.Success` or `Result.Crashed`) and `LatestRunStart >= now - 24h`. Counted in addition to the current bucket so a still-locked failure is not double-counted as "running". |
| **Done** | latest `Result.Success == true` and not in Awaiting-CI bucket (lifetime — matches the issue's "47 done" framing). |
| **Idle / no run** | catch-all for issues with no runs yet or whose only run is older than 24h with no current activity (not shown as a metric but used for the total). |

`Total` is the number of `NNNN.meta` directories under `loop-data/<loop>/issues`.

The prompt → CIGateLabel lookup needs the active prompt per issue. We already store `promptKey` in the meta store (see `internal/loop/loop.go:766`); read it inside `readIssue` and resolve against `cfg.Prompts[name].CIGateLabel`.

## Data-layer changes — `internal/webui/data.go`

1. Add `IssueView.PromptName string` and populate it from `store.Get(promptKey)` in `readIssue`. (`promptKey` already exists as an unexported const in `internal/loop`; either re-export it as `meta.PromptKey` or define the literal `"prompt"` in webui — pick the export to avoid magic strings.)
2. New type:
   ```go
   type SummaryView struct {
       Total, Running, AwaitingCI, Failed24h, Done, StaleLocks, NeedsSupervisor int
   }
   ```
   `NeedsSupervisor` comes from counting issues whose `Result.Crashed` is true or `Result.ErrorKind != ""` within 24h — same source as `Failed24h` for now; included so the badge can call them out separately later. Drop if it doesn't pay its weight; pick exactly the four the issue lists plus stale-locks if we want red.
3. New method `Data.Summaries(now time.Time) (perLoop map[string]SummaryView, total SummaryView, err error)` that walks each loop once. Single pass so dashboard render is one `Loops()` + one `Summaries()` call.
4. Classification helper `classify(v IssueView, cigate string, now time.Time) (current, ageBucket)` — pure function so it gets unit tests without disk setup.

Keep the read-only contract from `data.go:1` intact — no tracker calls.

## HTTP / template changes

- `handleDashboard` (`internal/webui/server.go:179`): call `Summaries`, pass `Total SummaryView` and `PerLoop map[string]SummaryView` into `dashboardPage`.
- `handleLoop` (`internal/webui/server.go:223`): same `Summaries` call, slice the one entry for this loop, pass into `loopPage` so the partial refresh also includes it. Move the summary into the htmx partial so 15s polling refreshes it.
- `templates/dashboard.html`: above the loops list, render a Bootstrap card with a flex row of badges. Wrap in a `summary-strip-<state>` CSS class chosen from these rules, top-to-bottom:
  - `red` if `Failed24h > 0 || StaleLocks > 0`
  - `amber` if `AwaitingCI > 0 || Running > 0`
  - `green` otherwise
  Add the three classes to the existing `<style>` block in `templates/layout.html` (background tint + left border). Each loop row in the existing list gets a small inline `Running · AwaitingCI · Failed24h · Done` line under the repo URL.
- `templates/loop.html`: render the same strip above the issues table inside `#issues` so the htmx swap refreshes it (`internal/webui/templates/loop.html:13`).

Numbers should be plain text, not just colors — colorblind-safe.

## Tests

- `internal/webui/data_test.go` (new): table test for `classify` covering each bucket boundary (locked-live, locked-stale, latest-success-with-cigate-and-session = awaiting-ci, latest-success-no-cigate = done, fresh failure, old failure, crashed, no-runs).
- `internal/webui/data_test.go`: integration test that creates a fake loop dir + a few `NNNN.meta` dirs with hand-written `prompt`, `agent.lock`, `session`, and a `run-…/output.jsonl` file (re-use the fixtures pattern in `internal/loop/loop_test.go` if any helper exists; otherwise write minimal raw files). Assert `Summaries` totals.
- `internal/webui/server_test.go`: extend `TestDashboardAfterLoginShowsLoops` to seed one meta dir and assert the strip text (`Running`, `Awaiting CI`, `Failed (24h)`, `Done`) appears and the `summary-strip-green/amber/red` class is on the card. Add a parallel assertion in `TestLoopPartial`.

## Out of scope / follow-ups

- Pulling live GitHub label state (would break the read-only contract). The CIGateLabel inference matches the runner's own view; if it ever diverges we add a dedicated `phase` meta key written by the runner on each transition.
- Time-series / sparklines. Today's tally per tick is already in `tickStats` and logged to `cron.log` — wiring that into a chart is its own issue.
- Filtering ("show me only failed") — leave the dashboard a summary, link to existing loop pages.

Part of #129.
