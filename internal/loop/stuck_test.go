package loop

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"
)

// setStuckNow rebinds r.Now to a closure backed by a mutable time so a single
// test can advance the clock across multiple checkStuck calls without touching
// the package-level fixedNow constant the rest of the suite shares.
func setStuckNow(r *Runner, start time.Time) *time.Time {
	t := start
	r.Now = func() time.Time { return t }
	return &t
}

// runWithStats wires a freshly populated tickStats onto r and runs the
// stuck-detector directly. Tests use it to inject specific counter shapes
// without going through Runner.Run (which would re-derive the counters from
// the fake tracker on every call).
func runWithStats(t *testing.T, r *Runner, stats *tickStats) {
	t.Helper()
	r.stats = stats
	if err := r.checkStuck(context.Background()); err != nil {
		t.Fatalf("checkStuck: %v", err)
	}
}

// statsFor builds a tickStats with the given input total spread under a
// single label, plus optional explained-zero counters. Used by the table-style
// predicate tests below.
func statsFor(inputs, skipped, waiting, rateLimited, started int) *tickStats {
	s := newTickStats()
	if inputs > 0 {
		s.inputs["loop/plan"] = inputs
	}
	s.skipped = skipped
	s.waiting = waiting
	s.rateLimited = rateLimited
	s.started = started
	return s
}

// The predicate is the one-place test for whether a tick "looks stuck" so a
// future contributor adding a new explained-zero counter (e.g. a future
// "deferred" bucket) only has to update it and isUnexplainedZero.
func TestIsUnexplainedZero(t *testing.T) {
	cases := []struct {
		name       string
		stats      *tickStats
		inCooldown bool
		want       bool
		wantTotal  int
	}{
		{"no inputs", statsFor(0, 0, 0, 0, 0), false, false, 0},
		{"started > 0", statsFor(3, 0, 0, 0, 1), false, false, 3},
		{"in cooldown", statsFor(3, 0, 0, 0, 0), true, false, 3},
		{"rate limited", statsFor(3, 0, 0, 1, 0), false, false, 3},
		{"all skipped", statsFor(3, 3, 0, 0, 0), false, false, 3},
		{"all waiting", statsFor(3, 0, 3, 0, 0), false, false, 3},
		{"skipped+waiting cover", statsFor(3, 1, 2, 0, 0), false, false, 3},
		{"one unexplained", statsFor(3, 1, 1, 0, 0), false, true, 3},
		{"all unexplained", statsFor(3, 0, 0, 0, 0), false, true, 3},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, total := isUnexplainedZero(c.stats, c.inCooldown)
			if got != c.want || total != c.wantTotal {
				t.Errorf("isUnexplainedZero = (%v, %d), want (%v, %d)", got, total, c.want, c.wantTotal)
			}
		})
	}
}

// A tick with inputs and an unexplained zero must record FirstStuckAt without
// alerting on the first observation: the dedup timer has not yet elapsed.
func TestCheckStuckSeedsOnFirstUnexplainedTick(t *testing.T) {
	captureLog(t)
	f := newFake()
	r := newRunner(t, f, "")
	r.Loop.Config.StuckAlertWindow = time.Hour
	n := &recordedNotifier{}
	r.Notifier = n
	clk := setStuckNow(r, time.Date(2026, 5, 30, 12, 0, 0, 0, time.UTC))

	runWithStats(t, r, statsFor(3, 0, 0, 0, 0))

	if got := len(n.snapshot()); got != 0 {
		t.Fatalf("first stuck tick must not alert, got %d notifications", got)
	}
	s, err := readStuckState(r.stuckStatePath())
	if err != nil {
		t.Fatalf("readStuckState: %v", err)
	}
	if !s.FirstStuckAt.Equal(*clk) {
		t.Errorf("FirstStuckAt = %s, want %s", s.FirstStuckAt, *clk)
	}
	if !s.LastNotified.IsZero() {
		t.Errorf("LastNotified should be zero, got %s", s.LastNotified)
	}
}

// Once the stuck duration exceeds StuckAlertWindow, the next tick must emit
// exactly one notification, increment stuckAlerted, and persist LastNotified.
func TestCheckStuckAlertsAfterWindow(t *testing.T) {
	captureLog(t)
	f := newFake()
	r := newRunner(t, f, "")
	r.Loop.Config.StuckAlertWindow = time.Hour
	n := &recordedNotifier{}
	r.Notifier = n
	clk := setStuckNow(r, time.Date(2026, 5, 30, 12, 0, 0, 0, time.UTC))

	// Seed.
	runWithStats(t, r, statsFor(3, 0, 0, 0, 0))
	// Advance past the window with the same stuck shape.
	*clk = clk.Add(90 * time.Minute)
	stats := statsFor(3, 1, 1, 0, 0)
	if stats.stuckAlerted != 0 {
		t.Fatalf("stuckAlerted should start at 0")
	}
	runWithStats(t, r, stats)

	calls := n.snapshot()
	if len(calls) != 1 {
		t.Fatalf("after-window tick should alert once, got %d calls", len(calls))
	}
	if !strings.Contains(calls[0].title, "stuck") || !strings.Contains(calls[0].title, "[r]") {
		t.Errorf("title %q should name the loop and mention stuck", calls[0].title)
	}
	if !strings.Contains(calls[0].body, "Loop r") || !strings.Contains(calls[0].body, "loop/plan = 3") {
		t.Errorf("body %q should mention the loop name and per-label counts", calls[0].body)
	}
	if !strings.Contains(calls[0].body, "skipped=1") || !strings.Contains(calls[0].body, "waiting=1") {
		t.Errorf("body %q should expose the explained-zero counters", calls[0].body)
	}
	if stats.stuckAlerted != 1 {
		t.Errorf("stuckAlerted = %d, want 1", stats.stuckAlerted)
	}
	s, err := readStuckState(r.stuckStatePath())
	if err != nil {
		t.Fatalf("readStuckState: %v", err)
	}
	if !s.LastNotified.Equal(*clk) {
		t.Errorf("LastNotified = %s, want %s", s.LastNotified, *clk)
	}
}

// After an alert has been sent, ticks within the dedup window
// (= StuckAlertWindow) must stay quiet. Another full window of continued
// stuck-ness triggers a fresh alert.
func TestCheckStuckDedupAndReAlert(t *testing.T) {
	captureLog(t)
	f := newFake()
	r := newRunner(t, f, "")
	r.Loop.Config.StuckAlertWindow = time.Hour
	n := &recordedNotifier{}
	r.Notifier = n
	clk := setStuckNow(r, time.Date(2026, 5, 30, 12, 0, 0, 0, time.UTC))

	// Seed, then advance past the window to trigger the first alert.
	runWithStats(t, r, statsFor(3, 0, 0, 0, 0))
	*clk = clk.Add(90 * time.Minute)
	runWithStats(t, r, statsFor(3, 0, 0, 0, 0))
	if got := len(n.snapshot()); got != 1 {
		t.Fatalf("first alert tick count = %d, want 1", got)
	}

	// Within the dedup window: no re-alert.
	*clk = clk.Add(30 * time.Minute)
	runWithStats(t, r, statsFor(3, 0, 0, 0, 0))
	if got := len(n.snapshot()); got != 1 {
		t.Fatalf("dedup tick should not alert, got %d total calls", got)
	}

	// Another full window of continued stuck-ness: re-alert.
	*clk = clk.Add(2 * time.Hour)
	runWithStats(t, r, statsFor(3, 0, 0, 0, 0))
	if got := len(n.snapshot()); got != 2 {
		t.Fatalf("re-alert tick count = %d, want 2", got)
	}
}

// Any tick that is no longer stuck (a successful start, all inputs explained,
// or no inputs at all) must clear FirstStuckAt and LastNotified so a future
// stall starts a fresh window.
func TestCheckStuckRecoveryClearsState(t *testing.T) {
	captureLog(t)
	f := newFake()
	r := newRunner(t, f, "")
	r.Loop.Config.StuckAlertWindow = time.Hour
	n := &recordedNotifier{}
	r.Notifier = n
	clk := setStuckNow(r, time.Date(2026, 5, 30, 12, 0, 0, 0, time.UTC))

	// Pre-seed an already-alerted stuck state.
	if err := writeStuckState(r.stuckStatePath(), stuckState{
		FirstStuckAt: clk.Add(-2 * time.Hour),
		LastNotified: clk.Add(-30 * time.Minute),
	}); err != nil {
		t.Fatal(err)
	}

	// A tick that successfully starts an agent (started > 0).
	runWithStats(t, r, statsFor(3, 0, 0, 0, 1))

	s, err := readStuckState(r.stuckStatePath())
	if err != nil {
		t.Fatalf("readStuckState: %v", err)
	}
	if !s.FirstStuckAt.IsZero() {
		t.Errorf("FirstStuckAt not cleared after recovery, got %s", s.FirstStuckAt)
	}
	if !s.LastNotified.IsZero() {
		t.Errorf("LastNotified not cleared after recovery, got %s", s.LastNotified)
	}
	if got := len(n.snapshot()); got != 0 {
		t.Errorf("recovery tick must not alert, got %d calls", got)
	}
}

// An active cooldown legitimately explains a zero-start tick, so the
// detector must stay silent even with visible inputs.
func TestCheckStuckSilentDuringCooldown(t *testing.T) {
	captureLog(t)
	f := newFake()
	r := newRunner(t, f, "")
	r.Loop.Config.StuckAlertWindow = time.Hour
	n := &recordedNotifier{}
	r.Notifier = n
	clk := setStuckNow(r, time.Date(2026, 5, 30, 12, 0, 0, 0, time.UTC))

	if err := r.setCooldown(clk.Add(2 * time.Hour)); err != nil {
		t.Fatal(err)
	}

	// Seed, then advance past the would-be window. Cooldown still active.
	runWithStats(t, r, statsFor(3, 0, 0, 0, 0))
	*clk = clk.Add(90 * time.Minute)
	runWithStats(t, r, statsFor(3, 0, 0, 0, 0))

	if got := len(n.snapshot()); got != 0 {
		t.Errorf("cooldown tick must not alert, got %d calls", got)
	}
	// And recovery: the state should never have been seeded (or should be
	// cleared) — neither FirstStuckAt nor LastNotified may persist.
	s, err := readStuckState(r.stuckStatePath())
	if err != nil {
		t.Fatalf("readStuckState: %v", err)
	}
	if !s.FirstStuckAt.IsZero() || !s.LastNotified.IsZero() {
		t.Errorf("cooldown ticks must not leave stuck state, got %+v", s)
	}
}

// A crash-looping leader (process keeps restarting) is itself a stall: the
// FirstStuckAt timer must survive across runner restarts so the alert fires
// once the persisted timer crosses StuckAlertWindow, not "after window
// from this process start".
func TestCheckStuckSurvivesRestart(t *testing.T) {
	captureLog(t)
	f := newFake()
	r := newRunner(t, f, "")
	r.Loop.Config.StuckAlertWindow = time.Hour
	n := &recordedNotifier{}
	r.Notifier = n
	clk := setStuckNow(r, time.Date(2026, 5, 30, 12, 0, 0, 0, time.UTC))

	// Simulate a prior process: a stuck timer that began 90 minutes ago.
	if err := writeStuckState(r.stuckStatePath(), stuckState{
		FirstStuckAt: clk.Add(-90 * time.Minute),
	}); err != nil {
		t.Fatal(err)
	}

	runWithStats(t, r, statsFor(3, 0, 0, 0, 0))

	if got := len(n.snapshot()); got != 1 {
		t.Fatalf("restart-survival tick should alert once, got %d calls", got)
	}
}

// StuckAlertWindow == 0 disables the feature entirely: no state file, no
// notifications, even after many unexplained-zero ticks.
func TestCheckStuckDisabledByZeroWindow(t *testing.T) {
	f := newFake()
	r := newRunner(t, f, "")
	r.Loop.Config.StuckAlertWindow = 0
	n := &recordedNotifier{}
	r.Notifier = n
	clk := setStuckNow(r, time.Date(2026, 5, 30, 12, 0, 0, 0, time.UTC))

	runWithStats(t, r, statsFor(3, 0, 0, 0, 0))
	*clk = clk.Add(10 * 24 * time.Hour)
	runWithStats(t, r, statsFor(3, 0, 0, 0, 0))

	if got := len(n.snapshot()); got != 0 {
		t.Fatalf("zero window must never alert, got %d calls", got)
	}
	if _, err := os.Stat(r.stuckStatePath()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("zero window must not persist state, stat err = %v", err)
	}
}

// A nil Notifier (the equivalent of an empty supervisorNotifyURLs list) is a
// silent no-op: no state file is written so removing the URLs and adding them
// back later does not surface a stale alert.
func TestCheckStuckNoNotifierIsNoop(t *testing.T) {
	f := newFake()
	r := newRunner(t, f, "")
	r.Loop.Config.StuckAlertWindow = time.Hour
	r.Notifier = nil
	clk := setStuckNow(r, time.Date(2026, 5, 30, 12, 0, 0, 0, time.UTC))

	runWithStats(t, r, statsFor(3, 0, 0, 0, 0))
	*clk = clk.Add(2 * time.Hour)
	runWithStats(t, r, statsFor(3, 0, 0, 0, 0))

	if _, err := os.Stat(r.stuckStatePath()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("nil notifier must not persist state, stat err = %v", err)
	}
}

// A transient notify failure must not advance LastNotified: the next tick
// retries the send.
func TestCheckStuckAlertRetriesOnNotifyFailure(t *testing.T) {
	captureLog(t)
	f := newFake()
	r := newRunner(t, f, "")
	r.Loop.Config.StuckAlertWindow = time.Hour
	n := &recordedNotifier{err: errors.New("smtp down")}
	r.Notifier = n
	clk := setStuckNow(r, time.Date(2026, 5, 30, 12, 0, 0, 0, time.UTC))

	// Seed, then trip the window with the notifier broken.
	runWithStats(t, r, statsFor(3, 0, 0, 0, 0))
	*clk = clk.Add(2 * time.Hour)
	runWithStats(t, r, statsFor(3, 0, 0, 0, 0))

	if got := len(n.snapshot()); got != 1 {
		t.Fatalf("notify attempt count = %d, want 1", got)
	}
	s, err := readStuckState(r.stuckStatePath())
	if err != nil {
		t.Fatalf("readStuckState: %v", err)
	}
	if !s.LastNotified.IsZero() {
		t.Errorf("LastNotified must not be persisted after a failed send, got %s", s.LastNotified)
	}

	// Recover: the next tick retries even though we're still inside what
	// would have been the dedup window.
	n.err = nil
	*clk = clk.Add(time.Minute)
	runWithStats(t, r, statsFor(3, 0, 0, 0, 0))
	if got := len(n.snapshot()); got != 2 {
		t.Fatalf("retry count = %d, want 2", got)
	}
}
