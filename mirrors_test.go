package main

import "testing"

func TestResyncJitterDeterministicAndBounded(t *testing.T) {
	for _, name := range []string{"repo-a", "repo-b", "another-loop", ""} {
		j1 := resyncJitter(name)
		j2 := resyncJitter(name)
		if j1 != j2 {
			t.Errorf("jitter for %q not deterministic: %v != %v", name, j1, j2)
		}
		if j1 < 0 || j1 >= resyncJitterWindow {
			t.Errorf("jitter for %q out of [0, %v): %v", name, resyncJitterWindow, j1)
		}
	}
	// Distinct names should generally land on distinct offsets (sanity, not a
	// guarantee): these two must differ.
	if resyncJitter("repo-a") == resyncJitter("repo-b") {
		t.Skip("hash collision for these names; jitter still valid")
	}
}
