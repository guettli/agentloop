package webui

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/guettli/agentloop/internal/agent"
)

// transcriptText returns the first agent_message entry's text, the field
// writeOutput controls, so a test can tell a fresh parse from a cache hit.
func transcriptText(tr agent.Transcript) string {
	for _, e := range tr.Entries {
		if e.Kind == agent.EntryAgentMessage {
			return e.Text
		}
	}
	return ""
}

func TestReadTranscriptParsesAndCaches(t *testing.T) {
	runDir := t.TempDir()
	writeOutput(t, runDir, "first")
	d := &Data{}

	got, err := d.readTranscript(runDir)
	if err != nil {
		t.Fatal(err)
	}
	if transcriptText(got) != "first" {
		t.Fatalf("text = %q, want %q", transcriptText(got), "first")
	}

	// Rewrite with different content but restore the exact size and mtime the
	// cache keys on. A re-read would see "SECND"; a cache hit still says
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

	again, err := d.readTranscript(runDir)
	if err != nil {
		t.Fatal(err)
	}
	if transcriptText(again) != "first" {
		t.Errorf("cache miss: text = %q, want the cached %q", transcriptText(again), "first")
	}
}

func TestReadTranscriptInvalidatesOnChange(t *testing.T) {
	runDir := t.TempDir()
	writeOutput(t, runDir, "first")
	d := &Data{}

	if _, err := d.readTranscript(runDir); err != nil {
		t.Fatal(err)
	}

	// A genuine rewrite must be observed -- a stale cache here would freeze the
	// per-run page on old transcript output.
	writeOutput(t, runDir, "second-and-longer")
	path := filepath.Join(runDir, agent.OutputFile)
	future := time.Now().Add(2 * time.Second)
	if err := os.Chtimes(path, future, future); err != nil {
		t.Fatal(err)
	}

	got, err := d.readTranscript(runDir)
	if err != nil {
		t.Fatal(err)
	}
	if transcriptText(got) != "second-and-longer" {
		t.Errorf("stale cache: text = %q, want %q", transcriptText(got), "second-and-longer")
	}
}

func TestReadTranscriptMissingFileFallsThrough(t *testing.T) {
	d := &Data{}
	// No output.json: readTranscript must behave exactly like
	// agent.ReadTranscript, which reports a missing file as a zero Transcript
	// with no error (an empty timeline, not a failure), and must not cache it.
	tr, err := d.readTranscript(t.TempDir())
	if err != nil {
		t.Fatalf("unexpected error for a run dir with no output file: %v", err)
	}
	if len(tr.Entries) != 0 {
		t.Errorf("expected an empty transcript, got %d entries", len(tr.Entries))
	}
	d.transcripts.mu.Lock()
	n := len(d.transcripts.m)
	d.transcripts.mu.Unlock()
	if n != 0 {
		t.Errorf("missing file should not populate the cache, got %d entries", n)
	}
}

func TestTranscriptCacheIsBounded(t *testing.T) {
	d := &Data{}
	base := t.TempDir()
	for i := range maxTranscriptCacheEntries + 20 {
		runDir := filepath.Join(base, "run", string(rune('a'+i%26)), time.Duration(i).String())
		if err := os.MkdirAll(runDir, 0o755); err != nil {
			t.Fatal(err)
		}
		writeOutput(t, runDir, "x")
		if _, err := d.readTranscript(runDir); err != nil {
			t.Fatal(err)
		}
	}
	d.transcripts.mu.Lock()
	n := len(d.transcripts.m)
	d.transcripts.mu.Unlock()
	if n > maxTranscriptCacheEntries {
		t.Errorf("cache grew to %d entries, cap is %d", n, maxTranscriptCacheEntries)
	}
}
