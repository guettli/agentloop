package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/guettli/agentloop/internal/config"
)

func TestInitLoopScaffolds(t *testing.T) {
	base := t.TempDir()
	loopDir := filepath.Join(base, "loop")
	dataDir := filepath.Join(base, "loop-data")

	if err := initLoop(loopDir, dataDir, "https://github.com/guettli/agentloop"); err != nil {
		t.Fatalf("initLoop: %v", err)
	}

	// loop-data created.
	if fi, err := os.Stat(dataDir); err != nil || !fi.IsDir() {
		t.Fatalf("loop-data not created: %v", err)
	}

	// The generated loop must load and validate, with plan + code prompts.
	loaded, err := config.LoadLoop(filepath.Join(loopDir, "agentloop"))
	if err != nil {
		t.Fatalf("generated loop is invalid: %v", err)
	}
	if loaded.Config.Usernames[0] != "guettli" {
		t.Errorf("owner not used as username: %v", loaded.Config.Usernames)
	}
	byName := map[string]*config.Prompt{}
	for _, p := range loaded.Prompts {
		byName[p.Name] = p
	}
	for _, want := range []string{"plan", "code", "merge"} {
		if byName[want] == nil {
			t.Errorf("expected %q prompt, got %v", want, byName)
		}
	}
	// The default code prompt routes to the merge prompt so the PR is merged
	// automatically once CI is green.
	if got := byName["code"].Routes["merge"]; got != "loop/merge" {
		t.Errorf("code prompt routes[merge] = %q, want loop/merge", got)
	}
	if got := byName["merge"].Routes["escalate"]; got != config.SupervisorLabel {
		t.Errorf("merge prompt routes[escalate] = %q, want %q", got, config.SupervisorLabel)
	}
}

func TestInitLoopRefusesExisting(t *testing.T) {
	base := t.TempDir()
	loopDir := filepath.Join(base, "loop")
	dataDir := filepath.Join(base, "loop-data")
	url := "https://github.com/guettli/agentloop"

	if err := initLoop(loopDir, dataDir, url); err != nil {
		t.Fatal(err)
	}
	if err := initLoop(loopDir, dataDir, url); err == nil {
		t.Fatal("second init should refuse to overwrite")
	}
}

func TestRunInitUsage(t *testing.T) {
	if err := runInit([]string{}); err == nil {
		t.Fatal("init without a URL should error")
	}
}
