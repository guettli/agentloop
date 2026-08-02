package main

import (
	"os"
	"path/filepath"
	"testing"
)

// TestMain isolates git's global and system config for the whole package so no
// test can mutate the developer's real ~/.gitconfig. runLoopForRepo's first
// action is ensureGlobalHelperOnce, which installs a credential helper pinned
// to os.Executable() — under `go test` that is the throwaway test binary in a
// temp dir. A URL-scoped helper outranks the generic one, so once the test
// process exits that dangling helper shadows the working one and every
// github.com push on the machine fails (issue #978). Point GIT_CONFIG_GLOBAL at
// a throwaway file and GIT_CONFIG_SYSTEM at /dev/null, matching the gitcred
// package's own tests, so any test reaching that path is covered without having
// to remember.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "agentloop-gitconfig")
	if err != nil {
		panic("TestMain: create temp git config dir: " + err.Error())
	}
	if err := os.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(dir, "gitconfig")); err != nil {
		panic("TestMain: set GIT_CONFIG_GLOBAL: " + err.Error())
	}
	if err := os.Setenv("GIT_CONFIG_SYSTEM", os.DevNull); err != nil {
		panic("TestMain: set GIT_CONFIG_SYSTEM: " + err.Error())
	}

	code := m.Run()

	_ = os.RemoveAll(dir)
	os.Exit(code)
}
