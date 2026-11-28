package tracker

import (
	"context"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	forges "github.com/git-pkgs/forge"

	"github.com/guettli/agentloop/internal/forgemirror"
)

// countingTracker is a minimal in-memory Tracker that counts read calls so a
// test can assert the CachedClient does NOT hit the forge when the mirror can
// serve a read.
type countingTracker struct {
	issues map[int]forges.Issue
	prs    map[int]*PRDetail

	getIssueCalls   int32
	getPRCalls      int32
	listByLabelHits int32

	setLabelsCalls  int32
	updateBodyCalls int32

	ciStatus string // verdict GetCIStatus returns (default pending)
	ciCalls  int32

	findPR *PR

	issueComments        []forges.Comment
	listIssueCommentsHit int32
	prComments           []forges.Comment
	listPRCommentsHit    int32

	ensureLabelCalls int32
	ensureLabelErr   error

	checkAccessCalls int32
	checkAccessErr   error

	workflowRuns        []WorkflowRun
	workflowRunsErr     error
	listWorkflowRunsHit int32

	rerunFailedRuns []int64
	rerunFailedErr  error

	openPRs        []PR
	openPRsErr     error
	listOpenPRsHit int32

	batchPRStatus      map[int]*PRStatus
	batchPRStatusErr   error
	batchPRStatusCalls int32

	labelEvents        []LabelEvent
	labelEventErr      error
	listLabelEventsHit int32
}

func newCountingTracker() *countingTracker {
	return &countingTracker{issues: map[int]forges.Issue{}, prs: map[int]*PRDetail{}}
}

func (c *countingTracker) GetIssue(_ context.Context, n int) (forges.Issue, error) {
	atomic.AddInt32(&c.getIssueCalls, 1)
	i, ok := c.issues[n]
	if !ok {
		return forges.Issue{}, forges.ErrNotFound
	}
	return i, nil
}
func (c *countingTracker) GetPR(_ context.Context, n int) (*PRDetail, error) {
	atomic.AddInt32(&c.getPRCalls, 1)
	d, ok := c.prs[n]
	if !ok {
		return nil, forges.ErrNotFound
	}
	return d, nil
}
func (c *countingTracker) ListIssuesByLabel(_ context.Context, _ string, _ bool) ([]forges.Issue, error) {
	atomic.AddInt32(&c.listByLabelHits, 1)
	out := make([]forges.Issue, 0, len(c.issues))
	for _, i := range c.issues {
		out = append(out, i)
	}
	return out, nil
}
func (c *countingTracker) ListIssues(_ context.Context, _ bool) ([]forges.Issue, error) {
	out := make([]forges.Issue, 0, len(c.issues))
	for _, i := range c.issues {
		out = append(out, i)
	}
	return out, nil
}
func (c *countingTracker) SetLabels(_ context.Context, _ int, _ []string) error {
	atomic.AddInt32(&c.setLabelsCalls, 1)
	return nil
}

// Remaining Tracker methods are no-ops/empty for these tests.
func (c *countingTracker) EnsureLabel(context.Context, string, string) error {
	atomic.AddInt32(&c.ensureLabelCalls, 1)
	return c.ensureLabelErr
}

func (c *countingTracker) CheckRepoWriteAccess(context.Context) error {
	atomic.AddInt32(&c.checkAccessCalls, 1)
	return c.checkAccessErr
}
func (c *countingTracker) CreateComment(context.Context, int, string) error   { return nil }
func (c *countingTracker) CreatePRComment(context.Context, int, string) error { return nil }
func (c *countingTracker) UpdateIssueBody(context.Context, int, string) error {
	atomic.AddInt32(&c.updateBodyCalls, 1)
	return nil
}
func (c *countingTracker) ListIssueComments(context.Context, int) ([]forges.Comment, error) {
	atomic.AddInt32(&c.listIssueCommentsHit, 1)
	return c.issueComments, nil
}
func (c *countingTracker) FindPRByBranchPrefix(_ context.Context, _ string, accept PRAcceptFunc) (*PR, error) {
	if c.findPR != nil && !accept.accepts(*c.findPR) {
		return nil, nil
	}
	return c.findPR, nil
}
func (c *countingTracker) FindMergedPRByBranchPrefix(context.Context, string, PRAcceptFunc) (*PR, error) {
	return nil, nil
}
func (c *countingTracker) GetCIStatus(context.Context, string, string) (string, error) {
	atomic.AddInt32(&c.ciCalls, 1)
	if c.ciStatus != "" {
		return c.ciStatus, nil
	}
	return CIStatusPending, nil
}
func (c *countingTracker) CreatePR(context.Context, CreatePROpts) (int, string, error) {
	return 0, "", nil
}
func (c *countingTracker) UpdatePRBody(context.Context, int, string) error { return nil }
func (c *countingTracker) GetPRBody(context.Context, int) (string, error)  { return "", nil }
func (c *countingTracker) UpdatePRBase(context.Context, int, string) error { return nil }
func (c *countingTracker) ListPRComments(context.Context, int) ([]forges.Comment, error) {
	atomic.AddInt32(&c.listPRCommentsHit, 1)
	return c.prComments, nil
}
func (c *countingTracker) BehindUpstream(context.Context) (int, bool, string, error) {
	return 0, false, "", nil
}
func (c *countingTracker) ListIssuesByLabelLive(ctx context.Context, label string, openOnly bool) ([]forges.Issue, error) {
	return c.ListIssuesByLabel(ctx, label, openOnly)
}
func (c *countingTracker) GetIssueLive(ctx context.Context, number int) (forges.Issue, error) {
	return c.GetIssue(ctx, number)
}
func (c *countingTracker) SyncUpstream(context.Context, []string) (SyncUpstreamResult, error) {
	return SyncUpstreamResult{}, nil
}
func (c *countingTracker) ListWorkflowRuns(context.Context) ([]WorkflowRun, error) {
	atomic.AddInt32(&c.listWorkflowRunsHit, 1)
	if c.workflowRunsErr != nil {
		return nil, c.workflowRunsErr
	}
	return c.workflowRuns, nil
}
func (c *countingTracker) RerunFailedJobs(_ context.Context, runID int64) error {
	c.rerunFailedRuns = append(c.rerunFailedRuns, runID)
	return c.rerunFailedErr
}
func (c *countingTracker) CreateIssue(context.Context, string, string, []string) (forges.Issue, error) {
	return forges.Issue{}, nil
}
func (c *countingTracker) MergePR(context.Context, int, string) error           { return nil }
func (c *countingTracker) UpdatePRBranch(context.Context, int) error            { return nil }
func (c *countingTracker) CloseIssue(context.Context, int) error                { return nil }
func (c *countingTracker) ReopenIssue(context.Context, int) error               { return nil }
func (c *countingTracker) ClosePR(context.Context, int) error                   { return nil }
func (c *countingTracker) ListPRsByLabel(context.Context, string) ([]PR, error) { return nil, nil }
func (c *countingTracker) ListOpenPRs(context.Context) ([]PR, error) {
	atomic.AddInt32(&c.listOpenPRsHit, 1)
	if c.openPRsErr != nil {
		return nil, c.openPRsErr
	}
	return c.openPRs, nil
}
func (c *countingTracker) DeleteBranch(context.Context, string) error       { return nil }
func (c *countingTracker) SetPRLabels(context.Context, int, []string) error { return nil }
func (c *countingTracker) ListIssueLabelEvents(context.Context, int) ([]LabelEvent, error) {
	atomic.AddInt32(&c.listLabelEventsHit, 1)
	if c.labelEventErr != nil {
		return nil, c.labelEventErr
	}
	if c.labelEvents != nil {
		return c.labelEvents, nil
	}
	return nil, ErrLabelTimingUnsupported
}
func (c *countingTracker) BranchHeadSHA(context.Context, string) (string, error) { return "", nil }
func (c *countingTracker) AuthenticatedLogin(context.Context) (string, error)    { return "", nil }
func (c *countingTracker) TransferIssue(context.Context, int, string, string) (string, error) {
	return "", nil
}
func (c *countingTracker) BatchPRStatus(_ context.Context, nums []int) (map[int]*PRStatus, error) {
	atomic.AddInt32(&c.batchPRStatusCalls, 1)
	if c.batchPRStatusErr != nil {
		return nil, c.batchPRStatusErr
	}
	out := make(map[int]*PRStatus, len(nums))
	for _, n := range nums {
		if st, ok := c.batchPRStatus[n]; ok {
			out[n] = st
		}
	}
	return out, nil
}

var _ Tracker = (*countingTracker)(nil)

func cachedTestClient(t *testing.T) (*CachedClient, *countingTracker, *forgemirror.Mirror) {
	t.Helper()
	m, err := openSharedTestMirror(t, filepath.Join(t.TempDir(), "forge.db"))
	if err != nil {
		t.Fatalf("Open mirror: %v", err)
	}
	under := newCountingTracker()
	return NewCachedClient(under, m), under, m
}

func TestCachedGetIssueServedFromMirrorNoGet(t *testing.T) {
	c, under, m := cachedTestClient(t)
	// Seed the mirror directly (as ColdSync/Reconcile would).
	if _, err := m.UpsertIssue(forgemirror.IssueRow{Number: 1, Title: "mirrored", State: "open"}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	got, err := c.GetIssue(context.Background(), 1)
	if err != nil {
		t.Fatalf("GetIssue: %v", err)
	}
	if got.Title != "mirrored" {
		t.Fatalf("served wrong row: %+v", got)
	}
	if n := atomic.LoadInt32(&under.getIssueCalls); n != 0 {
		t.Fatalf("GetIssue hit the forge %d times; want 0 (served from mirror)", n)
	}
}

func TestCachedUpdateIssueBodySkipsNoOp(t *testing.T) {
	c, under, m := cachedTestClient(t)
	if _, err := m.UpsertIssue(forgemirror.IssueRow{Number: 7, Title: "t", State: "open", Body: "same"}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	// Body identical to the mirror → no live PATCH.
	if err := c.UpdateIssueBody(context.Background(), 7, "same"); err != nil {
		t.Fatalf("UpdateIssueBody(no-op): %v", err)
	}
	if n := atomic.LoadInt32(&under.updateBodyCalls); n != 0 {
		t.Fatalf("no-op body update hit the forge %d times; want 0", n)
	}
	// A genuinely changed body still writes and updates the mirror.
	if err := c.UpdateIssueBody(context.Background(), 7, "changed"); err != nil {
		t.Fatalf("UpdateIssueBody(changed): %v", err)
	}
	if n := atomic.LoadInt32(&under.updateBodyCalls); n != 1 {
		t.Fatalf("changed body should PATCH once, got %d", n)
	}
	if row, err := m.GetIssue(7); err != nil || row.Body != "changed" {
		t.Fatalf("mirror body not updated: row=%+v err=%v", row, err)
	}
	// The new body is now the mirror's body, so a repeat is a no-op again.
	if err := c.UpdateIssueBody(context.Background(), 7, "changed"); err != nil {
		t.Fatalf("UpdateIssueBody(repeat): %v", err)
	}
	if n := atomic.LoadInt32(&under.updateBodyCalls); n != 1 {
		t.Fatalf("repeat of same body should not PATCH again, got %d", n)
	}
}

func TestCachedGetIssuePopulateOnMiss(t *testing.T) {
	c, under, _ := cachedTestClient(t)
	under.issues[2] = forges.Issue{Number: 2, Title: "from forge", State: "open"}
	got, err := c.GetIssue(context.Background(), 2)
	if err != nil {
		t.Fatalf("GetIssue: %v", err)
	}
	if got.Title != "from forge" {
		t.Fatalf("miss did not return forge issue: %+v", got)
	}
	if n := atomic.LoadInt32(&under.getIssueCalls); n != 1 {
		t.Fatalf("miss should GET once, got %d", n)
	}
	// The miss populated the mirror, so a second read serves from it (no 2nd GET).
	if _, err := c.GetIssue(context.Background(), 2); err != nil {
		t.Fatalf("second GetIssue: %v", err)
	}
	if n := atomic.LoadInt32(&under.getIssueCalls); n != 1 {
		t.Fatalf("second read should be served from mirror; GET count = %d", n)
	}
}

func TestCachedSetLabelsWriteThrough(t *testing.T) {
	c, under, m := cachedTestClient(t)
	if _, err := m.UpsertIssue(forgemirror.IssueRow{Number: 3, State: "open", Labels: []string{"old"}}); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if err := c.SetLabels(context.Background(), 3, []string{"new-a", "new-b"}); err != nil {
		t.Fatalf("SetLabels: %v", err)
	}
	if n := atomic.LoadInt32(&under.setLabelsCalls); n != 1 {
		t.Fatalf("SetLabels should forward to forge once, got %d", n)
	}
	// Read-after-write must observe the new labels from the mirror, no GET.
	got, err := c.GetIssue(context.Background(), 3)
	if err != nil {
		t.Fatalf("GetIssue: %v", err)
	}
	if len(got.Labels) != 2 || got.Labels[0].Name != "new-a" {
		t.Fatalf("write-through not visible: %+v", got.Labels)
	}
	if n := atomic.LoadInt32(&under.getIssueCalls); n != 0 {
		t.Fatalf("read-after-write hit forge %d times; want 0", n)
	}
	// And the issue was marked dirty for the authoritative refresh.
	dirty, _ := m.IsDirty(forgemirror.IssueKey(3))
	if !dirty {
		t.Fatal("SetLabels did not MarkDirty the issue")
	}
}

func TestCachedListIssuesByLabelPureMirror(t *testing.T) {
	c, under, m := cachedTestClient(t)
	_, _ = m.UpsertIssue(forgemirror.IssueRow{Number: 1, State: "open", Labels: []string{"loop/code"}})
	_, _ = m.UpsertIssue(forgemirror.IssueRow{Number: 2, State: "open", Labels: []string{"loop/code"}})
	got, err := c.ListIssuesByLabel(context.Background(), "loop/code", true)
	if err != nil {
		t.Fatalf("ListIssuesByLabel: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("want 2 from mirror, got %d", len(got))
	}
	if n := atomic.LoadInt32(&under.listByLabelHits); n != 0 {
		t.Fatalf("list should be pure-mirror; forge hit %d times", n)
	}
}

func TestCachedGetCIStatusCachesTerminalVerdict(t *testing.T) {
	c, under, m := cachedTestClient(t)
	// First read misses the cache -> hits the forge (pending here), caches it.
	under.ciStatus = "success"
	got, err := c.GetCIStatus(context.Background(), "main", "abc")
	if err != nil {
		t.Fatalf("GetCIStatus: %v", err)
	}
	if got != "success" {
		t.Fatalf("got %q, want success", got)
	}
	if n := atomic.LoadInt32(&under.ciCalls); n != 1 {
		t.Fatalf("first GetCIStatus should hit forge once, got %d", n)
	}
	// Second read within the TTL is served from the mirror (no forge call).
	if _, err := c.GetCIStatus(context.Background(), "main", "abc"); err != nil {
		t.Fatalf("GetCIStatus 2: %v", err)
	}
	if n := atomic.LoadInt32(&under.ciCalls); n != 1 {
		t.Fatalf("terminal verdict should be served from mirror; forge calls = %d", n)
	}
	// Sanity: the verdict is in the mirror.
	if st, ok := m.FreshCIStatus("abc", ciCacheTTL); !ok || st != "success" {
		t.Fatalf("verdict not cached: %q ok=%v", st, ok)
	}
}

func TestCachedGetCIStatusPendingNotCached(t *testing.T) {
	c, under, _ := cachedTestClient(t)
	under.ciStatus = "pending"
	for range 3 {
		if _, err := c.GetCIStatus(context.Background(), "main", "xyz"); err != nil {
			t.Fatalf("GetCIStatus: %v", err)
		}
	}
	if n := atomic.LoadInt32(&under.ciCalls); n != 3 {
		t.Fatalf("pending verdict must re-fetch every time; forge calls = %d, want 3", n)
	}
}

func TestCachedGetPREmptyMergeabilityTreatedUnknown(t *testing.T) {
	c, _, m := cachedTestClient(t)
	// A row seeded by FindPRByBranchPrefix/FetchPRsByLabel before any reconcile
	// computed mergeability has "". It must read back as Unknown (not ""), which
	// the auto-merge switch would otherwise treat as a hard error.
	_, _ = m.UpsertPR(forgemirror.PRRow{Number: 8, State: "open", Mergeability: ""})
	d, err := c.GetPR(context.Background(), 8)
	if err != nil {
		t.Fatalf("GetPR: %v", err)
	}
	if d.Mergeability != MergeableUnknown {
		t.Fatalf("empty mergeability should map to Unknown, got %q", d.Mergeability)
	}
	if dirty, _ := m.IsDirty(forgemirror.PRKey(8)); !dirty {
		t.Fatal("empty mergeability should mark the PR dirty for a reconcile")
	}
}

func TestCachedGetPRMarksDirtyOnUnknownMergeability(t *testing.T) {
	c, _, m := cachedTestClient(t)
	_, _ = m.UpsertPR(forgemirror.PRRow{Number: 7, State: "open", Mergeability: string(MergeableUnknown)})
	if _, err := c.GetPR(context.Background(), 7); err != nil {
		t.Fatalf("GetPR: %v", err)
	}
	dirty, _ := m.IsDirty(forgemirror.PRKey(7))
	if !dirty {
		t.Fatal("GetPR with unknown mergeability should MarkDirty for a loop-driven reconcile")
	}
}

func TestCachedFindPREmptySHAFallsThrough(t *testing.T) {
	c, under, m := cachedTestClient(t)
	// Mirror has a PR row with NO resolved head SHA (as ColdSync/FetchPRsByLabel seed it).
	_, _ = m.UpsertPR(forgemirror.PRRow{Number: 5, State: "open", HeadBranch: "issue-5-x", HeadSHA: ""})
	// The live client can resolve the real SHA.
	under.findPR = &PR{Number: 5, Head: "issue-5-x", HeadSHA: "realsha", HTMLURL: "u"}
	got, err := c.FindPRByBranchPrefix(context.Background(), "issue-5-", nil)
	if err != nil {
		t.Fatalf("FindPRByBranchPrefix: %v", err)
	}
	if got == nil || got.HeadSHA != "realsha" {
		t.Fatalf("empty-SHA mirror row should fall through to the resolved SHA; got %+v", got)
	}
}

func TestCachedGetCIStatusEmptySHA(t *testing.T) {
	c, under, _ := cachedTestClient(t)
	under.ciStatus = "success"
	st, err := c.GetCIStatus(context.Background(), "main", "")
	if err != nil {
		t.Fatalf("GetCIStatus empty sha: %v", err)
	}
	if st != CIStatusPending {
		t.Fatalf("empty sha should be pending, got %q", st)
	}
	if n := atomic.LoadInt32(&under.ciCalls); n != 0 {
		t.Fatalf("empty sha must not hit the forge; calls=%d", n)
	}
}

// TestCachedListIssueCommentsEmptyPopulatedNoGet is the regression guard for
// issue #349: an issue the forge genuinely has zero comments for must be served
// from the mirror across every tick, with no live GET. The old len(rows) > 0
// check fell through on every call because a zero-row mirror was
// indistinguishable from an unpopulated one.
func TestCachedListIssueCommentsEmptyPopulatedNoGet(t *testing.T) {
	c, under, m := cachedTestClient(t)
	// Seed the mirror as if a prior ColdSync/Reconcile populated an empty set.
	if err := m.ReplaceComments("issue", 10, nil); err != nil {
		t.Fatalf("seed: %v", err)
	}
	for i := range 3 {
		got, err := c.ListIssueComments(context.Background(), 10)
		if err != nil {
			t.Fatalf("ListIssueComments[%d]: %v", i, err)
		}
		if len(got) != 0 {
			t.Fatalf("want empty, got %+v", got)
		}
	}
	if n := atomic.LoadInt32(&under.listIssueCommentsHit); n != 0 {
		t.Fatalf("empty populated set must be served from mirror; forge calls=%d, want 0", n)
	}
}

func TestCachedListIssueCommentsUnpopulatedDoesGetThenCaches(t *testing.T) {
	c, under, m := cachedTestClient(t)
	under.issueComments = []forges.Comment{{ID: 1, Author: forges.User{Login: "alice"}, Body: "hi"}}
	// First call: nothing mirrored yet -> one GET that populates the mirror.
	got, err := c.ListIssueComments(context.Background(), 11)
	if err != nil {
		t.Fatalf("first ListIssueComments: %v", err)
	}
	if len(got) != 1 || got[0].Body != "hi" {
		t.Fatalf("first call returned %+v", got)
	}
	if n := atomic.LoadInt32(&under.listIssueCommentsHit); n != 1 {
		t.Fatalf("first call should GET once, got %d", n)
	}
	// Second call: populated marker is set, so serve from the mirror.
	got, err = c.ListIssueComments(context.Background(), 11)
	if err != nil {
		t.Fatalf("second ListIssueComments: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("second call returned %+v", got)
	}
	if n := atomic.LoadInt32(&under.listIssueCommentsHit); n != 1 {
		t.Fatalf("second call should be served from mirror; forge calls=%d", n)
	}
	if pop, _ := m.CommentsPopulated("issue", 11); !pop {
		t.Fatal("first call did not stamp the populated marker")
	}
}

func TestCachedListPRCommentsEmptyPopulatedNoGet(t *testing.T) {
	c, under, m := cachedTestClient(t)
	if err := m.ReplaceComments("pr", 12, nil); err != nil {
		t.Fatalf("seed: %v", err)
	}
	for i := range 3 {
		got, err := c.ListPRComments(context.Background(), 12)
		if err != nil {
			t.Fatalf("ListPRComments[%d]: %v", i, err)
		}
		if len(got) != 0 {
			t.Fatalf("want empty, got %+v", got)
		}
	}
	if n := atomic.LoadInt32(&under.listPRCommentsHit); n != 0 {
		t.Fatalf("empty populated PR set must be served from mirror; forge calls=%d, want 0", n)
	}
}

func TestCachedListPRCommentsUnpopulatedDoesGetThenCaches(t *testing.T) {
	c, under, _ := cachedTestClient(t)
	under.prComments = []forges.Comment{{ID: 2, Author: forges.User{Login: "bob"}, Body: "hey"}}
	if _, err := c.ListPRComments(context.Background(), 13); err != nil {
		t.Fatalf("first ListPRComments: %v", err)
	}
	if _, err := c.ListPRComments(context.Background(), 13); err != nil {
		t.Fatalf("second ListPRComments: %v", err)
	}
	if n := atomic.LoadInt32(&under.listPRCommentsHit); n != 1 {
		t.Fatalf("only first call should GET; forge calls=%d, want 1", n)
	}
}

// TestCachedBatchPRStatusWarmsMirror (issue #557): on success
// CachedClient.BatchPRStatus forwards to the underlying tracker and
// stamps each returned PRStatus into the mirror — both as a PR row and
// as a CI verdict against the head SHA. Subsequent reads (GetPR,
// GetCIStatus) then serve from the freshly warmed mirror with no extra
// forge call.
func TestCachedBatchPRStatusWarmsMirror(t *testing.T) {
	c, under, m := cachedTestClient(t)
	under.batchPRStatus = map[int]*PRStatus{
		7: {
			Number:       7,
			State:        "open",
			Mergeability: MergeableYes,
			Head:         "issue-1-foo",
			Base:         "main",
			HeadSHA:      "sha-1",
			HTMLURL:      "u/7",
			Labels:       []string{"loop/code-done"},
			UpdatedAt:    time.Date(2026, 6, 29, 10, 0, 0, 0, time.UTC),
			CIStatus:     CIStatusSuccess,
		},
	}
	got, err := c.BatchPRStatus(context.Background(), []int{7})
	if err != nil {
		t.Fatalf("BatchPRStatus: %v", err)
	}
	if got[7] == nil || got[7].CIStatus != CIStatusSuccess {
		t.Fatalf("forward incorrect, got %+v", got)
	}
	// The mirror row should now serve GetPR without a forge call.
	d, err := c.GetPR(context.Background(), 7)
	if err != nil {
		t.Fatalf("GetPR after batch: %v", err)
	}
	if d.Mergeability != MergeableYes {
		t.Errorf("GetPR Mergeability = %q, want %q", d.Mergeability, MergeableYes)
	}
	if n := atomic.LoadInt32(&under.getPRCalls); n != 0 {
		t.Errorf("BatchPRStatus should warm the mirror; GetPR hit forge %d times", n)
	}
	// The CI verdict should also be cached against the head SHA, so a
	// later GetCIStatus serves from the mirror without re-hitting the
	// forge.
	status, err := c.GetCIStatus(context.Background(), "issue-1-foo", "sha-1")
	if err != nil {
		t.Fatalf("GetCIStatus after batch: %v", err)
	}
	if status != CIStatusSuccess {
		t.Errorf("GetCIStatus = %q, want success (warmed by batch)", status)
	}
	if n := atomic.LoadInt32(&under.ciCalls); n != 0 {
		t.Errorf("GetCIStatus should be served from the warmed mirror; hit forge %d times", n)
	}
	// Sanity: mirror does carry the new row + verdict.
	if row, err := m.GetPR(7); err != nil || row.HeadSHA != "sha-1" {
		t.Errorf("mirror row not written: %+v err=%v", row, err)
	}
}

// TestCachedEnsureLabelDedupedWithinBackstop is the regression guard for issue
// #422: the loop's per-tick ensureLabels pass calls EnsureLabel once per
// label, every tick. On a busy webhook-driven daemon that can exhaust the
// GitHub 5000/hr primary rate limit on label-ensuring alone. The CachedClient
// must forward the first call but serve later calls (with the same name +
// description) from an in-memory cache until labelEnsureBackstop elapses.
func TestCachedEnsureLabelDedupedWithinBackstop(t *testing.T) {
	c, under, _ := cachedTestClient(t)
	// First call forwards.
	if err := c.EnsureLabel(context.Background(), "loop/code", "code prompt input"); err != nil {
		t.Fatalf("first EnsureLabel: %v", err)
	}
	if n := atomic.LoadInt32(&under.ensureLabelCalls); n != 1 {
		t.Fatalf("first call should forward once; calls=%d, want 1", n)
	}
	// A bunch of follow-up calls (simulating the per-tick pass on later ticks)
	// must be served from the cache, with zero additional forwards.
	for i := range 5 {
		if err := c.EnsureLabel(context.Background(), "loop/code", "code prompt input"); err != nil {
			t.Fatalf("repeat EnsureLabel[%d]: %v", i, err)
		}
	}
	if n := atomic.LoadInt32(&under.ensureLabelCalls); n != 1 {
		t.Fatalf("subsequent calls within the backstop must not forward; calls=%d, want 1", n)
	}
	// A different label still forwards (the cache is per-name).
	if err := c.EnsureLabel(context.Background(), "loop/code-in-process", "in-process marker"); err != nil {
		t.Fatalf("other EnsureLabel: %v", err)
	}
	if n := atomic.LoadInt32(&under.ensureLabelCalls); n != 2 {
		t.Fatalf("new label must forward; calls=%d, want 2", n)
	}
	// A description drift on an already-ensured name forwards again so the
	// underlying Update path can correct the description.
	if err := c.EnsureLabel(context.Background(), "loop/code", "code prompt input — updated"); err != nil {
		t.Fatalf("description-drift EnsureLabel: %v", err)
	}
	if n := atomic.LoadInt32(&under.ensureLabelCalls); n != 3 {
		t.Fatalf("description drift must forward; calls=%d, want 3", n)
	}
}

// TestCachedEnsureLabelReforwardsAfterBackstop verifies the long-interval
// backstop: a label deleted out of band gets re-ensured once the
// labelEnsureBackstop has elapsed, rather than only on daemon restart.
func TestCachedEnsureLabelReforwardsAfterBackstop(t *testing.T) {
	c, under, _ := cachedTestClient(t)
	base := time.Unix(1_700_000_000, 0)
	c.now = func() time.Time { return base }
	if err := c.EnsureLabel(context.Background(), "loop/code", "x"); err != nil {
		t.Fatalf("first EnsureLabel: %v", err)
	}
	// Within the backstop: still cached.
	c.now = func() time.Time { return base.Add(labelEnsureBackstop - time.Second) }
	if err := c.EnsureLabel(context.Background(), "loop/code", "x"); err != nil {
		t.Fatalf("within-backstop EnsureLabel: %v", err)
	}
	if n := atomic.LoadInt32(&under.ensureLabelCalls); n != 1 {
		t.Fatalf("within-backstop call must not forward; calls=%d, want 1", n)
	}
	// Past the backstop: re-forward.
	c.now = func() time.Time { return base.Add(labelEnsureBackstop + time.Second) }
	if err := c.EnsureLabel(context.Background(), "loop/code", "x"); err != nil {
		t.Fatalf("post-backstop EnsureLabel: %v", err)
	}
	if n := atomic.LoadInt32(&under.ensureLabelCalls); n != 2 {
		t.Fatalf("post-backstop call must forward; calls=%d, want 2", n)
	}
}

// TestCachedListWorkflowRunsCachedWithinTTL is the regression guard for issue
// #487: checkCIWorkflows polls the underlying ListWorkflowRuns once per tick,
// and a webhook-driven busy daemon would otherwise issue the 100-run listing
// many times per minute. The CachedClient must serve a repeat call within
// workflowRunsTTL from the in-memory cache and re-fetch once the TTL elapses.
func TestCachedListWorkflowRunsCachedWithinTTL(t *testing.T) {
	c, under, _ := cachedTestClient(t)
	base := time.Unix(1_700_000_000, 0)
	c.now = func() time.Time { return base }
	under.workflowRuns = []WorkflowRun{{WorkflowName: "build", RunID: 1, Conclusion: "success"}}

	// First call forwards.
	got, err := c.ListWorkflowRuns(context.Background())
	if err != nil {
		t.Fatalf("first ListWorkflowRuns: %v", err)
	}
	if len(got) != 1 || got[0].WorkflowName != "build" {
		t.Fatalf("first result wrong: %+v", got)
	}
	if n := atomic.LoadInt32(&under.listWorkflowRunsHit); n != 1 {
		t.Fatalf("first call should forward once; calls=%d, want 1", n)
	}
	// Repeated calls within the TTL are served from the cache, and a change
	// to the underlying source is not yet visible.
	under.workflowRuns = []WorkflowRun{{WorkflowName: "build", RunID: 2, Conclusion: "failure"}}
	c.now = func() time.Time { return base.Add(workflowRunsTTL - time.Second) }
	for i := range 5 {
		got, err = c.ListWorkflowRuns(context.Background())
		if err != nil {
			t.Fatalf("cached ListWorkflowRuns[%d]: %v", i, err)
		}
		if len(got) != 1 || got[0].RunID != 1 {
			t.Fatalf("cached call %d returned %+v; want RunID=1", i, got)
		}
	}
	if n := atomic.LoadInt32(&under.listWorkflowRunsHit); n != 1 {
		t.Fatalf("cached calls must not forward; calls=%d, want 1", n)
	}
	// Past the TTL: re-fetch and observe the new run.
	c.now = func() time.Time { return base.Add(workflowRunsTTL + time.Second) }
	got, err = c.ListWorkflowRuns(context.Background())
	if err != nil {
		t.Fatalf("post-TTL ListWorkflowRuns: %v", err)
	}
	if n := atomic.LoadInt32(&under.listWorkflowRunsHit); n != 2 {
		t.Fatalf("post-TTL call must forward; calls=%d, want 2", n)
	}
	if len(got) != 1 || got[0].RunID != 2 {
		t.Fatalf("post-TTL result = %+v; want RunID=2", got)
	}
}

// TestCachedListWorkflowRunsDoesNotCacheFailures verifies that a forwarded
// call that errors does not stamp the cache, so the next tick retries instead
// of silently replaying the failure.
func TestCachedListWorkflowRunsDoesNotCacheFailures(t *testing.T) {
	c, under, _ := cachedTestClient(t)
	under.workflowRunsErr = forges.ErrNotFound
	if _, err := c.ListWorkflowRuns(context.Background()); err == nil {
		t.Fatal("ListWorkflowRuns: want error from under, got nil")
	}
	if n := atomic.LoadInt32(&under.listWorkflowRunsHit); n != 1 {
		t.Fatalf("first call should forward once; calls=%d, want 1", n)
	}
	under.workflowRunsErr = nil
	under.workflowRuns = []WorkflowRun{{WorkflowName: "build"}}
	if _, err := c.ListWorkflowRuns(context.Background()); err != nil {
		t.Fatalf("retry ListWorkflowRuns: %v", err)
	}
	if n := atomic.LoadInt32(&under.listWorkflowRunsHit); n != 2 {
		t.Fatalf("retry after failure must forward; calls=%d, want 2", n)
	}
}

// TestCachedEnsureLabelDoesNotCacheFailures verifies that a forwarded call
// that errors does not get stamped, so the next tick retries instead of
// silently masking a transient failure.
func TestCachedEnsureLabelDoesNotCacheFailures(t *testing.T) {
	c, under, _ := cachedTestClient(t)
	under.ensureLabelErr = forges.ErrNotFound
	if err := c.EnsureLabel(context.Background(), "loop/code", "x"); err == nil {
		t.Fatal("EnsureLabel: want error from under, got nil")
	}
	if n := atomic.LoadInt32(&under.ensureLabelCalls); n != 1 {
		t.Fatalf("first call should forward once; calls=%d, want 1", n)
	}
	// Failure must not stamp the cache: the next call retries.
	under.ensureLabelErr = nil
	if err := c.EnsureLabel(context.Background(), "loop/code", "x"); err != nil {
		t.Fatalf("retry EnsureLabel: %v", err)
	}
	if n := atomic.LoadInt32(&under.ensureLabelCalls); n != 2 {
		t.Fatalf("retry after failure must forward; calls=%d, want 2", n)
	}
}

// TestCachedListOpenPRsCachedWithinTTL is the regression guard for #422's
// residual rate-limit pressure: reconcileCodePRs and pollPRFeedback both call
// ListOpenPRs once per tick, so a webhook-driven busy daemon would re-issue the
// open-PR listing many times per minute. The CachedClient must serve a repeat
// call within openPRsTTL from the in-memory cache and re-fetch once it elapses.
func TestCachedListOpenPRsCachedWithinTTL(t *testing.T) {
	c, under, _ := cachedTestClient(t)
	base := time.Unix(1_700_000_000, 0)
	c.now = func() time.Time { return base }
	under.openPRs = []PR{{Number: 1, Head: "issue-1-foo"}}

	got, err := c.ListOpenPRs(context.Background())
	if err != nil {
		t.Fatalf("first ListOpenPRs: %v", err)
	}
	if len(got) != 1 || got[0].Number != 1 {
		t.Fatalf("first result wrong: %+v", got)
	}
	if n := atomic.LoadInt32(&under.listOpenPRsHit); n != 1 {
		t.Fatalf("first call should forward once; calls=%d, want 1", n)
	}
	// Repeated calls within the TTL are served from the cache; a change to the
	// underlying source is not yet visible.
	under.openPRs = []PR{{Number: 2, Head: "issue-2-bar"}}
	c.now = func() time.Time { return base.Add(openPRsTTL - time.Second) }
	for i := range 5 {
		got, err = c.ListOpenPRs(context.Background())
		if err != nil {
			t.Fatalf("cached ListOpenPRs[%d]: %v", i, err)
		}
		if len(got) != 1 || got[0].Number != 1 {
			t.Fatalf("cached call %d returned %+v; want Number=1", i, got)
		}
	}
	if n := atomic.LoadInt32(&under.listOpenPRsHit); n != 1 {
		t.Fatalf("cached calls must not forward; calls=%d, want 1", n)
	}
	// Past the TTL: re-fetch and observe the new list.
	c.now = func() time.Time { return base.Add(openPRsTTL + time.Second) }
	got, err = c.ListOpenPRs(context.Background())
	if err != nil {
		t.Fatalf("post-TTL ListOpenPRs: %v", err)
	}
	if n := atomic.LoadInt32(&under.listOpenPRsHit); n != 2 {
		t.Fatalf("post-TTL call must forward; calls=%d, want 2", n)
	}
	if len(got) != 1 || got[0].Number != 2 {
		t.Fatalf("post-TTL result = %+v; want Number=2", got)
	}
}

// TestCachedListOpenPRsDoesNotCacheFailures verifies a forwarded call that
// errors does not stamp the cache, so the next tick retries instead of
// replaying the failure.
func TestCachedListOpenPRsDoesNotCacheFailures(t *testing.T) {
	c, under, _ := cachedTestClient(t)
	under.openPRsErr = forges.ErrNotFound
	if _, err := c.ListOpenPRs(context.Background()); err == nil {
		t.Fatal("ListOpenPRs: want error from under, got nil")
	}
	if n := atomic.LoadInt32(&under.listOpenPRsHit); n != 1 {
		t.Fatalf("first call should forward once; calls=%d, want 1", n)
	}
	under.openPRsErr = nil
	under.openPRs = []PR{{Number: 1}}
	if _, err := c.ListOpenPRs(context.Background()); err != nil {
		t.Fatalf("retry ListOpenPRs: %v", err)
	}
	if n := atomic.LoadInt32(&under.listOpenPRsHit); n != 2 {
		t.Fatalf("retry after failure must forward; calls=%d, want 2", n)
	}
}

// TestCachedListOpenPRsInvalidatedByClosePR guards the double-reap concern: the
// code-PR reaper closes an orphan PR, then runs again on the next tick. Without
// cache invalidation a stale list within openPRsTTL would still show the
// just-closed PR and the reaper would re-close (and re-comment on) it. ClosePR
// must drop the cache so the next ListOpenPRs re-fetches live.
func TestCachedListOpenPRsInvalidatedByClosePR(t *testing.T) {
	c, under, _ := cachedTestClient(t)
	base := time.Unix(1_700_000_000, 0)
	c.now = func() time.Time { return base }
	under.openPRs = []PR{{Number: 7, Head: "issue-7-x"}}

	if _, err := c.ListOpenPRs(context.Background()); err != nil {
		t.Fatalf("first ListOpenPRs: %v", err)
	}
	if n := atomic.LoadInt32(&under.listOpenPRsHit); n != 1 {
		t.Fatalf("first call should forward once; calls=%d, want 1", n)
	}
	// Reap PR #7; the forge no longer lists it open.
	if err := c.ClosePR(context.Background(), 7); err != nil {
		t.Fatalf("ClosePR: %v", err)
	}
	under.openPRs = nil
	// Same tick window (cache would still be fresh), but the close invalidated
	// it, so this re-fetches and sees the now-empty list.
	got, err := c.ListOpenPRs(context.Background())
	if err != nil {
		t.Fatalf("post-close ListOpenPRs: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("post-close result = %+v; want empty (PR was closed)", got)
	}
	if n := atomic.LoadInt32(&under.listOpenPRsHit); n != 2 {
		t.Fatalf("close must invalidate the cache and force a re-fetch; calls=%d, want 2", n)
	}
}

// TestCachedListIssueLabelEventsMirrorGate covers issue #628: the per-issue
// /issues/{n}/events fetch is served from the mirror while the issue's
// updated_at is unchanged, and only re-fetched when the issue changes.
func TestCachedListIssueLabelEventsMirrorGate(t *testing.T) {
	c, under, m := cachedTestClient(t)
	base := time.Unix(1_700_000_000, 0)
	c.now = func() time.Time { return base }

	upd := time.Unix(1_699_000_000, 0).UTC()
	if _, err := m.UpsertIssue(forgemirror.IssueRow{Number: 7, State: "open", UpdatedAt: upd}); err != nil {
		t.Fatalf("seed issue: %v", err)
	}
	under.labelEvents = []LabelEvent{
		{Name: "loop/code", Action: LabelActionLabeled, CreatedAt: time.Unix(1_698_000_000, 0).UTC()},
	}

	// First call: mirror miss → fetch live, mirror the events, stamp the marker.
	got, err := c.ListIssueLabelEvents(context.Background(), 7)
	if err != nil {
		t.Fatalf("first: %v", err)
	}
	if len(got) != 1 || got[0].Name != "loop/code" {
		t.Fatalf("first returned %+v", got)
	}
	if n := atomic.LoadInt32(&under.listLabelEventsHit); n != 1 {
		t.Fatalf("first must fetch live once; hits=%d", n)
	}

	// Second call, issue unchanged: served from the mirror, no live fetch.
	got, err = c.ListIssueLabelEvents(context.Background(), 7)
	if err != nil {
		t.Fatalf("second: %v", err)
	}
	if len(got) != 1 || got[0].Name != "loop/code" {
		t.Fatalf("second returned %+v", got)
	}
	if n := atomic.LoadInt32(&under.listLabelEventsHit); n != 1 {
		t.Fatalf("unchanged issue must be served from the mirror; hits=%d, want 1", n)
	}

	// Issue's updated_at bumped (a label add/remove bumps it): re-fetch live.
	if _, err := m.UpsertIssue(forgemirror.IssueRow{Number: 7, State: "open", UpdatedAt: upd.Add(time.Hour)}); err != nil {
		t.Fatalf("bump issue: %v", err)
	}
	if _, err := c.ListIssueLabelEvents(context.Background(), 7); err != nil {
		t.Fatalf("third: %v", err)
	}
	if n := atomic.LoadInt32(&under.listLabelEventsHit); n != 2 {
		t.Fatalf("changed issue must re-fetch; hits=%d, want 2", n)
	}
}

// TestCachedSetLabelsInvalidatesLabelEventsCache covers issue #1092: a
// self-authored label change no longer advances the issue's updated_at, so the
// label-events cache must be invalidated explicitly (SetLabels -> DeleteETag)
// or the next ListIssueLabelEvents would serve the pre-change timeline.
func TestCachedSetLabelsInvalidatesLabelEventsCache(t *testing.T) {
	c, under, m := cachedTestClient(t)
	base := time.Unix(1_700_000_000, 0)
	c.now = func() time.Time { return base }

	upd := time.Unix(1_699_000_000, 0).UTC()
	if _, err := m.UpsertIssue(forgemirror.IssueRow{Number: 8, State: "open", Labels: []string{"old"}, UpdatedAt: upd}); err != nil {
		t.Fatalf("seed issue: %v", err)
	}
	under.labelEvents = []LabelEvent{
		{Name: "old", Action: LabelActionLabeled, CreatedAt: time.Unix(1_698_000_000, 0).UTC()},
	}

	// Prime the cache: fetch live once, then serve from the mirror.
	if _, err := c.ListIssueLabelEvents(context.Background(), 8); err != nil {
		t.Fatalf("prime: %v", err)
	}
	if _, err := c.ListIssueLabelEvents(context.Background(), 8); err != nil {
		t.Fatalf("cached: %v", err)
	}
	if n := atomic.LoadInt32(&under.listLabelEventsHit); n != 1 {
		t.Fatalf("second call must hit the mirror; hits=%d, want 1", n)
	}

	// Self-authored label change: updated_at is unchanged, but the marker must
	// be dropped so the timeline re-fetches.
	if err := c.SetLabels(context.Background(), 8, []string{"new"}); err != nil {
		t.Fatalf("SetLabels: %v", err)
	}
	row, err := m.GetIssue(8)
	if err != nil {
		t.Fatalf("GetIssue: %v", err)
	}
	if !row.UpdatedAt.Equal(upd) {
		t.Fatalf("updated_at = %s, want %s (SetLabels must not advance the forge clock)", row.UpdatedAt, upd)
	}
	if _, err := c.ListIssueLabelEvents(context.Background(), 8); err != nil {
		t.Fatalf("post-SetLabels: %v", err)
	}
	if n := atomic.LoadInt32(&under.listLabelEventsHit); n != 2 {
		t.Fatalf("self-authored label change must invalidate the timeline cache; hits=%d, want 2", n)
	}
}

// openSharedTestMirror gives a per-loop handle on a shared mirror database.
// The mirror became one file for all loops in issue #1452, so tests that used
// to call openSharedTestMirror(t, path) go through a Store now.
func openSharedTestMirror(t *testing.T, path string) (*forgemirror.Mirror, error) {
	t.Helper()
	st, err := forgemirror.OpenStore(path)
	if err != nil {
		return nil, err
	}
	// The SHARED database is closed once, by the Store -- not per loop handle,
	// which is why forgemirror no longer exposes Mirror.Close (issue #1452).
	t.Cleanup(func() { _ = st.Close() })
	return st.Loop("test"), nil
}
