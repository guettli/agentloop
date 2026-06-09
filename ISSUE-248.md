## Goal

When `unmetDependencies` returns a non-empty set, append an agentloop-managed section to the issue body listing what is blocking it. Remove that section once all dependencies are met, with no body rewrites when nothing changed.

## Marker and content

- Marker name: `agentloop:waiting` (mirroring the existing `agentloop:plan:<name>` convention; see `planSectionMarker` in `internal/loop/plan.go`).
- Body content (rendered between the open/close tags):

  ```
  ## agentloop

  ⏳ Waiting before starting work — this issue declares dependencies that are not yet closed:

  - #N (open)
  - #M (not found)

  agentloop will start automatically once all dependencies are closed.
  ```

  Per-dependency state is rendered as `(open)` or `(not found)`. The "not found" variant covers the typo case the issue calls out and gives the user a hint without changing the existing "treat as unmet" behaviour.

## Code changes

### 1. `internal/loop/dependencies.go` — return reason per dep

Today `unmetDependencies` returns `[]int`. Change it to return a small typed slice so the renderer can distinguish open vs. not-found:

```go
type UnmetDep struct {
    Number int
    Reason string // "open" or "not found"
}

func (r *Runner) unmetDependencies(ctx context.Context, issue forges.Issue) ([]UnmetDep, error)
```

Update the single caller in `internal/loop/loop.go:1931`. Other behaviour (sorted ascending, ErrNotFound stays unmet, non-NotFound errors propagate) is unchanged.

### 2. `internal/loop/plan.go` — add an append variant

Add `appendManagedSection(body, marker, content string) string` next to `prependManagedSection` (~line 195). Same in-place-replace semantics for an existing marker block; when the marker is absent it appends to the end of `body`, ensuring exactly one blank line of separation and a trailing newline.

Edge cases the unit test must cover:
- empty body → just the section
- body without trailing newline → section appears after one inserted blank line
- marker already present (anywhere in the body) → replaced in place, no append
- malformed (open tag without close tag) → fall back to append at end (same fallback `prependManagedSection` already does)

### 3. New file `internal/loop/waiting.go`

Two pure helpers plus one method on `Runner`:

```go
const waitingMarker = "agentloop:waiting"

// renderWaitingSection returns the marker block content for the given
// unmet deps, or "" if the slice is empty.
func renderWaitingSection(unmet []UnmetDep) string

// applyWaitingSection returns the new body. If unmet is empty, any existing
// waiting block is stripped; otherwise the block is upserted to the bottom.
func applyWaitingSection(body string, unmet []UnmetDep) string

// syncWaitingSection re-fetches the issue, computes the new body, and
// writes it only if changed. No-op when neither the current body nor the
// desired state contains a waiting block (avoids a redundant GET+PATCH for
// the common no-deps case).
func (r *Runner) syncWaitingSection(ctx context.Context, issue forges.Issue, unmet []UnmetDep) error
```

`applyWaitingSection` implementation:
- If `len(unmet) == 0` and body contains the `<!-- agentloop:waiting -->`…`<!-- /agentloop:waiting -->` block, strip the block plus the trailing blank line.
- If `len(unmet) > 0`, call `appendManagedSection(body, waitingMarker, renderWaitingSection(unmet))`.

Idempotency rule for `syncWaitingSection`: short-circuit before calling `GetIssue` when `len(unmet) == 0` *and* the cached `issue.Body` (already loaded by the loop) does not contain the marker. This is the hot path — most issues have no `Depends on` line at all and we want zero extra API calls for them. When we do need to write, re-fetch first (mirrors the plan flow at `internal/loop/plan.go:141`) and compare `newBody == fresh.Body` before calling `UpdateIssueBody`.

### 4. `internal/loop/loop.go` — wire it in

Around line 1931–1939, restructure to:

```go
unmet, err := r.unmetDependencies(ctx, issue)
if err != nil { ... }
if err := r.syncWaitingSection(ctx, issue, unmet); err != nil {
    errs = append(errs, fmt.Errorf("issue %d: waiting section: %w", issue.Number, err))
    // do not return: a failed body write must not block the eligibility decision
}
if len(unmet) > 0 {
    r.stats.waiting++
    continue
}
```

The sync runs in both branches: writes the block when waiting; strips it the tick the last dependency closes (covers the "user closes the last dep between ticks" case the issue calls out). Failure to update the body is collected like the other per-issue errors and does not gate `startOne`.

## Tests

Add to `internal/loop/dependencies_test.go`:

- `TestRenderWaitingSection` — open-only, not-found-only, mixed; deterministic ordering.
- `TestApplyWaitingSection`:
  - inserted at end when absent and unmet is non-empty
  - replaced in place when already present and content changed
  - removed when unmet is empty and block exists
  - no-op when unmet is empty and no block exists
  - no-op (byte-identical) when unmet matches the existing block
- Extend the existing `TestRunWaitsForOpenDependency` / `TestRunWaitsWhenDependencyMissing` / `TestRunWaitsForAnyOpenDependency` to assert the fake tracker's body for the issue contains the marker block with the right `#N (open|not found)` entries.
- New `TestWaitingSectionClearedWhenDepsMet`: start with issue body that already contains a stale `agentloop:waiting` block; dependency is closed; after `Run`, the block is gone from the body and the issue has moved to `loop/plan-in-process`.
- New `TestWaitingSectionIdempotent`: run twice with the same unmet set; assert `UpdateIssueBody` is called exactly once (requires a counter on `fakeTracker`; check `loop_test.go:234` to see the current signature and add a call-count map).
- New `TestWaitingSectionNoCallWhenNoDeps`: issue without a `Depends on` line; assert `UpdateIssueBody` is not called at all by the dependency path.

## Out of scope

- Reverse-link comments on the dependency issues ("issue #X is waiting on me") — not requested.
- Surfacing the waiting state via labels or stats beyond the existing `r.stats.waiting++`.
- Interaction with the per-issue summary section (`internal/loop/summary.go`): a waiting issue has not run yet, so the summary block is never present on the same body in practice. `appendManagedSection`'s in-place replace already protects against re-ordering if both ever coexist.
