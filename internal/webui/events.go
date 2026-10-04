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

	"github.com/guettli/agentloop/internal/webui/apiv1"
)

// DefaultEventPollInterval is the cadence of the interval-tick fallback the
// broker's Poller runs at when no on-state-change hooks are wired. Picked low
// enough that the SPA feels responsive (replaces the 15s dashboard polling
// from #138) while keeping the per-tick stat-read budget modest.
const DefaultEventPollInterval = 5 * time.Second

// idleDashboardEvery is how many skipped sweeps pass between dashboard
// refreshes while no subscriber is connected. At the default 5s interval that
// is one refresh a minute, so GetDashboard's cached answer is at most ~60s
// stale while idle instead of the ~5s it is while someone is watching -- and
// never nil, which is what issue #1017 is about. 12 keeps ~92% of the idle
// saving while leaving the REST short-circuit useful.
const idleDashboardEvery = 12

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
// subscribers. The contract is "best effort" — a missed event is recovered by
// the next full snapshot the Poller emits, so the SPA's view converges within
// one poll interval even after a drop.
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

// Subscribers returns the count of currently connected subscribers. Used by
// tests and (potentially) operator-facing metrics.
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

	// RateLimits, when non-nil, is polled alongside Data so the SPA's
	// global rate-limit banner appears (and clears) within one poll
	// interval of the daemon noting a 403 (issue #511).
	RateLimits RateLimitsSnapshotter

	// dashboardMu guards lastDashboard against concurrent access from the
	// HTTP handler's LatestDashboard() reader. tickDashboard is the only
	// writer, but LatestDashboard is called from arbitrary request
	// goroutines, so both sides must hold the lock.
	dashboardMu    sync.Mutex
	lastDashboard  []byte
	lastLock       []byte
	lastIssues     map[string][]byte
	lastRuns       map[string][]byte
	lastRateLimits []byte
	lastChats      map[string][]byte

	// priming suppresses publishes for exactly one sweep. Used when the first
	// subscriber arrives after an idle stretch: the snapshot maps are stale by
	// then, so a normal sweep would publish an event for every issue that
	// changed while nobody was listening. The client has just fetched current
	// state over REST anyway, and both pages treat an event as a
	// cache-invalidation ping that triggers a refetch, so that burst would be
	// up to one refetch per issue for no new information.
	priming bool

	// idleDashboardTicks counts skipped sweeps while no subscriber is
	// connected, so the dashboard snapshot can still be refreshed at a
	// reduced cadence (see Run).
	idleDashboardTicks int
}

// publish routes a tick's event through the broker unless this sweep is a
// priming pass, in which case the snapshot maps are updated but nothing is
// emitted.
func (p *Poller) publish(name EventName, data []byte) {
	if p.priming {
		return
	}
	p.Broker.publishRaw(name, data)
}

// LatestDashboard returns the JSON bytes of the most recent DashboardView the
// Poller published, or nil if no tick has run yet. The returned slice is a
// copy so the caller may hold it while the next tick swaps in a new snapshot.
// Used by GetDashboard to short-circuit the initial page load into a byte
// copy — up to one poll interval stale, which is the same freshness clients
// on the SSE stream already accept (issue #908).
func (p *Poller) LatestDashboard() []byte {
	p.dashboardMu.Lock()
	defer p.dashboardMu.Unlock()
	if p.lastDashboard == nil {
		return nil
	}
	cp := make([]byte, len(p.lastDashboard))
	copy(cp, p.lastDashboard)
	return cp
}

// RateLimitsSnapshotter is the read-only subset of *ratelimits.Tracker the
// Poller depends on; tests can fake it without depending on the package.
type RateLimitsSnapshotter interface {
	View(now time.Time) apiv1.RateLimitsView
}

// Run blocks until ctx is cancelled, polling the data layer every Interval
// (defaulting to DefaultEventPollInterval) and publishing any detected
// changes. The first tick fires immediately so a freshly-connected subscriber
// gets one full snapshot of dashboard + lock without waiting an interval.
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
	// Whether the previous iteration found no subscribers. Drives the priming
	// sweep when one arrives.
	wasIdle := p.Broker.Subscribers() == 0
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

			wasIdle = p.pollOnce(wasIdle)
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
func (p *Poller) pollOnce(wasIdle bool) (nowIdle bool) {
	// Nothing is listening: skip the sweep. This is where almost all of the
	// daemon's allocation went. A sweep walks every issue of every loop twice
	// (tickDashboard and tickIssuesAndRuns) and ran unconditionally every
	// interval whether or not a browser was connected -- 85% of total
	// allocation, measured on v0.0.591 at 2.38 GiB/min with the goroutine
	// count showing no subscribers (issue #1452). Safe to skip because the
	// tick functions have no effect beyond publishing and maintaining these
	// snapshots.
	if p.Broker.Subscribers() == 0 {
		// One exception: tickDashboard's snapshot also backs the REST
		// GetDashboard short-circuit (issue #908), and WarmDashboard exists so
		// the first request after startup does not pay a live directory scan
		// (issue #1017). Dropping it entirely would undo that, so refresh it
		// at a reduced cadence rather than never -- the cache stays warm for
		// whoever loads the page next, at 1/idleDashboardEvery of the cost.
		if p.idleDashboardTicks%idleDashboardEvery == 0 {
			p.tickDashboard(p.Now())
		}
		p.idleDashboardTicks++
		return true
	}
	p.idleDashboardTicks = 0
	if wasIdle {
		// First sweep after an idle stretch: refresh the snapshots without
		// emitting, so the new subscriber is not handed an event per issue
		// that changed while nobody was connected.
		p.priming = true
		p.tick()
		p.priming = false
		return false
	}
	p.tick()
	return false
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
	defer func() {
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
//   - the JSON encoding of the IssueView (the wire payload), which is where
//     the issue body and every mirror-sourced field enter the digest.
//   - `timeline.json` contents when present.
//   - the run directory listing so a new run row (or an older run's Result
//     landing under its existing dir) flips the fingerprint.
func issueFingerprint(view apiv1.IssueView, metaDir string) []byte {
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
	loops, err := p.Data.Loops()
	if err != nil {
		return
	}
	for _, lv := range loops {
		issues, err := p.Data.Issues(lv.Name, now)
		if err != nil {
			continue
		}
		ciGates := p.Data.ciGatesFor(lv.Name)
		agentLabels := p.Data.agentLabelsForLoop(lv.Name)
		for _, iv := range issues {
			key := fmt.Sprintf("%s/%d", lv.Name, iv.Number)
			av := toAPIIssueView(iv, ciGates[iv.Prompt], agentLabels)
			metaDir := filepath.Join(p.Data.DataDir, lv.Name, "issues",
				strconv.Itoa(iv.Number)+MetaSuffix)
			fp := issueFingerprint(av, metaDir)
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
