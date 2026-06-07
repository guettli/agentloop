package loop

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/guettli/agentloop/internal/agent"
)

// TestRateLimitWait covers the rate-limit classifier used in finishOne. It
// must fire on both signals: an explicit error.data.errorKind == "rate_limit"
// (newer acpx), and the message text alone (older acpx / bare-API errors
// where errorKind is unset — the case from issue #126 that was escalating
// runs to NeedSupervisor instead of waiting).
func TestRateLimitWait(t *testing.T) {
	now := time.Date(2026, 6, 7, 5, 0, 0, 0, time.UTC)

	t.Run("message text alone (errorKind empty)", func(t *testing.T) {
		res := agent.Result{ErrorMessage: "Internal error: You've hit your limit · resets 9am (UTC)"}
		got, ok := rateLimitWait(res, now)
		if !ok {
			t.Fatal("ok = false, want true (message text alone must trigger detection)")
		}
		want := time.Date(2026, 6, 7, 9, 0, 0, 0, time.UTC)
		if !got.Equal(want) {
			t.Errorf("until = %v, want %v", got, want)
		}
	})

	t.Run("errorKind without parseable text falls back to one hour", func(t *testing.T) {
		res := agent.Result{ErrorKind: "rate_limit", ErrorMessage: "Internal error"}
		got, ok := rateLimitWait(res, now)
		if !ok {
			t.Fatal("ok = false, want true")
		}
		want := now.Add(time.Hour)
		if !got.Equal(want) {
			t.Errorf("until = %v, want %v (one-hour fallback)", got, want)
		}
	})

	t.Run("unrelated failure does not trigger", func(t *testing.T) {
		res := agent.Result{ErrorMessage: "boom"}
		if _, ok := rateLimitWait(res, now); ok {
			t.Error("ok = true on unrelated failure, want false")
		}
	})

	t.Run("explicit kind plus parseable text uses the parsed time", func(t *testing.T) {
		res := agent.Result{
			ErrorKind:    "rate_limit",
			ErrorMessage: "Internal error: You've hit your limit · resets 9:30pm (UTC)",
		}
		got, ok := rateLimitWait(res, now)
		if !ok {
			t.Fatal("ok = false")
		}
		want := time.Date(2026, 6, 7, 21, 30, 0, 0, time.UTC)
		if !got.Equal(want) {
			t.Errorf("until = %v, want %v", got, want)
		}
	})
}

func TestRunnerCooldown(t *testing.T) {
	tmp, err := os.MkdirTemp("", "agentloop-cooldown-test")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.RemoveAll(tmp) }()

	runner := &Runner{
		IssuesDir: filepath.Join(tmp, "issues"),
	}

	// Default should be zero time / not in cooldown
	until, err := runner.getCooldown()
	if err != nil {
		t.Fatal(err)
	}
	if !until.IsZero() {
		t.Errorf("expected zero time, got %v", until)
	}

	// Set cooldown
	cooldownTime := time.Date(2026, 6, 7, 12, 0, 0, 0, time.UTC)
	if err := runner.setCooldown(cooldownTime); err != nil {
		t.Fatal(err)
	}

	// Read it back
	got, err := runner.getCooldown()
	if err != nil {
		t.Fatal(err)
	}
	if !got.Equal(cooldownTime) {
		t.Errorf("got %v, want %v", got, cooldownTime)
	}
}
