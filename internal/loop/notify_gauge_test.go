package loop

import (
	"context"
	"errors"
	"testing"
)

// TestNeedSupervisorGaugeUnknownWhenListingFails pins issue #1478: a failed
// NeedSupervisor listing leaves the level unmeasured, so the snapshot does not
// publish a 0 that would resolve AgentloopNeedsSupervisor during an outage.
func TestNeedSupervisorGaugeUnknownWhenListingFails(t *testing.T) {
	f := newFake()
	f.add(1, "guettli", "open", SupervisorLabel)
	r := newRunner(t, f, "")
	r.Notifier = &recordedNotifier{}
	r.stats = newTickStats()

	if err := r.notifySupervisor(context.Background()); err != nil {
		t.Fatalf("notifySupervisor: %v", err)
	}
	if snap := r.stats.snapshot(); !snap.IssuesNeedSupervisorKnown || snap.IssuesNeedSupervisor != 1 {
		t.Fatalf("a successful listing must be measured: known=%v level=%d", snap.IssuesNeedSupervisorKnown, snap.IssuesNeedSupervisor)
	}

	r.stats = newTickStats()
	f.listIssuesByLabelErr[SupervisorLabel] = errors.New("401 bad credentials")
	if err := r.notifySupervisor(context.Background()); err == nil {
		t.Fatal("a failed listing must surface as a tick error")
	}
	if snap := r.stats.snapshot(); snap.IssuesNeedSupervisorKnown {
		t.Fatalf("a failed listing must leave the level unmeasured, got level=%d", snap.IssuesNeedSupervisor)
	}
}
