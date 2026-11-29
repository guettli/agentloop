package loop

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/guettli/agentloop/internal/agent"
	"github.com/guettli/agentloop/internal/tracker"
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
// stays open does not rewrite the issue body. The first tick installs the
// managed blocks (the agentloop:waiting block and, per #591, the top-of-body
// agentloop:waitstate block), but a second tick against the now-settled body
// makes no further UpdateIssueBody call.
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
	if first == 0 {
		t.Fatalf("expected the first tick to install the managed blocks, got 0 body updates")
	}
	if !strings.Contains(f.issues[2].Body, "<!-- agentloop:waiting -->") {
		t.Fatalf("expected the waiting block on the first tick, body:\n%s", f.issues[2].Body)
	}
	if !strings.Contains(f.issues[2].Body, "<!-- agentloop:waitstate -->") {
		t.Fatalf("expected the wait-state block on the first tick, body:\n%s", f.issues[2].Body)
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

// TestRunStartsStackedWhenDependencyHasOpenPR: with the dependent (#2)
// declaring `Depends on #1` and #1's code PR still open, agentloop relaxes
// the start-gate and launches #2 stacked on #1's branch (issue #293). The
// rendered prompt receives the stack advisory and meta records the parent.
func TestRunStartsStackedWhenDependencyHasOpenPR(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open") // parent: still open, has an open PR
	f.prsByPrefix["issue-1-"] = &tracker.PR{
		Number: 7, Head: "issue-1-add-foo", HeadSHA: "abc",
		HTMLURL: "https://fake.example/pr/7",
	}
	f.add(2, "guettli", "open", "loop/plan")
	f.issues[2].Body = "Feature\n\nDepends on #1"
	r := newRunner(t, f, stub(t, "sleep 0.5\ntrue"))

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	got := labelsOf(f, 2)
	if !contains(got, "loop/plan-in-process") || contains(got, "loop/plan") {
		t.Fatalf("issue 2 should have started stacked on #1: %v", got)
	}
	// The parent issue number is persisted in meta so the auto-merge path can
	// recognise the stacked relationship later.
	if v, ok, _ := r.store(2).Get(stackParentKey); !ok || v != "1" {
		t.Fatalf("stackParentKey = (%q, %v), want (\"1\", true)", v, ok)
	}
	// The rendered prompt instructs the agent to base its branch on the
	// parent's head and to target it when opening the PR.
	runDir, ok, _ := r.store(2).LatestRunDir()
	if !ok {
		t.Fatal("no run dir created")
	}
	promptBody, err := os.ReadFile(filepath.Join(runDir, agent.PromptFile))
	if err != nil {
		t.Fatalf("read prompt: %v", err)
	}
	body := string(promptBody)
	if !strings.Contains(body, "stacked PR") {
		t.Errorf("prompt missing stack-advisory header:\n%s", body)
	}
	if !strings.Contains(body, "issue-1-add-foo") {
		t.Errorf("prompt missing parent branch name:\n%s", body)
	}
	if !strings.Contains(body, "PR #7") {
		t.Errorf("prompt missing parent PR number:\n%s", body)
	}
}

// TestRunBlocksWhenMultipleDirectParentsHaveOpenPRs: with two open parent
// PRs, the dependent's base branch is ambiguous so the loop falls back to
// the original start-gate semantics — wait for all but one to close.
func TestRunBlocksWhenMultipleDirectParentsHaveOpenPRs(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open")
	f.add(2, "guettli", "open")
	f.prsByPrefix["issue-1-"] = &tracker.PR{
		Number: 7, Head: "issue-1-foo", HeadSHA: "a",
		HTMLURL: "https://fake.example/pr/7",
	}
	f.prsByPrefix["issue-2-"] = &tracker.PR{
		Number: 8, Head: "issue-2-bar", HeadSHA: "b",
		HTMLURL: "https://fake.example/pr/8",
	}
	f.add(3, "guettli", "open", "loop/plan")
	f.issues[3].Body = "Depends on #1, #2"
	r := newRunner(t, f, stub(t, "sleep 0.5"))

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	got := labelsOf(f, 3)
	if !contains(got, "loop/plan") || contains(got, "loop/plan-in-process") {
		t.Fatalf("issue 3 should wait when multiple parents have open PRs: %v", got)
	}
	body := f.issues[3].Body
	if !strings.Contains(body, "- #1 (open)") || !strings.Contains(body, "- #2 (open)") {
		t.Fatalf("waiting section should list both ambiguous parents, body:\n%s", body)
	}
	if v, ok, _ := r.store(3).Get(stackParentKey); ok && v != "" {
		t.Fatalf("ambiguous parents must not record a stack parent, got %q", v)
	}
}

// TestRunFallsBackToBaseBranchOnCycle: A↔B (direct cycle) — neither side
// stacks; both fall back to the configured base branch even though one of
// them has an open PR.
func TestRunFallsBackToBaseBranchOnCycle(t *testing.T) {
	f := newFake()
	// #1 says it depends on #2 (which also depends on #1 — a cycle).
	f.add(1, "guettli", "open")
	f.issues[1].Body = "Depends on #2"
	// #2 says it depends on #1 and has an open PR (its plan ran first).
	f.add(2, "guettli", "open")
	f.issues[2].Body = "Depends on #1"
	f.prsByPrefix["issue-2-"] = &tracker.PR{
		Number: 7, Head: "issue-2-foo", HeadSHA: "a",
		HTMLURL: "https://fake.example/pr/7",
	}
	// #3 declares it depends on #2 and is the issue under test.
	f.add(3, "guettli", "open", "loop/plan")
	f.issues[3].Body = "Depends on #2"
	r := newRunner(t, f, stub(t, "sleep 0.5\ntrue"))

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	// #3 is the cycle-free dependent and should still start stacked on #2's
	// PR. The cycle in #1↔#2 must not poison the unrelated dependent.
	got := labelsOf(f, 3)
	if !contains(got, "loop/plan-in-process") {
		t.Fatalf("issue 3 should start (it has a clean parent): %v", got)
	}
	if v, ok, _ := r.store(3).Get(stackParentKey); !ok || v != "2" {
		t.Fatalf("issue 3 stackParentKey = (%q, %v), want (\"2\", true)", v, ok)
	}
}

// TestRunDoesNotStackWhenCycleReachesSelf: B → A → B forms a 1-hop cycle.
// dependencyState must detect it and refuse to stack B on A, falling back
// to the original "wait for A to close" gate semantics.
func TestRunDoesNotStackWhenCycleReachesSelf(t *testing.T) {
	f := newFake()
	// #1 (A) declares it depends on #2 (B): A → B.
	f.add(1, "guettli", "open")
	f.issues[1].Body = "Depends on #2"
	f.prsByPrefix["issue-1-"] = &tracker.PR{
		Number: 7, Head: "issue-1-foo", HeadSHA: "a",
		HTMLURL: "https://fake.example/pr/7",
	}
	// #2 (B) declares it depends on #1 (A): B → A. Together with A → B this
	// is a direct cycle.
	f.add(2, "guettli", "open", "loop/plan")
	f.issues[2].Body = "Depends on #1"

	r := newRunner(t, f, stub(t, "sleep 0.5\ntrue"))

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	// Even though #1 has an open PR, dependencyState refuses to stack #2 on
	// it because following the chain reaches #2 itself. The dependent
	// therefore starts (no Unmet dep — the parent's issue is open, but its
	// PR exists so it is not classified as Unmet either) without a
	// stackParent recorded.
	if v, ok, _ := r.store(2).Get(stackParentKey); ok && v != "" {
		t.Fatalf("cycle must not record a stack parent, got %q", v)
	}
}

// TestRunStacksDespiteStrangerClaimedCycle (#1596 gap 2): #1 was filed by a
// stranger and declares "Depends on #2"; #2 (allowlisted) depends on #1,
// which has an allowlisted PR. The stranger's line must not count as a
// cycle, so #2 still stacks on #1's PR.
func TestRunStacksDespiteStrangerClaimedCycle(t *testing.T) {
	f := newFake()
	f.add(1, "stranger", "open")
	f.issues[1].Body = "Depends on #2"
	f.prsByPrefix["issue-1-"] = &tracker.PR{
		Number: 7, Head: "issue-1-foo", HeadSHA: "a",
		HTMLURL: "https://fake.example/pr/7",
	}
	f.add(2, "guettli", "open", "loop/plan")
	f.issues[2].Body = "Depends on #1"

	r := newRunner(t, f, stub(t, "sleep 0.5\ntrue"))
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if v, ok, _ := r.store(2).Get(stackParentKey); !ok || v != "1" {
		t.Fatalf("issue 2 stackParentKey = (%q, %v), want (\"1\", true)", v, ok)
	}
}
