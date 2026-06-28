package main

import (
	"context"
	"strings"
	"testing"

	"github.com/guettli/agentloop/internal/config"
)

// fakeLoop returns a minimal *config.Loop suitable for installWebhookOnce in
// tests that only exercise the disabled/unknown branches (no real EnsureWebhook
// is called because the function returns before consulting the config).
func fakeLoop(name string) *config.Loop {
	return &config.Loop{Name: name, Config: &config.Config{}}
}

func TestResyncJitterDeterministicAndBounded(t *testing.T) {
	for _, name := range []string{"repo-a", "repo-b", "another-loop", ""} {
		j1 := resyncJitter(name)
		j2 := resyncJitter(name)
		if j1 != j2 {
			t.Errorf("jitter for %q not deterministic: %v != %v", name, j1, j2)
		}
		if j1 < 0 || j1 >= resyncJitterWindow {
			t.Errorf("jitter for %q out of [0, %v): %v", name, resyncJitterWindow, j1)
		}
	}
	// Distinct names should generally land on distinct offsets (sanity, not a
	// guarantee): these two must differ.
	if resyncJitter("repo-a") == resyncJitter("repo-b") {
		t.Skip("hash collision for these names; jitter still valid")
	}
}

// webhookStatusFor must return (false, "") for an unknown loop so the runner
// can still annotate on the very first tick before any mirror is built.
// Issue #540.
func TestWebhookStatusForUnknownLoop(t *testing.T) {
	r := newMirrorRegistry(context.Background(), t.TempDir(), nil, "", "")
	ok, reason := r.webhookStatusFor("never-seen")
	if ok {
		t.Fatalf("ok=%v, want false for unknown loop", ok)
	}
	if reason != "" {
		t.Fatalf("reason=%q, want empty for unknown loop", reason)
	}
}

// When the daemon secret / base URL are unset, installWebhookOnce records the
// disabled state on the loopMirror; the runner can then surface it on every
// input issue. Issue #540.
func TestInstallWebhookOnceRecordsDisabled(t *testing.T) {
	cases := []struct {
		name, secret, base string
		wantSubstr         string
	}{
		{"secret-and-base-unset", "", "", "AGENTLOOP_WEBHOOK_SECRET unset and no webhook-base-url"},
		{"secret-unset", "", "https://example.test", "AGENTLOOP_WEBHOOK_SECRET unset"},
		{"base-unset", "s3cret-but-no-base-url-here", "", "no webhook-base-url"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newMirrorRegistry(context.Background(), t.TempDir(), nil, tc.base, tc.secret)
			lm := &loopMirror{}
			// Probe directly: avoid building a full *config.Loop / tracker.New
			// detour just to exercise the disabled branch.
			r.installWebhookOnce(context.Background(), lm, fakeLoop("demo"))
			if lm.webhookOK {
				t.Fatalf("webhookOK=true, want false")
			}
			if !strings.Contains(lm.webhookReason, tc.wantSubstr) {
				t.Fatalf("webhookReason=%q, want substring %q", lm.webhookReason, tc.wantSubstr)
			}
		})
	}
}
