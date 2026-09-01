package main

import (
	"sync"
	"testing"
)

func TestTickHintsAddDrain(t *testing.T) {
	h := newTickHints()
	if got, scope := h.drain(); got != nil || scope {
		t.Fatalf("empty drain = %v scope=%v, want nil/false", got, scope)
	}
	h.add("demo", 7)
	h.add("demo", 7) // dedup
	h.add("demo", 9)
	h.add("other", 1)

	got, scope := h.drain()
	if scope {
		t.Errorf("scopeLoopOnly = true, want false (no markLoopOnly was called)")
	}
	if len(got) != 2 {
		t.Fatalf("loops = %d, want 2: %v", len(got), got)
	}
	if !got["demo"].Issues[7] || !got["demo"].Issues[9] || len(got["demo"].Issues) != 2 {
		t.Errorf("demo issues = %v, want {7,9}", got["demo"].Issues)
	}
	if !got["other"].Issues[1] {
		t.Errorf("other issues = %v, want {1}", got["other"].Issues)
	}

	// Drain resets: a second drain is empty until new hints arrive.
	if got, _ := h.drain(); got != nil {
		t.Fatalf("second drain = %v, want nil", got)
	}
	h.add("demo", 3)
	got, _ = h.drain()
	if len(got) != 1 || !got["demo"].Issues[3] {
		t.Fatalf("after reset, drain = %v, want {demo:{3}}", got)
	}
}

func TestTickHintsIgnoresInvalid(t *testing.T) {
	h := newTickHints()
	h.add("", 1)       // no loop
	h.add("demo", 0)   // no issue
	h.add("demo", -5)  // negative
	h.addPR("", 1)     // no loop
	h.addPR("demo", 0) // no PR
	h.markLoopOnly("") // no loop
	if got, scope := h.drain(); got != nil || scope {
		t.Fatalf("drain = %v scope=%v, want nil/false (all invalid)", got, scope)
	}
}

func TestTickHintsConcurrent(t *testing.T) {
	h := newTickHints()
	var wg sync.WaitGroup
	for i := 1; i <= 50; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			h.add("demo", n)
		}(i)
	}
	wg.Wait()
	got, _ := h.drain()
	if len(got["demo"].Issues) != 50 {
		t.Fatalf("got %d hints, want 50", len(got["demo"].Issues))
	}
}

// nilTickHints documents that the zero-value receiver path is safe (add guards
// against a nil pointer), so a daemon without hints wired never panics.
func TestTickHintsNilSafe(t *testing.T) {
	var h *tickHints
	h.add("demo", 1)       // must not panic
	h.addPR("demo", 7)     // must not panic
	h.markLoopOnly("demo") // must not panic
}

// TestTickHintsPRsAndLoopOnly covers the webhook-driven path: a delivery for
// loop "demo" registers the affected PR and asks the scheduler to skip every
// other loop on the resulting tick.
func TestTickHintsPRsAndLoopOnly(t *testing.T) {
	h := newTickHints()
	h.addPR("demo", 42)
	h.addPR("demo", 42) // dedup
	h.addPR("demo", 99)
	h.markLoopOnly("demo")

	got, scope := h.drain()
	if !scope {
		t.Errorf("scopeLoopOnly = false, want true (only markLoopOnly callers)")
	}
	if len(got) != 1 || got["demo"] == nil {
		t.Fatalf("drain = %v, want one demo entry", got)
	}
	if !got["demo"].LoopOnly {
		t.Errorf("demo.LoopOnly = false, want true")
	}
	if !got["demo"].PRs[42] || !got["demo"].PRs[99] || len(got["demo"].PRs) != 2 {
		t.Errorf("demo.PRs = %v, want {42,99}", got["demo"].PRs)
	}
}

// TestTickHintsBroadWakeWinsOverLoopOnly documents the precedence rule: when
// a UI action (or any caller that does NOT call markLoopOnly) drops a hint in
// the same drain window as a webhook-driven wake, scopeLoopOnly is false so
// the scheduler still ticks every loop. The webhook's own loop entry keeps
// its LoopOnly flag for any future consumer that wants per-entry detail.
func TestTickHintsBroadWakeWinsOverLoopOnly(t *testing.T) {
	h := newTickHints()
	h.addPR("demo", 42)
	h.markLoopOnly("demo") // webhook-style wake
	h.add("other", 7)      // UI / opened-ack: broad wake on a different loop

	got, scope := h.drain()
	if scope {
		t.Errorf("scopeLoopOnly = true, want false (mixed broad wake)")
	}
	if len(got) != 2 {
		t.Fatalf("loops = %d, want 2: %v", len(got), got)
	}
	if !got["demo"].LoopOnly {
		t.Errorf("demo.LoopOnly = false, want true (per-entry preserved)")
	}
	if got["other"].LoopOnly {
		t.Errorf("other.LoopOnly = true, want false (broad caller)")
	}
}

// --- repo-trigger (push) wakes, issue #1224 ---

// A push on its own narrows the tick to the repo-trigger scan.
func TestMarkRepoTriggerAloneNarrowsTheTick(t *testing.T) {
	h := newTickHints()
	h.markRepoTrigger("demo")
	drained, loopOnly := h.drain()
	if !loopOnly {
		t.Error("a push wake is loop-scoped like every other webhook wake")
	}
	e := drained["demo"]
	if e == nil {
		t.Fatal("no hint entry for demo")
	}
	if !e.RepoTriggerOnly {
		t.Error("RepoTriggerOnly = false, want true")
	}
}

// The invariant that matters: a push must never narrow a tick that some other
// wake also needs. Both orderings, because deliveries race.
func TestMarkRepoTriggerYieldsToAnyOtherWake(t *testing.T) {
	tests := []struct {
		name string
		mark func(h *tickHints)
	}{
		{"issue hint then push", func(h *tickHints) { h.add("demo", 7); h.markRepoTrigger("demo") }},
		{"push then issue hint", func(h *tickHints) { h.markRepoTrigger("demo"); h.add("demo", 7) }},
		{"PR hint then push", func(h *tickHints) { h.addPR("demo", 7); h.markRepoTrigger("demo") }},
		{"push then PR hint", func(h *tickHints) { h.markRepoTrigger("demo"); h.addPR("demo", 7) }},
		{"loop wake then push", func(h *tickHints) { h.markLoopOnly("demo"); h.markRepoTrigger("demo") }},
		{"push then loop wake", func(h *tickHints) { h.markRepoTrigger("demo"); h.markLoopOnly("demo") }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := newTickHints()
			tc.mark(h)
			drained, _ := h.drain()
			e := drained["demo"]
			if e == nil {
				t.Fatal("no hint entry for demo")
			}
			if e.RepoTriggerOnly {
				t.Error("RepoTriggerOnly = true; a push must not narrow a tick another wake needs")
			}
		})
	}
}

// Two pushes are still just a push.
func TestMarkRepoTriggerIsIdempotent(t *testing.T) {
	h := newTickHints()
	h.markRepoTrigger("demo")
	h.markRepoTrigger("demo")
	drained, _ := h.drain()
	if e := drained["demo"]; e == nil || !e.RepoTriggerOnly {
		t.Errorf("RepoTriggerOnly = %v, want true", e)
	}
}

// Narrowing is per loop: a push for A must not narrow B's tick.
func TestMarkRepoTriggerIsPerLoop(t *testing.T) {
	h := newTickHints()
	h.markRepoTrigger("a")
	h.add("b", 3)
	drained, _ := h.drain()
	if e := drained["a"]; e == nil || !e.RepoTriggerOnly {
		t.Errorf("loop a: RepoTriggerOnly = %v, want true", e)
	}
	if e := drained["b"]; e == nil || e.RepoTriggerOnly {
		t.Errorf("loop b: RepoTriggerOnly = %v, want false", e)
	}
}

// drain resets, so a push in round 1 must not narrow round 2.
func TestMarkRepoTriggerDoesNotLeakAcrossDrains(t *testing.T) {
	h := newTickHints()
	h.markRepoTrigger("demo")
	if _, _ = h.drain(); true {
		h.add("demo", 1)
	}
	drained, _ := h.drain()
	if e := drained["demo"]; e == nil || e.RepoTriggerOnly {
		t.Errorf("RepoTriggerOnly = %v after a fresh round, want false", e)
	}
}

func TestMarkRepoTriggerNilAndEmptyAreNoOps(t *testing.T) {
	var nilHints *tickHints
	nilHints.markRepoTrigger("demo") // must not panic
	h := newTickHints()
	h.markRepoTrigger("")
	if drained, _ := h.drain(); drained != nil {
		t.Errorf("empty loop name recorded an entry: %v", drained)
	}
}

// The safety-net tick is the guarantee that every loop gets a complete pass.
// A webhook hint that happens to land while a tick is in flight is drained by
// whichever tick runs next — so without widening, a single push could shrink
// the periodic pass to one loop's repo-trigger scan (issue #1224).
func TestWidenToFullTickUndoesEveryNarrowing(t *testing.T) {
	h := newTickHints()
	h.markRepoTrigger("a") // push-narrowed
	h.markLoopOnly("b")    // loop-scoped, no issue hint
	// A webhook for a specific issue: loop-scoped AND prioritised. (add alone
	// is a UI action, which is a broad wake and already leaves LoopOnly false.)
	h.markLoopOnly("c")
	h.add("c", 9)

	drained, loopOnly := h.drain()
	if !loopOnly {
		t.Fatal("precondition: all three entries are webhook-style wakes")
	}
	widenToFullTick(drained)

	for name, e := range drained {
		if e.LoopOnly {
			t.Errorf("loop %s: LoopOnly still set", name)
		}
		if e.RepoTriggerOnly {
			t.Errorf("loop %s: RepoTriggerOnly still set", name)
		}
	}
	// The prioritisation hints themselves are still useful on a full tick.
	if e := drained["c"]; e == nil || !e.Issues[9] {
		t.Errorf("widening dropped the issue hint: %v", drained["c"])
	}
}

// After widening, a later push in the same accumulator must not re-narrow the
// already-drained entries (they are a separate map) — and the fresh round
// starts clean.
func TestWidenToFullTickDoesNotAffectTheNextRound(t *testing.T) {
	h := newTickHints()
	h.markRepoTrigger("a")
	drained, _ := h.drain()
	widenToFullTick(drained)

	h.markRepoTrigger("a")
	next, _ := h.drain()
	if e := next["a"]; e == nil || !e.RepoTriggerOnly {
		t.Errorf("next round: RepoTriggerOnly = %v, want true", e)
	}
}

func TestWidenToFullTickHandlesEmpty(t *testing.T) {
	widenToFullTick(nil)                     // must not panic
	widenToFullTick(map[string]*loopHints{}) // must not panic
}

// TestMarkChatFinalizeAloneNarrowsTheTick proves a lone worker-completion wake
// narrows the loop's tick to the repo-chat sweep (issue #1295).
func TestMarkChatFinalizeAloneNarrowsTheTick(t *testing.T) {
	h := newTickHints()
	h.markChatFinalize("demo")
	drained, loopOnly := h.drain()
	if !loopOnly {
		t.Error("a chat-finalize wake is loop-scoped like every other event wake")
	}
	e := drained["demo"]
	if e == nil {
		t.Fatal("no hint entry for demo")
	}
	if !e.ChatFinalizeOnly {
		t.Error("ChatFinalizeOnly = false, want true")
	}
	if e.RepoTriggerOnly {
		t.Error("RepoTriggerOnly = true, want false")
	}
}

// TestMarkChatFinalizeYieldsToAnyOtherWake proves a chat-finalize wake never
// narrows a tick that another wake also needs — including a push, since the two
// narrow flags are mutually exclusive and must promote to a full tick. Both
// orderings, because deliveries race.
func TestMarkChatFinalizeYieldsToAnyOtherWake(t *testing.T) {
	tests := []struct {
		name string
		mark func(h *tickHints)
	}{
		{"issue hint then finalize", func(h *tickHints) { h.add("demo", 7); h.markChatFinalize("demo") }},
		{"finalize then issue hint", func(h *tickHints) { h.markChatFinalize("demo"); h.add("demo", 7) }},
		{"PR hint then finalize", func(h *tickHints) { h.addPR("demo", 7); h.markChatFinalize("demo") }},
		{"finalize then PR hint", func(h *tickHints) { h.markChatFinalize("demo"); h.addPR("demo", 7) }},
		{"loop wake then finalize", func(h *tickHints) { h.markLoopOnly("demo"); h.markChatFinalize("demo") }},
		{"finalize then loop wake", func(h *tickHints) { h.markChatFinalize("demo"); h.markLoopOnly("demo") }},
		{"push then finalize", func(h *tickHints) { h.markRepoTrigger("demo"); h.markChatFinalize("demo") }},
		{"finalize then push", func(h *tickHints) { h.markChatFinalize("demo"); h.markRepoTrigger("demo") }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := newTickHints()
			tc.mark(h)
			drained, _ := h.drain()
			e := drained["demo"]
			if e == nil {
				t.Fatal("no hint entry for demo")
			}
			if e.ChatFinalizeOnly {
				t.Error("ChatFinalizeOnly = true; a second wake must widen to a full tick")
			}
			if e.RepoTriggerOnly {
				t.Error("RepoTriggerOnly = true; a coincident finalize+push must widen to a full tick")
			}
		})
	}
}
