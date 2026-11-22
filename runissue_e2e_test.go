package main

import (
	"context"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/guettli/agentloop/internal/agent"
	"github.com/guettli/agentloop/internal/runstore"
)

// The env-snapshot resume feature (issue #1200) is exercised end-to-end here by
// driving the real `run-issue` worker against a real grpc RunStore server, with
// a stub `acpx` standing in for the agent. Two paths are covered:
//
//   - TestWindDownSnapshotResumeE2E — the proactive wind-down: the worker's own
//     soft-deadline timer cuts the run short at (budget - windDown).
//   - TestDrainSnapshotResumeE2E — the reactive path: the worker's context is
//     cancelled (as a Kubernetes SIGTERM on node drain / eviction / delete would)
//     before any wind-down timer fires.
//
// Both must snapshot the environment (acpx session + working-tree delta) and let
// a later run — fresh clone, empty $HOME, same session — resume it.

const e2eSession = "agentloop-myloop-issue-42-code"

// TestWindDownSnapshotResumeE2E covers the proactive timeout path: the run is
// cut short by the worker's own wind-down timer, which also stamps
// errorKind:"timeout" on the output stream.
func TestWindDownSnapshotResumeE2E(t *testing.T) {
	env := setupE2E(t)

	metaDir := filepath.Join(t.TempDir(), "myloop", "issues", "42.meta")
	run1Dir := filepath.Join(metaDir, "run-r1")
	run2Dir := filepath.Join(metaDir, "run-r2")
	// Budget just over the fixed 90s wind-down, so the soft deadline fires a few
	// seconds in rather than after 30 minutes.
	env.stage(t, run1Dir, "agent: stub\ntimeout: 95\n")
	env.stage(t, run2Dir, "agent: stub\ntimeout: 95\n")

	// ---- Run #1: wound down by the timer ----
	home1 := t.TempDir()
	clone1 := filepath.Join(t.TempDir(), "clone1")
	t.Setenv("HOME", home1)

	start := time.Now()
	err := env.run(t, context.Background(), clone1, run1Dir)
	if err == nil {
		t.Fatalf("run #1 expected a cut-short (non-nil) error, got nil")
	}
	if elapsed := time.Since(start); elapsed > 60*time.Second {
		t.Fatalf("run #1 took %s — wind-down did not fire", elapsed)
	}

	// The wind-down stamps the timeout marker so the leader routes it to the
	// resume budget (Part E).
	out, err := runstore.FS{}.GetOutput(env.leader.dir(t, run1Dir))
	if err != nil {
		t.Fatalf("GetOutput run1: %v", err)
	}
	if res := agent.ParseResult(out); res.ErrorKind != agent.TimeoutErrorKind {
		t.Fatalf("run #1 ErrorKind = %q, want %q\noutput:\n%s", res.ErrorKind, agent.TimeoutErrorKind, out)
	}
	env.assertSnapshotExists(t, run1Dir)

	// ---- Run #2: resume from a clean slate ----
	env.assertResumeSucceeds(t, run2Dir)
}

// TestDrainSnapshotResumeE2E covers the reactive path: the worker's context is
// cancelled mid-run (as a node-drain / eviction / pod-delete SIGTERM would),
// before any wind-down timer fires. The environment must still be snapshotted
// and resumable — even though the run is NOT marked as a timeout.
func TestDrainSnapshotResumeE2E(t *testing.T) {
	env := setupE2E(t)

	metaDir := filepath.Join(t.TempDir(), "myloop", "issues", "42.meta")
	run1Dir := filepath.Join(metaDir, "run-r1")
	run2Dir := filepath.Join(metaDir, "run-r2")
	// A large budget so the wind-down timer (budget - 90s) is never reached; the
	// cancellation below is the sole trigger, isolating the reactive path.
	env.stage(t, run1Dir, "agent: stub\ntimeout: 600\n")
	env.stage(t, run2Dir, "agent: stub\ntimeout: 600\n")

	home1 := t.TempDir()
	clone1 := filepath.Join(t.TempDir(), "clone1")
	t.Setenv("HOME", home1)

	// Cancel the run's context once the stub is actually running (it drops
	// feature.txt into the clone as its first act), so the cancel lands during
	// the agent run — after clone/preflight — the way a mid-run drain SIGTERM
	// would. This deterministically precedes the far-off wind-down timer.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		marker := filepath.Join(clone1, "feature.txt")
		for {
			if _, err := os.Stat(marker); err == nil {
				cancel()
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(50 * time.Millisecond):
			}
		}
	}()

	err := env.run(t, ctx, clone1, run1Dir)
	if err == nil {
		t.Fatalf("run #1 (drain) expected a non-nil error, got nil")
	}

	// The reactive path does NOT stamp the timeout marker — the leader routes it
	// through its normal crash/restart path, which still resumes the session.
	out, err := runstore.FS{}.GetOutput(env.leader.dir(t, run1Dir))
	if err != nil {
		t.Fatalf("GetOutput run1: %v", err)
	}
	if res := agent.ParseResult(out); res.ErrorKind == agent.TimeoutErrorKind {
		t.Fatalf("drain run must not be marked a timeout; output:\n%s", out)
	}
	env.assertSnapshotExists(t, run1Dir)

	// The whole point: work is preserved and resumable on drain too.
	env.assertResumeSucceeds(t, run2Dir)
}

// --- shared harness ---

type e2eEnv struct {
	leader  e2eLeader
	forge   string
	session string
}

// e2eLeader stages inputs and reads results the way the leader does: through
// the fs backend, directly in the RunStore's base directory, not over gRPC
// (the RunStore serves only workers, #1540). runDir maps onto base exactly as
// the gRPC server maps the RunRef the worker's client derives from it.
type e2eLeader struct{ base string }

func (l e2eLeader) dir(t *testing.T, runDir string) string {
	t.Helper()
	ref, err := runstore.ParseRunDir(runDir)
	if err != nil {
		t.Fatalf("parse run dir %s: %v", runDir, err)
	}
	dir := filepath.Join(l.base, ref.Path())
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

func setupE2E(t *testing.T) *e2eEnv {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git required")
	}
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash required for the stub acpx")
	}

	// Bypass the basic-tool preflight (the CI-contract tools aren't all present
	// in a unit-test sandbox); git is checked separately and is present.
	prevTools := requiredBasicToolsFn
	requiredBasicToolsFn = func() []string { return nil }
	t.Cleanup(func() { requiredBasicToolsFn = prevTools })

	// run-issue calls agent.SetStore, mutating a package global. Restore the
	// default fs backend afterwards so later tests in this package don't inherit
	// this test's (soon-closed) grpc client.
	t.Cleanup(func() { agent.SetStore(runstore.FS{}) })

	stubDir := writeStubAcpx(t)
	t.Setenv("PATH", stubDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	base := t.TempDir()
	credHome := t.TempDir()
	const token = "e2e-token"
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	go func() {
		_ = runstore.Serve(lis, base, credHome, runstore.WithPodAuthenticator(
			func(_ context.Context, got string) (runstore.PodCaller, error) {
				if got != token {
					return runstore.PodCaller{}, errors.New("unknown token")
				}
				return runstore.PodCaller{Pod: "e2e", Loop: "myloop", Issue: 42}, nil
			}))
	}()
	t.Cleanup(func() { _ = lis.Close() })
	endpoint := lis.Addr().String()
	t.Setenv("RUNSTORE_ENDPOINT", endpoint)
	// The worker reads its Pod-bound token from a file, as a dispatched
	// worker does (RUNSTORE_TOKEN_FILE, #1540); a fake authenticator stands in
	// for the TokenReview.
	tokenPath := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenPath, []byte(token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("RUNSTORE_TOKEN_FILE", tokenPath)

	return &e2eEnv{leader: e2eLeader{base: base}, forge: makeBareForge(t), session: e2eSession}
}

// stage writes the prompt + acpx-config the worker fetches for a run.
func (e *e2eEnv) stage(t *testing.T, runDir, cfgYAML string) {
	t.Helper()
	if _, err := (runstore.FS{}).PutPrompt(e.leader.dir(t, runDir), "do the task"); err != nil {
		t.Fatalf("PutPrompt %s: %v", runDir, err)
	}
	if _, err := (runstore.FS{}).PutConfig(e.leader.dir(t, runDir), []byte(cfgYAML)); err != nil {
		t.Fatalf("PutConfig %s: %v", runDir, err)
	}
}

// run invokes the real run-issue command in grpc mode for one run.
func (e *e2eEnv) run(t *testing.T, ctx context.Context, cloneDir, runDir string) error {
	t.Helper()
	cmd := newRunIssueCmd()
	cmd.SetArgs([]string{
		"--issue", "42",
		"--session", e.session,
		"--clone-dir", cloneDir,
		"--prompt", filepath.Join(runDir, "prompt.md"), // required flag; worker refetches
		"--output", filepath.Join(runDir, agent.OutputFile),
		"--stderr", filepath.Join(runDir, agent.StderrFile),
		"--repo-url", e.forge,
		"--head-branch", "main",
		"--git-credential-helper", "!/bin/true",
	})
	return cmd.ExecuteContext(ctx)
}

func (e *e2eEnv) assertSnapshotExists(t *testing.T, run1Dir string) {
	t.Helper()
	keyDir := sessionSnapshotKeyDir(run1Dir, e.session)
	rc, err := runstore.FS{}.GetSessionSnapshot(e.leader.dir(t, keyDir))
	if err != nil {
		t.Fatalf("no env snapshot under session key %s: %v", keyDir, err)
	}
	_ = rc.Close()
}

// assertResumeSucceeds runs a fresh worker (new clone, empty HOME, new run dir,
// same session) and asserts the environment was restored and the run finished.
func (e *e2eEnv) assertResumeSucceeds(t *testing.T, run2Dir string) {
	t.Helper()
	home2 := t.TempDir()
	clone2 := filepath.Join(t.TempDir(), "clone2")
	t.Setenv("HOME", home2)

	if err := e.run(t, context.Background(), clone2, run2Dir); err != nil {
		t.Fatalf("resume run failed: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(clone2, "feature.txt")); err != nil || string(b) != "resumed-work\n" {
		t.Fatalf("code delta not replayed onto the fresh clone: %q err=%v", b, err)
	}
	if _, err := os.Stat(filepath.Join(home2, ".acpx", "sessions", "mysess", "state.json")); err != nil {
		t.Fatalf("acpx session not restored into the resumed run's HOME: %v", err)
	}
	out, err := runstore.FS{}.GetOutput(e.leader.dir(t, run2Dir))
	if err != nil {
		t.Fatalf("GetOutput resume: %v", err)
	}
	if res := agent.ParseResult(out); !res.Success {
		t.Fatalf("resumed run did not succeed; output:\n%s", out)
	}
}

// writeStubAcpx writes a stand-in `acpx`. On the first run it records session
// state, leaves uncommitted work, then blocks until it is signalled; on a resume
// (its restored environment is present) it finishes with a successful result.
func writeStubAcpx(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	script := `#!/usr/bin/env bash
set -u
# The session-ensure pre-step is a no-op for the stub.
for a in "$@"; do
  if [ "$a" = "ensure" ]; then exit 0; fi
done

sessfile="$HOME/.acpx/sessions/mysess/state.json"
if [ -f "$sessfile" ] && [ -f "feature.txt" ]; then
  # Resume: the restored environment is present -> finish successfully.
  printf '%s\n' '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"resumed and finished"}}}}'
  printf '%s\n' '{"jsonrpc":"2.0","id":1,"result":{"stopReason":"end_turn"}}'
  exit 0
fi

# First run: record session state, leave uncommitted work, then wait to be
# cut short (SIGTERM from the wind-down timer or a drain).
mkdir -p "$HOME/.acpx/sessions/mysess"
printf '{"turns":1}' > "$HOME/.acpx/sessions/mysess/state.json"
printf 'resumed-work\n' > feature.txt
printf '%s\n' '{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"s","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"working"}}}}'
# Close stdio so the worker's output reader sees EOF the moment we're signalled,
# instead of waiting out its 25s shutdown grace on a lingering child (real acpx
# exits promptly on SIGTERM too).
exec 1>&- 2>&-
trap 'kill "$sp" 2>/dev/null; exit 0' TERM INT
sleep 60 &
sp=$!
wait "$sp"
exit 0
`
	path := filepath.Join(dir, "acpx")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatalf("write stub acpx: %v", err)
	}
	return dir
}

// makeBareForge builds a bare repo with one commit on main and returns its path,
// so the worker's prepareWorkerClone clones it fresh (origin/main tracked).
func makeBareForge(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	forge := filepath.Join(root, "forge.git")
	runGit(t, root, "init", "--bare", "--initial-branch=main", "forge.git")
	seed := filepath.Join(root, "seed")
	runGit(t, root, "clone", forge, "seed")
	if err := os.WriteFile(filepath.Join(seed, "base.txt"), []byte("base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, seed, "add", "-A")
	runGit(t, seed, "commit", "-m", "base")
	runGit(t, seed, "push", "origin", "HEAD:main")
	return forge
}

func runGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.CommandContext(context.Background(), "git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t",
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}
