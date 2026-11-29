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

// preCommitConfigFiles are the hook configs ActivatePreCommit looks for at the
// repo root. prek reads both; pre-commit only reads .pre-commit-config.yaml
// (see https://prek.j178.dev/configuration/ and
// https://pre-commit.com/#2-add-a-pre-commit-configuration).
var preCommitConfigFiles = []string{"prek.toml", ".pre-commit-config.yaml"}

// prekOnlyConfigFile is the config that only prek understands.
const prekOnlyConfigFile = "prek.toml"

// miseConfigFiles are the repo-local mise configs that ActivatePreCommit
// trusts, so hooks that run tools via `mise exec` work in the clone.
var miseConfigFiles = []string{"mise.toml", ".mise.toml"}

// hookRunners lists the accepted git-hook installers in preference order. prek
// (a prebuilt, Python-free reimplementation) is preferred; pre-commit is the
// fallback. Both spell the subcommand `install` identically and write the same
// dir/.git/hooks/pre-commit hook, so ActivatePreCommit works with whichever the
// worker image ships. This mirrors scripts/ensure-env.sh, which provisions prek
// via mise but falls back to pre-commit.
var hookRunners = []string{"prek", "pre-commit"}

// ActivatePreCommit installs pre-commit git hooks in dir when dir contains a
// prek.toml or .pre-commit-config.yaml. It is a no-op when there is no config,
// so the caller can invoke it unconditionally after Ensure.
//
// The hooks live under dir/.git/hooks and apply to commits the agent makes in
// the clone, so the agent runs the same checks a developer would see locally.
//
// When mise is on PATH and the repo has a mise config, that config is trusted
// first: hooks often run pinned tools via `mise exec`, which refuses untrusted
// configs. This adds no new trust: the hooks themselves already run repo code.
func ActivatePreCommit(ctx context.Context, dir string) error {
	config, err := findFile(dir, preCommitConfigFiles)
	if err != nil || config == "" {
		return err
	}
	bin, err := lookupHookRunner()
	if err != nil {
		return err
	}
	if config == prekOnlyConfigFile && filepath.Base(bin) != "prek" {
		return fmt.Errorf("%s needs prek, but only %s is on PATH", prekOnlyConfigFile, bin)
	}
	if err := trustMiseConfig(ctx, dir); err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, bin, "install")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("%s install: %w\n%s", bin, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// findFile returns the first of names that exists in dir, or "" if none does.
func findFile(dir string, names []string) (string, error) {
	for _, name := range names {
		_, err := os.Stat(filepath.Join(dir, name))
		if err == nil {
			return name, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
	}
	return "", nil
}

// trustMiseConfig runs `mise trust` on the repo's mise config. It is a no-op
// when mise is not on PATH or the repo has no mise config.
func trustMiseConfig(ctx context.Context, dir string) error {
	mise, err := exec.LookPath("mise")
	if err != nil {
		return nil
	}
	config, err := findFile(dir, miseConfigFiles)
	if err != nil || config == "" {
		return err
	}
	cmd := exec.CommandContext(ctx, mise, "trust", "--quiet", filepath.Join(dir, config))
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("mise trust: %w\n%s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// lookupHookRunner resolves the first hook installer from hookRunners that is on
// PATH, returning its resolved path. When none resolve it returns an error
// naming every candidate — both being absent is a genuinely broken worker image
// (the shipped image installs both prek and pre-commit; see docker/Dockerfile).
func lookupHookRunner() (string, error) {
	for _, name := range hookRunners {
		if path, err := exec.LookPath(name); err == nil {
			return path, nil
		}
	}
	return "", fmt.Errorf("no hook runner on PATH (looked for %s)", strings.Join(hookRunners, ", "))
}
