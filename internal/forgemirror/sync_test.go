package forgemirror

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

// fakeLister is a programmable ListFetcher whose label->issues map can change
// between runs to simulate out-of-band label changes (dropped webhooks).
type fakeLister struct {
	byLabel    map[string][]IssueRow
	openPRs    []PRRow
	issueCalls int32
}

func (f *fakeLister) FetchIssuesByLabel(_ context.Context, label string) ([]IssueRow, error) {
	atomic.AddInt32(&f.issueCalls, 1)
	return f.byLabel[label], nil
}
func (f *fakeLister) FetchPRsByLabel(_ context.Context, _ string) ([]PRRow, error) { return nil, nil }
func (f *fakeLister) FetchOpenPRs(_ context.Context) ([]PRRow, error)              { return f.openPRs, nil }

func TestColdSyncPopulatesLists(t *testing.T) {
	m, _ := testMirror(t)
	f := &fakeLister{
		byLabel: map[string][]IssueRow{
			"loop/code": {
				{Number: 1, State: "open", Labels: []string{"loop/code"}, UpdatedAt: time.Unix(10, 0)},
				{Number: 2, State: "open", Labels: []string{"loop/code"}, UpdatedAt: time.Unix(10, 0)},
			},
		},
		openPRs: []PRRow{{Number: 5, State: "open", HeadBranch: "issue-1-x", UpdatedAt: time.Unix(10, 0)}},
	}
	stats, err := m.ColdSync(context.Background(), f, []string{"loop/code"}, nil)
	if err != nil {
		t.Fatalf("ColdSync: %v", err)
	}
	if stats.IssuesSeen != 2 || stats.PRsSeen != 1 {
		t.Fatalf("stats = %+v, want 2 issues / 1 pr", stats)
	}
	got, _ := m.ListIssuesByLabel("loop/code", false)
	if len(got) != 2 {
		t.Fatalf("post-ColdSync list = %d, want 2", len(got))
	}
	if _, err := m.GetPR(5); err != nil {
		t.Fatalf("open PR not mirrored: %v", err)
	}
}

func TestResyncIdempotentReRun(t *testing.T) {
	m, _ := testMirror(t)
	f := &fakeLister{byLabel: map[string][]IssueRow{
		"loop/code": {{Number: 1, State: "open", Labels: []string{"loop/code"}, UpdatedAt: time.Unix(10, 0)}},
	}}
	if _, err := m.ResyncLists(context.Background(), f, []string{"loop/code"}, nil); err != nil {
		t.Fatalf("first resync: %v", err)
	}
	first, _ := m.GetIssue(1)
	// A second run over an unchanged fake must not regress or duplicate the row
	// (updated_at guard holds, PRIMARY KEY dedupes).
	if _, err := m.ResyncLists(context.Background(), f, []string{"loop/code"}, nil); err != nil {
		t.Fatalf("second resync: %v", err)
	}
	all, _ := m.ListIssuesByLabel("loop/code", false)
	if len(all) != 1 {
		t.Fatalf("idempotent re-run produced %d rows, want 1", len(all))
	}
	second, _ := m.GetIssue(1)
	if second.UpdatedAt != first.UpdatedAt {
		t.Fatal("re-run regressed the row's updated_at")
	}
}

func TestResyncHealsDiscovery(t *testing.T) {
	m, _ := testMirror(t)
	f := &fakeLister{byLabel: map[string][]IssueRow{"loop/code": nil}}
	// Initial sync: no issues carry the label yet.
	if _, err := m.ColdSync(context.Background(), f, []string{"loop/code"}, nil); err != nil {
		t.Fatalf("ColdSync: %v", err)
	}
	if all, _ := m.ListIssuesByLabel("loop/code", false); len(all) != 0 {
		t.Fatalf("expected no issues initially, got %d", len(all))
	}
	// A label is added out-of-band (simulating a dropped issues webhook): the
	// next resync re-lists and discovers it — the hourly backstop's job.
	f.byLabel["loop/code"] = []IssueRow{{Number: 9, State: "open", Labels: []string{"loop/code"}, UpdatedAt: time.Unix(20, 0)}}
	if _, err := m.ResyncLists(context.Background(), f, []string{"loop/code"}, nil); err != nil {
		t.Fatalf("resync: %v", err)
	}
	all, _ := m.ListIssuesByLabel("loop/code", false)
	if len(all) != 1 || all[0].Number != 9 {
		t.Fatalf("resync did not discover the out-of-band labelled issue: %+v", all)
	}
}

func TestETagLedger(t *testing.T) {
	m, _ := testMirror(t)
	key := IssueKey(1)
	if _, _, ok, _ := m.GetETag(key); ok {
		t.Fatal("unset etag reported present")
	}
	at := time.Unix(100, 0).UTC()
	if err := m.SetETag(key, `"abc"`, at); err != nil {
		t.Fatalf("SetETag: %v", err)
	}
	etag, fetchedAt, ok, err := m.GetETag(key)
	if err != nil || !ok {
		t.Fatalf("GetETag: ok=%v err=%v", ok, err)
	}
	if etag != `"abc"` || !fetchedAt.Equal(at) {
		t.Fatalf("etag round-trip mismatch: %q %v", etag, fetchedAt)
	}
	later := time.Unix(200, 0).UTC()
	if err := m.TouchFetchedAt(key, later); err != nil {
		t.Fatalf("TouchFetchedAt: %v", err)
	}
	etag2, ts2, _, _ := m.GetETag(key)
	if etag2 != `"abc"` || !ts2.Equal(later) {
		t.Fatalf("touch should advance time only: %q %v", etag2, ts2)
	}
}
