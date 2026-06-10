## Goal

Cut per-tick wall-clock and forge API volume in the three poll passes (`pollAutoMerge`, `pollCIGates`, `pollPRFeedback`) without changing the label state machine.

## Where the volume comes from today (per tick, per prompt)

For each of the three poll passes:

- `r.Tracker.ListIssuesByLabel(...)` once per pass — same `OutputLabel` is queried by both `pollAutoMerge` and `pollPRFeedback`.
- For each issue: `FindPRByBranchPrefix(prefix)` (`tracker/tracker.go:382`) — and `FindPRByBranchPrefix` itself does **two** forge calls: `PullRequests().List(state=open)` + `Branches().List()` (via `branchSHA`, `tracker/tracker.go:410`) on every invocation.
- Then per-PR: `GetCIStatus` (workflow runs + commit statuses), `GetPR` (PR detail + GitHub-specific mergeability fetch), `ListPRComments`.

So for M open PRs across two `OutputLabel` polls, we do `2·M` PR-list calls + `2·M` branch-list calls just to resolve "the PR for issue N". That's the dominant cost.

## Plan

### 1. Per-tick forge snapshot (`internal/loop/forgesnap.go`, new)

Introduce a tickSnapshot struct, built once per `Runner.Run()` after `ensureLabels` and before the per-prompt fan-out (`loop.go:237`), shared by all three poll passes via `ctx` or a field on `Runner`:

```go
type tickSnapshot struct {
    openPRs       []tracker.PR            // from one PullRequests().List(state=open)
    branchSHA     map[string]string       // from one Branches().List()
    prByPrefix    map[string]*tracker.PR  // resolved with SHA filled
    issuesByLabel map[string][]forges.Issue
    prDetail      map[int]*tracker.PRDetail
    ciStatus      map[string]string       // key: sha
    prComments    map[int][]forges.Comment
    mu            sync.Mutex              // guards lazy caches
}
```

- Build `openPRs` + `branchSHA` eagerly (one `ListPRs`, one `ListBranches`). Collapse `FindPRByBranchPrefix` into a pure map lookup off `openPRs`/`branchSHA`.
- `issuesByLabel` is filled lazily on first `ListIssuesByLabel(label, false)` call per tick — dedupes the shared `OutputLabel` query between `pollAutoMerge` and `pollPRFeedback`.
- `prDetail`, `ciStatus`, `prComments` are lazy memo caches keyed by PR number / SHA; the first poll that needs them fetches, the next reuses.

### 2. Surface the snapshot through a Tracker decorator (`internal/tracker/cached.go`, new)

Rather than change every callsite, wrap `tracker.Tracker` with a `CachedTracker` that owns the snapshot for the tick and short-circuits the four methods above. Construct it inside `Runner.Run()` and bind it to a private field used by the poll paths only (the start/finish/reconcile paths keep the raw tracker so behaviour outside the poll pass is unchanged).

The interface stays exactly the same; existing tests keep working.

### 3. Parallelise per-PR work inside each poll (bounded)

In `pollAutoMerge`, `pollCIGates`, `pollPRFeedback`: replace the `for _, issue := range issues` serial loop with `golang.org/x/sync/errgroup` + a semaphore of size `pollConcurrency` (new field on `config.Loop`, default 4, cap 8). Each goroutine:
- runs `pollAutoMergeOne` / `pollCIGateOne` / `pollPRFeedbackOne` as today;
- reads forge state through the cached tracker (so concurrent reads on the same PR collapse to one underlying call);
- writes (label sets, comments, merges, dispatches) stay serialised behind the existing per-issue lock/meta paths — those are already idempotent and don't share mutable state across issues.

Errors are collected with the same `errors.Join` pattern.

### 4. Stop the per-issue `Branches().List()` hot spot

`branchSHA` listing every branch in the repo for every PR is the single biggest waste called out in the rate-limit issue. Resolution after step 1 is "look up `branchSHA[pr.Head]` in the snapshot"; remove the standalone `branchSHA` call from `FindPRByBranchPrefix` and add a `tracker.ListBranchSHAs(ctx)` primitive used by the snapshot builder.

### 5. Snapshot consistency rule

Document and enforce in code: **a tick reads forge state through the snapshot, writes go straight through to the forge.** After a write (e.g. `SetPRLabels`, `MergePR`), the cached entry for that PR is invalidated so any later read inside the same tick re-fetches. This preserves the "no acting on stale within-tick data" requirement.

## Files to touch

- `internal/tracker/tracker.go` — add `ListBranchSHAs`; thin `FindPRByBranchPrefix` to take an optional pre-resolved SHA map; add `tracker.Tracker.ListOpenPRs(ctx)`.
- `internal/tracker/cached.go` *(new)* — `CachedTracker` wrapping a `tracker.Tracker` with the lazy memo caches and invalidation on writes.
- `internal/loop/forgesnap.go` *(new)* — `buildTickSnapshot(ctx, t)` + helpers.
- `internal/loop/loop.go` — build snapshot in `Runner.Run()`; thread cached tracker through the three poll calls; add `pollConcurrency` plumbing.
- `internal/loop/automerge.go`, `internal/loop/loop.go` (`pollCIGates`, `pollPRFeedback`) — switch loops to `errgroup` with a semaphore.
- `internal/config/loop.go` — add `PollConcurrency` (default 4).
- `internal/metrics/metrics.go` + `internal/loop/stats.go` — record `forgeAPICalls` and `pollWallMs` so the "before/after" acceptance criterion is measurable from the tick summary line.

## Tests

- `internal/tracker/cached_test.go` — assert (a) `ListOpenPRs` called once across N `FindPRByBranchPrefix` lookups; (b) write invalidates the relevant cache entries; (c) concurrent reads on the same key collapse to one underlying call.
- `internal/loop/forgesnap_test.go` — given a fake tracker that counts calls, run a synthetic tick with one `OutputLabel` shared between `pollAutoMerge` and `pollPRFeedback` and assert `ListIssuesByLabel` was called once, `ListPRs` once, `ListBranches` once.
- `internal/loop/loop_test.go` — extend the existing `fakeTracker` with a `callCounts` map; add a regression test that with 10 tracked PRs the total forge call count is < (old serial baseline / 2). Keep the assertion soft (ratio, not absolute) so future minor refactors don't churn it.
- Re-run `internal/loop/automerge_test.go`, `internal/loop/ci_workflow_test.go`, `internal/loop/multiloop_ordering_test.go` unchanged — they exercise the label state machine and must continue to pass to satisfy "no regression in the label state machine".

## Out of scope

- Cross-tick caching (the snapshot is per-tick; correctness depends on it being fresh each Run).
- Touching the start/finish/reconcile paths — they don't show up in the latency complaint and changing them widens blast radius.
- Forge-library changes; HeadSHA still has to come from the branch list until `forges.PullRequest` carries it.

## Measurement

Before/after, on a repo with N≥10 tracked PRs, capture:

- `forge_api_calls_total{loop}` per tick (new counter).
- `tick_duration_seconds` (already recorded — `loop.go:196`).

Acceptance: forge API call count for the poll passes drops at least 2× for N=10; tick wall-clock for poll-heavy ticks drops measurably. Numbers go into the PR description.
