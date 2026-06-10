# Open questions surfaced while implementing ISSUE-329 (forge mirror)

These were hit during implementation. I made a reasonable decision for each and kept
going; flagged here for review. Each notes **Decision taken** so nothing is blocked.

## 1. Mirror + Reconciler lifecycle vs. the per-tick tracker

`scheduler.go:runLoopWithDispatcher` builds a fresh `tracker.New(...)` and a fresh
`loop.Runner` on **every tick** (called from `tickOnce`). The mirror, by contrast, must be
**process-lifetime per loop**: a PV-backed sqlite DB plus a long-lived Reconciler goroutine
with its own debounce ticker. We cannot open/close it per tick.

**Decision taken:** introduce a process-lifetime, per-loop registry (`forgemirror.Registry`)
created once in `daemon.go` and threaded into the scheduler options. `runLoopWithDispatcher`
asks the registry for the loop's `*tracker.CachedClient` (get-or-create: opens the DB, starts
the Reconciler, kicks off ColdSync on first use) instead of calling `tracker.New` directly.
The registry is closed on daemon shutdown. Non-daemon entrypoints (`runissue`, etc.) keep
using `tracker.New` directly — they are one-shot and do not benefit from a persistent mirror.

Open for review: is a registry owned by the daemon command acceptable, or do you want the
mirror lifecycle expressed differently (e.g. owned by the Runner with explicit Start/Stop)?

## 2. forgemirror metrics don't fit the tick-snapshot `metrics.Registry`

`internal/metrics` is built around a per-tick `Snapshot` of fixed integer fields folded in at
the end of each `Runner.Run`. forgemirror counters (hit/miss/reconcile/resync) are
**event-driven** and incremented by the Reconciler goroutine and CachedClient outside any tick.

**Decision taken:** add a small, separate, concurrency-safe labeled-counter facility to
`internal/metrics` (`Registry.AddForgeCounter(name, labels, delta)` + Render output) that the
mirror increments directly. It renders alongside the tick counters on `/metrics`. The mirror
depends only on a tiny `forgemirror.Metrics` interface so the package stays decoupled and
testable; the daemon passes a Registry-backed adapter.

Open for review: acceptable, or would you prefer the mirror counters live in their own
exposition path / package?

## 3. webhook handler → MarkDirty plumbing

The webhook HTTP handler lives in `internal/webui` and currently only calls
`s.cfg.OnWebhook(name)`. To mark resources dirty it needs the verified body and the loop's
mirror. The handler already reads + verifies the body.

**Decision taken:** add an optional `OnWebhookDirty func(loopName string, ev webhook.Event, body []byte)`
to `webui.Config`. The handler calls it after signature verification (and before the existing
`OnWebhook` wake). The daemon wires it to compute `webhook.ResourceKeys(ev, body)` and call
`MarkDirty` on the loop's mirror via the registry. `internal/webui` does not import
`forgemirror` — it only passes the verified event + body back out.
