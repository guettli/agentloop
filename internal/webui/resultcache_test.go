package webui

import (
	"os"
	"path/filepath"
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
