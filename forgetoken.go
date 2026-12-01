package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/guettli/agentloop/internal/runstore"
)

// leaderForgeHost is the only host the leader mints tokens for (a GitHub App).
const leaderForgeHost = "github.com"

// leaderTokenFor is git-credential's token lookup on a worker whose forge
// token comes from the leader (#1623): github.com gets a fresh per-repo token,
// any other host none.
func leaderTokenFor(ctx context.Context) func(host string) (string, error) {
	return func(host string) (string, error) {
		if !strings.EqualFold(host, leaderForgeHost) {
			return "", nil
		}
		return runstore.FetchForgeToken(ctx)
	}
}

// newForgeTokenCmd prints this worker's forge token from the leader. The gh
// wrapper (installGHWrapper) calls it once per gh invocation.
func newForgeTokenCmd() *cobra.Command {
	return &cobra.Command{
		Use:           "forge-token",
		Short:         "Print this worker's forge token from the leader (used by the gh wrapper)",
		Hidden:        true,
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if !runstore.ForgeTokenFromLeader() {
				return fmt.Errorf("%s is not set: this worker uses its own forge token", runstore.ForgeTokenFromLeaderEnv)
			}
			t, err := runstore.FetchForgeToken(cmd.Context())
			if err != nil {
				return err
			}
			_, err = fmt.Fprintln(cmd.OutOrStdout(), t)
			return err
		},
	}
}

// ghWrapperDirName is the directory installGHWrapper puts first on PATH.
const ghWrapperDirName = "agentloop-gh-wrapper"

// installGHWrapper puts a `gh` first on PATH that fetches a fresh forge token
// from the leader for every call and then runs the real gh (#1623). The agent
// keeps calling plain `gh`; no long-lived token sits in its environment.
// tmpDir is where the wrapper directory goes, agentloopBin the absolute path
// of this binary.
func installGHWrapper(tmpDir, agentloopBin string) error {
	realGH, err := exec.LookPath("gh")
	if err != nil {
		return fmt.Errorf("gh wrapper: %w", err)
	}
	realGH, err = filepath.Abs(realGH)
	if err != nil {
		return err
	}
	dir := filepath.Join(tmpDir, ghWrapperDirName)
	if filepath.Dir(realGH) == dir {
		return nil // already installed (a resumed run in the same Pod)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	script := fmt.Sprintf("#!/bin/sh\n"+
		"# Installed by agentloop run-issue (#1623): a fresh per-repo token per call.\n"+
		"GH_TOKEN=\"$(%s forge-token)\" || exit 1\n"+
		"export GH_TOKEN\n"+
		"exec %s \"$@\"\n", shellQuote(agentloopBin), shellQuote(realGH))
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(script), 0o755); err != nil {
		return err
	}
	return os.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// useLeaderForgeToken prepares a worker whose forge token comes from the
// leader: it checks a token can be fetched now (fail at preflight, not at the
// first push), installs the gh wrapper and drops any forge token from the
// environment the agent inherits.
func useLeaderForgeToken() error {
	if _, err := runstore.FetchForgeToken(context.Background()); err != nil {
		return err
	}
	self, err := os.Executable()
	if err != nil {
		return fmt.Errorf("gh wrapper: %w", err)
	}
	if err := installGHWrapper(os.TempDir(), self); err != nil {
		return err
	}
	for _, name := range []string{"GITHUB_TOKEN", "GH_TOKEN"} {
		if err := os.Unsetenv(name); err != nil {
			return err
		}
	}
	return nil
}

// shellQuote single-quotes s for sh.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
