## Goal

Expose the existing `tickStats` counters as Prometheus metrics on `/metrics` (per-loop labels) and surface a compact "Loop health" panel on the Web UI dashboard so operators can see loop health at a glance and alert on rising failures.

## Constraints / scope

- Reuse the counter set already accumulated in `internal/loop/stats.go` — no new instrumentation in the loop body for this change.
- Add no new third-party dependency. Emit Prometheus text exposition format directly (a few hundred lines; trivial and avoids pulling `client_golang` into a project that has kept its dep footprint small — see `go.mod`).
- Metrics are observable only from long-running modes (`daemon`, `serve`). The single-shot `cron` invocation exits between ticks, so its counters cannot be scraped. Document this; do not attempt to write a textfile-collector exporter.

## Files to change

### 1. New package `internal/metrics` (new files)

- `internal/metrics/metrics.go` — concurrency-safe in-memory registry.
  - `type Registry struct { mu sync.Mutex; loops map[string]*LoopMetrics; started time.Time }`
  - `type LoopMetrics struct { counters map[string]float64; inputCounters map[string]float64; lastTickFinish time.Time; lastTickDurationSeconds float64; lastTickErrors int; ticksTotal uint64 }`
  - `func NewRegistry(now func() time.Time) *Registry`
  - `func (r *Registry) RecordTick(loopName string, snap Snapshot)` — adds the per-tick deltas from a value of type `Snapshot` (one int per stats field, plus `inputs map[string]int`, `duration time.Duration`, `err error`, `finishedAt time.Time`).
  - `func (r *Registry) Render(w io.Writer)` — writes Prometheus text format with `# HELP` and `# TYPE` lines; counters use `_total` suffix; labels `loop="<name>"`; input metrics also carry `label="<input-label>"`.
  - `func (r *Registry) Snapshot() []LoopSnapshot` — pure read for the UI panel; returns a stable, sorted slice keyed by loop name with the same numbers `/metrics` exposes (so the page and the scrape can never diverge).
  - `func (r *Registry) Handler() http.Handler` — wraps `Render` with `Content-Type: text/plain; version=0.0.4; charset=utf-8`.
- `internal/metrics/metrics_test.go` — table-driven test that records a couple of ticks for two loops and asserts the rendered text contains expected `# TYPE` lines, the right label set, monotonic counters, and the process-level metrics. Use `httptest` for the handler.

Exposed metric names (all `agentloop_*`, all cumulative `counter` unless noted):

- `agentloop_tick_started_total{loop}` and one per `tickStats` field: `finished_ok_total`, `finished_fail_total`, `orphans_total`, `hung_total`, `quarantined_total`, `auto_cleaned_total`, `ci_held_total`, `ci_passed_total`, `ci_failed_total`, `ci_relaunched_total`, `supervisor_notified_total`, `issue_updated_total`, `pr_feedback_total`, `ci_workflow_issues_created_total`, `rate_limited_total`, `waiting_total`, `idle_alerted_total`, `merged_total`, `merge_conflict_fixes_total`, `waiting_for_review_total`.
- `agentloop_tick_input_total{loop,label}` — per-prompt input-label counter (from `tickStats.inputs`).
- `agentloop_tick_runs_total{loop}` — number of completed ticks.
- `agentloop_tick_errors_total{loop}` — ticks that returned a non-nil error from `Runner.Run`.
- `agentloop_tick_duration_seconds{loop}` (gauge) — last tick wall time.
- `agentloop_tick_last_finish_timestamp_seconds{loop}` (gauge) — Unix time of last tick completion (lets ops alert on "stalled loop" via `time() - this > N`).
- `agentloop_build_info{version,commit,go_version}` — value `1`; reuses `internal/buildinfo`.

### 2. `internal/loop/stats.go` (edit)

- Add `Snapshot()` method on `*tickStats` that returns an exported `Snapshot` struct mirroring every field (so the metrics package can consume the per-tick numbers without exporting all the unexported fields or importing `internal/loop` into `internal/metrics`).
- Either move `Snapshot` to a small new file `internal/loop/snapshot_export.go` or keep alongside `tickStats`; either is fine — keep next to the struct.
- Alternative considered: declare `Snapshot` inside `internal/metrics` and have `stats.go` import it. Rejected to avoid making `internal/loop` depend on a new sibling.

### 3. `internal/loop/loop.go` (edit)

- Add an optional `Metrics *metrics.Registry` field on `Runner` (nil = no-op; preserves test code that builds Runners without HTTP).
- In `Runner.Run`, capture `t0 := r.Now()` (or `time.Now()` if `r.Now` is nil), keep the existing `defer r.stats.log(...)` and add a second defer that calls `r.Metrics.RecordTick(...)` with the snapshot, the elapsed duration, the joined error, and `r.Now()` as finish time. Guard on `r.Metrics != nil`.
- No change to the counter-updating code anywhere else in the loop.

### 4. `internal/webui/server.go` + handlers (edit)

- Add a new field to `Config`: `Metrics *metrics.Registry` (nil-tolerant).
- In `routes()`, register `s.mux.HandleFunc("GET /metrics", s.handleMetrics)` (no `requireAuth`; Prometheus scrapers don't carry session cookies — the listener is expected to be bound to localhost or fronted by a TLS/auth proxy, matching the existing pattern for the Web UI bind address). When `cfg.Metrics == nil`, return 503 with a short message instead of registering nothing, so an operator hitting `/metrics` on a `serve` instance that wasn't wired up gets a clear error rather than 404.
- Add a `handleMetrics` method that delegates to `cfg.Metrics.Handler().ServeHTTP`.

### 5. Web UI dashboard panel (edit)

- New file `internal/webui/health.go` (or extend `data.go`) with a `MetricsView` struct that maps the registry snapshot into a per-loop row: counts of `started`, `finished_ok`, `finished_fail`, `merged`, `rate_limited`, `idle_alerted`, plus `LastTickAgo` (relative) and `LastTickDuration`.
- Extend `dashboardPage` with `Health []MetricsView` and populate it in `handleDashboard` from `s.cfg.Metrics.Snapshot()`. When `cfg.Metrics` is nil the slice is empty and the template skips the panel — matches the `serve`-without-metrics case.
- Add a "Loop health (since process start)" card in `templates/dashboard.html` between the existing summary strip and the loop list. One compact row per loop with the columns above and a tiny "stale" badge when `LastTickAgo > 2× interval` (interval not threaded today; use a hard default of 15 min, matching the safety-net cadence — keep it a named constant so it's easy to tune later). Link the loop name to `/loop/<name>` (already exists).
- No JS / no live refresh in this PR; users get fresh numbers on page reload. The htmx polling we already use on `loop.html` can be added in a follow-up if needed.

### 6. `daemon.go` (edit)

- Build a single `metrics.Registry` at startup, pass it into both `webui.Config{Metrics: reg}` and into each `loop.Runner` constructed inside `tickOnce`/`runAll`. To thread it without a parameter explosion, accept a `*metrics.Registry` argument in `runAll` and `runLoopWithDispatcher` (already takes `factory`; adding one more is acceptable). Outside-K8s `runAll` lives in `cron.go`; change its signature and update the cron call sites accordingly (`cron.go` passes nil — single-shot mode has no listener anyway).

### 7. `serve.go` (edit)

- `serve` is read-only and never invokes `Runner.Run`, so its `/metrics` would only show `build_info` plus the empty registry. Two options:
  - **Wire a registry anyway** so `agentloop serve` against a `daemon`'s data dir at least exposes the build info and an empty body. Cheap; do this.
  - Or document that metrics live on the daemon. Less helpful; skip.
  Add `Metrics: metrics.NewRegistry(time.Now)` to the `webui.New` call.

### 8. `cron.go` / `main.go` (edit)

- Update `runAll` signature to accept `*metrics.Registry` and pass nil from the cron entrypoint (single-shot does not surface metrics). No other behaviour change.

### 9. Tests

- `internal/metrics/metrics_test.go` as above.
- `internal/loop/stats_test.go` — add a test that `Snapshot()` carries every field through (regression guard against forgetting to extend the snapshot when a new counter is added).
- `internal/loop/loop_test.go` — extend the existing happy-path test to install a fake `*metrics.Registry` and assert `RecordTick` was called with the expected counts. Use a tiny in-package recorder interface if introducing the real registry into a unit test pulls too much; a `type tickRecorder interface { RecordTick(...) }` field on Runner keeps the loop package free of an `internal/metrics` import.
- `internal/webui/server_test.go` — GET `/metrics` returns 200 with `text/plain; version=0.0.4`, contains `# TYPE agentloop_tick_started_total counter`, and contains a sample line for a loop that has had at least one recorded tick. GET `/metrics` with `cfg.Metrics == nil` returns 503. Dashboard renders the Health panel only when the registry is non-empty.

### 10. Documentation

- `README.md` — add a short "Metrics" section under the existing Web UI / daemon docs: scrape `http://<addr>/metrics`, no auth on this endpoint, metric names, example alerts (`rate(agentloop_tick_finished_fail_total[15m]) > 0`, `time() - agentloop_tick_last_finish_timestamp_seconds > 1800`). Note explicitly that the single-shot `cron` mode does not expose metrics.

## Out of scope (call out in the PR description)

- Histogram of tick duration (counter + gauge is enough for the issue; histograms can come later if SLOs need them).
- Persisting counters across daemon restarts (Prometheus scrapers handle `counter` resets via `rate()`; persistence adds complexity for no operational gain here).
- Per-issue or per-prompt fan-out beyond what `tickStats.inputs` already carries.
- An htmx auto-refresh on the dashboard health card.
- Auth on `/metrics` — out of scope intentionally; operators bind to localhost or front with a proxy.
