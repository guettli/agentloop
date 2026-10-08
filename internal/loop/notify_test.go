package loop

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
)

// recordedNotifier captures every Notify call so tests can assert on what was
// sent without exercising any network code.
type recordedNotifier struct {
	mu    sync.Mutex
	calls []notifyCall
	// err, when set, is returned by Notify; used to model a notification
	// outage so we can assert the dedupe key is not written on failure.
	err error
}

type notifyCall struct {
	title, body string
}

func (n *recordedNotifier) Notify(_ context.Context, title, body string) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.calls = append(n.calls, notifyCall{title: title, body: body})
	return n.err
}

func (n *recordedNotifier) snapshot() []notifyCall {
	n.mu.Lock()
	defer n.mu.Unlock()
	out := make([]notifyCall, len(n.calls))
	copy(out, n.calls)
	return out
}

// A failed run quarantined by agentloop must trigger exactly one supervisor
// notification, naming the issue. The dedupe key prevents a second
// notification on the next tick.
func TestRunNotifiesSupervisorOnFailure(t *testing.T) {
	f := newFake()
	// quarantine path: two loop/* labels means resolveMultiLoop escalates the
	// issue without needing any agent run setup.
	f.add(7, "guettli", "open", "loop/plan", "loop/plan-in-process")
	n := &recordedNotifier{}
	r := newRunner(t, f, "")
	r.Notifier = n

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	calls := n.snapshot()
	if len(calls) != 1 {
		t.Fatalf("Notify call count = %d, want 1; calls=%+v", len(calls), calls)
	}
	if !strings.Contains(calls[0].title, "#7") {
		t.Errorf("title %q should name issue #7", calls[0].title)
	}
	if !strings.Contains(calls[0].body, "NeedSupervisor") {
		t.Errorf("body %q should mention NeedSupervisor", calls[0].body)
	}

	// Second tick: nothing changes for the issue, so no new notification.
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run (second): %v", err)
	}
	if got := len(n.snapshot()); got != 1 {
		t.Fatalf("second tick should not re-notify; got %d total calls", got)
	}
}

// A label applied by a human (not by agentloop) still triggers a notification:
// the runner listens to whatever issues carry SupervisorLabel at tick time.
func TestRunNotifiesSupervisorOnManualLabel(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", SupervisorLabel)
	n := &recordedNotifier{}
	r := newRunner(t, f, "")
	r.Notifier = n

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := n.snapshot(); len(got) != 1 || !strings.Contains(got[0].body, "#1") {
		t.Fatalf("manual-label notification = %+v", got)
	}
}

// A transient notify failure must not write the dedupe key: the next tick
// retries the send. This is what keeps a five-minute SMTP outage from silently
// dropping the only escalation notice.
func TestRunNotifyFailureIsRetried(t *testing.T) {
	captureLog(t)
	f := newFake()
	f.add(1, "guettli", "open", SupervisorLabel)
	n := &recordedNotifier{err: errors.New("smtp down")}
	r := newRunner(t, f, "")
	r.Notifier = n

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := len(n.snapshot()); got != 1 {
		t.Fatalf("first tick Notify count = %d, want 1", got)
	}
	// The dedupe key must NOT be written when Notify failed.
	if _, ok, _ := r.store(1).Get(supervisorNotifiedKey); ok {
		t.Fatalf("dedupe key should not be written after a notify failure")
	}

	// Recover and re-run: a second Notify call happens (the retry).
	n.err = nil
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run (second): %v", err)
	}
	if got := len(n.snapshot()); got != 2 {
		t.Fatalf("second tick should retry; total Notify count = %d", got)
	}
	if _, ok, _ := r.store(1).Get(supervisorNotifiedKey); !ok {
		t.Fatalf("dedupe key should be written after a successful retry")
	}
}

// Re-entering SupervisorLabel after a human cleared it must trigger a fresh
// notification — the dedupe key is cleared as soon as the issue leaves the
// label.
func TestRunReNotifiesAfterSupervisorCleared(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", SupervisorLabel)
	n := &recordedNotifier{}
	r := newRunner(t, f, "")
	r.Notifier = n

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := len(n.snapshot()); got != 1 {
		t.Fatalf("first notify count = %d, want 1", got)
	}

	// Simulate a human clearing the label.
	if err := f.SetLabels(context.Background(), 1, []string{}); err != nil {
		t.Fatal(err)
	}
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run (no-label): %v", err)
	}
	if got := len(n.snapshot()); got != 1 {
		t.Fatalf("notify count should stay 1 while label is absent, got %d", got)
	}
	if _, ok, _ := r.store(1).Get(supervisorNotifiedKey); ok {
		t.Fatalf("dedupe key should be cleared once issue leaves SupervisorLabel")
	}

	// Now the label comes back (e.g. another fail later): notify again.
	if err := f.SetLabels(context.Background(), 1, []string{SupervisorLabel}); err != nil {
		t.Fatal(err)
	}
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run (re-flagged): %v", err)
	}
	if got := len(n.snapshot()); got != 2 {
		t.Fatalf("re-flagged issue should notify again, got %d total calls", got)
	}
}

// notifySupervisor records the current count of SupervisorLabel issues into the
// tick stats regardless of what was newly notified, so the
// agentloop_issues_need_supervisor gauge tracks the standing level (not just
// this tick's fresh escalations) for Alertmanager.
func TestRunRecordsNeedSupervisorLevel(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", SupervisorLabel)
	f.add(2, "guettli", "open", SupervisorLabel)
	n := &recordedNotifier{}
	r := newRunner(t, f, "")
	r.Notifier = n

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := r.stats.needSupervisor; got != 2 {
		t.Fatalf("needSupervisor = %d, want 2", got)
	}

	// A second tick still counts both even though neither is newly notified —
	// the gauge must stay at the standing level, not collapse to the tick delta.
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run (second): %v", err)
	}
	if got := r.stats.needSupervisor; got != 2 {
		t.Fatalf("needSupervisor (second tick) = %d, want 2", got)
	}
}

// A nil Notifier disables the feature entirely — no SupervisorLabel queries,
// no errors, no log noise. Tests that don't care about notifications can keep
// the field unset.
func TestRunNilNotifierIsNoop(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", SupervisorLabel)
	r := newRunner(t, f, "")
	// Notifier left nil.

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}
}

// TestNeedSupervisorLevelCountsOnlyOpenIssues: the gauge feeds an Alertmanager
// rule for "an escalation is outstanding", and a closed issue is not one. It
// used to count every issue that had ever carried the label, so it never
// returned to zero — measured in prod at 72 on a repo with no open escalations
// (#1474).
func TestNeedSupervisorLevelCountsOnlyOpenIssues(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", SupervisorLabel)
	f.add(2, "guettli", "closed", SupervisorLabel)
	f.add(3, "guettli", "closed", SupervisorLabel)
	n := &recordedNotifier{}
	r := newRunner(t, f, "")
	r.Notifier = n

	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run: %v", err)
	}

	if got := r.stats.needSupervisor; got != 1 {
		t.Errorf("needSupervisor = %d, want 1 (the open one)", got)
	}
	// And a closed escalation must not raise a notification either.
	for _, c := range n.snapshot() {
		if strings.Contains(c.title, "#2") || strings.Contains(c.title, "#3") {
			t.Errorf("notified about a closed escalation: %q", c.title)
		}
	}
	if got := countTitles(n.snapshot(), "#1"); got != 1 {
		t.Errorf("notifications for the open escalation = %d, want 1", got)
	}

	// Closing the last open one must take the gauge to zero, which is the whole
	// point: an alert on it has to be able to clear.
	f.issues[1].State = "closed"
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run (second): %v", err)
	}
	if got := r.stats.needSupervisor; got != 0 {
		t.Errorf("needSupervisor = %d after everything closed, want 0", got)
	}

	// Reopening a still-labelled issue makes it outstanding again: the gauge
	// comes back up, and because closing cleared the dedupe mark it is announced
	// afresh rather than staying silent for ever.
	f.issues[1].State = "open"
	if err := r.Run(context.Background()); err != nil {
		t.Fatalf("Run (third): %v", err)
	}
	if got := r.stats.needSupervisor; got != 1 {
		t.Errorf("needSupervisor = %d after reopen, want 1", got)
	}
	if got := countTitles(n.snapshot(), "#1"); got != 2 {
		t.Errorf("notifications for the reopened escalation = %d, want 2", got)
	}
}

// countTitles reports how many recorded notifications name the given issue.
func countTitles(calls []notifyCall, want string) int {
	n := 0
	for _, c := range calls {
		if strings.Contains(c.title, want) {
			n++
		}
	}
	return n
}
