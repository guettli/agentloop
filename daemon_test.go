package main

import (
	"bytes"
	"context"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/guettli/agentloop/internal/buildinfo"
)

// TestLogStartupBuildInfoEmitsOneLine pins the daemon's startup banner:
// exactly one log line, prefixed so it is greppable, carrying the same string
// the `version` subcommand prints.
func TestLogStartupBuildInfoEmitsOneLine(t *testing.T) {
	var buf bytes.Buffer
	prevOut := log.Writer()
	prevFlags := log.Flags()
	log.SetOutput(&buf)
	log.SetFlags(0)
	t.Cleanup(func() {
		log.SetOutput(prevOut)
		log.SetFlags(prevFlags)
	})

	logStartupBuildInfo()

	got := buf.String()
	want := "agentloop daemon: build " + buildinfo.Get().String() + "\n"
	if got != want {
		t.Fatalf("startup log mismatch\n got: %q\nwant: %q", got, want)
	}
	if n := strings.Count(got, "\n"); n != 1 {
		t.Fatalf("expected exactly one log line, got %d", n)
	}
}

// TestWaitForLoopDirPopulatedReturnsImmediatelyWhenConfigPresent covers the
// hot path: git-sync finished before the daemon got here, so the helper must
// not block at all.
func TestWaitForLoopDirPopulatedReturnsImmediatelyWhenConfigPresent(t *testing.T) {
	loopDir := t.TempDir()
	loopName := filepath.Join(loopDir, "demo")
	if err := os.MkdirAll(loopName, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(loopName, "config.yaml"), []byte("name: demo\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	if !waitForLoopDirPopulated(context.Background(), loopDir, 5*time.Second) {
		t.Fatal("expected true when a loop config is already present")
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("waitForLoopDirPopulated should return immediately, took %s", elapsed)
	}
}

// TestWaitForLoopDirPopulatedWaitsForLateConfig simulates the git-sync race:
// the loop dir is empty when the daemon starts polling and a config.yaml
// appears mid-wait.
func TestWaitForLoopDirPopulatedWaitsForLateConfig(t *testing.T) {
	loopDir := t.TempDir()
	loopName := filepath.Join(loopDir, "demo")
	if err := os.MkdirAll(loopName, 0o755); err != nil {
		t.Fatal(err)
	}

	go func() {
		time.Sleep(1500 * time.Millisecond)
		_ = os.WriteFile(filepath.Join(loopName, "config.yaml"), []byte("name: demo\n"), 0o644)
	}()

	start := time.Now()
	if !waitForLoopDirPopulated(context.Background(), loopDir, 10*time.Second) {
		t.Fatal("expected true once the config.yaml is written")
	}
	elapsed := time.Since(start)
	if elapsed < time.Second {
		t.Fatalf("returned before the config appeared (%s)", elapsed)
	}
	if elapsed > 5*time.Second {
		t.Fatalf("took too long after the config appeared (%s)", elapsed)
	}
}

// TestWaitForLoopDirPopulatedTimesOut asserts the bounded fallback: an empty
// loop dir must not block the daemon indefinitely.
func TestWaitForLoopDirPopulatedTimesOut(t *testing.T) {
	loopDir := t.TempDir()

	start := time.Now()
	if waitForLoopDirPopulated(context.Background(), loopDir, 800*time.Millisecond) {
		t.Fatal("expected false when no config appears within the timeout")
	}
	if elapsed := time.Since(start); elapsed < 700*time.Millisecond {
		t.Fatalf("returned before the timeout elapsed (%s)", elapsed)
	}
}

// TestOpenOTelStoreRequiresDSN pins the env-var behaviour for the CI viewer
// backend. Issue #646 removed the "empty DSN silently disables the viewer"
// fallback: agentloop now depends on the otelhouse ClickHouse infra, so an
// unset CLICKHOUSE_DSN must be a hard startup failure. A non-empty DSN is
// exercised end-to-end in otelstore.TestClickHouseStoreReadsContribSchema
// (CLICKHOUSE_TEST_DSN gated).
func TestOpenOTelStoreRequiresDSN(t *testing.T) {
	s, err := openOTelStore(context.Background(), "")
	if err == nil {
		t.Fatal("want error when CLICKHOUSE_DSN is empty, got nil")
	}
	if s != nil {
		t.Errorf("want nil store on error, got %v", s)
	}
	if !strings.Contains(err.Error(), "CLICKHOUSE_DSN") {
		t.Errorf("error message should mention CLICKHOUSE_DSN, got %q", err.Error())
	}
}

// TestWaitForLoopDirPopulatedHonorsContext makes sure a cancelled context
// short-circuits the wait, so shutdown during the first-tick race is clean.
func TestWaitForLoopDirPopulatedHonorsContext(t *testing.T) {
	loopDir := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(200 * time.Millisecond)
		cancel()
	}()

	start := time.Now()
	if waitForLoopDirPopulated(ctx, loopDir, time.Minute) {
		t.Fatal("expected false when the context is cancelled before a config appears")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("context cancellation did not unblock the wait (%s)", elapsed)
	}
}
