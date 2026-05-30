package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writePrompt(t *testing.T, name, content string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadPromptDerivesLabels(t *testing.T) {
	path := writePrompt(t, "plan.md", `---
inputLabel: loop/plan
---
Please plan issue {{number}}.
`)
	p, err := LoadPrompt(path)
	if err != nil {
		t.Fatalf("LoadPrompt: %v", err)
	}
	if p.Name != "plan" {
		t.Errorf("Name = %q", p.Name)
	}
	if p.ProcessingLabel != "loop/plan-in-progress" {
		t.Errorf("ProcessingLabel = %q", p.ProcessingLabel)
	}
	if p.OutputLabel != "loop/plan-done" {
		t.Errorf("OutputLabel = %q", p.OutputLabel)
	}
	if !p.OpenOnly {
		t.Errorf("OpenOnly should default to true")
	}
	if p.Concurrency != DefaultConcurrency {
		t.Errorf("Concurrency = %d", p.Concurrency)
	}
	if p.Body != "Please plan issue {{number}}." {
		t.Errorf("Body = %q", p.Body)
	}
}

func TestLoadPromptExplicitOverrides(t *testing.T) {
	path := writePrompt(t, "code.md", `---
inputLabel: loop/code
processingLabel: loop/code-running
outputLabel: loop/code-finished
openOnly: false
concurrency: 3
---
Write the code.
`)
	p, err := LoadPrompt(path)
	if err != nil {
		t.Fatalf("LoadPrompt: %v", err)
	}
	if p.ProcessingLabel != "loop/code-running" || p.OutputLabel != "loop/code-finished" {
		t.Errorf("overrides not applied: %+v", p)
	}
	if p.OpenOnly {
		t.Errorf("OpenOnly should be false")
	}
	if p.Concurrency != 3 {
		t.Errorf("Concurrency = %d", p.Concurrency)
	}
}

func TestLoadPromptUnknownFieldFails(t *testing.T) {
	path := writePrompt(t, "x.md", `---
inputLabel: loop/x
bogus: 1
---
body
`)
	_, err := LoadPrompt(path)
	if err == nil || !strings.Contains(err.Error(), "bogus") {
		t.Fatalf("expected unknown-field error, got: %v", err)
	}
}

func TestLoadPromptMissingInputLabel(t *testing.T) {
	path := writePrompt(t, "x.md", `---
openOnly: true
---
body
`)
	_, err := LoadPrompt(path)
	if err == nil || !strings.Contains(err.Error(), "inputLabel") {
		t.Fatalf("expected inputLabel error, got: %v", err)
	}
}

func TestLoadPromptNamespaceEnforced(t *testing.T) {
	path := writePrompt(t, "x.md", `---
inputLabel: plan
---
body
`)
	_, err := LoadPrompt(path)
	if err == nil || !strings.Contains(err.Error(), "namespace") {
		t.Fatalf("expected namespace error, got: %v", err)
	}
}

func TestLoadPromptEmptyBodyFails(t *testing.T) {
	path := writePrompt(t, "x.md", `---
inputLabel: loop/x
---
`)
	_, err := LoadPrompt(path)
	if err == nil || !strings.Contains(err.Error(), "body") {
		t.Fatalf("expected empty-body error, got: %v", err)
	}
}

func TestLoadPromptNoFrontMatterFails(t *testing.T) {
	path := writePrompt(t, "x.md", "Just a body, no front-matter.\n")
	_, err := LoadPrompt(path)
	if err == nil || !strings.Contains(err.Error(), "front-matter") {
		t.Fatalf("expected front-matter error, got: %v", err)
	}
}

func TestLoadPromptUnclosedFrontMatterFails(t *testing.T) {
	path := writePrompt(t, "x.md", "---\ninputLabel: loop/x\nbody without close\n")
	_, err := LoadPrompt(path)
	if err == nil || !strings.Contains(err.Error(), "not closed") {
		t.Fatalf("expected unclosed error, got: %v", err)
	}
}

func TestLoadPromptBadConcurrency(t *testing.T) {
	path := writePrompt(t, "x.md", `---
inputLabel: loop/x
concurrency: 0
---
body
`)
	_, err := LoadPrompt(path)
	if err == nil || !strings.Contains(err.Error(), "concurrency") {
		t.Fatalf("expected concurrency error, got: %v", err)
	}
}
