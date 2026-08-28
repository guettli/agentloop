package loop

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	forges "github.com/git-pkgs/forge"

	"github.com/guettli/agentloop/internal/config"
)

// TestRoutingCandidatesSameHostOnly is the enforcement point from the issue:
// only configured repos on the SAME forge host are candidate destinations. A
// sibling on another host, or an unparseable URL, is excluded — and a repo the
// forge token can see but the operator never configured never appears here at
// all, because candidates come solely from RepoRoutingTargets.
func TestRoutingCandidatesSameHostOnly(t *testing.T) {
	r := &Runner{
		Repo: &config.Repo{Name: "web", Config: &config.Config{RepoURL: "https://github.com/o/web"}},
		RepoRoutingTargets: []RepoRoutingTarget{
			{Name: "api", RepoURL: "https://github.com/o/api"},
			{Name: "elsewhere", RepoURL: "https://gitlab.com/o/x"},
			{Name: "broken", RepoURL: "::not-a-url"},
		},
	}
	got := r.routingCandidates()
	if len(got) != 1 {
		t.Fatalf("want exactly 1 same-host candidate, got %d: %+v", len(got), got)
	}
	if got[0].Name != "api" || got[0].Owner != "o" || got[0].Repo != "api" || got[0].Domain != "github.com" {
		t.Errorf("candidate not resolved as expected: %+v", got[0])
	}
}

// TestRepoRoutingActiveGate: the lane is off unless opted in AND there is a
// same-host sibling to move to.
func TestRepoRoutingActiveGate(t *testing.T) {
	base := func() *Runner {
		return &Runner{
			Repo:               &config.Repo{Name: "web", Config: &config.Config{RepoURL: "https://github.com/o/web"}},
			RepoRoutingTargets: []RepoRoutingTarget{{Name: "api", RepoURL: "https://github.com/o/api"}},
		}
	}
	off := base()
	if off.repoRoutingActive() {
		t.Error("lane must be off when RepoRoutingEnabled is false")
	}
	on := base()
	on.Repo.Config.RepoRoutingEnabled = true
	if !on.repoRoutingActive() {
		t.Error("lane must be on when enabled with a same-host sibling")
	}
	noTargets := base()
	noTargets.Repo.Config.RepoRoutingEnabled = true
	noTargets.RepoRoutingTargets = nil
	if noTargets.repoRoutingActive() {
		t.Error("lane must be off with no candidate targets")
	}
}

func TestRepoRouteDecision(t *testing.T) {
	cases := []struct {
		route   string
		count   int
		wantIdx int
		keep    bool
	}{
		// "keep" verdicts: empty, explicit keep, out-of-range, unparseable,
		// unknown token, and no-candidates all leave the issue here (keep=true).
		{"", 3, 0, true},
		{"keep", 3, 0, true},
		{"KEEP", 3, 0, true},
		{"move-4", 3, 0, true},
		{"move-0", 3, 0, true},
		{"move-x", 3, 0, true},
		{"garbage", 3, 0, true},
		{"move-1", 0, 0, true},
		// "move" verdicts: a valid in-range move-N selects candidate N.
		{"move-1", 3, 1, false},
		{"move-3", 3, 3, false},
	}
	for _, c := range cases {
		idx, keep := repoRouteDecision(c.route, c.count)
		if idx != c.wantIdx || keep != c.keep {
			t.Errorf("repoRouteDecision(%q,%d) = (%d,%v); want (%d,%v)", c.route, c.count, idx, keep, c.wantIdx, c.keep)
		}
	}
}

func TestParseConfirmation(t *testing.T) {
	cases := []struct {
		body    string
		yes, no bool
	}{
		{"yes", true, false},
		{"Yes please", true, false},
		{"@agentloop yes", true, false},
		{"YEP", true, false},
		{"no", false, true},
		{"No, keep it", false, true},
		{"don't move it", false, true},
		{"> quoted line\nyes", true, false},
		{"maybe later", false, false},
		{"", false, false},
	}
	for _, c := range cases {
		yes, no := parseConfirmation(c.body)
		if yes != c.yes || no != c.no {
			t.Errorf("parseConfirmation(%q) = (%v,%v); want (%v,%v)", c.body, yes, no, c.yes, c.no)
		}
	}
}

// TestBuildRepoRoutingPromptShape checks the detection prompt lists the
// candidates numbered and instructs the move-N / keep marker contract.
func TestBuildRepoRoutingPromptShape(t *testing.T) {
	issue := forges.Issue{Number: 7, Title: "API returns 500", Body: "the /api endpoint crashes"}
	cands := []routingCandidate{
		{Name: "api", RepoURL: "https://github.com/o/api"},
		{Name: "docs", RepoURL: "https://github.com/o/docs"},
	}
	got := buildRepoRoutingPrompt("web", "https://github.com/o/web", issue, cands)
	for _, want := range []string{
		"1. api (https://github.com/o/api)",
		"2. docs (https://github.com/o/docs)",
		"loop-route: move-N",
		"loop-route: keep",
		"API returns 500",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("prompt missing %q\n---\n%s", want, got)
		}
	}
}

// TestProposeRepoMoveParks: proposing a move stores the proposal, adds the
// parked label, and posts a confirmation comment addressed to the author and
// prefixed so it never self-triggers the resume scan.
func TestProposeRepoMoveParks(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open")
	f.authoredComments = map[int][]forges.Comment{
		1: {{ID: 3, Body: "some earlier context", Author: forges.User{Login: "guettli"}}},
	}
	r := newRunner(t, f, "")
	target := routingCandidate{Name: "api", RepoURL: "https://github.com/o/api", Domain: "github.com", Owner: "o", Repo: "api"}

	if err := r.proposeRepoMove(context.Background(), 1, target, "this is about the API"); err != nil {
		t.Fatalf("proposeRepoMove: %v", err)
	}
	if !contains(labelsOf(f, 1), RepoMoveProposedLabel) {
		t.Errorf("issue must carry %q; got %v", RepoMoveProposedLabel, labelsOf(f, 1))
	}
	v, ok, _ := r.store(1).Get(repoRouteProposalKey)
	if !ok {
		t.Fatal("proposal must be persisted")
	}
	var prop repoRouteProposal
	if err := json.Unmarshal([]byte(v), &prop); err != nil {
		t.Fatalf("proposal JSON: %v", err)
	}
	if prop.Target.Name != "api" || prop.Author != "guettli" || prop.AfterCommentID != 3 {
		t.Errorf("proposal not as expected: %+v", prop)
	}
	if len(f.comments[1]) != 1 {
		t.Fatalf("want one confirmation comment; got %d", len(f.comments[1]))
	}
	body := f.comments[1][0]
	if !strings.HasPrefix(strings.TrimSpace(body), agentloopCommentPrefix) {
		t.Errorf("confirmation must be prefixed so it does not self-trigger; got %q", body)
	}
	if !strings.Contains(body, "@guettli") || !strings.Contains(body, "api") {
		t.Errorf("confirmation must address the author and name the target; got %q", body)
	}
}

// TestResumeRepoMoveYes transfers the issue on a "yes" reply from the author.
func TestResumeRepoMoveYes(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", RepoMoveProposedLabel)
	f.authoredComments = map[int][]forges.Comment{
		1: {{ID: 9, Body: "yes move it", Author: forges.User{Login: "guettli"}}},
	}
	r := newRunner(t, f, "")
	seedProposal(t, r, 1, "api", "o", "api", 0)

	if err := r.resumeRepoMoves(context.Background()); err != nil {
		t.Fatalf("resumeRepoMoves: %v", err)
	}
	if len(f.transferCalls) != 1 {
		t.Fatalf("want one transfer; got %d", len(f.transferCalls))
	}
	if f.transferCalls[0].Owner != "o" || f.transferCalls[0].Repo != "api" || f.transferCalls[0].Number != 1 {
		t.Errorf("transfer target wrong: %+v", f.transferCalls[0])
	}
	if _, ok := f.issues[1]; ok {
		t.Error("issue should have left this repo after transfer")
	}
	if v, _, _ := r.store(1).Get(repoRouteCheckedKey); v == "" {
		t.Error("issue should be marked checked after a successful move")
	}
}

// TestResumeRepoMoveNo clears the park (no transfer) on a "no" reply.
func TestResumeRepoMoveNo(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", RepoMoveProposedLabel)
	f.authoredComments = map[int][]forges.Comment{
		1: {{ID: 9, Body: "no, keep here", Author: forges.User{Login: "guettli"}}},
	}
	r := newRunner(t, f, "")
	seedProposal(t, r, 1, "api", "o", "api", 0)

	if err := r.resumeRepoMoves(context.Background()); err != nil {
		t.Fatalf("resumeRepoMoves: %v", err)
	}
	if len(f.transferCalls) != 0 {
		t.Fatalf("no transfer expected on decline; got %d", len(f.transferCalls))
	}
	if contains(labelsOf(f, 1), RepoMoveProposedLabel) {
		t.Errorf("parked label must be cleared on decline; got %v", labelsOf(f, 1))
	}
	if v, _, _ := r.store(1).Get(repoRouteCheckedKey); v == "" {
		t.Error("issue should be marked checked after a decline")
	}
}

// TestResumeRepoMoveAmbiguous keeps the issue parked and nudges once when the
// reply is neither yes nor no.
func TestResumeRepoMoveAmbiguous(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", RepoMoveProposedLabel)
	f.authoredComments = map[int][]forges.Comment{
		1: {{ID: 9, Body: "hmm not sure", Author: forges.User{Login: "guettli"}}},
	}
	r := newRunner(t, f, "")
	seedProposal(t, r, 1, "api", "o", "api", 0)

	if err := r.resumeRepoMoves(context.Background()); err != nil {
		t.Fatalf("resumeRepoMoves: %v", err)
	}
	if len(f.transferCalls) != 0 {
		t.Fatalf("no transfer expected on ambiguous reply; got %d", len(f.transferCalls))
	}
	if !contains(labelsOf(f, 1), RepoMoveProposedLabel) {
		t.Error("issue must stay parked on an ambiguous reply")
	}
	if len(f.comments[1]) != 1 {
		t.Fatalf("want one nudge comment; got %d", len(f.comments[1]))
	}
	// The proposal cursor must advance past the ambiguous comment so the nudge
	// is not repeated forever.
	v, _, _ := r.store(1).Get(repoRouteProposalKey)
	var prop repoRouteProposal
	_ = json.Unmarshal([]byte(v), &prop)
	if prop.AfterCommentID != 9 {
		t.Errorf("proposal cursor should advance to 9; got %d", prop.AfterCommentID)
	}
}

// TestResumeRepoMoveIgnoresNonAllowlisted: a reply from a stranger is not a
// confirmation, so the issue stays parked with no action.
func TestResumeRepoMoveIgnoresNonAllowlisted(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", RepoMoveProposedLabel)
	f.authoredComments = map[int][]forges.Comment{
		1: {{ID: 9, Body: "yes do it", Author: forges.User{Login: "stranger"}}},
	}
	r := newRunner(t, f, "")
	seedProposal(t, r, 1, "api", "o", "api", 0)

	if err := r.resumeRepoMoves(context.Background()); err != nil {
		t.Fatalf("resumeRepoMoves: %v", err)
	}
	if len(f.transferCalls) != 0 {
		t.Fatal("a non-allowlisted reply must not trigger a move")
	}
	if !contains(labelsOf(f, 1), RepoMoveProposedLabel) {
		t.Error("issue must stay parked when only a stranger replied")
	}
}

// TestResumeRepoMoveRecoversOrphanLabel: an issue carrying the parked label but
// with no stored proposal (e.g. wiped meta) is un-parked rather than stuck.
func TestResumeRepoMoveRecoversOrphanLabel(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", RepoMoveProposedLabel)
	r := newRunner(t, f, "")

	if err := r.resumeRepoMoves(context.Background()); err != nil {
		t.Fatalf("resumeRepoMoves: %v", err)
	}
	if contains(labelsOf(f, 1), RepoMoveProposedLabel) {
		t.Error("orphan parked label should be cleared")
	}
}

// seedProposal parks issue n on a proposal targeting owner/repo, so the resume
// tests can exercise the confirm/decline transitions directly.
func seedProposal(t *testing.T, r *Runner, n int, name, owner, repo string, afterID int64) {
	t.Helper()
	prop := repoRouteProposal{
		Target: routingCandidate{
			Name:    name,
			RepoURL: "https://github.com/" + owner + "/" + repo,
			Domain:  "github.com",
			Owner:   owner,
			Repo:    repo,
		},
		Author:         "guettli",
		AfterCommentID: afterID,
	}
	enc, err := json.Marshal(prop)
	if err != nil {
		t.Fatalf("marshal proposal: %v", err)
	}
	if err := r.store(n).Set(repoRouteProposalKey, string(enc)); err != nil {
		t.Fatalf("seed proposal: %v", err)
	}
}
