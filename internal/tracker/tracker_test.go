package tracker

import (
	"context"
	"strings"
	"testing"
)

func TestNewRejectsEmptyURL(t *testing.T) {
	// ParseRepoURL fails before any network access for an empty URL.
	if _, err := New(context.Background(), ""); err == nil {
		t.Fatal("expected error for empty repo URL")
	}
}

func TestTruncateLabelDescription(t *testing.T) {
	short := "fits within the cap"
	if got := TruncateLabelDescription(short); got != short {
		t.Errorf("short string was modified: %q", got)
	}
	long := strings.Repeat("x", MaxLabelDescriptionLen+50)
	got := TruncateLabelDescription(long)
	if len(got) > MaxLabelDescriptionLen {
		t.Errorf("len = %d, want <= %d", len(got), MaxLabelDescriptionLen)
	}
	if !strings.HasSuffix(got, "…") {
		t.Errorf("truncated description should end with an ellipsis, got %q", got)
	}
}

func TestNewRequiresToken(t *testing.T) {
	t.Setenv("FORGE_TOKEN", "")
	t.Setenv("GITHUB_TOKEN", "")
	t.Setenv("GH_TOKEN", "")
	t.Setenv("XDG_CONFIG_HOME", t.TempDir()) // no forge config present
	_, err := New(context.Background(), "https://github.com/o/r")
	if err == nil {
		t.Fatal("expected error when no token is configured")
	}
}
