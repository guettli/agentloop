package main

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/guettli/agentloop/internal/gitcred"
	"github.com/spf13/cobra"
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

// resolveDataDir must mirror resolveConfigDBPath's Pod-awareness. Without the
// in-cluster branch, `kubectl exec … agentloop retro` resolves the XDG cache
// path, which does not exist in the Pod, and the command reports an empty
// cluster instead of the PVC's runs. Issue #971.
func TestResolveDataDirInCluster(t *testing.T) {
	t.Run("in a Pod: the PVC mount", func(t *testing.T) {
		t.Setenv("KUBERNETES_SERVICE_HOST", "10.43.0.1")
		got, err := resolveDataDir("")
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if got != defaultDataDirInCluster {
			t.Errorf("got %q, want %q", got, defaultDataDirInCluster)
		}
	})

	t.Run("in a Pod: an explicit flag still wins", func(t *testing.T) {
		t.Setenv("KUBERNETES_SERVICE_HOST", "10.43.0.1")
		got, err := resolveDataDir("/mnt/elsewhere")
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if got != "/mnt/elsewhere" {
			t.Errorf("got %q, want %q", got, "/mnt/elsewhere")
		}
	})

	t.Run("outside a Pod: the XDG cache default", func(t *testing.T) {
		t.Setenv("KUBERNETES_SERVICE_HOST", "")
		t.Setenv("HOME", t.TempDir())
		t.Setenv("XDG_CACHE_HOME", "/var/cache")
		got, err := resolveDataDir("")
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if want := filepath.Join("/var/cache", "agentloop", "default"); got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	})
}

func TestWorkerHelperCmd(t *testing.T) {
	// An absolute --worker-binary is used verbatim, so the installed helper
	// resolves inside a devcontainer worker whose image lacks the leader path.
	if got, want := workerHelperCmd("/agentloop-bin/agentloop"), "!'/agentloop-bin/agentloop' git-credential"; got != want {
		t.Errorf("workerHelperCmd(abs) = %q, want %q", got, want)
	}
	// Empty falls back to the leader's own path (non-devcontainer mode).
	leader := helperCmd()
	if got := workerHelperCmd(""); got != leader {
		t.Errorf("workerHelperCmd(\"\") = %q, want leader helper %q", got, leader)
	}
	// A bare (non-absolute) name must NOT be treated as the helper path — it
	// would $PATH-resolve and drift; fall back to the leader path instead.
	if got := workerHelperCmd("agentloop"); got != leader {
		t.Errorf("workerHelperCmd(bare) = %q, want leader fallback %q", got, leader)
	}
}

// TestAddrDefaults locks in the split from issue #1354: `daemon` runs in-cluster
// only, where a 127.0.0.1 bind is unreachable by any Service, so its --addr must
// default to 0.0.0.0; `serve` can run locally and keeps the loopback default.
func TestAddrDefaults(t *testing.T) {
	if got := newDaemonCmd().Flags().Lookup("addr").DefValue; got != "0.0.0.0:8080" {
		t.Errorf("daemon --addr default = %q, want 0.0.0.0:8080", got)
	}
	if got := newServeCmd().Flags().Lookup("addr").DefValue; got != "127.0.0.1:8080" {
		t.Errorf("serve --addr default = %q, want 127.0.0.1:8080", got)
	}
}

// TestPasskeyFlags verifies the passkey sign-in flags exist with the right
// defaults on both daemon and serve, and that the deprecated --rp-id/--rp-name
// aliases still parse into the same values (zero-downtime rename).
func TestPasskeyFlags(t *testing.T) {
	for _, tc := range []struct {
		name string
		cmd  *cobra.Command
	}{{"daemon", newDaemonCmd()}, {"serve", newServeCmd()}} {
		f := tc.cmd.Flags()
		if got := f.Lookup("passkey-domain").DefValue; got != "localhost" {
			t.Errorf("%s --passkey-domain default = %q, want localhost", tc.name, got)
		}
		if got := f.Lookup("passkey-display-name").DefValue; got != "AgentLoop" {
			t.Errorf("%s --passkey-display-name default = %q, want AgentLoop", tc.name, got)
		}
		if dep := f.Lookup("rp-id"); dep == nil || dep.Deprecated == "" {
			t.Errorf("%s --rp-id should exist as a deprecated alias", tc.name)
		}
		if err := f.Parse([]string{"--rp-id=example.com", "--rp-name=Example"}); err != nil {
			t.Fatalf("%s parse deprecated aliases: %v", tc.name, err)
		}
		if got := f.Lookup("passkey-domain").Value.String(); got != "example.com" {
			t.Errorf("%s --rp-id did not alias --passkey-domain: got %q", tc.name, got)
		}
		if got := f.Lookup("passkey-display-name").Value.String(); got != "Example" {
			t.Errorf("%s --rp-name did not alias --passkey-display-name: got %q", tc.name, got)
		}
	}
}
