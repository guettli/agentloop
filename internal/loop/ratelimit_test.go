package loop

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	gogithub "github.com/google/go-github/v82/github"

	"github.com/guettli/agentloop/internal/config"
	"github.com/guettli/agentloop/internal/meta"
	"github.com/guettli/agentloop/internal/ratelimits"
	"github.com/guettli/agentloop/internal/tracker"
)

// newGitHubRateLimitErr fabricates the same kind of error go-github returns
// when GitHub responds with a primary rate-limit 403. Used by the tests below
// to inject the exact error shape that surfaced as a tick failure in production
// (issue #296).
func newGitHubRateLimitErr(t *testing.T, resetIn time.Duration) error {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, "https://api.github.com/repos/o/r/branches?page=2&per_page=30", nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	reset := time.Now().Add(resetIn)
	return fmt.Errorf("list branches: %w", &gogithub.RateLimitError{
		Rate:    gogithub.Rate{Limit: 5000, Remaining: 0, Reset: gogithub.Timestamp{Time: reset}},
		Message: "API rate limit exceeded for user ID 1",
		Response: &http.Response{
			Request:    req,
			StatusCode: http.StatusForbidden,
		},
	})
}

// TestPollAutoMergeSwallowsRateLimit: a forge rate-limit response on one
// issue's FindPRByBranchPrefix call must not propagate as a tick error and
// must not cause unrelated issues to be processed in the same pass (since
// the rate-limit is process-global). The OnForgeRateLimit hook fires
// exactly once.
func TestPollAutoMergeSwallowsRateLimit(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-done")
	f.add(2, "guettli", "open", "loop/code-done")
	// Issue 1: rate-limited at the FindPRByBranchPrefix call.
	f.prefixErr["issue-1-"] = newGitHubRateLimitErr(t, 27*time.Second)
	// Issue 2: a clean ready-to-merge fixture; should be skipped this tick
	// because the rate-limit is process-global, but available to assert
	// it is not eagerly merged before the cooldown takes effect.
	f.prsByPrefix["issue-2-"] = &tracker.PR{
		Number: 8, Head: "issue-2-foo", HeadSHA: "def", HTMLURL: "https://fake.example/pr/8",
	}
	f.ciStatus["def"] = tracker.CIStatusSuccess
	f.prDetails[8] = &tracker.PRDetail{
		Number: 8, State: "open", Mergeability: tracker.MergeableYes,
		Head: "issue-2-foo", Base: "main", HTMLURL: "https://fake.example/pr/8",
		Labels: []string{"automerge"},
	}

	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{codeWithAutoMergePrompt()}

	var hits int
	r.OnForgeRateLimit = func(prompt string, issue int, op string, _ time.Time) {
		hits++
		if issue != 1 {
			t.Errorf("rate-limit hook fired for issue %d, want 1", issue)
		}
		if prompt != "code" {
			t.Errorf("rate-limit hook prompt = %q, want %q", prompt, "code")
		}
		if op == "" {
			t.Error("rate-limit hook op should not be empty")
		}
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v (rate-limit must not fail the tick)", err)
	}
	if hits != 1 {
		t.Errorf("OnForgeRateLimit fired %d times, want 1", hits)
	}
	if len(f.merged) != 0 {
		t.Errorf("rate-limit must short-circuit the prompt; MergePR should not be called, got %+v", f.merged)
	}
	// Both issues should still carry the OutputLabel — neither was advanced.
	for _, n := range []int{1, 2} {
		if got := labelsOf(f, n); !contains(got, "loop/code-done") {
			t.Errorf("issue %d labels = %v, want still loop/code-done", n, got)
		}
	}
}

// TestPollAutoMergeRateLimitDoesNotBurnBudget: a rate-limit response on a
// FindPRByBranchPrefix call must not advance the per-issue conflict-fix or
// CI-fix counters — the relaunch path is never reached.
func TestPollAutoMergeRateLimitDoesNotBurnBudget(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-done")
	f.prefixErr["issue-1-"] = newGitHubRateLimitErr(t, 30*time.Second)

	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{codeWithAutoMergePrompt()}

	// Pre-seed both budgets to 1 so an off-by-one increment would be visible.
	if err := r.store(1).Set(ciFixAttemptsKey, "1"); err != nil {
		t.Fatal(err)
	}
	if err := r.store(1).Set(conflictFixAttemptsKey, "1"); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if v, _, _ := r.store(1).Get(ciFixAttemptsKey); v != "1" {
		t.Errorf("ciFixAttempts = %q, want unchanged \"1\" (rate-limit must not advance budget)", v)
	}
	if v, _, _ := r.store(1).Get(conflictFixAttemptsKey); v != "1" {
		t.Errorf("conflictFixAttempts = %q, want unchanged \"1\"", v)
	}
	if got := labelsOf(f, 1); contains(got, "loop/code-in-process") || contains(got, NeedSupervisorLabel()) {
		t.Errorf("rate-limit must keep issue at loop/code-done, got %v", got)
	}
}

// NeedSupervisorLabel is a small helper used by the test above so the
// assertion does not have to reach into the loop package's internal
// SupervisorLabel constant — keeping the test resilient to renames.
func NeedSupervisorLabel() string { return SupervisorLabel }

// TestPollAutoMergeRateLimitOnListIssuesAlsoSwallowed: a rate-limit on the
// very first ListIssuesByLabel call must also degrade to "wait next tick".
func TestPollAutoMergeRateLimitOnListIssuesAlsoSwallowed(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-done")
	f.listIssuesByLabelErr["loop/code-done"] = newGitHubRateLimitErr(t, 30*time.Second)

	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{codeWithAutoMergePrompt()}

	var hits int
	r.OnForgeRateLimit = func(_ string, issue int, _ string, _ time.Time) {
		hits++
		if issue != 0 {
			t.Errorf("list-issues hook issue = %d, want 0", issue)
		}
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v (rate-limit must not fail the tick)", err)
	}
	if hits == 0 {
		t.Error("OnForgeRateLimit must fire when ListIssuesByLabel is rate-limited")
	}
}

// TestPollCIGateSwallowsRateLimit mirrors TestPollAutoMergeSwallowsRateLimit
// for the CI-gate path: a rate-limit on issue 1 must not fail the tick or
// burn the CI-fix budget.
func TestPollCIGateSwallowsRateLimit(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-ci-pending")
	f.prefixErr["issue-1-"] = newGitHubRateLimitErr(t, 27*time.Second)

	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{codeWithCIGatePrompt()}

	var hits int
	r.OnForgeRateLimit = func(_ string, _ int, _ string, _ time.Time) { hits++ }

	if err := r.store(1).Set(ciFixAttemptsKey, "0"); err != nil {
		t.Fatal(err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v (rate-limit must not fail the tick)", err)
	}
	if hits != 1 {
		t.Errorf("OnForgeRateLimit fired %d times, want 1", hits)
	}
	if v, _, _ := r.store(1).Get(ciFixAttemptsKey); v != "0" {
		t.Errorf("ciFixAttempts = %q, want unchanged \"0\"", v)
	}
	if got := labelsOf(f, 1); !contains(got, "loop/code-ci-pending") {
		t.Errorf("rate-limit must leave issue at loop/code-ci-pending, got %v", got)
	}
}

// TestRateLimitsReporterReceivesPrimary: a primary rate-limit hit during
// pollAutoMerge is published to the daemon-wide ratelimits.Tracker with the
// loop name, repo URL and kind so the Web UI banner can render without going
// through the forge (issue #511).
func TestRateLimitsReporterReceivesPrimary(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-done")
	f.prefixErr["issue-1-"] = newGitHubRateLimitErr(t, 90*time.Second)

	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{codeWithAutoMergePrompt()}
	r.Repo.Config.RepoURL = "https://forge.example/guettli/agentloop"
	rl := ratelimits.New()
	r.RateLimits = rl

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	got := rl.Active(time.Now())
	if len(got) != 1 {
		t.Fatalf("rate-limits tracker has %d entries, want 1", len(got))
	}
	if got[0].Loop != r.Repo.Name {
		t.Errorf("loop = %q, want %q", got[0].Loop, r.Repo.Name)
	}
	if got[0].Repo != "https://forge.example/guettli/agentloop" {
		t.Errorf("repo = %q, want the loop's repoURL", got[0].Repo)
	}
	if got[0].Kind != ratelimits.KindPrimary {
		t.Errorf("kind = %q, want %q", got[0].Kind, ratelimits.KindPrimary)
	}
	if got[0].LimitedUntil.IsZero() {
		t.Error("LimitedUntil is zero; expected the parsed reset timestamp")
	}
}

// TestStartRateLimitMarksKnownIssuesBlocked covers the per-issue badge from
// #552: when the forge rate-limits the InputLabel ListIssuesByLabel call (so
// the loop cannot discover or progress any input issue this tick), every
// already-known NNNN.meta directory under the loop's issues dir gains a
// blocked.json reading "rate-limited". The Web UI surfaces this as a row
// badge so a freshly-stubbed ticket explains why nothing is happening.
func TestStartRateLimitMarksKnownIssuesBlocked(t *testing.T) {
	f := newFake()
	// One pre-existing issue stub the webhook layer would have written.
	f.listIssuesByLabelErr["loop/plan"] = newGitHubRateLimitErr(t, 90*time.Second)

	r := newRunner(t, f, "")
	// Pre-create a stub-only meta dir for issue 1729 — the same shape the
	// webhook handler writes (#552).
	st := r.store(1729)
	if err := st.EnsureStub(stubFixture()); err != nil {
		t.Fatalf("EnsureStub: %v", err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	got, ok, err := st.ReadBlocked()
	if err != nil || !ok {
		t.Fatalf("ReadBlocked = (_, %v, %v)", ok, err)
	}
	if got.Reason != "rate-limited" {
		t.Errorf("Reason = %q, want rate-limited", got.Reason)
	}
	if got.Until.IsZero() {
		t.Error("Until is zero; expected the forge's reset timestamp")
	}
}

// stubFixture builds the same stub.json the webhook handler would write so
// the test mirrors the production shape exactly.
func stubFixture() meta.Stub {
	return meta.Stub{
		Number:    1729,
		Title:     "fresh ticket",
		Labels:    []string{"loop/plan"},
		Source:    "webhook",
		CreatedAt: now(),
	}
}

// TestStartOneClearsBlocked covers the recovery side of #552: once a tick
// can dispatch an agent for the issue, the per-issue blocked.json is removed
// so the UI badge disappears instead of lingering after the block lifted.
func TestStartOneClearsBlocked(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan")

	// Provide a stub acpx binary so startOne can actually dispatch an agent
	// (CI containers do not have the real acpx on PATH). The "true" body
	// exits immediately, but we don't care about the run outcome — the
	// assertion is on the blocked.json file, written before the dispatch
	// and cleared once CreateRun succeeds.
	r := newRunner(t, f, stub(t, "true"))
	if err := r.store(1).WriteBlocked(meta.Blocked{Reason: "rate-limited", ObservedAt: now()}); err != nil {
		t.Fatalf("WriteBlocked: %v", err)
	}

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if _, ok, _ := r.store(1).ReadBlocked(); ok {
		t.Error("blocked.json should be cleared once the tick starts a run")
	}
}

// TestPollAutoMergeNonRateLimitErrorStillSurfaces: errors other than
// rate-limit must continue to propagate as tick errors so genuine breakage
// is still visible.
func TestPollAutoMergeNonRateLimitErrorStillSurfaces(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/code-done")
	f.prefixErr["issue-1-"] = errors.New("boom: 500 internal server error")

	r := newRunner(t, f, "")
	r.Repo.Prompts = []*config.Prompt{codeWithAutoMergePrompt()}

	if err := r.Run(context.Background()); err == nil {
		t.Fatal("Run should surface non-rate-limit errors")
	}
}
