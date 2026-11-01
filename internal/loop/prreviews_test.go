package loop

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/guettli/agentloop/internal/agent"
	"github.com/guettli/agentloop/internal/config"
	"github.com/guettli/agentloop/internal/tracker"
)

func latestPromptBody(t *testing.T, r *Runner, n int) string {
	t.Helper()
	runDir, ok, err := r.store(n).LatestRunDir()
	if err != nil || !ok {
		t.Fatalf("no run dir: ok=%v err=%v", ok, err)
	}
	b, err := os.ReadFile(filepath.Join(runDir, agent.PromptFile))
	if err != nil {
		t.Fatalf("read prompt: %v", err)
	}
	return string(b)
}

// TestPRReviewRequestChangesRelaunches is issue #1432: a "Request changes"
// review is not a PR comment, so it used to leave the loop at
// waiting_for_review forever. It must resume the agent like a comment does.
func TestPRReviewRequestChangesRelaunches(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-done")
	f.prsByPrefix["issue-1-"] = &tracker.PR{Number: 7, Head: "issue-1-foo", HeadSHA: "abc123", HTMLURL: "http://pr/7"}
	f.prReviews[7] = []tracker.ReviewFeedback{
		{Kind: tracker.ReviewKindReview, ID: 900, State: tracker.ReviewStateChangesRequested,
			Author: "guettli", Body: "The cache key leaks the token.", CreatedAt: time.Now()},
		{Kind: tracker.ReviewKindComment, ID: 50, Author: "guettli",
			Body: "hash this instead", Path: "cache.go", Line: 12, CreatedAt: time.Now()},
	}
	r := newRunner(t, f, stub(t, "sleep 0.5\ntrue"))
	r.Repo.Prompts = []*config.Prompt{codePromptWithPRFeedback()}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	if got := labelsOf(f, 1); !contains(got, "loop/code-in-process") {
		t.Fatalf("a changes-requested review should resume the agent, labels = %v", got)
	}
	body := latestPromptBody(t, r, 1)
	for _, want := range []string{
		"pull request review: changes requested",
		"The cache key leaks the token.",
		"inline review comment on cache.go:12",
		"hash this instead",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("prompt missing %q:\n%s", want, body)
		}
	}
	// One watermark per ID sequence: the inline comment's lower ID must not
	// be swallowed by the review's.
	if v, _, _ := r.store(1).Get(prReviewLastIDKey); v != "900" {
		t.Errorf("review watermark = %q, want 900", v)
	}
	if v, _, _ := r.store(1).Get(prReviewCommentLastIDKey); v != "50" {
		t.Errorf("review-comment watermark = %q, want 50", v)
	}
}

// TestPRReviewBaselineSkipsReviewsBeforeLatestRun: on first sight the
// watermark is baselined at the issue's latest run, so reviews that predate
// it (a PR that existed before this code shipped) are not replayed, while a
// later review is forwarded.
func TestPRReviewBaselineSkipsReviewsBeforeLatestRun(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-done")
	f.prsByPrefix["issue-1-"] = &tracker.PR{Number: 7, Head: "issue-1-foo", HeadSHA: "abc123", HTMLURL: "http://pr/7"}
	r := newRunner(t, f, stub(t, "sleep 0.5\ntrue"))
	runStart := r.now().Add(-2 * time.Hour).Truncate(time.Second)
	f.prReviews[7] = []tracker.ReviewFeedback{
		{Kind: tracker.ReviewKindReview, ID: 100, State: tracker.ReviewStateChangesRequested,
			Author: "guettli", Body: "old, already handled", CreatedAt: runStart.Add(-time.Hour)},
	}
	p := codePromptWithPRFeedback()
	r.Repo.Prompts = []*config.Prompt{p}
	r.stats = newTickStats()
	if _, err := r.store(1).CreateRun(runStart); err != nil {
		t.Fatal(err)
	}

	if err := r.pollPRFeedbackOne(context.Background(), p, *f.issues[1]); err != nil {
		t.Fatalf("pollPRFeedbackOne: %v", err)
	}
	if got := labelsOf(f, 1); !contains(got, "loop/code-done") {
		t.Fatalf("a review older than the latest run must not resume, labels = %v", got)
	}
	if v, ok, _ := r.store(1).Get(prReviewLastIDKey); !ok || v != "100" {
		t.Fatalf("baseline watermark = (%q, %v), want (\"100\", true)", v, ok)
	}

	f.prReviews[7] = append(f.prReviews[7], tracker.ReviewFeedback{
		Kind: tracker.ReviewKindReview, ID: 101, State: tracker.ReviewStateCommented,
		Author: "guettli", Body: "one more thing", CreatedAt: runStart.Add(time.Hour)})
	if err := r.pollPRFeedbackOne(context.Background(), p, *f.issues[1]); err != nil {
		t.Fatalf("pollPRFeedbackOne: %v", err)
	}
	if got := labelsOf(f, 1); !contains(got, "loop/code-in-process") {
		t.Fatalf("a review after the baseline should resume, labels = %v", got)
	}
	body := latestPromptBody(t, r, 1)
	if !strings.Contains(body, "one more thing") || strings.Contains(body, "old, already handled") {
		t.Errorf("prompt should carry only the new review:\n%s", body)
	}
}

func TestFilterNewReviewFeedback(t *testing.T) {
	allowed := func(login string) bool { return login == "guettli" }
	rv := func(id int64, state, author, body string) tracker.ReviewFeedback {
		return tracker.ReviewFeedback{Kind: tracker.ReviewKindReview, ID: id, State: state, Author: author, Body: body}
	}
	cm := func(id int64, author, body string) tracker.ReviewFeedback {
		return tracker.ReviewFeedback{Kind: tracker.ReviewKindComment, ID: id, Author: author, Body: body}
	}
	items := []tracker.ReviewFeedback{
		rv(10, tracker.ReviewStateChangesRequested, "guettli", "old"),          // at the watermark
		rv(11, tracker.ReviewStateApproved, "guettli", ""),                     // bare approval
		rv(12, tracker.ReviewStateCommented, "guettli", "  "),                  // inline-comment envelope
		rv(13, tracker.ReviewStatePending, "guettli", "draft"),                 // not submitted
		rv(14, tracker.ReviewStateDismissed, "guettli", "withdrawn"),           // dismissed
		rv(15, tracker.ReviewStateChangesRequested, "stranger", "not allowed"), // allowlist
		rv(16, tracker.ReviewStateCommented, "guettli", agentloopCommentPrefix+" code review\n\nx"),
		rv(17, tracker.ReviewStateChangesRequested, "guettli", ""), // verdict without text
		rv(18, tracker.ReviewStateApproved, "guettli", "LGTM, but rename x"),
		cm(5, "guettli", "below the review watermark, above its own"),
		cm(3, "guettli", "at the comment watermark"),
		cm(6, "guettli", ""),
	}
	got, reviewMax, commentMax := filterNewReviewFeedback(items, 10, 3, allowed)
	var ids []int64
	for _, it := range got {
		ids = append(ids, it.ID)
	}
	want := []int64{17, 18, 5}
	if len(ids) != len(want) {
		t.Fatalf("forwarded IDs = %v, want %v", ids, want)
	}
	for i := range want {
		if ids[i] != want[i] {
			t.Fatalf("forwarded IDs = %v, want %v", ids, want)
		}
	}
	if reviewMax != 18 || commentMax != 6 {
		t.Errorf("watermarks = (%d, %d), want (18, 6)", reviewMax, commentMax)
	}
}

func TestWriteReviewFeedbackBodyEmptyChangesRequested(t *testing.T) {
	var sb strings.Builder
	writeReviewFeedbackBody(&sb, []tracker.ReviewFeedback{
		{Kind: tracker.ReviewKindReview, ID: 1, State: tracker.ReviewStateChangesRequested, Author: "guettli"},
	}, 0, 1)
	if !strings.Contains(sb.String(), "see the inline review comments") {
		t.Errorf("a body-less changes-requested review needs a pointer to the threads:\n%s", sb.String())
	}
}
