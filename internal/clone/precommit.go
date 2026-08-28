package clone

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// preCommitConfigFile is the standard name both prek and pre-commit look for
// at the repo root (prek is a drop-in reimplementation that reads the same
// .pre-commit-config.yaml — see https://pre-commit.com/#2-add-a-pre-commit-configuration).
const preCommitConfigFile = ".pre-commit-config.yaml"

// hookRunners lists the accepted git-hook installers in preference order. prek
// (a prebuilt, Python-free reimplementation) is preferred; pre-commit is the
// fallback. Both spell the subcommand `install` identically and write the same
// dir/.git/hooks/pre-commit hook, so ActivatePreCommit works with whichever the
// worker image ships. This mirrors scripts/ensure-env.sh, which provisions prek
// via mise but falls back to pre-commit.
var hookRunners = []string{"prek", "pre-commit"}

// ActivatePreCommit installs pre-commit git hooks in dir when dir contains a
// .pre-commit-config.yaml. It is a no-op when the config is missing, so the
// caller can invoke it unconditionally after Ensure.
//
// The hooks live under dir/.git/hooks and apply to commits the agent makes in
// the clone, so the agent runs the same checks a developer would see locally.
func ActivatePreCommit(ctx context.Context, dir string) error {
	if _, err := os.Stat(filepath.Join(dir, preCommitConfigFile)); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	bin, err := lookupHookRunner()
	if err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, bin, "install")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("%s install: %w\n%s", bin, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// lookupHookRunner resolves the first hook installer from hookRunners that is on
// PATH, returning its resolved path. When none resolve it returns an error
// naming every candidate — both being absent is a genuinely broken worker image
// (mise provisions prek for every clone via ensure-env.sh).
func lookupHookRunner() (string, error) {
	for _, name := range hookRunners {
		if path, err := exec.LookPath(name); err == nil {
			return path, nil
		}
	}
	return "", fmt.Errorf("no hook runner on PATH (looked for %s)", strings.Join(hookRunners, ", "))
}
