package main

import (
	"context"
	"encoding/json"
	"github.com/guettli/agentloop/internal/agent"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/guettli/agentloop/internal/configdb"
)

// runIssueGit is a small test helper that runs git and fails the test on
// non-zero exit — mirrors the shape used in internal/gitcred tests.
func runIssueGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

// disableBasicToolsCheck neutralises the tool-list assertion so tests
// exercising the other preflight branches (helper validation, git presence)
// stay independent of the CI runner having rg/fd/gh installed.
func disableBasicToolsCheck(t *testing.T) {
	t.Helper()
	prev := requiredBasicToolsFn
	requiredBasicToolsFn = func() []string { return nil }
	t.Cleanup(func() { requiredBasicToolsFn = prev })
}

// setBasicToolsForTest swaps the tool list workerPreflight enforces so tests
// can assert against a specific set without depending on the runner's PATH.
func setBasicToolsForTest(t *testing.T, tools []string) {
	t.Helper()
	prev := requiredBasicToolsFn
	requiredBasicToolsFn = func() []string { return tools }
	t.Cleanup(func() { requiredBasicToolsFn = prev })
}

// TestWorkerPreflightPassesWithAbsoluteHelper covers the happy path: a fresh
// clone with a valid absolute-path shell-callback credential.helper installed
// (pointing at any executable file that exists on this machine) is accepted.
func TestWorkerPreflightPassesWithAbsoluteHelper(t *testing.T) {
	disableBasicToolsCheck(t)
	dir := t.TempDir()
	runIssueGit(t, "", "init", "-b", "main", dir)

	// Use the test binary itself as the "helper binary" — it exists and is
	// executable, so the file-existence check passes without depending on
	// paths that only exist inside the shipped image.
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	helper := "!'" + exe + "' git-credential"
	runIssueGit(t, dir, "config", "--local", "credential.helper", helper)

	if err := workerPreflight(context.Background(), dir, nil); err != nil {
		t.Fatalf("workerPreflight: unexpected error: %v", err)
	}
}

// TestWorkerPreflightRejectsMissingHelperBinary is the direct reproducer for
// issue #597: the per-clone credential.helper references a path that does not
// exist on this Pod. Preflight must surface that specifically so the failure
// no longer looks like "empty output → watchdog restart".
func TestWorkerPreflightRejectsMissingHelperBinary(t *testing.T) {
	disableBasicToolsCheck(t)
	dir := t.TempDir()
	runIssueGit(t, "", "init", "-b", "main", dir)

	missing := filepath.Join(t.TempDir(), "does-not-exist")
	helper := "!'" + missing + "' git-credential"
	runIssueGit(t, dir, "config", "--local", "credential.helper", helper)

	err := workerPreflight(context.Background(), dir, nil)
	if err == nil {
		t.Fatal("workerPreflight succeeded with a missing helper binary, want error")
	}
	if !strings.Contains(err.Error(), missing) {
		t.Errorf("error should name the missing path %q, got: %v", missing, err)
	}
	if !strings.Contains(err.Error(), "not found") {
		t.Errorf("error should say 'not found', got: %v", err)
	}
}

// TestWorkerPreflightRejectsBareNameHelper covers the second failure mode
// from issue #603: a helper whose binary is a bare name resolved through
// $PATH. ValidateHelper flags it, workerPreflight surfaces that.
func TestWorkerPreflightRejectsBareNameHelper(t *testing.T) {
	disableBasicToolsCheck(t)
	dir := t.TempDir()
	runIssueGit(t, "", "init", "-b", "main", dir)

	runIssueGit(t, dir, "config", "--local", "credential.helper", "!auth git-credential")

	err := workerPreflight(context.Background(), dir, nil)
	if err == nil {
		t.Fatal("workerPreflight succeeded with a bare-name helper, want error")
	}
	if !strings.Contains(err.Error(), "must be absolute") {
		t.Errorf("error should mention absolute-path requirement, got: %v", err)
	}
}

// TestWorkerPreflightNoHelperIsFine confirms the check is optional: a clone
// without a credential.helper (public repo, tests using file:// origins) does
// not fail preflight.
func TestWorkerPreflightNoHelperIsFine(t *testing.T) {
	disableBasicToolsCheck(t)
	dir := t.TempDir()
	runIssueGit(t, "", "init", "-b", "main", dir)

	if err := workerPreflight(context.Background(), dir, nil); err != nil {
		t.Fatalf("workerPreflight on a clone without helper: %v", err)
	}
}

// TestMissingBasicToolsAggregatesNames verifies the shared helper used by
// workerPreflight lists every missing tool in one pass, so a broken worker
// image can be diagnosed with a single restart. See issue #705.
func TestMissingBasicToolsAggregatesNames(t *testing.T) {
	dir := t.TempDir()
	// git must resolve or bin.git errors first; the tests reuse the ambient
	// git so we don't stub it. Instead we scope PATH to a dir containing
	// only one of the requested tools and expect the others to be reported.
	if err := os.WriteFile(filepath.Join(dir, "grep"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)

	got := missingBasicTools([]string{"grep", "rg", "fd", "gh"})
	want := []string{"rg", "fd", "gh"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("missingBasicTools = %v, want %v", got, want)
	}
}

// TestMissingBasicToolsAlternativeGroup proves a "prek|pre-commit" entry counts
// as present when either alternative is on PATH and is reported missing under
// its pipe-joined name only when neither is. This mirrors the doctor's
// bin.tools check so an image shipping prek instead of Python's pre-commit
// satisfies the same contract.
func TestMissingBasicToolsAlternativeGroup(t *testing.T) {
	for _, tc := range []struct {
		name    string
		present string // stub binary to place on the isolated PATH ("" = none)
		wantGap bool
	}{
		{name: "only prek", present: "prek", wantGap: false},
		{name: "only pre-commit", present: "pre-commit", wantGap: false},
		{name: "neither", present: "", wantGap: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if tc.present != "" {
				if err := os.WriteFile(filepath.Join(dir, tc.present), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("PATH", dir)

			got := missingBasicTools([]string{"prek|pre-commit"})
			if tc.wantGap {
				if strings.Join(got, ",") != "prek|pre-commit" {
					t.Errorf("missingBasicTools = %v, want [prek|pre-commit]", got)
				}
				return
			}
			if len(got) != 0 {
				t.Errorf("missingBasicTools = %v, want empty (one alternative present)", got)
			}
		})
	}
}

// TestWorkerPreflightRejectsMissingBasicTools drives workerPreflight itself:
// with git present but every "basic tool" the agent shells out to missing,
// preflight fails with a single message that names every missing binary.
func TestWorkerPreflightRejectsMissingBasicTools(t *testing.T) {
	// A PATH that contains git only: preflight passes the git check but the
	// basic-tools check must fail.
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not on PATH")
	}
	dir := t.TempDir()
	if err := os.Symlink(gitPath, filepath.Join(dir, "git")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	setBasicToolsForTest(t, []string{"agentloop-never-installed-rg", "agentloop-never-installed-gh"})

	repo := t.TempDir()
	runIssueGit(t, "", "init", "-b", "main", repo)

	err = workerPreflight(context.Background(), repo, nil)
	if err == nil {
		t.Fatal("workerPreflight succeeded despite missing basic tools, want error")
	}
	if !strings.Contains(err.Error(), "basic tools not found") {
		t.Errorf("error should mention basic tools, got: %v", err)
	}
	if !strings.Contains(err.Error(), "agentloop-never-installed-rg") ||
		!strings.Contains(err.Error(), "agentloop-never-installed-gh") {
		t.Errorf("error should list every missing tool, got: %v", err)
	}
}

// TestWritePreflightFailureShape asserts the output.json emitted on failure
// parses as ACP JSON-RPC with the preflightErrorKind marker — so the loop
// runner treats it as a clean failure (ErrorMessage set) and the #602 UI can
// tell it apart from a normal agent error via errorKind.
func TestWritePreflightFailureShape(t *testing.T) {
	tmp := t.TempDir()
	outPath := filepath.Join(tmp, "run", "output.json")
	errPath := filepath.Join(tmp, "run", "stderr")

	cause := &preflightErr{msg: "credential.helper binary /nowhere not found"}
	if err := writePreflightFailure(outPath, errPath, cause); err != nil {
		t.Fatalf("writePreflightFailure: %v", err)
	}

	raw, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatalf("read output: %v", err)
	}
	var got struct {
		JSONRPC string `json:"jsonrpc"`
		Error   struct {
			Message string `json:"message"`
			Data    struct {
				ErrorKind string `json:"errorKind"`
			} `json:"data"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("output is not JSON: %v\n%s", err, raw)
	}
	if got.JSONRPC != "2.0" {
		t.Errorf("jsonrpc = %q, want 2.0", got.JSONRPC)
	}
	if got.Error.Message != cause.Error() {
		t.Errorf("error.message = %q, want %q", got.Error.Message, cause.Error())
	}
	if got.Error.Data.ErrorKind != preflightErrorKind {
		t.Errorf("error.data.errorKind = %q, want %q", got.Error.Data.ErrorKind, preflightErrorKind)
	}

	if raw, err := os.ReadFile(errPath); err != nil {
		t.Errorf("read stderr: %v", err)
	} else if !strings.Contains(string(raw), cause.Error()) {
		t.Errorf("stderr should include cause, got %q", raw)
	}
}

// preflightErr is a small stand-in that lets the writePreflightFailure test
// pass a stable message without depending on real preflight failures.
type preflightErr struct{ msg string }

func (e *preflightErr) Error() string { return e.msg }

// TestInferAcpxConfigPathStagesFromDB covers the v2 fallback wired in issue
// #687: when --acpx-config is omitted the worker looks the loop up in the
// config DB, then writes the persisted acpx-config YAML next to the clone so
// LoadConfig reads the standard on-disk shape. The loop/ tree is no longer
// mounted anywhere the worker can see.
func TestInferAcpxConfigPathStagesFromDB(t *testing.T) {
	loopName := "example-loop"
	dbPath := filepath.Join(t.TempDir(), "config.db")
	upsertMinimalRepos(t, dbPath, loopName)

	dataDir := t.TempDir()
	cloneDir := filepath.Join(dataDir, loopName, "issues", "42")
	if err := os.MkdirAll(cloneDir, 0o755); err != nil {
		t.Fatal(err)
	}

	got, err := inferAcpxConfigPath(context.Background(), dataDir, cloneDir, dbPath)
	if err != nil {
		t.Fatalf("inferAcpxConfigPath: %v", err)
	}
	// The path lands next to the clone (parent of clone-dir) so LoadConfig
	// reads the standard on-disk shape.
	if want := filepath.Join(filepath.Dir(cloneDir), "acpx-config"); got != want {
		t.Errorf("inferAcpxConfigPath = %q, want %q", got, want)
	}
	if _, err := os.Stat(got); err != nil {
		t.Errorf("staged acpx-config not readable: %v", err)
	}
}

// TestInferAcpxConfigPathMissingLoopErrors pins the "DB is the source of
// truth" contract: an unknown loop name is a hard error, not a fallback to
// some other loader.
func TestInferAcpxConfigPathMissingLoopErrors(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "config.db")
	// Open the file so migrations run but no repo rows land.
	store, err := configdb.Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	_ = store.Close()

	dataDir := t.TempDir()
	cloneDir := filepath.Join(dataDir, "unknown", "issues", "1")
	if err := os.MkdirAll(cloneDir, 0o755); err != nil {
		t.Fatal(err)
	}

	_, err = inferAcpxConfigPath(context.Background(), dataDir, cloneDir, dbPath)
	if err == nil {
		t.Fatal("expected error when the loop is missing from the DB, got nil")
	}
	if !strings.Contains(err.Error(), "unknown") {
		t.Errorf("error should name the missing loop, got: %v", err)
	}
}

func TestEnsureDevEnvNoScriptIsNoop(t *testing.T) {
	// A clone without scripts/ensure-env.sh must be a silent no-op, not a panic
	// or failure (issue #1216).
	ensureDevEnv(context.Background(), t.TempDir())
}

func TestEnsureDevEnvRunsScript(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "scripts"), 0o755); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(dir, "ran")
	script := "#!/usr/bin/env bash\ntouch \"" + marker + "\"\n"
	if err := os.WriteFile(filepath.Join(dir, "scripts", "ensure-env.sh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	ensureDevEnv(context.Background(), dir)
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("ensure-env.sh was not executed: %v", err)
	}
}

func TestEnsureDevEnvNonFatalOnScriptError(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "scripts"), 0o755); err != nil {
		t.Fatal(err)
	}
	// A script that exits non-zero must not fail the caller.
	if err := os.WriteFile(filepath.Join(dir, "scripts", "ensure-env.sh"), []byte("#!/usr/bin/env bash\nexit 3\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	ensureDevEnv(context.Background(), dir) // must return without panicking
}

// TestWorkerPreflightRunsPassingProbe: a per-repo capability probe that exits 0
// (the toolchain is present) does not fail the preflight.
func TestWorkerPreflightRunsPassingProbe(t *testing.T) {
	disableBasicToolsCheck(t)
	dir := t.TempDir()
	runIssueGit(t, "", "init", "-b", "main", dir)

	if err := workerPreflight(context.Background(), dir, []string{"true", "exit 0"}); err != nil {
		t.Fatalf("workerPreflight with passing probes: %v", err)
	}
}

// TestWorkerPreflightFailsOnBrokenProbe is the core of the fix: when the
// project's validation toolchain is unavailable, the probe exits non-zero and
// the preflight fails loudly here — naming the command and quoting its output —
// instead of letting the agent run blind and burn its retry budget.
func TestWorkerPreflightFailsOnBrokenProbe(t *testing.T) {
	disableBasicToolsCheck(t)
	dir := t.TempDir()
	runIssueGit(t, "", "init", "-b", "main", dir)

	err := workerPreflight(context.Background(), dir, []string{
		"echo 'dagger: sops not found' >&2; exit 3",
	})
	if err == nil {
		t.Fatal("workerPreflight succeeded with a failing probe, want error")
	}
	if !strings.Contains(err.Error(), "capability probe") {
		t.Errorf("error should identify the probe failure, got: %v", err)
	}
	// The probe's own output must be surfaced so the operator sees the real
	// cause, not just an exit code.
	if !strings.Contains(err.Error(), "sops not found") {
		t.Errorf("error should quote the probe output, got: %v", err)
	}
}

// TestWorkerPreflightProbeRunsInClone: a probe runs with the clone as its
// working directory, so it can inspect the repo (here: a marker file the probe
// greps for). A probe keyed to the clone would fail from any other CWD.
func TestWorkerPreflightProbeRunsInClone(t *testing.T) {
	disableBasicToolsCheck(t)
	dir := t.TempDir()
	runIssueGit(t, "", "init", "-b", "main", dir)
	if err := os.WriteFile(filepath.Join(dir, "Taskfile.yaml"), []byte("marker\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := workerPreflight(context.Background(), dir, []string{"test -f Taskfile.yaml"}); err != nil {
		t.Fatalf("probe should run in the clone and find Taskfile.yaml: %v", err)
	}
}

// TestWorkerPreflightSkipsBlankProbes: a blank/whitespace probe entry is
// ignored rather than run, so an accidental empty config line is harmless.
func TestWorkerPreflightSkipsBlankProbes(t *testing.T) {
	disableBasicToolsCheck(t)
	dir := t.TempDir()
	runIssueGit(t, "", "init", "-b", "main", dir)

	if err := workerPreflight(context.Background(), dir, []string{"", "  "}); err != nil {
		t.Fatalf("blank probes should be skipped, got: %v", err)
	}
}

// TestWorkerPreflightProbeFailureRoutesToPreflightKind pins the behaviour the
// whole feature exists for: a failing capability probe flows through the same
// writePreflightFailure path the git/tools/helper checks use, so the run
// terminates with errorKind == preflightErrorKind (the budget-preserving,
// loud-escalation lane) rather than looking like an agent error. Mirrors the
// runissue main loop (workerPreflight err -> writePreflightFailure).
func TestWorkerPreflightProbeFailureRoutesToPreflightKind(t *testing.T) {
	disableBasicToolsCheck(t)
	clone := t.TempDir()
	runIssueGit(t, "", "init", "-b", "main", clone)

	pfErr := workerPreflight(context.Background(), clone, []string{"echo boom >&2; exit 1"})
	if pfErr == nil {
		t.Fatal("workerPreflight succeeded with a failing probe, want error")
	}

	run := filepath.Join(t.TempDir(), "run")
	if err := os.MkdirAll(run, 0o755); err != nil {
		t.Fatal(err)
	}
	outPath := filepath.Join(run, "output.json")
	if err := writePreflightFailure(outPath, filepath.Join(run, "stderr"), pfErr); err != nil {
		t.Fatalf("writePreflightFailure: %v", err)
	}
	res, err := agent.ReadResult(run)
	if err != nil {
		t.Fatalf("ReadResult: %v", err)
	}
	if res.ErrorKind != preflightErrorKind {
		t.Errorf("ErrorKind = %q, want %q (must route to the budget-preserving lane)", res.ErrorKind, preflightErrorKind)
	}
	if !strings.Contains(res.ErrorMessage, "capability probe") {
		t.Errorf("ErrorMessage should name the probe failure, got: %q", res.ErrorMessage)
	}
}

// TestWorkerPreflightProbeTimeout: a probe that hangs past preflightCommandTimeout
// is killed and reported as a timeout (naming the cap), not as the opaque
// "signal: killed" a bare SIGKILL would surface.
func TestWorkerPreflightProbeTimeout(t *testing.T) {
	disableBasicToolsCheck(t)
	clone := t.TempDir()
	runIssueGit(t, "", "init", "-b", "main", clone)

	prev := preflightCommandTimeout
	preflightCommandTimeout = 200 * time.Millisecond
	t.Cleanup(func() { preflightCommandTimeout = prev })

	err := workerPreflight(context.Background(), clone, []string{"sleep 30"})
	if err == nil {
		t.Fatal("workerPreflight succeeded on a hanging probe, want timeout error")
	}
	if !strings.Contains(err.Error(), "timed out") {
		t.Errorf("error should report a timeout, got: %v", err)
	}
}
