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
		name       string
		xdg        string
		loopDir    string
		want       string
		wantErrSub string
	}{
		{
			name:    "xdg unset, loop under HOME",
			loopDir: filepath.Join(home, "foo", "loop"),
			want:    filepath.Join(home, ".cache", "agentloop", "foo"),
		},
		{
			name:    "xdg set",
			xdg:     "/var/cache",
			loopDir: filepath.Join(home, "foo", "loop"),
			want:    filepath.Join("/var/cache", "agentloop", "foo"),
		},
		{
			name:    "nested parent becomes underscore-joined name",
			loopDir: filepath.Join(home, "a", "b", "c", "loop"),
			want:    filepath.Join(home, ".cache", "agentloop", "a_b_c"),
		},
		{
			name:       "loop dir outside HOME errors",
			loopDir:    "/etc/agentloop/loop",
			wantErrSub: "not under $HOME",
		},
		{
			name:       "loop dir directly in HOME errors",
			loopDir:    filepath.Join(home, "loop"),
			wantErrSub: "sits directly in $HOME",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("XDG_CACHE_HOME", tc.xdg)
			got, err := defaultDataDir(tc.loopDir)
			if tc.wantErrSub != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErrSub) {
					t.Fatalf("got err=%v, want substring %q", err, tc.wantErrSub)
				}
				return
			}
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
	got, err := resolveDataDir("/anywhere/loop", "/explicit/data")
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
