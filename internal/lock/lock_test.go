package lock

import (
	"os"
	"path/filepath"
	"testing"
)

// deadPID is a PID that is essentially certain not to exist in the test
// sandbox. Linux default pid_max is 32768; this is well above it.
const deadPID = 4000000

func TestExeNameOfSelf(t *testing.T) {
	self, _ := Self()
	name, ok := ExeName(self.PID)
	if !ok || name != self.ExeName {
		t.Fatalf("ExeName(self) = (%q, %v), want %q", name, ok, self.ExeName)
	}
	if _, ok := ExeName(deadPID); ok {
		t.Fatal("ExeName(deadPID) should be false")
	}
}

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
	if Live(Info{PID: deadPID, ExeName: "whatever"}) {
		t.Fatal("dead PID should not be Live")
	}
	if Live(Info{PID: 0, ExeName: "x"}) {
		t.Fatal("PID 0 should not be Live")
	}
}

func TestLiveFalseForWrongExeName(t *testing.T) {
	self, _ := Self()
	self.ExeName = "definitely-not-the-test-binary"
	if Live(self) {
		t.Fatal("matching PID but wrong exe name should not be Live")
	}
}

func TestReadWriteRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "lock")
	if _, ok, err := Read(path); err != nil || ok {
		t.Fatalf("Read missing = (_, %v, %v)", ok, err)
	}
	want := Info{PID: 1234, ExeName: "acpx"}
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
	if err := Write(path, Info{PID: deadPID, ExeName: "agentloop"}); err != nil {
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
	_ = Write(path, Info{PID: 1, ExeName: "x"})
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
