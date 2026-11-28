package tracker

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"

	forges "github.com/git-pkgs/forge"

	"github.com/guettli/agentloop/internal/forgemirror"
)

// Tests for guettli/agentloop#1596 gap 1: a PR found by its head branch is only
// the issue's PR when accept admits it, and a rejected match never hides an
// accepted one behind it.

// onlyAlice is the accept predicate the tests use in place of the loop's
// allowlist check.
func onlyAlice(pr PR) bool { return strings.EqualFold(pr.Author, "alice") }

// TestCachedFindPRMirrorSkipsRejectedAuthor: the mirror path walks matching
// rows lowest number first and skips a stranger's lower-numbered PR on the same
// prefix instead of returning it or giving up.
func TestCachedFindPRMirrorSkipsRejectedAuthor(t *testing.T) {
	c, _, m := cachedTestClient(t)
	_, _ = m.UpsertPR(forgemirror.PRRow{Number: 3, State: "open", HeadBranch: "issue-42-evil", HeadSHA: "s3", Author: "mallory"})
	_, _ = m.UpsertPR(forgemirror.PRRow{Number: 7, State: "open", HeadBranch: "issue-42-real", HeadSHA: "s7", Author: "alice"})
	// under.findPR stays nil: a fall-through to the live client would return
	// nil and fail the assertion.
	got, err := c.FindPRByBranchPrefix(context.Background(), "issue-42-", onlyAlice)
	if err != nil {
		t.Fatal(err)
	}
	if got == nil || got.Number != 7 || got.Author != "alice" {
		t.Fatalf("got %+v, want alice's PR #7 from the mirror", got)
	}
}

// TestCachedFindPRMirrorStrangerOnlyFallsThrough: when every mirrored match is
// rejected, the mirror does not answer "no PR" — the live client is asked (the
// agent's PR may not be mirrored yet) and its answer is filtered too.
func TestCachedFindPRMirrorStrangerOnlyFallsThrough(t *testing.T) {
	c, under, m := cachedTestClient(t)
	_, _ = m.UpsertPR(forgemirror.PRRow{Number: 3, State: "open", HeadBranch: "issue-42-evil", HeadSHA: "s3", Author: "mallory"})
	under.findPR = &PR{Number: 3, Head: "issue-42-evil", HeadSHA: "s3", Author: "mallory"}
	got, err := c.FindPRByBranchPrefix(context.Background(), "issue-42-", onlyAlice)
	if err != nil {
		t.Fatal(err)
	}
	if got != nil {
		t.Fatalf("a stranger's PR must not be returned; got %+v", got)
	}
	under.findPR = &PR{Number: 8, Head: "issue-42-real", HeadSHA: "s8", Author: "alice"}
	got, err = c.FindPRByBranchPrefix(context.Background(), "issue-42-", onlyAlice)
	if err != nil {
		t.Fatal(err)
	}
	if got == nil || got.Number != 8 {
		t.Fatalf("got %+v, want the live client's allowlisted PR #8", got)
	}
	if row, err := m.GetPR(8); err != nil || row.Author != "alice" {
		t.Fatalf("live hit should be mirrored with its author: %+v, %v", row, err)
	}
}

// TestCachedFindPRMirrorUnknownAuthorFallsThrough: a row mirrored before the
// author column existed (author "") is unknown, not allowed — the lookup asks
// the forge instead of trusting it.
func TestCachedFindPRMirrorUnknownAuthorFallsThrough(t *testing.T) {
	c, under, m := cachedTestClient(t)
	_, _ = m.UpsertPR(forgemirror.PRRow{Number: 3, State: "open", HeadBranch: "issue-42-x", HeadSHA: "s3"})
	under.findPR = &PR{Number: 3, Head: "issue-42-x", HeadSHA: "s3", Author: "mallory"}
	got, err := c.FindPRByBranchPrefix(context.Background(), "issue-42-", onlyAlice)
	if err != nil {
		t.Fatal(err)
	}
	if got != nil {
		t.Fatalf("an author-less mirror row must not be trusted; got %+v", got)
	}
}

// TestCachedFindPRConditionalListingSkipsRejectedAuthor: on GitHub the lookup
// resolves from the open-PR listing, newest first. A newer stranger PR on the
// same prefix is skipped and the allowlisted one behind it is returned; a
// prefix only a stranger matches yields nil without a live fall-through.
func TestCachedFindPRConditionalListingSkipsRejectedAuthor(t *testing.T) {
	c, under, m := cachedCondClient(t)
	under.openPRConditional = true
	under.openPRResp = []PR{
		{Number: 12, Head: "issue-42-evil", HeadSHA: "s12", Author: "mallory"},
		{Number: 9, Head: "issue-42-real", HeadSHA: "s9", Author: "Alice"},
		{Number: 5, Head: "issue-5-evil", HeadSHA: "s5", Author: "mallory"},
	}
	got, err := c.FindPRByBranchPrefix(context.Background(), "issue-42-", onlyAlice)
	if err != nil {
		t.Fatal(err)
	}
	if got == nil || got.Number != 9 || got.HeadSHA != "s9" {
		t.Fatalf("got %+v, want allowlisted PR #9", got)
	}
	if _, err := m.GetPR(12); err == nil {
		t.Fatal("the stranger's PR must not be mirrored as a found PR")
	}
	under.findPR = &PR{Number: 5, Head: "issue-5-evil", HeadSHA: "s5", Author: "mallory"}
	got, err = c.FindPRByBranchPrefix(context.Background(), "issue-5-", onlyAlice)
	if err != nil {
		t.Fatal(err)
	}
	if got != nil {
		t.Fatalf("stranger-only prefix must resolve to nil; got %+v", got)
	}
	if n := atomic.LoadInt32(&under.openPRCalls); n != 1 {
		t.Fatalf("openPRCalls = %d, want 1 (listing is cached)", n)
	}
}

// listingPRService serves a fixed open/merged PR list to the raw Client.
type listingPRService struct {
	recordingPRService
	open, merged []forges.PullRequest
}

func (s *listingPRService) List(_ context.Context, _, _ string, opts forges.ListPROpts) ([]forges.PullRequest, error) {
	if opts.State == "merged" {
		return s.merged, nil
	}
	return s.open, nil
}

// listingBranchService answers the branch-list fallback branchSHA uses on a
// forge type it has no single-branch endpoint for, and counts the calls.
type listingBranchService struct {
	fakeBranchService
	branches []forges.Branch
	calls    int
}

func (s *listingBranchService) List(context.Context, string, string, forges.ListBranchOpts) ([]forges.Branch, error) {
	s.calls++
	return s.branches, nil
}

// TestClientFindPRSkipsRejectedAuthor covers the uncached forge client: the
// open and merged lookups skip a stranger's earlier match, and a rejected PR
// costs no head-SHA lookup.
func TestClientFindPRSkipsRejectedAuthor(t *testing.T) {
	prs := &listingPRService{
		open: []forges.PullRequest{
			{Number: 12, Head: "issue-42-evil", Author: forges.User{Login: "mallory"}},
			{Number: 9, Head: "issue-42-real", Author: forges.User{Login: "alice"}},
		},
		merged: []forges.PullRequest{
			{Number: 11, Head: "issue-42-evil", Author: forges.User{Login: "mallory"}},
			{Number: 8, Head: "issue-42-old", Author: forges.User{Login: "alice"}},
		},
	}
	branches := &listingBranchService{branches: []forges.Branch{{Name: "issue-42-real", SHA: "s9"}, {Name: "issue-42-evil", SHA: "s12"}}}
	cli := &Client{forge: &listingForge{recordingForge: recordingForge{branches: branches}, prs: prs}, owner: "o", repo: "r"}

	got, err := cli.FindPRByBranchPrefix(context.Background(), "issue-42-", onlyAlice)
	if err != nil {
		t.Fatal(err)
	}
	if got == nil || got.Number != 9 || got.HeadSHA != "s9" || got.Author != "alice" {
		t.Fatalf("open lookup = %+v, want alice's #9 with sha s9", got)
	}
	if branches.calls != 1 {
		t.Fatalf("branch lookups = %d, want 1 (none for the rejected PR)", branches.calls)
	}
	merged, err := cli.FindMergedPRByBranchPrefix(context.Background(), "issue-42-", onlyAlice)
	if err != nil {
		t.Fatal(err)
	}
	if merged == nil || merged.Number != 8 {
		t.Fatalf("merged lookup = %+v, want alice's #8", merged)
	}
	// A nil accept keeps the old first-match behaviour.
	if first, _ := cli.FindPRByBranchPrefix(context.Background(), "issue-42-", nil); first == nil || first.Number != 12 {
		t.Fatalf("nil accept = %+v, want first match #12", first)
	}
}

// listingForge is recordingForge with a PR service that can List.
type listingForge struct {
	recordingForge
	prs forges.PullRequestService
}

func (f *listingForge) PullRequests() forges.PullRequestService { return f.prs }
