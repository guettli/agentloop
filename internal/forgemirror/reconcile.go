package forgemirror

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"
)

// ErrLabelTimingUnsupported is returned by a Fetcher's FetchLabelEvents when
// the bound forge does not expose per-label timestamps (everything except
// GitHub). The Reconciler treats it as "nothing to mirror", not a failure.
var ErrLabelTimingUnsupported = errors.New("forgemirror: label-event timeline not supported by this forge")

// Fetcher is the forge-GET surface the Reconciler depends on. It is implemented
// by a tracker-backed adapter (internal/tracker), so forgemirror never imports
// tracker. Each method performs one unconditional forge GET and returns mirror
// row(s); the mapping from forge/tracker types to rows lives in the adapter.
type Fetcher interface {
	FetchIssue(ctx context.Context, n int) (IssueRow, error)
	FetchPR(ctx context.Context, n int) (PRRow, error)
	// FetchComments returns the full comment list for a parent (kind "issue"
	// or "pr").
	FetchComments(ctx context.Context, kind string, n int) ([]CommentRow, error)
	// FetchCI returns the head SHA, head branch and combined CI verdict
	// (success|failure|pending) for PR n. An empty headSHA means the PR's head
	// is not known yet, so there is nothing to cache.
	FetchCI(ctx context.Context, prNumber int) (headSHA, branch, status string, err error)
	// FetchLabelEvents returns the label timeline for issue n, or
	// ErrLabelTimingUnsupported on non-GitHub forges.
	FetchLabelEvents(ctx context.Context, n int) ([]LabelEventRow, error)
}

// ReconcilerConfig tunes the per-loop Reconciler. Zero values fall back to the
// defaults below.
type ReconcilerConfig struct {
	// Tick is how often the Reconciler scans the dirty queue.
	Tick time.Duration
	// Debounce is the minimum age of a dirty mark before it is reconciled, so a
	// burst on one key collapses to a single GET.
	Debounce time.Duration
	// MaxConcurrency bounds in-flight forge GETs. Writes still serialize on the
	// single DB connection.
	MaxConcurrency int
	// BaseBackoff and MaxBackoff bound the exponential retry delay on GET
	// failure.
	BaseBackoff time.Duration
	MaxBackoff  time.Duration
	// OnReconciled, if set, is called with each key after it is successfully
	// refreshed, so a caller (the SSE broker) can repaint. Must not block.
	OnReconciled func(ResourceKey)
}

func (c ReconcilerConfig) withDefaults() ReconcilerConfig {
	if c.Tick <= 0 {
		c.Tick = 100 * time.Millisecond
	}
	if c.Debounce <= 0 {
		c.Debounce = 250 * time.Millisecond
	}
	if c.MaxConcurrency <= 0 {
		c.MaxConcurrency = 8
	}
	if c.BaseBackoff <= 0 {
		c.BaseBackoff = time.Second
	}
	if c.MaxBackoff <= 0 {
		c.MaxBackoff = 5 * time.Minute
	}
	return c
}

// Reconciler is the single per-loop goroutine that owns every dirty-driven
// write to the mirror. It drains the dirty queue on a short ticker, turns each
// due key into GET -> UpsertX, and clears the key (or backs it off on failure).
type Reconciler struct {
	m   *Mirror
	f   Fetcher
	cfg ReconcilerConfig
}

// NewReconciler returns a Reconciler bound to m and the forge fetcher f.
func NewReconciler(m *Mirror, f Fetcher, cfg ReconcilerConfig) *Reconciler {
	return &Reconciler{m: m, f: f, cfg: cfg.withDefaults()}
}

// Run drains any pre-existing dirty rows immediately (startup drain, ignoring
// the debounce since they are already aged), then loops on the ticker until ctx
// is cancelled. It is intended to run in its own goroutine for the process
// lifetime of the loop.
func (r *Reconciler) Run(ctx context.Context) {
	// Startup drain: process rows that survived a crash between "marked" and
	// "reconciled", skipping the debounce.
	r.drain(ctx, true)

	t := time.NewTicker(r.cfg.Tick)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			r.drain(ctx, false)
		}
	}
}

// drain reconciles every currently-due key with bounded concurrency.
func (r *Reconciler) drain(ctx context.Context, ignoreDebounce bool) {
	due, err := r.m.dueKeys(r.cfg.Debounce, ignoreDebounce)
	if err != nil {
		slog.ErrorContext(ctx, "dueKeys query failed", "component", "forgemirror", "err", err)
		return
	}
	if len(due) == 0 {
		return
	}
	sem := make(chan struct{}, r.cfg.MaxConcurrency)
	var wg sync.WaitGroup
	for _, item := range due {
		select {
		case <-ctx.Done():
			wg.Wait()
			return
		case sem <- struct{}{}:
		}
		wg.Add(1)
		go func(it dueItem) {
			defer wg.Done()
			defer func() { <-sem }()
			r.reconcileOne(ctx, it)
		}(item)
	}
	wg.Wait()
}

// reconcileOne fetches one key and writes it through, clearing the dirty row on
// success or backing it off on failure.
func (r *Reconciler) reconcileOne(ctx context.Context, it dueItem) {
	if err := r.fetchAndStore(ctx, it.key); err != nil {
		if ctx.Err() != nil {
			return
		}
		r.m.recordReconcile("error")
		attempts := it.attempts + 1
		if stuckReconcileMilestone(attempts) {
			// Reconcile fetch errors were otherwise silent (counted, never
			// logged), which let #672 wedge ~35 keys at >6000 attempts for
			// weeks. Surface a persistently-failing key by name + cause so it
			// is actionable, and emit the alertable stuck counter.
			slog.ErrorContext(ctx, "reconcile key still failing", "component", "forgemirror", "key", string(it.key), "attempts", attempts, "err", err)
			r.m.recordReconcileStuck()
		}
		backoff := r.backoff(it.attempts)
		if ferr := r.m.failDirty(it.key, it.attempts, err, backoff); ferr != nil {
			slog.ErrorContext(ctx, "failDirty failed", "component", "forgemirror", "key", string(it.key), "err", ferr)
		}
		return
	}
	r.m.recordReconcile("ok")
	if err := r.m.clearDirty(it.key, it.seq); err != nil {
		slog.ErrorContext(ctx, "clearDirty failed", "component", "forgemirror", "key", string(it.key), "err", err)
		return
	}
	if r.cfg.OnReconciled != nil {
		r.cfg.OnReconciled(it.key)
	}
}

// fetchAndStore dispatches a key to the right fetch + write pair.
func (r *Reconciler) fetchAndStore(ctx context.Context, key ResourceKey) error {
	kind, n, ok := parseKey(key)
	if !ok {
		// Unparseable key: drop it so it does not wedge the queue.
		return nil
	}
	switch kind {
	case kindIssue:
		row, err := r.f.FetchIssue(ctx, n)
		if err != nil {
			if errors.Is(err, ErrDeleted) {
				return r.m.DeleteIssue(n)
			}
			return err
		}
		_, err = r.m.UpsertIssue(row)
		return err
	case kindPR:
		row, err := r.f.FetchPR(ctx, n)
		if err != nil {
			if errors.Is(err, ErrDeleted) {
				return r.m.DeletePR(n)
			}
			return err
		}
		_, err = r.m.UpsertPR(row)
		return err
	case kindIssueComments:
		comments, err := r.f.FetchComments(ctx, "issue", n)
		if err != nil {
			if errors.Is(err, ErrDeleted) {
				return r.m.DeleteIssue(n)
			}
			return err
		}
		return r.m.ReplaceComments("issue", n, comments)
	case kindPRComments:
		comments, err := r.f.FetchComments(ctx, "pr", n)
		if err != nil {
			if errors.Is(err, ErrDeleted) {
				return r.m.DeletePR(n)
			}
			return err
		}
		return r.m.ReplaceComments("pr", n, comments)
	case kindPRCI:
		headSHA, branch, status, err := r.f.FetchCI(ctx, n)
		if err != nil {
			if errors.Is(err, ErrDeleted) {
				return r.m.DeletePR(n)
			}
			return err
		}
		if headSHA == "" {
			return nil // PR head not known yet; nothing to cache
		}
		return r.m.SetCIStatus(headSHA, branch, status)
	case kindLabelEvents:
		events, err := r.f.FetchLabelEvents(ctx, n)
		if errors.Is(err, ErrLabelTimingUnsupported) {
			return nil // nothing to mirror on non-GitHub forges
		}
		if err != nil {
			if errors.Is(err, ErrDeleted) {
				return r.m.DeleteIssue(n)
			}
			return err
		}
		return r.m.AppendLabelEvents(n, events)
	}
	return nil
}

// stuckReconcileMilestone reports whether a key that has now failed `attempts`
// times has crossed a milestone worth logging + counting. It fires early (10,
// 50) so a genuinely poison key (a schema/constraint bug like #672, which sat
// wedged at >6000 attempts unnoticed) is visible within minutes, then every
// 500 as an ongoing heartbeat — loud enough to alert on, quiet enough not to
// spam a transient forge blip that clears in a retry or two.
func stuckReconcileMilestone(attempts int) bool {
	if attempts == 10 || attempts == 50 {
		return true
	}
	return attempts > 0 && attempts%500 == 0
}

// backoff returns the retry delay for the given prior attempt count, capped at
// MaxBackoff.
func (r *Reconciler) backoff(attempts int) time.Duration {
	d := r.cfg.BaseBackoff
	for i := 0; i < attempts && d < r.cfg.MaxBackoff; i++ {
		d *= 2
	}
	if d > r.cfg.MaxBackoff {
		d = r.cfg.MaxBackoff
	}
	return d
}
