## Problem

When a worker Pod hits `activeDeadlineSeconds`, Kubernetes sends SIGTERM to the worker container. `main.go:40` already converts that into a `context.Context` cancellation via `signal.NotifyContext`, but `internal/agent/agent.go:232` then propagates that to the `acpx` child as **SIGKILL** — `exec.CommandContext`'s default cancel action. acpx is killed mid-write without a chance to flush its session state, so the next tick's resume cannot reliably pick up where it left off.

Two other child-process call sites in the same package (`runWorkspaceSetup` at `internal/agent/agent.go:246`, `ensureSession` at `internal/agent/agent.go:258`) use `exec.Command` with no context at all, so they ignore SIGTERM entirely and survive the parent's exit.

## Fix

### 1. `internal/agent/agent.go` — forward SIGTERM with a grace window

In `Run`, configure the `*exec.Cmd` so context-cancel sends SIGTERM (not SIGKILL) and gives acpx a bounded grace window before Go escalates:

```go
cmd := exec.CommandContext(ctx, bin, spec.args()...)
cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
cmd.WaitDelay = shutdownGrace
```

Add a package constant:

```go
// shutdownGrace bounds how long acpx has to flush its session and exit after
// SIGTERM before Go escalates to SIGKILL. Must stay comfortably under the
// worker Pod's terminationGracePeriodSeconds (Kubernetes default: 30s).
const shutdownGrace = 25 * time.Second
```

`exec.CommandContext` + `Cmd.WaitDelay` is the standard Go ≥1.20 pattern; no goroutine plumbing needed. `cmd.Run()` returns a non-nil error when the child exits non-zero (acpx will exit 143 / SIGTERM-shaped), which the worker process then surfaces as a Job failure — and the existing `JobDispatcher.Classify → deadlineAfterStart` path at `internal/k8s/dispatcher.go:435` already turns that into `StartFailure{Timeout: true, AgentStarted: true}`, so no caller change is needed.

### 2. Plumb context through the two pre-launch steps

- `runWorkspaceSetup(ctx, cloneDir)` — change signature to take `ctx`, use `exec.CommandContext`, same `Cancel`/`WaitDelay` pair. A SIGTERM that arrives mid-setup must not leave a runaway `bash agentloop-setup.bash`.
- `ensureSession(ctx, bin, spec)` — same change. Setting up the session is usually fast, but it still needs to be interruptible.

Update `Run` to pass `ctx` to both helpers.

### 3. Worker Pod template — make the grace explicit

`contrib/k8s/agentloop.yaml:131` (the `pod-spec.json` ConfigMap) does not set `terminationGracePeriodSeconds`, so it defaults to 30s. Add an explicit value (`30`) and a comment explaining the contract: the worker process forwards SIGTERM to acpx, gives it `shutdownGrace` (25s) to exit, then escalates to SIGKILL — all of which must complete before Kubernetes' own SIGKILL fires.

No change to `internal/k8s/dispatcher.go` (the dispatcher passes the template through verbatim, which is correct).

### 4. Tests — `internal/agent/agent_test.go`

Add two tests that drive a real child process (the package already shells out, so a real subprocess is the honest test):

- **TestRunForwardsSIGTERMOnContextCancel** — write a tiny shell script in a temp dir that acts as a fake `acpx`: it `trap`s SIGTERM, writes a marker file, and exits 0. Wire it into a `StartSpec` (overriding `Bin`), start `Run` in a goroutine, cancel the context, and assert: (a) `Run` returns within `shutdownGrace`, (b) the marker file exists (the child actually got SIGTERM, not SIGKILL), (c) the returned error is the expected non-nil signal error.
- **TestRunEscalatesToSIGKILLAfterGrace** — same harness, but the fake script ignores SIGTERM (`trap '' TERM`) and `sleep`s. Override `shutdownGrace` via a package-level test hook (e.g. swap a `var shutdownGrace = 25*time.Second` for a small value, or thread it through `StartSpec`). Assert `Run` returns within roughly the shortened grace + a fudge factor and that the child is no longer running.

Skip both on Windows (`runtime.GOOS == "windows"`) since SIGTERM semantics differ.

### 5. Doc touch-up

The package doc at `internal/agent/agent.go:1` already says "the worker process IS acpx's parent and exits when acpx exits". Add one sentence explaining the SIGTERM contract: on context cancel the worker forwards SIGTERM to acpx and waits up to `shutdownGrace` for it to exit cleanly so the session is flushed and the next tick's resume sees consistent state.

## Out of scope

- Changing how the loop runner classifies a mid-flight timeout — `internal/k8s/dispatcher.go:435` already produces `StartFailure{Timeout: true, AgentStarted: true}` and `internal/loop` already routes that through `handleTimeout` (see `TestRunMidFlightTimeoutResumesSession` at `internal/loop/loop_test.go:4333`). Clean shutdown just makes that path more reliable; it doesn't change the contract.
- The scheduler/daemon side. They already exit cleanly on SIGTERM via `signal.NotifyContext` in `main.go:40`. This issue is scoped to the worker (`agentloop run-issue`) and its acpx child.
