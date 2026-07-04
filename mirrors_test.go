package main

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/guettli/agentloop/internal/config"
	"github.com/guettli/agentloop/internal/forgemirror"
	"github.com/guettli/agentloop/internal/tracker"
	"github.com/guettli/agentloop/internal/webhook"
)

// fakeRepo returns a minimal *config.Repo suitable for installWebhookOnce in
// tests that only exercise the disabled/unknown branches (no real EnsureWebhook
// is called because the function returns before consulting the config).
func fakeRepo(name string) *config.Repo {
	return &config.Repo{Name: name, Config: &config.Config{}}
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

// TestMarkDirtyFromWebhookSuppressesSelfAuthoredIssues covers the #630 fix:
// an "issues" delivery whose sender matches the loop's PAT identity (the
// authLogin the daemon resolved once via Tracker.AuthenticatedLogin) must not
// mark the issue dirty — the write-through path already applied the mutation
// in the mirror. Everyone else's delivery, and every non-issues event, still
// enqueues a reconcile.
func TestMarkDirtyFromWebhookSuppressesSelfAuthoredIssues(t *testing.T) {
	newRegistryWithMirror := func(t *testing.T, authLogin string) (*mirrorRegistry, *forgemirror.Mirror) {
		t.Helper()
		r := newMirrorRegistry(context.Background(), t.TempDir(), nil, "", "")
		m, err := forgemirror.Open(filepath.Join(t.TempDir(), "forge.db"))
		if err != nil {
			t.Fatalf("Open mirror: %v", err)
		}
		t.Cleanup(func() { _ = m.Close() })
		r.loops["demo"] = &loopMirror{mirror: m, authLogin: authLogin}
		return r, m
	}
	issueEv := webhook.Event{Provider: webhook.GitHub, Name: "issues", Relevant: true}
	commentEv := webhook.Event{Provider: webhook.GitHub, Name: "issue_comment", Relevant: true}

	t.Run("bot's own issues event is skipped", func(t *testing.T) {
		r, m := newRegistryWithMirror(t, "guettlibot")
		body := []byte(`{"action":"labeled","issue":{"number":42},"sender":{"login":"guettlibot"}}`)
		r.MarkDirtyFromWebhook("demo", issueEv, body)
		dirty, err := m.IsDirty(forgemirror.IssueKey(42))
		if err != nil {
			t.Fatalf("IsDirty: %v", err)
		}
		if dirty {
			t.Fatalf("self-authored issues event still marked issue dirty; suppression missed")
		}
	})

	t.Run("bot's own issues opened event still marks dirty (#663)", func(t *testing.T) {
		r, m := newRegistryWithMirror(t, "guettlibot")
		body := []byte(`{"action":"opened","issue":{"number":142},"sender":{"login":"guettlibot"}}`)
		r.MarkDirtyFromWebhook("demo", issueEv, body)
		dirty, err := m.IsDirty(forgemirror.IssueKey(142))
		if err != nil {
			t.Fatalf("IsDirty: %v", err)
		}
		if !dirty {
			t.Fatalf("self-authored opened event was suppressed; a fresh issue has no mirror row and stays invisible to the sweep (#663)")
		}
	})

	t.Run("bot's own issues reopened event is still suppressed", func(t *testing.T) {
		// A reopened issue already has a mirror row from its original open, so
		// the #630 suppression still applies — only the fresh "opened" is exempt.
		r, m := newRegistryWithMirror(t, "guettlibot")
		body := []byte(`{"action":"reopened","issue":{"number":143},"sender":{"login":"guettlibot"}}`)
		r.MarkDirtyFromWebhook("demo", issueEv, body)
		dirty, _ := m.IsDirty(forgemirror.IssueKey(143))
		if dirty {
			t.Fatalf("reopened event should stay suppressed for the bot's own PAT; got dirty")
		}
	})

	t.Run("bot's own GitLab issue open event still marks dirty (#663)", func(t *testing.T) {
		r, m := newRegistryWithMirror(t, "guettlibot")
		glEv := webhook.Event{Provider: webhook.GitLab, Name: "issue", Relevant: true}
		body := []byte(`{"object_attributes":{"iid":144,"action":"open"},"user":{"username":"guettlibot"}}`)
		r.MarkDirtyFromWebhook("demo", glEv, body)
		dirty, _ := m.IsDirty(forgemirror.IssueKey(144))
		if !dirty {
			t.Fatalf("self-authored GitLab issue/open was suppressed; a fresh issue stays invisible to the sweep (#663)")
		}
	})

	t.Run("bot's own event with different-cased login is skipped", func(t *testing.T) {
		r, m := newRegistryWithMirror(t, "guettlibot")
		body := []byte(`{"action":"labeled","issue":{"number":43},"sender":{"login":"GuettliBot"}}`)
		r.MarkDirtyFromWebhook("demo", issueEv, body)
		dirty, _ := m.IsDirty(forgemirror.IssueKey(43))
		if dirty {
			t.Fatalf("case-only difference was not treated as self-authored")
		}
	})

	t.Run("someone else's issues event still marks dirty", func(t *testing.T) {
		r, m := newRegistryWithMirror(t, "guettlibot")
		body := []byte(`{"action":"labeled","issue":{"number":44},"sender":{"login":"human-user"}}`)
		r.MarkDirtyFromWebhook("demo", issueEv, body)
		dirty, err := m.IsDirty(forgemirror.IssueKey(44))
		if err != nil {
			t.Fatalf("IsDirty: %v", err)
		}
		if !dirty {
			t.Fatalf("external issues event was not marked dirty")
		}
	})

	t.Run("event without sender falls through to normal reconcile", func(t *testing.T) {
		r, m := newRegistryWithMirror(t, "guettlibot")
		body := []byte(`{"action":"labeled","issue":{"number":45}}`)
		r.MarkDirtyFromWebhook("demo", issueEv, body)
		dirty, _ := m.IsDirty(forgemirror.IssueKey(45))
		if !dirty {
			t.Fatalf("sender-less event must fall through to MarkDirty; got clean")
		}
	})

	t.Run("unresolved auth login disables the suppression", func(t *testing.T) {
		r, m := newRegistryWithMirror(t, "")
		body := []byte(`{"action":"labeled","issue":{"number":46},"sender":{"login":"guettlibot"}}`)
		r.MarkDirtyFromWebhook("demo", issueEv, body)
		dirty, _ := m.IsDirty(forgemirror.IssueKey(46))
		if !dirty {
			t.Fatalf("unresolved authLogin should mean no suppression; got clean")
		}
	})

	t.Run("comment event by the bot still marks the comments key dirty", func(t *testing.T) {
		r, m := newRegistryWithMirror(t, "guettlibot")
		body := []byte(`{"issue":{"number":47},"sender":{"login":"guettlibot"}}`)
		r.MarkDirtyFromWebhook("demo", commentEv, body)
		if dirty, _ := m.IsDirty(forgemirror.CommentsKey("issue", 47)); !dirty {
			t.Fatalf("suppression must be scoped to issues events; comments event was skipped too")
		}
	})

	t.Run("unknown loop is a no-op", func(t *testing.T) {
		r := newMirrorRegistry(context.Background(), t.TempDir(), nil, "", "")
		// no panic, no side effect: mirror lookup returns nil.
		r.MarkDirtyFromWebhook("unknown", issueEv, []byte(`{"issue":{"number":1}}`))
	})
}

// TestResolveAuthLoginOnceStoresLogin verifies the async fetch path: on the
// first trackerFor call the registry calls Tracker.AuthenticatedLogin and
// caches the returned login on the loopMirror so subsequent webhook deliveries
// can compare against it.
func TestResolveAuthLoginOnceStoresLogin(t *testing.T) {
	r := newMirrorRegistry(context.Background(), t.TempDir(), nil, "", "")
	done := make(chan struct{})
	tr := &fakeAuthTracker{login: "guettlibot", done: done}
	lm := &loopMirror{tr: tr}
	r.loops["demo"] = lm
	r.resolveAuthLoginOnce(lm, "demo")
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("AuthenticatedLogin was never called")
	}
	// Give the goroutine a moment to store the result under r.mu after
	// signalling done — the fetcher writes after closing done, so a tiny
	// deadline-bounded poll is safer than an unbounded sleep.
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if got := r.authenticatedLoginFor("demo"); got == "guettlibot" {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("authenticatedLoginFor(demo) = %q, want guettlibot", r.authenticatedLoginFor("demo"))
}

// fakeAuthTracker is a minimal Tracker that only implements AuthenticatedLogin
// (the fields resolveAuthLoginOnce touches). Every other Tracker method
// panics — none are called in the tests that use it.
type fakeAuthTracker struct {
	tracker.Tracker // panics on any unimplemented call — none of the tests reach one
	login           string
	done            chan struct{}
}

func (f *fakeAuthTracker) AuthenticatedLogin(context.Context) (string, error) {
	defer close(f.done)
	return f.login, nil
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
			// Probe directly: avoid building a full *config.Repo / tracker.New
			// detour just to exercise the disabled branch.
			r.installWebhookOnce(context.Background(), lm, fakeRepo("demo"))
			if lm.webhookOK {
				t.Fatalf("webhookOK=true, want false")
			}
			if !strings.Contains(lm.webhookReason, tc.wantSubstr) {
				t.Fatalf("webhookReason=%q, want substring %q", lm.webhookReason, tc.wantSubstr)
			}
		})
	}
}
