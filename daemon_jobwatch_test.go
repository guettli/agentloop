package main

import (
	"testing"

	"github.com/guettli/agentloop/internal/k8s"
)

// terminalJobEvent builds a MODIFIED JobEvent for a completed (Complete
// condition) Job with the given name and loop label.
func terminalJobEvent(name, loop string) k8s.JobEvent {
	return k8s.JobEvent{
		Type: "MODIFIED",
		Job: k8s.Job{
			Metadata: k8s.ObjectMeta{Name: name, Labels: map[string]string{"agentloop.io/loop": loop}},
			Status:   k8s.JobStatus{Conditions: []k8s.JobCondition{{Type: "Complete", Status: "True"}}},
		},
	}
}

func TestHandleJobCompletionEventWakesOncePerJob(t *testing.T) {
	var woke []string
	wake := func(loop string) { woke = append(woke, loop) }
	woken := map[string]bool{}

	ev := terminalJobEvent("agentloop-acme-issue-42", "acme")
	// Kubernetes emits several MODIFIED frames as a Job winds down; only the
	// first terminal one may wake the loop.
	handleJobCompletionEvent(ev, woken, wake)
	handleJobCompletionEvent(ev, woken, wake)
	handleJobCompletionEvent(ev, woken, wake)

	if len(woke) != 1 || woke[0] != "acme" {
		t.Fatalf("wake calls = %v, want exactly one wake of acme", woke)
	}
}

func TestHandleJobCompletionEventIgnoresRunningAndUnlabelled(t *testing.T) {
	var woke []string
	wake := func(loop string) { woke = append(woke, loop) }
	woken := map[string]bool{}

	// Still running: no terminal signal.
	running := k8s.JobEvent{Type: "MODIFIED", Job: k8s.Job{
		Metadata: k8s.ObjectMeta{Name: "running", Labels: map[string]string{"agentloop.io/loop": "acme"}},
		Status:   k8s.JobStatus{Active: 1},
	}}
	handleJobCompletionEvent(running, woken, wake)

	// Terminal but no loop label: nothing to wake.
	noLabel := k8s.JobEvent{Type: "MODIFIED", Job: k8s.Job{
		Metadata: k8s.ObjectMeta{Name: "no-label"},
		Status:   k8s.JobStatus{Conditions: []k8s.JobCondition{{Type: "Complete", Status: "True"}}},
	}}
	handleJobCompletionEvent(noLabel, woken, wake)

	if len(woke) != 0 {
		t.Fatalf("wake calls = %v, want none (running / unlabelled)", woke)
	}
}

func TestHandleJobCompletionEventWakesOnFailure(t *testing.T) {
	// A crashed / timed-out worker reports Failed>0 (and a Failed condition);
	// finalize must wake for it too so the human learns their run produced no
	// reply, not just for a clean Complete.
	var woke []string
	wake := func(loop string) { woke = append(woke, loop) }
	failed := k8s.JobEvent{Type: "MODIFIED", Job: k8s.Job{
		Metadata: k8s.ObjectMeta{Name: "boom", Labels: map[string]string{"agentloop.io/loop": "acme"}},
		Status:   k8s.JobStatus{Failed: 1},
	}}
	handleJobCompletionEvent(failed, map[string]bool{}, wake)
	if len(woke) != 1 || woke[0] != "acme" {
		t.Fatalf("wake calls = %v, want one wake of acme on failure", woke)
	}
}

func TestHandleJobCompletionEventDeletedDropsDedup(t *testing.T) {
	// A DELETED frame (the TTL controller GC'd the Job) drops the dedup entry so
	// the map stays bounded; a same-name Job later wakes again.
	var woke []string
	wake := func(loop string) { woke = append(woke, loop) }
	woken := map[string]bool{}

	ev := terminalJobEvent("agentloop-acme-issue-42", "acme")
	handleJobCompletionEvent(ev, woken, wake)
	if _, ok := woken["agentloop-acme-issue-42"]; !ok {
		t.Fatal("dedup entry should be set after a terminal wake")
	}

	handleJobCompletionEvent(k8s.JobEvent{Type: "DELETED", Job: ev.Job}, woken, wake)
	if _, ok := woken["agentloop-acme-issue-42"]; ok {
		t.Fatal("DELETED frame should drop the dedup entry")
	}

	// A fresh Job reusing the name wakes again after the GC.
	handleJobCompletionEvent(ev, woken, wake)
	if len(woke) != 2 {
		t.Fatalf("wake calls = %v, want 2 (before and after GC)", woke)
	}
}
