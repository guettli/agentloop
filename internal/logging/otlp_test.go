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

type brokenHandler struct{}

func (brokenHandler) Enabled(context.Context, slog.Level) bool  { return true }
func (brokenHandler) Handle(context.Context, slog.Record) error { return errBroken }
func (b brokenHandler) WithAttrs([]slog.Attr) slog.Handler      { return b }
func (b brokenHandler) WithGroup(string) slog.Handler           { return b }

var errBroken = errSink("collector unreachable")

type errSink string

func (e errSink) Error() string { return string(e) }
