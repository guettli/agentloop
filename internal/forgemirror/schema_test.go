package forgemirror

import (
	"path/filepath"
	"testing"
)

func TestOpenMigratesToCurrent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "forge.db")
	m, err := openTestLoop(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = m.Close() }()

	v, err := m.SchemaVersion()
	if err != nil {
		t.Fatalf("SchemaVersion: %v", err)
	}
	if v != currentSchemaVersion {
		t.Fatalf("schema version = %d, want %d", v, currentSchemaVersion)
	}
}

func TestOpenIsIdempotent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "forge.db")
	m, err := openTestLoop(path)
	if err != nil {
		t.Fatalf("first Open: %v", err)
	}
	if err := m.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Re-opening an already-migrated file must be a no-op, not re-run DDL.
	m2, err := openTestLoop(path)
	if err != nil {
		t.Fatalf("second Open: %v", err)
	}
	defer func() { _ = m2.Close() }()
	v, err := m2.SchemaVersion()
	if err != nil {
		t.Fatalf("SchemaVersion: %v", err)
	}
	if v != currentSchemaVersion {
		t.Fatalf("schema version after reopen = %d, want %d", v, currentSchemaVersion)
	}
}

func TestMigrateRejectsNewerSchema(t *testing.T) {
	path := filepath.Join(t.TempDir(), "forge.db")
	m, err := openTestLoop(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	// Forge a version from the future.
	if _, err := m.db.Exec(`UPDATE meta_schema SET version = ?`, currentSchemaVersion+1); err != nil {
		t.Fatalf("bump version: %v", err)
	}
	if err := migrate(m.db); err == nil {
		t.Fatal("migrate accepted a newer-than-supported schema; want error")
	}
	_ = m.Close()
}

func TestExpectedTablesExist(t *testing.T) {
	path := filepath.Join(t.TempDir(), "forge.db")
	m, err := openTestLoop(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = m.Close() }()

	want := []string{"meta_schema", "issues", "prs", "comments", "label_events", "ci_status", "forge_etags", "dirty_queue"}
	for _, tbl := range want {
		var name string
		err := m.db.QueryRow(
			`SELECT name FROM sqlite_master WHERE type='table' AND name=?`, tbl,
		).Scan(&name)
		if err != nil {
			t.Errorf("table %q missing: %v", tbl, err)
		}
	}
}

// TestSchemaV4DropsWorkflowRuns pins the #352 cleanup: the workflow_runs table
// from v1 must not survive a fresh migration to current. ci_status (v2) is the
// surviving CI cache.
func TestSchemaV4DropsWorkflowRuns(t *testing.T) {
	path := filepath.Join(t.TempDir(), "forge.db")
	m, err := openTestLoop(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = m.Close() }()

	var name string
	err = m.db.QueryRow(
		`SELECT name FROM sqlite_master WHERE type='table' AND name='workflow_runs'`,
	).Scan(&name)
	if err == nil {
		t.Fatal("workflow_runs table still exists after migration to v4")
	}
}

func TestResourceKeyConstructors(t *testing.T) {
	cases := []struct {
		got  ResourceKey
		want string
	}{
		{IssueKey(142), "issues/142"},
		{PRKey(77), "pulls/77"},
		{PRCIKey(77), "pulls/77/ci"},
		{CommentsKey("issue", 142), "issues/142/comments"},
		{CommentsKey("pr", 77), "pulls/77/comments"},
		{LabelEventsKey(9), "issues/9/labelevents"},
		{WorkflowRunsKey(), "actions/runs"},
		{OpenPRsKey(), "pulls/open"},
		{RepoAccessKey(), "repo/access"},
		{IssueLabelListKey("loop/plan"), "issues-by-label/loop/plan"},
	}
	for _, c := range cases {
		if c.got.String() != c.want {
			t.Errorf("got %q, want %q", c.got, c.want)
		}
	}
}
