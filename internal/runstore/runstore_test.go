package runstore_test

import (
	"bytes"
	"errors"
	"io"
	"os"
	"testing"

	"github.com/guettli/agentloop/internal/runstore"
)

// TestFSConformance drives the leader-side on-disk store (the one the gRPC
// Server delegates to) through the shared RunStore assertions.
func TestFSConformance(t *testing.T) {
	runConformance(t, func(t *testing.T) (runstore.RunStore, string) {
		return runstore.FS{}, t.TempDir()
	})
}

// runConformance exercises the behaviour every runstore.RunStore
// implementation must share. The factory returns a store together with the run
// directory (or its logical equivalent) that store operates on, so both the
// leader's on-disk FS store and the gRPC client are driven through the same
// assertions. It lives in a _test.go file (not a shipped helper package):
// agentloop is a binary, so the deadcode gate treats anything main() cannot
// reach as dead even when a test calls it.
func runConformance(t *testing.T, factory func(t *testing.T) (runstore.RunStore, string)) {
	t.Helper()

	t.Run("PromptRoundTrip", func(t *testing.T) {
		s, runDir := factory(t)
		const content = "# prompt\nbody\n"
		path, err := s.PutPrompt(runDir, content)
		if err != nil {
			t.Fatalf("PutPrompt: %v", err)
		}
		if path == "" {
			t.Fatal("PutPrompt returned empty path")
		}
		got, err := s.GetPrompt(runDir)
		if err != nil {
			t.Fatalf("GetPrompt: %v", err)
		}
		if string(got) != content {
			t.Fatalf("GetPrompt = %q, want %q", got, content)
		}
	})

	t.Run("ConfigRoundTrip", func(t *testing.T) {
		s, runDir := factory(t)
		data := []byte("agent: claude\ntimeout: 900\n")
		if _, err := s.PutConfig(runDir, data); err != nil {
			t.Fatalf("PutConfig: %v", err)
		}
		got, err := s.GetConfig(runDir)
		if err != nil {
			t.Fatalf("GetConfig: %v", err)
		}
		if !bytes.Equal(got, data) {
			t.Fatalf("GetConfig = %q, want %q", got, data)
		}
	})

	t.Run("OutputStreamRoundTrip", func(t *testing.T) {
		s, runDir := factory(t)
		w, err := s.OutputWriter(runDir)
		if err != nil {
			t.Fatalf("OutputWriter: %v", err)
		}
		const stream = `{"jsonrpc":"2.0","result":{"success":true}}` + "\n"
		if _, err := io.WriteString(w, stream); err != nil {
			t.Fatalf("write output: %v", err)
		}
		if err := w.Close(); err != nil {
			t.Fatalf("close output: %v", err)
		}
		got, err := s.GetOutput(runDir)
		if err != nil {
			t.Fatalf("GetOutput: %v", err)
		}
		if string(got) != stream {
			t.Fatalf("GetOutput = %q, want %q", got, stream)
		}
	})

	t.Run("OutputWriterTruncates", func(t *testing.T) {
		s, runDir := factory(t)
		w, err := s.OutputWriter(runDir)
		if err != nil {
			t.Fatalf("OutputWriter: %v", err)
		}
		_, _ = io.WriteString(w, "first-longer-content")
		_ = w.Close()
		w2, err := s.OutputWriter(runDir)
		if err != nil {
			t.Fatalf("OutputWriter (2): %v", err)
		}
		_, _ = io.WriteString(w2, "second")
		_ = w2.Close()
		got, err := s.GetOutput(runDir)
		if err != nil {
			t.Fatalf("GetOutput: %v", err)
		}
		if string(got) != "second" {
			t.Fatalf("GetOutput = %q, want %q (writer must truncate)", got, "second")
		}
	})

	t.Run("StderrStreamAcceptsBytes", func(t *testing.T) {
		s, runDir := factory(t)
		w, err := s.StderrWriter(runDir)
		if err != nil {
			t.Fatalf("StderrWriter: %v", err)
		}
		const logs = "line one\nline two\n"
		if _, err := io.WriteString(w, logs); err != nil {
			t.Fatalf("write stderr: %v", err)
		}
		if err := w.Close(); err != nil {
			t.Fatalf("close stderr: %v", err)
		}
	})

	t.Run("SessionSnapshotRoundTrip", func(t *testing.T) {
		s, runDir := factory(t)
		snap := bytes.Repeat([]byte{0x1f, 0x8b, 0x00, 0xff}, 64)
		if err := s.PutSessionSnapshot(runDir, bytes.NewReader(snap)); err != nil {
			t.Fatalf("PutSessionSnapshot: %v", err)
		}
		rc, err := s.GetSessionSnapshot(runDir)
		if err != nil {
			t.Fatalf("GetSessionSnapshot: %v", err)
		}
		got, err := io.ReadAll(rc)
		if err != nil {
			t.Fatalf("read snapshot: %v", err)
		}
		if err := rc.Close(); err != nil {
			t.Fatalf("close snapshot: %v", err)
		}
		if !bytes.Equal(got, snap) {
			t.Fatalf("snapshot round-trip mismatch: got %d bytes, want %d", len(got), len(snap))
		}
	})

	t.Run("MissingReadsAreNotFound", func(t *testing.T) {
		s, runDir := factory(t)
		if _, err := s.GetOutput(runDir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("GetOutput before write = %v, want os.ErrNotExist", err)
		}
		if _, err := s.GetPrompt(runDir); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("GetPrompt before write = %v, want os.ErrNotExist", err)
		}
	})
}
