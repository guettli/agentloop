package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeLoop(t *testing.T, cfg string, prompts map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	promptsDir := filepath.Join(dir, "prompts")
	if err := os.MkdirAll(promptsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range prompts {
		if err := os.WriteFile(filepath.Join(promptsDir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

const validCfg = `
repoURL: https://github.com/guettli/agentloop
usernames: [guettli]
`

func TestLoadLoopValid(t *testing.T) {
	dir := writeLoop(t, validCfg, map[string]string{
		"plan.md": "---\ninputLabel: loop/plan\n---\nplan it",
		"code.md": "---\ninputLabel: loop/code\n---\ncode it",
	})
	loop, err := LoadLoop(dir)
	if err != nil {
		t.Fatalf("LoadLoop: %v", err)
	}
	if len(loop.Prompts) != 2 {
		t.Fatalf("expected 2 prompts, got %d", len(loop.Prompts))
	}
	// sorted by name: code before plan
	if loop.Prompts[0].Name != "code" || loop.Prompts[1].Name != "plan" {
		t.Errorf("prompts not sorted: %q, %q", loop.Prompts[0].Name, loop.Prompts[1].Name)
	}
}

func TestLoadLoopNoPromptsFails(t *testing.T) {
	dir := writeLoop(t, validCfg, nil)
	_, err := LoadLoop(dir)
	if err == nil || !strings.Contains(err.Error(), "no prompts") {
		t.Fatalf("expected no-prompts error, got: %v", err)
	}
}

func TestLoadLoopDuplicateInputLabelFails(t *testing.T) {
	dir := writeLoop(t, validCfg, map[string]string{
		"a.md": "---\ninputLabel: loop/dup\n---\na",
		"b.md": "---\ninputLabel: loop/dup\n---\nb",
	})
	_, err := LoadLoop(dir)
	if err == nil || !strings.Contains(err.Error(), "loop/dup") {
		t.Fatalf("expected duplicate-label error, got: %v", err)
	}
}

// A prompt named "plan-done" derives outputLabel loop/plan-done-done, but its
// inputLabel loop/plan-done collides with the "plan" prompt's outputLabel.
func TestLoadLoopReservedSuffixCollisionFails(t *testing.T) {
	dir := writeLoop(t, validCfg, map[string]string{
		"plan.md":      "---\ninputLabel: loop/plan\n---\nplan",
		"plan-done.md": "---\ninputLabel: loop/plan-done\n---\nplan-done",
	})
	_, err := LoadLoop(dir)
	if err == nil || !strings.Contains(err.Error(), "loop/plan-done") {
		t.Fatalf("expected collision error, got: %v", err)
	}
}
