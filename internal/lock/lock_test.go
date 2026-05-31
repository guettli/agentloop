package lock

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// deadPID is a PID that is essentially certain not to exist in the test
// sandbox. Linux default pid_max is 32768; this is well above it.
const deadPID = 4000000

func TestSelfIsLive(t *testing.T) {
	self, err := Self()
	if err != nil {
		t.Fatalf("Self: %v", err)
	}
	if !Live(self) {
		t.Fatalf("Self() %+v should be Live", self)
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
	self, _ := Self()
	self.Match = "definitely-not-in-our-cmdline-xyz"
	if Live(self) {
		t.Fatal("matching PID but unmatched cmdline should not be Live")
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

func TestTryAcquireFreeThenHeld(t *testing.T) {
	path := filepath.Join(t.TempDir(), "global.lock")
	self, _ := Self()

	ok, err := TryAcquire(path, self)
	if err != nil || !ok {
		t.Fatalf("first TryAcquire = (%v, %v), want true", ok, err)
	}
	// Held by a live process (ourselves): second attempt fails.
	ok, err = TryAcquire(path, self)
	if err != nil || ok {
		t.Fatalf("second TryAcquire = (%v, %v), want false", ok, err)
	}
}

func TestTryAcquireReclaimsStale(t *testing.T) {
	path := filepath.Join(t.TempDir(), "global.lock")
	// Pre-populate with a dead owner.
	if err := Write(path, Info{PID: deadPID, Match: "agentloop"}); err != nil {
		t.Fatal(err)
	}
	self, _ := Self()
	ok, err := TryAcquire(path, self)
	if err != nil || !ok {
		t.Fatalf("TryAcquire stale = (%v, %v), want true", ok, err)
	}
	got, _, _ := Read(path)
	if got.PID != self.PID {
		t.Fatalf("lock not reclaimed: owner PID = %d", got.PID)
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

func TestReadBootTimeParsesProcStat(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stat")
	if err := os.WriteFile(path, []byte("cpu  1 2 3\nbtime 1700000000\nprocesses 42\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := readBootTime(path)
	if err != nil {
		t.Fatalf("readBootTime: %v", err)
	}
	if want := time.Unix(1700000000, 0); !got.Equal(want) {
		t.Fatalf("readBootTime = %v, want %v", got, want)
	}
}

func TestReadBootTimeMissingLine(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stat")
	if err := os.WriteFile(path, []byte("cpu  1 2 3\nprocesses 42\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := readBootTime(path); err == nil {
		t.Fatal("readBootTime without btime should error")
	}
}

func TestBootTimeReadsProcStat(t *testing.T) {
	// Sanity check on real /proc/stat: agentloop targets Linux, so this must
	// succeed and yield a plausible boot time (in the past, not zero).
	got, err := BootTime()
	if err != nil {
		t.Fatalf("BootTime: %v", err)
	}
	if got.IsZero() || got.After(time.Now()) {
		t.Fatalf("BootTime = %v, want a non-zero past time", got)
	}
}

func TestWrittenBeforeBoot(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lock")
	if err := Write(path, Info{PID: 1, Match: "x"}); err != nil {
		t.Fatal(err)
	}
	// Force mtime to a known instant so the comparison is deterministic.
	mtime := time.Unix(1_000_000, 0)
	if err := os.Chtimes(path, mtime, mtime); err != nil {
		t.Fatal(err)
	}
	// Boot after the lock was written: written-before-boot is true (reboot
	// classification).
	before, err := WrittenBeforeBoot(path, mtime.Add(time.Hour))
	if err != nil || !before {
		t.Fatalf("WrittenBeforeBoot(after) = (%v, %v), want (true, nil)", before, err)
	}
	// Boot before the lock was written: false (the lock survived no reboot —
	// the agent crashed under the current boot).
	before, err = WrittenBeforeBoot(path, mtime.Add(-time.Hour))
	if err != nil || before {
		t.Fatalf("WrittenBeforeBoot(before) = (%v, %v), want (false, nil)", before, err)
	}
	// Missing file is reported as not-before (no surviving lock).
	missing, err := WrittenBeforeBoot(filepath.Join(t.TempDir(), "absent"), mtime.Add(time.Hour))
	if err != nil || missing {
		t.Fatalf("WrittenBeforeBoot(missing) = (%v, %v), want (false, nil)", missing, err)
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
	self, _ := Self()
	if _, err := TryAcquire(path, self); err == nil {
		t.Fatal("TryAcquire on corrupt lock should error")
	}
}
