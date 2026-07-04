package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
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

// TestWorkerPreflightPassesWithAbsoluteHelper covers the happy path: a fresh
// clone with a valid absolute-path shell-callback credential.helper installed
// (pointing at any executable file that exists on this machine) is accepted.
func TestWorkerPreflightPassesWithAbsoluteHelper(t *testing.T) {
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

	if err := workerPreflight(context.Background(), dir); err != nil {
		t.Fatalf("workerPreflight: unexpected error: %v", err)
	}
}

// TestWorkerPreflightRejectsMissingHelperBinary is the direct reproducer for
// issue #597: the per-clone credential.helper references a path that does not
// exist on this Pod. Preflight must surface that specifically so the failure
// no longer looks like "empty output → watchdog restart".
func TestWorkerPreflightRejectsMissingHelperBinary(t *testing.T) {
	dir := t.TempDir()
	runIssueGit(t, "", "init", "-b", "main", dir)

	missing := filepath.Join(t.TempDir(), "does-not-exist")
	helper := "!'" + missing + "' git-credential"
	runIssueGit(t, dir, "config", "--local", "credential.helper", helper)

	err := workerPreflight(context.Background(), dir)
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
	dir := t.TempDir()
	runIssueGit(t, "", "init", "-b", "main", dir)

	runIssueGit(t, dir, "config", "--local", "credential.helper", "!auth git-credential")

	err := workerPreflight(context.Background(), dir)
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
	dir := t.TempDir()
	runIssueGit(t, "", "init", "-b", "main", dir)

	if err := workerPreflight(context.Background(), dir); err != nil {
		t.Fatalf("workerPreflight on a clone without helper: %v", err)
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

// TestInferAcpxConfigResolvesViaConfigDB covers the fallback wired for issue
// #683: when --acpx-config is omitted the worker consults the v2 config DB
// (given via --config-db) for the loop's stored Dir and derives the acpx-config
// path from that. This lets a Pod that mounts the DB but not the loop/ tree
// still find the file.
func TestInferAcpxConfigResolvesViaConfigDB(t *testing.T) {
	configDir := writeMinimalRepoConfig(t, "https://github.com/example/repo")
	loopName := filepath.Base(configDir)
	// The DB stores the file's abs path in repo.Dir, so pointing the DB
	// import at configDir's parent (the loop-dir) round-trips repo.Dir back
	// to configDir.
	loopDir := filepath.Dir(configDir)
	dbPath := filepath.Join(t.TempDir(), "config.db")
	if err := configImport(context.Background(), &bytes.Buffer{}, loopDir, dbPath); err != nil {
		t.Fatalf("configImport: %v", err)
	}

	dataDir := t.TempDir()
	cloneDir := filepath.Join(dataDir, loopName, "issues", "42")
	if err := os.MkdirAll(cloneDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// --loop-dir intentionally points at an empty directory to prove the DB
	// path resolved without touching the file loader.
	emptyLoopDir := filepath.Join(t.TempDir(), "no-loops")
	got, err := inferAcpxConfig(context.Background(), emptyLoopDir, dataDir, cloneDir, dbPath)
	if err != nil {
		t.Fatalf("inferAcpxConfig via DB: %v", err)
	}
	want := filepath.Join(configDir, "acpx-config")
	if got != want {
		t.Errorf("inferAcpxConfig = %q, want %q", got, want)
	}
}

// TestInferAcpxConfigDBMissRestartsFileLoader ensures the DB fallback is a
// hint rather than a hard requirement: a DB that does not know about the
// loop still lets the file loader take over so an operator in the middle of
// a v1→v2 import can run either mode.
func TestInferAcpxConfigDBMissRestartsFileLoader(t *testing.T) {
	configDir := writeMinimalRepoConfig(t, "https://github.com/example/repo")
	loopName := filepath.Base(configDir)
	loopDir := filepath.Dir(configDir)

	// A DB whose one repo has a different name. LoadOne on loopName returns
	// ErrNotFound, which inferAcpxConfig must treat as "consult the file
	// loader".
	otherConfigDir := writeMinimalRepoConfig(t, "https://github.com/example/other")
	renamed := filepath.Join(filepath.Dir(otherConfigDir), "other")
	if err := os.Rename(otherConfigDir, renamed); err != nil {
		t.Fatalf("rename: %v", err)
	}
	otherLoopDir := filepath.Dir(renamed)
	dbPath := filepath.Join(t.TempDir(), "config.db")
	if err := configImport(context.Background(), &bytes.Buffer{}, otherLoopDir, dbPath); err != nil {
		t.Fatalf("configImport: %v", err)
	}

	dataDir := t.TempDir()
	cloneDir := filepath.Join(dataDir, loopName, "issues", "42")
	if err := os.MkdirAll(cloneDir, 0o755); err != nil {
		t.Fatal(err)
	}

	got, err := inferAcpxConfig(context.Background(), loopDir, dataDir, cloneDir, dbPath)
	if err != nil {
		t.Fatalf("inferAcpxConfig: %v", err)
	}
	want := filepath.Join(configDir, "acpx-config")
	if got != want {
		t.Errorf("inferAcpxConfig = %q, want %q", got, want)
	}
}
