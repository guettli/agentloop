package envsnap

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
)

// writeTranscripts lays out a Claude projects tree the way claude-agent-acp
// writes it: <escaped cwd>/<session-id>.jsonl plus a per-session subdir.
func writeTranscripts(t *testing.T, dir string) {
	t.Helper()
	for name, body := range map[string]string{
		"-data-agentloop-r-issues-1/5422cc5f.jsonl":                    `{"type":"user"}` + "\n",
		"-data-agentloop-r-issues-1/5422cc5f/tool-results/toolu_1.txt": "out",
	} {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// The Claude transcript tree round-trips next to the acpx session store, so a
// resumed worker's session/resume finds the <session-id>.jsonl (issue C1).
func TestTranscriptsRoundTrip(t *testing.T) {
	sessions, transcripts := t.TempDir(), t.TempDir()
	writeSessions(t, sessions)
	writeTranscripts(t, transcripts)
	restoredSess := t.TempDir()
	restoredTr := filepath.Join(t.TempDir(), ".claude", "projects") // absent before restore
	res, err := packUnpack(t,
		PackOptions{SessionsDir: sessions, TranscriptsDir: transcripts},
		UnpackOptions{SessionsDir: restoredSess, TranscriptsDir: restoredTr},
	)
	if err != nil {
		t.Fatalf("packUnpack: %v", err)
	}
	if res.TranscriptBytes == 0 || res.TranscriptsSkipped {
		t.Fatalf("transcripts not captured: %+v", res)
	}
	for _, f := range []string{"-data-agentloop-r-issues-1/5422cc5f.jsonl", "-data-agentloop-r-issues-1/5422cc5f/tool-results/toolu_1.txt"} {
		if _, err := os.Stat(filepath.Join(restoredTr, f)); err != nil {
			t.Errorf("transcript %s not restored: %v", f, err)
		}
	}
	if _, err := os.Stat(filepath.Join(restoredSess, "s1", "conv.json")); err != nil {
		t.Fatalf("session not restored: %v", err)
	}
}

// An oversized transcript tree is dropped and reported; the acpx session tree
// is still captured.
func TestTranscriptsSizeCap(t *testing.T) {
	sessions, transcripts := t.TempDir(), t.TempDir()
	writeSessions(t, sessions)
	writeTranscripts(t, transcripts)
	var buf bytes.Buffer
	res, err := Pack(context.Background(), &buf, PackOptions{SessionsDir: sessions, TranscriptsDir: transcripts, MaxTranscriptBytes: 1})
	if err != nil {
		t.Fatalf("Pack: %v", err)
	}
	if !res.TranscriptsSkipped || res.TranscriptsSkipReason == "" || res.TranscriptBytes != 0 {
		t.Fatalf("expected transcripts skipped, got %+v", res)
	}
	restoredSess, restoredTr := t.TempDir(), filepath.Join(t.TempDir(), "projects")
	if _, err := Unpack(context.Background(), &buf, UnpackOptions{SessionsDir: restoredSess, TranscriptsDir: restoredTr}); err != nil {
		t.Fatalf("Unpack: %v", err)
	}
	if _, err := os.Stat(restoredTr); !os.IsNotExist(err) {
		t.Fatalf("skipped transcripts must not be restored, stat err = %v", err)
	}
	if _, err := os.Stat(filepath.Join(restoredSess, "s1", "conv.json")); err != nil {
		t.Fatalf("session should round-trip when transcripts are skipped: %v", err)
	}
}

// A snapshot written before transcripts were captured restores fine into a
// transcript-aware worker, and a transcript-carrying snapshot is ignored by a
// caller that passes no TranscriptsDir (the gemini fresh-session path).
func TestTranscriptsCompat(t *testing.T) {
	sessions := t.TempDir()
	writeSessions(t, sessions)
	restoredTr := filepath.Join(t.TempDir(), "projects")
	if _, err := packUnpack(t,
		PackOptions{SessionsDir: sessions},
		UnpackOptions{SessionsDir: t.TempDir(), TranscriptsDir: restoredTr},
	); err != nil {
		t.Fatalf("old snapshot into new worker: %v", err)
	}
	if _, err := os.Stat(restoredTr); !os.IsNotExist(err) {
		t.Fatalf("no transcripts in snapshot, yet dir created: %v", err)
	}

	transcripts := t.TempDir()
	writeTranscripts(t, transcripts)
	if _, err := packUnpack(t,
		PackOptions{SessionsDir: sessions, TranscriptsDir: transcripts},
		UnpackOptions{SessionsDir: t.TempDir()},
	); err != nil {
		t.Fatalf("transcript snapshot without TranscriptsDir: %v", err)
	}
}
