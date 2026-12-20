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

// latestDash reads the cached dashboard the way the HTTP handler does: at the
// poller's own clock and bounded by maxDashboardAge. Tests used to call
// LatestDashboard(), which had no age bound.
func latestDash(p *Poller) []byte {
	now := time.Now()
	if p.Now != nil {
		now = p.Now()
	}
	return p.LatestDashboardFresh(now, maxDashboardAge)
}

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

// TestPollerDoesNotWarmTheDashboardNobodyAsksFor is the #1469 regression test.
// The idle keep-warm used to run unconditionally, which #1465 measured in
// production at 160 MB allocated and 1.62s of CPU per sweep, once a minute,
// forever, with nobody connected -- roughly a third of the daemon's entire
// allocation at rest, spent keeping one REST endpoint warm for a request nobody
// was making. An open SPA tab holds an SSE subscription, so reaching the idle
// branch at all means no browser is watching.
func TestPollerDoesNotWarmTheDashboardNobodyAsksFor(t *testing.T) {
	_, p, now := newGatePoller(t)

	p.pollOnce()
	if latestDash(p) != nil {
		t.Error("idle sweep refreshed the dashboard with no REST request to serve")
	}
	// Still nothing after the interval has elapsed: time passing is not demand.
	p.Now = func() time.Time { return now.Add(10 * idleDashboardInterval) }
	p.pollOnce()
	if latestDash(p) != nil {
		t.Error("idle sweep refreshed the dashboard on a timer alone")
	}
}

// TestPollerKeepsDashboardWarmWhileRequested pins what the keep-warm is
// actually for: something polling GET /api/v1/dashboard without an SSE stream
// (a script, or a page mid-load) still gets byte-copy responses (#908).
func TestPollerKeepsDashboardWarmWhileRequested(t *testing.T) {
	_, p, now := newGatePoller(t)

	p.NoteDashboardRequest(now)
	p.pollOnce()
	if latestDash(p) == nil {
		t.Fatal("a requested dashboard was not warmed while idle")
	}

	// Within the interval it must not be refreshed again.
	p.dashboardMu.Lock()
	p.lastDashboard = nil
	p.dashboardMu.Unlock()
	p.pollOnce()
	if latestDash(p) != nil {
		t.Error("dashboard refreshed twice inside idleDashboardInterval")
	}

	// Once the interval has elapsed, and while still inside the demand window,
	// it must be.
	later := now.Add(idleDashboardInterval)
	p.Now = func() time.Time { return later }
	p.NoteDashboardRequest(later)
	p.pollOnce()
	if latestDash(p) == nil {
		t.Errorf("dashboard not refreshed after %s idle while still being requested", idleDashboardInterval)
	}

	// Once demand stops, so does the refreshing.
	p.dashboardMu.Lock()
	p.lastDashboard = nil
	p.dashboardMu.Unlock()
	cold := later.Add(dashboardWarmWindow + time.Second)
	p.Now = func() time.Time { return cold }
	p.pollOnce()
	if latestDash(p) != nil {
		t.Errorf("dashboard still being refreshed %s after the last request", dashboardWarmWindow)
	}
}

// TestStaleDashboardIsNotServed is the correctness half of #1469, and the reason
// it is safe to stop refreshing. GetDashboard served the cached snapshot with no
// age check at all, which was only sound because the keep-warm rewrote it every
// minute. The age check is what replaced that guarantee.
func TestStaleDashboardIsNotServed(t *testing.T) {
	_, p, now := newGatePoller(t)

	p.NoteDashboardRequest(now)
	p.pollOnce()
	if latestDash(p) == nil {
		t.Fatal("setup: expected a warmed snapshot")
	}
	// Inside the bound it is still served.
	p.Now = func() time.Time { return now.Add(maxDashboardAge - time.Second) }
	if latestDash(p) == nil {
		t.Error("a snapshot inside maxDashboardAge was withheld")
	}
	// Past it, the handler must fall through to a live compute (nil).
	p.Now = func() time.Time { return now.Add(maxDashboardAge + time.Second) }
	if got := latestDash(p); got != nil {
		t.Errorf("served a snapshot older than maxDashboardAge (%s); GetDashboard has no age check of its own", maxDashboardAge)
	}
	// A clock that moved backwards must not read as fresh either.
	p.Now = func() time.Time { return now.Add(-time.Hour) }
	if got := latestDash(p); got != nil {
		t.Error("served a snapshot with a negative age")
	}
}

// TestUnchangedDashboardStaysFresh: tickDashboard only replaces the bytes when
// they differ, but an unchanged snapshot has still just been confirmed against
// disk. If the timestamp were only stamped on change, a quiet fleet -- where
// nothing changes for hours -- would expire a perfectly current snapshot and
// recompute it on every request.
func TestUnchangedDashboardStaysFresh(t *testing.T) {
	_, p, now := newGatePoller(t)

	p.NoteDashboardRequest(now)
	p.pollOnce()
	first := latestDash(p)
	if first == nil {
		t.Fatal("setup: expected a warmed snapshot")
	}

	// Re-tick well past the age bound with nothing changed on disk.
	later := now.Add(10 * maxDashboardAge)
	p.Now = func() time.Time { return later }
	p.NoteDashboardRequest(later)
	p.tickDashboard(later)

	got := latestDash(p)
	if got == nil {
		t.Fatal("an unchanged snapshot expired despite having just been verified")
	}
	if string(got) != string(first) {
		t.Errorf("snapshot bytes changed unexpectedly:\n got %s\nwant %s", got, first)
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

// TestPollerActiveToIdleKeepsTheSnapshotItAlreadyHas covers the active -> idle
// edge. Going idle must not invalidate the snapshot the last active sweep
// produced -- it was at most one poll interval old -- but it must not trigger a
// fresh sweep either, since nothing has asked for one.
//
// This replaces an assertion that the first idle sweep ALWAYS refreshes. That
// was true of the old unconditional keep-warm, but it was a mechanism
// assertion: the snapshot a subscriber's last sweep left behind is already
// fresh, so re-deriving it immediately bought nothing (issue #1469).
func TestPollerActiveToIdleKeepsTheSnapshotItAlreadyHas(t *testing.T) {
	s, p, now := newGatePoller(t)
	sub := s.broker.Subscribe()
	p.pollOnce() // active
	if !p.idleDashboardAt.IsZero() {
		t.Error("idle timer should be cleared while a subscriber is connected")
	}
	active := latestDash(p)
	if active == nil {
		t.Fatal("an active sweep must populate the dashboard snapshot")
	}
	s.broker.Unsubscribe(sub)

	p.pollOnce() // first idle sweep
	got := latestDash(p)
	if got == nil {
		t.Error("going idle discarded a snapshot that was still fresh")
	}
	if string(got) != string(active) {
		t.Error("the first idle sweep re-derived a snapshot that was already fresh")
	}

	// And it ages out rather than being refreshed forever.
	p.Now = func() time.Time { return now.Add(maxDashboardAge + time.Second) }
	p.pollOnce()
	if latestDash(p) != nil {
		t.Error("an unrequested snapshot was kept warm past maxDashboardAge")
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
