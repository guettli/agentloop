package loop

import (
	"context"
	"strings"
	"testing"

	forges "github.com/git-pkgs/forge"

	"github.com/guettli/agentloop/internal/tracker"
)

// routingRunner returns a Runner wired for the wrong-repo routing lane: a
// GitHub source repo and one sibling under the same owner, feature enabled.
func routingRunner(t *testing.T, f *fakeTracker) *Runner {
	t.Helper()
	r := newRunner(t, f, "")
	r.Repo.Config.RepoURL = "https://github.com/o/source"
	r.Repo.Config.RepoRouting = true
	r.SiblingRepos = []RepoRef{{
		Name:    "target",
		RepoURL: "https://github.com/o/target",
		Domain:  "github.com",
		Owner:   "o",
		Repo:    "target",
	}}
	return r
}

func TestRepoRoutingEnabledGate(t *testing.T) {
	f := newFake()
	r := routingRunner(t, f)
	if !r.repoRoutingEnabled() {
		t.Fatal("want enabled with toggle on and a sibling")
	}
	r.SiblingRepos = nil
	if r.repoRoutingEnabled() {
		t.Fatal("no siblings must disable the lane")
	}
	r.SiblingRepos = []RepoRef{{Name: "target"}}
	r.Repo.Config.RepoRouting = false
	if r.repoRoutingEnabled() {
		t.Fatal("toggle off must disable the lane")
	}
}

// TestScanRepoRoutingDisabledNoop: with the feature off nothing is listed or
// posted (a disabled loop must not even query the forge for routing).
func TestScanRepoRoutingDisabledNoop(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open")
	r := newRunner(t, f, "") // RepoRouting defaults to false, no siblings
	if err := r.scanRepoRouting(context.Background()); err != nil {
		t.Fatalf("scanRepoRouting: %v", err)
	}
	if len(f.comments[1]) != 0 {
		t.Errorf("disabled lane must post nothing; got %v", f.comments[1])
	}
}

func TestParseRouteVerdict(t *testing.T) {
	cands := []RepoRef{{Name: "target"}, {Name: "docs-site"}}
	tests := []struct {
		name     string
		text     string
		wantName string
		wantOK   bool
	}{
		{"names sibling", "It's about the website.\nROUTE: docs-site", "docs-site", true},
		{"none keeps here", "Fits here fine.\nROUTE: none", "", false},
		{"here keyword", "ROUTE: here", "", false},
		{"markdown wrapper", "**ROUTE:** `target`", "target", true},
		{"last route wins", "ROUTE: target\nactually\nROUTE: none", "", false},
		{"unknown repo rejected", "ROUTE: some-other-repo", "", false},
		{"case insensitive name", "ROUTE: TARGET", "target", true},
		{"no route line", "I think it belongs elsewhere but I won't say", "", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := parseRouteVerdict(tc.text, cands)
			if ok != tc.wantOK || got.Name != tc.wantName {
				t.Errorf("parseRouteVerdict = (%q,%v), want (%q,%v)", got.Name, ok, tc.wantName, tc.wantOK)
			}
		})
	}
}

func TestParseConfirmation(t *testing.T) {
	tests := []struct {
		body            string
		confirm, reject bool
	}{
		{"yes", true, false},
		{"Yes please", true, false},
		{"y", true, false},
		{"move it", true, false},
		{"no", false, true},
		{"No, keep it here", false, true},
		{"nope", false, true},
		{"I'm not sure yet", false, false},
		{"", false, false},
	}
	for _, tc := range tests {
		t.Run(tc.body, func(t *testing.T) {
			c, d := parseConfirmation(tc.body)
			if c != tc.confirm || d != tc.reject {
				t.Errorf("parseConfirmation(%q) = (%v,%v), want (%v,%v)", tc.body, c, d, tc.confirm, tc.reject)
			}
		})
	}
}

func TestScanConfirmationReplies(t *testing.T) {
	allow := func(login string) bool { return login == "guettli" }
	comments := []forges.Comment{
		{ID: 5, Body: agentloopCommentPrefix + " reply yes to move", Author: forges.User{Login: "bot"}}, // our own ask
		{ID: 6, Body: "yes", Author: forges.User{Login: "stranger"}},                                    // not allowlisted
		{ID: 7, Body: "yes", Author: forges.User{Login: "guettli"}},                                     // the real confirm
	}
	confirm, decline, maxID := scanConfirmationReplies(comments, 5, allow)
	if !confirm || decline {
		t.Errorf("want confirm; got confirm=%v decline=%v", confirm, decline)
	}
	if maxID != 7 {
		t.Errorf("maxID = %d, want 7", maxID)
	}
	// A reply at or below the baseline is ignored.
	confirm, _, _ = scanConfirmationReplies(comments, 7, allow)
	if confirm {
		t.Error("replies at/below baseline must not count")
	}
}

func TestBuildRepoRoutingPromptShape(t *testing.T) {
	body := buildRepoRoutingPrompt("source", []RepoRef{{Name: "target", RepoURL: "https://github.com/o/target"}})
	for _, want := range []string{"source", "target", "https://github.com/o/target", "ROUTE:", "Only consider the repositories listed", "Do NOT push commits"} {
		if !strings.Contains(body, want) {
			t.Errorf("prompt missing %q; got:\n%s", want, body)
		}
	}
}

func TestRoutingCandidateEligibility(t *testing.T) {
	f := newFake()
	r := routingRunner(t, f)
	mk := func(author string, labels ...string) forges.Issue {
		return forges.Issue{Number: 1, State: "open", Author: forges.User{Login: author}, Labels: toLabels(labels)}
	}
	if !r.routingCandidate(mk("guettli")) {
		t.Error("plain allowlisted issue should be a candidate")
	}
	if r.routingCandidate(mk("stranger")) {
		t.Error("non-allowlisted author must be skipped")
	}
	if r.routingCandidate(mk("guettli", RepoRoutingCheckedLabel)) {
		t.Error("already-checked issue must be skipped")
	}
	if r.routingCandidate(mk("guettli", RepoRoutingAwaitLabel)) {
		t.Error("awaiting-move issue must be skipped")
	}
	if r.routingCandidate(mk("guettli", SupervisorLabel)) {
		t.Error("escalated issue must be skipped")
	}
}

// TestProposeRepoMoveParks posts the confirmation ask, records the target and
// reply baseline, and parks the issue under the await label.
func TestProposeRepoMoveParks(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open")
	// A pre-existing comment establishes the baseline the resume must clear.
	f.authoredComments[1] = []forges.Comment{{ID: 42, Body: "unrelated", Author: forges.User{Login: "guettli"}}}
	r := routingRunner(t, f)

	if err := r.proposeRepoMove(context.Background(), *f.issues[1], r.SiblingRepos[0]); err != nil {
		t.Fatalf("proposeRepoMove: %v", err)
	}
	if len(f.comments[1]) != 1 || !strings.HasPrefix(strings.TrimSpace(f.comments[1][0]), agentloopCommentPrefix) {
		t.Fatalf("want one agentloop-prefixed ask comment; got %v", f.comments[1])
	}
	if !strings.Contains(f.comments[1][0], "target") || !strings.Contains(f.comments[1][0], "yes") {
		t.Errorf("ask must name the target and how to confirm; got %q", f.comments[1][0])
	}
	if !hasLabel(*f.issues[1], RepoRoutingAwaitLabel) {
		t.Errorf("issue must be parked under %q; labels=%v", RepoRoutingAwaitLabel, labelsOf(f, 1))
	}
	if v, _, _ := r.store(1).Get(repoRoutingTargetKey); v != "target" {
		t.Errorf("target meta = %q, want target", v)
	}
	if b, _ := readInt64Key(r.store(1), repoRoutingBaselineKey); b != 42 {
		t.Errorf("baseline = %d, want 42", b)
	}
}

// TestResumeConfirmTransfers: an allowlisted "yes" reply triggers the transfer;
// the issue leaves the source repo and the proposal meta is cleared.
func TestResumeConfirmTransfers(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", RepoRoutingAwaitLabel)
	f.authoredComments[1] = []forges.Comment{{ID: 43, Body: "yes", Author: forges.User{Login: "guettli"}}}
	r := routingRunner(t, f)
	st := r.store(1)
	_ = st.Set(repoRoutingTargetKey, "target")
	_ = setIntKey64(st, repoRoutingBaselineKey, 42)

	if err := r.resumeRepoMoves(context.Background()); err != nil {
		t.Fatalf("resumeRepoMoves: %v", err)
	}
	if len(f.transfers) != 1 {
		t.Fatalf("want one transfer; got %d", len(f.transfers))
	}
	tr := f.transfers[0]
	if tr.number != 1 || tr.target.Owner != "o" || tr.target.Repo != "target" {
		t.Errorf("transfer = %+v, want #1 -> o/target", tr)
	}
	if _, ok := f.issues[1]; ok {
		t.Error("transferred issue must be gone from the source repo")
	}
	if v, ok, _ := st.Get(repoRoutingTargetKey); ok {
		t.Errorf("proposal meta must be cleared; target=%q", v)
	}
}

// TestResumeDeclineSettles: a "no" reply drops the proposal — the await label is
// replaced by the checked marker and no transfer happens.
func TestResumeDeclineSettles(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", RepoRoutingAwaitLabel)
	f.authoredComments[1] = []forges.Comment{{ID: 43, Body: "no thanks", Author: forges.User{Login: "guettli"}}}
	r := routingRunner(t, f)
	st := r.store(1)
	_ = st.Set(repoRoutingTargetKey, "target")

	if err := r.resumeRepoMoves(context.Background()); err != nil {
		t.Fatalf("resumeRepoMoves: %v", err)
	}
	if len(f.transfers) != 0 {
		t.Fatalf("decline must not transfer; got %d", len(f.transfers))
	}
	if hasLabel(*f.issues[1], RepoRoutingAwaitLabel) || !hasLabel(*f.issues[1], RepoRoutingCheckedLabel) {
		t.Errorf("decline must move await -> checked; labels=%v", labelsOf(f, 1))
	}
	if _, ok, _ := st.Get(repoRoutingTargetKey); ok {
		t.Error("proposal meta must be cleared on decline")
	}
}

// TestResumeAmbiguousWaits: chatter that is neither yes nor no advances the
// baseline and keeps the issue parked.
func TestResumeAmbiguousWaits(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", RepoRoutingAwaitLabel)
	f.authoredComments[1] = []forges.Comment{{ID: 50, Body: "let me think about it", Author: forges.User{Login: "guettli"}}}
	r := routingRunner(t, f)
	st := r.store(1)
	_ = st.Set(repoRoutingTargetKey, "target")
	_ = setIntKey64(st, repoRoutingBaselineKey, 42)

	if err := r.resumeRepoMoves(context.Background()); err != nil {
		t.Fatalf("resumeRepoMoves: %v", err)
	}
	if len(f.transfers) != 0 {
		t.Fatalf("ambiguous reply must not transfer")
	}
	if !hasLabel(*f.issues[1], RepoRoutingAwaitLabel) {
		t.Error("issue must stay parked while ambiguous")
	}
	if b, _ := readInt64Key(st, repoRoutingBaselineKey); b != 50 {
		t.Errorf("baseline should advance past chatter to 50; got %d", b)
	}
}

// TestPerformMoveCrossOwnerManual: a target under a different owner cannot be
// transferred automatically, so a manual-move note is posted and the proposal
// settled.
func TestPerformMoveCrossOwnerManual(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", RepoRoutingAwaitLabel)
	r := routingRunner(t, f)
	r.SiblingRepos[0] = RepoRef{Name: "target", RepoURL: "https://github.com/other/target", Domain: "github.com", Owner: "other", Repo: "target"}
	_ = r.store(1).Set(repoRoutingTargetKey, "target")

	if err := r.performRepoMove(context.Background(), *f.issues[1], r.SiblingRepos[0]); err != nil {
		t.Fatalf("performRepoMove: %v", err)
	}
	if len(f.transfers) != 0 {
		t.Fatalf("cross-owner move must not call transfer; got %d", len(f.transfers))
	}
	if len(f.comments[1]) == 0 || !strings.Contains(f.comments[1][len(f.comments[1])-1], "by hand") {
		t.Errorf("want a manual-move note; got %v", f.comments[1])
	}
	if hasLabel(*f.issues[1], RepoRoutingAwaitLabel) || !hasLabel(*f.issues[1], RepoRoutingCheckedLabel) {
		t.Errorf("manual fallback must settle the proposal; labels=%v", labelsOf(f, 1))
	}
}

// TestPerformMoveUnsupportedForge: a forge without transfer falls back to the
// same manual-move message.
func TestPerformMoveUnsupportedForge(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", RepoRoutingAwaitLabel)
	f.transferErr = tracker.ErrTransferUnsupported
	r := routingRunner(t, f)
	_ = r.store(1).Set(repoRoutingTargetKey, "target")

	if err := r.performRepoMove(context.Background(), *f.issues[1], r.SiblingRepos[0]); err != nil {
		t.Fatalf("performRepoMove: %v", err)
	}
	if _, ok := f.issues[1]; !ok {
		t.Error("issue must remain when transfer is unsupported")
	}
	if len(f.comments[1]) == 0 || !strings.Contains(f.comments[1][len(f.comments[1])-1], "by hand") {
		t.Errorf("want a manual-move note; got %v", f.comments[1])
	}
	if !hasLabel(*f.issues[1], RepoRoutingCheckedLabel) {
		t.Errorf("unsupported forge must settle the proposal; labels=%v", labelsOf(f, 1))
	}
}
