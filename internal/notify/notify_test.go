package notify

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// Empty URL list yields a noop notifier — the runner can call Notify
// unconditionally without wiring a nil check.
func TestNewEmptyReturnsNoop(t *testing.T) {
	n, err := New(nil)
	if err != nil {
		t.Fatalf("New(nil): %v", err)
	}
	if err := n.Notify(context.Background(), "t", "b"); err != nil {
		t.Fatalf("noop Notify: %v", err)
	}
}

// An invalid URL must fail loudly at construction so misconfiguration surfaces
// at config-load time, not at first send.
func TestNewInvalidURLFails(t *testing.T) {
	_, err := New([]string{"not-a-url"})
	if err == nil {
		t.Fatal("expected an error for an invalid URL")
	}
}

// Validate is the standalone form used by config.Load: same surface as New
// without retaining a sender.
func TestValidateRejectsBadURL(t *testing.T) {
	err := Validate([]string{"smtp://user:pass@host:587/?from=a@e.com&to=b@e.com", "totally bogus"})
	if err == nil || !strings.Contains(err.Error(), "supervisorNotifyURLs[1]") {
		t.Fatalf("expected an indexed error for the second URL, got: %v", err)
	}
}

// A cancelled context is checked before send so a tick that is already over
// does not block on an unreachable SMTP server.
func TestNotifyHonoursCancelledContext(t *testing.T) {
	n, err := New([]string{"smtp://user:pass@host:587/?from=a@e.com&to=b@e.com"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := n.Notify(ctx, "t", "b"); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}

func TestJoinForLogReplacesNewlines(t *testing.T) {
	got := JoinForLog(errors.Join(errors.New("a"), errors.New("b")))
	if strings.Contains(got, "\n") {
		t.Errorf("JoinForLog should collapse newlines, got %q", got)
	}
}
