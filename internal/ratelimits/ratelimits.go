// Package ratelimits keeps a daemon-wide, in-memory view of the forge
// rate-limit cooldowns currently in effect for each (loop, repo) pair so
// the Web UI can surface a banner and per-loop indicator without the very
// forge write that the rate-limit is blocking (issue #511).
//
// The store is fed from internal/loop's noteForgeRateLimit hook on every
// observed 403/429, and drained on demand by the Web UI's
// GET /api/v1/rate-limits handler. Entries auto-expire when their reset
// timestamp passes, so callers do not need to clear them explicitly.
package ratelimits

import (
	"sort"
	"sync"
	"time"
)

// Kind classifies a forge rate-limit hit. Primary is the per-token hourly
// quota (GitHub's 5000/h on REST). Secondary is the anti-abuse / burst
// throttle that fires on rapid successive requests even when the primary
// budget still has headroom — it carries a Retry-After rather than an
// X-RateLimit-Reset and is typically far shorter. Unknown is the fallback
// for backends whose error shape doesn't let us distinguish the two
// (text-only Gitea/Forgejo / GitLab fallbacks).
type Kind string

const (
	KindPrimary   Kind = "primary"
	KindSecondary Kind = "secondary"
	KindUnknown   Kind = "unknown"
)

// State is one active rate-limit cooldown as the Web UI sees it.
type State struct {
	// Loop is the agentloop loop name (matches config.Loop.Name).
	Loop string

	// Repo is the loop's configured repoURL, the natural granularity for
	// "this remote forge is throttling us". Multiple loops pointed at the
	// same repo share one entry per (loop, repo, kind).
	Repo string

	// Kind classifies the hit (see Kind).
	Kind Kind

	// LimitedUntil is the moment the forge said the limit resets, parsed
	// from X-RateLimit-Reset / Retry-After. Zero when the response carried
	// no reset hint — callers should treat that as "wait one tick".
	LimitedUntil time.Time

	// ObservedAt is when the daemon last saw a 403 for this (loop, repo,
	// kind). Helpful in the UI to differentiate a freshly-fired limit from
	// a stale one being held on by an aggressive Retry-After.
	ObservedAt time.Time
}

// Tracker is the in-memory store. Methods are safe for concurrent use.
//
// Zero value is ready to use; callers usually share a single Tracker across
// every loop runner so the Web UI sees one coherent snapshot.
type Tracker struct {
	mu    sync.Mutex
	items map[key]State
}

// New constructs a Tracker. NewTracker is fine to call from tests; the zero
// value works too but New makes intent explicit at call sites.
func New() *Tracker { return &Tracker{} }

type key struct {
	loop string
	repo string
	kind Kind
}

// Note records (or extends) one rate-limit observation. Concurrent observers
// converge on the entry with the latest ObservedAt — repeated 403s within a
// single cooldown window just refresh that timestamp while keeping the same
// LimitedUntil from the forge.
func (t *Tracker) Note(st State) {
	if t == nil || st.Loop == "" {
		return
	}
	if st.Kind == "" {
		st.Kind = KindUnknown
	}
	if st.ObservedAt.IsZero() {
		st.ObservedAt = time.Now()
	}
	k := key{loop: st.Loop, repo: st.Repo, kind: st.Kind}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.items == nil {
		t.items = make(map[key]State)
	}
	if prev, ok := t.items[k]; ok {
		// Keep whichever LimitedUntil is later — a freshly-issued limit
		// must not be shortened by a stale parse with an earlier reset.
		if prev.LimitedUntil.After(st.LimitedUntil) {
			st.LimitedUntil = prev.LimitedUntil
		}
	}
	t.items[k] = st
}

// Clear drops any entry for the given (loop, repo, kind). Useful when a
// later successful forge call confirms the cooldown has lifted ahead of the
// advisory reset timestamp.
func (t *Tracker) Clear(loop, repo string, kind Kind) {
	if t == nil {
		return
	}
	if kind == "" {
		kind = KindUnknown
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.items, key{loop: loop, repo: repo, kind: kind})
}

// ClearLoop drops every entry for the given loop, across all kinds and
// repos. Useful at loop shutdown so a torn-down loop does not haunt the
// banner.
func (t *Tracker) ClearLoop(loop string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for k := range t.items {
		if k.loop == loop {
			delete(t.items, k)
		}
	}
}

// Active returns every entry whose LimitedUntil is still in the future,
// sorted by (loop, repo, kind). Expired entries are purged in the same
// pass so the store does not grow without bound across days of operation.
// Entries whose LimitedUntil is zero (no reset hint) are kept for one
// minute past ObservedAt before being purged — long enough for the next
// tick to refresh them, short enough to clear naturally if the forge has
// recovered.
func (t *Tracker) Active(now time.Time) []State {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]State, 0, len(t.items))
	for k, st := range t.items {
		if expired(st, now) {
			delete(t.items, k)
			continue
		}
		out = append(out, st)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Loop != out[j].Loop {
			return out[i].Loop < out[j].Loop
		}
		if out[i].Repo != out[j].Repo {
			return out[i].Repo < out[j].Repo
		}
		return out[i].Kind < out[j].Kind
	})
	return out
}

// ActiveFor returns the still-in-the-future primary/unknown cooldown for
// (loop, repo) with the latest LimitedUntil, or zero State and false if none.
//
// Used by the scheduler to skip a tick when the loop's forge token is already
// exhausted — re-issuing the same doomed calls every interval keeps the budget
// pinned and delays recovery (issue #554). Secondary cooldowns are deliberately
// ignored: anti-abuse Retry-After windows are typically far shorter than the
// safety-net tick and already short-circuited per-prompt, so gating on them
// would needlessly stall recovery and webhook responsiveness.
//
// Expired entries are purged in the same pass, matching Active's contract.
func (t *Tracker) ActiveFor(loop, repo string, now time.Time) (State, bool) {
	if t == nil {
		return State{}, false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	var (
		best State
		ok   bool
	)
	for k, st := range t.items {
		if expired(st, now) {
			delete(t.items, k)
			continue
		}
		if k.loop != loop || k.repo != repo {
			continue
		}
		if k.kind == KindSecondary {
			continue
		}
		if !ok || st.LimitedUntil.After(best.LimitedUntil) {
			best = st
			ok = true
		}
	}
	return best, ok
}

// unknownLimitGrace is how long a rate-limit hit with no reset hint stays
// visible after the last observation. Picked to comfortably cover the
// safety-net tick interval so a still-throttled forge keeps the banner up,
// while a recovered one falls back off within a minute.
const unknownLimitGrace = time.Minute

func expired(st State, now time.Time) bool {
	if !st.LimitedUntil.IsZero() {
		return !st.LimitedUntil.After(now)
	}
	return st.ObservedAt.Add(unknownLimitGrace).Before(now)
}
