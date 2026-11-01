package loop

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strconv"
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
	r := newRunner(t, f, stub(t, "sleep 0.5\ntrue"))
	r.Repo.Prompts = []*config.Prompt{codePromptWithPRFeedback()}
	// The run that opened the PR, before the review came in.
	runStart := r.now().Add(-2 * time.Hour).Truncate(time.Second)
	if _, err := r.store(1).CreateRun(runStart); err != nil {
		t.Fatal(err)
	}
	// The inline comment was drafted before that run, but its review was
	// submitted after: what counts is the submit time.
	f.prReviews[7] = []tracker.ReviewFeedback{
		{Kind: tracker.ReviewKindReview, ID: 900, State: tracker.ReviewStateChangesRequested,
			Author: "guettli", Body: "The cache key leaks the token.", SubmittedAt: runStart.Add(time.Hour)},
		{Kind: tracker.ReviewKindComment, ID: 50, ReviewID: 900, Author: "guettli",
			Body: "hash this instead", Path: "cache.go", Line: 12, CreatedAt: runStart.Add(-time.Hour)},
	}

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
	seen, ok, err := readPRReviewSeen(r.store(1))
	if err != nil || !ok {
		t.Fatalf("seen set not written: ok=%v err=%v", ok, err)
	}
	if !slices.Equal(seen.Reviews, []int64{900}) || !slices.Equal(seen.Comments, []int64{50}) {
		t.Errorf("seen = %+v, want reviews [900], comments [50]", seen)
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
			Author: "guettli", Body: "old, already handled", SubmittedAt: runStart.Add(-time.Hour)},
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
	if seen, ok, _ := readPRReviewSeen(r.store(1)); !ok || !slices.Equal(seen.Reviews, []int64{100}) {
		t.Fatalf("baseline seen = %+v (set=%v), want reviews [100]", seen, ok)
	}

	f.prReviews[7] = append(f.prReviews[7], tracker.ReviewFeedback{
		Kind: tracker.ReviewKindReview, ID: 101, State: tracker.ReviewStateCommented,
		Author: "guettli", Body: "one more thing", SubmittedAt: runStart.Add(time.Hour)})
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

// TestFilterNewReviewFeedback pins which review items are forwarded, which
// are settled silently, and which wait for their review to be submitted.
func TestFilterNewReviewFeedback(t *testing.T) {
	r := newRunner(t, newFake(), "")
	r.Repo.Config.BotUsername = "agentloop-bot"
	now := time.Now()
	rv := func(id int64, state, author, body string) tracker.ReviewFeedback {
		fb := tracker.ReviewFeedback{Kind: tracker.ReviewKindReview, ID: id, State: state, Author: author, Body: body}
		if state != tracker.ReviewStatePending {
			fb.SubmittedAt = now
		}
		return fb
	}
	cm := func(id, review int64, author, body string) tracker.ReviewFeedback {
		return tracker.ReviewFeedback{Kind: tracker.ReviewKindComment, ID: id, ReviewID: review, Author: author, Body: body}
	}
	self := rv(19, tracker.ReviewStateCommented, "guettli", "replying as the token owner")
	self.FromSelf = true
	items := []tracker.ReviewFeedback{
		rv(10, tracker.ReviewStateChangesRequested, "guettli", "already seen"),
		rv(11, tracker.ReviewStateApproved, "guettli", "LGTM, thanks"),         // approval
		rv(12, tracker.ReviewStateCommented, "guettli", "  "),                  // inline-comment envelope
		rv(13, tracker.ReviewStatePending, "guettli", "draft"),                 // not submitted yet
		rv(14, tracker.ReviewStateDismissed, "guettli", "withdrawn"),           // dismissed
		rv(15, tracker.ReviewStateChangesRequested, "stranger", "not allowed"), // allowlist
		rv(16, tracker.ReviewStateCommented, "guettli", agentloopCommentPrefix+" code review\n\nx"),
		rv(17, tracker.ReviewStateChangesRequested, "guettli", ""), // verdict without text
		rv(18, tracker.ReviewStateCommented, "agentloop-bot", "the bot, by config"),
		self,
		// A lower ID than anything above: drafted early, submitted late. A
		// max-ID watermark would have dropped it.
		rv(2, tracker.ReviewStateChangesRequested, "guettli", "submitted late"),
		cm(5, 12, "guettli", "inline, review submitted"),
		cm(6, 13, "guettli", "inline, review still pending"),
		cm(7, 99, "guettli", "inline, review not in this listing yet"),
		cm(8, 12, "guettli", ""),
	}
	seen := prReviewSeen{Reviews: []int64{10}}
	got := r.filterNewReviewFeedback(items, &seen, reviewSubmitTimes(items))
	var ids []int64
	for _, it := range got {
		ids = append(ids, it.ID)
	}
	if want := []int64{17, 2, 5}; !slices.Equal(ids, want) {
		t.Fatalf("forwarded IDs = %v, want %v", ids, want)
	}
	slices.Sort(seen.Reviews)
	slices.Sort(seen.Comments)
	if want := []int64{2, 10, 11, 12, 14, 15, 16, 17, 18, 19}; !slices.Equal(seen.Reviews, want) {
		t.Errorf("seen reviews = %v, want %v (pending 13 must stay unseen)", seen.Reviews, want)
	}
	if want := []int64{5, 8}; !slices.Equal(seen.Comments, want) {
		t.Errorf("seen comments = %v, want %v (6 and 7 wait for their review)", seen.Comments, want)
	}
}

// TestPRReviewNoRunBaselinesEverything: with no run on record there is no
// anchor, so the first poll baselines all visible feedback instead of
// replaying it.
func TestPRReviewNoRunBaselinesEverything(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-done")
	f.prsByPrefix["issue-1-"] = &tracker.PR{Number: 7, Head: "issue-1-foo", HeadSHA: "abc123", HTMLURL: "http://pr/7"}
	f.prReviews[7] = []tracker.ReviewFeedback{
		{Kind: tracker.ReviewKindReview, ID: 100, State: tracker.ReviewStateChangesRequested,
			Author: "guettli", Body: "history", SubmittedAt: time.Now()},
	}
	r := newRunner(t, f, stub(t, "sleep 0.5\ntrue"))
	p := codePromptWithPRFeedback()
	r.Repo.Prompts = []*config.Prompt{p}
	r.stats = newTickStats()
	if err := r.pollPRFeedbackOne(context.Background(), p, *f.issues[1]); err != nil {
		t.Fatal(err)
	}
	if got := labelsOf(f, 1); !contains(got, "loop/code-done") {
		t.Fatalf("history must not be replayed, labels = %v", got)
	}
	if seen, ok, _ := readPRReviewSeen(r.store(1)); !ok || !slices.Equal(seen.Reviews, []int64{100}) {
		t.Fatalf("seen = %+v (set=%v), want reviews [100]", seen, ok)
	}
}

// TestPRReviewExhaustedBudgetBaselinesOnce: an issue whose feedback budget
// is spent still gets its first-sight baseline — taken later, against a newer
// run, it would swallow a review submitted while the budget was spent — but
// once the baseline exists its PR's reviews are no longer listed every tick.
func TestPRReviewExhaustedBudgetBaselinesOnce(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-done")
	f.prsByPrefix["issue-1-"] = &tracker.PR{Number: 7, Head: "issue-1-foo", HeadSHA: "abc123", HTMLURL: "http://pr/7"}
	counting := &countingReviewTracker{fakeTracker: f}
	r := newRunner(t, f, "")
	r.Tracker = counting
	p := codePromptWithPRFeedback()
	r.Repo.Prompts = []*config.Prompt{p}
	if err := r.store(1).Set(prFeedbackAttemptsKey, strconv.Itoa(p.MaxPRFeedback)); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if err := r.pollPRFeedbackOne(context.Background(), p, *f.issues[1]); err != nil {
			t.Fatal(err)
		}
	}
	if _, ok, _ := r.store(1).Get(prReviewSeenKey); !ok {
		t.Fatal("a gated issue must still be baselined")
	}
	if counting.calls != 1 {
		t.Fatalf("review listings = %d, want 1 (the baseline only)", counting.calls)
	}
}

type countingReviewTracker struct {
	*fakeTracker
	calls int
}

func (c *countingReviewTracker) ListPRReviewFeedback(ctx context.Context, n int) ([]tracker.ReviewFeedback, error) {
	c.calls++
	return c.fakeTracker.ListPRReviewFeedback(ctx, n)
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
