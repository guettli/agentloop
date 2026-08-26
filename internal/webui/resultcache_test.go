package webui

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/guettli/agentloop/internal/agent"
)

// writeOutput writes an acpx-shaped output.json whose parsed Text is `text`.
func writeOutput(t *testing.T, runDir, text string) {
	t.Helper()
	out := `{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"` + text + `"}}}}
{"jsonrpc":"2.0","id":"1","result":{"stopReason":"end_turn"}}
`
	if err := os.WriteFile(filepath.Join(runDir, agent.OutputFile), []byte(out), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestReadResultParsesAndCaches(t *testing.T) {
	runDir := t.TempDir()
	writeOutput(t, runDir, "first")
	d := &Data{}

	got, err := d.readResult(runDir)
	if err != nil {
		t.Fatal(err)
	}
	if got.Text != "first" {
		t.Fatalf("Text = %q, want %q", got.Text, "first")
	}

	// Rewrite with different content but restore the exact size and mtime the
	// cache keys on. A re-read would see "second"; a cache hit still says
	// "first". This is the only way to prove the parse was actually skipped.
	path := filepath.Join(runDir, agent.OutputFile)
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	writeOutput(t, runDir, "SECND") // same length as "first", so size matches
	if err := os.Chtimes(path, fi.ModTime(), fi.ModTime()); err != nil {
		t.Fatal(err)
	}
	if after, statErr := os.Stat(path); statErr != nil {
		t.Fatal(statErr)
	} else if after.Size() != fi.Size() {
		t.Fatalf("test setup: size changed %d -> %d, cache would legitimately miss",
			fi.Size(), after.Size())
	}

	again, err := d.readResult(runDir)
	if err != nil {
		t.Fatal(err)
	}
	if again.Text != "first" {
		t.Errorf("cache miss: Text = %q, want the cached %q", again.Text, "first")
	}
}

func TestReadResultInvalidatesOnChange(t *testing.T) {
	runDir := t.TempDir()
	writeOutput(t, runDir, "first")
	d := &Data{}

	if _, err := d.readResult(runDir); err != nil {
		t.Fatal(err)
	}

	// A genuine rewrite must be observed -- a stale cache here would freeze
	// the Web UI on old run output, which is far worse than the churn.
	writeOutput(t, runDir, "second-and-longer")
	path := filepath.Join(runDir, agent.OutputFile)
	future := time.Now().Add(2 * time.Second)
	if err := os.Chtimes(path, future, future); err != nil {
		t.Fatal(err)
	}

	got, err := d.readResult(runDir)
	if err != nil {
		t.Fatal(err)
	}
	if got.Text != "second-and-longer" {
		t.Errorf("stale cache: Text = %q, want %q", got.Text, "second-and-longer")
	}
}

func TestReadResultMissingFileFallsThrough(t *testing.T) {
	d := &Data{}
	// No output.json: must behave exactly like agent.ReadResult, i.e. error,
	// not a bogus cached zero value.
	_, err := d.readResult(t.TempDir())
	if err == nil {
		t.Error("expected an error for a run dir with no output file")
	}
}

func TestResultCacheIsBounded(t *testing.T) {
	d := &Data{}
	base := t.TempDir()
	for i := range maxResultCacheEntries + 20 {
		runDir := filepath.Join(base, "run", string(rune('a'+i%26)), time.Duration(i).String())
		if err := os.MkdirAll(runDir, 0o755); err != nil {
			t.Fatal(err)
		}
		writeOutput(t, runDir, "x")
		if _, err := d.readResult(runDir); err != nil {
			t.Fatal(err)
		}
	}
	d.results.mu.Lock()
	n := len(d.results.m)
	d.results.mu.Unlock()
	if n > maxResultCacheEntries {
		t.Errorf("cache grew to %d entries, cap is %d", n, maxResultCacheEntries)
	}
}

// TestResultCacheSurvivesFullWorkingSet is the regression test for the bug the
// first version shipped with: a cap below the working set does not degrade the
// cache, it disables it. The live deployment polls 993 issues per tick against
// what was a 512-entry cap, so the map filled, evicted, refilled and evicted
// again within one tick and essentially every lookup missed.
//
// Simulates a steady-state poller: build a working set, then sweep it
// repeatedly and require nearly every read to be a hit.
func TestResultCacheSurvivesFullWorkingSet(t *testing.T) {
	const workingSet = 1000 // > the old 512 cap, ~the live issue count

	base := t.TempDir()
	d := &Data{}
	runDirs := make([]string, 0, workingSet)
	for i := range workingSet {
		runDir := filepath.Join(base, strconv.Itoa(i))
		if err := os.MkdirAll(runDir, 0o755); err != nil {
			t.Fatal(err)
		}
		writeOutput(t, runDir, "run-"+strconv.Itoa(i))
		runDirs = append(runDirs, runDir)
	}

	// Tick 1 populates.
	for _, rd := range runDirs {
		if _, err := d.readResult(rd); err != nil {
			t.Fatal(err)
		}
	}

	// Tick 2: nothing on disk changed, so every read should be served warm.
	// Count real hits by checking the cache directly -- a miss would re-parse.
	hits := 0
	for _, rd := range runDirs {
		path := filepath.Join(rd, agent.OutputFile)
		fi, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := d.results.lookup(path, fi); ok {
			hits++
		}
	}
	if hits < workingSet*9/10 {
		t.Errorf("cache served %d/%d of an unchanged working set; a cap below the "+
			"working set disables the cache instead of degrading it", hits, workingSet)
	}
}
