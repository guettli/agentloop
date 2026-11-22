package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/guettli/agentloop/internal/envsnap"
	"github.com/guettli/agentloop/internal/runstore"
)

// TestFetchRunInputs proves the grpc-backend worker reconstructs its inputs from
// the run store alone: the prompt lands as a local file acpx can open, and the
// acpx-config parses. It drives fetchRunInputs against the fs backend (the same
// RunStore contract the grpc client implements), so the round-trip is exercised
// without standing up a gRPC server.
func TestFetchRunInputs(t *testing.T) {
	var store runstore.FS
	// The logical run dir both sides key on. For the fs backend this is a real
	// directory; the leader stages prompt + acpx-config into it.
	runDir := filepath.Join(t.TempDir(), "demoloop", "issues", "7", "run-20260101T000000Z")
	if err := os.MkdirAll(runDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := store.PutPrompt(runDir, "hello prompt"); err != nil {
		t.Fatalf("PutPrompt: %v", err)
	}
	if _, err := store.PutConfig(runDir, []byte("agent: claude\n")); err != nil {
		t.Fatalf("PutConfig: %v", err)
	}

	dest := t.TempDir()
	promptPath, cfg, err := fetchRunInputs(store, runDir, dest)
	if err != nil {
		t.Fatalf("fetchRunInputs: %v", err)
	}

	// Prompt must be a local file under dest (not the run dir) with the bytes.
	if got := filepath.Dir(promptPath); got != dest {
		t.Fatalf("prompt written to %q, want under %q", promptPath, dest)
	}
	body, err := os.ReadFile(promptPath)
	if err != nil {
		t.Fatalf("read local prompt: %v", err)
	}
	if string(body) != "hello prompt" {
		t.Fatalf("prompt = %q, want %q", body, "hello prompt")
	}
	if cfg == nil {
		t.Fatal("acpx-config is nil")
	}
	if cfg.Agent != "claude" {
		t.Fatalf("agent = %q, want claude", cfg.Agent)
	}
}

// TestFetchRunInputsMissingPrompt surfaces a store miss as an error rather than
// silently running acpx with no prompt.
func TestFetchRunInputsMissingPrompt(t *testing.T) {
	var store runstore.FS
	runDir := t.TempDir() // exists but empty: no prompt staged
	if _, _, err := fetchRunInputs(store, runDir, t.TempDir()); err == nil {
		t.Fatal("want error for missing prompt, got nil")
	}
}

// TestSessionSnapshotRoundTrip proves the worker persists its acpx session
// after a run and restores it before the next, through the RunStore contract.
func TestSessionSnapshotRoundTrip(t *testing.T) {
	var store runstore.FS
	// The snapshot is keyed by session name, so a real run-dir shape is needed
	// for sessionSnapshotKeyDir to derive the sibling key.
	meta := filepath.Join(t.TempDir(), "loop", "issues", "1.meta")
	runDir := filepath.Join(meta, "run-20260101T000000Z")
	if err := os.MkdirAll(runDir, 0o755); err != nil {
		t.Fatal(err)
	}
	keyDir := sessionSnapshotKeyDir(runDir, "agentloop-r-issue-1-code")

	// A session tree as acpx would leave it, then save it (session-only: no
	// clone, so no code delta).
	src := t.TempDir()
	if err := os.MkdirAll(filepath.Join(src, "conv"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "conv", "state.json"), []byte(`{"turns":3}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := saveEnv(context.Background(), store, keyDir, src, "", ""); err != nil {
		t.Fatalf("saveEnv: %v", err)
	}

	// A cold worker restores it into an empty sessions dir.
	dest := filepath.Join(t.TempDir(), "sessions")
	if err := restoreEnv(context.Background(), store, keyDir, dest, "", ""); err != nil {
		t.Fatalf("restoreEnv: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(dest, "conv", "state.json"))
	if err != nil {
		t.Fatalf("restored state: %v", err)
	}
	if string(got) != `{"turns":3}` {
		t.Fatalf("restored = %q", got)
	}
}

// TestRestoreEnvNoSnapshot: the first run for a session has no snapshot and
// restore is a clean no-op, not an error.
func TestRestoreEnvNoSnapshot(t *testing.T) {
	var store runstore.FS
	meta := filepath.Join(t.TempDir(), "loop", "issues", "1.meta")
	keyDir := sessionSnapshotKeyDir(filepath.Join(meta, "run-x"), "s")
	if err := restoreEnv(context.Background(), store, keyDir, filepath.Join(t.TempDir(), "sessions"), "", ""); err != nil {
		t.Fatalf("restoreEnv with no snapshot: %v", err)
	}
}

// TestSnapshotKeyedBySessionAcrossRuns is the standing-bug (#1200 gap #3)
// regression: a snapshot saved under one run's dir must be found by a *later*
// run whose run-dir differs, because both key by the same acpx session name.
// Keyed by the per-run dir (the old behaviour) this lookup missed every time,
// so no grpc-mode resume ever reloaded state.
func TestSnapshotKeyedBySessionAcrossRuns(t *testing.T) {
	var store runstore.FS
	meta := filepath.Join(t.TempDir(), "loop", "issues", "7.meta")
	session := "agentloop-r-issue-7-code"

	killedRun := filepath.Join(meta, "run-20260101T100000Z")
	resumedRun := filepath.Join(meta, "run-20260101T110000Z") // different run dir
	for _, d := range []string{killedRun, resumedRun} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "conv.json"), []byte(`{"resume":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := saveEnv(context.Background(), store, sessionSnapshotKeyDir(killedRun, session), src, "", ""); err != nil {
		t.Fatalf("saveEnv (killed run): %v", err)
	}

	dest := filepath.Join(t.TempDir(), "sessions")
	if err := restoreEnv(context.Background(), store, sessionSnapshotKeyDir(resumedRun, session), dest, "", ""); err != nil {
		t.Fatalf("restoreEnv (resumed run): %v", err)
	}
	if _, err := os.Stat(filepath.Join(dest, "conv.json")); err != nil {
		t.Fatalf("resumed run did not find the killed run's snapshot: %v", err)
	}
}

// TestClaudeTranscriptResumesAcrossRuns is the C1 regression: the Claude
// transcript (~/.claude/projects/<cwd>/<id>.jsonl) a killed run wrote must
// reach the resumed run's fresh $HOME with the acpx record. Without it
// claude-agent-acp's session/resume answers "Resource not found" and acpx
// silently starts a new conversation on every resume.
func TestClaudeTranscriptResumesAcrossRuns(t *testing.T) {
	var store runstore.FS
	meta := filepath.Join(t.TempDir(), "loop", "issues", "8.meta")
	session := "agentloop-r-issue-8-code"
	killedRun := filepath.Join(meta, "run-20260101T100000Z")
	resumedRun := filepath.Join(meta, "run-20260101T110000Z")
	for _, d := range []string{killedRun, resumedRun} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	const jsonl = "-data-agentloop-r-issues-8/5422cc5f.jsonl"
	srcSess, srcTr := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(srcSess, "rec.json"), []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(srcTr, filepath.Dir(jsonl)), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcTr, jsonl), []byte(`{"type":"user"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := saveEnv(context.Background(), store, sessionSnapshotKeyDir(killedRun, session), srcSess, srcTr, ""); err != nil {
		t.Fatalf("saveEnv: %v", err)
	}
	home := t.TempDir()
	destSess := filepath.Join(home, ".acpx", "sessions")
	destTr := filepath.Join(home, ".claude", "projects")
	if err := restoreEnv(context.Background(), store, sessionSnapshotKeyDir(resumedRun, session), destSess, destTr, ""); err != nil {
		t.Fatalf("restoreEnv: %v", err)
	}
	if _, err := os.Stat(filepath.Join(destTr, jsonl)); err != nil {
		t.Fatalf("resumed run lacks the Claude transcript: %v", err)
	}
}

// claudeTranscriptsDir must match Claude Code's projects/<escaped cwd> layout,
// or the restored transcript lands where session/resume never looks. The
// expected names are the ones observed in production.
func TestClaudeTranscriptsDir(t *testing.T) {
	for cwd, want := range map[string]string{
		"/data/agentloop/sharedinbox/issues/1297": "-data-agentloop-sharedinbox-issues-1297",
		"/data/agentloop/my.repo_x/issues/3":      "-data-agentloop-my-repo-x-issues-3",
	} {
		if got := claudeTranscriptsDir("/h", cwd); got != filepath.Join("/h", ".claude", "projects", want) {
			t.Errorf("claudeTranscriptsDir(%q) = %q, want projects/%s", cwd, got, want)
		}
	}
}

// TestSnapshotKeyChangesWithSession is the generation guard (#1200): a session
// reset changes the session name (loop.sessionName's -gN suffix), so the key
// changes and the resumed run does NOT replay the previous generation's tree.
func TestSnapshotKeyChangesWithSession(t *testing.T) {
	meta := filepath.Join(t.TempDir(), "loop", "issues", "9.meta")
	run := filepath.Join(meta, "run-20260101T120000Z")
	gen0 := sessionSnapshotKeyDir(run, "agentloop-r-issue-9-code")
	gen1 := sessionSnapshotKeyDir(run, "agentloop-r-issue-9-code-g1")
	if gen0 == gen1 {
		t.Fatalf("session generation must change the snapshot key: both %q", gen0)
	}
}

// TestPrepareWorkerClone proves a grpc-mode worker reconstructs its clone from
// the forge: it clones the requested branch fresh, lands the tracked file,
// installs the credential helper for the agent's push, and points origin at the
// forge. A local bare repo stands in for the forge (git accepts a filesystem
// path as a URL; the helper is never invoked for a local clone).
func TestPrepareWorkerClone(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}
	ctx := context.Background()
	root := t.TempDir()
	bare := filepath.Join(root, "forge.git")
	git(t, "", "init", "--bare", "-b", "main", bare)

	// Seed the forge with one commit on main.
	work := filepath.Join(root, "work")
	git(t, "", "clone", bare, work)
	git(t, work, "config", "user.email", "t@example.com")
	git(t, work, "config", "user.name", "tester")
	if err := os.WriteFile(filepath.Join(work, "README.md"), []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, work, "add", ".")
	git(t, work, "commit", "-m", "init")
	git(t, work, "push", "origin", "main")

	dest := filepath.Join(root, "clone")
	if err := prepareWorkerClone(ctx, bare, "main", dest, "!/bin/true"); err != nil {
		t.Fatalf("prepareWorkerClone: %v", err)
	}

	// The tracked file is present.
	if body, err := os.ReadFile(filepath.Join(dest, "README.md")); err != nil || string(body) != "hi" {
		t.Fatalf("README.md = %q, err %v; want %q", body, err, "hi")
	}
	// The credential helper is installed for the agent's push.
	if got := gitOut(t, dest, "config", "--get", "credential.helper"); got != "!/bin/true" {
		t.Fatalf("credential.helper = %q, want %q", got, "!/bin/true")
	}
	// origin points at the forge, not any local cache.
	if got := gitOut(t, dest, "remote", "get-url", "origin"); got != bare {
		t.Fatalf("origin = %q, want %q", got, bare)
	}
}

// TestRestoreEnvConflictLeavesCleanTree is the #1320 regression: a code-delta
// replay that conflicts with base-branch drift must surface *envsnap.ConflictError
// with the clone rolled back to a clean base and the session restored — the
// caller (RunE) then resumes session-only instead of discarding the whole run.
func TestRestoreEnvConflictLeavesCleanTree(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}
	ctx := context.Background()
	root := t.TempDir()
	origin := filepath.Join(root, "origin.git")
	git(t, "", "init", "--bare", "--initial-branch=main", origin)

	// Seed main with one commit, then a working clone that tracks origin/main.
	seed := filepath.Join(root, "seed")
	git(t, "", "clone", origin, seed)
	git(t, seed, "config", "user.email", "t@example.com")
	git(t, seed, "config", "user.name", "tester")
	if err := os.WriteFile(filepath.Join(seed, "base.txt"), []byte("base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, seed, "add", "-A")
	git(t, seed, "commit", "-m", "base")
	git(t, seed, "push", "origin", "HEAD:main")

	clone := filepath.Join(root, "clone")
	git(t, "", "clone", "--branch", "main", origin, clone)
	// The agent edits base.txt; snapshot the environment (session + code delta).
	if err := os.WriteFile(filepath.Join(clone, "base.txt"), []byte("agent version\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "conv.json"), []byte(`{"resume":true}`), 0o600); err != nil {
		t.Fatal(err)
	}

	var store runstore.FS
	meta := filepath.Join(t.TempDir(), "loop", "issues", "1320.meta")
	keyDir := sessionSnapshotKeyDir(filepath.Join(meta, "run-20260101T000000Z"), "agentloop-r-issue-1320-code")
	if err := saveEnv(ctx, store, keyDir, src, "", clone); err != nil {
		t.Fatalf("saveEnv: %v", err)
	}

	// Meanwhile a conflicting change lands on main.
	other := filepath.Join(root, "other")
	git(t, "", "clone", "--branch", "main", origin, other)
	git(t, other, "config", "user.email", "t@example.com")
	git(t, other, "config", "user.name", "tester")
	if err := os.WriteFile(filepath.Join(other, "base.txt"), []byte("base version\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, other, "add", "-A")
	git(t, other, "commit", "-m", "drift")
	git(t, other, "push", "origin", "HEAD:main")

	// A fresh worker clone at the advanced tip resumes: the code delta conflicts.
	fresh := filepath.Join(root, "fresh")
	git(t, "", "clone", "--branch", "main", origin, fresh)
	dest := filepath.Join(t.TempDir(), "sessions")

	err := restoreEnv(ctx, store, keyDir, dest, "", fresh)
	var conflict *envsnap.ConflictError
	if !errors.As(err, &conflict) {
		t.Fatalf("expected *envsnap.ConflictError, got %v", err)
	}
	if got := gitOut(t, fresh, "status", "--porcelain"); got != "" {
		t.Fatalf("clone not clean after conflict rollback: %q", got)
	}
	if body, err := os.ReadFile(filepath.Join(fresh, "base.txt")); err != nil || string(body) != "base version\n" {
		t.Fatalf("clone not rolled back to base: base.txt=%q err=%v", body, err)
	}
	if _, err := os.Stat(filepath.Join(dest, "conv.json")); err != nil {
		t.Fatalf("session not restored on conflict: %v", err)
	}
}

func git(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
}

func gitOut(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("git %s: %v", strings.Join(args, " "), err)
	}
	return strings.TrimSpace(string(out))
}
