package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// The wrapper fetches a token from `agentloop forge-token` per call and hands
// it to the real gh as GH_TOKEN, with the arguments unchanged.
func TestInstallGHWrapper(t *testing.T) {
	realDir := t.TempDir()
	writeExe(t, filepath.Join(realDir, "gh"), "#!/bin/sh\necho \"token=$GH_TOKEN args=$*\"\n")
	fakeAgentloop := filepath.Join(t.TempDir(), "agent loop") // a space must survive quoting
	writeExe(t, fakeAgentloop, "#!/bin/sh\n[ \"$1\" = forge-token ] && echo ghs_fresh\n")
	t.Setenv("PATH", realDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("GH_TOKEN", "")

	dir, err := installGHWrapper(t.TempDir(), fakeAgentloop)
	if err != nil {
		t.Fatal(err)
	}
	gh, err := exec.LookPath("gh")
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(gh) != dir {
		t.Fatalf("gh resolves to %s, want the wrapper in %s", gh, dir)
	}
	out, err := exec.Command("gh", "pr", "view", "1 2").CombinedOutput()
	if err != nil {
		t.Fatalf("wrapper: %v\n%s", err, out)
	}
	if got := strings.TrimSpace(string(out)); got != "token=ghs_fresh args=pr view 1 2" {
		t.Fatalf("wrapper output %q", got)
	}
	// An inherited xtrace must not print the token.
	c := exec.Command("bash", gh, "x")
	c.Env = append(os.Environ(), "SHELLOPTS=xtrace")
	if out, err := c.CombinedOutput(); err != nil || strings.Count(string(out), "ghs_fresh") != 1 {
		t.Fatalf("xtrace run: %v\n%s", err, out)
	}
	// Installing again (a resumed run in the same process) keeps one wrapper.
	again, err := installGHWrapper(t.TempDir(), fakeAgentloop)
	if err != nil || again != dir {
		t.Fatalf("reinstall: %q, %v; want %q", again, err, dir)
	}
	// A failing token fetch fails gh instead of running it without a token.
	writeExe(t, fakeAgentloop, "#!/bin/sh\nexit 3\n")
	if out, err := exec.Command("gh", "auth", "status").CombinedOutput(); err == nil || strings.Contains(string(out), "token=") {
		t.Fatalf("gh ran without a token: %v\n%s", err, out)
	}
}

func TestForgeTokenEnvSet(t *testing.T) {
	// Other forges' tokens may stay: their loops still use them.
	got := forgeTokenEnvSet([]string{"PATH=/bin", "GH_TOKEN=x", "GITHUB_TOKEN=", "FORGE_TOKEN=y", "GITLAB_TOKEN=z", "GITEA_TOKEN=w", "HOME=/h"})
	if want := []string{"FORGE_TOKEN", "GH_TOKEN"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

// A leftover shared token fails the run instead of being silently hidden.
func TestUseLeaderForgeTokenRefusesLeftoverToken(t *testing.T) {
	t.Setenv("GITHUB_TOKEN", "ghp_shared")
	_, err := useLeaderForgeToken()
	if err == nil || !strings.Contains(err.Error(), "GITHUB_TOKEN is still set") || strings.Contains(err.Error(), "ghp_shared") {
		t.Fatalf("err = %v", err)
	}
}

func TestCheckNoForgeTokenEnv(t *testing.T) {
	if err := checkNoForgeTokenEnv(map[string]string{"PATH": "/bin", "GITLAB_TOKEN": "z"}); err != nil {
		t.Fatal(err)
	}
	err := checkNoForgeTokenEnv(map[string]string{"GH_TOKEN": "ghp_secret"})
	if err == nil || !strings.Contains(err.Error(), "GH_TOKEN") || strings.Contains(err.Error(), "ghp_secret") {
		t.Fatalf("err = %v", err)
	}
}

func TestLeaderForgeTokenEnvAndPath(t *testing.T) {
	l := leaderForgeToken{token: "ghs_x", wrapperDir: "/tmp/w"}
	if got := l.setupEnv(); !reflect.DeepEqual(got, []string{"GITHUB_TOKEN=ghs_x", "MISE_GITHUB_TOKEN=ghs_x"}) {
		t.Errorf("setupEnv = %v", got)
	}
	if got := l.agentPath("/usr/bin"); got != "/tmp/w"+string(os.PathListSeparator)+"/usr/bin" {
		t.Errorf("agentPath = %q", got)
	}
	var none leaderForgeToken
	if none.setupEnv() != nil || none.agentPath("/usr/bin") != "/usr/bin" {
		t.Error("zero value must change nothing")
	}
}

func TestForgeTokenCmdNeedsLeaderMode(t *testing.T) {
	t.Setenv("AGENTLOOP_FORGE_TOKEN_FROM_LEADER", "")
	cmd := newForgeTokenCmd()
	cmd.SetArgs(nil)
	if err := cmd.Execute(); err == nil {
		t.Fatal("forge-token outside leader mode succeeded")
	}
}

func writeExe(t *testing.T, path, script string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
}
