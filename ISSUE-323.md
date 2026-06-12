## Goal

Add an opt-in, per-issue override that lets a small/safe change start coding even when the per-prompt `Concurrency` budget is already full, and not count itself toward that budget. Default behaviour (sequential coding, one slot) stays unchanged — the override is the existing `Urgent` label, extended to mean "skip ahead AND run concurrently" instead of only "skip ahead".

## Decision: reuse `Urgent`

Per maintainer comment on the issue: the `Urgent` label (`internal/loop/labels.go:13`) is the marker. No new label name is introduced. The seven naming ideas from the previous revision are dropped.

Today `Urgent` only changes ordering (`sortByPriority`, `internal/loop/labels.go:17-26`): an Urgent-labelled input issue bubbles to the front of the queue but still waits behind the `Concurrency` gate. The new semantics: an Urgent issue also bypasses that gate and is excluded from the active count, on the same model as `mergeFixActiveKey`.

## Where today's gate lives

- `internal/config/prompt.go:42` — `DefaultConcurrency = 1`.
- `internal/config/prompt.go:156` — `Prompt.Concurrency` field (per-prompt cap).
- `internal/loop/loop.go:2205` `start()` — counts active coding-lane issues in `InProcessLabel`, then refuses to dispatch new `InputLabel` issues once `active >= p.Concurrency`.
- The `mergeFixActiveKey` lane split (`internal/loop/loop.go:2210-2225`, `internal/loop/locks.go:64-72`) is the precedent: an in-process issue is excluded from the coding budget by a per-issue marker. Urgent becomes a second such exclusion, but driven by a user-applied label instead of a meta-store key.

## Behaviour change

In `start()` (`internal/loop/loop.go`):

1. **Don't count Urgent toward `active`** when it sits in `InProcessLabel` (the loop at `internal/loop/loop.go:2217-2225`). Add a `hasLabel(issue, UrgentLabel)` check next to the `isMergeFixActive` check — `continue` if either is true.
2. **Bypass the gate when dispatching** (`internal/loop/loop.go:2232`, `2241`). When the input issue carries `Urgent`, skip the `active >= p.Concurrency` early-return for that issue and do not increment `active` after `startOne`. Non-Urgent inputs in the same tick still see the normal gate.

Concretely, in the per-issue loop at `internal/loop/loop.go:2240`:

```go
for _, issue := range inputs {
    bypass := hasLabel(issue, UrgentLabel)
    if !bypass && active >= p.Concurrency {
        break
    }
    // ... existing eligibility / deps / startOne ...
    if !bypass {
        active++
    }
}
```

And the early `if active >= p.Concurrency { return nil }` at line 2232 must be dropped (or guarded) so Urgent inputs still get a chance when the lane is full.

`sortByPriority` already puts Urgent issues first, so the iteration order naturally drains the bypass-eligible issues before any non-Urgent input meets the gate — no extra ordering work required.

## Why this is safe

- `Urgent` lives outside `LabelNamespace` (`internal/config/prompt.go:14-17`, same convention as `AutoMergeLabel`), so the loop/* state-machine transitions preserve it across `InputLabel` → `InProcessLabel` → `OutputLabel`. The bypass marker therefore stays with the issue through its whole lifecycle, without any extra plumbing.
- The `MergeFixConcurrency` lane (`internal/config/prompt.go:104`) is untouched — Urgent only modifies the fresh-coding lane.
- An Urgent issue that *also* gets `mergeFixActiveKey` set during post-PR healing already wouldn't be counted (the existing check fires first); no double-exclusion logic needed.

## Documentation

- Update the `Urgent` doc comment at `internal/loop/labels.go:11-14` to spell out both effects: front-of-queue ordering AND coding-concurrency bypass.
- Update `README.md` wherever `Urgent` is described (and the `Concurrency` config) to note that Urgent issues run concurrently with other coding work and do not consume a `Concurrency` slot. Warn that this is the user's assertion that merge-conflict risk is low — abuse re-introduces the exact problem `Concurrency: 1` was set to avoid.

## Tests

In `internal/loop/loop_test.go`, next to the existing concurrency tests:

1. `Concurrency: 1`, one non-Urgent issue in process, one Urgent input → `start()` dispatches the Urgent one.
2. Same setup, non-Urgent input → not dispatched (current behaviour preserved).
3. Two inputs (one Urgent, one not), `Concurrency: 1`, no in-process → Urgent dispatched bypass-style, non-Urgent consumes the single slot, both start.
4. An Urgent issue sitting in `InProcessLabel` is **not** counted toward `active`, so a fresh non-Urgent input can still start when the lane otherwise looks full.
5. Urgent + `mergeFixActiveKey` together: still excluded exactly once; no double-count regression.
6. Ordering: with several Urgent and non-Urgent inputs, `sortByPriority` + the bypass together dispatch all Urgent first, then non-Urgent until the gate trips.
