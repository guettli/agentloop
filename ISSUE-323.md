## Goal

Add an opt-in, per-issue override that lets a small/safe change start coding even when the per-prompt `Concurrency` budget is already full, and not count itself toward that budget. Default behaviour (sequential coding, one slot) stays unchanged — the label is purely additive.

## Where today's gate lives

- `internal/config/prompt.go:42` — `DefaultConcurrency = 1`
- `internal/config/prompt.go:156` — `Prompt.Concurrency` field (per-prompt cap)
- `internal/loop/loop.go:2205` `start()` — counts active coding-lane issues in `InProcessLabel`, then refuses to dispatch new `InputLabel` issues once `active >= p.Concurrency`.
- The `mergeFixActiveKey` lane split (`internal/loop/loop.go:2210-2225`, `internal/loop/locks.go:64-72`) is the precedent: an in-process issue can be excluded from the coding budget by a per-issue marker. The new label is the same shape, but the exclusion is opt-in by the user instead of system-driven.
- `UrgentLabel = "Urgent"` (`internal/loop/labels.go:13`) is the precedent for a non-namespaced, user-applied label that influences scheduling.

## Behaviour

A new label, applied by the user to an `InputLabel` issue, means: "this change is small, merge-conflict risk is low — don't queue me, don't count me."

Two effects in `start()`:

1. **Don't count it toward `active`** when it sits in `InProcessLabel` (loop `internal/loop/loop.go:2217-2225`). Add a `hasLabel(issue, ConcurrentLabel)` check next to the `isMergeFixActive` check.
2. **Bypass the gate when dispatching** (loop `internal/loop/loop.go:2232`, `2241`). When the input issue carries the label, skip the `active >= p.Concurrency` early-return for *that* issue and do not increment `active` after `startOne`. Other (un-labelled) inputs in the same tick still see the normal gate.

Concretely, in the per-issue loop (`internal/loop/loop.go:2240`):

```go
for _, issue := range inputs {
    bypass := hasLabel(issue, ConcurrentLabel)
    if !bypass && active >= p.Concurrency {
        break
    }
    // ... existing eligibility / deps / startOne ...
    if !bypass {
        active++
    }
}
```

And the early `if active >= p.Concurrency { return nil }` at line 2232 must be removed (or kept only when no input carries the label) so the labelled issues still get a chance.

## Label namespace choice

`UrgentLabel` and `AutoMergeLabel` both deliberately live **outside** `loop/` (`internal/config/prompt.go:121-123`, `230-231`) so the state machine's loop/* transitions preserve them. The concurrency-override label is user-applied and must survive the same transitions, so it follows that convention: non-namespaced, defined as a constant next to `UrgentLabel` in `internal/loop/labels.go`.

## Configuration

- Add `ConcurrentLabel` constant in `internal/loop/labels.go` (default value picked from the seven options below).
- Optional: expose `concurrentLabel:` in the prompt frontmatter (`internal/config/prompt.go`) so each prompt can override or disable it. Setting it to the empty string disables the bypass for that prompt. Default = the constant.
- Document the label in `README.md` next to the existing Urgent / AutoMerge label sections.

## Tests

In `internal/loop/loop_test.go` (next to existing concurrency tests):

1. With `Concurrency: 1`, one in-process issue, and one input issue carrying the label → `start()` dispatches the labelled one.
2. Same setup, input issue without the label → not dispatched (current behaviour preserved).
3. Two input issues, one labelled and one not, `Concurrency: 1`, no in-process: labelled one is dispatched bypass-style, the non-labelled one consumes the single slot, both start.
4. An in-process issue carrying the label is **not** counted in `active`.
5. Label + `mergeFixActiveKey` interact correctly (mergeFix exclusion still wins; no double-counting).
6. Prompt-level disable (`concurrentLabel: ""`) ignores the label.

## Seven label-name ideas

1. `concurrent` — short, matches the issue title.
2. `parallel-ok` — explicit verb-object; "ok to parallel".
3. `low-conflict-risk` — describes the property the user is asserting, not the mechanism.
4. `small-change` — what the user actually means; matches the issue body's "small change" phrasing.
5. `skip-queue` — describes the effect from the issue author's perspective.
6. `no-merge-conflict` — strong assertion the author is making.
7. `bypass-concurrency` — explicit about the scheduler behaviour being overridden.

Recommendation: **`parallel-ok`** — pairs naturally with the existing non-namespaced `Urgent` label, reads as a user-granted permission rather than a property claim (so the author owns the assertion), and is short enough to apply quickly from the GitHub UI.
