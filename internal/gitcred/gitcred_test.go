package gitcred

import (
	"bytes"
	"context"
	"os/exec"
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
		if got := usernameForHost(host); got != want {
			t.Errorf("usernameForHost(%q) = %q, want %q", host, got, want)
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
