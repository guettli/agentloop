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

// noDefaultsCfg disables the built-in plan/code/merge prompts so tests that
// only exercise user-supplied prompts can assert exact counts without the
// built-ins being silently merged in.
const noDefaultsCfg = validCfg + "defaultPrompts: false\n"

func TestLoadLoopValid(t *testing.T) {
	dir := writeLoop(t, noDefaultsCfg, map[string]string{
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
	dir := writeLoop(t, noDefaultsCfg, nil)
	_, err := LoadLoop(dir)
	if err == nil || !strings.Contains(err.Error(), "no prompts") {
		t.Fatalf("expected no-prompts error, got: %v", err)
	}
}

// With the default workflow on (the default), an empty prompts/ directory is
// no longer a configuration error — the three built-in prompts populate the
// loop on their own.
func TestLoadLoopEmptyPromptsUsesBuiltins(t *testing.T) {
	dir := writeLoop(t, validCfg, nil)
	loop, err := LoadLoop(dir)
	if err != nil {
		t.Fatalf("LoadLoop: %v", err)
	}
	if len(loop.Prompts) != len(DefaultNames) {
		t.Fatalf("expected %d built-in prompts, got %d", len(DefaultNames), len(loop.Prompts))
	}
	for _, name := range DefaultNames {
		if !loop.Builtin[name] {
			t.Errorf("Builtin[%q] = false, want true", name)
		}
	}
}

// A user file named plan.md must fully replace the built-in plan (body and
// metadata), while the unmodified code and merge built-ins stay in effect.
func TestLoadLoopUserOverridesBuiltinByName(t *testing.T) {
	dir := writeLoop(t, validCfg, map[string]string{
		"plan.md": promptMD("loop/plan", "custom plan body"),
	})
	loop, err := LoadLoop(dir)
	if err != nil {
		t.Fatalf("LoadLoop: %v", err)
	}
	if len(loop.Prompts) != len(DefaultNames) {
		t.Fatalf("expected %d prompts, got %d", len(DefaultNames), len(loop.Prompts))
	}
	byName := map[string]*Prompt{}
	for _, p := range loop.Prompts {
		byName[p.Name] = p
	}
	if byName["plan"].Body != "custom plan body" {
		t.Errorf("user plan not used: body = %q", byName["plan"].Body)
	}
	if loop.Builtin["plan"] {
		t.Errorf("Builtin[plan] should be false after override")
	}
	if !loop.Builtin["code"] || !loop.Builtin["merge"] {
		t.Errorf("non-overridden built-ins should remain: %v", loop.Builtin)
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

// A ciPassLabel that does not name some prompt's inputLabel is rejected:
// the CI-pass re-trigger relies on the target being an InputLabel so the
// next tick picks the issue up.
func TestLoadLoopCIPassLabelMustBeInputLabel(t *testing.T) {
	dir := writeLoop(t, validCfg, map[string]string{
		"merge.md": "---\n" +
			"inputLabel: loop/merge\n" +
			"inProcessLabel: loop/merge-in-process\n" +
			"outputLabel: loop/merge-done\n" +
			"ciGateLabel: loop/merge-ci-pending\n" +
			"ciPassLabel: loop/merge-done\n" + // OutputLabel, not InputLabel
			"---\nmerge",
	})
	_, err := LoadLoop(dir)
	if err == nil || !strings.Contains(err.Error(), "ciPassLabel") {
		t.Fatalf("expected ciPassLabel-not-inputLabel error, got: %v", err)
	}
}

// A ciPassLabel that names this prompt's own InputLabel (the merge prompt
// re-triggering itself) loads cleanly.
func TestLoadLoopCIPassLabelOwnInputLabel(t *testing.T) {
	dir := writeLoop(t, validCfg, map[string]string{
		"merge.md": "---\n" +
			"inputLabel: loop/merge\n" +
			"inProcessLabel: loop/merge-in-process\n" +
			"outputLabel: loop/merge-done\n" +
			"ciGateLabel: loop/merge-ci-pending\n" +
			"ciPassLabel: loop/merge\n" +
			"---\nmerge",
	})
	if _, err := LoadLoop(dir); err != nil {
		t.Fatalf("LoadLoop: %v", err)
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
