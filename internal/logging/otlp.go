package logging

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"go.opentelemetry.io/contrib/bridges/otelslog"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlplog/otlploghttp"
	otellog "go.opentelemetry.io/otel/log/global"
	"go.opentelemetry.io/otel/sdk/log"
	"go.opentelemetry.io/otel/sdk/resource"
	semconv "go.opentelemetry.io/otel/semconv/v1.27.0"

	"github.com/guettli/agentloop/internal/buildinfo"
	"github.com/guettli/agentloop/internal/otlpauth"
)

// otlpShutdownTimeout bounds the final log flush, for the same reason the trace
// flush is bounded: worth a couple of seconds, never worth hanging a rollout.
const otlpShutdownTimeout = 5 * time.Second

// serviceName must match internal/tracing.ServiceName. Logs and spans are
// joined on service.name + trace_id in the viewer, so a mismatch would quietly
// break correlation.
const serviceName = "agentloop"

// setupOTLP builds a LoggerProvider that ships log records over OTLP to the
// configured endpoint (in production the in-cluster OTel collector), and
// returns the slog.Handler that feeds it.
//
// Why this exists: slog alone writes to stderr, which reaches `kubectl logs`
// and nothing else. The collector forwards these records to the fleet log
// store (Grafana Loki), where they are queryable beside every other tenant's
// logs.
//
// Returns (nil, no-op) when no OTLP endpoint is configured, which is the normal
// state for the local subcommands.
func setupOTLP(ctx context.Context) (slog.Handler, func(context.Context) error, error) {
	noop := func(context.Context) error { return nil }

	// OTEL_LOGS_EXPORTER=none disables OTLP log export while leaving traces
	// (their own setup, unaffected; OTEL_TRACES_EXPORTER=none is the twin in
	// internal/tracing) alone. It is set once a node-level
	// collector scrapes this Pod's stdout: shipping the same lines a second
	// time over OTLP would double them in the log store. "none" is the standard
	// OpenTelemetry SDK convention for "export this signal nowhere".
	if strings.EqualFold(os.Getenv("OTEL_LOGS_EXPORTER"), "none") {
		return nil, noop, nil
	}

	if os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT") == "" && os.Getenv("OTEL_EXPORTER_OTLP_LOGS_ENDPOINT") == "" {
		return nil, noop, nil
	}

	var expOpts []otlploghttp.Option
	client, err := otlpauth.HTTPClient()
	if err != nil {
		return nil, noop, fmt.Errorf("logging: build OTLP auth client: %w", err)
	}
	if client != nil {
		expOpts = append(expOpts, otlploghttp.WithHTTPClient(client))
	}

	exp, err := otlploghttp.New(ctx, expOpts...)
	if err != nil {
		return nil, noop, fmt.Errorf("logging: build OTLP log exporter: %w", err)
	}

	// Same resource as internal/tracing: WithFromEnv picks up
	// OTEL_RESOURCE_ATTRIBUTES, which is where the deployment sets
	// tenant=agentloop. For logs that is only a hint: the reference
	// collector overwrites `tenant` with its cluster name (vps) before Loki
	// indexes it, and Loki's gateway picks the real tenant from its login.
	res, err := resource.New(ctx,
		resource.WithFromEnv(),
		resource.WithTelemetrySDK(),
		resource.WithAttributes(
			semconv.ServiceName(serviceName),
			semconv.ServiceVersion(buildinfo.Get().Version),
			attribute.String("agentloop.pod", os.Getenv("POD_NAME")),
		),
	)
	if err != nil {
		return nil, noop, fmt.Errorf("logging: build resource: %w", err)
	}

	lp := log.NewLoggerProvider(
		log.WithProcessor(log.NewBatchProcessor(exp)),
		log.WithResource(res),
	)
	otellog.SetLoggerProvider(lp)

	// The bridge reads the span from each record's context itself, so a log
	// emitted inside a tick lands on that tick's trace in the viewer.
	h := otelslog.NewHandler(serviceName, otelslog.WithLoggerProvider(lp))

	return h, func(ctx context.Context) error {
		ctx, cancel := context.WithTimeout(ctx, otlpShutdownTimeout)
		defer cancel()
		return lp.Shutdown(ctx)
	}, nil
}

// minLevelHandler drops records below min before they reach the wrapped
// handler, independent of any other sink's level.
//
// It exists for the OTLP sink specifically. The stderr level is deliberately
// operator-tunable (AGENTLOOP_LOG_LEVEL) because `kubectl logs` at debug is how
// you watch a misbehaving Pod — but debug records are not worth shipping to and
// storing in the log store: they were ~98% of every log row there, almost all of
// it dashboard-tick noise (webui: issues() built and friends). Flooring the
// OTLP sink at info keeps stderr as verbose as the operator wants while the
// telemetry backend only ever receives info and above.
type minLevelHandler struct {
	slog.Handler
	min slog.Level
}

func (h minLevelHandler) Enabled(ctx context.Context, l slog.Level) bool {
	if l < h.min {
		return false
	}
	return h.Handler.Enabled(ctx, l)
}

// WithAttrs and WithGroup must re-wrap: slog clones a handler via these, and a
// bare embedded promotion would return the inner handler and silently drop the
// floor.
func (h minLevelHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return minLevelHandler{Handler: h.Handler.WithAttrs(attrs), min: h.min}
}

func (h minLevelHandler) WithGroup(name string) slog.Handler {
	return minLevelHandler{Handler: h.Handler.WithGroup(name), min: h.min}
}

// fanout dispatches every record to each handler.
//
// stderr stays in the list even when OTLP is on: `kubectl logs` is the first
// thing anyone reaches for when a Pod is misbehaving, and it must not go quiet
// because the telemetry backend is the thing that broke.
type fanout struct {
	handlers []slog.Handler
}

func (f *fanout) Enabled(ctx context.Context, l slog.Level) bool {
	for _, h := range f.handlers {
		if h.Enabled(ctx, l) {
			return true
		}
	}
	return false
}

func (f *fanout) Handle(ctx context.Context, r slog.Record) error {
	var firstErr error
	for _, h := range f.handlers {
		if !h.Enabled(ctx, r.Level) {
			continue
		}
		// Each handler gets its own clone: a handler may retain or mutate the
		// record, and slog.Record shares its attribute backing array.
		if err := h.Handle(ctx, r.Clone()); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func (f *fanout) WithAttrs(attrs []slog.Attr) slog.Handler {
	out := make([]slog.Handler, len(f.handlers))
	for i, h := range f.handlers {
		out[i] = h.WithAttrs(attrs)
	}
	return &fanout{handlers: out}
}

func (f *fanout) WithGroup(name string) slog.Handler {
	out := make([]slog.Handler, len(f.handlers))
	for i, h := range f.handlers {
		out[i] = h.WithGroup(name)
	}
	return &fanout{handlers: out}
}
