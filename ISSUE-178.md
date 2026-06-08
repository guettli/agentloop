## Goal

Confirm `ci-failure` (non-namespaced) is the intended CI-failure dedup marker, close the one test-coverage gap that the issue calls out, and post a tombstone on closed issue #111 so future readers don't trip on the obsolete `loop/ci-failure` name. **No production code change.**

## Verification (decision #1 + #2)

Walk the code paths that touch labels and document the result in this PR's discussion (not in the repo — there's nothing to change).

1. **`withLoopLabel` preserves non-`loop/*` labels.** `internal/loop/labels.go:87` builds the new label set from `nonLoopLabels(issue)` and appends only the new `loop/*` target. `nonLoopLabels` (`labels.go:58`) drops anything matching `isLoopLabel` (prefix `loop/`). A marker named `ci-failure` therefore survives every state transition; a marker named `loop/ci-failure` would have been wiped on the first move.
2. **`resolveMultiLoop` ignores non-`loop/*` labels.** `internal/loop/loop.go:392` and its inspection helper `loopLabels` (`labels.go:74`) both filter to the `loop/` namespace. A `ci-failure`-marked issue therefore cannot trigger the multi-loop quarantine, even when it also carries `loop/code` / `loop/code-in-process` / `loop/code-done`. A `loop/ci-failure` marker, by contrast, would have been the *second* loop-label on the issue from creation, and `resolveMultiLoopOne` (`loop.go:430`) would have either auto-stripped it (if it ever became an OutputLabel) or quarantined the issue to `NeedSupervisor`.
3. **The rationale is already documented at the source.** `internal/config/prompt.go:31-38` carries the doc comment explaining the deliberate choice to live outside `LabelNamespace`. README §"CI workflow failure tracking" (`README.md:458-477`) already names the marker `ci-failure` and restates the same rationale. The only repo-wide hits for `ci-failure` are these two files; no occurrence of `loop/ci-failure` survives anywhere in the tree.

**Conclusion:** the shipped `ci-failure` is correct; the issue #111 plan text was superseded during implementation. No code change.

## Test gap to close (decision #2, follow-up)

`TestCheckCIWorkflowsMarkerSurvivesStateTransition` (`internal/loop/ci_workflow_test.go:163-186`) only exercises **one** hop: `loop/code-in-process` → `loop/code-done`. The issue explicitly asks to confirm the marker survives the **full** `loop/code` → `loop/code-in-process` → `loop/code-done` chain.

Rewrite the test (or add a sibling) to seed the issue with `loop/code` + `ci-failure` and then call `r.Tracker.SetLabels(ctx, 7, withLoopLabel(*f.issues[7], target))` for each `target` in `["loop/code-in-process", "loop/code-done"]`, asserting after every step that:
- `ci-failure` is still present,
- exactly one `loop/*` label is present and equals `target`,
- the previous `loop/*` label was removed.

Keep it driven by `withLoopLabel` (not by reaching into `start`/`finish` internals) — that's the same helper every production transition uses, so the test stays decoupled from prompt-loop wiring.

## Docs reconciliation (decision #3)

The codebase is already self-consistent. The only stale reference to `loop/ci-failure` lives in the *body* of the now-closed GitHub issue #111 — not in this repo. To keep future readers from being misled when they follow the link from PR #130 back to its source issue:

- Post a short comment on issue #111 noting: "Implemented as `ci-failure` (non-namespaced), not `loop/ci-failure` — see `internal/config/prompt.go:31-38` and README §'CI workflow failure tracking' for the rationale. Closes #178." Do **not** edit the historical issue body.

No edit to `README.md` is required — it already names the label correctly and already explains the rationale.

## Deliverables on this PR

1. Updated `internal/loop/ci_workflow_test.go` with the full-chain marker-survival test described above.
2. A comment posted on issue #111 (manual step by the maintainer; the agentloop bot has no permission scope for it in CI).
3. Close issue #178 with the verification summary above.

## Out of scope

- Renaming the marker label. `ci-failure` is the choice that makes dedup work; the alternative would break it.
- Touching `internal/config/prompt.go`, `internal/loop/loop.go`, or any other production file beyond the test.
- Editing the closed issue #111's body (immutable historical record).
