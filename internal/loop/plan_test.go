package loop

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/guettli/agentloop/internal/meta"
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

// TestRecordCodePR verifies the code-pr-* meta keys are persisted so the
// Web UI can link to the work product (issue #135). Re-running with the
// same values is a no-op; the keys must reflect any later update.
func TestRecordCodePR(t *testing.T) {
	st := meta.New(t.TempDir())

	if err := recordCodePR(st, 222, "https://example.com/x/y/pull/222"); err != nil {
		t.Fatalf("recordCodePR: %v", err)
	}
	if got, ok, _ := st.Get(codePRNumberKey); !ok || got != "222" {
		t.Errorf("codePRNumberKey = %q ok=%v, want %q true", got, ok, "222")
	}
	if got, ok, _ := st.Get(codePRURLKey); !ok || got != "https://example.com/x/y/pull/222" {
		t.Errorf("codePRURLKey = %q ok=%v, want URL true", got, ok)
	}

	// Number=0 is a no-op (no PR discovered yet).
	if err := recordCodePR(meta.New(t.TempDir()), 0, "ignored"); err != nil {
		t.Fatalf("recordCodePR with number=0: %v", err)
	}

	// Updating an existing record overwrites both keys.
	if err := recordCodePR(st, 333, "https://example.com/x/y/pull/333"); err != nil {
		t.Fatalf("recordCodePR overwrite: %v", err)
	}
	if got, _, _ := st.Get(codePRNumberKey); got != "333" {
		t.Errorf("codePRNumberKey after update = %q, want %q", got, "333")
	}
	if got, _, _ := st.Get(codePRURLKey); got != "https://example.com/x/y/pull/333" {
		t.Errorf("codePRURLKey after update = %q, want updated URL", got)
	}
}
