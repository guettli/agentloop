package loop

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"
)

// setIdleNow rebinds r.Now to a closure backed by a mutable time so a single
// test can advance the clock across multiple Run calls without touching the
// package-level fixedNow constant the rest of the suite shares.
func setIdleNow(r *Runner, start time.Time) *time.Time {
	t := start
	r.Now = func() time.Time { return t }
	return &t
}

// A freshly-installed loop with no prior idle state and no agent starts must
// not raise an alert on its first tick: that would page the operator the
// moment they finished installing. Instead the first tick seeds LastStart so
// the dedup clock starts from "now".
func TestCheckIdleSeedsOnFirstTickAndDoesNotAlert(t *testing.T) {
	f := newFake()
	r := newRunner(t, f, "")
	r.Repo.Config.IdleAlertWindow = time.Hour
	n := &recordedNotifier{}
	r.Notifier = n
	clk := setIdleNow(r, time.Date(2026, 5, 30, 12, 0, 0, 0, time.UTC))

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := len(n.snapshot()); got != 0 {
		t.Fatalf("first tick must not alert, got %d notifications", got)
	}
	s, err := readIdleState(r.idleStatePath())
	if err != nil {
		t.Fatalf("readIdleState: %v", err)
	}
	if !s.LastStart.Equal(*clk) {
		t.Errorf("LastStart = %s, want seeded to now %s", s.LastStart, *clk)
	}
	if !s.LastNotified.IsZero() {
		t.Errorf("LastNotified should be zero, got %s", s.LastNotified)
	}
}

// A second tick well within the window must stay quiet: the loop has been
// silent for less than IdleAlertWindow.
func TestCheckIdleNoAlertWithinWindow(t *testing.T) {
	f := newFake()
	r := newRunner(t, f, "")
	r.Repo.Config.IdleAlertWindow = time.Hour
	n := &recordedNotifier{}
	r.Notifier = n
	clk := setIdleNow(r, time.Date(2026, 5, 30, 12, 0, 0, 0, time.UTC))

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run (seed): %v", err)
	}
	*clk = clk.Add(30 * time.Minute)
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run (within window): %v", err)
	}
	if got := len(n.snapshot()); got != 0 {
		t.Fatalf("within-window tick must not alert, got %d notifications", got)
	}
}

// Once the silence exceeds the window, the next tick must emit exactly one
// brief notification, increment idleAlerted, and persist LastNotified.
func TestCheckIdleAlertsAfterWindow(t *testing.T) {
	captureLog(t)
	f := newFake()
	r := newRunner(t, f, "")
	r.Repo.Config.IdleAlertWindow = time.Hour
	n := &recordedNotifier{}
	r.Notifier = n
	clk := setIdleNow(r, time.Date(2026, 5, 30, 12, 0, 0, 0, time.UTC))

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run (seed): %v", err)
	}
	*clk = clk.Add(90 * time.Minute)
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run (after window): %v", err)
	}
	calls := n.snapshot()
	if len(calls) != 1 {
		t.Fatalf("after-window tick should alert once, got %d calls", len(calls))
	}
	if !strings.Contains(calls[0].title, "idle") || !strings.Contains(calls[0].title, "[r]") {
		t.Errorf("title %q should name the loop and mention idle", calls[0].title)
	}
	if !strings.Contains(calls[0].body, "Loop r has not started") {
		t.Errorf("body %q should mention the loop name and silence", calls[0].body)
	}
	s, err := readIdleState(r.idleStatePath())
	if err != nil {
		t.Fatalf("readIdleState: %v", err)
	}
	if !s.LastNotified.Equal(*clk) {
		t.Errorf("LastNotified = %s, want %s", s.LastNotified, *clk)
	}
}

// After an alert has been sent, ticks within the dedup window (= IdleAlertWindow)
// must stay quiet. Another full window of silence triggers a fresh alert.
func TestCheckIdleDedupAndReAlert(t *testing.T) {
	captureLog(t)
	f := newFake()
	r := newRunner(t, f, "")
	r.Repo.Config.IdleAlertWindow = time.Hour
	n := &recordedNotifier{}
	r.Notifier = n
	clk := setIdleNow(r, time.Date(2026, 5, 30, 12, 0, 0, 0, time.UTC))

	// Seed, then go silent for > 1h to trip the alert.
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run (seed): %v", err)
	}
	*clk = clk.Add(90 * time.Minute)
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run (first alert): %v", err)
	}
	if got := len(n.snapshot()); got != 1 {
		t.Fatalf("first alert tick count = %d, want 1", got)
	}

	// Within the dedup window: no re-alert.
	*clk = clk.Add(30 * time.Minute)
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run (dedup): %v", err)
	}
	if got := len(n.snapshot()); got != 1 {
		t.Fatalf("dedup tick should not alert, got %d total calls", got)
	}

	// Another full window of silence: re-alert.
	*clk = clk.Add(2 * time.Hour)
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run (re-alert): %v", err)
	}
	if got := len(n.snapshot()); got != 2 {
		t.Fatalf("re-alert tick count = %d, want 2", got)
	}
}

// Any tick that starts an agent must reset LastStart and clear LastNotified
// so a future silence triggers a fresh alert. This is the "we are back to
// using the subscription" reset.
func TestCheckIdleResetOnStart(t *testing.T) {
	captureLog(t)
	f := newFake()
	r := newRunner(t, f, "")
	r.Repo.Config.IdleAlertWindow = time.Hour
	n := &recordedNotifier{}
	r.Notifier = n
	clk := setIdleNow(r, time.Date(2026, 5, 30, 12, 0, 0, 0, time.UTC))

	// Pre-seed an already-alerted state so we can confirm both fields move.
	if err := writeIdleState(r.idleStatePath(), idleState{
		LastStart:    clk.Add(-2 * time.Hour),
		LastNotified: clk.Add(-30 * time.Minute),
	}); err != nil {
		t.Fatal(err)
	}

	// A tick that "started an agent" — simulated by populating the started
	// counter via a successful agent run.
	f.add(1, "guettli", "open", "loop/plan")
	r.Bin = stub(t, "sleep 0.5\ntrue")
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	s, err := readIdleState(r.idleStatePath())
	if err != nil {
		t.Fatalf("readIdleState: %v", err)
	}
	if !s.LastStart.Equal(*clk) {
		t.Errorf("LastStart not reset: got %s, want %s", s.LastStart, *clk)
	}
	if !s.LastNotified.IsZero() {
		t.Errorf("LastNotified should be cleared on a successful start, got %s", s.LastNotified)
	}
}

// IdleAlertWindow == 0 disables the feature entirely: no state file, no
// notifications, even after a long silence.
func TestCheckIdleDisabledByZeroWindow(t *testing.T) {
	f := newFake()
	r := newRunner(t, f, "")
	r.Repo.Config.IdleAlertWindow = 0
	n := &recordedNotifier{}
	r.Notifier = n
	clk := setIdleNow(r, time.Date(2026, 5, 30, 12, 0, 0, 0, time.UTC))

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	*clk = clk.Add(10 * 24 * time.Hour)
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run (long after): %v", err)
	}
	if got := len(n.snapshot()); got != 0 {
		t.Fatalf("zero window must never alert, got %d calls", got)
	}
	if _, err := os.Stat(r.idleStatePath()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("zero window must not persist state, stat err = %v", err)
	}
}

// A nil Notifier (the equivalent of an empty supervisorNotifyURLs list) is a
// silent no-op: no state file is written so removing the URLs and adding them
// back later does not surface a stale alert.
func TestCheckIdleNoNotifierIsNoop(t *testing.T) {
	f := newFake()
	r := newRunner(t, f, "")
	r.Repo.Config.IdleAlertWindow = time.Hour
	r.Notifier = nil
	clk := setIdleNow(r, time.Date(2026, 5, 30, 12, 0, 0, 0, time.UTC))

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	*clk = clk.Add(2 * time.Hour)
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run (later): %v", err)
	}
	if _, err := os.Stat(r.idleStatePath()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("nil notifier must not persist state, stat err = %v", err)
	}
}

// A transient notify failure must not advance LastNotified: the next tick
// retries the send.
func TestCheckIdleAlertRetriesOnNotifyFailure(t *testing.T) {
	captureLog(t)
	f := newFake()
	r := newRunner(t, f, "")
	r.Repo.Config.IdleAlertWindow = time.Hour
	n := &recordedNotifier{err: errors.New("smtp down")}
	r.Notifier = n
	clk := setIdleNow(r, time.Date(2026, 5, 30, 12, 0, 0, 0, time.UTC))

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run (seed): %v", err)
	}
	*clk = clk.Add(2 * time.Hour)
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run (first alert attempt): %v", err)
	}
	if got := len(n.snapshot()); got != 1 {
		t.Fatalf("notify attempt count = %d, want 1", got)
	}
	s, err := readIdleState(r.idleStatePath())
	if err != nil {
		t.Fatalf("readIdleState: %v", err)
	}
	if !s.LastNotified.IsZero() {
		t.Errorf("LastNotified must not be persisted after a failed send, got %s", s.LastNotified)
	}

	// Recover: the next tick retries even though we're still inside what
	// would have been the dedup window.
	n.err = nil
	*clk = clk.Add(time.Minute)
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run (retry): %v", err)
	}
	if got := len(n.snapshot()); got != 2 {
		t.Fatalf("retry count = %d, want 2", got)
	}
}
