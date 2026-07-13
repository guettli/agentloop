package agent

import (
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// writeLock writes an acpx-shaped queue-owner lock file and returns its path.
func writeLock(t *testing.T, home, name string, lock map[string]any) string {
	t.Helper()
	dir := filepath.Join(home, ".acpx", "queues")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(lock)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// liveSocket binds a real unix socket, so a lock can point at something that
// actually exists — the "owner is alive in this pod" case.
func liveSocket(t *testing.T, dir string) string {
	t.Helper()
	// Unix socket paths are length-limited (~104 bytes), and t.TempDir() paths
	// are long, so keep the name short.
	path := filepath.Join(dir, "s.sock")
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Skipf("cannot bind unix socket in this environment: %v", err)
	}
	t.Cleanup(func() { _ = l.Close() })
	return path
}

// TestPruneStaleQueueLocksDropsUnreachableOwners is the issue #811 regression
// test. acpx records a queue owner as {pid, socketPath, heartbeatAt} under
// $HOME/.acpx/queues, and our workers put $HOME on a PV shared by every worker
// Pod — so a lock outlives the pod that wrote it while its socket dies with
// that pod and its pid gets recycled by an unrelated process in the next one.
// acpx then reads a dead owner as live (failing the run with "Session queue
// owner failed to start") or SIGKILLs whatever now holds that pid.
//
// The prune must therefore ignore the pid entirely — it is the field that lies
// across pods — and drop any owner nothing could reach.
func TestPruneStaleQueueLocksDropsUnreachableOwners(t *testing.T) {
	home := t.TempDir()
	sockDir := t.TempDir()
	now := time.Now()

	// The outage's exact shape: a lock left by a dead worker Pod, naming a pid
	// that IS alive in this process's namespace (our own), and a socket that
	// died with that pod. acpx would call this owner "alive" and hang the run.
	foreign := writeLock(t, home, "foreign.lock", map[string]any{
		"pid":         os.Getpid(),
		"sessionId":   "aa8c5243",
		"socketPath":  filepath.Join(sockDir, "gone.sock"),
		"heartbeatAt": now.Add(-2 * time.Second).UTC().Format(time.RFC3339),
	})

	// A dead owner whose heartbeat has aged out. acpx would "retire" this one
	// by SIGKILLing its pid — which here is a live, unrelated process.
	expired := writeLock(t, home, "expired.lock", map[string]any{
		"pid":         os.Getpid(),
		"sessionId":   "b1b1",
		"socketPath":  liveSocket(t, sockDir),
		"heartbeatAt": now.Add(-time.Hour).UTC().Format(time.RFC3339),
	})

	// A genuinely live owner in this pod: socket bound, heartbeat fresh. It
	// must survive — concurrent sessions on one machine still work.
	liveDir := t.TempDir()
	live := writeLock(t, home, "live.lock", map[string]any{
		"pid":         os.Getpid(),
		"sessionId":   "c2c2",
		"socketPath":  liveSocket(t, liveDir),
		"heartbeatAt": now.Add(-3 * time.Second).UTC().Format(time.RFC3339),
	})

	if got := pruneStaleQueueLocks(home, now); got != 2 {
		t.Errorf("pruned %d locks, want 2 (the dead-pod lock and the expired one)", got)
	}
	if _, err := os.Stat(foreign); !os.IsNotExist(err) {
		t.Error("a lock whose socket is gone must be pruned, however alive its pid looks (#811)")
	}
	if _, err := os.Stat(expired); !os.IsNotExist(err) {
		t.Error("a lock whose heartbeat has expired must be pruned before acpx SIGKILLs its recycled pid (#811)")
	}
	if _, err := os.Stat(live); err != nil {
		t.Error("a live owner — socket bound, heartbeat fresh — must NOT be pruned; concurrent local sessions depend on it")
	}
}

// TestPruneStaleQueueLocksTolerates covers the boring paths: no queue dir at
// all (a fresh HOME — by far the common case) and junk in the directory. The
// prune is best-effort and must never be the thing that fails a run.
func TestPruneStaleQueueLocksTolerates(t *testing.T) {
	if got := pruneStaleQueueLocks(t.TempDir(), time.Now()); got != 0 {
		t.Errorf("a HOME with no .acpx/queues must prune nothing, got %d", got)
	}
	if got := pruneStaleQueueLocks("", time.Now()); got != 0 {
		t.Errorf("an empty HOME must prune nothing, got %d", got)
	}

	home := t.TempDir()
	dir := filepath.Join(home, ".acpx", "queues")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	// Not JSON, and not even a .lock: only the former is ours to clean up.
	if err := os.WriteFile(filepath.Join(dir, "garbage.lock"), []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	keep := filepath.Join(dir, "notes.txt")
	if err := os.WriteFile(keep, []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := pruneStaleQueueLocks(home, time.Now()); got != 1 {
		t.Errorf("an unparseable lock must be pruned (acpx cannot use it either), got %d", got)
	}
	if _, err := os.Stat(keep); err != nil {
		t.Error("a non-.lock file must be left alone")
	}
}
