package envbuilderrun

import (
	"bytes"
	"context"
	"strings"
	"sync"
	"testing"
	"time"
)

// syncBuffer is a bytes.Buffer safe for the two copy goroutines.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func run(t *testing.T, script string, grace time.Duration) (string, error) {
	t.Helper()
	var out syncBuffer
	err := Run(context.Background(), []string{"sh", "-c", script}, Options{Stdout: &out, Stderr: &out, Grace: grace})
	return out.String(), err
}

func TestRunPassesThroughExitZero(t *testing.T) {
	out, err := run(t, "echo building; echo oops >&2", time.Minute)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !strings.Contains(out, "building") || !strings.Contains(out, "oops") {
		t.Fatalf("output not copied: %q", out)
	}
}

func TestRunReportsFailureWithoutPush(t *testing.T) {
	if _, err := run(t, "echo 'Failed to push image!'; exit 3", time.Minute); err == nil {
		t.Fatal("Run succeeded for a failing build")
	}
}

func TestRunReportsFailureAfterPush(t *testing.T) {
	// A push followed by a real failure (exit before the grace period ends)
	// is still a failure.
	if _, err := run(t, "echo '🏗️ Pushed image! [5s]'; exit 2", time.Minute); err == nil {
		t.Fatal("Run succeeded for a build that failed after the push")
	}
}

func TestRunKillsHangAfterPush(t *testing.T) {
	start := time.Now()
	out, err := run(t, "echo '#2: 🏗️ Pushed image! [5.19s]'; exec sleep 600", 200*time.Millisecond)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if d := time.Since(start); d > 30*time.Second {
		t.Fatalf("Run took %s, the hang was not cut short", d)
	}
	if !strings.Contains(out, "killing it and reporting success") {
		t.Fatalf("no kill notice in output: %q", out)
	}
}

func TestRunMarkerOnStderr(t *testing.T) {
	if _, err := run(t, "echo 'Pushed image!' >&2; exec sleep 600", 200*time.Millisecond); err != nil {
		t.Fatalf("Run: %v", err)
	}
}

func TestRunNoCommand(t *testing.T) {
	if err := Run(context.Background(), nil, Options{}); err == nil {
		t.Fatal("Run without a command succeeded")
	}
}
