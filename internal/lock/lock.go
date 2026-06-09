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
)

// Info identifies the process that owns a lock.
type Info struct {
	PID int `json:"pid"`
	// Match is a substring expected in the owner's /proc/<pid>/cmdline.
	Match string `json:"match"`
	// Start is the owner's process start time (field 22 of /proc/<pid>/stat,
	// in clock ticks since boot). It disambiguates a recycled PID even when the
	// recycling process has a matching command line — notably the daemon, which
	// always runs as PID 1 named "agentloop", so a leftover pid:1 lock from a
	// previous (killed) daemon must not look alive to its successor. Zero (e.g.
	// from a lockfile written before this field existed, or a per-issue lock
	// whose owner start time was not recorded) disables the check.
	Start uint64 `json:"start,omitempty"`
}

// Self returns the Info for the current process, matching on its executable
// base name (used by the global lock).
func Self() (Info, error) {
	exe, err := os.Executable()
	if err != nil {
		return Info{}, err
	}
	pid := os.Getpid()
	info := Info{PID: pid, Match: filepath.Base(exe)}
	if start, ok := ProcStarttime(pid); ok {
		info.Start = start
	}
	return info, nil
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
	if !strings.Contains(cmdline, info.Match) {
		return false
	}
	// When the lock records the owner's start time, require the PID currently
	// in use to have the same start time. A mismatch means the PID was recycled
	// (by an unrelated process or by a later same-named process such as a
	// restarted daemon) and the lock is stale.
	if info.Start != 0 {
		start, ok := ProcStarttime(info.PID)
		if !ok || start != info.Start {
			return false
		}
	}
	return true
}

// ProcStarttime returns field 22 (starttime) of /proc/<pid>/stat, or false if
// the process does not exist or the field cannot be parsed. Exported so test
// helpers and other callers can record it alongside a PID they just launched
// without re-implementing the /proc parsing.
func ProcStarttime(pid int) (uint64, bool) {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0, false
	}
	s := string(b)
	// Field 2 (comm) is parenthesised and may itself contain spaces and
	// parentheses, so the space-separated fields that follow it begin after the
	// last ')'. fields[0] is then "state" (field 3); starttime is field 22.
	rparen := strings.LastIndexByte(s, ')')
	if rparen < 0 {
		return 0, false
	}
	fields := strings.Fields(s[rparen+1:])
	const starttimeIndex = 22 - 3 // 0-based index among fields after comm
	if len(fields) <= starttimeIndex {
		return 0, false
	}
	v, err := strconv.ParseUint(fields[starttimeIndex], 10, 64)
	if err != nil {
		return 0, false
	}
	return v, true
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
// writing; the per-issue agent lock is acquired once per dispatch and not
// raced against itself, so this is acceptable.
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
