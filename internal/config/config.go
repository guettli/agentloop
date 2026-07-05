// Package config loads and validates loops/REPO-NAME/config.yaml.
package config

//go:generate go run ./schemagen -o ../../api/config.schema.json

import (
	"fmt"
	"os"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/guettli/agentloop/internal/meta"
	"github.com/guettli/agentloop/internal/notify"
)

// DefaultHeadBranch is used when config.yaml does not set headBranch.
const DefaultHeadBranch = "main"

// DefaultRateLimitWindow and DefaultRateLimitMax are the per-issue rate-limit
// defaults applied when config.yaml does not set rateLimitWindow /
// rateLimitMax. They re-export the values defined by the meta package so the
// rate-limit machinery and the configuration agree on a single source of
// truth.
const (
	DefaultRateLimitWindow = meta.DefaultRateLimitWindow
	DefaultRateLimitMax    = meta.DefaultRateLimitMax
)

// DefaultIdleAlertWindow is used when config.yaml does not set
// idleAlertWindow. See Config.IdleAlertWindow.
const DefaultIdleAlertWindow = 6 * time.Hour

// DefaultStuckAlertWindow is used when config.yaml does not set
// stuckAlertWindow. See Config.StuckAlertWindow.
const DefaultStuckAlertWindow = 30 * time.Minute

// Config is the parsed loops/REPO-NAME/config.yaml.
type Config struct {
	// RepoURL is the repository URL, e.g. https://github.com/guettli/agentloop.
	RepoURL string

	// Usernames is the allowlist of issue authors. Only issues created by one
	// of these users are processed. Required and non-empty: otherwise anyone
	// could instruct agents by creating an issue.
	Usernames []string

	// BotUsernames is an optional second allowlist for trusted forge
	// automation accounts (e.g. "forgejo-actions", "github-actions[bot]",
	// "gitea-actions") that may task the loop the same way a human in
	// Usernames does. Kept separate from Usernames so the human trust
	// boundary remains readable at a glance, and so adding a CI bot is an
	// explicit opt-in.
	//
	// Security tradeoff: anyone who can push to a workflow that runs as one
	// of these identities can file actionable issues. Keep input-label sets
	// minimal and restrict who can land workflow changes on the default
	// branch.
	BotUsernames []string

	// BotUsername is the forge login the loop's own PAT authenticates as —
	// the account users address with "@<botUsername>" in issue/PR comments to
	// ask a question. Empty disables the mention-answer feature entirely.
	// When set, the loop scans open issues each tick for fresh mentions and
	// either dispatches an agent to answer (allowlisted asker) or posts a
	// refusal (non-allowlisted asker). See issue #597.
	BotUsername string

	// ExclusionLabels globally excludes issues carrying any of these labels,
	// for example "NeedSupervisor".
	ExclusionLabels []string

	// HeadBranch is the branch clones are reset to. Defaults to
	// DefaultHeadBranch.
	HeadBranch string

	// RateLimitWindow and RateLimitMax bound the per-issue agent start rate
	// (see meta.RateLimitOK). Default to DefaultRateLimitWindow and
	// DefaultRateLimitMax, matching README's "do not start an agent more often
	// than 10 times per hour".
	RateLimitWindow time.Duration
	RateLimitMax    int

	// DefaultPrompts toggles whether the built-in plan/code prompts are
	// merged into the loop when not overridden by a user file. Defaults to
	// true. Set to false to require all prompts to come from prompts/*.md.
	DefaultPrompts bool

	// SupervisorNotifyURLs is the list of shoutrrr URLs the runner fans a
	// notification out to whenever an issue is observed carrying
	// SupervisorLabel for the first time. Empty disables notifications. See
	// internal/notify and https://containrrr.dev/shoutrrr/ for the URL syntax
	// (e.g. smtp://, telegram://, slack://).
	SupervisorNotifyURLs []string

	// IdleAlertWindow is the "pushme" idle warning: when no agent has been
	// started across this loop for at least this long, a brief notification
	// fans out through SupervisorNotifyURLs. Defaults to
	// DefaultIdleAlertWindow. Set to 0 to disable. The same duration also
	// dedupes the alert: once sent, a re-alert is only emitted after another
	// full window of continued silence.
	IdleAlertWindow time.Duration

	// StuckAlertWindow is the stuck-loop warning: when input issues are
	// visible (sum(Inputs) > 0) but no agent starts and no counter (skipped,
	// waiting, rateLimited, or cooldown) explains the zero for at least this
	// long, a brief notification fans out through SupervisorNotifyURLs.
	// Distinct from IdleAlertWindow because it fires only on *unexplained*
	// zero-starts — the credential-outage scenario where startOne errors out
	// after eligibility passed — and at a much shorter horizon. Defaults to
	// DefaultStuckAlertWindow. Set to 0 to disable. The same duration also
	// dedupes the alert: once sent, a re-alert is only emitted after another
	// full window of continued stuck-ness.
	StuckAlertWindow time.Duration

	// WebhookSecret authenticates POST /webhooks/<loop> on the daemon's Web
	// UI. Empty disables webhook receipt (the endpoint then returns 401).
	// Resolved at load time from webhookSecret (inline) or webhookSecretEnv
	// (env-var name); the two are mutually exclusive.
	WebhookSecret string

	// WorkerImage overrides the container image of the per-issue worker Pod
	// under the Kubernetes JobDispatcher. Empty means "use the image from the
	// operator's Job template ConfigMap" (the cluster-wide default). Setting it
	// per loop lets each repo run in its own environment without every loop
	// sharing one hardcoded image. Ignored outside Kubernetes (the local
	// dispatcher forks acpx in the leader process).
	//
	// When Devcontainer is true, WorkerImage instead becomes the envbuilder
	// fallback image (used when the repo has no .devcontainer/devcontainer.json).
	WorkerImage string

	// Devcontainer turns on devcontainer worker mode: the per-issue worker Pod
	// is built from the repo's .devcontainer/devcontainer.json by coder/envbuilder
	// (in-cluster, daemonless) instead of running a fixed image. The agentloop
	// binary is still injected via the init-container, and the agent CLIs come
	// from the repo's chosen base image or an agentloop devcontainer Feature.
	// Ignored outside Kubernetes.
	Devcontainer bool
}

// configYAML is the strict on-disk shape of config.yaml. It is kept separate
// from Config so the duration field can be parsed from a Go duration string
// (e.g. "30m", "2h") rather than yaml's untyped integer/string ambiguity.
type configYAML struct {
	RepoURL              string   `yaml:"repoURL"`
	Usernames            []string `yaml:"usernames"`
	BotUsernames         []string `yaml:"botUsernames"`
	BotUsername          string   `yaml:"botUsername"`
	ExclusionLabels      []string `yaml:"exclusionLabels"`
	HeadBranch           string   `yaml:"headBranch"`
	RateLimitWindow      *string  `yaml:"rateLimitWindow"`
	RateLimitMax         *int     `yaml:"rateLimitMax"`
	DefaultPrompts       *bool    `yaml:"defaultPrompts"`
	SupervisorNotifyURLs []string `yaml:"supervisorNotifyURLs"`
	IdleAlertWindow      *string  `yaml:"idleAlertWindow"`
	StuckAlertWindow     *string  `yaml:"stuckAlertWindow"`
	WebhookSecret        string   `yaml:"webhookSecret"`
	WebhookSecretEnv     string   `yaml:"webhookSecretEnv"`
	WorkerImage          string   `yaml:"workerImage"`
	Devcontainer         *bool    `yaml:"devcontainer"`
}

// Load reads and validates config.yaml at path. Parsing is strict: unknown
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

func (c *Config) applyDefaults() {
	if c.HeadBranch == "" {
		c.HeadBranch = DefaultHeadBranch
	}
}

// marshalYAML is the "for output" mirror of configYAML: same field mapping,
// but every field uses omitempty so a Config that only sets a handful of
// values renders a concise document. Kept separate from configYAML so the
// load path's strict-decode contract (no zero-vs-omitted ambiguity for the
// pointer fields) stays untouched.
type marshalYAML struct {
	RepoURL              string   `yaml:"repoURL,omitempty"`
	Usernames            []string `yaml:"usernames,omitempty"`
	BotUsernames         []string `yaml:"botUsernames,omitempty"`
	BotUsername          string   `yaml:"botUsername,omitempty"`
	ExclusionLabels      []string `yaml:"exclusionLabels,omitempty"`
	HeadBranch           string   `yaml:"headBranch,omitempty"`
	RateLimitWindow      string   `yaml:"rateLimitWindow,omitempty"`
	RateLimitMax         int      `yaml:"rateLimitMax,omitempty"`
	DefaultPrompts       *bool    `yaml:"defaultPrompts,omitempty"`
	SupervisorNotifyURLs []string `yaml:"supervisorNotifyURLs,omitempty"`
	IdleAlertWindow      string   `yaml:"idleAlertWindow,omitempty"`
	StuckAlertWindow     string   `yaml:"stuckAlertWindow,omitempty"`
	WebhookSecret        string   `yaml:"webhookSecret,omitempty"`
	WorkerImage          string   `yaml:"workerImage,omitempty"`
	Devcontainer         bool     `yaml:"devcontainer,omitempty"`
}

// Marshal renders c as a config.yaml document ready to write to disk. The
// output starts with SchemaHeader so yaml-language-server picks up the schema
// without editor-side configuration. Fields holding their package-level
// default are omitted so an exported file stays close in shape to what an
// operator wrote by hand. Used by `agentloop config export` (issue #687).
func (c *Config) Marshal() ([]byte, error) {
	y := marshalYAML{
		RepoURL:              c.RepoURL,
		Usernames:            c.Usernames,
		BotUsernames:         c.BotUsernames,
		BotUsername:          c.BotUsername,
		ExclusionLabels:      c.ExclusionLabels,
		HeadBranch:           c.HeadBranch,
		SupervisorNotifyURLs: c.SupervisorNotifyURLs,
		WebhookSecret:        c.WebhookSecret,
		WorkerImage:          c.WorkerImage,
		Devcontainer:         c.Devcontainer,
	}
	if c.HeadBranch == DefaultHeadBranch {
		y.HeadBranch = ""
	}
	if c.RateLimitWindow != 0 && c.RateLimitWindow != DefaultRateLimitWindow {
		y.RateLimitWindow = c.RateLimitWindow.String()
	}
	if c.RateLimitMax != 0 && c.RateLimitMax != DefaultRateLimitMax {
		y.RateLimitMax = c.RateLimitMax
	}
	if !c.DefaultPrompts {
		b := false
		y.DefaultPrompts = &b
	}
	if c.IdleAlertWindow != DefaultIdleAlertWindow {
		y.IdleAlertWindow = c.IdleAlertWindow.String()
	}
	if c.StuckAlertWindow != DefaultStuckAlertWindow {
		y.StuckAlertWindow = c.StuckAlertWindow.String()
	}
	body, err := yaml.Marshal(y)
	if err != nil {
		return nil, fmt.Errorf("marshal config: %w", err)
	}
	out := []byte(SchemaHeader + "\n")
	out = append(out, body...)
	return out, nil
}

// ApplyDefaults fills in any unset fields on c with the package-level defaults.
// Exposed so alternate loaders (e.g. the internal/configdb SQLite store) can
// rehydrate a Config from persisted columns without duplicating the default
// resolution baked into Load.
func (c *Config) ApplyDefaults() { c.applyDefaults() }

// Validate reports whether c is a well-formed Config. Exposed so alternate
// loaders can reuse the same rules Load applies.
func (c *Config) Validate() error { return c.validate() }

// AllowedAuthors returns the union of human Usernames and BotUsernames in a
// fresh slice. Callers that filter comments or check issue authorship should
// use this rather than reading Usernames directly so that trusted automation
// accounts are honoured everywhere the human allowlist is.
func (c *Config) AllowedAuthors() []string {
	out := make([]string, 0, len(c.Usernames)+len(c.BotUsernames))
	out = append(out, c.Usernames...)
	out = append(out, c.BotUsernames...)
	return out
}

func (c *Config) validate() error {
	if c.RepoURL == "" {
		return fmt.Errorf("repoURL is required")
	}
	if len(c.Usernames) == 0 {
		return fmt.Errorf("usernames is required and must not be empty")
	}
	for i, u := range c.Usernames {
		if u == "" {
			return fmt.Errorf("usernames[%d] must not be empty", i)
		}
	}
	humans := make(map[string]bool, len(c.Usernames))
	for _, u := range c.Usernames {
		humans[u] = true
	}
	for i, u := range c.BotUsernames {
		if u == "" {
			return fmt.Errorf("botUsernames[%d] must not be empty", i)
		}
		if humans[u] {
			return fmt.Errorf("botUsernames[%d] %q is already listed in usernames; pick one bucket", i, u)
		}
	}
	if c.RateLimitWindow <= 0 {
		return fmt.Errorf("rateLimitWindow must be > 0, got %s", c.RateLimitWindow)
	}
	if c.RateLimitMax < 1 {
		return fmt.Errorf("rateLimitMax must be >= 1, got %d", c.RateLimitMax)
	}
	if c.IdleAlertWindow < 0 {
		return fmt.Errorf("idleAlertWindow must be >= 0, got %s", c.IdleAlertWindow)
	}
	if c.StuckAlertWindow < 0 {
		return fmt.Errorf("stuckAlertWindow must be >= 0, got %s", c.StuckAlertWindow)
	}
	if err := notify.Validate(c.SupervisorNotifyURLs); err != nil {
		return err
	}
	if c.WebhookSecret != "" && len(c.WebhookSecret) < 16 {
		return fmt.Errorf("webhookSecret must be at least 16 characters, got %d", len(c.WebhookSecret))
	}
	return nil
}
