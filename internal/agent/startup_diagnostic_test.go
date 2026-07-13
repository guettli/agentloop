package agent

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestQueueOwnerStartupFailedRecognisesOutputSignature: the wrapper acpx
// emits on a queue-owner startup timeout ("Session queue owner failed to
// start...") is the same one the 2026-07-13 outage got stuck on. Detecting
// it via the parsed result is what triggers the self-diagnostic — without
// the match, the diagnostic never runs and the outage stays opaque.
func TestQueueOwnerStartupFailedRecognisesOutputSignature(t *testing.T) {
	res := Result{ErrorMessage: "Session queue owner failed to start for session b3b30f91-7cb3"}
	if !queueOwnerStartupFailed(res, nil) {
		t.Errorf("queueOwnerStartupFailed on the ErrorMessage signature = false, want true")
	}
}

// TestQueueOwnerStartupFailedRecognisesExitError: when acpx dies before it
// writes any output.json (the queue owner crashed on its first syscall),
// the only signal is the *exec.ExitError. Detecting that signature too
// keeps the diagnostic on the "output.json is empty" flavour of the outage.
func TestQueueOwnerStartupFailedRecognisesExitError(t *testing.T) {
	cmd := exec.Command("false")
	err := cmd.Run()
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		t.Fatalf("expected an *exec.ExitError from `false`, got %T (%v)", err, err)
	}
	res := Result{} // no output.json / all zero-value.
	if !queueOwnerStartupFailed(res, err) {
		t.Errorf("queueOwnerStartupFailed on a bare *exec.ExitError = false, want true")
	}
}

// TestQueueOwnerStartupFailedFalseOnSuccess: a run that produced substantive
// output — a StopReason, or a real ErrorMessage that names something else —
// must NOT trigger the queue-dir diagnostic. The diagnostic is cheap but
// noisy in a comment, so it needs to fire only when the caller had no
// better explanation.
func TestQueueOwnerStartupFailedFalseOnSuccess(t *testing.T) {
	if queueOwnerStartupFailed(Result{Success: true, StopReason: "end_turn"}, nil) {
		t.Errorf("queueOwnerStartupFailed on a successful result = true, want false")
	}
	if queueOwnerStartupFailed(Result{ErrorMessage: "some other error"}, nil) {
		t.Errorf("queueOwnerStartupFailed on a non-queue-owner error = true, want false")
	}
	if queueOwnerStartupFailed(Result{}, nil) {
		t.Errorf("queueOwnerStartupFailed on an empty result + nil error = true, want false")
	}
}

// TestWrapRunErrIncludesExitCode: the whole "just 'exit status 1'" complaint
// in issue #815 is that Go's default stringification of *exec.ExitError
// hides the exit code inside a generic word. wrapRunErr must surface the
// numeric code so the worker Pod log reads "acpx exited with code 1: …"
// instead of the useless "exit status 1".
func TestWrapRunErrIncludesExitCode(t *testing.T) {
	cmd := exec.Command("sh", "-c", "exit 42")
	runErr := cmd.Run()
	wrapped := wrapRunErr(runErr, Result{}, "")
	if wrapped == nil {
		t.Fatal("wrapRunErr = nil, want a wrapped error")
	}
	if !strings.Contains(wrapped.Error(), "exited with code 42") {
		t.Errorf("wrapRunErr = %q, want it to name exit code 42", wrapped.Error())
	}
}

// TestWrapRunErrIncludesResultMessage: when acpx exits non-zero and wrote a
// JSON-RPC error to output.json, the wrapped worker log line quotes the
// message so a human reading the pod log does not have to open the per-run
// UI to figure out which failure class hit. The escalation comment also
// gets it — but the worker log is the operator's first stop.
func TestWrapRunErrIncludesResultMessage(t *testing.T) {
	cmd := exec.Command("sh", "-c", "exit 1")
	runErr := cmd.Run()
	res := Result{ErrorMessage: "Session queue owner failed to start for session x"}
	wrapped := wrapRunErr(runErr, res, "")
	if wrapped == nil {
		t.Fatal("wrapRunErr = nil, want a wrapped error")
	}
	if !strings.Contains(wrapped.Error(), "Session queue owner failed to start") {
		t.Errorf("wrapRunErr = %q, want it to quote the acpx error message", wrapped.Error())
	}
}

// TestWrapRunErrStripsBannerFromStderrSnippet: the wrap folds a short tail
// of acpx's own stderr into the returned error so the worker log carries
// whatever acpx wrote about the failure. That tail must never leak the
// cosmetic acpx session banner ("[acpx] … · agent needs reconnect"), which
// prints on every successful run and would misdirect the same operator all
// over again (issue #815; the earlier iteration in #801).
func TestWrapRunErrStripsBannerFromStderrSnippet(t *testing.T) {
	dir := t.TempDir()
	stderrPath := filepath.Join(dir, "stderr")
	body := "[acpx] session agentloop-r-issue-1 (u) · /cwd · agent needs reconnect\n" +
		"acpx: internal: EPERM chmod\n"
	if err := os.WriteFile(stderrPath, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sh", "-c", "exit 1")
	runErr := cmd.Run()
	wrapped := wrapRunErr(runErr, Result{}, stderrPath)
	if wrapped == nil {
		t.Fatal("wrapRunErr = nil, want a wrapped error")
	}
	if strings.Contains(wrapped.Error(), "needs reconnect") {
		t.Errorf("wrapRunErr leaked the acpx session banner: %q", wrapped.Error())
	}
	if !strings.Contains(wrapped.Error(), "EPERM chmod") {
		t.Errorf("wrapRunErr dropped the real diagnostic: %q", wrapped.Error())
	}
}

// TestQueueDirDiagnosticNamesQueueDir: the diagnostic is what tells the
// operator "the reason acpx died is that this specific directory is broken
// in this specific way". At a minimum it must name the directory it
// checked so a supervisor can go inspect it — a diagnostic that names
// nothing is worse than none, because it wastes tracker comment budget.
func TestQueueDirDiagnosticNamesQueueDir(t *testing.T) {
	home := t.TempDir()
	got := queueDirDiagnostic(home)
	if got == "" {
		t.Fatal("queueDirDiagnostic returned empty on a writable HOME, want a diagnostic")
	}
	wantDir := filepath.Join(home, ".acpx", "queues")
	if !strings.Contains(got, wantDir) {
		t.Errorf("diagnostic did not name the queue dir %q: %q", wantDir, got)
	}
	if !strings.Contains(got, "worker uid=") {
		t.Errorf("diagnostic did not name the worker uid: %q", got)
	}
}

// TestQueueDirDiagnosticCreatesMissingDir: the outage's queue dir was
// missing / unwritable because the k8s worker inherited a HOME on a shared
// PVC whose ownership was wrong. On a healthy HOME the diagnostic still has
// to do the create-and-chmod probe — that is what tells the operator that
// the environment CAN host acpx, so the failure is upstream. Any create
// failure would be reported instead.
func TestQueueDirDiagnosticCreatesMissingDir(t *testing.T) {
	home := t.TempDir()
	got := queueDirDiagnostic(home)
	if !strings.Contains(got, "probe create+chmod: ok") {
		t.Errorf("expected the probe to succeed on a writable HOME, got:\n%s", got)
	}
	// And the .acpx/queues directory should now exist so a subsequent acpx
	// run (in the same pod) does not hit the same missing-directory path.
	dir := filepath.Join(home, ".acpx", "queues")
	if _, err := os.Stat(dir); err != nil {
		t.Errorf("diagnostic did not create the queue dir: %v", err)
	}
}

// TestQueueDirDiagnosticReportsUnwritableDir: the acceptance criterion —
// "a permissions problem on the acpx queue directory names itself". A
// read-only queue dir must produce a diagnostic that names the failure
// (an "operation not permitted" flavour), not just "acpx exited with
// code 1". This is what the outage most needed and what agentloop most
// failed to produce.
func TestQueueDirDiagnosticReportsUnwritableDir(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root ignores directory-write permissions, skip")
	}
	home := t.TempDir()
	parent := filepath.Join(home, ".acpx")
	dir := filepath.Join(parent, "queues")
	if err := os.MkdirAll(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	got := queueDirDiagnostic(home)
	if !strings.Contains(got, "create probe") {
		t.Errorf("expected diagnostic to report the probe attempt, got:\n%s", got)
	}
	if !strings.Contains(strings.ToLower(got), "permission denied") &&
		!strings.Contains(strings.ToLower(got), "not permitted") {
		t.Errorf("expected diagnostic to name the permissions failure, got:\n%s", got)
	}
}

// TestAppendStartupDiagnosticIdempotent: the stderr file is what
// stderrTail on the leader quotes into the escalation. Appending the
// diagnostic twice (Run is retried inside the same pod, worker respawn
// races, ...) would duplicate the section and confuse a reader into
// thinking it happened twice. Guard against that with a marker check.
func TestAppendStartupDiagnosticIdempotent(t *testing.T) {
	dir := t.TempDir()
	stderrPath := filepath.Join(dir, "stderr")
	if err := os.WriteFile(stderrPath, []byte("original acpx stderr\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	diag := "queue-dir probe: EPERM"
	if err := appendStartupDiagnostic(stderrPath, diag); err != nil {
		t.Fatalf("first append: %v", err)
	}
	if err := appendStartupDiagnostic(stderrPath, diag); err != nil {
		t.Fatalf("second append: %v", err)
	}
	data, err := os.ReadFile(stderrPath)
	if err != nil {
		t.Fatal(err)
	}
	count := strings.Count(string(data), startupDiagnosticHeader)
	if count != 1 {
		t.Errorf("startup diagnostic appeared %d times, want 1:\n%s", count, data)
	}
	if !strings.Contains(string(data), "original acpx stderr") {
		t.Errorf("acpx's own stderr got clobbered: %q", data)
	}
}

// TestRunAppendsQueueDiagnosticOnStartupFailure: the acceptance criterion.
// A stub acpx that mimics the 2026-07-13 outage (writes the
// "Session queue owner failed to start" JSON-RPC error to output.json, then
// exits non-zero) must produce a stderr file that carries the queue-dir
// diagnostic so the leader's escalation comment quotes it.
func TestRunAppendsQueueDiagnosticOnStartupFailure(t *testing.T) {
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
	script := `#!/bin/sh
for a in "$@"; do
  if [ "$a" = "ensure" ]; then exit 0; fi
done
printf '[acpx] session agentloop-r-issue-1 (u) · /cwd · agent needs reconnect\n' >&2
printf '{"jsonrpc":"2.0","error":{"code":-32603,"message":"Session queue owner failed to start for session u"}}\n'
exit 1
`
	if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	// Point HOME at a fresh temp dir so the diagnostic writes into a place
	// the test controls, not the developer's real ~/.acpx.
	t.Setenv("HOME", dir)

	promptPath, err := WritePrompt(runDir, "PROMPT")
	if err != nil {
		t.Fatal(err)
	}
	stderrPath := filepath.Join(runDir, StderrFile)
	spec := StartSpec{
		Bin:        stub,
		Config:     &Config{Agent: "claude"},
		CloneDir:   cloneDir,
		Session:    "agentloop-r-issue-1",
		PromptPath: promptPath,
		OutputPath: filepath.Join(runDir, OutputFile),
		StderrPath: stderrPath,
	}

	err = Run(context.Background(), spec)
	if err == nil {
		t.Fatal("Run returned nil, want an error from the stub's exit 1")
	}
	if !strings.Contains(err.Error(), "exited with code 1") {
		t.Errorf("wrapped error missing the exit code: %v", err)
	}
	if !strings.Contains(err.Error(), "Session queue owner failed to start") {
		t.Errorf("wrapped error missing the acpx message: %v", err)
	}

	stderrBytes, readErr := os.ReadFile(stderrPath)
	if readErr != nil {
		t.Fatalf("read stderr: %v", readErr)
	}
	stderr := string(stderrBytes)
	if !strings.Contains(stderr, startupDiagnosticHeader) {
		t.Errorf("stderr missing startup diagnostic header:\n%s", stderr)
	}
	if !strings.Contains(stderr, "queue dir=") {
		t.Errorf("stderr missing queue-dir diagnostic:\n%s", stderr)
	}
}
