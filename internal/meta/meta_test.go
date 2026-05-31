package meta

import (
	"path/filepath"
	"testing"
	"time"
)

func newStore(t *testing.T) *Store {
	t.Helper()
	return New(filepath.Join(t.TempDir(), "1234.meta"))
}

func TestKeyValueRoundTrip(t *testing.T) {
	s := newStore(t)

	if _, ok, err := s.Get("missing"); err != nil || ok {
		t.Fatalf("Get missing = (_, %v, %v)", ok, err)
	}

	if err := s.Set("status", "running"); err != nil {
		t.Fatalf("Set: %v", err)
	}
	val, ok, err := s.Get("status")
	if err != nil || !ok || val != "running" {
		t.Fatalf("Get = (%q, %v, %v)", val, ok, err)
	}

	if err := s.Delete("status"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, ok, _ := s.Get("status"); ok {
		t.Fatal("key should be gone after Delete")
	}
	// Deleting a missing key is fine.
	if err := s.Delete("status"); err != nil {
		t.Fatalf("Delete missing: %v", err)
	}
}

func TestInvalidKeys(t *testing.T) {
	s := newStore(t)
	for _, k := range []string{"", "a/b", "..", "run-x"} {
		if err := s.Set(k, "v"); err == nil {
			t.Errorf("Set(%q) should fail", k)
		}
	}
}

func TestRunStartsAndRateLimit(t *testing.T) {
	s := newStore(t)
	now := time.Date(2026, 5, 30, 12, 0, 0, 0, time.UTC)
	window, max := DefaultRateLimitWindow, DefaultRateLimitMax

	// No runs yet: allowed.
	if ok, err := s.RateLimitOK(window, max, now); err != nil || !ok {
		t.Fatalf("RateLimitOK empty = (%v, %v)", ok, err)
	}

	// Create max runs within the last hour.
	for i := 0; i < max; i++ {
		start := now.Add(-time.Duration(i+1) * time.Minute)
		if _, err := s.CreateRun(start); err != nil {
			t.Fatalf("CreateRun: %v", err)
		}
	}

	n, err := s.StartsWithin(window, now)
	if err != nil || n != max {
		t.Fatalf("StartsWithin = (%d, %v), want %d", n, err, max)
	}
	if ok, _ := s.RateLimitOK(window, max, now); ok {
		t.Fatal("should be rate-limited at the max")
	}

	// A run older than the window does not count.
	if _, err := s.CreateRun(now.Add(-2 * time.Hour)); err != nil {
		t.Fatal(err)
	}
	n, _ = s.StartsWithin(window, now)
	if n != max {
		t.Fatalf("old run should not count: got %d", n)
	}
}

// TestRateLimitOKConfigurable verifies that RateLimitOK honours operator-set
// window and max values rather than the defaults.
func TestRateLimitOKConfigurable(t *testing.T) {
	s := newStore(t)
	now := time.Date(2026, 5, 30, 12, 0, 0, 0, time.UTC)

	// Two starts a minute apart.
	for i := 0; i < 2; i++ {
		if _, err := s.CreateRun(now.Add(-time.Duration(i+1) * time.Minute)); err != nil {
			t.Fatalf("CreateRun: %v", err)
		}
	}

	// max=2, both within window -> at the limit.
	if ok, _ := s.RateLimitOK(time.Hour, 2, now); ok {
		t.Fatal("RateLimitOK should be false at max")
	}
	// max=3 -> under the limit, still room.
	if ok, _ := s.RateLimitOK(time.Hour, 3, now); !ok {
		t.Fatal("RateLimitOK should be true below max")
	}
	// Tiny window drops both runs out of view.
	if ok, _ := s.RateLimitOK(30*time.Second, 1, now); !ok {
		t.Fatal("RateLimitOK should be true when window is shorter than ages")
	}
}

func TestLatestRunDir(t *testing.T) {
	s := newStore(t)
	if _, ok, err := s.LatestRunDir(); err != nil || ok {
		t.Fatalf("LatestRunDir empty = (_, %v, %v)", ok, err)
	}
	base := time.Date(2026, 5, 30, 12, 0, 0, 0, time.UTC)
	for i := 0; i < 3; i++ {
		if _, err := s.CreateRun(base.Add(time.Duration(i) * time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	dir, ok, err := s.LatestRunDir()
	if err != nil || !ok {
		t.Fatalf("LatestRunDir = (_, %v, %v)", ok, err)
	}
	// latest start is base+2m
	if want := "run-20260530T120200.000000000Z"; filepath.Base(dir) != want {
		t.Errorf("latest = %s, want suffix %s", dir, want)
	}
}

func TestCreateRunRoundTripsTimestamp(t *testing.T) {
	s := newStore(t)
	start := time.Date(2026, 1, 2, 3, 4, 5, 123456789, time.UTC)
	if _, err := s.CreateRun(start); err != nil {
		t.Fatal(err)
	}
	starts, err := s.RunStarts()
	if err != nil || len(starts) != 1 {
		t.Fatalf("RunStarts = (%v, %v)", starts, err)
	}
	if !starts[0].Equal(start) {
		t.Errorf("round-trip = %v, want %v", starts[0], start)
	}
}

func TestPruneRunsKeepsWindowAndLatest(t *testing.T) {
	s := newStore(t)
	now := time.Date(2026, 5, 30, 12, 0, 0, 0, time.UTC)

	// 4 recent runs (within the last hour) and 4 old runs (~2h ago).
	for i := 0; i < 4; i++ {
		if _, err := s.CreateRun(now.Add(-time.Duration(i+1) * time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 4; i++ {
		if _, err := s.CreateRun(now.Add(-2*time.Hour - time.Duration(i)*time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	// A non-run key file must survive pruning.
	if err := s.Set("prompt", "plan"); err != nil {
		t.Fatal(err)
	}

	// window = 70m keeps the 4 recent runs; keepLatest = 5 additionally keeps the
	// single most recent of the old runs (the 5th-newest overall). So we expect
	// 4 + 1 = 5 run dirs left, and the 3 oldest are pruned.
	if err := s.PruneRuns(70*time.Minute, 5, now); err != nil {
		t.Fatalf("PruneRuns: %v", err)
	}
	starts, err := s.RunStarts()
	if err != nil {
		t.Fatal(err)
	}
	if len(starts) != 5 {
		t.Fatalf("after prune: %d run dirs, want 5", len(starts))
	}
	// The non-run key is untouched.
	if v, ok, _ := s.Get("prompt"); !ok || v != "plan" {
		t.Fatalf("prune must not touch key files: prompt = (%q, %v)", v, ok)
	}
	// Rate-limit accounting over DefaultRateLimitWindow is unchanged by pruning:
	// the 4 recent runs are all still counted.
	if n, _ := s.StartsWithin(DefaultRateLimitWindow, now); n != 4 {
		t.Fatalf("StartsWithin after prune = %d, want 4", n)
	}
}
