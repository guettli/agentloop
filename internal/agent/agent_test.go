package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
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

// TestStartRunsDetachedStub launches a stub "acpx" that echoes its args and cwd
// as JSON to stdout (for the prompt run) and exits 0 silently for the prior
// `sessions ensure` invocation. It verifies output capture, cwd and arg passing.
func TestStartRunsDetachedStub(t *testing.T) {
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

	pid, err := Start(spec)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if pid <= 0 {
		t.Fatalf("bad pid %d", pid)
	}

	out := waitForFile(t, outPath)
	wantArgs := "--format json claude -s agentloop-test-issue-1 --file " + promptPath
	if !strings.Contains(out, wantArgs) {
		t.Errorf("output missing expected args %q: %s", wantArgs, out)
	}
	if !strings.Contains(out, `"pwd":"`+cloneDir) {
		t.Errorf("agent did not run in clone dir: %s", out)
	}
}

func waitForFile(t *testing.T, path string) string {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		b, err := os.ReadFile(path)
		if err == nil && len(b) > 0 {
			return string(b)
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("file %s not written in time", path)
	return ""
}

func TestStartRunsWorkspaceSetupScript(t *testing.T) {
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

	if _, err := Start(spec); err != nil {
		t.Fatalf("Start: %v", err)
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

func TestStartRunsWorkspaceSetupScriptFailure(t *testing.T) {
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

	if _, err := Start(spec); err == nil {
		t.Fatal("expected error from failed setup script, got nil")
	} else if !strings.Contains(err.Error(), "workspace setup failed") {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestStartNixWrapping(t *testing.T) {
	dir := t.TempDir()
	cloneDir := filepath.Join(dir, "clone")
	if err := os.MkdirAll(cloneDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runDir := filepath.Join(dir, "run")
	if err := os.MkdirAll(runDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Create flake.nix
	if err := os.WriteFile(filepath.Join(cloneDir, "flake.nix"), []byte(""), 0o644); err != nil {
		t.Fatal(err)
	}

	// Create mock nix executable
	mockBinDir := filepath.Join(dir, "bin")
	if err := os.MkdirAll(mockBinDir, 0o755); err != nil {
		t.Fatal(err)
	}
	mockNixLog := filepath.Join(dir, "nix_call.log")
	mockNixScript := `#!/bin/sh
echo "$*" >> ` + mockNixLog + `
`
	if err := os.WriteFile(filepath.Join(mockBinDir, "nix"), []byte(mockNixScript), 0o755); err != nil {
		t.Fatal(err)
	}

	// Override PATH so our mock nix is found
	oldPath := os.Getenv("PATH")
	if err := os.Setenv("PATH", mockBinDir+string(os.PathListSeparator)+oldPath); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := os.Setenv("PATH", oldPath); err != nil {
			t.Error(err)
		}
	}()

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
		Session:    "agentloop-test-nix",
		PromptPath: promptPath,
		OutputPath: filepath.Join(runDir, OutputFile),
		StderrPath: filepath.Join(runDir, StderrFile),
	}

	if _, err := Start(spec); err != nil {
		t.Fatalf("Start: %v", err)
	}

	// Verify nix was run
	data, err := os.ReadFile(mockNixLog)
	if err != nil {
		t.Fatalf("nix call log missing: %v", err)
	}
	nixCall := string(data)
	if !strings.Contains(nixCall, "develop --command") {
		t.Errorf("nix not invoked correctly: %q", nixCall)
	}
	if !strings.Contains(nixCall, stub) {
		t.Errorf("wrapped binary %s not in nix call: %q", stub, nixCall)
	}
}
