package loop

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
)

// TestSyncWaitStateSweepWritesEveryOpenIssue: one sweep visits every open
// issue and leaves the agentloop:waitstate block at the top of each, while a
// closed issue is left untouched (the sweep only lists open issues).
func TestSyncWaitStateSweepWritesEveryOpenIssue(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open")
	f.add(2, "guettli", "open")
	f.add(3, "guettli", "closed")
	for _, n := range []int{1, 2, 3} {
		f.issues[n].Body = fmt.Sprintf("Body of %d.\n", n)
	}

	r := newRunner(t, f, stub(t, "true"))
	r.Now = func() time.Time { return time.Date(2026, 6, 26, 12, 30, 0, 0, time.UTC) }

	if err := r.syncWaitStateForOpenIssues(context.Background()); err != nil {
		t.Fatalf("syncWaitStateForOpenIssues: %v", err)
	}
	for _, n := range []int{1, 2} {
		if !strings.HasPrefix(f.issues[n].Body, "<!-- agentloop:waitstate -->") {
			t.Errorf("issue %d should lead with the wait-state block, got:\n%s", n, f.issues[n].Body)
		}
	}
	if strings.Contains(f.issues[3].Body, "<!-- agentloop:waitstate -->") {
		t.Errorf("closed issue 3 should not have been swept, got:\n%s", f.issues[3].Body)
	}
}

// TestSyncWaitStateSweepIsByteIdempotent: a second sweep against the bodies
// the first one wrote makes no further UpdateIssueBody calls.
func TestSyncWaitStateSweepIsByteIdempotent(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open")
	f.add(2, "guettli", "open")
	f.issues[1].Body = "One.\n"
	f.issues[2].Body = "Two.\n"

	r := newRunner(t, f, stub(t, "true"))
	r.Now = func() time.Time { return time.Date(2026, 6, 26, 12, 30, 0, 0, time.UTC) }

	if err := r.syncWaitStateForOpenIssues(context.Background()); err != nil {
		t.Fatalf("first sweep: %v", err)
	}
	writesAfterFirst := f.bodyUpdates[1] + f.bodyUpdates[2]
	if writesAfterFirst != 2 {
		t.Fatalf("first sweep should write both issues once, got %d writes", writesAfterFirst)
	}
	if err := r.syncWaitStateForOpenIssues(context.Background()); err != nil {
		t.Fatalf("second sweep: %v", err)
	}
	if got := f.bodyUpdates[1] + f.bodyUpdates[2]; got != writesAfterFirst {
		t.Errorf("second sweep must be a no-op, writes went from %d to %d", writesAfterFirst, got)
	}
}

// TestSyncWaitStateSweepHonorsOpenedHintFirst: issues in the OpenedIssues
// hint set are visited before the rest, so the "received, queued" ack lands
// on a freshly-opened issue as early as the old seen fast-path provided it.
func TestSyncWaitStateSweepHonorsOpenedHintFirst(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open")
	f.add(2, "guettli", "open")
	f.add(3, "guettli", "open")
	for _, n := range []int{1, 2, 3} {
		f.issues[n].Body = fmt.Sprintf("Body %d.\n", n)
	}

	// Record the order UpdateIssueBody is called in.
	var order []int
	f.onUpdateIssueBody = func(n int) { order = append(order, n) }

	r := newRunner(t, f, stub(t, "true"))
	r.Now = func() time.Time { return time.Date(2026, 6, 26, 12, 30, 0, 0, time.UTC) }
	// Issue 3 is the freshly-opened hint — it must be visited before 1 and 2.
	r.OpenedIssues = map[int]bool{3: true}

	if err := r.syncWaitStateForOpenIssues(context.Background()); err != nil {
		t.Fatalf("syncWaitStateForOpenIssues: %v", err)
	}
	if len(order) == 0 || order[0] != 3 {
		t.Errorf("freshly-opened issue 3 should be written first, got order %v", order)
	}
}

// TestSyncWaitStateSweepUpsertsUILink: the sweep also lands the
// agentloop:ui-link block on every open issue, immediately below the
// wait-state block, so an issue that never sees a state transition still
// carries the "Open in AgentLoop UI" jump link (#900).
func TestSyncWaitStateSweepUpsertsUILink(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open")
	f.issues[1].Body = "Feature foo.\n"

	r := newRunner(t, f, stub(t, "true"))
	r.Now = func() time.Time { return time.Date(2026, 6, 26, 12, 30, 0, 0, time.UTC) }

	if err := r.syncWaitStateForOpenIssues(context.Background()); err != nil {
		t.Fatalf("syncWaitStateForOpenIssues: %v", err)
	}
	body := f.issues[1].Body
	waitIdx := strings.Index(body, "<!-- agentloop:waitstate -->")
	linkIdx := strings.Index(body, "<!-- agentloop:ui-link -->")
	if waitIdx != 0 {
		t.Errorf("wait-state block should sit at the very top, got body:\n%s", body)
	}
	if linkIdx < 0 {
		t.Fatalf("ui-link block should have been added, got body:\n%s", body)
	}
	if linkIdx < waitIdx {
		t.Errorf("ui-link block should come after wait-state block, got body:\n%s", body)
	}
	if !strings.Contains(body, "[Open in AgentLoop UI](https://agentloop.thomas-guettler.de/issues/r/1)") {
		t.Errorf("ui-link block should link to the AgentLoop UI, got body:\n%s", body)
	}
}

// TestSyncWaitStateSweepUILinkIsByteIdempotent: once both blocks are settled
// (wait-state on top, ui-link immediately below) a second sweep makes no
// further UpdateIssueBody calls — the ui-link write must not ping-pong with
// the wait-state write on steady-state ticks (#900).
func TestSyncWaitStateSweepUILinkIsByteIdempotent(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open")
	f.issues[1].Body = "Feature foo.\n"

	r := newRunner(t, f, stub(t, "true"))
	r.Now = func() time.Time { return time.Date(2026, 6, 26, 12, 30, 0, 0, time.UTC) }

	if err := r.syncWaitStateForOpenIssues(context.Background()); err != nil {
		t.Fatalf("first sweep: %v", err)
	}
	writesAfterFirst := f.bodyUpdates[1]
	if writesAfterFirst != 1 {
		t.Fatalf("first sweep should write the body exactly once, got %d writes", writesAfterFirst)
	}
	if err := r.syncWaitStateForOpenIssues(context.Background()); err != nil {
		t.Fatalf("second sweep: %v", err)
	}
	if got := f.bodyUpdates[1]; got != writesAfterFirst {
		t.Errorf("second sweep must be a no-op, writes went from %d to %d", writesAfterFirst, got)
	}
}

// TestSyncWaitStateSweepStopsOnRateLimit: a rate-limit verdict from the forge
// stops the sweep early without failing the whole tick — the remaining issues
// are left for the next tick, mirroring the other per-tick passes.
func TestSyncWaitStateSweepStopsOnRateLimit(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open")
	f.add(2, "guettli", "open")
	f.issues[1].Body = "One.\n"
	f.issues[2].Body = "Two.\n"
	// Issue 1 (visited first — lowest number, no hint) hits a rate limit.
	f.updateBodyErr[1] = fmt.Errorf("forge says: rate limit exceeded, 429 too many requests")

	r := newRunner(t, f, stub(t, "true"))
	r.Now = func() time.Time { return time.Date(2026, 6, 26, 12, 30, 0, 0, time.UTC) }

	if err := r.syncWaitStateForOpenIssues(context.Background()); err != nil {
		t.Fatalf("a rate-limit verdict must not fail the tick, got: %v", err)
	}
	// The sweep stopped at issue 1, so issue 2 was never written.
	if strings.Contains(f.issues[2].Body, "<!-- agentloop:waitstate -->") {
		t.Errorf("issue 2 should not have been swept after the rate-limit stop, got:\n%s", f.issues[2].Body)
	}
}
