package tracing

import (
	"context"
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
	before := otel.GetTracerProvider()

	shutdown, err := Setup(context.Background())
	if err != nil {
		t.Fatalf("Setup returned error: %v", err)
	}
	if err := shutdown(context.Background()); err != nil {
		t.Errorf("noop shutdown returned error: %v", err)
	}
	if tp := otel.GetTracerProvider(); tp != before {
		t.Errorf("Setup replaced the global tracer provider (%T); want it left alone", tp)
	}
	if _, ok := otel.GetTracerProvider().(*sdktrace.TracerProvider); ok {
		t.Error("an SDK tracer provider is installed; export must be off")
	}
	// The propagator goes in regardless: worker Pods rely on it to extract an
	// inherited traceparent for log correlation even with export off.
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
}

// TestSetupNoEndpoint: no OTLP endpoint means tracing off.
func TestSetupNoEndpoint(t *testing.T) {
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "")
	t.Setenv("OTEL_TRACES_EXPORTER", "")
	setupNoExport(t)
}

// TestSetupDisabledByTracesExporterNone: the endpoint is set (metrics and logs
// share it) but OTEL_TRACES_EXPORTER=none, in any case, keeps span export off.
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
