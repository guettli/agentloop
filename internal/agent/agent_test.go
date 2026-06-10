package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeTemp(t *testing.T, name, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadConfig(t *testing.T) {
	path := writeTemp(t, "acpx-config", "agent: claude\nglobalArgs: [--json-strict]\npromptArgs: [--model, sonnet]\n")
	c, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if c.Agent != "claude" || len(c.GlobalArgs) != 1 || len(c.PromptArgs) != 2 {
		t.Fatalf("got %+v", c)
	}
}

// WriteConfig is what the Kubernetes JobDispatcher uses to stage the loop's
// acpx-config for the worker Pod; it must round-trip through LoadConfig so the
// worker loads exactly what the leader resolved.
func TestWriteConfigRoundTrips(t *testing.T) {
	runDir := t.TempDir()
	in := &Config{
		Agent:      "claude",
		GlobalArgs: []string{"--approve-all"},
		PromptArgs: []string{"--model", "sonnet"},
		Account:    "personal",
		Timeout:    1800,
	}
	path, err := WriteConfig(runDir, in)
	if err != nil {
		t.Fatalf("WriteConfig: %v", err)
	}
	if filepath.Base(path) != AcpxConfigFile {
		t.Errorf("path = %q, want basename %q", path, AcpxConfigFile)
	}
	out, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig of staged file: %v", err)
	}
	if out.Agent != in.Agent || len(out.GlobalArgs) != 1 || out.GlobalArgs[0] != "--approve-all" ||
		len(out.PromptArgs) != 2 || out.Account != "personal" || out.Timeout != 1800 {
		t.Errorf("round-trip mismatch: %+v", out)
	}
}

func TestLoadConfigAccount(t *testing.T) {
	path := writeTemp(t, "acpx-config", "agent: claude\naccount: personal\n")
	c, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if c.Account != "personal" {
		t.Errorf("Account = %q, want %q", c.Account, "personal")
	}
}

func TestLoadConfigUnknownField(t *testing.T) {
	path := writeTemp(t, "acpx-config", "agent: claude\nbogus: 1\n")
	if _, err := LoadConfig(path); err == nil || !strings.Contains(err.Error(), "bogus") {
		t.Fatalf("expected unknown-field error, got %v", err)
	}
}

func TestLoadConfigMissingAgent(t *testing.T) {
	path := writeTemp(t, "acpx-config", "args: [x]\n")
	if _, err := LoadConfig(path); err == nil || !strings.Contains(err.Error(), "agent") {
		t.Fatalf("expected agent-required error, got %v", err)
	}
}

func TestArgsOrder(t *testing.T) {
	s := StartSpec{
		Config:     &Config{Agent: "codex", GlobalArgs: []string{"--json-strict"}, PromptArgs: []string{"--model", "x"}},
		Session:    "agentloop-r-issue-7",
		PromptPath: "/p.md",
	}
	got := strings.Join(s.args(), " ")
	want := "--json-strict --format json codex --model x -s agentloop-r-issue-7 --file /p.md"
	if got != want {
		t.Fatalf("args = %q, want %q", got, want)
	}
}

// TestArgsUsesSpecTimeoutSecsOverride: when StartSpec.TimeoutSecs is set, the
// acpx --timeout flag must reflect the per-prompt budget rather than the
// loop-wide Config.Timeout. Lets a single long-running prompt extend the run
// budget without raising the loop-wide default. See issue #298.
func TestArgsUsesSpecTimeoutSecsOverride(t *testing.T) {
	s := StartSpec{
		Config:      &Config{Agent: "claude", Timeout: 1800},
		Session:     "agentloop-r-issue-7",
		PromptPath:  "/p.md",
		TimeoutSecs: 5400,
	}
	got := strings.Join(s.args(), " ")
	if !strings.Contains(got, "--timeout 5400 ") {
		t.Errorf("args missing per-prompt --timeout override: %q", got)
	}
	if strings.Contains(got, "--timeout 1800 ") {
		t.Errorf("args used Config.Timeout instead of TimeoutSecs: %q", got)
	}
}

// TestArgsFallsBackToConfigTimeoutWhenSpecZero: when TimeoutSecs is 0 the
// acpx --timeout flag falls back to the loop-wide Config.Timeout. Keeps
// today's behaviour for any caller that does not opt in to a per-prompt
// override.
func TestArgsFallsBackToConfigTimeoutWhenSpecZero(t *testing.T) {
	s := StartSpec{
		Config:     &Config{Agent: "claude", Timeout: 1800},
		Session:    "agentloop-r-issue-7",
		PromptPath: "/p.md",
	}
	got := strings.Join(s.args(), " ")
	if !strings.Contains(got, "--timeout 1800 ") {
		t.Errorf("args missing fallback --timeout 1800: %q", got)
	}
}

func TestEnsureSessionArgs(t *testing.T) {
	s := StartSpec{
		Config:  &Config{Agent: "claude", GlobalArgs: []string{"--approve-all"}},
		Session: "agentloop-r-issue-7",
	}
	got := strings.Join(s.ensureSessionArgs(), " ")
	want := "--approve-all claude sessions ensure --name agentloop-r-issue-7"
	if got != want {
		t.Fatalf("ensureSessionArgs = %q, want %q", got, want)
	}
}

func TestRenderPrompt(t *testing.T) {
	out := RenderPrompt("do the thing", Issue{Number: 7, Title: "Fix", URL: "http://x/7", Body: "details"})
	for _, want := range []string{"do the thing", "Issue #7: Fix", "http://x/7", "details"} {
		if !strings.Contains(out, want) {
			t.Errorf("rendered prompt missing %q:\n%s", want, out)
		}
	}
}

// TestRunInvokesStub launches a stub "acpx" that echoes its args and cwd as
// JSON to stdout (for the prompt run) and exits 0 silently for the prior
// `sessions ensure` invocation. It verifies output capture, cwd and arg passing
// through the foreground Run path used by the worker Pod.
func TestRunInvokesStub(t *testing.T) {
	dir := t.TempDir()
	cloneDir := filepath.Join(dir, "clone")
	if err := os.MkdirAll(cloneDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runDir := filepath.Join(dir, "run")
	if err := os.MkdirAll(runDir, 0o755); err != nil {
		t.Fatal(err)
	}

	stub := filepath.Join(dir, "fakeacpx")
	// The stub distinguishes the synchronous `sessions ensure` call (exit 0
	// silently) from the prompt run (echo args + cwd to stdout).
	script := `#!/bin/sh
for a in "$@"; do
  if [ "$a" = "ensure" ]; then exit 0; fi
done
printf '{"args":"%s","pwd":"%s"}' "$*" "$PWD"
`
	if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	promptPath, err := WritePrompt(runDir, "PROMPT")
	if err != nil {
		t.Fatal(err)
	}
	outPath := filepath.Join(runDir, OutputFile)
	spec := StartSpec{
		Bin:        stub,
		Config:     &Config{Agent: "claude"},
		CloneDir:   cloneDir,
		Session:    "agentloop-test-issue-1",
		PromptPath: promptPath,
		OutputPath: outPath,
		StderrPath: filepath.Join(runDir, StderrFile),
	}

	if err := Run(context.Background(), spec); err != nil {
		t.Fatalf("Run: %v", err)
	}

	out, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatalf("read output: %v", err)
	}
	wantArgs := "--format json claude -s agentloop-test-issue-1 --file " + promptPath
	if !strings.Contains(string(out), wantArgs) {
		t.Errorf("output missing expected args %q: %s", wantArgs, out)
	}
	if !strings.Contains(string(out), `"pwd":"`+cloneDir) {
		t.Errorf("agent did not run in clone dir: %s", out)
	}
}

func TestRunInvokesWorkspaceSetupScript(t *testing.T) {
	dir := t.TempDir()
	cloneDir := filepath.Join(dir, "clone")
	if err := os.MkdirAll(cloneDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runDir := filepath.Join(dir, "run")
	if err := os.MkdirAll(runDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Create setup script that writes a sentinel file
	sentinel := filepath.Join(cloneDir, "sentinel.txt")
	script := `#!/bin/bash
echo "setup_ok" > ` + sentinel + `
`
	if err := os.WriteFile(filepath.Join(cloneDir, "agentloop-setup.bash"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	stub := filepath.Join(dir, "fakeacpx")
	if err := os.WriteFile(stub, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	promptPath, err := WritePrompt(runDir, "PROMPT")
	if err != nil {
		t.Fatal(err)
	}
	spec := StartSpec{
		Bin:        stub,
		Config:     &Config{Agent: "claude"},
		CloneDir:   cloneDir,
		Session:    "agentloop-test-setup-1",
		PromptPath: promptPath,
		OutputPath: filepath.Join(runDir, OutputFile),
		StderrPath: filepath.Join(runDir, StderrFile),
	}

	if err := Run(context.Background(), spec); err != nil {
		t.Fatalf("Run: %v", err)
	}

	// Verify setup script ran
	data, err := os.ReadFile(sentinel)
	if err != nil {
		t.Fatalf("could not read sentinel: %v", err)
	}
	if strings.TrimSpace(string(data)) != "setup_ok" {
		t.Errorf("unexpected sentinel data: %q", data)
	}
}

func TestRunReportsWorkspaceSetupFailure(t *testing.T) {
	dir := t.TempDir()
	cloneDir := filepath.Join(dir, "clone")
	if err := os.MkdirAll(cloneDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runDir := filepath.Join(dir, "run")
	if err := os.MkdirAll(runDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Create setup script that exits with error
	script := `#!/bin/bash
exit 1
`
	if err := os.WriteFile(filepath.Join(cloneDir, "agentloop-setup.bash"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	stub := filepath.Join(dir, "fakeacpx")
	if err := os.WriteFile(stub, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	promptPath, err := WritePrompt(runDir, "PROMPT")
	if err != nil {
		t.Fatal(err)
	}
	spec := StartSpec{
		Bin:        stub,
		Config:     &Config{Agent: "claude"},
		CloneDir:   cloneDir,
		Session:    "agentloop-test-setup-fail",
		PromptPath: promptPath,
		OutputPath: filepath.Join(runDir, OutputFile),
		StderrPath: filepath.Join(runDir, StderrFile),
	}

	err = Run(context.Background(), spec)
	if err == nil {
		t.Fatal("expected error from failed setup script, got nil")
	}
	if !strings.Contains(err.Error(), "workspace setup failed") {
		t.Errorf("unexpected error: %v", err)
	}
}
