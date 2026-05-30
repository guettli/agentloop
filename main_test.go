package main

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/guettli/agentloop/internal/lock"
)

func TestRunAllEmptyLoopsDir(t *testing.T) {
	dir := t.TempDir()
	if err := runAll(context.Background(), dir, "tok"); err != nil {
		t.Fatalf("runAll: %v", err)
	}
	// Global lock should be released (file removed) after a clean run.
	if _, ok, _ := lock.Read(filepath.Join(dir, globalLockFile)); ok {
		t.Fatal("global lock should be released after runAll")
	}
}

func TestRunAllExitsWhenAlreadyRunning(t *testing.T) {
	dir := t.TempDir()
	// Pre-populate the global lock with a live owner (ourselves).
	self, _ := lock.Self()
	if err := lock.Write(filepath.Join(dir, globalLockFile), self); err != nil {
		t.Fatal(err)
	}
	// Should short-circuit and not even require a token.
	if err := runAll(context.Background(), dir, ""); err != nil {
		t.Fatalf("runAll should return nil when already running, got %v", err)
	}
	// The pre-existing lock must remain (we did not own it).
	if _, ok, _ := lock.Read(filepath.Join(dir, globalLockFile)); !ok {
		t.Fatal("existing lock should be left in place")
	}
}

func TestRunAllMissingTokenFails(t *testing.T) {
	dir := t.TempDir()
	// A config dir exists, lock is free, but no token -> error.
	if err := runAll(context.Background(), dir, ""); err == nil {
		t.Fatal("expected error when token is empty")
	}
}
