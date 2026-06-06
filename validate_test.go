package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// scaffoldLoop creates loopDir/<name>/{config.yaml,acpx-config,prompts/} from
// the supplied bodies. Empty values fall back to known-good defaults so test
// cases only need to override the file they exercise.
func scaffoldLoop(t *testing.T, loopDir, name, configYAML, acpxBody string, prompts map[string]string) {
	t.Helper()
	dir := filepath.Join(loopDir, name)
	if err := os.MkdirAll(filepath.Join(dir, "prompts"), 0o755); err != nil {
		t.Fatal(err)
	}
	if configYAML == "" {
		configYAML = "repoURL: https://github.com/guettli/agentloop\nusernames: [guettli]\n"
	}
	if acpxBody == "" {
		acpxBody = "agent: claude\n"
	}
	mustWrite := func(p, body string) {
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite(filepath.Join(dir, "config.yaml"), configYAML)
	mustWrite(filepath.Join(dir, "acpx-config"), acpxBody)
	for n, body := range prompts {
		mustWrite(filepath.Join(dir, "prompts", n), body)
	}
}

// validPromptMD returns the front-matter + body of a syntactically valid
// prompt named after base (e.g. "loop/plan").
func validPromptMD(base, body string) string {
	return "---\n" +
		"inputLabel: " + base + "\n" +
		"inProcessLabel: " + base + "-in-process\n" +
		"outputLabel: " + base + "-done\n" +
		"---\n" + body
}

// TestValidateLoopsAcceptsValid covers the happy path: every config parses
// strictly, every prompt declares all three required labels.
func TestValidateLoopsAcceptsValid(t *testing.T) {
	loopDir := t.TempDir()
	scaffoldLoop(t, loopDir, "ok", "", "", map[string]string{
		"plan.md": validPromptMD("loop/plan", "plan body"),
	})
	configs, _ := filepath.Glob(filepath.Join(loopDir, "*", "config.yaml"))
	if err := validateLoops(configs); err != nil {
		t.Fatalf("validateLoops should accept valid configs: %v", err)
	}
}

// TestValidateLoopsRejectsUnknownPromptField is the regression test for the
// processingLabel-vs-inProcessLabel incident: an unknown front-matter field
// must be reported, naming the file and the field.
func TestValidateLoopsRejectsUnknownPromptField(t *testing.T) {
	loopDir := t.TempDir()
	bad := "---\n" +
		"inputLabel: loop/plan\n" +
		"processingLabel: loop/plan-in-process\n" + // typo: should be inProcessLabel
		"outputLabel: loop/plan-done\n" +
		"---\nplan"
	scaffoldLoop(t, loopDir, "bad", "", "", map[string]string{"plan.md": bad})
	configs, _ := filepath.Glob(filepath.Join(loopDir, "*", "config.yaml"))

	err := validateLoops(configs)
	if err == nil {
		t.Fatal("expected validateLoops to reject unknown front-matter field")
	}
	msg := err.Error()
	if !strings.Contains(msg, "processingLabel") {
		t.Errorf("error should name the bad field, got: %v", err)
	}
	if !strings.Contains(msg, "plan.md") {
		t.Errorf("error should name the offending file, got: %v", err)
	}
}

// TestValidateLoopsRejectsUnknownConfigField checks the same strict-decoder
// guarantee for config.yaml.
func TestValidateLoopsRejectsUnknownConfigField(t *testing.T) {
	loopDir := t.TempDir()
	badCfg := "repoURL: https://github.com/guettli/agentloop\nusernames: [guettli]\nbogusField: 42\n"
	scaffoldLoop(t, loopDir, "bad", badCfg, "", map[string]string{
		"plan.md": validPromptMD("loop/plan", "plan body"),
	})
	configs, _ := filepath.Glob(filepath.Join(loopDir, "*", "config.yaml"))

	err := validateLoops(configs)
	if err == nil || !strings.Contains(err.Error(), "bogusField") {
		t.Fatalf("expected bogusField error, got: %v", err)
	}
}

// TestValidateLoopsRejectsUnknownAcpxField guards the third config file.
func TestValidateLoopsRejectsUnknownAcpxField(t *testing.T) {
	loopDir := t.TempDir()
	scaffoldLoop(t, loopDir, "bad", "", "agent: claude\nbogus: x\n", map[string]string{
		"plan.md": validPromptMD("loop/plan", "plan body"),
	})
	configs, _ := filepath.Glob(filepath.Join(loopDir, "*", "config.yaml"))

	err := validateLoops(configs)
	if err == nil || !strings.Contains(err.Error(), "bogus") {
		t.Fatalf("expected acpx-config bogus error, got: %v", err)
	}
}

// TestValidateLoopsCollectsErrorsFromMultipleLoops verifies that one bad
// loop does not mask another: the operator sees every problem at once.
func TestValidateLoopsCollectsErrorsFromMultipleLoops(t *testing.T) {
	loopDir := t.TempDir()
	scaffoldLoop(t, loopDir, "first", "", "", map[string]string{
		"plan.md": "---\ninputLabel: loop/a\nprocessingLabel: x\noutputLabel: loop/a-done\n---\n",
	})
	scaffoldLoop(t, loopDir, "second", "repoURL: x\nusernames: [u]\nweird: 1\n", "", nil)

	configs, _ := filepath.Glob(filepath.Join(loopDir, "*", "config.yaml"))
	err := validateLoops(configs)
	if err == nil {
		t.Fatal("expected validateLoops to fail")
	}
	msg := err.Error()
	if !strings.Contains(msg, "first") || !strings.Contains(msg, "second") {
		t.Errorf("expected both loops named in error, got: %v", err)
	}
}

// TestRunAllAbortsOnInvalidConfig is the upfront-validation contract: if any
// loop is invalid runAll must fail before launching any goroutine.
func TestRunAllAbortsOnInvalidConfig(t *testing.T) {
	loopDir := t.TempDir()
	dataDir := t.TempDir()
	scaffoldLoop(t, loopDir, "bad", "", "", map[string]string{
		"plan.md": "---\ninputLabel: loop/plan\nprocessingLabel: loop/plan-in-process\noutputLabel: loop/plan-done\n---\nplan",
	})

	err := runAll(context.Background(), loopDir, dataDir)
	if err == nil {
		t.Fatal("runAll should fail when a loop config is invalid")
	}
	if !strings.Contains(err.Error(), "processingLabel") {
		t.Errorf("expected processingLabel in error, got: %v", err)
	}
}

// TestValidateCommandExitsZeroOnValid runs the validate subcommand against a
// good tree and expects success.
func TestValidateCommandExitsZeroOnValid(t *testing.T) {
	loopDir := t.TempDir()
	scaffoldLoop(t, loopDir, "ok", "", "", map[string]string{
		"plan.md": validPromptMD("loop/plan", "plan body"),
	})
	cmd := newValidateCmd()
	cmd.SetArgs([]string{"--loop", loopDir})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("validate should succeed on a clean tree: %v", err)
	}
}

// TestValidateCommandExitsNonZeroOnBadField runs the subcommand against the
// processingLabel typo from the issue and confirms it errors.
func TestValidateCommandExitsNonZeroOnBadField(t *testing.T) {
	loopDir := t.TempDir()
	scaffoldLoop(t, loopDir, "bad", "", "", map[string]string{
		"plan.md": "---\ninputLabel: loop/plan\nprocessingLabel: loop/plan-in-process\noutputLabel: loop/plan-done\n---\nplan",
	})
	cmd := newValidateCmd()
	cmd.SetArgs([]string{"--loop", loopDir})
	err := cmd.Execute()
	if err == nil {
		t.Fatal("validate should fail on bad front-matter")
	}
	if !strings.Contains(err.Error(), "processingLabel") {
		t.Errorf("error should mention bad field, got: %v", err)
	}
}

// TestValidateCommandReportsEmptyLoopDir is a guardrail: an empty loop
// directory is almost certainly a misconfiguration (the user pointed the
// flag at the wrong path), so we surface it rather than silently passing.
func TestValidateCommandReportsEmptyLoopDir(t *testing.T) {
	cmd := newValidateCmd()
	cmd.SetArgs([]string{"--loop", t.TempDir()})
	err := cmd.Execute()
	if err == nil {
		t.Fatal("empty loop dir should be reported")
	}
	var pathErr *os.PathError
	if errors.As(err, &pathErr) {
		t.Fatalf("did not expect a path error, got: %v", err)
	}
}
