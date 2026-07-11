# OpenTelemetry pipeline and CI viewer

The agentloop daemon embeds a static HTML CI viewer at `/ci/<traceID>`. The
viewer reads spans and logs from ClickHouse — written there by a sidecar
OpenTelemetry Collector that terminates OTLP from Dagger pipelines and any
other producer.

```
 Dagger / agentloop / future apps
            │ OTLP/HTTP (Bearer auth)
            ▼
   OpenTelemetry Collector  ──►  ClickHouse
     • otlphttp receiver         (otel_traces,
     • clickhouse exporter        otel_logs,
     • bearertokenauth            otel_metrics
     • batch / memory_limiter     — contrib schema)
            ▲
            │ SQL (read-only)
   agentloop daemon
     • CI viewer reads spans+logs from ClickHouse
```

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

Configuration is the standard OTel environment — `OTEL_EXPORTER_OTLP_ENDPOINT`,
`OTEL_EXPORTER_OTLP_HEADERS`, `OTEL_RESOURCE_ATTRIBUTES`. **With no endpoint
set, tracing is off and costs nothing**, which is the normal state for the local
subcommands (`doctor`, `init`, `status`). A collector that is unreachable never
keeps agentloop down: telemetry is not a dependency of doing the work.

## Breaking change from the previous Postgres-backed receiver

The `DATABASE_URL` + `AGENTLOOP_OTEL_TOKEN` opt-in mode is gone. The daemon no
longer exposes `POST /v1/traces` or `POST /v1/logs`, and the `otel_spans` /
`otel_logs` Postgres tables are no longer touched. Operators upgrade by:

1. Deploying an OpenTelemetry Collector (see
   [`contrib/otel-collector/`](../contrib/otel-collector/) for a docker-compose
   stack and config).
2. Re-pointing Dagger (and any other producer) at the Collector's `/v1/traces`
   and `/v1/logs` endpoints.
3. **Required**: setting `CLICKHOUSE_DSN` on the daemon. Issue #646 removed
   the "empty DSN silently disables the viewer" fallback — agentloop now
   depends on the otelhouse ClickHouse infra and refuses to start without it.
4. Removing `DATABASE_URL` and `AGENTLOOP_OTEL_TOKEN` from the daemon
   environment — the daemon no longer reads either.

Historical traces are not migrated. The 30-day retention window means data
ages out naturally either way.

## Daemon configuration

Set `CLICKHOUSE_DSN` to the clickhouse-go connection string for the cluster
the Collector writes to. The daemon needs read-only access to the
`otel_traces` and `otel_logs` tables in the configured database; a dedicated
ClickHouse user with `SELECT` privileges is recommended.

```sh
export CLICKHOUSE_DSN="clickhouse://reader:READPW@clickhouse:9000/otel?dial_timeout=10s"
```

`CLICKHOUSE_DSN` is mandatory (issue #646): agentloop depends on the
otelhouse ClickHouse infra with no fallback, so the daemon (and `agentloop
serve`) exits non-zero if the variable is unset or the DSN cannot be opened.

## Collector configuration

A worked example lives at
[`contrib/otel-collector/config.yaml`](../contrib/otel-collector/config.yaml).
Key choices:

- `bearertokenauth` terminates the `AGENTLOOP_OTEL_TOKEN` Bearer token at the
  Collector. The daemon no longer sees the token; producers continue to set
  `Authorization=Bearer $AGENTLOOP_OTEL_TOKEN` the same way.
- `memory_limiter` + `batch` smooth bursty CI traffic before the
  `clickhouseexporter` writes.
- `clickhouseexporter` with `create_schema: true` lets the Collector own the
  tables. `ttl: 720h` replaces the daemon's old hourly purge.

## Pointing Dagger at the Collector

Set the standard OpenTelemetry environment variables to the Collector's
endpoint (not the daemon's):

```sh
export OTEL_EXPORTER_OTLP_ENDPOINT=https://otel.example.com
export OTEL_EXPORTER_OTLP_HEADERS="Authorization=Bearer $AGENTLOOP_OTEL_TOKEN"
export OTEL_EXPORTER_OTLP_PROTOCOL=http/protobuf
dagger -m .dagger call check --source=.
```

OTLP/JSON (`OTEL_EXPORTER_OTLP_PROTOCOL=http/json`) is also accepted by the
contrib Collector; pick whichever your exporter prefers.

## Producing metrics from an arbitrary OTel SDK

The Collector pipeline already accepts metrics, so any process configured with
the same `OTEL_EXPORTER_OTLP_*` env vars lands its meters in ClickHouse's
`otel_metrics` table. Dagger does not export metrics today; the example here
is for a Go service using the OTel SDK:

```go
exporter, _ := otlpmetrichttp.New(ctx,
    otlpmetrichttp.WithEndpoint("otel.example.com"),
    otlpmetrichttp.WithHeaders(map[string]string{
        "Authorization": "Bearer " + os.Getenv("AGENTLOOP_OTEL_TOKEN"),
    }),
)
provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(sdkmetric.NewPeriodicReader(exporter)))
```

The agentloop UI does not render arbitrary meters yet, but the daemon
exposes a purpose-built "GitHub API budget" dashboard at `/forge-api`
(issue #632). It reads the forge HTTP call counters and `X-RateLimit-*`
gauges the daemon already collects in-memory (see `internal/metrics` and
`GET /api/v1/forge-api/budget`) and surfaces:

- calls per hour, broken down by op / route / repo, over a rolling window;
- the live rate-limit headroom per (loop, repo, resource);
- a straight-line projection of when the remaining budget hits zero at
  the current burn rate, with a loud banner when the projection falls
  under 10 minutes (or remaining under 10% of the limit) — so an operator
  sees exhaustion coming before a 403 lands.

Since the OTel metric SDK landed in `internal/metrics`, the daemon also
*pushes* the same meters over OTLP whenever `OTEL_EXPORTER_OTLP_ENDPOINT`
(or `OTEL_EXPORTER_OTLP_METRICS_ENDPOINT`) is set — the same switch that
turns tracing on, with the same resource (`service.name=agentloop` plus
whatever `OTEL_RESOURCE_ATTRIBUTES` carries). With the endpoint unset the
MeterProvider keeps only the Prometheus reader, so `/metrics` works
identically with no collector in sight.

For cross-process aggregation, or a persistent view across restarts,
scrape the daemon's `/metrics` endpoint into the OTel Collector (a
`prometheus` receiver on the same Collector) — the forge counters
(`agentloop_forge_api_requests_total`,
`agentloop_forge_api_ratelimit_remaining`) then land in ClickHouse's
`otel_metrics_sum`/`otel_metrics_gauge` tables the same way any other
meter would. The receiver is committed as part of
[`contrib/otel-collector/config.yaml`](../contrib/otel-collector/config.yaml);
point `AGENTLOOP_METRICS_ENDPOINT` at the daemon's `host:port` (default:
`agentloop:8080`).

The Web UI's `/forge-api` page then adds a **"Historical usage (ClickHouse)"**
panel underneath the live budget: pick a window (1h / 24h / 7d / 30d) and a
group-by (`op`, `route`, `repo` or `loop`) and the panel ranks the top-N
callers over that window (issue #645). The endpoint is
`GET /api/v1/forge-api/usage`; it returns `503` with
`code: "clickhouse-not-configured"` when the daemon has no `CLICKHOUSE_DSN`
so the SPA can render a clean "not configured" state.

## Viewing runs

- `GET /ci/` — index of recent runs (root span name, service, status,
  duration, link to the trace page). Traces whose root span hasn't arrived
  yet are omitted.
- `GET /ci/<traceID>` — static HTML page for a single run. The span tree is
  collapsible and the per-span logs hide behind a `Logs` toggle so noisy
  steps don't drown out the rest of the page.

## Storage

Spans and logs land in the contrib clickhouseexporter's `otel_traces` and
`otel_logs` tables. Resource attributes are stored as
`Map(LowCardinality(String), String)`, so the viewer can reconstruct a full
trace with a single `SELECT … WHERE TraceId = ?` per table.

Retention is owned by the Collector / ClickHouse TTL — the daemon does not
run a purge loop.
