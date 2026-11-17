package loop

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	forges "github.com/git-pkgs/forge"

	"github.com/guettli/agentloop/internal/agent"
	"github.com/guettli/agentloop/internal/config"
	"github.com/guettli/agentloop/internal/tracker"
)

// devHoldFixture is an issue whose agent finished: on the code prompt's
// output label with an open PR — the state a developer takes over from.
func devHoldFixture(t *testing.T) (*fakeTracker, *Runner) {
	t.Helper()
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-done")
	f.prsByPrefix["issue-1-"] = &tracker.PR{Number: 7, Head: "issue-1-foo", HeadSHA: "dev222", HTMLURL: "http://pr/7"}
	r := newRunner(t, f, stub(t, "sleep 0.5\ntrue"))
	r.Repo.Prompts = []*config.Prompt{codePromptWithPRFeedback()}
	return f, r
}

func TestDevHoldBlocksPRFeedback(t *testing.T) {
	f, r := devHoldFixture(t)
	f.prComments[7] = []forges.Comment{{ID: 10, Author: forges.User{Login: "guettli"}, Body: "rename this"}}
	if err := WriteDevHold(r.store(1), DevHold{Owner: "alice", Branch: "issue-1-foo", HeadSHA: "agent111", Since: r.now()}); err != nil {
		t.Fatal(err)
	}
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := labelsOf(f, 1); !contains(got, "loop/code-done") {
		t.Fatalf("held issue was moved: %v", got)
	}
	if _, ok, _ := r.store(1).Get(prFeedbackLastIDKey); ok {
		t.Fatal("feedback cursor advanced while held: the comment would be lost")
	}
}

func TestDevHandbackResumesCodingSession(t *testing.T) {
	f, r := devHoldFixture(t)
	f.prComments[7] = []forges.Comment{{ID: 10, Author: forges.User{Login: "guettli"}, Body: "also rename this"}}
	p := r.Repo.Prompts[0]
	p.MaxPRFeedback = 1
	// The feedback budget is used up; a handback still goes through.
	if err := r.store(1).Set(prFeedbackAttemptsKey, "1"); err != nil {
		t.Fatal(err)
	}
	since := r.now().Add(-time.Hour)
	if err := WriteDevHandback(r.store(1), DevHandback{By: "alice", At: r.now(), Since: since, Branch: "issue-1-foo",
		FromSHA: "agent111", ToSHA: "stale-mirror-sha", Message: "Tests are green now; please add docs."}); err != nil {
		t.Fatal(err)
	}
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := labelsOf(f, 1); !contains(got, "loop/code-in-process") {
		t.Fatalf("handback did not resume the agent: %v", got)
	}
	if s, _, _ := r.store(1).Get(sessionKey); s != r.sessionName(1, p.Name) {
		t.Errorf("session = %q, want the coding session %q", s, r.sessionName(1, p.Name))
	}
	body := latestPromptBody(t, r, 1)
	for _, want := range []string{
		"@alice took this issue over",
		"moved from `agent111` to `dev222`", // the forge's head, not the mirror's
		"push your changes to the same branch `issue-1-foo`",
		"git log -p agent111..dev222",
		"Tests are green now; please add docs.",
		"also rename this", // PR feedback held back during the takeover
	} {
		if !strings.Contains(body, want) {
			t.Errorf("prompt lacks %q:\n%s", want, body)
		}
	}
	if hb, err := ReadDevHandback(r.store(1)); err != nil || hb != nil {
		t.Errorf("handback not consumed: %+v %v", hb, err)
	}
}

func TestDevHandbackWithoutCommits(t *testing.T) {
	f, r := devHoldFixture(t)
	f.prsByPrefix["issue-1-"].HeadSHA = "agent111"
	if err := WriteDevHandback(r.store(1), DevHandback{By: "alice", At: r.now(), Since: r.now(), Branch: "issue-1-foo", FromSHA: "agent111"}); err != nil {
		t.Fatal(err)
	}
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	body := latestPromptBody(t, r, 1)
	if !strings.Contains(body, "the developer pushed no commits") || !strings.Contains(body, "left no message") ||
		!strings.Contains(body, "git checkout -B issue-1-foo origin/issue-1-foo") {
		t.Errorf("prompt:\n%s", body)
	}
}

func TestDevHoldDispatchBackstopAndEligible(t *testing.T) {
	_, r := devHoldFixture(t)
	if err := WriteDevHold(r.store(1), DevHold{Owner: "alice", Branch: "issue-1-foo", Since: r.now()}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.dispatch(context.Background(), agent.Issue{Number: 1}, agent.StartSpec{}); !errors.Is(err, ErrDevHeld) {
		t.Errorf("dispatch of a held issue: err = %v, want ErrDevHeld", err)
	}
	issue := forges.Issue{Number: 1, Author: forges.User{Login: "guettli"}, Labels: []forges.Label{{Name: "loop/code-done"}}}
	if ok, why, _, err := r.eligible(issue); err != nil || ok || !strings.Contains(why, "developer") {
		t.Errorf("eligible while held = %v %q %v", ok, why, err)
	}
	if err := r.store(1).Delete(DevHoldKey); err != nil {
		t.Fatal(err)
	}
	if err := WriteDevHandback(r.store(1), DevHandback{By: "alice", At: r.now(), Branch: "issue-1-foo"}); err != nil {
		t.Fatal(err)
	}
	if ok, why, _, err := r.eligible(issue); err != nil || ok || !strings.Contains(why, "handback") {
		t.Errorf("eligible with a pending handback = %v %q %v", ok, why, err)
	}
}

func TestDevHoldBlocksAutoMerge(t *testing.T) {
	f, r := devHoldFixture(t)
	if err := WriteDevHold(r.store(1), DevHold{Owner: "alice", Branch: "issue-1-foo", Since: r.now()}); err != nil {
		t.Fatal(err)
	}
	if err := r.pollAutoMergeOne(context.Background(), r.Repo.Prompts[0], *f.issues[1]); err != nil {
		t.Fatal(err)
	}
	if len(f.merged) != 0 {
		t.Errorf("merged a held issue's PR: %+v", f.merged)
	}
}

func TestDevHoldUnreadableCountsAsHeld(t *testing.T) {
	_, r := devHoldFixture(t)
	for _, v := range []string{"{not json", ""} {
		if err := r.store(1).Set(DevHoldKey, v); err != nil {
			t.Fatal(err)
		}
		if !r.devHeld(1) {
			t.Errorf("hold %q must keep the issue held", v)
		}
	}
}

// A dispatch records itself in the issue gate, which the web UI's takeover
// reads before writing the hold.
func TestDispatchRecordedInIssueGate(t *testing.T) {
	_, r := devHoldFixture(t)
	before := time.Now()
	if _, err := r.dispatch(context.Background(), agent.Issue{Number: 1}, agent.StartSpec{
		Bin: r.Bin, Config: r.Acpx, Session: "s", CloneDir: t.TempDir(),
		PromptPath: filepath.Join(t.TempDir(), "p"), OutputPath: filepath.Join(t.TempDir(), "o"), StderrPath: filepath.Join(t.TempDir(), "e"),
	}); err != nil {
		t.Fatalf("dispatch: %v", err)
	}
	var last time.Time
	_ = WithIssueGate(r.Repo.Name, 1, func(t time.Time) error { last = t; return nil })
	if last.Before(before) {
		t.Errorf("last dispatch = %v, want after %v", last, before)
	}
}

func TestDevHandbackDroppedWhenPRGone(t *testing.T) {
	f, r := devHoldFixture(t)
	delete(f.prsByPrefix, "issue-1-")
	if err := WriteDevHandback(r.store(1), DevHandback{By: "alice", At: r.now(), Branch: "issue-1-foo"}); err != nil {
		t.Fatal(err)
	}
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if hb, _ := ReadDevHandback(r.store(1)); hb != nil {
		t.Errorf("handback for a PR that is gone was kept: %+v", hb)
	}
}

func TestDevHandbackOnlyBlocksOnOutputLabel(t *testing.T) {
	f, r := devHoldFixture(t)
	if err := WriteDevHandback(r.store(1), DevHandback{By: "alice", At: r.now(), Branch: "issue-1-foo"}); err != nil {
		t.Fatal(err)
	}
	// Relabelled by hand to rerun the code prompt: the handback, which only
	// the output-label poll delivers, must not block that.
	f.issues[1].Labels = []forges.Label{{Name: "loop/code"}}
	if ok, why, _, err := r.eligible(*f.issues[1]); err != nil || !ok {
		t.Errorf("eligible = %v %q %v", ok, why, err)
	}
}

func TestDevHandbackConsumedOnlyIfUnchanged(t *testing.T) {
	_, r := devHoldFixture(t)
	st := r.store(1)
	if err := WriteDevHandback(st, DevHandback{By: "alice", Message: "one"}); err != nil {
		t.Fatal(err)
	}
	_, raw, err := readDevHandbackRaw(st)
	if err != nil {
		t.Fatal(err)
	}
	if err := WriteDevHandback(st, DevHandback{By: "bob", Message: "one\n\ntwo"}); err != nil {
		t.Fatal(err)
	}
	if err := consumeDevHandback(st, raw); err != nil {
		t.Fatal(err)
	}
	if hb, _ := ReadDevHandback(st); hb == nil || hb.By != "bob" {
		t.Errorf("a newer handback was consumed: %+v", hb)
	}
}
