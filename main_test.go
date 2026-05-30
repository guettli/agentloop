package main

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/guettli/agentloop/internal/lock"
)

func TestRunAllEmptyLoopDir(t *testing.T) {
	loopDir := t.TempDir()
	dataDir := t.TempDir()
	if err := runAll(context.Background(), loopDir, dataDir); err != nil {
		t.Fatalf("runAll: %v", err)
	}
	// Global lock (in the data dir) should be released after a clean run.
	if _, ok, _ := lock.Read(filepath.Join(dataDir, globalLockFile)); ok {
		t.Fatal("global lock should be released after runAll")
	}
}

func TestRunAllExitsWhenAlreadyRunning(t *testing.T) {
	loopDir := t.TempDir()
	dataDir := t.TempDir()
	// Pre-populate the global lock (in the data dir) with a live owner.
	self, _ := lock.Self()
	if err := lock.Write(filepath.Join(dataDir, globalLockFile), self); err != nil {
		t.Fatal(err)
	}
	if err := runAll(context.Background(), loopDir, dataDir); err != nil {
		t.Fatalf("runAll should return nil when already running, got %v", err)
	}
	if _, ok, _ := lock.Read(filepath.Join(dataDir, globalLockFile)); !ok {
		t.Fatal("existing lock should be left in place")
	}
}
