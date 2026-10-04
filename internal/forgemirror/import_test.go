package forgemirror

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"
)

// seedLegacyLoop writes a schema-v5 per-loop file with one row in every table,
// which is what the importer has to pick up.
func seedLegacyLoop(t *testing.T, dataDir, loop string, issueNum int, title string) {
	t.Helper()
	dir := filepath.Join(dataDir, loop)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	db := newV5LegacyDB(t, filepath.Join(dir, "forge.db"))
	defer func() { _ = db.Close() }()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatalf("seed %s: %v", loop, err)
		}
	}
	exec(`INSERT INTO issues (number, title, body, state, author, html_url, labels_json, updated_at, fetched_at)
	      VALUES (?, ?, 'first line'||char(10)||'rest', 'open', 'a', 'u', '["L"]', '2026-10-04T12:00:00Z', '2026-10-04T12:00:00Z')`, issueNum, title)
	exec(`INSERT INTO prs (number, state, merged, mergeability, head_branch, head_sha, base_branch, html_url, labels_json, updated_at, fetched_at)
	      VALUES (?, 'open', 0, 'unknown', ?, 'sha-'||?, 'main', 'u', '[]', '2026-10-04T12:00:00Z', '2026-10-04T12:00:00Z')`, issueNum, loop+"-branch", loop)
	exec(`INSERT INTO comments (id, parent_kind, parent_num, author, body, created_at, updated_at, fetched_at)
	      VALUES (?, 'issue', ?, ?, 'hi', '2026-10-04T12:00:00Z', '2026-10-04T12:00:00Z', '2026-10-04T12:00:00Z')`, issueNum, issueNum, loop)
	exec(`INSERT INTO label_events (issue_num, name, action, created_at) VALUES (?, ?, 'labeled', '2026-10-04T12:00:00Z')`, issueNum, loop)
	exec(`INSERT INTO ci_status (sha, branch, status, fetched_at) VALUES ('shared-sha', 'main', ?, '2026-10-04T12:00:00Z')`, loop)
	exec(`INSERT INTO forge_etags (resource_key, etag, fetched_at) VALUES ('issues/1', ?, '2026-10-04T12:00:00Z')`, "etag-"+loop)
}

// newV5LegacyDB builds a database at the pre-shared schema (v5): the chain up
// to v5, which is the shape every live per-loop forge.db is in.
func newV5LegacyDB(t *testing.T, path string) *sql.DB {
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
		if step.version > 5 {
			continue
		}
		if _, err := db.Exec(step.sql); err != nil {
			t.Fatalf("apply legacy schema v%d: %v", step.version, err)
		}
	}
	return db
}

// TestImportPerLoopFiles is the migration's correctness test: two legacy files
// with OVERLAPPING identifiers must land in the shared database separated by
// loop, not merged or overwritten.
func TestImportPerLoopFiles(t *testing.T) {
	dataDir := t.TempDir()
	seedLegacyLoop(t, dataDir, loopA, 7, "A title")
	seedLegacyLoop(t, dataDir, loopB, 7, "B title")

	st, err := OpenStore(filepath.Join(dataDir, "forge.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	if err := ImportPerLoopFiles(st, dataDir, []string{loopA, loopB}); err != nil {
		t.Fatalf("ImportPerLoopFiles: %v", err)
	}

	for _, tc := range []struct{ loop, title string }{{loopA, "A title"}, {loopB, "B title"}} {
		m := st.Loop(tc.loop)
		iss, err := m.GetIssue(7)
		if err != nil {
			t.Fatalf("GetIssue(%s): %v", tc.loop, err)
		}
		if iss.Title != tc.title {
			t.Errorf("issue title for %s = %q, want %q", tc.loop, iss.Title, tc.title)
		}
		// The preview is recomputed on import, so it does not depend on the
		// legacy row having had one.
		if iss.BodyPreview != "first line" {
			t.Errorf("imported preview for %s = %q, want %q", tc.loop, iss.BodyPreview, "first line")
		}
		if pr, err := m.GetPR(7); err != nil {
			t.Errorf("GetPR(%s): %v", tc.loop, err)
		} else if pr.HeadBranch != tc.loop+"-branch" {
			t.Errorf("PR branch for %s = %q", tc.loop, pr.HeadBranch)
		}
		cs, err := m.ListIssueComments(7)
		if err != nil || len(cs) != 1 || cs[0].Author != tc.loop {
			t.Errorf("comments for %s = %+v, %v", tc.loop, cs, err)
		}
		les, err := m.ListIssueLabelEvents(7)
		if err != nil || len(les) != 1 || les[0].Name != tc.loop {
			t.Errorf("label events for %s = %+v, %v", tc.loop, les, err)
		}
		// ci_status and etags shared their keys across the two files.
		if st2, ok := m.FreshCIStatus("shared-sha", 1<<62); !ok || st2 != tc.loop {
			t.Errorf("ci status for %s = %q, %v", tc.loop, st2, ok)
		}
		if e, _, _, err := m.GetETag(ResourceKey("issues/1")); err != nil || e != "etag-"+tc.loop {
			t.Errorf("etag for %s = %q, %v", tc.loop, e, err)
		}
	}
}

// TestImportPerLoopFilesIsIdempotent: the importer sits unconditionally in the
// startup path, so a second run must do nothing rather than duplicate or
// clobber rows that the daemon has since updated.
func TestImportPerLoopFilesIsIdempotent(t *testing.T) {
	dataDir := t.TempDir()
	seedLegacyLoop(t, dataDir, loopA, 7, "A title")
	st, err := OpenStore(filepath.Join(dataDir, "forge.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	if err := ImportPerLoopFiles(st, dataDir, []string{loopA}); err != nil {
		t.Fatal(err)
	}
	// Simulate the daemon moving on: the live row diverges from the legacy file.
	m := st.Loop(loopA)
	if err := m.SetIssueBody(7, "moved on"); err != nil {
		t.Fatal(err)
	}
	if err := ImportPerLoopFiles(st, dataDir, []string{loopA}); err != nil {
		t.Fatal(err)
	}
	iss, err := m.GetIssue(7)
	if err != nil {
		t.Fatal(err)
	}
	if iss.Body != "moved on" {
		t.Errorf("second import clobbered a live row: body = %q", iss.Body)
	}
}

// TestImportPerLoopFilesSkipsUnreadable: one corrupt legacy file must not stop
// the others or fail startup -- that loop just starts cold.
func TestImportPerLoopFilesSkipsUnreadable(t *testing.T) {
	dataDir := t.TempDir()
	seedLegacyLoop(t, dataDir, loopA, 7, "A title")
	bad := filepath.Join(dataDir, loopB)
	if err := os.MkdirAll(bad, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bad, "forge.db"), []byte("this is not a database"), 0o644); err != nil {
		t.Fatal(err)
	}
	st, err := OpenStore(filepath.Join(dataDir, "forge.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	if err := ImportPerLoopFiles(st, dataDir, []string{loopA, loopB}); err != nil {
		t.Fatalf("a corrupt legacy file must not fail the import: %v", err)
	}
	if _, err := st.Loop(loopA).GetIssue(7); err != nil {
		t.Errorf("the good loop was not imported: %v", err)
	}
}

// TestImportRetriesAfterAFailedLoop is the regression test for the marker bug:
// the marker used to be ONE global row written after the whole pass regardless
// of failures, so a transient error on one legacy file permanently marked that
// loop imported-with-nothing -- its comments, label events and etags gone with
// no retry. It is now per loop and written inside that loop's transaction.
func TestImportRetriesAfterAFailedLoop(t *testing.T) {
	dataDir := t.TempDir()
	seedLegacyLoop(t, dataDir, loopA, 7, "A title")
	bad := filepath.Join(dataDir, loopB)
	if err := os.MkdirAll(bad, 0o755); err != nil {
		t.Fatal(err)
	}
	badPath := filepath.Join(bad, "forge.db")
	if err := os.WriteFile(badPath, []byte("not a database"), 0o644); err != nil {
		t.Fatal(err)
	}

	st, err := OpenStore(filepath.Join(dataDir, "forge.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	if err := ImportPerLoopFiles(st, dataDir, []string{loopA, loopB}); err != nil {
		t.Fatal(err)
	}

	// Repair the file the way an operator would, then re-run: the failed loop
	// must still be retried, while the one that succeeded is not re-imported.
	if err := os.Remove(badPath); err != nil {
		t.Fatal(err)
	}
	seedLegacyLoop(t, dataDir, loopB, 9, "B title")
	if err := ImportPerLoopFiles(st, dataDir, []string{loopA, loopB}); err != nil {
		t.Fatal(err)
	}
	if iss, err := st.Loop(loopB).GetIssue(9); err != nil {
		t.Errorf("the loop that failed first time was never retried: %v", err)
	} else if iss.Title != "B title" {
		t.Errorf("retried import brought the wrong row: %+v", iss)
	}
}
