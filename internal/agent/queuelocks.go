package agent

import (
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"time"
)

// acpx records the owner of a session's prompt queue as a lock file under
// $HOME/.acpx/queues/<key>.lock:
//
//	{"pid":47,"sessionId":"…","socketPath":"/tmp/acpx-9d50ea5a9c/….sock",
//	 "heartbeatAt":"2026-07-13T09:53:20.649Z","queueDepth":0}
//
// and decides whether that owner is usable with process.kill(pid, 0) plus a
// 15s heartbeat bound. All three of those — the pid, the socket, the lock —
// are machine-local concepts, but agentloop's workers run with $HOME on a
// PersistentVolume shared by every worker Pod (issue #811). The lock file
// therefore outlives the pod that wrote it, while the socket it names dies
// with that pod and the pid it names is re-used by an unrelated process in
// the next one. acpx then either believes a long-dead owner is alive and
// fails the run with "Session queue owner failed to start", or — when the
// heartbeat has aged out — SIGKILLs whatever process now holds that pid,
// which in a worker Pod can be acpx itself.
//
// So prune the locks acpx cannot reason about correctly before handing it
// control. The rule deliberately ignores the pid, which is the one field that
// lies across pods, and keys on reachability instead.

// queueOwnerStaleAfter mirrors acpx's QUEUE_OWNER_STALE_HEARTBEAT_MS. An owner
// heartbeats every 5s; acpx treats a lock older than this as dead, and so do
// we. Kept in sync deliberately: pruning a lock acpx would still consider live
// would race its owner.
const queueOwnerStaleAfter = 15 * time.Second

// queueOwnerLock is the subset of an acpx queue-owner lock file we read.
type queueOwnerLock struct {
	SocketPath  string `json:"socketPath"`
	HeartbeatAt string `json:"heartbeatAt"`
}

// pruneStaleQueueLocks deletes queue-owner locks under home that no live owner
// could be serving, and reports how many it removed. It is best-effort: a lock
// it cannot read or delete is left in place and logged, never fatal to the run.
//
// A lock is unreachable when either
//
//   - its socket is gone — nobody, in this pod or any other, can reach that
//     owner, whatever its pid says; or
//   - its heartbeat has aged past queueOwnerStaleAfter — no owner is running
//     anywhere.
//
// A live owner in *this* process's world always has its socket bound and its
// heartbeat refreshed every 5s, so it is never pruned: concurrent sessions on
// one machine (the `local` dispatcher) keep working. A lock left behind by a
// dead worker Pod always has a missing socket, so it always is.
func pruneStaleQueueLocks(home string, now time.Time) int {
	if home == "" {
		return 0
	}
	dir := filepath.Join(home, ".acpx", "queues")
	entries, err := os.ReadDir(dir)
	if err != nil {
		// No queue dir yet (fresh HOME) is the common case, not a problem.
		if !errors.Is(err, fs.ErrNotExist) {
			slog.Warn("acpx queue dir unreadable; skipping stale-lock prune", "component", "agent", "dir", dir, "err", err)
		}
		return 0
	}
	pruned := 0
	for _, e := range entries {
		if e.IsDir() || filepath.Ext(e.Name()) != ".lock" {
			continue
		}
		path := filepath.Join(dir, e.Name())
		reason, stale := staleLockReason(path, now)
		if !stale {
			continue
		}
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			slog.Warn("removing stale acpx queue lock failed", "component", "agent", "lock", path, "err", err)
			continue
		}
		pruned++
		slog.Info("pruned unreachable acpx queue lock", "component", "agent", "lock", path, "reason", reason)
	}
	return pruned
}

// staleLockReason reports whether the lock at path is unreachable, and why.
// An unparseable or unreadable lock counts as stale: acpx cannot use it
// either, and leaving it behind only invites the pid-reuse misfire above.
func staleLockReason(path string, now time.Time) (string, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "unreadable", true
	}
	var lock queueOwnerLock
	if err := json.Unmarshal(data, &lock); err != nil {
		return "unparseable", true
	}
	if lock.SocketPath == "" {
		return "no socket path", true
	}
	if _, err := os.Stat(lock.SocketPath); err != nil {
		// The socket died with the pod that bound it. Whatever the lock's pid
		// says, no one can reach this owner.
		return "socket missing", true
	}
	hb, err := time.Parse(time.RFC3339, lock.HeartbeatAt)
	if err != nil {
		return "unparseable heartbeat", true
	}
	if now.Sub(hb) > queueOwnerStaleAfter {
		return "heartbeat expired", true
	}
	return "", false
}
