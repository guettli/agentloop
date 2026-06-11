package loop

import (
	"context"
	"errors"
	"fmt"
	"sync"

	forges "github.com/git-pkgs/forge"

	"github.com/guettli/agentloop/internal/tracker"
)

// forIssuesBounded runs fn over issues either serially (when r.PollConcurrency
// is 0 or 1 — today's behaviour) or with bounded concurrency. The poll cache
// (pollcache.go) is safe for concurrent use and dedupes underlying forge
// calls regardless of fan-out, so two goroutines asking for the same PR
// detail still produce only one underlying GetPR call.
//
// Rate-limit semantics: the rate-limit is process-global, so the first
// rate-limit error any goroutine observes short-circuits the rest of the
// batch. The OnForgeRateLimit hook fires exactly once per call (matching
// the serial behaviour) — concurrent observers all return without
// re-notifying. Non-rate-limit per-issue errors are collected and joined.
func (r *Runner) forIssuesBounded(
	ctx context.Context,
	promptName, op string,
	issues []forges.Issue,
	fn func(context.Context, forges.Issue) error,
) error {
	cc := r.PollConcurrency
	if cc <= 1 || len(issues) <= 1 {
		return r.forIssuesSerial(ctx, promptName, op, issues, fn)
	}
	return r.forIssuesParallel(ctx, promptName, op, issues, fn, cc)
}

func (r *Runner) forIssuesSerial(
	ctx context.Context,
	promptName, op string,
	issues []forges.Issue,
	fn func(context.Context, forges.Issue) error,
) error {
	var errs []error
	for _, issue := range issues {
		if err := fn(ctx, issue); err != nil {
			if limited, reset := tracker.IsRateLimit(err); limited {
				r.noteForgeRateLimit(promptName, issue.Number, op, reset)
				// Forge rate-limit is process-global; skip the remaining
				// issues this tick rather than re-hitting it on each one.
				break
			}
			errs = append(errs, fmt.Errorf("issue %d: %w", issue.Number, err))
		}
	}
	return errors.Join(errs...)
}

func (r *Runner) forIssuesParallel(
	ctx context.Context,
	promptName, op string,
	issues []forges.Issue,
	fn func(context.Context, forges.Issue) error,
	concurrency int,
) error {
	// A cancellable context lets the first rate-limit observer stop the
	// remaining goroutines without false-flagging them as failed: they
	// see ctx.Err() and return that, which the caller treats as the
	// rate-limit short-circuit.
	groupCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	sem := make(chan struct{}, concurrency)
	var (
		wg             sync.WaitGroup
		mu             sync.Mutex
		errs           []error
		rateLimitFired bool
	)

	for _, issue := range issues {
		// Skip remaining issues if a sibling already fired the rate-limit
		// short-circuit. Cheaper than queuing them up and discarding inside
		// the goroutine.
		if groupCtx.Err() != nil {
			break
		}
		sem <- struct{}{}
		wg.Add(1)
		go func(issue forges.Issue) {
			defer wg.Done()
			defer func() { <-sem }()

			err := fn(groupCtx, issue)
			if err == nil {
				return
			}
			if limited, reset := tracker.IsRateLimit(err); limited {
				mu.Lock()
				first := !rateLimitFired
				rateLimitFired = true
				mu.Unlock()
				if first {
					r.noteForgeRateLimit(promptName, issue.Number, op, reset)
				}
				cancel()
				return
			}
			// A context-cancelled error from the rate-limit short-circuit
			// must not be counted as a real per-issue failure.
			if errors.Is(err, context.Canceled) && groupCtx.Err() != nil {
				return
			}
			mu.Lock()
			errs = append(errs, fmt.Errorf("issue %d: %w", issue.Number, err))
			mu.Unlock()
		}(issue)
	}
	wg.Wait()
	return errors.Join(errs...)
}
