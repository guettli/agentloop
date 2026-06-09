package main

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/guettli/agentloop/internal/k8s"
)

// TestRunSchedulerOutsideClusterFailsFast asserts that with
// KUBERNETES_SERVICE_HOST unset, runScheduler returns the explicit
// "must run inside a Kubernetes Pod" error rather than silently falling
// back to a local tick loop.
func TestRunSchedulerOutsideClusterFailsFast(t *testing.T) {
	if _, had := os.LookupEnv("KUBERNETES_SERVICE_HOST"); had {
		t.Setenv("KUBERNETES_SERVICE_HOST", "")
		_ = os.Unsetenv("KUBERNETES_SERVICE_HOST")
	}
	if k8s.InCluster() {
		t.Skip("test only meaningful when not running inside a real cluster")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	err := runScheduler(ctx, schedulerOpts{
		LoopDir:  t.TempDir(),
		DataDir:  t.TempDir(),
		Interval: 50 * time.Millisecond,
	})
	if err == nil {
		t.Fatal("runScheduler must error outside Kubernetes, got nil")
	}
	if !strings.Contains(err.Error(), "KUBERNETES_SERVICE_HOST") {
		t.Fatalf("error should mention KUBERNETES_SERVICE_HOST, got %v", err)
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
