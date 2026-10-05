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

The one thing a metric cannot carry is the per-issue title and URL: the
`agentloop_issues_need_supervisor` gauge is a per-loop count, so its alert
points you at the repo's NeedSupervisor issue list rather than a specific issue.
When that link matters, keep a shoutrrr URL configured alongside the metric
alert.

## Diagnostic series (not alerts)

These exist to answer performance questions from VictoriaMetrics instead of by
exec-ing into the pod. They are deliberately *not* alert sources — nothing here
has a sensible threshold — but every one is a number that had to be obtained by
hand during the work in guettli/agentloop#1452, which is why it is now exported.

### Go runtime

| Series | Use |
| --- | --- |
| `agentloop_go_allocated_total` | `rate()` is the **allocation rate** — the churn signal. Diagnosing #1452 meant computing this by dividing `TotalAlloc` from a pprof dump by the pod's uptime, twice, to tell "the fix contained the symptom" (2.38 GiB/min unchanged) from "the fix worked" (0.64 GiB/min after the subscriber gate). |
| `agentloop_go_freed_total` | With `allocated_total`, bounds live growth. |
| `agentloop_go_heap_live` / `agentloop_go_sys` | Live set vs mapped footprint. The *gap* is the diagnosis: 422 MiB mapped against 38 MiB live meant unreturned spans and a scavenger question, not a leak and not GC failing to keep up. |
| `agentloop_go_gc_cpu_seconds_total` | `rate()` is the GC CPU fraction. Used to show the `GOMEMLIMIT` change cost ~0.6% CPU rather than causing a death spiral. |
| `agentloop_go_goroutines` | Cheap leak smell test. |
| `agentloop_go_memory_limit` | `GOMEMLIMIT` in bytes (0 = unset), so usage reads as a *fraction of the limit* on one graph rather than against a number remembered from the manifest. |

A useful pair of queries:

```promql
# allocation rate, the single best "is this process churning" number
rate(agentloop_go_allocated_total[5m])

# how close to GOMEMLIMIT, which is what actually precedes an OOM kill
agentloop_go_heap_live / agentloop_go_memory_limit
```

### Web-UI event sweep

The SSE poller walks every issue of every loop and was **85% of the daemon's
total allocation**, entirely invisible as a metric — it had to be found in a
pprof alloc profile and its fix verified the same way.

| Series | Use |
| --- | --- |
| `agentloop_webui_sweep_duration_seconds` | Cost of one sweep, labelled `sweep="dashboard"\|"issues"`. The `dashboard` sweep reports duration only; its issue walk happens inside the `Data` helpers, so the count is attributed to `issues` rather than invented. |
| `agentloop_webui_sweep_issues_total` | Issues walked. Divided by the sweep count, gives issues-per-sweep. |
| `agentloop_webui_sweep_skipped_total` | Sweeps skipped because nobody was subscribed. |
| `agentloop_webui_sse_subscribers` | Live SSE subscribers. |

The last two make the subscriber gate **auditable**. Its whole premise is
"nobody is watching, so skip the sweep", and the only way that premise was
checked in production the first time was by eyeballing a goroutine count:

```promql
# gate effectiveness: near 1 means the sweep is usually skipped
rate(agentloop_webui_sweep_skipped_total[1h])
  / (rate(agentloop_webui_sweep_skipped_total[1h])
     + sum(rate(agentloop_webui_sweep_duration_seconds_count[1h])))
```

A ratio near zero with `sse_subscribers > 0` is not a bug — it is the
all-or-nothing-on-tab-presence property of the gate (one logged-in tab anywhere
restores the full cost), now measurable instead of argued.
