package webui

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/guettli/agentloop/internal/config"
	"github.com/guettli/agentloop/internal/configdb"
)

// storeFromDir opens a fresh configdb store and imports every loop/*/ subtree
// from dir into it. Fixtures live on disk as config.yaml + prompts/*.md so
// each test can read as a small, self-contained example; the parser below is
// a package-local test helper (the production loader was removed in issue
// #839).
//
// An empty or malformed dir returns an open store with zero repos so the
// caller's assertions surface the underlying test error rather than a helper
// panic.
func storeFromDir(t *testing.T, dir string) *configdb.Store {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "config.db")
	store, err := configdb.Open(dbPath)
	if err != nil {
		t.Fatalf("storeFromDir: open configdb: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	matches, err := filepath.Glob(filepath.Join(dir, "*", "config.yaml"))
	if err != nil {
		t.Fatalf("storeFromDir: scan %s: %v", dir, err)
	}
	ctx := context.Background()
	for _, m := range matches {
		configDir := filepath.Dir(m)
		repo, err := loadRepoForTest(configDir)
		if err != nil {
			t.Fatalf("storeFromDir: load %s: %v", configDir, err)
		}
		if err := store.UpsertRepo(ctx, repo); err != nil {
			t.Fatalf("storeFromDir: UpsertRepo %s: %v", repo.Name, err)
		}
	}
	return store
}

// testConfigYAML mirrors the strict on-disk shape config.Load used to parse.
// Kept here rather than shared so the production package has no test-only
// exports (scripts/deadcode.sh runs with -test=false and would otherwise
// flag them).
type testConfigYAML struct {
	RepoURL              string        `yaml:"repoURL"`
	Usernames            []string      `yaml:"usernames"`
	BotUsernames         []string      `yaml:"botUsernames"`
	BotUsername          string        `yaml:"botUsername"`
	ExclusionLabels      []string      `yaml:"exclusionLabels"`
	HeadBranch           string        `yaml:"headBranch"`
	RateLimitWindow      *string       `yaml:"rateLimitWindow"`
	RateLimitMax         *int          `yaml:"rateLimitMax"`
	DefaultPrompts       *bool         `yaml:"defaultPrompts"`
	SupervisorNotifyURLs []string      `yaml:"supervisorNotifyURLs"`
	IdleAlertWindow      *string       `yaml:"idleAlertWindow"`
	StuckAlertWindow     *string       `yaml:"stuckAlertWindow"`
	WebhookSecret        string        `yaml:"webhookSecret"`
	WebhookSecretEnv     string        `yaml:"webhookSecretEnv"`
	WorkerImage          string        `yaml:"workerImage"`
	Devcontainer         *bool         `yaml:"devcontainer"`
	Chat                 *testChatYAML `yaml:"chat"`
	RepoTriggeredJobs    *bool         `yaml:"repoTriggeredJobs"`
	SREAlertsEnabled     *bool         `yaml:"sreAlertsEnabled"`
}

type testChatYAML struct {
	Enabled       *bool   `yaml:"enabled"`
	QuestionRoute string  `yaml:"questionRoute"`
	Retention     *string `yaml:"retention"`
}

// loadRepoForTest reads dir/{config.yaml, prompts/*.md, acpx-config} and
// builds a *config.Repo the same way the removed config.LoadRepo did. Kept
// deliberately tolerant: fixtures that omit optional fields still validate.
func loadRepoForTest(dir string) (*config.Repo, error) {
	cfgBytes, err := os.ReadFile(filepath.Join(dir, "config.yaml"))
	if err != nil {
		return nil, err
	}
	dec := yaml.NewDecoder(strings.NewReader(string(cfgBytes)))
	dec.KnownFields(true)
	var y testConfigYAML
	if err := dec.Decode(&y); err != nil {
		return nil, fmt.Errorf("parse %s/config.yaml: %w", dir, err)
	}

	cfg := &config.Config{
		RepoURL:              y.RepoURL,
		Usernames:            y.Usernames,
		BotUsernames:         y.BotUsernames,
		BotUsername:          y.BotUsername,
		ExclusionLabels:      y.ExclusionLabels,
		HeadBranch:           y.HeadBranch,
		RateLimitWindow:      config.DefaultRateLimitWindow,
		RateLimitMax:         config.DefaultRateLimitMax,
		DefaultPrompts:       true,
		SupervisorNotifyURLs: y.SupervisorNotifyURLs,
		IdleAlertWindow:      config.DefaultIdleAlertWindow,
		StuckAlertWindow:     config.DefaultStuckAlertWindow,
		WorkerImage:          y.WorkerImage,
	}
	if y.Devcontainer != nil {
		cfg.Devcontainer = *y.Devcontainer
	}
	if y.RepoTriggeredJobs != nil {
		cfg.RepoTriggeredJobs = *y.RepoTriggeredJobs
	}
	if y.SREAlertsEnabled != nil {
		cfg.SREAlertsEnabled = *y.SREAlertsEnabled
	}
	if y.DefaultPrompts != nil {
		cfg.DefaultPrompts = *y.DefaultPrompts
	}
	if y.RateLimitWindow != nil {
		d, err := time.ParseDuration(*y.RateLimitWindow)
		if err != nil {
			return nil, fmt.Errorf("parse rateLimitWindow: %w", err)
		}
		cfg.RateLimitWindow = d
	}
	if y.RateLimitMax != nil {
		cfg.RateLimitMax = *y.RateLimitMax
	}
	if y.IdleAlertWindow != nil {
		d, err := time.ParseDuration(*y.IdleAlertWindow)
		if err != nil {
			return nil, fmt.Errorf("parse idleAlertWindow: %w", err)
		}
		cfg.IdleAlertWindow = d
	}
	if y.StuckAlertWindow != nil {
		d, err := time.ParseDuration(*y.StuckAlertWindow)
		if err != nil {
			return nil, fmt.Errorf("parse stuckAlertWindow: %w", err)
		}
		cfg.StuckAlertWindow = d
	}
	if y.WebhookSecret != "" && y.WebhookSecretEnv != "" {
		return nil, fmt.Errorf("webhookSecret and webhookSecretEnv are mutually exclusive")
	}
	switch {
	case y.WebhookSecret != "":
		cfg.WebhookSecret = y.WebhookSecret
	case y.WebhookSecretEnv != "":
		cfg.WebhookSecret = os.Getenv(y.WebhookSecretEnv)
	}
	if y.Chat != nil {
		if y.Chat.Enabled != nil {
			cfg.Chat.Enabled = *y.Chat.Enabled
		}
		if y.Chat.QuestionRoute != "" {
			cfg.Chat.QuestionRoute = y.Chat.QuestionRoute
		}
		if y.Chat.Retention != nil {
			d, err := time.ParseDuration(*y.Chat.Retention)
			if err != nil {
				return nil, fmt.Errorf("parse chat.retention: %w", err)
			}
			cfg.Chat.Retention = d
		}
	}
	cfg.ApplyDefaults()
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("invalid %s/config.yaml: %w", dir, err)
	}

	promptPaths, err := filepath.Glob(filepath.Join(dir, "prompts", "*.md"))
	if err != nil {
		return nil, err
	}
	sort.Strings(promptPaths)
	var prompts []*config.Prompt
	builtin := map[string]bool{}
	userNames := map[string]bool{}
	for _, p := range promptPaths {
		body, err := os.ReadFile(p)
		if err != nil {
			return nil, err
		}
		name := strings.TrimSuffix(filepath.Base(p), ".md")
		prompt, err := parseFixturePrompt(name, p, string(body))
		if err != nil {
			return nil, err
		}
		userNames[name] = true
		prompts = append(prompts, prompt)
	}
	if cfg.DefaultPrompts {
		for _, name := range config.DefaultNames {
			if userNames[name] {
				continue
			}
			d, err := config.LoadDefaultPrompt(name)
			if err != nil {
				return nil, err
			}
			builtin[name] = true
			prompts = append(prompts, d)
		}
		sort.Slice(prompts, func(i, j int) bool { return prompts[i].Name < prompts[j].Name })
	}

	acpxBytes, err := os.ReadFile(filepath.Join(dir, "acpx-config"))
	if err != nil && !os.IsNotExist(err) {
		return nil, fmt.Errorf("read %s/acpx-config: %w", dir, err)
	}

	repo := &config.Repo{
		Name:           filepath.Base(dir),
		Dir:            dir,
		Config:         cfg,
		Prompts:        prompts,
		Builtin:        builtin,
		AcpxConfigYAML: string(acpxBytes),
	}
	if err := repo.Validate(); err != nil {
		return nil, fmt.Errorf("invalid repo %s: %w", dir, err)
	}
	return repo, nil
}

// testFrontMatter mirrors the parts of config.frontMatter every fixture in
// this package touches. Kept minimal on purpose: adding a field here forces a
// deliberate opt-in per test, which is easier to reason about than silently
// picking up whatever the production Prompt struct grew.
type testFrontMatter struct {
	InputLabel                  string            `yaml:"inputLabel"`
	InProcessLabel              string            `yaml:"inProcessLabel"`
	OutputLabel                 string            `yaml:"outputLabel"`
	QuestionsLabel              string            `yaml:"questionsLabel"`
	OpenOnly                    *bool             `yaml:"openOnly"`
	Concurrency                 *int              `yaml:"concurrency"`
	Timeout                     *string           `yaml:"timeout"`
	MaxRestarts                 *int              `yaml:"maxRestarts"`
	MaxInfraRetries             *int              `yaml:"maxInfraRetries"`
	MaxTimeouts                 *int              `yaml:"maxTimeouts"`
	CIGateLabel                 string            `yaml:"ciGateLabel"`
	MaxCIFixes                  *int              `yaml:"maxCIFixes"`
	CIPendingTimeout            *string           `yaml:"ciPendingTimeout"`
	MaxIssueUpdates             *int              `yaml:"maxIssueUpdates"`
	MaxPRFeedback               *int              `yaml:"maxPRFeedback"`
	CIPassLabel                 string            `yaml:"ciPassLabel"`
	AutoMergeLabel              string            `yaml:"autoMergeLabel"`
	WaitingForReviewLabel       string            `yaml:"waitingForReviewLabel"`
	MergeMethod                 string            `yaml:"mergeMethod"`
	MaxConflictFixes            *int              `yaml:"maxConflictFixes"`
	MergeFixConcurrency         *int              `yaml:"mergeFixConcurrency"`
	MaxUnknownMergeabilityPolls *int              `yaml:"maxUnknownMergeabilityPolls"`
	Routes                      map[string]string `yaml:"routes"`
	UpdateIssueBody             *bool             `yaml:"updateIssueBody"`
}

// parseFixturePrompt handles just enough front-matter to satisfy Prompt.Validate;
// fields absent from testFrontMatter fall back to their package-level defaults.
func parseFixturePrompt(name, path, content string) (*config.Prompt, error) {
	if !strings.HasPrefix(content, "---\n") {
		return nil, fmt.Errorf("%s: missing front-matter", path)
	}
	rest := content[4:]
	end := strings.Index(rest, "\n---")
	if end < 0 {
		return nil, fmt.Errorf("%s: front-matter is not closed", path)
	}
	front := rest[:end]
	body := strings.TrimPrefix(rest[end+len("\n---"):], "\n")

	dec := yaml.NewDecoder(strings.NewReader(front))
	dec.KnownFields(true)
	var fm testFrontMatter
	if err := dec.Decode(&fm); err != nil {
		return nil, fmt.Errorf("%s: parse front-matter: %w", path, err)
	}
	p := &config.Prompt{
		Name:                        name,
		Path:                        path,
		InputLabel:                  fm.InputLabel,
		InProcessLabel:              fm.InProcessLabel,
		OutputLabel:                 fm.OutputLabel,
		QuestionsLabel:              fm.QuestionsLabel,
		OpenOnly:                    true,
		Concurrency:                 config.DefaultConcurrency,
		Timeout:                     config.DefaultTimeout,
		MaxRestarts:                 config.DefaultMaxRestarts,
		MaxInfraRetries:             config.DefaultMaxInfraRetries,
		MaxTimeouts:                 config.DefaultMaxTimeouts,
		CIGateLabel:                 fm.CIGateLabel,
		MaxCIFixes:                  config.DefaultMaxCIFixes,
		CIPendingTimeout:            config.DefaultCIPendingTimeout,
		MaxIssueUpdates:             config.DefaultMaxIssueUpdates,
		MaxPRFeedback:               config.DefaultMaxPRFeedback,
		CIPassLabel:                 fm.CIPassLabel,
		AutoMergeLabel:              fm.AutoMergeLabel,
		WaitingForReviewLabel:       fm.WaitingForReviewLabel,
		MergeMethod:                 config.DefaultMergeMethod,
		MaxConflictFixes:            config.DefaultMaxConflictFixes,
		MergeFixConcurrency:         config.DefaultMergeFixConcurrency,
		MaxUnknownMergeabilityPolls: config.DefaultMaxUnknownMergeabilityPolls,
		Routes:                      fm.Routes,
		Body:                        strings.TrimSpace(body),
	}
	if fm.OpenOnly != nil {
		p.OpenOnly = *fm.OpenOnly
	}
	if fm.Concurrency != nil {
		p.Concurrency = *fm.Concurrency
	}
	if fm.Timeout != nil {
		d, err := time.ParseDuration(*fm.Timeout)
		if err != nil {
			return nil, fmt.Errorf("%s: parse timeout: %w", path, err)
		}
		p.Timeout = d
	}
	if fm.MaxRestarts != nil {
		p.MaxRestarts = *fm.MaxRestarts
	}
	if fm.MaxInfraRetries != nil {
		p.MaxInfraRetries = *fm.MaxInfraRetries
	}
	if fm.MaxTimeouts != nil {
		p.MaxTimeouts = *fm.MaxTimeouts
	}
	if fm.MaxCIFixes != nil {
		p.MaxCIFixes = *fm.MaxCIFixes
	}
	if fm.CIPendingTimeout != nil {
		d, err := time.ParseDuration(*fm.CIPendingTimeout)
		if err != nil {
			return nil, fmt.Errorf("%s: parse ciPendingTimeout: %w", path, err)
		}
		p.CIPendingTimeout = d
	}
	if fm.MaxIssueUpdates != nil {
		p.MaxIssueUpdates = *fm.MaxIssueUpdates
	}
	if fm.MaxPRFeedback != nil {
		p.MaxPRFeedback = *fm.MaxPRFeedback
	}
	if fm.MergeMethod != "" {
		p.MergeMethod = fm.MergeMethod
	}
	if fm.MaxConflictFixes != nil {
		p.MaxConflictFixes = *fm.MaxConflictFixes
	}
	if fm.MergeFixConcurrency != nil {
		p.MergeFixConcurrency = *fm.MergeFixConcurrency
	}
	if fm.MaxUnknownMergeabilityPolls != nil {
		p.MaxUnknownMergeabilityPolls = *fm.MaxUnknownMergeabilityPolls
	}
	if fm.UpdateIssueBody != nil {
		p.UpdateIssueBody = *fm.UpdateIssueBody
	}
	if err := p.Validate(); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return p, nil
}
