package k8s

import (
	"context"
	"strings"
	"testing"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

// podSpecWithOneContainer is the shape the overlay functions hand to
// injectTraceparent: a PodSpec whose container[0] already carries the issue env.
func podSpecWithOneContainer() PodSpec {
	return PodSpec{
		"containers": []any{
			map[string]any{
				"name": "worker",
				"env":  []any{envVar("AGENTLOOP_ISSUE_NUMBER", "42")},
			},
		},
	}
}

// envOf returns container[0]'s env as name->value.
func envOf(t *testing.T, spec PodSpec) map[string]string {
	t.Helper()
	containers, _ := spec["containers"].([]any)
	if len(containers) == 0 {
		t.Fatal("podspec has no containers")
	}
	c0, _ := containers[0].(map[string]any)
	list, _ := c0["env"].([]any)

	out := map[string]string{}
	for _, e := range list {
		m, _ := e.(map[string]any)
		name, _ := m["name"].(string)
		val, _ := m["value"].(string)
		out[name] = val
	}
	return out
}

// withRecordingSpan returns a context carrying a real, sampled span, which is
// what a traced tick hands to Start.
func withRecordingSpan(t *testing.T) context.Context {
	t.Helper()
	otel.SetTextMapPropagator(propagation.TraceContext{})
	tp := sdktrace.NewTracerProvider(sdktrace.WithSampler(sdktrace.AlwaysSample()))
	t.Cleanup(func() { _ = tp.Shutdown(context.Background()) })

	ctx, span := tp.Tracer("test").Start(context.Background(), "tick")
	t.Cleanup(func() { span.End() })
	return ctx
}

// The point of the whole exercise: the worker Pod must inherit the tick's
// trace, so the cross-Pod agent run renders as one waterfall rather than two
// unrelated traces.
func TestInjectTraceparentCarriesTheTickTrace(t *testing.T) {
	ctx := withRecordingSpan(t)
	wantTraceID := traceIDFromContext(ctx)

	env := envOf(t, injectTraceparent(ctx, podSpecWithOneContainer()))

	tp := env[TraceparentEnv]
	if tp == "" {
		t.Fatal("no TRACEPARENT on the worker container")
	}
	// W3C format: version-traceid-spanid-flags
	if !strings.Contains(tp, wantTraceID) {
		t.Fatalf("TRACEPARENT %q does not carry the tick's trace id %q", tp, wantTraceID)
	}

	// The issue env must survive: injection appends, it does not replace.
	if env["AGENTLOOP_ISSUE_NUMBER"] != "42" {
		t.Errorf("injection clobbered the existing env: %v", env)
	}
}

// With tracing off there is no span to propagate. The worker must then start
// its own root trace exactly as it does today, so nothing may be injected.
func TestInjectTraceparentIsNoopWithoutASpan(t *testing.T) {
	otel.SetTextMapPropagator(propagation.TraceContext{})

	env := envOf(t, injectTraceparent(context.Background(), podSpecWithOneContainer()))

	if _, ok := env[TraceparentEnv]; ok {
		t.Fatalf("injected a TRACEPARENT with no active span: %v", env)
	}
	if env["AGENTLOOP_ISSUE_NUMBER"] != "42" {
		t.Errorf("no-op path altered the env: %v", env)
	}
}

// traceIDFromContext pulls the trace id out of ctx for the assertion above.
func traceIDFromContext(ctx context.Context) string {
	carrier := propagation.MapCarrier{}
	propagation.TraceContext{}.Inject(ctx, carrier)
	// traceparent = "00-<traceid>-<spanid>-01"
	parts := strings.Split(carrier["traceparent"], "-")
	if len(parts) < 2 {
		return ""
	}
	return parts[1]
}
