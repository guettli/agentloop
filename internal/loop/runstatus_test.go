package loop

import (
	"strings"
	"testing"
)

// latestRunStatus returns the text of the most-recent run-status ledger entry
// for issue n, or "" when the ledger is empty. Transient retry/infra notes that
// used to be posted as comments now land here (issue #1177), so the paths'
// tests assert against this instead of f.comments.
func latestRunStatus(t *testing.T, r *Runner, n int) string {
	t.Helper()
	entries := r.loadRunStatus(n)
	if len(entries) == 0 {
		return ""
	}
	return entries[0].Text
}

func TestRenderRunStatusSectionEmptyReturnsEmpty(t *testing.T) {
	if got := renderRunStatusSection(nil); got != "" {
		t.Errorf("empty ledger should render empty, got %q", got)
	}
}

func TestRenderRunStatusSectionSingleEntry(t *testing.T) {
	out := renderRunStatusSection([]runStatusEntry{
		{Signature: runStatusSigRestart, Text: "agentloop: resuming (restart 1/3).", Count: 1},
	})
	if !strings.Contains(out, "<details>") || !strings.Contains(out, "<summary>") {
		t.Errorf("expected a collapsed details block, got:\n%s", out)
	}
	if strings.Contains(out, "<details open") {
		t.Errorf("section should be collapsed by default, got:\n%s", out)
	}
	if !strings.Contains(out, "resuming (restart 1/3).") {
		t.Errorf("expected the note text, got:\n%s", out)
	}
	// A single occurrence carries no "occurred ×N" tag.
	if strings.Contains(out, "occurred ×") {
		t.Errorf("a count of 1 should not render an occurrence tag, got:\n%s", out)
	}
	if strings.Contains(out, "earlier") {
		t.Errorf("a single entry should not mention earlier events, got:\n%s", out)
	}
}

func TestRenderRunStatusSectionCountAndEarlier(t *testing.T) {
	out := renderRunStatusSection([]runStatusEntry{
		{Signature: runStatusSigInfra, Text: "worker Pod OOMKilled, retrying (attempt 3/5).", Count: 3},
		{Signature: runStatusSigRestart, Text: "resuming (restart 2/3).", Count: 2},
	})
	if !strings.Contains(out, "occurred ×3") {
		t.Errorf("expected the ×3 occurrence tag on the repeated event, got:\n%s", out)
	}
	if !strings.Contains(out, "+ 1 earlier") {
		t.Errorf("expected the summary to note 1 earlier event, got:\n%s", out)
	}
	// Both entries render.
	if !strings.Contains(out, "OOMKilled") || !strings.Contains(out, "restart 2/3") {
		t.Errorf("both entries should render, got:\n%s", out)
	}
}

func TestApplyRunStatusSectionUpsertsAndStrips(t *testing.T) {
	const open = "<!-- agentloop:runstatus -->"
	const closeTag = "<!-- /agentloop:runstatus -->"
	body := "Fix the bug.\n\nDetails.\n"
	entries := []runStatusEntry{{Signature: runStatusSigRestart, Text: "resuming (restart 1/3).", Count: 1}}

	got := applyRunStatusSection(body, entries)
	if !strings.HasPrefix(got, body) {
		t.Errorf("run-status block should be appended below the original body, got:\n%q", got)
	}
	if !strings.Contains(got, open) || !strings.Contains(got, closeTag) {
		t.Errorf("missing marker tags: %q", got)
	}

	// Empty ledger strips the block and preserves the original body.
	stripped := applyRunStatusSection(got, nil)
	if strings.Contains(stripped, open) || strings.Contains(stripped, closeTag) {
		t.Errorf("empty ledger should strip the block, got:\n%q", stripped)
	}
	if !strings.Contains(stripped, "Fix the bug.") {
		t.Errorf("original body should survive stripping, got:\n%q", stripped)
	}
}

func TestApplyRunStatusSectionIdempotent(t *testing.T) {
	entries := []runStatusEntry{{Signature: runStatusSigInfra, Text: "retrying (attempt 2/5).", Count: 2}}
	first := applyRunStatusSection("Body.\n", entries)
	second := applyRunStatusSection(first, entries)
	if first != second {
		t.Errorf("re-applying the same ledger should be byte-identical\nfirst:\n%q\nsecond:\n%q", first, second)
	}
}

// runnerForStore returns a Runner whose per-issue meta store is rooted under a
// temp dir, enough to exercise the ledger persistence helpers.
func runnerForStore(t *testing.T) *Runner {
	t.Helper()
	return &Runner{IssuesDir: t.TempDir()}
}

func TestPostRunStatusFirstEventCreatesEntry(t *testing.T) {
	r := runnerForStore(t)
	if err := r.postRunStatus(1, runStatusSigRestart, "resuming (restart 1/3)."); err != nil {
		t.Fatalf("postRunStatus: %v", err)
	}
	entries := r.loadRunStatus(1)
	if len(entries) != 1 {
		t.Fatalf("expected 1 entry, got %d: %+v", len(entries), entries)
	}
	if entries[0].Signature != runStatusSigRestart || entries[0].Count != 1 {
		t.Errorf("unexpected entry: %+v", entries[0])
	}
	if entries[0].Text != "resuming (restart 1/3)." {
		t.Errorf("unexpected text: %q", entries[0].Text)
	}
}

func TestPostRunStatusSameSignatureCoalesces(t *testing.T) {
	r := runnerForStore(t)
	for _, note := range []string{
		"resuming (restart 1/3).",
		"resuming (restart 2/3).",
		"resuming (restart 3/3).",
	} {
		if err := r.postRunStatus(1, runStatusSigRestart, note); err != nil {
			t.Fatalf("postRunStatus: %v", err)
		}
	}
	entries := r.loadRunStatus(1)
	if len(entries) != 1 {
		t.Fatalf("same signature should coalesce to 1 entry, got %d: %+v", len(entries), entries)
	}
	if entries[0].Count != 3 {
		t.Errorf("expected count 3, got %d", entries[0].Count)
	}
	// The entry reflects the latest note, not the first.
	if entries[0].Text != "resuming (restart 3/3)." {
		t.Errorf("entry should carry the latest note, got %q", entries[0].Text)
	}
}

func TestPostRunStatusDifferentSignatureAddsEntry(t *testing.T) {
	r := runnerForStore(t)
	if err := r.postRunStatus(1, runStatusSigRestart, "restart note"); err != nil {
		t.Fatalf("postRunStatus: %v", err)
	}
	if err := r.postRunStatus(1, runStatusSigInfra, "infra note"); err != nil {
		t.Fatalf("postRunStatus: %v", err)
	}
	entries := r.loadRunStatus(1)
	if len(entries) != 2 {
		t.Fatalf("distinct signatures should add a second entry, got %d: %+v", len(entries), entries)
	}
	// Most recent first.
	if entries[0].Signature != runStatusSigInfra {
		t.Errorf("newest entry should be first, got %+v", entries)
	}
}

// TestPostRunStatusRevisitedSignatureMovesToFront guards the coalescing
// invariant that keeps the ledger bounded: revisiting an older signature
// updates its single entry in place and moves it to the front rather than
// appending a duplicate.
func TestPostRunStatusRevisitedSignatureMovesToFront(t *testing.T) {
	r := runnerForStore(t)
	_ = r.postRunStatus(1, runStatusSigRestart, "restart 1")
	_ = r.postRunStatus(1, runStatusSigInfra, "infra 1")
	_ = r.postRunStatus(1, runStatusSigRestart, "restart 2")

	entries := r.loadRunStatus(1)
	if len(entries) != 2 {
		t.Fatalf("revisiting a signature must not duplicate it, got %d: %+v", len(entries), entries)
	}
	if entries[0].Signature != runStatusSigRestart || entries[0].Count != 2 {
		t.Errorf("revisited entry should move to front with bumped count, got %+v", entries[0])
	}
	if entries[0].Text != "restart 2" {
		t.Errorf("revisited entry should carry the latest text, got %q", entries[0].Text)
	}
}

func TestPostRunStatusBoundsLedger(t *testing.T) {
	r := runnerForStore(t)
	// Post more distinct signatures than the cap allows.
	for i := range maxRunStatusEntries + 3 {
		sig := "sig-" + string(rune('a'+i))
		if err := r.postRunStatus(1, sig, "note "+sig); err != nil {
			t.Fatalf("postRunStatus: %v", err)
		}
	}
	entries := r.loadRunStatus(1)
	if len(entries) != maxRunStatusEntries {
		t.Fatalf("ledger should be capped at %d, got %d", maxRunStatusEntries, len(entries))
	}
	// The oldest signatures were dropped; the newest is at the front.
	if entries[0].Signature != "sig-"+string(rune('a'+maxRunStatusEntries+2)) {
		t.Errorf("newest signature should be first, got %+v", entries[0])
	}
}

func TestClearRunStatusEmptiesLedger(t *testing.T) {
	r := runnerForStore(t)
	_ = r.postRunStatus(1, runStatusSigRestart, "restart note")
	if len(r.loadRunStatus(1)) == 0 {
		t.Fatal("precondition: ledger should be non-empty")
	}
	r.clearRunStatus(1)
	if got := r.loadRunStatus(1); len(got) != 0 {
		t.Errorf("clearRunStatus should empty the ledger, got %+v", got)
	}
	// applyRunStatusSection on the cleared ledger strips the block.
	body := applyRunStatusSection("Body.\n", r.loadRunStatus(1))
	if strings.Contains(body, runStatusMarker) {
		t.Errorf("cleared ledger should leave no run-status block, got:\n%q", body)
	}
}

// TestPostRunStatusCoalescesManyFailuresIntoOneBlock is the #1177 scenario: K
// consecutive same-kind failures leave a single run-status block with a bounded
// count, not K comments.
func TestPostRunStatusCoalescesManyFailuresIntoOneBlock(t *testing.T) {
	r := runnerForStore(t)
	const failures = 20
	for i := 1; i <= failures; i++ {
		note := "worker OOMKilled, retrying (attempt " + string(rune('0'+i%10)) + "/5)."
		if err := r.postRunStatus(1, runStatusSigInfra, note); err != nil {
			t.Fatalf("postRunStatus: %v", err)
		}
	}
	entries := r.loadRunStatus(1)
	if len(entries) != 1 {
		t.Fatalf("20 same-kind failures should coalesce to 1 entry, got %d", len(entries))
	}
	if entries[0].Count != failures {
		t.Errorf("expected count %d, got %d", failures, entries[0].Count)
	}
	out := renderRunStatusSection(entries)
	if !strings.Contains(out, "occurred ×20") {
		t.Errorf("expected the ×20 occurrence tag, got:\n%s", out)
	}
}
