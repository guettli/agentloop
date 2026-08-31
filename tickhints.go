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
//   - RepoTriggerOnly: when true, the loop's tick runs the repo-triggered-job
//     scan and skips the rest of the pass. Set by a push wake (issue #1224),
//     which is the only wake that carries no issue/PR/CI meaning at all. Any
//     other wake for the same loop before the tick drains clears it — a push
//     and an issue event arriving together must still run the full tick.
//   - ChatFinalizeOnly: when true, the loop's tick runs only the repo-chat
//     sweep to append a finished run's reply. Set by a worker-completion wake
//     (issue #1295); like RepoTriggerOnly it is cleared by any other wake, and
//     the two narrow flags are mutually exclusive (a coincidence widens to a
//     full tick).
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
	// RepoTriggerOnly narrows this loop's tick to the repo-triggered-job scan.
	// Derived, not set directly: markRepoTrigger sets it and every other
	// mutator clears it, which maintains the "a push arrived AND nothing else
	// did" invariant regardless of arrival order.
	RepoTriggerOnly bool
	// ChatFinalizeOnly narrows this loop's tick to the repo-chat sweep
	// (scanRepoChats). Set by a worker-completion wake (issue #1295) so a
	// finished chat run's reply is appended within seconds without paying for a
	// full reconcile of a one-line append. Derived exactly like RepoTriggerOnly:
	// any other wake — including a push — clears it, and the two narrow flags
	// are mutually exclusive (two different narrow wakes promote to a full
	// tick), so a coincidence never leaves both set.
	ChatFinalizeOnly bool
	// fullTick records that some wake other than a single narrow one touched
	// this loop, so a later narrow wake cannot shrink the tick back down.
	fullTick bool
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
	e := h.loopEntry(loop)
	e.Issues[number] = true
	e.fullTick = true
	e.RepoTriggerOnly = false
	e.ChatFinalizeOnly = false
}

// addPR records that PR number in loop should be the only PR the runner
// touches on the next tick. Same nil-safe / validation rules as add.
func (h *tickHints) addPR(loop string, number int) {
	if h == nil || loop == "" || number <= 0 {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	e := h.loopEntry(loop)
	e.PRs[number] = true
	e.fullTick = true
	e.RepoTriggerOnly = false
	e.ChatFinalizeOnly = false
}

// markLoopOnly records that the next tick should only run loops that have a
// hint entry — used by webhook-driven wakes so unrelated loops are not polled.
// A no-op on a nil receiver or an empty loop name.
//
// It also marks the tick as a full one: every caller of markLoopOnly is an
// issue/PR/CI wake, which needs the whole pass. Ordering-independent — a push
// that arrives before or after still cannot narrow this tick (issue #1224).
func (h *tickHints) markLoopOnly(loop string) {
	if h == nil || loop == "" {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	e := h.loopEntry(loop)
	e.LoopOnly = true
	e.fullTick = true
	e.RepoTriggerOnly = false
	e.ChatFinalizeOnly = false
}

// markRepoTrigger records a push wake: run this loop's repo-triggered-job scan
// on the next tick, and — unless some other wake also touched the loop — skip
// the rest of the pass. Loop-scoped like every webhook wake.
func (h *tickHints) markRepoTrigger(loop string) {
	if h == nil || loop == "" {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	e := h.loopEntry(loop)
	e.LoopOnly = true
	if e.ChatFinalizeOnly {
		// A chat-finalize wake already narrowed this loop to a different lane;
		// two different narrow wakes cannot both win, so run the full tick.
		e.ChatFinalizeOnly = false
		e.fullTick = true
		return
	}
	if !e.fullTick {
		e.RepoTriggerOnly = true
	}
}

// markChatFinalize records a worker-completion wake: run this loop's repo-chat
// sweep (scanRepoChats) on the next tick to append a finished run's reply, and
// — unless some other wake also touched the loop — skip the rest of the pass
// (issue #1295). Loop-scoped like every event wake. Mirrors markRepoTrigger,
// including the mutual-exclusion promotion to a full tick when a repo-trigger
// wake already narrowed the same loop to its lane.
func (h *tickHints) markChatFinalize(loop string) {
	if h == nil || loop == "" {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	e := h.loopEntry(loop)
	e.LoopOnly = true
	if e.RepoTriggerOnly {
		e.RepoTriggerOnly = false
		e.fullTick = true
		return
	}
	if !e.fullTick {
		e.ChatFinalizeOnly = true
	}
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

// widenToFullTick strips every narrowing a webhook wake applied, turning a
// drained hint set back into a full pass over every loop.
//
// The periodic ticker and queueTick push the same token into a capacity-1
// channel, so the tick worker cannot tell which one it woke on — and a hint
// recorded while a tick was in flight is drained by whichever tick runs next.
// Without this, a push arriving in that window would narrow the SAFETY-NET
// tick to one loop's repo-trigger scan and skip everything else, which is
// exactly the pass the safety net exists to guarantee (issue #1224).
//
// It also repairs a pre-existing hole: when the ticker's own send is dropped
// because a webhook already queued a token, the periodic pass used to be
// silently downgraded to that webhook's loop-scoped tick and deferred a full
// interval. Recording "a periodic tick is due" separately from the token makes
// the pass happen on the next tick either way.
//
// The drained map is owned by the caller (drain hands out a fresh map and the
// entries are unreachable from any mutator), so mutating it here is safe.
func widenToFullTick(drained map[string]*loopHints) {
	for _, e := range drained {
		e.LoopOnly = false
		e.RepoTriggerOnly = false
		e.ChatFinalizeOnly = false
		e.fullTick = true
	}
}
