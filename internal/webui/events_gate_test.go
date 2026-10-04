package webui

import (
	"context"
	"testing"
	"time"
)

// The gate added in issue #1452: the event poller must not walk every issue of
// every loop when nobody is subscribed, because that sweep was 85% of the
// daemon's allocation. These drive pollOnce directly, so there is no racing
// against Run's unconditional first sweep.

func newGatePoller(t *testing.T) (*Server, *Poller, time.Time) {
	t.Helper()
	s, _ := newTestServer(t)
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	return s, &Poller{Data: s.cfg.Data, Broker: s.broker, Now: func() time.Time { return now }}, now
}

func TestPollerSkipsSweepWithNoSubscribers(t *testing.T) {
	s, p, now := newGatePoller(t)
	writeAPITestIssue(t, s.cfg.Data.DataDir, "demo", 7, "plan", now)

	p.pollOnce()
	if !p.snapshotsStale {
		t.Error("a skipped sweep must mark the snapshots stale so the next one catches up")
	}
	if len(p.lastIssues) != 0 {
		t.Errorf("issue sweep ran with no subscriber: snapshot has %d entries", len(p.lastIssues))
	}
}

// TestPollerKeepsDashboardWarmWhileIdle pins the one exception: the dashboard
// snapshot backs the REST short-circuit (#908) and must never go cold (#1017),
// so it is refreshed on idleDashboardInterval even while idle.
func TestPollerKeepsDashboardWarmWhileIdle(t *testing.T) {
	_, p, now := newGatePoller(t)

	p.pollOnce()
	if p.LatestDashboard() == nil {
		t.Fatal("first idle sweep left the dashboard cache cold; issue #1017 regression")
	}

	// Within the interval it must not be refreshed again.
	p.dashboardMu.Lock()
	p.lastDashboard = nil
	p.dashboardMu.Unlock()
	p.pollOnce()
	if p.LatestDashboard() != nil {
		t.Error("dashboard refreshed twice inside idleDashboardInterval")
	}

	// Once the interval has elapsed it must be.
	p.Now = func() time.Time { return now.Add(idleDashboardInterval) }
	p.pollOnce()
	if p.LatestDashboard() == nil {
		t.Errorf("dashboard not refreshed after %s idle", idleDashboardInterval)
	}
}

// TestPollerCatchUpCoalescesInsteadOfDropping is the regression test for the
// data-loss bug an earlier version of this change had: the catch-up sweep used
// to suppress publishes outright, so a change landing between a client's REST
// fetch and that sweep was folded into the snapshot and never reported.
func TestPollerCatchUpCoalescesInsteadOfDropping(t *testing.T) {
	s, p, now := newGatePoller(t)

	p.pollOnce() // idle: snapshots go stale
	// Two issues change while nobody is listening.
	writeAPITestIssue(t, s.cfg.Data.DataDir, "demo", 7, "plan", now)
	writeAPITestIssue(t, s.cfg.Data.DataDir, "demo", 8, "plan", now)

	sub := s.broker.Subscribe()
	defer s.broker.Unsubscribe(sub)
	p.pollOnce() // catch-up sweep

	var issues, dashboards int
	deadline := time.After(400 * time.Millisecond)
collect:
	for {
		select {
		case ev := <-sub.C:
			switch ev.Name {
			case EventIssue:
				issues++
			case EventDashboard:
				dashboards++
			}
		case <-deadline:
			break collect
		}
	}
	// The change must be reported -- this is the bug.
	if issues == 0 {
		t.Error("catch-up sweep reported no issue event; a connected client would never learn of the change")
	}
	// ...but coalesced to one, not one per issue, which is the burst the
	// suppression was trying to avoid.
	if issues > 1 {
		t.Errorf("catch-up sweep published %d issue events; want 1 coalesced", issues)
	}
	// The dashboard is NOT coalesced: its cached copy may be up to
	// idleDashboardInterval stale and GetDashboard serves it with no age check.
	if dashboards == 0 {
		t.Error("catch-up sweep did not republish the dashboard; a stale first paint would persist")
	}
	if p.snapshotsStale {
		t.Error("snapshotsStale not cleared after catching up")
	}
}

// TestPollerPublishesNormallyAfterCatchUp: once caught up, sweeps are ordinary.
func TestPollerPublishesNormallyAfterCatchUp(t *testing.T) {
	s, p, now := newGatePoller(t)
	sub := s.broker.Subscribe()
	defer s.broker.Unsubscribe(sub)

	p.pollOnce() // not stale (fresh Poller), so an ordinary sweep
	drainSubscriber(sub)

	writeAPITestIssue(t, s.cfg.Data.DataDir, "demo", 8, "plan", now)
	p.pollOnce()
	deadline := time.After(time.Second)
	for {
		select {
		case ev := <-sub.C:
			if ev.Name == EventIssue {
				return
			}
		case <-deadline:
			t.Fatal("no issue event after a change with a subscriber connected")
		}
	}
}

// TestPollerActiveToIdleKeepsDashboardWarm covers the active -> idle edge: the
// idle timer is reset while active, so the first idle sweep always refreshes.
func TestPollerActiveToIdleKeepsDashboardWarm(t *testing.T) {
	s, p, _ := newGatePoller(t)
	sub := s.broker.Subscribe()
	p.pollOnce() // active
	if !p.idleDashboardAt.IsZero() {
		t.Error("idle timer should be cleared while a subscriber is connected")
	}
	s.broker.Unsubscribe(sub)

	p.dashboardMu.Lock()
	p.lastDashboard = nil
	p.dashboardMu.Unlock()
	p.pollOnce() // first idle sweep
	if p.LatestDashboard() == nil {
		t.Error("first sweep after going idle did not refresh the dashboard")
	}
}

// TestRunCatchesUpForALateSubscriber covers Run's own wiring, which the
// pollOnce-level tests cannot: that snapshotsStale starts false (so a
// subscriber in the first interval is not made to pay a catch-up sweep) and
// that Run keeps calling pollOnce so a later subscriber still gets events.
func TestRunCatchesUpForALateSubscriber(t *testing.T) {
	s, _ := newTestServer(t)
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	p := &Poller{
		Data:     s.cfg.Data,
		Broker:   s.broker,
		Now:      func() time.Time { return now },
		Interval: 10 * time.Millisecond,
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go p.Run(ctx)

	// Subscribe late, then change state. Whatever sweep sequence Run runs, the
	// change must reach the subscriber.
	time.Sleep(120 * time.Millisecond)
	sub := s.broker.Subscribe()
	defer s.broker.Unsubscribe(sub)
	writeAPITestIssue(t, s.cfg.Data.DataDir, "demo", 9, "plan", now)

	deadline := time.After(3 * time.Second)
	for {
		select {
		case ev := <-sub.C:
			if ev.Name == EventIssue {
				return
			}
		case <-deadline:
			t.Fatal("Run never delivered an issue event to a late subscriber")
		}
	}
}
