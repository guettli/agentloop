// Package meta persists per-issue state under loops/REPO-NAME/issues/NNNN.meta/.
//
// Each per-issue agent run is a fresh worker Pod, so all state that must
// survive across ticks lives here on disk: simple key-value files (one file
// per key), and one sub-directory per agent run named by its start timestamp.
// The run directories double as the rate-limit history (see RateLimitOK).
package meta

import (
	"encoding/json"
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
	// They are the defaults applied when the repo row in the config DB does
	// not set rateLimitWindow / rateLimitMax.
	DefaultRateLimitWindow = time.Hour
	DefaultRateLimitMax    = 10

	// stubFile names the per-issue "I have seen this issue exist" record
	// written by the webhook handler before the loop tick has a chance to
	// adopt the issue via ListIssuesByLabel (#552). The Web UI reads it so a
	// freshly-opened issue is visible immediately even when the forge API is
	// rate-limited and the regular discovery path cannot run.
	stubFile = "stub.json"

	// blockedFile names the per-issue "why is nothing happening" record the
	// loop writes when it cannot make progress on an issue this tick (#552).
	// The Web UI surfaces it as a status badge so the operator can tell a
	// rate-limited issue from an idle one.
	blockedFile = "blocked.json"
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

// runStartFromName parses a run directory name into its start time. ok is
// false for any entry that is not a timestamped run directory — notably the
// "run-sess-<session>" environment-snapshot dir (runissue.go's
// sessionSnapshotKeyDir) which shares the "run-" prefix but is NOT a run.
// Every run-dir enumerator below funnels through this, so an unrecognized
// "run-"* sibling is skipped instead of aborting a loop tick (see #1228).
func runStartFromName(name string) (time.Time, bool) {
	if !strings.HasPrefix(name, runPrefix) {
		return time.Time{}, false
	}
	ts := strings.TrimSuffix(strings.TrimPrefix(name, runPrefix), "Z")
	t, err := time.ParseInLocation(runTimeLayout, ts, time.UTC)
	if err != nil {
		return time.Time{}, false
	}
	return t, true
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
		if !e.IsDir() {
			continue
		}
		t, ok := runStartFromName(e.Name())
		if !ok {
			continue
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
		if e.IsDir() {
			if _, ok := runStartFromName(e.Name()); ok {
				names = append(names, e.Name())
			}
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
		t, ok := runStartFromName(name)
		if !ok {
			continue // not a timestamped run dir (never collected above)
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
		if !e.IsDir() {
			continue
		}
		if _, ok := runStartFromName(e.Name()); !ok {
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
	t, ok := runStartFromName(filepath.Base(dir))
	if !ok {
		return time.Time{}, false, fmt.Errorf("invalid run directory name %q", filepath.Base(dir))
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

// Stub records that the webhook layer saw an issue exist before the loop tick
// had a chance to adopt it via ListIssuesByLabel. The Web UI lists stubs as
// pending issues so a freshly-opened ticket is visible immediately even when
// the forge API is rate-limited (#552).
type Stub struct {
	Number    int       `json:"number"`
	Title     string    `json:"title,omitempty"`
	Labels    []string  `json:"labels,omitempty"`
	Source    string    `json:"source,omitempty"`
	CreatedAt time.Time `json:"createdAt"`
}

// EnsureStub writes stub.json if it does not already exist. The call is
// idempotent: an existing stub (or any live state — agent.lock, run dirs, the
// prompt key) is left untouched so a later tick that adopts the issue is never
// clobbered by a stale webhook re-delivery.
func (s *Store) EnsureStub(stub Stub) error {
	if err := os.MkdirAll(s.dir, 0o755); err != nil {
		return err
	}
	p := filepath.Join(s.dir, stubFile)
	if _, err := os.Stat(p); err == nil {
		return nil // already recorded
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	b, err := json.Marshal(stub)
	if err != nil {
		return err
	}
	return os.WriteFile(p, b, 0o644)
}

// ReadStub returns the stored stub, or (zero, false, nil) when none was
// written.
func (s *Store) ReadStub() (Stub, bool, error) {
	b, err := os.ReadFile(filepath.Join(s.dir, stubFile))
	if errors.Is(err, fs.ErrNotExist) {
		return Stub{}, false, nil
	}
	if err != nil {
		return Stub{}, false, err
	}
	var st Stub
	if err := json.Unmarshal(b, &st); err != nil {
		return Stub{}, false, fmt.Errorf("parse %s: %w", stubFile, err)
	}
	return st, true, nil
}

// Blocked records why the loop could not make progress on this issue. The Web
// UI renders Reason as a status badge so a per-issue rate-limit (or any
// non-progressing condition) is distinguishable from "idle". Until carries the
// wall-clock time the operator can expect the block to lift; the zero value
// means "unknown / no countdown".
type Blocked struct {
	Reason     string    `json:"reason"`
	Detail     string    `json:"detail,omitempty"`
	Until      time.Time `json:"until,omitempty"`
	ObservedAt time.Time `json:"observedAt"`
}

// WriteBlocked persists why this issue is currently held. Successive calls
// overwrite the previous reason so the file always describes the latest tick.
func (s *Store) WriteBlocked(b Blocked) error {
	if err := os.MkdirAll(s.dir, 0o755); err != nil {
		return err
	}
	raw, err := json.Marshal(b)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(s.dir, blockedFile), raw, 0o644)
}

// ReadBlocked returns the stored block, or (zero, false, nil) when none was
// recorded.
func (s *Store) ReadBlocked() (Blocked, bool, error) {
	raw, err := os.ReadFile(filepath.Join(s.dir, blockedFile))
	if errors.Is(err, fs.ErrNotExist) {
		return Blocked{}, false, nil
	}
	if err != nil {
		return Blocked{}, false, err
	}
	var b Blocked
	if err := json.Unmarshal(raw, &b); err != nil {
		return Blocked{}, false, fmt.Errorf("parse %s: %w", blockedFile, err)
	}
	return b, true, nil
}

// ClearBlocked removes blocked.json. Removing a missing file is not an error
// so the caller can call this on every successful transition without first
// checking whether one was written.
func (s *Store) ClearBlocked() error {
	err := os.Remove(filepath.Join(s.dir, blockedFile))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}
