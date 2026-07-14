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

// TestChatDisabledByDefault covers the omitted `chat:` block: the feature
// must stay fully off so existing loop configs upgrade behaviour-preserving.
func TestChatDisabledByDefault(t *testing.T) {
	path := writeTemp(t, `
repoURL: https://github.com/guettli/agentloop
usernames: [guettli]
`)
	c, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c.Chat.Enabled {
		t.Errorf("Chat.Enabled = true, want false when chat block is omitted")
	}
	if c.Chat != (ChatConfig{}) {
		t.Errorf("Chat = %+v, want zero value when block omitted", c.Chat)
	}
}

// TestChatEnabledAppliesDefaults proves an operator only has to opt in;
// the defaults for the runtime knobs fill in without further ceremony.
func TestChatEnabledAppliesDefaults(t *testing.T) {
	path := writeTemp(t, `
repoURL: https://github.com/guettli/agentloop
usernames: [guettli]
chat:
  enabled: true
`)
	c, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !c.Chat.Enabled {
		t.Fatalf("Chat.Enabled = false, want true")
	}
	if c.Chat.IdleTimeout != DefaultChatIdleTimeout {
		t.Errorf("Chat.IdleTimeout = %s, want %s", c.Chat.IdleTimeout, DefaultChatIdleTimeout)
	}
	if c.Chat.MaxRunSeconds != DefaultChatMaxRunSeconds {
		t.Errorf("Chat.MaxRunSeconds = %d, want %d", c.Chat.MaxRunSeconds, DefaultChatMaxRunSeconds)
	}
	if c.Chat.MaxConcurrent != DefaultChatMaxConcurrent {
		t.Errorf("Chat.MaxConcurrent = %d, want %d", c.Chat.MaxConcurrent, DefaultChatMaxConcurrent)
	}
	if c.Chat.CanUpdateIssue {
		t.Errorf("Chat.CanUpdateIssue = true, want false by default")
	}
}

func TestChatFullOverride(t *testing.T) {
	path := writeTemp(t, `
repoURL: https://github.com/guettli/agentloop
usernames: [guettli]
chat:
  enabled: true
  idleTimeout: 5m
  maxRunSeconds: 600
  maxConcurrent: 2
  canUpdateIssue: true
`)
	c, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c.Chat.IdleTimeout != 5*time.Minute {
		t.Errorf("Chat.IdleTimeout = %s, want 5m", c.Chat.IdleTimeout)
	}
	if c.Chat.MaxRunSeconds != 600 {
		t.Errorf("Chat.MaxRunSeconds = %d, want 600", c.Chat.MaxRunSeconds)
	}
	if c.Chat.MaxConcurrent != 2 {
		t.Errorf("Chat.MaxConcurrent = %d, want 2", c.Chat.MaxConcurrent)
	}
	if !c.Chat.CanUpdateIssue {
		t.Errorf("Chat.CanUpdateIssue = false, want true")
	}
}

// TestChatDisabledFieldsAreNotValidated ensures the runtime invariants
// only bite when the block is actually turned on. A loop that carries a
// disabled block (e.g. left over from an experiment) must still load.
func TestChatDisabledFieldsAreNotValidated(t *testing.T) {
	path := writeTemp(t, `
repoURL: https://github.com/guettli/agentloop
usernames: [guettli]
chat:
  enabled: false
  idleTimeout: 0s
`)
	c, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c.Chat.Enabled {
		t.Errorf("Chat.Enabled = true, want false")
	}
	// Explicit override of a single field survives even when the block is
	// disabled — the field value is preserved verbatim.
	if c.Chat.IdleTimeout != 0 {
		t.Errorf("Chat.IdleTimeout = %s, want 0 (operator wrote 0s)", c.Chat.IdleTimeout)
	}
}

func TestChatIdleTimeoutZeroFails(t *testing.T) {
	path := writeTemp(t, `
repoURL: https://github.com/guettli/agentloop
usernames: [guettli]
chat:
  enabled: true
  idleTimeout: 0s
`)
	_, err := Load(path)
	if err == nil || !strings.Contains(err.Error(), "chat.idleTimeout") {
		t.Fatalf("expected chat.idleTimeout validation error, got: %v", err)
	}
}

func TestChatIdleTimeoutUnparseableFails(t *testing.T) {
	path := writeTemp(t, `
repoURL: https://github.com/guettli/agentloop
usernames: [guettli]
chat:
  enabled: true
  idleTimeout: not-a-duration
`)
	_, err := Load(path)
	if err == nil || !strings.Contains(err.Error(), "chat.idleTimeout") {
		t.Fatalf("expected chat.idleTimeout parse error, got: %v", err)
	}
}

func TestChatMaxRunSecondsMustExceedIdleTimeout(t *testing.T) {
	path := writeTemp(t, `
repoURL: https://github.com/guettli/agentloop
usernames: [guettli]
chat:
  enabled: true
  idleTimeout: 10m
  maxRunSeconds: 300
`)
	_, err := Load(path)
	if err == nil || !strings.Contains(err.Error(), "chat.maxRunSeconds") {
		t.Fatalf("expected chat.maxRunSeconds ordering error, got: %v", err)
	}
}

func TestChatMaxConcurrentZeroFails(t *testing.T) {
	path := writeTemp(t, `
repoURL: https://github.com/guettli/agentloop
usernames: [guettli]
chat:
  enabled: true
  maxConcurrent: 0
`)
	_, err := Load(path)
	if err == nil || !strings.Contains(err.Error(), "chat.maxConcurrent") {
		t.Fatalf("expected chat.maxConcurrent validation error, got: %v", err)
	}
}

func TestChatUnknownFieldFails(t *testing.T) {
	path := writeTemp(t, `
repoURL: https://github.com/guettli/agentloop
usernames: [guettli]
chat:
  enabled: true
  bogus: 42
`)
	_, err := Load(path)
	if err == nil || !strings.Contains(err.Error(), "bogus") {
		t.Fatalf("expected unknown-field error inside chat block, got: %v", err)
	}
}

// TestChatMarshalRoundTripEnabled proves an exported config carries the
// chat block so `agentloop config export` produces a document that reloads
// with the same runtime settings.
func TestChatMarshalRoundTripEnabled(t *testing.T) {
	src := &Config{
		RepoURL:          "https://github.com/guettli/agentloop",
		Usernames:        []string{"guettli"},
		RateLimitWindow:  DefaultRateLimitWindow,
		RateLimitMax:     DefaultRateLimitMax,
		DefaultPrompts:   true,
		IdleAlertWindow:  DefaultIdleAlertWindow,
		StuckAlertWindow: DefaultStuckAlertWindow,
		Chat: ChatConfig{
			Enabled:        true,
			IdleTimeout:    5 * time.Minute,
			MaxRunSeconds:  600,
			MaxConcurrent:  2,
			CanUpdateIssue: true,
		},
	}
	src.ApplyDefaults()
	if err := src.Validate(); err != nil {
		t.Fatalf("source Validate: %v", err)
	}
	body, err := src.Marshal()
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if !strings.Contains(string(body), "chat:") {
		t.Fatalf("marshalled config missing chat block:\n%s", body)
	}
	path := writeTemp(t, string(body))
	got, err := Load(path)
	if err != nil {
		t.Fatalf("Load roundtrip: %v\n---\n%s", err, body)
	}
	if got.Chat != src.Chat {
		t.Errorf("Chat roundtrip mismatch:\n got  = %+v\n want = %+v", got.Chat, src.Chat)
	}
}

// TestChatMarshalOmitsBlockWhenDisabled ensures an untouched Chat block
// does not clutter exports of loops that never opted in.
func TestChatMarshalOmitsBlockWhenDisabled(t *testing.T) {
	src := &Config{
		RepoURL:          "https://github.com/guettli/agentloop",
		Usernames:        []string{"guettli"},
		RateLimitWindow:  DefaultRateLimitWindow,
		RateLimitMax:     DefaultRateLimitMax,
		DefaultPrompts:   true,
		IdleAlertWindow:  DefaultIdleAlertWindow,
		StuckAlertWindow: DefaultStuckAlertWindow,
	}
	src.ApplyDefaults()
	body, err := src.Marshal()
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if strings.Contains(string(body), "chat:") {
		t.Fatalf("marshalled config should omit disabled chat block, got:\n%s", body)
	}
}
