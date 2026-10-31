package agent

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// captureStuckDiagnostic must read a REAL live process from /proc — that is the
// whole point, since the hang it diagnoses leaves nothing else behind. Spawn a
// sleeping child, snapshot it, and assert the snapshot names it. No acpx, no
// minutes of waiting.
func TestCaptureStuckDiagnosticReadsLiveProcess(t *testing.T) {
	cmd := exec.Command("sleep", "60")
	if err := cmd.Start(); err != nil {
		t.Fatalf("start sleep: %v", err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _, _ = cmd.Process.Wait() })
	pid := cmd.Process.Pid

	diag := captureStuckDiagnostic(pid, "")
	if diag == "" {
		t.Fatal("diagnostic was empty for a live process")
	}
	if !strings.Contains(diag, strconv.Itoa(pid)) {
		t.Errorf("diagnostic does not mention the pid %d:\n%s", pid, diag)
	}
	if !strings.Contains(diag, "sleep") {
		t.Errorf("diagnostic does not name the sleeping comm:\n%s", diag)
	}
	if !strings.Contains(diag, "process tree") {
		t.Errorf("diagnostic missing the process-tree section:\n%s", diag)
	}
	// A sleeping task is state S; proving the state column is populated is what
	// makes the snapshot able to tell S (benign wait) from D (uninterruptible)
	// or R (spinning) on a real hang.
	comm, state, _, ok := readProcStat(pid)
	if !ok || comm != "sleep" {
		t.Errorf("readProcStat(%d) = (%q, %q, ok=%v), want comm sleep", pid, comm, state, ok)
	}
	if state != "S" && state != "D" {
		t.Logf("note: sleep reported state %q (expected S)", state)
	}
}

// captureStuckDiagnostic must not panic or hang on a pid that is already gone —
// the watcher can fire in the window between the child exiting and the deadline.
func TestCaptureStuckDiagnosticGoneProcess(t *testing.T) {
	cmd := exec.Command("true")
	if err := cmd.Run(); err != nil {
		t.Fatalf("run true: %v", err)
	}
	pid := cmd.Process.Pid // reaped, so this pid is not in our tree anymore
	diag := captureStuckDiagnostic(pid, "")
	if !strings.Contains(diag, "not found") {
		t.Errorf("expected a 'not found' note for a dead pid, got:\n%s", diag)
	}
}

func TestDecodeHexAddr(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		// 127.0.0.1:5432 — 0x1538 = 5432, address little-endian.
		{"0100007F:1538", "127.0.0.1:5432"},
		{"00000000:0000", "0.0.0.0:0"},
		// 10.0.0.10:8428 — 0x20EC = 8428.
		{"0A00000A:20EC", "10.0.0.10:8428"},
		{"garbage", "garbage"},
	} {
		if got := decodeHexAddr(tc.in); got != tc.want {
			t.Errorf("decodeHexAddr(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
	// IPv6 need not match a canonical form, but must carry the port and be
	// bracketed so it is unmistakably a v6 remote.
	v6 := decodeHexAddr("00000000000000000000000001000000:01BB")
	if !strings.HasPrefix(v6, "[") || !strings.HasSuffix(v6, "]:443") {
		t.Errorf("decodeHexAddr v6 = %q, want [...]:443", v6)
	}
}

func TestTCPStateName(t *testing.T) {
	for _, tc := range []struct{ hex, want string }{
		{"01", "ESTABLISHED"},
		{"02", "SYN_SENT"},
		{"0A", "LISTEN"},
		{"FF", "ST_FF"},
	} {
		if got := tcpStateName(tc.hex); got != tc.want {
			t.Errorf("tcpStateName(%q) = %q, want %q", tc.hex, got, tc.want)
		}
	}
}

// acpxLogTail returns the newest matching log under $HOME/.acpx, tailed.
func TestAcpxLogTail(t *testing.T) {
	home := t.TempDir()
	acpx := filepath.Join(home, ".acpx")
	if err := os.MkdirAll(acpx, 0o755); err != nil {
		t.Fatal(err)
	}
	old := filepath.Join(acpx, "old.log")
	newLog := filepath.Join(acpx, "new.log")
	if err := os.WriteFile(old, []byte("stale\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(newLog, []byte("line-a\nline-b\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Make new.log unambiguously newer regardless of filesystem mtime
	// granularity.
	future := time.Now().Add(time.Hour)
	if err := os.Chtimes(newLog, future, future); err != nil {
		t.Fatal(err)
	}

	tail := acpxLogTail(home)
	if !strings.Contains(tail, "new.log") || !strings.Contains(tail, "line-b") {
		t.Errorf("acpxLogTail did not return the newest log's tail:\n%s", tail)
	}
	if strings.Contains(tail, "stale") {
		t.Errorf("acpxLogTail returned the older log:\n%s", tail)
	}
	if acpxLogTail("") != "" {
		t.Error("acpxLogTail(\"\") should be empty")
	}
	if acpxLogTail(t.TempDir()) != "" {
		t.Error("acpxLogTail of a home with no .acpx should be empty")
	}
}

// End to end: a hanging ensure, watched, must return output carrying the stuck
// diagnostic — the proof that the watcher fires before the kill and the snapshot
// reaches the caller's stderr page. Driven at sub-second scale via the test
// seams, mirroring TestEnsureSessionIsBoundedIndependentlyOfTheRunBudget.
func TestEnsureSessionTimeoutCapturesStuckDiagnostic(t *testing.T) {
	dir := t.TempDir()
	// ensureSessionArgs appends the agent name + subcommand, so a bare `sleep`
	// would reject them and exit at once; a script ignores them and hangs.
	hang := filepath.Join(dir, "hang.sh")
	if err := os.WriteFile(hang, []byte("#!/bin/sh\nsleep 60\n"), 0o700); err != nil {
		t.Fatal(err)
	}

	SetEnsureSessionTimeout(t, 800*time.Millisecond)
	SetEnsureStuckDiagnosticLead(t, 300*time.Millisecond) // snapshot at ~500ms
	SetShutdownGrace(t, 300*time.Millisecond)

	ctx, cancel := context.WithTimeout(context.Background(), time.Hour) // generous run budget
	defer cancel()

	start := time.Now()
	out, err := ensureSession(ctx, hang, StartSpec{
		Config:   &Config{Agent: "x"},
		CloneDir: dir,
		Session:  "s",
	})
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("a hanging ensure returned nil")
	}
	if elapsed > 3*time.Second {
		t.Errorf("ensureSession took %s — the bound/grace seams did not take", elapsed)
	}
	if !strings.Contains(err.Error(), "session-setup timeout") {
		t.Errorf("error does not name the timeout: %v", err)
	}
	// A silent hang says so and points at the snapshot instead of ending in
	// an empty ": " (issue #1482).
	if !strings.Contains(err.Error(), "acpx wrote no output (see the process-tree snapshot") {
		t.Errorf("error must name the silent hang and point at the snapshot: %v", err)
	}
	if !strings.Contains(string(out), stuckDiagnosticHeader) {
		t.Errorf("returned output lacks the stuck diagnostic header; the watcher did not capture:\n%s", out)
	}
	// The hanging child is `sh`/`sleep`; the snapshot must name the tree.
	if !strings.Contains(string(out), "process tree") {
		t.Errorf("stuck diagnostic missing the process tree:\n%s", out)
	}
}

// With the lead set to 0 the watcher is disabled: a hang still times out and is
// still named, but no snapshot is attached. This is the fast-unit-test path and
// the "timeout too small for a lead" guard.
func TestEnsureSessionNoWatcherWhenLeadZero(t *testing.T) {
	dir := t.TempDir()
	hang := filepath.Join(dir, "hang.sh")
	if err := os.WriteFile(hang, []byte("#!/bin/sh\nsleep 60\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	SetEnsureSessionTimeout(t, 300*time.Millisecond)
	SetEnsureStuckDiagnosticLead(t, 0)
	SetShutdownGrace(t, 300*time.Millisecond)

	ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
	defer cancel()
	out, err := ensureSession(ctx, hang, StartSpec{Config: &Config{Agent: "x"}, CloneDir: dir, Session: "s"})
	if err == nil {
		t.Fatal("a hanging ensure returned nil")
	}
	if strings.Contains(string(out), stuckDiagnosticHeader) {
		t.Errorf("watcher ran despite lead 0:\n%s", out)
	}
	if !strings.Contains(err.Error(), "acpx wrote no output (no process-tree snapshot was taken)") {
		t.Errorf("error must name the silent hang and say no snapshot exists: %v", err)
	}
}
