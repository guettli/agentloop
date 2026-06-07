package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/guettli/agentloop/internal/k8s"
)

// TestRunSchedulerOutsideClusterFallsBackToTickLoop asserts the K8s-detection
// branch: with KUBERNETES_SERVICE_HOST unset, runScheduler does not try to
// load an in-cluster client (which would fail) and instead ticks through
// runAll. We cancel the context immediately so the ticker exits after the
// first iteration.
func TestRunSchedulerOutsideClusterFallsBackToTickLoop(t *testing.T) {
	// Ensure no env leak from a previous test.
	if _, had := os.LookupEnv("KUBERNETES_SERVICE_HOST"); had {
		t.Setenv("KUBERNETES_SERVICE_HOST", "")
		_ = os.Unsetenv("KUBERNETES_SERVICE_HOST")
	}
	if k8s.InCluster() {
		t.Skip("test only meaningful when not running inside a real cluster")
	}

	tmp := t.TempDir()
	loopDir := filepath.Join(tmp, "loop")
	dataDir := filepath.Join(tmp, "data")
	if err := os.MkdirAll(loopDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	err := runScheduler(ctx, schedulerOpts{
		LoopDir:  loopDir,
		DataDir:  dataDir,
		Interval: 50 * time.Millisecond,
	})
	if err != context.DeadlineExceeded && err != context.Canceled {
		t.Fatalf("runScheduler should return context error, got %v", err)
	}
}

// TestPodIdentityFallsBackToHostname covers the helper used when the downward
// API has not wired POD_NAME (e.g. a misconfigured manifest). The hostname
// branch is hit on any Linux host.
func TestPodIdentityFallsBackToHostname(t *testing.T) {
	t.Setenv("POD_NAME", "")
	id := podIdentity()
	if id == "" {
		t.Fatal("podIdentity() returned empty string")
	}
	t.Setenv("POD_NAME", "leader-7")
	if got := podIdentity(); got != "leader-7" {
		t.Fatalf("podIdentity() = %q, want leader-7", got)
	}
}
