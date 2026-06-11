package loop

import (
	"context"
	"sync"

	forges "github.com/git-pkgs/forge"

	"github.com/guettli/agentloop/internal/tracker"
)

// pollCache wraps a tracker.Tracker so the three poll passes that run inside
// one Runner.Run (pollAutoMerge, pollCIGates, pollPRFeedback) share their
// reads instead of each issue re-querying the forge. It is constructed once
// per tick — instances must not survive between ticks — and is safe for
// concurrent use from the bounded-parallel per-issue fan-out.
//
// Reads (ListIssuesByLabel, FindPRByBranchPrefix, GetCIStatus, GetPR,
// ListPRComments) are memoised. Underlying calls happen at most once per key
// per tick; concurrent callers collapse onto that single fetch via a per-key
// sync.Once.
//
// Writes pass straight through to the underlying tracker. SetLabels /
// CloseIssue / CreateIssue invalidate the cached label listings because the
// next poll in the same tick must see the post-move state — e.g.
// pollPRFeedback resumes a session and moves the issue out of OutputLabel;
// pollAutoMerge, which runs next and queries the same OutputLabel, must not
// re-process it.
type pollCache struct {
	inner tracker.Tracker

	mu            sync.Mutex
	issuesByLabel map[issueLabelKey]*issuesByLabelEntry
	prByPrefix    map[string]*prByPrefixEntry
	ciStatus      map[ciStatusKey]*ciStatusEntry
	prDetail      map[int]*prDetailEntry
	prComments    map[int]*prCommentsEntry
}

type issueLabelKey struct {
	label    string
	openOnly bool
}

type ciStatusKey struct {
	branch string
	sha    string
}

type issuesByLabelEntry struct {
	once   sync.Once
	issues []forges.Issue
	err    error
}

type prByPrefixEntry struct {
	once sync.Once
	pr   *tracker.PR
	err  error
}

type ciStatusEntry struct {
	once   sync.Once
	status string
	err    error
}

type prDetailEntry struct {
	once   sync.Once
	detail *tracker.PRDetail
	err    error
}

type prCommentsEntry struct {
	once     sync.Once
	comments []forges.Comment
	err      error
}

// newPollCache returns a fresh cache wrapping inner. Callers must not reuse
// the returned value across ticks — the whole point of the cache is to
// memoise within one tick's worth of forge state.
func newPollCache(inner tracker.Tracker) *pollCache {
	return &pollCache{
		inner:         inner,
		issuesByLabel: map[issueLabelKey]*issuesByLabelEntry{},
		prByPrefix:    map[string]*prByPrefixEntry{},
		ciStatus:      map[ciStatusKey]*ciStatusEntry{},
		prDetail:      map[int]*prDetailEntry{},
		prComments:    map[int]*prCommentsEntry{},
	}
}

func (c *pollCache) inflightIssuesByLabel(k issueLabelKey) *issuesByLabelEntry {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.issuesByLabel[k]
	if !ok {
		e = &issuesByLabelEntry{}
		c.issuesByLabel[k] = e
	}
	return e
}

func (c *pollCache) inflightPRByPrefix(prefix string) *prByPrefixEntry {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.prByPrefix[prefix]
	if !ok {
		e = &prByPrefixEntry{}
		c.prByPrefix[prefix] = e
	}
	return e
}

func (c *pollCache) inflightCIStatus(k ciStatusKey) *ciStatusEntry {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.ciStatus[k]
	if !ok {
		e = &ciStatusEntry{}
		c.ciStatus[k] = e
	}
	return e
}

func (c *pollCache) inflightPRDetail(n int) *prDetailEntry {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.prDetail[n]
	if !ok {
		e = &prDetailEntry{}
		c.prDetail[n] = e
	}
	return e
}

func (c *pollCache) inflightPRComments(n int) *prCommentsEntry {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.prComments[n]
	if !ok {
		e = &prCommentsEntry{}
		c.prComments[n] = e
	}
	return e
}

// invalidateIssueLabelLists drops every cached ListIssuesByLabel entry so the
// next read re-fetches. Called after any write that could change which
// issues a labelled-listing should return (SetLabels, CloseIssue,
// CreateIssue). In-flight fetches (sync.Once Do already running) are
// unaffected — they return the pre-invalidation result, which is what
// their caller was expecting when they made the call.
func (c *pollCache) invalidateIssueLabelLists() {
	c.mu.Lock()
	c.issuesByLabel = map[issueLabelKey]*issuesByLabelEntry{}
	c.mu.Unlock()
}

// --- reads ---

// ListIssuesByLabel memoises by (label, openOnly).
func (c *pollCache) ListIssuesByLabel(ctx context.Context, label string, openOnly bool) ([]forges.Issue, error) {
	e := c.inflightIssuesByLabel(issueLabelKey{label: label, openOnly: openOnly})
	e.once.Do(func() {
		e.issues, e.err = c.inner.ListIssuesByLabel(ctx, label, openOnly)
	})
	return e.issues, e.err
}

// GetIssue is not cached — it is only consulted at the end of each per-issue
// processing path (updateIssueSummary), which deliberately reads the
// post-write state. Pass through.
func (c *pollCache) GetIssue(ctx context.Context, number int) (forges.Issue, error) {
	return c.inner.GetIssue(ctx, number)
}

// FindPRByBranchPrefix memoises by prefix so the three poll passes share one
// underlying resolution per issue. The underlying tracker.Client already
// deduplicates the open-PR list and per-branch SHA fetches within one tick
// (see Client.ListOpenPRs / Client.GetBranchSHA), so this layer just
// collapses the per-prefix call.
func (c *pollCache) FindPRByBranchPrefix(ctx context.Context, prefix string) (*tracker.PR, error) {
	e := c.inflightPRByPrefix(prefix)
	e.once.Do(func() {
		e.pr, e.err = c.inner.FindPRByBranchPrefix(ctx, prefix)
	})
	return e.pr, e.err
}

// ListOpenPRs passes through (the underlying tracker memoises).
func (c *pollCache) ListOpenPRs(ctx context.Context) ([]tracker.PR, error) {
	return c.inner.ListOpenPRs(ctx)
}

// GetBranchSHA passes through (the underlying tracker memoises per branch
// name).
func (c *pollCache) GetBranchSHA(ctx context.Context, name string) (string, error) {
	return c.inner.GetBranchSHA(ctx, name)
}

// GetCIStatus memoises by (branch, sha). The CI status of a head commit does
// not change between sibling polls in the same tick — pollAutoMerge and
// pollCIGates both ask "is CI green on this PR's head?" and now share one
// underlying GetCIStatus call.
func (c *pollCache) GetCIStatus(ctx context.Context, branch, sha string) (string, error) {
	e := c.inflightCIStatus(ciStatusKey{branch: branch, sha: sha})
	e.once.Do(func() {
		e.status, e.err = c.inner.GetCIStatus(ctx, branch, sha)
	})
	return e.status, e.err
}

// GetPR memoises by PR number. The returned detail is shared by reference;
// callers must not mutate it. The label-set check in pollAutoMerge uses the
// snapshot taken at first read, which is the documented behaviour for
// idempotent label syncs (subsequent ticks recompute).
func (c *pollCache) GetPR(ctx context.Context, number int) (*tracker.PRDetail, error) {
	e := c.inflightPRDetail(number)
	e.once.Do(func() {
		e.detail, e.err = c.inner.GetPR(ctx, number)
	})
	return e.detail, e.err
}

// ListPRComments memoises by PR number.
func (c *pollCache) ListPRComments(ctx context.Context, number int) ([]forges.Comment, error) {
	e := c.inflightPRComments(number)
	e.once.Do(func() {
		e.comments, e.err = c.inner.ListPRComments(ctx, number)
	})
	return e.comments, e.err
}

// --- write passthroughs ---

func (c *pollCache) EnsureLabel(ctx context.Context, name, description string) error {
	return c.inner.EnsureLabel(ctx, name, description)
}

func (c *pollCache) SetLabels(ctx context.Context, number int, labels []string) error {
	err := c.inner.SetLabels(ctx, number, labels)
	if err == nil {
		c.invalidateIssueLabelLists()
	}
	return err
}

func (c *pollCache) CreateComment(ctx context.Context, number int, body string) error {
	return c.inner.CreateComment(ctx, number, body)
}

func (c *pollCache) UpdateIssueBody(ctx context.Context, number int, body string) error {
	return c.inner.UpdateIssueBody(ctx, number, body)
}

func (c *pollCache) ListIssueComments(ctx context.Context, number int) ([]forges.Comment, error) {
	return c.inner.ListIssueComments(ctx, number)
}

func (c *pollCache) CreatePR(ctx context.Context, opts tracker.CreatePROpts) (int, string, error) {
	return c.inner.CreatePR(ctx, opts)
}

func (c *pollCache) UpdatePRBody(ctx context.Context, number int, body string) error {
	return c.inner.UpdatePRBody(ctx, number, body)
}

func (c *pollCache) UpdatePRBase(ctx context.Context, number int, base string) error {
	return c.inner.UpdatePRBase(ctx, number, base)
}

func (c *pollCache) ListWorkflowRuns(ctx context.Context) ([]tracker.WorkflowRun, error) {
	return c.inner.ListWorkflowRuns(ctx)
}

func (c *pollCache) CreateIssue(ctx context.Context, title, body string, labels []string) (forges.Issue, error) {
	issue, err := c.inner.CreateIssue(ctx, title, body, labels)
	if err == nil {
		c.invalidateIssueLabelLists()
	}
	return issue, err
}

func (c *pollCache) MergePR(ctx context.Context, number int, method string) error {
	return c.inner.MergePR(ctx, number, method)
}

func (c *pollCache) CloseIssue(ctx context.Context, number int) error {
	err := c.inner.CloseIssue(ctx, number)
	if err == nil {
		c.invalidateIssueLabelLists()
	}
	return err
}

func (c *pollCache) ClosePR(ctx context.Context, number int) error {
	return c.inner.ClosePR(ctx, number)
}

func (c *pollCache) ListPRsByLabel(ctx context.Context, label string) ([]tracker.PR, error) {
	return c.inner.ListPRsByLabel(ctx, label)
}

func (c *pollCache) SetPRLabels(ctx context.Context, number int, labels []string) error {
	return c.inner.SetPRLabels(ctx, number, labels)
}

func (c *pollCache) ListIssueLabelEvents(ctx context.Context, number int) ([]tracker.LabelEvent, error) {
	return c.inner.ListIssueLabelEvents(ctx, number)
}

// Compile-time check: pollCache implements tracker.Tracker.
var _ tracker.Tracker = (*pollCache)(nil)
