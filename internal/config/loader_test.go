package config

// This file holds the config.yaml / prompt-file loaders that used to live in
// production code (config.go, repo.go, prompt.go) before issue #839 removed
// the file-based repo layout. They survive as test-only helpers so package
// tests can keep authoring fixtures as YAML text on disk; runtime code paths
// read the same shapes out of the SQLite config DB (internal/configdb) with
// no loader involvement. Keeping these in a _test.go file means
// scripts/deadcode.sh (-test=false) does not treat them as unreachable, and
// no downstream package can accidentally reintroduce a file dependency.

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// configYAML is the strict on-disk shape of config.yaml. Kept separate from
// Config so the duration fields parse from Go duration strings (e.g. "30m")
// rather than yaml's untyped integer/string ambiguity.
type configYAML struct {
	RepoURL              string    `yaml:"repoURL"`
	Usernames            []string  `yaml:"usernames"`
	BotUsernames         []string  `yaml:"botUsernames"`
	BotUsername          string    `yaml:"botUsername"`
	ExclusionLabels      []string  `yaml:"exclusionLabels"`
	HeadBranch           string    `yaml:"headBranch"`
	RateLimitWindow      *string   `yaml:"rateLimitWindow"`
	RateLimitMax         *int      `yaml:"rateLimitMax"`
	DefaultPrompts       *bool     `yaml:"defaultPrompts"`
	SupervisorNotifyURLs []string  `yaml:"supervisorNotifyURLs"`
	IdleAlertWindow      *string   `yaml:"idleAlertWindow"`
	StuckAlertWindow     *string   `yaml:"stuckAlertWindow"`
	WebhookSecret        string    `yaml:"webhookSecret"`
	WebhookSecretEnv     string    `yaml:"webhookSecretEnv"`
	WorkerImage          string    `yaml:"workerImage"`
	Devcontainer         *bool     `yaml:"devcontainer"`
	Chat                 *chatYAML `yaml:"chat"`
}

// chatYAML is the strict on-disk shape of the chat: block; fields mirror
// ChatConfig but the duration is parsed from a Go duration string.
type chatYAML struct {
	Enabled       *bool   `yaml:"enabled"`
	QuestionRoute string  `yaml:"questionRoute"`
	Retention     *string `yaml:"retention"`
}

// Load reads and validates a config.yaml at path. Parsing is strict: unknown
// fields are an error.
func Load(path string) (*Config, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()

	dec := yaml.NewDecoder(f)
	dec.KnownFields(true)

	var y configYAML
	if err := dec.Decode(&y); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}

	c := &Config{
		RepoURL:              y.RepoURL,
		Usernames:            y.Usernames,
		BotUsernames:         y.BotUsernames,
		BotUsername:          y.BotUsername,
		ExclusionLabels:      y.ExclusionLabels,
		HeadBranch:           y.HeadBranch,
		RateLimitWindow:      DefaultRateLimitWindow,
		RateLimitMax:         DefaultRateLimitMax,
		DefaultPrompts:       true,
		SupervisorNotifyURLs: y.SupervisorNotifyURLs,
		IdleAlertWindow:      DefaultIdleAlertWindow,
		StuckAlertWindow:     DefaultStuckAlertWindow,
		WorkerImage:          y.WorkerImage,
	}
	if y.Devcontainer != nil {
		c.Devcontainer = *y.Devcontainer
	}
	if y.DefaultPrompts != nil {
		c.DefaultPrompts = *y.DefaultPrompts
	}
	if y.RateLimitWindow != nil {
		d, err := time.ParseDuration(*y.RateLimitWindow)
		if err != nil {
			return nil, fmt.Errorf("parse %s rateLimitWindow: %w", path, err)
		}
		c.RateLimitWindow = d
	}
	// Pointer-presence (not zero) tells "operator explicitly set this" from
	// "field omitted", so writing rateLimitMax: 0 is surfaced as a validation
	// error rather than silently overridden by the default.
	if y.RateLimitMax != nil {
		c.RateLimitMax = *y.RateLimitMax
	}
	if y.IdleAlertWindow != nil {
		d, err := time.ParseDuration(*y.IdleAlertWindow)
		if err != nil {
			return nil, fmt.Errorf("parse %s idleAlertWindow: %w", path, err)
		}
		c.IdleAlertWindow = d
	}
	if y.StuckAlertWindow != nil {
		d, err := time.ParseDuration(*y.StuckAlertWindow)
		if err != nil {
			return nil, fmt.Errorf("parse %s stuckAlertWindow: %w", path, err)
		}
		c.StuckAlertWindow = d
	}
	if y.Chat != nil {
		if y.Chat.Enabled != nil {
			c.Chat.Enabled = *y.Chat.Enabled
		}
		if y.Chat.QuestionRoute != "" {
			c.Chat.QuestionRoute = y.Chat.QuestionRoute
		}
		if y.Chat.Retention != nil {
			d, err := time.ParseDuration(*y.Chat.Retention)
			if err != nil {
				return nil, fmt.Errorf("parse %s chat.retention: %w", path, err)
			}
			c.Chat.Retention = d
		}
	}
	if y.WebhookSecret != "" && y.WebhookSecretEnv != "" {
		return nil, fmt.Errorf("invalid %s: webhookSecret and webhookSecretEnv are mutually exclusive", path)
	}
	switch {
	case y.WebhookSecret != "":
		c.WebhookSecret = y.WebhookSecret
	case y.WebhookSecretEnv != "":
		c.WebhookSecret = os.Getenv(y.WebhookSecretEnv)
		if c.WebhookSecret == "" {
			return nil, fmt.Errorf("invalid %s: webhookSecretEnv %q is unset or empty", path, y.WebhookSecretEnv)
		}
	}
	c.applyDefaults()
	if err := c.validate(); err != nil {
		return nil, fmt.Errorf("invalid %s: %w", path, err)
	}
	return c, nil
}

// LoadRepo loads and validates one loops/REPO-NAME directory: config.yaml and
// every prompts/*.md file, merging in the built-in plan/code/merge prompts for
// any name the user did not override (unless Config.DefaultPrompts is false).
func LoadRepo(dir string) (*Repo, error) {
	cfg, err := Load(filepath.Join(dir, "config.yaml"))
	if err != nil {
		return nil, err
	}

	promptPaths, err := filepath.Glob(filepath.Join(dir, "prompts", "*.md"))
	if err != nil {
		return nil, err
	}
	sort.Strings(promptPaths)

	var prompts []*Prompt
	builtin := map[string]bool{}
	userNames := map[string]bool{}
	for _, p := range promptPaths {
		prompt, err := LoadPrompt(p)
		if err != nil {
			return nil, err
		}
		userNames[prompt.Name] = true
		prompts = append(prompts, prompt)
	}

	if cfg.DefaultPrompts {
		for _, name := range DefaultNames {
			if userNames[name] {
				continue
			}
			d, err := LoadDefaultPrompt(name)
			if err != nil {
				return nil, err
			}
			builtin[name] = true
			prompts = append(prompts, d)
		}
		sort.Slice(prompts, func(i, j int) bool { return prompts[i].Name < prompts[j].Name })
	}

	repo := &Repo{
		Name:    filepath.Base(dir),
		Dir:     dir,
		Config:  cfg,
		Prompts: prompts,
		Builtin: builtin,
	}
	// acpx-config lives next to config.yaml when fixtures are on disk. It is
	// optional in this helper, but the daemon requires it in the DB before
	// dispatching a run. Returned as raw bytes so a subsequent configdb
	// round-trip persists and rehydrates it verbatim.
	acpxBytes, err := os.ReadFile(filepath.Join(dir, AcpxConfigFilename))
	if err != nil && !os.IsNotExist(err) {
		return nil, fmt.Errorf("read %s: %w", filepath.Join(dir, AcpxConfigFilename), err)
	}
	repo.AcpxConfigYAML = string(acpxBytes)
	if err := repo.validate(); err != nil {
		return nil, fmt.Errorf("invalid repo %s: %w", dir, err)
	}
	return repo, nil
}

// LoadPrompt reads and parses a prompt file. Front-matter parsing is strict:
// unknown fields are an error.
func LoadPrompt(path string) (*Prompt, error) {
	content, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return parsePrompt(strings.TrimSuffix(filepath.Base(path), ".md"), path, content)
}
