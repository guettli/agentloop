package main

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/guettli/agentloop/internal/forgemirror"
)

// TestIssueMirrorRowsIsLoopScoped covers the only genuinely new seam in the
// batch change: forgemirror.ListIssueSummaries -> webui.IssueMirrorRow. The
// review of #1464 found this function had ZERO coverage -- making it return an
// empty map passed the whole suite, which in production blanks every title,
// label and preview on every loop view with the tests green.
//
// Scoped by loop with the SAME issue number present in both, because issue
// numbers collide across repos: number 42 exists in several of the fleet's
// loops. A batch keyed only by number, built for one loop and consulted for
// another, renders one repo's title under another repo's issue -- the quiet
// failure that the one-database change made possible and that this seam is
// where it would happen.
func TestIssueMirrorRowsIsLoopScoped(t *testing.T) {
	st, err := forgemirror.OpenStore(filepath.Join(t.TempDir(), "forge.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	r := newMirrorRegistry(context.Background(), t.TempDir(), nil, "", "")
	updated := time.Date(2026, 10, 5, 9, 0, 0, 0, time.UTC)
	for _, loop := range []string{"alpha", "beta"} {
		m := st.Loop(loop)
		r.loops[loop] = &loopMirror{mirror: m}
		// Same number in both loops, distinguishable only by the loop tag.
		if _, err := m.UpsertIssue(forgemirror.IssueRow{
			Number: 42, Title: "title-" + loop, State: "open",
			Body:      "body of " + loop + "\n\nsecond paragraph",
			Labels:    []string{"label-" + loop},
			UpdatedAt: updated,
		}); err != nil {
			t.Fatal(err)
		}
	}

	for _, loop := range []string{"alpha", "beta", "alpha"} {
		rows := r.issueMirrorRows(loop, []int{42})
		if len(rows) != 1 {
			t.Fatalf("issueMirrorRows(%q) returned %d rows, want 1", loop, len(rows))
		}
		row, ok := rows[42]
		if !ok {
			t.Fatalf("issueMirrorRows(%q) has no issue 42", loop)
		}
		if !row.OK {
			t.Errorf("issueMirrorRows(%q)[42].OK is false; the row did not survive the conversion", loop)
		}
		if want := "title-" + loop; row.Title != want {
			t.Errorf("issueMirrorRows(%q)[42].Title = %q, want %q -- the batch crossed loops", loop, row.Title, want)
		}
		if len(row.Labels) != 1 || row.Labels[0] != "label-"+loop {
			t.Errorf("issueMirrorRows(%q)[42].Labels = %v, want [label-%s]", loop, row.Labels, loop)
		}
		if row.State != "open" {
			t.Errorf("issueMirrorRows(%q)[42].State = %q, want open", loop, row.State)
		}
		// The preview must be a preview, never the body: the batch exists to
		// keep bodies out of the sweep.
		if row.BodyPreview == "" {
			t.Errorf("issueMirrorRows(%q)[42] lost its preview", loop)
		}
		if row.Body != "" {
			t.Errorf("issueMirrorRows(%q)[42] carries a body (%q); the batch must never fetch one", loop, row.Body)
		}
		if row.FetchedAt == "" {
			t.Errorf("issueMirrorRows(%q)[42].FetchedAt is empty", loop)
		}
	}

	// A loop with no mirror must yield nil so the caller falls back rather
	// than treating "no mirror" as "no issues".
	if rows := r.issueMirrorRows("unmirrored", []int{42}); rows != nil {
		t.Errorf("issueMirrorRows for an unmirrored loop = %v, want nil", rows)
	}
}
