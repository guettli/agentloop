// Package logging builds the process-wide slog logger.
//
// Two things make this more than a slog.New call:
//
//   - Redaction. Every message and every attribute value passes through
//     redact.Content before it reaches the writer. Log lines are assembled
//     from forge payloads, agent output and error strings, all of which can
//     carry a token; redaction at the handler means a call site cannot forget
//     it. redact.Content is idempotent and leaves clean strings byte-identical,
//     so this is safe to apply to everything.
//
//   - Trace correlation. Handle reads the OTLP span from the context, so a log
//     line emitted inside a span carries trace_id and span_id and lands next to
//     that span in the viewer. Call sites get this for free as long as they
//     pass a context — which is why the migration away from log.Printf uses
//     the ...Context variants wherever a ctx is in scope.
package logging

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strings"

	"github.com/guettli/agentloop/internal/redact"
)

// Options configures the logger. The zero value is valid and yields the
// production posture: JSON at info level.
type Options struct {
	// Level is the minimum level to emit. Defaults to info.
	Level slog.Level

	// JSON selects the JSON handler over the human-readable text one.
	JSON bool

	// AddSource stamps the file:line of the call site onto every record.
	AddSource bool
}

// OptionsFromEnv derives Options from the environment.
//
// The format default is deliberately environment-sensitive rather than a fixed
// constant: the daemon and scheduler only ever run in a Pod, where logs are
// scraped and shipped and JSON is what a parser wants; the other subcommands
// (doctor, init, status) run on a terminal in front of a human, where JSON is
// hostile. Detecting the Pod gets both right without the operator configuring
// anything. AGENTLOOP_LOG_FORMAT and AGENTLOOP_LOG_LEVEL override it.
func OptionsFromEnv() Options {
	o := Options{JSON: inCluster()}

	switch strings.ToLower(os.Getenv("AGENTLOOP_LOG_FORMAT")) {
	case "json":
		o.JSON = true
	case "text":
		o.JSON = false
	}

	if lvl := os.Getenv("AGENTLOOP_LOG_LEVEL"); lvl != "" {
		// Unparseable levels fall through to info rather than failing
		// startup: a typo in a log level must never keep the daemon down.
		var l slog.Level
		if err := l.UnmarshalText([]byte(lvl)); err == nil {
			o.Level = l
		}
	}

	o.AddSource = o.Level <= slog.LevelDebug
	return o
}

// inCluster reports whether the process is running inside a Kubernetes Pod.
// The API server always injects KUBERNETES_SERVICE_HOST into every container.
func inCluster() bool { return os.Getenv("KUBERNETES_SERVICE_HOST") != "" }

// Setup installs a logger built from the environment as the slog default, so
// the package-level slog.InfoContext/ErrorContext calls scattered across the
// codebase route through it.
//
// When an OTLP endpoint is configured, records fan out to stderr AND over OTLP
// to the otelhouse gateway, so a log line lands beside the span it was emitted
// under. stderr stays in the fan-out either way: `kubectl logs` is the first
// thing anyone reaches for when a Pod misbehaves, and it must not go quiet
// because the telemetry backend is the thing that broke.
//
// The returned shutdown flushes buffered log records. Call it with a context
// detached from the one SIGTERM cancels — see main.go.
func Setup(ctx context.Context) (*slog.Logger, func(context.Context) error) {
	o := OptionsFromEnv()
	ho := &slog.HandlerOptions{Level: o.Level, AddSource: o.AddSource}

	var stderr slog.Handler
	if o.JSON {
		stderr = slog.NewJSONHandler(os.Stderr, ho)
	} else {
		stderr = slog.NewTextHandler(os.Stderr, ho)
	}

	sinks := []slog.Handler{stderr}

	otlp, shutdown, err := setupOTLP(ctx)
	if err != nil {
		// Not fatal, and reported through the stderr-only logger we already
		// have: a telemetry backend that cannot be reached must not keep agentloop
		// down, and it must certainly not cost us stderr logging too.
		slog.New(&handler{Handler: stderr}).WarnContext(ctx, "OTLP log export disabled", "err", err)
	}
	if otlp != nil {
		// Floor the OTLP sink at info: never ship debug to the log store, even when
		// the operator turns stderr up to debug for `kubectl logs`. Honour a
		// higher configured level (e.g. warn) so raising the level still quiets
		// the backend too. See minLevelHandler for why debug is excluded.
		otlpLevel := o.Level
		if otlpLevel < slog.LevelInfo {
			otlpLevel = slog.LevelInfo
		}
		sinks = append(sinks, minLevelHandler{Handler: otlp, min: otlpLevel})
	}

	// The redacting handler wraps the fan-out rather than each sink, so
	// redaction and trace correlation happen exactly once and every sink
	// receives the same scrubbed record.
	l := slog.New(&handler{Handler: &fanout{handlers: sinks}})
	slog.SetDefault(l)
	return l, shutdown
}

// handler redacts every record and stamps trace correlation onto it.
type handler struct {
	slog.Handler
}

// Handle redacts the message and attributes, then adds trace_id / span_id when
// the context carries a recording span.
func (h *handler) Handle(ctx context.Context, r slog.Record) error {
	out := slog.NewRecord(r.Time, r.Level, redact.Content(r.Message), r.PC)

	r.Attrs(func(a slog.Attr) bool {
		out.AddAttrs(redactAttr(a))
		return true
	})

	if id, span, ok := traceIDs(ctx); ok {
		out.AddAttrs(slog.String("trace_id", id), slog.String("span_id", span))
	}

	return h.Handler.Handle(ctx, out)
}

func (h *handler) WithAttrs(attrs []slog.Attr) slog.Handler {
	red := make([]slog.Attr, len(attrs))
	for i, a := range attrs {
		red[i] = redactAttr(a)
	}
	return &handler{Handler: h.Handler.WithAttrs(red)}
}

func (h *handler) WithGroup(name string) slog.Handler {
	return &handler{Handler: h.Handler.WithGroup(name)}
}

// redactAttr scrubs one attribute.
//
// Strings are the obvious carrier, but errors are the dangerous one: almost
// every call site logs an err, and error strings routinely quote the URL or
// the response body that failed — which is exactly where a token hides. So
// errors are flattened to a redacted string rather than passed through to the
// handler's own formatting, which would bypass this.
func redactAttr(a slog.Attr) slog.Attr {
	v := a.Value.Resolve()

	switch v.Kind() {
	case slog.KindString:
		return slog.String(a.Key, redact.Content(v.String()))

	case slog.KindGroup:
		src := v.Group()
		dst := make([]any, 0, len(src))
		for _, ga := range src {
			dst = append(dst, redactAttr(ga))
		}
		return slog.Group(a.Key, dst...)

	case slog.KindAny:
		switch x := v.Any().(type) {
		case error:
			return slog.String(a.Key, redact.Content(x.Error()))
		case string:
			return slog.String(a.Key, redact.Content(x))
		case []string:
			out := make([]string, len(x))
			for i, s := range x {
				out[i] = redact.Content(s)
			}
			return slog.Any(a.Key, out)
		case fmt.Stringer:
			return slog.String(a.Key, redact.Content(x.String()))
		}
	}

	return a
}
