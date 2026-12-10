// Package tracing installs the OpenTelemetry tracer provider.
//
// agentloop has been an OTel *reader* for a while — the CI viewer renders spans
// that Dagger pipelines wrote to ClickHouse — while emitting none of its own.
// This package makes it a producer, so a tick and the agent runs it dispatches
// show up in the same viewer, on the same trace, as the CI runs they trigger.
//
// Configuration is the standard OTEL_* environment, read by the SDK itself:
// OTEL_EXPORTER_OTLP_ENDPOINT, OTEL_EXPORTER_OTLP_HEADERS (the gateway's bearer
// or tenant JWT), OTEL_RESOURCE_ATTRIBUTES (the deployment already sets
// tenant=agentloop here, which is what row policies in the shared otelhouse
// ClickHouse, where configured, scope an instance's reads by).
//
// When AGENTLOOP_OTLP_TOKEN_FILE is set (see internal/otlpauth), the exporter
// presents the file's contents as a bearer token on every request rather than
// baking the static OTEL_EXPORTER_OTLP_HEADERS into the client — the projected
// ServiceAccount token the kubelet rotates hourly cannot survive being read
// once at pod start.
//
// Spans go straight to the multi-tenant otelhouse gateway — there is no
// collector in agentloop's namespace. The gateway verifies the JWT, stamps the
// tenant it claims and writes through the stock clickhouseexporter.
//
// With OTEL_EXPORTER_OTLP_ENDPOINT unset, Setup installs nothing and tracing is
// a no-op. That is the common case for the local CLI subcommands (doctor, init,
// status), which must not try to reach a gateway that is not there.
//
// OTEL_TRACES_EXPORTER=none (case-insensitive, the standard SDK convention for
// "export this signal nowhere") turns span export off too, while the shared
// endpoint stays set for metrics and logs. It mirrors OTEL_LOGS_EXPORTER=none
// in internal/logging, and is how a deployment drops traces without losing the
// other two signals.
package tracing

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.27.0"
	"go.opentelemetry.io/otel/trace"

	"github.com/guettli/agentloop/internal/buildinfo"
	"github.com/guettli/agentloop/internal/otlpauth"
)

// ServiceName is the service.name every span, log and metric from this process
// carries. It is what separates agentloop's own traces from the Dagger CI
// traces that share the ClickHouse tables.
const ServiceName = "agentloop"

// scopeName namespaces the tracer. Spans carry it as the instrumentation scope,
// so a query can tell "agentloop instrumented this" from "a library did".
const scopeName = "github.com/guettli/agentloop"

// shutdownTimeout bounds the final flush. A tick's spans are worth a couple of
// seconds on the way out, but never worth hanging a rollout on: SIGTERM has a
// grace period and exceeding it gets us SIGKILLed mid-flush anyway.
const shutdownTimeout = 5 * time.Second

// exportEnabled reports whether the environment asks for spans to be exported.
// OTEL_TRACES_EXPORTER=none wins over a configured endpoint: the endpoint is
// shared with metrics and logs, so it cannot be unset just to silence traces.
func exportEnabled() bool {
	if strings.EqualFold(os.Getenv("OTEL_TRACES_EXPORTER"), "none") {
		return false
	}
	return os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT") != "" || os.Getenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT") != ""
}

// Tracer returns the process tracer. Safe before Setup: the global provider
// defaults to a no-op, so instrumentation can be written unconditionally and
// call sites need no "is tracing on" branch.
func Tracer() trace.Tracer { return otel.Tracer(scopeName) }

// Setup installs the global tracer provider and the W3C propagator, and returns
// a shutdown function that flushes pending spans.
//
// The propagator is the load-bearing part for agentloop specifically: it is what
// serialises a span context into a traceparent header, which is how the trace
// survives the jump into a worker Pod (see internal/k8s.injectTraceparent) and
// into the forge HTTP calls a tick makes.
//
// A missing OTEL_EXPORTER_OTLP_ENDPOINT is not an error — it means "tracing off".
// So does OTEL_TRACES_EXPORTER=none, which is the only way to switch traces off
// when the endpoint is set because metrics and logs share it. Either way Setup
// returns a no-op shutdown and leaves the global no-op provider in place; the
// propagator is still installed.
func Setup(ctx context.Context) (shutdown func(context.Context) error, err error) {
	noop := func(context.Context) error { return nil }

	// The propagator goes in unconditionally, even when nothing is exported.
	// Extraction still works against a no-op provider, so a process that
	// inherits a traceparent (a worker Pod, say) can pull the ids out of it —
	// which is what lets internal/logging stamp trace_id onto that process's
	// log lines even though it emits no spans of its own.
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(
		propagation.TraceContext{},
		propagation.Baggage{},
	))

	if !exportEnabled() {
		return noop, nil
	}

	var opts []otlptracehttp.Option
	client, err := otlpauth.HTTPClient()
	if err != nil {
		return noop, fmt.Errorf("tracing: build OTLP auth client: %w", err)
	}
	if client != nil {
		opts = append(opts, otlptracehttp.WithHTTPClient(client))
	}

	exp, err := otlptracehttp.New(ctx, opts...)
	if err != nil {
		return noop, fmt.Errorf("tracing: build OTLP exporter: %w", err)
	}

	// WithFromEnv pulls in OTEL_RESOURCE_ATTRIBUTES, which is where the
	// deployment sets tenant=agentloop — the attribute ClickHouse row
	// policies (where configured) key on. Merging rather than replacing keeps
	// that working.
	res, err := resource.New(ctx,
		resource.WithFromEnv(),
		resource.WithTelemetrySDK(),
		resource.WithAttributes(
			semconv.ServiceName(ServiceName),
			semconv.ServiceVersion(buildinfo.Get().Version),
			attribute.String("agentloop.pod", os.Getenv("POD_NAME")),
		),
	)
	if err != nil {
		return noop, fmt.Errorf("tracing: build resource: %w", err)
	}

	tp := sdktrace.NewTracerProvider(
		sdktrace.WithBatcher(exp),
		sdktrace.WithResource(res),
	)
	otel.SetTracerProvider(tp)

	return func(ctx context.Context) error {
		ctx, cancel := context.WithTimeout(ctx, shutdownTimeout)
		defer cancel()
		return tp.Shutdown(ctx)
	}, nil
}
