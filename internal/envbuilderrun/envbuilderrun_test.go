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

// pushLines is envbuilder 1.3.0's push stage, as logged in prod.
const pushLines = `echo '#2: 🏗️ Pushing image...'; echo '#2: Pushed r@sha256:1'; echo '#2: 🏗️ Pushed image! [5.19s]'`

func run(t *testing.T, ctx context.Context, script string, grace time.Duration) (int, string, time.Duration) {
	t.Helper()
	var out syncBuffer
	start := time.Now()
	code, err := Run(ctx, []string{"sh", "-c", script}, Options{Stdout: &out, Stderr: &out, Grace: grace})
	if err != nil {
		t.Logf("Run error: %v", err)
	}
	return code, out.String(), time.Since(start)
}

func TestRunPassesThroughExitZero(t *testing.T) {
	code, out, _ := run(t, context.Background(), "echo building; echo oops >&2", time.Minute)
	if code != 0 {
		t.Fatalf("code = %d", code)
	}
	if !strings.Contains(out, "building") || !strings.Contains(out, "oops") {
		t.Fatalf("output not copied: %q", out)
	}
}

func TestRunKeepsExitCodeWithoutPush(t *testing.T) {
	if code, _, _ := run(t, context.Background(), "echo '#2: ⚠️️ Failed to push image!'; exit 3", time.Minute); code != 3 {
		t.Fatalf("code = %d, want envbuilder's 3", code)
	}
}

func TestRunSucceedsOnExitAfterPush(t *testing.T) {
	// What follows the push (lifecycle scripts) does not decide the step.
	if code, _, _ := run(t, context.Background(), pushLines+"; exit 2", time.Minute); code != 0 {
		t.Fatalf("code = %d, want 0 after a successful push", code)
	}
}

func TestRunKillsHangAfterPush(t *testing.T) {
	code, out, d := run(t, context.Background(), pushLines+"; exec sleep 600", 200*time.Millisecond)
	if code != 0 {
		t.Fatalf("code = %d", code)
	}
	if d > 30*time.Second {
		t.Fatalf("Run took %s, the hang was not cut short", d)
	}
	if !strings.Contains(out, "killing it and reporting success") {
		t.Fatalf("no kill notice in output: %q", out)
	}
}

func TestRunMarkerOnStderr(t *testing.T) {
	script := strings.ReplaceAll(pushLines, "'; ", "' >&2; ") + " >&2; exec sleep 600"
	if code, _, _ := run(t, context.Background(), script, 200*time.Millisecond); code != 0 {
		t.Fatalf("code = %d", code)
	}
}

func TestRunIgnoresMarkerOutsidePushStage(t *testing.T) {
	// Dockerfile RUN output carries the build stage's "#1: " prefix; a line
	// that looks like the marker there, or without a push stage before it,
	// is not a push.
	for _, script := range []string{
		`echo '#1: 🏗️ Pushed image! [1s]'; exit 4`,
		`echo '#2: 🏗️ Pushing image...'; echo '#1: 🏗️ Pushed image! [1s]'; exit 4`,
		`echo 'Pushed image!'; exit 4`,
	} {
		if code, _, _ := run(t, context.Background(), script, 100*time.Millisecond); code != 4 {
			t.Errorf("%s: code = %d, want 4 (no push recognised)", script, code)
		}
	}
}

func TestRunDoesNotWaitForGrandchildHoldingOutput(t *testing.T) {
	code, _, d := run(t, context.Background(), "sleep 60 & exit 5", time.Minute)
	if code != 5 {
		t.Fatalf("code = %d, want 5", code)
	}
	if d > waitDelay+20*time.Second {
		t.Fatalf("Run took %s, it waited for the grandchild", d)
	}
}

func TestRunForwardsCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(200*time.Millisecond, cancel)
	code, _, d := run(t, ctx, "trap 'exit 7' TERM; while :; do sleep 0.1; done", time.Minute)
	if code != 7 {
		t.Fatalf("code = %d, want 7 from the TERM trap", code)
	}
	if d > 30*time.Second {
		t.Fatalf("Run took %s", d)
	}
}

func TestRunNoCommand(t *testing.T) {
	if code, err := Run(context.Background(), nil, Options{}); err == nil || code == 0 {
		t.Fatalf("Run without a command: code %d err %v", code, err)
	}
}

func TestLineWriterSplitsAcrossWrites(t *testing.T) {
	var lines []string
	var sink bytes.Buffer
	w := &lineWriter{w: &sink, seen: func(b []byte) { lines = append(lines, string(b)) }}
	for _, p := range []string{"#2: a", "b\n#2", ": c\n", strings.Repeat("x", maxLine+1), "\nend\n"} {
		_, _ = w.Write([]byte(p))
	}
	want := []string{"#2: ab\n", "#2: c\n", "end\n"}
	if strings.Join(lines, "|") != strings.Join(want, "|") {
		t.Fatalf("lines = %q, want %q", lines, want)
	}
	if sink.Len() != len("#2: ab\n#2: c\n")+maxLine+1+len("\nend\n") {
		t.Fatalf("passthrough lost bytes: %d", sink.Len())
	}
}
