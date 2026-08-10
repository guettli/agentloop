// Package forgetoken keeps a daemon-wide, in-memory view of each loop's
// forge-token health so the Web UI can surface a banner (and the operator a
// notification) when the shared forge PAT starts coming back 401 or is about
// to expire — without the very forge call that the bad token is blocking
// (issue #973).
//
// A single expired GITHUB_TOKEN takes out every loop at once, and the only
// prior evidence was one ERROR line per repo per --interval in a log nobody
// tails. This store is the forge-side analogue of internal/webui's Claude
// reconnect signal (issue #966): the loop preflight feeds it on every
// write-access probe, and the Web UI's GET /api/v1/forge-auth drains it.
//
// The store is fed from internal/loop's noteForgeAuthFailure / noteForgeAuthOK
// hooks and read on demand by the Web UI. Both NoteFailure and NoteOK report
// whether the call crossed a reachable⇄unauthorized boundary, so the loop can
// log and notify exactly once per outage instead of on every tick.
package forgetoken

import (
	"sort"
	"sync"
	"time"
)

// State is one loop's forge-token health as the Web UI sees it.
type State struct {
	// Loop is the agentloop loop name (matches config.Repo.Name).
	Loop string

	// Repo is the loop's configured repoURL, the natural granularity for
	// "this forge is rejecting our token". Loops sharing a token still each
	// carry their own entry, keyed by loop.
	Repo string

	// Unauthorized is true when the loop's most recent forge call came back
	// 401 — the token is invalid, revoked or expired and every write is
	// blocked until it is rotated.
	Unauthorized bool

	// ExpiresAt is the PAT's expiry, read from the
	// github-authentication-token-expiration header GitHub returns on any
	// authenticated REST call. Zero when the forge does not report one (a
	// non-expiring token, a non-GitHub backend, or a 401 that carried no
	// header).
	ExpiresAt time.Time

	// ObservedAt is when the daemon last refreshed this loop's state.
	ObservedAt time.Time
}

// Tracker is the in-memory store. Methods are safe for concurrent use.
//
// The zero value is ready to use; the daemon shares a single Tracker across
// every loop so the Web UI sees one coherent snapshot.
type Tracker struct {
	mu    sync.Mutex
	items map[string]State // keyed by loop name
}

// New constructs a Tracker.
func New() *Tracker { return &Tracker{} }

// NoteFailure records that loop's forge calls are coming back 401. expiry is
// the token expiry when the forge surfaced one (usually zero on a 401, since
// the rejected request is unauthenticated). It returns true only on the
// reachable→unauthorized transition, so the caller logs and notifies once per
// outage rather than every tick.
func (t *Tracker) NoteFailure(loop, repo string, expiry, now time.Time) (firstFailure bool) {
	if t == nil || loop == "" {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.items == nil {
		t.items = make(map[string]State)
	}
	prev, existed := t.items[loop]
	firstFailure = !existed || !prev.Unauthorized
	st := State{Loop: loop, Repo: repo, Unauthorized: true, ObservedAt: now}
	// Keep the last-known expiry when the 401 response carried none — a
	// revoked-but-not-yet-expired token still has a meaningful expiry to show.
	if !expiry.IsZero() {
		st.ExpiresAt = expiry
	} else {
		st.ExpiresAt = prev.ExpiresAt
	}
	t.items[loop] = st
	return firstFailure
}

// NoteOK records that loop's forge calls are succeeding, clearing any prior
// unauthorized state and refreshing the token expiry (zero when the forge did
// not report one). It returns true only on the unauthorized→reachable
// transition (recovery), so the caller can log the recovery once.
func (t *Tracker) NoteOK(loop, repo string, expiry, now time.Time) (recovered bool) {
	if t == nil || loop == "" {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.items == nil {
		t.items = make(map[string]State)
	}
	prev, existed := t.items[loop]
	recovered = existed && prev.Unauthorized
	st := State{Loop: loop, Repo: repo, Unauthorized: false, ObservedAt: now}
	if !expiry.IsZero() {
		st.ExpiresAt = expiry
	} else {
		st.ExpiresAt = prev.ExpiresAt
	}
	t.items[loop] = st
	return recovered
}

// ClearLoop drops the entry for loop. Useful at loop shutdown so a torn-down
// loop does not haunt the banner.
func (t *Tracker) ClearLoop(loop string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.items, loop)
}

// Snapshot returns every loop's current state, sorted by loop name so the
// order is stable across polls.
func (t *Tracker) Snapshot() []State {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]State, 0, len(t.items))
	for _, st := range t.items {
		out = append(out, st)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Loop < out[j].Loop })
	return out
}
