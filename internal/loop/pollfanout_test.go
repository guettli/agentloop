package loop

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	forges "github.com/git-pkgs/forge"

	"github.com/guettli/agentloop/internal/tracker"
)

// TestForIssuesBoundedSerial is the default-behaviour assertion: with
// PollConcurrency=0 the helper runs issues one at a time, matching the
// historical pre-#299 path.
func TestForIssuesBoundedSerial(t *testing.T) {
	r := &Runner{stats: newTickStats()} // PollConcurrency=0
	issues := []forges.Issue{{Number: 1}, {Number: 2}, {Number: 3}}

	var (
		mu      sync.Mutex
		seen    []int
		running int32
		maxConc int32
	)
	err := r.forIssuesBounded(context.Background(), "p", "op", issues, func(_ context.Context, issue forges.Issue) error {
		cur := atomic.AddInt32(&running, 1)
		for {
			prev := atomic.LoadInt32(&maxConc)
			if cur <= prev || atomic.CompareAndSwapInt32(&maxConc, prev, cur) {
				break
			}
		}
		mu.Lock()
		seen = append(seen, issue.Number)
		mu.Unlock()
		time.Sleep(2 * time.Millisecond)
		atomic.AddInt32(&running, -1)
		return nil
	})
	if err != nil {
		t.Fatalf("forIssuesBounded: %v", err)
	}
	if got := atomic.LoadInt32(&maxConc); got != 1 {
		t.Errorf("serial: max concurrency = %d, want 1", got)
	}
	if len(seen) != 3 || seen[0] != 1 || seen[1] != 2 || seen[2] != 3 {
		t.Errorf("serial order = %v, want [1 2 3]", seen)
	}
}

// TestForIssuesBoundedParallel confirms PollConcurrency>1 actually runs
// per-issue functions concurrently, bounded by the configured limit.
func TestForIssuesBoundedParallel(t *testing.T) {
	r := &Runner{PollConcurrency: 3, stats: newTickStats()}
	issues := make([]forges.Issue, 8)
	for i := range issues {
		issues[i] = forges.Issue{Number: i + 1}
	}

	var (
		running atomic.Int32
		maxConc atomic.Int32
	)
	err := r.forIssuesBounded(context.Background(), "p", "op", issues, func(_ context.Context, _ forges.Issue) error {
		cur := running.Add(1)
		for {
			prev := maxConc.Load()
			if cur <= prev || maxConc.CompareAndSwap(prev, cur) {
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
		running.Add(-1)
		return nil
	})
	if err != nil {
		t.Fatalf("forIssuesBounded: %v", err)
	}
	if got := maxConc.Load(); got != 3 {
		t.Errorf("parallel max concurrency = %d, want 3", got)
	}
}

// TestForIssuesBoundedParallelRateLimit fires a rate-limit error from one
// issue's goroutine and asserts:
//   - OnForgeRateLimit fires exactly once (matching the serial behaviour);
//   - the remaining goroutines short-circuit (don't all rack up their own
//     rate-limit observations);
//   - the helper does not return the rate-limit as a per-issue error.
func TestForIssuesBoundedParallelRateLimit(t *testing.T) {
	r := &Runner{PollConcurrency: 4, stats: newTickStats()}
	var hookHits atomic.Int32
	r.OnForgeRateLimit = func(_ string, _ int, _ string, _ time.Time) {
		hookHits.Add(1)
	}

	rateLimitErr := newRateLimitFake(t)
	issues := make([]forges.Issue, 10)
	for i := range issues {
		issues[i] = forges.Issue{Number: i + 1}
	}

	var processed atomic.Int32
	err := r.forIssuesBounded(context.Background(), "p", "op", issues, func(ctx context.Context, issue forges.Issue) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if issue.Number == 1 {
			return rateLimitErr
		}
		time.Sleep(20 * time.Millisecond)
		processed.Add(1)
		return nil
	})
	if err != nil {
		t.Fatalf("forIssuesBounded: %v (rate-limit must not surface as a per-issue error)", err)
	}
	if got := hookHits.Load(); got != 1 {
		t.Errorf("OnForgeRateLimit fired %d times, want 1", got)
	}
	if got := processed.Load(); got == int32(len(issues)-1) {
		t.Errorf("all %d non-rate-limited issues completed; rate-limit short-circuit did not cancel siblings", got)
	}
}

// TestForIssuesBoundedParallelCollectsErrors confirms non-rate-limit
// per-issue errors are gathered and joined (one bad issue does not block
// the rest).
func TestForIssuesBoundedParallelCollectsErrors(t *testing.T) {
	r := &Runner{PollConcurrency: 3, stats: newTickStats()}
	issues := []forges.Issue{{Number: 1}, {Number: 2}, {Number: 3}}

	boom := errors.New("boom")
	err := r.forIssuesBounded(context.Background(), "p", "op", issues, func(_ context.Context, issue forges.Issue) error {
		if issue.Number == 2 {
			return boom
		}
		return nil
	})
	if err == nil {
		t.Fatal("forIssuesBounded: expected joined error")
	}
	if !errors.Is(err, boom) {
		t.Errorf("err = %v, want it to wrap %v", err, boom)
	}
}

// newRateLimitFake builds a tracker.IsRateLimit-recognised error suitable
// for the parallel rate-limit tests. Reuses the github-shaped helper from
// ratelimit_test.go.
func newRateLimitFake(t *testing.T) error {
	t.Helper()
	err := newGitHubRateLimitErr(t, 30*time.Second)
	if limited, _ := tracker.IsRateLimit(err); !limited {
		t.Fatalf("newRateLimitFake produced an error tracker.IsRateLimit does not recognise: %v", err)
	}
	return err
}
