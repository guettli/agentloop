// Package installhist persists the list of images this agentloop deployment
// has ever run under. The daemon and scheduler call Record once at startup so
// each container image update (or manual pod restart onto a new image digest) leaves a
// permanent row on the shared repo-data PVC.
//
// The file lives at <repo-data>/install-history.json as a JSON array, newest
// entry first. Container restarts on the *same* image are no-ops, so the file
// grows only when the running commit changes — matching what an operator
// actually wants to see under the "when did version X go live?" question.
package installhist

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"
)

// Filename is the leaf name of the JSON file the daemon writes under
// <repo-data>. Exposed so callers building the full path stay in sync with
// this package instead of embedding the string themselves.
const Filename = "install-history.json"

// MaxEntries caps how many rows the file keeps. Older rows are dropped so the
// file stays bounded even after months of container image updates.
const MaxEntries = 500

// Entry is one row of the install history: the commit hash, the version /
// tag if the binary was stamped with one, the pod's hostname (so a rollout
// involving multiple replicas is legible in retrospect) and the
// wall-clock time this commit was first seen running.
type Entry struct {
	Commit      string    `json:"commit"`
	Version     string    `json:"version,omitempty"`
	Host        string    `json:"host,omitempty"`
	FirstSeenAt time.Time `json:"firstSeenAt"`
}

// Load returns the persisted install history, newest first. A missing file
// returns an empty slice — a fresh deployment simply has no history yet.
func Load(path string) ([]Entry, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("installhist: read %s: %w", path, err)
	}
	if len(b) == 0 {
		return nil, nil
	}
	var entries []Entry
	if err := json.Unmarshal(b, &entries); err != nil {
		return nil, fmt.Errorf("installhist: parse %s: %w", path, err)
	}
	return entries, nil
}

// Record appends a new Entry when the running Commit differs from the most
// recent Entry on disk. When Commit already matches the head row Record is a
// no-op — a pod restart on the same image should not rewrite history. Returns
// the up-to-date list either way so callers can log / serve it directly.
//
// The write is atomic within a single process (rename over the destination
// file). Multiple daemons writing at once is not a supported deployment —
// scheduler mode uses lease-based leader election, and daemon mode runs a
// single replica — so the file lock ceremony would be dead weight.
func Record(path string, commit, version, host string, now time.Time) ([]Entry, error) {
	if commit == "" {
		return Load(path)
	}
	entries, err := Load(path)
	if err != nil {
		return nil, err
	}
	if len(entries) > 0 && entries[0].Commit == commit {
		return entries, nil
	}
	entries = append([]Entry{{
		Commit:      commit,
		Version:     version,
		Host:        host,
		FirstSeenAt: now,
	}}, entries...)
	// Cap. Newest-first ordering means we drop the tail.
	if len(entries) > MaxEntries {
		entries = entries[:MaxEntries]
	}
	// Guard against out-of-order timestamps on disk (e.g. a rewritten file):
	// re-sort by FirstSeenAt descending so a later Load() sees a well-ordered
	// list even if a human hand-edited it.
	sort.SliceStable(entries, func(i, j int) bool {
		return entries[i].FirstSeenAt.After(entries[j].FirstSeenAt)
	})
	if err := writeAtomic(path, entries); err != nil {
		return nil, err
	}
	return entries, nil
}

func writeAtomic(path string, entries []Entry) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("installhist: mkdir %s: %w", filepath.Dir(path), err)
	}
	b, err := json.MarshalIndent(entries, "", "  ")
	if err != nil {
		return fmt.Errorf("installhist: marshal: %w", err)
	}
	b = append(b, '\n')
	tmp, err := os.CreateTemp(filepath.Dir(path), ".install-history-*.tmp")
	if err != nil {
		return fmt.Errorf("installhist: temp file: %w", err)
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	if _, err := tmp.Write(b); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("installhist: write %s: %w", tmpName, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("installhist: close %s: %w", tmpName, err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("installhist: rename %s -> %s: %w", tmpName, path, err)
	}
	return nil
}
