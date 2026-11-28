package loop

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	forges "github.com/git-pkgs/forge"

	"github.com/guettli/agentloop/internal/agent"
	"github.com/guettli/agentloop/internal/config"
	"github.com/guettli/agentloop/internal/lock"
	"github.com/guettli/agentloop/internal/metrics"
	"github.com/guettli/agentloop/internal/tracker"
)

// captureLog redirects the standard log output to a buffer for the duration of
// the test and returns it. It restores the previous writer on cleanup.
func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	buf := &bytes.Buffer{}
	prev := log.Writer()
	log.SetOutput(buf)
	t.Cleanup(func() { log.SetOutput(prev) })
	return buf
}

// initOrigin creates a local git repo with one commit on branch main and
// returns its path, usable as a clone source.
func initOrigin(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "origin")
	runGit(t, "", "init", "-b", "main", dir)
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, dir, "add", ".")
	runGit(t, dir, "-c", "user.email=t@e.com", "-c", "user.name=t", "commit", "-m", "init")
	return dir
}

func runGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

// fakeTracker is an in-memory Tracker.
type fakeTracker struct {
	issues   map[int]*forges.Issue
	comments map[int][]string
	// authoredComments simulates inbound comments visible to
	// ListIssueComments. CreateComment does NOT add to this map (those
	// are agentloop's own bot posts and must not influence the snapshot
	// diff); tests that exercise the diff path populate this directly.
	authoredComments map[int][]forges.Comment
	ensured          map[string]bool
	// labelDesc records the most recent description passed to EnsureLabel for
	// each label so tests can assert on what gets written.
	labelDesc map[string]string
	// failComment[n] makes CreateComment for issue n return an error, used to
	// simulate a per-issue failure that must not block other issues.
	failComment map[int]bool

	// updateBodyErr[n] makes UpdateIssueBody for issue n return the given
	// error, used to simulate a per-issue forge failure (e.g. a rate-limit
	// hit) that the sweep must catch without failing the whole tick.
	updateBodyErr map[int]error

	// onUpdateIssueBody, if set, is invoked with the issue number on every
	// successful UpdateIssueBody, so a test can observe the order in which a
	// sweep visits issues.
	onUpdateIssueBody func(number int)

	// prsByPrefix maps a branch prefix (e.g. "issue-1-") to the PR the next
	// FindPRByBranchPrefix call should return; nil means "no PR yet".
	prsByPrefix map[string]*tracker.PR
	// prsByPrefixCandidates are PRs on the same prefix the lookup tries
	// before prsByPrefix, so a test can put a stranger's PR ahead of the
	// allowlisted one (guettli/agentloop#1596).
	prsByPrefixCandidates map[string][]*tracker.PR
	// prAuthors overrides the author ListOpenPRs reports for a PR number
	// (default fakePRAuthor).
	prAuthors map[int]string
	// liveHeadSHA, when set for a PR, is the forge's actual head: MergePR
	// refuses a merge pinned to any other SHA with ErrMergeHeadMoved.
	liveHeadSHA map[int]string
	// ancestors answers IsAncestor: key "<ancestor>..<head>".
	ancestors map[string]bool

	// mergedPRsByPrefix maps a branch prefix to the merged PR the next
	// FindMergedPRByBranchPrefix call should return; nil means "no merged
	// PR yet". Used by the safety-net tests (issue #893) to model a code PR
	// that merged out-of-band and whose head branch is gone.
	mergedPRsByPrefix map[string]*tracker.PR

	// findMergedPRCalls counts FindMergedPRByBranchPrefix invocations so
	// tests can assert the safety-net lookup only fires when the open-PR
	// sweep already returned nil.
	findMergedPRCalls int

	// prCommentCalls counts CreatePRComment invocations, so a test can assert
	// that a PR comment went through the PR-aware write (which invalidates the
	// right mirror bucket) rather than the issue one.
	prCommentCalls int

	// ciStatus maps a head SHA to the CI conclusion GetCIStatus should
	// return. A missing entry is treated as pending.
	ciStatus map[string]string

	// ciRunning maps a head SHA to whether IsCIRunning reports a workflow
	// run executing (issue #1574). A missing entry means not running.
	ciRunning map[string]bool
	// ciRunningErr, when set, is returned by IsCIRunning.
	ciRunningErr error

	// prComments maps a PR number to the list of comments on that PR.
	// Tests populate this to simulate new review feedback.
	prComments map[int][]forges.Comment
	// prReviews maps a PR number to its submitted reviews and inline review
	// comments (ListPRReviewFeedback).
	prReviews map[int][]tracker.ReviewFeedback

	// prDetails maps a PR number to the auto-merge view of that PR. Tests
	// populate this to drive pollAutoMerge.
	prDetails map[int]*tracker.PRDetail

	// merged records every PR number passed to MergePR, in call order, so
	// tests can assert that the auto-merge flow merged the right PR with
	// the right method.
	merged []mergeCall

	// baseUpdates records every UpdatePRBase invocation, in call order,
	// so the stacked-PR tests can assert child PRs are retargeted to the
	// configured base branch after their parent merges (issue #293).
	baseUpdates []baseUpdate

	// failBaseUpdate[n] makes UpdatePRBase for PR n return an error so
	// tests can exercise the retarget-budget escalation path.
	failBaseUpdate map[int]bool

	// branchUpdates records every UpdatePRBranch invocation, in call order,
	// so the behind-base tests (issue #970) can assert the loop updated the
	// PR branch instead of merging.
	branchUpdates []int

	// branchUpdateErr[n] makes UpdatePRBranch for PR n return the given error
	// so tests can exercise the fallback path (tracker.ErrUpdateBranchUnsupported)
	// or a transient/rate-limit failure.
	branchUpdateErr map[int]error

	// mergeErr[n] makes MergePR for PR n return the given error so tests can
	// exercise the 405-rule-violation terminal-for-now path (issue #970).
	mergeErr map[int]error

	// closed records every issue number passed to CloseIssue, in call order,
	// so tests can assert the auto-merge flow closes the issue once its PR has
	// merged. CloseIssue also flips the issue's stored State to "closed".
	closed []int

	// closedPRs records every PR number passed to ClosePR, in call order,
	// so tests can assert reconcilePlanPRs retires stale plan PRs.
	// ClosePR also drops the PR from prsByNumber and prsByPrefix so a
	// subsequent ListPRsByLabel / FindPRByBranchPrefix no longer sees it
	// (mirroring the forge: only open PRs are listed).
	closedPRs []int

	// workflowRuns is what ListWorkflowRuns returns; nil means "no
	// workflows configured" (the typical case for tests that do not
	// exercise the CI workflow check).
	workflowRuns []tracker.WorkflowRun

	// behindBy, isFork, syncBranch and behindErr drive BehindUpstream for the
	// checkUpstreamSync tests (guettli/agentloop#1370). syncBranch defaults to
	// "main" when empty.
	behindBy   int
	isFork     bool
	syncBranch string
	behindErr  error

	// syncResult / syncErr drive SyncUpstream, and syncCalls records the prLabels
	// of each call, for the checkUpstreamSync tests (guettli/agentloop#1390).
	syncResult tracker.SyncUpstreamResult
	syncErr    error
	syncCalls  [][]string

	// rerunFailedRuns records every RerunFailedJobs invocation in call
	// order, so tests can assert that checkCIWorkflows re-ran the right
	// run (and only failing ones) before filing an issue.
	rerunFailedRuns []int64

	// rerunFailedErr, when non-nil, is the error RerunFailedJobs returns.
	// Tests use it to model a rerun that the forge refused (e.g. a 403
	// "not allowed to rerun") so checkCIWorkflows falls back to filing.
	rerunFailedErr error

	// nextIssueNumber is the number assigned to the next CreateIssue
	// call. It starts at 1000 to keep auto-created issue numbers well
	// clear of the small literal numbers tests use for fixtures.
	nextIssueNumber int

	// prsByNumber records PRs the fake has opened, keyed by their assigned
	// number. CreatePR appends a new entry and writes back to prsByPrefix so
	// a subsequent FindPRByBranchPrefix can resolve it.
	prsByNumber map[int]*fakePR
	// nextPRNumber is the next PR number CreatePR will assign.
	nextPRNumber int

	// labelEvents records the canned label timeline ListIssueLabelEvents
	// should return for each issue. Tests that exercise the ordering guard
	// in resolveMultiLoop populate this; an absent entry means
	// "issue not in map".
	labelEvents map[int][]tracker.LabelEvent

	// labelEventsErr maps issue numbers to a canned error from
	// ListIssueLabelEvents. Use tracker.ErrLabelTimingUnsupported to
	// model a forge without label timing, or any other error to model
	// a transient API failure.
	labelEventsErr map[int]error

	// prefixErr maps a branch prefix to an error that FindPRByBranchPrefix
	// should return instead of resolving a PR. Tests use this to inject
	// rate-limit errors at the same point that pollAutoMerge / pollCIGates
	// hit them in production (issue #296).
	prefixErr map[string]error

	// listIssuesByLabelErr maps a label to an error ListIssuesByLabel should
	// return. Tests use this to inject a rate-limit on the very first call
	// of a poll loop.
	listIssuesByLabelErr map[string]error

	// listIssuesByLabelCalls counts ListIssuesByLabel invocations so tests
	// can assert short-circuiting after a rate-limit (no follow-up calls
	// for the same prompt this tick).
	listIssuesByLabelCalls map[string]int

	// bodyUpdates counts UpdateIssueBody calls per issue number. Tests
	// assert this to prove the waiting-section flow does not churn the
	// body when nothing changed across ticks.
	bodyUpdates map[int]int

	// listOpenPRsErr, when non-nil, is the error ListOpenPRs returns.
	// Tests use this to assert reconcileCodePRs propagates list failures
	// without crashing the rest of the tick.
	listOpenPRsErr error

	// deletedBranches records every branch name passed to DeleteBranch,
	// in call order, so the code-PR reaper tests can assert the head
	// branch was deleted alongside the close.
	deletedBranches []string

	// deleteBranchErr maps a branch name to an error DeleteBranch should
	// return. Tests use this to model an already-deleted branch
	// (forges.ErrNotFound) — the reaper must treat that as success.
	deleteBranchErr map[string]error
	// prBodyUpdates counts UpdatePRBody calls per PR number. Tests assert
	// this to prove the issue-link reconciler (issue #321) does not rewrite
	// the PR description when the managed section is already up to date.
	prBodyUpdates map[int]int
	// branchHeadSHA maps a branch name to the SHA BranchHeadSHA should return.
	// Tests use this to simulate the forge reporting a head commit the local
	// clone does not have (mirror lag — issue #449). An empty map and nil
	// entry mean "no SHA known"; BranchHeadSHA returns "" so the mirror-lag
	// check is skipped.
	branchHeadSHA map[string]string

	// branchHeadSHAErr, when non-nil, is the error BranchHeadSHA returns.
	branchHeadSHAErr error

	// checkRepoWriteAccessErr, when non-nil, is the error
	// CheckRepoWriteAccess returns. Tests set it to a
	// tracker.ErrNoWriteAccess-wrapped error to exercise the loop preflight
	// (issue #468); a generic error models a transient probe failure.
	checkRepoWriteAccessErr error
	// checkRepoWriteAccessCalls counts invocations so the preflight tests
	// can assert ensureLabels was reached (or not) for a given verdict.
	checkRepoWriteAccessCalls int

	// batchPRStatusCalls counts BatchPRStatus invocations so the issue
	// #557 prefetch tests can assert one batch call per scan instead of
	// the per-issue fan-out into GetPR + GetCIStatus.
	batchPRStatusCalls int

	// batchPRStatusErr, when non-nil, is the error BatchPRStatus returns.
	// Tests set it to model the degraded fallback path where the loop
	// falls back to per-PR primitives.
	batchPRStatusErr error

	// getPRCalls counts GetPR invocations so the prefetch tests can
	// assert per-PR REST round-trips drop to zero on the happy path.
	getPRCalls int

	// getCIStatusCalls counts GetCIStatus invocations for the same reason.
	getCIStatusCalls int

	// getIssueLiveErr, when non-nil, is the error GetIssueLive returns. Tests
	// set it to model a forge hiccup on the fresh read every loop/* move does
	// (issue #1492): the move must still happen, from the caller's snapshot.
	getIssueLiveErr error
	// getIssueLiveCalls counts GetIssueLive invocations so the label-move tests
	// can assert a transition read the live label set.
	getIssueLiveCalls int

	// transferCalls records TransferIssue invocations (issue #1047) so the
	// repo-routing tests can assert an issue was moved to the right target.
	transferCalls []transferCall
	// transferErr, when non-nil, is the error TransferIssue returns, used to
	// model an unsupported forge or a permission failure.
	transferErr error
}

// transferCall captures one TransferIssue invocation: which issue moved and to
// which target repository.
type transferCall struct {
	Number int
	Owner  string
	Repo   string
}

// fakePR records the slice of a PR the loop's plan flow cares about: just
// enough to support CreatePR + UpdatePRBody + later FindPRByBranchPrefix
// lookups in tests.
type fakePR struct {
	Number  int
	Head    string
	Base    string
	Title   string
	Body    string
	Labels  []string
	HTMLURL string
}

// mergeCall captures one MergePR invocation: which PR was merged and which
// method the loop selected. Tests inspect fakeTracker.merged to assert the
// auto-merge flow merged the right PR with the right strategy.
type mergeCall struct {
	Number int
	Method string
	SHA    string
}

// baseUpdate captures one UpdatePRBase invocation: which PR was retargeted and
// what the new base branch is. Tests inspect fakeTracker.baseUpdates to assert
// the stacked-PR flow retargets children after their parent merges.
type baseUpdate struct {
	Number int
	Base   string
}

func newFake() *fakeTracker {
	return &fakeTracker{
		issues:                 map[int]*forges.Issue{},
		comments:               map[int][]string{},
		authoredComments:       map[int][]forges.Comment{},
		ensured:                map[string]bool{},
		labelDesc:              map[string]string{},
		failComment:            map[int]bool{},
		updateBodyErr:          map[int]error{},
		prsByPrefix:            map[string]*tracker.PR{},
		mergedPRsByPrefix:      map[string]*tracker.PR{},
		ciStatus:               map[string]string{},
		prComments:             map[int][]forges.Comment{},
		prReviews:              map[int][]tracker.ReviewFeedback{},
		prDetails:              map[int]*tracker.PRDetail{},
		nextIssueNumber:        1000,
		prsByNumber:            map[int]*fakePR{},
		nextPRNumber:           1000,
		labelEvents:            map[int][]tracker.LabelEvent{},
		labelEventsErr:         map[int]error{},
		bodyUpdates:            map[int]int{},
		prBodyUpdates:          map[int]int{},
		failBaseUpdate:         map[int]bool{},
		branchUpdateErr:        map[int]error{},
		mergeErr:               map[int]error{},
		prefixErr:              map[string]error{},
		listIssuesByLabelErr:   map[string]error{},
		listIssuesByLabelCalls: map[string]int{},
		deleteBranchErr:        map[string]error{},
		branchHeadSHA:          map[string]string{},
	}
}

func (f *fakeTracker) add(number int, author string, state string, labels ...string) {
	f.issues[number] = &forges.Issue{
		Number: number,
		Title:  "T",
		Body:   "B",
		State:  state,
		Author: forges.User{Login: author},
		Labels: toLabels(labels),
	}
}

func toLabels(names []string) []forges.Label {
	out := make([]forges.Label, 0, len(names))
	for _, n := range names {
		out = append(out, forges.Label{Name: n})
	}
	return out
}

func (f *fakeTracker) ListIssuesByLabel(_ context.Context, label string, openOnly bool) ([]forges.Issue, error) {
	if f.listIssuesByLabelCalls != nil {
		f.listIssuesByLabelCalls[label]++
	}
	if err, ok := f.listIssuesByLabelErr[label]; ok && err != nil {
		return nil, err
	}
	var out []forges.Issue
	for _, is := range f.issues {
		if openOnly && is.State != "open" {
			continue
		}
		if hasLabel(*is, label) {
			out = append(out, *is)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Number < out[j].Number })
	return out, nil
}

func (f *fakeTracker) ListIssues(_ context.Context, openOnly bool) ([]forges.Issue, error) {
	var out []forges.Issue
	for _, is := range f.issues {
		if openOnly && is.State != "open" {
			continue
		}
		out = append(out, *is)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Number < out[j].Number })
	return out, nil
}

func (f *fakeTracker) GetIssue(_ context.Context, number int) (forges.Issue, error) {
	is, ok := f.issues[number]
	if !ok {
		return forges.Issue{}, forges.ErrNotFound
	}
	return *is, nil
}

func (f *fakeTracker) EnsureLabel(_ context.Context, name, description string) error {
	f.ensured[name] = true
	f.labelDesc[name] = description
	return nil
}

// CheckRepoWriteAccess is a no-op for most tests (push access is the default).
// Tests that exercise the preflight set checkRepoWriteAccessErr to model a
// missing-write-access verdict or a transient probe failure.
func (f *fakeTracker) CheckRepoWriteAccess(_ context.Context) error {
	f.checkRepoWriteAccessCalls++
	return f.checkRepoWriteAccessErr
}

func (f *fakeTracker) SetLabels(_ context.Context, number int, labels []string) error {
	f.issues[number].Labels = toLabels(labels)
	return nil
}

func (f *fakeTracker) CreateComment(_ context.Context, number int, body string) error {
	if f.failComment[number] {
		return fmt.Errorf("simulated comment failure for issue %d", number)
	}
	f.comments[number] = append(f.comments[number], body)
	return nil
}

// CreatePRComment records into the same map as CreateComment: the fake has one
// comment surface, and tests assert on f.comments[prNumber].
func (f *fakeTracker) CreatePRComment(ctx context.Context, prNumber int, body string) error {
	f.prCommentCalls++
	return f.CreateComment(ctx, prNumber, body)
}

func (f *fakeTracker) UpdateIssueBody(_ context.Context, number int, body string) error {
	if f.updateBodyErr != nil {
		if err := f.updateBodyErr[number]; err != nil {
			return err
		}
	}
	is, ok := f.issues[number]
	if !ok {
		return forges.ErrNotFound
	}
	is.Body = body
	if f.bodyUpdates != nil {
		f.bodyUpdates[number]++
	}
	if f.onUpdateIssueBody != nil {
		f.onUpdateIssueBody(number)
	}
	return nil
}

func (f *fakeTracker) ListIssueComments(_ context.Context, number int) ([]forges.Comment, error) {
	return append([]forges.Comment(nil), f.authoredComments[number]...), nil
}

// fakePRAuthor is the author the fake reports for a fixture PR that names
// none: the login newRunner allowlists, so fixtures written before the
// author check (guettli/agentloop#1596) keep resolving.
const fakePRAuthor = "guettli"

func withFakeAuthor(pr *tracker.PR) *tracker.PR {
	if pr == nil || pr.Author != "" {
		return pr
	}
	cp := *pr
	cp.Author = fakePRAuthor
	return &cp
}

// FindPRByBranchPrefix mirrors the real lookup's filtering: candidates are
// tried in order — prsByPrefixCandidates first (e.g. a stranger's lower-numbered
// PR), then prsByPrefix — and the first one accept admits wins.
func (f *fakeTracker) FindPRByBranchPrefix(_ context.Context, prefix string, accept tracker.PRAcceptFunc) (*tracker.PR, error) {
	if err, ok := f.prefixErr[prefix]; ok && err != nil {
		return nil, err
	}
	candidates := append(append([]*tracker.PR(nil), f.prsByPrefixCandidates[prefix]...), f.prsByPrefix[prefix])
	for _, pr := range candidates {
		pr = withFakeAuthor(pr)
		if pr != nil && (accept == nil || accept(*pr)) {
			return pr, nil
		}
	}
	return nil, nil
}

func (f *fakeTracker) FindMergedPRByBranchPrefix(_ context.Context, prefix string, accept tracker.PRAcceptFunc) (*tracker.PR, error) {
	f.findMergedPRCalls++
	pr := withFakeAuthor(f.mergedPRsByPrefix[prefix])
	if pr != nil && accept != nil && !accept(*pr) {
		return nil, nil
	}
	return pr, nil
}

func (f *fakeTracker) ListPRReviewFeedback(_ context.Context, prNumber int) ([]tracker.ReviewFeedback, error) {
	return append([]tracker.ReviewFeedback(nil), f.prReviews[prNumber]...), nil
}

func (f *fakeTracker) ListPRComments(_ context.Context, prNumber int) ([]forges.Comment, error) {
	return append([]forges.Comment(nil), f.prComments[prNumber]...), nil
}

func (f *fakeTracker) CreatePR(_ context.Context, opts tracker.CreatePROpts) (int, string, error) {
	num := f.nextPRNumber
	f.nextPRNumber++
	url := fmt.Sprintf("https://fake.example/pr/%d", num)
	pr := &fakePR{
		Number:  num,
		Head:    opts.Head,
		Base:    opts.Base,
		Title:   opts.Title,
		Body:    opts.Body,
		Labels:  append([]string(nil), opts.Labels...),
		HTMLURL: url,
	}
	f.prsByNumber[num] = pr
	// Mirror into prsByPrefix so a subsequent FindPRByBranchPrefix (used by
	// the plan PR idempotency check) finds the same PR.
	f.prsByPrefix[opts.Head] = &tracker.PR{
		Number:  num,
		Head:    opts.Head,
		HTMLURL: url,
	}
	return num, url, nil
}

func (f *fakeTracker) UpdatePRBody(_ context.Context, number int, body string) error {
	pr, ok := f.prsByNumber[number]
	if !ok {
		// Many tests seed only prsByPrefix to model a PR opened by the agent
		// outside of CreatePR. Backfill a fakePR entry on the fly so the
		// write succeeds and a subsequent GetPRBody reads the same value.
		ref := f.findPRByNumberInPrefixes(number)
		if ref == nil {
			return forges.ErrNotFound
		}
		pr = &fakePR{Number: number, Head: ref.Head, HTMLURL: ref.HTMLURL}
		f.prsByNumber[number] = pr
	}
	pr.Body = body
	if f.prBodyUpdates != nil {
		f.prBodyUpdates[number]++
	}
	return nil
}

func (f *fakeTracker) GetPRBody(_ context.Context, number int) (string, error) {
	if pr, ok := f.prsByNumber[number]; ok {
		return pr.Body, nil
	}
	// PR seeded via prsByPrefix only: it exists on the forge but the test
	// did not register a body for it. Match real-forge semantics for an
	// agent-opened PR with no description: empty body, no error.
	if ref := f.findPRByNumberInPrefixes(number); ref != nil {
		return "", nil
	}
	return "", forges.ErrNotFound
}

// findPRByNumberInPrefixes scans prsByPrefix for an entry whose Number
// matches n. Returns nil when no entry references that PR number. Used to
// keep GetPRBody / UpdatePRBody consistent with FindPRByBranchPrefix for the
// many tests that seed only prsByPrefix.
func (f *fakeTracker) findPRByNumberInPrefixes(n int) *tracker.PR {
	for _, ref := range f.prsByPrefix {
		if ref != nil && ref.Number == n {
			return ref
		}
	}
	return nil
}

func (f *fakeTracker) UpdatePRBase(_ context.Context, number int, base string) error {
	if f.failBaseUpdate[number] {
		return fmt.Errorf("simulated UpdatePRBase failure for PR %d", number)
	}
	if pr, ok := f.prsByNumber[number]; ok {
		pr.Base = base
	}
	if d, ok := f.prDetails[number]; ok {
		d.Base = base
	}
	f.baseUpdates = append(f.baseUpdates, baseUpdate{Number: number, Base: base})
	return nil
}

func (f *fakeTracker) GetCIStatus(_ context.Context, _ string, sha string) (string, error) {
	f.getCIStatusCalls++
	s, ok := f.ciStatus[sha]
	if !ok {
		return tracker.CIStatusPending, nil
	}
	return s, nil
}

func (f *fakeTracker) IsCIRunning(_ context.Context, _ string, sha string) (bool, error) {
	if f.ciRunningErr != nil {
		return false, f.ciRunningErr
	}
	return f.ciRunning[sha], nil
}

func (f *fakeTracker) ListWorkflowRuns(_ context.Context) ([]tracker.WorkflowRun, error) {
	return append([]tracker.WorkflowRun(nil), f.workflowRuns...), nil
}

func (f *fakeTracker) BehindUpstream(_ context.Context) (int, bool, string, error) {
	if f.behindErr != nil {
		return 0, false, "", f.behindErr
	}
	branch := f.syncBranch
	if branch == "" {
		branch = "main"
	}
	return f.behindBy, f.isFork, branch, nil
}

func (f *fakeTracker) ListIssuesByLabelLive(ctx context.Context, label string, openOnly bool) ([]forges.Issue, error) {
	// The fake has no mirror/live split; the issues map already carries
	// State/CreatedAt, so the live path is the same read.
	return f.ListIssuesByLabel(ctx, label, openOnly)
}

// GetIssueLive serves the same map as GetIssue (the fake has no mirror/live
// split) but is counted separately and can be made to fail, so the label-move
// tests can model both the fresh read and a forge hiccup on it.
func (f *fakeTracker) GetIssueLive(ctx context.Context, number int) (forges.Issue, error) {
	f.getIssueLiveCalls++
	if f.getIssueLiveErr != nil {
		return forges.Issue{}, f.getIssueLiveErr
	}
	return f.GetIssue(ctx, number)
}

func (f *fakeTracker) SyncUpstream(_ context.Context, prLabels []string) (tracker.SyncUpstreamResult, error) {
	f.syncCalls = append(f.syncCalls, prLabels)
	if f.syncErr != nil {
		return tracker.SyncUpstreamResult{}, f.syncErr
	}
	return f.syncResult, nil
}

func TestCheckUpstreamSync(t *testing.T) {
	up := config.UpstreamSyncLabel
	newFake := func() *fakeTracker {
		return &fakeTracker{
			issues:          map[int]*forges.Issue{},
			ensured:         map[string]bool{},
			labelDesc:       map[string]string{},
			nextIssueNumber: 1,
		}
	}
	countSync := func(f *fakeTracker) int {
		n := 0
		for _, is := range f.issues {
			if hasLabel(*is, up) {
				n++
			}
		}
		return n
	}
	run := func(t *testing.T, f *fakeTracker) *Runner {
		t.Helper()
		r := newRunner(t, f, "")
		r.stats = newTickStats() // Run normally seeds this at the start of a tick.
		if err := r.checkUpstreamSync(context.Background()); err != nil {
			t.Fatalf("checkUpstreamSync: %v", err)
		}
		return r
	}

	t.Run("fork behind merges upstream and opens a PR (no issue)", func(t *testing.T) {
		f := newFake()
		f.isFork, f.behindBy, f.syncBranch = true, 3, "main"
		f.syncResult = tracker.SyncUpstreamResult{PRNumber: 42, Created: true, Branch: "main"}
		r := run(t, f)
		if got := len(f.syncCalls); got != 1 {
			t.Fatalf("want SyncUpstream called once, got %d", got)
		}
		if got := countSync(f); got != 0 {
			t.Fatalf("clean merge opens a PR, not an issue; got %d issues", got)
		}
		if got := r.stats.upstreamSyncPRsOpened; got != 1 {
			t.Fatalf("want upstreamSyncPRsOpened=1, got %d", got)
		}
		labels := f.syncCalls[0]
		if !slices.Contains(labels, up) {
			t.Errorf("PR labels %v must include the upstream-sync marker", labels)
		}
		if !slices.Contains(labels, config.DefaultAutoMergeLabel) {
			t.Errorf("PR labels %v must include an automerge label so CI-gated merge lands it", labels)
		}
	})

	t.Run("merge conflict falls back to a plan-first issue", func(t *testing.T) {
		f := newFake()
		f.isFork, f.behindBy, f.syncBranch = true, 3, "main"
		f.syncResult = tracker.SyncUpstreamResult{Conflict: true, Branch: "main"}
		r := run(t, f)
		if got := len(f.syncCalls); got != 1 {
			t.Fatalf("want SyncUpstream called once, got %d", got)
		}
		if got := countSync(f); got != 1 {
			t.Fatalf("a conflict must file exactly one fallback issue, got %d", got)
		}
		if got := r.stats.upstreamSyncPRsOpened; got != 0 {
			t.Errorf("conflict opens no PR, got upstreamSyncPRsOpened=%d", got)
		}
		for _, is := range f.issues {
			if is.Title != "Sync upstream into main" {
				t.Errorf("title = %q, want stable %q", is.Title, "Sync upstream into main")
			}
			if !hasLabel(*is, "loop/plan") {
				t.Error("fallback issue must carry the loop/plan queue label")
			}
			if !hasLabel(*is, up) {
				t.Error("fallback issue must carry the upstream-sync dedup marker")
			}
		}
	})

	t.Run("not a fork is a no-op", func(t *testing.T) {
		f := newFake()
		f.isFork, f.behindBy = false, 9
		run(t, f)
		if len(f.syncCalls) != 0 || countSync(f) != 0 {
			t.Fatalf("non-fork must neither sync nor file an issue (syncCalls=%d issues=%d)", len(f.syncCalls), countSync(f))
		}
	})

	t.Run("up to date is a no-op", func(t *testing.T) {
		f := newFake()
		f.isFork, f.behindBy = true, 0
		run(t, f)
		if len(f.syncCalls) != 0 || countSync(f) != 0 {
			t.Fatalf("behind==0 must neither sync nor file an issue (syncCalls=%d issues=%d)", len(f.syncCalls), countSync(f))
		}
	})

	t.Run("an open sync issue blocks a duplicate", func(t *testing.T) {
		f := newFake()
		f.isFork, f.behindBy = true, 3
		f.issues[1] = &forges.Issue{Number: 1, Title: "Sync upstream into main", State: "open", Labels: toLabels([]string{up})}
		f.nextIssueNumber = 2
		run(t, f)
		if len(f.syncCalls) != 0 {
			t.Fatalf("an open sync issue must short-circuit before SyncUpstream, got %d calls", len(f.syncCalls))
		}
		if got := countSync(f); got != 1 {
			t.Fatalf("no second issue while one is open, got %d", got)
		}
	})

	t.Run("a recently closed sync issue holds the weekly cooldown", func(t *testing.T) {
		f := newFake()
		f.isFork, f.behindBy = true, 3
		f.issues[1] = &forges.Issue{Number: 1, Title: "Sync upstream into main", State: "closed",
			CreatedAt: time.Now().Add(-24 * time.Hour), Labels: toLabels([]string{up})}
		f.nextIssueNumber = 2
		run(t, f)
		if len(f.syncCalls) != 0 {
			t.Fatalf("cooldown must short-circuit before SyncUpstream, got %d calls", len(f.syncCalls))
		}
	})

	t.Run("an old closed sync issue lets a new sync proceed", func(t *testing.T) {
		f := newFake()
		f.isFork, f.behindBy = true, 3
		f.syncResult = tracker.SyncUpstreamResult{PRNumber: 7, Created: true, Branch: "main"}
		f.issues[1] = &forges.Issue{Number: 1, Title: "Sync upstream into main", State: "closed",
			CreatedAt: time.Now().Add(-8 * 24 * time.Hour), Labels: toLabels([]string{up})}
		f.nextIssueNumber = 2
		r := run(t, f)
		if len(f.syncCalls) != 1 {
			t.Fatalf("cooldown elapsed: want a fresh SyncUpstream, got %d calls", len(f.syncCalls))
		}
		if got := r.stats.upstreamSyncPRsOpened; got != 1 {
			t.Fatalf("want a fresh sync PR opened, got upstreamSyncPRsOpened=%d", got)
		}
	})
}

func (f *fakeTracker) RerunFailedJobs(_ context.Context, runID int64) error {
	if f.rerunFailedErr != nil {
		return f.rerunFailedErr
	}
	f.rerunFailedRuns = append(f.rerunFailedRuns, runID)
	// Model the forge's own state change: after RerunFailedJobsByID the
	// same run's attempt increments and its conclusion is cleared until
	// the new attempt completes. Tests that want to observe the "re-run
	// still failing" path set run_attempt >= 2 directly in workflowRuns.
	for i := range f.workflowRuns {
		if f.workflowRuns[i].RunID == runID {
			if f.workflowRuns[i].RunAttempt < 1 {
				f.workflowRuns[i].RunAttempt = 1
			}
			f.workflowRuns[i].RunAttempt++
			f.workflowRuns[i].Conclusion = ""
		}
	}
	return nil
}

func (f *fakeTracker) GetPR(_ context.Context, number int) (*tracker.PRDetail, error) {
	f.getPRCalls++
	d, ok := f.prDetails[number]
	if !ok {
		return nil, forges.ErrNotFound
	}
	// Return a copy so callers cannot mutate the test fixture in place.
	cp := *d
	cp.Labels = append([]string(nil), d.Labels...)
	return &cp, nil
}

// BatchPRStatus returns the per-PR status for every requested number,
// stitched together from the same fakeTracker fixtures that drive GetPR and
// GetCIStatus. Unknown PR numbers are simply absent from the returned map,
// matching the production contract. The call is counted in
// batchPRStatusCalls so the issue-#557 prefetch tests can assert it ran
// exactly once per tick instead of fanning out per issue.
func (f *fakeTracker) BatchPRStatus(_ context.Context, nums []int) (map[int]*tracker.PRStatus, error) {
	f.batchPRStatusCalls++
	if f.batchPRStatusErr != nil {
		return nil, f.batchPRStatusErr
	}
	out := make(map[int]*tracker.PRStatus, len(nums))
	for _, n := range nums {
		d, ok := f.prDetails[n]
		if !ok {
			continue
		}
		var sha string
		if ref := f.findPRByNumberInPrefixes(n); ref != nil {
			sha = ref.HeadSHA
		}
		status := tracker.CIStatusPending
		if sha != "" {
			if s, ok := f.ciStatus[sha]; ok {
				status = s
			}
		}
		out[n] = &tracker.PRStatus{
			Number:           d.Number,
			State:            d.State,
			Mergeability:     d.Mergeability,
			MergeStateStatus: d.MergeStateStatus,
			Merged:           d.Merged,
			Head:             d.Head,
			Base:             d.Base,
			HeadSHA:          sha,
			HTMLURL:          d.HTMLURL,
			Labels:           append([]string(nil), d.Labels...),
			UpdatedAt:        d.UpdatedAt,
			CIStatus:         status,
		}
	}
	return out, nil
}

func (f *fakeTracker) MergePR(_ context.Context, number int, method, sha string) error {
	if err, ok := f.mergeErr[number]; ok && err != nil {
		return err
	}
	// liveHeadSHA simulates the forge's real head running ahead of what the
	// lookups report: a pinned merge of any other SHA is refused.
	if live, ok := f.liveHeadSHA[number]; ok && sha != "" && sha != live {
		return fmt.Errorf("fake: %w", tracker.ErrMergeHeadMoved)
	}
	f.merged = append(f.merged, mergeCall{Number: number, Method: method, SHA: sha})
	if d, ok := f.prDetails[number]; ok {
		d.Merged = true
		d.State = "merged"
	}
	return nil
}

func (f *fakeTracker) IsAncestor(_ context.Context, ancestor, head string) (bool, error) {
	return ancestor == head || f.ancestors[ancestor+".."+head], nil
}

func (f *fakeTracker) UpdatePRBranch(_ context.Context, number int) error {
	if err, ok := f.branchUpdateErr[number]; ok && err != nil {
		return err
	}
	f.branchUpdates = append(f.branchUpdates, number)
	return nil
}

func (f *fakeTracker) CloseIssue(_ context.Context, number int) error {
	f.closed = append(f.closed, number)
	if is, ok := f.issues[number]; ok {
		is.State = "closed"
	}
	return nil
}

func (f *fakeTracker) ReopenIssue(_ context.Context, number int) error {
	if is, ok := f.issues[number]; ok {
		is.State = "open"
	}
	return nil
}

func (f *fakeTracker) ClosePR(_ context.Context, number int) error {
	f.closedPRs = append(f.closedPRs, number)
	if pr, ok := f.prsByNumber[number]; ok {
		// Forget the PR so subsequent List/Find calls reflect the closed
		// state — the production tracker only returns open PRs for the
		// queries the loop uses.
		delete(f.prsByNumber, number)
		delete(f.prsByPrefix, pr.Head)
	}
	return nil
}

func (f *fakeTracker) ListPRsByLabel(_ context.Context, label string) ([]tracker.PR, error) {
	// Iterate prsByNumber in number order so test assertions are stable.
	nums := make([]int, 0, len(f.prsByNumber))
	for n := range f.prsByNumber {
		nums = append(nums, n)
	}
	sort.Ints(nums)
	var out []tracker.PR
	for _, n := range nums {
		pr := f.prsByNumber[n]
		if !contains(pr.Labels, label) {
			continue
		}
		out = append(out, tracker.PR{
			Number:  pr.Number,
			Head:    pr.Head,
			HTMLURL: pr.HTMLURL,
			Labels:  append([]string(nil), pr.Labels...),
		})
	}
	return out, nil
}

func (f *fakeTracker) ListOpenPRs(_ context.Context) ([]tracker.PR, error) {
	if f.listOpenPRsErr != nil {
		return nil, f.listOpenPRsErr
	}
	nums := make([]int, 0, len(f.prsByNumber))
	for n := range f.prsByNumber {
		nums = append(nums, n)
	}
	sort.Ints(nums)
	out := make([]tracker.PR, 0, len(nums))
	for _, n := range nums {
		pr := f.prsByNumber[n]
		author := f.prAuthors[n]
		if author == "" {
			author = fakePRAuthor
		}
		out = append(out, tracker.PR{
			Number:  pr.Number,
			Head:    pr.Head,
			HTMLURL: pr.HTMLURL,
			Author:  author,
			Labels:  append([]string(nil), pr.Labels...),
		})
	}
	return out, nil
}

func (f *fakeTracker) DeleteBranch(_ context.Context, name string) error {
	if err, ok := f.deleteBranchErr[name]; ok {
		return err
	}
	f.deletedBranches = append(f.deletedBranches, name)
	return nil
}

func (f *fakeTracker) SetPRLabels(_ context.Context, number int, labels []string) error {
	d, ok := f.prDetails[number]
	if !ok {
		return forges.ErrNotFound
	}
	d.Labels = append([]string(nil), labels...)
	return nil
}

func (f *fakeTracker) ListIssueLabelEvents(_ context.Context, number int) ([]tracker.LabelEvent, error) {
	if err, ok := f.labelEventsErr[number]; ok {
		return nil, err
	}
	return append([]tracker.LabelEvent(nil), f.labelEvents[number]...), nil
}

func (f *fakeTracker) BranchHeadSHA(_ context.Context, branch string) (string, error) {
	if f.branchHeadSHAErr != nil {
		return "", f.branchHeadSHAErr
	}
	return f.branchHeadSHA[branch], nil
}

func (f *fakeTracker) AuthenticatedLogin(_ context.Context) (string, error) { return "", nil }

func (f *fakeTracker) TransferIssue(_ context.Context, number int, targetOwner, targetRepo string) (string, error) {
	if f.transferErr != nil {
		return "", f.transferErr
	}
	f.transferCalls = append(f.transferCalls, transferCall{Number: number, Owner: targetOwner, Repo: targetRepo})
	// Model the forge dropping the issue from this repo once it has moved, so a
	// follow-up GetIssue sees it gone the way a real transfer would.
	delete(f.issues, number)
	return fmt.Sprintf("https://github.com/%s/%s/issues/%d", targetOwner, targetRepo, number), nil
}

func (f *fakeTracker) CreateIssue(_ context.Context, title, body string, labels []string) (forges.Issue, error) {
	n := f.nextIssueNumber
	f.nextIssueNumber++
	issue := &forges.Issue{
		Number: n,
		Title:  title,
		Body:   body,
		State:  "open",
		Labels: toLabels(labels),
	}
	f.issues[n] = issue
	return *issue, nil
}

// --- helpers ---

const fixedNow = "2026-05-30T12:00:00Z"

func now() time.Time {
	t, _ := time.Parse(time.RFC3339, fixedNow)
	return t
}

func planPrompt() *config.Prompt {
	return &config.Prompt{
		Name:            "plan",
		InputLabel:      "loop/plan",
		InProcessLabel:  "loop/plan-in-process",
		OutputLabel:     "loop/plan-done",
		OpenOnly:        true,
		Concurrency:     1,
		Timeout:         config.DefaultTimeout,
		MaxRestarts:     config.DefaultMaxRestarts,
		MaxInfraRetries: config.DefaultMaxInfraRetries,
		MaxTimeouts:     config.DefaultMaxTimeouts,
		MaxOOMRetries:   config.DefaultMaxOOMRetries,
		Body:            "do the plan",
	}
}

func newRunner(t *testing.T, f *fakeTracker, bin string) *Runner {
	t.Helper()
	cfg := &config.Config{
		RepoURL:         initOrigin(t),
		Usernames:       []string{"guettli"},
		HeadBranch:      "main",
		RateLimitWindow: config.DefaultRateLimitWindow,
		RateLimitMax:    config.DefaultRateLimitMax,
	}
	return &Runner{
		Repo:       &config.Repo{Name: "r", Config: cfg, Prompts: []*config.Prompt{planPrompt()}},
		Acpx:       &agent.Config{Agent: "claude"},
		Tracker:    f,
		IssuesDir:  filepath.Join(t.TempDir(), "issues"),
		Now:        now,
		Bin:        bin,
		CrashWatch: 40 * time.Millisecond,
		CrashPoll:  5 * time.Millisecond,
		// Default to a no-op sync so the resume tests can exercise the resume
		// machinery without spinning up a real git/forge interaction. Tests
		// that care about sync behaviour set this explicitly.
		SyncBranch: func(context.Context, string) error { return nil },
		// Default to a "commit always present" stub so PR/auto-merge fixtures
		// that use synthetic head SHAs (e.g. "abc123") don't trip the
		// mirror-lag check. Tests that exercise mirror-lag override this
		// hook explicitly.
		HasCommit: func(context.Context, string, string) (bool, error) { return true, nil },
		// Wire the detached-subprocess test dispatcher so the tests can
		// exercise the lock/crash-recovery machinery against real PIDs.
		// Production code only ever uses k8s.JobDispatcher.
		Dispatcher: localTestDispatcher{},
		// Default to "webhook wired" so the bodies-and-snapshots tests are
		// not affected by the issue #540 warning annotation. Tests that
		// exercise the warning explicitly set WebhookOK=false.
		WebhookOK: true,
	}
}

// stub writes a small acpx-like binary that runs body and returns its path.
// The synchronous `sessions ensure` pre-call the dispatcher performs is
// intercepted and exits 0 silently so the per-test body only ever sees the
// prompt invocation.
func stub(t *testing.T, body string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "acpx")
	script := `#!/bin/sh
for a in "$@"; do
  if [ "$a" = "ensure" ]; then exit 0; fi
done
` + body + "\n"
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func labelsOf(f *fakeTracker, n int) []string {
	return labelNames(*f.issues[n])
}

func contains(ss []string, want string) bool {
	for _, s := range ss {
		if s == want {
			return true
		}
	}
	return false
}

// --- tests ---

func TestRunStartsAgent(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan")
	// Two statements so /bin/sh does not exec-replace itself with `sleep`
	// (which would drop our args from /proc/<pid>/cmdline). Real node-based
	// acpx keeps its argv, so this only matters for the shell stub.
	r := newRunner(t, f, stub(t, "sleep 0.5\ntrue"))

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	got := labelsOf(f, 1)
	if !contains(got, "loop/plan-in-process") || contains(got, "loop/plan") {
		t.Fatalf("labels after start = %v", got)
	}
	if contains(got, SupervisorLabel) {
		t.Fatalf("should not be NeedSupervisor: %v", got)
	}
	// Lock recorded and live (stub still sleeping).
	info, held, err := lock.Read(r.lockPath(1))
	if live := held && lock.Live(info); err != nil || !live {
		t.Fatalf("lock live = (%v, %v)", live, err)
	}
	// Run dir + prompt written.
	runDir, ok, _ := r.store(1).LatestRunDir()
	if !ok {
		t.Fatal("no run dir created")
	}
	if _, err := os.Stat(filepath.Join(runDir, agent.PromptFile)); err != nil {
		t.Fatalf("prompt not written: %v", err)
	}
}

func TestRunSkipsDisallowedAuthor(t *testing.T) {
	f := newFake()
	f.add(1, "stranger", "open", "loop/plan")
	r := newRunner(t, f, stub(t, "sleep 0.5"))

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := labelsOf(f, 1); !contains(got, "loop/plan") || contains(got, "loop/plan-in-process") {
		t.Fatalf("disallowed author should not be started: %v", got)
	}
	// The skip must be observable: a silently-skipped input issue is what
	// makes a loop "look like it is hanging". It is counted as skipped, not
	// started, and not (mis)counted as a dependency wait.
	if r.stats.skipped != 1 {
		t.Fatalf("skipped = %d, want 1", r.stats.skipped)
	}
	if r.stats.started != 0 {
		t.Fatalf("started = %d, want 0", r.stats.started)
	}
	if r.stats.waiting != 0 {
		t.Fatalf("waiting = %d, want 0", r.stats.waiting)
	}
	// The author-allowlist skip is permanent, so the issue body gets a visible
	// managed block explaining why nothing happened.
	body := f.issues[1].Body
	if !strings.Contains(body, "<!-- "+authorSkipMarker+" -->") ||
		!strings.Contains(body, "not in this loop's configured `usernames` allowlist") ||
		!strings.Contains(body, "stranger") {
		t.Fatalf("issue body missing author-skip block: %q", body)
	}
	// A second tick must be idempotent: the block is refreshed in place, not
	// duplicated.
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run (2nd): %v", err)
	}
	if got := strings.Count(f.issues[1].Body, "<!-- "+authorSkipMarker+" -->"); got != 1 {
		t.Fatalf("author-skip block appears %d times, want 1", got)
	}
}

// A trusted automation account (e.g. forgejo-actions) listed under
// botUsernames is treated like a human in usernames: an input issue it
// authors is picked up the normal way. Issue #297.
func TestRunStartsAgentForBotAuthor(t *testing.T) {
	f := newFake()
	f.add(1, "forgejo-actions", "open", "loop/plan")
	r := newRunner(t, f, stub(t, "sleep 0.5\ntrue"))
	r.Repo.Config.BotUsernames = []string{"forgejo-actions"}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	got := labelsOf(f, 1)
	if !contains(got, "loop/plan-in-process") || contains(got, "loop/plan") {
		t.Fatalf("labels after start = %v", got)
	}
	info, held, err := lock.Read(r.lockPath(1))
	if live := held && lock.Live(info); err != nil || !live {
		t.Fatalf("lock live = (%v, %v)", live, err)
	}
}

// A forge CI account that is NOT in botUsernames is still rejected, with the
// same observable signal (skipped counter + annotated body) as any other
// disallowed author. Issue #297.
func TestRunSkipsBotAuthorWhenNotConfigured(t *testing.T) {
	f := newFake()
	f.add(1, "forgejo-actions", "open", "loop/plan")
	r := newRunner(t, f, stub(t, "sleep 0.5"))

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := labelsOf(f, 1); !contains(got, "loop/plan") || contains(got, "loop/plan-in-process") {
		t.Fatalf("unconfigured bot author should not be started: %v", got)
	}
	if r.stats.skipped != 1 {
		t.Fatalf("skipped = %d, want 1", r.stats.skipped)
	}
	if r.stats.started != 0 {
		t.Fatalf("started = %d, want 0", r.stats.started)
	}
	body := f.issues[1].Body
	if !strings.Contains(body, "<!-- "+authorSkipMarker+" -->") ||
		!strings.Contains(body, "botUsernames") ||
		!strings.Contains(body, "forgejo-actions") {
		t.Fatalf("issue body missing bot-aware skip block: %q", body)
	}
}

// When the loop has no working forge webhook (WebhookOK=false), every input
// issue start() touches gets a managed warning block explaining that it was
// discovered by the periodic safety-net tick — and the warning carries the
// configured reason so the operator knows what to fix. The skip-path (an
// author outside the allowlist) is used so the agent never starts and other
// body writes (summary, timeline) cannot confound the assertions. Idempotent:
// a second tick replaces the block in place rather than appending a duplicate.
// Issue #540.
func TestRunAnnotatesWebhookMissing(t *testing.T) {
	f := newFake()
	f.add(1, "stranger", "open", "loop/plan")
	r := newRunner(t, f, stub(t, "sleep 0.5"))
	r.WebhookOK = false
	r.WebhookReason = "AGENTLOOP_WEBHOOK_SECRET unset on the daemon"

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	body := f.issues[1].Body
	if !strings.Contains(body, "<!-- "+webhookMissingMarker+" -->") ||
		!strings.Contains(body, "running without a webhook") ||
		!strings.Contains(body, "AGENTLOOP_WEBHOOK_SECRET unset on the daemon") {
		t.Fatalf("issue body missing webhook-missing block: %q", body)
	}
	// The webhook warning sits above the existing author-skip block so both
	// fit on the body without trampling each other.
	if !strings.Contains(body, "<!-- "+authorSkipMarker+" -->") {
		t.Fatalf("author-skip block was clobbered by webhook annotation: %q", body)
	}

	// A second tick must be idempotent: the warning block is refreshed in
	// place, not duplicated, and the existing-body-comparison short-circuits
	// the forge write.
	before := f.bodyUpdates[1]
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run (2nd): %v", err)
	}
	if got := strings.Count(f.issues[1].Body, "<!-- "+webhookMissingMarker+" -->"); got != 1 {
		t.Fatalf("webhook-missing block appears %d times, want 1", got)
	}
	if got := f.bodyUpdates[1]; got != before {
		t.Fatalf("UpdateIssueBody called %d extra times on second tick, want 0 (idempotent)", got-before)
	}
}

// Once the webhook is wired (WebhookOK=true), a previously-annotated body
// is healed: the managed block is stripped on the next tick the loop sees the
// input issue. Issue #540.
func TestRunStripsWebhookMissingWhenHealed(t *testing.T) {
	f := newFake()
	f.add(1, "stranger", "open", "loop/plan")
	// Seed the body with a stale warning block, as if a previous tick wrote it
	// before the operator fixed the webhook config.
	f.issues[1].Body = "feature\n\n<!-- " + webhookMissingMarker + " -->\nstale warning\n<!-- /" + webhookMissingMarker + " -->\n"
	r := newRunner(t, f, stub(t, "sleep 0.5"))
	r.WebhookOK = true

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	body := f.issues[1].Body
	if strings.Contains(body, "<!-- "+webhookMissingMarker+" -->") {
		t.Fatalf("webhook-missing block should be stripped after heal: %q", body)
	}
}

// With WebhookOK=true and no stale block on the body, the heal path is a
// no-op: the body is left untouched (apart from unrelated annotations the
// skip path adds). The author-skip path is used to isolate this from the
// agent-run body writes. Issue #540.
func TestRunSkipsWebhookMissingWriteWhenAlreadyClean(t *testing.T) {
	f := newFake()
	f.add(1, "stranger", "open", "loop/plan")
	r := newRunner(t, f, stub(t, "sleep 0.5"))
	r.WebhookOK = true

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if strings.Contains(f.issues[1].Body, "<!-- "+webhookMissingMarker+" -->") {
		t.Fatalf("body should not gain a webhook-missing block when webhook is OK: %q", f.issues[1].Body)
	}
}

func TestRunRespectsConcurrency(t *testing.T) {
	f := newFake()
	// One issue already in-process (fills concurrency 1), one waiting.
	f.add(1, "guettli", "open", "loop/plan-in-process")
	f.add(2, "guettli", "open", "loop/plan")
	// Make #1 look like it has a live agent so finish() leaves it in place.
	self := selfLock()
	r := newRunner(t, f, stub(t, "sleep 0.5"))
	if err := lock.Write(r.lockPath(1), self); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := labelsOf(f, 2); !contains(got, "loop/plan") {
		t.Fatalf("issue 2 should not start while concurrency is full: %v", got)
	}
}

// TestRunPreDispatchFailureHoldsNoSlot verifies that an issue whose start fails
// before it leaves the input label does not use the Concurrency=1 slot, so the
// next queued issue still starts. Before the fix one broken issue (a prek.toml
// repo on an image without prek) stalled the whole konmon loop (issue #1576).
func TestRunPreDispatchFailureHoldsNoSlot(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan")
	f.add(2, "guettli", "open", "loop/plan")
	r := newRunner(t, f, stub(t, "sleep 0.5\ntrue"))
	// A non-git, non-empty clone dir makes SeedFromCache fail for #1 only.
	if err := os.MkdirAll(r.cloneDir(1), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(r.cloneDir(1), "junk"), nil, 0o644); err != nil {
		t.Fatal(err)
	}

	err := r.Run(context.Background())
	if err == nil || !strings.Contains(err.Error(), "issue 1:") {
		t.Fatalf("Run should report issue 1's start failure, got %v", err)
	}
	if got := labelsOf(f, 1); !contains(got, "loop/plan") {
		t.Fatalf("issue 1 should stay queued at the input label: %v", got)
	}
	if got := labelsOf(f, 2); !contains(got, "loop/plan-in-process") {
		t.Fatalf("issue 2 should start despite issue 1 failing before dispatch: %v", got)
	}
}

// TestRunUrgentBypassesConcurrency verifies that an Urgent-labelled input issue
// starts even when the prompt's Concurrency cap is already full (issue #330).
func TestRunUrgentBypassesConcurrency(t *testing.T) {
	f := newFake()
	// Issue #1 is already in-process with a live lock and fills the
	// Concurrency=1 budget; issue #2 carries Urgent and must still start.
	f.add(1, "guettli", "open", "loop/plan-in-process")
	f.add(2, "guettli", "open", "loop/plan", UrgentLabel)
	self := selfLock()
	r := newRunner(t, f, stub(t, "sleep 0.5\ntrue"))
	if err := lock.Write(r.lockPath(1), self); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := labelsOf(f, 2); !contains(got, "loop/plan-in-process") {
		t.Fatalf("urgent issue 2 should start despite concurrency cap: %v", got)
	}
}

// TestRunUrgentBypassesConcurrencyNonUrgentStillCapped verifies that when an
// Urgent issue starts and consumes a slot, a non-urgent issue queued behind it
// still respects the Concurrency cap (issue #330).
func TestRunUrgentBypassesConcurrencyNonUrgentStillCapped(t *testing.T) {
	f := newFake()
	// Concurrency=1, no agent active yet. The urgent issue starts; the
	// non-urgent must remain queued because the slot is now full.
	f.add(1, "guettli", "open", "loop/plan", UrgentLabel)
	f.add(2, "guettli", "open", "loop/plan")
	r := newRunner(t, f, stub(t, "sleep 0.5\ntrue"))

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := labelsOf(f, 1); !contains(got, "loop/plan-in-process") {
		t.Fatalf("urgent issue 1 should start: %v", got)
	}
	if got := labelsOf(f, 2); !contains(got, "loop/plan") {
		t.Fatalf("non-urgent issue 2 should not start while cap is full: %v", got)
	}
}

// TestRunMultipleUrgentsAllStart verifies that multiple Urgent issues all start
// in the same tick even when Concurrency is 1 (issue #330).
func TestRunMultipleUrgentsAllStart(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan", UrgentLabel)
	f.add(2, "guettli", "open", "loop/plan", UrgentLabel)
	r := newRunner(t, f, stub(t, "sleep 0.5\ntrue"))

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	for _, n := range []int{1, 2} {
		if got := labelsOf(f, n); !contains(got, "loop/plan-in-process") {
			t.Fatalf("urgent issue %d should have started: %v", n, got)
		}
	}
}

func TestRunRespectsConcurrencyExcludesClosedAndSupervisor(t *testing.T) {
	f := newFake()
	// Issue #1 is closed but has loop/plan-in-process.
	f.add(1, "guettli", "closed", "loop/plan-in-process")
	// Issue #2 has SupervisorLabel and loop/plan-in-process.
	f.add(2, "guettli", "open", "loop/plan-in-process", SupervisorLabel)
	// Issue #3 is open and waiting to start.
	f.add(3, "guettli", "open", "loop/plan")

	r := newRunner(t, f, stub(t, "sleep 0.5"))

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	// Issue #3 should have started (meaning loop/plan-in-process label added)
	// because the closed and supervisor-labeled issues are ignored for concurrency.
	if got := labelsOf(f, 3); !contains(got, "loop/plan-in-process") {
		t.Fatalf("issue 3 should start since closed/escalated issues do not consume concurrency: %v", got)
	}
}

func TestRunFinishesSuccessfully(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, "")

	// Stale lock + a successful run output.
	if err := lock.Write(r.lockPath(1), lock.Info{PID: 4000000, Match: "node"}); err != nil {
		t.Fatal(err)
	}
	runDir, err := r.store(1).CreateRun(now())
	if err != nil {
		t.Fatal(err)
	}
	out := `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"All done"}}}}
{"jsonrpc":"2.0","id":"1","result":{"stopReason":"end_turn"}}
`
	if err := os.WriteFile(filepath.Join(runDir, agent.OutputFile), []byte(out), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := labelsOf(f, 1); !contains(got, "loop/plan-done") || contains(got, "loop/plan-in-process") {
		t.Fatalf("labels after finish = %v", got)
	}
	if len(f.comments[1]) != 1 || f.comments[1][0] != "All done\n\n<sub>agentloop · agent: claude</sub>" {
		t.Fatalf("comment = %v", f.comments[1])
	}
	if _, ok, _ := lock.Read(r.lockPath(1)); ok {
		t.Fatal("lock should be released after finish")
	}
}

// TestRunSuccessCapturesWorkerDiagnostics: a successful run must land the
// worker Pod log and Events sidecars in the run directory alongside the usual
// output.json, so the Web UI's logs view has something to render even when the
// run did not fail (issue #777). Regression guard for the "diagnostics only on
// failure paths" behaviour that used to make pod logs invisible for happy-path
// runs.
func TestRunSuccessCapturesWorkerDiagnostics(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, "")
	r.Dispatcher = &infraTestDispatcher{
		diag: agent.WorkerDiagnostics{
			PodName:       "worker-1",
			ContainerName: "worker",
			PodLog:        []byte("agent: everything went fine\n"),
			Events:        []string{"2026-01-02T03:04:05Z  Normal  Created  Container created"},
		},
	}

	if err := lock.Write(r.lockPath(1), lock.Info{PID: 4000000, Match: "worker-job"}); err != nil {
		t.Fatal(err)
	}
	runDir, err := r.store(1).CreateRun(now())
	if err != nil {
		t.Fatal(err)
	}
	out := `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"All done"}}}}
{"jsonrpc":"2.0","id":"1","result":{"stopReason":"end_turn"}}
`
	if err := os.WriteFile(filepath.Join(runDir, agent.OutputFile), []byte(out), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := labelsOf(f, 1); !contains(got, "loop/plan-done") {
		t.Fatalf("labels after finish = %v, want loop/plan-done", got)
	}
	logBody, err := os.ReadFile(filepath.Join(runDir, WorkerPodLogFile))
	if err != nil {
		t.Fatalf("read worker-pod.log after successful run: %v", err)
	}
	if !strings.Contains(string(logBody), "everything went fine") {
		t.Errorf("worker-pod.log missing captured log on success: %s", logBody)
	}
	eventsBody, err := os.ReadFile(filepath.Join(runDir, WorkerPodEventsFile))
	if err != nil {
		t.Fatalf("read worker-pod-events.txt after successful run: %v", err)
	}
	if !strings.Contains(string(eventsBody), "Container created") {
		t.Errorf("worker-pod-events.txt missing captured event on success: %s", eventsBody)
	}
}

// TestRunFinishesWithRoute verifies that an agent emitting a loop-route marker
// makes finishOne move the issue to the routed target instead of OutputLabel.
func TestRunFinishesWithRoute(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	// The downstream code prompt's start will launch the agent; use a stub so
	// real acpx is not invoked when it happens to be on PATH.
	r := newRunner(t, f, stub(t, "sleep 0.5\ntrue"))
	// Add a "code" prompt so loop/code is a valid route target.
	codeP := &config.Prompt{
		Name:           "code",
		InputLabel:     "loop/code",
		InProcessLabel: "loop/code-in-process",
		OutputLabel:    "loop/code-done",
		OpenOnly:       true,
		Concurrency:    1,
		Body:           "code it",
	}
	planP := planPrompt()
	planP.Routes = map[string]string{"code-ready": "loop/code"}
	r.Repo.Prompts = []*config.Prompt{planP, codeP}

	if err := lock.Write(r.lockPath(1), lock.Info{PID: 4000000, Match: "node"}); err != nil {
		t.Fatal(err)
	}
	runDir, err := r.store(1).CreateRun(now())
	if err != nil {
		t.Fatal(err)
	}
	out := `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"Plan looks small enough.\n\n<!-- loop-route: code-ready -->"}}}}
{"jsonrpc":"2.0","id":"1","result":{"stopReason":"end_turn"}}
`
	if err := os.WriteFile(filepath.Join(runDir, agent.OutputFile), []byte(out), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	got := labelsOf(f, 1)
	// The route moves the issue into loop/code. The code prompt's start() may
	// then pick it up within the same tick (loop/code -> loop/code-in-process)
	// — either is a valid post-route state, but it must not be plan-done or
	// still plan-in-process.
	if !contains(got, "loop/code") && !contains(got, "loop/code-in-process") {
		t.Fatalf("routed labels = %v, want loop/code or loop/code-in-process", got)
	}
	if contains(got, "loop/plan-done") || contains(got, "loop/plan-in-process") {
		t.Fatalf("routed labels = %v, should not retain plan-* labels", got)
	}
	if len(f.comments[1]) == 0 || f.comments[1][0] != "Plan looks small enough.\n\n<sub>agentloop · agent: claude</sub>" {
		t.Fatalf("comment = %v; marker should be stripped", f.comments[1])
	}
}

// TestRunFinishesWithUnknownRouteFails verifies that an agent emitting a route
// token the prompt does not declare is treated as a failure (NeedSupervisor),
// not silently demoted to the default OutputLabel.
func TestRunFinishesWithUnknownRouteFails(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, "")
	// planPrompt has no Routes at all, so any non-empty route is "unknown".

	if err := lock.Write(r.lockPath(1), lock.Info{PID: 4000000, Match: "node"}); err != nil {
		t.Fatal(err)
	}
	runDir, err := r.store(1).CreateRun(now())
	if err != nil {
		t.Fatal(err)
	}
	out := `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"Done.\n\n<!-- loop-route: unknown-token -->"}}}}
{"jsonrpc":"2.0","id":"1","result":{"stopReason":"end_turn"}}
`
	if err := os.WriteFile(filepath.Join(runDir, agent.OutputFile), []byte(out), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	got := labelsOf(f, 1)
	if !contains(got, SupervisorLabel) || contains(got, "loop/plan-done") {
		t.Fatalf("unknown-route issue should be NeedSupervisor: %v", got)
	}
	// The *-in-process label is reverted to the matching InputLabel so a
	// supervisor clearing NeedSupervisor auto-resumes the issue on the next
	// tick with no manual relabel (issue #662).
	if !contains(got, "loop/plan") || contains(got, "loop/plan-in-process") {
		t.Fatalf("escalation should revert loop/plan-in-process to loop/plan: %v", got)
	}
}

// triagePrompt mirrors the built-in triage prompt: two routes close the issue
// (RouteClose), one hands it to the planner and one parks it under `later`.
func triagePrompt() *config.Prompt {
	return &config.Prompt{
		Name:            "triage",
		InputLabel:      "loop/triage",
		InProcessLabel:  "loop/triage-in-process",
		OutputLabel:     "loop/triage-done",
		OpenOnly:        true,
		Concurrency:     3,
		Timeout:         config.DefaultTimeout,
		MaxRestarts:     config.DefaultMaxRestarts,
		MaxInfraRetries: config.DefaultMaxInfraRetries,
		MaxTimeouts:     config.DefaultMaxTimeouts,
		MaxOOMRetries:   config.DefaultMaxOOMRetries,
		Routes: map[string]string{
			"close-done":      config.RouteClose,
			"close-duplicate": config.RouteClose,
			"queue":           "loop/plan",
			"backlog":         "later",
		},
		Body: "triage it",
	}
}

// runTriageWith stages a dead-lock + run output for issue 1 (carrying
// loop/triage-in-process) whose final agent message is text, drives one tick,
// and returns the fake so callers can assert the terminal state.
func runTriageWith(t *testing.T, text string) (*fakeTracker, *Runner) {
	t.Helper()
	f := newFake()
	f.add(1, "guettli", "open", "loop/triage-in-process")
	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{triagePrompt()}
	if err := lock.Write(r.lockPath(1), lock.Info{PID: 4000000, Match: "node"}); err != nil {
		t.Fatal(err)
	}
	runDir, err := r.store(1).CreateRun(now())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(runDir, agent.OutputFile), []byte(successOutput(text)), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	return f, r
}

// A triage run that routes to close closes the issue AND posts the reason as a
// comment first, so the closed issue records why. The loop/* label is stripped
// (a closed issue must not keep loop/triage-in-process).
func TestTriageCloseRouteClosesIssue(t *testing.T) {
	f, _ := runTriageWith(t, "Already implemented in status.go:42.\\n\\n<!-- loop-route: close-done -->")
	if len(f.closed) != 1 || f.closed[0] != 1 {
		t.Fatalf("close-done route should call CloseIssue(1) exactly once; closed=%v", f.closed)
	}
	if got := f.issues[1].State; got != "closed" {
		t.Fatalf("issue state = %q, want closed", got)
	}
	if len(f.comments[1]) == 0 || !strings.Contains(f.comments[1][0], "Already implemented in status.go:42.") {
		t.Fatalf("close route must post the reason comment before closing; comments=%v", f.comments[1])
	}
	for _, l := range labelsOf(f, 1) {
		if strings.HasPrefix(l, config.LabelNamespace) {
			t.Fatalf("closed triaged issue should carry no loop/* label, got %v", labelsOf(f, 1))
		}
	}
}

// A triage run that routes to queue hands the issue to the planner
// (loop/plan), still comments, and does NOT close it.
func TestTriageQueueRouteSetsPlanLabel(t *testing.T) {
	f, _ := runTriageWith(t, "Actionable, planning it.\\n\\n<!-- loop-route: queue -->")
	if f.issues[1].State == "closed" {
		t.Fatalf("queue route must not close the issue; closed=%v", f.closed)
	}
	got := labelsOf(f, 1)
	if !contains(got, "loop/plan") || contains(got, "loop/triage-in-process") {
		t.Fatalf("queue route should move loop/triage-in-process -> loop/plan, got %v", got)
	}
	if len(f.comments[1]) == 0 {
		t.Fatalf("queue route must still leave a comment")
	}
}

// A triage run that routes to backlog parks the issue under the plain `later`
// label with no loop/* state, and does not close it.
func TestTriageBacklogRouteParksLater(t *testing.T) {
	f, _ := runTriageWith(t, "Valid but not now.\\n\\n<!-- loop-route: backlog -->")
	if f.issues[1].State == "closed" {
		t.Fatalf("backlog route must not close the issue; closed=%v", f.closed)
	}
	got := labelsOf(f, 1)
	if !contains(got, "later") {
		t.Fatalf("backlog route should add `later`, got %v", got)
	}
	for _, l := range got {
		if strings.HasPrefix(l, config.LabelNamespace) {
			t.Fatalf("parked issue should carry no loop/* label, got %v", got)
		}
	}
}

// A triage run (a prompt that can close) whose final message is EMPTY — the
// agent emitted tokens (so the run is a success) but its whole final message
// was the route marker, leaving no comment text — is rejected: an unexplained
// triage decision must never be applied, least of all a silent close. It
// escalates to NeedSupervisor instead of closing. The usage_update gives the
// run a non-zero output-token count so Result.Success is true and this
// genuinely exercises the empty-text guard (not the empty-and-no-tokens
// not-a-success path).
func TestTriageEmptyTextEscalates(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/triage-in-process")
	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{triagePrompt()}
	if err := lock.Write(r.lockPath(1), lock.Info{PID: 4000000, Match: "node"}); err != nil {
		t.Fatal(err)
	}
	runDir, err := r.store(1).CreateRun(now())
	if err != nil {
		t.Fatal(err)
	}
	out := `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"usage_update","used":100,"size":200000,"_meta":{"usage":{"inputTokens":1000,"outputTokens":50}}}}}` + "\n" +
		successOutput("<!-- loop-route: close-done -->")
	if err := os.WriteFile(filepath.Join(runDir, agent.OutputFile), []byte(out), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if f.issues[1].State == "closed" {
		t.Fatalf("empty-message triage must not close the issue; closed=%v", f.closed)
	}
	got := labelsOf(f, 1)
	if !contains(got, SupervisorLabel) {
		t.Fatalf("empty-message triage should escalate to NeedSupervisor, got %v", got)
	}
}

func TestRunFailureGoesToSupervisor(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, "")

	if err := lock.Write(r.lockPath(1), lock.Info{PID: 4000000, Match: "node"}); err != nil {
		t.Fatal(err)
	}
	runDir, err := r.store(1).CreateRun(now())
	if err != nil {
		t.Fatal(err)
	}
	out := `{"jsonrpc":"2.0","id":"1","error":{"code":-32000,"message":"boom"}}` + "\n"
	if err := os.WriteFile(filepath.Join(runDir, agent.OutputFile), []byte(out), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	got := labelsOf(f, 1)
	if !contains(got, SupervisorLabel) {
		t.Fatalf("failed issue should be NeedSupervisor: %v", got)
	}
	// The *-in-process label is reverted to the matching InputLabel so a
	// supervisor clearing NeedSupervisor auto-resumes the issue on the next
	// tick with no manual relabel (issue #662).
	if !contains(got, "loop/plan") || contains(got, "loop/plan-in-process") {
		t.Fatalf("escalation should revert loop/plan-in-process to loop/plan: %v", got)
	}
}

// TestRunRateLimitDoesNotEscalate is the issue #126 regression test: a
// quota error whose JSON-RPC payload does NOT carry error.data.errorKind
// (older acpx, bare-API code paths) must still be recognised by the
// message text and park the loop in cooldown instead of escalating the
// issue to NeedSupervisor.
func TestRunRateLimitDoesNotEscalate(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, "")

	if err := lock.Write(r.lockPath(1), lock.Info{PID: 4000000, Match: "node"}); err != nil {
		t.Fatal(err)
	}
	runDir, err := r.store(1).CreateRun(now())
	if err != nil {
		t.Fatal(err)
	}
	// Error message exactly as reported in issue #126, with no error.data
	// (so res.ErrorKind is empty — the old code path that escalated).
	out := `{"jsonrpc":"2.0","id":"1","error":{"code":-32603,"message":"Internal error: You've hit your limit · resets 9am (UTC)"}}` + "\n"
	if err := os.WriteFile(filepath.Join(runDir, agent.OutputFile), []byte(out), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	got := labelsOf(f, 1)
	if contains(got, SupervisorLabel) {
		t.Fatalf("rate-limit error must not escalate to NeedSupervisor, labels = %v", got)
	}
	// The issue is dropped back to InputLabel so the next tick (post-cooldown)
	// picks it up again.
	if !contains(got, "loop/plan") {
		t.Fatalf("rate-limited issue should be returned to InputLabel, labels = %v", got)
	}
	// Loop-wide cooldown is set so start() pauses the whole loop until reset.
	until, err := r.getCooldown()
	if err != nil {
		t.Fatalf("getCooldown: %v", err)
	}
	if until.IsZero() {
		t.Fatal("cooldown was not set")
	}
	if !until.After(now()) {
		t.Fatalf("cooldown %v must be in the future relative to %v", until, now())
	}
	// The pause is surfaced by the wait-state chip in the body, not by a
	// comment (#916). The critical invariant here is still that a genuine
	// failure comment is not posted — the pause is not a "failure".
	if len(f.comments[1]) != 0 {
		t.Fatalf("rate-limit park must not post any comment (#916), got %v", f.comments[1])
	}
	if !strings.Contains(f.issues[1].Body, "🚦 paused — Anthropic quota resumes at "+until.UTC().Format(time.RFC3339)) {
		t.Errorf("wait-state chip missing rate-limit note for until=%s, body=\n%s", until.UTC().Format(time.RFC3339), f.issues[1].Body)
	}
}

// crashedOutput is acpx's stream signature when its process died mid-run:
// some JSON-RPC traffic, no terminal session/prompt result and no error.
const crashedOutput = `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"working"}}}}
{"jsonrpc":"2.0","id":"req-1","resul`

// TestRunRestartsCrashedAgent: a crashed run (truncated JSON, no terminal
// result) is relaunched against the same acpx session — the lock is rewritten
// with the new PID, the InProcessLabel stays, the restart counter is bumped
// and a short comment names the restart.
func TestRunRestartsCrashedAgent(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, stub(t, "sleep 0.5\ntrue"))

	// The clone survives a mid-run crash (cleanup runs only on terminal
	// transition), so the restart can dispatch a new acpx run there.
	if err := os.MkdirAll(r.cloneDir(1), 0o755); err != nil {
		t.Fatal(err)
	}
	// Stale lock + crashed output + persisted session = restart candidate.
	if err := lock.Write(r.lockPath(1), lock.Info{PID: 4000000, Match: "stale"}); err != nil {
		t.Fatal(err)
	}
	runDir, err := r.store(1).CreateRun(now().Add(-time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(runDir, agent.OutputFile), []byte(crashedOutput), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := r.store(1).Set(promptKey, "plan"); err != nil {
		t.Fatal(err)
	}
	if err := r.store(1).Set(sessionKey, "agentloop-r-issue-1"); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	got := labelsOf(f, 1)
	if !contains(got, "loop/plan-in-process") || contains(got, SupervisorLabel) {
		t.Fatalf("crashed-with-session should restart, labels = %v", got)
	}
	// Lock was overwritten with a new PID.
	info, ok, err := lock.Read(r.lockPath(1))
	if err != nil || !ok {
		t.Fatalf("lock should be present after restart: ok=%v err=%v", ok, err)
	}
	if info.PID == 4000000 {
		t.Fatalf("lock PID should be replaced with the relaunched agent's PID, got %d", info.PID)
	}
	// Restart counter bumped to 1.
	if v, ok, _ := r.store(1).Get(restartsKey); !ok || v != "1" {
		t.Fatalf("restarts counter = (%q, %v), want (\"1\", true)", v, ok)
	}
	// The transient restart note is coalesced into the run-status ledger, not
	// posted as a fresh comment per failure (issue #1177).
	rs := latestRunStatus(t, r, 1)
	if rs == "" || !strings.Contains(rs, "restart 1/") {
		t.Fatalf("expected a restart-N/CAP run-status note, got %q", rs)
	}
	// The restart note names the root cause under a "Reason:" heading so
	// the operator can see why the run did not complete (issue #460). A
	// truncated stream has no error message and no stop reason, so failNote
	// falls back to the "no result was produced" wording.
	if !strings.Contains(rs, "Reason:") ||
		!strings.Contains(rs, "no result was produced") {
		t.Fatalf("restart note must include the failure reason, got %q", rs)
	}
	// The restart note carries deep-links to both the run that crashed and
	// the fresh run agentloop launched to recover (issue #587).
	prevRun := filepath.Base(runDir)
	if !strings.Contains(rs, "[old run]") ||
		!strings.Contains(rs, "/runs/"+prevRun+")") {
		t.Fatalf("restart note must link the crashed run %q, got %q", prevRun, rs)
	}
	newRun, ok, _ := r.store(1).LatestRunDir()
	if !ok {
		t.Fatal("expected a fresh run dir after restart")
	}
	if !strings.Contains(rs, "[new run]") ||
		!strings.Contains(rs, "/runs/"+filepath.Base(newRun)+")") {
		t.Fatalf("restart note must link the fresh run %q, got %q", filepath.Base(newRun), rs)
	}
}

// TestRunCrashedWithoutSessionFails: a legacy lock (no session meta) cannot
// be resumed by acpx, so a crashed run falls through to NeedSupervisor.
func TestRunCrashedWithoutSessionFails(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, "")

	if err := lock.Write(r.lockPath(1), lock.Info{PID: 4000000, Match: "stale"}); err != nil {
		t.Fatal(err)
	}
	runDir, err := r.store(1).CreateRun(now())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(runDir, agent.OutputFile), []byte(crashedOutput), 0o644); err != nil {
		t.Fatal(err)
	}
	// Deliberately do not set sessionKey: legacy lock.

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := labelsOf(f, 1); !contains(got, SupervisorLabel) {
		t.Fatalf("legacy crashed run should escalate, labels = %v", got)
	}
	if len(f.comments[1]) == 0 || !strings.Contains(f.comments[1][0], "legacy run") {
		t.Fatalf("expected a legacy-run escalation comment, got %v", f.comments[1])
	}
}

// TestRunCrashedAtRestartCap: a crashed run whose restart counter already
// hit the prompt's cap falls through to NeedSupervisor.
func TestRunCrashedAtRestartCap(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, stub(t, "sleep 0.5\ntrue"))
	r.Repo.Prompts[0].MaxRestarts = 2

	if err := lock.Write(r.lockPath(1), lock.Info{PID: 4000000, Match: "stale"}); err != nil {
		t.Fatal(err)
	}
	runDir, err := r.store(1).CreateRun(now())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(runDir, agent.OutputFile), []byte(crashedOutput), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := r.store(1).Set(sessionKey, "agentloop-r-issue-1"); err != nil {
		t.Fatal(err)
	}
	if err := r.store(1).Set(restartsKey, "2"); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := labelsOf(f, 1); !contains(got, SupervisorLabel) {
		t.Fatalf("at-cap crashed run should escalate, labels = %v", got)
	}
	if len(f.comments[1]) == 0 || !strings.Contains(f.comments[1][0], "restart cap reached") {
		t.Fatalf("expected restart-cap comment, got %v", f.comments[1])
	}
	// The escalation comment must deep-link the failing run so a reader can
	// open the per-run Web UI page to see the worker Pod log / Events
	// (issue #671). fail() now emits this link with its own
	// "View detailed output in AgentLoop UI" wording (issue #703).
	if !strings.Contains(f.comments[1][0], "[View detailed output in AgentLoop UI](") ||
		!strings.Contains(f.comments[1][0], "/runs/") {
		t.Errorf("restart-cap comment missing per-run UI link, got %q", f.comments[1][0])
	}
}

// TestRunCrashedMaxRestartsZeroDisabled: prompts with maxRestarts=0 never
// restart, even though a session key is present.
func TestRunCrashedMaxRestartsZeroDisabled(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, "")
	r.Repo.Prompts[0].MaxRestarts = 0

	if err := lock.Write(r.lockPath(1), lock.Info{PID: 4000000, Match: "stale"}); err != nil {
		t.Fatal(err)
	}
	runDir, err := r.store(1).CreateRun(now())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(runDir, agent.OutputFile), []byte(crashedOutput), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := r.store(1).Set(sessionKey, "agentloop-r-issue-1"); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := labelsOf(f, 1); !contains(got, SupervisorLabel) {
		t.Fatalf("maxRestarts=0 should escalate immediately, labels = %v", got)
	}
	if len(f.comments[1]) == 0 || !strings.Contains(f.comments[1][0], "restart is disabled") {
		t.Fatalf("expected restart-disabled comment, got %v", f.comments[1])
	}
}

// TestRunRetriesMissingOutput: a run that left no output.json (the worker
// process died before writing any result) is a transient infra failure and is
// relaunched against the same acpx session rather than escalated.
func TestRunRetriesMissingOutput(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, stub(t, "sleep 0.5\ntrue"))

	if err := os.MkdirAll(r.cloneDir(1), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := lock.Write(r.lockPath(1), lock.Info{PID: 4000000, Match: "stale"}); err != nil {
		t.Fatal(err)
	}
	// CreateRun but deliberately write no output.json: ReadResult will fail.
	if _, err := r.store(1).CreateRun(now().Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := r.store(1).Set(promptKey, "plan"); err != nil {
		t.Fatal(err)
	}
	if err := r.store(1).Set(sessionKey, "agentloop-r-issue-1"); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	got := labelsOf(f, 1)
	if !contains(got, "loop/plan-in-process") || contains(got, SupervisorLabel) {
		t.Fatalf("missing-output run with a session should restart, labels = %v", got)
	}
	if v, ok, _ := r.store(1).Get(restartsKey); !ok || v != "1" {
		t.Fatalf("restarts counter = (%q, %v), want (\"1\", true)", v, ok)
	}
	// The restart note names the root cause: a missing output.json reads
	// as "could not read the agent output" (issue #460). Coalesced into the
	// run-status ledger (issue #1177), not a per-failure comment.
	rs := latestRunStatus(t, r, 1)
	if rs == "" ||
		!strings.Contains(rs, "Reason:") ||
		!strings.Contains(rs, "could not read the agent output") {
		t.Fatalf("restart note must include the missing-output reason, got %q", rs)
	}
}

// TestRunRetriesTransientError: a run that failed with a transient API error
// (a stream idle timeout) is relaunched against the same acpx session rather
// than escalated — a fresh attempt usually succeeds.
func TestRunRetriesTransientError(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, stub(t, "sleep 0.5\ntrue"))

	if err := os.MkdirAll(r.cloneDir(1), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := lock.Write(r.lockPath(1), lock.Info{PID: 4000000, Match: "stale"}); err != nil {
		t.Fatal(err)
	}
	runDir, err := r.store(1).CreateRun(now().Add(-time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	out := `{"jsonrpc":"2.0","id":"1","error":{"code":-32000,"message":"Internal error: API Error: Stream idle timeout - partial response received"}}` + "\n"
	if err := os.WriteFile(filepath.Join(runDir, agent.OutputFile), []byte(out), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := r.store(1).Set(promptKey, "plan"); err != nil {
		t.Fatal(err)
	}
	if err := r.store(1).Set(sessionKey, "agentloop-r-issue-1"); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	got := labelsOf(f, 1)
	if !contains(got, "loop/plan-in-process") || contains(got, SupervisorLabel) {
		t.Fatalf("transient-error run with a session should restart, labels = %v", got)
	}
	if v, ok, _ := r.store(1).Get(restartsKey); !ok || v != "1" {
		t.Fatalf("restarts counter = (%q, %v), want (\"1\", true)", v, ok)
	}
	// The restart note names the root cause: the transient API error text
	// is surfaced under "Reason:" so the operator does not have to read
	// run-stats.json to find out why the run did not complete (issue #460).
	// Coalesced into the run-status ledger (issue #1177).
	rs := latestRunStatus(t, r, 1)
	if rs == "" ||
		!strings.Contains(rs, "Reason:") ||
		!strings.Contains(rs, "Stream idle timeout") {
		t.Fatalf("restart note must include the transient-error reason, got %q", rs)
	}
}

// TestRunMissingOutputWithoutSessionFails: a missing-output run with no
// session to resume cannot be retried and escalates to NeedSupervisor.
func TestRunMissingOutputWithoutSessionFails(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, "")

	if err := lock.Write(r.lockPath(1), lock.Info{PID: 4000000, Match: "stale"}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.store(1).CreateRun(now()); err != nil {
		t.Fatal(err)
	}
	// No sessionKey: legacy run, cannot resume.

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := labelsOf(f, 1); !contains(got, SupervisorLabel) {
		t.Fatalf("missing-output run without a session should escalate, labels = %v", got)
	}
	if len(f.comments[1]) == 0 || !strings.Contains(f.comments[1][0], "could not read the agent output") {
		t.Fatalf("expected a missing-output escalation comment, got %v", f.comments[1])
	}
}

// TestRunFailureNotRestartedOnErrorMessage: a clean failure (error.message
// set) is NOT a crash and must go straight to NeedSupervisor — relaunching
// would just hit the same error.
func TestRunFailureNotRestartedOnErrorMessage(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, "")

	if err := lock.Write(r.lockPath(1), lock.Info{PID: 4000000, Match: "stale"}); err != nil {
		t.Fatal(err)
	}
	runDir, err := r.store(1).CreateRun(now())
	if err != nil {
		t.Fatal(err)
	}
	out := `{"jsonrpc":"2.0","id":"1","error":{"code":-32000,"message":"boom"}}` + "\n"
	if err := os.WriteFile(filepath.Join(runDir, agent.OutputFile), []byte(out), 0o644); err != nil {
		t.Fatal(err)
	}
	// Session present, restarts under cap: only the non-crashed nature of the
	// failure must prevent the restart.
	if err := r.store(1).Set(sessionKey, "agentloop-r-issue-1"); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := labelsOf(f, 1); !contains(got, SupervisorLabel) {
		t.Fatalf("clean failure should escalate (not restart), labels = %v", got)
	}
	if v, _, _ := r.store(1).Get(restartsKey); v != "" {
		t.Fatalf("restarts counter must not be bumped for a clean failure, got %q", v)
	}
}

// TestRunRestartSyncsBranchFirst: the resume path calls SyncBranch with the
// issue's clone dir before launching the new acpx process, so the resumed
// agent sees commits that landed on the base branch while it was paused.
func TestRunRestartSyncsBranchFirst(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, stub(t, "sleep 0.5\ntrue"))

	var syncedDir string
	r.SyncBranch = func(_ context.Context, dir string) error {
		syncedDir = dir
		return nil
	}

	if err := os.MkdirAll(r.cloneDir(1), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := lock.Write(r.lockPath(1), lock.Info{PID: 4000000, Match: "stale"}); err != nil {
		t.Fatal(err)
	}
	runDir, err := r.store(1).CreateRun(now().Add(-time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(runDir, agent.OutputFile), []byte(crashedOutput), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := r.store(1).Set(sessionKey, "agentloop-r-issue-1"); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if syncedDir != r.cloneDir(1) {
		t.Fatalf("SyncBranch called with %q, want %q", syncedDir, r.cloneDir(1))
	}
	if got := labelsOf(f, 1); !contains(got, "loop/plan-in-process") || contains(got, SupervisorLabel) {
		t.Fatalf("restart with successful sync should stay in-process: %v", got)
	}
}

// TestRunRestartSyncFailureEscalates: when SyncBranch errors (typically a
// merge conflict on the agent's branch), the resume is abandoned and the
// issue is escalated to NeedSupervisor. The restart budget must not be
// charged because no acpx run was actually started.
func TestRunRestartSyncFailureEscalates(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, "")
	r.SyncBranch = func(context.Context, string) error {
		return fmt.Errorf("merge conflict")
	}

	if err := os.MkdirAll(r.cloneDir(1), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := lock.Write(r.lockPath(1), lock.Info{PID: 4000000, Match: "stale"}); err != nil {
		t.Fatal(err)
	}
	runDir, err := r.store(1).CreateRun(now())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(runDir, agent.OutputFile), []byte(crashedOutput), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := r.store(1).Set(sessionKey, "agentloop-r-issue-1"); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := labelsOf(f, 1); !contains(got, SupervisorLabel) {
		t.Fatalf("sync failure should escalate, labels = %v", got)
	}
	if len(f.comments[1]) == 0 || !strings.Contains(f.comments[1][0], "syncing the local branch failed") {
		t.Fatalf("expected a sync-failure escalation comment, got %v", f.comments[1])
	}
	if v, _, _ := r.store(1).Get(restartsKey); v != "" {
		t.Fatalf("restarts counter must not be bumped when sync fails before launch, got %q", v)
	}
}

func TestRunCrashWatchToSupervisor(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan")
	// The stub sleeps before crashing, and the window is widened past the
	// sleep. Without both, this test fails ~12% of the time on an idle
	// machine and ~20% under load — it is how a documentation-only PR was
	// blocked (issue #1416).
	//
	// watchStartup has two ways to conclude the agent is gone: it saw the
	// process alive and then not (the branch this test is named for), or it
	// never saw it alive and the window expired (the fallback for a process
	// that died before the first poll). With an instant `exit 1` the process
	// is visible at the first poll and dead ~2ms later, so which branch runs
	// is a coin flip — measured at roughly 60/40 across runs.
	//
	// The failure is a third outcome, and it is the poller that is late, not
	// the process: the stub has long since exited, but the loop's next poll
	// lands after the 40ms deadline (overshoots of 59-112ms were measured),
	// so the loop ends with seenLive already true. That skips the
	// !seenLive fallback, and watchStartup returns having done nothing —
	// leaving the issue in InProcessLabel and failing the assertion below.
	//
	// Sleeping 200ms means no plausible scheduling stall can span the whole
	// life of the process, so the live-then-dead branch is taken (439 of 440
	// observed calls) — which is also the branch this test means to cover.
	// The window has to outlast the sleep with room to spare: under 8x CPU
	// oversubscription a `sleep 0.2` stub took 1.19s of wall time before
	// being observed dead, so 1s would be marginal. 5s is defaultCrashWatch,
	// i.e. the production value, and the asymmetry favours it — too small a
	// window fails hard, too large only costs time in the rare case where
	// the exit is missed entirely.
	//
	// It is not free: this adds ~0.7s (Run drives ~4 dispatch cycles, so the
	// sleep is paid about four times), taking the test from a ~0.9s to a
	// ~1.6s median, and up to ~4.5s under load.
	r := newRunner(t, f, stub(t, "sleep 0.2\nexit 1"))
	r.CrashWatch = 5 * time.Second

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	got := labelsOf(f, 1)
	if !contains(got, SupervisorLabel) {
		t.Fatalf("early crash should go to NeedSupervisor: %v", got)
	}
}

// TestRunOneFailingIssueDoesNotBlockOthers verifies that a per-issue error in
// the finish path is collected (so Run returns non-nil) but does not prevent
// other issues from being processed.
func TestRunOneFailingIssueDoesNotBlockOthers(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	f.add(2, "guettli", "open", "loop/plan-in-process")
	// Posting the success comment for issue 1 fails; issue 2 must still finish.
	f.failComment[1] = true
	r := newRunner(t, f, "")

	for _, n := range []int{1, 2} {
		if err := lock.Write(r.lockPath(n), lock.Info{PID: 4000000, Match: "node"}); err != nil {
			t.Fatal(err)
		}
		runDir, err := r.store(n).CreateRun(now())
		if err != nil {
			t.Fatal(err)
		}
		out := `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"done ` + fmt.Sprint(n) + `"}}}}
{"jsonrpc":"2.0","id":"1","result":{"stopReason":"end_turn"}}
`
		if err := os.WriteFile(filepath.Join(runDir, agent.OutputFile), []byte(out), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// Run must report the failure...
	if err := r.Run(context.Background()); err == nil {
		t.Fatal("Run should return an error when an issue fails")
	}
	// ...but issue 2 must have been processed despite issue 1's failure.
	if got := labelsOf(f, 2); !contains(got, "loop/plan-done") {
		t.Fatalf("issue 2 should finish despite issue 1 failing: %v", got)
	}
}

// TestRunCleansCloneAfterFinish verifies that a successful finish removes the
// per-issue clone directory (to bound disk) while keeping the recent run dir.
func TestRunCleansCloneAfterFinish(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, "")

	// Pretend a clone exists for this issue.
	if err := os.MkdirAll(r.cloneDir(1), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := lock.Write(r.lockPath(1), lock.Info{PID: 4000000, Match: "node"}); err != nil {
		t.Fatal(err)
	}
	runDir, err := r.store(1).CreateRun(now())
	if err != nil {
		t.Fatal(err)
	}
	out := `{"jsonrpc":"2.0","id":"1","result":{"stopReason":"end_turn"}}` + "\n"
	if err := os.WriteFile(filepath.Join(runDir, agent.OutputFile), []byte(out), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if _, err := os.Stat(r.cloneDir(1)); !os.IsNotExist(err) {
		t.Fatalf("clone dir should be removed after finish (err=%v)", err)
	}
	// The just-finished run dir is recent, so it is kept.
	if _, ok, _ := r.store(1).LatestRunDir(); !ok {
		t.Fatal("recent run dir should be kept after cleanup")
	}
}

func reviewPrompt() *config.Prompt {
	return &config.Prompt{
		Name:           "review",
		InputLabel:     "loop/review",
		InProcessLabel: "loop/review-in-process",
		OutputLabel:    "loop/review-done",
		OpenOnly:       true,
		Concurrency:    1,
		Timeout:        config.DefaultTimeout,
		MaxRestarts:    config.DefaultMaxRestarts,
		Body:           "do the review",
	}
}

// TestRunQuarantinesMultipleLoopLabels verifies that an issue carrying more
// than one loop/* label is moved to NeedSupervisor (NeedSupervisor added, a
// comment posted) and is not otherwise processed. The loop/* labels are
// preserved so the supervisor sees the conflict the comment refers to
// (issue #119).
func TestRunQuarantinesMultipleLoopLabels(t *testing.T) {
	f := newFake()
	// Two different prompts' input labels at once.
	f.add(1, "guettli", "open", "loop/plan", "loop/review")
	// Input label + this loop's own in-process label.
	f.add(2, "guettli", "open", "loop/plan", "loop/plan-in-process")
	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{planPrompt(), reviewPrompt()}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	for _, n := range []int{1, 2} {
		got := labelsOf(f, n)
		if !contains(got, SupervisorLabel) {
			t.Fatalf("issue %d labels = %v, want NeedSupervisor", n, got)
		}
		if len(f.comments[n]) != 1 {
			t.Fatalf("issue %d comments = %v, want exactly one", n, f.comments[n])
		}
	}
	// Issue 1's genuinely-conflicting InputLabels (loop/plan + loop/review)
	// are preserved alongside NeedSupervisor so the supervisor sees the
	// conflict.
	got1 := labelsOf(f, 1)
	if !contains(got1, "loop/plan") || !contains(got1, "loop/review") {
		t.Fatalf("issue 1 should preserve both conflicting loop labels: %v", got1)
	}
	// Issue 2's conflict is InputLabel + its own *-in-process. escalationLabels
	// reverts the *-in-process to its matching InputLabel and dedupes, so the
	// final state is a single loop/* label + NeedSupervisor — the invariant
	// the fix in #662 restores.
	got2 := labelsOf(f, 2)
	if !contains(got2, "loop/plan") || contains(got2, "loop/plan-in-process") {
		t.Fatalf("issue 2 should collapse to a single loop/plan label: %v", got2)
	}
	// The issue-1 comment names both offending labels.
	c := f.comments[1][0]
	if !strings.Contains(c, "loop/plan") || !strings.Contains(c, "loop/review") {
		t.Fatalf("issue 1 comment should name both labels: %q", c)
	}
	// No lock and no run dir for a quarantined issue.
	if _, ok, _ := lock.Read(r.lockPath(1)); ok {
		t.Fatal("quarantined issue should have no lock")
	}
	if _, ok, _ := r.store(1).LatestRunDir(); ok {
		t.Fatal("quarantined issue should have no run dir")
	}

	// A second tick must not re-fire the quarantine (no new comment, no new
	// label edit). Without the SupervisorLabel guard in resolveMultiLoop the
	// preserved loop/* labels would re-trigger this path every tick.
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run (second): %v", err)
	}
	for _, n := range []int{1, 2} {
		if len(f.comments[n]) != 1 {
			t.Fatalf("issue %d should not get a duplicate quarantine comment on tick 2: %v", n, f.comments[n])
		}
	}
}

func codePrompt() *config.Prompt {
	return &config.Prompt{
		Name:           "code",
		InputLabel:     "loop/code",
		InProcessLabel: "loop/code-in-process",
		OutputLabel:    "loop/code-done",
		OpenOnly:       true,
		Concurrency:    1,
		Timeout:        config.DefaultTimeout,
		MaxRestarts:    config.DefaultMaxRestarts,
		Body:           "do the code",
	}
}

// TestRunAutoResolvesStaleOutputLabel verifies the "two loop/* labels"
// scenario from issue #36: an OutputLabel left behind when the human adds the
// next prompt's InputLabel is dropped silently, the live label is kept, and
// the issue is then picked up under that label in the same tick.
func TestRunAutoResolvesStaleOutputLabel(t *testing.T) {
	f := newFake()
	// loop/plan-done from a previous plan run + loop/code newly added by hand.
	f.add(1, "guettli", "open", "loop/plan-done", "loop/code")
	// loop/plan-done + loop/code-in-process: an agent is mid-run for code,
	// plan-done is stale. Drop plan-done, keep the in-process label.
	f.add(2, "guettli", "open", "loop/plan-done", "loop/code-in-process")
	// All-OutputLabels case: drop them all, issue becomes inert.
	f.add(3, "guettli", "open", "loop/plan-done", "loop/code-done")
	r := newRunner(t, f, stub(t, "sleep 0.5\ntrue"))
	r.Repo.Prompts = []*config.Prompt{planPrompt(), codePrompt()}
	// Keep an agent "live" for issue 2 so start/finish do not act on it.
	writeLiveLockAged(t, r.lockPath(2))

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	// Issue 1: plan-done is dropped; loop/code remains so start picks it up
	// → moves to loop/code-in-process in the same tick. Neither plan-done nor
	// NeedSupervisor must remain.
	got1 := labelsOf(f, 1)
	if contains(got1, "loop/plan-done") || contains(got1, SupervisorLabel) {
		t.Fatalf("issue 1 labels = %v, want plan-done dropped and no NeedSupervisor", got1)
	}
	if !contains(got1, "loop/code") && !contains(got1, "loop/code-in-process") {
		t.Fatalf("issue 1 labels = %v, want loop/code or loop/code-in-process", got1)
	}
	if len(f.comments[1]) == 0 || !strings.Contains(f.comments[1][0], "loop/plan-done") {
		t.Fatalf("issue 1 comments = %v, want note about loop/plan-done", f.comments[1])
	}

	// Issue 2: plan-done dropped, loop/code-in-process kept.
	got2 := labelsOf(f, 2)
	if contains(got2, "loop/plan-done") || contains(got2, SupervisorLabel) {
		t.Fatalf("issue 2 labels = %v, want plan-done dropped and no NeedSupervisor", got2)
	}
	if !contains(got2, "loop/code-in-process") {
		t.Fatalf("issue 2 labels = %v, want loop/code-in-process kept", got2)
	}

	// Issue 3: both OutputLabels dropped; no loop/* labels remain.
	got3 := labelsOf(f, 3)
	if contains(got3, SupervisorLabel) {
		t.Fatalf("issue 3 labels = %v, want no NeedSupervisor", got3)
	}
	for _, l := range got3 {
		if strings.HasPrefix(l, "loop/") {
			t.Fatalf("issue 3 should have no loop/* labels, got %v", got3)
		}
	}
}

// TestRunPreservesNonLoopLabelsWhenAutoResolving verifies the auto-clean does
// not clobber non-loop labels the user has set (e.g. "bug").
func TestRunPreservesNonLoopLabelsWhenAutoResolving(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "bug", "loop/plan-done", "loop/code")
	r := newRunner(t, f, stub(t, "sleep 0.5\ntrue"))
	r.Repo.Prompts = []*config.Prompt{planPrompt(), codePrompt()}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	got := labelsOf(f, 1)
	if !contains(got, "bug") {
		t.Fatalf("non-loop label dropped: %v", got)
	}
	if contains(got, "loop/plan-done") {
		t.Fatalf("stale plan-done not dropped: %v", got)
	}
}

// selfLock builds the lock.Info of a lock owned by this (live) test process:
// our PID plus a Match that appears in our own /proc cmdline. Tests use it to
// make an issue look like it has a live agent attached.
func selfLock() lock.Info {
	return lock.Info{PID: os.Getpid(), Match: filepath.Base(os.Args[0])}
}

// liveProc starts a harmless real child process and returns a lock.Info that
// lock.Live will report as live (its cmdline contains "sleep"). Using a real
// process lets reconcile's best-effort SIGTERM target it instead of the test
// process (which selfLock points at).
//
// cmd.Start returns once execve has succeeded, but on a loaded kernel
// /proc/<pid>/cmdline can be briefly empty before the new mm's arg_start /
// arg_end are observable to a /proc reader. lock.Live treats an empty cmdline
// as "not live", so callers that immediately rely on liveness (e.g.
// listLiveLocks) would flake. Poll until the precondition the tests assume
// actually holds, with a bounded deadline and a self-diagnosing failure.
func liveProc(t *testing.T) lock.Info {
	t.Helper()
	cmd := exec.Command("sleep", "60")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
	})
	info := lock.Info{PID: cmd.Process.Pid, Match: "sleep"}
	deadline := time.Now().Add(2 * time.Second)
	for !lock.Live(info) {
		if time.Now().After(deadline) {
			b, _ := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", info.PID))
			t.Fatalf("liveProc: pid %d not live after 2s; cmdline=%q", info.PID, b)
		}
		time.Sleep(10 * time.Millisecond)
	}
	return info
}

// writeLiveLockAged writes a lock owned by a real live process and back-dates
// the lockfile past listLiveLocks' freshness grace (30s) so reconcile and the
// watchdog see it. Tests that simulate an established agent lock — as opposed
// to one freshly written by a just-dispatched worker — use this helper instead
// of calling lock.Write directly so the grace window introduced for the
// first-run webhook race does not hide the lock.
func writeLiveLockAged(t *testing.T, path string) {
	t.Helper()
	if err := lock.Write(path, liveProc(t)); err != nil {
		t.Fatal(err)
	}
	ageLockfile(t, path)
}

// ageLockfile back-dates the lockfile at path so it appears older than
// listLiveLocks' freshness grace.
func ageLockfile(t *testing.T, path string) {
	t.Helper()
	old := time.Now().Add(-time.Minute)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
}

// TestReconcileFlagsOrphanWhenLabelRemoved: a live agent lock whose issue lost
// its InProcessLabel (removed by hand) is flagged NeedSupervisor and its lock
// is released.
func TestReconcileFlagsOrphanWhenLabelRemoved(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open") // InProcessLabel removed externally
	r := newRunner(t, f, "")
	writeLiveLockAged(t, r.lockPath(1))
	if err := r.store(1).Set(promptKey, "plan"); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := labelsOf(f, 1); len(got) != 1 || got[0] != SupervisorLabel {
		t.Fatalf("orphan labels = %v, want [%s]", got, SupervisorLabel)
	}
	if _, ok, _ := lock.Read(r.lockPath(1)); ok {
		t.Fatal("orphan lock should be released")
	}
	if v, ok, _ := r.store(1).Get(promptKey); ok {
		t.Fatalf("prompt meta should be cleared, got %q", v)
	}
	if len(f.comments[1]) != 1 {
		t.Fatalf("expected one orphan comment, got %v", f.comments[1])
	}
}

// TestReconcileLeavesHealthyAgentAlone: a live lock whose issue still carries
// the InProcessLabel is left untouched.
func TestReconcileLeavesHealthyAgentAlone(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, "")
	writeLiveLockAged(t, r.lockPath(1))
	if err := r.store(1).Set(promptKey, "plan"); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := labelsOf(f, 1); !contains(got, "loop/plan-in-process") || contains(got, SupervisorLabel) {
		t.Fatalf("healthy agent should be left alone, labels = %v", got)
	}
	if _, ok, _ := lock.Read(r.lockPath(1)); !ok {
		t.Fatal("healthy lock should be kept")
	}
}

// TestReconcileFallbackWithoutPromptMeta: a live lock with no prompt meta
// (pre-upgrade) falls back to "carries any InProcessLabel" — flagged when it
// carries none, left alone when it still carries one.
func TestReconcileFallbackWithoutPromptMeta(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open")                         // no loop label -> orphan
	f.add(2, "guettli", "open", "loop/plan-in-process") // still in-process -> healthy
	r := newRunner(t, f, "")
	for _, n := range []int{1, 2} {
		writeLiveLockAged(t, r.lockPath(n))
		// Deliberately do not set promptKey.
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := labelsOf(f, 1); !contains(got, SupervisorLabel) {
		t.Fatalf("issue 1 (no label) should be flagged: %v", got)
	}
	if got := labelsOf(f, 2); !contains(got, "loop/plan-in-process") || contains(got, SupervisorLabel) {
		t.Fatalf("issue 2 (still in-process) should be left alone: %v", got)
	}
}

// TestReconcileHandlesDeletedIssue: a live lock whose issue no longer exists
// (GetIssue -> ErrNotFound) is cleaned up without panicking.
func TestReconcileHandlesDeletedIssue(t *testing.T) {
	f := newFake() // issue 1 intentionally absent
	r := newRunner(t, f, "")
	writeLiveLockAged(t, r.lockPath(1))
	if err := r.store(1).Set(promptKey, "plan"); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if _, ok, _ := lock.Read(r.lockPath(1)); ok {
		t.Fatal("lock for deleted issue should be released")
	}
}

func TestReconcileStopsAgentWhenIssueClosed(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "closed", "loop/plan-in-process")
	r := newRunner(t, f, "")
	writeLiveLockAged(t, r.lockPath(1))
	if err := r.store(1).Set(promptKey, "plan"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.store(1).CreateRun(now()); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if _, ok, _ := lock.Read(r.lockPath(1)); ok {
		t.Fatal("lock for closed issue should be released")
	}
}

func TestReconcileStopsAgentWhenSupervisorLabelSet(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process", SupervisorLabel)
	r := newRunner(t, f, "")
	writeLiveLockAged(t, r.lockPath(1))
	if err := r.store(1).Set(promptKey, "plan"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.store(1).CreateRun(now()); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if _, ok, _ := lock.Read(r.lockPath(1)); ok {
		t.Fatal("lock for supervisor-labelled issue should be released")
	}
}

// TestWatchdogFlagsHungAgent: a live agent lock whose run started longer than
// the prompt's Timeout ago is killed and the issue is moved to NeedSupervisor.
func TestWatchdogFlagsHungAgent(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, "")
	r.Repo.Prompts[0].Timeout = 10 * time.Minute
	// Back-date the run dir to before now-Timeout: the watchdog must fire.
	if _, err := r.store(1).CreateRun(now().Add(-30 * time.Minute)); err != nil {
		t.Fatal(err)
	}
	writeLiveLockAged(t, r.lockPath(1))
	if err := r.store(1).Set(promptKey, "plan"); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := labelsOf(f, 1); !contains(got, SupervisorLabel) {
		t.Fatalf("hung agent labels = %v, want %s", got, SupervisorLabel)
	}
	// The *-in-process label is reverted to the matching InputLabel so a
	// supervisor clearing NeedSupervisor auto-resumes the issue on the next
	// tick with no manual relabel (issue #662).
	if got := labelsOf(f, 1); !contains(got, "loop/plan") || contains(got, "loop/plan-in-process") {
		t.Fatalf("hung agent escalation should revert to loop/plan: %v", got)
	}
	if _, ok, _ := lock.Read(r.lockPath(1)); ok {
		t.Fatal("hung agent's lock should be released")
	}
	if len(f.comments[1]) != 1 || !strings.Contains(f.comments[1][0], "runtime budget") {
		t.Fatalf("expected a runtime-budget comment, got %v", f.comments[1])
	}
}

// TestWatchdogWaitsOutDispatcherGrace is the regression test for issue #1327:
// a run that is past the prompt's Timeout but still inside the dispatcher's
// startup + wind-down allowance must NOT be touched.
//
// The watchdog's clock starts when the run directory is created, while the
// agent's own budget only starts once the agent process runs — and the worker
// winds down config.DefaultWindDown BEFORE that budget to snapshot its
// environment for a resume (issue #1200). Firing at the bare Timeout therefore
// escalated healthy runs to NeedSupervisor seconds before their own graceful
// wind-down would have handed them to handleTimeout, which is why MaxTimeouts
// never once fired in production.
func TestWatchdogWaitsOutDispatcherGrace(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, "")
	r.Dispatcher = graceDispatcher{grace: 11 * time.Minute}
	r.Repo.Prompts[0].Timeout = 10 * time.Minute
	// 15 min elapsed: past the 10 min budget, but well inside budget+grace
	// (21 min) — the worker is still legitimately running.
	if _, err := r.store(1).CreateRun(now().Add(-15 * time.Minute)); err != nil {
		t.Fatal(err)
	}
	writeLiveLockAged(t, r.lockPath(1))
	if err := r.store(1).Set(promptKey, "plan"); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := labelsOf(f, 1); contains(got, SupervisorLabel) {
		t.Fatalf("run inside the dispatcher grace must not be escalated: %v", got)
	}
	if _, ok, _ := lock.Read(r.lockPath(1)); !ok {
		t.Error("run inside the dispatcher grace should keep its lock")
	}
	if len(f.comments[1]) != 0 {
		t.Errorf("run inside the dispatcher grace should get no comment, got %v", f.comments[1])
	}
	if r.stats.hung != 0 {
		t.Errorf("hung = %d, want 0", r.stats.hung)
	}
}

// TestWatchdogFiresPastDispatcherGrace: once even the dispatcher's allowance is
// exhausted the worker is genuinely wedged — it never wound down on its own —
// so the watchdog still escalates, and says so (issue #1327).
func TestWatchdogFiresPastDispatcherGrace(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, "")
	r.Dispatcher = graceDispatcher{grace: 11 * time.Minute}
	r.Repo.Prompts[0].Timeout = 10 * time.Minute
	// 21m30s elapsed: just past budget+grace (21 min), so this test brackets
	// TestWatchdogWaitsOutDispatcherGrace from the other side and fails if the
	// grace is ever applied twice or made larger than the dispatcher reports.
	if _, err := r.store(1).CreateRun(now().Add(-21*time.Minute - 30*time.Second)); err != nil {
		t.Fatal(err)
	}
	writeLiveLockAged(t, r.lockPath(1))
	if err := r.store(1).Set(promptKey, "plan"); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := labelsOf(f, 1); !contains(got, SupervisorLabel) {
		t.Fatalf("hung agent labels = %v, want %s", got, SupervisorLabel)
	}
	if r.stats.hung != 1 {
		t.Errorf("hung = %d, want 1", r.stats.hung)
	}
	if len(f.comments[1]) != 1 {
		t.Fatalf("expected one escalation comment, got %v", f.comments[1])
	}
	// The note reports the grace, so an operator reading it can tell the run
	// blew through the allowance rather than merely reaching its budget.
	for _, want := range []string{"10m0s runtime budget", "11m0s of dispatcher startup grace"} {
		if !strings.Contains(f.comments[1][0], want) {
			t.Errorf("escalation comment missing %q: %s", want, f.comments[1][0])
		}
	}
}

// TestWatchdogFastFailsWedgedPodInsideGrace: the infra fast-fail window is
// bounded by the same budget+grace threshold as the hang check, so a Pod wedged
// before the agent started is still caught while the grace is running rather
// than falling into a gap where neither check applies (issue #1327).
func TestWatchdogFastFailsWedgedPodInsideGrace(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, "")
	r.Repo.Prompts[0].Timeout = 10 * time.Minute
	r.Repo.Prompts[0].PendingInfraTimeout = 3 * time.Minute
	r.Dispatcher = &infraTestDispatcher{
		live:  true, // still pending, so finish() skips it and the watchdog owns it
		infra: true,
		sf:    agent.StartFailure{Reason: "CreateContainerConfigError"},
		grace: 11 * time.Minute,
	}
	// 15 min: past Timeout, inside Timeout+grace — the old upper bound of
	// p.Timeout would have skipped the infra check here.
	if _, err := r.store(1).CreateRun(now().Add(-15 * time.Minute)); err != nil {
		t.Fatal(err)
	}
	// A live lock carrying the worker's Job name (info.Match), as the k8s
	// dispatcher writes it, so the infra path can clean the stuck Job up.
	if err := lock.Write(r.lockPath(1), lock.Info{Match: "worker-job-1"}); err != nil {
		t.Fatal(err)
	}
	ageLockfile(t, r.lockPath(1)) // past listLiveLocks' 30s freshness grace
	if err := r.store(1).Set(promptKey, "plan"); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if r.stats.hung != 0 {
		t.Errorf("a wedged Pod is an infra failure, not a runtime-budget hang: hung = %d", r.stats.hung)
	}
	if r.stats.infraRetried != 1 {
		t.Errorf("infraRetried = %d, want 1 (the infra path must own this run)", r.stats.infraRetried)
	}
	if got := labelsOf(f, 1); contains(got, SupervisorLabel) {
		t.Fatalf("infra fast-fail with budget left must not escalate, labels = %v", got)
	}
	if got := latestRunStatus(t, r, 1); !strings.Contains(got, "CreateContainerConfigError") {
		t.Errorf("run-status note missing the infra reason: %q", got)
	}
}

// TestWatchdogFastFailsWedgedPod: a still-live worker whose Pod is wedged
// before the agent started (CreateContainerConfigError — a missing pull secret)
// is failed as soon as it passes PendingInfraTimeout, WITHOUT waiting out the
// much longer runtime budget. It routes through the infra path: the issue is
// re-queued to InputLabel with the real reason surfaced, the infra-retry counter
// bumps, the stuck Job is cleaned up, and it is NOT counted as a runtime-budget
// hang (issue #746 follow-up).
func TestWatchdogFastFailsWedgedPod(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, "")
	r.Repo.Prompts[0].Timeout = 30 * time.Minute
	r.Repo.Prompts[0].PendingInfraTimeout = 3 * time.Minute
	d := &infraTestDispatcher{
		live:  true, // the worker Pod is still pending (never exited), so finish() skips it
		infra: true,
		sf: agent.StartFailure{
			Reason:  "CreateContainerConfigError",
			Message: `Init container "envbuilder-docker-config" waiting: secret "ghcr-pull" not found`,
		},
		diag: agent.WorkerDiagnostics{PodName: "worker-1", ContainerName: "worker"},
	}
	r.Dispatcher = d

	// Run started 5 min ago: past PendingInfraTimeout (3m), far under Timeout (30m).
	if _, err := r.store(1).CreateRun(now().Add(-5 * time.Minute)); err != nil {
		t.Fatal(err)
	}
	// A live lock carrying the worker's Job name (info.Match) so Cleanup fires.
	if err := lock.Write(r.lockPath(1), lock.Info{Match: "worker-job-1"}); err != nil {
		t.Fatal(err)
	}
	ageLockfile(t, r.lockPath(1)) // past listLiveLocks' 30s freshness grace
	if err := r.store(1).Set(promptKey, "plan"); err != nil {
		t.Fatal(err)
	}
	if err := r.store(1).Set(sessionKey, "agentloop-r-issue-1"); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	got := labelsOf(f, 1)
	if contains(got, SupervisorLabel) {
		t.Fatalf("infra fast-fail with budget left must not escalate, labels = %v", got)
	}
	if !contains(got, "loop/plan") || contains(got, "loop/plan-in-process") {
		t.Fatalf("infra fast-fail must re-queue to InputLabel, labels = %v", got)
	}
	if r.stats.infraRetried != 1 {
		t.Errorf("infraRetried = %d, want 1", r.stats.infraRetried)
	}
	// It must NOT be classified as a runtime-budget hang — that is the whole
	// point: we caught it early, not at Timeout.
	if r.stats.hung != 0 {
		t.Errorf("hung = %d, want 0 (must not be treated as a runtime-budget timeout)", r.stats.hung)
	}
	// The diagnostic note must name the real cause so the operator can act.
	c := latestRunStatus(t, r, 1)
	for _, want := range []string{"CreateContainerConfigError", "ghcr-pull", "failed to start"} {
		if !strings.Contains(c, want) {
			t.Errorf("run-status note missing %q in %q", want, c)
		}
	}
	// The wedged Job must be deleted, not left to run out its deadline.
	if len(d.cleaned) == 0 {
		t.Error("stuck worker Job was not cleaned up")
	}
	if _, ok, _ := lock.Read(r.lockPath(1)); ok {
		t.Error("wedged worker's lock should be released")
	}
}

// TestWatchdogLeavesWedgedPodWithinGrace: the same wedged Pod, but still inside
// PendingInfraTimeout, is left alone — a slow-but-legitimate image pull / init
// build must not be mistaken for a stuck one.
func TestWatchdogLeavesWedgedPodWithinGrace(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, "")
	r.Repo.Prompts[0].Timeout = 30 * time.Minute
	r.Repo.Prompts[0].PendingInfraTimeout = 3 * time.Minute
	d := &infraTestDispatcher{
		live:  true,
		infra: true,
		sf:    agent.StartFailure{Reason: "CreateContainerConfigError", Message: "still settling"},
	}
	r.Dispatcher = d

	// Run started 1 min ago: within the 3m grace, so the fast-fail must not fire.
	if _, err := r.store(1).CreateRun(now().Add(-1 * time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := lock.Write(r.lockPath(1), lock.Info{Match: "worker-job-1"}); err != nil {
		t.Fatal(err)
	}
	ageLockfile(t, r.lockPath(1))
	if err := r.store(1).Set(promptKey, "plan"); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := labelsOf(f, 1); !contains(got, "loop/plan-in-process") {
		t.Fatalf("within-grace wedged Pod should still be in process, labels = %v", got)
	}
	if r.stats.infraRetried != 0 {
		t.Errorf("infraRetried = %d, want 0 (still within grace)", r.stats.infraRetried)
	}
	if len(d.cleaned) != 0 {
		t.Errorf("Job must not be cleaned up within the grace, cleaned = %v", d.cleaned)
	}
	if _, ok, _ := lock.Read(r.lockPath(1)); !ok {
		t.Error("within-grace worker's lock should still be held")
	}
}

// TestWatchdogLeavesStartedAgentPastGrace: a live worker whose AGENT HAS
// STARTED (classifier reports no infra signal) must NOT be fast-failed even once
// it is past PendingInfraTimeout — the fast path is only for Pods wedged before
// the agent ran. This is the guardrail against killing a genuinely-running
// agent early (issue #746 follow-up).
func TestWatchdogLeavesStartedAgentPastGrace(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, "")
	r.Repo.Prompts[0].Timeout = 30 * time.Minute
	r.Repo.Prompts[0].PendingInfraTimeout = 3 * time.Minute
	d := &infraTestDispatcher{
		live:  true,  // worker still alive
		infra: false, // Classify ok=false: the agent started, no infra failure
	}
	r.Dispatcher = d

	// Started 5 min ago: past the grace, but well within the runtime budget.
	if _, err := r.store(1).CreateRun(now().Add(-5 * time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := lock.Write(r.lockPath(1), lock.Info{Match: "worker-job-1"}); err != nil {
		t.Fatal(err)
	}
	ageLockfile(t, r.lockPath(1))
	if err := r.store(1).Set(promptKey, "plan"); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := labelsOf(f, 1); !contains(got, "loop/plan-in-process") {
		t.Fatalf("a started agent within budget must stay in process, labels = %v", got)
	}
	if r.stats.infraRetried != 0 {
		t.Errorf("infraRetried = %d, want 0 (agent started — not an infra failure)", r.stats.infraRetried)
	}
	if len(d.cleaned) != 0 {
		t.Errorf("a running agent's Job must not be cleaned up, cleaned = %v", d.cleaned)
	}
	if _, ok, _ := lock.Read(r.lockPath(1)); !ok {
		t.Error("a running agent's lock should still be held")
	}
}

// TestWatchdogLeavesRecentAgent: a live agent lock whose run started within the
// prompt's Timeout is left running.
func TestWatchdogLeavesRecentAgent(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, "")
	r.Repo.Prompts[0].Timeout = 30 * time.Minute
	// Run started 5 minutes ago: well within the budget.
	if _, err := r.store(1).CreateRun(now().Add(-5 * time.Minute)); err != nil {
		t.Fatal(err)
	}
	writeLiveLockAged(t, r.lockPath(1))
	if err := r.store(1).Set(promptKey, "plan"); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := labelsOf(f, 1); !contains(got, "loop/plan-in-process") || contains(got, SupervisorLabel) {
		t.Fatalf("recent agent should be left alone, labels = %v", got)
	}
	if _, ok, _ := lock.Read(r.lockPath(1)); !ok {
		t.Fatal("recent agent's lock should be kept")
	}
	if len(f.comments[1]) != 0 {
		t.Fatalf("recent agent should produce no comment, got %v", f.comments[1])
	}
}

// TestRunFailureCommentIncludesStderrTail verifies that the NeedSupervisor
// comment posted on agent failure carries the tail of run-XXXX/stderr in a
// wrappable HTML block, so a supervisor can diagnose the crash from the issue
// alone (issue #14) without horizontal scroll (issue #788).
func TestRunFailureCommentIncludesStderrTail(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, "")

	if err := lock.Write(r.lockPath(1), lock.Info{PID: 4000000, Match: "node"}); err != nil {
		t.Fatal(err)
	}
	runDir, err := r.store(1).CreateRun(now())
	if err != nil {
		t.Fatal(err)
	}
	out := `{"jsonrpc":"2.0","id":"1","error":{"code":-32000,"message":"boom"}}` + "\n"
	if err := os.WriteFile(filepath.Join(runDir, agent.OutputFile), []byte(out), 0o644); err != nil {
		t.Fatal(err)
	}
	stderr := "panic: segfault\n\tgoroutine 1 [running]\n"
	if err := os.WriteFile(filepath.Join(runDir, agent.StderrFile), []byte(stderr), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(f.comments[1]) != 1 {
		t.Fatalf("expected one comment, got %v", f.comments[1])
	}
	c := f.comments[1][0]
	if !strings.Contains(c, "panic: segfault") || !strings.Contains(c, "goroutine 1 [running]") {
		t.Fatalf("comment should include stderr tail: %q", c)
	}
	if strings.Contains(c, "```") {
		t.Fatalf("comment should not use a fenced code block (renders as non-wrapping <pre>): %q", c)
	}
	if !strings.Contains(c, "<details><summary>agent stderr tail</summary>") {
		t.Fatalf("comment should wrap stderr in a <details> block labelled 'agent stderr tail': %q", c)
	}
	if !strings.Contains(c, "</details>") {
		t.Fatalf("comment should close the <details> block: %q", c)
	}
}

// TestStderrTailEscapesHTMLAndWraps verifies that stderrTail HTML-escapes each
// line, wraps every line in <code>, joins them with <br>, and uses a <details>
// block instead of a fenced code block — so long lines wrap in the browser
// (issue #788).
func TestStderrTailEscapesHTMLAndWraps(t *testing.T) {
	dir := t.TempDir()
	stderr := "boom: <html> & \"quotes\"\nline 2 with `backticks`\n"
	if err := os.WriteFile(filepath.Join(dir, agent.StderrFile), []byte(stderr), 0o644); err != nil {
		t.Fatal(err)
	}
	got := stderrTail(dir)
	if strings.Contains(got, "```") {
		t.Fatalf("stderrTail should not emit a fenced code block: %q", got)
	}
	if strings.Contains(got, "<pre") {
		t.Fatalf("stderrTail should not emit a <pre> tag: %q", got)
	}
	for _, want := range []string{
		"<details><summary>agent stderr tail</summary>",
		"<code>boom: &lt;html&gt; &amp; &#34;quotes&#34;</code>",
		"<br>",
		"<code>line 2 with `backticks`</code>",
		"</details>",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("stderrTail output missing %q\ngot: %s", want, got)
		}
	}
}

// TestRunFailureCommentBoundsLargeStderr verifies that a huge stderr is
// truncated so the failure comment does not blow up.
func TestRunFailureCommentBoundsLargeStderr(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, "")

	if err := lock.Write(r.lockPath(1), lock.Info{PID: 4000000, Match: "node"}); err != nil {
		t.Fatal(err)
	}
	runDir, err := r.store(1).CreateRun(now())
	if err != nil {
		t.Fatal(err)
	}
	out := `{"jsonrpc":"2.0","id":"1","error":{"code":-32000,"message":"boom"}}` + "\n"
	if err := os.WriteFile(filepath.Join(runDir, agent.OutputFile), []byte(out), 0o644); err != nil {
		t.Fatal(err)
	}
	// 1 MB of stderr ending with a recognisable tail marker.
	big := strings.Repeat("x\n", 512*1024) + "TAIL_MARKER\n"
	if err := os.WriteFile(filepath.Join(runDir, agent.StderrFile), []byte(big), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(f.comments[1]) != 1 {
		t.Fatalf("expected one comment, got %v", f.comments[1])
	}
	c := f.comments[1][0]
	if !strings.Contains(c, "TAIL_MARKER") {
		t.Fatalf("comment should preserve the tail of stderr")
	}
	if len(c) > 32*1024 {
		t.Fatalf("comment too large: %d bytes", len(c))
	}
}

// TestRunFailureCommentWithoutStderrOmitsTail verifies that when no stderr
// file exists (or it is empty) the failure comment does not include a stray
// stderr section, so existing failure messages stay unchanged.
func TestRunFailureCommentWithoutStderrOmitsTail(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, "")

	if err := lock.Write(r.lockPath(1), lock.Info{PID: 4000000, Match: "node"}); err != nil {
		t.Fatal(err)
	}
	runDir, err := r.store(1).CreateRun(now())
	if err != nil {
		t.Fatal(err)
	}
	out := `{"jsonrpc":"2.0","id":"1","error":{"code":-32000,"message":"boom"}}` + "\n"
	if err := os.WriteFile(filepath.Join(runDir, agent.OutputFile), []byte(out), 0o644); err != nil {
		t.Fatal(err)
	}
	// Empty stderr file: still no useful tail to surface.
	if err := os.WriteFile(filepath.Join(runDir, agent.StderrFile), nil, 0o644); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(f.comments[1]) != 1 {
		t.Fatalf("expected one comment, got %v", f.comments[1])
	}
	c := f.comments[1][0]
	if strings.Contains(c, "agent stderr tail") || strings.Contains(c, "<details><summary>agent stderr tail") {
		t.Fatalf("comment should not include a stderr section when stderr is empty: %q", c)
	}
}

func TestEnsureLabelsCreatesAll(t *testing.T) {
	f := newFake()
	r := newRunner(t, f, "")
	if err := r.ensureLabels(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, l := range []string{SupervisorLabel, "loop/plan", "loop/plan-in-process", "loop/plan-done"} {
		if !f.ensured[l] {
			t.Errorf("label %q not ensured", l)
		}
	}
}

// TestEnsureLabelsPackageFn covers the Runner-free EnsureLabels used by the
// daemon's inline "add repo" onboarder (issue #700): the same label set the
// tick engine's Runner.ensureLabels creates must be reachable without
// building a full Runner, so POST /api/v1/repos can pre-create the labels
// inline and surface any forge failure in its 502 body.
func TestEnsureLabelsPackageFn(t *testing.T) {
	f := newFake()
	r := newRunner(t, f, "")
	if err := EnsureLabels(context.Background(), f, r.Repo); err != nil {
		t.Fatal(err)
	}
	for _, l := range []string{SupervisorLabel, "loop/plan", "loop/plan-in-process", "loop/plan-done"} {
		if !f.ensured[l] {
			t.Errorf("label %q not ensured", l)
		}
	}
}

// TestEnsureLabelsDoesNotCreatePlanPRLabel is the regression guard for issue
// #480: the do-not-merge label was retired by #432 when the plan flow moved
// from a separate review-only PR into the issue body. ensureLabels must not
// re-create it, even though the constant remains for the code-PR reaper's
// legacy-plan-PR skip.
func TestEnsureLabelsDoesNotCreatePlanPRLabel(t *testing.T) {
	f := newFake()
	r := newRunner(t, f, "")
	if err := r.ensureLabels(context.Background()); err != nil {
		t.Fatal(err)
	}
	if f.ensured[PlanPRLabel] {
		t.Errorf("ensureLabels must not create %q (issue #480)", PlanPRLabel)
	}
}

// ensureLabels must attach a description to every label so a reader in the
// forge UI knows what each label triggers. The descriptions distinguish
// built-in prompts (body lives in the binary, override at prompts/<name>.md)
// from user prompts (body lives on disk).
func TestEnsureLabelsWritesDescriptions(t *testing.T) {
	f := newFake()
	r := newRunner(t, f, "")
	// Mark the only prompt as built-in for this run so we exercise the
	// built-in description branch as well as the user branch.
	r.Repo.Builtin = map[string]bool{"plan": true}
	if err := r.ensureLabels(context.Background()); err != nil {
		t.Fatal(err)
	}
	if desc := f.labelDesc[SupervisorLabel]; desc == "" {
		t.Errorf("supervisor description is empty")
	}
	if desc := f.labelDesc["loop/plan"]; !strings.Contains(desc, "built-in") {
		t.Errorf("built-in input description should mention 'built-in', got %q", desc)
	}
	if desc := f.labelDesc["loop/plan-in-process"]; !strings.Contains(desc, "running") {
		t.Errorf("in-process description should mention 'running', got %q", desc)
	}

	// Same prompt, but as a user-supplied (non-built-in) prompt: description
	// should now point at the on-disk file rather than the built-in source.
	f2 := newFake()
	r2 := newRunner(t, f2, "")
	if err := r2.ensureLabels(context.Background()); err != nil {
		t.Fatal(err)
	}
	if desc := f2.labelDesc["loop/plan"]; strings.Contains(desc, "built-in") {
		t.Errorf("user-prompt input description should not mention 'built-in', got %q", desc)
	}
}

// TestRunEmitsTickSummary verifies that each Run emits one structured summary
// line whose keys cover the counters described in issue #17: per-InputLabel
// issues seen, agents started/finished, orphans, hung, multi-label
// quarantines and auto-cleans.
func TestRunEmitsTickSummary(t *testing.T) {
	f := newFake()
	// Two issues carrying the plan InputLabel: one allowed (starts), one whose
	// author is disallowed (still counted in inputs but not started). The
	// concurrency limit is 1 so only one start happens regardless.
	f.add(1, "guettli", "open", "loop/plan")
	f.add(2, "stranger", "open", "loop/plan")
	// A multi-loop-label issue whose only ambiguity is a stale OutputLabel:
	// resolveMultiLoop should auto-clean it.
	f.add(3, "guettli", "open", "loop/plan-done", "loop/plan")

	buf := captureLog(t)
	r := newRunner(t, f, stub(t, "sleep 0.5\ntrue"))

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	out := buf.String()
	wantTokens := []string{
		"tick component=loop loop=r",
		// #1 + #2 + #3 (its loop/plan label survives the auto-clean of the
		// stale loop/plan-done) all match the input listing.
		"input.loop/plan=3",
		"started=1",
		"finished_ok=0",
		"finished_fail=0",
		"orphans=0",
		"hung=0",
		"quarantined=0",
		"auto_cleaned=1",
	}
	for _, tok := range wantTokens {
		if !strings.Contains(out, tok) {
			t.Errorf("summary missing %q\nfull log:\n%s", tok, out)
		}
	}
	// Exactly one summary line per Run.
	if got := strings.Count(out, "tick component=loop"); got != 1 {
		t.Errorf("summary lines = %d, want 1\nfull log:\n%s", got, out)
	}
}

// TestRunRecordsMetricsRegistry verifies that wiring a metrics.Registry into
// the Runner causes the per-tick snapshot to be recorded after Run completes
// (issue #220).
func TestRunRecordsMetricsRegistry(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan")
	reg := metrics.NewRegistry()
	r := newRunner(t, f, stub(t, "true"))
	r.Metrics = reg

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	// The registry has no read-side API any more: assert on the Prometheus
	// exposition, which is what the tick actually feeds.
	rec := httptest.NewRecorder()
	reg.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	out := rec.Body.String()
	for _, want := range []string{
		`agentloop_tick_runs_total{loop="r"} 1`,
		`agentloop_tick_started_total{loop="r"} 1`,
		`agentloop_tick_input_total{label="loop/plan",loop="r"} 1`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("metrics missing %q\n---\n%s", want, out)
		}
	}
}

// codeWithCIGatePrompt is a clone of codePrompt() with the CI gate enabled,
// modelling the sharedinbox setup where the code prompt's PR must pass CI
// before the issue advances to OutputLabel.
func codeWithCIGatePrompt() *config.Prompt {
	return &config.Prompt{
		Name:                        "code",
		InputLabel:                  "loop/code",
		InProcessLabel:              "loop/code-in-process",
		OutputLabel:                 "loop/code-done",
		CIGateLabel:                 "loop/code-ci-pending",
		MaxCIFixes:                  config.DefaultMaxCIFixes,
		MaxConflictFixes:            config.DefaultMaxConflictFixes,
		CIPendingTimeout:            config.DefaultCIPendingTimeout,
		OpenOnly:                    true,
		Concurrency:                 1,
		MergeFixConcurrency:         config.DefaultMergeFixConcurrency,
		MaxUnknownMergeabilityPolls: config.DefaultMaxUnknownMergeabilityPolls,
		Timeout:                     config.DefaultTimeout,
		MaxRestarts:                 config.DefaultMaxRestarts,
		Body:                        "do the code",
	}
}

// TestCIGateHoldsAfterSuccess: a successful agent run for a CI-gated prompt
// is moved to CIGateLabel (not OutputLabel) and the clone + session meta
// survive for a potential CI-fix relaunch.
func TestCIGateHoldsAfterSuccess(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-in-process")
	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{codeWithCIGatePrompt()}

	if err := os.MkdirAll(r.cloneDir(1), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := lock.Write(r.lockPath(1), lock.Info{PID: 4000000, Match: "node"}); err != nil {
		t.Fatal(err)
	}
	if err := r.store(1).Set(sessionKey, "agentloop-r-issue-1"); err != nil {
		t.Fatal(err)
	}
	if err := r.store(1).Set(promptKey, "code"); err != nil {
		t.Fatal(err)
	}
	runDir, err := r.store(1).CreateRun(now())
	if err != nil {
		t.Fatal(err)
	}
	out := `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"PR opened"}}}}
{"jsonrpc":"2.0","id":"1","result":{"stopReason":"end_turn"}}
`
	if err := os.WriteFile(filepath.Join(runDir, agent.OutputFile), []byte(out), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	got := labelsOf(f, 1)
	if !contains(got, "loop/code-ci-pending") || contains(got, "loop/code-done") {
		t.Fatalf("labels after CI hold = %v", got)
	}
	if _, err := os.Stat(r.cloneDir(1)); err != nil {
		t.Fatalf("clone dir should survive CI hold: %v", err)
	}
	if v, ok, _ := r.store(1).Get(sessionKey); !ok || v == "" {
		t.Fatal("sessionKey should survive CI hold")
	}
	if _, ok, _ := r.store(1).Get(promptKey); ok {
		t.Fatal("promptKey should be cleared after CI hold (re-set on relaunch)")
	}
	if _, ok, _ := lock.Read(r.lockPath(1)); ok {
		t.Fatal("lock should be released after CI hold")
	}
	if len(f.comments[1]) == 0 || f.comments[1][0] != "PR opened\n\n<sub>agentloop · agent: claude</sub>" {
		t.Fatalf("agent comment should be posted: %v", f.comments[1])
	}
}

// TestCIGatePrefetchAvoidsPerPRCalls (issue #557): pollCIGates batches the
// CI verdict + mergeability lookups for every issue in the scan via
// BatchPRStatus, so the per-issue handlers (pollCIGateOne,
// handleCIGateMergeability) do NOT fan out into GetPR + GetCIStatus per
// issue. The gate decision must remain bit-identical to the existing CI-
// gate tests while the per-PR call counts drop to zero.
func TestCIGatePrefetchAvoidsPerPRCalls(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-ci-pending")
	f.add(2, "guettli", "open", "loop/code-ci-pending")
	f.prsByPrefix["issue-1-"] = &tracker.PR{Number: 7, Head: "issue-1-foo", HeadSHA: "sha-1", HTMLURL: "u1"}
	f.prsByPrefix["issue-2-"] = &tracker.PR{Number: 8, Head: "issue-2-foo", HeadSHA: "sha-2", HTMLURL: "u2"}
	f.ciStatus["sha-1"] = tracker.CIStatusSuccess
	f.ciStatus["sha-2"] = tracker.CIStatusPending
	// Mergeability fixtures are consulted by handleCIGateMergeability before
	// the CI-status switch — without them the per-PR fallback path would
	// fail to find the PR detail and skip the prefetch assertion.
	f.prDetails[7] = &tracker.PRDetail{
		Number: 7, State: "open", Mergeability: tracker.MergeableYes,
		Head: "issue-1-foo", Base: "main",
	}
	f.prDetails[8] = &tracker.PRDetail{
		Number: 8, State: "open", Mergeability: tracker.MergeableYes,
		Head: "issue-2-foo", Base: "main",
	}

	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{codeWithCIGatePrompt()}
	// Per-issue meta drives the prefetch — without a recorded code-PR
	// number the batch path falls back to per-issue scanning.
	if err := r.store(1).Set(codePRNumberKey, "7"); err != nil {
		t.Fatal(err)
	}
	if err := r.store(2).Set(codePRNumberKey, "8"); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	// Issue #1: CI passed → advance to OutputLabel. Issue #2: still pending → leave alone.
	if got := labelsOf(f, 1); !contains(got, "loop/code-done") {
		t.Errorf("issue 1 should advance after CI pass, got %v", got)
	}
	if got := labelsOf(f, 2); !contains(got, "loop/code-ci-pending") {
		t.Errorf("issue 2 should remain in gate, got %v", got)
	}
	if f.batchPRStatusCalls < 1 {
		t.Fatalf("BatchPRStatus calls = %d, want >= 1 (prefetch must have fired)", f.batchPRStatusCalls)
	}
	if f.getPRCalls != 0 {
		t.Errorf("GetPR calls = %d, want 0 in the prefetched happy path", f.getPRCalls)
	}
	if f.getCIStatusCalls != 0 {
		t.Errorf("GetCIStatus calls = %d, want 0 in the prefetched happy path", f.getCIStatusCalls)
	}
}

// TestCIGatePassAdvancesToOutput: an issue in CIGateLabel with a passing CI
// run is moved to OutputLabel and cleaned up.
func TestCIGatePassAdvancesToOutput(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-ci-pending")
	f.prsByPrefix["issue-1-"] = &tracker.PR{Number: 7, Head: "issue-1-foo", HeadSHA: "abc123", HTMLURL: "u"}
	f.ciStatus["abc123"] = tracker.CIStatusSuccess

	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{codeWithCIGatePrompt()}

	// Simulate the surviving state from a CI hold so we can verify cleanup.
	if err := os.MkdirAll(r.cloneDir(1), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := r.store(1).Set(sessionKey, "agentloop-r-issue-1"); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := labelsOf(f, 1); !contains(got, "loop/code-done") || contains(got, "loop/code-ci-pending") {
		t.Fatalf("labels after CI pass = %v", got)
	}
	if _, err := os.Stat(r.cloneDir(1)); !os.IsNotExist(err) {
		t.Fatalf("clone dir should be removed after CI pass (err=%v)", err)
	}
	if _, ok, _ := r.store(1).Get(sessionKey); ok {
		t.Fatal("sessionKey should be cleared after CI pass")
	}
}

// TestCIGatePendingWaits: a pending CI run leaves the issue in CIGateLabel
// for a later tick. The watchdog records the start of the pending streak on
// the first observation so a later tick can decide whether the timeout has
// been exceeded.
func TestCIGatePendingWaits(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-ci-pending")
	f.prsByPrefix["issue-1-"] = &tracker.PR{Number: 7, Head: "issue-1-foo", HeadSHA: "abc123"}
	// No ciStatus entry == pending.
	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{codeWithCIGatePrompt()}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := labelsOf(f, 1); !contains(got, "loop/code-ci-pending") {
		t.Fatalf("pending CI should leave issue in gate: %v", got)
	}
	v, ok, err := r.store(1).Get(ciPendingSinceKey)
	if err != nil {
		t.Fatalf("read ciPendingSinceKey: %v", err)
	}
	if !ok || v == "" {
		t.Fatal("first pending observation must record ciPendingSinceKey")
	}
}

// TestCIGatePendingWatchdogWaitsUntilTimeout: once the watchdog timer is
// set, ticks within the configured timeout window leave the issue in
// CIGateLabel (no comment, no escalation, no double-write of the timer).
func TestCIGatePendingWatchdogWaitsUntilTimeout(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-ci-pending")
	f.prsByPrefix["issue-1-"] = &tracker.PR{Number: 7, Head: "issue-1-foo", HeadSHA: "abc123"}
	// No ciStatus entry == pending.

	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{codeWithCIGatePrompt()}

	// Seed the timer 10 minutes ago — under the default 30m timeout.
	start := now().Add(-10 * time.Minute).UTC().Format(time.RFC3339)
	if err := r.store(1).Set(ciPendingSinceKey, start); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	got := labelsOf(f, 1)
	if !contains(got, "loop/code-ci-pending") || contains(got, SupervisorLabel) {
		t.Fatalf("within timeout the issue must stay in gate: %v", got)
	}
	if len(f.comments[1]) != 0 {
		t.Fatalf("no comment expected within timeout, got %v", f.comments[1])
	}
	if v, _, _ := r.store(1).Get(ciPendingSinceKey); v != start {
		t.Fatalf("ciPendingSinceKey should not be rewritten on follow-up pending ticks: got %q want %q", v, start)
	}
}

// TestCIGatePendingWatchdogEscalates: when the recorded pending streak has
// exceeded the prompt's CIPendingTimeout, pollCIGateOne escalates the issue
// to NeedSupervisor with a comment that explains why.
func TestCIGatePendingWatchdogEscalates(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-ci-pending")
	f.prsByPrefix["issue-1-"] = &tracker.PR{Number: 7, Head: "issue-1-foo", HeadSHA: "abc123"}
	// No ciStatus entry == pending.

	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{codeWithCIGatePrompt()}

	// Seed the timer well past the default 30m timeout.
	start := now().Add(-2 * time.Hour).UTC().Format(time.RFC3339)
	if err := r.store(1).Set(ciPendingSinceKey, start); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	got := labelsOf(f, 1)
	if !contains(got, SupervisorLabel) {
		t.Fatalf("timed-out CI gate must escalate to NeedSupervisor: %v", got)
	}
	// The CIGateLabel is preserved alongside SupervisorLabel so the supervisor
	// sees the state the issue was escalated from (matches fail() semantics).
	if !contains(got, "loop/code-ci-pending") {
		t.Fatalf("loop/code-ci-pending should be preserved alongside NeedSupervisor: %v", got)
	}
	if len(f.comments[1]) == 0 {
		t.Fatal("expected a watchdog escalation comment")
	}
	if !strings.Contains(f.comments[1][0], "stayed pending") || !strings.Contains(f.comments[1][0], "PR #7") {
		t.Fatalf("comment should explain the timeout, got %q", f.comments[1][0])
	}
}

// TestCIGatePendingWatchdogRunningCIWaits (issue #1574): CI pending past
// CIPendingTimeout but with a workflow run actively executing is healthy and
// must not escalate until ciRunningTimeout.
func TestCIGatePendingWatchdogRunningCIWaits(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-ci-pending")
	f.prsByPrefix["issue-1-"] = &tracker.PR{Number: 7, Head: "issue-1-foo", HeadSHA: "abc123"}
	f.ciRunning = map[string]bool{"abc123": true}

	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{codeWithCIGatePrompt()}

	// 72 min, as observed in guettli/sharedinbox#1365: past the 30m default,
	// well within the running-CI limit.
	if err := r.store(1).Set(ciPendingSinceKey, now().Add(-72*time.Minute).UTC().Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := labelsOf(f, 1); !contains(got, "loop/code-ci-pending") || contains(got, SupervisorLabel) {
		t.Fatalf("running CI must keep the issue in the gate: %v", got)
	}
	if len(f.comments[1]) != 0 {
		t.Fatalf("no escalation comment expected while CI runs, got %v", f.comments[1])
	}
}

// TestCIGatePendingWatchdogRunningCIEscalatesAfterLimit (issue #1574): a
// workflow that keeps running past ciRunningTimeout is treated as hung.
func TestCIGatePendingWatchdogRunningCIEscalatesAfterLimit(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-ci-pending")
	f.prsByPrefix["issue-1-"] = &tracker.PR{Number: 7, Head: "issue-1-foo", HeadSHA: "abc123"}
	f.ciRunning = map[string]bool{"abc123": true}

	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{codeWithCIGatePrompt()}

	if err := r.store(1).Set(ciPendingSinceKey, now().Add(-ciRunningTimeout-time.Minute).UTC().Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := labelsOf(f, 1); !contains(got, SupervisorLabel) {
		t.Fatalf("CI running past ciRunningTimeout must escalate: %v", got)
	}
	if len(f.comments[1]) == 0 || !strings.Contains(f.comments[1][0], "has been running for") {
		t.Fatalf("comment should say CI has been running too long, got %v", f.comments[1])
	}
}

// TestCIGatePendingWatchdogNotRunningEscalates (issue #1574): the tracker can
// tell, and no workflow is running, so the short deadline applies as before.
func TestCIGatePendingWatchdogNotRunningEscalates(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-ci-pending")
	f.prsByPrefix["issue-1-"] = &tracker.PR{Number: 7, Head: "issue-1-foo", HeadSHA: "abc123"}
	f.ciRunning = map[string]bool{"abc123": false}

	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{codeWithCIGatePrompt()}
	if err := r.store(1).Set(ciPendingSinceKey, now().Add(-45*time.Minute).UTC().Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := labelsOf(f, 1); !contains(got, SupervisorLabel) {
		t.Fatalf("pending CI with nothing running must escalate: %v", got)
	}
	if len(f.comments[1]) == 0 || !strings.Contains(f.comments[1][0], "stayed pending") {
		t.Fatalf("expected the not-started message, got %v", f.comments[1])
	}
}

// TestCIGatePendingWatchdogRunningLookupErrorEscalates (issue #1574): when the
// running check fails, the gate falls back to the old behaviour.
func TestCIGatePendingWatchdogRunningLookupErrorEscalates(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-ci-pending")
	f.prsByPrefix["issue-1-"] = &tracker.PR{Number: 7, Head: "issue-1-foo", HeadSHA: "abc123"}
	f.ciRunningErr = errors.New("boom")

	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{codeWithCIGatePrompt()}
	if err := r.store(1).Set(ciPendingSinceKey, now().Add(-45*time.Minute).UTC().Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := labelsOf(f, 1); !contains(got, SupervisorLabel) {
		t.Fatalf("lookup error must fall back to escalation: %v", got)
	}
	if len(f.comments[1]) == 0 || !strings.Contains(f.comments[1][0], "stayed pending") {
		t.Fatalf("expected the not-started message, got %v", f.comments[1])
	}
}

// TestCIGatePendingWatchdogRunningUsesLongerPromptTimeout (issue #1574): a
// prompt timeout above ciRunningTimeout also bounds running CI.
func TestCIGatePendingWatchdogRunningUsesLongerPromptTimeout(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-ci-pending")
	f.prsByPrefix["issue-1-"] = &tracker.PR{Number: 7, Head: "issue-1-foo", HeadSHA: "abc123"}
	f.ciRunning = map[string]bool{"abc123": true}

	p := codeWithCIGatePrompt()
	p.CIPendingTimeout = 8 * time.Hour
	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{p}
	if err := r.store(1).Set(ciPendingSinceKey, now().Add(-7*time.Hour).UTC().Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := labelsOf(f, 1); contains(got, SupervisorLabel) {
		t.Fatalf("running CI within the longer prompt timeout must wait: %v", got)
	}
}

// TestCIGatePendingWatchdogDisabled: CIPendingTimeout=0 preserves the
// pre-watchdog "wait forever" behaviour — no timer is written and no
// escalation happens regardless of how long CI has been pending.
func TestCIGatePendingWatchdogDisabled(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-ci-pending")
	f.prsByPrefix["issue-1-"] = &tracker.PR{Number: 7, Head: "issue-1-foo", HeadSHA: "abc123"}
	// No ciStatus entry == pending.

	p := codeWithCIGatePrompt()
	p.CIPendingTimeout = 0
	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{p}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := labelsOf(f, 1); !contains(got, "loop/code-ci-pending") || contains(got, SupervisorLabel) {
		t.Fatalf("watchdog disabled: issue must stay in gate, got %v", got)
	}
	if _, ok, _ := r.store(1).Get(ciPendingSinceKey); ok {
		t.Fatal("watchdog disabled: ciPendingSinceKey must not be written")
	}
}

// TestCIGatePendingTimerClearedOnSuccess: a CI success after a pending
// streak clears the timer (and advances the issue out of the gate) so any
// future re-entry to the gate starts with a fresh deadline.
func TestCIGatePendingTimerClearedOnSuccess(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-ci-pending")
	f.prsByPrefix["issue-1-"] = &tracker.PR{Number: 7, Head: "issue-1-foo", HeadSHA: "abc123", HTMLURL: "u"}
	f.ciStatus["abc123"] = tracker.CIStatusSuccess

	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{codeWithCIGatePrompt()}

	if err := r.store(1).Set(ciPendingSinceKey, now().Add(-5*time.Minute).UTC().Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := labelsOf(f, 1); !contains(got, "loop/code-done") {
		t.Fatalf("CI success should advance to OutputLabel: %v", got)
	}
	if _, ok, _ := r.store(1).Get(ciPendingSinceKey); ok {
		t.Fatal("ciPendingSinceKey should be cleared after CI success")
	}
}

// TestCIGatePendingTimerClearedOnFailure: a CI failure after a pending
// streak clears the timer before relaunching the agent — a later pending
// streak (post CI-fix push) must not inherit the old deadline.
func TestCIGatePendingTimerClearedOnFailure(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-ci-pending")
	f.prsByPrefix["issue-1-"] = &tracker.PR{Number: 7, Head: "issue-1-foo", HeadSHA: "abc123", HTMLURL: "u"}
	f.ciStatus["abc123"] = tracker.CIStatusFailure

	r := newRunner(t, f, stub(t, "sleep 0.5\ntrue"))
	r.Repo.Prompts = []*config.Prompt{codeWithCIGatePrompt()}

	if err := os.MkdirAll(r.cloneDir(1), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := r.store(1).Set(sessionKey, "agentloop-r-issue-1"); err != nil {
		t.Fatal(err)
	}
	if err := r.store(1).Set(ciPendingSinceKey, now().Add(-5*time.Minute).UTC().Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if _, ok, _ := r.store(1).Get(ciPendingSinceKey); ok {
		t.Fatal("ciPendingSinceKey should be cleared after CI failure")
	}
}

// TestCIGateNoPRYetWaits: when the agent has not opened the PR yet
// (FindPRByBranchPrefix returns nil), the issue stays in CIGateLabel.
func TestCIGateNoPRYetWaits(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-ci-pending")
	// No PR registered.
	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{codeWithCIGatePrompt()}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := labelsOf(f, 1); !contains(got, "loop/code-ci-pending") {
		t.Fatalf("missing PR should leave issue in gate: %v", got)
	}
}

// TestCIGateClosedPREscalates: when no open PR exists but the recorded code PR
// was closed without merging, the gate has nothing left to wait for and the
// issue is escalated to NeedSupervisor instead of waiting forever (issue #458).
func TestCIGateClosedPREscalates(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-ci-pending")
	// No open PR for the prefix, but a code PR was recorded earlier and is
	// now closed (not merged).
	f.prDetails[7] = &tracker.PRDetail{Number: 7, State: "closed", Merged: false}

	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{codeWithCIGatePrompt()}
	if err := r.store(1).Set(codePRNumberKey, "7"); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := labelsOf(f, 1); !contains(got, SupervisorLabel) {
		t.Fatalf("closed-without-merge PR should escalate: %v", got)
	}
	if len(f.comments[1]) == 0 || !strings.Contains(f.comments[1][0], "closed without merging") {
		t.Fatalf("expected a closed-without-merge comment, got %v", f.comments[1])
	}
}

// TestCIGateMergedPRAdvances: when no open PR exists but the recorded code PR
// was merged out from under the gate (e.g. a human merged it directly), the
// issue advances through the normal CI-pass path rather than stranding.
func TestCIGateMergedPRAdvances(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-ci-pending")
	f.prDetails[7] = &tracker.PRDetail{Number: 7, State: "merged", Merged: true}

	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{codeWithCIGatePrompt()}
	if err := r.store(1).Set(codePRNumberKey, "7"); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	got := labelsOf(f, 1)
	if !contains(got, "loop/code-done") || contains(got, SupervisorLabel) {
		t.Fatalf("merged PR should advance to OutputLabel: %v", got)
	}
}

// TestCIGateClosedPRWithoutRecordWaits: when no open PR exists and no code PR
// was ever recorded, the agent may still be opening one — the issue stays in
// the gate (the benign no-PR-yet case must not be escalated). The no-PR
// watchdog records the start of the "gate set, no PR" streak so a later tick
// can decide whether the timeout has been exceeded.
func TestCIGateClosedPRWithoutRecordWaits(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-ci-pending")
	// A closed PR exists on the forge but was never recorded for this issue,
	// so the gate cannot attribute it — treat as "not opened yet".
	f.prDetails[7] = &tracker.PRDetail{Number: 7, State: "closed", Merged: false}

	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{codeWithCIGatePrompt()}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := labelsOf(f, 1); !contains(got, "loop/code-ci-pending") || contains(got, SupervisorLabel) {
		t.Fatalf("no recorded PR should leave issue in gate: %v", got)
	}
	v, ok, err := r.store(1).Get(noCodePRSinceKey)
	if err != nil {
		t.Fatalf("read noCodePRSinceKey: %v", err)
	}
	if !ok || v == "" {
		t.Fatal("first no-PR observation must record noCodePRSinceKey")
	}
}

// TestCIGateNoPRWatchdogWaitsUntilTimeout: once the no-PR watchdog timer is
// set, ticks within the configured timeout window leave the issue in
// CIGateLabel (no comment, no escalation, no double-write of the timer).
func TestCIGateNoPRWatchdogWaitsUntilTimeout(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-ci-pending")
	// No PR registered, no code PR recorded.

	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{codeWithCIGatePrompt()}

	// Seed the timer 10 minutes ago — under the default 30m timeout.
	start := now().Add(-10 * time.Minute).UTC().Format(time.RFC3339)
	if err := r.store(1).Set(noCodePRSinceKey, start); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	got := labelsOf(f, 1)
	if !contains(got, "loop/code-ci-pending") || contains(got, SupervisorLabel) {
		t.Fatalf("within timeout the issue must stay in gate: %v", got)
	}
	if len(f.comments[1]) != 0 {
		t.Fatalf("no comment expected within timeout, got %v", f.comments[1])
	}
	if v, _, _ := r.store(1).Get(noCodePRSinceKey); v != start {
		t.Fatalf("noCodePRSinceKey should not be rewritten on follow-up no-PR ticks: got %q want %q", v, start)
	}
}

// TestCIGateNoPRWatchdogRequeues: the first no-PR timeout re-queues the code
// phase instead of escalating — the issue moves from CIGateLabel back to the
// code InputLabel for a fresh code run, the retry counter increments, the
// watchdog timer is cleared, the session generation is bumped (fresh acpx
// session) and an informational comment is posted with no NeedSupervisor.
// Guards issue #1231: escalating immediately stranded the issue because
// clearing NeedSupervisor left it in the gate and re-armed the watchdog.
func TestCIGateNoPRWatchdogRequeues(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-ci-pending")
	// No PR registered, no code PR recorded.

	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{codeWithCIGatePrompt()}

	genBefore, err := readCounter(r.store(1), sessionGenKey)
	if err != nil {
		t.Fatal(err)
	}

	// Seed the timer well past the default 30m timeout.
	start := now().Add(-2 * time.Hour).UTC().Format(time.RFC3339)
	if err := r.store(1).Set(noCodePRSinceKey, start); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	got := labelsOf(f, 1)
	if contains(got, SupervisorLabel) {
		t.Fatalf("first no-PR timeout must re-queue, not escalate: %v", got)
	}
	if !contains(got, "loop/code") || contains(got, "loop/code-ci-pending") {
		t.Fatalf("no-PR timeout should move issue back to the code InputLabel: %v", got)
	}
	retries, err := readCounter(r.store(1), noCodePRRetriesKey)
	if err != nil {
		t.Fatal(err)
	}
	if retries != 1 {
		t.Fatalf("no-PR retry counter = %d, want 1", retries)
	}
	if _, ok, _ := r.store(1).Get(noCodePRSinceKey); ok {
		t.Fatal("re-queue must clear the no-PR watchdog timer")
	}
	genAfter, err := readCounter(r.store(1), sessionGenKey)
	if err != nil {
		t.Fatal(err)
	}
	if genAfter != genBefore+1 {
		t.Fatalf("session generation = %d, want %d (fresh session on re-queue)", genAfter, genBefore+1)
	}
	if len(f.comments[1]) == 0 {
		t.Fatal("expected an informational re-queue comment")
	}
	if !strings.Contains(f.comments[1][0], "Re-running the code phase") {
		t.Fatalf("comment should explain the re-queue, got %q", f.comments[1][0])
	}
}

// TestCIGateNoPRWatchdogEscalatesAfterBudget: once the no-PR retry budget
// (p.MaxCIFixes) is exhausted the watchdog escalates to NeedSupervisor, and
// the escalation reverts CIGateLabel -> InputLabel so that clearing
// NeedSupervisor re-dispatches the code phase instead of re-entering the gate
// and re-arming the watchdog forever (issue #1231, guards the infinite loop).
func TestCIGateNoPRWatchdogEscalatesAfterBudget(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-ci-pending")
	// No PR registered, no code PR recorded.

	p := codeWithCIGatePrompt()
	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{p}

	// The budget is already spent (MaxCIFixes re-queues have happened).
	if err := r.store(1).Set(noCodePRRetriesKey, strconv.Itoa(p.MaxCIFixes)); err != nil {
		t.Fatal(err)
	}
	// Seed the timer well past the default 30m timeout.
	start := now().Add(-2 * time.Hour).UTC().Format(time.RFC3339)
	if err := r.store(1).Set(noCodePRSinceKey, start); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	got := labelsOf(f, 1)
	if !contains(got, SupervisorLabel) {
		t.Fatalf("exhausted no-PR budget must escalate to NeedSupervisor: %v", got)
	}
	// The infinite-loop regression: escalation must land the issue on the code
	// InputLabel, NOT the gate, so removing NeedSupervisor re-runs the code
	// phase rather than re-arming the no-PR watchdog.
	if contains(got, "loop/code-ci-pending") {
		t.Fatalf("escalation must revert CIGateLabel -> InputLabel: %v", got)
	}
	if !contains(got, "loop/code") {
		t.Fatalf("escalation should leave the issue on the code InputLabel: %v", got)
	}
	if len(f.comments[1]) == 0 {
		t.Fatal("expected a watchdog escalation comment")
	}
	if !strings.Contains(f.comments[1][0], "no PR was opened") {
		t.Fatalf("comment should explain the no-PR timeout, got %q", f.comments[1][0])
	}
}

// TestCIGateMisnamedPREscalatesImmediately: the agent opened its PR on a
// branch without the issue-<N>- prefix (#1492: "fix/1492-..."). No lookup can
// see it, so instead of waiting out the no-PR watchdog and re-running the code
// phase, the gate escalates on the first tick, naming the PR and its branch
// (issue #1499).
func TestCIGateMisnamedPREscalatesImmediately(t *testing.T) {
	f := newFake()
	f.add(1492, "guettli", "open", "loop/code-ci-pending")
	f.prsByNumber[1497] = &fakePR{Number: 1497, Head: "fix/1492-answer-and-advance-label-race"}

	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{codeWithCIGatePrompt()}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	got := labelsOf(f, 1492)
	if !contains(got, SupervisorLabel) {
		t.Fatalf("misnamed PR must escalate at once: %v", got)
	}
	if contains(got, "loop/code") {
		t.Fatalf("misnamed PR must not re-queue the code phase: %v", got)
	}
	if retries, _ := readCounter(r.store(1492), noCodePRRetriesKey); retries != 0 {
		t.Fatalf("no-PR retry counter = %d, want 0", retries)
	}
	if len(f.comments[1492]) == 0 {
		t.Fatal("expected an escalation comment")
	}
	for _, want := range []string{"PR #1497", `"fix/1492-answer-and-advance-label-race"`, `"issue-1492-"`} {
		if !strings.Contains(f.comments[1492][0], want) {
			t.Fatalf("comment should mention %s, got %q", want, f.comments[1492][0])
		}
	}
}

// TestCIGateMisnamedPRIgnoredWhenPrefixedPRExists: a stray "fix/<N>-..." PR
// does not escalate an issue whose real code PR is on an issue-<N>- branch —
// the check only runs once the prefix lookup came back empty (issue #1499).
func TestCIGateMisnamedPRIgnoredWhenPrefixedPRExists(t *testing.T) {
	f := newFake()
	f.add(1492, "guettli", "open", "loop/code-ci-pending")
	f.prsByNumber[1497] = &fakePR{Number: 1497, Head: "fix/1492-answer-and-advance-label-race"}
	f.prsByPrefix["issue-1492-"] = &tracker.PR{Number: 1498, Head: "issue-1492-answer-and-advance-label-race", HeadSHA: "abc"}
	f.ciStatus["abc"] = tracker.CIStatusPending

	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{codeWithCIGatePrompt()}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := labelsOf(f, 1492); contains(got, SupervisorLabel) {
		t.Fatalf("a prefixed code PR exists, so the stray PR must not escalate: %v", got)
	}
}

// TestCIGateUnrelatedPRBranchesIgnored: branches that merely contain the issue
// number inside another token, or belong to another issue, are not mistaken
// for a misnamed code PR — the no-PR watchdog keeps waiting (issue #1499).
func TestCIGateUnrelatedPRBranchesIgnored(t *testing.T) {
	f := newFake()
	f.add(2, "guettli", "open", "loop/code-ci-pending")
	for i, head := range []string{
		"renovate/go-1.2", "renovate/node-2", "dependabot/npm_and_yarn/foo-2", "revert-2-fix/x",
		"release/v2", "issue-12-slug", "issue-3-fix-2-things", "fix/22-x",
	} {
		f.prsByNumber[100+i] = &fakePR{Number: 100 + i, Head: head}
	}

	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{codeWithCIGatePrompt()}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := labelsOf(f, 2); !contains(got, "loop/code-ci-pending") || contains(got, SupervisorLabel) {
		t.Fatalf("unrelated PR branches must leave the issue waiting in the gate: %v", got)
	}
	if len(f.comments[2]) != 0 {
		t.Fatalf("no comment expected, got %v", f.comments[2])
	}
}

// TestCIGateNoPRSupervisorParkMarkerSet: a gate issue skipped for carrying
// SupervisorLabel gets the supervisor-parked marker recorded, so that a later
// clear of the label can be treated as an explicit retry request. The issue is
// otherwise untouched — still parked, no re-queue, no comment (issue #1233).
func TestCIGateNoPRSupervisorParkMarkerSet(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-ci-pending", SupervisorLabel)
	// No PR registered, no code PR recorded.

	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{codeWithCIGatePrompt()}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if _, ok, _ := r.store(1).Get(noCodePRSupervisorParkedKey); !ok {
		t.Fatal("a supervisor-parked gate issue must record the retry-now marker")
	}
	got := labelsOf(f, 1)
	if !contains(got, "loop/code-ci-pending") || !contains(got, SupervisorLabel) {
		t.Fatalf("a supervisor-parked gate issue must be left untouched: %v", got)
	}
	if len(f.comments[1]) != 0 {
		t.Fatalf("a supervisor-parked gate issue must not be commented on: %v", f.comments[1])
	}
}

// TestCIGateNoPRSupervisorClearedRetriesImmediately: once an operator clears
// SupervisorLabel from a no-PR gate issue, the recorded supervisor-parked
// marker makes the no-PR watchdog re-queue the code phase THIS tick — without
// re-arming and waiting a fresh ciPendingTimeout. No noCodePRSinceKey is seeded
// (and the default 30m timeout is untouched), so a re-queue proves the wait was
// bypassed. The marker is consumed (issue #1233).
func TestCIGateNoPRSupervisorClearedRetriesImmediately(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-ci-pending")
	// No PR, no code PR recorded, and NO no-PR timer seeded — the marker alone
	// must drive the immediate re-queue.

	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{codeWithCIGatePrompt()}
	if err := r.store(1).Set(noCodePRSupervisorParkedKey, "1"); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	got := labelsOf(f, 1)
	if contains(got, SupervisorLabel) {
		t.Fatalf("operator-cleared retry must re-queue, not escalate: %v", got)
	}
	if !contains(got, "loop/code") || contains(got, "loop/code-ci-pending") {
		t.Fatalf("operator-cleared retry should move the issue back to the code InputLabel: %v", got)
	}
	retries, err := readCounter(r.store(1), noCodePRRetriesKey)
	if err != nil {
		t.Fatal(err)
	}
	if retries != 1 {
		t.Fatalf("no-PR retry counter = %d, want 1", retries)
	}
	if _, ok, _ := r.store(1).Get(noCodePRSupervisorParkedKey); ok {
		t.Fatal("the supervisor-parked marker must be consumed by the re-queue")
	}
	if _, ok, _ := r.store(1).Get(noCodePRSinceKey); ok {
		t.Fatal("re-queue must not leave a no-PR watchdog timer behind")
	}
}

// TestCIGateNoPRSupervisorClearedRespectsBudget: the operator-cleared immediate
// retry is still bounded by p.MaxCIFixes. With the budget already spent, a
// cleared marker escalates to NeedSupervisor (reverting CIGateLabel ->
// InputLabel) rather than re-queueing forever on every clear (issue #1233).
func TestCIGateNoPRSupervisorClearedRespectsBudget(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-ci-pending")

	p := codeWithCIGatePrompt()
	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{p}
	if err := r.store(1).Set(noCodePRSupervisorParkedKey, "1"); err != nil {
		t.Fatal(err)
	}
	if err := r.store(1).Set(noCodePRRetriesKey, strconv.Itoa(p.MaxCIFixes)); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	got := labelsOf(f, 1)
	if !contains(got, SupervisorLabel) {
		t.Fatalf("exhausted budget must escalate even on an operator-cleared retry: %v", got)
	}
	if contains(got, "loop/code-ci-pending") {
		t.Fatalf("escalation must revert CIGateLabel -> InputLabel: %v", got)
	}
	if !contains(got, "loop/code") {
		t.Fatalf("escalation should leave the issue on the code InputLabel: %v", got)
	}
	if _, ok, _ := r.store(1).Get(noCodePRSupervisorParkedKey); ok {
		t.Fatal("escalation cleanup must clear the supervisor-parked marker")
	}
}

// TestCIGateNoPRSupervisorParkSkippedWhenWatchdogDisabled: with the no-PR
// watchdog disabled (CIPendingTimeout=0) the supervisor-parked marker must not
// be recorded — the consumer returns early, so a marker would only accumulate
// and never fire (issue #1233, F3).
func TestCIGateNoPRSupervisorParkSkippedWhenWatchdogDisabled(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-ci-pending", SupervisorLabel)

	p := codeWithCIGatePrompt()
	p.CIPendingTimeout = 0
	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{p}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if _, ok, _ := r.store(1).Get(noCodePRSupervisorParkedKey); ok {
		t.Fatal("watchdog disabled: the supervisor-parked marker must not be set")
	}
}

// TestHoldForCIClearsStaleNoPRState: a fresh entry into the CI gate must drop a
// stale supervisor-parked marker and no-PR timer left by an earlier gate
// sojourn, so a marker from a previous escalation cannot mis-fire an immediate
// re-queue against a new run — while the retry BUDGET is preserved so re-queues
// stay bounded (issue #1233, F1).
func TestHoldForCIClearsStaleNoPRState(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-in-process")

	p := codeWithCIGatePrompt()
	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{p}

	// Stale state from a previous gate sojourn.
	if err := r.store(1).Set(noCodePRSupervisorParkedKey, "1"); err != nil {
		t.Fatal(err)
	}
	if err := r.store(1).Set(noCodePRSinceKey, now().Add(-2*time.Hour).UTC().Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}
	if err := r.store(1).Set(noCodePRRetriesKey, "1"); err != nil {
		t.Fatal(err)
	}

	issue, err := f.GetIssue(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}
	r.stats = newTickStats() // holdForCI records a tick stat; Run normally seeds this.
	if err := r.holdForCI(context.Background(), p, issue, agent.Result{}); err != nil {
		t.Fatalf("holdForCI: %v", err)
	}

	if _, ok, _ := r.store(1).Get(noCodePRSupervisorParkedKey); ok {
		t.Fatal("holdForCI must clear the stale supervisor-parked marker")
	}
	if _, ok, _ := r.store(1).Get(noCodePRSinceKey); ok {
		t.Fatal("holdForCI must clear the stale no-PR watchdog timer")
	}
	if v, ok, _ := r.store(1).Get(noCodePRRetriesKey); !ok || v != "1" {
		t.Fatalf("holdForCI must preserve the re-queue budget: got %q ok=%v, want \"1\" true", v, ok)
	}
}

// TestCIGatePendingEscalationKeepsGateLabel: an escalation from a genuine
// CI-pending timeout (a PR exists and its CI stayed pending) must still
// preserve CIGateLabel — the CIGateLabel -> InputLabel revert is scoped to the
// no-PR path only (issue #1231).
func TestCIGatePendingEscalationKeepsGateLabel(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-ci-pending")
	f.prsByPrefix["issue-1-"] = &tracker.PR{Number: 7, Head: "issue-1-foo", HeadSHA: "abc123", HTMLURL: "u"}
	f.ciStatus["abc123"] = tracker.CIStatusPending

	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{codeWithCIGatePrompt()}

	// Seed the CI-pending timer well past the default 30m timeout.
	if err := r.store(1).Set(ciPendingSinceKey, now().Add(-2*time.Hour).UTC().Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	got := labelsOf(f, 1)
	if !contains(got, SupervisorLabel) {
		t.Fatalf("timed-out CI-pending gate must escalate: %v", got)
	}
	if !contains(got, "loop/code-ci-pending") {
		t.Fatalf("CI-pending escalation must preserve CIGateLabel: %v", got)
	}
}

// TestCIGateNoPRWatchdogDisabled: CIPendingTimeout=0 preserves the
// pre-watchdog "wait forever" behaviour — no timer is written and no
// escalation happens regardless of how long the gate has been set without
// a PR (matches the pending-CI path's escape hatch).
func TestCIGateNoPRWatchdogDisabled(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-ci-pending")
	// No PR registered, no code PR recorded.

	p := codeWithCIGatePrompt()
	p.CIPendingTimeout = 0
	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{p}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := labelsOf(f, 1); !contains(got, "loop/code-ci-pending") || contains(got, SupervisorLabel) {
		t.Fatalf("watchdog disabled: issue must stay in gate, got %v", got)
	}
	if _, ok, _ := r.store(1).Get(noCodePRSinceKey); ok {
		t.Fatal("watchdog disabled: noCodePRSinceKey must not be written")
	}
}

// TestCIGateNoPRTimerClearedOnceRecorded: a no-PR tick sets the timer, then a
// subsequent tick that finds an open PR (recordCodePR path) clears the timer —
// so a future re-entry to the "no PR yet" state starts with a fresh deadline
// instead of inheriting the stale one.
func TestCIGateNoPRTimerClearedOnceRecorded(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-ci-pending")

	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{codeWithCIGatePrompt()}

	// First tick: no PR yet, timer gets written.
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run 1: %v", err)
	}
	if _, ok, _ := r.store(1).Get(noCodePRSinceKey); !ok {
		t.Fatal("first no-PR tick must set noCodePRSinceKey")
	}

	// Second tick: the agent has now opened a PR. The stats accumulate across
	// ticks in tests, so drain any prior state via a fresh scan and let the
	// pending-CI (no ciStatus set) path drive the recordCodePR clear.
	f.prsByPrefix["issue-1-"] = &tracker.PR{Number: 7, Head: "issue-1-foo", HeadSHA: "abc123"}
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run 2: %v", err)
	}
	if _, ok, _ := r.store(1).Get(noCodePRSinceKey); ok {
		t.Fatal("noCodePRSinceKey should be cleared once a PR is discovered")
	}
}

// TestCIGateNoPRTimerClearedOnMergedPR: a no-PR tick sets the timer, then a
// subsequent tick where the recorded PR resolves to merged clears the timer
// on the way through handleCIPass.
func TestCIGateNoPRTimerClearedOnMergedPR(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-ci-pending")
	f.prDetails[7] = &tracker.PRDetail{Number: 7, State: "merged", Merged: true}

	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{codeWithCIGatePrompt()}
	if err := r.store(1).Set(codePRNumberKey, "7"); err != nil {
		t.Fatal(err)
	}
	if err := r.store(1).Set(noCodePRSinceKey, now().Add(-5*time.Minute).UTC().Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if _, ok, _ := r.store(1).Get(noCodePRSinceKey); ok {
		t.Fatal("noCodePRSinceKey should be cleared after merged-PR advance")
	}
}

// TestCIGateFailRelaunches: a failing CI run resumes the same acpx session,
// bumps ciFixAttemptsKey and moves the issue back to InProcessLabel.
func TestCIGateFailRelaunches(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-ci-pending")
	f.prsByPrefix["issue-1-"] = &tracker.PR{Number: 7, Head: "issue-1-foo", HeadSHA: "abc123", HTMLURL: "u"}
	f.ciStatus["abc123"] = tracker.CIStatusFailure

	r := newRunner(t, f, stub(t, "sleep 0.5\ntrue"))
	r.Repo.Prompts = []*config.Prompt{codeWithCIGatePrompt()}

	if err := os.MkdirAll(r.cloneDir(1), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := r.store(1).Set(sessionKey, "agentloop-r-issue-1"); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	got := labelsOf(f, 1)
	if !contains(got, "loop/code-in-process") || contains(got, SupervisorLabel) {
		t.Fatalf("CI failure should relaunch into in-process: %v", got)
	}
	if v, ok, _ := r.store(1).Get(ciFixAttemptsKey); !ok || v != "1" {
		t.Fatalf("ciFixAttempts = (%q, %v), want (\"1\", true)", v, ok)
	}
	if _, ok, _ := lock.Read(r.lockPath(1)); !ok {
		t.Fatal("lock should be written for the relaunched agent")
	}
	if rs := latestRunStatus(t, r, 1); rs == "" || !strings.Contains(rs, "attempt 1/") {
		t.Fatalf("expected an attempt-N/CAP run-status note, got %q", rs)
	}
	// restartsKey (process-crash budget) must not be touched.
	if v, ok, _ := r.store(1).Get(restartsKey); ok {
		t.Fatalf("restarts counter should stay untouched, got %q", v)
	}
}

// TestCIGateFailEscalatesAtCap: a CI failure when the CI-fix budget is
// already exhausted escalates to NeedSupervisor instead of relaunching.
func TestCIGateFailEscalatesAtCap(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-ci-pending")
	f.prsByPrefix["issue-1-"] = &tracker.PR{Number: 7, Head: "issue-1-foo", HeadSHA: "abc123", HTMLURL: "u"}
	f.ciStatus["abc123"] = tracker.CIStatusFailure

	r := newRunner(t, f, "")
	p := codeWithCIGatePrompt()
	p.MaxCIFixes = 2
	r.Repo.Prompts = []*config.Prompt{p}

	if err := r.store(1).Set(sessionKey, "agentloop-r-issue-1"); err != nil {
		t.Fatal(err)
	}
	if err := r.store(1).Set(ciFixAttemptsKey, "2"); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := labelsOf(f, 1); !contains(got, SupervisorLabel) {
		t.Fatalf("at-cap CI failure should escalate: %v", got)
	}
	if len(f.comments[1]) == 0 || !strings.Contains(f.comments[1][0], "budget exhausted") {
		t.Fatalf("expected a budget-exhausted comment, got %v", f.comments[1])
	}
}

// TestCIGateFailWithoutSessionRelaunches: a CI-pending issue with no stored
// sessionKey (e.g. reached the CI-gate via adoption or a manual relabel
// rather than via holdForCI) is still relaunched, because the acpx session
// name is deterministic. The relaunch re-records sessionKey for downstream
// code paths (issue #578).
func TestCIGateFailWithoutSessionRelaunches(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-ci-pending")
	f.prsByPrefix["issue-1-"] = &tracker.PR{Number: 7, Head: "issue-1-foo", HeadSHA: "abc123", HTMLURL: "u"}
	f.ciStatus["abc123"] = tracker.CIStatusFailure

	r := newRunner(t, f, stub(t, "sleep 0.5\ntrue"))
	r.Repo.Prompts = []*config.Prompt{codeWithCIGatePrompt()}

	if err := os.MkdirAll(r.cloneDir(1), 0o755); err != nil {
		t.Fatal(err)
	}
	// No sessionKey set.

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	got := labelsOf(f, 1)
	if !contains(got, "loop/code-in-process") || contains(got, SupervisorLabel) {
		t.Fatalf("CI failure without stored session should relaunch, not escalate: %v", got)
	}
	if v, ok, _ := r.store(1).Get(ciFixAttemptsKey); !ok || v != "1" {
		t.Fatalf("ciFixAttempts = (%q, %v), want (\"1\", true)", v, ok)
	}
	if _, ok, _ := lock.Read(r.lockPath(1)); !ok {
		t.Fatal("lock should be written for the relaunched agent")
	}
	want := r.sessionName(1, healScope(codeWithCIGatePrompt()))
	if v, ok, _ := r.store(1).Get(sessionKey); !ok || v != want {
		t.Fatalf("sessionKey = (%q, %v), want (%q, true)", v, ok, want)
	}
}

// TestCIGateFixSyncsBranchFirst: the CI-fix relaunch syncs the PR branch
// with the base branch before resuming, so the resumed agent fixes against
// up-to-date code rather than a stale tree.
func TestCIGateFixSyncsBranchFirst(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-ci-pending")
	f.prsByPrefix["issue-1-"] = &tracker.PR{Number: 7, Head: "issue-1-foo", HeadSHA: "abc123", HTMLURL: "u"}
	f.ciStatus["abc123"] = tracker.CIStatusFailure

	r := newRunner(t, f, stub(t, "sleep 0.5\ntrue"))
	r.Repo.Prompts = []*config.Prompt{codeWithCIGatePrompt()}

	var syncedDir string
	r.SyncBranch = func(_ context.Context, dir string) error {
		syncedDir = dir
		return nil
	}

	if err := os.MkdirAll(r.cloneDir(1), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := r.store(1).Set(sessionKey, "agentloop-r-issue-1"); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if syncedDir != r.cloneDir(1) {
		t.Fatalf("SyncBranch called with %q, want %q", syncedDir, r.cloneDir(1))
	}
	if got := labelsOf(f, 1); !contains(got, "loop/code-in-process") || contains(got, SupervisorLabel) {
		t.Fatalf("CI fix with successful sync should move to in-process: %v", got)
	}
}

// TestCIGateFixSyncConflictRoutesToConflictFix: when SyncBranch errors during
// a CI-fix relaunch AND the working tree has unmerged paths (the canonical
// merge-conflict signal), the loop routes the issue to the conflict-fix
// relaunch instead of escalating. The CI-fix counter is untouched; the
// conflict-fix counter is bumped (issue #294).
func TestCIGateFixSyncConflictRoutesToConflictFix(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-ci-pending")
	f.prsByPrefix["issue-1-"] = &tracker.PR{Number: 7, Head: "issue-1-foo", HeadSHA: "abc123", HTMLURL: "u"}
	f.ciStatus["abc123"] = tracker.CIStatusFailure

	r := newRunner(t, f, stub(t, "sleep 0.5\ntrue"))
	r.Repo.Prompts = []*config.Prompt{codeWithCIGatePrompt()}
	r.SyncBranch = func(context.Context, string) error {
		return fmt.Errorf("merge main failed: conflict")
	}
	var aborted bool
	r.HasUnmergedPaths = func(string) (bool, error) { return true, nil }
	r.AbortMerge = func(context.Context, string) error { aborted = true; return nil }

	if err := os.MkdirAll(r.cloneDir(1), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := r.store(1).Set(sessionKey, "agentloop-r-issue-1"); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := labelsOf(f, 1); !contains(got, "loop/code-in-process") || contains(got, SupervisorLabel) {
		t.Fatalf("sync conflict during CI fix should route to conflict-fix relaunch: %v", got)
	}
	if !aborted {
		t.Fatal("AbortMerge must be called before the conflict-fix relaunch so the agent starts from a clean tree")
	}
	if v, _, _ := r.store(1).Get(ciFixAttemptsKey); v != "" {
		t.Fatalf("ciFixAttempts must not be bumped on a sync conflict, got %q", v)
	}
	if v, ok, _ := r.store(1).Get(conflictFixAttemptsKey); !ok || v != "1" {
		t.Fatalf("conflictFixAttempts = (%q, %v), want (\"1\", true)", v, ok)
	}
	if len(f.comments[1]) == 0 || !strings.Contains(f.comments[1][0], "merge conflict") {
		t.Fatalf("expected a merge-conflict relaunch comment, got %v", f.comments[1])
	}
}

// TestCIGateFixSyncTransientErrorRetries: a SyncBranch failure with NO
// unmerged paths (network/fetch error, not a real merge conflict) is treated
// as transient. The issue stays in the CI gate, neither counter is bumped,
// and no NeedSupervisor escalation happens — the next tick can retry.
func TestCIGateFixSyncTransientErrorRetries(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-ci-pending")
	f.prsByPrefix["issue-1-"] = &tracker.PR{Number: 7, Head: "issue-1-foo", HeadSHA: "abc123", HTMLURL: "u"}
	f.ciStatus["abc123"] = tracker.CIStatusFailure

	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{codeWithCIGatePrompt()}
	r.SyncBranch = func(context.Context, string) error {
		return fmt.Errorf("fetch origin: temporary network error")
	}
	r.HasUnmergedPaths = func(string) (bool, error) { return false, nil }

	if err := os.MkdirAll(r.cloneDir(1), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := r.store(1).Set(sessionKey, "agentloop-r-issue-1"); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := labelsOf(f, 1); !contains(got, "loop/code-ci-pending") || contains(got, SupervisorLabel) {
		t.Fatalf("transient sync error must leave the issue in the CI gate, got %v", got)
	}
	if v, _, _ := r.store(1).Get(ciFixAttemptsKey); v != "" {
		t.Fatalf("ciFixAttempts must not be bumped on a transient sync error, got %q", v)
	}
	if v, _, _ := r.store(1).Get(conflictFixAttemptsKey); v != "" {
		t.Fatalf("conflictFixAttempts must not be bumped on a transient sync error, got %q", v)
	}
	for _, c := range f.comments[1] {
		if strings.Contains(c, "budget exhausted") || strings.Contains(c, "syncing the local branch failed") {
			t.Fatalf("transient sync error must not post an escalation comment, got %q", c)
		}
	}
}

// TestCIGateConflictRelaunches: a CI-gate PR with MergeableNo is healed by
// the loop — the conflict-fix relaunch fires before the CI-status check, so
// a PR that fell behind base while CI was still pending no longer sits
// waiting for the watchdog to escalate it (issue #294).
func TestCIGateConflictRelaunches(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-ci-pending")
	f.prsByPrefix["issue-1-"] = &tracker.PR{Number: 7, Head: "issue-1-foo", HeadSHA: "abc123", HTMLURL: "https://fake.example/pr/7"}
	// CI is still pending: with the conflict-aware path, CI status no longer
	// matters once the loop sees MergeableNo on the PR.
	f.prDetails[7] = &tracker.PRDetail{
		Number: 7, State: "open", Mergeability: tracker.MergeableNo,
		Head: "issue-1-foo", Base: "main", HTMLURL: "https://fake.example/pr/7",
	}

	r := newRunner(t, f, stub(t, "sleep 0.5\ntrue"))
	r.Repo.Prompts = []*config.Prompt{codeWithCIGatePrompt()}

	if err := os.MkdirAll(r.cloneDir(1), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := r.store(1).Set(sessionKey, "agentloop-r-issue-1"); err != nil {
		t.Fatal(err)
	}
	// Pre-seed a stale pending-since timer to confirm the conflict-fix path
	// clears it (otherwise a healed-and-re-pending PR would inherit the old
	// deadline and risk a premature watchdog escalation).
	if err := r.store(1).Set(ciPendingSinceKey, now().Add(-5*time.Minute).UTC().Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := labelsOf(f, 1); !contains(got, "loop/code-in-process") || contains(got, SupervisorLabel) {
		t.Fatalf("MergeableNo in CI gate should relaunch into in-process, got %v", got)
	}
	if v, ok, _ := r.store(1).Get(conflictFixAttemptsKey); !ok || v != "1" {
		t.Fatalf("conflictFixAttempts = (%q, %v), want (\"1\", true)", v, ok)
	}
	if v, _, _ := r.store(1).Get(ciFixAttemptsKey); v != "" {
		t.Fatalf("ciFixAttempts must not be touched by a conflict-fix relaunch, got %q", v)
	}
	if _, ok, _ := r.store(1).Get(ciPendingSinceKey); ok {
		t.Fatal("ciPendingSinceKey should be cleared when the conflict-fix relaunch fires")
	}
	if _, ok, _ := lock.Read(r.lockPath(1)); !ok {
		t.Fatal("lock should be written for the relaunched agent")
	}
	if len(f.comments[1]) == 0 || !strings.Contains(f.comments[1][0], "merge conflict") {
		t.Fatalf("expected a merge-conflict relaunch comment, got %v", f.comments[1])
	}
}

// TestCIGateConflictBudgetEscalates: the conflict-fix budget exhausted in
// the CI-gate path escalates to NeedSupervisor with a clear comment, mirror
// of the same behaviour pollAutoMerge enforces in the OutputLabel state.
func TestCIGateConflictBudgetEscalates(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-ci-pending")
	f.prsByPrefix["issue-1-"] = &tracker.PR{Number: 7, Head: "issue-1-foo", HeadSHA: "abc123", HTMLURL: "u"}
	f.prDetails[7] = &tracker.PRDetail{
		Number: 7, State: "open", Mergeability: tracker.MergeableNo,
		Head: "issue-1-foo", Base: "main", HTMLURL: "u",
	}

	r := newRunner(t, f, "")
	p := codeWithCIGatePrompt()
	p.MaxConflictFixes = 2
	r.Repo.Prompts = []*config.Prompt{p}

	if err := r.store(1).Set(sessionKey, "agentloop-r-issue-1"); err != nil {
		t.Fatal(err)
	}
	if err := r.store(1).Set(conflictFixAttemptsKey, "2"); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := labelsOf(f, 1); !contains(got, SupervisorLabel) {
		t.Fatalf("at-cap conflict-fix should escalate, got %v", got)
	}
	if len(f.comments[1]) == 0 || !strings.Contains(f.comments[1][0], "budget exhausted") {
		t.Fatalf("expected a budget-exhausted comment, got %v", f.comments[1])
	}
}

// TestCIGateUnknownMergeabilityWaits: a CI-gate PR whose mergeability is
// UNKNOWN does NOT trigger a conflict-fix relaunch — the loop waits and the
// unknown-poll counter is incremented so an eventual nudge can fire (issue
// #218 tuning carried through to the CI-gate state).
func TestCIGateUnknownMergeabilityWaits(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-ci-pending")
	f.prsByPrefix["issue-1-"] = &tracker.PR{Number: 7, Head: "issue-1-foo", HeadSHA: "abc123", HTMLURL: "u"}
	f.prDetails[7] = &tracker.PRDetail{
		Number: 7, State: "open", Mergeability: tracker.MergeableUnknown,
		Head: "issue-1-foo", Base: "main", HTMLURL: "u",
	}

	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{codeWithCIGatePrompt()}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := labelsOf(f, 1); !contains(got, "loop/code-ci-pending") || contains(got, SupervisorLabel) {
		t.Fatalf("UNKNOWN mergeability should leave the issue in the gate, got %v", got)
	}
	if v, ok, _ := r.store(1).Get(unknownMergeabilityCountKey); !ok || v != "1" {
		t.Fatalf("unknownMergeabilityCount = (%q, %v), want (\"1\", true)", v, ok)
	}
	if v, _, _ := r.store(1).Get(conflictFixAttemptsKey); v != "" {
		t.Fatalf("conflictFixAttempts must not be bumped on UNKNOWN, got %q", v)
	}
}

// TestCIGateUnknownMergeabilityNudgesAfterCap: once the unknown-poll counter
// reaches MaxUnknownMergeabilityPolls, the loop falls through to the
// MergeableNo branch and resumes the agent to push a merge-base-in commit,
// which doubles as the forge-side recompute nudge.
func TestCIGateUnknownMergeabilityNudgesAfterCap(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-ci-pending")
	f.prsByPrefix["issue-1-"] = &tracker.PR{Number: 7, Head: "issue-1-foo", HeadSHA: "abc123", HTMLURL: "u"}
	f.prDetails[7] = &tracker.PRDetail{
		Number: 7, State: "open", Mergeability: tracker.MergeableUnknown,
		Head: "issue-1-foo", Base: "main", HTMLURL: "u",
	}

	r := newRunner(t, f, stub(t, "sleep 0.5\ntrue"))
	p := codeWithCIGatePrompt()
	p.MaxUnknownMergeabilityPolls = 2
	r.Repo.Prompts = []*config.Prompt{p}

	if err := os.MkdirAll(r.cloneDir(1), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := r.store(1).Set(sessionKey, "agentloop-r-issue-1"); err != nil {
		t.Fatal(err)
	}
	// Already at cap-1; this tick lands on cap and triggers the nudge.
	if err := r.store(1).Set(unknownMergeabilityCountKey, "1"); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := labelsOf(f, 1); !contains(got, "loop/code-in-process") {
		t.Fatalf("UNKNOWN past the cap should nudge into in-process, got %v", got)
	}
	if v, ok, _ := r.store(1).Get(conflictFixAttemptsKey); !ok || v != "1" {
		t.Fatalf("conflictFixAttempts = (%q, %v), want (\"1\", true)", v, ok)
	}
	if _, ok, _ := r.store(1).Get(unknownMergeabilityCountKey); ok {
		t.Fatal("unknownMergeabilityCount should be cleared when the nudge fires")
	}
}

// TestCIGateMergeableYesPropagatesToCI: a healthy CI-gate PR (MergeableYes)
// is not short-circuited by the mergeability inspection — the CI-status
// switch runs and advances/holds/relaunches as before.
func TestCIGateMergeableYesPropagatesToCI(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-ci-pending")
	f.prsByPrefix["issue-1-"] = &tracker.PR{Number: 7, Head: "issue-1-foo", HeadSHA: "abc123", HTMLURL: "u"}
	f.prDetails[7] = &tracker.PRDetail{
		Number: 7, State: "open", Mergeability: tracker.MergeableYes,
		Head: "issue-1-foo", Base: "main", HTMLURL: "u",
	}
	f.ciStatus["abc123"] = tracker.CIStatusSuccess

	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{codeWithCIGatePrompt()}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := labelsOf(f, 1); !contains(got, "loop/code-done") {
		t.Fatalf("CI success on a mergeable PR should advance to OutputLabel, got %v", got)
	}
}

// TestCIGateMergeableYesResetsConflictFixBudget: when handleCIGateMergeability
// observes a PR as MergeableYes, any previously-burned conflict-fix attempts
// are cleared so the next conflict caused by a later base-branch advance gets
// its own fresh MaxConflictFixes budget instead of inheriting the lifetime
// count of the previous conflict (issue #524). Mirrors the equivalent reset
// in pollAutoMerge.
func TestCIGateMergeableYesResetsConflictFixBudget(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-ci-pending")
	f.prsByPrefix["issue-1-"] = &tracker.PR{Number: 7, Head: "issue-1-foo", HeadSHA: "abc123", HTMLURL: "u"}
	f.prDetails[7] = &tracker.PRDetail{
		Number: 7, State: "open", Mergeability: tracker.MergeableYes,
		Head: "issue-1-foo", Base: "main", HTMLURL: "u",
	}
	f.ciStatus["abc123"] = tracker.CIStatusPending

	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{codeWithCIGatePrompt()}

	// Two prior conflict-fix attempts (out of the default 3) have already
	// been burned by an earlier base-advance conflict.
	if err := r.store(1).Set(conflictFixAttemptsKey, "2"); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if v, ok, _ := r.store(1).Get(conflictFixAttemptsKey); ok && v != "" && v != "0" {
		t.Fatalf("conflictFixAttempts should be cleared on MergeableYes, got %q", v)
	}
}

// TestCIGateLabelEnsured: the CI gate label is created at run start, the
// same way the other managed labels are.
func TestCIGateLabelEnsured(t *testing.T) {
	f := newFake()
	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{codeWithCIGatePrompt()}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !f.ensured["loop/code-ci-pending"] {
		t.Fatal("CIGateLabel must be ensured")
	}
}

// gatedSelfRetriggerPrompt models a user-written prompt that opts in to the
// CI gate with CIPassLabel pointing back at its own InputLabel — so a CI pass
// re-triggers the prompt under the same session for a follow-up action.
func gatedSelfRetriggerPrompt() *config.Prompt {
	return &config.Prompt{
		Name:           "gated",
		InputLabel:     "loop/gated",
		InProcessLabel: "loop/gated-in-process",
		OutputLabel:    "loop/gated-done",
		CIGateLabel:    "loop/gated-ci-pending",
		CIPassLabel:    "loop/gated",
		MaxCIFixes:     config.DefaultMaxCIFixes,
		OpenOnly:       true,
		Concurrency:    1,
		Timeout:        config.DefaultTimeout,
		MaxRestarts:    config.DefaultMaxRestarts,
		Routes:         map[string]string{"done": "loop/gated-done"},
		Body:           "do the gated thing",
	}
}

// TestCIGatePassReroutesToCIPassLabel: when a prompt declares CIPassLabel, a
// CI pass moves the issue there (re-triggering the same prompt) instead of
// advancing to OutputLabel, and the per-issue clone + session survive so the
// resumed agent picks up where it left off.
func TestCIGatePassReroutesToCIPassLabel(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/gated-ci-pending")
	f.prsByPrefix["issue-1-"] = &tracker.PR{Number: 7, Head: "issue-1-foo", HeadSHA: "abc123", HTMLURL: "u"}
	f.ciStatus["abc123"] = tracker.CIStatusSuccess

	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{gatedSelfRetriggerPrompt()}

	if err := os.MkdirAll(r.cloneDir(1), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := r.store(1).Set(sessionKey, "agentloop-r-issue-1"); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	got := labelsOf(f, 1)
	// CI pass routes back to InputLabel; start() may pick the issue up in the
	// same tick and move it to InProcessLabel, but it must not advance to
	// OutputLabel and the gate label must be cleared.
	if contains(got, "loop/gated-done") {
		t.Fatalf("CI pass with CIPassLabel must not advance to OutputLabel: %v", got)
	}
	if contains(got, "loop/gated-ci-pending") {
		t.Fatalf("CI pass should leave the gate label: %v", got)
	}
	if !contains(got, "loop/gated") && !contains(got, "loop/gated-in-process") {
		t.Fatalf("CI pass should route to CIPassLabel (or onward into in-process): %v", got)
	}
	// Clone and session must survive so the re-triggered agent has its prior
	// workspace and acpx session.
	if _, err := os.Stat(r.cloneDir(1)); err != nil {
		t.Fatalf("clone dir should survive CI pass with CIPassLabel: %v", err)
	}
	if v, ok, _ := r.store(1).Get(sessionKey); !ok || v == "" {
		t.Fatal("sessionKey should survive CI pass with CIPassLabel")
	}
}

// TestRunFinishPublishesPlanPRForPlanPrompt: when the plan prompt's
// UpdateIssueBody is true, a successful run upserts the plan markdown
// into a managed block inside the issue body itself (#432). No PR is
// opened. A re-trigger overwrites the same block in place.
func TestRunFinishPublishesPlanPRForPlanPrompt(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	// Replace the bare "B" placeholder add() inserts with realistic
	// maintainer prose so the splice has something to preserve.
	f.issues[1].Body = "Original request from the maintainer.\n"

	r := newRunner(t, f, "")
	planP := planPrompt()
	planP.UpdateIssueBody = true
	r.Repo.Prompts = []*config.Prompt{planP}

	if err := lock.Write(r.lockPath(1), lock.Info{PID: 4000000, Match: "node"}); err != nil {
		t.Fatal(err)
	}
	runDir, err := r.store(1).CreateRun(now())
	if err != nil {
		t.Fatal(err)
	}
	out := `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"first plan"}}}}
{"jsonrpc":"2.0","id":"1","result":{"stopReason":"end_turn"}}
`
	if err := os.WriteFile(filepath.Join(runDir, agent.OutputFile), []byte(out), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	if len(f.comments[1]) != 0 {
		t.Fatalf("plan flow must not post the plan as an issue comment, got %v", f.comments[1])
	}

	// No PR must be opened by the plan flow — the plan lives in the issue
	// body now.
	if len(f.prsByNumber) != 0 {
		t.Fatalf("plan flow must not open a PR, got %d", len(f.prsByNumber))
	}

	// The issue body keeps the maintainer prose and gains the plan markdown
	// inside the agentloop:plan section markers, placed at the top of the
	// body so the plan is visible before the maintainer text.
	body := f.issues[1].Body
	if !strings.Contains(body, "Original request from the maintainer.") {
		t.Fatalf("maintainer text must be preserved, body=%q", body)
	}
	if !strings.Contains(body, "first plan") {
		t.Errorf("expected plan markdown %q in body, got %q", "first plan", body)
	}
	openTag := "<!-- agentloop:plan -->"
	closeTag := "<!-- /agentloop:plan -->"
	idxOpen := strings.Index(body, openTag)
	idxClose := strings.Index(body, closeTag)
	idxPlan := strings.Index(body, "first plan")
	idxOrig := strings.Index(body, "Original request from the maintainer")
	if idxOpen < 0 || idxClose < 0 || idxPlan < 0 {
		t.Fatalf("expected plan block markers and content in body; body=%q", body)
	}
	if idxOpen >= idxPlan || idxPlan >= idxClose {
		t.Errorf("plan markdown should sit between agentloop:plan markers; body=%q", body)
	}
	if idxOpen >= idxOrig {
		t.Errorf("plan block should appear at the top of the issue body; body=%q", body)
	}

	// Re-trigger the plan: the managed block is overwritten in place,
	// still no PR, still no issue comments.
	f.issues[1].Labels = toLabels([]string{"loop/plan-in-process"})
	if err := lock.Write(r.lockPath(1), lock.Info{PID: 4000000, Match: "node"}); err != nil {
		t.Fatal(err)
	}
	runDir2, err := r.store(1).CreateRun(now())
	if err != nil {
		t.Fatal(err)
	}
	out2 := `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"second plan"}}}}
{"jsonrpc":"2.0","id":"1","result":{"stopReason":"end_turn"}}
`
	if err := os.WriteFile(filepath.Join(runDir2, agent.OutputFile), []byte(out2), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run (re-trigger): %v", err)
	}

	if len(f.prsByNumber) != 0 {
		t.Fatalf("re-trigger must not open a plan PR, got %d", len(f.prsByNumber))
	}
	body = f.issues[1].Body
	if !strings.Contains(body, "second plan") {
		t.Errorf("plan block on re-trigger should contain new plan; body=%q", body)
	}
	if strings.Contains(body, "first plan") {
		t.Errorf("re-trigger should replace the previous plan in place; body=%q", body)
	}
	if !strings.Contains(body, "Original request from the maintainer.") {
		t.Errorf("re-trigger must preserve maintainer text; body=%q", body)
	}
	if len(f.comments[1]) != 0 {
		t.Fatalf("re-run must not post an issue comment, got %v", f.comments[1])
	}
}

// TestPublishPlanReplacesLegacyLinkBlock: an issue body still carrying the
// pre-#432 "[View and comment on the plan](...)" link inside the
// agentloop:plan markers gets that content replaced by the plan markdown
// on the first new run — no migration code needed, just the in-place
// semantics of prependManagedSection.
func TestPublishPlanReplacesLegacyLinkBlock(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	f.issues[1].Body = "<!-- agentloop:plan -->\n" +
		"[View and comment on the plan](http://pr/plan-issue-1/files)\n" +
		"<!-- /agentloop:plan -->\n\n" +
		"Original request from the maintainer.\n"

	r := newRunner(t, f, "")
	planP := planPrompt()
	planP.UpdateIssueBody = true
	r.Repo.Prompts = []*config.Prompt{planP}

	if err := lock.Write(r.lockPath(1), lock.Info{PID: 4000000, Match: "node"}); err != nil {
		t.Fatal(err)
	}
	runDir, err := r.store(1).CreateRun(now())
	if err != nil {
		t.Fatal(err)
	}
	out := `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"the new plan"}}}}
{"jsonrpc":"2.0","id":"1","result":{"stopReason":"end_turn"}}
`
	if err := os.WriteFile(filepath.Join(runDir, agent.OutputFile), []byte(out), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	body := f.issues[1].Body
	if strings.Contains(body, "View and comment on the plan") {
		t.Errorf("legacy plan-link content should have been replaced; body=%q", body)
	}
	if !strings.Contains(body, "the new plan") {
		t.Errorf("plan markdown should now occupy the managed block; body=%q", body)
	}
	if !strings.Contains(body, "Original request from the maintainer.") {
		t.Errorf("maintainer text must be preserved; body=%q", body)
	}
}

// TestPostResultFooter exercises the agent-info footer that postResult appends
// to comments. When acpx-config sets `account:`, the footer carries both the
// agent type and the account label; with no account set, only the agent
// segment appears. The footer is wrapped in <sub>…</sub> so GitHub renders it
// muted.
func TestPostResultFooter(t *testing.T) {
	for _, tc := range []struct {
		name    string
		account string
		want    string
	}{
		{"account set", "work", "Done\n\n<sub>agentloop · agent: claude · account: work</sub>"},
		{"account empty", "", "Done\n\n<sub>agentloop · agent: claude</sub>"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFake()
			f.add(1, "guettli", "open", "loop/plan-in-process")
			r := newRunner(t, f, "")
			r.Acpx = &agent.Config{Agent: "claude", Account: tc.account}

			if err := lock.Write(r.lockPath(1), lock.Info{PID: 4000000, Match: "node"}); err != nil {
				t.Fatal(err)
			}
			runDir, err := r.store(1).CreateRun(now())
			if err != nil {
				t.Fatal(err)
			}
			out := `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"Done"}}}}
{"jsonrpc":"2.0","id":"1","result":{"stopReason":"end_turn"}}
`
			if err := os.WriteFile(filepath.Join(runDir, agent.OutputFile), []byte(out), 0o644); err != nil {
				t.Fatal(err)
			}

			if err := r.Run(context.Background()); err != nil {
				t.Fatalf("Run: %v", err)
			}
			if len(f.comments[1]) != 1 || f.comments[1][0] != tc.want {
				t.Fatalf("comment = %q, want %q", f.comments[1], tc.want)
			}
		})
	}
}

// TestRunFooter directly covers the helper that renders the agent-info footer:
// empty when no config is wired (test fakes) or no agent is set, otherwise
// agent and optional account joined with " · " inside a <sub>…</sub> wrapper.
func TestRunFooter(t *testing.T) {
	for _, tc := range []struct {
		name string
		cfg  *agent.Config
		want string
	}{
		{"nil config", nil, ""},
		{"empty agent", &agent.Config{}, ""},
		{"agent only", &agent.Config{Agent: "claude"}, "<sub>agentloop · agent: claude</sub>"},
		{"agent and account", &agent.Config{Agent: "claude", Account: "work"}, "<sub>agentloop · agent: claude · account: work</sub>"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := runFooter(tc.cfg); got != tc.want {
				t.Errorf("runFooter = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestCIGateSkippedOnExplicitRoute: a successful run that emits an explicit
// loop-route marker bypasses the gate, even when CIGateLabel is set. This
// lets a gated prompt exit with an explicit route after a deliberate handoff
// and advance to OutputLabel without re-entering the gate (where no open PR
// would be found and the issue would stall).
func TestCIGateSkippedOnExplicitRoute(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/gated-in-process")
	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{gatedSelfRetriggerPrompt()}

	if err := os.MkdirAll(r.cloneDir(1), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := lock.Write(r.lockPath(1), lock.Info{PID: 4000000, Match: "node"}); err != nil {
		t.Fatal(err)
	}
	if err := r.store(1).Set(sessionKey, "agentloop-r-issue-1"); err != nil {
		t.Fatal(err)
	}
	if err := r.store(1).Set(promptKey, "gated"); err != nil {
		t.Fatal(err)
	}
	runDir, err := r.store(1).CreateRun(now())
	if err != nil {
		t.Fatal(err)
	}
	out := `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"All done.\n\n<!-- loop-route: done -->"}}}}
{"jsonrpc":"2.0","id":"1","result":{"stopReason":"end_turn"}}
`
	if err := os.WriteFile(filepath.Join(runDir, agent.OutputFile), []byte(out), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	got := labelsOf(f, 1)
	if !contains(got, "loop/gated-done") {
		t.Fatalf("explicit `done` route should advance to OutputLabel: %v", got)
	}
	if contains(got, "loop/gated-ci-pending") {
		t.Fatalf("explicit route must bypass the gate: %v", got)
	}
	// Cleanup ran: clone removed, session cleared.
	if _, err := os.Stat(r.cloneDir(1)); !os.IsNotExist(err) {
		t.Fatalf("clone dir should be removed after explicit-route success (err=%v)", err)
	}
	if _, ok, _ := r.store(1).Get(sessionKey); ok {
		t.Fatal("sessionKey should be cleared after explicit-route success")
	}
}

// TestCodeNoChangeRouteSkipsGate: the built-in "code" prompt declares a
// "no-change" route so an agent that finds the requested change is already
// present (e.g. a ci-failure tracker whose workflow is green again) can resolve
// the issue straight to loop/code-done without opening a PR. The explicit route
// must bypass the CI gate — otherwise the issue parks in loop/code-ci-pending
// with no PR and the no-PR watchdog escalates it to a supervisor (issue #995).
func TestCodeNoChangeRouteSkipsGate(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-in-process")
	r := newRunner(t, f, "")
	p, err := config.LoadDefaultPrompt("code")
	if err != nil {
		t.Fatal(err)
	}
	r.Repo.Prompts = []*config.Prompt{p}

	if err := os.MkdirAll(r.cloneDir(1), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := lock.Write(r.lockPath(1), lock.Info{PID: 4000000, Match: "node"}); err != nil {
		t.Fatal(err)
	}
	if err := r.store(1).Set(sessionKey, "agentloop-r-issue-1"); err != nil {
		t.Fatal(err)
	}
	if err := r.store(1).Set(promptKey, "code"); err != nil {
		t.Fatal(err)
	}
	runDir, err := r.store(1).CreateRun(now())
	if err != nil {
		t.Fatal(err)
	}
	out := `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"Already fixed on main; nothing to change.\n\n<!-- loop-route: no-change -->"}}}}
{"jsonrpc":"2.0","id":"1","result":{"stopReason":"end_turn"}}
`
	if err := os.WriteFile(filepath.Join(runDir, agent.OutputFile), []byte(out), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	got := labelsOf(f, 1)
	if !contains(got, "loop/code-done") {
		t.Fatalf("no-change route should advance to loop/code-done: %v", got)
	}
	if contains(got, "loop/code-ci-pending") {
		t.Fatalf("no-change route must bypass the CI gate: %v", got)
	}
	if contains(got, SupervisorLabel) {
		t.Fatalf("no-change route must not escalate to a supervisor: %v", got)
	}
}

// --- issue #83: diff-check the issue before transitioning to OutputLabel ---

// successOutput is the JSON-RPC stream of a successful agent run, with text
// as the final message. Reused across the issue-update tests.
func successOutput(text string) string {
	return `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"` + text + `"}}}}
{"jsonrpc":"2.0","id":"1","result":{"stopReason":"end_turn"}}
`
}

// stageUpdatePending sets up a stale-lock + successful run for the plan
// prompt with a persisted snapshot and session, ready for finishOne to
// notice the user updated the issue and trigger a resume.
func stageUpdatePending(t *testing.T, r *Runner, n int, prev issueSnapshot, finalText string) {
	t.Helper()
	if err := lock.Write(r.lockPath(n), lock.Info{PID: 4000000, Match: "node"}); err != nil {
		t.Fatal(err)
	}
	runDir, err := r.store(n).CreateRun(now())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(runDir, agent.OutputFile), []byte(successOutput(finalText)), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := r.store(n).Set(sessionKey, "agentloop-r-issue-"+fmt.Sprint(n)); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(r.cloneDir(n), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := writeSnapshot(r.metaDir(n), prev); err != nil {
		t.Fatal(err)
	}
}

// TestIssueUpdateTriggersResume: a user adds a comment between the
// agent's start and its finish; finishOne notices the diff, resumes the
// acpx session, keeps the issue in InProcessLabel, and bumps the
// issue-update counter.
func TestIssueUpdateTriggersResume(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	// A new comment authored by the issue allowlist's user is the diff
	// trigger; a stranger's comment would have been filtered out.
	f.authoredComments[1] = []forges.Comment{
		{Author: forges.User{Login: "guettli"}, Body: "Also handle the empty case"},
	}
	r := newRunner(t, f, stub(t, "sleep 0.5\ntrue"))
	r.Repo.Prompts[0].MaxIssueUpdates = config.DefaultMaxIssueUpdates

	stageUpdatePending(t, r, 1, issueSnapshot{Title: "T", Body: "B"}, "All done")

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	// Stays in InProcessLabel — the resume is pending, not done.
	if got := labelsOf(f, 1); !contains(got, "loop/plan-in-process") || contains(got, "loop/plan-done") {
		t.Fatalf("issue-updated run should stay in-process, labels = %v", got)
	}
	// New lock was written with a fresh PID.
	info, ok, err := lock.Read(r.lockPath(1))
	if err != nil || !ok {
		t.Fatalf("lock should be present after update resume: ok=%v err=%v", ok, err)
	}
	if info.PID == 4000000 {
		t.Fatalf("lock PID should be replaced with the resumed agent's PID, got %d", info.PID)
	}
	// Counter went 0 -> 1.
	if v, ok, _ := r.store(1).Get(issueUpdateAttemptsKey); !ok || v != "1" {
		t.Fatalf("issueUpdateAttempts = (%q, %v), want (\"1\", true)", v, ok)
	}
	// A note explaining the resume was recorded in the run-status ledger.
	if rs := latestRunStatus(t, r, 1); rs == "" || !strings.Contains(rs, "attempt 1/") {
		t.Fatalf("expected an attempt-N/CAP run-status note, got %q", rs)
	}
	// The agent's success text must NOT be posted: the run is not done.
	for _, c := range f.comments[1] {
		if c == "All done" {
			t.Fatalf("agent success text must not be posted while a resume is pending: %v", f.comments[1])
		}
	}
	// Snapshot was re-baselined to the current state so a follow-up diff
	// is relative to the post-update issue, not the original.
	snap, ok, err := readSnapshot(r.metaDir(1))
	if err != nil || !ok {
		t.Fatalf("snapshot should be re-written, ok=%v err=%v", ok, err)
	}
	if len(snap.Comments) != 1 || snap.Comments[0].Body != "Also handle the empty case" {
		t.Errorf("re-baselined snapshot mismatch: %+v", snap)
	}
	// The CI-fix counter must stay untouched — the three failure-mode
	// budgets are independent. The process-crash counter (restartsKey) is
	// reset by feedback (issue #479; covered explicitly below); it was not
	// set here so the key is simply absent.
	if v, ok, _ := r.store(1).Get(restartsKey); ok {
		t.Errorf("restartsKey should be absent, got %q", v)
	}
	if v, ok, _ := r.store(1).Get(ciFixAttemptsKey); ok {
		t.Errorf("ciFixAttemptsKey should stay untouched, got %q", v)
	}
}

// TestIssueUpdateResetsRestartCount: a redo triggered by allowlisted user
// feedback resets the process-crash restart budget (issue #479). The
// previous crashes ran against an obsolete prompt context, so they must
// not deplete the budget for the fresh, feedback-informed attempt. The
// resume comment surfaces the reset so the operator can see what
// happened.
func TestIssueUpdateResetsRestartCount(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	f.authoredComments[1] = []forges.Comment{
		{Author: forges.User{Login: "guettli"}, Body: "please also handle the empty case"},
	}
	r := newRunner(t, f, stub(t, "sleep 0.5\ntrue"))
	r.Repo.Prompts[0].MaxIssueUpdates = config.DefaultMaxIssueUpdates
	r.Repo.Prompts[0].MaxRestarts = config.DefaultMaxRestarts

	stageUpdatePending(t, r, 1, issueSnapshot{Title: "T", Body: "B"}, "All done")
	// Pre-seed the process-crash counter and the same-signature streak
	// tracker to simulate two crashes on the original prompt context.
	if err := r.store(1).Set(restartsKey, "2"); err != nil {
		t.Fatal(err)
	}
	if err := r.store(1).Set(crashSignatureKey, "deadbeef"); err != nil {
		t.Fatal(err)
	}
	if err := r.store(1).Set(sameCrashStreakKey, "1"); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	// The crash budget is reset (all three crash-tracking keys cleared) so
	// the fresh, feedback-informed attempt starts with a full budget.
	if v, ok, _ := r.store(1).Get(restartsKey); ok {
		t.Errorf("restartsKey should be cleared after feedback resume, got %q", v)
	}
	if v, ok, _ := r.store(1).Get(crashSignatureKey); ok {
		t.Errorf("crashSignatureKey should be cleared after feedback resume, got %q", v)
	}
	if v, ok, _ := r.store(1).Get(sameCrashStreakKey); ok {
		t.Errorf("sameCrashStreakKey should be cleared after feedback resume, got %q", v)
	}
	// The issue-update counter still advanced (orthogonal budget).
	if v, ok, _ := r.store(1).Get(issueUpdateAttemptsKey); !ok || v != "1" {
		t.Fatalf("issueUpdateAttempts = (%q, %v), want (\"1\", true)", v, ok)
	}
	// The resume note names the reset because the prior counter was
	// non-zero — operators can see the budget refresh, not just the
	// attempt count.
	if rs := latestRunStatus(t, r, 1); rs == "" ||
		!strings.Contains(rs, "process-crash restart budget has been reset") {
		t.Fatalf("expected reset-budget mention in resume run-status note, got %q", rs)
	}
}

// TestIssueUpdateResetDoesNotTouchCIOrInfra: the reset of the crash
// budget on user feedback only clears the crash-tracking keys; CI-fix
// and infra-retry budgets are orthogonal failure modes and must keep
// their independent semantics.
func TestIssueUpdateResetDoesNotTouchCIOrInfra(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	f.authoredComments[1] = []forges.Comment{
		{Author: forges.User{Login: "guettli"}, Body: "more context"},
	}
	r := newRunner(t, f, stub(t, "sleep 0.5\ntrue"))
	r.Repo.Prompts[0].MaxIssueUpdates = config.DefaultMaxIssueUpdates

	stageUpdatePending(t, r, 1, issueSnapshot{Title: "T", Body: "B"}, "All done")
	if err := r.store(1).Set(ciFixAttemptsKey, "1"); err != nil {
		t.Fatal(err)
	}
	if err := r.store(1).Set(infraRetriesKey, "1"); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	if v, ok, _ := r.store(1).Get(ciFixAttemptsKey); !ok || v != "1" {
		t.Errorf("ciFixAttemptsKey should be untouched, got (%q, %v)", v, ok)
	}
	if v, ok, _ := r.store(1).Get(infraRetriesKey); !ok || v != "1" {
		t.Errorf("infraRetriesKey should be untouched, got (%q, %v)", v, ok)
	}
}

// TestIssueUpdateAtRestartCapStillResumes: a previously at-cap crash
// counter does not gate the feedback resume — that was the entire point
// of issue #479. The user comment must give the agent a fresh chance
// even when prior crashes had exhausted MaxRestarts.
func TestIssueUpdateAtRestartCapStillResumes(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	f.authoredComments[1] = []forges.Comment{
		{Author: forges.User{Login: "guettli"}, Body: "try this hint"},
	}
	r := newRunner(t, f, stub(t, "sleep 0.5\ntrue"))
	r.Repo.Prompts[0].MaxIssueUpdates = config.DefaultMaxIssueUpdates
	r.Repo.Prompts[0].MaxRestarts = 3

	stageUpdatePending(t, r, 1, issueSnapshot{Title: "T", Body: "B"}, "All done")
	if err := r.store(1).Set(restartsKey, "3"); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	// The redo happened — the at-cap counter did not block it.
	if got := labelsOf(f, 1); !contains(got, "loop/plan-in-process") || contains(got, SupervisorLabel) {
		t.Fatalf("at-cap restart counter must not block feedback resume, labels = %v", got)
	}
	// The counter was cleared, so the next crash will get a fresh budget
	// instead of immediately escalating.
	if v, ok, _ := r.store(1).Get(restartsKey); ok {
		t.Errorf("restartsKey should be cleared after feedback resume, got %q", v)
	}
}

// TestIssueUpdateSkippedWhenUnchanged: identical pre- and post-snapshots
// produce no diff, so finishOne transitions to OutputLabel as today.
func TestIssueUpdateSkippedWhenUnchanged(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	// No new comments and the issue body matches the snapshot below.
	r := newRunner(t, f, "")
	r.Repo.Prompts[0].MaxIssueUpdates = config.DefaultMaxIssueUpdates

	// Snapshot Title/Body match the fakeTracker.add defaults ("T"/"B").
	stageUpdatePending(t, r, 1, issueSnapshot{Title: "T", Body: "B"}, "All done")

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := labelsOf(f, 1); !contains(got, "loop/plan-done") || contains(got, "loop/plan-in-process") {
		t.Fatalf("unchanged issue should still finish, labels = %v", got)
	}
	if v, ok, _ := r.store(1).Get(issueUpdateAttemptsKey); ok {
		t.Errorf("issueUpdateAttempts should not be bumped, got %q", v)
	}
	if len(f.comments[1]) != 1 || f.comments[1][0] != "All done\n\n<sub>agentloop · agent: claude</sub>" {
		t.Errorf("normal success comment expected, got %v", f.comments[1])
	}
}

// TestIssueUpdateIgnoresNonAllowlistedComments: a comment authored by a
// non-allowlisted user is filtered out and does not trigger a resume —
// the trust boundary stays at the issue-author allowlist (same as which
// issues are processed in the first place).
func TestIssueUpdateIgnoresNonAllowlistedComments(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	f.authoredComments[1] = []forges.Comment{
		{Author: forges.User{Login: "stranger"}, Body: "this should be ignored"},
	}
	r := newRunner(t, f, "")
	r.Repo.Prompts[0].MaxIssueUpdates = config.DefaultMaxIssueUpdates

	stageUpdatePending(t, r, 1, issueSnapshot{Title: "T", Body: "B"}, "All done")

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := labelsOf(f, 1); !contains(got, "loop/plan-done") {
		t.Fatalf("stranger comment should not block finish, labels = %v", got)
	}
	if v, ok, _ := r.store(1).Get(issueUpdateAttemptsKey); ok {
		t.Errorf("issueUpdateAttempts should not be bumped for a stranger comment, got %q", v)
	}
}

// TestIssueUpdateLegacyRunSkipsDiff: a run with no persisted snapshot
// (started before this feature) finishes normally — there is nothing to
// diff against, so the new path silently falls through.
func TestIssueUpdateLegacyRunSkipsDiff(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	f.authoredComments[1] = []forges.Comment{
		{Author: forges.User{Login: "guettli"}, Body: "new comment, but no snapshot"},
	}
	r := newRunner(t, f, "")
	r.Repo.Prompts[0].MaxIssueUpdates = config.DefaultMaxIssueUpdates

	// Same as stageUpdatePending but deliberately omits writeSnapshot.
	if err := lock.Write(r.lockPath(1), lock.Info{PID: 4000000, Match: "node"}); err != nil {
		t.Fatal(err)
	}
	runDir, err := r.store(1).CreateRun(now())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(runDir, agent.OutputFile), []byte(successOutput("All done")), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := r.store(1).Set(sessionKey, "agentloop-r-issue-1"); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := labelsOf(f, 1); !contains(got, "loop/plan-done") {
		t.Fatalf("legacy run should still finish, labels = %v", got)
	}
}

// TestIssueUpdateAtCapFallsThrough: an issue whose update-resume budget
// is already exhausted falls through to OutputLabel (the alternative —
// escalating to NeedSupervisor — would let one repeat editor wedge an
// otherwise-good answer).
func TestIssueUpdateAtCapFallsThrough(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	f.authoredComments[1] = []forges.Comment{
		{Author: forges.User{Login: "guettli"}, Body: "another edit"},
	}
	r := newRunner(t, f, "")
	r.Repo.Prompts[0].MaxIssueUpdates = 2

	stageUpdatePending(t, r, 1, issueSnapshot{Title: "T", Body: "B"}, "All done")
	if err := r.store(1).Set(issueUpdateAttemptsKey, "2"); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := labelsOf(f, 1); !contains(got, "loop/plan-done") {
		t.Fatalf("at-cap update should fall through to OutputLabel, labels = %v", got)
	}
}

// TestIssueUpdateMaxZeroDisablesCheck: maxIssueUpdates=0 disables the
// feature entirely — a real user update is ignored and the run finishes
// straight to OutputLabel as before this feature.
func TestIssueUpdateMaxZeroDisablesCheck(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	f.authoredComments[1] = []forges.Comment{
		{Author: forges.User{Login: "guettli"}, Body: "I changed my mind"},
	}
	r := newRunner(t, f, "")
	r.Repo.Prompts[0].MaxIssueUpdates = 0

	stageUpdatePending(t, r, 1, issueSnapshot{Title: "T", Body: "B"}, "All done")

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := labelsOf(f, 1); !contains(got, "loop/plan-done") {
		t.Fatalf("maxIssueUpdates=0 should disable check, labels = %v", got)
	}
}

// TestIssueUpdateRouteBypassesCheck: an agent that emitted a route
// (deliberate handoff to another prompt) is not held back by the
// issue-update check — the agent has explicitly signalled it is done.
func TestIssueUpdateRouteBypassesCheck(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	f.authoredComments[1] = []forges.Comment{
		{Author: forges.User{Login: "guettli"}, Body: "extra context"},
	}
	r := newRunner(t, f, stub(t, "sleep 0.5\ntrue"))
	planP := planPrompt()
	planP.MaxIssueUpdates = config.DefaultMaxIssueUpdates
	planP.Routes = map[string]string{"code-ready": "loop/code"}
	r.Repo.Prompts = []*config.Prompt{planP, codePrompt()}

	if err := lock.Write(r.lockPath(1), lock.Info{PID: 4000000, Match: "node"}); err != nil {
		t.Fatal(err)
	}
	runDir, err := r.store(1).CreateRun(now())
	if err != nil {
		t.Fatal(err)
	}
	out := successOutput("Plan ready.\\n\\n<!-- loop-route: code-ready -->")
	if err := os.WriteFile(filepath.Join(runDir, agent.OutputFile), []byte(out), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(r.cloneDir(1), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := writeSnapshot(r.metaDir(1), issueSnapshot{Title: "T", Body: "B"}); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	got := labelsOf(f, 1)
	// Either loop/code (route landed and waiting for code start) or
	// loop/code-in-process (start picked it up in the same tick).
	if !contains(got, "loop/code") && !contains(got, "loop/code-in-process") {
		t.Fatalf("routed handoff should bypass issue-update check, labels = %v", got)
	}
	if contains(got, "loop/plan-in-process") {
		t.Fatalf("routed handoff must not stay in plan-in-process: %v", got)
	}
	if v, ok, _ := r.store(1).Get(issueUpdateAttemptsKey); ok {
		t.Errorf("issueUpdateAttempts should not be bumped on a routed handoff, got %q", v)
	}
}

// TestStartCapturesSnapshot: launching an agent persists a snapshot of
// the issue's title + body + allowlisted comments under the meta dir, so
// finishOne can diff against it later.
func TestStartCapturesSnapshot(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan")
	// Pre-existing allowlisted comment that should land in the snapshot;
	// the stranger comment is filtered out.
	f.authoredComments[1] = []forges.Comment{
		{Author: forges.User{Login: "guettli"}, Body: "initial context"},
		{Author: forges.User{Login: "stranger"}, Body: "not in snapshot"},
	}
	r := newRunner(t, f, stub(t, "sleep 0.5\ntrue"))

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	snap, ok, err := readSnapshot(r.metaDir(1))
	if err != nil || !ok {
		t.Fatalf("snapshot should be persisted after start, ok=%v err=%v", ok, err)
	}
	if snap.Title != "T" || snap.Body != "B" {
		t.Errorf("snapshot title/body = %q/%q, want T/B", snap.Title, snap.Body)
	}
	if len(snap.Comments) != 1 || snap.Comments[0].Author != "guettli" || snap.Comments[0].Body != "initial context" {
		t.Errorf("snapshot comments mismatch: %+v", snap.Comments)
	}
}

// --- issue #107: forward PR feedback to agent ---

// codePromptWithPRFeedback is a code prompt with PR feedback enabled.
func codePromptWithPRFeedback() *config.Prompt {
	p := codePrompt()
	p.MaxPRFeedback = config.DefaultMaxPRFeedback
	return p
}

// planPromptWithPRFeedback is a plan prompt with PR feedback enabled —
// used to exercise the plan-aware lookup path through pollPRFeedback.
func planPromptWithPRFeedback() *config.Prompt {
	p := planPrompt()
	p.UpdateIssueBody = true
	p.MaxPRFeedback = config.DefaultMaxPRFeedback
	return p
}

// planPromptWithQuestions is the plan-prompt fixture the QuestionsLabel
// tests build on: UpdateIssueBody + QuestionsLabel + PR-feedback enabled so
// a comment answering the questions can drive the re-plan path (issue #899).
func planPromptWithQuestions() *config.Prompt {
	p := planPromptWithPRFeedback()
	p.QuestionsLabel = "loop/plan-questions"
	return p
}

// TestRunFinishesWithQuestionsLandsOnQuestionsLabel is the end-to-end
// counterpart of TestRunFinishesSuccessfully for the "plan still has open
// questions" branch (issue #899): a successful plan run whose final
// message contains a `## Questions` numbered list must land the issue on
// QuestionsLabel instead of OutputLabel, so dashboards can tell "ready to
// code" apart from "waiting for the reviewer's answers".
func TestRunFinishesWithQuestionsLandsOnQuestionsLabel(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{planPromptWithQuestions()}

	if err := lock.Write(r.lockPath(1), lock.Info{PID: 4000000, Match: "node"}); err != nil {
		t.Fatal(err)
	}
	runDir, err := r.store(1).CreateRun(now())
	if err != nil {
		t.Fatal(err)
	}
	// The agent's final text contains an open `## Questions` list, which is
	// the signal the loop reads to pick QuestionsLabel over OutputLabel.
	out := `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"## Questions\n\n1. Which format?\n\n## Plan\n\n- do X\n"}}}}
{"jsonrpc":"2.0","id":"1","result":{"stopReason":"end_turn"}}
`
	if err := os.WriteFile(filepath.Join(runDir, agent.OutputFile), []byte(out), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	got := labelsOf(f, 1)
	if !contains(got, "loop/plan-questions") {
		t.Fatalf("plan with open questions should land on QuestionsLabel; labels = %v", got)
	}
	if contains(got, "loop/plan-done") {
		t.Fatalf("plan with open questions must NOT land on OutputLabel; labels = %v", got)
	}
	if contains(got, "loop/plan-in-process") {
		t.Fatalf("stale in-process label was not stripped; labels = %v", got)
	}
}

// TestRunFinishesWithoutQuestionsLandsOnOutputLabel: the mirror image of
// TestRunFinishesWithQuestionsLandsOnQuestionsLabel — a plan whose final
// text has no open questions must still land on OutputLabel even when a
// QuestionsLabel is configured. Guards against a naive implementation
// that treats "QuestionsLabel set" as "always divert" (issue #899).
func TestRunFinishesWithoutQuestionsLandsOnOutputLabel(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{planPromptWithQuestions()}

	if err := lock.Write(r.lockPath(1), lock.Info{PID: 4000000, Match: "node"}); err != nil {
		t.Fatal(err)
	}
	runDir, err := r.store(1).CreateRun(now())
	if err != nil {
		t.Fatal(err)
	}
	out := `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"## Plan\n\n- do X\n"}}}}
{"jsonrpc":"2.0","id":"1","result":{"stopReason":"end_turn"}}
`
	if err := os.WriteFile(filepath.Join(runDir, agent.OutputFile), []byte(out), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	got := labelsOf(f, 1)
	if !contains(got, "loop/plan-done") {
		t.Fatalf("plan without open questions should land on OutputLabel; labels = %v", got)
	}
	if contains(got, "loop/plan-questions") {
		t.Fatalf("plan without open questions must NOT land on QuestionsLabel; labels = %v", got)
	}
}

// TestPRFeedbackPlanPromptIgnoredWithoutComments: a plan-prompt feedback
// poll on an OutputLabel issue with no new comments is a no-op (no PR
// lookup at all, no relaunch).
func TestPRFeedbackPlanPromptIgnoredWithoutComments(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-done")
	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{planPromptWithPRFeedback()}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := labelsOf(f, 1); !contains(got, "loop/plan-done") {
		t.Fatalf("plan-done issue with no comments should stay in OutputLabel: %v", got)
	}
	if _, ok, _ := r.store(1).Get(prFeedbackAttemptsKey); ok {
		t.Fatal("prFeedbackAttempts should not be set when no comments are present")
	}
}

// TestBuildPRFeedbackBodyPlanWording: the prompt body for plan-prompt
// feedback tells the agent to revise the plan and explicitly forbids
// pushing commits, because the loop owns the body write for plan blocks.
// Plan prompts have no PR, so pr is nil.
func TestBuildPRFeedbackBodyPlanWording(t *testing.T) {
	planP := planPrompt()
	planP.UpdateIssueBody = true
	body := buildPRFeedbackBody(planP, nil, nil, []forges.Comment{
		{ID: 1, Author: forges.User{Login: "guettli"}, Body: "Step 3 needs clarification"},
	}, nil)
	for _, want := range []string{"managed block", "Do not push", "Step 3 needs clarification", "(on the issue)"} {
		if !strings.Contains(body, want) {
			t.Errorf("plan-feedback body missing %q, got:\n%s", want, body)
		}
	}
	if strings.Contains(body, "pull request") || strings.Contains(body, "plan PR") {
		t.Errorf("plan-feedback body must not reference a PR; got:\n%s", body)
	}
}

// TestBuildPRFeedbackBodyLabelsBothSources: a mixed feedback round (one PR
// comment, one issue comment) labels each comment with its surface AND
// numbers them sequentially across both lists so the agent reads one coherent
// list.
func TestBuildPRFeedbackBodyLabelsBothSources(t *testing.T) {
	codeP := codePrompt()
	pr := &tracker.PR{Number: 7, Head: "issue-1-fix", HTMLURL: "http://pr/7"}
	body := buildPRFeedbackBody(codeP, pr,
		[]forges.Comment{{ID: 1, Author: forges.User{Login: "guettli"}, Body: "rename foo to bar"}},
		[]forges.Comment{{ID: 2, Author: forges.User{Login: "guettli"}, Body: "also add docs"}},
		nil,
	)
	for _, want := range []string{
		"### Comment 1 by @guettli (on the pull request)",
		"rename foo to bar",
		"### Comment 2 by @guettli (on the issue)",
		"also add docs",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("mixed-source body missing %q, got:\n%s", want, body)
		}
	}
}

// TestPrependManagedSection covers the placement primitive the plan flow
// uses: marker absent => inserted at the TOP of the body; marker present
// => section replaced in place.
func TestPrependManagedSection(t *testing.T) {
	const marker = "agentloop:plan"
	openTag := "<!-- " + marker + " -->"
	closeTag := "<!-- /" + marker + " -->"

	t.Run("marker absent goes to top", func(t *testing.T) {
		body := "Original request from the maintainer.\n"
		got := prependManagedSection(body, marker, "link")
		want := openTag + "\nlink\n" + closeTag + "\n\n" + body
		if got != want {
			t.Errorf("got:\n%q\nwant:\n%q", got, want)
		}
	})

	t.Run("marker present is replaced in place", func(t *testing.T) {
		body := "Original.\n\n" + openTag + "\nold\n" + closeTag + "\n"
		got := prependManagedSection(body, marker, "new")
		want := "Original.\n\n" + openTag + "\nnew\n" + closeTag + "\n"
		if got != want {
			t.Errorf("got:\n%q\nwant:\n%q", got, want)
		}
	})

	t.Run("empty body becomes one section", func(t *testing.T) {
		got := prependManagedSection("", marker, "link")
		want := openTag + "\nlink\n" + closeTag + "\n"
		if got != want {
			t.Errorf("got:\n%q\nwant:\n%q", got, want)
		}
	})
}

// TestAppendManagedSection mirrors TestPrependManagedSection for the
// bottom-insert variant the waiting flow uses: marker absent => appended
// at the END of the body; marker present => replaced in place; empty
// body => just the section.
func TestAppendManagedSection(t *testing.T) {
	const marker = "agentloop:waiting"
	openTag := "<!-- " + marker + " -->"
	closeTag := "<!-- /" + marker + " -->"

	t.Run("marker absent goes to bottom", func(t *testing.T) {
		body := "Original request from the maintainer.\n"
		got := appendManagedSection(body, marker, "note")
		want := "Original request from the maintainer." + "\n\n" + openTag + "\nnote\n" + closeTag + "\n"
		if got != want {
			t.Errorf("got:\n%q\nwant:\n%q", got, want)
		}
	})

	t.Run("marker present is replaced in place", func(t *testing.T) {
		body := "Original.\n\n" + openTag + "\nold\n" + closeTag + "\nTrailing.\n"
		got := appendManagedSection(body, marker, "new")
		want := "Original.\n\n" + openTag + "\nnew\n" + closeTag + "\nTrailing.\n"
		if got != want {
			t.Errorf("got:\n%q\nwant:\n%q", got, want)
		}
	})

	t.Run("empty body becomes one section", func(t *testing.T) {
		got := appendManagedSection("", marker, "note")
		want := openTag + "\nnote\n" + closeTag + "\n"
		if got != want {
			t.Errorf("got:\n%q\nwant:\n%q", got, want)
		}
	})
}

// TestStripManagedSection: the strip helper removes the marker block plus
// its separating blank line, leaves untouched bodies alone, and returns
// "" for a body that contained only the block.
func TestStripManagedSection(t *testing.T) {
	const marker = "agentloop:waiting"
	openTag := "<!-- " + marker + " -->"
	closeTag := "<!-- /" + marker + " -->"

	t.Run("noop when marker absent", func(t *testing.T) {
		body := "Plain body.\n"
		if got := stripManagedSection(body, marker); got != body {
			t.Errorf("got:\n%q\nwant unchanged:\n%q", got, body)
		}
	})

	t.Run("removes block appended at bottom", func(t *testing.T) {
		body := "Feature.\n\n" + openTag + "\nold\n" + closeTag + "\n"
		got := stripManagedSection(body, marker)
		want := "Feature.\n"
		if got != want {
			t.Errorf("got:\n%q\nwant:\n%q", got, want)
		}
	})

	t.Run("body of just the block becomes empty", func(t *testing.T) {
		body := openTag + "\nonly\n" + closeTag + "\n"
		if got := stripManagedSection(body, marker); got != "" {
			t.Errorf("got %q, want \"\"", got)
		}
	})
}

// TestIssueToAgentStripsTimeline: the agentloop:timeline block is bot-rendered
// metadata that grows a row every tick. Leaving it inside issue.Body would
// balloon prompt.md on every retry with content the agent never uses (issue
// #939), so issueToAgent drops it before the body flows into RenderPrompt.
// The user description, and any other managed block (e.g. plan), stay put.
func TestIssueToAgentStripsTimeline(t *testing.T) {
	const description = "Please fix the bug.\n"
	const planBlock = "<!-- agentloop:plan -->\nplan body\n<!-- /agentloop:plan -->"
	const timelineBlock = "<!-- agentloop:timeline -->\n" +
		"<details>\n<summary>⏱ Timeline (2 steps)</summary>\n\n" +
		"| When | Event | Duration | Waiting on |\n" +
		"|------|-------|----------|------------|\n" +
		"| 07-19 03:05 | label `enhancement` set | 8h45m | 💤 waiting for agent |\n" +
		"| 07-19 11:51 | label `loop/code` set | ongoing | 💤 waiting for agent |\n\n" +
		"</details>\n<!-- /agentloop:timeline -->"

	in := forges.Issue{
		Number:  42,
		Title:   "T",
		HTMLURL: "http://x/42",
		Body:    description + "\n" + planBlock + "\n\n" + timelineBlock + "\n",
	}
	got := issueToAgent(in)

	if strings.Contains(got.Body, "agentloop:timeline") {
		t.Errorf("timeline block should be stripped from body:\n%s", got.Body)
	}
	if !strings.Contains(got.Body, description) {
		t.Errorf("user description must be preserved; got:\n%s", got.Body)
	}
	if !strings.Contains(got.Body, planBlock) {
		t.Errorf("plan block must be preserved; got:\n%s", got.Body)
	}
	// The other Issue fields are copied through unchanged.
	if got.Number != 42 || got.Title != "T" || got.URL != "http://x/42" {
		t.Errorf("non-body fields changed: %+v", got)
	}
}

// TestIssueToAgentNoTimelinePassthrough: a body with no timeline block flows
// through issueToAgent unchanged — the stripper only fires when the marker is
// actually present.
func TestIssueToAgentNoTimelinePassthrough(t *testing.T) {
	const body = "Please fix the bug.\n\n<!-- agentloop:plan -->\nplan body\n<!-- /agentloop:plan -->\n"
	got := issueToAgent(forges.Issue{Number: 1, Title: "T", HTMLURL: "u", Body: body})
	if got.Body != body {
		t.Errorf("body should pass through when no timeline block is present\ngot:\n%q\nwant:\n%q", got.Body, body)
	}
}

// TestPRFeedbackRelaunches: an issue in OutputLabel with a new allowed-author
// PR comment is moved to InProcessLabel and the agent is resumed.
func TestPRFeedbackRelaunches(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-done")
	f.prsByPrefix["issue-1-"] = &tracker.PR{Number: 7, Head: "issue-1-foo", HeadSHA: "abc123", HTMLURL: "http://pr/7"}
	f.prComments[7] = []forges.Comment{
		{ID: 10, Author: forges.User{Login: "guettli"}, Body: "Please fix the typo on line 5"},
	}
	r := newRunner(t, f, stub(t, "sleep 0.5\ntrue"))
	r.Repo.Prompts = []*config.Prompt{codePromptWithPRFeedback()}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	// Issue should move to InProcessLabel for the agent to address feedback.
	got := labelsOf(f, 1)
	if !contains(got, "loop/code-in-process") || contains(got, "loop/code-done") {
		t.Fatalf("PR feedback should move issue to in-process, labels = %v", got)
	}
	// Counter should be bumped.
	if v, ok, _ := r.store(1).Get(prFeedbackAttemptsKey); !ok || v != "1" {
		t.Fatalf("prFeedbackAttempts = (%q, %v), want (\"1\", true)", v, ok)
	}
	// Last ID should be set to the comment's ID.
	if v, ok, _ := r.store(1).Get(prFeedbackLastIDKey); !ok || v != "10" {
		t.Fatalf("prFeedbackLastID = (%q, %v), want (\"10\", true)", v, ok)
	}
	// A note should be recorded in the run-status ledger.
	if rs := latestRunStatus(t, r, 1); rs == "" || !strings.Contains(rs, "attempt 1/") {
		t.Fatalf("expected an attempt-N/CAP run-status note, got %q", rs)
	}
	// A lock should be written for the relaunched agent.
	if _, ok, _ := lock.Read(r.lockPath(1)); !ok {
		t.Fatal("lock should be written for the relaunched agent")
	}
}

// TestPRFeedbackNoPRYetWaits: an OutputLabel issue with no open PR is left
// untouched; pollPRFeedback simply returns without relaunching.
func TestPRFeedbackNoPRYetWaits(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-done")
	// No PR registered.
	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{codePromptWithPRFeedback()}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := labelsOf(f, 1); !contains(got, "loop/code-done") {
		t.Fatalf("no-PR issue should stay in OutputLabel: %v", got)
	}
	if _, ok, _ := r.store(1).Get(prFeedbackAttemptsKey); ok {
		t.Fatal("prFeedbackAttempts should not be set when no PR found")
	}
}

// TestPRFeedbackIgnoresNonAllowlistedComments: a PR comment from a
// non-allowlisted author is filtered out and does not trigger a relaunch.
func TestPRFeedbackIgnoresNonAllowlistedComments(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-done")
	f.prsByPrefix["issue-1-"] = &tracker.PR{Number: 7, Head: "issue-1-foo", HeadSHA: "abc123", HTMLURL: "http://pr/7"}
	f.prComments[7] = []forges.Comment{
		{ID: 10, Author: forges.User{Login: "stranger"}, Body: "bot comment — ignore me"},
	}
	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{codePromptWithPRFeedback()}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := labelsOf(f, 1); !contains(got, "loop/code-done") {
		t.Fatalf("non-allowlisted PR comment should not relaunch: %v", got)
	}
	if _, ok, _ := r.store(1).Get(prFeedbackAttemptsKey); ok {
		t.Fatal("prFeedbackAttempts should stay zero for non-allowlisted comments")
	}
}

// TestPRFeedbackSkipsClosedIssue: an issue that still carries the OutputLabel
// after being closed must never be resumed by a new feedback comment (issue
// #436). The OutputLabel is left in place as a historical marker; closed is
// the terminal state until a human reopens.
func TestPRFeedbackSkipsClosedIssue(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "closed", "loop/code-done")
	f.prsByPrefix["issue-1-"] = &tracker.PR{Number: 7, Head: "issue-1-foo", HeadSHA: "abc123", HTMLURL: "http://pr/7"}
	f.prComments[7] = []forges.Comment{
		{ID: 10, Author: forges.User{Login: "guettli"}, Body: "Please fix the typo on line 5"},
	}
	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{codePromptWithPRFeedback()}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := labelsOf(f, 1); !contains(got, "loop/code-done") || contains(got, "loop/code-in-process") {
		t.Fatalf("closed issue must keep OutputLabel and not be moved to in-process: %v", got)
	}
	if _, ok, _ := r.store(1).Get(prFeedbackAttemptsKey); ok {
		t.Fatal("prFeedbackAttempts must stay zero for a closed issue")
	}
	if _, ok, _ := r.store(1).Get(prFeedbackLastIDKey); ok {
		t.Fatal("prFeedbackLastID must not advance for a closed issue")
	}
	if len(f.comments[1]) != 0 {
		t.Fatalf("no resume comment should be posted on a closed issue, got %v", f.comments[1])
	}
	if _, ok, _ := lock.Read(r.lockPath(1)); ok {
		t.Fatal("no lock should be written for a closed issue")
	}
}

// TestPRFeedbackIgnoresAgentloopOwnComments: a PR comment posted by
// agentloop itself (allowlisted author, body prefixed with "agentloop:")
// is filtered out and does not trigger a relaunch — see issue #128.
func TestPRFeedbackIgnoresAgentloopOwnComments(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-done")
	f.prsByPrefix["issue-1-"] = &tracker.PR{Number: 7, Head: "issue-1-foo", HeadSHA: "abc123", HTMLURL: "http://pr/7"}
	f.prComments[7] = []forges.Comment{
		{ID: 10, Author: forges.User{Login: "guettli"}, Body: "agentloop: new PR feedback on #1; resuming acpx session to address it (attempt 1/3)."},
	}
	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{codePromptWithPRFeedback()}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := labelsOf(f, 1); !contains(got, "loop/code-done") {
		t.Fatalf("agentloop's own PR comment should not relaunch: %v", got)
	}
	if _, ok, _ := r.store(1).Get(prFeedbackAttemptsKey); ok {
		t.Fatal("prFeedbackAttempts should stay zero for agentloop's own comments")
	}
}

// TestPRFeedbackSkipsAlreadySentComments: a comment whose ID is at or below
// the stored prFeedbackLastIDKey is not forwarded again.
func TestPRFeedbackSkipsAlreadySentComments(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-done")
	f.prsByPrefix["issue-1-"] = &tracker.PR{Number: 7, Head: "issue-1-foo", HeadSHA: "abc123", HTMLURL: "http://pr/7"}
	f.prComments[7] = []forges.Comment{
		{ID: 10, Author: forges.User{Login: "guettli"}, Body: "already sent"},
	}
	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{codePromptWithPRFeedback()}
	// Simulate that comment 10 was already forwarded.
	if err := r.store(1).Set(prFeedbackLastIDKey, "10"); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := labelsOf(f, 1); !contains(got, "loop/code-done") {
		t.Fatalf("already-sent comment should not trigger relaunch: %v", got)
	}
	if _, ok, _ := r.store(1).Get(prFeedbackAttemptsKey); ok {
		t.Fatal("prFeedbackAttempts must not be bumped for already-sent comments")
	}
}

// TestPRFeedbackAtCapDoesNotRelaunch: when the PR-feedback budget is
// exhausted the issue stays in OutputLabel.
func TestPRFeedbackAtCapDoesNotRelaunch(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-done")
	f.prsByPrefix["issue-1-"] = &tracker.PR{Number: 7, Head: "issue-1-foo", HeadSHA: "abc123", HTMLURL: "http://pr/7"}
	f.prComments[7] = []forges.Comment{
		{ID: 20, Author: forges.User{Login: "guettli"}, Body: "one more fix please"},
	}
	r := newRunner(t, f, "")
	p := codePromptWithPRFeedback()
	p.MaxPRFeedback = 2
	r.Repo.Prompts = []*config.Prompt{p}
	// Budget already at cap.
	if err := r.store(1).Set(prFeedbackAttemptsKey, "2"); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := labelsOf(f, 1); !contains(got, "loop/code-done") {
		t.Fatalf("at-cap PR feedback should leave issue in OutputLabel: %v", got)
	}
}

// TestPRFeedbackMaxZeroDisablesFeature: maxPRFeedback=0 disables the
// feature — PR comments are never forwarded.
func TestPRFeedbackMaxZeroDisablesFeature(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-done")
	f.prsByPrefix["issue-1-"] = &tracker.PR{Number: 7, Head: "issue-1-foo", HeadSHA: "abc123", HTMLURL: "http://pr/7"}
	f.prComments[7] = []forges.Comment{
		{ID: 5, Author: forges.User{Login: "guettli"}, Body: "should be ignored"},
	}
	r := newRunner(t, f, "")
	p := codePrompt() // MaxPRFeedback defaults to 0 when not set
	p.MaxPRFeedback = 0
	r.Repo.Prompts = []*config.Prompt{p}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := labelsOf(f, 1); !contains(got, "loop/code-done") {
		t.Fatalf("maxPRFeedback=0 should disable feedback polling: %v", got)
	}
}

// TestPRFeedbackNoCommentsWaits: an OutputLabel issue whose PR has no
// comments is left untouched.
func TestPRFeedbackNoCommentsWaits(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-done")
	f.prsByPrefix["issue-1-"] = &tracker.PR{Number: 7, Head: "issue-1-foo", HeadSHA: "abc123", HTMLURL: "http://pr/7"}
	// Empty prComments[7] — no comments yet.
	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{codePromptWithPRFeedback()}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := labelsOf(f, 1); !contains(got, "loop/code-done") {
		t.Fatalf("issue with no PR comments should stay in OutputLabel: %v", got)
	}
}

// TestPRFeedbackOnlyNewComments: when some comments were already forwarded
// (prFeedbackLastIDKey set) only comments with a higher ID are forwarded.
func TestPRFeedbackOnlyNewComments(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-done")
	f.prsByPrefix["issue-1-"] = &tracker.PR{Number: 7, Head: "issue-1-foo", HeadSHA: "abc123", HTMLURL: "http://pr/7"}
	f.prComments[7] = []forges.Comment{
		{ID: 10, Author: forges.User{Login: "guettli"}, Body: "old comment"},
		{ID: 20, Author: forges.User{Login: "guettli"}, Body: "new feedback"},
	}
	r := newRunner(t, f, stub(t, "sleep 0.5\ntrue"))
	r.Repo.Prompts = []*config.Prompt{codePromptWithPRFeedback()}
	// Only comment 10 was already sent.
	if err := r.store(1).Set(prFeedbackLastIDKey, "10"); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	// The new comment (ID 20) should trigger a relaunch.
	if got := labelsOf(f, 1); !contains(got, "loop/code-in-process") {
		t.Fatalf("new PR comment should relaunch, labels = %v", got)
	}
	// lastID should advance to the max comment ID seen (20).
	if v, ok, _ := r.store(1).Get(prFeedbackLastIDKey); !ok || v != "20" {
		t.Fatalf("prFeedbackLastID = (%q, %v), want (\"20\", true)", v, ok)
	}
}

// TestFeedbackForwardsIssueCommentForPlanPrompt: the issue #318 case. A
// plan-done issue gets a new allowlisted comment on the issue itself.
// agentloop must forward it and resume the plan agent — before #318 the
// comment was silently ignored because pollPRFeedback only looked at PR
// comments. Post-#432 the plan flow has no PR at all, so the issue
// comment is the only feedback channel; this test guards both fixes.
func TestFeedbackForwardsIssueCommentForPlanPrompt(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-done")
	f.authoredComments[1] = []forges.Comment{
		{ID: 99, Author: forges.User{Login: "guettli"}, Body: "Use Secrets, not env vars"},
	}
	r := newRunner(t, f, stub(t, "sleep 0.5\ntrue"))
	r.Repo.Prompts = []*config.Prompt{planPromptWithPRFeedback()}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	got := labelsOf(f, 1)
	if !contains(got, "loop/plan-in-process") || contains(got, "loop/plan-done") {
		t.Fatalf("issue-comment feedback should move issue to in-process, labels = %v", got)
	}
	if v, ok, _ := r.store(1).Get(prFeedbackAttemptsKey); !ok || v != "1" {
		t.Fatalf("prFeedbackAttempts = (%q, %v), want (\"1\", true)", v, ok)
	}
	if v, ok, _ := r.store(1).Get(issueFeedbackLastIDKey); !ok || v != "99" {
		t.Fatalf("issueFeedbackLastID = (%q, %v), want (\"99\", true)", v, ok)
	}
}

// TestFeedbackForwardsIssueCommentForPlanQuestionsLabel guards the invariant
// the Web UI "Plan again" button relies on (issue #1020): after a reviewer
// answers, the issue stays on QuestionsLabel (loop/plan-questions) rather than
// being relabeled to the plan input label, and pollPRFeedback — which scans
// QuestionsLabel as well as OutputLabel — must still forward the new answer
// comment into a resumed planning run. If this regressed, the answer would
// never reach the agent and it would re-ask the same questions.
func TestFeedbackForwardsIssueCommentForPlanQuestionsLabel(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-questions")
	f.authoredComments[1] = []forges.Comment{
		{ID: 42, Author: forges.User{Login: "guettli"}, Body: "1. Which format?\n> JSON"},
	}
	r := newRunner(t, f, stub(t, "sleep 0.5\ntrue"))
	r.Repo.Prompts = []*config.Prompt{planPromptWithQuestions()}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	got := labelsOf(f, 1)
	if !contains(got, "loop/plan-in-process") || contains(got, "loop/plan-questions") {
		t.Fatalf("answer comment on a plan-questions issue should move it to in-process, labels = %v", got)
	}
	if v, ok, _ := r.store(1).Get(issueFeedbackLastIDKey); !ok || v != "42" {
		t.Fatalf("issueFeedbackLastID = (%q, %v), want (\"42\", true)", v, ok)
	}
}

// TestFeedbackPersistsPendingPlanFeedbackForPlanPrompt: when the resume is
// driven by a plan-prompt feedback round, pollPRFeedbackOne stores the
// forwarded comments and the pre-resume plan-block text in per-issue meta
// so publishPlanPR can post a follow-up comment quoting that feedback and
// linking to the diff once the revised plan is written. Issue #516.
func TestFeedbackPersistsPendingPlanFeedbackForPlanPrompt(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-done")
	f.issues[1].Body = "<!-- agentloop:plan -->\nplan v1\n<!-- /agentloop:plan -->"
	f.authoredComments[1] = []forges.Comment{
		{ID: 77, Author: forges.User{Login: "guettli"}, Body: "Tighten step 2"},
	}
	r := newRunner(t, f, stub(t, "sleep 0.5\ntrue"))
	r.Repo.Prompts = []*config.Prompt{planPromptWithPRFeedback()}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	v, ok, _ := r.store(1).Get(pendingPlanFeedbackKey)
	if !ok {
		t.Fatal("pendingPlanFeedbackKey should be set after a plan-prompt feedback resume")
	}
	forwarded, err := decodePendingFeedback(v)
	if err != nil {
		t.Fatalf("decode pending feedback: %v", err)
	}
	if len(forwarded) != 1 || forwarded[0].ID != 77 || forwarded[0].Body != "Tighten step 2" {
		t.Errorf("pending feedback = %+v", forwarded)
	}
	if prev, ok, _ := r.store(1).Get(pendingPlanPrevKey); !ok || prev != "plan v1" {
		t.Errorf("pendingPlanPrev = (%q, %v), want (\"plan v1\", true)", prev, ok)
	}
}

// TestFeedbackSkipsPendingPlanFeedbackForCodePrompt: the same pending-feedback
// meta keys must NOT be written for code prompts, because the publishPlanPR
// follow-up comment is plan-specific (code prompts already post the agent's
// summary on success). Otherwise stale plan meta would linger on code
// issues forever. Issue #516.
func TestFeedbackSkipsPendingPlanFeedbackForCodePrompt(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-done")
	f.prsByPrefix["issue-1-"] = &tracker.PR{Number: 7, Head: "issue-1-foo", HeadSHA: "abc123", HTMLURL: "http://pr/7"}
	f.prComments[7] = []forges.Comment{
		{ID: 10, Author: forges.User{Login: "guettli"}, Body: "rename foo to bar"},
	}
	r := newRunner(t, f, stub(t, "sleep 0.5\ntrue"))
	r.Repo.Prompts = []*config.Prompt{codePromptWithPRFeedback()}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if _, ok, _ := r.store(1).Get(pendingPlanFeedbackKey); ok {
		t.Error("pendingPlanFeedbackKey must not be set for a code-prompt feedback resume")
	}
	if _, ok, _ := r.store(1).Get(pendingPlanPrevKey); ok {
		t.Error("pendingPlanPrevKey must not be set for a code-prompt feedback resume")
	}
}

// TestFeedbackForwardsBothSources: one new PR comment and one new issue
// comment in the same tick produce a single resumed run (budget +1) and
// advance both per-source last-ID counters.
func TestFeedbackForwardsBothSources(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-done")
	f.prsByPrefix["issue-1-"] = &tracker.PR{Number: 7, Head: "issue-1-foo", HeadSHA: "abc123", HTMLURL: "http://pr/7"}
	f.prComments[7] = []forges.Comment{
		{ID: 10, Author: forges.User{Login: "guettli"}, Body: "rename foo to bar"},
	}
	f.authoredComments[1] = []forges.Comment{
		{ID: 20, Author: forges.User{Login: "guettli"}, Body: "also add docs"},
	}
	r := newRunner(t, f, stub(t, "sleep 0.5\ntrue"))
	r.Repo.Prompts = []*config.Prompt{codePromptWithPRFeedback()}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	if got := labelsOf(f, 1); !contains(got, "loop/code-in-process") {
		t.Fatalf("mixed feedback should relaunch, labels = %v", got)
	}
	// One feedback round regardless of source count.
	if v, ok, _ := r.store(1).Get(prFeedbackAttemptsKey); !ok || v != "1" {
		t.Fatalf("prFeedbackAttempts = (%q, %v), want (\"1\", true)", v, ok)
	}
	if v, ok, _ := r.store(1).Get(prFeedbackLastIDKey); !ok || v != "10" {
		t.Fatalf("prFeedbackLastID = (%q, %v), want (\"10\", true)", v, ok)
	}
	if v, ok, _ := r.store(1).Get(issueFeedbackLastIDKey); !ok || v != "20" {
		t.Fatalf("issueFeedbackLastID = (%q, %v), want (\"20\", true)", v, ok)
	}
}

// TestFeedbackIgnoresPreOutputLabelIssueComments: an issue-comment baseline
// set at OutputLabel transition time prevents pre-existing comments from
// being re-fed as "new feedback" on the first poll. Mirrors what finishOne
// does for the plan flow.
func TestFeedbackIgnoresPreOutputLabelIssueComments(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-done")
	f.prsByPrefix["issue-1-"] = &tracker.PR{Number: 7, Head: "issue-1-foo", HeadSHA: "abc123", HTMLURL: "http://pr/7"}
	f.authoredComments[1] = []forges.Comment{
		{ID: 5, Author: forges.User{Login: "guettli"}, Body: "discussion from before the agent ran"},
		{ID: 8, Author: forges.User{Login: "guettli"}, Body: "another pre-finish comment"},
	}
	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{codePromptWithPRFeedback()}
	// Baseline persisted by finishOne/handleCIPass at OutputLabel transition
	// time. Both comments are <= baseline so they must not be forwarded.
	if err := r.store(1).Set(issueFeedbackLastIDKey, "8"); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := labelsOf(f, 1); !contains(got, "loop/code-done") {
		t.Fatalf("baselined issue comments should not relaunch: %v", got)
	}
	if _, ok, _ := r.store(1).Get(prFeedbackAttemptsKey); ok {
		t.Fatal("prFeedbackAttempts must not be bumped for already-baselined comments")
	}
}

// TestFeedbackIgnoresAgentloopOwnIssueComments: the "agentloop: new feedback
// on #N; resuming acpx session..." note posted by pollPRFeedbackOne itself
// is read back by ListIssueComments on the next tick. Without the prefix
// filter it would re-trigger forwarding infinitely (see issue #128 for the
// same pattern on the snapshot path).
func TestFeedbackIgnoresAgentloopOwnIssueComments(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-done")
	f.prsByPrefix["issue-1-"] = &tracker.PR{Number: 7, Head: "issue-1-foo", HeadSHA: "abc123", HTMLURL: "http://pr/7"}
	f.authoredComments[1] = []forges.Comment{
		{ID: 30, Author: forges.User{Login: "guettli"}, Body: "agentloop: new feedback on #1; resuming acpx session to address it (attempt 1/3)."},
	}
	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{codePromptWithPRFeedback()}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := labelsOf(f, 1); !contains(got, "loop/code-done") {
		t.Fatalf("agentloop's own issue comment should not relaunch: %v", got)
	}
	if _, ok, _ := r.store(1).Get(prFeedbackAttemptsKey); ok {
		t.Fatal("prFeedbackAttempts must stay zero for agentloop's own issue comments")
	}
}

// TestFinishOneBaselinesIssueFeedbackLastID: after a successful agent run
// transitions an issue to OutputLabel, issueFeedbackLastIDKey is set to the
// max issue-comment ID seen at the transition. Comments authored before the
// transition are then ignored by the first feedback poll.
func TestFinishOneBaselinesIssueFeedbackLastID(t *testing.T) {
	f := newFake()
	// Code prompt — no CI gate, no plan-PR publish, so finishOne walks the
	// straight OutputLabel-transition path (the one the baseline hook sits on).
	f.add(1, "guettli", "open", "loop/code-in-process")
	// Pre-existing issue conversation captured at finish time.
	f.authoredComments[1] = []forges.Comment{
		{ID: 11, Author: forges.User{Login: "guettli"}, Body: "earlier note"},
		{ID: 17, Author: forges.User{Login: "guettli"}, Body: "follow-up before finish"},
	}
	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{codePromptWithPRFeedback()}

	// Stage a stale lock + a successful run output so finishOne walks the
	// OutputLabel transition. Matches the TestRunFinishesSuccessfully pattern.
	if err := lock.Write(r.lockPath(1), lock.Info{PID: 4000000, Match: "node"}); err != nil {
		t.Fatal(err)
	}
	runDir, err := r.store(1).CreateRun(now())
	if err != nil {
		t.Fatal(err)
	}
	out := `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"All done"}}}}
{"jsonrpc":"2.0","id":"1","result":{"stopReason":"end_turn"}}
`
	if err := os.WriteFile(filepath.Join(runDir, agent.OutputFile), []byte(out), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := labelsOf(f, 1); !contains(got, "loop/code-done") {
		t.Fatalf("successful finish should advance to OutputLabel, labels = %v", got)
	}
	// Baseline must equal the max issue-comment ID at transition time.
	if v, ok, _ := r.store(1).Get(issueFeedbackLastIDKey); !ok || v != "17" {
		t.Fatalf("issueFeedbackLastID = (%q, %v), want (\"17\", true)", v, ok)
	}
}

// infraTestDispatcher is a stub Dispatcher used by the issue-216 infra-failure
// tests. Live always reports the held instance as dead (so finish picks up the
// "missing output" path), Classify returns a fixed StartFailure, and Start
// is unused (these tests stage state directly). Compared to localTestDispatcher
// (which spawns real processes) this dispatcher is purely declarative — there
// are no subprocesses to clean up and the failure can be triggered without a
// stub binary.
type infraTestDispatcher struct {
	sf      agent.StartFailure
	infra   bool
	live    bool // Live() result: false = worker exited (finish path); true = still pending (watchdog path)
	diag    agent.WorkerDiagnostics
	cleaned []lock.Info   // captured Cleanup calls (for issue #430 assertions)
	grace   time.Duration // WatchdogGrace() result (issue #1327)
}

func (*infraTestDispatcher) Start(context.Context, agent.Issue, agent.StartSpec) (lock.Info, error) {
	return lock.Info{}, fmt.Errorf("infraTestDispatcher.Start should not be called")
}

func (d *infraTestDispatcher) Live(lock.Info) bool { return d.live }

func (d *infraTestDispatcher) Classify(context.Context, lock.Info) (agent.StartFailure, bool, error) {
	return d.sf, d.infra, nil
}

func (d *infraTestDispatcher) WatchdogGrace() time.Duration { return d.grace }

func (*infraTestDispatcher) Adopt(context.Context) (map[int]lock.Info, error) { return nil, nil }

func (d *infraTestDispatcher) Cleanup(_ context.Context, info lock.Info) error {
	d.cleaned = append(d.cleaned, info)
	return nil
}

func (d *infraTestDispatcher) Diagnostics(context.Context, lock.Info) (agent.WorkerDiagnostics, error) {
	return d.diag, nil
}

// stageInfraFailure prepares the issue's per-issue state to mimic a worker
// Pod that never produced output.json: a stale lock and a created run dir
// with no output.json. The caller installs a stub dispatcher that will tell
// finishOne the failure was infra-side or agent-side, depending on the test.
func stageInfraFailure(t *testing.T, r *Runner, n int) {
	t.Helper()
	if err := os.MkdirAll(r.cloneDir(n), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := lock.Write(r.lockPath(n), lock.Info{Match: "worker-job"}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.store(n).CreateRun(now().Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := r.store(n).Set(promptKey, "plan"); err != nil {
		t.Fatal(err)
	}
	if err := r.store(n).Set(sessionKey, "agentloop-r-issue-1"); err != nil {
		t.Fatal(err)
	}
}

// TestRunInfraFailureRetriesWithBackoff: a worker Pod that never reached the
// agent (e.g. ImagePullBackOff) is re-queued back to InputLabel with an
// exponential backoff timestamp, the infra-retries counter is bumped, the
// agent restart counter is NOT touched, and the issue is NOT escalated.
func TestRunInfraFailureRetriesWithBackoff(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, "")
	r.Dispatcher = &infraTestDispatcher{
		sf:    agent.StartFailure{Reason: "ImagePullBackOff", Message: "Back-off pulling image"},
		infra: true,
		diag: agent.WorkerDiagnostics{
			PodName:       "worker-pod-1",
			ContainerName: "worker",
			PodLog:        []byte("kubelet: Back-off pulling image \"missing/img:1\"\n"),
			Events: []string{
				"2026-01-01T00:00:00Z  Warning  Failed  Failed to pull image (x3)",
			},
		},
	}
	stageInfraFailure(t, r, 1)

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	got := labelsOf(f, 1)
	if contains(got, SupervisorLabel) {
		t.Fatalf("infra failure with budget left must not escalate, labels = %v", got)
	}
	if !contains(got, "loop/plan") || contains(got, "loop/plan-in-process") {
		t.Fatalf("infra failure must move issue back to InputLabel, labels = %v", got)
	}
	if v, ok, _ := r.store(1).Get(infraRetriesKey); !ok || v != "1" {
		t.Fatalf("infra-retries counter = (%q, %v), want (\"1\", true)", v, ok)
	}
	if v, ok, _ := r.store(1).Get(infraNextAttemptKey); !ok || v == "" {
		t.Fatalf("infra-next-attempt timestamp not set: (%q, %v)", v, ok)
	}
	// The agent-restart counter must be untouched: an infra failure must not
	// deplete the agent's separate retry budget.
	if _, ok, _ := r.store(1).Get(restartsKey); ok {
		t.Errorf("restarts counter should be unset by an infra failure")
	}
	// The diagnostic run-status note must name the reason so the operator (and
	// issue #208's surface) can act on it. Coalesced into the ledger (#1177).
	c := latestRunStatus(t, r, 1)
	if c == "" {
		t.Fatalf("no diagnostic run-status note recorded")
	}
	for _, want := range []string{"ImagePullBackOff", "Back-off pulling image", "Retrying after"} {
		if !strings.Contains(c, want) {
			t.Errorf("run-status note missing %q in %q", want, c)
		}
	}
	if r.stats.infraRetried != 1 {
		t.Errorf("infraRetried = %d, want 1", r.stats.infraRetried)
	}
	if r.stats.infraEscalated != 0 {
		t.Errorf("infraEscalated = %d, want 0", r.stats.infraEscalated)
	}
	// Worker Pod diagnostics must be persisted alongside start-failure.json so
	// the per-run Web UI page carries the actual failure cause, not just the
	// classifier's short reason token (issue #671). The run dir belongs to the
	// per-issue store; look it up rather than hard-coding a path.
	runDir, ok, err := r.store(1).LatestRunDir()
	if err != nil || !ok {
		t.Fatalf("LatestRunDir(1): ok=%v err=%v", ok, err)
	}
	logBody, err := os.ReadFile(filepath.Join(runDir, WorkerPodLogFile))
	if err != nil {
		t.Fatalf("read worker-pod.log: %v", err)
	}
	if !strings.Contains(string(logBody), "Back-off pulling image") {
		t.Errorf("worker-pod.log missing captured kubelet log: %s", logBody)
	}
	eventsBody, err := os.ReadFile(filepath.Join(runDir, WorkerPodEventsFile))
	if err != nil {
		t.Fatalf("read worker-pod-events.txt: %v", err)
	}
	if !strings.Contains(string(eventsBody), "Failed to pull image") {
		t.Errorf("worker-pod-events.txt missing captured pull-failure event: %s", eventsBody)
	}
	// The diagnostic note must deep-link the failing run so a reader can
	// open the per-run Web UI page and see the sidecars we just wrote.
	if !strings.Contains(c, "/runs/"+filepath.Base(runDir)+")") {
		t.Errorf("infra-retry note missing per-run UI link, got %q", c)
	}
}

// TestRunFinishCallsDispatcherCleanup: after finishOne processes a terminal
// run, the runner must call dispatcher.Cleanup with the lock.Info that owned
// the (now-dead) worker — so the Failed/Complete batch/v1.Job is deleted
// right away instead of lingering for ttlSecondsAfterFinished (issue #430).
// We piggy-back on the existing infra-failure fixture (which stages a stale
// lock with Match="worker-job" via stageInfraFailure) because it's the most
// compact way to drive a run to its terminal state through finish().
func TestRunFinishCallsDispatcherCleanup(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, "")
	d := &infraTestDispatcher{
		sf:    agent.StartFailure{Reason: "ImagePullBackOff", Message: "Back-off"},
		infra: true,
	}
	r.Dispatcher = d
	stageInfraFailure(t, r, 1)

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if len(d.cleaned) != 1 {
		t.Fatalf("dispatcher.Cleanup calls = %d, want 1 (after finishOne the worker Job must be deleted)", len(d.cleaned))
	}
	// The Match must point at the dead worker the lockfile named, so the
	// dispatcher knows which Job to DELETE. Anything else would either delete
	// the wrong Job or skip the cleanup (issue #430).
	if d.cleaned[0].Match != "worker-job" {
		t.Errorf("Cleanup Match = %q, want %q", d.cleaned[0].Match, "worker-job")
	}
}

// TestRunInfraFailureEscalatesAfterBudget: an infra failure with the budget
// exhausted (counter already at MaxInfraRetries) escalates to NeedSupervisor
// with a clear "infra failure" note rather than silently retrying forever.
func TestRunInfraFailureEscalatesAfterBudget(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, "")
	r.Dispatcher = &infraTestDispatcher{
		sf:    agent.StartFailure{Reason: "DeadlineExceeded", Message: "Job exceeded deadline"},
		infra: true,
	}
	r.Repo.Prompts[0].MaxInfraRetries = 2
	stageInfraFailure(t, r, 1)
	if err := r.store(1).Set(infraRetriesKey, "2"); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	got := labelsOf(f, 1)
	if !contains(got, SupervisorLabel) {
		t.Fatalf("budget-exhausted infra failure should escalate, labels = %v", got)
	}
	if len(f.comments[1]) == 0 || !strings.Contains(f.comments[1][0], "DeadlineExceeded") {
		t.Fatalf("escalation comment missing reason: %v", f.comments[1])
	}
	if !strings.Contains(f.comments[1][0], "budget is exhausted") {
		t.Fatalf("escalation comment missing budget-exhausted note: %v", f.comments[1])
	}
	if r.stats.infraEscalated != 1 {
		t.Errorf("infraEscalated = %d, want 1", r.stats.infraEscalated)
	}
}

// TestRunInfraFailureZeroBudgetEscalates: MaxInfraRetries=0 disables the
// retry path entirely — a single infra failure escalates immediately
// (legacy strict behaviour, opt-in).
func TestRunInfraFailureZeroBudgetEscalates(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, "")
	r.Dispatcher = &infraTestDispatcher{
		sf:    agent.StartFailure{Reason: "ImagePullBackOff", Message: "Back-off"},
		infra: true,
	}
	r.Repo.Prompts[0].MaxInfraRetries = 0
	stageInfraFailure(t, r, 1)

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := labelsOf(f, 1); !contains(got, SupervisorLabel) {
		t.Fatalf("MaxInfraRetries=0 should escalate, labels = %v", got)
	}
}

// TestRunInfraClassifierNoSignalFallsThrough: a missing-output run where the
// classifier reports "no infra signal" falls through to the existing
// agent-retry path (issue still relaunched, but using restartsKey budget).
func TestRunInfraClassifierNoSignalFallsThrough(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, stub(t, "sleep 0.5\ntrue"))
	// Default dispatcher (localTestDispatcher) returns infra=false from
	// Classify, so the existing retryOrFail path must still fire.
	stageInfraFailure(t, r, 1)
	// Replace the lock with a definitely-dead PID so localTestDispatcher's
	// Live() reports false.
	if err := lock.Write(r.lockPath(1), lock.Info{PID: 4000000, Match: "stale"}); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if v, ok, _ := r.store(1).Get(restartsKey); !ok || v != "1" {
		t.Fatalf("restarts counter = (%q, %v), want (\"1\", true) — non-infra classifier must use agent retry path", v, ok)
	}
	if _, ok, _ := r.store(1).Get(infraRetriesKey); ok {
		t.Errorf("infra-retries must not be incremented when classifier reports no infra signal")
	}
}

// TestRunOOMKillRetriesOnceWithBackoff: a worker container OOM-killed (exit
// 137, reason OOMKilled) is re-queued back to InputLabel behind a backoff, the
// oom-retries counter is bumped, the agent restart counter is NOT touched, and
// the issue is NOT escalated while the (small) OOM-retry budget has room.
func TestRunOOMKillRetriesOnceWithBackoff(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, "")
	r.Dispatcher = &infraTestDispatcher{
		// An OOM surfaces as an AgentStarted=true terminated container.
		sf:    agent.StartFailure{Reason: "OOMKilled", Message: "Container worker was OOM-killed", AgentStarted: true},
		infra: true, // Classify returns ok=true
	}
	stageInfraFailure(t, r, 1)

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	got := labelsOf(f, 1)
	if contains(got, SupervisorLabel) {
		t.Fatalf("OOM with budget left must not escalate, labels = %v", got)
	}
	if !contains(got, "loop/plan") || contains(got, "loop/plan-in-process") {
		t.Fatalf("OOM retry must move issue back to InputLabel, labels = %v", got)
	}
	if v, ok, _ := r.store(1).Get(oomRetriesKey); !ok || v != "1" {
		t.Fatalf("oom-retries counter = (%q, %v), want (\"1\", true)", v, ok)
	}
	if v, ok, _ := r.store(1).Get(infraNextAttemptKey); !ok || v == "" {
		t.Fatalf("infra-next-attempt timestamp not set for OOM backoff: (%q, %v)", v, ok)
	}
	// The agent-restart counter must be untouched: an OOM must not deplete the
	// agent's separate crash-retry budget (the core issue-1175 bug).
	if _, ok, _ := r.store(1).Get(restartsKey); ok {
		t.Errorf("restarts counter should be unset by an OOM failure")
	}
	if r.stats.oomRetried != 1 {
		t.Errorf("oomRetried = %d, want 1", r.stats.oomRetried)
	}
	if r.stats.oomEscalated != 0 {
		t.Errorf("oomEscalated = %d, want 0", r.stats.oomEscalated)
	}
	// The start-failure sidecar must classify the run as "oom" so retro and
	// the per-run Web UI bucket it as a memory-sizing signal, not a crash.
	runDir, ok, err := r.store(1).LatestRunDir()
	if err != nil || !ok {
		t.Fatalf("LatestRunDir(1): ok=%v err=%v", ok, err)
	}
	sfBody, err := os.ReadFile(filepath.Join(runDir, StartFailureFile))
	if err != nil {
		t.Fatalf("read start-failure.json: %v", err)
	}
	if !strings.Contains(string(sfBody), `"kind":"oom"`) {
		t.Errorf("start-failure.json missing kind:oom: %s", sfBody)
	}
}

// TestRunOOMKillEscalatesAfterBudget: an OOM with the retry budget exhausted
// (counter already at MaxOOMRetries) escalates to NeedSupervisor with a note
// that tells the operator the inputs will OOM again at this limit — raise the
// worker memory limit or reduce the task — rather than looping at the same size.
func TestRunOOMKillEscalatesAfterBudget(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, "")
	r.Dispatcher = &infraTestDispatcher{
		sf:    agent.StartFailure{Reason: "OOMKilled", Message: "Container worker was OOM-killed", AgentStarted: true},
		infra: true,
	}
	// Default MaxOOMRetries is 1; stage the counter at the budget so this OOM
	// escalates.
	stageInfraFailure(t, r, 1)
	if err := r.store(1).Set(oomRetriesKey, "1"); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	got := labelsOf(f, 1)
	if !contains(got, SupervisorLabel) {
		t.Fatalf("budget-exhausted OOM should escalate, labels = %v", got)
	}
	if len(f.comments[1]) == 0 {
		t.Fatalf("no escalation comment recorded")
	}
	c := f.comments[1][0]
	for _, want := range []string{"out-of-memory", "exhausted", "memory limit"} {
		if !strings.Contains(c, want) {
			t.Errorf("escalation comment missing %q in %q", want, c)
		}
	}
	if r.stats.oomEscalated != 1 {
		t.Errorf("oomEscalated = %d, want 1", r.stats.oomEscalated)
	}
	// The agent-restart budget must not have been touched even on escalation.
	if _, ok, _ := r.store(1).Get(restartsKey); ok {
		t.Errorf("restarts counter should be unset by an OOM escalation")
	}
}

// TestRunOOMKillZeroBudgetEscalates: MaxOOMRetries=0 disables the OOM retry
// path entirely — a single OOM escalates immediately.
func TestRunOOMKillZeroBudgetEscalates(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, "")
	r.Dispatcher = &infraTestDispatcher{
		sf:    agent.StartFailure{Reason: "OOMKilled", Message: "OOM-killed", AgentStarted: true},
		infra: true,
	}
	r.Repo.Prompts[0].MaxOOMRetries = 0
	stageInfraFailure(t, r, 1)

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := labelsOf(f, 1); !contains(got, SupervisorLabel) {
		t.Fatalf("MaxOOMRetries=0 should escalate, labels = %v", got)
	}
	if r.stats.oomEscalated != 1 {
		t.Errorf("oomEscalated = %d, want 1", r.stats.oomEscalated)
	}
}

// TestEligibleSkipsIssueInInfraBackoff: an issue with an infra-next-attempt
// timestamp in the future is skipped by start() so a flapping cluster does
// not get hammered with re-dispatch attempts every tick.
func TestEligibleSkipsIssueInInfraBackoff(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan")
	r := newRunner(t, f, "")
	if err := os.MkdirAll(r.metaDir(1), 0o755); err != nil {
		t.Fatal(err)
	}
	// Schedule the next attempt one minute in the future relative to r.now().
	future := r.now().Add(time.Minute).UTC().Format(time.RFC3339)
	if err := r.store(1).Set(infraNextAttemptKey, future); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := labelsOf(f, 1); contains(got, "loop/plan-in-process") {
		t.Fatalf("issue in infra backoff window should not be dispatched, labels = %v", got)
	}
}

// TestEligibleDispatchesAfterInfraBackoffExpires: once the recorded backoff
// timestamp is in the past, start() picks the issue up again.
func TestEligibleDispatchesAfterInfraBackoffExpires(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan")
	r := newRunner(t, f, stub(t, "sleep 0.5\ntrue"))
	if err := os.MkdirAll(r.metaDir(1), 0o755); err != nil {
		t.Fatal(err)
	}
	// Backoff already elapsed.
	past := r.now().Add(-time.Minute).UTC().Format(time.RFC3339)
	if err := r.store(1).Set(infraNextAttemptKey, past); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := labelsOf(f, 1); !contains(got, "loop/plan-in-process") {
		t.Fatalf("issue past its infra backoff should be dispatched, labels = %v", got)
	}
}

// TestInfraBackoffSchedule: spot-check the exponential ladder so a regression
// in the schedule does not silently land. Values are exact powers of two
// times the 30s base, capped at 30 minutes.
func TestInfraBackoffSchedule(t *testing.T) {
	cases := []struct {
		attempt int
		want    time.Duration
	}{
		{1, 30 * time.Second},
		{2, time.Minute},
		{3, 2 * time.Minute},
		{4, 4 * time.Minute},
		{5, 8 * time.Minute},
		{6, 16 * time.Minute},
		{7, 30 * time.Minute}, // capped
		{20, 30 * time.Minute},
	}
	for _, c := range cases {
		if got := infraBackoff(c.attempt); got != c.want {
			t.Errorf("infraBackoff(%d) = %s, want %s", c.attempt, got, c.want)
		}
	}
}

// TestCleanupRemovesSnapshot: a terminal transition (success) deletes the
// snapshot + counter, so a re-trigger starts from a clean slate.
func TestCleanupRemovesSnapshot(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, "")

	stageUpdatePending(t, r, 1, issueSnapshot{Title: "T", Body: "B"}, "All done")
	if err := r.store(1).Set(issueUpdateAttemptsKey, "1"); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := labelsOf(f, 1); !contains(got, "loop/plan-done") {
		t.Fatalf("should finish, labels = %v", got)
	}
	if _, ok, _ := readSnapshot(r.metaDir(1)); ok {
		t.Error("snapshot should be removed after terminal transition")
	}
	if v, ok, _ := r.store(1).Get(issueUpdateAttemptsKey); ok {
		t.Errorf("issueUpdateAttempts should be cleared, got %q", v)
	}
}

// --- mid-flight timeout (issue #298) ---

// timeoutTestDispatcher is a stub Dispatcher used by the mid-flight timeout
// tests. Start returns a fixed lock.Info that Live() reports as live, so a
// resumed run survives watchStartup without finishOne recursing. Classify
// returns the configured StartFailure so the test can drive handleTimeout
// through the resume / escalate branches.
type timeoutTestDispatcher struct {
	sf         agent.StartFailure
	ok         bool
	diag       agent.WorkerDiagnostics
	startCount int
}

func (d *timeoutTestDispatcher) Start(_ context.Context, _ agent.Issue, _ agent.StartSpec) (lock.Info, error) {
	d.startCount++
	return lock.Info{Match: "resumed-worker"}, nil
}

// Live: the resumed run is alive; the killed worker (Match="worker-job"
// staged by stageTimeoutMissingOutput) is dead.
func (*timeoutTestDispatcher) Live(info lock.Info) bool { return info.Match == "resumed-worker" }

func (d *timeoutTestDispatcher) Classify(context.Context, lock.Info) (agent.StartFailure, bool, error) {
	return d.sf, d.ok, nil
}

func (*timeoutTestDispatcher) WatchdogGrace() time.Duration { return 0 }

func (*timeoutTestDispatcher) Adopt(context.Context) (map[int]lock.Info, error) { return nil, nil }

func (*timeoutTestDispatcher) Cleanup(context.Context, lock.Info) error { return nil }

func (d *timeoutTestDispatcher) Diagnostics(context.Context, lock.Info) (agent.WorkerDiagnostics, error) {
	return d.diag, nil
}

// stageTimeoutMissingOutput is the missing-output variant of the mid-flight
// timeout signature: the worker was killed before output.json could be
// written. finishOne hits the ReadResult error branch, which classifies the
// failure as a timeout via the dispatcher.
func stageTimeoutMissingOutput(t *testing.T, r *Runner, n int) {
	t.Helper()
	if err := os.MkdirAll(r.cloneDir(n), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := lock.Write(r.lockPath(n), lock.Info{Match: "worker-job"}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.store(n).CreateRun(now().Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := r.store(n).Set(promptKey, "plan"); err != nil {
		t.Fatal(err)
	}
	if err := r.store(n).Set(sessionKey, "agentloop-r-issue-1"); err != nil {
		t.Fatal(err)
	}
}

// stageTimeoutCrashedOutput is the non-empty-output variant of the
// mid-flight timeout signature: output.json contains JSON-RPC messages (the
// agent did substantive work) but no terminal `result` was written before
// SIGTERM. ParseResult returns Crashed=true with zero tokens; finishOne
// runs the dispatcher classifier and routes the timeout through
// handleTimeout. See issue #298.
func stageTimeoutCrashedOutput(t *testing.T, r *Runner, n int) {
	t.Helper()
	stageTimeoutMissingOutput(t, r, n)
	runDir, ok, err := r.store(n).LatestRunDir()
	if err != nil || !ok {
		t.Fatalf("LatestRunDir: %v / ok=%v", err, ok)
	}
	// One JSON-RPC line, but no terminal `result` and no error — the
	// signature of a stream cut short mid-flight (sawJSON, !sawResult,
	// no ErrorMessage). InputTokens / OutputTokens stay 0.
	body := `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"x","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"working..."}}}}` + "\n"
	if err := os.WriteFile(filepath.Join(runDir, agent.OutputFile), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestRunMidFlightTimeoutResumesSession: a mid-flight worker timeout (the
// container ran but was killed by activeDeadlineSeconds) is routed to
// handleTimeout, which bumps the timeouts counter, leaves the agent restart
// counter untouched, resumes the same acpx session and leaves the issue in
// InProcessLabel. The diagnostic comment names the timeout instead of a
// generic "agent failed" reason.
func TestRunMidFlightTimeoutResumesSession(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, "")
	r.Dispatcher = &timeoutTestDispatcher{
		sf: agent.StartFailure{
			Reason:       "DeadlineExceeded",
			Message:      "Job exceeded activeDeadlineSeconds",
			AgentStarted: true,
			Timeout:      true,
		},
		ok: true,
	}
	stageTimeoutMissingOutput(t, r, 1)

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	got := labelsOf(f, 1)
	if contains(got, SupervisorLabel) {
		t.Fatalf("mid-flight timeout with budget left must not escalate, labels = %v", got)
	}
	if !contains(got, "loop/plan-in-process") {
		t.Fatalf("resumed run should stay in InProcessLabel, labels = %v", got)
	}
	if v, ok, _ := r.store(1).Get(timeoutsKey); !ok || v != "1" {
		t.Fatalf("timeouts counter = (%q, %v), want (\"1\", true)", v, ok)
	}
	// The agent-restart and infra-retries counters must be untouched: a
	// mid-flight timeout has its own budget.
	if _, ok, _ := r.store(1).Get(restartsKey); ok {
		t.Errorf("restarts counter should not be incremented by a mid-flight timeout")
	}
	if _, ok, _ := r.store(1).Get(infraRetriesKey); ok {
		t.Errorf("infra-retries counter should not be incremented by a mid-flight timeout")
	}
	c := latestRunStatus(t, r, 1)
	if c == "" {
		t.Fatalf("no diagnostic run-status note recorded")
	}
	for _, want := range []string{"timeout", "resuming", "DeadlineExceeded"} {
		if !strings.Contains(c, want) {
			t.Errorf("run-status note missing %q in %q", want, c)
		}
	}
	if r.stats.timedOut != 1 {
		t.Errorf("timedOut = %d, want 1", r.stats.timedOut)
	}
	// The dispatcher's Start must have been called for the resume.
	d := r.Dispatcher.(*timeoutTestDispatcher)
	if d.startCount != 1 {
		t.Errorf("startCount = %d, want 1 (handleTimeout dispatches the resume)", d.startCount)
	}
}

// TestRunMidFlightTimeoutCrashedOutputResumesSession exercises the second
// timeout entry point: output.json IS present but contains a crashed stream
// (JSON parsed, no terminal result, 0 tokens). finishOne reads the result,
// detects the signature and asks the dispatcher to classify — the same
// resume-on-timeout path runs. See issue #298 "success:false, 0-token,
// non-empty output.json signature".
func TestRunMidFlightTimeoutCrashedOutputResumesSession(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, "")
	r.Dispatcher = &timeoutTestDispatcher{
		sf: agent.StartFailure{
			Reason:       "DeadlineExceeded",
			Message:      "Job exceeded activeDeadlineSeconds",
			AgentStarted: true,
			Timeout:      true,
		},
		ok: true,
	}
	stageTimeoutCrashedOutput(t, r, 1)

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	if v, ok, _ := r.store(1).Get(timeoutsKey); !ok || v != "1" {
		t.Fatalf("timeouts counter = (%q, %v), want (\"1\", true)", v, ok)
	}
	if _, ok, _ := r.store(1).Get(restartsKey); ok {
		t.Errorf("restarts counter should not be incremented for a mid-flight timeout")
	}
	if r.stats.timedOut != 1 {
		t.Errorf("timedOut = %d, want 1", r.stats.timedOut)
	}
}

// TestRunRepeatedTimeoutsEscalate: when the per-issue timeouts counter has
// already hit MaxTimeouts, one more mid-flight timeout escalates to
// NeedSupervisor with a "repeatedly timed out" message (not a misleading
// "agent failed"). See issue #298 acceptance criteria.
func TestRunRepeatedTimeoutsEscalate(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, "")
	r.Dispatcher = &timeoutTestDispatcher{
		sf: agent.StartFailure{
			Reason:       "DeadlineExceeded",
			Message:      "Job exceeded activeDeadlineSeconds",
			AgentStarted: true,
			Timeout:      true,
		},
		ok: true,
	}
	r.Repo.Prompts[0].MaxTimeouts = 2
	stageTimeoutMissingOutput(t, r, 1)
	if err := r.store(1).Set(timeoutsKey, "2"); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	if got := labelsOf(f, 1); !contains(got, SupervisorLabel) {
		t.Fatalf("budget-exhausted timeout should escalate, labels = %v", got)
	}
	if len(f.comments[1]) == 0 {
		t.Fatalf("no escalation comment posted")
	}
	c := f.comments[1][0]
	for _, want := range []string{"repeatedly timed out", "escalating"} {
		if !strings.Contains(c, want) {
			t.Errorf("escalation comment missing %q in %q", want, c)
		}
	}
	if strings.Contains(c, "agent failed") {
		t.Errorf("escalation should not be labelled 'agent failed': %q", c)
	}
	if r.stats.timedOut != 1 {
		t.Errorf("timedOut = %d, want 1", r.stats.timedOut)
	}
	// The killed run's sidecar records errorKind:"timeout", not the generic
	// "other" that a crash falls back to, so retro can bucket it distinctly
	// (issue #974).
	runDir, ok, err := r.store(1).LatestRunDir()
	if err != nil || !ok {
		t.Fatalf("LatestRunDir: %v / ok=%v", err, ok)
	}
	rs, ok, err := readRunStats(runDir)
	if err != nil || !ok {
		t.Fatalf("readRunStats: %v / ok=%v", err, ok)
	}
	if rs.ErrorKind != "timeout" {
		t.Errorf("run-stats errorKind = %q, want timeout", rs.ErrorKind)
	}
}

// TestRunMidFlightTimeoutZeroBudgetEscalates: MaxTimeouts=0 disables resume
// entirely — a single mid-flight timeout escalates immediately.
func TestRunMidFlightTimeoutZeroBudgetEscalates(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, "")
	r.Dispatcher = &timeoutTestDispatcher{
		sf: agent.StartFailure{
			Reason:       "DeadlineExceeded",
			Message:      "Job exceeded activeDeadlineSeconds",
			AgentStarted: true,
			Timeout:      true,
		},
		ok: true,
	}
	r.Repo.Prompts[0].MaxTimeouts = 0
	stageTimeoutMissingOutput(t, r, 1)

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := labelsOf(f, 1); !contains(got, SupervisorLabel) {
		t.Fatalf("MaxTimeouts=0 should escalate, labels = %v", got)
	}
	if r.stats.timedOut != 1 {
		t.Errorf("timedOut = %d, want 1", r.stats.timedOut)
	}
}

// TestRunInfraStartFailureNotMisroutedAsTimeout: an infra start-failure
// (worker never reached the agent) keeps going through handleInfraFailure;
// the new timeout code path must not poach AgentStarted=false signals.
func TestRunInfraStartFailureNotMisroutedAsTimeout(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, "")
	r.Dispatcher = &timeoutTestDispatcher{
		sf: agent.StartFailure{
			Reason:       "ImagePullBackOff",
			Message:      "Back-off pulling image",
			AgentStarted: false,
			Timeout:      false,
		},
		ok: true,
	}
	stageTimeoutMissingOutput(t, r, 1)

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if v, ok, _ := r.store(1).Get(infraRetriesKey); !ok || v != "1" {
		t.Fatalf("infra-retries counter = (%q, %v), want (\"1\", true) — infra path must own AgentStarted=false", v, ok)
	}
	if _, ok, _ := r.store(1).Get(timeoutsKey); ok {
		t.Errorf("timeouts counter should not be incremented by an infra start-failure")
	}
	if r.stats.timedOut != 0 {
		t.Errorf("timedOut = %d, want 0 (infra start-failure must not count as a timeout)", r.stats.timedOut)
	}
}

// TestRunInfraStartFailurePersistsStartFailureSidecar: an infra start-failure
// must leave a start-failure.json sidecar in the run directory so the per-run
// Web UI page can render a "Failure reason" card (issue #602). Without this
// sidecar, the run's page shows an empty transcript with no explanation.
func TestRunInfraStartFailurePersistsStartFailureSidecar(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, "")
	r.Dispatcher = &timeoutTestDispatcher{
		sf: agent.StartFailure{
			Reason:       "ImagePullBackOff",
			Message:      "Back-off pulling image",
			AgentStarted: false,
			Timeout:      false,
		},
		ok: true,
	}
	stageTimeoutMissingOutput(t, r, 1)

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	runDir, ok, err := r.store(1).LatestRunDir()
	if err != nil || !ok {
		t.Fatalf("LatestRunDir: %v ok=%v", err, ok)
	}
	body, err := os.ReadFile(filepath.Join(runDir, "start-failure.json"))
	if err != nil {
		t.Fatalf("read start-failure.json: %v", err)
	}
	var sf struct {
		Reason       string `json:"reason"`
		Message      string `json:"message"`
		Kind         string `json:"kind"`
		AgentStarted bool   `json:"agentStarted"`
		Timeout      bool   `json:"timeout"`
	}
	if err := json.Unmarshal(body, &sf); err != nil {
		t.Fatalf("decode start-failure.json: %v (body=%s)", err, body)
	}
	if sf.Reason != "ImagePullBackOff" {
		t.Errorf("Reason = %q, want ImagePullBackOff", sf.Reason)
	}
	if sf.Kind != "infra" {
		t.Errorf("Kind = %q, want infra", sf.Kind)
	}
	if sf.AgentStarted {
		t.Error("AgentStarted = true, want false for an infra start-failure")
	}
	if sf.Timeout {
		t.Error("Timeout = true, want false for an ImagePullBackOff-class failure")
	}
}

// TestRunTimeoutPersistsStartFailureSidecar: a mid-flight worker timeout
// (Job DeadlineExceeded with the container observed Running) must leave a
// start-failure.json sidecar with Kind="timeout" so the per-run Web UI page
// can distinguish a killed run from an infra abort or an agent crash without
// a Kubernetes round-trip (issue #602).
func TestRunTimeoutPersistsStartFailureSidecar(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, "")
	r.Dispatcher = &timeoutTestDispatcher{
		sf: agent.StartFailure{
			Reason:       "DeadlineExceeded",
			Message:      "Job exceeded activeDeadlineSeconds",
			AgentStarted: true,
			Timeout:      true,
		},
		ok: true,
	}
	r.Repo.Prompts[0].MaxTimeouts = 3
	stageTimeoutMissingOutput(t, r, 1)
	runDir, ok, err := r.store(1).LatestRunDir()
	if err != nil || !ok {
		t.Fatalf("LatestRunDir: %v ok=%v", err, ok)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	body, err := os.ReadFile(filepath.Join(runDir, "start-failure.json"))
	if err != nil {
		t.Fatalf("read start-failure.json: %v", err)
	}
	var sf struct {
		Reason       string `json:"reason"`
		Kind         string `json:"kind"`
		Timeout      bool   `json:"timeout"`
		AgentStarted bool   `json:"agentStarted"`
	}
	if err := json.Unmarshal(body, &sf); err != nil {
		t.Fatalf("decode start-failure.json: %v (body=%s)", err, body)
	}
	if sf.Reason != "DeadlineExceeded" {
		t.Errorf("Reason = %q, want DeadlineExceeded", sf.Reason)
	}
	if sf.Kind != "timeout" {
		t.Errorf("Kind = %q, want timeout", sf.Kind)
	}
	if !sf.Timeout {
		t.Error("Timeout = false, want true for a DeadlineExceeded")
	}
	if !sf.AgentStarted {
		t.Error("AgentStarted = false, want true for a mid-flight timeout")
	}
}

// TestRunManualRestartRoutesBackToInputLabel: an issue that a pre-#662
// fail() previously escalated to NeedSupervisor still carries its
// loop/*-in-process label (the legacy shape preserved it as a breadcrumb).
// When a human clears the NeedSupervisor label, the manual-restart pass
// detects the marker the legacy fail() armed (manualRestartPendingKey),
// drops the in-process label and restores the matching InputLabel so
// start() picks the issue up fresh on the next tick. Without this, finish()
// would re-process the stale failed run on the next tick and re-escalate
// immediately (issue #515). The current fail() reverts inline, so this
// path only fires for issues that were escalated before the #662 rollout.
//
// The test invokes adoptManualRestart directly so it asserts on the pass's
// own output without start()'s same-tick redispatch overwriting the label.
func TestRunManualRestartRoutesBackToInputLabel(t *testing.T) {
	f := newFake()
	// Simulate the post-supervisor-removal state: issue still carries the
	// loop/*-in-process label that fail() preserved, NeedSupervisor has just
	// been removed by a human, and no lock is present (cleanup ran inside
	// the prior fail()).
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, "")
	if err := r.store(1).Set(manualRestartPendingKey, "2026-05-30T11:59:00Z"); err != nil {
		t.Fatal(err)
	}

	if err := r.adoptManualRestart(context.Background()); err != nil {
		t.Fatalf("adoptManualRestart: %v", err)
	}
	got := labelsOf(f, 1)
	if !contains(got, "loop/plan") {
		t.Fatalf("manual restart must restore the InputLabel; labels = %v", got)
	}
	if contains(got, "loop/plan-in-process") {
		t.Fatalf("manual restart must drop the InProcessLabel; labels = %v", got)
	}
	if contains(got, SupervisorLabel) {
		t.Fatalf("manual restart must not re-escalate; labels = %v", got)
	}
	if _, ok, _ := r.store(1).Get(manualRestartPendingKey); ok {
		t.Fatalf("manualRestartPendingKey must be cleared after the pass consumes it")
	}
	if rs := latestRunStatus(t, r, 1); rs == "" || !strings.Contains(rs, "NeedSupervisor") {
		t.Fatalf("expected a NeedSupervisor-cleared restart run-status note, got %q", rs)
	}
}

// TestSessionNamePhaseScoped: each phase gets its own acpx session so the
// coding agent does not resume the planning transcript and a CI-fix relaunch
// does not resume the full coding transcript (issue #1074). Same scope +
// generation resolves to a stable name so within-phase resumes reconnect; a
// different scope resolves to a different name so a phase change starts fresh.
func TestSessionNamePhaseScoped(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, "")

	plan := r.sessionName(1, "plan")
	code := r.sessionName(1, "code")
	heal := r.sessionName(1, healScope(codeWithCIGatePrompt()))

	if plan != "agentloop-r-issue-1-plan" {
		t.Fatalf("plan session = %q, want agentloop-r-issue-1-plan", plan)
	}
	if code != "agentloop-r-issue-1-code" {
		t.Fatalf("code session = %q, want agentloop-r-issue-1-code", code)
	}
	if heal != "agentloop-r-issue-1-code-cifix" {
		t.Fatalf("heal session = %q, want agentloop-r-issue-1-code-cifix", heal)
	}
	// A phase change must change the session name so the next start is fresh.
	if plan == code || code == heal || plan == heal {
		t.Fatalf("distinct scopes must resolve to distinct sessions: %q %q %q", plan, code, heal)
	}
	// Same scope is stable so within-phase resumes reconnect.
	if again := r.sessionName(1, "code"); again != code {
		t.Fatalf("same scope must be stable; got %q then %q", code, again)
	}
	// The generation suffix is appended after the scope.
	if err := r.bumpSessionGen(1); err != nil {
		t.Fatalf("bumpSessionGen: %v", err)
	}
	if got := r.sessionName(1, "code"); got != code+"-g1" {
		t.Fatalf("generation suffix must follow the scope; got %q, want %q", got, code+"-g1")
	}
}

// TestRunManualRestartBumpsSessionGeneration: a manual restart must abandon the
// previous acpx session so an unrecoverable session (e.g. acpx "agent needs
// reconnect", issue #36) is not resumed again. The session name is otherwise
// deterministic, so the pass bumps the per-issue session generation, which
// changes the name sessionName resolves to on the next start().
func TestRunManualRestartBumpsSessionGeneration(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, "")
	if err := r.store(1).Set(manualRestartPendingKey, "2026-05-30T11:59:00Z"); err != nil {
		t.Fatal(err)
	}

	before := r.sessionName(1, "plan")

	if err := r.adoptManualRestart(context.Background()); err != nil {
		t.Fatalf("adoptManualRestart: %v", err)
	}

	gen, err := readCounter(r.store(1), sessionGenKey)
	if err != nil {
		t.Fatalf("read session generation: %v", err)
	}
	if gen != 1 {
		t.Fatalf("manual restart must bump the session generation to 1, got %d", gen)
	}
	after := r.sessionName(1, "plan")
	if after == before {
		t.Fatalf("manual restart must change the session name so a fresh acpx session is started; still %q", after)
	}
	if want := before + "-g1"; after != want {
		t.Fatalf("session name = %q, want %q", after, want)
	}

	// cleanup() must NOT reset the generation: the bumped name has to survive
	// the cleanup() that the next fail() performs and stick for later runs.
	r.cleanup(1)
	if gen2, _ := readCounter(r.store(1), sessionGenKey); gen2 != 1 {
		t.Fatalf("cleanup must preserve the session generation, got %d", gen2)
	}
	if r.sessionName(1, "plan") != before+"-g1" {
		t.Fatalf("session name must stay generation-suffixed after cleanup; got %q", r.sessionName(1, "plan"))
	}
}

// TestRunManualRestartLeavesRunDirToFinish: an issue on *-in-process with no
// marker and an existing run dir is left to finish() to process — the reaper
// only claims stale in-process issues that have no recorded run (the
// crash-before-dispatch shape). Guards against the reaper racing finish() for
// the outcome-processing path.
func TestRunManualRestartLeavesRunDirToFinish(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, "")
	// No manualRestartPendingKey set; a run dir exists so finish() should own
	// the issue's outcome.
	if _, err := r.store(1).CreateRun(now()); err != nil {
		t.Fatal(err)
	}

	if err := r.adoptManualRestart(context.Background()); err != nil {
		t.Fatalf("adoptManualRestart: %v", err)
	}
	got := labelsOf(f, 1)
	if !contains(got, "loop/plan-in-process") || contains(got, "loop/plan") {
		t.Fatalf("issue with a run dir must be left for finish(); labels = %v", got)
	}
	if len(f.comments[1]) != 0 {
		t.Fatalf("manual-restart pass must not comment on issues it does not own, got %v", f.comments[1])
	}
}

// TestRunManualRestartReapsCrashBeforeDispatch: an issue on *-in-process with
// no live lock, no run dir and no NeedSupervisor is the crash-before-dispatch
// shape — the daemon labeled the issue but crashed before start() wrote a
// lock or created a run dir. The reaper reverts the label to the matching
// InputLabel (issue #662) so start() dispatches a fresh run on the next tick
// instead of finish() escalating on "no run found".
func TestRunManualRestartReapsCrashBeforeDispatch(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, "")
	// No run dir, no lock, no marker: crash-before-dispatch shape.

	if err := r.adoptManualRestart(context.Background()); err != nil {
		t.Fatalf("adoptManualRestart: %v", err)
	}
	got := labelsOf(f, 1)
	if !contains(got, "loop/plan") || contains(got, "loop/plan-in-process") {
		t.Fatalf("reaper must revert crash-before-dispatch to InputLabel; labels = %v", got)
	}
	if contains(got, SupervisorLabel) {
		t.Fatalf("reaper must not escalate on crash-before-dispatch; labels = %v", got)
	}
	if latestRunStatus(t, r, 1) == "" {
		t.Fatalf("reaper must record a diagnostic run-status note so the swap is visible")
	}
}

// TestRunSupervisorClearAutoResumesRun is the end-to-end regression test for
// issue #662: an issue that fail() escalates to NeedSupervisor must
// automatically resume when a supervisor clears NeedSupervisor, with no
// manual relabel required. Reproduces the guettli/otelhouse#46 case where
// clearing NeedSupervisor left the issue stuck on *-in-process alone.
//
// The test exercises three ticks:
//  1. tick 1: fail() escalates the crashed run — asserts the issue moves to
//     InputLabel + NeedSupervisor (no *-in-process breadcrumb left behind).
//  2. supervisor removes NeedSupervisor by hand.
//  3. tick 2: start() sees the InputLabel and dispatches a fresh run —
//     asserts the issue is picked up automatically.
func TestRunSupervisorClearAutoResumesRun(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, stub(t, "sleep 0.5\ntrue"))
	r.Repo.Prompts[0].MaxRestarts = 0 // force fail() on the crashed run

	if err := lock.Write(r.lockPath(1), lock.Info{PID: 4000000, Match: "stale"}); err != nil {
		t.Fatal(err)
	}
	runDir, err := r.store(1).CreateRun(now())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(runDir, agent.OutputFile), []byte(crashedOutput), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := r.store(1).Set(sessionKey, "agentloop-r-issue-1"); err != nil {
		t.Fatal(err)
	}

	// tick 1: fail() escalates. The issue must land on InputLabel +
	// NeedSupervisor (not on InProcessLabel + NeedSupervisor), so clearing
	// NeedSupervisor on the next tick is enough to resume.
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("tick 1: Run: %v", err)
	}
	got := labelsOf(f, 1)
	if !contains(got, SupervisorLabel) {
		t.Fatalf("tick 1: expected NeedSupervisor escalation, labels = %v", got)
	}
	if !contains(got, "loop/plan") || contains(got, "loop/plan-in-process") {
		t.Fatalf("tick 1: fail() must revert *-in-process to InputLabel, labels = %v", got)
	}

	// A supervisor clears NeedSupervisor by hand. This is a *pure label edit*
	// — no session/run-dir/state manipulation — mirroring the real forge
	// event agentloop must react to.
	remaining := []string{}
	for _, l := range labelNames(*f.issues[1]) {
		if l == SupervisorLabel {
			continue
		}
		remaining = append(remaining, l)
	}
	f.issues[1].Labels = toLabels(remaining)

	// tick 2: start() must pick the issue up on its own (loop/plan is now
	// its only loop/* label) and dispatch a fresh agent — no adopt, no
	// manual-restart marker, no relabel required.
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("tick 2: Run: %v", err)
	}
	got = labelsOf(f, 1)
	if contains(got, SupervisorLabel) {
		t.Fatalf("tick 2: NeedSupervisor must stay cleared, labels = %v", got)
	}
	if !contains(got, "loop/plan-in-process") {
		t.Fatalf("tick 2: start() must dispatch the resumed run (loop/plan-in-process), labels = %v", got)
	}
	// The resumed run gets a brand-new acpx session (fail() bumped the
	// generation), so an unrecoverable session that caused the escalation
	// is not resumed a second time.
	if gen, _ := readCounter(r.store(1), sessionGenKey); gen != 1 {
		t.Fatalf("resumed run must have a fresh session generation, got %d", gen)
	}
}

// TestRunManualRestartPassSkipsStillEscalatedIssues: an issue that still
// carries NeedSupervisor must NOT be touched by the manual-restart pass —
// the supervisor has not signalled "retry" yet. Guards against the pass
// racing the supervisor's own decision to keep the label set.
func TestRunManualRestartPassSkipsStillEscalatedIssues(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process", SupervisorLabel)
	r := newRunner(t, f, "")
	if err := r.store(1).Set(manualRestartPendingKey, "2026-05-30T11:59:00Z"); err != nil {
		t.Fatal(err)
	}

	if err := r.adoptManualRestart(context.Background()); err != nil {
		t.Fatalf("adoptManualRestart: %v", err)
	}
	got := labelsOf(f, 1)
	if !contains(got, SupervisorLabel) || !contains(got, "loop/plan-in-process") {
		t.Fatalf("still-escalated issue must keep both labels untouched; labels = %v", got)
	}
	if contains(got, "loop/plan") {
		t.Fatalf("still-escalated issue must not be routed back to InputLabel; labels = %v", got)
	}
	if _, ok, _ := r.store(1).Get(manualRestartPendingKey); !ok {
		t.Fatalf("manualRestartPendingKey must be preserved while the issue is still escalated")
	}
}

// TestRunEscalationCommentIncludesRestartFooter: every escalation comment
// posted by fail() ends with the standard "remove the NeedSupervisor label"
// footer so the user sees the supported retry action right next to the
// failure reason (issue #515).
//
// The test also asserts fail()'s label revert (issue #662): the *-in-process
// label is reverted to the matching InputLabel so that when the supervisor
// clears NeedSupervisor the issue sits on an actionable trigger and start()
// picks it up on the next tick with no manual relabel.
func TestRunEscalationCommentIncludesRestartFooter(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, "")
	r.Repo.Prompts[0].MaxRestarts = 0 // force fail() on a crashed run

	if err := lock.Write(r.lockPath(1), lock.Info{PID: 4000000, Match: "stale"}); err != nil {
		t.Fatal(err)
	}
	runDir, err := r.store(1).CreateRun(now())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(runDir, agent.OutputFile), []byte(crashedOutput), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := r.store(1).Set(sessionKey, "agentloop-r-issue-1"); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	got := labelsOf(f, 1)
	if !contains(got, SupervisorLabel) {
		t.Fatalf("expected NeedSupervisor escalation, labels = %v", got)
	}
	if !contains(got, "loop/plan") || contains(got, "loop/plan-in-process") {
		t.Fatalf("fail() must revert loop/plan-in-process to loop/plan; labels = %v", got)
	}
	if len(f.comments[1]) == 0 {
		t.Fatalf("expected an escalation comment, got none")
	}
	last := f.comments[1][len(f.comments[1])-1]
	if !strings.Contains(last, "remove the `NeedSupervisor` label") {
		t.Fatalf("escalation comment must include the restart footer, got %q", last)
	}
	// fail() bumps the session generation so a fresh acpx session is created
	// when the resumed run dispatches — the previous session may have been
	// the reason for the escalation.
	if gen, _ := readCounter(r.store(1), sessionGenKey); gen != 1 {
		t.Fatalf("fail() must bump session generation to 1, got %d", gen)
	}
}

// TestRunSameSignatureStreakEscalatesEarly: when two consecutive crashes
// share the same cause signature, maybeRestart escalates after only one
// restart instead of burning through MaxRestarts. The escalation comment
// names the same-error reason so the supervisor sees the real diagnostic
// rather than a generic cap-reached note (issue #515). The cause must be
// substantive (non-empty stderr tail) — a content-free cause no longer
// fast-escalates (issue #652).
func TestRunSameSignatureStreakEscalatesEarly(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, stub(t, "sleep 0.5\ntrue"))
	// Three would be plenty for the cap; the same-signature streak must
	// fire first.
	r.Repo.Prompts[0].MaxRestarts = 3

	if err := os.MkdirAll(r.cloneDir(1), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := lock.Write(r.lockPath(1), lock.Info{PID: 4000000, Match: "stale"}); err != nil {
		t.Fatal(err)
	}
	runDir, err := r.store(1).CreateRun(now().Add(-time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(runDir, agent.OutputFile), []byte(crashedOutput), 0o644); err != nil {
		t.Fatal(err)
	}
	// A real stderr tail gives the cause a substantive signature. Without
	// it, crashSignature would return "" for the content-free generic
	// fallback and the streak escalation would (correctly, per #652) not
	// fire — but here we're exercising the "same real error repeats" path.
	if err := os.WriteFile(filepath.Join(runDir, agent.StderrFile), []byte("panic: runtime error: index out of range"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := r.store(1).Set(promptKey, "plan"); err != nil {
		t.Fatal(err)
	}
	if err := r.store(1).Set(sessionKey, "agentloop-r-issue-1"); err != nil {
		t.Fatal(err)
	}
	// Pre-seed the same-signature streak as if this is the second crash
	// in a row with the same cause. The signature is normalised, so it is
	// stable across runs; we lift it directly from the helpers to avoid
	// re-deriving the exact failNote+stderrTail wording inside the test.
	prevSig := crashSignature(failNote(agent.Result{}) + stderrTail(runDir))
	if err := r.store(1).Set(crashSignatureKey, prevSig); err != nil {
		t.Fatal(err)
	}
	if err := r.store(1).Set(sameCrashStreakKey, "1"); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	got := labelsOf(f, 1)
	if !contains(got, SupervisorLabel) {
		t.Fatalf("expected same-signature streak to escalate, labels = %v", got)
	}
	if len(f.comments[1]) == 0 || !strings.Contains(f.comments[1][0], "same error") {
		t.Fatalf("expected a same-error escalation comment, got %v", f.comments[1])
	}
	// Crucially, the restart budget was NOT consumed — the streak check
	// fires before maybeRestart writes restartsKey, so the supervisor sees
	// the real diagnostic rather than a cap-reached generic.
	if v, ok, _ := r.store(1).Get(restartsKey); ok && v != "" {
		t.Fatalf("restartsKey must not be bumped by the same-signature short-circuit, got %q", v)
	}
}

// transcriptWithPendingBash is one of acpx's mid-flight signatures: a leading
// agent narration chunk (so ParseResult registers sawJSON=true and reports
// Crashed=true on the result-less stream), then a Bash tool_call announced
// as "pending" with the command in rawInput and no matching tool_call_update
// to mark it completed. The stream simply ends here — i.e. the run was
// stopped while this command was still running (issue #559).
const transcriptWithPendingBash = `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"running e2e..."}}}}
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"_meta":{"claudeCode":{"toolName":"Bash"}},"toolCallId":"t1","sessionUpdate":"tool_call","rawInput":{"command":"task test-e2e-dagger"},"status":"pending","title":"task test-e2e-dagger","kind":"execute"}}}
`

// TestRunSameSignatureEscalationCommentNamesInFlightCommand: when the
// same-signature streak escalates a crashed run, the comment must name the
// command the agent was running when its process died (issue #559). The
// motivating case was #36: two heavy Dagger E2E timeouts escalated with
// "agent: exit / crashed 2× with the same error" and nothing the supervisor
// could triage from.
func TestRunSameSignatureEscalationCommentNamesInFlightCommand(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, stub(t, "sleep 0.5\ntrue"))
	r.Repo.Prompts[0].MaxRestarts = 3

	if err := os.MkdirAll(r.cloneDir(1), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := lock.Write(r.lockPath(1), lock.Info{PID: 4000000, Match: "stale"}); err != nil {
		t.Fatal(err)
	}
	runDir, err := r.store(1).CreateRun(now().Add(-time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(runDir, agent.OutputFile), []byte(transcriptWithPendingBash), 0o644); err != nil {
		t.Fatal(err)
	}
	// Substantive stderr keeps the cause signature non-empty; without it
	// the streak short-circuit would (correctly, per issue #652) refuse to
	// fast-escalate a content-free cause.
	if err := os.WriteFile(filepath.Join(runDir, agent.StderrFile), []byte("panic: runtime error: index out of range"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := r.store(1).Set(promptKey, "plan"); err != nil {
		t.Fatal(err)
	}
	if err := r.store(1).Set(sessionKey, "agentloop-r-issue-1"); err != nil {
		t.Fatal(err)
	}
	prevSig := crashSignature(failNote(agent.Result{Crashed: true}) + stderrTail(runDir))
	if err := r.store(1).Set(crashSignatureKey, prevSig); err != nil {
		t.Fatal(err)
	}
	if err := r.store(1).Set(sameCrashStreakKey, "1"); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := labelsOf(f, 1); !contains(got, SupervisorLabel) {
		t.Fatalf("expected same-signature streak to escalate, labels = %v", got)
	}
	if len(f.comments[1]) == 0 {
		t.Fatalf("no escalation comment posted")
	}
	c := f.comments[1][0]
	for _, want := range []string{"Last command still running", "task test-e2e-dagger", "(Bash)"} {
		if !strings.Contains(c, want) {
			t.Errorf("escalation comment missing %q in %q", want, c)
		}
	}
}

// TestRunRepeatedTimeoutsEscalationCommentNamesInFlightCommand: the
// MaxTimeouts escalation comment must also name the in-flight command. The
// k8s activeDeadlineSeconds path was the second one the issue called out.
func TestRunRepeatedTimeoutsEscalationCommentNamesInFlightCommand(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, "")
	r.Dispatcher = &timeoutTestDispatcher{
		sf: agent.StartFailure{
			Reason:       "DeadlineExceeded",
			Message:      "Job exceeded activeDeadlineSeconds",
			AgentStarted: true,
			Timeout:      true,
		},
		ok: true,
	}
	r.Repo.Prompts[0].MaxTimeouts = 2
	stageTimeoutMissingOutput(t, r, 1)
	runDir, ok, err := r.store(1).LatestRunDir()
	if err != nil || !ok {
		t.Fatalf("LatestRunDir: %v / ok=%v", err, ok)
	}
	if err := os.WriteFile(filepath.Join(runDir, agent.OutputFile), []byte(transcriptWithPendingBash), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := r.store(1).Set(timeoutsKey, "2"); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := labelsOf(f, 1); !contains(got, SupervisorLabel) {
		t.Fatalf("budget-exhausted timeout should escalate, labels = %v", got)
	}
	if len(f.comments[1]) == 0 {
		t.Fatalf("no escalation comment posted")
	}
	c := f.comments[1][0]
	for _, want := range []string{"Last command still running", "task test-e2e-dagger", "(Bash)"} {
		if !strings.Contains(c, want) {
			t.Errorf("escalation comment missing %q in %q", want, c)
		}
	}
}

// TestRunningCommandNoteWithoutRunningTool: a transcript whose last tool
// call completed (the agent was thinking when the wall hit) does not yield
// a code-fenced quote — instead it says so explicitly so the supervisor is
// not left guessing.
func TestRunningCommandNoteWithoutRunningTool(t *testing.T) {
	tmp := t.TempDir()
	stream := `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"_meta":{"claudeCode":{"toolName":"Bash"}},"toolCallId":"t1","sessionUpdate":"tool_call","rawInput":{"command":"ls"},"status":"pending","title":"ls","kind":"execute","content":[]}}}
{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"_meta":{"claudeCode":{"toolName":"Bash"}},"toolCallId":"t1","sessionUpdate":"tool_call_update","status":"completed","content":[{"type":"content","content":{"type":"text","text":"out"}}]}}}
`
	if err := os.WriteFile(filepath.Join(tmp, agent.OutputFile), []byte(stream), 0o644); err != nil {
		t.Fatal(err)
	}
	note := runningCommandNote(tmp)
	if !strings.Contains(note, "No command was running") {
		t.Errorf("expected 'No command was running' note, got %q", note)
	}
	if strings.Contains(note, "```") {
		t.Errorf("note should not fence anything when no tool was in flight: %q", note)
	}
}

// TestRunningCommandNoteTruncatesLongCommand: a very long command body
// (e.g. an inlined heredoc) is capped so the escalation comment cannot
// exceed the tracker's per-comment length limit. The cap leaves a clear
// "... (truncated)" marker so the supervisor knows there was more.
func TestRunningCommandNoteTruncatesLongCommand(t *testing.T) {
	tmp := t.TempDir()
	// Build a Bash rawInput whose .command field is much larger than the
	// runningCommandMaxChars cap.
	bigCmd := strings.Repeat("x", runningCommandMaxChars*2)
	rawInput, err := json.Marshal(map[string]string{"command": bigCmd})
	if err != nil {
		t.Fatal(err)
	}
	stream := `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"_meta":{"claudeCode":{"toolName":"Bash"}},"toolCallId":"t1","sessionUpdate":"tool_call","rawInput":` + string(rawInput) + `,"status":"pending","title":"big","kind":"execute","content":[]}}}` + "\n"
	if err := os.WriteFile(filepath.Join(tmp, agent.OutputFile), []byte(stream), 0o644); err != nil {
		t.Fatal(err)
	}
	note := runningCommandNote(tmp)
	if !strings.Contains(note, "... (truncated)") {
		t.Errorf("expected truncation marker, got %q", note[:min(len(note), 200)])
	}
	if len(note) > runningCommandMaxChars+512 {
		t.Errorf("note unexpectedly large: %d bytes", len(note))
	}
}

// TestCrashSignatureStable: two cause strings that only differ in
// whitespace / letter case hash to the same signature; truly different
// causes hash to different signatures; an empty cause hashes to "" so the
// caller treats it as "no signature available".
func TestCrashSignatureStable(t *testing.T) {
	a := crashSignature("agentloop: the agent run failed: connection reset")
	b := crashSignature("Agentloop:   the   AGENT   run failed:\nconnection reset\n")
	if a == "" {
		t.Fatalf("non-empty cause must produce a non-empty signature")
	}
	if a != b {
		t.Fatalf("normalised causes must hash the same, got %q vs %q", a, b)
	}
	c := crashSignature("agentloop: the agent run failed: disk full")
	if a == c {
		t.Fatalf("different causes must hash to different signatures")
	}
	if got := crashSignature(""); got != "" {
		t.Fatalf("empty cause must hash to empty signature, got %q", got)
	}
}

// TestCrashSignatureContentFreeFallback: the generic failNoteEmpty
// fallback (the cause a run produces when it emits nothing usable) must
// hash to the "" sentinel so maybeRestart does not treat two no-output
// failures as evidence of a deterministic crash. Issue #652: those
// failures are typically transient (dispatch race, worker eviction, auth
// blip) and fast-escalation on their identical content-free signature
// turns a recoverable hiccup into a human escalation.
func TestCrashSignatureContentFreeFallback(t *testing.T) {
	if got := crashSignature(failNoteEmpty); got != "" {
		t.Fatalf("failNoteEmpty must hash to empty signature, got %q", got)
	}
	// Whitespace/case variants of the sentinel still count as content-free.
	if got := crashSignature("  " + strings.ToUpper(failNoteEmpty) + "\n"); got != "" {
		t.Fatalf("normalised failNoteEmpty must hash to empty signature, got %q", got)
	}
	// But a real error message combined with the generic fallback (e.g. a
	// stderr tail appended) is substantive and still hashes normally.
	if got := crashSignature(failNoteEmpty + "\n\npanic: runtime error"); got == "" {
		t.Fatalf("cause with real content must produce a non-empty signature")
	}
}

// TestRunningCommandNoteEmptyTranscript: a run whose output.json exists
// but is 0 bytes (the agent never wrote anything) must report "produced
// no output" and never the misleading "generating a response" line.
// Issue #652: this used to collapse into the same "generating a response"
// path as the real mid-response case because LastRunningTool returned
// ok=false for both.
func TestRunningCommandNoteEmptyTranscript(t *testing.T) {
	tmp := t.TempDir()
	if err := os.WriteFile(filepath.Join(tmp, agent.OutputFile), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tmp, agent.StderrFile), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	note := runningCommandNote(tmp)
	if !strings.Contains(note, "produced no output") {
		t.Errorf("expected 'produced no output' note for empty transcript, got %q", note)
	}
	if strings.Contains(note, "generating a response") {
		t.Errorf("empty transcript must not be reported as 'generating a response', got %q", note)
	}
	if strings.Contains(note, "```") {
		t.Errorf("empty transcript must not carry a code fence, got %q", note)
	}
}

// TestRunningCommandNoteEmptyTranscriptQuotesStartFailure: when a
// start-failure.json sidecar is present on an empty-transcript run, the
// note must quote its reason/message so the escalation carries a real
// cause instead of just the generic "no result was produced" line.
// Issue #652 acceptance criterion.
func TestRunningCommandNoteEmptyTranscriptQuotesStartFailure(t *testing.T) {
	tmp := t.TempDir()
	if err := os.WriteFile(filepath.Join(tmp, agent.OutputFile), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	sfBody, err := json.Marshal(startFailure{
		Reason:  "ImagePullBackOff",
		Message: "manifest for foo/bar:latest not found",
		Kind:    "infra",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tmp, "start-failure.json"), sfBody, 0o644); err != nil {
		t.Fatal(err)
	}
	note := runningCommandNote(tmp)
	if !strings.Contains(note, "produced no output") {
		t.Errorf("expected 'produced no output' note, got %q", note)
	}
	if !strings.Contains(note, "Dispatch/worker cause") {
		t.Errorf("expected 'Dispatch/worker cause' header when sidecar present, got %q", note)
	}
	if !strings.Contains(note, "ImagePullBackOff") {
		t.Errorf("expected sidecar Reason quoted in note, got %q", note)
	}
	if !strings.Contains(note, "manifest for foo/bar:latest not found") {
		t.Errorf("expected sidecar Message quoted in note, got %q", note)
	}
}

// TestRunEmptyOutputPersistsNoOutputStartFailure: when finishOne sees a
// run that produced no usable output (0-byte output.json / no JSON at
// all) and the dispatcher classifier had no signal to name, a "no-output"
// start-failure.json sidecar is persisted so the escalation and the Web
// UI carry a human-readable cause instead of just the generic "no result
// was produced" fallback. Issue #652 acceptance criterion: an empty-
// output run must not leave the supervisor with zero diagnostic content.
func TestRunEmptyOutputPersistsNoOutputStartFailure(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, "")
	// ok:false → dispatcher has no infra/timeout signal to name, so
	// finishOne falls through to the "no-output" branch instead of routing
	// to handleInfraFailure / handleTimeout.
	r.Dispatcher = &timeoutTestDispatcher{ok: false}
	r.Repo.Prompts[0].MaxRestarts = 0 // no session-resume; fall straight through to escalation

	stageTimeoutMissingOutput(t, r, 1)
	runDir, ok, err := r.store(1).LatestRunDir()
	if err != nil || !ok {
		t.Fatalf("LatestRunDir: %v ok=%v", err, ok)
	}
	// 0-byte output.json: ReadResult succeeds with an empty Result. This is
	// the exact signature seen on otelhouse#46 that motivated issue #652.
	if err := os.WriteFile(filepath.Join(runDir, agent.OutputFile), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(runDir, agent.StderrFile), nil, 0o644); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	body, err := os.ReadFile(filepath.Join(runDir, "start-failure.json"))
	if err != nil {
		t.Fatalf("read start-failure.json: %v", err)
	}
	var sf struct {
		Reason  string `json:"reason"`
		Message string `json:"message"`
		Kind    string `json:"kind"`
	}
	if err := json.Unmarshal(body, &sf); err != nil {
		t.Fatalf("decode start-failure.json: %v (body=%s)", err, body)
	}
	if sf.Reason != "no-output" {
		t.Errorf("Reason = %q, want no-output", sf.Reason)
	}
	if sf.Kind != "no-output" {
		t.Errorf("Kind = %q, want no-output", sf.Kind)
	}
	if !strings.Contains(sf.Message, "no output") {
		t.Errorf("Message must describe the failure, got %q", sf.Message)
	}
}

// TestRunEmptyOutputEscalationQuotesRealCause: the NeedSupervisor
// escalation for a no-output run must quote a real cause (the persisted
// start-failure.json body) and must NOT report "generating a response".
// Issue #652 acceptance criteria: an agent run with an empty output.json
// is reported as "produced no output" and the escalation cites the
// persisted dispatch cause.
func TestRunEmptyOutputEscalationQuotesRealCause(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, "")
	r.Dispatcher = &timeoutTestDispatcher{ok: false}
	// MaxRestarts=0 forces the fail path directly (no acpx-session resume).
	// The escalation comment carries the diagnostic we want to assert on.
	r.Repo.Prompts[0].MaxRestarts = 0

	stageTimeoutMissingOutput(t, r, 1)
	runDir, ok, err := r.store(1).LatestRunDir()
	if err != nil || !ok {
		t.Fatalf("LatestRunDir: %v ok=%v", err, ok)
	}
	if err := os.WriteFile(filepath.Join(runDir, agent.OutputFile), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(runDir, agent.StderrFile), nil, 0o644); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	if got := labelsOf(f, 1); !contains(got, SupervisorLabel) {
		t.Fatalf("empty-output run should escalate, labels = %v", got)
	}
	if len(f.comments[1]) == 0 {
		t.Fatalf("no escalation comment posted")
	}
	c := f.comments[1][0]
	if !strings.Contains(c, "produced no output") {
		t.Errorf("escalation must report 'produced no output', got %q", c)
	}
	if strings.Contains(c, "generating a response") {
		t.Errorf("escalation must NOT report 'generating a response' for empty transcript, got %q", c)
	}
	if !strings.Contains(c, "Dispatch/worker cause") {
		t.Errorf("escalation must quote persisted dispatch cause, got %q", c)
	}
	if !strings.Contains(c, "no-output") {
		t.Errorf("escalation must include the no-output Reason, got %q", c)
	}
}

// TestRunningCommandNoteEmptyTranscriptNamesRunID: without a
// start-failure.json sidecar, the empty-transcript note names the run id
// so an operator can grep the daemon log. Issue #652: when the lower-
// layer cause could not be captured, the escalation should at least tell
// the human where to look.
func TestRunningCommandNoteEmptyTranscriptNamesRunID(t *testing.T) {
	root := t.TempDir()
	runDir := filepath.Join(root, "run-20260630T064711")
	if err := os.MkdirAll(runDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(runDir, agent.OutputFile), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	note := runningCommandNote(runDir)
	if !strings.Contains(note, "produced no output") {
		t.Errorf("expected 'produced no output' note, got %q", note)
	}
	if !strings.Contains(note, "run-20260630T064711") {
		t.Errorf("expected run id in note when no sidecar cause, got %q", note)
	}
	if !strings.Contains(note, "daemon log") {
		t.Errorf("expected 'daemon log' hint in note, got %q", note)
	}
}

func TestRunnerWorkerHelperFallback(t *testing.T) {
	// With no WorkerHelperCmd set (non-devcontainer / tests), the install path
	// falls back to HelperCmd — preserving existing behaviour.
	r := &Runner{HelperCmd: "!'/usr/local/bin/agentloop' git-credential"}
	if got := r.workerHelper(); got != r.HelperCmd {
		t.Errorf("empty WorkerHelperCmd should fall back to HelperCmd, got %q", got)
	}
	// When set (devcontainer worker), it wins over HelperCmd so the per-clone
	// helper points at the injected binary the worker can actually exec.
	r.WorkerHelperCmd = "!'/agentloop-bin/agentloop' git-credential"
	if got := r.workerHelper(); got != r.WorkerHelperCmd {
		t.Errorf("WorkerHelperCmd should take precedence, got %q", got)
	}
}

// capacityFailure is the StartFailure the k8s dispatcher reports for a Pod the
// scheduler could not place — the shape every capacity test drives.
func capacityFailure() agent.StartFailure {
	return agent.StartFailure{
		Reason:  reasonUnschedulable,
		Message: "0/1 nodes are available: 1 Insufficient memory.",
	}
}

// TestRunUnschedulableWaitsForCapacity: an unschedulable worker Pod means the
// cluster is full, not that the issue is broken. It must go back to InputLabel
// behind a backoff WITHOUT consuming the infra-retry budget, so a busy cluster
// can never walk an otherwise-healthy issue into NeedSupervisor (issue #1086).
func TestRunUnschedulableWaitsForCapacity(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, "")
	r.Dispatcher = &infraTestDispatcher{sf: capacityFailure(), infra: true}
	stageInfraFailure(t, r, 1)

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	got := labelsOf(f, 1)
	if contains(got, SupervisorLabel) {
		t.Fatalf("capacity backpressure must never escalate, labels = %v", got)
	}
	if !contains(got, "loop/plan") || contains(got, "loop/plan-in-process") {
		t.Fatalf("capacity wait must move the issue back to InputLabel, labels = %v", got)
	}
	// The infra budget belongs to broken infrastructure. A full cluster must
	// not spend it — otherwise five busy ticks quarantine the issue.
	if v, ok, _ := r.store(1).Get(infraRetriesKey); ok {
		t.Errorf("infra-retries counter = %q, want unset on a capacity wait", v)
	}
	if v, ok, _ := r.store(1).Get(restartsKey); ok {
		t.Errorf("restarts counter = %q, want unset on a capacity wait", v)
	}
	if v, ok, _ := r.store(1).Get(infraNextAttemptKey); !ok || v == "" {
		t.Fatalf("next-attempt timestamp = (%q, %v), want a backoff timestamp", v, ok)
	}
	if r.stats.capacityWaited != 1 {
		t.Errorf("capacityWaited = %d, want 1", r.stats.capacityWaited)
	}
	if r.stats.infraRetried != 0 || r.stats.infraEscalated != 0 {
		t.Errorf("infraRetried/infraEscalated = %d/%d, want 0/0 (capacity is its own lane)",
			r.stats.infraRetried, r.stats.infraEscalated)
	}
	// The capacity note is coalesced into the run-status ledger (#1177), a
	// single entry rather than a comment per wait.
	if got := r.loadRunStatus(1); len(got) != 1 {
		t.Fatalf("run-status entries = %d, want 1", len(got))
	}
	rs := latestRunStatus(t, r, 1)
	for _, want := range []string{"Unschedulable", "Insufficient memory", "capacity backpressure"} {
		if !strings.Contains(rs, want) {
			t.Errorf("run-status note missing %q in %q", want, rs)
		}
	}
	// The sidecar must say "capacity" so the per-run UI and retro tooling can
	// tell a queued run from a broken one.
	runDir, ok, err := r.store(1).LatestRunDir()
	if err != nil || !ok {
		t.Fatalf("LatestRunDir(1): ok=%v err=%v", ok, err)
	}
	body, err := os.ReadFile(filepath.Join(runDir, StartFailureFile))
	if err != nil {
		t.Fatalf("read start-failure.json: %v", err)
	}
	if !strings.Contains(string(body), `"kind":"capacity"`) {
		t.Errorf("start-failure.json kind is not capacity: %s", body)
	}
}

// TestRunUnschedulableNeverEscalatesWithBudgetSpent: even with the infra-retry
// budget already exhausted by earlier, genuine infra failures, a capacity wait
// still re-queues rather than escalating — the budget is not consulted at all.
func TestRunUnschedulableNeverEscalatesWithBudgetSpent(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, "")
	r.Dispatcher = &infraTestDispatcher{sf: capacityFailure(), infra: true}
	stageInfraFailure(t, r, 1)
	if err := r.store(1).Set(infraRetriesKey, "99"); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	got := labelsOf(f, 1)
	if contains(got, SupervisorLabel) {
		t.Fatalf("capacity wait escalated with the infra budget spent, labels = %v", got)
	}
	if !contains(got, "loop/plan") {
		t.Fatalf("issue not re-queued to InputLabel, labels = %v", got)
	}
	if v, _, _ := r.store(1).Get(infraRetriesKey); v != "99" {
		t.Errorf("infra-retries = %q, want it left at 99 (untouched)", v)
	}
	if r.stats.infraEscalated != 0 {
		t.Errorf("infraEscalated = %d, want 0", r.stats.infraEscalated)
	}
}

// TestRunUnschedulableCommentsOncePerWait: waiting for a slot spans many ticks,
// so the "cluster is full" note is posted once and then suppressed — otherwise
// a busy afternoon buries the issue in identical comments.
func TestRunUnschedulableCommentsOncePerWait(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, "")
	r.Dispatcher = &infraTestDispatcher{sf: capacityFailure(), infra: true}

	for i := range 2 {
		f.issues[1].Labels = toLabels([]string{"loop/plan-in-process"})
		stageInfraFailure(t, r, 1)
		if err := r.Run(context.Background()); err != nil {
			t.Fatalf("Run %d: %v", i+1, err)
		}
	}

	// The "cluster is full" note is coalesced into a single run-status entry
	// and suppressed on the second wait by capacityWaitNotedKey — not one entry
	// per tick (#1177).
	if got := r.loadRunStatus(1); len(got) != 1 {
		t.Fatalf("run-status entries after two capacity waits = %d, want 1: %v", len(got), got)
	} else if got[0].Count != 1 {
		t.Errorf("capacity note count = %d, want 1 (suppressed on the second wait)", got[0].Count)
	}
	if r.stats.capacityWaited == 0 {
		t.Errorf("capacityWaited = 0, want the wait counted on every tick even when the note is suppressed")
	}
}

// TestRunNonCapacityInfraFailureStillUsesInfraBudget: the capacity lane must
// not swallow real infra failures — an ImagePullBackOff still bumps the
// infra-retry counter and still escalates once the budget runs out.
func TestRunNonCapacityInfraFailureStillUsesInfraBudget(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, "")
	r.Dispatcher = &infraTestDispatcher{
		sf:    agent.StartFailure{Reason: "ImagePullBackOff", Message: "Back-off pulling image"},
		infra: true,
	}
	stageInfraFailure(t, r, 1)

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if v, ok, _ := r.store(1).Get(infraRetriesKey); !ok || v != "1" {
		t.Fatalf("infra-retries = (%q, %v), want (\"1\", true)", v, ok)
	}
	if r.stats.capacityWaited != 0 {
		t.Errorf("capacityWaited = %d, want 0 for a non-capacity infra failure", r.stats.capacityWaited)
	}
}

// stageWindDownOutput is the self-initiated wind-down signature (#1200): the
// worker snapshotted its environment and exited on its own before the
// Kubernetes deadline, stamping errorKind:"timeout" on the output stream. The
// Job therefore never trips DeadlineExceeded, so the dispatcher classifier has
// no timeout signal — finishOne must still route it to handleTimeout from the
// output marker alone.
func stageWindDownOutput(t *testing.T, r *Runner, n int) {
	t.Helper()
	stageTimeoutMissingOutput(t, r, n)
	runDir, ok, err := r.store(n).LatestRunDir()
	if err != nil || !ok {
		t.Fatalf("LatestRunDir: %v / ok=%v", err, ok)
	}
	body := `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"x","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"nearly done"}}}}` + "\n" +
		`{"jsonrpc":"2.0","error":{"message":"agentloop: run wound down at the timeout deadline before finishing; resuming the session","data":{"errorKind":"timeout"}}}` + "\n"
	if err := os.WriteFile(filepath.Join(runDir, agent.OutputFile), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestRunWindDownTimeoutResumesSession: a worker that wound down at its own
// deadline (issue #1200) is routed through the timeout-resume budget even though
// the dispatcher reports no DeadlineExceeded — the errorKind:"timeout" marker on
// the output stream is enough. It bumps the timeouts counter, leaves the restart
// counter untouched, and resumes the same session.
func TestRunWindDownTimeoutResumesSession(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, "")
	// ok:false → the dispatcher has no timeout classification of its own; only
	// the output marker routes this to handleTimeout.
	r.Dispatcher = &timeoutTestDispatcher{ok: false}
	stageWindDownOutput(t, r, 1)

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	if v, ok, _ := r.store(1).Get(timeoutsKey); !ok || v != "1" {
		t.Fatalf("timeouts counter = (%q, %v), want (\"1\", true)", v, ok)
	}
	if _, ok, _ := r.store(1).Get(restartsKey); ok {
		t.Errorf("restarts counter should not be incremented for a wind-down timeout")
	}
	if r.stats.timedOut != 1 {
		t.Errorf("timedOut = %d, want 1", r.stats.timedOut)
	}
	if got := labelsOf(f, 1); contains(got, SupervisorLabel) {
		t.Errorf("a resumable wind-down should not escalate, labels = %v", got)
	}
}

// captureSpecDispatcher records the StartSpec passed to Start so a test can
// assert what the loop's dispatch chokepoint populated onto it.
type captureSpecDispatcher struct {
	localTestDispatcher
	spec agent.StartSpec
}

func (d *captureSpecDispatcher) Start(_ context.Context, _ agent.Issue, spec agent.StartSpec) (lock.Info, error) {
	d.spec = spec
	return lock.Info{Match: "captured"}, nil
}

// TestDispatchForwardsRepoPreflightCommands: every worker launch flows through
// r.dispatch, which stamps the repo's PreflightCommands onto the StartSpec so
// the worker runs the project's capability probes before the agent. Guards the
// single chokepoint so a new dispatch path cannot silently drop the gate.
func TestDispatchForwardsRepoPreflightCommands(t *testing.T) {
	f := newFake()
	r := newRunner(t, f, "")
	d := &captureSpecDispatcher{}
	r.Dispatcher = d
	r.Repo.Config.PreflightCommands = []string{"task analyze --help"}

	if _, err := r.dispatch(context.Background(), agent.Issue{Number: 1}, agent.StartSpec{Session: "s"}); err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	if len(d.spec.PreflightCommands) != 1 || d.spec.PreflightCommands[0] != "task analyze --help" {
		t.Fatalf("dispatched spec.PreflightCommands = %v, want [task analyze --help]", d.spec.PreflightCommands)
	}
}

// TestDispatchLeavesExplicitPreflightCommands: a spec that already carries
// PreflightCommands is left as-is (the chokepoint only fills a nil), so a caller
// can override if it ever needs to.
func TestDispatchLeavesExplicitPreflightCommands(t *testing.T) {
	f := newFake()
	r := newRunner(t, f, "")
	d := &captureSpecDispatcher{}
	r.Dispatcher = d
	r.Repo.Config.PreflightCommands = []string{"from-repo"}

	if _, err := r.dispatch(context.Background(), agent.Issue{Number: 1},
		agent.StartSpec{Session: "s", PreflightCommands: []string{"explicit"}}); err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	if len(d.spec.PreflightCommands) != 1 || d.spec.PreflightCommands[0] != "explicit" {
		t.Fatalf("dispatched spec.PreflightCommands = %v, want [explicit]", d.spec.PreflightCommands)
	}
}

// TestNormalizeRouteNoRouteTokens: the spelled-out forms of "no route" mean
// the default (issue #1483), matched exactly; a declared route of the same name
// still wins; and the unknown-route error names what the prompt declares.
func TestNormalizeRouteNoRouteTokens(t *testing.T) {
	p := &config.Prompt{Name: "code", OutputLabel: "loop/code-done", Routes: map[string]string{"blocked": "later", "approved": "loop/review"}}
	for _, tok := range []string{"none", "null", "nothing", "-"} {
		if got := normalizeRoute(p, tok); got != "" {
			t.Errorf("normalizeRoute(%q) = %q, want the empty route", tok, got)
		}
	}
	if got := normalizeRoute(p, "None"); got != "None" {
		t.Errorf("the match is exact: normalizeRoute(None) = %q", got)
	}

	p.Routes["none"] = "later"
	if got := normalizeRoute(p, "none"); got != "none" {
		t.Errorf("a declared route named none must be kept, got %q", got)
	}

	_, err := routeTarget(p, "ci-pending")
	if err == nil || !strings.Contains(err.Error(), "declares: approved, blocked, none") {
		t.Errorf("unknown-route error must list the declared routes, got %v", err)
	}
	_, err = routeTarget(&config.Prompt{Name: "plan"}, "ci-pending")
	if err == nil || !strings.Contains(err.Error(), "declares no routes") {
		t.Errorf("unknown-route error must say the prompt declares no routes, got %v", err)
	}
}

// TestNoneRouteStillWaitsForCI: `none` behaves like an absent marker, so a code
// run that emits it is held in the CI gate rather than skipping it.
func TestNoneRouteStillWaitsForCI(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-in-process")
	r := newRunner(t, f, "")
	r.stats = newTickStats()
	p := codePrompt()
	p.CIGateLabel = "loop/code-ci-pending"

	stageFinishedRun(t, r, 1, successOutputJSON(t, "Opened the PR.\n\n<!-- loop-route: none -->"))

	if err := r.finishOne(context.Background(), p, *f.issues[1]); err != nil {
		t.Fatalf("finishOne: %v", err)
	}
	got := labelsOf(f, 1)
	if !contains(got, "loop/code-ci-pending") || contains(got, "loop/code-done") || contains(got, SupervisorLabel) {
		t.Fatalf("a none route must wait in the CI gate like no marker, labels = %v", got)
	}
}

// TestUnknownRouteEscalationNamesOpenPR: a coding run escalated over its route
// token says that a PR is open on the issue's branch (issue #1483); a prompt
// that opens no PRs does not claim one.
func TestUnknownRouteEscalationNamesOpenPR(t *testing.T) {
	for _, tc := range []struct {
		name   string
		prompt func() *config.Prompt
		label  string
		want   bool
	}{
		{"code", func() *config.Prompt { p := codePrompt(); p.CIGateLabel = "loop/code-ci-pending"; return p }, "loop/code-in-process", true},
		{"plan", planPrompt, "loop/plan-in-process", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFake()
			f.add(1, "guettli", "open", tc.label)
			f.prsByPrefix = map[string]*tracker.PR{"issue-1-": {Number: 77, HTMLURL: "https://github.com/o/r/pull/77"}}
			r := newRunner(t, f, "")
			r.stats = newTickStats()

			stageFinishedRun(t, r, 1, successOutputJSON(t, "Done.\n\n<!-- loop-route: ci-pending -->"))

			if err := r.finishOne(context.Background(), tc.prompt(), *f.issues[1]); err != nil {
				t.Fatalf("finishOne: %v", err)
			}
			if got := labelsOf(f, 1); !contains(got, SupervisorLabel) {
				t.Fatalf("an unknown route must still escalate, labels = %v", got)
			}
			var note string
			for _, c := range f.comments[1] {
				if strings.Contains(c, "unknown loop-route") {
					note = c
				}
			}
			if note == "" {
				t.Fatalf("no escalation note, comments = %v", f.comments[1])
			}
			if got := strings.Contains(note, "PR #77 (https://github.com/o/r/pull/77) is open on this issue's branch"); got != tc.want {
				t.Fatalf("PR named = %v, want %v; note = %q", got, tc.want, note)
			}
		})
	}
}

// woundDownTestDispatcher is timeoutTestDispatcher with an "old-worker" whose
// liveness the test controls, and a record of Cleanup calls, so the order
// stop-old -> settle -> resume can be asserted.
type woundDownTestDispatcher struct {
	timeoutTestDispatcher
	oldLive    bool
	cleanups   []string
	cleanupErr error // non-nil: the delete fails and the old worker stays live
}

func (d *woundDownTestDispatcher) Live(info lock.Info) bool {
	if info.Match == "old-worker" {
		return d.oldLive
	}
	return d.timeoutTestDispatcher.Live(info)
}

func (d *woundDownTestDispatcher) Cleanup(_ context.Context, info lock.Info) error {
	d.cleanups = append(d.cleanups, info.Match)
	if d.cleanupErr != nil {
		return d.cleanupErr
	}
	if info.Match == "old-worker" {
		d.oldLive = false
	}
	return nil
}

// TestWatchdogResumesWoundDownWorkerAsTimeout pins issue #1440: a worker past
// its budget that already wrote the wind-down marker but did not exit is not
// escalated as hung. The watchdog stops it; the session resumes (counting
// against MaxTimeouts) only after woundDownSettle, so the old worker cannot
// still be writing the snapshot the resumed one restores.
func TestWatchdogResumesWoundDownWorkerAsTimeout(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, "")
	r.Repo.Prompts[0].Timeout = 10 * time.Minute
	d := &woundDownTestDispatcher{oldLive: true}
	r.Dispatcher = d
	clock := now()
	r.Now = func() time.Time { return clock }
	runDir, err := r.store(1).CreateRun(clock.Add(-30 * time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	body := `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"x","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"nearly done"}}}}` + "\n" +
		`{"jsonrpc":"2.0","error":{"message":"agentloop: run wound down at the timeout deadline before finishing; resuming the session","data":{"errorKind":"timeout"}}}` + "\n"
	if err := os.WriteFile(filepath.Join(runDir, agent.OutputFile), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := lock.Write(r.lockPath(1), lock.Info{Match: "old-worker"}); err != nil {
		t.Fatal(err)
	}
	ageLockfile(t, r.lockPath(1))
	for k, v := range map[string]string{promptKey: "plan", sessionKey: "agentloop-r-issue-1"} {
		if err := r.store(1).Set(k, v); err != nil {
			t.Fatal(err)
		}
	}
	run := func() {
		t.Helper()
		if err := r.Run(context.Background()); err != nil {
			t.Fatalf("Run: %v", err)
		}
	}

	// Tick 1: the watchdog stops the old worker, nothing is resumed yet.
	run()
	if got := labelsOf(f, 1); contains(got, SupervisorLabel) {
		t.Fatalf("a wound-down worker must not be escalated as hung, labels = %v", got)
	}
	if len(d.cleanups) != 1 || d.cleanups[0] != "old-worker" || d.startCount != 0 {
		t.Fatalf("tick 1 must stop the old worker only: cleanups=%v starts=%d", d.cleanups, d.startCount)
	}
	if r.stats.woundDownNotExited != 1 || r.stats.hung != 0 {
		t.Errorf("woundDownNotExited=%d hung=%d, want 1 and 0", r.stats.woundDownNotExited, r.stats.hung)
	}

	// Tick 2, inside the settle window: still nothing resumed.
	clock = clock.Add(time.Minute)
	run()
	if d.startCount != 0 {
		t.Fatalf("resumed inside the settle window (starts=%d)", d.startCount)
	}

	// Tick 3, settled: resumed as a timeout.
	clock = clock.Add(woundDownSettle)
	run()
	if d.startCount != 1 {
		t.Fatalf("starts = %d after the settle window, want 1", d.startCount)
	}
	if v, ok, _ := r.store(1).Get(timeoutsKey); !ok || v != "1" {
		t.Fatalf("timeouts counter = (%q, %v), want (\"1\", true)", v, ok)
	}
	for _, c := range f.comments[1] {
		if strings.Contains(c, "treated as hung") {
			t.Fatalf("no hung note expected, got %q", c)
		}
	}
}

// TestWatchdogEscalatesWoundDownWorkerThatCannotBeStopped: the stop is not a
// way around the hang backstop. A wound-down worker still live 2×woundDownSettle
// after the first stop (here: the Job delete keeps failing) is escalated as
// hung, and the note says the stop failed (issue #1440 review).
func TestWatchdogEscalatesWoundDownWorkerThatCannotBeStopped(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan-in-process")
	r := newRunner(t, f, "")
	r.Repo.Prompts[0].Timeout = 10 * time.Minute
	d := &woundDownTestDispatcher{oldLive: true, cleanupErr: fmt.Errorf("forbidden")}
	r.Dispatcher = d
	clock := now()
	r.Now = func() time.Time { return clock }
	runDir, err := r.store(1).CreateRun(clock.Add(-30 * time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	body := `{"jsonrpc":"2.0","error":{"message":"agentloop: run wound down at the timeout deadline before finishing; resuming the session","data":{"errorKind":"timeout"}}}` + "\n"
	if err := os.WriteFile(filepath.Join(runDir, agent.OutputFile), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := lock.Write(r.lockPath(1), lock.Info{Match: "old-worker"}); err != nil {
		t.Fatal(err)
	}
	ageLockfile(t, r.lockPath(1))
	if err := r.store(1).Set(promptKey, "plan"); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err == nil || !strings.Contains(err.Error(), "forbidden") {
		t.Fatalf("a failing stop must surface as a tick error, got %v", err)
	}
	if got := labelsOf(f, 1); contains(got, SupervisorLabel) {
		t.Fatalf("not escalated before the ceiling, labels = %v", got)
	}

	clock = clock.Add(2*woundDownSettle + time.Second)
	_ = r.Run(context.Background())
	if got := labelsOf(f, 1); !contains(got, SupervisorLabel) {
		t.Fatalf("a worker that cannot be stopped must be escalated, labels = %v", got)
	}
	var note string
	for _, c := range f.comments[1] {
		if strings.Contains(c, "treated as hung") {
			note = c
		}
	}
	if !strings.Contains(note, "could not be stopped within") {
		t.Fatalf("the hung note must say the stop failed, comments = %q", f.comments[1])
	}
}

// TestSweepDeadLocks: a lock whose worker is gone and whose issue finish will
// never visit (closed, deleted, in-process label gone) is removed (#1537);
// one on an in-process, NeedSupervisor or recent lock is left alone.
func TestSweepDeadLocks(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "closed")
	// 2: deleted (absent from the fake)
	f.add(3, "guettli", "open")                         // in-process label removed
	f.add(4, "guettli", "open", "loop/plan-in-process") // finish's job
	f.add(5, "guettli", "open", "loop/plan-in-process", SupervisorLabel)
	f.add(6, "guettli", "open") // dead but recent
	r := newRunner(t, f, "")
	old := r.now().Add(-deadLockGrace - time.Minute)
	for n := 1; n <= 6; n++ {
		if err := lock.Write(r.lockPath(n), lock.Info{PID: 999999999, Match: "gone"}); err != nil {
			t.Fatal(err)
		}
		_ = r.store(n).Set(promptKey, "plan")
		if n != 6 {
			if err := os.Chtimes(r.lockPath(n), old, old); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := r.sweepDeadLocks(context.Background()); err != nil {
		t.Fatal(err)
	}
	for n, wantLock := range map[int]bool{1: false, 2: false, 3: false, 4: true, 5: true, 6: true} {
		if _, ok, _ := lock.Read(r.lockPath(n)); ok != wantLock {
			t.Errorf("issue %d: lock present=%v, want %v", n, ok, wantLock)
		}
	}
	if v, ok, _ := r.store(1).Get(promptKey); ok {
		t.Errorf("issue 1: prompt meta kept: %q", v)
	}
}
