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

// promptMD builds prompt front-matter declaring all three labels from base,
// e.g. base "loop/plan" -> loop/plan, loop/plan-in-progress, loop/plan-done.
func promptMD(base, body string) string {
	return "---\n" +
		"inputLabel: " + base + "\n" +
		"processingLabel: " + base + InProgressSuffix + "\n" +
		"outputLabel: " + base + DoneSuffix + "\n" +
		"---\n" + body
}

func TestLoadLoopValid(t *testing.T) {
	dir := writeLoop(t, validCfg, map[string]string{
		"plan.md": promptMD("loop/plan", "plan it"),
		"code.md": promptMD("loop/code", "code it"),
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
		"a.md": "---\ninputLabel: loop/dup\nprocessingLabel: loop/a-ip\noutputLabel: loop/a-done\n---\na",
		"b.md": "---\ninputLabel: loop/dup\nprocessingLabel: loop/b-ip\noutputLabel: loop/b-done\n---\nb",
	})
	_, err := LoadLoop(dir)
	if err == nil || !strings.Contains(err.Error(), "loop/dup") {
		t.Fatalf("expected duplicate-label error, got: %v", err)
	}
}

// One prompt's outputLabel collides with another prompt's inputLabel.
func TestLoadLoopLabelCollisionFails(t *testing.T) {
	dir := writeLoop(t, validCfg, map[string]string{
		"plan.md": "---\ninputLabel: loop/plan\nprocessingLabel: loop/plan-ip\noutputLabel: loop/shared\n---\nplan",
		"code.md": "---\ninputLabel: loop/shared\nprocessingLabel: loop/code-ip\noutputLabel: loop/code-done\n---\ncode",
	})
	_, err := LoadLoop(dir)
	if err == nil || !strings.Contains(err.Error(), "loop/shared") {
		t.Fatalf("expected collision error, got: %v", err)
	}
}
