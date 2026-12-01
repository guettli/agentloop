package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/spf13/cobra"

	"github.com/guettli/agentloop/internal/auth"
	"github.com/guettli/agentloop/internal/gitcred"
	"github.com/guettli/agentloop/internal/runstore"
)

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

// leaderForgeToken is what run-issue sets up on a worker whose forge token
// comes from the leader (#1623).
type leaderForgeToken struct {
	// token is one fresh token, only for the setup script's own env.
	token string
	// wrapperDir holds the gh wrapper and is first on PATH.
	wrapperDir string
}

// useLeaderForgeToken prepares such a worker. It refuses to run when a forge
// token is still in the environment: the operator left the shared token in
// the Job template or a Secret, and the agent would see it (unsetting it here
// would not help: /proc/<pid>/environ of this process keeps it). It then
// fetches a token now, so a broken setup fails at preflight and not at the
// first push, and installs the gh wrapper.
func useLeaderForgeToken() (leaderForgeToken, error) {
	if left := forgeTokenEnvSet(os.Environ()); len(left) > 0 {
		return leaderForgeToken{}, fmt.Errorf("the forge token comes from the leader (%s=1), but %s is still set; "+
			"remove it from the worker Job template and the agentloop-*-env Secrets",
			runstore.ForgeTokenFromLeaderEnv, strings.Join(left, ", "))
	}
	token, err := runstore.FetchForgeToken(context.Background())
	if err != nil {
		return leaderForgeToken{}, err
	}
	self, err := os.Executable()
	if err != nil {
		return leaderForgeToken{}, fmt.Errorf("gh wrapper: %w", err)
	}
	dir, err := installGHWrapper(os.TempDir(), self)
	if err != nil {
		return leaderForgeToken{}, err
	}
	return leaderForgeToken{token: token, wrapperDir: dir}, nil
}

// forgeTokenEnvSet returns the sorted names of non-empty variables in env
// that would give a github.com token (GITHUB_TOKEN, GH_TOKEN, FORGE_TOKEN).
// Tokens for other forges may stay: loops on those forges still need them in
// the shared template.
func forgeTokenEnvSet(env []string) []string {
	github := auth.TokenEnvNamesFor(gitcred.LeaderForgeHost)
	var names []string
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		if v != "" && slices.Contains(github, k) {
			names = append(names, k)
		}
	}
	sort.Strings(names)
	return names
}

// checkNoForgeTokenEnv fails when env (an acpx-config Env overlay) would hand
// the agent a github.com token anyway.
func checkNoForgeTokenEnv(env map[string]string) error {
	kv := make([]string, 0, len(env))
	for k, v := range env {
		kv = append(kv, k+"="+v)
	}
	if left := forgeTokenEnvSet(kv); len(left) > 0 {
		return fmt.Errorf("the forge token comes from the leader (%s=1), but the acpx-config env sets %s; remove it",
			runstore.ForgeTokenFromLeaderEnv, strings.Join(left, ", "))
	}
	return nil
}

// setupEnv is the env for a setup script (ensure-env.sh): the token under the
// names mise and gh read, so their GitHub calls are not rate limited as
// anonymous. It goes only to that script, never to the agent.
func (l leaderForgeToken) setupEnv() []string {
	if l.token == "" {
		return nil
	}
	return []string{"GITHUB_TOKEN=" + l.token, "MISE_GITHUB_TOKEN=" + l.token}
}

// agentPath returns path with the gh wrapper first, for an acpx-config that
// sets PATH itself (which would otherwise drop the wrapper).
func (l leaderForgeToken) agentPath(path string) string {
	if l.wrapperDir == "" {
		return path
	}
	return l.wrapperDir + string(os.PathListSeparator) + path
}

// installGHWrapper puts a `gh` first on PATH that fetches a fresh forge token
// from the leader for every call and then runs the real gh (#1623). The agent
// keeps calling plain `gh`; no long-lived token sits in its environment. It
// returns the wrapper's directory.
func installGHWrapper(tmpDir, agentloopBin string) (string, error) {
	realGH, err := exec.LookPath("gh")
	if err != nil {
		return "", fmt.Errorf("gh wrapper: %w", err)
	}
	realGH, err = filepath.Abs(realGH)
	if err != nil {
		return "", err
	}
	if filepath.Base(filepath.Dir(realGH)) == ghWrapperDirPrefix+"current" {
		return filepath.Dir(realGH), nil // already installed in this process
	}
	parent, err := os.MkdirTemp(tmpDir, ghWrapperDirPrefix)
	if err != nil {
		return "", err
	}
	dir := filepath.Join(parent, ghWrapperDirPrefix+"current")
	if err := os.Mkdir(dir, 0o755); err != nil {
		return "", err
	}
	// set +x: an inherited xtrace (SHELLOPTS) must not print the token.
	script := fmt.Sprintf("#!/bin/sh\n"+
		"# Installed by agentloop run-issue (#1623): a fresh per-repo token per call.\n"+
		"set +x\n"+
		"GH_TOKEN=\"$(%s forge-token)\" || exit 1\n"+
		"export GH_TOKEN\n"+
		"exec %s \"$@\"\n", shellQuote(agentloopBin), shellQuote(realGH))
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte(script), 0o755); err != nil {
		return "", err
	}
	return dir, os.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// ghWrapperDirPrefix names the gh wrapper's directories.
const ghWrapperDirPrefix = "agentloop-gh-wrapper-"

// shellQuote single-quotes s for sh.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
