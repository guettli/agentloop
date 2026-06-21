package main

import "sync"

// tickHints accumulates per-issue wake hints between ticks (issue #448).
//
// When a webhook arrives or a user drives an action in the Web UI, the daemon
// records the affected (loop, issue) and queues a tick. Several wakes collapse
// into one queued tick (the tick channel has capacity 1), so the hints pile up
// here until the tick worker drains them in one shot and hands them to the loop
// runners, which prioritise the named issues for that round.
//
// It is safe for concurrent use: webhook receipt, UI actions and the tick
// worker all touch it from different goroutines.
type tickHints struct {
	mu     sync.Mutex
	byLoop map[string]map[int]bool
}

// newTickHints returns an empty accumulator.
func newTickHints() *tickHints {
	return &tickHints{byLoop: make(map[string]map[int]bool)}
}

// add records that issue number in loop should be prioritised on the next tick.
func (h *tickHints) add(loop string, number int) {
	if h == nil || loop == "" || number <= 0 {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	set := h.byLoop[loop]
	if set == nil {
		set = make(map[int]bool)
		h.byLoop[loop] = set
	}
	set[number] = true
}

// drain returns the accumulated hints and resets the accumulator. The returned
// map is owned by the caller (a fresh copy), so the tick worker can read it
// without holding the lock while new hints accumulate for the following tick.
func (h *tickHints) drain() map[string]map[int]bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.byLoop) == 0 {
		return nil
	}
	out := h.byLoop
	h.byLoop = make(map[string]map[int]bool)
	return out
}
