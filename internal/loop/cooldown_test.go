package loop

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestParseResetTime(t *testing.T) {
	now := time.Date(2026, 6, 7, 5, 0, 0, 0, time.UTC)

	tests := []struct {
		msg    string
		want   time.Time
		wantOK bool
	}{
		{
			msg:    "Internal error: You've hit your limit · resets 9am (UTC)",
			want:   time.Date(2026, 6, 7, 9, 0, 0, 0, time.UTC),
			wantOK: true,
		},
		{
			msg:    "Internal error: You've hit your limit · resets 9:30pm (UTC)",
			want:   time.Date(2026, 6, 7, 21, 30, 0, 0, time.UTC),
			wantOK: true,
		},
		{
			msg:    "Some other error",
			wantOK: false,
		},
	}

	for _, tt := range tests {
		got, ok := parseResetTime(tt.msg, now)
		if ok != tt.wantOK {
			t.Errorf("parseResetTime(%q) ok = %v, want %v", tt.msg, ok, tt.wantOK)
		}
		if ok && !got.Equal(tt.want) {
			t.Errorf("parseResetTime(%q) = %v, want %v", tt.msg, got, tt.want)
		}
	}
}

func TestParseResetTimeRollsOver(t *testing.T) {
	// If reset time is 9am, and it is currently 10am, the reset must be tomorrow.
	now := time.Date(2026, 6, 7, 10, 0, 0, 0, time.UTC)
	msg := "Internal error: You've hit your limit · resets 9am (UTC)"
	got, ok := parseResetTime(msg, now)
	if !ok {
		t.Fatalf("failed to parse")
	}
	want := time.Date(2026, 6, 8, 9, 0, 0, 0, time.UTC)
	if !got.Equal(want) {
		t.Errorf("got %v, want %v", got, want)
	}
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
