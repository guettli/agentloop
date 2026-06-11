## Goal

Add a `loop="<name>"` label to the three forgemirror counters so multi-loop deployments can distinguish which loop is reconciling, marking dirty, and resyncing.

## Files to change

### 1. `internal/forgemirror/metrics.go`

No interface signature change required. The interface stays `ReconcileResult(result)`, `DirtyMarked()`, `Resynced(trigger)` — the loop name is baked into the adapter instance the daemon attaches, so forgemirror itself remains loop-agnostic.

### 2. `internal/metrics/metrics.go`

- Extend the three `Inc*` methods to take a `loop` arg as the first parameter:
  - `IncForgeReconcile(loop, result string)`
  - `IncForgeDirtyMarked(loop string)`
  - `IncForgeResync(loop, trigger string)`
- Render each series with a `loop` label, sorted alphabetically before the existing label (Prometheus convention):
  - `forgemirror_reconcile_total{loop="X",result="ok"} N`
  - `forgemirror_dirty_marked_total{loop="X"} N`
  - `forgemirror_resync_total{loop="X",trigger="startup"} N`
- This replaces the current `forgemirror_dirty_marked_total{} N` empty-label form — a one-time cosmetic break that's worth fixing now.
- HELP text stays the same; TYPE stays counter.

### 3. `mirrors.go`

- Change `forgeMetrics` to carry the loop name in addition to the registry:
  ```go
  type forgeMetrics struct {
      reg  *metrics.Registry
      loop string
  }
  func (f forgeMetrics) ReconcileResult(result string) { f.reg.IncForgeReconcile(f.loop, result) }
  func (f forgeMetrics) DirtyMarked()                  { f.reg.IncForgeDirtyMarked(f.loop) }
  func (f forgeMetrics) Resynced(trigger string)       { f.reg.IncForgeResync(f.loop, trigger) }
  ```
- Drop the `metrics forgeMetrics` field on `mirrorRegistry`; store the bare `*metrics.Registry` instead so per-loop adapters can be constructed in `build`.
- In `build(l, under)` (mirrors.go:140): construct `lm.metrics := forgeMetrics{reg: r.reg, loop: l.Name}` and use it for `m.AttachMetrics(lm.metrics)`.
- Stash that per-loop adapter on `loopMirror` (new field `metrics forgeMetrics`) so the two `Resynced` call sites outside `build` can use it:
  - `trackerFor` (mirrors.go:99): `lm.metrics.Resynced("startup")` instead of `r.metrics.Resynced(...)`.
  - `resyncAll` (mirrors.go:232): `lm.metrics.Resynced("periodic")` instead of `r.metrics.Resynced(...)`.
- Update `newMirrorRegistry` to take and store `*metrics.Registry` directly.

### 4. `internal/metrics/forge_test.go`

- Update calls to pass a loop name; assert the rendered series include the `loop` label (e.g. `forgemirror_reconcile_total{loop="agentloop",result="ok"} 2`).
- Add a case with two loops to prove they don't collide and render in sorted order.
- Keep the nil-safety test, passing a loop name.

### 5. `questions.md` (docs only, optional)

The example metrics lines (#163, #165–166) reference the unlabelled form. Update them to the new `{loop="..."}` form so the operator's mental model matches `/metrics`.

## Cardinality / scope notes

- One extra label, value space = configured loop count (typically ≤ a handful — `agentloop`, `sharedinbox`). Cardinality stays bounded.
- Existing labels (`result`, `trigger`) unchanged.
- No new metrics introduced; no histograms; ISSUE-329's broader metric expansion (`forgemirror_dirty_queue_depth`, `forgemirror_resync_seconds`, `source` label, etc.) is out of scope here.
- No backwards-compatibility shim — the unlabelled form is replaced in place. The PR description should call this out as a one-shot break for any operator dashboard that hard-coded the empty-label suffix.

## Test plan

- `go test ./internal/metrics/...` — updated `forge_test.go` covers per-loop rendering and sorted label order.
- `go build ./...` — confirms call-site updates in `mirrors.go` compile.
- Manual: run the daemon with two loops, hit `/metrics`, confirm each forgemirror counter appears once per active loop.
