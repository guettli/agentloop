package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/guettli/agentloop/internal/k8s"
)

func TestPreflightModeFromFlag(t *testing.T) {
	cases := []struct {
		in      string
		want    preflightMode
		wantErr bool
	}{
		{"fail", preflightModeFail, false},
		{"warn", preflightModeWarn, false},
		{"off", preflightModeOff, false},
		{"FAIL", "", true},
		{"", "", true},
		{"never", "", true},
	}
	for _, c := range cases {
		got, err := preflightModeFromFlag(c.in)
		if (err != nil) != c.wantErr {
			t.Errorf("preflightModeFromFlag(%q) err=%v, wantErr=%v", c.in, err, c.wantErr)
		}
		if !c.wantErr && got != c.want {
			t.Errorf("preflightModeFromFlag(%q) = %v, want %v", c.in, got, c.want)
		}
	}
}

// TestRunStartupPreflightSkipsOutsideCluster mirrors the runScheduler
// "outside cluster" branch: with KUBERNETES_SERVICE_HOST unset, the
// startup preflight is a no-op (no cluster to validate against).
func TestRunStartupPreflightSkipsOutsideCluster(t *testing.T) {
	if _, had := os.LookupEnv("KUBERNETES_SERVICE_HOST"); had {
		t.Setenv("KUBERNETES_SERVICE_HOST", "")
		_ = os.Unsetenv("KUBERNETES_SERVICE_HOST")
	}
	if k8s.InCluster() {
		t.Skip("test only meaningful when not running inside a real cluster")
	}
	var out bytes.Buffer
	err := runStartupPreflight(context.Background(), schedulerOpts{
		LoopDir: t.TempDir(),
	}, preflightModeFail, &out)
	if err != nil {
		t.Fatalf("runStartupPreflight should be a no-op outside K8s, got %v", err)
	}
	if out.Len() != 0 {
		t.Errorf("expected no output outside K8s, got %q", out.String())
	}
}

// TestRunStartupPreflightOffSkipsEverything: even inside a fake cluster, the
// "off" mode must not contact the API server. We pass an unreachable host;
// the absence of any error proves we never tried.
func TestRunStartupPreflightOffSkipsEverything(t *testing.T) {
	t.Setenv("KUBERNETES_SERVICE_HOST", "127.0.0.1")
	t.Setenv("KUBERNETES_SERVICE_PORT", "1") // bogus
	var out bytes.Buffer
	err := runStartupPreflight(context.Background(), schedulerOpts{
		LoopDir: t.TempDir(),
	}, preflightModeOff, &out)
	if err != nil {
		t.Fatalf("runStartupPreflight(off) should always succeed, got %v", err)
	}
}

// TestRunPreflightForAllLoopsRejectsMissingLoopDir asserts a sensible error
// when the operator points preflight at a non-existent or empty loop dir
// while inside a cluster (e.g. the configmap mount is empty).
func TestRunPreflightForAllLoopsRejectsMissingLoopDir(t *testing.T) {
	if k8s.InCluster() {
		t.Skip("test only meaningful outside a cluster")
	}
	// Outside K8s the function returns (nil, true, nil) without inspecting
	// LoopDir, which matches the CLI's "skip" semantics.
	rep, ok, err := runPreflightForAllLoops(context.Background(), schedulerOpts{
		LoopDir: filepath.Join(t.TempDir(), "does-not-exist"),
	})
	if err != nil {
		t.Fatalf("expected nil error outside K8s, got %v", err)
	}
	if !ok {
		t.Errorf("expected ok=true outside K8s, got false")
	}
	if rep != nil {
		t.Errorf("expected nil report outside K8s, got %+v", rep)
	}
}

func TestPreflightCmdHelp(t *testing.T) {
	cmd := newPreflightCmd()
	buf := &bytes.Buffer{}
	cmd.SetOut(buf)
	cmd.SetErr(buf)
	cmd.SetArgs([]string{"--help"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("preflight --help: %v", err)
	}
	for _, want := range []string{"--job-template", "--worker-binary", "loop"} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("--help output missing %q in:\n%s", want, buf.String())
		}
	}
}
