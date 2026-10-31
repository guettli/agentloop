package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// readStagedErrorKind returns the errorKind staged into a run dir's output.json.
func readStagedErrorKind(t *testing.T, runDir string) (kind, msg string) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(runDir, "output.json"))
	if err != nil {
		t.Fatalf("reading staged output.json: %v", err)
	}
	var m struct {
		Error struct {
			Message string `json:"message"`
			Data    struct {
				ErrorKind string `json:"errorKind"`
			} `json:"data"`
		} `json:"error"`
	}
	// The file is JSON-RPC lines; the error line is the one that parses with an
	// error member.
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if err := json.Unmarshal([]byte(line), &m); err == nil && m.Error.Data.ErrorKind != "" {
			return m.Error.Data.ErrorKind, m.Error.Message
		}
	}
	t.Fatalf("no errorKind found in staged output.json:\n%s", raw)
	return "", ""
}

// The regression from #1401: three unrelated pre-prompt failures all reported
// queue_dir_preflight_failed, so the tag named a filesystem-ownership problem for
// failures that had nothing to do with one.
func TestStartupPreflightFailureTagsTheActualCause(t *testing.T) {
	for _, tc := range []struct{ name, kind string }{
		{"workspace setup", WorkspaceSetupErrorKind},
		{"queue dir", QueueDirPreflightErrorKind},
		{"ensure session", EnsureSessionErrorKind},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			out := filepath.Join(dir, "output.json")
			cause := &testCause{msg: tc.name + " blew up"}
			if err := writeStartupPreflightFailure(out, filepath.Join(dir, "stderr"), tc.kind, cause, ""); err != nil {
				t.Fatalf("writeStartupPreflightFailure: %v", err)
			}
			got, msg := readStagedErrorKind(t, dir)
			if got != tc.kind {
				t.Errorf("errorKind = %q, want %q", got, tc.kind)
			}
			if !strings.Contains(msg, cause.msg) {
				t.Errorf("message %q does not carry the cause %q", msg, cause.msg)
			}
		})
	}
}

// The three kinds must be distinct, or the split is decorative.
func TestPreflightErrorKindsAreDistinct(t *testing.T) {
	seen := map[string]bool{}
	// claudeAuthPreflightErrorKind is in the set deliberately: a kind colliding
	// with THAT would arm the fleet-wide auth hold and post a reconnect prompt for
	// a failure that has nothing to do with authentication.
	for _, k := range []string{QueueDirPreflightErrorKind, WorkspaceSetupErrorKind,
		EnsureSessionErrorKind, claudeAuthPreflightErrorKind} {
		if k == "" {
			t.Fatal("an error kind is empty")
		}
		if seen[k] {
			t.Errorf("duplicate error kind %q", k)
		}
		seen[k] = true
	}
}

// ensureSession must be bounded by its own timeout rather than the run budget:
// on gitops#599 it consumed an entire 30-minute run and the attempt produced
// nothing (#1402). Uses a command that hangs, with the run ctx left generous.
func TestEnsureSessionIsBoundedIndependentlyOfTheRunBudget(t *testing.T) {
	// A script that ignores its arguments and hangs. Using /bin/sleep directly
	// does not work: ensureSessionArgs appends the agent name and subcommand, so
	// sleep would reject the args and exit immediately — the test would pass
	// without ever reaching the bound it exists to check.
	dir := t.TempDir()
	hang := filepath.Join(dir, "hang.sh")
	if err := os.WriteFile(hang, []byte("#!/bin/sh\nsleep 60\n"), 0o700); err != nil {
		t.Fatal(err)
	}

	// A generous "run budget" — far longer than the session bound.
	ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
	defer cancel()

	// Shrink the bound rather than waiting two minutes.
	orig := ensureSessionTimeout
	ensureSessionTimeout = 300 * time.Millisecond
	defer func() { ensureSessionTimeout = orig }()

	// And the post-SIGTERM grace, or this test pays the full 25s WaitDelay: the
	// hanging script does not forward SIGTERM to its `sleep` child, so the kill
	// waits out the grace. Worth knowing for production too — a hung ensure now
	// costs the bound plus this grace, not the whole run budget.
	SetShutdownGrace(t, 500*time.Millisecond)

	spec := StartSpec{
		Config:   &Config{Agent: "x"},
		CloneDir: dir,
		Session:  "s",
	}
	start := time.Now()
	_, err := ensureSession(ctx, hang, spec)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("a hanging ensure returned nil")
	}
	// 2s, not 30: with the bound shrunk to 300ms and the grace to 500ms the real
	// figure is ~800ms, and a guard 30x looser than the behaviour proves nothing.
	if elapsed > 2*time.Second {
		t.Errorf("ensureSession took %s — it is still inheriting the run budget", elapsed)
	}
	if !strings.Contains(err.Error(), "session-setup timeout") {
		t.Errorf("error %q does not name the timeout as the cause; an operator sees only a kill signal", err)
	}
}

type testCause struct{ msg string }

func (c *testCause) Error() string { return c.msg }

// The #1401 regression, at the CALL SITE. An ensureSession failure must stage
// ensure_session_failed — the original bug was the wrong constant passed here, so
// only driving Run() can catch a regression of it.
//
// The stub fails `sessions ensure` and would succeed at anything else, so the run
// cannot get past session setup.
func TestRunStagesEnsureSessionKindAtTheCallSite(t *testing.T) {
	dir := t.TempDir()
	cloneDir := filepath.Join(dir, "clone")
	runDir := filepath.Join(dir, "run")
	for _, d := range []string{cloneDir, runDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	stub := filepath.Join(dir, "fakeacpx")
	script := "#!/bin/sh\nfor a in \"$@\"; do if [ \"$a\" = \"ensure\" ]; then echo 'ensure exploded' >&2; exit 7; fi; done\nexit 0\n"
	if err := os.WriteFile(stub, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	// A HOME of our own, so the run does not read whatever the ambient environment
	// happens to have: queueDirPreflight resolves $HOME, and a developer machine
	// with real credentials under it behaves differently from a clean CI container.
	t.Setenv("HOME", dir)
	promptPath, err := WritePrompt(runDir, "PROMPT")
	if err != nil {
		t.Fatal(err)
	}
	spec := StartSpec{
		Bin: stub,
		// NOT "claude": Run() does a Claude subscription-OAuth preflight before
		// ensureSession (agent.go, gated on `ag == "claude"`), which fails first in
		// any environment without ~/.claude/.credentials.json and stages
		// authentication_failed instead. That is precisely how this test passed on
		// a developer machine with real credentials and failed in CI on a clean
		// container -- the test has to reach the step it claims to be about.
		Config:     &Config{Agent: "gemini"},
		CloneDir:   cloneDir,
		Session:    "agentloop-test-ensure-fail",
		PromptPath: promptPath,
		OutputPath: filepath.Join(runDir, OutputFile),
		StderrPath: filepath.Join(runDir, StderrFile),
	}
	if err := Run(context.Background(), spec); err == nil {
		t.Fatal("expected an error when `sessions ensure` fails")
	}
	kind, msg := readStagedErrorKind(t, runDir)
	if kind != EnsureSessionErrorKind {
		t.Errorf("staged errorKind = %q, want %q — an ensureSession failure must not "+
			"report a queue-dir permission problem", kind, EnsureSessionErrorKind)
	}
	if !strings.Contains(msg, "ensureSession failed") {
		t.Errorf("staged message %q does not name the failing step", msg)
	}
}

// F2 from review: the retry behaviour of a bounded-out ensure depends on
// TransientError matching the message. That is load-bearing and was accidental,
// so pin it — if the wording changes and stops matching, routing silently flips
// from "retry with the budget intact" to immediate NeedSupervisor escalation
// (internal/loop/loop.go's retryOrFail-vs-fail branch).
func TestSessionSetupTimeoutMessageIsClassifiedTransient(t *testing.T) {
	msg := (&timeoutMsgProbe{}).message()
	if !TransientError(msg) {
		t.Errorf("TransientError(%q) = false; a bounded-out session setup would escalate "+
			"instead of being retried. Keep a transient-matching word in the message.", msg)
	}
}

// timeoutMsgProbe reproduces the exact message ensureSession returns when its own
// bound fires, without needing to hang a process.
type timeoutMsgProbe struct{}

func (timeoutMsgProbe) message() string {
	return fmt.Sprintf("agent %q: ensureSession failed: acpx sessions ensure %q: "+
		"exceeded the %s session-setup timeout: signal: terminated; acpx wrote no output "+
		"(see the process-tree snapshot taken before the kill on the run's stderr page)", "claude", "s", ensureSessionTimeout)
}
