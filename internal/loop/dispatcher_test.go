package loop

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"syscall"
	"time"

	"github.com/guettli/agentloop/internal/agent"
	"github.com/guettli/agentloop/internal/lock"
)

// localTestDispatcher launches acpx as a detached child of the test process
// and uses lock.Live (PID + cmdline + start time) for liveness. It exists so
// the loop tests can keep exercising the crash-recovery / orphan-detection
// machinery against real subprocesses; production code has only the
// Kubernetes JobDispatcher.
type localTestDispatcher struct{}

func (localTestDispatcher) Start(_ context.Context, _ agent.Issue, spec agent.StartSpec) (lock.Info, error) {
	pid, err := startDetached(spec)
	if err != nil {
		return lock.Info{}, err
	}
	info := lock.Info{PID: pid, Match: spec.PromptPath}
	if start, ok := lock.ProcStarttime(pid); ok {
		info.Start = start
	}
	return info, nil
}

func (localTestDispatcher) Live(info lock.Info) bool { return lock.Live(info) }

// Classify on the local test dispatcher always reports "no infra signal" — the
// detached-subprocess model has no Pod-level startup failures to inspect, so
// missing output is always treated as an agent-side failure in tests that use
// this dispatcher.
func (localTestDispatcher) Classify(context.Context, lock.Info) (agent.StartFailure, bool, error) {
	return agent.StartFailure{}, false, nil
}

// Adopt on the local test dispatcher returns nothing: the detached-subprocess
// model has no out-of-process state to re-discover after a restart, so the
// runner's adoptWorkers pass is effectively a no-op in tests that use this
// dispatcher.
func (localTestDispatcher) Adopt(context.Context) (map[int]lock.Info, error) { return nil, nil }

// Cleanup is a no-op: the detached-subprocess model has no external resource
// (like a Kubernetes Job) to delete after a run finishes — the per-issue lock
// release already removes the only state the runner cares about.
func (localTestDispatcher) Cleanup(context.Context, lock.Info) error { return nil }

// WatchdogGrace on the local test dispatcher is zero: a detached child starts
// immediately, so the run directory's timestamp and the agent's own budget
// share an origin and the watchdog needs no startup allowance. Tests that
// exercise the allowance itself wrap this with graceDispatcher.
func (localTestDispatcher) WatchdogGrace() time.Duration { return 0 }

// Diagnostics on the local test dispatcher returns nothing: the detached-
// subprocess model has no Pod / container log to fetch. Tests that need to
// exercise the diagnostics sidecars use a dedicated fake dispatcher.
func (localTestDispatcher) Diagnostics(context.Context, lock.Info) (agent.WorkerDiagnostics, error) {
	return agent.WorkerDiagnostics{}, nil
}

// startDetached launches acpx via Setsid so it survives the parent test
// goroutine and the per-issue lock's /proc-based liveness probing has a real
// detached process to observe. It mirrors the runtime behaviour the deleted
// agent.LocalDispatcher used to provide.
func startDetached(spec agent.StartSpec) (int, error) {
	if spec.Config == nil {
		return 0, fmt.Errorf("agent: nil config")
	}
	if spec.Session == "" {
		return 0, fmt.Errorf("agent: empty session name")
	}
	bin := spec.Bin
	if bin == "" {
		bin = agent.ExeName
	}

	if err := runEnsureSession(bin, spec); err != nil {
		return 0, err
	}

	stdin, err := os.Open(os.DevNull)
	if err != nil {
		return 0, err
	}
	defer func() { _ = stdin.Close() }()
	out, err := os.Create(spec.OutputPath)
	if err != nil {
		return 0, err
	}
	defer func() { _ = out.Close() }()
	errf, err := os.Create(spec.StderrPath)
	if err != nil {
		return 0, err
	}
	defer func() { _ = errf.Close() }()

	cmd := exec.Command(bin, dispatchArgs(spec)...)
	cmd.Dir = spec.CloneDir
	cmd.Stdin = stdin
	cmd.Stdout = out
	cmd.Stderr = errf
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}

	sealInheritedFDs()
	if err := cmd.Start(); err != nil {
		return 0, fmt.Errorf("start %s: %w", bin, err)
	}
	pid := cmd.Process.Pid
	_ = cmd.Process.Release()
	return pid, nil
}

// runEnsureSession mirrors agent.ensureSession but is reachable from this
// package's tests without exporting an internal API.
func runEnsureSession(bin string, spec agent.StartSpec) error {
	cmd := exec.Command(bin, ensureArgs(spec)...)
	cmd.Dir = spec.CloneDir
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("acpx sessions ensure %q: %w: %s", spec.Session, err, out)
	}
	return nil
}

// dispatchArgs returns the acpx prompt-launch argv, matching the order
// agent.StartSpec.args() builds in production. Mirrors the per-prompt
// timeout override (StartSpec.TimeoutSecs) so a test that wires a non-zero
// TimeoutSecs sees the same --timeout flag the real dispatcher uses.
func dispatchArgs(spec agent.StartSpec) []string {
	var args []string
	args = append(args, spec.Config.GlobalArgs...)
	timeoutSecs := spec.TimeoutSecs
	if timeoutSecs <= 0 {
		timeoutSecs = spec.Config.Timeout
	}
	if timeoutSecs > 0 {
		args = append(args, "--timeout", strconv.Itoa(timeoutSecs))
	}
	args = append(args, "--format", agent.OutputFormat)
	args = append(args, spec.Config.Agent)
	args = append(args, spec.Config.PromptArgs...)
	args = append(args, "-s", spec.Session, "--file", spec.PromptPath)
	return args
}

// ensureArgs returns the `sessions ensure` argv, matching
// agent.StartSpec.ensureSessionArgs().
func ensureArgs(spec agent.StartSpec) []string {
	var args []string
	args = append(args, spec.Config.GlobalArgs...)
	args = append(args, spec.Config.Agent, "sessions", "ensure", "--name", spec.Session)
	return args
}

// sealInheritedFDs marks all open file descriptors ≥ 3 as close-on-exec so
// the detached child does not inherit fds (lockfiles, sockets, …) that leaked
// in from the test binary.
func sealInheritedFDs() {
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		return
	}
	for _, e := range entries {
		n, err := strconv.Atoi(e.Name())
		if err != nil || n < 3 {
			continue
		}
		syscall.CloseOnExec(n)
	}
}

// graceDispatcher is localTestDispatcher with a non-zero WatchdogGrace, so the
// loop tests can exercise the startup/wind-down allowance the real
// k8s.JobDispatcher reports (issue #1327) without standing up a cluster.
type graceDispatcher struct {
	localTestDispatcher
	grace time.Duration
}

func (d graceDispatcher) WatchdogGrace() time.Duration { return d.grace }
