package gitcred

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// isolateAuth clears every token source so auth.TokenForDomain resolves only
// what the test sets explicitly.
func isolateAuth(t *testing.T) {
	t.Helper()
	for _, k := range []string{"GITHUB_TOKEN", "GH_TOKEN", "GITLAB_TOKEN", "GLAB_TOKEN", "GITEA_TOKEN", "BITBUCKET_TOKEN", "FORGE_TOKEN"} {
		t.Setenv(k, "")
	}
	// Point forge's config dir at an empty temp dir (no config file).
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
}

func TestRunGetEmitsToken(t *testing.T) {
	isolateAuth(t)
	t.Setenv("GITHUB_TOKEN", "secret-token")

	var out bytes.Buffer
	in := strings.NewReader("protocol=https\nhost=github.com\n\n")
	if err := Run("get", in, &out); err != nil {
		t.Fatalf("Run: %v", err)
	}
	want := "username=x-access-token\npassword=secret-token\n"
	if out.String() != want {
		t.Fatalf("output = %q, want %q", out.String(), want)
	}
}

func TestRunGetNoTokenEmitsNothing(t *testing.T) {
	isolateAuth(t)

	var out bytes.Buffer
	in := strings.NewReader("protocol=https\nhost=github.com\n\n")
	if err := Run("get", in, &out); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if out.Len() != 0 {
		t.Fatalf("expected no output without a token, got %q", out.String())
	}
}

func TestRunNonGetIsNoOp(t *testing.T) {
	isolateAuth(t)
	t.Setenv("GITHUB_TOKEN", "secret-token")

	for _, op := range []string{"store", "erase", ""} {
		var out bytes.Buffer
		in := strings.NewReader("protocol=https\nhost=github.com\n\n")
		if err := Run(op, in, &out); err != nil {
			t.Fatalf("Run %q: %v", op, err)
		}
		if out.Len() != 0 {
			t.Fatalf("op %q should emit nothing, got %q", op, out.String())
		}
	}
}

func TestUsernameForHost(t *testing.T) {
	cases := map[string]string{
		"github.com":        "x-access-token",
		"ghe.example.com":   "x-access-token",
		"gitlab.com":        "oauth2",
		"bitbucket.org":     "x-token-auth",
		"codeberg.org":      "x-access-token",
		"gitea.example.com": "x-access-token",
	}
	for host, want := range cases {
		if got := UsernameForHost(host); got != want {
			t.Errorf("UsernameForHost(%q) = %q, want %q", host, got, want)
		}
	}
}

func TestInstall(t *testing.T) {
	dir := t.TempDir()
	mustGit(t, "", "init", "-b", "main", dir)

	helper := "!'/path/to/agentloop' git-credential"
	if err := Install(context.Background(), dir, helper); err != nil {
		t.Fatalf("Install: %v", err)
	}
	out := mustGit(t, dir, "config", "--local", "--get", "credential.helper")
	if strings.TrimSpace(out) != helper {
		t.Fatalf("credential.helper = %q, want %q", strings.TrimSpace(out), helper)
	}
}

// TestInstallRejectsBareName covers issue #603: the operator-installed helper
// on the guettli PV referenced a bare name (`auth`) that git resolved through
// $PATH. When the PVC dir was repopulated the symlink disappeared and every
// authenticated git op silently aborted. Install must refuse the shape.
func TestInstallRejectsBareName(t *testing.T) {
	dir := t.TempDir()
	mustGit(t, "", "init", "-b", "main", dir)

	cases := []string{
		"!auth git-credential",                    // bare name
		"!'auth' git-credential",                  // bare name, quoted
		"!ld-linux auth git-credential",           // bare name, multi-arg
		"!agentloop git-credential",               // bare name, still fragile
		"/usr/local/bin/agentloop git-credential", // missing leading "!"
		"",   // empty
		"!",  // "!" alone
		"! ", // "!" with only whitespace
		"!'/usr/local/bin/agentloop git-credential", // unterminated quote
	}
	for _, helper := range cases {
		if err := Install(context.Background(), dir, helper); err == nil {
			t.Errorf("Install(%q) succeeded, want error", helper)
		}
	}
}

// TestValidateHelperAcceptsAbsolute keeps the accept-list explicit: both
// quoted and unquoted absolute-path forms parse.
func TestValidateHelperAcceptsAbsolute(t *testing.T) {
	cases := []string{
		"!/usr/local/bin/agentloop git-credential",
		"!'/usr/local/bin/agentloop' git-credential",
		"! /usr/local/bin/agentloop git-credential", // whitespace after "!" is fine
		"!/agentloop-bin/agentloop git-credential",
	}
	for _, helper := range cases {
		if err := ValidateHelper(helper); err != nil {
			t.Errorf("ValidateHelper(%q) = %v, want nil", helper, err)
		}
	}
}

// TestEnsureGlobalHelperRejectsBareName mirrors the Install guard on the
// global-repair path so a repair call cannot install the very shape it is
// meant to displace.
func TestEnsureGlobalHelperRejectsBareName(t *testing.T) {
	gc := filepath.Join(t.TempDir(), "gitconfig")
	t.Setenv("GIT_CONFIG_GLOBAL", gc)
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)

	if err := EnsureGlobalHelper(context.Background(), "github.com", "!auth git-credential"); err == nil {
		t.Fatal("EnsureGlobalHelper with bare-name helper succeeded, want error")
	}
	// The reject happens before any git config call, so no global config is
	// written.
	if _, err := os.Stat(gc); !os.IsNotExist(err) {
		t.Fatalf("expected no global config to be written, stat err = %v", err)
	}
}

func TestEnsureGlobalHelperReplacesBrokenHelper(t *testing.T) {
	gc := filepath.Join(t.TempDir(), "gitconfig")
	t.Setenv("GIT_CONFIG_GLOBAL", gc)
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)

	key := "credential.https://github.com.helper"
	// Pre-seed the broken, hand-installed helper shape that shipped on the PV:
	// an empty reset followed by a helper that shells out to a binary git can no
	// longer execute, so every fetch aborts with "could not read Username".
	mustGit(t, "", "config", "--global", "--add", key, "")
	mustGit(t, "", "config", "--global", "--add", key, "!ld-linux auth git-credential")

	helper := "!'/usr/local/bin/agentloop' git-credential"
	want := []string{"", helper}

	// Two calls: the second must converge on the same two lines (idempotent).
	for i := range 2 {
		if err := EnsureGlobalHelper(context.Background(), "github.com", helper); err != nil {
			t.Fatalf("EnsureGlobalHelper (call %d): %v", i+1, err)
		}
		got := splitLines(mustGit(t, "", "config", "--global", "--get-all", key))
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("call %d: helpers = %#v, want %#v", i+1, got, want)
		}
	}
}

func TestEnsureGlobalHelperFromEmptyConfig(t *testing.T) {
	gc := filepath.Join(t.TempDir(), "gitconfig")
	t.Setenv("GIT_CONFIG_GLOBAL", gc)
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)

	key := "credential.https://github.com.helper"
	helper := "!'/usr/local/bin/agentloop' git-credential"
	// No prior key: the internal --unset-all exits 5, which must be tolerated.
	if err := EnsureGlobalHelper(context.Background(), "github.com", helper); err != nil {
		t.Fatalf("EnsureGlobalHelper: %v", err)
	}
	got := splitLines(mustGit(t, "", "config", "--global", "--get-all", key))
	if want := []string{"", helper}; !reflect.DeepEqual(got, want) {
		t.Fatalf("helpers = %#v, want %#v", got, want)
	}
}

func TestEnsureGlobalHelperNoOpArgs(t *testing.T) {
	gc := filepath.Join(t.TempDir(), "gitconfig")
	t.Setenv("GIT_CONFIG_GLOBAL", gc)
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)

	for _, tc := range []struct{ host, helper string }{
		{"", "!'/x' git-credential"},
		{"github.com", ""},
	} {
		if err := EnsureGlobalHelper(context.Background(), tc.host, tc.helper); err != nil {
			t.Fatalf("EnsureGlobalHelper(%q,%q): %v", tc.host, tc.helper, err)
		}
	}
	if _, err := os.Stat(gc); !os.IsNotExist(err) {
		t.Fatalf("expected no global config to be written, stat err = %v", err)
	}
}

func splitLines(s string) []string {
	return strings.Split(strings.TrimRight(s, "\n"), "\n")
}

func mustGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}

func TestRunWithLookup(t *testing.T) {
	req := "protocol=https\nhost=github.com\n\n"
	var out bytes.Buffer
	if err := RunWith("get", strings.NewReader(req), &out, func(host string) (string, error) {
		if host != "github.com" {
			t.Errorf("host = %q", host)
		}
		return "ghs_x", nil
	}); err != nil {
		t.Fatal(err)
	}
	if out.String() != "username=x-access-token\npassword=ghs_x\n" {
		t.Fatalf("out = %q", out.String())
	}
	// A lookup error fails the helper, so git reports it.
	out.Reset()
	if err := RunWith("get", strings.NewReader(req), &out, func(string) (string, error) {
		return "", errors.New("leader down")
	}); err == nil || out.Len() != 0 {
		t.Fatalf("err = %v, out = %q; want the error and no credentials", err, out.String())
	}
}

// In leader mode env tokens are not used: github.com asks the leader (here
// unreachable, so the helper fails), other hosts get nothing.
func TestRunLeaderMode(t *testing.T) {
	t.Setenv("AGENTLOOP_FORGE_TOKEN_FROM_LEADER", "1")
	t.Setenv("GITHUB_TOKEN", "ghp_env")
	t.Setenv("GITLAB_TOKEN", "glpat_env")
	t.Setenv("RUNSTORE_ENDPOINT", "")
	var out bytes.Buffer
	if err := Run("get", strings.NewReader("protocol=https\nhost=github.com\n\n"), &out); err == nil || out.Len() != 0 {
		t.Fatalf("github.com: err = %v, out = %q; want a leader error and no env token", err, out.String())
	}
	if err := Run("get", strings.NewReader("protocol=https\nhost=gitlab.com\n\n"), &out); err != nil || out.Len() != 0 {
		t.Fatalf("gitlab.com: err = %v, out = %q; want nothing", err, out.String())
	}
}
