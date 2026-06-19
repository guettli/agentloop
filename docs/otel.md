# OpenTelemetry receiver and CI viewer

The agentloop daemon embeds an OTLP/HTTP receiver and a static HTML viewer for
CI pipeline traces. Dagger pipelines (or any OpenTelemetry exporter) can
point at it and the resulting traces show up at `/ci/<traceID>` on the
existing Web UI listener.

## Enabling the receiver

Both endpoints (`POST /v1/traces`, `POST /v1/logs`) are off by default. The
daemon enables them when **both** of these environment variables are set:

- `DATABASE_URL` — libpq-style connection string for the Postgres database
  that stores spans and logs (e.g. `postgres://user:pass@host:5432/agentloop?sslmode=disable`).
- `AGENTLOOP_OTEL_TOKEN` — Bearer credential clients must send in the
  `Authorization` header. At least 32 random characters is a reasonable
  baseline; the receiver is exposed on the same listener as the rest of the
  Web UI and inherits its network posture.

If exactly one of the two is set, the daemon refuses to start — the
combination is a configuration bug we surface immediately rather than
silently disabling.

## Pointing Dagger at it

Set the standard OpenTelemetry environment variables before running `dagger
call`:

```sh
export OTEL_EXPORTER_OTLP_ENDPOINT=https://agentloop.example.com
export OTEL_EXPORTER_OTLP_HEADERS="Authorization=Bearer $AGENTLOOP_OTEL_TOKEN"
export OTEL_EXPORTER_OTLP_PROTOCOL=http/protobuf
dagger -m .dagger call check --source=.
```

OTLP/JSON (`OTEL_EXPORTER_OTLP_PROTOCOL=http/json`) is also accepted; pick
whichever your exporter prefers.

## Viewing runs

- `GET /ci/` — the index page lists the most recent runs (root span name,
  service, status, duration, link to the trace page). Traces whose root span
  hasn't arrived yet are omitted.
- `GET /ci/<traceID>` — the static HTML page for a single run. The span
  tree is collapsible and the per-span logs hide behind a `Logs` toggle so
  noisy steps don't drown out the rest of the page.

## Storage

Spans and logs land in two Postgres tables — `otel_spans` and `otel_logs` —
created on first connect. The schema is intentionally small and keeps OTLP
resource attributes denormalised onto each row so the viewer can reconstruct
a full trace with a single `SELECT ... WHERE trace_id = $1`.

A retention sweep runs hourly and deletes spans and logs older than 30 days.
