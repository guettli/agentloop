package lock

import (
	"os"
	"path/filepath"
	"testing"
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

func TestSelfRecordsStart(t *testing.T) {
	self, err := Self()
	if err != nil {
		t.Fatalf("Self: %v", err)
	}
	if self.Start == 0 {
		t.Fatal("Self() should record a non-zero Start on Linux")
	}
}

// TestLiveFalseForReusedPID is the daemon-as-PID-1 regression: the lock names
// a live PID whose command line still matches (a successor daemon reusing the
// same PID and executable name), but the recorded start time differs, so the
// lock must be treated as stale rather than perpetually "live".
func TestLiveFalseForReusedPID(t *testing.T) {
	self, err := Self()
	if err != nil {
		t.Fatalf("Self: %v", err)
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
