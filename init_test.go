package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/guettli/agentloop/internal/config"
)

// runInit drives the init command the way main() does for a real invocation,
// without constructing the full root command tree.
func runInit(args []string) error {
	cmd := newInitCmd()
	cmd.SetArgs(args)
	return cmd.Execute()
}

func TestInitRepoScaffolds(t *testing.T) {
	base := t.TempDir()
	repoDir := filepath.Join(base, "repo")
	dataDir := filepath.Join(base, "repo-data")

	if err := initRepo(repoDir, dataDir, "https://github.com/guettli/agentloop"); err != nil {
		t.Fatalf("initRepo: %v", err)
	}

	// repo-data created.
	if fi, err := os.Stat(dataDir); err != nil || !fi.IsDir() {
		t.Fatalf("repo-data not created: %v", err)
	}

	// The scaffolded prompts/ directory is left empty: the default workflow
	// lives in the binary, and the directory only exists as a hook for users
	// who want to customize it.
	promptsDir := filepath.Join(repoDir, "agentloop", "prompts")
	entries, err := os.ReadDir(promptsDir)
	if err != nil {
		t.Fatalf("read prompts dir: %v", err)
	}
	if len(entries) != 0 {
		t.Errorf("expected prompts/ to be empty after init, got %v", entries)
	}

	// The generated repo must load and validate via the built-in defaults.
	loaded, err := config.LoadRepo(filepath.Join(repoDir, "agentloop"))
	if err != nil {
		t.Fatalf("generated repo is invalid: %v", err)
	}
	if loaded.Config.Usernames[0] != "guettli" {
		t.Errorf("owner not used as username: %v", loaded.Config.Usernames)
	}
	// Scaffolded config.yaml carries the yaml-language-server schema
	// header so editors offer autocomplete for any user who runs `init`.
	scaffold, err := os.ReadFile(filepath.Join(repoDir, "agentloop", "config.yaml"))
	if err != nil {
		t.Fatalf("read scaffolded config.yaml: %v", err)
	}
	if !strings.HasPrefix(string(scaffold), config.SchemaHeader) {
		t.Errorf("scaffolded config.yaml missing schema header; got first line: %q", strings.SplitN(string(scaffold), "\n", 2)[0])
	}
	byName := map[string]*config.Prompt{}
	for _, p := range loaded.Prompts {
		byName[p.Name] = p
	}
	for _, want := range []string{"plan", "code"} {
		if byName[want] == nil {
			t.Errorf("expected %q prompt, got %v", want, byName)
		}
		if !loaded.Builtin[want] {
			t.Errorf("Builtin[%q] = false, want true", want)
		}
	}
	// The default code prompt is terminal: it opens the PR and lets the
	// human (or forge auto-merge) take it from there, so it declares no
	// routes off OutputLabel.
	if len(byName["code"].Routes) != 0 {
		t.Errorf("code prompt should declare no routes, got %v", byName["code"].Routes)
	}
}

func TestInitRepoRefusesExisting(t *testing.T) {
	base := t.TempDir()
	repoDir := filepath.Join(base, "repo")
	dataDir := filepath.Join(base, "repo-data")
	url := "https://github.com/guettli/agentloop"

	if err := initRepo(repoDir, dataDir, url); err != nil {
		t.Fatal(err)
	}
	if err := initRepo(repoDir, dataDir, url); err == nil {
		t.Fatal("second init should refuse to overwrite")
	}
}

func TestRunInitUsage(t *testing.T) {
	if err := runInit([]string{}); err == nil {
		t.Fatal("init without a URL should error")
	}
}
