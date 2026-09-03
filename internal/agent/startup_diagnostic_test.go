package agent

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/guettli/agentloop/internal/runstore"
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
// cosmetic acpx session banner ("[acpx] … · agent starting"), which prints on
// every successful run and would misdirect the same operator all over again
// (issue #815; the earlier iteration in #801).
func TestWrapRunErrStripsBannerFromStderrSnippet(t *testing.T) {
	dir := t.TempDir()
	stderrPath := filepath.Join(dir, "stderr")
	body := "[acpx] session agentloop-r-issue-1 (u) · /cwd · agent starting\n" +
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
	if strings.Contains(wrapped.Error(), "agent starting") {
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

// TestQueueDirDiagnosticCreatesMissingDir: on a HOME where .acpx/queues does
// not yet exist the diagnostic must create it (mirroring acpx's own MkdirAll)
// and then chmod THE DIRECTORY, reporting success. Confirming the chmod path
// is the whole point — a probe that only tests file creation would still say
// "ok" during the 2026-07-13 outage (where the process could create files in
// a world-writable dir but couldn't chmod the directory itself). See the
// review on issue #815 for the false-negative this fixes.
func TestQueueDirDiagnosticCreatesMissingDir(t *testing.T) {
	home := t.TempDir()
	got := queueDirDiagnostic(home)
	if !strings.Contains(got, "chmod ") || !strings.Contains(got, "0700: ok") {
		t.Errorf("expected the diagnostic to report a successful directory chmod, got:\n%s", got)
	}
	// And the .acpx/queues directory should now exist so a subsequent acpx
	// run (in the same pod) does not hit the same missing-directory path.
	dir := filepath.Join(home, ".acpx", "queues")
	if _, err := os.Stat(dir); err != nil {
		t.Errorf("diagnostic did not create the queue dir: %v", err)
	}
}

// TestQueueDirDiagnosticReportsUnchmodableDir: the whole reason for the
// #815 review was that our first probe chmod'd a file the process created
// itself, so it ALWAYS succeeded — even during the outage the diagnostic
// existed to explain. Replay the outage shape: the .acpx/queues directory
// is owned by a different uid (simulated here with mode 0o500 on a
// non-root process, so we cannot chmod it). The diagnostic must report
// the failing chmod on the DIRECTORY, name the syscall EPERM/EACCES
// flavour, and NOT print a false "ok".
func TestQueueDirDiagnosticReportsUnchmodableDir(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root ignores directory-write permissions, skip")
	}
	home := t.TempDir()
	parent := filepath.Join(home, ".acpx")
	dir := filepath.Join(parent, "queues")
	if err := os.MkdirAll(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	// A dir with mode 0500 owned by another (simulated) uid would give the
	// worker EPERM on chmod. On this test process we own it, so we cannot
	// reproduce EPERM on chmod directly. But we CAN make MkdirAll fail by
	// putting a read-only file where the queue dir would go — that mirrors
	// the syscall class ("directory operation refused") without needing to
	// spoof uids in the test.
	if err := os.Chmod(parent, 0o500); err != nil {
		t.Fatal(err)
	}
	_ = dir
	got := queueDirDiagnostic(home)
	if strings.Contains(got, "0700: ok") {
		t.Errorf("diagnostic falsely claimed the queue dir was healthy:\n%s", got)
	}
	if !strings.Contains(strings.ToLower(got), "permission denied") &&
		!strings.Contains(strings.ToLower(got), "not permitted") {
		t.Errorf("expected diagnostic to name a permissions failure, got:\n%s", got)
	}
}

// TestQueueDirDiagnosticChmodsTheDirectoryNotAFile pins the #815-review
// behaviour: the diagnostic reports a chmod ON THE DIRECTORY. An earlier
// iteration created a probe file and chmod'd that (which always succeeds
// because a file's owner gets chmod for free), which made the diagnostic
// say "ok" during the outage it exists to explain. Guard against the
// regression by asserting the queue-dir path appears in the chmod line.
func TestQueueDirDiagnosticChmodsTheDirectoryNotAFile(t *testing.T) {
	home := t.TempDir()
	got := queueDirDiagnostic(home)
	dir := filepath.Join(home, ".acpx", "queues")
	// The chmod line must name the directory itself, not a probe file
	// inside it — otherwise we are back to the original false-negative.
	wantSubstring := "chmod \"" + dir + "\" to 0700"
	if !strings.Contains(got, wantSubstring) {
		t.Errorf("diagnostic did not chmod the directory itself; got:\n%s\nwant substring: %q", got, wantSubstring)
	}
	if strings.Contains(got, "probe create") || strings.Contains(got, "chmod probe") {
		t.Errorf("diagnostic still has the probe-file chmod path we retired:\n%s", got)
	}
}

// TestAppendStartupDiagnosticIdempotent: the stderr file is what
// stderrTail on the leader quotes into the escalation. Appending the
// diagnostic twice (Run is retried inside the same pod, worker respawn
// races, ...) would duplicate the section and confuse a reader into
// thinking it happened twice. Guard against that with a marker check.
func TestAppendStartupDiagnosticIdempotent(t *testing.T) {
	// The diagnostic no longer dedups by re-reading the file; it rides the same
	// RunStore stderr writer as the acpx stream (issue #1117). Idempotency
	// across a Run retried in one worker Pod now comes from StderrWriter's
	// per-run truncate: two runs against the same run dir still leave a single
	// header. Exercise exactly that.
	dir := t.TempDir()
	var store runstore.RunStore = runstore.FS{}
	diag := "queue-dir probe: EPERM"
	for i := range 2 {
		w, err := store.StderrWriter(dir)
		if err != nil {
			t.Fatalf("run %d StderrWriter: %v", i, err)
		}
		if _, err := w.Write([]byte("original acpx stderr\n")); err != nil {
			t.Fatalf("run %d write acpx stderr: %v", i, err)
		}
		if err := writeStartupDiagnostic(w, diag); err != nil {
			t.Fatalf("run %d writeStartupDiagnostic: %v", i, err)
		}
		if err := w.Close(); err != nil {
			t.Fatalf("run %d close: %v", i, err)
		}
	}
	data, err := os.ReadFile(filepath.Join(dir, StderrFile))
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
//
// The pre-run queueDirPreflight sees a healthy $HOME here (t.TempDir())
// so it does not fire and short-circuit the run — this test is about the
// *post-mortem* diagnostic path. The preflight-fires case is
// TestRunPreflightFailsFastOnUnchmodableQueueDir below.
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
	// A valid Claude credential so the pre-ensureSession auth preflight
	// (issue #746) is a no-op and this test reaches the acpx path it exercises.
	writeValidClaudeCredentials(t, dir)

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

// TestQueueDirPreflightPassesOnHealthyHome: the preflight is what runs
// before acpx starts; a healthy $HOME must be a no-op so the run proceeds
// to acpx. Any false positive here would send healthy runs to
// NeedSupervisor.
func TestQueueDirPreflightPassesOnHealthyHome(t *testing.T) {
	home := t.TempDir()
	if err := queueDirPreflight(home); err != nil {
		t.Fatalf("queueDirPreflight on a writable HOME = %v, want nil", err)
	}
	if _, err := os.Stat(filepath.Join(home, ".acpx", "queues")); err != nil {
		t.Errorf("preflight did not create the queue dir it depends on: %v", err)
	}
}

// TestQueueDirPreflightPassesEmptyHome: an empty HOME env var is a no-op
// (we cannot check what we cannot locate). The alternative — returning an
// error — would kill every unit-test that runs Run() without setting HOME.
func TestQueueDirPreflightPassesEmptyHome(t *testing.T) {
	if err := queueDirPreflight(""); err != nil {
		t.Errorf("queueDirPreflight(\"\") = %v, want nil", err)
	}
}

// TestQueueDirPreflightFailsWhenMkdirBlocked: replay the outage shape — a
// parent directory the process cannot write into makes MkdirAll fail, which
// is what would happen if $HOME itself were root-owned to a non-root
// worker. The preflight must return an error naming the syscall
// (MkdirAll), the directory, the operator's uid and the acpx wrapper
// message it pre-empts. That is the whole difference between "operator
// reads Session queue owner failed to start and stares at PID histograms
// for an hour" and "operator reads the exact syscall that failed" (#815).
func TestQueueDirPreflightFailsWhenMkdirBlocked(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root ignores directory-write permissions, skip")
	}
	home := t.TempDir()
	// The queue dir would be created under $HOME/.acpx/queues. Make the
	// parent (HOME/.acpx) exist but be non-traversable, so MkdirAll fails
	// on the child.
	if err := os.Mkdir(filepath.Join(home, ".acpx"), 0o000); err != nil {
		t.Fatal(err)
	}
	err := queueDirPreflight(home)
	if err == nil {
		t.Fatal("queueDirPreflight = nil, want a syscall error")
	}
	// The error must name the specific syscall (this is what
	// distinguishes it from acpx's opaque wrapper) and cite the wrapper
	// message it pre-empts.
	got := err.Error()
	if !strings.Contains(got, "MkdirAll") && !strings.Contains(got, "Chmod") {
		t.Errorf("preflight error missing the syscall name: %v", err)
	}
	if !strings.Contains(got, "Session queue owner failed to start") {
		t.Errorf("preflight error missing the wrapper cross-reference: %v", err)
	}
	if !strings.Contains(got, "worker uid=") {
		t.Errorf("preflight error missing the worker uid: %v", err)
	}
}

// TestQueueDirPreflightFailsWhenChmodRefused is the branch that took the
// fleet down (#814): the queue dir already existed and was writable, so
// MkdirAll returned nil, and only the Chmod failed. An unprivileged test
// cannot spoof the ownership asymmetry that would reproduce EPERM on chmod
// naturally, so the preflight routes its Chmod through the queueChmod seam
// (see agent.go) and this test injects EPERM there. The directory is left
// genuinely writable — the whole trap in the prior test was that a probe
// which only writes a file, or a test whose directory refuses mkdir, never
// sees the branch we care about.
func TestQueueDirPreflightFailsWhenChmodRefused(t *testing.T) {
	home := t.TempDir()
	prev := queueChmod
	queueChmod = func(string, os.FileMode) error { return syscall.EPERM }
	t.Cleanup(func() { queueChmod = prev })

	err := queueDirPreflight(home)
	if err == nil {
		t.Fatal("queueDirPreflight = nil, want the seam's EPERM to surface")
	}

	// The directory must still be writable so this test cannot pass for
	// the wrong reason — e.g. because MkdirAll refused, which is a
	// different branch already covered by TestQueueDirPreflightFailsWhenMkdirBlocked.
	dir := filepath.Join(home, ".acpx", "queues")
	probe := filepath.Join(dir, "still-writable")
	if writeErr := os.WriteFile(probe, []byte("ok"), 0o600); writeErr != nil {
		t.Fatalf("queue dir became unwritable, test would pass for the wrong reason: %v", writeErr)
	}

	got := err.Error()
	// The error must name the DIRECTORY that failed, not a probe file
	// under it. The syscall label ("Chmod") matches Go's os.Chmod (which
	// is why the substring is case-sensitive on that word), and the
	// quoted-dir-followed-by-"failed" shape catches the #822 regression:
	// a probe path like "<dir>/probe" would produce a different quoted
	// string here, and the test fails.
	wantSubstring := "Chmod \"" + dir + "\" failed"
	if !strings.Contains(got, wantSubstring) {
		t.Errorf("preflight error did not name the failing Chmod on the directory itself; got:\n%v\nwant substring: %q", err, wantSubstring)
	}
	// The owner-uid-versus-our-uid asymmetry that made the outage legible
	// must be spelled out on both sides.
	if !strings.Contains(got, "dir owner uid=") {
		t.Errorf("preflight error missing the dir owner uid (asymmetry side): %v", err)
	}
	if !strings.Contains(got, "worker uid=") {
		t.Errorf("preflight error missing the worker uid (asymmetry side): %v", err)
	}
	// Cross-reference the acpx wrapper message this pre-empts, so a
	// grep for either string finds the other.
	if !strings.Contains(got, "Session queue owner failed to start") {
		t.Errorf("preflight error missing the acpx wrapper cross-reference: %v", err)
	}
}

// TestQueueDirDiagnosticReportsChmodRefused mirrors the preflight test on the
// post-mortem diagnostic path: with a writable queue dir and the queueChmod
// seam returning EPERM, the diagnostic must NOT report the healthy "ok" line
// and MUST report the chmod failure on the DIRECTORY. If someone regresses
// the diagnostic to chmod a probe file inside the dir (the #822 false
// negative), the reported path would not match the queue dir and this test
// would fail.
func TestQueueDirDiagnosticReportsChmodRefused(t *testing.T) {
	home := t.TempDir()
	prev := queueChmod
	queueChmod = func(string, os.FileMode) error { return syscall.EPERM }
	t.Cleanup(func() { queueChmod = prev })

	got := queueDirDiagnostic(home)

	dir := filepath.Join(home, ".acpx", "queues")
	// Guard against pass-for-the-wrong-reason: the directory must remain
	// writable so the only reason we see a failing chmod line is the seam.
	probe := filepath.Join(dir, "still-writable")
	if writeErr := os.WriteFile(probe, []byte("ok"), 0o600); writeErr != nil {
		t.Fatalf("queue dir became unwritable, test would pass for the wrong reason: %v", writeErr)
	}

	if strings.Contains(got, "0700: ok") {
		t.Errorf("diagnostic falsely reported a healthy chmod under injected EPERM:\n%s", got)
	}
	// The chmod line must name the DIRECTORY itself. A regression to
	// chmod'ing a probe file inside dir would put a different path here.
	wantSubstring := "chmod \"" + dir + "\" to 0700"
	if !strings.Contains(got, wantSubstring) {
		t.Errorf("diagnostic did not report the failing chmod on the directory; got:\n%s\nwant substring: %q", got, wantSubstring)
	}
}

// TestRunPreflightFailsFastOnUnchmodableQueueDir: the acceptance criterion
// from the #815 review. When the queue dir is broken, Run must fail BEFORE
// spawning acpx (so no queue-owner ever gets a chance to die silently) and
// must stage the cause into output.json + stderr so the leader's
// escalation comment quotes the exact syscall instead of the opaque acpx
// wrapper.
func TestRunPreflightFailsFastOnUnchmodableQueueDir(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root ignores directory-write permissions, skip")
	}
	dir := t.TempDir()
	cloneDir := filepath.Join(dir, "clone")
	if err := os.MkdirAll(cloneDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runDir := filepath.Join(dir, "run")
	if err := os.MkdirAll(runDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Break HOME the way #814's root-owned mount broke it: make
	// $HOME/.acpx exist but be non-traversable to us, so acpx would EPERM
	// on chmod exactly here.
	home := filepath.Join(dir, "home")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(home, ".acpx"), 0o000); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	// A valid Claude credential so the pre-ensureSession auth preflight
	// (issue #746) is a no-op and Run reaches the queue-dir preflight this
	// test exercises.
	writeValidClaudeCredentials(t, home)

	// A stub that would succeed if it were ever invoked. The whole point is
	// that it is NOT — the preflight short-circuits before acpx starts.
	stub := filepath.Join(dir, "fakeacpx")
	if err := os.WriteFile(stub, []byte("#!/bin/sh\necho 'should not run' >&2\nexit 0\n"), 0o755); err != nil {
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
		Session:    "agentloop-r-issue-1",
		PromptPath: promptPath,
		OutputPath: filepath.Join(runDir, OutputFile),
		StderrPath: filepath.Join(runDir, StderrFile),
	}
	err = Run(context.Background(), spec)
	if err == nil {
		t.Fatal("Run = nil, want a preflight error")
	}
	if !strings.Contains(err.Error(), "acpx queue-dir preflight") {
		t.Errorf("wrong error class: %v", err)
	}
	// output.json must carry the cause with the specific errorKind so the
	// leader's ParseResult picks it up as a real ErrorMessage and the
	// escalation comment quotes the syscall. Without this the escalation
	// hits the generic "no result" fallback and the operator learns
	// nothing new.
	out, readErr := os.ReadFile(spec.OutputPath)
	if readErr != nil {
		t.Fatalf("read output.json: %v", readErr)
	}
	res := ParseResult(out)
	if !strings.Contains(res.ErrorMessage, "acpx queue-dir preflight") {
		t.Errorf("output.json missing preflight cause: %+v", res)
	}
	if res.ErrorKind != QueueDirPreflightErrorKind {
		t.Errorf("output.json errorKind = %q, want %q", res.ErrorKind, QueueDirPreflightErrorKind)
	}
	stderrBytes, readErr := os.ReadFile(spec.StderrPath)
	if readErr != nil {
		t.Fatalf("read stderr: %v", readErr)
	}
	if !strings.Contains(string(stderrBytes), "acpx queue-dir preflight") {
		t.Errorf("stderr missing preflight cause:\n%s", stderrBytes)
	}
}

// TestAppendResultErrorLineIncludesKindAndMessage: the whole point of
// #936 is that `tail -1 stderr` should name the failure class AND the
// message, not just acpx's cosmetic "agent needs reconnect" banner. So the
// appended line must carry both fields whenever the JSON-RPC error had a
// data.errorKind, formatted with acpx's own "·" separator so a grep for the
// banner pattern finds it too.
func TestAppendResultErrorLineIncludesKindAndMessage(t *testing.T) {
	// The banner stands in for acpx's stderr already streamed through the
	// writer; the summary line must land after it.
	var buf bytes.Buffer
	buf.WriteString("[acpx] session agentloop-r-issue-1 (u) · /cwd · agent needs reconnect\n")
	res := Result{
		ErrorKind:    "rate_limit",
		ErrorMessage: "Internal error: You've hit your session limit · resets 9:50pm (UTC)",
	}
	if err := writeResultErrorLine(&buf, "agentloop-r-issue-1", res); err != nil {
		t.Fatalf("writeResultErrorLine: %v", err)
	}
	got := buf.String()
	if !strings.Contains(got, "rate_limit") {
		t.Errorf("stderr missing errorKind:\n%s", got)
	}
	if !strings.Contains(got, "You've hit your session limit") {
		t.Errorf("stderr missing error message:\n%s", got)
	}
	if !strings.Contains(got, "resets 9:50pm (UTC)") {
		t.Errorf("stderr missing reset-time tail:\n%s", got)
	}
	if !strings.Contains(got, "agentloop-r-issue-1") {
		t.Errorf("stderr missing session id:\n%s", got)
	}
	// Preserve the original stderr content — acpx's own writes must not be
	// clobbered.
	if !strings.Contains(got, "agent needs reconnect") {
		t.Errorf("acpx's own stderr got clobbered:\n%s", got)
	}
	// The result-error line must end up as the last non-empty line so
	// `tail -1 stderr` shows it (this is what the issue asks for).
	trimmed := strings.TrimRight(got, "\n")
	lastLine := trimmed
	if i := strings.LastIndex(trimmed, "\n"); i >= 0 {
		lastLine = trimmed[i+1:]
	}
	if !strings.Contains(lastLine, "rate_limit") || !strings.Contains(lastLine, "You've hit your session limit") {
		t.Errorf("last line does not carry the error summary; got %q, full stderr:\n%s", lastLine, got)
	}
}

// TestAppendResultErrorLineOmitsKindWhenAbsent: older acpx builds emit a
// JSON-RPC error whose data.errorKind is empty. Rendering a bare "·" for
// the missing segment would look broken; drop the segment cleanly instead.
func TestAppendResultErrorLineOmitsKindWhenAbsent(t *testing.T) {
	var buf bytes.Buffer
	res := Result{ErrorMessage: "something broke"}
	if err := writeResultErrorLine(&buf, "agentloop-r-issue-1", res); err != nil {
		t.Fatalf("writeResultErrorLine: %v", err)
	}
	got := buf.String()
	if !strings.Contains(got, "something broke") {
		t.Errorf("stderr missing message:\n%s", got)
	}
	if strings.Contains(got, " ·  · ") {
		t.Errorf("stderr has empty errorKind segment:\n%s", got)
	}
}

// TestAppendResultErrorLineIdempotent: Run may be retried against the same
// stderr file inside a worker Pod (see TestAppendStartupDiagnosticIdempotent
// for the analogue on the queue-dir path). A second append must be a no-op
// so an operator reading the file does not see the same error line twice.
func TestAppendResultErrorLineIdempotent(t *testing.T) {
	// Idempotency across a Run retried in one worker Pod comes from
	// StderrWriter's per-run truncate, not a file re-read (issue #1117): two
	// runs against the same run dir leave a single result-error header.
	dir := t.TempDir()
	var store runstore.RunStore = runstore.FS{}
	res := Result{ErrorKind: "rate_limit", ErrorMessage: "hit the limit"}
	for i := range 2 {
		w, err := store.StderrWriter(dir)
		if err != nil {
			t.Fatalf("run %d StderrWriter: %v", i, err)
		}
		if _, err := w.Write([]byte("original acpx stderr\n")); err != nil {
			t.Fatalf("run %d write acpx stderr: %v", i, err)
		}
		if err := writeResultErrorLine(w, "sess", res); err != nil {
			t.Fatalf("run %d writeResultErrorLine: %v", i, err)
		}
		if err := w.Close(); err != nil {
			t.Fatalf("run %d close: %v", i, err)
		}
	}
	data, err := os.ReadFile(filepath.Join(dir, StderrFile))
	if err != nil {
		t.Fatal(err)
	}
	count := strings.Count(string(data), resultErrorLineHeader)
	if count != 1 {
		t.Errorf("result-error line appeared %d times, want 1:\n%s", count, data)
	}
	if !strings.Contains(string(data), "original acpx stderr") {
		t.Errorf("acpx's own stderr got clobbered: %q", data)
	}
}

// TestAppendResultErrorLineNoopOnEmptyMessage: without a JSON-RPC error
// in output.json there is nothing to surface, so the helper must leave the
// stderr file untouched — appending a bare "[acpx] session ...·" would
// misdirect an operator by looking like a real error line.
func TestAppendResultErrorLineNoopOnEmptyMessage(t *testing.T) {
	var buf bytes.Buffer
	buf.WriteString("original\n")
	if err := writeResultErrorLine(&buf, "sess", Result{}); err != nil {
		t.Fatalf("writeResultErrorLine: %v", err)
	}
	if buf.String() != "original\n" {
		t.Errorf("stderr modified on empty message: %q", buf.String())
	}
}

// TestRunSurfacesResultErrorToStderr is the acceptance criterion for #936.
// A stub acpx that mimics a rate-limit failure (writes a JSON-RPC error with
// data.errorKind="rate_limit" and a message carrying a reset time, then
// exits non-zero) must produce a stderr file whose last line carries the
// errorKind and the message so `tail -1 stderr` surfaces the class and the
// resume time at a glance.
func TestRunSurfacesResultErrorToStderr(t *testing.T) {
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
printf '{"jsonrpc":"2.0","error":{"code":-32000,"message":"Internal error: You'"'"'ve hit your session limit · resets 9:50pm (UTC)","data":{"errorKind":"rate_limit"}}}\n'
exit 1
`
	if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", dir)
	// A valid Claude credential so the pre-ensureSession auth preflight
	// (issue #746) is a no-op and this test reaches the acpx path it exercises.
	writeValidClaudeCredentials(t, dir)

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
	if runErr := Run(context.Background(), spec); runErr == nil {
		t.Fatal("Run returned nil, want an error from the stub's exit 1")
	}

	stderrBytes, readErr := os.ReadFile(stderrPath)
	if readErr != nil {
		t.Fatalf("read stderr: %v", readErr)
	}
	stderr := string(stderrBytes)
	if !strings.Contains(stderr, "rate_limit") {
		t.Errorf("stderr missing errorKind:\n%s", stderr)
	}
	if !strings.Contains(stderr, "You've hit your session limit") {
		t.Errorf("stderr missing error message:\n%s", stderr)
	}
	if !strings.Contains(stderr, "resets 9:50pm (UTC)") {
		t.Errorf("stderr missing reset-time tail:\n%s", stderr)
	}
	// `tail -1 stderr` should land on the surfaced error line, not on
	// acpx's cosmetic "agent needs reconnect" banner (#936).
	trimmed := strings.TrimRight(stderr, "\n")
	lastLine := trimmed
	if i := strings.LastIndex(trimmed, "\n"); i >= 0 {
		lastLine = trimmed[i+1:]
	}
	if !strings.Contains(lastLine, "rate_limit") || !strings.Contains(lastLine, "resets 9:50pm (UTC)") {
		t.Errorf("last line does not carry the error summary; got %q, full stderr:\n%s", lastLine, stderr)
	}
	if strings.HasSuffix(lastLine, "agent needs reconnect") {
		t.Errorf("last line is still just the acpx banner: %q", lastLine)
	}
}

// TestRunEnsureSessionFailureStagesPreflightOutputAndStderr verifies that when
// ensureSession fails, Run stages the error into output.json and stderr so
// virtual-node and PV-free workers record the cause even when kubelet container
// logs are unavailable.
func TestRunEnsureSessionFailureStagesPreflightOutputAndStderr(t *testing.T) {
	dir := t.TempDir()
	cloneDir := filepath.Join(dir, "clone")
	if err := os.MkdirAll(cloneDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runDir := filepath.Join(dir, "run")
	if err := os.MkdirAll(runDir, 0o755); err != nil {
		t.Fatal(err)
	}
	stub := filepath.Join(dir, "failing-ensure")
	script := `#!/bin/sh
for a in "$@"; do
  if [ "$a" = "ensure" ]; then
    echo "ensure: cannot connect to backend" >&2
    exit 2
  fi
done
exit 0
`
	if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", dir)
	// A valid Claude credential so the pre-ensureSession auth preflight
	// (issue #746) is a no-op and this test reaches the acpx path it exercises.
	writeValidClaudeCredentials(t, dir)

	promptPath, err := WritePrompt(runDir, "PROMPT")
	if err != nil {
		t.Fatal(err)
	}
	outputPath := filepath.Join(runDir, OutputFile)
	stderrPath := filepath.Join(runDir, StderrFile)
	spec := StartSpec{
		Bin:        stub,
		Config:     &Config{Agent: "claude"},
		CloneDir:   cloneDir,
		Session:    "agentloop-r-issue-1",
		PromptPath: promptPath,
		OutputPath: outputPath,
		StderrPath: stderrPath,
	}
	if runErr := Run(context.Background(), spec); runErr == nil {
		t.Fatal("Run returned nil, want error from ensure failure")
	}

	outBytes, err := os.ReadFile(outputPath)
	if err != nil {
		t.Fatalf("output.json must be written on ensureSession failure: %v", err)
	}
	if !strings.Contains(string(outBytes), "ensureSession failed") {
		t.Errorf("output.json missing ensureSession error: %s", string(outBytes))
	}

	errBytes, err := os.ReadFile(stderrPath)
	if err != nil {
		t.Fatalf("stderr must be written on ensureSession failure: %v", err)
	}
	if !strings.Contains(string(errBytes), "ensureSession failed") {
		t.Errorf("stderr missing ensureSession error: %s", string(errBytes))
	}
}
