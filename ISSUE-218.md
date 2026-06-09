## Problem

`internal/loop/automerge.go:114` treats any `!detail.Mergeable` as "definitely conflicted" and resumes the agent session. But `tracker.PRDetail.Mergeable` is a plain `bool` derived from `forge.PullRequest.Mergeable`, which `github/prs.go:29` populates via `pr.GetMergeable()` — that go-github helper collapses GitHub's `*bool` (nullable) to `false` when the value is `nil`. GitHub returns `mergeable: null` until its background mergeability check finishes, so the loop misinterprets "not yet computed" as "in conflict" and burns a conflict-fix attempt on a phantom conflict.

## Fix shape

Make mergeability a tri-state from the tracker layer down, and make the loop treat the third state as "wait for next tick".

### 1. Tracker tri-state (`internal/tracker/tracker.go`)

Introduce:

```go
type Mergeability string

const (
    MergeableUnknown Mergeability = "unknown" // null/not-yet-computed
    MergeableYes     Mergeability = "yes"
    MergeableNo      Mergeability = "no"
)
```

Replace `PRDetail.Mergeable bool` with `Mergeability Mergeability` (line 59). Update the doc comment on `PRDetail` (line 52–55) and the `GetPR` doc on the `Tracker` interface (line 136–140).

### 2. Populating the tri-state (`Client.GetPR`, tracker.go:487)

The forge library's `forge.PullRequest.Mergeable bool` cannot disambiguate `null`. Two options; the plan recommends **Option A** because it is self-contained in this repo.

**Option A (recommended) — direct GitHub API call when domain is `github.com` or GitHub Enterprise:**
After the forge call returns, for GitHub-flavoured forges only, issue one additional `GET /repos/{owner}/{repo}/pulls/{number}` using `c.token` and the existing `auth` plumbing, decoding only `mergeable *bool` and `mergeable_state string`. Map:
- `mergeable == nil` (or `mergeable_state == "unknown"`) → `MergeableUnknown`
- `*mergeable == true` → `MergeableYes`
- `*mergeable == false` → `MergeableNo`

For non-GitHub forges (GitLab, Gitea/Forgejo), keep the existing forge-bool mapping (`true → MergeableYes`, `false → MergeableNo`); those backends compute mergeability synchronously and don't exhibit the null state.

Cost: one extra HTTP call per `pollAutoMergeOne` tick for GitHub PRs at `OutputLabel`. Acceptable — auto-merge polling happens at the loop tick cadence, not per-PR per-second.

**Option B (fallback if Option A is rejected for cost)** — drop the direct call and instead implement a "two consecutive observations at the same head SHA" rule inside `pollAutoMergeOne`: persist `(headSHA, firstObservedAt)` to the per-issue store the first time we see `Mergeable=false`; only treat it as definitive on a subsequent tick where SHA is unchanged and elapsed ≥ grace (e.g. 45s); clear the marker on `Mergeable=true` or SHA change. Leaves `PRDetail` unchanged.

The plan below assumes Option A. If the user prefers Option B during review, the loop changes in §3 become "check observation history" instead of "switch on Mergeability".

### 3. Loop (`internal/loop/automerge.go`)

Replace `if !detail.Mergeable { ... }` (line 114) with:

```go
switch detail.Mergeability {
case tracker.MergeableUnknown:
    return nil // GitHub hasn't computed mergeability yet; re-poll next tick
case tracker.MergeableNo:
    // existing block: clearWaitingForReview, cooldown guard, relaunchSession
case tracker.MergeableYes:
    // fall through to the merge / setWaitingForReview decision
}
```

Update the file-level doc comment (lines 28–36) so the `!Mergeable` bullet says "Mergeability == No" and add one line explaining that an `Unknown` mergeability defers to the next tick.

### 4. Tests

**`internal/tracker/`**: add a unit test that, against a fake `httptest` server returning `{"mergeable": null, "mergeable_state": "unknown", ...}`, `Client.GetPR` returns `Mergeability == MergeableUnknown`; add cases for `true` and `false`. Skip the call for non-github domains and assert the bool→tri-state mapping.

**`internal/loop/automerge_test.go`**:
- Update `seedReadyPR` (line 28) to take a `tracker.Mergeability` instead of a bool, and update every call site (lines 56, 79, 98, 123, 148, 189, ...). `mergeable=true` → `MergeableYes`, `mergeable=false` → `MergeableNo`.
- Add `TestAutoMergeReviewModeWaitsOnUnknownMergeability`: seed CI green + `MergeableUnknown`, assert (a) `MergePR` is not called, (b) `relaunchSession` does not move the issue out of `OutputLabel`, (c) no conflict-fix attempt counter is bumped, (d) waiting-for-review label is *not* set yet (mergeability is not confirmed).
- Existing `TestAutoMergeReviewModeHealsConflict` and `TestAutoMergeConflictBudgetEscalates` keep working unchanged with `MergeableNo`.

### 5. Fake tracker

Wherever the in-test fake tracker stores `PRDetail` (the `fakeTracker.prDetails` map populated from `seedReadyPR`), the struct already gets reused, so swapping the field is mechanical.

## Out of scope

- Upstreaming the tri-state into `git-pkgs/forge` itself. Mentioned only as a future cleanup that would let us delete the direct GitHub call added in §2; not blocking.
- Reworking the global `getCooldown`/`setCooldown` path. The natural re-poll cadence is the existing tick interval, which the issue calls out is sufficient.

## Files touched

- `internal/tracker/tracker.go` — add `Mergeability` type and constants; change `PRDetail`; rework `Client.GetPR` (GitHub branch makes the extra raw call).
- `internal/loop/automerge.go` — replace bool check with tri-state switch; update file-level docstring.
- `internal/loop/automerge_test.go` — port fixtures and existing assertions; add the new Unknown-defers test.
- New tracker unit test file (or extend existing) — cover the null/true/false JSON decode paths.
