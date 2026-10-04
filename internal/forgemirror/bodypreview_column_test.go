package forgemirror

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"
)

// TestBodyPreviewFilledOnWrite pins the invariant the read path now depends on:
// both writes that can change a body also set the derived preview. If one ever
// stops doing so, a row renders a stale first line against a fresh body.
func TestBodyPreviewFilledOnWrite(t *testing.T) {
	m, err := openTestLoop(filepath.Join(t.TempDir(), "forge.db"))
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

	// The ON CONFLICT DO UPDATE branch, which is what every resync or webhook
	// refetch of an existing issue takes. Dropping body_preview from that SET
	// list left the whole suite green while production rendered a stale first
	// line against a fresh body.
	if _, err := m.UpsertIssue(IssueRow{
		Number:    7,
		Title:     "t",
		Body:      "SECOND line\nrest",
		State:     "open",
		UpdatedAt: time.Date(2026, 10, 4, 13, 0, 0, 0, time.UTC), // later, so the guard admits it
	}); err != nil {
		t.Fatalf("UpsertIssue (conflict branch): %v", err)
	}
	sum, err = m.GetIssueSummary(7)
	if err != nil {
		t.Fatal(err)
	}
	if sum.BodyPreview != "SECOND line" {
		t.Errorf("after the upsert conflict branch, preview = %q, want %q", sum.BodyPreview, "SECOND line")
	}
	if full, err := m.GetIssue(7); err != nil {
		t.Fatal(err)
	} else if full.BodyPreview != sum.BodyPreview {
		t.Errorf("GetIssue preview %q disagrees with GetIssueSummary %q; the two paths must read one column",
			full.BodyPreview, sum.BodyPreview)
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
	m, err := openTestLoop(filepath.Join(t.TempDir(), "forge.db"))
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

// newV4Mirror builds a genuine schema-v4 database: every migration up to v4
// applied, meta_schema pinned at 4, so a later Open performs a real v4->v5
// upgrade. Simulating it by blanking body_preview on a v5 file does not work --
// the backfill is gated on the migration having just run, which is the whole
// point of the gate.
func newV4Mirror(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", path+openPragmas)
	if err != nil {
		t.Fatal(err)
	}
	steps, err := migrationSteps()
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range steps {
		if step.version > 4 {
			continue
		}
		if _, err := db.Exec(step.sql); err != nil {
			t.Fatalf("apply schema v%d: %v", step.version, err)
		}
	}
	if _, err := db.Exec(`DELETE FROM meta_schema`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO meta_schema (version) VALUES (4)`); err != nil {
		t.Fatal(err)
	}
	if got, err := storedVersion(db); err != nil || got != 4 {
		t.Fatalf("setup: storedVersion = %d, %v; want 4", got, err)
	}
	return db
}

// TestBodyPreviewBackfillOnUpgrade covers the real v4->v5 path: rows written
// before the column existed have no preview, and the reduction is Go logic
// rather than SQL, so Open must fill them. Without this a pre-existing issue
// would render a blank preview until the forge happened to resend it, which for
// a quiet issue is never.
func TestBodyPreviewBackfillOnUpgrade(t *testing.T) {
	path := filepath.Join(t.TempDir(), "forge.db")
	db := newV4Mirror(t, path)
	if _, err := db.Exec(`INSERT INTO issues
		(number, title, body, state, author, html_url, labels_json, updated_at, fetched_at)
		VALUES (3, 't', 'real first line'||char(10)||'more', 'open', 'a', 'u', '[]', '2026-10-04T12:00:00Z', '2026-10-04T12:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	before := backfillRuns.Load()
	st, err := OpenStore(path)
	if err != nil {
		t.Fatalf("upgrade open: %v", err)
	}
	defer func() { _ = st.Close() }()
	// Rows that predate the shared database land under loop='' (schema v6
	// assigns that to anything already present). Real per-loop files are
	// IMPORTED under their loop name rather than migrated, so '' rows only
	// appear in this synthetic upgrade -- which is the path the backfill still
	// has to handle.
	m := st.Loop("")
	if backfillRuns.Load() != before+1 {
		t.Error("backfill did not run on the upgrade")
	}
	sum, err := m.GetIssueSummary(3)
	if err != nil {
		t.Fatal(err)
	}
	if sum.BodyPreview != "real first line" {
		t.Errorf("backfill left preview = %q, want %q", sum.BodyPreview, "real first line")
	}
}

// TestBodyPreviewBackfillSkippedOnceMigrated pins the gate: on an
// already-v5 database the backfill must not run at all. It used to rerun on
// every open, and its `WHERE body != ”` scan forces SQLite to materialise
// every body -- reintroducing "read every issue body" as a permanent startup
// cost in the change whose whole point is removing it.
func TestBodyPreviewBackfillSkippedOnceMigrated(t *testing.T) {
	path := filepath.Join(t.TempDir(), "forge.db")
	m, err := openTestLoop(path) // creates at v5
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}

	before := backfillRuns.Load()
	m2, err := openTestLoop(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = m2.Close() }()
	if got := backfillRuns.Load(); got != before {
		t.Errorf("backfill ran %d extra time(s) on an already-migrated database", got-before)
	}
}

// TestBodyPreviewBackfillLeavesDecorationOnlyBodiesAlone: a body that reduces
// to "" must not be queued for a write. The previous version of this test
// asserted the preview was "" -- which it is either way -- so it passed with
// the guard removed; it now goes through the real upgrade path and checks the
// row is left untouched.
func TestBodyPreviewBackfillLeavesDecorationOnlyBodiesAlone(t *testing.T) {
	path := filepath.Join(t.TempDir(), "forge.db")
	db := newV4Mirror(t, path)
	if _, err := db.Exec(`INSERT INTO issues
		(number, title, body, state, author, html_url, labels_json, updated_at, fetched_at)
		VALUES (4, 't', '---'||char(10)||'***', 'open', 'a', 'u', '[]', '2026-10-04T12:00:00Z', '2026-10-04T12:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	st, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	m := st.Loop("") // see TestBodyPreviewBackfillOnUpgrade
	sum, err := m.GetIssueSummary(4)
	if err != nil {
		t.Fatal(err)
	}
	if sum.BodyPreview != "" {
		t.Errorf("decoration-only body should have an empty preview, got %q", sum.BodyPreview)
	}
	// fetched_at untouched proves no UPDATE was issued for this row.
	if sum.FetchedAt != "2026-10-04T12:00:00Z" {
		t.Errorf("row was rewritten despite reducing to an empty preview (fetched_at = %q)", sum.FetchedAt)
	}
}
