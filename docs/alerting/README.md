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
