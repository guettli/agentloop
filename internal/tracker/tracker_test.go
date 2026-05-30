package tracker

import (
	"context"
	"testing"
)

func TestNewRejectsEmptyURL(t *testing.T) {
	// ParseRepoURL fails before any network access for an empty URL.
	if _, err := New(context.Background(), "", "token"); err == nil {
		t.Fatal("expected error for empty repo URL")
	}
}
