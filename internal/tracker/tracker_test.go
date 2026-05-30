package tracker

import (
	"context"
	"testing"
)

func TestNewRejectsEmptyURL(t *testing.T) {
	// ParseRepoURL fails before any network access for an empty URL.
	if _, err := New(context.Background(), ""); err == nil {
		t.Fatal("expected error for empty repo URL")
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
