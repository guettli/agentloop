package tracker

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	forges "github.com/git-pkgs/forge"

	"github.com/guettli/agentloop/internal/forgemirror"
)

// condStub is a Tracker stub that also implements conditionalTracker, so the
// CachedClient routes its hot-path calls through the conditional surface.
// It records each call's incoming ETag and lets tests script the response
// (notModified vs. a fresh payload + new ETag).
type condStub struct {
	countingTracker

	wfCalls           int32
	wfPrevEtags       []string
	wfResp            []WorkflowRun
	wfNotModifiedResp bool
	wfEtagResp        string
	wfErr             error

	openPRCalls       int32
	openPRPrevEtags   []string
	openPRResp        []PR
	openPRNotModified bool
	openPREtagResp    string
	openPRErr         error
	openPRConditional bool // false → fall through to unconditional ListOpenPRs

	accessCalls       int32
	accessPrevEtags   []string
	accessNotModified bool
	accessEtagResp    string
	accessErrResp     error

	issueLabelCalls     int32
	issueLabelPrevEtags []string
	issueLabelResp      []forges.Issue
	issueLabelNotMod    bool
	issueLabelEtagResp  string
	issueLabelErr       error
}

func newCondStub() *condStub {
	return &condStub{countingTracker: *newCountingTracker()}
}

func (c *condStub) ListWorkflowRunsConditional(_ context.Context, prev string) ([]WorkflowRun, bool, string, error) {
	atomic.AddInt32(&c.wfCalls, 1)
	c.wfPrevEtags = append(c.wfPrevEtags, prev)
	if c.wfErr != nil {
		return nil, false, "", c.wfErr
	}
	if c.wfNotModifiedResp {
		return nil, true, c.wfEtagResp, nil
	}
	return c.wfResp, false, c.wfEtagResp, nil
}

func (c *condStub) ListOpenPRsConditional(ctx context.Context, prev string) ([]PR, bool, string, error) {
	atomic.AddInt32(&c.openPRCalls, 1)
	c.openPRPrevEtags = append(c.openPRPrevEtags, prev)
	if !c.openPRConditional {
		prs, err := c.ListOpenPRs(ctx)
		return prs, false, "", err
	}
	if c.openPRErr != nil {
		return nil, false, "", c.openPRErr
	}
	if c.openPRNotModified {
		return nil, true, c.openPREtagResp, nil
	}
	return c.openPRResp, false, c.openPREtagResp, nil
}

func (c *condStub) CheckRepoWriteAccessConditional(_ context.Context, prev string) (bool, string, error) {
	atomic.AddInt32(&c.accessCalls, 1)
	c.accessPrevEtags = append(c.accessPrevEtags, prev)
	if c.accessNotModified {
		return true, c.accessEtagResp, nil
	}
	return false, c.accessEtagResp, c.accessErrResp
}

func (c *condStub) ListIssuesByLabelConditional(_ context.Context, _, prev string) ([]forges.Issue, bool, string, error) {
	atomic.AddInt32(&c.issueLabelCalls, 1)
	c.issueLabelPrevEtags = append(c.issueLabelPrevEtags, prev)
	if c.issueLabelErr != nil {
		return nil, false, "", c.issueLabelErr
	}
	if c.issueLabelNotMod {
		return nil, true, c.issueLabelEtagResp, nil
	}
	return c.issueLabelResp, false, c.issueLabelEtagResp, nil
}

var (
	_ conditionalTracker     = (*condStub)(nil)
	_ conditionalIssueLister = (*condStub)(nil)
)

func cachedCondClient(t *testing.T) (*CachedClient, *condStub, *forgemirror.Mirror) {
	t.Helper()
	m, err := openSharedTestMirror(t, filepath.Join(t.TempDir(), "forge.db"))
	if err != nil {
		t.Fatalf("Open mirror: %v", err)
	}
	under := newCondStub()
	return NewCachedClient(under, m), under, m
}

// TestCachedListWorkflowRunsRevalidatesWithETag exercises the steady-state
// hot path: the first call seeds the cache + persists the ETag; a second
// call past the TTL goes back to the underlying with If-None-Match; the
// underlying returns 304 and the in-memory slot is replayed, with the
// mirror's fetched_at advanced and the in-memory TTL re-stamped.
func TestCachedListWorkflowRunsRevalidatesWithETag(t *testing.T) {
	c, under, m := cachedCondClient(t)
	base := time.Unix(1_700_000_000, 0)
	c.now = func() time.Time { return base }
	under.wfResp = []WorkflowRun{{WorkflowName: "build", RunID: 1, Conclusion: "success"}}
	under.wfEtagResp = `"etag-1"`

	got, err := c.ListWorkflowRuns(context.Background())
	if err != nil {
		t.Fatalf("first ListWorkflowRuns: %v", err)
	}
	if len(got) != 1 || got[0].RunID != 1 {
		t.Fatalf("first call returned %+v", got)
	}
	if n := atomic.LoadInt32(&under.wfCalls); n != 1 {
		t.Fatalf("first call should forward once; calls=%d, want 1", n)
	}
	if under.wfPrevEtags[0] != "" {
		t.Fatalf("first call should carry no If-None-Match; got %q", under.wfPrevEtags[0])
	}
	if etag, _, ok, _ := m.GetETag(forgemirror.WorkflowRunsKey()); !ok || etag != `"etag-1"` {
		t.Fatalf("first call should persist ETag; got %q ok=%v", etag, ok)
	}

	// Past the TTL: the underlying responds 304 — quota-free revalidation.
	c.now = func() time.Time { return base.Add(workflowRunsTTL + time.Second) }
	under.wfNotModifiedResp = true
	under.wfResp = nil
	got, err = c.ListWorkflowRuns(context.Background())
	if err != nil {
		t.Fatalf("post-TTL ListWorkflowRuns: %v", err)
	}
	if len(got) != 1 || got[0].RunID != 1 {
		t.Fatalf("304 must replay the previously-cached slice; got %+v", got)
	}
	if n := atomic.LoadInt32(&under.wfCalls); n != 2 {
		t.Fatalf("post-TTL call should forward; calls=%d, want 2", n)
	}
	if under.wfPrevEtags[1] != `"etag-1"` {
		t.Fatalf("revalidation should carry If-None-Match; got %q", under.wfPrevEtags[1])
	}
	// 304 must refresh the TTL stamp so the next in-window call is a free in-memory hit.
	got, err = c.ListWorkflowRuns(context.Background())
	if err != nil || len(got) != 1 {
		t.Fatalf("in-window read after 304: %v %+v", err, got)
	}
	if n := atomic.LoadInt32(&under.wfCalls); n != 2 {
		t.Fatalf("304 must re-stamp the TTL; calls=%d, want 2", n)
	}
}

// TestCachedListWorkflowRunsReplacesOn200 covers the 200-OK revalidation: a
// new ETag replaces the persisted one and the in-memory slot picks up the
// fresh payload.
func TestCachedListWorkflowRunsReplacesOn200(t *testing.T) {
	c, under, m := cachedCondClient(t)
	base := time.Unix(1_700_000_000, 0)
	c.now = func() time.Time { return base }
	under.wfResp = []WorkflowRun{{WorkflowName: "build", RunID: 1}}
	under.wfEtagResp = `"etag-1"`
	if _, err := c.ListWorkflowRuns(context.Background()); err != nil {
		t.Fatalf("seed: %v", err)
	}

	c.now = func() time.Time { return base.Add(workflowRunsTTL + time.Second) }
	under.wfNotModifiedResp = false
	under.wfResp = []WorkflowRun{{WorkflowName: "build", RunID: 2, Conclusion: "failure"}}
	under.wfEtagResp = `"etag-2"`
	got, err := c.ListWorkflowRuns(context.Background())
	if err != nil {
		t.Fatalf("post-TTL ListWorkflowRuns: %v", err)
	}
	if len(got) != 1 || got[0].RunID != 2 {
		t.Fatalf("200 should replace the cached payload; got %+v", got)
	}
	if etag, _, ok, _ := m.GetETag(forgemirror.WorkflowRunsKey()); !ok || etag != `"etag-2"` {
		t.Fatalf("200 should persist the new ETag; got %q ok=%v", etag, ok)
	}
}

// TestCachedListOpenPRs304ReplaysCachedSlice mirrors the workflow-runs test
// for the open-PR listing, which the code-PR reaper polls once per tick.
func TestCachedListOpenPRs304ReplaysCachedSlice(t *testing.T) {
	c, under, m := cachedCondClient(t)
	base := time.Unix(1_700_000_000, 0)
	c.now = func() time.Time { return base }
	under.openPRConditional = true
	under.openPRResp = []PR{{Number: 7, Head: "issue-7-x"}}
	under.openPREtagResp = `"prs-1"`

	if _, err := c.ListOpenPRs(context.Background()); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if etag, _, ok, _ := m.GetETag(forgemirror.OpenPRsKey()); !ok || etag != `"prs-1"` {
		t.Fatalf("first call should persist OpenPRs ETag; got %q ok=%v", etag, ok)
	}

	c.now = func() time.Time { return base.Add(openPRsTTL + time.Second) }
	under.openPRNotModified = true
	under.openPRResp = nil
	got, err := c.ListOpenPRs(context.Background())
	if err != nil {
		t.Fatalf("post-TTL ListOpenPRs: %v", err)
	}
	if len(got) != 1 || got[0].Number != 7 {
		t.Fatalf("304 must replay cached list; got %+v", got)
	}
	if under.openPRPrevEtags[1] != `"prs-1"` {
		t.Fatalf("revalidation must carry If-None-Match; got %q", under.openPRPrevEtags[1])
	}
}

// TestCachedListOpenPRsClosePRDropsETag verifies the write-through hook:
// ClosePR must drop both the in-memory slot AND the persisted ETag so the
// next ListOpenPRs sends an unconditional GET. Without the ETag drop a 304
// would replay the pre-close list and the code-PR reaper would re-close
// (and re-comment on) the same PR.
func TestCachedListOpenPRsClosePRDropsETag(t *testing.T) {
	c, under, m := cachedCondClient(t)
	base := time.Unix(1_700_000_000, 0)
	c.now = func() time.Time { return base }
	under.openPRConditional = true
	under.openPRResp = []PR{{Number: 7, Head: "issue-7-x"}}
	under.openPREtagResp = `"prs-1"`
	if _, err := c.ListOpenPRs(context.Background()); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if err := c.ClosePR(context.Background(), 7); err != nil {
		t.Fatalf("ClosePR: %v", err)
	}
	if _, _, ok, _ := m.GetETag(forgemirror.OpenPRsKey()); ok {
		t.Fatalf("ClosePR must DeleteETag(OpenPRsKey)")
	}
	// Next listing forwards unconditionally — no replay of the pre-close list.
	under.openPRResp = nil
	under.openPRNotModified = false
	under.openPREtagResp = ""
	got, err := c.ListOpenPRs(context.Background())
	if err != nil {
		t.Fatalf("post-close ListOpenPRs: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("post-close result = %+v; want empty", got)
	}
	if under.openPRPrevEtags[len(under.openPRPrevEtags)-1] != "" {
		t.Fatalf("post-close call must send no If-None-Match; got %q",
			under.openPRPrevEtags[len(under.openPRPrevEtags)-1])
	}
}

// TestCachedCheckRepoWriteAccess304ReplaysVerdict covers the write-access
// revalidation: after the backstop, a 304 keeps the cached verdict and
// re-stamps the in-memory window without re-decoding permissions.
func TestCachedCheckRepoWriteAccess304ReplaysVerdict(t *testing.T) {
	c, under, m := cachedCondClient(t)
	base := time.Unix(1_700_000_000, 0)
	c.now = func() time.Time { return base }
	under.accessNotModified = false
	under.accessEtagResp = `"acc-1"`
	under.accessErrResp = nil // push access
	if err := c.CheckRepoWriteAccess(context.Background()); err != nil {
		t.Fatalf("first CheckRepoWriteAccess: %v", err)
	}
	if etag, _, ok, _ := m.GetETag(forgemirror.RepoAccessKey()); !ok || etag != `"acc-1"` {
		t.Fatalf("first call should persist write-access ETag; got %q ok=%v", etag, ok)
	}

	c.now = func() time.Time { return base.Add(accessCheckBackstop + time.Second) }
	under.accessNotModified = true
	under.accessErrResp = errors.New("must not be consulted on 304") // proves replay
	if err := c.CheckRepoWriteAccess(context.Background()); err != nil {
		t.Fatalf("post-backstop revalidation: %v", err)
	}
	if under.accessPrevEtags[1] != `"acc-1"` {
		t.Fatalf("revalidation must carry If-None-Match; got %q", under.accessPrevEtags[1])
	}
}

// TestCachedCheckRepoWriteAccess200FlipsVerdict verifies the failure-flip
// path: a previously-good identity that loses push access has its cached nil
// verdict replaced with ErrNoWriteAccess on the next revalidation.
func TestCachedCheckRepoWriteAccess200FlipsVerdict(t *testing.T) {
	c, under, m := cachedCondClient(t)
	base := time.Unix(1_700_000_000, 0)
	c.now = func() time.Time { return base }
	under.accessEtagResp = `"acc-1"`
	if err := c.CheckRepoWriteAccess(context.Background()); err != nil {
		t.Fatalf("first: %v", err)
	}
	c.now = func() time.Time { return base.Add(accessCheckBackstop + time.Second) }
	under.accessNotModified = false
	under.accessEtagResp = `"acc-2"`
	under.accessErrResp = ErrNoWriteAccess
	err := c.CheckRepoWriteAccess(context.Background())
	if !errors.Is(err, ErrNoWriteAccess) {
		t.Fatalf("revalidation must return ErrNoWriteAccess; got %v", err)
	}
	if etag, _, _, _ := m.GetETag(forgemirror.RepoAccessKey()); etag != `"acc-2"` {
		t.Fatalf("ErrNoWriteAccess verdict must update the ETag; got %q", etag)
	}
	// The in-memory cache now serves ErrNoWriteAccess for the backstop window.
	if err := c.CheckRepoWriteAccess(context.Background()); !errors.Is(err, ErrNoWriteAccess) {
		t.Fatalf("cached ErrNoWriteAccess must replay; got %v", err)
	}
}

// TestCachedCheckRepoWriteAccessTransientErrorNotCached confirms a non-verdict
// error past the backstop returns through without poisoning the cache, so the
// next tick re-probes immediately.
func TestCachedCheckRepoWriteAccessTransientErrorNotCached(t *testing.T) {
	c, under, m := cachedCondClient(t)
	base := time.Unix(1_700_000_000, 0)
	c.now = func() time.Time { return base }
	under.accessEtagResp = `"acc-1"`
	if err := c.CheckRepoWriteAccess(context.Background()); err != nil {
		t.Fatalf("seed: %v", err)
	}
	c.now = func() time.Time { return base.Add(accessCheckBackstop + time.Second) }
	under.accessNotModified = false
	under.accessErrResp = errors.New("transient probe failure")
	if err := c.CheckRepoWriteAccess(context.Background()); err == nil {
		t.Fatal("expected transient error to surface")
	}
	// The previous ETag is preserved (no overwrite from a transient probe).
	if etag, _, _, _ := m.GetETag(forgemirror.RepoAccessKey()); etag != `"acc-1"` {
		t.Fatalf("transient error must not overwrite ETag; got %q", etag)
	}
	// The next call still revalidates (not served from a stamp).
	calls := atomic.LoadInt32(&under.accessCalls)
	under.accessNotModified = true
	under.accessErrResp = nil
	if err := c.CheckRepoWriteAccess(context.Background()); err != nil {
		t.Fatalf("post-transient revalidation: %v", err)
	}
	if got := atomic.LoadInt32(&under.accessCalls); got != calls+1 {
		t.Fatalf("post-transient call must re-probe; calls=%d, want %d", got, calls+1)
	}
}

// TestClientListWorkflowRunsConditionalSendsIfNoneMatch is the end-to-end
// check on tracker.Client itself: an httptest server asserts the request
// carries the right Accept/Authorization/If-None-Match headers and that a
// 304 surfaces as notModified=true with the server's ETag preserved.
func TestClientListWorkflowRunsConditionalSendsIfNoneMatch(t *testing.T) {
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/o/r/actions/runs" {
			t.Errorf("unexpected path %q", r.URL.Path)
		}
		seen = append(seen, r.Header.Get("If-None-Match"))
		if r.Header.Get("Accept") != "application/vnd.github+json" {
			t.Errorf("expected Accept: application/vnd.github+json; got %q", r.Header.Get("Accept"))
		}
		if r.Header.Get("Authorization") != "Bearer t" {
			t.Errorf("expected Authorization header; got %q", r.Header.Get("Authorization"))
		}
		if r.Header.Get("If-None-Match") == `"wf-1"` {
			w.Header().Set("ETag", `"wf-1"`)
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", `"wf-1"`)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"workflow_runs":[{"id":1,"name":"build","conclusion":"success","html_url":"u","workflow_id":10,"head_branch":"main","event":"push","pull_requests":[{"number":42}]}]}`))
	}))
	defer srv.Close()
	cli := &Client{owner: "o", repo: "r", token: "t", domain: "github.com", forgeType: forges.GitHub, apiBase: srv.URL}

	runs, notMod, etag, err := cli.ListWorkflowRunsConditional(context.Background(), "")
	if err != nil {
		t.Fatalf("first conditional: %v", err)
	}
	if notMod {
		t.Fatal("first conditional must NOT be notModified")
	}
	if len(runs) != 1 || runs[0].WorkflowName != "build" {
		t.Fatalf("first result wrong: %+v", runs)
	}
	// The pull_requests array is decoded so a failing run's tracking issue
	// can link back to the PR whose CI broke (issue #869).
	if runs[0].PRNumber != 42 {
		t.Fatalf("first result PRNumber = %d, want 42", runs[0].PRNumber)
	}
	// head_branch/event must round-trip on this path too: the ci-failure
	// recovery gate reads them, and a field populated only by the go-github
	// producer would silently drop the gate whenever the ETag path runs
	// (issue #1490).
	if runs[0].HeadBranch != "main" || runs[0].Event != "push" {
		t.Fatalf("first result HeadBranch/Event = %q/%q, want \"main\"/\"push\"", runs[0].HeadBranch, runs[0].Event)
	}
	if etag != `"wf-1"` {
		t.Fatalf("first ETag = %q, want %q", etag, `"wf-1"`)
	}
	// Second call carries If-None-Match and gets 304.
	runs, notMod, etag, err = cli.ListWorkflowRunsConditional(context.Background(), `"wf-1"`)
	if err != nil {
		t.Fatalf("second conditional: %v", err)
	}
	if !notMod {
		t.Fatal("second conditional must be notModified")
	}
	if len(runs) != 0 {
		t.Fatalf("304 must return empty runs slice; got %+v", runs)
	}
	if etag != `"wf-1"` {
		t.Fatalf("304 ETag should be preserved; got %q", etag)
	}
	if len(seen) != 2 || seen[0] != "" || seen[1] != `"wf-1"` {
		t.Fatalf("seen If-None-Match headers = %+v", seen)
	}
}

// TestClientCheckRepoWriteAccessConditional304 verifies the conditional probe
// returns notModified on 304 (so the caller replays its cached verdict).
func TestClientCheckRepoWriteAccessConditional304(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/o/r" {
			t.Errorf("unexpected path %q", r.URL.Path)
		}
		if r.Header.Get("If-None-Match") == `"acc-1"` {
			w.Header().Set("ETag", `"acc-1"`)
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", `"acc-1"`)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"permissions": {"push": true}}`))
	}))
	defer srv.Close()
	cli := &Client{owner: "o", repo: "r", token: "t", domain: "github.com", forgeType: forges.GitHub, apiBase: srv.URL}
	notMod, etag, err := cli.CheckRepoWriteAccessConditional(context.Background(), "")
	if err != nil {
		t.Fatalf("first: %v", err)
	}
	if notMod {
		t.Fatal("first call must not be notModified")
	}
	if etag != `"acc-1"` {
		t.Fatalf("first ETag = %q", etag)
	}
	notMod, etag, err = cli.CheckRepoWriteAccessConditional(context.Background(), `"acc-1"`)
	if err != nil {
		t.Fatalf("second: %v", err)
	}
	if !notMod {
		t.Fatal("second call must be notModified")
	}
	if etag != `"acc-1"` {
		t.Fatalf("304 ETag should be preserved; got %q", etag)
	}
}

// TestFetchIssuesByLabelConditionalPersistsAndSkipsOn304 covers the resync
// conditional path (issue #613): the first per-label fetch carries no
// If-None-Match and persists the server ETag beside the label key; an unchanged
// re-fetch revalidates with that ETag and, on 304, upserts nothing (the mirror
// rows stand) rather than re-listing the label at full quota cost.
func TestFetchIssuesByLabelConditionalPersistsAndSkipsOn304(t *testing.T) {
	c, under, m := cachedCondClient(t)
	base := time.Unix(1_700_000_000, 0)
	c.now = func() time.Time { return base }
	under.issueLabelResp = []forges.Issue{{
		Number: 7, Title: "t", State: "open",
		Labels: []forges.Label{{Name: "loop/code"}},
	}}
	under.issueLabelEtagResp = `"lbl-1"`

	rows, err := c.FetchIssuesByLabel(context.Background(), "loop/code")
	if err != nil {
		t.Fatalf("first fetch: %v", err)
	}
	if len(rows) != 1 || rows[0].Number != 7 {
		t.Fatalf("first fetch rows=%+v", rows)
	}
	if under.issueLabelPrevEtags[0] != "" {
		t.Fatalf("first fetch must carry no If-None-Match; got %q", under.issueLabelPrevEtags[0])
	}
	if etag, _, ok, _ := m.GetETag(forgemirror.IssueLabelListKey("loop/code")); !ok || etag != `"lbl-1"` {
		t.Fatalf("first fetch must persist the label ETag; got %q ok=%v", etag, ok)
	}

	// Unchanged resync: the underlying answers 304, so the fetch upserts nothing
	// and carries the stored ETag as If-None-Match.
	under.issueLabelNotMod = true
	under.issueLabelResp = nil
	rows, err = c.FetchIssuesByLabel(context.Background(), "loop/code")
	if err != nil {
		t.Fatalf("second fetch: %v", err)
	}
	if rows != nil {
		t.Fatalf("304 must upsert nothing; got %+v", rows)
	}
	if under.issueLabelPrevEtags[1] != `"lbl-1"` {
		t.Fatalf("revalidation must carry If-None-Match; got %q", under.issueLabelPrevEtags[1])
	}
	if n := atomic.LoadInt32(&under.issueLabelCalls); n != 2 {
		t.Fatalf("conditional lister calls=%d, want 2", n)
	}
}

// TestListWorkflowRunsNoStaleETagAfterRestart guards the restart correctness
// fix (issue #612): the persisted ETag outlives the process, but the in-memory
// payload does not. A fresh CachedClient over the same mirror must NOT send the
// stale ETag on its first call — doing so would let a 304 surface the empty
// in-memory slot as an empty result. Instead the first post-restart call is a
// plain GET that repopulates the slot.
func TestListWorkflowRunsNoStaleETagAfterRestart(t *testing.T) {
	m, err := openSharedTestMirror(t, filepath.Join(t.TempDir(), "forge.db"))
	if err != nil {
		t.Fatalf("Open mirror: %v", err)
	}
	base := time.Unix(1_700_000_000, 0)

	// First process: seed the cache and persist the ETag.
	under1 := newCondStub()
	under1.wfResp = []WorkflowRun{{WorkflowName: "build", RunID: 1, Conclusion: "success"}}
	under1.wfEtagResp = `"wf-1"`
	c1 := NewCachedClient(under1, m)
	c1.now = func() time.Time { return base }
	if _, err := c1.ListWorkflowRuns(context.Background()); err != nil {
		t.Fatalf("seed ListWorkflowRuns: %v", err)
	}
	if etag, _, ok, _ := m.GetETag(forgemirror.WorkflowRunsKey()); !ok || etag != `"wf-1"` {
		t.Fatalf("precondition: ETag not persisted (%q ok=%v)", etag, ok)
	}

	// "Restart": a new client over the same mirror, empty in-memory slot.
	under2 := newCondStub()
	under2.wfResp = []WorkflowRun{{WorkflowName: "build", RunID: 1, Conclusion: "success"}}
	under2.wfEtagResp = `"wf-1"`
	c2 := NewCachedClient(under2, m)
	c2.now = func() time.Time { return base }

	got, err := c2.ListWorkflowRuns(context.Background())
	if err != nil {
		t.Fatalf("post-restart ListWorkflowRuns: %v", err)
	}
	if len(got) != 1 || got[0].RunID != 1 {
		t.Fatalf("post-restart must return the live payload, not the empty slot; got %+v", got)
	}
	if under2.wfPrevEtags[0] != "" {
		t.Fatalf("post-restart first call must not send the stale persisted ETag; got %q", under2.wfPrevEtags[0])
	}
}

// TestClientListOpenPRsConditionalParsesHeadSHA asserts the raw /pulls
// conditional path carries the PR head SHA (issue #618): FindPRByBranchPrefix
// serves the branch → SHA from this listing, so a dropped SHA would force a
// separate branch lookup and defeat the caching.
func TestClientListOpenPRsConditionalParsesHeadSHA(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/o/r/pulls" {
			t.Errorf("unexpected path %q", r.URL.Path)
		}
		w.Header().Set("ETag", `"prs-1"`)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`[{"number":9,"title":"t","state":"open","head":{"ref":"issue-9-fix","sha":"sha9"},"base":{"ref":"main"},"html_url":"u","user":{"login":"Alice"},"labels":[]}]`))
	}))
	defer srv.Close()
	cli := &Client{owner: "o", repo: "r", token: "t", domain: "github.com", forgeType: forges.GitHub, apiBase: srv.URL}

	prs, notMod, etag, err := cli.ListOpenPRsConditional(context.Background(), "")
	if err != nil {
		t.Fatalf("ListOpenPRsConditional: %v", err)
	}
	if notMod || etag != `"prs-1"` {
		t.Fatalf("first call: notMod=%v etag=%q", notMod, etag)
	}
	if len(prs) != 1 || prs[0].Number != 9 {
		t.Fatalf("parsed PRs = %+v", prs)
	}
	if prs[0].HeadSHA != "sha9" {
		t.Fatalf("head SHA must be parsed; got %q", prs[0].HeadSHA)
	}
	if prs[0].Head != "issue-9-fix" {
		t.Fatalf("head ref = %q", prs[0].Head)
	}
	// The author gates whether the loop may map this PR to an issue
	// (guettli/agentloop#1596), so it must survive the parse verbatim.
	if prs[0].Author != "Alice" {
		t.Fatalf("author = %q, want Alice from user.login", prs[0].Author)
	}
}

// TestCachedFindPRUsesCachedOpenPRList is the core issue-#618 fix: on a GitHub
// (conditional) backend, FindPRByBranchPrefix resolves the branch from the
// shared, TTL-cached open-PR listing instead of issuing an uncached /pulls list
// per call. The first probe lists once and seeds the mirror; a second probe is
// served from the mirror without another listing.
func TestCachedFindPRUsesCachedOpenPRList(t *testing.T) {
	c, under, m := cachedCondClient(t)
	base := time.Unix(1_700_000_000, 0)
	c.now = func() time.Time { return base }
	under.openPRConditional = true
	under.openPRResp = []PR{{Number: 9, Head: "issue-9-fix", HeadSHA: "sha9", HTMLURL: "u", Author: "alice"}}
	under.openPREtagResp = `"prs-1"`
	// under.findPR stays nil: if the code wrongly fell through to the live
	// resolver it would return nil and fail the assertions below.

	got, err := c.FindPRByBranchPrefix(context.Background(), "issue-9-", nil)
	if err != nil {
		t.Fatalf("first FindPRByBranchPrefix: %v", err)
	}
	if got == nil || got.Number != 9 || got.HeadSHA != "sha9" {
		t.Fatalf("first probe must resolve from the open-PR list; got %+v", got)
	}
	if n := atomic.LoadInt32(&under.openPRCalls); n != 1 {
		t.Fatalf("first probe should list once; openPRCalls=%d, want 1", n)
	}
	if rows, err := m.ListOpenPRsByBranchPrefix("issue-9-"); err != nil || len(rows) != 1 || rows[0].Author != "alice" {
		t.Fatalf("mirror should have been seeded with the author: %+v, %v", rows, err)
	}

	// Second probe: served from the mirror row (SHA resolved), no new listing.
	got, err = c.FindPRByBranchPrefix(context.Background(), "issue-9-", nil)
	if err != nil {
		t.Fatalf("second FindPRByBranchPrefix: %v", err)
	}
	if got == nil || got.HeadSHA != "sha9" {
		t.Fatalf("second probe should be served from the mirror; got %+v", got)
	}
	if n := atomic.LoadInt32(&under.openPRCalls); n != 1 {
		t.Fatalf("second probe must not re-list; openPRCalls=%d, want 1", n)
	}

	// A prefix with no open PR returns nil without falling back to a live list.
	got, err = c.FindPRByBranchPrefix(context.Background(), "issue-404-", nil)
	if err != nil {
		t.Fatalf("absent-prefix FindPRByBranchPrefix: %v", err)
	}
	if got != nil {
		t.Fatalf("absent prefix must return nil; got %+v", got)
	}
}
