# Observability: logs, metrics, traces

AgentLoop is an OpenTelemetry *producer*. It can emit all three signals —
logs, metrics and traces — over OTLP. Traces are disabled fleet-wide
(`OTEL_TRACES_EXPORTER=none`, and no trace store exists since 2026-12-10):
nothing read them, and the `/ci/` trace viewer that used to render them has
been removed. agentloop has no log UI of its own either; the `/explore` SQL
workbench went with the ClickHouse it read.

In production, the daemon and worker Pods emit OTLP to an in-cluster
buffering OpenTelemetry Collector (`http://otel-collector.agentloop.svc:4318`),
with **no auth header**. The collector queues to disk and forwards over
WireGuard: logs to **Grafana Loki** on the monitoring cluster, through the Loki
chart's nginx gateway (`loki-gateway`, HTTP basic auth, OTLP path `/otlp`), and
metrics to VictoriaMetrics. The collector holds the push credential, not
agentloop; the gateway sets the Loki tenant from that login, so a producer
cannot write into another tenant. Tenants are clusters (`tc`, `p16`, `vps`);
agentloop's logs land under `vps`. (The reference deployment currently sets
`OTEL_LOGS_EXPORTER=none` on the daemon and workers and lets the cluster's
node log agent ship their stdout JSON through the same collector, so its OTLP
push carries the metrics.)

Until 2026-12-31 logs went through **otelhouse**, a multi-tenant OTLP gateway
that verified a per-tenant JWT (`OTLP_JWT`, sent as `Authorization: Bearer`).
otelhouse and its JWTs are retired; agentloop's old tenant `agentloop` is now
`vps` (lines written before 2026-12-31 are under the Loki tenant `fake`).

```
 agentloop daemon / worker                    Dagger, other producers
   • traces  (tracing, off)                                │
   • metrics (metrics)                                     │
   • logs    (logging)                                     │
            │                                              │
            └──── OTLP/HTTP (in-cluster, no auth) ─────────┘
                                │
                                ▼
                   in-cluster otel-collector
                     • disk-backed buffering queue
                     • holds the Loki push credential
                     • sets tenant=vps
                                │
                    ┌───────────┴───────────┐
              (logs)│                       │ (metrics)
                    ▼                       ▼
         loki-gateway (nginx)        VictoriaMetrics
          • basic auth                      │
          • tenant = login                  │ PromQL (forge-API usage panel)
                    │                       ▼
                    ▼                agentloop daemon
              Grafana Loki
                 (logs)
                    │
                    │ LogQL over HTTP (read-only, $LOKI_URL)
                    ▼
          operators, worker agents
```

## Configuration

Point the exporters at the in-cluster collector; no headers are needed:

```sh
export OTEL_EXPORTER_OTLP_ENDPOINT="http://otel-collector.agentloop.svc:4318"
export OTEL_EXPORTER_OTLP_PROTOCOL="http/protobuf"
export OTEL_RESOURCE_ATTRIBUTES="tenant=agentloop"
```

`OTEL_RESOURCE_ATTRIBUTES=tenant=agentloop` is a leftover name that only ends
up as a label on the metrics. It is not a trust boundary and does not pick the
Loki tenant: the collector overwrites the log resource's `tenant` with `vps`,
and the gateway takes the real tenant from its login.

agentloop needs no credential to export. Whatever authentication the log
store wants belongs in the collector, not in agentloop's environment. (The
exporters still honour a standard `OTEL_EXPORTER_OTLP_HEADERS`, so a setup
that sends straight to an authenticating OTLP endpoint can put its header
there.)

To keep the endpoint (metrics and logs need it) but drop one signal, use the
standard SDK switch for that signal: `OTEL_TRACES_EXPORTER=none` stops span
export, `OTEL_LOGS_EXPORTER=none` stops OTLP log export (case-insensitive).
With span export off, agentloop still generates trace and span ids (a tracer
provider that samples nothing and has no exporter) and the W3C propagator
still carries them, so log lines keep a `trace_id` and a worker's lines share
the `trace_id` of the tick that dispatched it.

**With no endpoint set, export is off and costs nothing.** That is the normal
state for the local subcommands (`doctor`, `init`, `status`). An unreachable
collector never keeps agentloop down: telemetry is not a dependency of doing
the work.

The daemon's only read-back is the forge-API usage panel, which reads
VictoriaMetrics through the optional `VICTORIAMETRICS_URL`. Logs are read in
Loki directly (see "Agents can query the production observability stack"
below); the daemon does not query them.

Logging has two knobs of its own:

| Variable | Values | Default |
| --- | --- | --- |
| `AGENTLOOP_LOG_FORMAT` | `json` \| `text` | `json` in the running service, `text` on a terminal |
| `AGENTLOOP_LOG_LEVEL` | `debug` \| `info` \| `warn` \| `error` | `info` |

The format default is environment-sensitive rather than fixed: the daemon
runs headless, where a parser wants JSON; `doctor` / `init` /
`status` run in front of a human, where JSON is hostile. `debug` also turns
on `source` (file:line).

## The three signals

### Logs

Every log record passes through a redacting handler before it reaches any
writer. Log lines are assembled from forge payloads, agent output and error
strings, all of which can carry a token; redacting at the handler means a
call site *cannot* forget to.

Records also carry the active trace context, so a line emitted inside a span
(or in a worker that inherited a `traceparent`) carries `trace_id` and
`span_id`, which groups the lines of one run. This works with span export off:
the ids are generated and propagated, only the spans themselves are dropped.

Records fan out to **stderr and OTLP**. stderr stays in the list even when
OTLP is on: local logs are the first thing anyone reaches for when the
service misbehaves, and they must not go quiet because the telemetry backend
is the thing that broke.

### Metrics

AgentLoop records its counters, gauges and histograms into one OpenTelemetry
`MeterProvider` per process, feeding **two readers**:

- a **Prometheus exporter**, scraped at `GET /metrics` on `daemon` / `serve`
  (Prometheus text exposition; unauthenticated, like the probes, because a
  scraper carries no session cookie);
- an **OTLP periodic reader** that *pushes* the same meters to the collector
  whenever `OTEL_EXPORTER_OTLP_ENDPOINT` (or
  `OTEL_EXPORTER_OTLP_METRICS_ENDPOINT`) is set — the same switch that turns
  tracing on, with the same resource (`service.name=agentloop` plus whatever
  `OTEL_RESOURCE_ATTRIBUTES` carries).

Nothing scrapes agentloop on the backend's behalf; the push is how meters
reach VictoriaMetrics. With the endpoint unset the MeterProvider keeps
only the Prometheus reader, so `/metrics` works identically with nothing
else deployed.

The registry is process-local: counters accumulate from the first tick after
start and reset to zero on restart. `rate()` / `increase()` handle the
reset.

Several instruments exist specifically to be alerted on:
`agentloop_tick_last_finish_timestamp_seconds` (loop liveness),
`agentloop_tick_idle_alerted_total` / `agentloop_tick_stuck_alerted_total`
(the idle and credential-outage detectors), and
`agentloop_issues_need_supervisor` (a per-loop gauge of open issues carrying
the `NeedSupervisor` label), and `agentloop_reviewer_hold` (1 while the loop's
review lane is parked because the reviewing agent cannot start — a condition
that deliberately escalates nothing, so no other instrument moves for it), and
`agentloop_probe_hold` (1 while the whole loop is paused because the repo's
capability probe keeps failing — likewise escalation-free).
`agentloop_model_proxy_tokens_total` and
`agentloop_model_proxy_requests_total` meter the tokens that runs use through
the model proxy, per loop and model (see
[KUBERNETES.md](../KUBERNETES.md#model-proxy-the-api-key-stays-in-the-daemon)).
[`docs/alerting/`](alerting/) ships ready-to-load
Prometheus rules and an Alertmanager route example for all six — the
metric-backed alternative to the in-process shoutrrr notifier described in
[docs/features.md](features.md#supervisor-notifications).

### Traces

Off fleet-wide: deployments set `OTEL_TRACES_EXPORTER=none`. `Setup` then
installs a tracer provider with a `NeverSample` sampler and no exporter, the
same as when no OTLP endpoint is set. Spans are never recorded or sent, but
each one gets valid ids, which is what keeps `trace_id` on log lines and the
`TRACEPARENT` handed to workers. The instrumentation below stays in the code.

## agentloop's trace instrumentation

When span export is on, this is what agentloop emits:

- **The tick is the root span.** `loop.Runner.Run` opens `tick` (attribute
  `agentloop.loop`), and everything the tick does hangs under it. The span's
  status carries the tick's outcome.
- **Forge calls are child spans.** Every forge HTTP request is recorded as a
  child span with method / route / status / duration. Span names use a
  normalised route — not the raw path — because the raw path carries issue
  numbers and one span name per issue is a cardinality bomb (the same reason
  the metric labels are templated).
- **Agent runs stay on the same trace.** A tick dispatches a worker; the
  worker, running in a separate process, clones the repo and runs the
  agent. The trace context is stamped onto the worker at start, so the
  multi-minute, cross-process part of a run — the part that is actually
  hard to debug — is one waterfall instead of two unrelated traces.
- **Log lines join the trace.** The logging layer reads the span from the
  context, so a log emitted inside a span carries `trace_id`/`span_id`.

## Health probes

The Web UI server exposes three unauthenticated probe endpoints (an
orchestrator's probe carries no session cookie, and they leak nothing —
`ok`, or a store error):

| Endpoint | Checks |
| --- | --- |
| `GET /livez` | **Nothing external.** If the mux can answer, the process is alive. |
| `GET /readyz` | The config DB (a real query) and the passkey store directory. |
| `GET /healthz` | Alias of `/livez`. |

Liveness depends on nothing on purpose. If it pinged VictoriaMetrics or the
config DB, an outage in either would fail the probe, the orchestrator would
restart the daemon, the dependency would still be down, and the daemon
would crash-loop — turning someone else's outage into ours while destroying
the in-flight tick and the adopted worker jobs.

VictoriaMetrics is checked by **neither** probe. It backs only the forge-API
usage panel, which is a nice-to-have: with it down the daemon still receives
webhooks, still runs ticks, still dispatches agents. Failing readiness on it
would pull the webhook receiver out of the load balancer and silently stop
deliveries over a broken panel.

## Producing telemetry from another process

Any process configured with the same `OTEL_EXPORTER_OTLP_*` env vars lands
its logs in the same Loki, under the collector's tenant (`vps`). Spans are
dropped fleet-wide (the collector discards them), so pointing Dagger here
gets you its logs, not a trace:

```sh
export OTEL_EXPORTER_OTLP_ENDPOINT="http://otel-collector.agentloop.svc:4318"
export OTEL_EXPORTER_OTLP_PROTOCOL=http/protobuf
dagger -m .dagger call check --source=.
```

OTLP/JSON (`OTEL_EXPORTER_OTLP_PROTOCOL=http/json`) is accepted too; pick
whichever your exporter prefers.

### AgentLoop's own CI

AgentLoop's GitHub CI runs on GitHub-hosted runners and **exports no
telemetry**. The runners can't reach the in-cluster collector, and no OTLP
credential exists as a GitHub secret (#1012). Before the open-source flip it
ran on self-hosted runners in the cluster and posted a `/ci/<TRACE_ID>` trace
link per run (#1062); both that link and the viewer are gone.

## Agents can query the production observability stack

Beyond agentloop's own telemetry, worker agents can read the **production
observability stack** live — the same VictoriaMetrics (metrics), Grafana Loki
(logs) and Parca (CPU profiles) the weekly `monitoring-report` reviews —
instead of only reading a pre-generated report (issue #1132). There are no
traces to query.

VictoriaMetrics' Prometheus API and Loki's HTTP API are reached with `curl`;
the worker image bakes `grpcurl` for Parca's ConnectRPC API, enforced by
`agentloop doctor --profile worker`. VictoriaMetrics and Parca take no
credentials. Loki sits behind its authenticating gateway: `LOKI_URL` embeds
the read-only `reader` login (`http://reader:<password>@…`), which can query
every tenant (`tc`, `p16`, `vps`, and `fake` for lines before 2026-12-31);
multi-tenant results carry a `__tenant_id__` label. Treat `LOKI_URL` as a
secret — never print or log it. The endpoints are injected by the operator as env vars on the `agentloop-worker-env`
convention Secret (`VICTORIAMETRICS_URL`, `LOKI_URL`, `PARCA_ADDR`) — see
[worker-secrets.md](worker-secrets.md) for the key table and `AGENTS.md` for the
query recipes. Access is read-only and optional: absent the Secret keys, agents
simply cannot query, and nothing else changes.

## The forge API budget dashboard

The agentloop UI does not render arbitrary meters, but the daemon exposes
a purpose-built "GitHub API budget" dashboard at `/forge-api` (issue #632).
It reads the forge HTTP call counters and `X-RateLimit-*` gauges the daemon
collects in-memory and surfaces:

- calls per hour, broken down by op / route / repo, over a rolling window;
- the live rate-limit headroom per (loop, repo, resource);
- a straight-line projection of when the remaining budget hits zero at the
  current burn rate, with a loud banner when the projection falls under 10
  minutes (or remaining under 10% of the limit) — so an operator sees
  exhaustion coming before a 403 lands.

Underneath it sits a **"Historical usage (VictoriaMetrics)"** panel: pick a
window (1h / 24h / 7d / 30d) and a group-by (`op`, `route`, `repo` or
`loop`) and the panel ranks the top-N callers over that window (issue
#645). It reads back the `agentloop_forge_api_requests_total` counter the
daemon **pushed over OTLP**, out of VictoriaMetrics (`VICTORIAMETRICS_URL`) — so unlike the
in-memory budget panel it survives restarts and reaches back days. The
endpoint is `GET /api/v1/forge-api/usage`; it returns `503` with
`code: "usage-store-not-configured"` when the daemon has no usage store
wired (and `504` with `code: "usage-store-timeout"` when the query times out),
so the SPA can render a clean "not configured" state.

## Storage and retention

Logs land in Grafana Loki. The index labels are `service_name`,
`k8s_namespace_name`, `k8s_pod_name`, `k8s_container_name`, `tenant` and
`host_name`; every other OTLP resource or log attribute is kept as structured
metadata and filtered after the stream selector (`{service_name="agentloop"} |
component="daemon"`).

Retention is owned by the Loki deployment. The daemon runs no purge loop.
