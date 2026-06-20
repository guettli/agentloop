# OpenTelemetry Collector for agentloop

The agentloop daemon does not accept OTLP itself. It expects a sidecar
OpenTelemetry Collector (contrib distribution) to:

1. Terminate OTLP/HTTP from Dagger pipelines, the agentloop process and any
   other producer (Bearer-token auth via the `bearertokenauth` extension).
2. Batch the data through `memory_limiter` + `batch` processors.
3. Write spans, logs and metrics into ClickHouse using the upstream
   `clickhouseexporter` (default tables: `otel_traces`, `otel_logs`,
   `otel_metrics`).

The agentloop daemon then queries those tables read-only via `CLICKHOUSE_DSN`
to render the `/ci/<traceID>` viewer.

## Local stack

```sh
export AGENTLOOP_OTEL_TOKEN=$(openssl rand -hex 32)
docker compose -f contrib/otel-collector/docker-compose.yaml up
```

This brings up a single-node ClickHouse (ports `8123`, `9000`) and a
Collector (port `4318`). Producers point at `http://localhost:4318` with
`Authorization: Bearer $AGENTLOOP_OTEL_TOKEN`; the daemon points at
`clickhouse://default@localhost:9000/otel`.

See [`docs/otel.md`](../../docs/otel.md) for the production deployment notes.
