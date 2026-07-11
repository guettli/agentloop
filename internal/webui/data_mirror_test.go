package webui

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// writeDemoLoop creates a minimal one-prompt loop so Data.FindRepo succeeds.
func writeDemoLoop(t *testing.T, loopDir string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(loopDir, "demo", "prompts"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(loopDir, "demo", "config.yaml"),
		[]byte("repoURL: https://example.com/x/y\nusernames: [alice]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(loopDir, "demo", "prompts", "plan.md"),
		[]byte("---\ninputLabel: loop/plan\ninProcessLabel: loop/plan-in-process\noutputLabel: loop/plan-done\n---\nbody\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestIssueViewEnrichedFromMirror(t *testing.T) {
	loopDir := t.TempDir()
	dataDir := t.TempDir()
	writeDemoLoop(t, loopDir)
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	writeIssue(t, dataDir, "demo", 7, issueFixture{prompt: "plan", runStart: now.Add(-time.Hour), runOutput: stopReasonResult("end_turn")})

	d := NewData(storeFromDir(t, loopDir), dataDir)
	var gotLoop string
	var gotN int
	d.IssueMirror = func(loop string, n int) ([]string, string, string, string, bool) {
		gotLoop, gotN = loop, n
		return []string{"loop/plan-done", "bug"}, "## Plan\n\ndo the thing", "Add the thing", "open", true
	}

	det, err := d.Issue("demo", 7, now)
	if err != nil {
		t.Fatalf("Issue: %v", err)
	}
	if gotLoop != "demo" || gotN != 7 {
		t.Errorf("IssueMirror called with (%q,%d), want (demo,7)", gotLoop, gotN)
	}
	if len(det.Labels) != 2 || det.Labels[0] != "loop/plan-done" {
		t.Errorf("labels = %v", det.Labels)
	}
	if det.Body != "## Plan\n\ndo the thing" {
		t.Errorf("body = %q", det.Body)
	}
	if det.Title != "Add the thing" {
		t.Errorf("title = %q", det.Title)
	}
	if det.Closed {
		t.Errorf("Closed = true for an open issue")
	}
}

// TestIssueViewMirrorClosedStatePropagates asserts that when the forge mirror
// reports state="closed" the IssueView.Closed bit flips to true (issue #763),
// so ClassifyWait can render the terminal "closed" chip instead of a stale
// live wait vocabulary.
func TestIssueViewMirrorClosedStatePropagates(t *testing.T) {
	loopDir := t.TempDir()
	dataDir := t.TempDir()
	writeDemoLoop(t, loopDir)
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	writeIssue(t, dataDir, "demo", 7, issueFixture{prompt: "plan", runStart: now.Add(-time.Hour), runOutput: stopReasonResult("end_turn")})

	d := NewData(storeFromDir(t, loopDir), dataDir)
	d.IssueMirror = func(string, int) ([]string, string, string, string, bool) {
		return nil, "", "Old bug", "closed", true
	}

	det, err := d.Issue("demo", 7, now)
	if err != nil {
		t.Fatalf("Issue: %v", err)
	}
	if !det.Closed {
		t.Errorf("Closed = false, want true when mirror reports state=closed")
	}
}

func TestIssueViewNoMirrorLeavesEmpty(t *testing.T) {
	loopDir := t.TempDir()
	dataDir := t.TempDir()
	writeDemoLoop(t, loopDir)
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	writeIssue(t, dataDir, "demo", 7, issueFixture{prompt: "plan"})

	d := NewData(storeFromDir(t, loopDir), dataDir) // no IssueMirror wired
	det, err := d.Issue("demo", 7, now)
	if err != nil {
		t.Fatalf("Issue: %v", err)
	}
	if len(det.Labels) != 0 || det.Body != "" || det.Title != "" {
		t.Errorf("expected empty fields without a mirror, got labels=%v body=%q title=%q", det.Labels, det.Body, det.Title)
	}
}

func TestIssueViewMirrorMissNotFatal(t *testing.T) {
	loopDir := t.TempDir()
	dataDir := t.TempDir()
	writeDemoLoop(t, loopDir)
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	writeIssue(t, dataDir, "demo", 7, issueFixture{prompt: "plan"})

	d := NewData(storeFromDir(t, loopDir), dataDir)
	// Mirror present but the issue is not mirrored yet (ok=false).
	d.IssueMirror = func(string, int) ([]string, string, string, string, bool) { return nil, "", "", "", false }
	det, err := d.Issue("demo", 7, now)
	if err != nil {
		t.Fatalf("Issue: %v", err)
	}
	if len(det.Labels) != 0 || det.Body != "" || det.Title != "" {
		t.Errorf("miss should leave fields empty, got labels=%v body=%q title=%q", det.Labels, det.Body, det.Title)
	}
}
