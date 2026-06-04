package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestDefaultPromptsParse keeps the embedded defaults compatible with the
// prompt parser: every name in DefaultNames must yield a fully validated
// Prompt without falling back on an external file.
func TestDefaultPromptsParse(t *testing.T) {
	for _, name := range DefaultNames {
		p, err := LoadDefaultPrompt(name)
		if err != nil {
			t.Errorf("LoadDefaultPrompt(%q): %v", name, err)
			continue
		}
		if p.Name != name {
			t.Errorf("Name = %q, want %q", p.Name, name)
		}
		if !strings.HasPrefix(p.InputLabel, LabelNamespace) {
			t.Errorf("%s InputLabel = %q", name, p.InputLabel)
		}
		if p.Body == "" {
			t.Errorf("%s body is empty", name)
		}
	}
}

func TestLoadDefaultPromptUnknownName(t *testing.T) {
	_, err := LoadDefaultPrompt("nope-does-not-exist")
	if err == nil || !strings.Contains(err.Error(), "unknown default") {
		t.Fatalf("expected unknown-default error, got: %v", err)
	}
}

// The built-in "code" prompt routes to the built-in "merge" prompt, so the
// default workflow is self-contained — a fresh `agentloop init` user gets the
// full plan -> code -> merge chain without writing any prompt file.
func TestDefaultCodePromptRoutesToMerge(t *testing.T) {
	code, err := LoadDefaultPrompt("code")
	if err != nil {
		t.Fatal(err)
	}
	if got := code.Routes["merge"]; got != "loop/merge" {
		t.Errorf("code routes[merge] = %q, want loop/merge", got)
	}
}

// A user file with `default: plan` adopts the built-in's body, concurrency,
// timeout and routes while keeping whatever the user explicitly set in
// front-matter (here: an override of the InputLabel).
func TestLoadPromptDefaultDirectivePullsBody(t *testing.T) {
	path := writeUserPrompt(t, "myplan.md", `---
inputLabel: loop/myplan
inProcessLabel: loop/myplan-in-process
outputLabel: loop/myplan-done
default: plan
---
`)
	p, err := LoadPrompt(path)
	if err != nil {
		t.Fatalf("LoadPrompt: %v", err)
	}
	builtin, err := LoadDefaultPrompt("plan")
	if err != nil {
		t.Fatal(err)
	}
	if p.Body != builtin.Body {
		t.Errorf("body not adopted from default plan")
	}
	if p.Concurrency != builtin.Concurrency {
		t.Errorf("Concurrency = %d, want %d (from default)", p.Concurrency, builtin.Concurrency)
	}
	if p.InputLabel != "loop/myplan" {
		t.Errorf("user-set InputLabel not preserved: %q", p.InputLabel)
	}
}

func TestLoadPromptDefaultDirectiveBodyConflict(t *testing.T) {
	path := writeUserPrompt(t, "x.md", `---
inputLabel: loop/x
inProcessLabel: loop/x-in-process
outputLabel: loop/x-done
default: plan
---
extra body that conflicts
`)
	_, err := LoadPrompt(path)
	if err == nil || !strings.Contains(err.Error(), "cannot combine a body with default") {
		t.Fatalf("expected body+default conflict, got: %v", err)
	}
}

func TestLoadPromptDefaultDirectiveUnknownName(t *testing.T) {
	path := writeUserPrompt(t, "x.md", `---
inputLabel: loop/x
inProcessLabel: loop/x-in-process
outputLabel: loop/x-done
default: not-a-builtin
---
`)
	_, err := LoadPrompt(path)
	if err == nil || !strings.Contains(err.Error(), "unknown default") {
		t.Fatalf("expected unknown-default error, got: %v", err)
	}
}

// writeUserPrompt is a small helper for tests in this file: writes a prompt
// file to a temp dir and returns its absolute path.
func writeUserPrompt(t *testing.T, name, content string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}
