Plan is research-only; producing the implementation outline as the final message.

## Goal

Heal CI-gate PRs that develop a merge conflict with base, instead of dropping them on a human. Reuse the existing `relaunchSession` / `conflict-fix` machinery (`internal/loop/automerge.go:256`) from the CI-gate path (`internal/loop/loop.go:1606`, `relaunchForCIFix` at `:1719`).

Two failure modes to cover:
1. **CI still pending, but mergeability is already `MergeableNo`** — today no code looks at mergeability in this state, so the PR sits until the `CIPendingTimeout` watchdog escalates it (likely how #264/#215 got stuck).
2. **CI failed, then `syncBranch` errors because the local fast-forward of base hit a conflict** — `relaunchForCIFix` currently treats this as fatal and escalates (`loop.go:1764`).

## Changes

### 1. `internal/clone/sync.go` — classify conflict vs. transient sync failure

The upstream `sync-branch` lib returns a generic `fmt.Errorf` whose wording can change; substring-matching is fragile. Use repo state as ground truth.

- Add `HasUnmergedPaths(dir string) (bool, error)`: runs `git status --porcelain` and looks for any `^[UAD]{1,2} ` entries (any of `U?`, `?U`, `UU`, `AA`, `DD`, `AU`, `UA`, `DU`, `UD`) — the canonical "merge conflict" markers.
- Add `AbortMerge(ctx, dir) error`: runs `git merge --abort`; returns nil if `.git/MERGE_HEAD` is absent (no merge in progress). Leaves the working tree clean for the next attempt — satisfies the "no dangling half-merge" constraint.

No need to wrap the upstream error; callers will run `HasUnmergedPaths` on any `SyncBranch` error to classify.

### 2. `internal/loop/loop.go` — inspect mergeability in `pollCIGateOne`

After `FindPRByBranchPrefix` / `recordCodePR` at ~`:1615` but before the `GetCIStatus` switch, fetch `r.Tracker.GetPR(ctx, pr.Number)` once and branch on `detail.Mergeability`:

- `MergeableNo` → call into the shared conflict-fix relaunch (see step 4). Clear `ciPendingSinceKey` first so a healed PR doesn't carry an old pending-since timer into the next CI run. Do NOT advance the watchdog.
- `MergeableUnknown` → wait, no relaunch, no attempt burned. Reuse the same `unknownMergeabilityCountKey` + `MaxUnknownMergeabilityPolls` nudge that `pollAutoMerge` already uses (`automerge.go:146-160`) so a wedged-UNKNOWN PR in the CI-gate state also eventually gets a merge-base-in nudge. On the fall-through (after the cap), treat it as `MergeableNo`.
- `MergeableYes` (or empty/missing — defensive) → fall through to the existing `GetCIStatus` switch.

This is the part that directly unsticks #264-class PRs without relying on the CI-failure path firing.

### 3. `internal/loop/loop.go` — make `relaunchForCIFix` conflict-aware

In `relaunchForCIFix` at `:1762-1767`, replace the unconditional `fail(...)` on sync error with:

```go
if err := r.syncBranch(ctx, r.cloneDir(n)); err != nil {
    unmerged, _ := clone.HasUnmergedPaths(r.cloneDir(n))
    if unmerged {
        _ = clone.AbortMerge(ctx, r.cloneDir(n))
        return r.relaunchForConflictFix(ctx, p, issue, pr)  // see step 4
    }
    // Transient (network, fetch, etc.) — leave attempt unburned and retry next tick.
    return nil
}
```

This satisfies "a network error should not burn a conflict-fix attempt" and "leave working tree clean".

### 4. `internal/loop/automerge.go` — extract / share `relaunchSession`

`relaunchSession` + `sessionRelaunchSpec` are already generic. Two minor adjustments:

- Allow it to be invoked from the CI-gate path. No structural move needed (Go doesn't care about file boundaries) — just add a thin wrapper `relaunchForConflictFix(ctx, p, issue, pr)` in `loop.go` (next to `relaunchForCIFix`) that builds the same `sessionRelaunchSpec` `pollAutoMerge`'s `MergeableNo` branch uses (`automerge.go:173-188`): `counterKey: conflictFixAttemptsKey`, `budget: p.MaxConflictFixes`, the merge-base-in body, `statBumpRelaunched: func() { r.stats.mergeConflictFixes++ }`.
- The CI-gate path has the clone available (still on disk in the CI-pending state), so the `ensureClone` re-seed in `relaunchSession` at `:296` is a cheap no-op. No special case needed.
- Update the comment at `automerge.go:254` ("Called from pollAutoMerge") to acknowledge the CI-gate caller.

`MaxConflictFixes` exhaustion already escalates via `r.fail(...)` with a budget-exhausted comment (`automerge.go:264-268`) — acceptance criterion satisfied for free.

### 5. `internal/loop/cleanup` — extend `cleanup` to drop `conflictFixAttemptsKey`

`cleanup` (loop.go:1553) already deletes `ciFixAttemptsKey` and `mergeFixActiveKey` but not `conflictFixAttemptsKey`. Add it so a healed/merged issue doesn't leave a stale counter behind. (Strictly orthogonal but trivial and avoids confusion for future tests.)

## Tests (`internal/loop/loop_test.go`)

New cases, all under the existing CI-gate fixture (`codeWithCIGatePrompt`, with `MaxConflictFixes` set):

- `TestCIGateConflictRelaunches`: CI pending + `MergeableNo` → no watchdog escalation; issue moves back to `loop/code-in-process`; `conflictFixAttemptsKey == "1"`; comment matches "merge conflict … resuming". Lock written.
- `TestCIGateConflictBudgetExhausted`: same as above but `conflictFixAttemptsKey` pre-seeded to `MaxConflictFixes` → escalation to `NeedSupervisor` with "budget exhausted" comment.
- `TestCIGateUnknownMergeabilityWaits`: CI pending + `MergeableUnknown` (first observation) → stays in CI-gate, no relaunch, `unknownMergeabilityCountKey` incremented to "1".
- `TestCIGateUnknownMergeabilityNudgesAfterCap`: CI pending + `MergeableUnknown` with the counter at the cap → conflict-fix relaunch fires (matches the `pollAutoMerge` UNKNOWN nudge behaviour).
- `TestCIGateFixSyncConflictRoutesToConflictFix` (modifies behaviour of an existing pattern): CI failure + `SyncBranch` returns error + working tree has unmerged paths → conflict-fix relaunch, not escalation; `conflictFixAttemptsKey == "1"`; `ciFixAttemptsKey` not bumped.
- `TestCIGateFixSyncTransientErrorRetries`: CI failure + `SyncBranch` returns error + no unmerged paths (simulate by leaving the clone clean) → no escalation, no counters bumped, no relaunch — the next tick will retry.

For the last two, the test harness already overrides `r.SyncBranch` (see `loop_test.go:2367`); add a `HasUnmergedPaths` hook on `Runner` (`func(dir) (bool, error)`) mirroring `SyncBranch` so tests can simulate the working-tree state without touching real git. Default to `clone.HasUnmergedPaths`.

The existing `TestCIGateFixSyncFailureEscalates` (`loop_test.go:2393`) needs to be replaced — its assertion (sync error always escalates) is the behaviour this issue is undoing.

## Out of scope

- Changing `relaunchSession`'s own `_ = r.syncBranch(...)` swallow in `automerge.go:312`. The conflict-fix path already expects the working tree to be in flux. Touching it would expand the change set without addressing the reported bug.
- Plan-prompt PRs. The plan-PR conflict flow lives in `reconcilePlanPRs` and is unrelated to the CI-gate state machine.
- Hand-resolving PR #264 itself. Once this lands the next tick will heal it; no manual intervention needed.
