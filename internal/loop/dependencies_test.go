package loop

import (
	"context"
	"reflect"
	"strings"
	"testing"
)

func TestParseDependencies(t *testing.T) {
	cases := []struct {
		name string
		body string
		self int
		want []int
	}{
		{
			name: "none",
			body: "Feature foo does bar.",
			want: nil,
		},
		{
			name: "single line with hash",
			body: "Title.\n\nDepends on #42\n",
			want: []int{42},
		},
		{
			name: "explicit colon",
			body: "Depends on: #7",
			want: []int{7},
		},
		{
			name: "multiple refs comma separated",
			body: "Depends on #1, #2, #3",
			want: []int{1, 2, 3},
		},
		{
			name: "multiple lines",
			body: "Depends on #5\nDepends on #6\n",
			want: []int{5, 6},
		},
		{
			name: "case insensitive",
			body: "DEPENDS ON #11\ndepends on #12",
			want: []int{11, 12},
		},
		{
			name: "deduped and sorted",
			body: "Depends on #9, #3\nDepends on #3",
			want: []int{3, 9},
		},
		{
			name: "self reference filtered",
			body: "Depends on #5, #6",
			self: 5,
			want: []int{6},
		},
		{
			name: "casual mention is ignored",
			body: "This depends on what we discussed in #42.",
			want: nil,
		},
		{
			name: "leading whitespace tolerated",
			body: "  Depends on #99",
			want: []int{99},
		},
		{
			name: "no number on line ignored",
			body: "Depends on the wind\nDepends on #5",
			want: []int{5},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := parseDependencies(tc.body, tc.self)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("parseDependencies(%q, %d) = %v, want %v", tc.body, tc.self, got, tc.want)
			}
		})
	}
}

func TestRunWaitsForOpenDependency(t *testing.T) {
	f := newFake()
	// Issue 1 is the dependency, still open (no loop/* label needed: a
	// referenced issue does not have to be managed by agentloop).
	f.add(1, "guettli", "open")
	// Issue 2 declares it depends on issue 1.
	f.add(2, "guettli", "open", "loop/plan")
	f.issues[2].Body = "Feature\n\nDepends on #1"
	r := newRunner(t, f, stub(t, "sleep 0.5"))

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	got := labelsOf(f, 2)
	if !contains(got, "loop/plan") {
		t.Fatalf("issue 2 should still carry InputLabel while waiting: %v", got)
	}
	if contains(got, "loop/plan-in-process") {
		t.Fatalf("issue 2 should not have started yet: %v", got)
	}
}

func TestRunStartsWhenDependencyClosed(t *testing.T) {
	f := newFake()
	// Issue 1 is closed (e.g. its PR was merged).
	f.add(1, "guettli", "closed")
	// Issue 2 declares it depends on issue 1.
	f.add(2, "guettli", "open", "loop/plan")
	f.issues[2].Body = "Feature\n\nDepends on #1"
	r := newRunner(t, f, stub(t, "sleep 0.5\ntrue"))

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	got := labelsOf(f, 2)
	if !contains(got, "loop/plan-in-process") || contains(got, "loop/plan") {
		t.Fatalf("issue 2 should have started after dependency closed: %v", got)
	}
}

func TestRunWaitsWhenDependencyMissing(t *testing.T) {
	f := newFake()
	// Issue 1 is referenced but does not exist (user typo).
	f.add(2, "guettli", "open", "loop/plan")
	f.issues[2].Body = "Depends on #1"
	r := newRunner(t, f, stub(t, "sleep 0.5"))

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	got := labelsOf(f, 2)
	if !contains(got, "loop/plan") || contains(got, "loop/plan-in-process") {
		t.Fatalf("issue 2 should keep waiting when dependency is unreachable: %v", got)
	}
}

func TestRunWaitsForAnyOpenDependency(t *testing.T) {
	f := newFake()
	// One dependency closed, one still open: should wait.
	f.add(1, "guettli", "closed")
	f.add(2, "guettli", "open")
	f.add(3, "guettli", "open", "loop/plan")
	f.issues[3].Body = "Depends on #1, #2"
	r := newRunner(t, f, stub(t, "sleep 0.5"))

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	got := labelsOf(f, 3)
	if !contains(got, "loop/plan") || contains(got, "loop/plan-in-process") {
		t.Fatalf("issue 3 should wait while #2 still open: %v", got)
	}
}

// TestRenderWaitingSection covers the per-dep reason formatting used by
// the agentloop:waiting block — "(open)" for an open dependency, "(not
// found)" for a likely-typo reference. Empty input produces no block.
func TestRenderWaitingSection(t *testing.T) {
	t.Run("empty is empty", func(t *testing.T) {
		if got := renderWaitingSection(nil); got != "" {
			t.Fatalf("nil unmet: got %q, want \"\"", got)
		}
	})
	t.Run("open and not found mixed", func(t *testing.T) {
		got := renderWaitingSection([]UnmetDep{
			{Number: 241, Reason: depReasonOpen},
			{Number: 999, Reason: depReasonNotFound},
		})
		if !strings.Contains(got, "- #241 (open)") {
			t.Errorf("missing open entry: %q", got)
		}
		if !strings.Contains(got, "- #999 (not found)") {
			t.Errorf("missing not-found entry: %q", got)
		}
		if !strings.Contains(got, "## agentloop") {
			t.Errorf("missing heading: %q", got)
		}
		if !strings.Contains(got, "agentloop will start automatically") {
			t.Errorf("missing trailer line: %q", got)
		}
	})
}

// TestApplyWaitingSection covers the upsert/strip behaviour the loop relies
// on: a non-empty unmet inserts (or replaces) the block at the bottom of the
// body; an empty unmet strips a stale block; no marker + no unmet returns
// the body unchanged.
func TestApplyWaitingSection(t *testing.T) {
	const open = "<!-- agentloop:waiting -->"
	const close = "<!-- /agentloop:waiting -->"
	openDep := []UnmetDep{{Number: 241, Reason: depReasonOpen}}

	t.Run("inserted at bottom when absent", func(t *testing.T) {
		body := "Feature foo.\n\nDepends on #241\n"
		got := applyWaitingSection(body, openDep)
		if !strings.HasPrefix(got, body) {
			t.Errorf("waiting block should be appended below the original body, got:\n%q", got)
		}
		if !strings.Contains(got, open) || !strings.Contains(got, close) {
			t.Errorf("missing marker tags: %q", got)
		}
		if !strings.Contains(got, "- #241 (open)") {
			t.Errorf("missing #241 entry: %q", got)
		}
	})

	t.Run("replaced in place when content changes", func(t *testing.T) {
		body := "Feature.\n\n" + open + "\nold content\n" + close + "\n"
		got := applyWaitingSection(body, openDep)
		if strings.Contains(got, "old content") {
			t.Errorf("stale content should have been replaced, got: %q", got)
		}
		if !strings.Contains(got, "- #241 (open)") {
			t.Errorf("new content missing: %q", got)
		}
	})

	t.Run("removed when deps are met", func(t *testing.T) {
		body := "Feature.\n\n" + open + "\nold content\n" + close + "\n"
		got := applyWaitingSection(body, nil)
		if strings.Contains(got, open) || strings.Contains(got, close) {
			t.Errorf("block should have been stripped: %q", got)
		}
		if !strings.Contains(got, "Feature.") {
			t.Errorf("original body should survive: %q", got)
		}
	})

	t.Run("noop when deps met and no block", func(t *testing.T) {
		body := "Feature foo.\n\nDepends on #241\n"
		got := applyWaitingSection(body, nil)
		if got != body {
			t.Errorf("noop expected, got %q, want %q", got, body)
		}
	})

	t.Run("idempotent for unchanged set", func(t *testing.T) {
		body := "Feature foo.\n\nDepends on #241\n"
		first := applyWaitingSection(body, openDep)
		second := applyWaitingSection(first, openDep)
		if first != second {
			t.Errorf("re-applying the same unmet set should be byte-identical\nfirst:\n%q\nsecond:\n%q", first, second)
		}
	})
}

// TestRunWritesWaitingSection: an issue with an unmet open dependency
// gets the agentloop:waiting block appended to its body the tick it's
// skipped.
func TestRunWritesWaitingSection(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open")
	f.add(2, "guettli", "open", "loop/plan")
	f.issues[2].Body = "Feature\n\nDepends on #1"
	r := newRunner(t, f, stub(t, "sleep 0.5"))

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	body := f.issues[2].Body
	if !strings.Contains(body, "<!-- agentloop:waiting -->") {
		t.Fatalf("waiting marker missing from body:\n%s", body)
	}
	if !strings.Contains(body, "- #1 (open)") {
		t.Fatalf("expected #1 (open) entry, body:\n%s", body)
	}
}

// TestRunWritesWaitingSectionForMissingDep: a Depends on reference to an
// issue that does not exist surfaces as "(not found)" in the block so the
// user can spot the likely typo.
func TestRunWritesWaitingSectionForMissingDep(t *testing.T) {
	f := newFake()
	f.add(2, "guettli", "open", "loop/plan")
	f.issues[2].Body = "Depends on #1"
	r := newRunner(t, f, stub(t, "sleep 0.5"))

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	body := f.issues[2].Body
	if !strings.Contains(body, "- #1 (not found)") {
		t.Fatalf("expected #1 (not found) entry, body:\n%s", body)
	}
}

// TestRunUpdatesWaitingSectionWhenDepSetChanges: across two ticks, the
// rendered block reflects whichever deps are still unmet.
func TestRunUpdatesWaitingSectionWhenDepSetChanges(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open")
	f.add(2, "guettli", "open")
	f.add(3, "guettli", "open", "loop/plan")
	f.issues[3].Body = "Depends on #1, #2"
	r := newRunner(t, f, stub(t, "sleep 0.5"))

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("first Run: %v", err)
	}
	body := f.issues[3].Body
	if !strings.Contains(body, "- #1 (open)") || !strings.Contains(body, "- #2 (open)") {
		t.Fatalf("first tick should list both deps, body:\n%s", body)
	}

	// Close #1 and re-tick: the block should now list only #2.
	f.issues[1].State = "closed"
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("second Run: %v", err)
	}
	body = f.issues[3].Body
	if strings.Contains(body, "- #1 (open)") {
		t.Fatalf("stale #1 entry should be gone, body:\n%s", body)
	}
	if !strings.Contains(body, "- #2 (open)") {
		t.Fatalf("#2 entry should remain, body:\n%s", body)
	}
}

// TestRunRemovesWaitingSectionWhenDepsMet: closing the last dependency
// strips the agentloop:waiting block before the issue starts, so a finished
// issue does not carry a stale "waiting" note.
func TestRunRemovesWaitingSectionWhenDepsMet(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "closed")
	f.add(2, "guettli", "open", "loop/plan")
	// Seed the body with a stale waiting block as if a previous tick had
	// written it while #1 was still open.
	f.issues[2].Body = "Feature\n\nDepends on #1\n\n" +
		"<!-- agentloop:waiting -->\n## agentloop\n\nstale\n<!-- /agentloop:waiting -->\n"
	r := newRunner(t, f, stub(t, "sleep 0.5\ntrue"))

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	body := f.issues[2].Body
	if strings.Contains(body, "<!-- agentloop:waiting -->") {
		t.Fatalf("stale waiting block should have been stripped, body:\n%s", body)
	}
	if !strings.Contains(body, "Feature") {
		t.Fatalf("original body content should survive, body:\n%s", body)
	}
}

// TestRunWaitingSectionIdempotent: re-running while the same dependency
// stays open does not rewrite the issue body — UpdateIssueBody is called
// at most once across the two ticks.
func TestRunWaitingSectionIdempotent(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open")
	f.add(2, "guettli", "open", "loop/plan")
	f.issues[2].Body = "Depends on #1"
	r := newRunner(t, f, stub(t, "sleep 0.5"))

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("first Run: %v", err)
	}
	first := f.bodyUpdates[2]
	if first != 1 {
		t.Fatalf("expected exactly one body update on first tick, got %d", first)
	}
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("second Run: %v", err)
	}
	if got := f.bodyUpdates[2]; got != first {
		t.Fatalf("re-tick must not rewrite body when nothing changed, got %d updates, want %d", got, first)
	}
}

// TestRunWaitingSectionNoCallWhenNoDeps: an issue without any "Depends on"
// line never gets an agentloop:waiting block added. The body may still be
// rewritten by other flows (e.g. the plan prompt linking to its plan PR),
// so we only assert the waiting marker stays absent.
func TestRunWaitingSectionNoCallWhenNoDeps(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan")
	// Body has no "Depends on" line.
	f.issues[1].Body = "Just a feature request."
	r := newRunner(t, f, stub(t, "sleep 0.5\ntrue"))

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if strings.Contains(f.issues[1].Body, "<!-- agentloop:waiting -->") {
		t.Fatalf("issue with no deps should never get a waiting block, body:\n%s", f.issues[1].Body)
	}
}
