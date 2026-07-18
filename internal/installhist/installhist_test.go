package installhist

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestRecordAppendsOnNewCommit asserts a new commit hash produces a new head
// row, and a Load on the same file returns it.
func TestRecordAppendsOnNewCommit(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, Filename)
	t0 := time.Date(2026, 7, 18, 12, 0, 0, 0, time.UTC)

	got, err := Record(path, "aaaa", "v0.1.0", "pod-1", t0)
	if err != nil {
		t.Fatalf("Record: %v", err)
	}
	if len(got) != 1 || got[0].Commit != "aaaa" || got[0].Version != "v0.1.0" || got[0].Host != "pod-1" {
		t.Fatalf("first Record wrong result: %+v", got)
	}
	if !got[0].FirstSeenAt.Equal(t0) {
		t.Errorf("firstSeenAt = %v, want %v", got[0].FirstSeenAt, t0)
	}

	// Load returns the same rows on a subsequent process boot.
	got, err = Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(got) != 1 || got[0].Commit != "aaaa" {
		t.Fatalf("Load after Record: %+v", got)
	}

	// A different commit appends a new head row.
	t1 := t0.Add(time.Hour)
	got, err = Record(path, "bbbb", "v0.1.1", "pod-2", t1)
	if err != nil {
		t.Fatalf("Record #2: %v", err)
	}
	if len(got) != 2 || got[0].Commit != "bbbb" || got[1].Commit != "aaaa" {
		t.Fatalf("second Record: %+v", got)
	}
}

// TestRecordNoOpOnSameCommit asserts a restart that reuses the same commit
// hash does not rewrite the file.
func TestRecordNoOpOnSameCommit(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, Filename)
	t0 := time.Date(2026, 7, 18, 12, 0, 0, 0, time.UTC)

	if _, err := Record(path, "aaaa", "v0.1.0", "pod-1", t0); err != nil {
		t.Fatalf("Record: %v", err)
	}
	first, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}

	// A same-commit call at a later timestamp must not touch the row's
	// FirstSeenAt or grow the file.
	got, err := Record(path, "aaaa", "v0.1.0", "pod-2", t0.Add(2*time.Hour))
	if err != nil {
		t.Fatalf("Record #2: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("no-op path should keep one row, got %+v", got)
	}
	if !got[0].FirstSeenAt.Equal(t0) {
		t.Errorf("firstSeenAt drifted to %v, want %v", got[0].FirstSeenAt, t0)
	}
	second, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if !second.ModTime().Equal(first.ModTime()) {
		t.Errorf("file was rewritten on no-op path (mtime %v -> %v)", first.ModTime(), second.ModTime())
	}
}

// TestLoadMissingIsEmpty guards the first-boot path: no file yet, no error.
func TestLoadMissingIsEmpty(t *testing.T) {
	dir := t.TempDir()
	got, err := Load(filepath.Join(dir, Filename))
	if err != nil {
		t.Fatalf("Load missing: %v", err)
	}
	if got != nil {
		t.Errorf("Load missing: want nil, got %+v", got)
	}
}

// TestRecordCap keeps the file bounded even after long rollover history.
func TestRecordCap(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, Filename)
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := range MaxEntries + 5 {
		commit := "commit-" + itoa(i)
		if _, err := Record(path, commit, "v0", "", base.Add(time.Duration(i)*time.Hour)); err != nil {
			t.Fatalf("Record %d: %v", i, err)
		}
	}
	got, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(got) != MaxEntries {
		t.Fatalf("len=%d, want %d", len(got), MaxEntries)
	}
	// Newest first, cap chops the oldest tail.
	if got[0].Commit != "commit-"+itoa(MaxEntries+4) {
		t.Errorf("head commit = %q, want commit-%d", got[0].Commit, MaxEntries+4)
	}
}

// TestRecordEmptyCommitIsNoOp: the callers pass buildinfo.Get().Commit, which
// is empty on `go run` from a tarball. Record should just report what's on
// disk instead of writing a blank row.
func TestRecordEmptyCommitIsNoOp(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, Filename)
	got, err := Record(path, "", "v0", "host", time.Now())
	if err != nil {
		t.Fatalf("Record: %v", err)
	}
	if got != nil {
		t.Errorf("Record with empty commit: want nil, got %+v", got)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("file created despite empty commit: %v", err)
	}
}

// itoa avoids a strconv import for a helper this test-only.
func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}
