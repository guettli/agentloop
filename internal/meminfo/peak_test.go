package meminfo

import (
	"os"
	"path/filepath"
	"testing"
)

// withPaths points the package's cgroup file vars at test-controlled paths and
// restores them when the test ends.
func withPaths(t *testing.T, v2, v1 string) {
	t.Helper()
	origV2, origV1 := cgroupV2PeakPath, cgroupV1PeakPath
	cgroupV2PeakPath, cgroupV1PeakPath = v2, v1
	t.Cleanup(func() {
		cgroupV2PeakPath, cgroupV1PeakPath = origV2, origV1
	})
}

func TestPeakRSSBytesPrefersCgroupV2(t *testing.T) {
	dir := t.TempDir()
	v2 := filepath.Join(dir, "memory.peak")
	v1 := filepath.Join(dir, "memory.max_usage_in_bytes")
	if err := os.WriteFile(v2, []byte("4000000000\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// A readable v1 file must be ignored while v2 is present.
	if err := os.WriteFile(v1, []byte("123\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	withPaths(t, v2, v1)

	got, src, err := PeakRSSBytes()
	if err != nil {
		t.Fatalf("PeakRSSBytes: %v", err)
	}
	if got != 4000000000 {
		t.Errorf("bytes = %d, want 4000000000", got)
	}
	if src != SourceCgroupV2 {
		t.Errorf("source = %q, want %q", src, SourceCgroupV2)
	}
}

func TestPeakRSSBytesFallsBackToCgroupV1(t *testing.T) {
	dir := t.TempDir()
	v1 := filepath.Join(dir, "memory.max_usage_in_bytes")
	if err := os.WriteFile(v1, []byte("2684354560"), 0o644); err != nil {
		t.Fatal(err)
	}
	// v2 path deliberately absent.
	withPaths(t, filepath.Join(dir, "missing-memory.peak"), v1)

	got, src, err := PeakRSSBytes()
	if err != nil {
		t.Fatalf("PeakRSSBytes: %v", err)
	}
	if got != 2684354560 {
		t.Errorf("bytes = %d, want 2684354560", got)
	}
	if src != SourceCgroupV1 {
		t.Errorf("source = %q, want %q", src, SourceCgroupV1)
	}
}

func TestPeakRSSBytesFallsBackToGetrusage(t *testing.T) {
	dir := t.TempDir()
	// Both cgroup files absent: getrusage is the last resort.
	withPaths(t, filepath.Join(dir, "no-v2"), filepath.Join(dir, "no-v1"))

	got, src, err := PeakRSSBytes()
	if err != nil {
		t.Fatalf("PeakRSSBytes: %v", err)
	}
	if src != SourceRUMaxRSS {
		t.Errorf("source = %q, want %q", src, SourceRUMaxRSS)
	}
	// The running test process has necessarily touched some memory.
	if got <= 0 {
		t.Errorf("bytes = %d, want > 0", got)
	}
}

func TestPeakRSSBytesIgnoresGarbledCgroupFile(t *testing.T) {
	dir := t.TempDir()
	v2 := filepath.Join(dir, "memory.peak")
	if err := os.WriteFile(v2, []byte("not-a-number\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// A garbled v2 file must fall through to getrusage, not error out.
	withPaths(t, v2, filepath.Join(dir, "no-v1"))

	_, src, err := PeakRSSBytes()
	if err != nil {
		t.Fatalf("PeakRSSBytes: %v", err)
	}
	if src != SourceRUMaxRSS {
		t.Errorf("source = %q, want %q (garbled v2 should fall through)", src, SourceRUMaxRSS)
	}
}

func TestFormatMiB(t *testing.T) {
	cases := []struct {
		bytes int64
		want  string
	}{
		{0, "0Mi"},
		{1024 * 1024, "1Mi"},
		{4000000000, "3814Mi"},
	}
	for _, c := range cases {
		if got := FormatMiB(c.bytes); got != c.want {
			t.Errorf("FormatMiB(%d) = %q, want %q", c.bytes, got, c.want)
		}
	}
}
