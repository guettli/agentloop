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
