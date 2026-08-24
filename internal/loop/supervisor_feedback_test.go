package loop

import (
	"context"
	"strings"
	"testing"

	forges "github.com/git-pkgs/forge"
)

// comment builds a synthetic inbound comment with an explicit ID so the
// supervisor-feedback tests can control the ordering the lane keys off.
func supComment(id int64, login, body string) forges.Comment {
	return forges.Comment{ID: id, Author: forges.User{Login: login}, Body: body}
}

// A new allowlisted comment on a NeedSupervisor issue draws exactly one
// explanatory reply, and further comments in the same escalation stay quiet
// (once-per-escalation).
func TestSupervisorFeedbackRepliesOncePerEscalation(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", SupervisorLabel)
	r := newRunner(t, f, "")

	// Tick 1: escalation seen with no comments — baseline recorded, no reply.
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run (baseline): %v", err)
	}
	if got := len(f.comments[1]); got != 0 {
		t.Fatalf("baseline tick must not reply, got %d comments: %v", got, f.comments[1])
	}

	// A human leaves a fresh comment; the next tick replies exactly once.
	f.authoredComments[1] = []forges.Comment{supComment(10, "guettli", "any update?")}
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run (reply): %v", err)
	}
	if got := len(f.comments[1]); got != 1 {
		t.Fatalf("expected exactly one reply, got %d: %v", got, f.comments[1])
	}
	reply := f.comments[1][0]
	if !strings.HasPrefix(reply, agentloopCommentPrefix) {
		t.Errorf("reply must be prefixed %q so scanners ignore it: %q", agentloopCommentPrefix, reply)
	}
	if !strings.Contains(reply, SupervisorLabel) {
		t.Errorf("reply should name the %q label: %q", SupervisorLabel, reply)
	}
	if !strings.Contains(reply, "@guettli") {
		t.Errorf("reply should address the commenter: %q", reply)
	}

	// A second new comment in the same escalation must not draw a second reply.
	f.authoredComments[1] = append(f.authoredComments[1], supComment(20, "guettli", "still stuck?"))
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run (quiet): %v", err)
	}
	if got := len(f.comments[1]); got != 1 {
		t.Fatalf("once-per-escalation: expected still one reply, got %d: %v", got, f.comments[1])
	}
}

// A comment from a non-allowlisted author is ignored: the escalation is for a
// human supervisor, and only allowlisted authors drive the reply.
func TestSupervisorFeedbackIgnoresNonAllowlisted(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", SupervisorLabel)
	r := newRunner(t, f, "")

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run (baseline): %v", err)
	}
	f.authoredComments[1] = []forges.Comment{supComment(10, "stranger", "please look")}
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := len(f.comments[1]); got != 0 {
		t.Fatalf("non-allowlisted comment must not reply, got %v", f.comments[1])
	}
}

// agentloop's own prefixed comment must never trigger a reply — otherwise the
// lane would answer itself and loop.
func TestSupervisorFeedbackIgnoresOwnComment(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", SupervisorLabel)
	r := newRunner(t, f, "")

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run (baseline): %v", err)
	}
	f.authoredComments[1] = []forges.Comment{
		supComment(10, "guettli", agentloopCommentPrefix+" this issue is paused"),
	}
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := len(f.comments[1]); got != 0 {
		t.Fatalf("own prefixed comment must not reply, got %v", f.comments[1])
	}
}

// A closed escalated issue is skipped — nudging a closed issue is never
// desired.
func TestSupervisorFeedbackSkipsClosed(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "closed", SupervisorLabel)
	f.authoredComments[1] = []forges.Comment{supComment(10, "guettli", "reopen?")}
	r := newRunner(t, f, "")

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run (baseline): %v", err)
	}
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := len(f.comments[1]); got != 0 {
		t.Fatalf("closed issue must not reply, got %v", f.comments[1])
	}
}

// Clearing NeedSupervisor and re-applying it re-arms the reply so a fresh
// escalation is acknowledged again.
func TestSupervisorFeedbackReArmsAfterCleared(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", SupervisorLabel)
	r := newRunner(t, f, "")

	// Baseline, then first reply.
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run (baseline): %v", err)
	}
	f.authoredComments[1] = []forges.Comment{supComment(10, "guettli", "q1")}
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run (reply 1): %v", err)
	}
	if got := len(f.comments[1]); got != 1 {
		t.Fatalf("expected first reply, got %v", f.comments[1])
	}

	// Human clears the label: the per-issue marks are dropped this tick.
	if err := f.SetLabels(context.Background(), 1, []string{}); err != nil {
		t.Fatal(err)
	}
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run (cleared): %v", err)
	}
	if _, ok, _ := r.store(1).Get(supervisorRepliedKey); ok {
		t.Fatalf("replied mark should be cleared once the issue leaves %q", SupervisorLabel)
	}
	if _, ok, _ := r.store(1).Get(supervisorReplyBaselineKey); ok {
		t.Fatalf("baseline mark should be cleared once the issue leaves %q", SupervisorLabel)
	}

	// Re-escalate: baseline re-recorded (over the existing comment), no reply yet.
	if err := f.SetLabels(context.Background(), 1, []string{SupervisorLabel}); err != nil {
		t.Fatal(err)
	}
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run (re-baseline): %v", err)
	}
	if got := len(f.comments[1]); got != 1 {
		t.Fatalf("re-baseline tick must not reply again yet, got %v", f.comments[1])
	}

	// A new comment on the fresh escalation draws a second reply.
	f.authoredComments[1] = append(f.authoredComments[1], supComment(20, "guettli", "q2"))
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run (reply 2): %v", err)
	}
	if got := len(f.comments[1]); got != 2 {
		t.Fatalf("fresh escalation should re-arm the reply, got %d: %v", len(f.comments[1]), f.comments[1])
	}
}
