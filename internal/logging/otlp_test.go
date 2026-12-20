package logging

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
)

// capture is a stand-in for the OTLP sink: it records what it was handed, so a
// test can assert what the second sink actually sees.
type capture struct {
	records []slog.Record
	attrs   []slog.Attr
}

func (c *capture) Enabled(context.Context, slog.Level) bool { return true }

func (c *capture) Handle(_ context.Context, r slog.Record) error {
	c.records = append(c.records, r)
	return nil
}

func (c *capture) WithAttrs(attrs []slog.Attr) slog.Handler {
	c.attrs = append(c.attrs, attrs...)
	return c
}

func (c *capture) WithGroup(string) slog.Handler { return c }

// The fan-out sits behind the redacting handler, so a secret must not reach
// EITHER sink. This is the test that would catch someone "optimising" by
// wrapping only stderr in the redactor.
func TestFanoutRedactsEverySink(t *testing.T) {
	var buf bytes.Buffer
	sink := &capture{}

	l := slog.New(&handler{Handler: &fanout{handlers: []slog.Handler{
		slog.NewJSONHandler(&buf, nil),
		sink,
	}}})

	l.Error("push failed", "err", "auth with "+ghToken+" rejected")

	if strings.Contains(buf.String(), ghToken) {
		t.Errorf("token reached the stderr sink: %s", buf.String())
	}
	if len(sink.records) != 1 {
		t.Fatalf("second sink got %d records, want 1", len(sink.records))
	}
	sink.records[0].Attrs(func(a slog.Attr) bool {
		if strings.Contains(a.Value.String(), ghToken) {
			t.Errorf("token reached the second sink: %v", a)
		}
		return true
	})
}

// stderr must keep working when the OTLP sink errors: kubectl logs is the first
// thing anyone reaches for when a Pod misbehaves, and a broken collector must
// not silence it.
func TestFanoutStderrSurvivesABrokenSink(t *testing.T) {
	var buf bytes.Buffer

	l := slog.New(&handler{Handler: &fanout{handlers: []slog.Handler{
		slog.NewJSONHandler(&buf, nil),
		brokenHandler{},
	}}})

	l.Info("tick finished", "loop", "gitops")

	if !strings.Contains(buf.String(), "tick finished") {
		t.Fatalf("stderr lost the record when the other sink failed: %q", buf.String())
	}
}

// The OTLP sink is floored at info even when stderr is at debug: debug lines
// stay visible in `kubectl logs` but must never reach the log store. This is the
// test that would catch someone dropping the floor and re-flooding the backend.
func TestOTLPSinkFloorsBelowInfo(t *testing.T) {
	var stderr bytes.Buffer
	sink := &capture{}

	// Mirror Setup: stderr at debug, OTLP sink wrapped with an info floor.
	stderrH := slog.NewJSONHandler(&stderr, &slog.HandlerOptions{Level: slog.LevelDebug})
	l := slog.New(&handler{Handler: &fanout{handlers: []slog.Handler{
		stderrH,
		minLevelHandler{Handler: sink, min: slog.LevelInfo},
	}}})

	l.Debug("webui: issues() built", "count", 42)
	l.Info("tick finished", "loop", "gitops")

	// stderr keeps both — the operator asked for debug.
	if !strings.Contains(stderr.String(), "issues() built") {
		t.Errorf("debug line missing from stderr: %q", stderr.String())
	}
	// The OTLP sink gets only info and above.
	if len(sink.records) != 1 {
		t.Fatalf("OTLP sink got %d records, want 1 (info only)", len(sink.records))
	}
	if got := sink.records[0].Message; got != "tick finished" {
		t.Errorf("OTLP sink got %q, want the info record", got)
	}
}

// The floor must survive WithAttrs — slog clones a handler through it, and a
// naive embed would return the inner sink and lose the floor.
func TestMinLevelHandlerFloorSurvivesWithAttrs(t *testing.T) {
	sink := &capture{}
	h := minLevelHandler{Handler: sink, min: slog.LevelInfo}.
		WithAttrs([]slog.Attr{slog.String("loop", "gitops")})

	if h.Enabled(context.Background(), slog.LevelDebug) {
		t.Error("floor lost after WithAttrs: debug reported enabled")
	}
	if !h.Enabled(context.Background(), slog.LevelInfo) {
		t.Error("info wrongly disabled after WithAttrs")
	}
}

// WithGroup has the identical re-wrap requirement as WithAttrs and the same
// silent-floor-loss failure mode, so it gets the same guard.
func TestMinLevelHandlerFloorSurvivesWithGroup(t *testing.T) {
	sink := &capture{}
	h := minLevelHandler{Handler: sink, min: slog.LevelInfo}.WithGroup("tick")

	if h.Enabled(context.Background(), slog.LevelDebug) {
		t.Error("floor lost after WithGroup: debug reported enabled")
	}
	if !h.Enabled(context.Background(), slog.LevelInfo) {
		t.Error("info wrongly disabled after WithGroup")
	}
}

type brokenHandler struct{}

func (brokenHandler) Enabled(context.Context, slog.Level) bool  { return true }
func (brokenHandler) Handle(context.Context, slog.Record) error { return errBroken }
func (b brokenHandler) WithAttrs([]slog.Attr) slog.Handler      { return b }
func (b brokenHandler) WithGroup(string) slog.Handler           { return b }

var errBroken = errSink("collector unreachable")

type errSink string

func (e errSink) Error() string { return string(e) }

// TestSetupOTLPDisabledByLogsExporterNone: with an OTLP endpoint set (traces
// use it) but OTEL_LOGS_EXPORTER=none, the log exporter is not built — so a
// node-level collector can own log shipping without agentloop double-sending.
func TestSetupOTLPDisabledByLogsExporterNone(t *testing.T) {
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "http://collector.example:4318")
	t.Setenv("OTEL_LOGS_EXPORTER", "none")

	h, shutdown, err := setupOTLP(context.Background())
	if err != nil {
		t.Fatalf("setupOTLP returned error: %v", err)
	}
	if h != nil {
		t.Error("OTLP log handler must be nil when OTEL_LOGS_EXPORTER=none")
	}
	if err := shutdown(context.Background()); err != nil {
		t.Errorf("noop shutdown returned error: %v", err)
	}
}
