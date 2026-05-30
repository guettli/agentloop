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
	path := writeTemp(t, "acpx-config", "agent: claude\nglobalArgs: [--json-strict]\nexecArgs: [--model, sonnet]\n")
	c, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if c.Agent != "claude" || len(c.GlobalArgs) != 1 || len(c.ExecArgs) != 2 {
		t.Fatalf("got %+v", c)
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
		Config:     &Config{Agent: "codex", GlobalArgs: []string{"--json-strict"}, ExecArgs: []string{"--model", "x"}},
		PromptPath: "/p.md",
	}
	got := strings.Join(s.args(), " ")
	want := "--json-strict --format json codex exec --model x --file /p.md"
	if got != want {
		t.Fatalf("args = %q, want %q", got, want)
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
// as JSON to stdout, and verifies output capture, cwd and arg passing.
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
	script := "#!/bin/sh\nprintf '{\"args\":\"%s\",\"pwd\":\"%s\"}' \"$*\" \"$PWD\"\n"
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
	if !strings.Contains(out, "--format json claude exec --file "+promptPath) {
		t.Errorf("output missing expected args: %s", out)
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
