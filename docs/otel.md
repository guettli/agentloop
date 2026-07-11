# Observability: logs, metrics, traces

agentloop is both an OpenTelemetry *producer* and an OpenTelemetry *reader*.
It emits all three signals — logs, metrics and traces — over OTLP, and it reads
spans and logs back out of ClickHouse to render the CI viewer at
`/ci/<traceID>`.

There is **no collector in agentloop's namespace**. The daemon talks OTLP
directly to the multi-tenant **otelhouse gateway**, which authenticates the
tenant, stamps the tenant attribute and writes into a ClickHouse cluster shared
by all tenants.

```
 agentloop daemon / scheduler / worker Pods        Dagger, other producers
   • traces  (internal/tracing)                             │
   • metrics (internal/metrics)                             │
   • logs    (internal/logging)                             │
            │                                               │
            └──────── OTLP/HTTP + Bearer <tenant JWT> ──────┘
                                │
                                ▼
                   otelhouse-gateway.otelhouse.svc:4318
                     • verifies the EdDSA tenant JWT
                     • stamps ResourceAttributes['tenant']
                     • stock clickhouseexporter
                                │
                                ▼
                     shared ClickHouse (otelhouse)
                       otel_traces / otel_logs /
                       otel_metrics_* — contrib schema
                                │
                                │ SQL, read-only, user `agentloop_ro`
                                │ (row policies scope rows to tenant=agentloop)
                                ▼
                          agentloop daemon
                            • /ci/<traceID> viewer (spans + logs)
                            • /forge-api historical usage panel (metrics)
```

## Configuration

Export is the standard OTel environment, read by the SDK itself. In the
reference Kubernetes deployment (`contrib/k8s/agentloop.yaml`):

```sh
export OTEL_EXPORTER_OTLP_ENDPOINT="http://otelhouse-gateway.otelhouse.svc:4318"
export OTEL_EXPORTER_OTLP_PROTOCOL="http/protobuf"
export OTEL_EXPORTER_OTLP_HEADERS="Authorization=Bearer $OTLP_JWT"
export OTEL_RESOURCE_ATTRIBUTES="tenant=agentloop"
```

- **`OTLP_JWT`** is the per-tenant EdDSA JWT, held in the `agentloop-secrets`
  Secret and injected as an env var. The gateway verifies it and derives the
  tenant from the *verified claim* — a producer cannot forge a foreign tenant
  by setting `OTEL_RESOURCE_ATTRIBUTES=tenant=someone-else`, because the
  gateway overwrites `ResourceAttributes['tenant']`. Without `OTLP_JWT` the
  gateway rejects the export and the signal is silently lost (telemetry never
  fails the work).
- **With no endpoint set, export is off and costs nothing.** That is the normal
  state for the local subcommands (`doctor`, `init`, `status`). An unreachable
  gateway never keeps agentloop down: telemetry is not a dependency of doing
  the work.

Read-back is `CLICKHOUSE_DSN`, pointing at the same shared ClickHouse as the
read-only `agentloop_ro` user:

```sh
export CLICKHOUSE_DSN="clickhouse://agentloop_ro:READPW@clickhouse.otelhouse.svc:9000/otel?dial_timeout=10s"
```

`CLICKHOUSE_DSN` is **mandatory** for `daemon` and `serve` (issue #646):
agentloop depends on the otelhouse ClickHouse infra with no fallback, so an
empty DSN or an unopenable DSN is a hard startup failure. Isolation on the read
side is *not* a separate database — it is ClickHouse **row policies** on
`ResourceAttributes['tenant']`, so `agentloop_ro` sees only agentloop's rows of
the shared tables. `agentloop scheduler` does not read ClickHouse and does not
need the DSN.

Logging has two knobs of its own:

| Variable | Values | Default |
| --- | --- | --- |
| `AGENTLOOP_LOG_FORMAT` | `json` \| `text` | `json` in a Pod, `text` on a terminal |
| `AGENTLOOP_LOG_LEVEL` | `debug` \| `info` \| `warn` \| `error` | `info` |

The format default is environment-sensitive rather than fixed: the daemon and
scheduler only ever run in a Pod, where a parser wants JSON; `doctor` / `init` /
`status` run in front of a human, where JSON is hostile. Presence of
`KUBERNETES_SERVICE_HOST` decides. `debug` also turns on `source` (file:line).

## The three signals

### Logs

Everything goes through `log/slog` via `internal/logging` — the stdlib `log`
package is gone. Two things make the package more than a `slog.New` call:

- **Redaction happens in the handler.** Every message and every attribute value
  passes through `redact.Content` before it reaches any writer. Log lines are
  assembled from forge payloads, agent output and error strings, all of which
  can carry a token; redacting at the handler means a call site *cannot* forget
  to.
- **Trace correlation.** The handler reads the span out of the record's
  context, so a line emitted inside a span carries `trace_id` and `span_id` and
  lands next to that span in the `/ci/<traceID>` viewer. Call sites get this for
  free as long as they pass a context — which is why the code uses the
  `...Context` slog variants wherever a `ctx` is in scope.

Records fan out to **stderr and OTLP**. stderr stays in the list even when OTLP
is on: `kubectl logs` is the first thing anyone reaches for when a Pod
misbehaves, and it must not go quiet because the telemetry backend is the thing
that broke.

### Metrics

`internal/metrics` records agentloop's counters, gauges and histograms into one
OpenTelemetry `MeterProvider` per process, feeding **two readers**:

- a **Prometheus exporter**, scraped at `GET /metrics` on `daemon` / `serve`
  (Prometheus text exposition; unauthenticated, like the probes, because a
  scraper carries no session cookie);
- an **OTLP periodic reader** that *pushes* the same meters to the gateway
  whenever `OTEL_EXPORTER_OTLP_ENDPOINT` (or
  `OTEL_EXPORTER_OTLP_METRICS_ENDPOINT`) is set — the same switch that turns
  tracing on, with the same resource (`service.name=agentloop` plus whatever
  `OTEL_RESOURCE_ATTRIBUTES` carries).

Nothing scrapes agentloop on the cluster's behalf; the push is how meters reach
ClickHouse (`otel_metrics_sum` / `otel_metrics_gauge` / `otel_metrics_histogram`).
With the endpoint unset the MeterProvider keeps only the Prometheus reader, so
`/metrics` works identically with nothing else deployed.

The registry is process-local: counters accumulate from the first tick after
start and reset to zero on restart. `rate()` / `increase()` handle the reset.

### Traces

See "agentloop emits its own traces" below. Spans land in `otel_traces`, and
the log records emitted inside them in `otel_logs`, joined on `TraceId`.

## agentloop emits its own traces

agentloop was an OTel *reader* long before it was a producer: it rendered
Dagger's spans while emitting none of its own. It now emits.

- **The tick is the root span.** `loop.Runner.Run` opens `tick` (attribute
  `agentloop.loop`), and everything the tick does hangs under it. The span's
  status carries the tick's outcome.
- **Forge calls are child spans.** `internal/forgeapi.Transport` was already an
  `http.RoundTripper` recording method/route/status/duration — an `otelhttp` in
  miniature. It is now wrapped in the real one. Span names use
  `forgeapi.NormalizeRoute`, not the raw path, because the raw path carries
  issue numbers and one span name per issue is a cardinality bomb — the same
  reason the metric labels are templated.
- **Agent runs cross the Pod boundary on the same trace.** A tick dispatches a
  Job; a worker Pod, in another process on another node, clones the repo and
  runs the agent. `internal/k8s.injectTraceparent` stamps `TRACEPARENT` onto the
  worker container, and every OTel SDK reads it on startup. Without this the
  multi-minute, cross-Pod part of a run — the part that is actually hard to
  debug — is two unrelated traces. With it, the whole run is one waterfall in
  the `/ci/<traceID>` viewer that already exists.
- **Log lines join the trace.** `internal/logging` reads the span from the
  context, so a log emitted inside a span carries `trace_id`/`span_id`.

## Health probes

The Web UI server exposes three unauthenticated probe endpoints (the kubelet
carries no session cookie, and they leak nothing — `ok`, or a store error):

| Endpoint | Checks |
| --- | --- |
| `GET /livez` | **Nothing external.** If the mux can answer, the process is alive. |
| `GET /readyz` | The config DB (a real query) and the passkey store directory. |
| `GET /healthz` | Alias of `/livez`. |

Liveness depends on nothing on purpose. If it pinged ClickHouse or the config
DB, an outage in either would fail the probe, Kubernetes would restart the
daemon, the dependency would still be down, and the daemon would CrashLoop —
turning someone else's outage into ours while destroying the in-flight tick and
the adopted worker Jobs.

ClickHouse is checked by **neither** probe. It backs the CI viewer, which is a
nice-to-have: with it down the daemon still receives webhooks, still runs ticks,
still dispatches agents. Failing readiness on it would pull the webhook receiver
out of the Service and silently stop deliveries over a broken trace page. The
viewer returns its own 503 instead.

The reference Deployment wires `livez` as the liveness probe and `readyz` as the
readiness probe — see [KUBERNETES.md](../KUBERNETES.md).

## Producing telemetry from another process

Any process configured with the same `OTEL_EXPORTER_OTLP_*` env vars lands its
signals in the same ClickHouse, under the tenant its JWT claims — Dagger
pipelines included:

```sh
export OTEL_EXPORTER_OTLP_ENDPOINT="http://otelhouse-gateway.otelhouse.svc:4318"
export OTEL_EXPORTER_OTLP_PROTOCOL=http/protobuf
export OTEL_EXPORTER_OTLP_HEADERS="Authorization=Bearer $OTLP_JWT"
dagger -m .dagger call check --source=.
```

OTLP/JSON (`OTEL_EXPORTER_OTLP_PROTOCOL=http/json`) is accepted too; pick
whichever your exporter prefers.

## The forge API budget dashboard

The agentloop UI does not render arbitrary meters, but the daemon exposes a
purpose-built "GitHub API budget" dashboard at `/forge-api` (issue #632). It
reads the forge HTTP call counters and `X-RateLimit-*` gauges the daemon
collects in-memory (see `internal/metrics` and `GET /api/v1/forge-api/budget`)
and surfaces:

- calls per hour, broken down by op / route / repo, over a rolling window;
- the live rate-limit headroom per (loop, repo, resource);
- a straight-line projection of when the remaining budget hits zero at the
  current burn rate, with a loud banner when the projection falls under 10
  minutes (or remaining under 10% of the limit) — so an operator sees
  exhaustion coming before a 403 lands.

Underneath it sits a **"Historical usage (ClickHouse)"** panel: pick a window
(1h / 24h / 7d / 30d) and a group-by (`op`, `route`, `repo` or `loop`) and the
panel ranks the top-N callers over that window (issue #645). It reads back the
`agentloop_forge_api_requests_total` counter the daemon **pushed over OTLP**,
out of `otel_metrics_sum` (`internal/forgeusage`) — so unlike the in-memory
budget panel it survives restarts and reaches back days. The endpoint is
`GET /api/v1/forge-api/usage`; it returns `503` with
`code: "clickhouse-not-configured"` when the daemon has no usage store wired,
so the SPA can render a clean "not configured" state.

## Viewing runs

- `GET /ci/` — index of recent runs (root span name, service, status,
  duration, link to the trace page). Traces whose root span hasn't arrived
  yet are omitted.
- `GET /ci/<traceID>` — static HTML page for a single run. The span tree is
  collapsible and the per-span logs hide behind a `Logs` toggle so noisy
  steps don't drown out the rest of the page.

The read layer and the HTML renderer are the shared
`github.com/guettli/otelhouseview` `otelstore` + `ciview` packages, not
agentloop code. Only `internal/forgeusage` — the agentloop-specific
forge-API-usage query — lives here.

## Storage and retention

Spans, logs and metrics land in the contrib clickhouseexporter's `otel_traces`,
`otel_logs` and `otel_metrics_*` tables. Resource attributes are stored as
`Map(LowCardinality(String), String)`, so the viewer reconstructs a full trace
with a single `SELECT … WHERE TraceId = ?` per table — and the same map is what
the row policies filter on.

Retention is owned by the otelhouse ClickHouse TTL. The daemon runs no purge
loop.

## History

The daemon used to accept OTLP itself (`POST /v1/traces`, `POST /v1/logs`) into
Postgres, and later fronted ClickHouse with a per-namespace collector. Both are
gone: there is no OTLP receiver in agentloop, no `/v1/*` ingest path on
`agentloop.thomas-guettler.de`, and no collector in the namespace. Historical
data was not migrated; the retention window ages it out either way.
