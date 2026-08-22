package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeRepo(t *testing.T, cfg string, prompts map[string]string) string {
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

// noDefaultsCfg disables the built-in plan/code prompts so tests that only
// exercise user-supplied prompts can assert exact counts without the built-ins
// being silently merged in.
const noDefaultsCfg = validCfg + "defaultPrompts: false\n"

func TestLoadRepoValid(t *testing.T) {
	dir := writeRepo(t, noDefaultsCfg, map[string]string{
		"plan.md": promptMD("loop/plan", "plan it"),
		"code.md": promptMD("loop/code", "code it"),
	})
	repo, err := LoadRepo(dir)
	if err != nil {
		t.Fatalf("LoadRepo: %v", err)
	}
	if len(repo.Prompts) != 2 {
		t.Fatalf("expected 2 prompts, got %d", len(repo.Prompts))
	}
	// sorted by name: code before plan
	if repo.Prompts[0].Name != "code" || repo.Prompts[1].Name != "plan" {
		t.Errorf("prompts not sorted: %q, %q", repo.Prompts[0].Name, repo.Prompts[1].Name)
	}
}

func TestLoadRepoNoPromptsFails(t *testing.T) {
	dir := writeRepo(t, noDefaultsCfg, nil)
	_, err := LoadRepo(dir)
	if err == nil || !strings.Contains(err.Error(), "no prompts") {
		t.Fatalf("expected no-prompts error, got: %v", err)
	}
}

// With the default workflow on (the default), an empty prompts/ directory is
// no longer a configuration error — the built-in prompts populate the repo on
// their own.
func TestLoadRepoEmptyPromptsUsesBuiltins(t *testing.T) {
	dir := writeRepo(t, validCfg, nil)
	repo, err := LoadRepo(dir)
	if err != nil {
		t.Fatalf("LoadRepo: %v", err)
	}
	if len(repo.Prompts) != len(DefaultNames) {
		t.Fatalf("expected %d built-in prompts, got %d", len(DefaultNames), len(repo.Prompts))
	}
	for _, name := range DefaultNames {
		if !repo.Builtin[name] {
			t.Errorf("Builtin[%q] = false, want true", name)
		}
	}
}

// A user file named plan.md must fully replace the built-in plan (body and
// metadata), while the unmodified code built-in stays in effect.
func TestLoadRepoUserOverridesBuiltinByName(t *testing.T) {
	dir := writeRepo(t, validCfg, map[string]string{
		"plan.md": promptMD("loop/plan", "custom plan body"),
	})
	repo, err := LoadRepo(dir)
	if err != nil {
		t.Fatalf("LoadRepo: %v", err)
	}
	if len(repo.Prompts) != len(DefaultNames) {
		t.Fatalf("expected %d prompts, got %d", len(DefaultNames), len(repo.Prompts))
	}
	byName := map[string]*Prompt{}
	for _, p := range repo.Prompts {
		byName[p.Name] = p
	}
	if byName["plan"].Body != "custom plan body" {
		t.Errorf("user plan not used: body = %q", byName["plan"].Body)
	}
	if repo.Builtin["plan"] {
		t.Errorf("Builtin[plan] should be false after override")
	}
	if !repo.Builtin["code"] {
		t.Errorf("non-overridden built-ins should remain: %v", repo.Builtin)
	}
}

func TestLoadRepoDuplicateInputLabelFails(t *testing.T) {
	dir := writeRepo(t, validCfg, map[string]string{
		"a.md": "---\ninputLabel: loop/dup\ninProcessLabel: loop/a-ip\noutputLabel: loop/a-done\n---\na",
		"b.md": "---\ninputLabel: loop/dup\ninProcessLabel: loop/b-ip\noutputLabel: loop/b-done\n---\nb",
	})
	_, err := LoadRepo(dir)
	if err == nil || !strings.Contains(err.Error(), "loop/dup") {
		t.Fatalf("expected duplicate-label error, got: %v", err)
	}
}

// A route targeting another prompt's input label is accepted (it is the
// happy-path conditional handoff between prompts in the same repo).
func TestLoadRepoRouteToAnotherPromptInput(t *testing.T) {
	dir := writeRepo(t, validCfg, map[string]string{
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
	if _, err := LoadRepo(dir); err != nil {
		t.Fatalf("LoadRepo: %v", err)
	}
}

// A route target that is some other prompt's inProcessLabel is rejected: it
// would jam the issue into a "processing" state with no live agent.
func TestLoadRepoRouteToInProcessLabelFails(t *testing.T) {
	dir := writeRepo(t, validCfg, map[string]string{
		"plan.md": "---\n" +
			"inputLabel: loop/plan\n" +
			"inProcessLabel: loop/plan-in-process\n" +
			"outputLabel: loop/plan-done\n" +
			"routes:\n" +
			"  go: loop/code-in-process\n" +
			"---\nplan",
		"code.md": promptMD("loop/code", "code"),
	})
	_, err := LoadRepo(dir)
	if err == nil || !strings.Contains(err.Error(), "inProcessLabel") {
		t.Fatalf("expected inProcessLabel error, got: %v", err)
	}
}

// A route target that is not managed by any prompt (and is not NeedSupervisor)
// is rejected — agentloop only creates labels it knows.
func TestLoadRepoRouteToUnknownLabelFails(t *testing.T) {
	dir := writeRepo(t, validCfg, map[string]string{
		"plan.md": "---\n" +
			"inputLabel: loop/plan\n" +
			"inProcessLabel: loop/plan-in-process\n" +
			"outputLabel: loop/plan-done\n" +
			"routes:\n" +
			"  go: loop/never-declared\n" +
			"---\nplan",
	})
	_, err := LoadRepo(dir)
	if err == nil || !strings.Contains(err.Error(), "loop/never-declared") {
		t.Fatalf("expected unknown-target error, got: %v", err)
	}
}

// A plain (non-loop/*) route target that no prompt declared in its
// parkingLabels is rejected at repo scope — most dangerously a typo in the
// destructive `close` route (`closed`), which would otherwise create a junk
// label and park the issue instead of closing it.
func TestLoadRepoRouteToUndeclaredParkTargetFails(t *testing.T) {
	dir := writeRepo(t, validCfg, map[string]string{
		"plan.md": "---\n" +
			"inputLabel: loop/plan\n" +
			"inProcessLabel: loop/plan-in-process\n" +
			"outputLabel: loop/plan-done\n" +
			"routes:\n" +
			"  done: closed\n" +
			"---\nplan",
	})
	_, err := LoadRepo(dir)
	if err == nil || !strings.Contains(err.Error(), "closed") {
		t.Fatalf("expected undeclared-park-target error mentioning %q, got: %v", "closed", err)
	}
}

// A plain route target declared in the prompt's parkingLabels loads cleanly at
// repo scope (the built-in triage prompt's `backlog: later`).
func TestLoadRepoRouteToDeclaredParkTarget(t *testing.T) {
	dir := writeRepo(t, validCfg, map[string]string{
		"plan.md": "---\n" +
			"inputLabel: loop/plan\n" +
			"inProcessLabel: loop/plan-in-process\n" +
			"outputLabel: loop/plan-done\n" +
			"routes:\n" +
			"  backlog: later\n" +
			"parkingLabels: [later]\n" +
			"---\nplan",
	})
	if _, err := LoadRepo(dir); err != nil {
		t.Fatalf("LoadRepo: %v", err)
	}
}

// One prompt's outputLabel collides with another prompt's inputLabel.
func TestLoadRepoLabelCollisionFails(t *testing.T) {
	dir := writeRepo(t, validCfg, map[string]string{
		"plan.md": "---\ninputLabel: loop/plan\ninProcessLabel: loop/plan-ip\noutputLabel: loop/shared\n---\nplan",
		"code.md": "---\ninputLabel: loop/shared\ninProcessLabel: loop/code-ip\noutputLabel: loop/code-done\n---\ncode",
	})
	_, err := LoadRepo(dir)
	if err == nil || !strings.Contains(err.Error(), "loop/shared") {
		t.Fatalf("expected collision error, got: %v", err)
	}
}

// A questionsLabel that collides with another prompt's label is rejected by
// the repo-level uniqueness check — the mutually-exclusive loop/* invariant
// would otherwise be broken (issue #899).
func TestLoadRepoQuestionsLabelCollisionFails(t *testing.T) {
	dir := writeRepo(t, validCfg, map[string]string{
		"plan.md":   "---\ninputLabel: loop/plan\ninProcessLabel: loop/plan-ip\noutputLabel: loop/plan-done\nquestionsLabel: loop/shared\n---\nplan",
		"review.md": "---\ninputLabel: loop/shared\ninProcessLabel: loop/review-ip\noutputLabel: loop/review-done\n---\nreview",
	})
	_, err := LoadRepo(dir)
	if err == nil || !strings.Contains(err.Error(), "loop/shared") {
		t.Fatalf("expected collision error, got: %v", err)
	}
}

// A ciGateLabel that collides with another prompt's input/output label is
// rejected by the repo-level uniqueness check.
func TestLoadRepoCIGateLabelCollisionFails(t *testing.T) {
	dir := writeRepo(t, validCfg, map[string]string{
		"code.md":   "---\ninputLabel: loop/code\ninProcessLabel: loop/code-ip\noutputLabel: loop/code-done\nciGateLabel: loop/shared\n---\ncode",
		"review.md": "---\ninputLabel: loop/shared\ninProcessLabel: loop/review-ip\noutputLabel: loop/review-done\n---\nreview",
	})
	_, err := LoadRepo(dir)
	if err == nil || !strings.Contains(err.Error(), "loop/shared") {
		t.Fatalf("expected collision error, got: %v", err)
	}
}

// A ciPassLabel that does not name some prompt's inputLabel is rejected:
// the CI-pass re-trigger relies on the target being an InputLabel so the
// next tick picks the issue up.
func TestLoadRepoCIPassLabelMustBeInputLabel(t *testing.T) {
	dir := writeRepo(t, validCfg, map[string]string{
		"x.md": "---\n" +
			"inputLabel: loop/x\n" +
			"inProcessLabel: loop/x-in-process\n" +
			"outputLabel: loop/x-done\n" +
			"ciGateLabel: loop/x-ci-pending\n" +
			"ciPassLabel: loop/x-done\n" + // OutputLabel, not InputLabel
			"---\nx",
	})
	_, err := LoadRepo(dir)
	if err == nil || !strings.Contains(err.Error(), "ciPassLabel") {
		t.Fatalf("expected ciPassLabel-not-inputLabel error, got: %v", err)
	}
}

// A ciPassLabel that names this prompt's own InputLabel (so the prompt
// re-triggers itself after CI passes) loads cleanly.
func TestLoadRepoCIPassLabelOwnInputLabel(t *testing.T) {
	dir := writeRepo(t, validCfg, map[string]string{
		"x.md": "---\n" +
			"inputLabel: loop/x\n" +
			"inProcessLabel: loop/x-in-process\n" +
			"outputLabel: loop/x-done\n" +
			"ciGateLabel: loop/x-ci-pending\n" +
			"ciPassLabel: loop/x\n" +
			"---\nx",
	})
	if _, err := LoadRepo(dir); err != nil {
		t.Fatalf("LoadRepo: %v", err)
	}
}

// A route target that lands on another prompt's ciGateLabel is rejected: it
// would jam the issue into a holding state with no live agent.
func TestLoadRepoRouteToCIGateLabelFails(t *testing.T) {
	dir := writeRepo(t, validCfg, map[string]string{
		"plan.md": "---\n" +
			"inputLabel: loop/plan\n" +
			"inProcessLabel: loop/plan-in-process\n" +
			"outputLabel: loop/plan-done\n" +
			"routes:\n" +
			"  go: loop/code-ci-pending\n" +
			"---\nplan",
		"code.md": "---\ninputLabel: loop/code\ninProcessLabel: loop/code-in-process\noutputLabel: loop/code-done\nciGateLabel: loop/code-ci-pending\n---\ncode",
	})
	_, err := LoadRepo(dir)
	if err == nil || !strings.Contains(err.Error(), "ciGateLabel") {
		t.Fatalf("expected ciGateLabel-route error, got: %v", err)
	}
}
