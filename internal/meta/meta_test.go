package meta

import (
	"os"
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
	for i := range max {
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
	for i := range 2 {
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
	for i := range 3 {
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

// TestEnsureStubIsIdempotent verifies that the webhook-driven stub recorder
// writes once and does not overwrite a stub already on disk (#552). A second
// call with a different title must keep the first record so a re-delivered
// webhook does not clobber whatever the loop has since adopted.
func TestEnsureStubIsIdempotent(t *testing.T) {
	s := newStore(t)
	now := time.Date(2026, 6, 28, 12, 0, 0, 0, time.UTC)
	first := Stub{Number: 42, Title: "first", Labels: []string{"loop/plan"}, Source: "webhook", CreatedAt: now}
	if err := s.EnsureStub(first); err != nil {
		t.Fatalf("EnsureStub first: %v", err)
	}
	second := Stub{Number: 42, Title: "second-should-be-ignored", Source: "webhook", CreatedAt: now.Add(time.Minute)}
	if err := s.EnsureStub(second); err != nil {
		t.Fatalf("EnsureStub second: %v", err)
	}
	got, ok, err := s.ReadStub()
	if err != nil || !ok {
		t.Fatalf("ReadStub = (_, %v, %v)", ok, err)
	}
	if got.Title != "first" {
		t.Errorf("title = %q, want %q (idempotent EnsureStub must not overwrite)", got.Title, "first")
	}
	if len(got.Labels) != 1 || got.Labels[0] != "loop/plan" {
		t.Errorf("labels = %v, want [loop/plan]", got.Labels)
	}
}

func TestReadStubMissing(t *testing.T) {
	s := newStore(t)
	if _, ok, err := s.ReadStub(); err != nil || ok {
		t.Fatalf("ReadStub on empty store = (_, %v, %v)", ok, err)
	}
}

// TestBlockedRoundTripAndClear verifies the per-issue blocked.json round-trips
// the reason and clears cleanly so a loop that drops out of rate-limit can
// remove the badge without first checking whether one was set.
func TestBlockedRoundTripAndClear(t *testing.T) {
	s := newStore(t)
	now := time.Date(2026, 6, 28, 12, 0, 0, 0, time.UTC)
	b := Blocked{Reason: "rate-limited", Detail: "primary", Until: now.Add(10 * time.Minute), ObservedAt: now}
	if err := s.WriteBlocked(b); err != nil {
		t.Fatalf("WriteBlocked: %v", err)
	}
	got, ok, err := s.ReadBlocked()
	if err != nil || !ok {
		t.Fatalf("ReadBlocked = (_, %v, %v)", ok, err)
	}
	if got.Reason != "rate-limited" || got.Detail != "primary" || !got.Until.Equal(b.Until) {
		t.Errorf("round-trip = %+v, want %+v", got, b)
	}
	// Overwriting works.
	b2 := Blocked{Reason: "forge-error", ObservedAt: now.Add(time.Minute)}
	if err := s.WriteBlocked(b2); err != nil {
		t.Fatalf("WriteBlocked overwrite: %v", err)
	}
	got, _, _ = s.ReadBlocked()
	if got.Reason != "forge-error" {
		t.Errorf("after overwrite reason = %q, want forge-error", got.Reason)
	}
	// Clear removes it.
	if err := s.ClearBlocked(); err != nil {
		t.Fatalf("ClearBlocked: %v", err)
	}
	if _, ok, _ := s.ReadBlocked(); ok {
		t.Fatal("Blocked should be gone after ClearBlocked")
	}
	// Clearing twice is fine.
	if err := s.ClearBlocked(); err != nil {
		t.Fatalf("ClearBlocked twice: %v", err)
	}
}

func TestPruneRunsKeepsWindowAndLatest(t *testing.T) {
	s := newStore(t)
	now := time.Date(2026, 5, 30, 12, 0, 0, 0, time.UTC)

	// 4 recent runs (within the last hour) and 4 old runs (~2h ago).
	for i := range 4 {
		if _, err := s.CreateRun(now.Add(-time.Duration(i+1) * time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 4 {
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

// TestRunSessSnapshotDirIgnored guards #1228: the worker's environment-snapshot
// directory "run-sess-<session>" (runissue.go sessionSnapshotKeyDir) shares the
// "run-" prefix and lives beside the real timestamped run dirs. It is NOT a run,
// so every enumerator must skip it — before the fix it (a) sorted lexically after
// every "run-2026…" so LatestRunDir returned it and the finish handler read a
// missing output.json, and (b) failed timestamp parsing, aborting the whole loop
// tick and wedging every issue in the loop.
func TestRunSessSnapshotDirIgnored(t *testing.T) {
	s := newStore(t)
	base := time.Date(2026, 8, 27, 10, 32, 28, 0, time.UTC)
	for i := range 2 {
		if _, err := s.CreateRun(base.Add(time.Duration(i) * time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	// The snapshot dir the deployed worker creates for this issue's code session.
	sess := filepath.Join(s.Dir(), "run-sess-agentloop-sharedinbox-issue-707-code-g3")
	if err := os.MkdirAll(sess, 0o755); err != nil {
		t.Fatal(err)
	}

	// RunStarts must return only the two real runs, with no error.
	starts, err := s.RunStarts()
	if err != nil {
		t.Fatalf("RunStarts errored on run-sess dir: %v", err)
	}
	if len(starts) != 2 {
		t.Fatalf("RunStarts = %d entries, want 2 (run-sess must be skipped)", len(starts))
	}

	// LatestRunDir must return the newest timestamped run, not the run-sess dir.
	dir, ok, err := s.LatestRunDir()
	if err != nil || !ok {
		t.Fatalf("LatestRunDir = (_, %v, %v)", ok, err)
	}
	if want := "run-20260827T103328.000000000Z"; filepath.Base(dir) != want {
		t.Errorf("LatestRunDir = %s, want %s (run-sess must not win the lexical max)", filepath.Base(dir), want)
	}

	// LatestRunStart must succeed rather than fail parsing the run-sess name.
	if _, ok, err := s.LatestRunStart(); err != nil || !ok {
		t.Fatalf("LatestRunStart = (_, %v, %v)", ok, err)
	}

	// PruneRuns must not error and must leave the snapshot dir in place.
	if err := s.PruneRuns(time.Hour, 1, base.Add(time.Hour)); err != nil {
		t.Fatalf("PruneRuns errored with a run-sess dir present: %v", err)
	}
	if _, err := os.Stat(sess); err != nil {
		t.Errorf("PruneRuns removed the run-sess snapshot dir: %v", err)
	}
}
