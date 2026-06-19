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

// TestOpenOTelStoreGuards exercises the env-var configuration matrix for the
// embedded OTLP receiver. Both unset is the default (receiver disabled); both
// set succeeds (covered by integration tests against a real Postgres); one set
// is a config bug and must fail loudly at startup.
func TestOpenOTelStoreGuards(t *testing.T) {
	cases := []struct {
		name    string
		token   string
		dsn     string
		wantErr bool
		wantNil bool
	}{
		{"both empty -> disabled", "", "", false, true},
		{"token without dsn", "secret", "", true, false},
		{"dsn without token", "", "postgres://localhost/db", true, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, err := openOTelStore(context.Background(), tc.token, tc.dsn)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("want error, got nil store=%v", s)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tc.wantNil && s != nil {
				t.Errorf("want nil store, got %v", s)
			}
		})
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
