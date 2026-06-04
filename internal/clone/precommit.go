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

// preCommitConfigFile is the standard name pre-commit looks for at the repo
// root (see https://pre-commit.com/#2-add-a-pre-commit-configuration).
const preCommitConfigFile = ".pre-commit-config.yaml"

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
	cmd := exec.CommandContext(ctx, "pre-commit", "install")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("pre-commit install: %w\n%s", err, strings.TrimSpace(string(out)))
	}
	return nil
}
