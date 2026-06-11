package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeTemp(t *testing.T, content string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadValid(t *testing.T) {
	path := writeTemp(t, `
repoURL: https://github.com/guettli/agentloop
usernames:
  - guettli
  - alice
exclusionLabels:
  - NeedSupervisor
headBranch: develop
`)
	c, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c.RepoURL != "https://github.com/guettli/agentloop" {
		t.Errorf("RepoURL = %q", c.RepoURL)
	}
	if len(c.Usernames) != 2 {
		t.Errorf("Usernames = %v", c.Usernames)
	}
	if c.HeadBranch != "develop" {
		t.Errorf("HeadBranch = %q", c.HeadBranch)
	}
	if len(c.ExclusionLabels) != 1 || c.ExclusionLabels[0] != "NeedSupervisor" {
		t.Errorf("ExclusionLabels = %v", c.ExclusionLabels)
	}
}

func TestWorkerImageParsed(t *testing.T) {
	path := writeTemp(t, `
repoURL: https://github.com/guettli/agentloop
usernames: [guettli]
workerImage: ghcr.io/guettli/agentloop-dev:latest
`)
	c, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c.WorkerImage != "ghcr.io/guettli/agentloop-dev:latest" {
		t.Errorf("WorkerImage = %q", c.WorkerImage)
	}
}

func TestWorkerImageDefaultsEmpty(t *testing.T) {
	path := writeTemp(t, `
repoURL: https://github.com/guettli/agentloop
usernames: [guettli]
`)
	c, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c.WorkerImage != "" {
		t.Errorf("WorkerImage should default empty (use template image), got %q", c.WorkerImage)
	}
}

func TestDevcontainerParsed(t *testing.T) {
	path := writeTemp(t, `
repoURL: https://github.com/guettli/agentloop
usernames: [guettli]
devcontainer: true
`)
	c, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !c.Devcontainer {
		t.Errorf("Devcontainer = false, want true")
	}
}

func TestDevcontainerDefaultsFalse(t *testing.T) {
	path := writeTemp(t, `
repoURL: https://github.com/guettli/agentloop
usernames: [guettli]
`)
	c, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c.Devcontainer {
		t.Errorf("Devcontainer should default false")
	}
}

func TestHeadBranchDefault(t *testing.T) {
	path := writeTemp(t, `
repoURL: https://github.com/guettli/agentloop
usernames: [guettli]
`)
	c, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c.HeadBranch != DefaultHeadBranch {
		t.Errorf("HeadBranch = %q, want %q", c.HeadBranch, DefaultHeadBranch)
	}
}

// Operators who do not set rateLimitWindow / rateLimitMax must get the
// pre-existing 10 starts/hour ceiling, so an upgrade is behaviour-preserving.
func TestRateLimitDefaults(t *testing.T) {
	path := writeTemp(t, `
repoURL: https://github.com/guettli/agentloop
usernames: [guettli]
`)
	c, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c.RateLimitWindow != DefaultRateLimitWindow {
		t.Errorf("RateLimitWindow = %s, want %s", c.RateLimitWindow, DefaultRateLimitWindow)
	}
	if c.RateLimitMax != DefaultRateLimitMax {
		t.Errorf("RateLimitMax = %d, want %d", c.RateLimitMax, DefaultRateLimitMax)
	}
}

func TestRateLimitOverride(t *testing.T) {
	path := writeTemp(t, `
repoURL: https://github.com/guettli/agentloop
usernames: [guettli]
rateLimitWindow: 30m
rateLimitMax: 3
`)
	c, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c.RateLimitWindow != 30*time.Minute {
		t.Errorf("RateLimitWindow = %s, want 30m", c.RateLimitWindow)
	}
	if c.RateLimitMax != 3 {
		t.Errorf("RateLimitMax = %d, want 3", c.RateLimitMax)
	}
}

func TestRateLimitWindowUnparseableFails(t *testing.T) {
	path := writeTemp(t, `
repoURL: https://github.com/guettli/agentloop
usernames: [guettli]
rateLimitWindow: not-a-duration
`)
	_, err := Load(path)
	if err == nil || !strings.Contains(err.Error(), "rateLimitWindow") {
		t.Fatalf("expected rateLimitWindow parse error, got: %v", err)
	}
}

func TestRateLimitMaxZeroFails(t *testing.T) {
	path := writeTemp(t, `
repoURL: https://github.com/guettli/agentloop
usernames: [guettli]
rateLimitMax: 0
`)
	_, err := Load(path)
	if err == nil || !strings.Contains(err.Error(), "rateLimitMax") {
		t.Fatalf("expected rateLimitMax validation error, got: %v", err)
	}
}

func TestRateLimitWindowZeroFails(t *testing.T) {
	path := writeTemp(t, `
repoURL: https://github.com/guettli/agentloop
usernames: [guettli]
rateLimitWindow: 0s
`)
	_, err := Load(path)
	if err == nil || !strings.Contains(err.Error(), "rateLimitWindow") {
		t.Fatalf("expected rateLimitWindow validation error, got: %v", err)
	}
}

func TestUnknownFieldFails(t *testing.T) {
	path := writeTemp(t, `
repoURL: https://github.com/guettli/agentloop
usernames: [guettli]
bogusField: 42
`)
	_, err := Load(path)
	if err == nil {
		t.Fatal("expected error for unknown field, got nil")
	}
	if !strings.Contains(err.Error(), "bogusField") {
		t.Errorf("error should mention the unknown field, got: %v", err)
	}
}

func TestMissingRepoURLFails(t *testing.T) {
	path := writeTemp(t, `
usernames: [guettli]
`)
	_, err := Load(path)
	if err == nil || !strings.Contains(err.Error(), "repoURL") {
		t.Fatalf("expected repoURL error, got: %v", err)
	}
}

func TestMissingUsernamesFails(t *testing.T) {
	path := writeTemp(t, `
repoURL: https://github.com/guettli/agentloop
`)
	_, err := Load(path)
	if err == nil || !strings.Contains(err.Error(), "usernames") {
		t.Fatalf("expected usernames error, got: %v", err)
	}
}

func TestDefaultPromptsTrueByDefault(t *testing.T) {
	path := writeTemp(t, `
repoURL: https://github.com/guettli/agentloop
usernames: [guettli]
`)
	c, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !c.DefaultPrompts {
		t.Errorf("DefaultPrompts should default to true")
	}
}

func TestDefaultPromptsExplicitFalse(t *testing.T) {
	path := writeTemp(t, `
repoURL: https://github.com/guettli/agentloop
usernames: [guettli]
defaultPrompts: false
`)
	c, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c.DefaultPrompts {
		t.Errorf("DefaultPrompts should be false when explicitly set")
	}
}

func TestSupervisorNotifyURLsParsed(t *testing.T) {
	path := writeTemp(t, `
repoURL: https://github.com/guettli/agentloop
usernames: [guettli]
supervisorNotifyURLs:
  - smtp://user:pass@smtp.example.com:587/?from=a@example.com&to=b@example.com
  - generic://example.com/hook
`)
	c, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(c.SupervisorNotifyURLs) != 2 {
		t.Fatalf("SupervisorNotifyURLs = %v", c.SupervisorNotifyURLs)
	}
}

func TestSupervisorNotifyURLsInvalidFails(t *testing.T) {
	path := writeTemp(t, `
repoURL: https://github.com/guettli/agentloop
usernames: [guettli]
supervisorNotifyURLs:
  - not-a-url
`)
	_, err := Load(path)
	if err == nil || !strings.Contains(err.Error(), "supervisorNotifyURLs") {
		t.Fatalf("expected supervisorNotifyURLs validation error, got: %v", err)
	}
}

func TestIdleAlertWindowDefault(t *testing.T) {
	path := writeTemp(t, `
repoURL: https://github.com/guettli/agentloop
usernames: [guettli]
`)
	c, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c.IdleAlertWindow != DefaultIdleAlertWindow {
		t.Errorf("IdleAlertWindow = %s, want %s", c.IdleAlertWindow, DefaultIdleAlertWindow)
	}
}

func TestIdleAlertWindowOverride(t *testing.T) {
	path := writeTemp(t, `
repoURL: https://github.com/guettli/agentloop
usernames: [guettli]
idleAlertWindow: 30m
`)
	c, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c.IdleAlertWindow != 30*time.Minute {
		t.Errorf("IdleAlertWindow = %s, want 30m", c.IdleAlertWindow)
	}
}

func TestIdleAlertWindowZeroDisables(t *testing.T) {
	path := writeTemp(t, `
repoURL: https://github.com/guettli/agentloop
usernames: [guettli]
idleAlertWindow: 0s
`)
	c, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c.IdleAlertWindow != 0 {
		t.Errorf("IdleAlertWindow = %s, want 0 (disabled)", c.IdleAlertWindow)
	}
}

func TestIdleAlertWindowNegativeFails(t *testing.T) {
	path := writeTemp(t, `
repoURL: https://github.com/guettli/agentloop
usernames: [guettli]
idleAlertWindow: -5m
`)
	_, err := Load(path)
	if err == nil || !strings.Contains(err.Error(), "idleAlertWindow") {
		t.Fatalf("expected idleAlertWindow validation error, got: %v", err)
	}
}

func TestIdleAlertWindowUnparseableFails(t *testing.T) {
	path := writeTemp(t, `
repoURL: https://github.com/guettli/agentloop
usernames: [guettli]
idleAlertWindow: not-a-duration
`)
	_, err := Load(path)
	if err == nil || !strings.Contains(err.Error(), "idleAlertWindow") {
		t.Fatalf("expected idleAlertWindow parse error, got: %v", err)
	}
}

func TestPollConcurrencyDefault(t *testing.T) {
	path := writeTemp(t, `
repoURL: https://github.com/guettli/agentloop
usernames: [guettli]
`)
	c, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c.PollConcurrency != DefaultPollConcurrency {
		t.Errorf("PollConcurrency = %d, want %d", c.PollConcurrency, DefaultPollConcurrency)
	}
}

func TestPollConcurrencyOverride(t *testing.T) {
	path := writeTemp(t, `
repoURL: https://github.com/guettli/agentloop
usernames: [guettli]
pollConcurrency: 8
`)
	c, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c.PollConcurrency != 8 {
		t.Errorf("PollConcurrency = %d, want 8", c.PollConcurrency)
	}
}

func TestPollConcurrencyZeroFails(t *testing.T) {
	path := writeTemp(t, `
repoURL: https://github.com/guettli/agentloop
usernames: [guettli]
pollConcurrency: 0
`)
	_, err := Load(path)
	if err == nil || !strings.Contains(err.Error(), "pollConcurrency") {
		t.Fatalf("expected pollConcurrency validation error, got: %v", err)
	}
}

func TestWebhookSecretInline(t *testing.T) {
	path := writeTemp(t, `
repoURL: https://github.com/guettli/agentloop
usernames: [guettli]
webhookSecret: "this-is-a-long-secret"
`)
	c, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c.WebhookSecret != "this-is-a-long-secret" {
		t.Errorf("WebhookSecret = %q", c.WebhookSecret)
	}
}

func TestWebhookSecretFromEnv(t *testing.T) {
	t.Setenv("AGENTLOOP_TEST_HOOK_SECRET", "env-resolved-secret-xx")
	path := writeTemp(t, `
repoURL: https://github.com/guettli/agentloop
usernames: [guettli]
webhookSecretEnv: AGENTLOOP_TEST_HOOK_SECRET
`)
	c, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c.WebhookSecret != "env-resolved-secret-xx" {
		t.Errorf("WebhookSecret = %q", c.WebhookSecret)
	}
}

func TestWebhookSecretEnvUnsetFails(t *testing.T) {
	t.Setenv("AGENTLOOP_TEST_HOOK_SECRET", "")
	path := writeTemp(t, `
repoURL: https://github.com/guettli/agentloop
usernames: [guettli]
webhookSecretEnv: AGENTLOOP_TEST_HOOK_SECRET
`)
	_, err := Load(path)
	if err == nil || !strings.Contains(err.Error(), "webhookSecretEnv") {
		t.Fatalf("expected webhookSecretEnv error, got: %v", err)
	}
}

func TestWebhookSecretMutuallyExclusive(t *testing.T) {
	path := writeTemp(t, `
repoURL: https://github.com/guettli/agentloop
usernames: [guettli]
webhookSecret: "this-is-a-long-secret"
webhookSecretEnv: AGENTLOOP_TEST_HOOK_SECRET
`)
	_, err := Load(path)
	if err == nil || !strings.Contains(err.Error(), "mutually exclusive") {
		t.Fatalf("expected mutually-exclusive error, got: %v", err)
	}
}

func TestWebhookSecretTooShortFails(t *testing.T) {
	path := writeTemp(t, `
repoURL: https://github.com/guettli/agentloop
usernames: [guettli]
webhookSecret: "short"
`)
	_, err := Load(path)
	if err == nil || !strings.Contains(err.Error(), "webhookSecret") {
		t.Fatalf("expected webhookSecret length error, got: %v", err)
	}
}

func TestBotUsernamesParsed(t *testing.T) {
	path := writeTemp(t, `
repoURL: https://github.com/guettli/agentloop
usernames: [guettli]
botUsernames:
  - forgejo-actions
  - github-actions[bot]
`)
	c, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(c.BotUsernames) != 2 || c.BotUsernames[0] != "forgejo-actions" || c.BotUsernames[1] != "github-actions[bot]" {
		t.Errorf("BotUsernames = %v", c.BotUsernames)
	}
	got := c.AllowedAuthors()
	want := []string{"guettli", "forgejo-actions", "github-actions[bot]"}
	if len(got) != len(want) {
		t.Fatalf("AllowedAuthors = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("AllowedAuthors[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}

func TestBotUsernamesDefaultsEmpty(t *testing.T) {
	path := writeTemp(t, `
repoURL: https://github.com/guettli/agentloop
usernames: [guettli]
`)
	c, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(c.BotUsernames) != 0 {
		t.Errorf("BotUsernames should default empty, got %v", c.BotUsernames)
	}
}

func TestBotUsernamesEmptyEntryFails(t *testing.T) {
	path := writeTemp(t, `
repoURL: https://github.com/guettli/agentloop
usernames: [guettli]
botUsernames:
  - forgejo-actions
  - ""
`)
	_, err := Load(path)
	if err == nil || !strings.Contains(err.Error(), "botUsernames[1]") {
		t.Fatalf("expected empty-botUsername error, got: %v", err)
	}
}

func TestBotUsernamesOverlapWithUsernamesFails(t *testing.T) {
	path := writeTemp(t, `
repoURL: https://github.com/guettli/agentloop
usernames:
  - guettli
  - forgejo-actions
botUsernames:
  - forgejo-actions
`)
	_, err := Load(path)
	if err == nil || !strings.Contains(err.Error(), "forgejo-actions") {
		t.Fatalf("expected overlap rejection, got: %v", err)
	}
}

func TestEmptyUsernameFails(t *testing.T) {
	path := writeTemp(t, `
repoURL: https://github.com/guettli/agentloop
usernames:
  - guettli
  - ""
`)
	_, err := Load(path)
	if err == nil || !strings.Contains(err.Error(), "usernames[1]") {
		t.Fatalf("expected empty-username error, got: %v", err)
	}
}
