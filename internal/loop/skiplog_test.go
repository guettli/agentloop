package loop

import (
	"context"
	"strings"
	"testing"
	"time"
)

// TestIssueSkippedLoggedOnChangeNotPerTick pins issue #1489: a steady-state
// skip (excluded label) is logged at WARN when it starts, not on every tick;
// again after the heartbeat; and the end of the skip is logged once.
func TestIssueSkippedLoggedOnChangeNotPerTick(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan", "blocked")
	r := newRunner(t, f, stub(t, "true"))
	r.Repo.Config.ExclusionLabels = []string{"blocked"}
	clock := time.Date(2026, 10, 31, 12, 0, 0, 0, time.UTC)
	r.Now = func() time.Time { return clock }

	tick := func() string {
		return captureLoopLogs(t, func() {
			if err := r.Run(context.Background()); err != nil {
				t.Fatalf("Run: %v", err)
			}
		})
	}
	warns := func(logs string) int {
		n := 0
		for _, l := range strings.Split(logs, "\n") {
			if strings.Contains(l, `"msg":"issue skipped"`) && strings.Contains(l, `"level":"WARN"`) {
				n++
			}
		}
		return n
	}

	if n := warns(tick()); n != 1 {
		t.Fatalf("first skipped tick: %d WARN lines, want 1", n)
	}
	clock = clock.Add(time.Minute)
	logs := tick()
	if n := warns(logs); n != 0 {
		t.Fatalf("unchanged skip on the next tick: %d WARN lines, want 0", n)
	}
	if !strings.Contains(logs, `"skipped":1`) {
		t.Errorf("the tick summary must still count the skip; logs:\n%s", logs)
	}

	clock = clock.Add(skipLogHeartbeat)
	if n := warns(tick()); n != 1 {
		t.Fatalf("after the heartbeat: %d WARN lines, want 1", n)
	}

	f.issues[1].Labels = toLabels([]string{"loop/plan"})
	clock = clock.Add(time.Minute)
	if logs := tick(); !strings.Contains(logs, "issue no longer skipped") {
		t.Fatalf("the end of the skip must be logged; logs:\n%s", logs)
	}
	if _, ok, _ := r.store(1).Get(skipLoggedKey); ok {
		t.Fatal("skipLoggedKey must be cleared once the issue is eligible")
	}
}

// TestIssueSkippedReasonChangeLogsAgain: a different reason is news.
func TestIssueSkippedReasonChangeLogsAgain(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", "loop/plan")
	r := newRunner(t, f, "")
	p := planPrompt()
	ctx := context.Background()

	logs := captureLoopLogs(t, func() {
		for _, reason := range []string{"carries an excluded label", "carries an excluded label", "infra backoff"} {
			if err := r.logIssueSkipped(ctx, p, 1, reason); err != nil {
				t.Fatal(err)
			}
		}
	})
	if n := strings.Count(logs, `"level":"WARN"`); n != 2 {
		t.Fatalf("WARN lines = %d, want 2 (start + reason change); logs:\n%s", n, logs)
	}
}
