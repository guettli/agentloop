package ciview

import (
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/guettli/agentloop/internal/otelstore"
)

// updateGolden regenerates the testdata/*.html files. Run with
// `go test ./internal/ciview -update` after intentional template changes.
var updateGolden = flag.Bool("update", false, "regenerate ciview golden files")

func sampleTrace() otelstore.Trace {
	t0 := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	return otelstore.Trace{
		TraceID: "00112233445566778899aabbccddeeff",
		Spans: []otelstore.Span{
			{
				TraceID:     "00112233445566778899aabbccddeeff",
				SpanID:      "0011223344556677",
				Name:        "build",
				ServiceName: "dagger",
				StartTime:   t0,
				EndTime:     t0.Add(2 * time.Second),
				StatusCode:  1,
				Attributes:  map[string]string{"repo": "guettli/agentloop"},
			},
			{
				TraceID:      "00112233445566778899aabbccddeeff",
				SpanID:       "8899aabbccddeeff",
				ParentSpanID: "0011223344556677",
				Name:         "go test",
				ServiceName:  "dagger",
				StartTime:    t0.Add(100 * time.Millisecond),
				EndTime:      t0.Add(1900 * time.Millisecond),
				StatusCode:   1,
			},
		},
		Logs: []otelstore.LogRecord{{
			TraceID:      "00112233445566778899aabbccddeeff",
			SpanID:       "8899aabbccddeeff",
			Time:         t0.Add(500 * time.Millisecond),
			SeverityText: "INFO",
			Body:         "PASS: TestSomething",
		}},
	}
}

func TestRenderTraceGolden(t *testing.T) {
	got, err := RenderTrace(sampleTrace())
	if err != nil {
		t.Fatal(err)
	}
	checkGolden(t, "trace.html", got)
}

func TestRenderIndexGolden(t *testing.T) {
	t0 := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	got, err := RenderIndex([]otelstore.TraceSummary{{
		TraceID:     "00112233445566778899aabbccddeeff",
		ServiceName: "dagger",
		Name:        "build",
		StartTime:   t0,
		EndTime:     t0.Add(2 * time.Second),
		StatusCode:  1,
	}})
	if err != nil {
		t.Fatal(err)
	}
	checkGolden(t, "index.html", got)
}

func TestRenderTraceEmptyIndex(t *testing.T) {
	got, err := RenderIndex(nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(got), "No runs yet") {
		t.Errorf("expected 'No runs yet' in empty index, got: %s", string(got))
	}
}

func TestRenderTraceWithOrphan(t *testing.T) {
	tr := sampleTrace()
	// Add an orphan child whose parent isn't in the batch yet.
	tr.Spans = append(tr.Spans, otelstore.Span{
		TraceID:      tr.TraceID,
		SpanID:       "ffffffffffffffff",
		ParentSpanID: "deadbeefdeadbeef",
		Name:         "orphan-step",
		StartTime:    tr.Spans[0].StartTime,
		EndTime:      tr.Spans[0].EndTime,
	})
	got, err := RenderTrace(tr)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(got), "orphan-step") {
		t.Errorf("orphan span missing from output")
	}
}

func TestRenderTraceHasControlsAndSeverity(t *testing.T) {
	tr := sampleTrace()
	tr.Logs = append(tr.Logs,
		otelstore.LogRecord{
			TraceID:      tr.TraceID,
			SpanID:       tr.Spans[1].SpanID,
			Time:         tr.Spans[1].StartTime.Add(600 * time.Millisecond),
			SeverityText: "WARN",
			Body:         "deprecated flag --foo",
		},
		otelstore.LogRecord{
			TraceID:      tr.TraceID,
			SpanID:       tr.Spans[1].SpanID,
			Time:         tr.Spans[1].StartTime.Add(700 * time.Millisecond),
			SeverityText: "ERROR",
			Body:         "panic: runtime error",
		},
	)
	got, err := RenderTrace(tr)
	if err != nil {
		t.Fatal(err)
	}
	s := string(got)
	wants := []string{
		`id="expand-all"`,
		`id="collapse-all"`,
		`id="log-search"`,
		`id="severity-filter"`,
		`class="log-line sev-info"`,
		`class="log-line sev-warn"`,
		`class="log-line sev-error"`,
		`data-severity="error"`,
	}
	for _, want := range wants {
		if !strings.Contains(s, want) {
			t.Errorf("rendered output missing %q", want)
		}
	}
}

func TestSeverityClass(t *testing.T) {
	cases := map[string]string{
		"ERROR":   "error",
		"error":   "error",
		"Fatal":   "error",
		"WARNING": "warn",
		"warn":    "warn",
		"INFO":    "info",
		"DEBUG":   "debug",
		"TRACE":   "trace",
		"":        "default",
		"weird":   "default",
	}
	for in, want := range cases {
		if got := severityClass(in); got != want {
			t.Errorf("severityClass(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestRenderTraceWithoutRoot(t *testing.T) {
	t0 := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	tr := otelstore.Trace{
		TraceID: "abc",
		Spans: []otelstore.Span{{
			TraceID:      "abc",
			SpanID:       "child",
			ParentSpanID: "missing",
			Name:         "only-child",
			StartTime:    t0,
			EndTime:      t0.Add(time.Second),
		}},
	}
	got, err := RenderTrace(tr)
	if err != nil {
		t.Fatal(err)
	}
	s := string(got)
	if !strings.Contains(s, "root span not yet exported") {
		t.Errorf("expected partial-trace notice, got: %s", s)
	}
	if !strings.Contains(s, "only-child") {
		t.Errorf("orphan child not rendered")
	}
}

func checkGolden(t *testing.T, name string, got []byte) {
	t.Helper()
	path := filepath.Join("testdata", name)
	if *updateGolden {
		if err := os.MkdirAll("testdata", 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, got, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read golden %s: %v (run with -update to regenerate)", path, err)
	}
	if string(got) != string(want) {
		t.Errorf("rendered output differs from %s; run with -update to refresh", path)
	}
}
