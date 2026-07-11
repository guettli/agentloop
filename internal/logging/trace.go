package logging

import (
	"context"

	"go.opentelemetry.io/otel/trace"
)

// traceIDs returns the trace and span ids carried by ctx, if any.
//
// This is the whole point of doing the slog migration before the tracing one:
// once every log call passes a context, correlation costs nothing at the call
// sites. A log line emitted inside a span lands beside that span in the
// waterfall instead of in a separate stream nobody joins by hand.
//
// Before the tracer provider is installed this returns false for every
// context, so the fields are simply absent — there is no ordering requirement
// between logging.Setup and tracing setup.
func traceIDs(ctx context.Context) (traceID, spanID string, ok bool) {
	if ctx == nil {
		return "", "", false
	}
	sc := trace.SpanContextFromContext(ctx)
	if !sc.IsValid() {
		return "", "", false
	}
	return sc.TraceID().String(), sc.SpanID().String(), true
}
