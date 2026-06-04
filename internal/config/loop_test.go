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
// e.g. base "loop/plan" -> loop/plan, loop/plan-in-process, loop/plan-done.
func promptMD(base, body string) string {
	return "---\n" +
		"inputLabel: " + base + "\n" +
		"inProcessLabel: " + base + InProcessSuffix + "\n" +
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
		"a.md": "---\ninputLabel: loop/dup\ninProcessLabel: loop/a-ip\noutputLabel: loop/a-done\n---\na",
		"b.md": "---\ninputLabel: loop/dup\ninProcessLabel: loop/b-ip\noutputLabel: loop/b-done\n---\nb",
	})
	_, err := LoadLoop(dir)
	if err == nil || !strings.Contains(err.Error(), "loop/dup") {
		t.Fatalf("expected duplicate-label error, got: %v", err)
	}
}

// A route targeting another prompt's input label is accepted (it is the
// happy-path conditional handoff between prompts in the same loop).
func TestLoadLoopRouteToAnotherPromptInput(t *testing.T) {
	dir := writeLoop(t, validCfg, map[string]string{
		"plan.md": "---\n" +
			"inputLabel: loop/plan\n" +
			"inProcessLabel: loop/plan-in-process\n" +
			"outputLabel: loop/plan-done\n" +
			"routes:\n" +
			"  code-ready: loop/code\n" +
			"  escalate: NeedSupervisor\n" +
			"---\nplan",
		"code.md": promptMD("loop/code", "code"),
	})
	if _, err := LoadLoop(dir); err != nil {
		t.Fatalf("LoadLoop: %v", err)
	}
}

// A route target that is some other prompt's inProcessLabel is rejected: it
// would jam the issue into a "processing" state with no live agent.
func TestLoadLoopRouteToInProcessLabelFails(t *testing.T) {
	dir := writeLoop(t, validCfg, map[string]string{
		"plan.md": "---\n" +
			"inputLabel: loop/plan\n" +
			"inProcessLabel: loop/plan-in-process\n" +
			"outputLabel: loop/plan-done\n" +
			"routes:\n" +
			"  go: loop/code-in-process\n" +
			"---\nplan",
		"code.md": promptMD("loop/code", "code"),
	})
	_, err := LoadLoop(dir)
	if err == nil || !strings.Contains(err.Error(), "inProcessLabel") {
		t.Fatalf("expected inProcessLabel error, got: %v", err)
	}
}

// A route target that is not managed by any prompt (and is not NeedSupervisor)
// is rejected — agentloop only creates labels it knows.
func TestLoadLoopRouteToUnknownLabelFails(t *testing.T) {
	dir := writeLoop(t, validCfg, map[string]string{
		"plan.md": "---\n" +
			"inputLabel: loop/plan\n" +
			"inProcessLabel: loop/plan-in-process\n" +
			"outputLabel: loop/plan-done\n" +
			"routes:\n" +
			"  go: loop/never-declared\n" +
			"---\nplan",
	})
	_, err := LoadLoop(dir)
	if err == nil || !strings.Contains(err.Error(), "loop/never-declared") {
		t.Fatalf("expected unknown-target error, got: %v", err)
	}
}

// One prompt's outputLabel collides with another prompt's inputLabel.
func TestLoadLoopLabelCollisionFails(t *testing.T) {
	dir := writeLoop(t, validCfg, map[string]string{
		"plan.md": "---\ninputLabel: loop/plan\ninProcessLabel: loop/plan-ip\noutputLabel: loop/shared\n---\nplan",
		"code.md": "---\ninputLabel: loop/shared\ninProcessLabel: loop/code-ip\noutputLabel: loop/code-done\n---\ncode",
	})
	_, err := LoadLoop(dir)
	if err == nil || !strings.Contains(err.Error(), "loop/shared") {
		t.Fatalf("expected collision error, got: %v", err)
	}
}

// A ciGateLabel that collides with another prompt's input/output label is
// rejected by the loop-level uniqueness check.
func TestLoadLoopCIGateLabelCollisionFails(t *testing.T) {
	dir := writeLoop(t, validCfg, map[string]string{
		"code.md":   "---\ninputLabel: loop/code\ninProcessLabel: loop/code-ip\noutputLabel: loop/code-done\nciGateLabel: loop/shared\n---\ncode",
		"review.md": "---\ninputLabel: loop/shared\ninProcessLabel: loop/review-ip\noutputLabel: loop/review-done\n---\nreview",
	})
	_, err := LoadLoop(dir)
	if err == nil || !strings.Contains(err.Error(), "loop/shared") {
		t.Fatalf("expected collision error, got: %v", err)
	}
}

// A route target that lands on another prompt's ciGateLabel is rejected: it
// would jam the issue into a holding state with no live agent.
func TestLoadLoopRouteToCIGateLabelFails(t *testing.T) {
	dir := writeLoop(t, validCfg, map[string]string{
		"plan.md": "---\n" +
			"inputLabel: loop/plan\n" +
			"inProcessLabel: loop/plan-in-process\n" +
			"outputLabel: loop/plan-done\n" +
			"routes:\n" +
			"  go: loop/code-ci-pending\n" +
			"---\nplan",
		"code.md": "---\ninputLabel: loop/code\ninProcessLabel: loop/code-in-process\noutputLabel: loop/code-done\nciGateLabel: loop/code-ci-pending\n---\ncode",
	})
	_, err := LoadLoop(dir)
	if err == nil || !strings.Contains(err.Error(), "ciGateLabel") {
		t.Fatalf("expected ciGateLabel-route error, got: %v", err)
	}
}
