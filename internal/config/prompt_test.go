package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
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

func TestLoadPromptExplicitLabels(t *testing.T) {
	path := writePrompt(t, "plan.md", `---
inputLabel: loop/plan
processingLabel: loop/plan-in-progress
outputLabel: loop/plan-done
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
	if p.ProcessingLabel != "loop/plan-in-progress" || p.OutputLabel != "loop/plan-done" {
		t.Errorf("labels = %q / %q", p.ProcessingLabel, p.OutputLabel)
	}
	if !p.OpenOnly {
		t.Errorf("OpenOnly should default to true")
	}
	if p.Concurrency != DefaultConcurrency {
		t.Errorf("Concurrency = %d", p.Concurrency)
	}
	if p.Timeout != DefaultTimeout {
		t.Errorf("Timeout = %s, want %s", p.Timeout, DefaultTimeout)
	}
	if p.Body != "Please plan issue {{number}}." {
		t.Errorf("Body = %q", p.Body)
	}
}

func TestLoadPromptRequiresAllLabels(t *testing.T) {
	cases := map[string]string{
		"missing processingLabel": "---\ninputLabel: loop/plan\noutputLabel: loop/plan-done\n---\nb",
		"missing outputLabel":     "---\ninputLabel: loop/plan\nprocessingLabel: loop/plan-in-progress\n---\nb",
	}
	for name, content := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := LoadPrompt(writePrompt(t, "x.md", content))
			if err == nil || !strings.Contains(err.Error(), "Label") {
				t.Fatalf("expected a required-label error, got: %v", err)
			}
		})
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
processingLabel: loop/x-in-progress
outputLabel: loop/x-done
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

func TestLoadPromptExplicitTimeout(t *testing.T) {
	path := writePrompt(t, "x.md", `---
inputLabel: loop/x
processingLabel: loop/x-in-progress
outputLabel: loop/x-done
timeout: 45m
---
body
`)
	p, err := LoadPrompt(path)
	if err != nil {
		t.Fatalf("LoadPrompt: %v", err)
	}
	if p.Timeout != 45*time.Minute {
		t.Errorf("Timeout = %s, want 45m", p.Timeout)
	}
}

func TestLoadPromptBadTimeout(t *testing.T) {
	cases := map[string]string{
		"unparseable": `---
inputLabel: loop/x
processingLabel: loop/x-in-progress
outputLabel: loop/x-done
timeout: forever
---
body
`,
		"non-positive": `---
inputLabel: loop/x
processingLabel: loop/x-in-progress
outputLabel: loop/x-done
timeout: 0s
---
body
`,
	}
	for name, content := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := LoadPrompt(writePrompt(t, "x.md", content))
			if err == nil || !strings.Contains(err.Error(), "timeout") {
				t.Fatalf("expected a timeout error, got: %v", err)
			}
		})
	}
}

func TestLoadPromptRoutes(t *testing.T) {
	path := writePrompt(t, "plan.md", `---
inputLabel: loop/plan
processingLabel: loop/plan-in-progress
outputLabel: loop/plan-done
routes:
  code-ready: loop/code
  escalate: NeedSupervisor
---
plan body
`)
	p, err := LoadPrompt(path)
	if err != nil {
		t.Fatalf("LoadPrompt: %v", err)
	}
	if p.Routes["code-ready"] != "loop/code" || p.Routes["escalate"] != "NeedSupervisor" {
		t.Errorf("Routes = %#v", p.Routes)
	}
}

func TestLoadPromptRoutesBadTarget(t *testing.T) {
	path := writePrompt(t, "x.md", `---
inputLabel: loop/x
processingLabel: loop/x-in-progress
outputLabel: loop/x-done
routes:
  go: not-a-loop-label
---
body
`)
	_, err := LoadPrompt(path)
	if err == nil || !strings.Contains(err.Error(), "not-a-loop-label") {
		t.Fatalf("expected bad-target error, got: %v", err)
	}
}

func TestLoadPromptRoutesEmptyTarget(t *testing.T) {
	path := writePrompt(t, "x.md", `---
inputLabel: loop/x
processingLabel: loop/x-in-progress
outputLabel: loop/x-done
routes:
  go: ""
---
body
`)
	_, err := LoadPrompt(path)
	if err == nil || !strings.Contains(err.Error(), "must not be empty") {
		t.Fatalf("expected empty-target error, got: %v", err)
	}
}

func TestLoadPromptBadConcurrency(t *testing.T) {
	path := writePrompt(t, "x.md", `---
inputLabel: loop/x
processingLabel: loop/x-in-progress
outputLabel: loop/x-done
concurrency: 0
---
body
`)
	_, err := LoadPrompt(path)
	if err == nil || !strings.Contains(err.Error(), "concurrency") {
		t.Fatalf("expected concurrency error, got: %v", err)
	}
}
