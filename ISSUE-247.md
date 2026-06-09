## Summary

When a prompt resolves with `AutoMergeLabel` set but no explicit `WaitingForReviewLabel`, default `WaitingForReviewLabel` to `DefaultWaitingForReviewLabel` ("waiting-for-review"). The rest of the flow (label ensuring, `setWaitingForReview`, validation) already keys off `WaitingForReviewLabel`, so populating that one field is the entire behaviour change.

## Files to change

### `internal/config/prompt.go` — apply the new default in `parsePrompt`

The defaulting must fire for **any** loaded prompt (production's `code.md` sets `autoMergeLabel: automerge` inline; it does not go through `default:`), so put it in `parsePrompt`, not `applyDefault`.

In `parsePrompt` at `internal/config/prompt.go:322`, immediately after `applyDefault(p, &fm, pathLabel)` returns and before `p.validate()`:

```go
if p.WaitingForReviewLabel == "" && p.AutoMergeLabel != "" {
    p.WaitingForReviewLabel = DefaultWaitingForReviewLabel
}
```

Rationale for placement:
- After `applyDefault` so the `default:` path (which already copies `base.WaitingForReviewLabel` at `internal/config/defaults.go:75-77`) has had its turn — the new default only fires when both the prompt and any inherited base left the field empty.
- Before `validate()` so the existing rule "`waitingForReviewLabel` requires `autoMergeLabel`" (prompt.go:394) still trips for misconfigurations and the namespace check at 391 still runs.

No changes to `applyDefault` itself — the `default:` merge already does the right thing for prompts that opt in via `default:`.

### `internal/loop/loop.go` — no change required

The label-ensuring block at `internal/loop/loop.go:275-279` is already gated on `p.AutoMergeLabel != "" && p.WaitingForReviewLabel != ""`. Because the new defaulting now populates `WaitingForReviewLabel` whenever `AutoMergeLabel` is set, this branch fires automatically and `EnsureLabel` creates `waiting-for-review` on the forge. No edit needed here.

### `internal/config/defaults/code.md` — no change

The issue explicitly does not want auto-merge enabled by default for the built-in `code` prompt (only repos that opt in via their own `autoMergeLabel: automerge` get the behaviour). So leave the embedded built-in untouched. The `plan` prompt has no `autoMergeLabel` and is therefore unaffected — acceptance criterion satisfied for free.

## Tests

### `internal/config/prompt_test.go` — three new cases

1. **Default kicks in when only `autoMergeLabel` is set.** A prompt with `autoMergeLabel: automerge` and no `waitingForReviewLabel` must load with `p.WaitingForReviewLabel == DefaultWaitingForReviewLabel`.

2. **Explicit `waitingForReviewLabel` still wins.** A prompt with both `autoMergeLabel: ship-it` and `waitingForReviewLabel: needs-eyes` keeps `needs-eyes` (already covered at prompt_test.go:501-519 — verify the existing assertion still holds; no new case needed if it does).

3. **No auto-merge → no defaulting.** A prompt with neither label (e.g., the plan-style prompt at prompt_test.go:21-28 form) keeps `p.WaitingForReviewLabel == ""` and does not fail validation. The existing assertion at prompt_test.go:543-545 ("WaitingForReviewLabel should default to empty when AutoMergeLabel is empty") covers this — confirm it still passes.

4. **Validation regression guard.** The existing case at prompt_test.go:570-582 (user sets `waitingForReviewLabel` without `autoMergeLabel` → error) must still fail with the same "requires autoMergeLabel" message. The new defaulting cannot turn this case green because it is gated on `p.AutoMergeLabel != ""`.

### `internal/loop/automerge_test.go` — no new behaviour test required

Existing tests construct `p.WaitingForReviewLabel = config.DefaultWaitingForReviewLabel` directly (automerge_test.go:19) and cover label set/clear on every transition (CI failure clears, ready+no-opt-in sets, merged clears, ensure-label registers it). The new defaulting is a config-layer concern; once the field is populated, the loop tests already verify the labelling outcome end-to-end.

Optionally add one thin integration test that loads a prompt file with `autoMergeLabel: automerge` and no `waitingForReviewLabel`, then asserts that `ensureLabels` calls `EnsureLabel("waiting-for-review", …)`. This is the only assertion that proves the wiring from "prompt defaulting" through to "label created on the forge". Useful as a regression guard but not strictly required by the acceptance criteria.

## Acceptance-criteria mapping

| Criterion | Mechanism |
|---|---|
| Green PR without `automerge` marker gets `waiting-for-review` | `parsePrompt` populates `WaitingForReviewLabel`; `setWaitingForReview` (automerge.go:314-328) already applies it on the green-mergeable-not-opted-in branch (automerge.go:161). |
| PR opted into `automerge` merges and does NOT get `waiting-for-review` | `pollAutoMergeOne` calls `clearWaitingForReview` then `MergePR` (automerge.go:151-159). Unchanged. |
| `plan` prompt unchanged — no label, no validation error | Defaulting is gated on `AutoMergeLabel != ""`; `plan` has no auto-merge, so the field stays empty and the validation check at prompt.go:394 is not tripped. |
| Tests cover new defaulting; existing automerge tests still pass | New `prompt_test.go` cases + unchanged `automerge_test.go` (it already uses `DefaultWaitingForReviewLabel`). |

## Out of scope

- Adding `autoMergeLabel: automerge` to the built-in `defaults/code.md`. The issue explicitly relies on production's own `code.md` already setting this and asks only for the defaulting fix.
- Renaming or documenting `DefaultWaitingForReviewLabel` (already named and documented at `internal/config/prompt.go:91-95`).
- Any change to `pollAutoMerge`, `setWaitingForReview`, or `clearWaitingForReview` — they already implement the desired labelling semantics; they were just being fed an empty label name.
