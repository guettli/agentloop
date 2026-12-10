// Package tracing installs the OpenTelemetry tracer provider.
//
// It makes agentloop a span producer, so a tick and the agent runs it
// dispatches land on one trace. A deployment that wants no traces sets
// OTEL_TRACES_EXPORTER=none (see Setup). Trace ids are still generated and
// carried into worker Pods, so the log lines of one run share a trace_id.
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
// With OTEL_EXPORTER_OTLP_ENDPOINT unset, span export is off. That is the
// common case for the local CLI subcommands (doctor, init, status), which must
// not try to reach a gateway that is not there.
//
// OTEL_TRACES_EXPORTER=none (case-insensitive, the standard SDK convention for
// "export this signal nowhere") turns span export off too, while the shared
// endpoint stays set for metrics and logs. It mirrors OTEL_LOGS_EXPORTER=none
// in internal/logging, and is how a deployment drops traces without losing the
// other two signals.
//
// Export off does not mean "no trace ids". Setup then installs an SDK provider
// that samples nothing and has no exporter (see idsOnlyProvider): spans are
// never recorded or sent, but each one still gets a valid trace and span id.
// Those ids are what stamps trace_id onto log lines and what the TRACEPARENT
// handed to a worker carries, so the log lines of one run stay grouped.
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

// idsOnlyProvider returns a tracer provider that records and exports nothing
// but still hands out valid span contexts. NeverSample drops every span at the
// sampling decision, after the SDK has generated its ids (a child keeps its
// parent's trace id); with no span processor there is nowhere for a span to go
// anyway. The global no-op provider is not enough: its spans carry an invalid
// span context, so a root tick span would have no trace_id for the logs and
// nothing to inject as TRACEPARENT.
func idsOnlyProvider() *sdktrace.TracerProvider {
	return sdktrace.NewTracerProvider(sdktrace.WithSampler(sdktrace.NeverSample()))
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
// A missing OTEL_EXPORTER_OTLP_ENDPOINT is not an error — it means "export
// off". So does OTEL_TRACES_EXPORTER=none, which is the only way to switch
// traces off when the endpoint is set because metrics and logs share it. Both
// cases behave the same: Setup installs idsOnlyProvider and the propagator, so
// ids are generated and propagated but no span is recorded or exported.
func Setup(ctx context.Context) (shutdown func(context.Context) error, err error) {
	noop := func(context.Context) error { return nil }

	// The propagator goes in unconditionally, even when nothing is exported:
	// it injects the TRACEPARENT a worker Pod gets and extracts it on the
	// other side, which is what lets internal/logging stamp the same trace_id
	// onto both processes' log lines.
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(
		propagation.TraceContext{},
		propagation.Baggage{},
	))

	if !exportEnabled() {
		tp := idsOnlyProvider()
		otel.SetTracerProvider(tp)
		return tp.Shutdown, nil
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
