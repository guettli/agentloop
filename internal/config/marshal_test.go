package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestConfigMarshalRoundTrip renders a Config to YAML and loads it back to
// verify Marshal produces something Load accepts and the semantically
// meaningful fields survive the trip. Fields at their default value are
// intentionally elided; the load path re-applies them.
func TestConfigMarshalRoundTrip(t *testing.T) {
	c := &Config{
		RepoURL:              "https://github.com/guettli/agentloop",
		Usernames:            []string{"guettli"},
		BotUsernames:         []string{"forgejo-actions"},
		BotUsername:          "agentloop-bot",
		ExclusionLabels:      []string{"NeedSupervisor"},
		HeadBranch:           "develop",
		RateLimitWindow:      45 * time.Minute,
		RateLimitMax:         5,
		DefaultPrompts:       false,
		SupervisorNotifyURLs: []string{"generic://example.com/hook"},
		IdleAlertWindow:      2 * time.Hour,
		StuckAlertWindow:     45 * time.Minute,
		WebhookSecret:        "this-is-a-long-secret",
		WorkerImage:          "ghcr.io/example/img:latest",
		Devcontainer:         true,
	}
	data, err := c.Marshal()
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if !strings.HasPrefix(string(data), SchemaHeader) {
		n := len(data)
		if n > 60 {
			n = 60
		}
		t.Errorf("Marshal output should start with SchemaHeader, got prefix %q", string(data[:n]))
	}

	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	loaded, err := Load(path)
	if err != nil {
		t.Fatalf("Load(marshaled): %v\n---\n%s", err, string(data))
	}
	if loaded.RepoURL != c.RepoURL {
		t.Errorf("RepoURL = %q, want %q", loaded.RepoURL, c.RepoURL)
	}
	if loaded.HeadBranch != c.HeadBranch {
		t.Errorf("HeadBranch = %q, want %q", loaded.HeadBranch, c.HeadBranch)
	}
	if loaded.RateLimitWindow != c.RateLimitWindow || loaded.RateLimitMax != c.RateLimitMax {
		t.Errorf("rate limits = %s/%d, want %s/%d",
			loaded.RateLimitWindow, loaded.RateLimitMax, c.RateLimitWindow, c.RateLimitMax)
	}
	if loaded.DefaultPrompts {
		t.Errorf("DefaultPrompts should stay false through round-trip")
	}
	if !loaded.Devcontainer {
		t.Errorf("Devcontainer should stay true through round-trip")
	}
	if loaded.WebhookSecret != c.WebhookSecret {
		t.Errorf("WebhookSecret dropped by round-trip")
	}
	if len(loaded.SupervisorNotifyURLs) != 1 {
		t.Errorf("SupervisorNotifyURLs lost")
	}
}

// TestConfigMarshalOmitsDefaults verifies that a Config carrying nothing but
// package defaults yields a document whose only meaningful fields are the
// required ones. Anything at its default should be elided so an operator's
// config stays close to what they wrote.
func TestConfigMarshalOmitsDefaults(t *testing.T) {
	c := &Config{
		RepoURL:         "https://github.com/guettli/agentloop",
		Usernames:       []string{"guettli"},
		HeadBranch:      DefaultHeadBranch,
		RateLimitWindow: DefaultRateLimitWindow,
		RateLimitMax:    DefaultRateLimitMax,
		DefaultPrompts:  true,
		IdleAlertWindow: DefaultIdleAlertWindow,
	}
	data, err := c.Marshal()
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	s := string(data)
	if strings.Contains(s, "headBranch:") {
		t.Errorf("default headBranch should be omitted, got:\n%s", s)
	}
	if strings.Contains(s, "rateLimitWindow:") || strings.Contains(s, "rateLimitMax:") {
		t.Errorf("default rate limits should be omitted, got:\n%s", s)
	}
	if strings.Contains(s, "idleAlertWindow:") {
		t.Errorf("default idleAlertWindow should be omitted, got:\n%s", s)
	}
	if strings.Contains(s, "defaultPrompts:") {
		t.Errorf("defaultPrompts=true (the default) should be omitted, got:\n%s", s)
	}
}

// TestConfigValidateExposesInternalRules confirms that the exported
// Validate wrapper enforces the same rules Load does — required fields,
// positive rate-limit values, non-negative alert windows.
func TestConfigValidateExposesInternalRules(t *testing.T) {
	base := Config{
		RepoURL:         "https://example.com",
		Usernames:       []string{"guettli"},
		RateLimitWindow: DefaultRateLimitWindow,
		RateLimitMax:    DefaultRateLimitMax,
		IdleAlertWindow: DefaultIdleAlertWindow,
	}
	if err := base.Validate(); err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}

	c := base
	c.RepoURL = ""
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "repoURL") {
		t.Errorf("missing repoURL should error, got: %v", err)
	}

	c = base
	c.Usernames = nil
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "usernames") {
		t.Errorf("empty usernames should error, got: %v", err)
	}

	c = base
	c.RateLimitMax = 0
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "rateLimitMax") {
		t.Errorf("zero rateLimitMax should error, got: %v", err)
	}

	c = base
	c.IdleAlertWindow = -1 * time.Second
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "idleAlertWindow") {
		t.Errorf("negative idleAlertWindow should error, got: %v", err)
	}
}

// TestConfigApplyDefaultsFillsHeadBranch confirms the exported wrapper
// fills unset headBranch with the package default. This mirrors what the
// configdb loader does when rehydrating a Config from SQLite.
func TestConfigApplyDefaultsFillsHeadBranch(t *testing.T) {
	c := &Config{RepoURL: "https://example.com", Usernames: []string{"guettli"}}
	c.ApplyDefaults()
	if c.HeadBranch != DefaultHeadBranch {
		t.Errorf("HeadBranch = %q after ApplyDefaults, want %q", c.HeadBranch, DefaultHeadBranch)
	}
	// ApplyDefaults only fills empty fields — a value set by the operator stays.
	c2 := &Config{RepoURL: "https://example.com", Usernames: []string{"guettli"}, HeadBranch: "develop"}
	c2.ApplyDefaults()
	if c2.HeadBranch != "develop" {
		t.Errorf("HeadBranch = %q after ApplyDefaults, want %q (operator value preserved)", c2.HeadBranch, "develop")
	}
}
