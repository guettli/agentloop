package main

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/guettli/agentloop/internal/lock"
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

func TestRunAllEmptyLoopDir(t *testing.T) {
	loopDir := t.TempDir()
	dataDir := t.TempDir()
	if err := runAll(context.Background(), loopDir, dataDir); err != nil {
		t.Fatalf("runAll: %v", err)
	}
	// Global lock (in the data dir) should be released after a clean run.
	if _, ok, _ := lock.Read(filepath.Join(dataDir, globalLockFile)); ok {
		t.Fatal("global lock should be released after runAll")
	}
}

func TestRunAllExitsWhenAlreadyRunning(t *testing.T) {
	loopDir := t.TempDir()
	dataDir := t.TempDir()
	// Pre-populate the global lock (in the data dir) with a live owner.
	self, _ := lock.Self()
	if err := lock.Write(filepath.Join(dataDir, globalLockFile), self); err != nil {
		t.Fatal(err)
	}
	if err := runAll(context.Background(), loopDir, dataDir); err != nil {
		t.Fatalf("runAll should return nil when already running, got %v", err)
	}
	if _, ok, _ := lock.Read(filepath.Join(dataDir, globalLockFile)); !ok {
		t.Fatal("existing lock should be left in place")
	}
}
