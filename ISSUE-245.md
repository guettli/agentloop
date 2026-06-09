# Plan: Resolve `loop/plan-done` + `loop/code` Conflict by Label-Set Ordering

## Goal

Make `resolveMultiLoopOne` only auto-drop a stale `OutputLabel` when the surviving live label is **newer** than that `OutputLabel`. When timing data is unavailable, fall back to today's behaviour (drop the OutputLabel) so existing callers on Gitea/Forgejo/GitLab keep working unchanged. Quarantine when the OutputLabel is actually newer than the live label — that is the "freshly-set plan marker" case the issue calls out.

## 1. Add a label-timing capability to `Tracker`

`internal/tracker/tracker.go`

- New type:
  ```go
  type LabelEvent struct {
      Name      string    // label name
      Action    string    // "labeled" or "unlabeled"
      CreatedAt time.Time // time the event fired on the forge
  }
  ```
- New method on `Tracker`:
  ```go
  // ListIssueLabelEvents returns the chronological label-add/remove timeline
  // for the issue. Returns forges.ErrUnsupported when the forge backend does
  // not expose per-label timestamps. An empty slice (nil error) means the
  // forge supports the API but the issue has no recorded label events.
  ListIssueLabelEvents(ctx context.Context, number int) ([]LabelEvent, error)
  ```
- Sentinel: reuse `forges.ErrUnsupported` if available, otherwise define `tracker.ErrLabelTimingUnsupported`.

### Backend wiring (`internal/tracker/tracker.go`, `Client` methods)

- **GitHub**: the upstream `forges` lib (v0.5.1) does not expose label events. Implement directly with the underlying `go-github` client. Two options, prefer (a):
  - (a) `client.Issues.ListIssueEvents(ctx, owner, repo, number, …)` — keep only events whose `Event` is `"labeled"` or `"unlabeled"`, project to `LabelEvent{Name: e.Label.Name, Action: e.Event, CreatedAt: e.CreatedAt}`. Reach the `*github.Client` via a small accessor we add on the github forge backend, or by holding a parallel `*github.Client` in `tracker.Client` constructed from the same token/baseURL (already known to `Client`).
  - (b) raw HTTP `GET /repos/{owner}/{repo}/issues/{number}/events` using `Client.token` — simpler but duplicates auth/retry logic; prefer (a).
- **Gitea/Forgejo**: Forgejo and Gitea both support `GET /repos/{o}/{r}/issues/{n}/timeline` and return events of type `label`. Implement with raw HTTP against the bound base URL using `Client.token`. If a target Gitea version is known not to return labels in the timeline, return `ErrUnsupported`.
- **GitLab**: GitLab exposes `GET /projects/:id/resource_label_events`. If implementing now is out of scope, return `ErrUnsupported`; the loop logic must handle that gracefully.

If wiring all three backends balloons the diff, ship GitHub support first and return `ErrUnsupported` for the others — the fallback path keeps them working as today.

## 2. Apply the ordering check in the multi-loop sweep

`internal/loop/loop.go`

Rework `resolveMultiLoopOne` (~L458) so the decision uses timestamps:

1. As today, split `loopLabels(issue)` into `keep` (non-output) and `stale` (output) and quarantine when `len(keep) > 1`.
2. Before dropping `stale`, call `r.Tracker.ListIssueLabelEvents(ctx, issue.Number)`:
   - If it returns `ErrUnsupported` **or** an empty slice → keep today's behaviour (drop `stale`, post the existing comment). Reason: no ordering signal means we cannot prove the OutputLabel is fresh, and the sweep's documented contract is to clean stale outputs. Log once at DEBUG that timing was unavailable.
   - Otherwise, for each OutputLabel `o` in `stale`, find the latest `labeled` event for `o` and the latest `labeled` event for the single surviving `keep` label `k`:
     - If `keepLabeledAt > oLabeledAt` (live label is newer) → drop `o`. This is the natural forward case the issue calls out.
     - If `keepLabeledAt <= oLabeledAt` (the OutputLabel is the freshly-set marker) → **do not** drop `o`; quarantine via `quarantineOne` with a tailored note explaining the timeline conflict.
     - If we have no `labeled` event for either label (deleted history etc.), fall back to drop.
3. Stats: bump `r.stats.quarantined` in the new "OutputLabel is newer" branch; keep `r.stats.autoCleaned` for the drop branch.

The comment posted by `dropStaleOutputs` should still cite the dropped labels; no message change required.

## 3. Inline cleanup at pickup (optional, recommended)

`internal/loop/loop.go` — at the start of each prompt's per-issue handler (right after listing `InputLabel` issues, before doing real work), check `hasAny(issue, outputs)`. If true, call into the same ordering logic so we drop the stale OutputLabel inline rather than waiting for the next `resolveMultiLoop` tick. This avoids the brief window where the agent could run on an issue still carrying a stale `loop/plan-done`.

Implementation: extract the comparison into a helper `func (r *Runner) reconcileStaleOutputs(ctx, issue) error` shared by both the sweep and the inline path. Skip if the issue has `SupervisorLabel`. Keep this change minimal — it is purely a latency optimisation; the sweep remains the correctness guarantee.

## 4. Tests

`internal/loop/loop_test.go` (or new `internal/loop/multiloop_test.go`)

Use the existing fake tracker; extend it with an injectable `labelEvents map[int][]tracker.LabelEvent` and a `listLabelEventsErr` knob.

Cases to cover:
1. **Forward case, timing available** — issue has `loop/plan-done` (older) + `loop/code` (newer). After `resolveMultiLoop`, only `loop/code` remains; auto-clean comment posted; `stats.autoCleaned == 1`.
2. **Reverse case, timing available** — `loop/code` (older) + `loop/plan-done` (newer). After `resolveMultiLoop`, the issue is quarantined to `NeedSupervisor`; both labels preserved; `stats.quarantined == 1`.
3. **Timing unsupported** — `ListIssueLabelEvents` returns `ErrUnsupported`. Behaviour matches today: stale output dropped, `stats.autoCleaned == 1`.
4. **Timing supported but no events** — empty slice. Same as (3): drop, auto-clean.
5. **Sweep idempotency** — second `resolveMultiLoop` run in case (1) makes no additional changes / posts no duplicate comment.
6. **Inline pickup (if step 3 is implemented)** — issue carries both labels and is picked up by the code prompt; stale `loop/plan-done` is removed before the agent runs.

Backend-level tests for the GitHub timeline call belong in `internal/tracker/tracker_test.go` using `httptest` (mirroring existing patterns); a single happy-path test plus a 404→`ErrUnsupported` mapping test is enough.

## 5. Docs

- `README.md` — extend the existing multi-loop-resolution paragraph (search "stale OutputLabel") to mention the timing check and the supervisor-quarantine path when the OutputLabel is the newer label.
- Update `outputLabelDescription` / loop-flow notes only if the wording changes are user-visible.

## Files touched

- `internal/tracker/tracker.go` — new `LabelEvent`, `Tracker.ListIssueLabelEvents`, `Client.ListIssueLabelEvents` (GitHub + Gitea via raw HTTP, GitLab returns `ErrUnsupported` for now).
- `internal/loop/loop.go` — rewrite `resolveMultiLoopOne`; add `reconcileStaleOutputs` helper; optional inline call site.
- `internal/loop/loop_test.go` (or new file) — six scenarios above; extend fake tracker.
- `internal/tracker/tracker_test.go` — happy/unsupported tests for the GitHub backend.
- `README.md` — one-paragraph update.

## Out of scope

- A separate "freshness" check for non-output labels (e.g., two `Input`s) — those still go straight to `quarantineOne`.
- Reacting to `unlabeled` events. Only `labeled` events drive the ordering decision; an unlabeled-then-relabeled cycle is correctly captured by the latest `labeled` timestamp per label.

## Open question for reviewers

Acceptance says "behaviour on forges that don't expose label timing is **safe** (no incorrect label removal)." This plan keeps the current drop-on-unsupported behaviour for backward compatibility. The alternative — quarantine to `NeedSupervisor` whenever timing is unavailable — is stricter but will quarantine every multi-labelled issue on Gitea/GitLab today, which is likely too disruptive. Confirm the drop-as-fallback is acceptable, or specify a config knob (e.g. `Loop.RequireLabelTiming bool`) to opt into the strict path.
