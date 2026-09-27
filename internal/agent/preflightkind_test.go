package agent

import (
	"context"
	"encoding/json"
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
			if err := writeStartupPreflightFailure(out, filepath.Join(dir, "stderr"), tc.kind, cause); err != nil {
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
	for _, k := range []string{QueueDirPreflightErrorKind, WorkspaceSetupErrorKind, EnsureSessionErrorKind} {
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
	origGrace := shutdownGrace
	shutdownGrace = 500 * time.Millisecond
	defer func() { shutdownGrace = origGrace }()

	spec := StartSpec{
		Config:   &Config{Agent: "x"},
		CloneDir: dir,
		Session:  "s",
	}
	start := time.Now()
	err := ensureSession(ctx, hang, spec)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("a hanging ensure returned nil")
	}
	if elapsed > 30*time.Second {
		t.Errorf("ensureSession took %s — it is still inheriting the run budget", elapsed)
	}
	if !strings.Contains(err.Error(), "session-setup timeout") {
		t.Errorf("error %q does not name the timeout as the cause; an operator sees only a kill signal", err)
	}
}

type testCause struct{ msg string }

func (c *testCause) Error() string { return c.msg }
