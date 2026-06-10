## Goal

Stop a single forge rate-limit response from failing the whole `pollAutoMerge` / `pollCIGates` tick. Treat it as a transient "skip this issue, try next tick" — don't burn CI-fix or conflict-fix budgets, don't escalate, don't poison `errors.Join`. As a side improvement, stop paging the full branch list to resolve one PR's head SHA.

## Where the bug bites today

`internal/tracker/tracker.go:410-421` — `branchSHA` calls `Branches().List(ctx, ...)` and walks every page. For a repo with many branches that's one or more `?per_page=30&page=N` GETs, paid in API budget each tick **per issue** carrying the label. On GitHub's 5k/hr core quota a few hundred issue ticks can drain the budget; the next call returns a `*github.RateLimitError`, which is propagated as plain `error` through:

- `branchSHA` → `FindPRByBranchPrefix` (`tracker.go:393-395`)
- → `pollAutoMergeOne` / `pollCIGateOne` (returns `err`)
- → `pollAutoMerge` / `pollCIGates` wrap with `fmt.Errorf("issue %d: %w", ...)` and `errors.Join` (`automerge.go:55-59`, `loop.go:1591-1595`)
- → daemon logs `"agent loop tick error: ..."` (`daemon.go:165`)

Other forge calls (`GetCIStatus`, `GetPR`, `ListIssuesByLabel`, `SetLabels`, `CreateComment`, `MergePR`) have the same exposure.

## Step 1 — Add a forge-agnostic rate-limit detector

New file `internal/tracker/ratelimit.go`:

```go
// IsRateLimit returns (true, resetAt) if err is a forge rate-limit / abuse
// response. resetAt is zero if the forge did not tell us when to retry.
func IsRateLimit(err error) (bool, time.Time)
```

Detection chain (forge-agnostic, narrowest match first):

1. `errors.As(err, &*github.RateLimitError{})` → `e.Rate.Reset.Time`.
2. `errors.As(err, &*github.AbuseRateLimitError{})` → `time.Now().Add(e.GetRetryAfter())`.
3. String fallback (Codeberg/Gitea/GitLab, which the forge library returns as plain `error`): match `"rate limit"`, `"secondary rate limit"`, `"too many requests"`, status `"429"`. Parse `"rate reset in Ns"` if present; otherwise return zero time.

Unit-test `IsRateLimit` directly against synthetic `*github.RateLimitError`, `*github.AbuseRateLimitError`, and string-only errors (covers Codeberg/Gitea).

go-github v82 is already a direct dep (`go.mod:9`), so no new module.

## Step 2 — Swallow rate-limit errors at the per-issue boundary

In `pollAutoMerge` and `pollCIGates`, when `pollAutoMergeOne` / `pollCIGateOne` returns an error, classify it before appending to `errs`:

```go
if err := r.pollAutoMergeOne(ctx, p, issue); err != nil {
    if limited, reset := tracker.IsRateLimit(err); limited {
        r.noteRateLimit(p.Name, issue.Number, reset)
        continue // wait, no tick error, no budget burned
    }
    errs = append(errs, fmt.Errorf("issue %d: %w", issue.Number, err))
}
```

`noteRateLimit` records a single structured log line (`"forge rate-limited: prompt=%s issue=%d reset_in=%s"`) and stores the reset time on `Runner` so a subsequent issue in the same tick can short-circuit instead of also retrying — see Step 3.

Doing this at the per-issue boundary, *not* inside the helpers, guarantees no counter increment paths are hit on rate-limit (Step 4 confirms that).

## Step 3 — Tick-wide cooldown to avoid re-hammering

Add to `Runner`:

```go
rateLimitMu     sync.Mutex
rateLimitUntil  map[string]time.Time // keyed by domain (or prompt name)
```

At the top of `pollAutoMerge` / `pollCIGates`, before iterating issues, peek the cooldown: if `r.now().Before(r.rateLimitUntil[key])`, return `nil` immediately (entire poll skipped this tick — including the initial `ListIssuesByLabel`, which itself can rate-limit). `noteRateLimit` writes to that map. Clearing happens implicitly when the reset time elapses.

This is the part the issue specifically asks for: "back off until reset rather than erroring the tick."

## Step 4 — Eliminate the wasteful branch-list call

Replace `branchSHA`'s `Branches().List(...)` walk with a single-branch lookup. The forge abstraction does not expose a `Get(branch)` primitive (`services.go:80-84` — `BranchService` is `List/Create/Delete`), so we go below it for each backend, mirroring how `githubMergeability` already drops below the abstraction:

- **GitHub**: `GET /repos/{owner}/{repo}/branches/{name}` via go-github's `client.Repositories.GetBranch(ctx, owner, repo, name, 0)` — returns the head commit SHA directly. One request, no pagination.
- **Gitea / Forgejo**: `GET /api/v1/repos/{owner}/{repo}/branches/{branch}` (raw HTTP, same pattern as `githubMergeability`).
- **GitLab**: `GET /projects/{id}/repository/branches/{name}`.

New private method `Client.getBranchSHA(ctx, name)` dispatches on `c.ftype` and falls back to the old `Branches().List` when the type is `forges.Unknown` (preserves current behaviour on unknown backends). `branchSHA` becomes a thin wrapper that calls it.

This is independent of the rate-limit fix and lands in the same PR because the issue asks for both.

## Step 5 — Tests

Extend `fakeTracker` in `internal/loop/loop_test.go`:

```go
prefixErr map[string]error // injection: FindPRByBranchPrefix returns this
ciStatusErr map[string]error // injection: GetCIStatus returns this
```

`FindPRByBranchPrefix` and `GetCIStatus` consult those maps before returning the success path.

New tests in `internal/loop/automerge_test.go`:

1. `TestPollAutoMergeSwallowsRateLimit` — inject `&github.RateLimitError{...Rate: github.Rate{Reset: github.Timestamp{Time: now+30s}}}` for one issue and a happy-path PR for another. Assert `pollAutoMerge` returns `nil`, the unaffected issue *is* processed (e.g. its `MergePR` call recorded), and the per-issue CI-fix / conflict-fix counters are unchanged.
2. `TestPollAutoMergeRateLimitDoesNotBurnBudget` — set `ciFixAttemptsKey` to 1 before the tick, inject a rate-limit error, assert the counter is still 1 after the tick.
3. `TestPollAutoMergeCooldownSkipsSubsequentCalls` — first tick observes rate-limit and records cooldown; second tick (still within the reset window) returns `nil` without calling `ListIssuesByLabel` (verify via call counter on fake).
4. Mirror (1) for `pollCIGates`.
5. In `internal/tracker/ratelimit_test.go`: table-driven `TestIsRateLimit` covering typed go-github errors, plain-string Gitea/Codeberg errors, and the "[rate reset in 27s]" parse.

No new test needed for the single-branch lookup — covered by existing `pollAutoMerge` happy-path tests, which still pass because they stub `FindPRByBranchPrefix` at the Tracker interface level.

## Out of scope (deliberate)

- **Wrapping every Tracker call site** in `IsRateLimit`. The per-issue catch-all in Step 2 already covers every forge call reachable from one issue's processing. Wrapping individual sites would duplicate the check without adding behaviour.
- **Retrying within the tick**. The issue explicitly asks for "try again next tick" semantics. A wait-and-retry inside the tick would block the loop on a 27s+ sleep.
- **Persisting the cooldown across daemon restarts**. The cooldown is rebuilt the next time the loop hits a rate-limit — no value in disk-persisting a transient hint.
- **Honouring `GetRateLimit()` proactively**. Pre-checking remaining quota before each call doubles the API spend; the reactive path is correct.

## Files touched

- `internal/tracker/ratelimit.go` (new) + `ratelimit_test.go` (new)
- `internal/tracker/tracker.go` — `branchSHA` → single-branch lookup; add per-backend helpers
- `internal/loop/automerge.go` — rate-limit catch in `pollAutoMerge`
- `internal/loop/loop.go` — rate-limit catch in `pollCIGates`; cooldown fields on `Runner`
- `internal/loop/loop_test.go` — `fakeTracker` error-injection hooks
- `internal/loop/automerge_test.go` — new tests
