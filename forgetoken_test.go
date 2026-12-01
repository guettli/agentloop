package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestLeaderTokenForOnlyGitHub(t *testing.T) {
	tok, err := leaderTokenFor(t.Context())("gitlab.com")
	if tok != "" || err != nil {
		t.Fatalf("gitlab.com: %q, %v; want no token, no error", tok, err)
	}
}

// The wrapper fetches a token from `agentloop forge-token` per call and hands
// it to the real gh as GH_TOKEN, with the arguments unchanged.
func TestInstallGHWrapper(t *testing.T) {
	realDir := t.TempDir()
	writeExe(t, filepath.Join(realDir, "gh"), "#!/bin/sh\necho \"token=$GH_TOKEN args=$*\"\n")
	fakeAgentloop := filepath.Join(t.TempDir(), "agent loop") // a space must survive quoting
	writeExe(t, fakeAgentloop, "#!/bin/sh\n[ \"$1\" = forge-token ] && echo ghs_fresh\n")
	t.Setenv("PATH", realDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("GH_TOKEN", "")

	tmp := t.TempDir()
	if err := installGHWrapper(tmp, fakeAgentloop); err != nil {
		t.Fatal(err)
	}
	gh, err := exec.LookPath("gh")
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(gh) != filepath.Join(tmp, ghWrapperDirName) {
		t.Fatalf("gh resolves to %s, want the wrapper", gh)
	}
	out, err := exec.Command("gh", "pr", "view", "1 2").CombinedOutput()
	if err != nil {
		t.Fatalf("wrapper: %v\n%s", err, out)
	}
	if got := strings.TrimSpace(string(out)); got != "token=ghs_fresh args=pr view 1 2" {
		t.Fatalf("wrapper output %q", got)
	}
	// Installing again (a resumed run in the same Pod) keeps one wrapper.
	if err := installGHWrapper(tmp, fakeAgentloop); err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(os.Getenv("PATH"), ghWrapperDirName); n != 1 {
		t.Fatalf("wrapper dir on PATH %d times", n)
	}

	// A failing token fetch fails gh instead of running it without a token.
	writeExe(t, fakeAgentloop, "#!/bin/sh\nexit 3\n")
	if out, err := exec.Command("gh", "auth", "status").CombinedOutput(); err == nil || strings.Contains(string(out), "token=") {
		t.Fatalf("gh ran without a token: %v\n%s", err, out)
	}
}

func writeExe(t *testing.T, path, script string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
}
