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

	// No runs yet: allowed.
	if ok, err := s.RateLimitOK(now); err != nil || !ok {
		t.Fatalf("RateLimitOK empty = (%v, %v)", ok, err)
	}

	// Create RateLimitMax runs within the last hour.
	for i := 0; i < RateLimitMax; i++ {
		start := now.Add(-time.Duration(i+1) * time.Minute)
		if _, err := s.CreateRun(start); err != nil {
			t.Fatalf("CreateRun: %v", err)
		}
	}

	n, err := s.StartsWithin(RateLimitWindow, now)
	if err != nil || n != RateLimitMax {
		t.Fatalf("StartsWithin = (%d, %v), want %d", n, err, RateLimitMax)
	}
	if ok, _ := s.RateLimitOK(now); ok {
		t.Fatal("should be rate-limited at the max")
	}

	// A run older than the window does not count.
	if _, err := s.CreateRun(now.Add(-2 * time.Hour)); err != nil {
		t.Fatal(err)
	}
	n, _ = s.StartsWithin(RateLimitWindow, now)
	if n != RateLimitMax {
		t.Fatalf("old run should not count: got %d", n)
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
