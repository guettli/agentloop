package main

import (
	"sync"
	"testing"
)

func TestTickHintsAddDrain(t *testing.T) {
	h := newTickHints()
	if got := h.drain(); got != nil {
		t.Fatalf("empty drain = %v, want nil", got)
	}
	h.add("demo", 7)
	h.add("demo", 7) // dedup
	h.add("demo", 9)
	h.add("other", 1)

	got := h.drain()
	if len(got) != 2 {
		t.Fatalf("loops = %d, want 2: %v", len(got), got)
	}
	if !got["demo"][7] || !got["demo"][9] || len(got["demo"]) != 2 {
		t.Errorf("demo hints = %v, want {7,9}", got["demo"])
	}
	if !got["other"][1] {
		t.Errorf("other hints = %v, want {1}", got["other"])
	}

	// Drain resets: a second drain is empty until new hints arrive.
	if got := h.drain(); got != nil {
		t.Fatalf("second drain = %v, want nil", got)
	}
	h.add("demo", 3)
	if got := h.drain(); len(got) != 1 || !got["demo"][3] {
		t.Fatalf("after reset, drain = %v, want {demo:{3}}", got)
	}
}

func TestTickHintsIgnoresInvalid(t *testing.T) {
	h := newTickHints()
	h.add("", 1)      // no loop
	h.add("demo", 0)  // no issue
	h.add("demo", -5) // negative
	if got := h.drain(); got != nil {
		t.Fatalf("drain = %v, want nil (all invalid)", got)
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
	got := h.drain()
	if len(got["demo"]) != 50 {
		t.Fatalf("got %d hints, want 50", len(got["demo"]))
	}
}

// nilTickHints documents that the zero-value receiver path is safe (add guards
// against a nil pointer), so a daemon without hints wired never panics.
func TestTickHintsNilSafe(t *testing.T) {
	var h *tickHints
	h.add("demo", 1) // must not panic
}
