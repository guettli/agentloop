package otelstore

import (
	"context"
	"strings"
	"testing"
	"time"
)

// TestMemoryStoreForgeAPIUsageUnconfigured guards the "no data yet" branch: a
// bare MemoryStore mirrors production where CLICKHOUSE_DSN is unset and
// ForgeAPIUsage returns a diagnostic error the webui handler translates to
// 503. Once WriteForgeAPIUsage is called the store flips to the "configured"
// branch and returns rows.
func TestMemoryStoreForgeAPIUsageUnconfigured(t *testing.T) {
	m := NewMemoryStore()
	rows, err := m.ForgeAPIUsage(context.Background(), time.Hour, ForgeAPIUsageGroupByOp, 10)
	if err == nil {
		t.Fatalf("want error from unconfigured store; got rows=%v", rows)
	}
	if !strings.Contains(err.Error(), "not configured") {
		t.Errorf("error should mention not configured; got %v", err)
	}
}

// TestMemoryStoreForgeAPIUsageGroupByOp exercises the ranking + aggregation
// logic: samples with the same op collapse into one row, the "" bucket is
// filtered out (so unattributed calls do not crowd out real callers), and
// rows are returned sorted by call count descending.
func TestMemoryStoreForgeAPIUsageGroupByOp(t *testing.T) {
	m := NewMemoryStore()
	m.WriteForgeAPIUsage([]ForgeAPIUsageSample{
		{Op: "tracker.ListIssues", Route: "/repos/{owner}/{repo}/issues", Repo: "foo/bar", Loop: "demo", Calls: 300},
		{Op: "tracker.ListIssues", Route: "/repos/{owner}/{repo}/issues", Repo: "foo/baz", Loop: "demo", Calls: 200},
		{Op: "tracker.ListOpenPRs", Route: "/repos/{owner}/{repo}/pulls", Repo: "foo/bar", Loop: "demo", Calls: 400},
		{Op: "", Route: "/user", Repo: "", Loop: "demo", Calls: 999},
	})
	rows, err := m.ForgeAPIUsage(context.Background(), 24*time.Hour, ForgeAPIUsageGroupByOp, 10)
	if err != nil {
		t.Fatalf("ForgeAPIUsage: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("want 2 rows (empty op filtered out); got %d: %+v", len(rows), rows)
	}
	if rows[0].Key != "tracker.ListIssues" || rows[0].Calls != 500 {
		t.Errorf("rows[0] = %+v, want tracker.ListIssues/500", rows[0])
	}
	if rows[1].Key != "tracker.ListOpenPRs" || rows[1].Calls != 400 {
		t.Errorf("rows[1] = %+v, want tracker.ListOpenPRs/400", rows[1])
	}
}

// TestMemoryStoreForgeAPIUsageLimit caps the returned slice at the requested
// limit so a low-cardinality label blowout does not crush the render.
func TestMemoryStoreForgeAPIUsageLimit(t *testing.T) {
	m := NewMemoryStore()
	samples := make([]ForgeAPIUsageSample, 0, 50)
	for i := 0; i < 50; i++ {
		samples = append(samples, ForgeAPIUsageSample{
			Op: string(rune('A' + i%26)), Calls: int64(50 - i),
		})
	}
	m.WriteForgeAPIUsage(samples)
	rows, err := m.ForgeAPIUsage(context.Background(), time.Hour, ForgeAPIUsageGroupByOp, 5)
	if err != nil {
		t.Fatalf("ForgeAPIUsage: %v", err)
	}
	if len(rows) != 5 {
		t.Errorf("want 5 rows, got %d", len(rows))
	}
}

// TestMemoryStoreForgeAPIUsageAllGroupBys covers the switch in the group-by
// selector so a typo in one arm surfaces here rather than in the handler.
func TestMemoryStoreForgeAPIUsageAllGroupBys(t *testing.T) {
	m := NewMemoryStore()
	m.WriteForgeAPIUsage([]ForgeAPIUsageSample{
		{Op: "X", Route: "/r", Repo: "o/p", Loop: "l1", Calls: 7},
	})
	for _, g := range []ForgeAPIUsageGroupBy{
		ForgeAPIUsageGroupByOp,
		ForgeAPIUsageGroupByRoute,
		ForgeAPIUsageGroupByRepo,
		ForgeAPIUsageGroupByLoop,
	} {
		rows, err := m.ForgeAPIUsage(context.Background(), time.Hour, g, 10)
		if err != nil {
			t.Fatalf("group-by %q: %v", g, err)
		}
		if len(rows) != 1 || rows[0].Calls != 7 {
			t.Errorf("group-by %q: rows=%+v, want single row with 7 calls", g, rows)
		}
	}
}

// TestClickHouseStoreForgeAPIUsageUnknownGroupBy asserts the ClickHouse
// implementation validates the group-by column before firing the query. The
// unit test doesn't need a live ClickHouse — the validation runs before we
// touch the driver.
func TestClickHouseStoreForgeAPIUsageUnknownGroupBy(t *testing.T) {
	c := &ClickHouseStore{}
	if _, err := c.ForgeAPIUsage(context.Background(), time.Hour, ForgeAPIUsageGroupBy("bogus"), 10); err == nil {
		t.Fatalf("want error for unknown group-by")
	}
}
