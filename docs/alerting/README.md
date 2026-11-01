# Alerting agentloop with Prometheus + Alertmanager

agentloop has two, complementary alert delivery paths:

- **shoutrrr** (in-process): the daemon sends a per-event message to the
  channels configured in a repo's **Supervisor notify URLs**. Zero extra
  infrastructure, and the only path that can carry a specific issue's title and
  URL in the body. See
  [docs/features.md → Supervisor notifications](../features.md#supervisor-notifications).
- **Prometheus + Alertmanager** (metric-backed): the daemon exposes gauges and
  counters at `GET /metrics` (and pushes them over OTLP — see
  [docs/otel.md](../otel.md)); Prometheus evaluates alert rules over them and
  Alertmanager routes, dedups and silences the results. This is the better fit
  once you already run that stack, and it also catches a *dead process* (no more
  ticks), which the in-process notifier cannot report.

Use whichever suits your deployment — or both. They read the same three
conditions; nothing forces a choice.

## Prometheus rules

[`agentloop.rules.yml`](agentloop.rules.yml) contains ready-to-load rules for
loop liveness, idle, stuck and NeedSupervisor. Point Prometheus at agentloop's
`/metrics` and reference the file:

```yaml
# prometheus.yml
scrape_configs:
  - job_name: agentloop
    static_configs:
      - targets: ["agentloop:8080"] # host:port serving GET /metrics

rule_files:
  - agentloop.rules.yml
```

## Alertmanager route

Point Prometheus at Alertmanager and route the alerts to a receiver. This
example sends everything to a Slack channel and pages on `severity=page`:

```yaml
# alertmanager.yml
route:
  receiver: slack
  group_by: [alertname, loop]
  routes:
    - matchers: [severity="page"]
      receiver: slack-page

receivers:
  - name: slack
    slack_configs:
      - api_url: https://hooks.slack.com/services/T000/B000/XXXX
        channel: "#agentloop"
  - name: slack-page
    slack_configs:
      - api_url: https://hooks.slack.com/services/T000/B000/XXXX
        channel: "#agentloop-oncall"
```

## What each rule maps to

| Rule | Condition | shoutrrr equivalent |
| --- | --- | --- |
| `AgentloopLoopNotTicking` | `time() - agentloop_tick_last_finish_timestamp_seconds` too large | *(none — process is down)* |
| `AgentloopIdle` | `increase(agentloop_tick_idle_alerted_total[…]) > 0` | idle alert |
| `AgentloopStuck` | `increase(agentloop_tick_stuck_alerted_total[…]) > 0` | stuck / credential-outage alert |
| `AgentloopNeedsSupervisor` | `agentloop_issues_need_supervisor > 0` | NeedSupervisor alert |
| `AgentloopReviewerDown` | `agentloop_reviewer_hold > 0` | "review agent cannot start" notification |
| `AgentloopProbeDown` | `agentloop_probe_hold > 0` | "capability probe failing — loop paused" notification |

`agentloop_reviewer_hold` is the gauge for a **parked review lane**: the
reviewing agent cannot start at all, so the loop stopped dispatching reviews
instead of escalating every issue that reached one (see
[the review step](../label-state-machine.md#when-the-reviewer-cannot-start)).
It is the only alertable signal that condition produces, precisely because the
park escalates nothing — `agentloop_issues_need_supervisor` stays flat while
work piles up at the review label. Paging on it means: a human has to fix the
reviewer (its credentials, its model id, or the prompt's `tool:`); coding
continues meanwhile, and the lane releases itself once a review run starts.
The per-tick `agentloop_tick_reviewer_held_total` /
`agentloop_tick_reviewer_held_skipped_total` counters say how many issues the
park has touched.

`agentloop_probe_hold` is the same kind of gauge for a **parked loop**: the
repo's capability probe (`preflightCommands`) failed on two runs in a row, and
since the probe is identical for every issue of the loop, the loop stopped
dispatching instead of letting each issue burn its infra budget and escalate
(#1481). Again the park escalates nothing, so this is the only signal. Paging
on it means: fix the environment the probe checks (an unreachable build engine,
a missing SDK) or the probe itself. Issues wait at their input labels; the loop
re-probes every 30 minutes and resumes once a run passes the probes.
`agentloop_tick_probe_held_total` counts the runs that hit the parked probe.

The one thing a metric cannot carry is the per-issue title and URL: the
`agentloop_issues_need_supervisor` gauge is a per-loop count of OPEN labelled
issues, so its alert points you at the repo's NeedSupervisor issue list rather
than a specific issue, and it clears when the last one is cleared or closed.
A tick that cannot list the escalations (forge outage, expired token) records
nothing, so the gauge keeps its last measured value and the alert keeps firing
instead of resolving on a fake 0 (#1478). If the daemon restarts during such an
outage, the series is absent until the first successful listing. The outage
itself shows on `agentloop_tick_errors_total` (every failed tick counts) and,
when it stops all work, on `AgentloopStuck`.
When that link matters, keep a shoutrrr URL configured alongside the metric
alert.

## Diagnostic series (not alerts)

These exist to answer performance questions from VictoriaMetrics instead of by
exec-ing into the pod. They are deliberately *not* alert sources — nothing here
has a sensible threshold — but every one is a number that had to be obtained by
hand during the work in guettli/agentloop#1452, which is why it is now exported.

> **Series names below are copied from the live exposition, not from the Go
> identifiers.** The Prometheus exporter appends the unit and the counter
> suffix, so the instrument `agentloop.go.allocated` with unit `By` exports as
> `agentloop_go_allocated_bytes_total`. The first version of this page wrote
> the names by hand and got five of seven wrong; PromQL name selectors are
> exact, so each one was a silently empty graph. If you add a series, scrape
> `/metrics` and copy what you see.

### Go runtime

| Series | Use |
| --- | --- |
| `agentloop_go_allocated_bytes_total` | `rate()` is the **allocation rate** — the churn signal. Diagnosing #1452 meant computing this by dividing `TotalAlloc` from a pprof dump by the pod's uptime, twice, to tell "the fix contained the symptom" (2.38 GiB/min unchanged) from "the fix worked" (0.64 GiB/min after the subscriber gate). |
| `agentloop_go_freed_bytes_total` | With `allocated`, bounds live growth. |
| `agentloop_go_heap_live_bytes` / `agentloop_go_sys_bytes` | Live set vs mapped footprint. The *gap* is the diagnosis: 422 MiB mapped against 38 MiB live meant unreturned spans and a scavenger question, not a leak and not GC failing to keep up. `heap_live` is `/gc/heap/live:bytes`, i.e. what the last GC marked — deliberately **not** `HeapAlloc`, which also counts dead-but-unswept objects and so sawtooths by up to 80% with GC phase on a daemon that churns this hard. |
| `agentloop_go_heap_released_bytes` | Mapped but handed back to the OS. `sys - heap_released` is the footprint `GOMEMLIMIT` actually governs. |
| `agentloop_go_gc_cpu_time_seconds_total` | Cumulative GC CPU seconds. **Not a fraction on its own** — see the query below. |
| `agentloop_go_cpu_time_seconds_total` | The denominator for the above: `GOMAXPROCS` integrated over wall-clock. |
| `agentloop_go_goroutines` | Cheap leak smell test. |
| `agentloop_go_memory_limit_bytes` | `GOMEMLIMIT` in bytes, **absent when no limit is set** (so a headroom ratio goes absent instead of dividing by zero). |

```promql
# allocation rate, the single best "is this process churning" number
rate(agentloop_go_allocated_bytes_total[5m])

# GC CPU as a FRACTION. Both legs are needed: /cpu/classes/* is CPU-seconds
# across all Ps, so the GC leg alone lands in [0, GOMAXPROCS] and reading it
# as a percentage overstates GC cost 8x on the current node.
rate(agentloop_go_gc_cpu_time_seconds_total[5m])
  / rate(agentloop_go_cpu_time_seconds_total[5m])

# how close to GOMEMLIMIT, which is what actually precedes an OOM kill.
# sys, not heap_live: the limit governs everything the runtime maps, minus
# what it has returned. Using heap_live here understates by ~11x -- that is
# the 422 MiB vs 38 MiB gap above.
(agentloop_go_sys_bytes - agentloop_go_heap_released_bytes)
  / agentloop_go_memory_limit_bytes
```

### Web-UI event sweep

The SSE poller walks every issue of every loop and was **85% of the daemon's
total allocation**, entirely invisible as a metric — it had to be found in a
pprof alloc profile and its fix verified the same way.

| Series | Use |
| --- | --- |
| `agentloop_webui_sweep_duration_seconds` | Cost of one sweep, labelled `sweep="dashboard"\|"issues"`. The `dashboard` sweep reports duration and allocation but no issue count; its issue walk happens inside the `Data` helpers, so the count is attributed to `issues` rather than invented. |
| `agentloop_webui_sweep_issues_total` | Issues walked. Only ever carries `sweep="issues"`. |
| `agentloop_webui_sweep_allocated_bytes_total` | Bytes allocated during the sweep. This is the series that answers #1452's actual question, since every number there is an allocation number and duration cannot stand in for one. Process-wide, so other goroutines leak in — fine while the sweep dominates, but it is not a profiler. |
| `agentloop_webui_sweep_skipped_total` | Sweeps skipped because nobody was subscribed. |
| `agentloop_webui_sse_subscribers` | Live SSE subscribers. Written on **both** branches, so it reflects reality rather than only ever reading zero. |

```promql
# bytes allocated per issue walked -- the number the remaining readIssue work
# is trying to move, and the reason the allocation counter exists
rate(agentloop_webui_sweep_allocated_bytes_total{sweep="issues"}[30m])
  / rate(agentloop_webui_sweep_issues_total[30m])

# seconds per issue walked
rate(agentloop_webui_sweep_duration_seconds_sum{sweep="issues"}[30m])
  / rate(agentloop_webui_sweep_issues_total[30m])
```

The skip counter and the subscriber gauge make the gate **auditable**. Its whole
premise is "nobody is watching, so skip the sweep", and the only way that
premise was checked in production the first time was by eyeballing a goroutine
count:

```promql
# gate effectiveness: fraction of poll cycles that skipped the sweep
rate(agentloop_webui_sweep_skipped_total[1h])
  / (rate(agentloop_webui_sweep_skipped_total[1h])
     + sum without(sweep) (
         rate(agentloop_webui_sweep_duration_seconds_count{sweep="issues"}[1h])))
```

The `sum without(sweep)` is not decoration. `sweep_skipped_total` carries no
`sweep` label while `sweep_duration_seconds_count` does, and a binary operator
only pairs samples whose label sets match exactly -- so without it the
expression matches nothing and returns **no data**, which on a dashboard is
indistinguishable from "the gate never engages". Verified against production:
the bare form returns nothing, this form returns 0.995.

The `{sweep="issues"}` filter is load-bearing and the denominator must not be a
`sum()` over both labels. A non-skipped cycle records *two* duration
observations (dashboard and issues), so an unfiltered count double-counts the
active side and understates the saving by ~1.6x at a 50/50 duty cycle. The
`issues` sweep is the one that fires exactly once per non-skipped cycle and
never on the skip path, which is what makes it the right denominator.

Note also that this ratio cannot reach 1: an idle daemon still re-runs
`tickDashboard` every `idleDashboardInterval` to keep the REST snapshot warm, so
a perfectly idle poller tops out around 0.92 at the default 5s poll interval.
Startup contributes two more ungated sweeps (`Poller.Run`'s first tick and
`WarmDashboard`).

A ratio near zero with `sse_subscribers > 0` is not a bug — it is the
all-or-nothing-on-tab-presence property of the gate (one logged-in tab anywhere
restores the full cost), now measurable instead of argued.
