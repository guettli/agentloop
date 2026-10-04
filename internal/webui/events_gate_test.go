package webui

import (
	"testing"
	"time"
)

// The gate added in issue #1452: the event poller must not walk every issue of
// every loop when nobody is subscribed, because that sweep was 85% of the
// daemon's allocation. These drive pollOnce directly rather than through Run,
// so there is no racing against Run's unconditional first sweep.

func newGatePoller(t *testing.T) (*Server, *Poller, time.Time) {
	t.Helper()
	s, _ := newTestServer(t)
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	return s, &Poller{Data: s.cfg.Data, Broker: s.broker, Now: func() time.Time { return now }}, now
}

// TestPollerSkipsSweepWithNoSubscribers is the point of the change: no
// subscriber, no issue sweep.
func TestPollerSkipsSweepWithNoSubscribers(t *testing.T) {
	s, p, now := newGatePoller(t)
	writeAPITestIssue(t, s.cfg.Data.DataDir, "demo", 7, "plan", now)

	if nowIdle := p.pollOnce(false); !nowIdle {
		t.Fatal("pollOnce should report idle when nothing is subscribed")
	}
	if len(p.lastIssues) != 0 {
		t.Errorf("issue sweep ran with no subscriber: snapshot has %d entries", len(p.lastIssues))
	}
}

// TestPollerRefreshesDashboardWhileIdleAtReducedCadence pins the one exception:
// the dashboard snapshot backs the REST short-circuit (#908) and must not go
// cold (#1017), so it refreshes every idleDashboardEvery-th skipped sweep.
func TestPollerRefreshesDashboardWhileIdleAtReducedCadence(t *testing.T) {
	_, p, _ := newGatePoller(t)

	// First idle sweep refreshes it, so GetDashboard always has something.
	p.pollOnce(false)
	if p.LatestDashboard() == nil {
		t.Fatal("first idle sweep left the dashboard cache cold; issue #1017 regression")
	}

	// The next idleDashboardEvery-1 sweeps must not touch it. Detected by
	// clearing the cache and checking it stays clear.
	p.dashboardMu.Lock()
	p.lastDashboard = nil
	p.dashboardMu.Unlock()
	for i := 1; i < idleDashboardEvery; i++ {
		p.pollOnce(true)
		if p.LatestDashboard() != nil {
			t.Fatalf("dashboard refreshed on idle sweep %d; want only every %d", i, idleDashboardEvery)
		}
	}
	// ...and the idleDashboardEvery-th does.
	p.pollOnce(true)
	if p.LatestDashboard() == nil {
		t.Errorf("dashboard was not refreshed after %d idle sweeps", idleDashboardEvery)
	}
}

// TestPollerPrimesSilentlyWhenSubscriberArrives: state that changed while
// nobody was listening must be folded into the snapshot without emitting an
// event per issue, since the client refetches over REST on connect anyway.
func TestPollerPrimesSilentlyWhenSubscriberArrives(t *testing.T) {
	s, p, now := newGatePoller(t)

	// Idle, and an issue appears.
	p.pollOnce(false)
	writeAPITestIssue(t, s.cfg.Data.DataDir, "demo", 7, "plan", now)

	sub := s.broker.Subscribe()
	defer s.broker.Unsubscribe(sub)

	if nowIdle := p.pollOnce(true); nowIdle {
		t.Fatal("pollOnce should not report idle once a subscriber is connected")
	}
	select {
	case ev := <-sub.C:
		t.Fatalf("priming sweep published %s: %s", ev.Name, ev.Data)
	case <-time.After(150 * time.Millisecond):
	}
	if _, ok := p.lastIssues["demo/7"]; !ok {
		t.Fatal("priming sweep did not record the issue, so the burst would just move to the next sweep")
	}
	if p.idleDashboardTicks != 0 {
		t.Errorf("idle counter not reset on resume: %d", p.idleDashboardTicks)
	}
}

// TestPollerPublishesAfterPriming: once primed, real changes flow again.
func TestPollerPublishesAfterPriming(t *testing.T) {
	s, p, now := newGatePoller(t)
	sub := s.broker.Subscribe()
	defer s.broker.Unsubscribe(sub)

	p.pollOnce(true) // priming sweep
	drainSubscriber(sub)

	writeAPITestIssue(t, s.cfg.Data.DataDir, "demo", 8, "plan", now)
	if nowIdle := p.pollOnce(false); nowIdle {
		t.Fatal("unexpected idle report with a subscriber connected")
	}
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
