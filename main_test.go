package main

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/guettli/agentloop/internal/gitcred"
)

func TestDefaultDataDir(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	cases := []struct {
		name string
		xdg  string
		want string
	}{
		{
			name: "xdg unset falls back to $HOME/.cache",
			want: filepath.Join(home, ".cache", "agentloop", "default"),
		},
		{
			name: "xdg set steers the base directory",
			xdg:  "/var/cache",
			want: filepath.Join("/var/cache", "agentloop", "default"),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("XDG_CACHE_HOME", tc.xdg)
			got, err := defaultDataDir()
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			if got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestResolveDataDirPassesExplicitThrough(t *testing.T) {
	got, err := resolveDataDir("/explicit/data")
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if got != "/explicit/data" {
		t.Errorf("got %q, want %q", got, "/explicit/data")
	}
}

// TestHelperCmdReturnsAbsoluteShellCallback covers issue #603: the value
// installed into every clone's credential.helper must be a "!"-prefixed
// shell callback whose binary path is absolute. Anything else silently
// re-introduces the $PATH-lookup failure mode.
func TestHelperCmdReturnsAbsoluteShellCallback(t *testing.T) {
	got := helperCmd()
	if got == "" {
		t.Fatal("helperCmd() returned empty string")
	}
	if err := gitcred.ValidateHelper(got); err != nil {
		t.Fatalf("helperCmd() = %q, ValidateHelper: %v", got, err)
	}
	if !strings.HasSuffix(got, " git-credential") {
		t.Errorf("helperCmd() = %q, want it to end with %q", got, " git-credential")
	}
}
