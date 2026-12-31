package webui

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/guettli/agentloop/internal/metrics"
	"github.com/guettli/agentloop/internal/webui/apiv1"
)

// DefaultEventPollInterval is the cadence of the interval-tick fallback the
// broker's Poller runs at when no on-state-change hooks are wired. Picked low
// enough that the SPA feels responsive (replaces the 15s dashboard polling
// from #138) while keeping the per-tick stat-read budget modest.
const DefaultEventPollInterval = 5 * time.Second

// idleDashboardInterval is how often the dashboard snapshot is refreshed while
// no subscriber is connected AND something is still asking for it over REST.
// Expressed as a duration rather than a tick count so it states its own
// guarantee and survives anyone setting Poller.Interval.
//
// It used to refresh unconditionally while idle, which measured badly once
// #1465 made it visible: 160 MB allocated and 1.62s of CPU per sweep, once a
// minute, forever, with nobody connected -- about a third of the daemon's
// entire allocation at rest, spent keeping one REST endpoint warm for a request
// nobody was making. An open SPA tab holds an SSE subscription, so the idle
// branch by definition means no browser is watching.
//
// Now it is demand-driven: see dashboardWarmWindow.
const idleDashboardInterval = time.Minute

// dashboardWarmWindow is how long after a GET /api/v1/dashboard the snapshot is
// still worth refreshing while idle. It protects the one caller the keep-warm
// genuinely serves -- something polling the REST endpoint without an SSE
// stream, e.g. a script or a page mid-load -- while letting a truly idle daemon
// do nothing at all.
//
// Two intervals rather than one so a consumer polling at exactly
// idleDashboardInterval does not fall out of the window on jitter.
const dashboardWarmWindow = 2 * idleDashboardInterval

// maxDashboardAge bounds how stale a cached snapshot GetDashboard will serve.
// Past it the handler recomputes live instead (latestDashboardJSON returns
// nil), which is the same path a cache miss already took.
//
// This is what makes it safe to stop refreshing speculatively. The staleness
// guarantee is unchanged, only its mechanism: it used to hold because the
// snapshot was rewritten every idleDashboardInterval, and now it holds because
// the age is checked on read. idleDashboardInterval + DefaultEventPollInterval
// because a refresh can only land on a poll tick, so one poll interval of
// granularity was always part of the real bound.
const maxDashboardAge = idleDashboardInterval + DefaultEventPollInterval

// SSEKeepAliveInterval is the time between empty `:keepalive` comments
// written to an idle SSE stream. Picked under the default reverse-proxy idle
// timeout (~60s) so the connection survives long quiet stretches.
const SSEKeepAliveInterval = 25 * time.Second

// sseSubscriberBuffer is the per-client channel depth. Bursts that overflow
// this drop the oldest queued event for the slow client rather than block the
// publisher — one stuck subscriber never stalls the server or other clients.
const sseSubscriberBuffer = 16

// EventName is the SSE `event:` discriminator. Mirrors the
// apiv1.SSEEventEvent enum but kept as a plain string here so emitters do not
// have to import the generated package.
type EventName string

const (
	// EventDashboard carries an apiv1.DashboardView payload.
	EventDashboard EventName = "dashboard"
	// EventIssue carries an apiv1.IssueView payload.
	EventIssue EventName = "issue"
	// EventRun carries an apiv1.RunView payload.
	EventRun EventName = "run"
	// EventLock carries an apiv1.GlobalLockView payload.
	EventLock EventName = "lock"
	// EventFeedback carries an apiv1.FeedbackReceived payload — emitted the
	// instant a comment is posted through the UI so open tabs can show a
	// "picked up" badge without waiting for the next poll (issue #448).
	EventFeedback EventName = "feedback-received"
	// EventRateLimits carries an apiv1.RateLimitsView payload — emitted
	// whenever the daemon's set of active forge rate-limit cooldowns
	// changes so the SPA's global banner appears (and clears) within one
	// poll interval (issue #511).
	EventRateLimits EventName = "rate-limits"
	// EventChat carries an apiv1.ChatChanged payload — emitted whenever
	// the byte-fingerprint of an issue's chat thread changes so the SPA's
	// chat card re-fetches without waiting an interval (issue #851).
	EventChat EventName = "chat"
)

// Event is one broker-side SSE event ready to be framed onto the wire.
type Event struct {
	Name EventName
	ID   string
	Data []byte
}

// Broker fans one Event out to every live SSE subscriber.
//
// Publishes are non-blocking: a subscriber whose buffer is full silently
// drops the event so a slow client cannot stall publishers or starve other
// subscribers. The contract is "best effort", but note what actually recovers
// a drop: the Poller emits DELTAS, not full snapshots, so a dropped event is
// not re-sent by the next sweep -- that sweep sees an unchanged fingerprint
// and stays quiet. Convergence relies on the client refetching over REST (both
// page handlers are `() => refetch()`), on the next genuine change to the same
// view, or on the SPA's non-live fallback poll. Do not lean on this sentence
// to argue that suppressing a publish is safe; it is not (issue #1452).
type Broker struct {
	mu     sync.Mutex
	subs   map[*Subscriber]struct{}
	nextID atomic.Int64
}

// Subscriber is one connected SSE client's event channel. Subscribe / Unsubscribe
// own the lifecycle; the handler reads Events from C until the request context
// is cancelled.
type Subscriber struct {
	C chan Event
}

// NewBroker constructs an empty Broker.
func NewBroker() *Broker {
	return &Broker{subs: make(map[*Subscriber]struct{})}
}

// Subscribers returns the count of currently connected subscribers. This is
// the Poller's gate: pollOnce skips the whole sweep when it reports zero
// (issue #1452). It was previously described as being for "tests and
// (potentially) operator-facing metrics".
func (b *Broker) Subscribers() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.subs)
}

// Subscribe registers a new subscriber and returns its event channel.
func (b *Broker) Subscribe() *Subscriber {
	s := &Subscriber{C: make(chan Event, sseSubscriberBuffer)}
	b.mu.Lock()
	b.subs[s] = struct{}{}
	b.mu.Unlock()
	return s
}

// Unsubscribe removes the subscriber. Safe to call multiple times.
func (b *Broker) Unsubscribe(s *Subscriber) {
	b.mu.Lock()
	delete(b.subs, s)
	b.mu.Unlock()
}

// Publish JSON-encodes payload and fans the resulting event out to every
// subscriber. Returns the JSON marshal error if any; channel-send overflow is
// silently dropped per the broker's "slow clients never block" contract.
func (b *Broker) Publish(name EventName, payload any) error {
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	b.publishRaw(name, data)
	return nil
}

// publishRaw is the byte-level entry point — used by Publish (after a JSON
// marshal) and by the Poller (which has already marshalled so it can compare
// against the previous snapshot for change detection).
func (b *Broker) publishRaw(name EventName, data []byte) {
	id := strconv.FormatInt(b.nextID.Add(1), 10)
	ev := Event{Name: name, ID: id, Data: data}
	b.mu.Lock()
	defer b.mu.Unlock()
	for s := range b.subs {
		select {
		case s.C <- ev:
		default:
			// Drop: subscriber's buffer is full. The next full snapshot
			// (issued by the Poller within DefaultEventPollInterval)
			// reconciles whatever state this dropped event carried.
		}
	}
}

// Poller polls the data layer at a fixed interval and publishes events when
// the rendered view differs from the previous snapshot. This is the
// "interval-tick fallback" called out in #259 — the data layer can grow
// cheaper per-change hooks later (see internal/loop/notify.go) without
// requiring the SSE clients to change.
type Poller struct {
	Data     *Data
	Broker   *Broker
	Now      func() time.Time
	Interval time.Duration

	// Metrics, when non-nil, receives the sweep instruments. Nil-tolerant via
	// Poller.metrics(), so tests that build a Poller directly need not set it.
	Metrics *metrics.Registry

	// RateLimits, when non-nil, is polled alongside Data so the SPA's
	// global rate-limit banner appears (and clears) within one poll
	// interval of the daemon noting a 403 (issue #511).
	RateLimits RateLimitsSnapshotter

	// dashboardMu guards lastDashboard and its two timestamps against
	// concurrent access from the HTTP handler. tickDashboard is the only writer
	// of the bytes, but LatestDashboardFresh and NoteDashboardRequest are called
	// from arbitrary request goroutines, so every side must hold the lock.
	dashboardMu    sync.Mutex
	lastDashboard  []byte
	lastLock       []byte
	lastIssues     map[string][]byte
	lastRuns       map[string][]byte
	lastRateLimits []byte
	lastChats      map[string][]byte

	// coalescing, when non-nil, holds back the per-issue event names listed in
	// coalescedWhileCatchingUp and keeps only the last payload of each, which
	// pollOnce then emits once at the end of the sweep.
	//
	// It exists for the catch-up sweep that runs when a subscriber arrives
	// after an idle stretch. The snapshot maps are stale by then, so a normal
	// sweep would publish one event per issue that changed while nobody was
	// listening. An earlier version of this simply DROPPED those publishes,
	// which lost data: the window between a client's REST fetch and the
	// catch-up sweep is a permanent loss window, because the sweep folds the
	// change into the snapshot and no later sweep can report it (the snapshot
	// already matches disk). Coalescing keeps the burst at one event while
	// making "something changed" undroppable -- both page handlers ignore the
	// payload and just refetch, so one event is as good as four hundred.
	coalescing map[EventName][]byte

	// snapshotsStale is true when the snapshot maps may have drifted from disk
	// because sweeps were skipped, so the next sweep must coalesce rather than
	// emit per-issue events. A field rather than a Run local so the whole
	// state machine is drivable from a test.
	snapshotsStale bool

	// idleDashboardAt is when the dashboard snapshot was last refreshed during
	// an idle stretch, so it can be kept warm on a duration rather than a tick
	// count (see pollOnce).
	idleDashboardAt time.Time

	// lastDashboardAt is when lastDashboard was last confirmed to match disk --
	// updated on every tickDashboard, INCLUDING the no-change case, because an
	// unchanged snapshot is still freshly verified. Guarded by dashboardMu.
	lastDashboardAt time.Time

	// lastDashboardReq is when GET /api/v1/dashboard was last served, which is
	// what makes the idle keep-warm demand-driven. Guarded by dashboardMu
	// rather than its own lock: it is written once per request and read once per
	// poll, both already cheap lock acquisitions.
	lastDashboardReq time.Time
}

// coalescedWhileCatchingUp lists the events whose payload the SPA ignores --
// both handlers are `() => refetch()` -- so collapsing a sweep's worth of them
// into one costs nothing. Everything else (dashboard, lock, rate-limits, chat)
// carries a single self-contained payload per sweep, so there is no burst to
// avoid and suppressing them would only lose information: a stale dashboard
// first paint is corrected by republishing the current snapshot, and chat
// events are keyed per conversation.
var coalescedWhileCatchingUp = map[EventName]bool{
	EventIssue: true,
	EventRun:   true,
}

// publish routes a tick's event through the broker, or into the coalescing map
// when this sweep is catching up after an idle stretch.
func (p *Poller) publish(name EventName, data []byte) {
	if p.coalescing != nil && coalescedWhileCatchingUp[name] {
		p.coalescing[name] = data
		return
	}
	p.Broker.publishRaw(name, data)
}

// LatestDashboardFresh returns the JSON bytes of the most recent DashboardView
// the Poller published, or nil when there is none or it is older than maxAge.
// The returned slice is a copy so the caller may hold it while the next tick
// swaps in a new snapshot.
//
// Used by GetDashboard to short-circuit the initial page load into a byte copy
// (issue #908). nil means "recompute live", which is the path a cache miss on a
// freshly started server already took, so an expired snapshot costs correctness
// nothing -- it just stops being free.
//
// The age check is what replaced refreshing the snapshot every
// idleDashboardInterval whether or not anyone wanted it (issue #1469). Freshness
// is one poll interval while a subscriber is connected; at most maxAge
// otherwise. The catch-up sweep in pollOnce still republishes the dashboard
// rather than coalescing it, so a subscriber arriving after an idle stretch gets
// the corrected view over SSE as well.
func (p *Poller) LatestDashboardFresh(now time.Time, maxAge time.Duration) []byte {
	p.dashboardMu.Lock()
	defer p.dashboardMu.Unlock()
	if p.lastDashboard == nil {
		return nil
	}
	if age := now.Sub(p.lastDashboardAt); age < 0 || age > maxAge {
		return nil
	}
	cp := make([]byte, len(p.lastDashboard))
	copy(cp, p.lastDashboard)
	return cp
}

// NoteDashboardRequest records that GET /api/v1/dashboard was served, which is
// what keeps the snapshot warm while idle. Without a caller the idle refresh
// never runs, which is the point: an open SPA tab holds an SSE subscription and
// therefore never reaches the idle branch at all.
func (p *Poller) NoteDashboardRequest(now time.Time) {
	p.dashboardMu.Lock()
	p.lastDashboardReq = now
	p.dashboardMu.Unlock()
}

// dashboardWanted reports whether anything has asked for the dashboard over
// REST recently enough to justify refreshing the snapshot while no subscriber is
// connected.
func (p *Poller) dashboardWanted(now time.Time) bool {
	p.dashboardMu.Lock()
	defer p.dashboardMu.Unlock()
	return !p.lastDashboardReq.IsZero() && now.Sub(p.lastDashboardReq) <= dashboardWarmWindow
}

// RateLimitsSnapshotter is the read-only subset of *ratelimits.Tracker the
// Poller depends on; tests can fake it without depending on the package.
type RateLimitsSnapshotter interface {
	View(now time.Time) apiv1.RateLimitsView
}

// Run blocks until ctx is cancelled, polling the data layer every Interval
// (defaulting to DefaultEventPollInterval) and publishing any detected
// changes. The first tick fires immediately, which warms the snapshots (and so
// the REST dashboard cache) before the listener takes traffic; it is not a
// snapshot for a subscriber, since it runs at daemon startup long before one
// connects. A freshly-connected subscriber instead gets the catch-up sweep in
// pollOnce, which publishes the dashboard and one coalesced event per changed
// view.
func (p *Poller) Run(ctx context.Context) {
	interval := p.Interval
	if interval <= 0 {
		interval = DefaultEventPollInterval
	}
	if p.Now == nil {
		p.Now = time.Now
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	p.tick()
	// NOT seeded from Subscribers(): the sweep above just ran unconditionally,
	// so the snapshots are fresh and there is nothing for the next sweep to
	// catch up on. Seeding it true (as an earlier version did) made a
	// subscriber connecting in the daemon's first interval pay a catch-up
	// sweep for no reason.
	p.snapshotsStale = false
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			// select picks a ready case at random, so when ctx is
			// cancelled while a tick is also pending this branch can win
			// repeatedly and keep running full disk-scanning ticks instead
			// of shutting down — the smaller the interval, the more likely a
			// tick is always pending. Re-check ctx here so cancellation wins
			// deterministically and Run exits after at most one in-flight
			// tick.
			select {
			case <-ctx.Done():
				return
			default:
			}

			p.pollOnce()
		}
	}
}

// pollOnce performs one gated sweep and reports whether it found nobody
// listening, which the next call needs in order to prime.
//
// Split out of Run's loop so the gate can be driven directly: exercising it
// through Run means racing the goroutine's unconditional first sweep against
// the test's own setup, which is both flaky and a cross-goroutine read of the
// snapshot maps.
func (p *Poller) pollOnce() {
	// Nothing is listening: skip the sweep. This is where almost all of the
	// daemon's allocation went. A sweep walks every issue of every loop FOUR
	// times -- tickDashboard's three helpers (Summaries, RecentIssues,
	// WaitingForYou) each sweep every loop, plus tickIssuesAndRuns -- and ran
	// unconditionally every interval whether or not a browser was
	// connected -- 85% of total
	// allocation, measured on v0.0.591 at 2.38 GiB/min with the goroutine
	// count showing no subscribers (issue #1452). Safe to skip because the
	// tick functions have no effect beyond publishing and maintaining these
	// snapshots: verified that none of them writes, deletes or mutates state
	// anywhere else, and that the dashboard snapshot is the only Poller
	// snapshot served over REST.
	subs := p.Broker.Subscribers()
	// Recorded before the branch, so the gauge reflects reality whether or not
	// the sweep runs. Recording it only on the skip path would make it read
	// zero forever.
	p.Metrics.RecordSubscribers(subs)
	if subs == 0 {
		// That one exception: tickDashboard's snapshot backs the REST
		// GetDashboard short-circuit (issue #908), and WarmDashboard exists so
		// the first request after startup does not pay a live directory scan
		// (issue #1017).
		//
		// Refreshed only while something is actually asking for it. This used
		// to run on idleDashboardInterval unconditionally, which #1465 measured
		// at 160 MB and 1.62s per sweep -- about a third of the daemon's
		// allocation at rest, to keep one endpoint warm with nobody connected.
		// An expired snapshot is not a correctness problem: GetDashboard checks
		// the age (maxDashboardAge) and recomputes live instead, which is the
		// same path a cache miss already took.
		now := p.Now()
		if p.dashboardWanted(now) &&
			(p.idleDashboardAt.IsZero() || now.Sub(p.idleDashboardAt) >= idleDashboardInterval) {
			p.tickDashboard(now)
			p.idleDashboardAt = now
		}
		p.snapshotsStale = true
		// Makes the gate auditable from VictoriaMetrics instead of by eyeballing
		// a goroutine count, which is how its premise was checked in production
		// the first time (issue #1452).
		p.Metrics.RecordSweepSkipped()
		return
	}
	p.idleDashboardAt = time.Time{}
	if p.snapshotsStale {
		// Catching up after an idle stretch. Per-issue events are coalesced to
		// one apiece rather than dropped -- dropping them lost data, because a
		// change landing between a client's REST fetch and this sweep would be
		// folded into the snapshot with nothing emitted, and no later sweep
		// could report it. Everything else publishes normally: those payloads
		// are single and self-contained, and the dashboard in particular MUST
		// be republished here, since its cached copy may be up to
		// idleDashboardInterval stale and GetDashboard serves it without an
		// age check.
		p.coalescing = make(map[EventName][]byte, len(coalescedWhileCatchingUp))
		p.tick()
		pending := p.coalescing
		p.coalescing = nil
		// Emit in a fixed order rather than map order so the sequence a client
		// sees is deterministic.
		for _, name := range []EventName{EventIssue, EventRun} {
			if b, ok := pending[name]; ok {
				p.Broker.publishRaw(name, b)
			}
		}
		p.snapshotsStale = false
		return
	}
	p.tick()
}

// tick walks every loop and emits events for whichever views changed since
// the last call. Reads that fail (missing files, parse errors) are skipped so
// one broken loop does not block events for the rest. The per-key snapshot
// maps are lazy-initialised so a test that drives tick directly does not
// have to go through Run.
func (p *Poller) tick() {
	if p.lastIssues == nil {
		p.lastIssues = make(map[string][]byte)
	}
	if p.lastRuns == nil {
		p.lastRuns = make(map[string][]byte)
	}
	if p.lastChats == nil {
		p.lastChats = make(map[string][]byte)
	}
	now := p.Now()
	p.tickDashboard(now)
	p.tickLock()
	p.tickIssuesAndRuns(now)
	p.tickRateLimits(now)
	p.tickChats()
}

// tickChats emits a "chat" event whenever the on-disk fingerprint of an
// issue's chat thread changes. The payload carries only {loop, number} —
// the SPA re-fetches the thread via GET .../chat?since=<seq>, matching
// the existing "SSE is a cache-invalidation ping, REST is the truth"
// pattern. Issue #851.
func (p *Poller) tickChats() {
	loops, err := p.Data.Loops()
	if err != nil {
		return
	}
	for _, lv := range loops {
		issuesDir := filepath.Join(p.Data.DataDir, lv.Name, "issues")
		metas, err := p.Data.chatMetaEntries(issuesDir)
		if err != nil {
			continue
		}
		for _, m := range metas {
			key := fmt.Sprintf("%s/%d", lv.Name, m.number)
			fp, err := readChatFingerprint(m.metaDir)
			if err != nil {
				continue
			}
			if bytes.Equal(fp, p.lastChats[key]) {
				continue
			}
			p.lastChats[key] = fp
			payload, err := json.Marshal(apiv1.ChatChanged{Loop: lv.Name, Number: int32(m.number)})
			if err != nil {
				continue
			}
			p.publish(EventChat, payload)
		}
	}
}

// tickRateLimits emits a "rate-limits" event whenever the daemon's set of
// active forge rate-limit cooldowns changes its rendered JSON. Returning an
// empty `active` list when no loop is throttled (vs. silently swallowing
// the event) lets the SPA hide the banner the moment the last cooldown
// clears.
func (p *Poller) tickRateLimits(now time.Time) {
	if p.RateLimits == nil {
		return
	}
	v := p.RateLimits.View(now)
	if v.Active == nil {
		v.Active = []apiv1.RateLimitEntry{}
	}
	b, err := json.Marshal(v)
	if err != nil {
		return
	}
	if bytes.Equal(b, p.lastRateLimits) {
		return
	}
	p.lastRateLimits = b
	p.publish(EventRateLimits, b)
}

// tickDashboard rebuilds the DashboardView, emits a "dashboard" event when
// the JSON encoding differs from the last snapshot. The "last issues" strip
// (issue #755) piggy-backs on this event: any movement in the recent-issues
// list — a new run starting, an issue's wait state flipping — makes the
// diffed JSON differ, so the strip refreshes without a dedicated event.
func (p *Poller) tickDashboard(now time.Time) {
	// See Data.Summaries for the instrumentation rationale (issue #908):
	// the per-tick cost is what steady-state dashboard latency is measured
	// against, so it needs its own knob independent of the request path.
	start := time.Now()
	allocStart := metrics.HeapAllocatedBytes()
	defer func() {
		// Duration and allocation only, no issue count: this sweep's walk
		// happens inside the Data helpers (Summaries / RecentIssues /
		// WaitingForYou), so the count is attributed to the "issues" sweep
		// rather than invented here. A permanent zero would read as "walked
		// nothing".
		p.Metrics.RecordSweep("dashboard", time.Since(start), 0,
			metrics.HeapAllocatedBytes()-allocStart)
		slog.Debug("webui: tickDashboard",
			"component", "webui",
			"duration_ms", time.Since(start).Milliseconds())
	}()
	perLoop, total, err := p.Data.Summaries(now)
	if err != nil {
		return
	}
	recent, err := p.Data.RecentIssues(now, MaxRecentIssues)
	if err != nil {
		return
	}
	waiting, err := p.Data.WaitingForYou(now)
	if err != nil {
		return
	}
	dv := apiv1.DashboardView{
		PerLoop:       make(map[string]apiv1.SummaryView, len(perLoop)),
		Total:         toAPISummaryView(total, now),
		RecentIssues:  make([]apiv1.RecentIssueRow, 0, len(recent)),
		WaitingForYou: toAPIWaitingForYouView(waiting),
	}
	for name, sv := range perLoop {
		dv.PerLoop[name] = toAPISummaryView(sv, now)
	}
	for _, r := range recent {
		dv.RecentIssues = append(dv.RecentIssues, toAPIRecentIssueRow(r))
	}
	b, err := json.Marshal(dv)
	if err != nil {
		return
	}
	p.dashboardMu.Lock()
	same := bytes.Equal(b, p.lastDashboard)
	if !same {
		p.lastDashboard = b
	}
	// Stamped even when the bytes are identical: the snapshot has just been
	// confirmed to match disk, so it is as fresh as a changed one. Skipping
	// this would expire a perfectly current snapshot on a quiet fleet, where
	// nothing changes for hours and `same` is true every time.
	p.lastDashboardAt = now
	p.dashboardMu.Unlock()
	if same {
		return
	}
	p.publish(EventDashboard, b)
}

// tickLock reads the global lock and emits a "lock" event when its rendered
// shape differs from the previous snapshot.
func (p *Poller) tickLock() {
	gl, err := p.Data.GlobalLock()
	if err != nil {
		return
	}
	v := apiv1.GlobalLockView{
		Held:  gl.Held,
		Live:  gl.Live,
		Pid:   int32(gl.PID),
		Match: gl.Match,
	}
	b, err := json.Marshal(v)
	if err != nil {
		return
	}
	if bytes.Equal(b, p.lastLock) {
		return
	}
	p.lastLock = b
	p.publish(EventLock, b)
}

// issueFingerprint returns a stable digest that flips whenever any input
// the IssueDetail page renders would produce a different view.
//
// The IssueView bytes (`view`) already cover labels, lock, PR state and the
// LATEST run's start / result — but the detail page also shows the timeline
// strip and the runs table, and both can change without the IssueView bytes
// moving: a new timeline segment is written after every prompt tick, and an
// older run's Result lands after the run completes. Without this, the SPA
// stays stale until a label edit nudges the IssueView JSON (issue #907).
//
// Folded in:
//   - the mirror's fetched_at for the issue, which is how a forge-side body
//     edit stays observable now that the body is not on the list read.
//   - the JSON encoding of the IssueView (the wire payload), which is where
//     every other mirror-sourced field enters the digest.
//   - `timeline.json` contents when present.
//   - the run directory listing so a new run row (or an older run's Result
//     landing under its existing dir) flips the fingerprint.
func issueFingerprint(view apiv1.IssueView, mirrorFetchedAt, metaDir string) []byte {
	h := sha256.New()
	// Encode straight into the hash rather than taking json.Marshal's []byte.
	// The poller fingerprints EVERY issue of EVERY loop on every tick
	// (DefaultEventPollInterval, 5s) and almost always finds nothing changed,
	// so the marshalled bytes were being allocated ~1400 times per tick and
	// thrown away -- the dominant source of the daemon's encoding/json
	// allocation (issue #1451). Hashing the whole encoded value, rather than
	// a hand-picked field list, keeps this automatically complete: a field
	// added to IssueView is covered without touching this function, which is
	// why the original marshalled in the first place.
	// Folded in ahead of the view: the view no longer carries the issue body
	// (issue #1452), so a forge-side body edit that leaves the preview and the
	// labels untouched would flip nothing here. Every body write bumps the
	// mirror's fetched_at, which keeps that change observable.
	h.Write([]byte(mirrorFetchedAt))
	h.Write([]byte{0})
	if err := json.NewEncoder(h).Encode(view); err != nil {
		// A view that cannot be encoded cannot be published either; fold the
		// error in as a sentinel so the caller's compare stays meaningful
		// instead of collapsing onto the previous fingerprint.
		h.Write([]byte("encode-err\x00"))
	}
	if data, err := os.ReadFile(filepath.Join(metaDir, "timeline.json")); err == nil {
		h.Write([]byte{0})
		h.Write(data)
	} else if !errors.Is(err, fs.ErrNotExist) {
		// Read error other than "no cache written yet" is folded in as a
		// distinct sentinel so a transient IO failure does not silently
		// collapse into the "no timeline" branch.
		h.Write([]byte("timeline-err\x00"))
	}
	entries, err := os.ReadDir(metaDir)
	if err == nil {
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			if !e.IsDir() || !strings.HasPrefix(e.Name(), "run-") {
				continue
			}
			names = append(names, e.Name())
		}
		sort.Strings(names)
		for _, name := range names {
			h.Write([]byte{0})
			h.Write([]byte(name))
			// Fold in each run's output.json mtime so a Result landing
			// against an older run (rare but possible) still flips the
			// fingerprint. Mtime, not content, keeps this cheap while
			// the agent's streaming writes bump it once per output line
			// — which is exactly the cadence we want to react to.
			info, err := os.Stat(filepath.Join(metaDir, name, "output.json"))
			if err != nil {
				continue
			}
			h.Write([]byte{0})
			h.Write([]byte(strconv.FormatInt(info.ModTime().UnixNano(), 10)))
		}
	}
	return h.Sum(nil)
}

// tickIssuesAndRuns walks every loop's issues and emits "issue" / "run"
// events for any whose JSON shape changed. The run event tracks only the
// latest run of each issue (which is what the SPA's accordion shows on first
// paint); older runs do not move, so polling them is wasted work.
func (p *Poller) tickIssuesAndRuns(now time.Time) {
	sweepStart := time.Now()
	allocStart := metrics.HeapAllocatedBytes()
	sweepIssues := 0
	defer func() {
		p.Metrics.RecordSweep("issues", time.Since(sweepStart), sweepIssues,
			metrics.HeapAllocatedBytes()-allocStart)
	}()
	loops, err := p.Data.Loops()
	if err != nil {
		return
	}
	for _, lv := range loops {
		issues, err := p.Data.Issues(lv.Name, now)
		if err != nil {
			continue
		}
		sweepIssues += len(issues)
		ciGates := p.Data.ciGatesFor(lv.Name)
		agentLabels := p.Data.agentLabelsForLoop(lv.Name)
		for _, iv := range issues {
			key := fmt.Sprintf("%s/%d", lv.Name, iv.Number)
			av := toAPIIssueView(iv, ciGates[iv.Prompt], agentLabels)
			metaDir := filepath.Join(p.Data.DataDir, lv.Name, "issues",
				strconv.Itoa(iv.Number)+MetaSuffix)
			fp := issueFingerprint(av, iv.MirrorFetchedAt, metaDir)
			if !bytes.Equal(fp, p.lastIssues[key]) {
				// Marshal only on change. Unchanged is the overwhelmingly
				// common case, so the wire bytes are now produced a handful of
				// times per tick instead of once per issue.
				b, err := json.Marshal(av)
				if err != nil {
					continue
				}
				p.lastIssues[key] = fp
				p.publish(EventIssue, b)
			}
			if !iv.HasLatestRun || iv.LatestRun == "" {
				continue
			}
			runDir := filepath.Join(p.Data.DataDir, lv.Name, "issues",
				strconv.Itoa(iv.Number)+MetaSuffix, iv.LatestRun)
			rv := apiv1.RunView{
				Name:     iv.LatestRun,
				Id:       runDirID(iv.LatestRun),
				Start:    iv.LatestRunStart,
				Result:   toAPIRunResult(iv.Result),
				LoopName: lv.Name,
				IssueNum: int32(iv.Number),
				Account:  readRunAccount(runDir),
			}
			rb, err := json.Marshal(rv)
			if err != nil {
				continue
			}
			rkey := key + "/" + iv.LatestRun
			if !bytes.Equal(rb, p.lastRuns[rkey]) {
				p.lastRuns[rkey] = rb
				p.publish(EventRun, rb)
			}
		}
	}
}
