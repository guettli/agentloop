package buildinfo

import (
	"strings"
	"testing"
	"time"
)

func TestGetFallbacksToDevWhenUnstamped(t *testing.T) {
	// Save and restore globals so the test does not bleed into others.
	origV, origC, origD := Version, Commit, Date
	t.Cleanup(func() { Version, Commit, Date = origV, origC, origD })

	Version, Commit, Date = "", "", ""
	info := Get()
	// "go test" stamps vcs.revision via debug.BuildInfo, so Commit may be
	// non-empty; Version, however, has no VCS source and must fall back to
	// "dev".
	if info.Version != "dev" {
		t.Errorf("Version = %q, want \"dev\" when unstamped", info.Version)
	}
	if info.GoVersion == "" {
		t.Error("GoVersion must always be populated")
	}
	if info.StartTime.IsZero() {
		t.Error("StartTime must be populated")
	}
}

func TestGetHonoursLdflagOverrides(t *testing.T) {
	origV, origC, origD := Version, Commit, Date
	t.Cleanup(func() { Version, Commit, Date = origV, origC, origD })

	Version = "v1.2.3"
	Commit = "abcdef0123456789abcdef0123456789abcdef01"
	Date = "2026-06-07T12:00:00Z"
	info := Get()
	if info.Version != "v1.2.3" {
		t.Errorf("Version = %q, want v1.2.3", info.Version)
	}
	if info.Commit != Commit {
		t.Errorf("Commit = %q, want %q", info.Commit, Commit)
	}
	if info.CommitShort != "abcdef012345" {
		t.Errorf("CommitShort = %q, want abcdef012345", info.CommitShort)
	}
	if info.Date != "2026-06-07T12:00:00Z" {
		t.Errorf("Date = %q, want override", info.Date)
	}
}

func TestUptimeRoundsToSecond(t *testing.T) {
	i := Info{StartTime: time.Date(2026, 6, 7, 12, 0, 0, 0, time.UTC)}
	now := i.StartTime.Add(3*time.Minute + 567*time.Millisecond)
	if got, want := i.Uptime(now), 3*time.Minute+1*time.Second; got != want {
		t.Errorf("Uptime = %v, want %v", got, want)
	}
}

func TestStringIsCopyPasteable(t *testing.T) {
	i := Info{
		Version:     "v1.2.3",
		Commit:      "abcdef0123456789",
		CommitShort: "abcdef012345",
		Date:        "2026-06-07T12:00:00Z",
		GoVersion:   "go1.26.3",
	}
	s := i.String()
	for _, want := range []string{"agentloop", "v1.2.3", "abcdef012345", "2026-06-07T12:00:00Z", "go1.26.3"} {
		if !strings.Contains(s, want) {
			t.Errorf("String() = %q, missing %q", s, want)
		}
	}
}
