package forgemirror

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

// fakeFetcher is a programmable Fetcher that counts calls.
type fakeFetcher struct {
	issueCalls  int32
	failIssueN  int    // issue number that should fail
	issueErr    error  // error returned for failIssueN
	issueState  string // state FetchIssue reports (default "open")
	labelUnsupp bool
}

func (f *fakeFetcher) FetchIssue(_ context.Context, n int) (IssueRow, error) {
	atomic.AddInt32(&f.issueCalls, 1)
	if n == f.failIssueN && f.issueErr != nil {
		return IssueRow{}, f.issueErr
	}
	state := f.issueState
	if state == "" {
		state = "open"
	}
	return IssueRow{Number: n, Title: "fetched", State: state, UpdatedAt: time.Unix(5000, 0).UTC()}, nil
}

func (f *fakeFetcher) FetchPR(_ context.Context, n int) (PRRow, error) {
	return PRRow{Number: n, State: "open", Mergeability: "yes", UpdatedAt: time.Unix(5000, 0).UTC()}, nil
}

func (f *fakeFetcher) FetchComments(_ context.Context, _ string, _ int) ([]CommentRow, error) {
	return []CommentRow{{ID: 1, Body: "c", CreatedAt: time.Unix(1, 0)}}, nil
}

func (f *fakeFetcher) FetchCI(_ context.Context, _ int) (string, string, string, error) {
	return "sha1", "main", CIStatusSuccess, nil
}

func (f *fakeFetcher) FetchLabelEvents(_ context.Context, n int) ([]LabelEventRow, error) {
	if f.labelUnsupp {
		return nil, ErrLabelTimingUnsupported
	}
	return []LabelEventRow{{Name: "loop/code", Action: "labeled", CreatedAt: time.Unix(10, 0).UTC()}}, nil
}

func fastConfig() ReconcilerConfig {
	return ReconcilerConfig{
		Tick:           5 * time.Millisecond,
		Debounce:       10 * time.Millisecond,
		MaxConcurrency: 4,
		BaseBackoff:    20 * time.Millisecond,
		MaxBackoff:     40 * time.Millisecond,
	}
}

// waitFor polls cond until it holds or the deadline passes.
func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("condition not met within deadline")
}

func TestReconcilerGetOnDirty(t *testing.T) {
	m := liveMirror(t)
	f := &fakeFetcher{}
	r := NewReconciler(m, f, fastConfig())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go r.Run(ctx)

	if err := m.MarkDirty(IssueKey(42)); err != nil {
		t.Fatalf("MarkDirty: %v", err)
	}
	waitFor(t, func() bool {
		_, err := m.GetIssue(42)
		return err == nil
	})
	got, _ := m.GetIssue(42)
	if got.Title != "fetched" {
		t.Fatalf("issue not reconciled: %+v", got)
	}
	waitFor(t, func() bool { d, _ := m.DirtyDepth(); return d == 0 })
}

func TestReconcilerCoalescesBurst(t *testing.T) {
	m := liveMirror(t)
	f := &fakeFetcher{}
	// Drive drain() directly (no background goroutine / startup-drain race) so
	// the coalescing guarantee is deterministic: a burst on one key collapses
	// to a single queued row, and one drain of that due row is one GET.
	cfg := fastConfig()
	cfg.Debounce = time.Nanosecond // every queued row is immediately due
	r := NewReconciler(m, f, cfg)

	for range 10 {
		if err := m.MarkDirty(IssueKey(7)); err != nil {
			t.Fatalf("MarkDirty: %v", err)
		}
	}
	time.Sleep(time.Millisecond) // let the debounce window elapse
	if d, _ := m.DirtyDepth(); d != 1 {
		t.Fatalf("burst of 10 marks should coalesce to 1 queued row, got depth %d", d)
	}
	r.drain(context.Background(), false)
	if _, err := m.GetIssue(7); err != nil {
		t.Fatalf("issue not reconciled after drain: %v", err)
	}
	if d, _ := m.DirtyDepth(); d != 0 {
		t.Fatalf("dirty row not cleared after reconcile, depth %d", d)
	}
	if c := atomic.LoadInt32(&f.issueCalls); c != 1 {
		t.Fatalf("burst of 10 marks should coalesce to 1 GET, got %d", c)
	}
}

func TestReconcilerBacksOffOnFailure(t *testing.T) {
	m := liveMirror(t)
	f := &fakeFetcher{failIssueN: 99, issueErr: errors.New("forge down")}
	r := NewReconciler(m, f, fastConfig())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go r.Run(ctx)

	if err := m.MarkDirty(IssueKey(99)); err != nil {
		t.Fatalf("MarkDirty: %v", err)
	}
	// The key stays queued (self-healing) and attempts climb; the issue row
	// never appears.
	waitFor(t, func() bool {
		var attempts int
		_ = m.db.QueryRow(`SELECT attempts FROM dirty_queue WHERE resource_key=?`, IssueKey(99).String()).Scan(&attempts)
		return attempts >= 2
	})
	if _, err := m.GetIssue(99); !errors.Is(err, ErrNotFound) {
		t.Fatalf("failing issue should not be stored: err=%v", err)
	}
	var lastErr string
	_ = m.db.QueryRow(`SELECT last_error FROM dirty_queue WHERE resource_key=?`, IssueKey(99).String()).Scan(&lastErr)
	if lastErr == "" {
		t.Fatal("last_error not recorded on failure")
	}
}

func TestReconcilerStartupDrain(t *testing.T) {
	path := tmpDB(t)
	// Pre-seed a dirty row, then close — simulating a crash between "marked"
	// and "reconciled".
	{
		m, err := openTestLoop(path)
		if err != nil {
			t.Fatalf("open: %v", err)
		}
		if err := m.MarkDirty(IssueKey(5)); err != nil {
			t.Fatalf("MarkDirty: %v", err)
		}
		_ = m.Close()
	}
	// Re-open and start the Reconciler: the pre-existing row must drain even
	// though it was marked before this process started.
	m, err := openTestLoop(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = m.Close() }()
	r := NewReconciler(m, &fakeFetcher{}, fastConfig())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go r.Run(ctx)

	waitFor(t, func() bool { _, err := m.GetIssue(5); return err == nil })
	waitFor(t, func() bool { d, _ := m.DirtyDepth(); return d == 0 })
}

type countingMetrics struct {
	ok, errs, dirty, stuck int32
}

func (c *countingMetrics) ReconcileResult(result string) {
	if result == "ok" {
		atomic.AddInt32(&c.ok, 1)
	} else {
		atomic.AddInt32(&c.errs, 1)
	}
}
func (c *countingMetrics) DirtyMarked()      { atomic.AddInt32(&c.dirty, 1) }
func (c *countingMetrics) Resynced(_ string) {}
func (c *countingMetrics) ReconcileStuck()   { atomic.AddInt32(&c.stuck, 1) }

func TestStuckReconcileMilestone(t *testing.T) {
	fire := map[int]bool{10: true, 50: true, 500: true, 1000: true, 1500: true}
	quiet := []int{0, 1, 2, 9, 11, 49, 51, 100, 250, 499, 501}
	for n := range fire {
		if !stuckReconcileMilestone(n) {
			t.Errorf("stuckReconcileMilestone(%d) = false, want true", n)
		}
	}
	for _, n := range quiet {
		if stuckReconcileMilestone(n) {
			t.Errorf("stuckReconcileMilestone(%d) = true, want false", n)
		}
	}
}

// TestReconcileStuckMetricAtMilestone: a key that has already failed 9 times
// crosses the 10-attempt milestone on its next failure and must emit the
// alertable stuck signal; a key well below the milestone must not.
func TestReconcileStuckMetricAtMilestone(t *testing.T) {
	m := liveMirror(t)
	mm := &countingMetrics{}
	m.AttachMetrics(mm)
	f := &fakeFetcher{failIssueN: 99, issueErr: errors.New("forge down")}
	r := NewReconciler(m, f, fastConfig())

	r.reconcileOne(context.Background(), dueItem{key: IssueKey(99), attempts: 9})
	if got := atomic.LoadInt32(&mm.stuck); got != 1 {
		t.Fatalf("stuck signal should fire at the 10-attempt milestone, got %d", got)
	}
	r.reconcileOne(context.Background(), dueItem{key: IssueKey(99), attempts: 2})
	if got := atomic.LoadInt32(&mm.stuck); got != 1 {
		t.Fatalf("stuck signal must not fire below the milestone, got %d", got)
	}
}

func TestReconcilerEmitsMetrics(t *testing.T) {
	m := liveMirror(t)
	mm := &countingMetrics{}
	m.AttachMetrics(mm)
	r := NewReconciler(m, &fakeFetcher{}, fastConfig())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go r.Run(ctx)

	if err := m.MarkDirty(IssueKey(1)); err != nil {
		t.Fatalf("MarkDirty: %v", err)
	}
	waitFor(t, func() bool { return atomic.LoadInt32(&mm.ok) >= 1 })
	if atomic.LoadInt32(&mm.dirty) < 1 {
		t.Fatal("DirtyMarked not recorded")
	}
}

// TestClearDirtySeqGuard reproduces the lost-invalidation race deterministically:
// a key selected for reconcile (seq captured) is re-marked before the clear, so
// the seq-guarded clear must NOT delete it — the new change stays queued.
func TestClearDirtySeqGuard(t *testing.T) {
	m, _ := testMirror(t)
	key := IssueKey(1)
	if err := m.MarkDirty(key); err != nil {
		t.Fatalf("MarkDirty: %v", err)
	}
	// The Reconciler selects the row, capturing seq.
	due, err := m.dueKeys(0, true)
	if err != nil || len(due) != 1 {
		t.Fatalf("dueKeys: %v (%d items)", err, len(due))
	}
	selected := due[0]

	// A webhook re-marks the same key while the (hypothetical) GET is in flight.
	if err := m.MarkDirty(key); err != nil {
		t.Fatalf("re-MarkDirty: %v", err)
	}

	// Clearing with the stale seq must be a no-op: the re-mark bumped seq.
	if err := m.clearDirty(selected.key, selected.seq); err != nil {
		t.Fatalf("clearDirty: %v", err)
	}
	if d, _ := m.DirtyDepth(); d != 1 {
		t.Fatalf("re-marked key was lost (depth %d, want 1)", d)
	}
	// Clearing with the current seq does delete it.
	due, _ = m.dueKeys(0, true)
	if err := m.clearDirty(due[0].key, due[0].seq); err != nil {
		t.Fatalf("clearDirty current: %v", err)
	}
	if d, _ := m.DirtyDepth(); d != 0 {
		t.Fatalf("current-seq clear did not delete (depth %d)", d)
	}
}

// TestMarkDirtyPullsBackBackoff verifies a fresh re-mark resets a backed-off
// (future) dirty_at to now, so a new webhook isn't buried behind a failed GET's
// backoff window — while a normal burst keeps its debounce anchor.
func TestMarkDirtyPullsBackBackoff(t *testing.T) {
	m, clock := testMirror(t)
	key := IssueKey(1)
	if err := m.MarkDirty(key); err != nil {
		t.Fatalf("MarkDirty: %v", err)
	}
	due, _ := m.dueKeys(0, true)
	// Simulate a failed GET pushing dirty_at 5 minutes into the future.
	if err := m.failDirty(due[0].key, due[0].attempts, errors.New("boom"), 5*time.Minute); err != nil {
		t.Fatalf("failDirty: %v", err)
	}
	// A fresh webhook re-mark must pull dirty_at back to now.
	if err := m.MarkDirty(key); err != nil {
		t.Fatalf("re-MarkDirty: %v", err)
	}
	*clock = (*clock).Add(time.Second) // let the (now-anchored) debounce elapse
	if d, _ := m.dueKeys(time.Millisecond, false); len(d) != 1 {
		t.Fatalf("re-mark did not pull dirty_at back from the backoff window; due=%d, want 1", len(d))
	}
}

func TestReconcilerLabelEventsUnsupported(t *testing.T) {
	m := liveMirror(t)
	f := &fakeFetcher{labelUnsupp: true}
	r := NewReconciler(m, f, fastConfig())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go r.Run(ctx)

	if err := m.MarkDirty(LabelEventsKey(3)); err != nil {
		t.Fatalf("MarkDirty: %v", err)
	}
	// Unsupported timing is "nothing to mirror", not a failure: the key clears
	// and no events are stored.
	waitFor(t, func() bool { d, _ := m.DirtyDepth(); return d == 0 })
	if n, _ := m.CountLabelEvents(3); n != 0 {
		t.Fatalf("unsupported label timing stored %d events, want 0", n)
	}
}

func TestReconcilerDeletedIssue(t *testing.T) {
	m := liveMirror(t)
	// Seed the issue in the mirror database
	if _, err := m.UpsertIssue(IssueRow{
		Number:    42,
		Title:     "original",
		State:     "open",
		UpdatedAt: time.Unix(1000, 0).UTC(),
	}); err != nil {
		t.Fatalf("UpsertIssue: %v", err)
	}

	f := &fakeFetcher{
		failIssueN: 42,
		issueErr:   ErrDeleted,
	}
	r := NewReconciler(m, f, fastConfig())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go r.Run(ctx)

	if err := m.MarkDirty(IssueKey(42)); err != nil {
		t.Fatalf("MarkDirty: %v", err)
	}

	// Verify that the dirty key was cleared and the issue was deleted
	waitFor(t, func() bool { d, _ := m.DirtyDepth(); return d == 0 })

	if _, err := m.GetIssue(42); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetIssue(42) error = %v, want %v", err, ErrNotFound)
	}
}
