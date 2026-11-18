package lock

import (
	"os"
	"path/filepath"
	"testing"
)

// deadPID is a PID that is essentially certain not to exist in the test
// sandbox. Linux default pid_max is 32768; this is well above it.
const deadPID = 4000000

// selfInfo builds the Info a live lock owned by this test process would carry:
// our PID, a Match that appears in our own /proc cmdline (the test binary's
// base name), and our real start time.
func selfInfo() Info {
	pid := os.Getpid()
	info := Info{PID: pid, Match: filepath.Base(os.Args[0])}
	if start, ok := ProcStarttime(pid); ok {
		info.Start = start
	}
	return info
}

func TestLiveTrueForCurrentProcess(t *testing.T) {
	self := selfInfo()
	if !Live(self) {
		t.Fatalf("current process %+v should be Live", self)
	}
}

func TestLiveFalseForDeadPID(t *testing.T) {
	if Live(Info{PID: deadPID, Match: "whatever"}) {
		t.Fatal("dead PID should not be Live")
	}
	if Live(Info{PID: 0, Match: "x"}) {
		t.Fatal("PID 0 should not be Live")
	}
	if Live(Info{PID: 1, Match: ""}) {
		t.Fatal("empty Match should not be Live")
	}
}

func TestLiveFalseForUnmatchedCmdline(t *testing.T) {
	self := selfInfo()
	self.Match = "definitely-not-in-our-cmdline-xyz"
	if Live(self) {
		t.Fatal("matching PID but unmatched cmdline should not be Live")
	}
}

func TestProcStarttime(t *testing.T) {
	start, ok := ProcStarttime(os.Getpid())
	if !ok || start == 0 {
		t.Fatalf("ProcStarttime(self) = (%d, %v), want non-zero, true", start, ok)
	}
	if _, ok := ProcStarttime(deadPID); ok {
		t.Fatal("ProcStarttime(dead PID) should report false")
	}
}

// TestLiveFalseForReusedPID is the daemon-as-PID-1 regression: the lock names
// a live PID whose command line still matches (a successor daemon reusing the
// same PID and executable name), but the recorded start time differs, so the
// lock must be treated as stale rather than perpetually "live".
func TestLiveFalseForReusedPID(t *testing.T) {
	self := selfInfo()
	if self.Start == 0 {
		t.Fatal("expected a non-zero Start for the current process on Linux")
	}
	stale := self
	stale.Start = self.Start + 1 // start time of an earlier process at this PID
	if Live(stale) {
		t.Fatal("matching PID/cmdline but mismatched start time should not be Live")
	}
}

func TestReadWriteRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lock")
	if _, ok, err := Read(path); err != nil || ok {
		t.Fatalf("Read missing = (_, %v, %v)", ok, err)
	}
	want := Info{PID: 1234, Match: "acpx"}
	if err := Write(path, want); err != nil {
		t.Fatalf("Write: %v", err)
	}
	got, ok, err := Read(path)
	if err != nil || !ok || got != want {
		t.Fatalf("Read = (%+v, %v, %v)", got, ok, err)
	}
}

func TestReleaseIdempotent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lock")
	_ = Write(path, Info{PID: 1, Match: "x"})
	if err := Release(path); err != nil {
		t.Fatalf("Release: %v", err)
	}
	if err := Release(path); err != nil {
		t.Fatalf("Release missing: %v", err)
	}
}

func TestCorruptLockIsError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lock")
	if err := os.WriteFile(path, []byte("not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Read(path); err == nil {
		t.Fatal("corrupt lock should error")
	}
}

func TestRunning(t *testing.T) {
	if !Running(Info{Match: "agentloop-demo-issue-5-run-x"}) {
		t.Error("Kubernetes lock (no PID) not running")
	}
	if Running(Info{PID: 999999999, Match: "x"}) {
		t.Error("dead PID running")
	}
	self := Info{PID: os.Getpid(), Match: filepath.Base(os.Args[0])}
	if !Running(self) {
		t.Error("live process not running")
	}
}
