package forgemirror

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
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

// TestSchemaV7IndexesAndStats pins the index work from schema v7 and the
// statistics that make the planner able to use it. Both were found by reading
// EXPLAIN QUERY PLAN against the live production mirror, and both are the kind
// of thing that silently regresses: an index nobody queries and a plan nobody
// checks look identical to a working one.
func TestSchemaV7IndexesAndStats(t *testing.T) {
	path := filepath.Join(t.TempDir(), "forge.db")
	m, err := openTestLoop(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = m.Close() }()

	// Enough rows that the planner has something to reason about, with
	// DISTINCT head_shas: the point of the index is selectivity, and sixty PRs
	// sharing one SHA would correctly look non-selective and be ignored.
	for n := range 60 {
		if _, err := m.UpsertPR(PRRow{
			Number: n + 1, State: "open", Mergeability: "unknown",
			HeadBranch: fmt.Sprintf("branch-%d", n), HeadSHA: fmt.Sprintf("sha-%d", n),
			UpdatedAt: time.Now(),
		}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := m.db.Exec(`ANALYZE`); err != nil {
		t.Fatal(err)
	}

	plan := func(q string) string {
		t.Helper()
		rows, err := m.db.Query("EXPLAIN QUERY PLAN " + q)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = rows.Close() }()
		var out string
		for rows.Next() {
			var a, b, c int
			var detail string
			if err := rows.Scan(&a, &b, &c, &detail); err != nil {
				t.Fatal(err)
			}
			out += detail + "\n"
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return out
	}

	// The head_sha lookup must use its own index, not fall back to seeking on
	// the loop prefix of the primary key and scanning the loop's PRs.
	if got := plan(`SELECT number FROM prs WHERE loop='test' AND head_sha='sha-7' AND state='open' ORDER BY number LIMIT 1`); !strings.Contains(got, "prs_head_sha") {
		t.Errorf("head_sha lookup is not using prs_head_sha:\n%s", got)
	}

	// listComments orders by (created_at, id); the index must cover both so
	// there is no sort.
	if got := plan(`SELECT id FROM comments WHERE loop='test' AND parent_kind='issue' AND parent_num=1 ORDER BY created_at, id`); strings.Contains(got, "TEMP B-TREE") {
		t.Errorf("comments list still sorts; comments_parent should cover the id tiebreak:\n%s", got)
	}

}

// TestOpenWritesPlannerStatistics: PRAGMA optimize on open must leave
// statistics behind, or the planner guesses every index choice. Production ran
// with no sqlite_stat1 at all, which is how prs_head_branch came to be ignored
// by a query that filtered on exactly that column.
//
// Deliberately never calls ANALYZE. The assertion used to live in
// TestSchemaV7IndexesAndStats, which runs ANALYZE itself four lines earlier, so
// it passed with the PRAGMA replaced by SELECT 1 -- it was testing the test.
// Here the only thing that can create sqlite_stat1 is the open path.
func TestOpenWritesPlannerStatistics(t *testing.T) {
	path := filepath.Join(t.TempDir(), "forge.db")
	st, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	m := st.Loop("test")
	for n := range 40 {
		if _, err := m.UpsertPR(PRRow{
			Number: n + 1, State: "open", Mergeability: "unknown",
			HeadBranch: fmt.Sprintf("branch-%d", n), HeadSHA: fmt.Sprintf("sha-%d", n),
			UpdatedAt: time.Now(),
		}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := m.UpsertIssue(IssueRow{
		Number: 1, Title: "t", State: "open", UpdatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	// Reopen: this is the call whose PRAGMA optimize must write stats.
	st2, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st2.Close() })
	m2 := st2.Loop("test")

	var n int
	if err := m2.db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE name='sqlite_stat1'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n == 0 {
		t.Fatal("no sqlite_stat1 after a reopen: the planner has no statistics and will guess index choices")
	}
	// And the stats must actually cover the tables the read path queries, not
	// merely exist.
	var tbls int
	if err := m2.db.QueryRow(`SELECT count(DISTINCT tbl) FROM sqlite_stat1 WHERE tbl IN ('issues','prs')`).Scan(&tbls); err != nil {
		t.Fatal(err)
	}
	if tbls < 2 {
		t.Errorf("sqlite_stat1 covers %d of the two hot tables (issues, prs); PRAGMA optimize did not analyse them", tbls)
	}
}
