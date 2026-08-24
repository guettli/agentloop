package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/guettli/agentloop/internal/doctor"
)

// runDoctor drives the doctor command the way main() does, without building
// the full root command tree.
func runDoctor(args []string) error {
	cmd := newDoctorCmd()
	cmd.SetArgs(args)
	cmd.SetOut(os.Stdout)
	return cmd.Execute()
}

// isolatedPATHForCmd matches the helper in internal/doctor's tests: scope
// exec.LookPath to a temp dir, with sh symlinked in so shebang stubs still
// execute.
func isolatedPATHForCmd(t *testing.T, dir string) {
	t.Helper()
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(sh, filepath.Join(dir, "sh")); err != nil && !os.IsExist(err) {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
}

// makeStubBinForCmd writes an executable shell stub at dir/name.
func makeStubBinForCmd(t *testing.T, dir, name, out string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, name)
	body := "#!/bin/sh\necho " + out + "\n"
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestParseProfile(t *testing.T) {
	cases := map[string]doctor.Profile{
		"worker":    doctor.ProfileWorker,
		"scheduler": doctor.ProfileScheduler,
		"ci":        doctor.ProfileCI,
	}
	for input, want := range cases {
		got, err := parseProfile(input)
		if err != nil {
			t.Fatalf("parseProfile(%q): %v", input, err)
		}
		if got != want {
			t.Errorf("parseProfile(%q) = %q, want %q", input, got, want)
		}
	}
	if _, err := parseProfile("nope"); err == nil {
		t.Fatal("expected error for unknown profile")
	}
}

func TestWriteReportJSONIsValid(t *testing.T) {
	rep := doctor.Report{
		Profile: doctor.ProfileWorker,
		Results: []doctor.Result{
			{Name: "bin.git", Status: doctor.StatusOK, Detail: "/usr/bin/git"},
		},
	}
	var buf bytes.Buffer
	if err := writeReport(&buf, rep, "json"); err != nil {
		t.Fatalf("writeReport: %v", err)
	}
	var back doctor.Report
	if err := json.Unmarshal(buf.Bytes(), &back); err != nil {
		t.Fatalf("json roundtrip: %v\n%s", err, buf.String())
	}
	if back.Profile != doctor.ProfileWorker || len(back.Results) != 1 {
		t.Errorf("json roundtrip lost data: %+v", back)
	}
}

func TestWriteReportUnknownFormat(t *testing.T) {
	if err := writeReport(&bytes.Buffer{}, doctor.Report{}, "xml"); err == nil {
		t.Fatal("expected error for unknown format")
	}
}

// TestDoctorCmdCIProfileHappyPath drives the top-level command end-to-end
// against a scratch bin dir. It is the analogue of the internal/doctor
// TestRunWorkerProfileReportsAllChecks integration test, but through the
// cobra command surface — proving flag parsing lines up with what the doctor
// package expects.
func TestDoctorCmdCIProfileHappyPath(t *testing.T) {
	tmp := t.TempDir()
	binDir := filepath.Join(tmp, "bin")
	makeStubBinForCmd(t, binDir, "acpx", "acpx 0.10.0")
	makeStubBinForCmd(t, binDir, "claude", "claude 1.0")
	// A stub agentloop passed via --agentloop-bin, so the bin.agentloop
	// check never re-executes the test binary itself.
	agentloopStub := makeStubBinForCmd(t, binDir, "agentloop", "agentloop v-test")
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not on PATH")
	}
	if err := os.Symlink(gitPath, filepath.Join(binDir, "git")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/bin/sh", filepath.Join(binDir, "sh")); err != nil && !os.IsExist(err) {
		t.Fatal(err)
	}
	isolatedPATHForCmd(t, binDir)
	isolateAuthCmd(t)
	t.Setenv("HOME", tmp)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(tmp, "cache"))
	if err := os.MkdirAll(os.Getenv("XDG_CACHE_HOME"), 0o755); err != nil {
		t.Fatal(err)
	}

	cmd := newDoctorCmd()
	cmd.SetArgs([]string{
		"--profile", "ci",
		"--host", "github.com",
		"--agent", "claude",
		// Override the default tool list with something already stubbed on
		// the isolated PATH so bin.tools does not fail on missing rg/fd/gh.
		"--tool", "git",
		"--home", tmp,
		"--agentloop-bin", agentloopStub,
		"--format", "json",
	})
	var out bytes.Buffer
	cmd.SetOut(&out)
	if err := cmd.Execute(); err != nil {
		t.Fatalf("doctor ci profile with stubs should succeed, got %v\n%s", err, out.String())
	}
	var rep doctor.Report
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatalf("json output not valid: %v\n%s", err, out.String())
	}
	if rep.Profile != doctor.ProfileCI {
		t.Errorf("expected profile ci, got %q", rep.Profile)
	}
	// The whole point of profile filtering: worker-only checks appear in ci.
	seen := map[string]doctor.Status{}
	for _, r := range rep.Results {
		seen[r.Name] = r.Status
	}
	for _, must := range []string{"bin.git", "bin.acpx", "bin.agent", "bin.agentloop", "bin.tools", "git.credential-helper"} {
		if _, ok := seen[must]; !ok {
			t.Errorf("ci profile is missing check %s", must)
		}
		if seen[must] == doctor.StatusFail {
			t.Errorf("check %s failed unexpectedly", must)
		}
	}
}

// TestDoctorCmdReportsMissingBasicTool proves the --tool wiring drives the
// bin.tools check: when a required tool is not on PATH, the CLI exits
// non-zero and the report names the tool. See issue #705.
func TestDoctorCmdReportsMissingBasicTool(t *testing.T) {
	tmp := t.TempDir()
	binDir := filepath.Join(tmp, "bin")
	makeStubBinForCmd(t, binDir, "acpx", "acpx 0.10.0")
	makeStubBinForCmd(t, binDir, "claude", "claude 1.0")
	agentloopStub := makeStubBinForCmd(t, binDir, "agentloop", "agentloop v-test")
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not on PATH")
	}
	if err := os.Symlink(gitPath, filepath.Join(binDir, "git")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/bin/sh", filepath.Join(binDir, "sh")); err != nil && !os.IsExist(err) {
		t.Fatal(err)
	}
	isolatedPATHForCmd(t, binDir)
	isolateAuthCmd(t)
	t.Setenv("HOME", tmp)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(tmp, "cache"))
	if err := os.MkdirAll(os.Getenv("XDG_CACHE_HOME"), 0o755); err != nil {
		t.Fatal(err)
	}

	cmd := newDoctorCmd()
	cmd.SetArgs([]string{
		"--profile", "ci",
		"--host", "github.com",
		"--agent", "claude",
		"--tool", "agentloop-never-installed-tool",
		"--home", tmp,
		"--agentloop-bin", agentloopStub,
		"--format", "json",
	})
	var out bytes.Buffer
	cmd.SetOut(&out)
	if err := cmd.Execute(); err == nil {
		t.Fatalf("doctor should fail when a required tool is missing, output:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "agentloop-never-installed-tool") {
		t.Errorf("report should name the missing tool, got:\n%s", out.String())
	}
}

func TestDoctorCmdWithAcpxConfigTools(t *testing.T) {
	tmp := t.TempDir()
	binDir := filepath.Join(tmp, "bin")
	makeStubBinForCmd(t, binDir, "acpx", "acpx 0.10.0")
	makeStubBinForCmd(t, binDir, "claude", "claude 1.0")
	agentloopStub := makeStubBinForCmd(t, binDir, "agentloop", "agentloop v-test")
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not on PATH")
	}
	if err := os.Symlink(gitPath, filepath.Join(binDir, "git")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/bin/sh", filepath.Join(binDir, "sh")); err != nil && !os.IsExist(err) {
		t.Fatal(err)
	}
	isolatedPATHForCmd(t, binDir)
	isolateAuthCmd(t)
	t.Setenv("HOME", tmp)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(tmp, "cache"))
	if err := os.MkdirAll(os.Getenv("XDG_CACHE_HOME"), 0o755); err != nil {
		t.Fatal(err)
	}

	// Write an acpx-config referencing a tool with a missing agent binary "codex"
	cfgPath := filepath.Join(tmp, "acpx-config.yaml")
	cfgContent := `agent: claude
tools:
  - name: codex-tool
    label: ai/codex
    agent: codex
`
	if err := os.WriteFile(cfgPath, []byte(cfgContent), 0o644); err != nil {
		t.Fatal(err)
	}

	cmd := newDoctorCmd()
	cmd.SetArgs([]string{
		"--profile", "ci",
		"--host", "github.com",
		"--acpx-config", cfgPath,
		"--home", tmp,
		"--agentloop-bin", agentloopStub,
		"--format", "json",
	})
	var out bytes.Buffer
	cmd.SetOut(&out)
	if err := cmd.Execute(); err == nil {
		t.Fatalf("doctor should fail when a tool agent binary is missing, output:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "codex") {
		t.Errorf("report should name the missing tool agent binary 'codex', got:\n%s", out.String())
	}
}

// isolateAuthCmd matches the internal/doctor helper.
func isolateAuthCmd(t *testing.T) {
	t.Helper()
	for _, k := range []string{
		"GITHUB_TOKEN", "GH_TOKEN", "GITLAB_TOKEN", "GLAB_TOKEN",
		"GITEA_TOKEN", "BITBUCKET_TOKEN", "FORGE_TOKEN",
	} {
		t.Setenv(k, "")
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
}

func TestDoctorCmdRejectsBadProfile(t *testing.T) {
	err := runDoctor([]string{"--profile", "nope"})
	if err == nil {
		t.Fatal("expected error for --profile=nope")
	}
	if !strings.Contains(err.Error(), "unknown profile") {
		t.Errorf("error should name unknown profile, got %q", err)
	}
}

