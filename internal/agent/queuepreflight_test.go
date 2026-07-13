package agent

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// TestPreflightQueueDirNamesAChmodFailure is the issue #815 regression test.
//
// The 2026-07-12/13 outage was a chmod EPERM on the acpx queue directory, and
// every artefact it produced was silent about that: acpx spawns its queue owner
// with stdio:"ignore" and reports a timeout ("Session queue owner failed to
// start"), the worker logged "exit status 1", and the only stderr line was a
// cosmetic banner that prints on successful runs too. The preflight exists so
// that failure names itself.
//
// The condition it must catch is subtle: the directory IS writable by us — we
// can create and delete lock files in it all day — and yet acpx dies, because
// it chmods the directory, and chmod is the owner's privilege alone. A probe
// that only wrote a file would have declared this directory healthy.
func TestPreflightQueueDirNamesAChmodFailure(t *testing.T) {
	home := t.TempDir()
	queues := filepath.Join(home, ".acpx", "queues")

	// The real condition — a root-owned emptyDir that we may write to but not
	// chmod — cannot be built by an unprivileged test: every directory it
	// creates, it owns. So make chmod fail the way the kernel did, and leave the
	// directory itself perfectly writable, which is the whole trap: a probe that
	// wrote a lock file here would have reported the queue dir healthy.
	queueChmod = func(string, os.FileMode) error { return syscall.EPERM }
	t.Cleanup(func() { queueChmod = os.Chmod })

	err := preflightQueueDir(home)
	if err == nil {
		t.Fatal("preflight passed a queue dir that acpx cannot chmod — the run would die at queue-owner startup " +
			"with no explanation, which is exactly the outage this guards (#815)")
	}
	msg := err.Error()
	for _, want := range []string{
		queues,                // which directory
		"chmod",               // which operation
		"Session queue owner", // the acpx error this pre-empts, so the two are searchable together
		"uid",                 // who owns it, versus who we are
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("preflight error must mention %q so the cause is readable without a debugger; got: %s", want, msg)
		}
	}
}

// A healthy queue dir must pass silently — including the ordinary case where it
// does not exist yet and acpx would create it.
func TestPreflightQueueDirPassesHealthyDir(t *testing.T) {
	home := t.TempDir()
	if err := preflightQueueDir(home); err != nil {
		t.Errorf("a fresh HOME must preflight clean (acpx creates the dir itself): %v", err)
	}
	// Second call: now the directory exists and is 0700, the steady state.
	if err := preflightQueueDir(home); err != nil {
		t.Errorf("an existing 0700 queue dir must preflight clean: %v", err)
	}
	if _, err := os.Stat(filepath.Join(home, ".acpx", "queues")); err != nil {
		t.Errorf("preflight should leave the queue dir in place: %v", err)
	}
}

// Without HOME acpx uses the process's own home; there is nothing to check and
// the preflight must not invent a failure.
func TestPreflightQueueDirWithoutHome(t *testing.T) {
	if err := preflightQueueDir(""); err != nil {
		t.Errorf("no HOME must not fail the preflight: %v", err)
	}
}
