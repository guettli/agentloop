package forgemirror

import (
	"database/sql"
	"path/filepath"
	"testing"
)

// TestPRAuthorColumnUpgradeFromV7 covers the real v7->v8 path on a file with
// existing PR rows (guettli/agentloop#1596): the upgrade keeps every row, gives
// it author ” (unknown — readers must resolve it, not trust it), and a later
// write can backfill the login.
func TestPRAuthorColumnUpgradeFromV7(t *testing.T) {
	path := filepath.Join(t.TempDir(), "forge.db")
	db, err := sql.Open("sqlite", path+openPragmas)
	if err != nil {
		t.Fatal(err)
	}
	steps, err := migrationSteps()
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range steps {
		if step.version > 7 {
			continue
		}
		if _, err := db.Exec(step.sql); err != nil {
			t.Fatalf("apply schema v%d: %v", step.version, err)
		}
	}
	if _, err := db.Exec(`DELETE FROM meta_schema`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO meta_schema (version) VALUES (7)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO prs
		(loop, number, state, merged, mergeability, head_branch, head_sha, base_branch, html_url, labels_json, updated_at, fetched_at)
		VALUES ('test', 42, 'open', 0, 'yes', 'issue-42-x', 'sha42', 'main', 'u', '[]', '2026-10-04T12:00:00Z', '2026-10-04T12:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	m, err := openTestLoop(path)
	if err != nil {
		t.Fatalf("open after upgrade: %v", err)
	}
	t.Cleanup(func() { _ = m.Close() })
	if v, err := storedVersion(m.db); err != nil || v != currentSchemaVersion {
		t.Fatalf("version = %d, %v; want %d", v, err, currentSchemaVersion)
	}
	row, err := m.GetPR(42)
	if err != nil {
		t.Fatalf("pre-upgrade row lost: %v", err)
	}
	if row.Author != "" || row.HeadSHA != "sha42" {
		t.Fatalf("upgraded row = %+v, want author '' and the old fields intact", row)
	}
	if err := m.BackfillPRAuthor(42, "alice"); err != nil {
		t.Fatal(err)
	}
	if row, _ := m.GetPR(42); row.Author != "alice" {
		t.Fatalf("author = %q after backfill, want alice", row.Author)
	}
}
