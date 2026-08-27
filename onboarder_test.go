package main

import (
	"bytes"
	"context"
	"log"
	"strings"
	"testing"

	"github.com/guettli/agentloop/internal/config"
)

// TestNewRepoOnboarderReturnsNonNil pins the shape: daemon.go's wiring depends
// on the returned RepoOnboarder being non-nil so the handler runs it.
func TestNewRepoOnboarderReturnsNonNil(t *testing.T) {
	if newRepoOnboarder("", "", nil) == nil {
		t.Fatal("newRepoOnboarder returned nil; POST /api/v1/repos would silently skip onboarding")
	}
}

// TestEnsureWebhookForRepoSkipsWhenDisabled covers the three "auto-install
// disabled" branches: unset secret, unset base URL, both unset. Each is a
// non-fatal skip so the row is still created; a log line explains what the
// operator needs to set. This mirrors ensureWebhookInstalled (mirrors.go) so the
// inline "add repo" path describes the same footgun the boot path already does.
func TestEnsureWebhookForRepoSkipsWhenDisabled(t *testing.T) {
	repo := &config.Repo{Name: "demo", Config: &config.Config{RepoURL: "https://example.com/x/y"}}
	cases := []struct {
		name, secret, base string
		wantLogSubstr      string
	}{
		{"secret-and-base-unset", "", "", "AGENTLOOP_WEBHOOK_SECRET unset and no webhook-base-url"},
		{"secret-unset", "", "https://agentloop.example.com", "AGENTLOOP_WEBHOOK_SECRET unset"},
		{"base-unset", "s3cret-longer-than-16-chars", "", "no webhook-base-url"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			prev := log.Writer()
			log.SetOutput(&buf)
			t.Cleanup(func() { log.SetOutput(prev) })
			if err := ensureWebhookForRepo(context.Background(), repo, tc.base, tc.secret); err != nil {
				t.Fatalf("ensureWebhookForRepo err=%v, want nil for the disabled branch", err)
			}
			if !strings.Contains(buf.String(), tc.wantLogSubstr) {
				t.Errorf("log missing %q\n--- got ---\n%s", tc.wantLogSubstr, buf.String())
			}
		})
	}
}

// TestEnsureWebhookForRepoWrapsInstallerErrorWithDeliveryURL pins that when
// the auto-install is enabled but the install itself fails, the returned
// error carries the delivery URL context — so the operator's 502 body names
// where the hook would have landed. An unparseable repoURL is the simplest
// deterministic failure that reaches EnsureWebhook without depending on env
// vars, DNS or the network.
func TestEnsureWebhookForRepoWrapsInstallerErrorWithDeliveryURL(t *testing.T) {
	repo := &config.Repo{
		Name:   "demo",
		Config: &config.Config{RepoURL: "not-a-url"},
	}
	err := ensureWebhookForRepo(context.Background(), repo,
		"https://agentloop.example.com", "daemon-wide-secret-longer-than-16")
	if err == nil {
		t.Fatal("expected an error when the repoURL cannot be parsed")
	}
	if !strings.Contains(err.Error(), "install webhook") {
		t.Errorf("error missing 'install webhook' context: %v", err)
	}
	// The wrapping must carry both the source repo URL and the delivery URL
	// so the operator can tell at a glance which hook failed and where.
	if !strings.Contains(err.Error(), "agentloop.example.com/webhooks/demo") {
		t.Errorf("error missing delivery URL context: %v", err)
	}
}

// TestNewRepoOnboarderSurfacesTrackerBuildFailure pins the earliest failure
// mode: an unparseable repoURL comes back verbatim to the handler so POST
// /api/v1/repos can surface it in the 502 body. An unparseable URL fails
// deterministically in forges.ParseRepoURL, before any env vars, DNS or
// network are consulted.
func TestNewRepoOnboarderSurfacesTrackerBuildFailure(t *testing.T) {
	onboarder := newRepoOnboarder("https://agentloop.example.com", "daemon-secret-longer-than-16", nil)
	repo := &config.Repo{
		Name:   "demo",
		Config: &config.Config{RepoURL: "not-a-url"},
	}
	err := onboarder(context.Background(), repo, "")
	if err == nil {
		t.Fatal("expected an error from a repo whose URL cannot be parsed")
	}
	if !strings.Contains(err.Error(), "bind tracker") {
		t.Errorf("error missing 'bind tracker' context: %v", err)
	}
}
