package metrics

import (
	"strings"
	"testing"
)

func TestForgeCountersRender(t *testing.T) {
	r := NewRegistry()
	r.IncForgeReconcile("ok")
	r.IncForgeReconcile("ok")
	r.IncForgeReconcile("error")
	r.IncForgeDirtyMarked()
	r.IncForgeResync("startup")
	r.IncForgeResync("periodic")

	var b strings.Builder
	if err := r.Render(&b); err != nil {
		t.Fatalf("Render: %v", err)
	}
	out := b.String()
	for _, want := range []string{
		`forgemirror_reconcile_total{result="ok"} 2`,
		`forgemirror_reconcile_total{result="error"} 1`,
		`forgemirror_dirty_marked_total{} 1`,
		`forgemirror_resync_total{trigger="startup"} 1`,
		`forgemirror_resync_total{trigger="periodic"} 1`,
		"# TYPE forgemirror_reconcile_total counter",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("rendered output missing %q\n---\n%s", want, out)
		}
	}
}

func TestForgeCountersNilSafe(t *testing.T) {
	var r *Registry
	// Must not panic on a nil registry (the adapter wraps a possibly-nil reg).
	r.IncForgeReconcile("ok")
	r.IncForgeDirtyMarked()
	r.IncForgeResync("startup")
}
