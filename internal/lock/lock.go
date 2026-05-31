// Package lock implements the PID-based lockfiles described in README
// "Locking and crash recovery".
//
// A lock records the owner PID and a Match string expected to appear in that
// process's command line (/proc/<pid>/cmdline). It is considered stale (and may
// be reclaimed) when no process with that PID exists, or the process with that
// PID has a command line that does not contain Match (the PID was recycled by
// an unrelated process). Using a command-line substring — for the per-issue
// agent lock, the unique run prompt path — avoids false "still alive" results
// that a bare PID check would give after recycling, and works even though acpx
// is an interpreted CLI (the process is "node", not "acpx").
//
// The implementation is Linux-specific (it reads /proc), matching the
// documented deployment target.
package lock

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Info identifies the process that owns a lock.
type Info struct {
	PID int `json:"pid"`
	// Match is a substring expected in the owner's /proc/<pid>/cmdline.
	Match string `json:"match"`
}

// Self returns the Info for the current process, matching on its executable
// base name (used by the global lock).
func Self() (Info, error) {
	exe, err := os.Executable()
	if err != nil {
		return Info{}, err
	}
	return Info{PID: os.Getpid(), Match: filepath.Base(exe)}, nil
}

// Live reports whether the process described by info is currently running and
// its command line still contains info.Match.
func Live(info Info) bool {
	if info.PID <= 0 || info.Match == "" {
		return false
	}
	cmdline, ok := procCmdline(info.PID)
	if !ok {
		return false
	}
	return strings.Contains(cmdline, info.Match)
}

// procCmdline returns the command line of a running process as a space-joined
// string, or false if the process does not exist.
func procCmdline(pid int) (string, bool) {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
	if err != nil {
		return "", false
	}
	// /proc/<pid>/cmdline is NUL-separated argv.
	return strings.ReplaceAll(string(b), "\x00", " "), true
}

// Read returns the lock Info at path. The bool is false if no lockfile exists.
func Read(path string) (Info, bool, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return Info{}, false, nil
	}
	if err != nil {
		return Info{}, false, err
	}
	var info Info
	if err := json.Unmarshal(b, &info); err != nil {
		return Info{}, false, fmt.Errorf("corrupt lock %s: %w", path, err)
	}
	return info, true, nil
}

// Write atomically writes info to the lockfile at path.
func Write(path string, info Info) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	b, err := json.Marshal(info)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".lock-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(b); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return os.Rename(tmpName, path)
}

// IsHeldLive reads the lock at path and reports whether its owner is alive.
func IsHeldLive(path string) (Info, bool, error) {
	info, ok, err := Read(path)
	if err != nil || !ok {
		return Info{}, false, err
	}
	return info, Live(info), nil
}

// TryAcquire takes the lock at path for self. It succeeds (true) when the lock
// is free or stale, writing self as the new owner. It fails (false) when the
// lock is held by a live process. A corrupt lockfile is an error rather than a
// silent reclaim.
//
// There is a small time-of-check/time-of-use window between reading and
// writing; for agentloop's single-host, minutes-apart cron model this is
// acceptable.
func TryAcquire(path string, self Info) (bool, error) {
	info, ok, err := Read(path)
	if err != nil {
		return false, err
	}
	if ok && Live(info) {
		return false, nil
	}
	if err := Write(path, self); err != nil {
		return false, err
	}
	return true, nil
}

// Release removes the lockfile. Removing a missing lock is not an error.
func Release(path string) error {
	err := os.Remove(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

// bootTime caches the parsed /proc/stat btime for the lifetime of the process.
// Boot time is constant within a process, so reading /proc/stat once per
// invocation is enough.
var (
	bootTimeOnce sync.Once
	bootTimeVal  time.Time
	bootTimeErr  error
)

// BootTime returns the host's last-boot wallclock time, parsed from the
// `btime <unix-seconds>` line of /proc/stat. The result is cached for the
// process lifetime.
func BootTime() (time.Time, error) {
	bootTimeOnce.Do(func() {
		bootTimeVal, bootTimeErr = readBootTime("/proc/stat")
	})
	return bootTimeVal, bootTimeErr
}

func readBootTime(path string) (time.Time, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return time.Time{}, err
	}
	for _, line := range strings.Split(string(b), "\n") {
		if !strings.HasPrefix(line, "btime ") {
			continue
		}
		secs, err := strconv.ParseInt(strings.TrimSpace(strings.TrimPrefix(line, "btime ")), 10, 64)
		if err != nil {
			return time.Time{}, fmt.Errorf("parse btime in %s: %w", path, err)
		}
		return time.Unix(secs, 0), nil
	}
	return time.Time{}, fmt.Errorf("no btime line in %s", path)
}

// WrittenBeforeBoot reports whether the file at path was last modified before
// the given boot time. It is used to distinguish a stale lock left by a host
// reboot (file written before boot) from one left by a crashed agent (file
// written after boot). A missing file is reported as (false, nil) — the caller
// should treat that as "no surviving lock", not as a reboot.
//
// The boot time is taken as a parameter rather than read from /proc/stat here
// so the caller controls the time source (the loop runner injects BootTime via
// the same Now-style hook it uses for the wallclock, keeping tests hermetic).
func WrittenBeforeBoot(path string, boot time.Time) (bool, error) {
	st, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return st.ModTime().Before(boot), nil
}
