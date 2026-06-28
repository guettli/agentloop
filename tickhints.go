package main

import "sync"

// tickHints accumulates per-loop wake hints between ticks.
//
// When a webhook arrives or a user drives an action in the Web UI, the daemon
// records the affected (loop, issue or PR) and queues a tick. Several wakes
// collapse into one queued tick (the tick channel has capacity 1), so the
// hints pile up here until the tick worker drains them in one shot and hands
// them to the loop runners.
//
// A loop entry carries three pieces of information:
//
//   - Issues: numbers to prioritise on the next tick (the original #448 path).
//   - PRs:    numbers webhooks identified as the affected PR. The runner uses
//     this to short-circuit the per-prompt PR-feedback, CI-gate and auto-merge
//     polls so the named PR is the only one touched on a webhook-driven tick
//     (issue #556).
//   - LoopOnly: when true, the scheduler skips every loop NOT named in the
//     hint set on this tick — webhooks are loop-scoped (the URL carries the
//     loop name), so a delivery for loop A must not trigger a full pass over
//     loops B..E. Periodic safety-net ticks leave it false to scan everything.
//
// It is safe for concurrent use: webhook receipt, UI actions and the tick
// worker all touch it from different goroutines.
type tickHints struct {
	mu     sync.Mutex
	byLoop map[string]*loopHints
}

// loopHints carries the per-loop wake state the runner consumes on a tick.
type loopHints struct {
	Issues   map[int]bool
	PRs      map[int]bool
	LoopOnly bool
}

// newTickHints returns an empty accumulator.
func newTickHints() *tickHints {
	return &tickHints{byLoop: make(map[string]*loopHints)}
}

// loopEntry returns (or creates) the per-loop entry. Caller must hold h.mu.
func (h *tickHints) loopEntry(loop string) *loopHints {
	e := h.byLoop[loop]
	if e == nil {
		e = &loopHints{Issues: make(map[int]bool), PRs: make(map[int]bool)}
		h.byLoop[loop] = e
	}
	return e
}

// add records that issue number in loop should be prioritised on the next tick.
// It is a no-op on a nil receiver, an empty loop name, or a non-positive number.
func (h *tickHints) add(loop string, number int) {
	if h == nil || loop == "" || number <= 0 {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.loopEntry(loop).Issues[number] = true
}

// addPR records that PR number in loop should be the only PR the runner
// touches on the next tick. Same nil-safe / validation rules as add.
func (h *tickHints) addPR(loop string, number int) {
	if h == nil || loop == "" || number <= 0 {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.loopEntry(loop).PRs[number] = true
}

// markLoopOnly records that the next tick should only run loops that have a
// hint entry — used by webhook-driven wakes so unrelated loops are not polled.
// A no-op on a nil receiver or an empty loop name.
func (h *tickHints) markLoopOnly(loop string) {
	if h == nil || loop == "" {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.loopEntry(loop).LoopOnly = true
}

// drain returns the accumulated hints and resets the accumulator. The returned
// map is owned by the caller (a fresh copy), so the tick worker can read it
// without holding the lock while new hints accumulate for the following tick.
//
// scopeLoopOnly reports whether every entry was added by a webhook-style wake
// (i.e. all entries carry LoopOnly). When true the scheduler skips loops not
// in the hint set; when false (because a UI action or the opened-ack mixed in
// a broad wake) every loop is scanned as before.
func (h *tickHints) drain() (map[string]*loopHints, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.byLoop) == 0 {
		return nil, false
	}
	out := h.byLoop
	h.byLoop = make(map[string]*loopHints)
	scope := true
	for _, e := range out {
		if !e.LoopOnly {
			scope = false
			break
		}
	}
	return out, scope
}
