package webui

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/guettli/agentloop/internal/k8s"
)

// The idle timer (#1551 stage C): a workspace with no open SSH tunnel whose
// last activity is older than Config.WorkspaceIdleTimeout is paused; its
// PVC keeps the state, and the next connect resumes it.
//
// Activity is the daemon's own count of open tunnels plus the time the last
// one closed, kept in memory and on the claim (agentloop.io/last-active), so
// a daemon restart does not make every workspace idle at once. An open
// tunnel, e.g. a VS Code window left open, counts as activity however long
// it is quiet; tunnels of a sleeping laptop end through the WebSocket pings.
//
// The counts are per daemon: with more than one replica serving tunnels, one
// replica could pause a workspace another has a tunnel to. The daemon runs
// as a single replica.
type workspaceActivity struct {
	mu      sync.Mutex
	started time.Time
	open    map[string]int       // loop/name → open tunnels
	last    map[string]time.Time // loop/name → last tunnel end
	// ephemeral are workspaces that cannot be paused (state on emptyDir);
	// remembered so the timer does not ask again every minute.
	ephemeral map[string]bool
}

func newWorkspaceActivity(now time.Time) *workspaceActivity {
	return &workspaceActivity{started: now, open: map[string]int{}, last: map[string]time.Time{}, ephemeral: map[string]bool{}}
}

func activityKey(loop, name string) string { return loop + "/" + name }

// tunnelBegin counts a tunnel to workspace name of loop as open and returns
// the function that ends it. It is called before the workspace is looked up,
// under the lock the idle timer decides under, so a workspace is never paused
// between the two. end(active) with active true (the owner's tunnel to an
// existing workspace) records the time, in memory and on the claim; a
// refused attempt (someone else, an unknown name) leaves no trace, so it
// cannot keep another user's workspace awake.
func (s *Server) tunnelBegin(loop, name string) (end func(active bool)) {
	a := s.wsActivity
	key := activityKey(loop, name)
	a.mu.Lock()
	a.open[key]++
	a.mu.Unlock()
	return func(active bool) {
		now := s.now()
		a.mu.Lock()
		a.open[key]--
		if a.open[key] <= 0 {
			delete(a.open, key)
		}
		if active {
			a.last[key] = now
		}
		a.mu.Unlock()
		if !active || s.cfg.Workspaces == nil {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := s.cfg.Workspaces.MarkActive(ctx, name, now); err != nil && !k8s.IsNotFound(err) {
			slog.Warn("record workspace activity", "component", "webui", "workspace", name, "err", err)
		}
	}
}

// RunWorkspaceIdle pauses idle workspaces every minute until ctx ends. It
// does nothing without workspaces or with a timeout of 0.
func (s *Server) RunWorkspaceIdle(ctx context.Context) {
	if s.cfg.Workspaces == nil || s.cfg.WorkspaceIdleTimeout <= 0 {
		return
	}
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.suspendIdleWorkspaces(ctx)
		}
	}
}

func (s *Server) suspendIdleWorkspaces(ctx context.Context) {
	list, err := s.cfg.Workspaces.ListAll(ctx)
	if err != nil {
		slog.WarnContext(ctx, "idle workspaces: list", "component", "webui", "err", err)
		return
	}
	a := s.wsActivity
	now := s.now()
	// Forget workspaces that are gone, so the maps do not grow forever.
	seen := make(map[string]bool, len(list))
	for _, w := range list {
		seen[activityKey(w.Loop, w.Name)] = true
	}
	a.mu.Lock()
	for key := range a.last {
		if !seen[key] {
			delete(a.last, key)
		}
	}
	for key := range a.ephemeral {
		if !seen[key] {
			delete(a.ephemeral, key)
		}
	}
	a.mu.Unlock()
	for _, w := range list {
		// Paused already, or not up (starting, or stuck: nothing to pause
		// safely before it ran).
		if w.Suspended || !w.Ready || w.Sandbox == "" {
			continue
		}
		key := activityKey(w.Loop, w.Name)
		a.mu.Lock()
		last := latest(w.Created, w.LastActive, a.last[key], a.started)
		idle := a.open[key] == 0 && !a.ephemeral[key] && now.Sub(last) >= s.cfg.WorkspaceIdleTimeout
		if !idle {
			a.mu.Unlock()
			continue
		}
		// Suspend under the lock: a tunnel that starts now waits for it and
		// then finds the workspace paused, which it resumes. The lock covers
		// every workspace's tunnels, so the call gets a deadline: a hung API
		// server must not stall all SSH connects.
		sctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		err := s.cfg.Workspaces.Suspend(sctx, w.Loop, w.Name)
		cancel()
		if errors.Is(err, k8s.ErrWorkspaceNotPersistent) {
			a.ephemeral[key] = true
		}
		a.mu.Unlock()
		switch {
		case err == nil:
			slog.InfoContext(ctx, "workspace paused after idle time", "component", "webui", "loop", w.Loop, "workspace", w.Name,
				"idle_since", last.UTC().Format(time.RFC3339))
		case errors.Is(err, k8s.ErrWorkspaceNotPersistent), errors.Is(err, k8s.ErrWorkspaceNotFound):
		default:
			slog.WarnContext(ctx, "idle workspaces: suspend", "component", "webui", "workspace", w.Name, "err", err)
		}
	}
}

func latest(ts ...time.Time) time.Time {
	var out time.Time
	for _, t := range ts {
		if t.After(out) {
			out = t
		}
	}
	return out
}
