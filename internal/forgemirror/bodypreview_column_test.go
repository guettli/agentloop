package forgemirror

import (
	"path/filepath"
	"testing"
	"time"
)

// TestBodyPreviewFilledOnWrite pins the invariant the read path now depends on:
// both writes that can change a body also set the derived preview. If one ever
// stops doing so, a row renders a stale first line against a fresh body.
func TestBodyPreviewFilledOnWrite(t *testing.T) {
	m, err := Open(filepath.Join(t.TempDir(), "forge.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = m.Close() }()

	if _, err := m.UpsertIssue(IssueRow{
		Number:    7,
		Title:     "t",
		Body:      "## Heading\n\nprose below",
		State:     "open",
		UpdatedAt: time.Date(2026, 10, 4, 12, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatalf("UpsertIssue: %v", err)
	}
	sum, err := m.GetIssueSummary(7)
	if err != nil {
		t.Fatalf("GetIssueSummary: %v", err)
	}
	if sum.BodyPreview != "Heading" {
		t.Errorf("after UpsertIssue, preview = %q, want %q", sum.BodyPreview, "Heading")
	}

	if err := m.SetIssueBody(7, "rewritten first line\nsecond"); err != nil {
		t.Fatalf("SetIssueBody: %v", err)
	}
	sum, err = m.GetIssueSummary(7)
	if err != nil {
		t.Fatalf("GetIssueSummary: %v", err)
	}
	if sum.BodyPreview != "rewritten first line" {
		t.Errorf("after SetIssueBody, preview = %q; the two must move together", sum.BodyPreview)
	}
}

// TestGetIssueSummaryOmitsBody is the point of the split: the row read must not
// carry the markdown, since that read is what the event poller does once per
// issue per sweep (issue #1452).
func TestGetIssueSummaryOmitsBody(t *testing.T) {
	m, err := Open(filepath.Join(t.TempDir(), "forge.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = m.Close() }()
	if _, err := m.UpsertIssue(IssueRow{
		Number: 1, Title: "t", Body: "line one\nline two", State: "open", Labels: []string{"a"},
		UpdatedAt: time.Date(2026, 10, 4, 12, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatal(err)
	}
	sum, err := m.GetIssueSummary(1)
	if err != nil {
		t.Fatal(err)
	}
	if sum.BodyPreview != "line one" {
		t.Errorf("preview = %q", sum.BodyPreview)
	}
	if len(sum.Labels) != 1 || sum.Labels[0] != "a" {
		t.Errorf("labels = %v", sum.Labels)
	}
	// GetIssue is the one that carries it.
	full, err := m.GetIssue(1)
	if err != nil {
		t.Fatal(err)
	}
	if full.Body != "line one\nline two" {
		t.Errorf("GetIssue should still return the body, got %q", full.Body)
	}
}

// TestBodyPreviewBackfill covers the v5 migration path: rows written before the
// column existed have an empty preview, and the reduction is Go logic rather
// than SQL, so Open must fill them. Without this a pre-existing issue would
// render a blank preview until the forge happened to resend it.
func TestBodyPreviewBackfill(t *testing.T) {
	path := filepath.Join(t.TempDir(), "forge.db")
	m, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.UpsertIssue(IssueRow{
		Number: 3, Title: "t", Body: "real first line\nmore", State: "open",
		UpdatedAt: time.Date(2026, 10, 4, 12, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatal(err)
	}
	// Simulate a row that predates the column.
	if _, err := m.db.Exec(`UPDATE issues SET body_preview='' WHERE number=3`); err != nil {
		t.Fatal(err)
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}

	m2, err := Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = m2.Close() }()
	sum, err := m2.GetIssueSummary(3)
	if err != nil {
		t.Fatal(err)
	}
	if sum.BodyPreview != "real first line" {
		t.Errorf("backfill left preview = %q, want %q", sum.BodyPreview, "real first line")
	}
}

// TestBodyPreviewBackfillIdempotentForDecorationOnlyBodies: a body that reduces
// to "" must not be requeued on every open, or the backfill would scan and
// rewrite it forever.
func TestBodyPreviewBackfillIdempotentForDecorationOnlyBodies(t *testing.T) {
	path := filepath.Join(t.TempDir(), "forge.db")
	m, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.UpsertIssue(IssueRow{
		Number: 4, Title: "t", Body: "---\n***\n", State: "open",
		UpdatedAt: time.Date(2026, 10, 4, 12, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatal(err)
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	m2, err := Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = m2.Close() }()
	sum, err := m2.GetIssueSummary(4)
	if err != nil {
		t.Fatal(err)
	}
	if sum.BodyPreview != "" {
		t.Errorf("decoration-only body should have an empty preview, got %q", sum.BodyPreview)
	}
}
