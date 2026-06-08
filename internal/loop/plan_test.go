package loop

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// TestWritePlanCommitBypassesPreCommitHooks guards the plan flow against the
// target project's pre-commit hooks. The clone agentloop reuses has the
// project's hooks installed (ActivatePreCommit) so the agent's *code* commits
// run real checks; the plan commit, which only writes the review-only
// ISSUE-N.md artifact, must NOT run them — otherwise a failing project hook
// (e.g. a Dagger lint that can't start in the pod) blocks every plan.
func TestWritePlanCommitBypassesPreCommitHooks(t *testing.T) {
	origin := initOrigin(t)

	dir := filepath.Join(t.TempDir(), "clone")
	runGit(t, "", "clone", origin, dir)

	// A pre-commit hook that always fails — stands in for the project's
	// Dagger-based dart-check that can't run in the deployed pod.
	hook := filepath.Join(dir, ".git", "hooks", "pre-commit")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	err := writePlanCommit(context.Background(), dir,
		planBranchName(1), "main", planFilePath(1), "the plan\n", "plan: #1")
	if err != nil {
		t.Fatalf("writePlanCommit with failing pre-commit hook: %v", err)
	}

	// The plan branch must have been pushed to origin with the plan file.
	if got := gitShow(t, origin, planBranchName(1), planFilePath(1)); got != "the plan\n" {
		t.Fatalf("plan file content = %q, want %q", got, "the plan\n")
	}
}
