package webui

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/guettli/agentloop/internal/k8s"
)

func TestSuspendIdleWorkspaces(t *testing.T) {
	s, _ := newTestServer(t)
	now := time.Date(2026, 11, 19, 12, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }
	s.wsActivity = newWorkspaceActivity(now.Add(-24 * time.Hour)) // daemon up for a day
	s.cfg.WorkspaceIdleTimeout = 2 * time.Hour
	old := now.Add(-5 * time.Hour)
	ws := func(name string, mod func(*k8s.Workspace)) k8s.Workspace {
		w := k8s.Workspace{Name: name, Loop: "demo", Ready: true, Sandbox: name, Created: old}
		if mod != nil {
			mod(&w)
		}
		return w
	}
	fake := &fakeWorkspaces{all: []k8s.Workspace{
		ws("idle", nil),
		ws("recent-annotation", func(w *k8s.Workspace) { w.LastActive = now.Add(-time.Hour) }),
		ws("new", func(w *k8s.Workspace) { w.Created = now.Add(-30 * time.Minute) }),
		ws("paused", func(w *k8s.Workspace) { w.Suspended = true; w.Ready = false }),
		ws("starting", func(w *k8s.Workspace) { w.Ready = false }),
		ws("open-tunnel", nil),
		ws("recent-in-memory", nil),
	}}
	s.cfg.Workspaces = fake
	endOpen := s.tunnelBegin("demo", "open-tunnel") // still open
	s.tunnelBegin("demo", "recent-in-memory")(true) // closed just now
	s.tunnelBegin("demo", "idle")(false)            // someone else's refused attempt
	fake.marked = nil

	s.suspendIdleWorkspaces(context.Background())
	if fmt.Sprint(fake.suspended) != "[demo idle]" {
		t.Errorf("suspended %v", fake.suspended)
	}

	// After a daemon restart nothing is idle before a full timeout has
	// passed since the start: the open tunnels the old daemon saw are gone.
	fake.suspended = nil
	s.wsActivity = newWorkspaceActivity(now.Add(-time.Hour))
	s.suspendIdleWorkspaces(context.Background())
	if len(fake.suspended) != 0 {
		t.Errorf("after restart: %v", fake.suspended)
	}
	endOpen(true)
}

func TestSuspendIdleSkipsEphemeralAndHoldsLock(t *testing.T) {
	s, _ := newTestServer(t)
	now := time.Date(2026, 11, 19, 12, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }
	s.wsActivity = newWorkspaceActivity(now.Add(-24 * time.Hour))
	s.cfg.WorkspaceIdleTimeout = time.Hour
	fake := &fakeWorkspaces{all: []k8s.Workspace{{Name: "old", Loop: "demo", Ready: true, Sandbox: "old", Created: now.Add(-48 * time.Hour)}}}
	s.cfg.Workspaces = fake

	// A tunnel that starts while the timer suspends waits for the lock: the
	// timer decides and suspends in one step.
	locked := false
	fake.onSuspend = func() {
		locked = !s.wsActivity.mu.TryLock()
		if !locked {
			s.wsActivity.mu.Unlock()
		}
	}
	s.suspendIdleWorkspaces(context.Background())
	if !locked {
		t.Error("Suspend ran without the activity lock")
	}

	// A workspace on emptyDir is asked once, then left alone.
	fake.onSuspend = nil
	fake.suspended = nil
	fake.stateErr = k8s.ErrWorkspaceNotPersistent
	calls := 0
	fake.onSuspend = func() { calls++ }
	s.suspendIdleWorkspaces(context.Background())
	s.suspendIdleWorkspaces(context.Background())
	if calls != 1 {
		t.Errorf("ephemeral workspace asked %d times", calls)
	}
}

func TestTunnelBeginMarksActive(t *testing.T) {
	s, _ := newTestServer(t)
	now := time.Date(2026, 11, 19, 12, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }
	fake := &fakeWorkspaces{}
	s.cfg.Workspaces = fake
	end := s.tunnelBegin("demo", "ws-1")
	if s.wsActivity.open["demo/ws-1"] != 1 {
		t.Fatalf("open %v", s.wsActivity.open)
	}
	end(true)
	if _, ok := s.wsActivity.open["demo/ws-1"]; ok || !s.wsActivity.last["demo/ws-1"].Equal(now) {
		t.Errorf("after end: open %v last %v", s.wsActivity.open, s.wsActivity.last)
	}
	if fmt.Sprint(fake.markedList()) != "[ws-1 2026-11-19T12:00:00Z]" {
		t.Errorf("marked %v", fake.markedList())
	}
}

// A refused attempt (not the owner, unknown workspace) counts while it runs
// but leaves no activity behind, and gone workspaces are forgotten.
func TestTunnelRefusedLeavesNoTrace(t *testing.T) {
	s, _ := newTestServer(t)
	fake := &fakeWorkspaces{}
	s.cfg.Workspaces = fake
	end := s.tunnelBegin("demo", "ws-x")
	end(false)
	if len(fake.markedList()) != 0 || !s.wsActivity.last["demo/ws-x"].IsZero() {
		t.Errorf("refused attempt recorded: %v %v", fake.markedList(), s.wsActivity.last)
	}
	s.tunnelBegin("demo", "gone")(true)
	s.cfg.WorkspaceIdleTimeout = time.Hour
	fake.all = nil
	s.suspendIdleWorkspaces(context.Background())
	if _, ok := s.wsActivity.last["demo/gone"]; ok {
		t.Error("gone workspace not pruned")
	}
}
