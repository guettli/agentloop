package tracing

import (
	"context"
	"strings"
	"testing"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

// resetGlobals restores the process-wide provider and propagator a Setup call
// may have replaced, so tests do not leak into one another.
func resetGlobals(t *testing.T) {
	t.Helper()
	tp, prop := otel.GetTracerProvider(), otel.GetTextMapPropagator()
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator())
	t.Cleanup(func() {
		if otel.GetTracerProvider() != tp {
			otel.SetTracerProvider(tp)
		}
		otel.SetTextMapPropagator(prop)
	})
}

func setupNoExport(t *testing.T) {
	t.Helper()
	resetGlobals(t)

	shutdown, err := Setup(context.Background())
	if err != nil {
		t.Fatalf("Setup returned error: %v", err)
	}
	t.Cleanup(func() {
		if err := shutdown(context.Background()); err != nil {
			t.Errorf("shutdown returned error: %v", err)
		}
	})

	// The propagator goes in regardless: it carries TRACEPARENT into workers.
	fields := otel.GetTextMapPropagator().Fields()
	var hasTraceparent bool
	for _, f := range fields {
		if f == "traceparent" {
			hasTraceparent = true
		}
	}
	if !hasTraceparent {
		t.Errorf("W3C propagator not installed; fields = %v", fields)
	}

	// A root span (a tick) gets valid ids but is neither recorded nor
	// sampled, so nothing can be exported.
	ctx, span := Tracer().Start(context.Background(), "tick")
	defer span.End()
	sc := span.SpanContext()
	if !sc.IsValid() {
		t.Fatalf("root span context is invalid with export off; log lines would lose trace_id")
	}
	if span.IsRecording() {
		t.Error("span is recording; export is off, it must not be")
	}
	if sc.IsSampled() {
		t.Error("span is sampled; export is off, it must not be")
	}

	// Propagation injects a traceparent carrying that trace id (what the
	// dispatcher hands the worker Pod).
	carrier := propagation.MapCarrier{}
	otel.GetTextMapPropagator().Inject(ctx, carrier)
	tp := carrier.Get("traceparent")
	if tp == "" {
		t.Fatal("no traceparent injected with export off")
	}
	if !strings.Contains(tp, sc.TraceID().String()) {
		t.Errorf("traceparent %q does not carry trace id %s", tp, sc.TraceID())
	}

	// The worker side: extracting it and starting a span keeps the trace id.
	wctx := otel.GetTextMapPropagator().Extract(context.Background(), carrier)
	_, child := Tracer().Start(wctx, "worker")
	defer child.End()
	if got := child.SpanContext().TraceID(); got != sc.TraceID() {
		t.Errorf("worker span trace id = %s, want %s", got, sc.TraceID())
	}
}

// TestSetupNoEndpoint: no OTLP endpoint means export off, but ids still flow.
func TestSetupNoEndpoint(t *testing.T) {
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "")
	t.Setenv("OTEL_TRACES_EXPORTER", "")
	setupNoExport(t)
}

// TestSetupDisabledByTracesExporterNone: the endpoint is set (metrics and logs
// share it) but OTEL_TRACES_EXPORTER=none, in any case, keeps span export off
// while still generating and propagating ids.
func TestSetupDisabledByTracesExporterNone(t *testing.T) {
	for _, v := range []string{"none", "NONE", "None"} {
		t.Run(v, func(t *testing.T) {
			t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://collector.example:4318")
			t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "http://collector.example:4318/v1/traces")
			t.Setenv("OTEL_TRACES_EXPORTER", v)
			setupNoExport(t)
		})
	}
}

// TestSetupExportsWithEndpoint: with an endpoint and no opt-out, Setup installs
// an SDK provider. Building the exporter does not dial, so no collector is
// needed.
func TestSetupExportsWithEndpoint(t *testing.T) {
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://127.0.0.1:1")
	t.Setenv("OTEL_TRACES_EXPORTER", "otlp")
	t.Setenv("AGENTLOOP_OTLP_TOKEN_FILE", "")
	resetGlobals(t)

	shutdown, err := Setup(context.Background())
	if err != nil {
		t.Fatalf("Setup returned error: %v", err)
	}
	if _, ok := otel.GetTracerProvider().(*sdktrace.TracerProvider); !ok {
		t.Errorf("global tracer provider is %T; want *sdktrace.TracerProvider", otel.GetTracerProvider())
	}
	_ = shutdown(context.Background())
}
