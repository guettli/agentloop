package webui

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/guettli/agentloop/internal/webui/apiv1"
)

// goroutineWait bounds how long these tests wait for a goroutine to do
// something it should already be doing: deliver a published event, or return
// from Run after its context was cancelled.
//
// It is deliberately far longer than the work needs — a tick here scans a
// temp dir and takes microseconds, and Poller.Run re-checks ctx.Done() before
// every tick so it exits after at most one in-flight one. What the bound has
// to survive is scheduling, not work: the whole suite runs as one `go test
// ./...` in a single CI container, where a runnable goroutine can go
// unscheduled for seconds. TestPollerRunRespectsContextCancel flaked in CI on
// exactly that with a 1s bound while passing 15/15 locally.
//
// A generous bound costs nothing when the test passes — the channel fires as
// soon as the goroutine runs — and only delays a genuine regression, which
// the suite's own timeout still catches.
//
// Deliberately NOT used for the two negative assertions in this file ("no
// event should arrive"), where a longer wait would just make the suite slower.
const goroutineWait = 30 * time.Second

// TestBrokerPublishFanOut proves that one Publish reaches every live
// subscriber, and that the published JSON survives the round-trip unchanged.
func TestBrokerPublishFanOut(t *testing.T) {
	b := NewBroker()
	a := b.Subscribe()
	bb := b.Subscribe()
	defer b.Unsubscribe(a)
	defer b.Unsubscribe(bb)

	payload := apiv1.GlobalLockView{Held: true, Live: true, Pid: 42, Match: "x"}
	if err := b.Publish(EventLock, payload); err != nil {
		t.Fatal(err)
	}

	for _, s := range []*Subscriber{a, bb} {
		select {
		case ev := <-s.C:
			if ev.Name != EventLock {
				t.Errorf("event name = %q, want %q", ev.Name, EventLock)
			}
			var got apiv1.GlobalLockView
			if err := json.Unmarshal(ev.Data, &got); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			if got != payload {
				t.Errorf("payload mismatch: got %+v, want %+v", got, payload)
			}
			if ev.ID == "" {
				t.Errorf("ID empty; want monotonically increasing string")
			}
		case <-time.After(goroutineWait):
			t.Fatal("subscriber did not receive event in time")
		}
	}
}

// TestBrokerUnsubscribe proves that an Unsubscribe call disconnects the
// subscriber so further publishes do not queue onto it.
func TestBrokerUnsubscribe(t *testing.T) {
	b := NewBroker()
	s := b.Subscribe()
	if got := b.Subscribers(); got != 1 {
		t.Fatalf("Subscribers()=%d, want 1", got)
	}
	b.Unsubscribe(s)
	if got := b.Subscribers(); got != 0 {
		t.Fatalf("Subscribers() after Unsubscribe = %d, want 0", got)
	}
	// A publish after Unsubscribe must not panic and must not deliver to the
	// stale subscriber.
	if err := b.Publish(EventLock, apiv1.GlobalLockView{}); err != nil {
		t.Fatal(err)
	}
	select {
	case ev, ok := <-s.C:
		if ok {
			t.Errorf("stale subscriber received event after Unsubscribe: %+v", ev)
		}
	default:
		// expected
	}
}

// TestBrokerPublishNonBlocking proves that a stalled subscriber (full buffer)
// does not block the publisher and does not stall other subscribers.
func TestBrokerPublishNonBlocking(t *testing.T) {
	b := NewBroker()
	slow := b.Subscribe()
	fast := b.Subscribe()
	defer b.Unsubscribe(slow)
	defer b.Unsubscribe(fast)
	// Fill `slow`'s buffer.
	for range sseSubscriberBuffer {
		if err := b.Publish(EventLock, apiv1.GlobalLockView{}); err != nil {
			t.Fatal(err)
		}
	}
	// One more publish: must NOT block, even though slow's buffer is full.
	done := make(chan struct{})
	go func() {
		_ = b.Publish(EventLock, apiv1.GlobalLockView{Held: true})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(goroutineWait):
		t.Fatal("Publish blocked on a full subscriber buffer")
	}
	// Drain fast — it should have received every publish (its buffer is the
	// same size but it has not been drained yet so it dropped the last one).
	// The key is that publishing did not stall: fast may legitimately have
	// dropped one event, which is exactly the documented behaviour.
	gotFast := 0
drain:
	for {
		select {
		case <-fast.C:
			gotFast++
		default:
			break drain
		}
	}
	if gotFast == 0 {
		t.Errorf("fast subscriber received zero events; expected near %d", sseSubscriberBuffer)
	}
}

// TestGetEventsServesSSEStream walks the whole stack: subscribe to
// /api/v1/events, publish an event via the broker, read it off the wire and
// assert the SSE framing matches the spec.
func TestGetEventsServesSSEStream(t *testing.T) {
	s, _ := newTestServer(t)
	sess, err := s.cfg.Store.NewSession("alice", time.Hour, s.now())
	if err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(s)
	defer srv.Close()

	req, err := http.NewRequest(http.MethodGet, srv.URL+"/api/v1/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.AddCookie(&http.Cookie{Name: SessionCookie, Value: sess.Token})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req = req.WithContext(ctx)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d, want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("Content-Type %q, want text/event-stream", ct)
	}

	// Read until we've seen the ": connected" line — proves the handler
	// flushed the headers and is now sitting on the select.
	br := bufio.NewReader(resp.Body)
	if line, err := br.ReadString('\n'); err != nil || !strings.HasPrefix(line, ":") {
		t.Fatalf("initial comment line: %q (err=%v)", line, err)
	}

	// Wait until the subscriber registers before publishing — Subscribe runs
	// inside the handler goroutine, which may not have reached its Subscribe
	// call yet.
	waitForSubscribers(t, s.broker, 1)

	want := apiv1.GlobalLockView{Held: true, Live: true, Pid: 7, Match: "abc"}
	if err := s.broker.Publish(EventLock, want); err != nil {
		t.Fatal(err)
	}

	// Read one event block: id / event / data lines, then a blank line.
	id, name, data := readSSEEvent(t, br)
	if id == "" || name != string(EventLock) {
		t.Fatalf("event header mismatch: id=%q event=%q", id, name)
	}
	var got apiv1.GlobalLockView
	if err := json.Unmarshal([]byte(data), &got); err != nil {
		t.Fatalf("decode SSE data: %v — raw=%q", err, data)
	}
	if got != want {
		t.Errorf("payload: got %+v, want %+v", got, want)
	}

	// Cancel the request — the handler should exit cleanly, releasing its
	// subscriber slot from the broker.
	cancel()
	waitForSubscribers(t, s.broker, 0)
}

// TestGetEventsRequiresAuth proves the SSE endpoint is gated by the same
// session-cookie / Bearer rules as the rest of /api/v1.
func TestGetEventsRequiresAuth(t *testing.T) {
	s, _ := newTestServer(t)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/events", nil)
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("status %d, want 401 — body=%s", w.Code, w.Body.String())
	}
	if ct := w.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Errorf("Content-Type %q, want application/json", ct)
	}
}

// TestGetEventsCancelDoesNotLeak proves that cancelling the request context
// releases the broker subscription — and the handler goroutine — promptly.
// This is the "stream closes cleanly on context cancel; no goroutine leak"
// requirement from #259.
func TestGetEventsCancelDoesNotLeak(t *testing.T) {
	s, _ := newTestServer(t)
	sess, err := s.cfg.Store.NewSession("alice", time.Hour, s.now())
	if err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(s)
	defer srv.Close()

	baseGoroutines := runtime.NumGoroutine()

	// Spin up several SSE clients, then cancel them all.
	const n = 8
	var wg sync.WaitGroup
	cancels := make([]context.CancelFunc, n)
	for i := range n {
		ctx, cancel := context.WithCancel(context.Background())
		cancels[i] = cancel
		wg.Add(1)
		go func() {
			defer wg.Done()
			req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/api/v1/events", nil)
			req.AddCookie(&http.Cookie{Name: SessionCookie, Value: sess.Token})
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				return
			}
			// Read at least one byte to confirm the stream is established
			// before the test cancels.
			_, _ = io.ReadAll(io.LimitReader(resp.Body, 1))
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
		}()
	}
	waitForSubscribers(t, s.broker, n)

	for _, c := range cancels {
		c()
	}
	wg.Wait()
	waitForSubscribers(t, s.broker, 0)

	// Headroom: net/http server goroutines may briefly outlive the request,
	// so allow a small slack and a couple of retries before concluding leak.
	deadline := time.Now().Add(goroutineWait)
	for time.Now().Before(deadline) {
		if runtime.NumGoroutine()-baseGoroutines < 8 {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Errorf("goroutine leak suspected: started=%d, now=%d", baseGoroutines, runtime.NumGoroutine())
}

// TestPollerEmitsRunEventOnStateTransition is the headline acceptance test
// from #259: when a run transitions state on disk, a subscribed client
// receives an event without re-polling.
func TestPollerEmitsRunEventOnStateTransition(t *testing.T) {
	s, _ := newTestServer(t)
	sub := s.broker.Subscribe()
	defer s.broker.Unsubscribe(sub)

	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	p := &Poller{Data: s.cfg.Data, Broker: s.broker, Now: func() time.Time { return now }}
	// Establish a baseline snapshot so the first state we write counts as a
	// transition (rather than the initial-population event).
	p.tick()
	drainSubscriber(sub)

	// Seed one issue with a single run and re-tick.
	writeAPITestIssue(t, s.cfg.Data.DataDir, "demo", 42, "plan", now)
	p.tick()

	// Read events until we see one of kind EventRun whose payload names the
	// issue we just seeded. The same tick also emits dashboard + issue events,
	// so the run event may not be first.
	deadline := time.After(goroutineWait)
	for {
		select {
		case ev := <-sub.C:
			if ev.Name != EventRun {
				continue
			}
			var rv apiv1.RunView
			if err := json.Unmarshal(ev.Data, &rv); err != nil {
				t.Fatalf("decode run event: %v", err)
			}
			if rv.LoopName != "demo" || rv.IssueNum != 42 {
				t.Errorf("run event mismatch: %+v", rv)
			}
			return
		case <-deadline:
			t.Fatal("did not receive a run event after seeding a fresh run")
		}
	}
}

// TestPollerDashboardCarriesRecentIssues proves the cross-loop "last issues"
// strip (issue #755) rides on the existing `dashboard` SSE event: a fresh
// run bumps the affected issue to the top of `recentIssues` on the next
// tick, without any dedicated event type.
func TestPollerDashboardCarriesRecentIssues(t *testing.T) {
	s, _ := newTestServer(t)
	sub := s.broker.Subscribe()
	defer s.broker.Unsubscribe(sub)

	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	p := &Poller{Data: s.cfg.Data, Broker: s.broker, Now: func() time.Time { return now }}
	// Establish baseline so the seeded run counts as a state change.
	p.tick()
	drainSubscriber(sub)

	writeAPITestIssue(t, s.cfg.Data.DataDir, "demo", 99, "plan", now)
	p.tick()

	deadline := time.After(goroutineWait)
	for {
		select {
		case ev := <-sub.C:
			if ev.Name != EventDashboard {
				continue
			}
			var dv apiv1.DashboardView
			if err := json.Unmarshal(ev.Data, &dv); err != nil {
				t.Fatalf("decode dashboard event: %v", err)
			}
			if len(dv.RecentIssues) == 0 {
				t.Fatalf("dashboard event carried no recentIssues: %+v", dv)
			}
			if dv.RecentIssues[0].Loop != "demo" || dv.RecentIssues[0].Number != 99 {
				t.Errorf("RecentIssues[0] = %+v, want #99 in loop demo",
					dv.RecentIssues[0])
			}
			// The "Waiting for you" payload (issue #1037) rides on the same
			// event; its sections and counts must serialize as arrays/object
			// (never null) so the SPA can index them without a nil guard.
			if dv.WaitingForYou.NeedSupervisor == nil || dv.WaitingForYou.PrsReady == nil ||
				dv.WaitingForYou.WaitingHuman == nil || dv.WaitingForYou.Counts == nil {
				t.Errorf("waitingForYou has a null section/counts: %+v", dv.WaitingForYou)
			}
			return
		case <-deadline:
			t.Fatal("did not receive a dashboard event with recentIssues after seeding a fresh run")
		}
	}
}

// TestPollerEmitsIssueEventOnTimelineChange proves the fingerprint added
// for issue #907 flips when only the on-disk timeline cache changes — the
// SPA's Issue detail page must refresh when a new timeline segment lands
// even though the IssueView bytes carry nothing timeline-related.
func TestPollerEmitsIssueEventOnTimelineChange(t *testing.T) {
	s, _ := newTestServer(t)
	sub := s.broker.Subscribe()
	defer s.broker.Unsubscribe(sub)

	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	p := &Poller{Data: s.cfg.Data, Broker: s.broker, Now: func() time.Time { return now }}

	// Seed one issue and settle the fingerprint so a subsequent tick only
	// fires on genuinely-new state.
	writeAPITestIssue(t, s.cfg.Data.DataDir, "demo", 42, "plan", now)
	p.tick()
	drainSubscriber(sub)
	// Second tick without any change on disk must not emit — the fingerprint
	// stays stable across a no-op tick even with the broadened inputs.
	p.tick()
	select {
	case ev := <-sub.C:
		t.Fatalf("unexpected event on no-op tick: %s %s", ev.Name, ev.Data)
	case <-time.After(100 * time.Millisecond):
	}

	// Write a timeline.json for the issue — the IssueView bytes stay
	// identical but the detail view now has content the SPA needs to
	// re-fetch (issue #907).
	metaDir := filepath.Join(s.cfg.Data.DataDir, "demo", "issues", "42.meta")
	timeline := []byte(`{"version":1,"segments":[{"from":"2026-06-01T12:00:00Z","to":"2026-06-01T12:05:00Z","durationSeconds":300,"reason":"waiting-for-agent","fromEvent":{"kind":"label","at":"2026-06-01T12:00:00Z","label":"loop/plan","runName":"","success":false},"toEvent":{"kind":"run-start","at":"2026-06-01T12:05:00Z","label":"","runName":"run-0","success":false}}]}`)
	if err := os.WriteFile(filepath.Join(metaDir, "timeline.json"), timeline, 0o644); err != nil {
		t.Fatal(err)
	}
	p.tick()

	deadline := time.After(goroutineWait)
	for {
		select {
		case ev := <-sub.C:
			if ev.Name != EventIssue {
				continue
			}
			var iv apiv1.IssueView
			if err := json.Unmarshal(ev.Data, &iv); err != nil {
				t.Fatalf("decode issue event: %v", err)
			}
			if iv.Number != 42 {
				t.Fatalf("issue event mismatch: %+v", iv)
			}
			return
		case <-deadline:
			t.Fatal("did not receive an issue event after writing timeline.json")
		}
	}
}

// TestPollerSuppressesDuplicates proves that two ticks against the same
// on-disk state emit at most one set of change events — the per-event change
// detection is what stops the broker from spamming clients every tick.
func TestPollerSuppressesDuplicates(t *testing.T) {
	s, _ := newTestServer(t)
	sub := s.broker.Subscribe()
	defer s.broker.Unsubscribe(sub)

	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	p := &Poller{Data: s.cfg.Data, Broker: s.broker, Now: func() time.Time { return now }}

	writeAPITestIssue(t, s.cfg.Data.DataDir, "demo", 7, "plan", now)
	p.tick()
	drainSubscriber(sub)

	// Second tick with no on-disk changes must not emit any event.
	p.tick()
	select {
	case ev := <-sub.C:
		t.Errorf("unexpected event on second tick (no state change): %s %s", ev.Name, ev.Data)
	case <-time.After(150 * time.Millisecond):
	}
}

// TestPollerLatestDashboard proves the cached snapshot accessor (issue #908):
// before any tick fires it returns nil, after a tick it returns the same
// bytes the broker just published, and the returned slice is a defensive
// copy so a caller cannot corrupt the next comparison.
func TestPollerLatestDashboard(t *testing.T) {
	s, _ := newTestServer(t)
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	p := &Poller{Data: s.cfg.Data, Broker: s.broker, Now: func() time.Time { return now }}

	if got := p.LatestDashboard(); got != nil {
		t.Fatalf("LatestDashboard before first tick = %s, want nil", got)
	}

	p.tick()
	first := p.LatestDashboard()
	if len(first) == 0 {
		t.Fatal("LatestDashboard after first tick is empty; want the DashboardView JSON")
	}
	var dv apiv1.DashboardView
	if err := json.Unmarshal(first, &dv); err != nil {
		t.Fatalf("cached bytes are not a DashboardView: %v", err)
	}

	// Mutating the returned slice must not affect the next call — the accessor
	// hands out a defensive copy so callers can hold it across ticks.
	first[0] = 'X'
	second := p.LatestDashboard()
	if string(second) == string(first) {
		t.Errorf("LatestDashboard returned the same buffer; want a defensive copy")
	}
}

// TestWarmDashboardPopulatesCacheBeforeServing proves the cold-start fix
// (issue #1017): WarmDashboard installs a Poller and runs one synchronous
// dashboard tick, so the very first GetDashboard request is served from the
// cache instead of paying a live scan. Without warming, latestDashboardJSON
// returns nil until the background Poller's first tick lands.
func TestWarmDashboardPopulatesCacheBeforeServing(t *testing.T) {
	s, _ := newTestServer(t)
	writeAPITestIssue(t, s.cfg.Data.DataDir, "demo", 42, "plan",
		time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC))

	// Before warming, no Poller is installed, so the cache is empty and a
	// request would fall through to a live compute.
	if got := s.latestDashboardJSON(); got != nil {
		t.Fatalf("latestDashboardJSON before WarmDashboard = %s, want nil", got)
	}

	s.WarmDashboard()

	cached := s.latestDashboardJSON()
	if len(cached) == 0 {
		t.Fatal("latestDashboardJSON after WarmDashboard is empty; want the cached DashboardView")
	}
	var dv apiv1.DashboardView
	if err := json.Unmarshal(cached, &dv); err != nil {
		t.Fatalf("warmed cache is not a DashboardView: %v", err)
	}
	if _, ok := dv.PerLoop["demo"]; !ok {
		t.Errorf("warmed dashboard missing PerLoop[demo]: %+v", dv)
	}
}

// TestRunEventPollerReusesWarmedPoller proves RunEventPoller does not discard
// the snapshot WarmDashboard produced: it adopts the already-installed Poller
// rather than constructing a fresh one, so the cache stays populated across
// the hand-off from warm-up to the background tick loop (issue #1017).
func TestRunEventPollerReusesWarmedPoller(t *testing.T) {
	s, _ := newTestServer(t)
	writeAPITestIssue(t, s.cfg.Data.DataDir, "demo", 7, "plan",
		time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC))

	s.WarmDashboard()
	s.pollerMu.Lock()
	warmed := s.poller
	s.pollerMu.Unlock()
	if warmed == nil {
		t.Fatal("WarmDashboard did not install a Poller")
	}

	ctx, cancel := context.WithCancel(context.Background())
	started := make(chan struct{})
	done := make(chan struct{})
	go func() {
		close(started)
		s.RunEventPoller(ctx)
		close(done)
	}()
	<-started

	// The running Poller must be the very instance WarmDashboard installed,
	// otherwise the warm snapshot was thrown away.
	deadline := time.Now().Add(time.Second)
	for {
		s.pollerMu.Lock()
		running := s.poller
		s.pollerMu.Unlock()
		if running == warmed {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("RunEventPoller installed a different Poller (%p) than the warmed one (%p)", running, warmed)
		}
		time.Sleep(5 * time.Millisecond)
	}

	// The cache remains populated the whole time.
	if got := s.latestDashboardJSON(); len(got) == 0 {
		t.Fatal("dashboard cache emptied after RunEventPoller adopted the warmed Poller")
	}

	cancel()
	select {
	case <-done:
	case <-time.After(goroutineWait):
		t.Fatal("RunEventPoller did not exit on context cancel")
	}
}

// TestLatestDashboardConcurrentWithTicks guards the lock-granularity property
// from issue #1017: a cached dashboard read (latestDashboardJSON → pollerMu →
// LatestDashboard → dashboardMu) must never block on the disk scan a tick
// runs. tickDashboard holds dashboardMu only around the byte-swap, never
// around Summaries/RecentIssues, so hammering the reader while the background
// Poller ticks stays contention-free. Run under -race, this also proves the
// two goroutines share lastDashboard safely.
func TestLatestDashboardConcurrentWithTicks(t *testing.T) {
	s, _ := newTestServer(t)
	for i := 1; i <= 5; i++ {
		writeAPITestIssue(t, s.cfg.Data.DataDir, "demo", i, "plan",
			time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC))
	}
	s.WarmDashboard()

	ctx, cancel := context.WithCancel(context.Background())
	pollerDone := make(chan struct{})
	go func() {
		s.pollerMu.Lock()
		p := s.poller
		s.pollerMu.Unlock()
		p.Interval = time.Millisecond
		s.RunEventPoller(ctx)
		close(pollerDone)
	}()

	// Hammer the cached read while the Poller ticks. Every read must return a
	// non-empty snapshot promptly; a read that blocked on the tick's scan
	// would stall this loop well past the deadline.
	deadline := time.Now().Add(200 * time.Millisecond)
	reads := 0
	for time.Now().Before(deadline) {
		if got := s.latestDashboardJSON(); len(got) == 0 {
			t.Fatal("latestDashboardJSON returned empty while ticks were running")
		}
		reads++
	}
	if reads == 0 {
		t.Fatal("no reads completed; the cached accessor blocked on the tick")
	}

	cancel()
	select {
	case <-pollerDone:
	case <-time.After(goroutineWait):
		t.Fatal("RunEventPoller did not exit on context cancel")
	}
}

// TestPollerRunRespectsContextCancel proves the Poller goroutine exits when
// its context is cancelled — the daemon relies on this for shutdown.
func TestPollerRunRespectsContextCancel(t *testing.T) {
	s, _ := newTestServer(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		(&Poller{
			Data:     s.cfg.Data,
			Broker:   s.broker,
			Now:      s.now,
			Interval: 10 * time.Millisecond,
		}).Run(ctx)
		close(done)
	}()
	// Give the Poller a moment to settle into its select.
	time.Sleep(30 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(goroutineWait):
		t.Fatal("Poller.Run did not exit on context cancel")
	}
}

// waitForSubscribers blocks until the broker reports the expected count or
// the test deadline elapses. Used to defeat the inherent race between an HTTP
// client returning and the server-side handler reaching its Subscribe call.
func waitForSubscribers(t *testing.T, b *Broker, want int) {
	t.Helper()
	deadline := time.Now().Add(goroutineWait)
	for time.Now().Before(deadline) {
		if b.Subscribers() == want {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("Subscribers()=%d, want %d", b.Subscribers(), want)
}

// readSSEEvent parses one event block (id / event / data, terminated by a
// blank line) from a text/event-stream reader. Comments and unknown fields
// are skipped, which is exactly what an EventSource implementation does.
func readSSEEvent(t *testing.T, br *bufio.Reader) (id, name, data string) {
	t.Helper()
	deadline := time.Now().Add(goroutineWait)
	for {
		if time.Now().After(deadline) {
			t.Fatal("timed out reading SSE event")
		}
		line, err := br.ReadString('\n')
		if err != nil {
			t.Fatalf("read SSE: %v", err)
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			if name != "" || data != "" || id != "" {
				return
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		switch {
		case strings.HasPrefix(line, "id: "):
			id = strings.TrimPrefix(line, "id: ")
		case strings.HasPrefix(line, "event: "):
			name = strings.TrimPrefix(line, "event: ")
		case strings.HasPrefix(line, "data: "):
			if data != "" {
				data += "\n"
			}
			data += strings.TrimPrefix(line, "data: ")
		}
	}
}

// drainSubscriber empties whatever events the subscriber has already
// buffered. Used between Poller ticks to isolate the events from one tick.
func drainSubscriber(s *Subscriber) {
	for {
		select {
		case <-s.C:
		default:
			return
		}
	}
}
