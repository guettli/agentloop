// Package meta persists per-issue state under loops/REPO-NAME/issues/NNNN.meta/.
//
// Each per-issue agent run is a fresh worker Pod, so all state that must
// survive across ticks lives here on disk: simple key-value files (one file
// per key), and one sub-directory per agent run named by its start timestamp.
// The run directories double as the rate-limit history (see RateLimitOK).
package meta

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const (
	runPrefix = "run-"
	// runTimeLayout is the UTC timestamp embedded in a run directory name.
	// It avoids ':' so it is safe on every filesystem and sorts chronologically.
	runTimeLayout = "20060102T150405.000000000"

	// DefaultRateLimitWindow and DefaultRateLimitMax implement README's "do not
	// start an agent more often than 10 times per hour" for a single issue.
	// They are the defaults used by config.yaml when the operator does not
	// override rateLimitWindow / rateLimitMax.
	DefaultRateLimitWindow = time.Hour
	DefaultRateLimitMax    = 10
)

// Store is the NNNN.meta/ directory of one issue.
type Store struct {
	dir string
}

// New returns a Store rooted at metaDir. The directory is created lazily on the
// first write.
func New(metaDir string) *Store {
	return &Store{dir: metaDir}
}

// Dir returns the meta directory path.
func (s *Store) Dir() string { return s.dir }

func (s *Store) keyPath(key string) (string, error) {
	if key == "" {
		return "", fmt.Errorf("meta key must not be empty")
	}
	if strings.ContainsAny(key, `/\`) || key == "." || key == ".." {
		return "", fmt.Errorf("invalid meta key %q", key)
	}
	if strings.HasPrefix(key, runPrefix) {
		return "", fmt.Errorf("meta key %q must not use the reserved %q prefix", key, runPrefix)
	}
	return filepath.Join(s.dir, key), nil
}

// Set writes a key-value pair (one file named key).
func (s *Store) Set(key, value string) error {
	p, err := s.keyPath(key)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(s.dir, 0o755); err != nil {
		return err
	}
	return os.WriteFile(p, []byte(value), 0o644)
}

// Get reads a key. The bool is false if the key does not exist.
func (s *Store) Get(key string) (string, bool, error) {
	p, err := s.keyPath(key)
	if err != nil {
		return "", false, err
	}
	b, err := os.ReadFile(p)
	if errors.Is(err, fs.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return string(b), true, nil
}

// Delete removes a key. Deleting a missing key is not an error.
func (s *Store) Delete(key string) error {
	p, err := s.keyPath(key)
	if err != nil {
		return err
	}
	err = os.Remove(p)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

// CreateRun creates a run directory named by start and returns its path.
func (s *Store) CreateRun(start time.Time) (string, error) {
	name := runPrefix + start.UTC().Format(runTimeLayout) + "Z"
	dir := filepath.Join(s.dir, name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	return dir, nil
}

// RunStarts returns the start times of all run directories.
func (s *Store) RunStarts() ([]time.Time, error) {
	entries, err := os.ReadDir(s.dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var starts []time.Time
	for _, e := range entries {
		if !e.IsDir() || !strings.HasPrefix(e.Name(), runPrefix) {
			continue
		}
		ts := strings.TrimSuffix(strings.TrimPrefix(e.Name(), runPrefix), "Z")
		t, err := time.ParseInLocation(runTimeLayout, ts, time.UTC)
		if err != nil {
			return nil, fmt.Errorf("invalid run directory name %q: %w", e.Name(), err)
		}
		starts = append(starts, t)
	}
	return starts, nil
}

// PruneRuns deletes run directories to bound disk usage, keeping a run iff
// EITHER it started within window before now (so rate-limit accounting over
// the configured rate-limit window stays correct when window > that window)
// OR it is among the keepLatest most recent runs (for post-mortem debugging).
// Non-run entries (key files, the lockfile) are never touched.
func (s *Store) PruneRuns(window time.Duration, keepLatest int, now time.Time) error {
	entries, err := os.ReadDir(s.dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var names []string
	for _, e := range entries {
		if e.IsDir() && strings.HasPrefix(e.Name(), runPrefix) {
			names = append(names, e.Name())
		}
	}
	// Run names sort chronologically, so the last keepLatest names are the most
	// recent and are always kept.
	sort.Strings(names)
	cutoff := now.Add(-window)
	keepFrom := len(names) - keepLatest
	for i, name := range names {
		if i >= keepFrom {
			continue // among the keepLatest most recent
		}
		ts := strings.TrimSuffix(strings.TrimPrefix(name, runPrefix), "Z")
		t, err := time.ParseInLocation(runTimeLayout, ts, time.UTC)
		if err != nil {
			return fmt.Errorf("invalid run directory name %q: %w", name, err)
		}
		if t.After(cutoff) {
			continue // within the retention window
		}
		if err := os.RemoveAll(filepath.Join(s.dir, name)); err != nil {
			return err
		}
	}
	return nil
}

// LatestRunDir returns the path of the most recent run directory. The bool is
// false when there are no runs. Run directory names sort chronologically, so
// the lexical maximum is the latest.
func (s *Store) LatestRunDir() (string, bool, error) {
	entries, err := os.ReadDir(s.dir)
	if errors.Is(err, fs.ErrNotExist) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	latest := ""
	for _, e := range entries {
		if !e.IsDir() || !strings.HasPrefix(e.Name(), runPrefix) {
			continue
		}
		if e.Name() > latest {
			latest = e.Name()
		}
	}
	if latest == "" {
		return "", false, nil
	}
	return filepath.Join(s.dir, latest), true, nil
}

// LatestRunStart returns the start time of the most recent run directory. The
// bool is false when there are no runs. It is the timestamp encoded in the
// directory name (see CreateRun), so it does not require an extra meta key.
func (s *Store) LatestRunStart() (time.Time, bool, error) {
	dir, ok, err := s.LatestRunDir()
	if err != nil || !ok {
		return time.Time{}, false, err
	}
	ts := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(dir), runPrefix), "Z")
	t, err := time.ParseInLocation(runTimeLayout, ts, time.UTC)
	if err != nil {
		return time.Time{}, false, fmt.Errorf("invalid run directory name %q: %w", filepath.Base(dir), err)
	}
	return t, true, nil
}

// StartsWithin counts run starts that happened within window before now.
func (s *Store) StartsWithin(window time.Duration, now time.Time) (int, error) {
	starts, err := s.RunStarts()
	if err != nil {
		return 0, err
	}
	cutoff := now.Add(-window)
	n := 0
	for _, t := range starts {
		if t.After(cutoff) {
			n++
		}
	}
	return n, nil
}

// RateLimitOK reports whether another agent may be started for this issue:
// true when fewer than max starts happened within window of now. The window
// and max are configured per loop (see internal/config), defaulting to
// DefaultRateLimitWindow and DefaultRateLimitMax.
func (s *Store) RateLimitOK(window time.Duration, max int, now time.Time) (bool, error) {
	n, err := s.StartsWithin(window, now)
	if err != nil {
		return false, err
	}
	return n < max, nil
}
