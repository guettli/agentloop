package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/guettli/agentloop/internal/runstore"
)

// TestFetchRunInputs proves the grpc-backend worker reconstructs its inputs from
// the run store alone: the prompt lands as a local file acpx can open, and the
// acpx-config parses. It drives fetchRunInputs against the fs backend (the same
// RunStore contract the grpc client implements), so the round-trip is exercised
// without standing up a gRPC server.
func TestFetchRunInputs(t *testing.T) {
	var store runstore.FS
	// The logical run dir both sides key on. For the fs backend this is a real
	// directory; the leader stages prompt + acpx-config into it.
	runDir := filepath.Join(t.TempDir(), "demoloop", "issues", "7", "run-20260101T000000Z")
	if err := os.MkdirAll(runDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := store.PutPrompt(runDir, "hello prompt"); err != nil {
		t.Fatalf("PutPrompt: %v", err)
	}
	if _, err := store.PutConfig(runDir, []byte("agent: claude\n")); err != nil {
		t.Fatalf("PutConfig: %v", err)
	}

	dest := t.TempDir()
	promptPath, cfg, err := fetchRunInputs(store, runDir, dest)
	if err != nil {
		t.Fatalf("fetchRunInputs: %v", err)
	}

	// Prompt must be a local file under dest (not the run dir) with the bytes.
	if got := filepath.Dir(promptPath); got != dest {
		t.Fatalf("prompt written to %q, want under %q", promptPath, dest)
	}
	body, err := os.ReadFile(promptPath)
	if err != nil {
		t.Fatalf("read local prompt: %v", err)
	}
	if string(body) != "hello prompt" {
		t.Fatalf("prompt = %q, want %q", body, "hello prompt")
	}
	if cfg == nil {
		t.Fatal("acpx-config is nil")
	}
	if cfg.Agent != "claude" {
		t.Fatalf("agent = %q, want claude", cfg.Agent)
	}
}

// TestFetchRunInputsMissingPrompt surfaces a store miss as an error rather than
// silently running acpx with no prompt.
func TestFetchRunInputsMissingPrompt(t *testing.T) {
	var store runstore.FS
	runDir := t.TempDir() // exists but empty: no prompt staged
	if _, _, err := fetchRunInputs(store, runDir, t.TempDir()); err == nil {
		t.Fatal("want error for missing prompt, got nil")
	}
}

// TestSessionSnapshotRoundTrip proves the worker persists its acpx session
// after a run and restores it before the next, through the RunStore contract.
func TestSessionSnapshotRoundTrip(t *testing.T) {
	var store runstore.FS
	runDir := t.TempDir()

	// A session tree as acpx would leave it, then save it.
	src := t.TempDir()
	if err := os.MkdirAll(filepath.Join(src, "conv"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "conv", "state.json"), []byte(`{"turns":3}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := saveSession(store, runDir, src); err != nil {
		t.Fatalf("saveSession: %v", err)
	}

	// A cold worker restores it into an empty sessions dir.
	dest := filepath.Join(t.TempDir(), "sessions")
	if err := restoreSession(store, runDir, dest); err != nil {
		t.Fatalf("restoreSession: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(dest, "conv", "state.json"))
	if err != nil {
		t.Fatalf("restored state: %v", err)
	}
	if string(got) != `{"turns":3}` {
		t.Fatalf("restored = %q", got)
	}
}

// TestRestoreSessionNoSnapshot: the first run for a session has no snapshot and
// restore is a clean no-op, not an error.
func TestRestoreSessionNoSnapshot(t *testing.T) {
	var store runstore.FS
	if err := restoreSession(store, t.TempDir(), filepath.Join(t.TempDir(), "sessions")); err != nil {
		t.Fatalf("restoreSession with no snapshot: %v", err)
	}
}
