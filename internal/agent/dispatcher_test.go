package agent

import (
	"context"
	"testing"

	"github.com/guettli/agentloop/internal/lock"
)

// TestLocalDispatcherLiveDelegatesToLock spot-checks that the local
// dispatcher's Live is a pass-through to lock.Live so the rest of the loop
// package sees the same liveness semantics when no custom dispatcher is wired.
func TestLocalDispatcherLiveDelegatesToLock(t *testing.T) {
	self, err := lock.Self()
	if err != nil {
		t.Fatalf("lock.Self: %v", err)
	}
	if !(LocalDispatcher{}).Live(self) {
		t.Fatal("LocalDispatcher.Live(self) should be true")
	}
	if (LocalDispatcher{}).Live(lock.Info{PID: 4000000, Match: "ghost"}) {
		t.Fatal("LocalDispatcher.Live should be false for a non-existent PID")
	}
}

// TestLocalDispatcherStartRejectsBadSpec asserts that the dispatcher's Start
// surface matches the package-level Start function for the validation
// failures the loop already relies on (no nil config, no empty session).
func TestLocalDispatcherStartRejectsBadSpec(t *testing.T) {
	d := LocalDispatcher{}
	if _, err := d.Start(context.Background(), Issue{Number: 1}, StartSpec{}); err == nil {
		t.Fatal("Start with nil config should error")
	}
	if _, err := d.Start(context.Background(), Issue{Number: 1}, StartSpec{Config: &Config{Agent: "claude"}}); err == nil {
		t.Fatal("Start with empty session should error")
	}
}
