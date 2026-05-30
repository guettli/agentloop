// Package lock implements the PID + executable-name lockfiles described in
// README "Locking and crash recovery".
//
// A lock records the PID and executable base name of the owning process. It is
// considered stale (and may be reclaimed) when no process with that PID exists,
// or the process with that PID has a different executable name (the PID was
// recycled). This makes a kill -9 or crash recoverable on the next cron tick.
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
	"strings"
)

// Info identifies the process that owns a lock.
type Info struct {
	PID     int    `json:"pid"`
	ExeName string `json:"exeName"`
}

// Self returns the Info for the current process.
func Self() (Info, error) {
	exe, err := os.Executable()
	if err != nil {
		return Info{}, err
	}
	return Info{PID: os.Getpid(), ExeName: filepath.Base(exe)}, nil
}

// Live reports whether the process described by info is currently running with
// the expected executable name.
func Live(info Info) bool {
	if info.PID <= 0 {
		return false
	}
	name, ok := procExeName(info.PID)
	if !ok {
		return false
	}
	return name == info.ExeName
}

// ExeName returns the executable base name of a running process, or false if
// the process does not exist. Callers record this at start time so a later
// liveness check can detect a recycled PID (different executable).
func ExeName(pid int) (string, bool) {
	return procExeName(pid)
}

// procExeName returns the executable base name of a running process, or false
// if the process does not exist (or is not inspectable).
func procExeName(pid int) (string, bool) {
	target, err := os.Readlink(fmt.Sprintf("/proc/%d/exe", pid))
	if err != nil {
		return "", false
	}
	// A running process whose binary was replaced/removed shows a
	// " (deleted)" suffix; strip it before comparing.
	target = strings.TrimSuffix(target, " (deleted)")
	return filepath.Base(target), true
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
		tmp.Close()
		os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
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
