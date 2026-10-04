package main

import (
	"context"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/guettli/agentloop/internal/config"
	"github.com/guettli/agentloop/internal/forgemirror"
	"github.com/guettli/agentloop/internal/webhook"
)

// fakeRepo returns a minimal *config.Repo suitable for ensureWebhookInstalled in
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

// TestMarkDirtyFromWebhookSuppressesSelfEchoByState covers issue #810: an
// `issues` delivery is suppressed only when the payload's state matches the
// mirror row's, regardless of who sent it. That preserves the #630 saving on
// the loop's own write-through echoes while letting an operator running
// `gh issue edit` with the bot's own PAT still reach the mirror.
func TestMarkDirtyFromWebhookSuppressesSelfEchoByState(t *testing.T) {
	newRegistryWithMirror := func(t *testing.T) (*mirrorRegistry, *forgemirror.Mirror) {
		t.Helper()
		r := newMirrorRegistry(context.Background(), t.TempDir(), nil, "", "")
		m, err := openSharedTestMirror(t, filepath.Join(t.TempDir(), "forge.db"))
		if err != nil {
			t.Fatalf("Open mirror: %v", err)
		}
		r.loops["demo"] = &loopMirror{mirror: m}
		return r, m
	}
	seedIssue := func(t *testing.T, m *forgemirror.Mirror, row forgemirror.IssueRow) {
		t.Helper()
		if _, err := m.UpsertIssue(row); err != nil {
			t.Fatalf("UpsertIssue: %v", err)
		}
	}
	issueEv := webhook.Event{Provider: webhook.GitHub, Name: "issues", Relevant: true}
	commentEv := webhook.Event{Provider: webhook.GitHub, Name: "issue_comment", Relevant: true}
	updatedAt := time.Date(2026, 7, 13, 9, 18, 24, 0, time.UTC)
	updated := updatedAt.Format(time.RFC3339)

	t.Run("payload matches mirror row: bot's echo dropped (#630)", func(t *testing.T) {
		// The loop's write-through has already applied labels; the delivery
		// carries the same state. Skip — no dirty mark, no tick.
		r, m := newRegistryWithMirror(t)
		seedIssue(t, m, forgemirror.IssueRow{
			Number: 42, State: "open", Title: "t", Body: "b",
			Labels: []string{"loop/code", "automerge"}, UpdatedAt: updatedAt,
		})
		body := []byte(`{"action":"labeled","issue":{"number":42,"title":"t","body":"b","state":"open","updated_at":"` + updated + `","labels":[{"name":"loop/code"},{"name":"automerge"}]},"sender":{"login":"guettlibot"}}`)
		r.MarkDirtyFromWebhook("demo", issueEv, body)
		dirty, err := m.IsDirty(forgemirror.IssueKey(42))
		if err != nil {
			t.Fatalf("IsDirty: %v", err)
		}
		if dirty {
			t.Fatalf("delivery matching the mirror row still marked dirty; #630 saving lost")
		}
	})

	t.Run("bot sender but labels differ: mark dirty (#810 regression test)", func(t *testing.T) {
		// The bot's PAT removed NeedSupervisor externally (`gh issue edit ...
		// --remove-label`). The delivery reports the new label set. The old
		// sender==bot check silently dropped this; the state-based check
		// must not.
		r, m := newRegistryWithMirror(t)
		seedIssue(t, m, forgemirror.IssueRow{
			Number: 807, State: "open",
			Labels:    []string{"NeedSupervisor", "loop/code", "automerge"},
			UpdatedAt: updatedAt.Add(-time.Minute),
		})
		body := []byte(`{"action":"unlabeled","issue":{"number":807,"state":"open","updated_at":"` + updated + `","labels":[{"name":"loop/code"},{"name":"automerge"}]},"sender":{"login":"guettlibot"}}`)
		r.MarkDirtyFromWebhook("demo", issueEv, body)
		dirty, err := m.IsDirty(forgemirror.IssueKey(807))
		if err != nil {
			t.Fatalf("IsDirty: %v", err)
		}
		if !dirty {
			t.Fatalf("real state change under the bot's PAT was dropped; regressed #810")
		}
	})

	t.Run("human sender differing state: mark dirty (unchanged behaviour)", func(t *testing.T) {
		r, m := newRegistryWithMirror(t)
		seedIssue(t, m, forgemirror.IssueRow{
			Number: 44, State: "open",
			Labels:    []string{"loop/code"},
			UpdatedAt: updatedAt.Add(-time.Minute),
		})
		body := []byte(`{"action":"labeled","issue":{"number":44,"state":"open","updated_at":"` + updated + `","labels":[{"name":"loop/code"},{"name":"bug"}]},"sender":{"login":"human-user"}}`)
		r.MarkDirtyFromWebhook("demo", issueEv, body)
		dirty, _ := m.IsDirty(forgemirror.IssueKey(44))
		if !dirty {
			t.Fatalf("external state change was not marked dirty")
		}
	})

	t.Run("no mirror row: mark dirty (opened / never-seen, #663)", func(t *testing.T) {
		// A brand-new issue has no mirror row, so there is nothing to
		// suppress against. The delivery must reach the reconciler even if
		// the bot itself opened it.
		r, m := newRegistryWithMirror(t)
		body := []byte(`{"action":"opened","issue":{"number":142,"state":"open","updated_at":"` + updated + `"},"sender":{"login":"guettlibot"}}`)
		r.MarkDirtyFromWebhook("demo", issueEv, body)
		dirty, _ := m.IsDirty(forgemirror.IssueKey(142))
		if !dirty {
			t.Fatalf("fresh issue with no mirror row was suppressed; regressed #663")
		}
	})

	t.Run("stale payload older than the row: dropped", func(t *testing.T) {
		// An out-of-order or duplicate delivery for state the mirror has
		// already moved past must not trigger a refetch.
		r, m := newRegistryWithMirror(t)
		seedIssue(t, m, forgemirror.IssueRow{
			Number: 45, State: "open",
			Labels:    []string{"loop/code", "loop/plan-in-process"},
			UpdatedAt: updatedAt,
		})
		older := updatedAt.Add(-time.Minute).Format(time.RFC3339)
		body := []byte(`{"action":"labeled","issue":{"number":45,"state":"open","updated_at":"` + older + `","labels":[{"name":"loop/plan"}]}}`)
		r.MarkDirtyFromWebhook("demo", issueEv, body)
		dirty, _ := m.IsDirty(forgemirror.IssueKey(45))
		if dirty {
			t.Fatalf("stale delivery still marked dirty; a late duplicate must not resurrect old state")
		}
	})

	t.Run("payload without a usable snapshot falls back to mark dirty", func(t *testing.T) {
		// Payload without a state field cannot be compared: fall through to
		// today's mark-dirty behaviour rather than guess.
		r, m := newRegistryWithMirror(t)
		seedIssue(t, m, forgemirror.IssueRow{Number: 46, State: "open", Labels: []string{"loop/code"}})
		body := []byte(`{"action":"labeled","issue":{"number":46,"labels":[{"name":"loop/code"}]}}`)
		r.MarkDirtyFromWebhook("demo", issueEv, body)
		dirty, _ := m.IsDirty(forgemirror.IssueKey(46))
		if !dirty {
			t.Fatalf("snapshot-less payload should fall back to MarkDirty; got clean")
		}
	})

	t.Run("comment event by the bot still marks the comments key dirty", func(t *testing.T) {
		// The state-based suppression is scoped to `issues` events. Every
		// other event type still marks its key dirty.
		r, m := newRegistryWithMirror(t)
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

// When the daemon secret / base URL are unset, ensureWebhookInstalled records the
// disabled state on the loopMirror; the runner can then surface it on every
// input issue. Issue #540.
func TestEnsureWebhookInstalledRecordsDisabled(t *testing.T) {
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
			r.ensureWebhookInstalled(context.Background(), lm, fakeRepo("demo"))
			if lm.webhookOK {
				t.Fatalf("webhookOK=true, want false")
			}
			if !strings.Contains(lm.webhookReason, tc.wantSubstr) {
				t.Fatalf("webhookReason=%q, want substring %q", lm.webhookReason, tc.wantSubstr)
			}
		})
	}
}

// A verified delivery beats the auto-install outcome: it proves the hook
// exists, points here and is signed with a secret we accept, whereas the
// install attempt is only a proxy for that. Without this, an expired admin
// token (auto-install 401) makes the SPA warn "no webhook — tick-only" on a
// repo whose webhooks are demonstrably arriving. Issue #964.
func TestWebhookStatusDeliveryOverridesFailedInstall(t *testing.T) {
	r := newMirrorRegistry(context.Background(), t.TempDir(), nil, "", "")
	r.loops["demo"] = &loopMirror{
		webhookOK:     false,
		webhookReason: "auto-install failed: HTTP 401: Bad credentials",
	}

	if ok, _ := r.webhookStatusFor("demo"); ok {
		t.Fatalf("ok=true before any delivery, want the install verdict (false)")
	}

	r.noteWebhookDelivery("demo")

	ok, reason := r.webhookStatusFor("demo")
	if !ok {
		t.Errorf("ok=false after a verified delivery, want true")
	}
	if reason != "" {
		t.Errorf("reason=%q after a verified delivery, want empty", reason)
	}
}

// A delivery for a loop with no mirror built yet still counts: the first tick
// may not have run, but the webhook already reached us. Issue #964.
func TestWebhookStatusDeliveryForLoopWithoutMirror(t *testing.T) {
	r := newMirrorRegistry(context.Background(), t.TempDir(), nil, "", "")
	r.noteWebhookDelivery("demo")
	if ok, _ := r.webhookStatusFor("demo"); !ok {
		t.Fatalf("ok=false, want true for a loop that delivered before its mirror was built")
	}
}

// The proof must survive a restart, or the false warning returns on every
// Pod roll until the next delivery happens to arrive. Issue #964.
func TestWebhookDeliveryRecordSurvivesRestart(t *testing.T) {
	dataDir := t.TempDir()
	first := newMirrorRegistry(context.Background(), dataDir, nil, "", "")
	first.noteWebhookDelivery("demo")

	// Fresh process, same PV: the install failed again (the admin token is
	// still expired) but the persisted delivery record wins.
	second := newMirrorRegistry(context.Background(), dataDir, nil, "", "")
	second.loops["demo"] = &loopMirror{webhookOK: false, webhookReason: "auto-install failed: HTTP 401: Bad credentials"}
	ok, reason := second.webhookStatusFor("demo")
	if !ok || reason != "" {
		t.Fatalf("ok=%v reason=%q after restart, want true and empty", ok, reason)
	}
}

// Past the freshness window the record stops counting, so a hook that was
// deleted in the forge UI does resurface the warning. Issue #964.
func TestWebhookDeliveryRecordExpires(t *testing.T) {
	dataDir := t.TempDir()
	first := newMirrorRegistry(context.Background(), dataDir, nil, "", "")
	first.noteWebhookDelivery("demo")

	second := newMirrorRegistry(context.Background(), dataDir, nil, "", "")
	second.now = func() time.Time { return time.Now().Add(webhookDeliveryTTL + time.Hour) }
	second.loops["demo"] = &loopMirror{webhookOK: false, webhookReason: "auto-install failed: HTTP 401: Bad credentials"}
	ok, reason := second.webhookStatusFor("demo")
	if ok {
		t.Fatalf("ok=true for a delivery older than %v, want false", webhookDeliveryTTL)
	}
	if !strings.Contains(reason, "auto-install failed") {
		t.Fatalf("reason=%q, want the install verdict back", reason)
	}
}

// The on-disk record is refreshed at most hourly: a busy repo delivers dozens
// of webhooks an hour and the file is only read at a 7-day granularity.
// Issue #964.
func TestWebhookDeliveryRecordWriteIsRateLimited(t *testing.T) {
	dataDir := t.TempDir()
	r := newMirrorRegistry(context.Background(), dataDir, nil, "", "")
	base := time.Date(2026, 7, 27, 8, 0, 0, 0, time.UTC)
	r.now = func() time.Time { return base }
	r.noteWebhookDelivery("demo")

	// A second delivery a minute later updates memory but not the file.
	r.now = func() time.Time { return base.Add(time.Minute) }
	r.noteWebhookDelivery("demo")
	if got := r.readDelivery("demo"); !got.Equal(base) {
		t.Errorf("persisted=%v, want the unchanged %v (write should be skipped)", got, base)
	}

	// Past the hour it is refreshed.
	later := base.Add(2 * time.Hour)
	r.now = func() time.Time { return later }
	r.noteWebhookDelivery("demo")
	if got := r.readDelivery("demo"); !got.Equal(later) {
		t.Errorf("persisted=%v, want the refreshed %v", got, later)
	}
}

// --- webhook event set / install policy (issue #1224) ---

func TestWebhookEventSetKeyDistinguishesTheTwoSets(t *testing.T) {
	if webhookEventSetKey(false) == webhookEventSetKey(true) {
		t.Fatal("the two event sets must not share a key, or flipping the flag never re-installs")
	}
}

// installRepo builds a repo whose EnsureWebhook fails locally: the RepoURL
// does not parse, so the installer errors before any network call. That is
// enough to observe the attempt policy without a fake forge.
func installRepo(name string, repoTriggeredJobs bool) *config.Repo {
	return &config.Repo{Name: name, Config: &config.Config{
		RepoURL:           "not-a-valid-repo-url",
		RepoTriggeredJobs: repoTriggeredJobs,
	}}
}

// A failing install must be attempted once per process, not on every tick.
// The shared forge token expiring is a recurring event here, and re-attempting
// every tick means three HTTP calls and an ERROR line per loop, forever.
func TestEnsureWebhookInstalledDoesNotRetryAFailureEveryTick(t *testing.T) {
	ctx := context.Background()
	r := newMirrorRegistry(ctx, t.TempDir(), nil, "https://example.test", "s3cret")
	lm := &loopMirror{}
	repo := installRepo("demo", false)

	r.ensureWebhookInstalled(ctx, lm, repo)
	if lm.webhookOK {
		t.Fatal("precondition: this install is expected to fail")
	}
	first := lm.webhookReason
	if first == "" {
		t.Fatal("precondition: a failure records a reason")
	}

	// Mark the reason so a second attempt is detectable.
	lm.webhookReason = "sentinel"
	r.ensureWebhookInstalled(ctx, lm, repo)
	if lm.webhookReason != "sentinel" {
		t.Errorf("install was re-attempted with unchanged config (reason rewritten to %q)", lm.webhookReason)
	}
}

// ...but flipping RepoTriggeredJobs changes the desired event set, so the hook
// must be re-installed — otherwise a loop that gains the feature keeps a hook
// that never delivers a push, and the docs promise it takes effect next tick.
func TestEnsureWebhookInstalledReattemptsWhenTheEventSetChanges(t *testing.T) {
	ctx := context.Background()
	r := newMirrorRegistry(ctx, t.TempDir(), nil, "https://example.test", "s3cret")
	lm := &loopMirror{}

	r.ensureWebhookInstalled(ctx, lm, installRepo("demo", false))
	lm.webhookReason = "sentinel"

	r.ensureWebhookInstalled(ctx, lm, installRepo("demo", true))
	if lm.webhookReason == "sentinel" {
		t.Error("enabling repo-triggered jobs did not re-attempt the install")
	}

	// And back off again.
	lm.webhookReason = "sentinel2"
	r.ensureWebhookInstalled(ctx, lm, installRepo("demo", false))
	if lm.webhookReason == "sentinel2" {
		t.Error("disabling repo-triggered jobs did not re-attempt the install")
	}
}

// The disabled branch (no daemon secret / base URL) returns before recording an
// attempt, so configuring the secret later must still install.
func TestEnsureWebhookInstalledStillInstallsAfterTheDisabledBranch(t *testing.T) {
	ctx := context.Background()
	lm := &loopMirror{}
	repo := installRepo("demo", false)

	disabled := newMirrorRegistry(ctx, t.TempDir(), nil, "", "")
	disabled.ensureWebhookInstalled(ctx, lm, repo)
	if lm.webhookAttemptedFor != "" {
		t.Fatalf("the disabled branch recorded an attempt: %q", lm.webhookAttemptedFor)
	}

	enabled := newMirrorRegistry(ctx, t.TempDir(), nil, "https://example.test", "s3cret")
	enabled.ensureWebhookInstalled(ctx, lm, repo)
	if lm.webhookAttemptedFor == "" {
		t.Error("install was never attempted once the daemon was configured")
	}
}

// Two concurrent callers must not both run the install: it is list-then-create,
// so a real race could create two hooks. sync.Once used to guarantee this.
func TestEnsureWebhookInstalledSerializesConcurrentCallers(t *testing.T) {
	ctx := context.Background()
	r := newMirrorRegistry(ctx, t.TempDir(), nil, "https://example.test", "s3cret")
	lm := &loopMirror{}
	repo := installRepo("demo", false)

	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r.ensureWebhookInstalled(ctx, lm, repo)
		}()
	}
	wg.Wait()
	if lm.webhookAttemptedFor != webhookEventSetKey(false) {
		t.Errorf("webhookAttemptedFor = %q, want %q", lm.webhookAttemptedFor, webhookEventSetKey(false))
	}
}

// openSharedTestMirror gives a per-loop handle on a shared mirror database
// (issue #1452: one file for all loops, so Open became OpenStore + Loop).
func openSharedTestMirror(t *testing.T, path string) (*forgemirror.Mirror, error) {
	t.Helper()
	st, err := forgemirror.OpenStore(path)
	if err != nil {
		return nil, err
	}
	// The SHARED database is closed once, by the Store -- not per loop handle,
	// which is why forgemirror no longer exposes Mirror.Close (issue #1452).
	t.Cleanup(func() { _ = st.Close() })
	return st.Loop("test"), nil
}
