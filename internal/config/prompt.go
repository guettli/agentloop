package config

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Label namespace and reserved suffixes (see README "Label state machine").
const (
	// LabelNamespace prefixes every state label agentloop manages.
	LabelNamespace = "loop/"

	// InProcessSuffix and DoneSuffix are the recommended naming convention
	// the init command uses to generate InProcessLabel and OutputLabel for a
	// new prompt. The parser does NOT derive labels: every prompt must declare
	// all three explicitly.
	InProcessSuffix = "-in-process"
	DoneSuffix      = "-done"

	// SupervisorLabel is the terminal failure label. Declared here (and
	// re-exported as loop.SupervisorLabel) so route targets can be validated
	// at config-load time without a config→loop dependency.
	SupervisorLabel = "NeedSupervisor"

	// CIFailureLabel marks issues that agentloop opened to report a failing
	// CI workflow (see internal/loop checkCIWorkflows). It deliberately
	// lives outside LabelNamespace so the loop/* state-machine
	// transitions (which replace the issue's loop/* label) preserve it —
	// otherwise the marker would be wiped as soon as the code prompt
	// picked the issue up, and a duplicate issue would be opened on the
	// next failing tick.
	CIFailureLabel = "ci-failure"
)

// DefaultConcurrency is the per-prompt concurrency when not set.
const DefaultConcurrency = 1

// DefaultTimeout is the per-prompt max-runtime budget when not set. An agent
// run alive longer than this is treated as hung and moved to NeedSupervisor by
// the watchdog (see internal/loop).
const DefaultTimeout = 30 * time.Minute

// DefaultMaxRestarts caps how many times the loop runner may relaunch a
// crashed acpx process against the same session before giving up and routing
// the issue to NeedSupervisor. Zero disables restart entirely.
const DefaultMaxRestarts = 3

// DefaultMaxCIFixes caps how many times the loop runner may resume the same
// acpx session to fix a CI failure on the PR before escalating to
// NeedSupervisor. Only consulted when CIGateLabel is set. Zero disables CI-fix
// retry entirely (a single failure goes straight to NeedSupervisor).
const DefaultMaxCIFixes = 3

// DefaultMaxIssueUpdates caps how many times the loop runner may resume the
// same acpx session to react to an issue update (title/body/allowlisted
// comment changed between the agent's start and its finish). Zero disables
// the diff check entirely, so a successful run transitions to OutputLabel
// without inspecting the current issue state.
const DefaultMaxIssueUpdates = 3

// DefaultMaxPRFeedback caps how many times the loop runner may resume the
// same acpx session to forward new PR review comments posted by an
// allowlisted user while the issue is in the OutputLabel state. Zero
// disables PR feedback forwarding entirely.
const DefaultMaxPRFeedback = 3

// Prompt is a parsed loops/REPO-NAME/prompts/some-name.md file: a YAML
// front-matter block followed by the markdown prompt body.
type Prompt struct {
	// Name is the file name without the .md extension.
	Name string

	// Path is the absolute path of the prompt file.
	Path string

	// InputLabel selects which issues get this prompt (e.g. "loop/plan").
	InputLabel string

	// InProcessLabel is set while the agent runs. Defaults to
	// InputLabel + InProcessSuffix.
	InProcessLabel string

	// OutputLabel is set on success. Defaults to InputLabel + DoneSuffix.
	OutputLabel string

	// OpenOnly selects only open issues. Defaults to true.
	OpenOnly bool

	// Concurrency is the max number of agents for this prompt that may run at
	// once. Defaults to DefaultConcurrency.
	Concurrency int

	// Timeout bounds how long a single agent run may stay alive. An agent
	// older than this is killed and the issue moved to NeedSupervisor (see
	// internal/loop watchdog). Defaults to DefaultTimeout.
	Timeout time.Duration

	// MaxRestarts caps how many times a crashed acpx process may be
	// relaunched against the same session before the issue is escalated to
	// NeedSupervisor. Defaults to DefaultMaxRestarts. Zero disables restart.
	MaxRestarts int

	// CIGateLabel is the holding label set on success when the prompt's
	// output is a PR whose CI must pass before the issue advances to
	// OutputLabel. When empty (the default) the success transition goes
	// straight to OutputLabel. When set, finishOne moves the issue here and
	// the loop polls CI each tick: pass -> OutputLabel, fail -> resume the
	// same acpx session with a CI-fix prompt (up to MaxCIFixes times) or
	// escalate to NeedSupervisor.
	CIGateLabel string

	// MaxCIFixes caps how many times the loop runner may resume the same
	// acpx session to fix a CI failure on the PR before escalating to
	// NeedSupervisor. Only consulted when CIGateLabel is set. Defaults to
	// DefaultMaxCIFixes. Zero disables CI-fix retry entirely.
	MaxCIFixes int

	// MaxIssueUpdates caps how many times the loop runner may resume the
	// same acpx session to react to a user updating the issue
	// (title/body/allowlisted comment changed between the agent's start
	// and its finish). Defaults to DefaultMaxIssueUpdates. Zero disables
	// the diff check entirely — a successful run then transitions to
	// OutputLabel without inspecting the current issue state.
	MaxIssueUpdates int

	// MaxPRFeedback caps how many times the loop runner may resume the
	// same acpx session to forward new PR review comments (from an
	// allowlisted user) while the issue sits in OutputLabel. Defaults to
	// DefaultMaxPRFeedback. Zero disables PR feedback forwarding.
	MaxPRFeedback int

	// CIPassLabel changes where the issue goes when CI on the agent's PR
	// passes. Empty (the default) keeps today's behaviour: the issue
	// advances to OutputLabel and the per-issue clone + session are torn
	// down. When set (must be an InputLabel of some prompt in this loop,
	// typically this prompt itself), the issue moves to CIPassLabel and
	// the per-issue clone + session are preserved so the agent can be
	// re-run for a follow-up action (e.g. the merge prompt rebases /
	// fixes CI in one tick, then on CI pass re-runs to perform the
	// actual merge). Only consulted when CIGateLabel is set.
	CIPassLabel string

	// Routes is a map from a token the agent emits (in a trailing
	// "<!-- loop-route: <token> -->" marker) to the label the issue should
	// move to instead of OutputLabel. Empty means "no routing, always go to
	// OutputLabel".
	Routes map[string]string

	// UpdateIssueBody, when true, makes the prompt's final message rewrite
	// a delimited section in the issue body instead of being posted as a
	// new comment. The section is wrapped in
	// "<!-- agentloop:<Name> -->" / "<!-- /agentloop:<Name> -->" markers
	// so re-runs replace the previous plan instead of stacking comments.
	// Designed for the built-in plan prompt: see internal/loop/loop.go.
	UpdateIssueBody bool

	// Body is the markdown prompt text (front-matter stripped).
	Body string
}

// frontMatter is the strict schema of a prompt's YAML header.
type frontMatter struct {
	InputLabel      string            `yaml:"inputLabel"`
	InProcessLabel  string            `yaml:"inProcessLabel"`
	OutputLabel     string            `yaml:"outputLabel"`
	OpenOnly        *bool             `yaml:"openOnly"`
	Concurrency     *int              `yaml:"concurrency"`
	Timeout         *string           `yaml:"timeout"`
	MaxRestarts     *int              `yaml:"maxRestarts"`
	CIGateLabel     string            `yaml:"ciGateLabel"`
	MaxCIFixes      *int              `yaml:"maxCIFixes"`
	MaxIssueUpdates *int              `yaml:"maxIssueUpdates"`
	MaxPRFeedback   *int              `yaml:"maxPRFeedback"`
	CIPassLabel     string            `yaml:"ciPassLabel"`
	Routes          map[string]string `yaml:"routes"`
	UpdateIssueBody *bool             `yaml:"updateIssueBody"`
	Default         string            `yaml:"default"`
}

// LoadPrompt reads and validates a prompt file. Front-matter parsing is strict:
// unknown fields are an error.
func LoadPrompt(path string) (*Prompt, error) {
	content, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return parsePrompt(strings.TrimSuffix(filepath.Base(path), ".md"), path, content)
}

// parsePrompt is the shared front-matter + body parser used by LoadPrompt (on
// disk) and LoadDefaultPrompt (embedded). name becomes Prompt.Name; pathLabel
// is the source label used in error messages and stored as Prompt.Path.
func parsePrompt(name, pathLabel string, content []byte) (*Prompt, error) {
	front, body, err := splitFrontMatter(content)
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", pathLabel, err)
	}

	dec := yaml.NewDecoder(bytes.NewReader(front))
	dec.KnownFields(true)
	var fm frontMatter
	if err := dec.Decode(&fm); err != nil {
		return nil, fmt.Errorf("parse %s front-matter: %w", pathLabel, err)
	}

	p := &Prompt{
		Name:            name,
		Path:            pathLabel,
		InputLabel:      fm.InputLabel,
		InProcessLabel:  fm.InProcessLabel,
		OutputLabel:     fm.OutputLabel,
		OpenOnly:        true,
		Concurrency:     DefaultConcurrency,
		Timeout:         DefaultTimeout,
		MaxRestarts:     DefaultMaxRestarts,
		CIGateLabel:     fm.CIGateLabel,
		MaxCIFixes:      DefaultMaxCIFixes,
		MaxIssueUpdates: DefaultMaxIssueUpdates,
		MaxPRFeedback:   DefaultMaxPRFeedback,
		CIPassLabel:     fm.CIPassLabel,
		Routes:          fm.Routes,
		Body:            strings.TrimSpace(string(body)),
	}
	if fm.UpdateIssueBody != nil {
		p.UpdateIssueBody = *fm.UpdateIssueBody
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
			return nil, fmt.Errorf("parse %s timeout: %w", pathLabel, err)
		}
		p.Timeout = d
	}
	if fm.MaxRestarts != nil {
		p.MaxRestarts = *fm.MaxRestarts
	}
	if fm.MaxCIFixes != nil {
		p.MaxCIFixes = *fm.MaxCIFixes
	}
	if fm.MaxIssueUpdates != nil {
		p.MaxIssueUpdates = *fm.MaxIssueUpdates
	}
	if fm.MaxPRFeedback != nil {
		p.MaxPRFeedback = *fm.MaxPRFeedback
	}

	if err := applyDefault(p, &fm, pathLabel); err != nil {
		return nil, err
	}

	if err := p.validate(); err != nil {
		return nil, fmt.Errorf("invalid %s: %w", pathLabel, err)
	}
	return p, nil
}

// validate requires all three labels explicitly: agentloop never derives label
// names (see AGENTS.md "fail if something is missing"). The init command
// generates the recommended names for new prompts.
func (p *Prompt) validate() error {
	for _, l := range []struct{ kind, val string }{
		{"inputLabel", p.InputLabel},
		{"inProcessLabel", p.InProcessLabel},
		{"outputLabel", p.OutputLabel},
	} {
		if l.val == "" {
			return fmt.Errorf("%s is required and must not be empty", l.kind)
		}
		if !strings.HasPrefix(l.val, LabelNamespace) {
			return fmt.Errorf("%s %q must be in the %q namespace", l.kind, l.val, LabelNamespace)
		}
	}
	if p.Concurrency < 1 {
		return fmt.Errorf("concurrency must be >= 1, got %d", p.Concurrency)
	}
	if p.Timeout <= 0 {
		return fmt.Errorf("timeout must be > 0, got %s", p.Timeout)
	}
	if p.MaxRestarts < 0 {
		return fmt.Errorf("maxRestarts must be >= 0, got %d", p.MaxRestarts)
	}
	if p.MaxCIFixes < 0 {
		return fmt.Errorf("maxCIFixes must be >= 0, got %d", p.MaxCIFixes)
	}
	if p.MaxIssueUpdates < 0 {
		return fmt.Errorf("maxIssueUpdates must be >= 0, got %d", p.MaxIssueUpdates)
	}
	if p.MaxPRFeedback < 0 {
		return fmt.Errorf("maxPRFeedback must be >= 0, got %d", p.MaxPRFeedback)
	}
	if p.CIGateLabel != "" {
		if !strings.HasPrefix(p.CIGateLabel, LabelNamespace) {
			return fmt.Errorf("ciGateLabel %q must be in the %q namespace", p.CIGateLabel, LabelNamespace)
		}
		for _, l := range []struct{ kind, val string }{
			{"inputLabel", p.InputLabel},
			{"inProcessLabel", p.InProcessLabel},
			{"outputLabel", p.OutputLabel},
		} {
			if p.CIGateLabel == l.val {
				return fmt.Errorf("ciGateLabel %q must differ from %s", p.CIGateLabel, l.kind)
			}
		}
	}
	if p.CIPassLabel != "" {
		if p.CIGateLabel == "" {
			return fmt.Errorf("ciPassLabel %q requires ciGateLabel to be set", p.CIPassLabel)
		}
		if !strings.HasPrefix(p.CIPassLabel, LabelNamespace) {
			return fmt.Errorf("ciPassLabel %q must be in the %q namespace", p.CIPassLabel, LabelNamespace)
		}
	}
	if p.Body == "" {
		return fmt.Errorf("prompt body must not be empty")
	}
	for token, target := range p.Routes {
		if token == "" {
			return fmt.Errorf("routes: empty token is not allowed")
		}
		if target == "" {
			return fmt.Errorf("routes[%q]: target label must not be empty", token)
		}
		if target == SupervisorLabel {
			continue
		}
		if !strings.HasPrefix(target, LabelNamespace) {
			return fmt.Errorf("routes[%q]: target %q must be %q or in the %q namespace",
				token, target, SupervisorLabel, LabelNamespace)
		}
	}
	return nil
}

// splitFrontMatter separates a leading "---" delimited YAML block from the body.
func splitFrontMatter(content []byte) (front, body []byte, err error) {
	lines := bytes.Split(content, []byte("\n"))
	if len(lines) == 0 || !isDelimiter(lines[0]) {
		return nil, nil, fmt.Errorf("must start with a '---' front-matter delimiter")
	}
	for i := 1; i < len(lines); i++ {
		if !isDelimiter(lines[i]) {
			continue
		}
		front = bytes.Join(lines[1:i], []byte("\n"))
		body = bytes.Join(lines[i+1:], []byte("\n"))
		return front, body, nil
	}
	return nil, nil, fmt.Errorf("front-matter is not closed with '---'")
}

func isDelimiter(line []byte) bool {
	return string(bytes.TrimRight(line, "\r")) == "---"
}
