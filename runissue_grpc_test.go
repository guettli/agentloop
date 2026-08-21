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
