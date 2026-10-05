package metrics

import (
	"os"
	"regexp"
	"runtime/debug"
	"strings"
	"testing"
	"time"
)

// seriesRe finds every agentloop_* series name mentioned in the docs, whether
// in a table cell or inside a promql code fence.
var seriesRe = regexp.MustCompile(`agentloop_[a-z0-9_]+`)

// TestDiagnosticDocsNameRealSeries closes the defect class that produced this
// test: docs/alerting/README.md advertised seven Go runtime series and five of
// the names did not exist, because they were written from the Go instrument
// identifiers while the Prometheus exporter appends the unit and the counter
// suffix (agentloop.go.allocated + "By" + Counter ->
// agentloop_go_allocated_bytes_total). PromQL metric selectors are exact, so
// each wrong name was a silently empty graph -- and the unit tests passed,
// because they matched on a bare prefix.
//
// Comparing the docs against a real scrape is the only check that cannot drift:
// it fails if a name is wrong, if a series is renamed by a unit or kind change,
// or if someone documents a series that was never registered.
func TestDiagnosticDocsNameRealSeries(t *testing.T) {
	// GOMEMLIMIT is deliberately absent when unset, so set one to materialise
	// agentloop_go_memory_limit_bytes.
	prev := debug.SetMemoryLimit(-1)
	t.Cleanup(func() { debug.SetMemoryLimit(prev) })
	debug.SetMemoryLimit(1 << 62)

	r := NewRegistry()
	t.Cleanup(func() { _ = r.Shutdown(t.Context()) })

	// Counters and histograms do not appear in the exposition until they have
	// been written at least once, so exercise the documented recorders. This
	// doubles as a check that the recorders still exist with these signatures.
	r.RecordSweep("dashboard", 10*time.Millisecond, 0, 1024)
	r.RecordSweep("issues", 20*time.Millisecond, 3, 2048)
	r.RecordSweepSkipped()
	r.RecordSubscribers(1)

	got := exposition(t, r)

	doc, err := os.ReadFile("../../docs/alerting/README.md")
	if err != nil {
		t.Fatal(err)
	}
	section := diagnosticSection(string(doc))
	if section == "" {
		t.Fatal(`could not find the "Diagnostic series" section in docs/alerting/README.md`)
	}

	mentioned := map[string]bool{}
	for _, name := range seriesRe.FindAllString(section, -1) {
		mentioned[name] = true
	}
	if len(mentioned) < 10 {
		t.Fatalf("only %d series found in the docs section; the extraction is broken, not the docs", len(mentioned))
	}

	for name := range mentioned {
		if seriesPresent(got, name) {
			continue
		}
		t.Errorf("docs/alerting/README.md names %q but it is not in the exposition; "+
			"the exporter appends the unit and counter suffix, so copy names from a real scrape", name)
	}
}

// seriesPresent reports whether name is an exported series. A histogram is
// documented by its base name but exported only with _bucket/_sum/_count
// suffixes, so accept those too.
func seriesPresent(exposition, name string) bool {
	for _, suffix := range []string{" ", "{", "_bucket", "_sum", "_count"} {
		if strings.Contains(exposition, "\n"+name+suffix) {
			return true
		}
	}
	return false
}

// diagnosticSection returns the "Diagnostic series" section, i.e. up to the
// next level-2 heading. Scoped deliberately: the rest of the page documents
// alert expressions, which are verified against the vmalert rules in gitops
// rather than against this process's exposition.
func diagnosticSection(doc string) string {
	start := strings.Index(doc, "## Diagnostic series")
	if start < 0 {
		return ""
	}
	rest := doc[start+len("## Diagnostic series"):]
	if end := strings.Index(rest, "\n## "); end >= 0 {
		return rest[:end]
	}
	return rest
}
