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

// DefaultMaxInfraRetries caps how many times the loop runner may re-dispatch
// a worker after an infrastructure-side failure (Pod never reached the agent
// — ImagePullBackOff, FailedMount, Job DeadlineExceeded before the container
// started, Evicted, Unschedulable). Independent from DefaultMaxRestarts so a
// flapping cluster cannot burn an issue's agent-retry budget. Set higher
// because infra failures are typically transient. Zero disables infra retry
// entirely — a single infra failure goes straight to NeedSupervisor (legacy
// strict behaviour).
const DefaultMaxInfraRetries = 5

// DefaultMaxTimeouts caps how many times the loop runner may resume the same
// acpx session after a mid-flight Job timeout (the worker container ran but
// was killed by activeDeadlineSeconds). Independent from DefaultMaxRestarts
// so a long-but-finite task does not deplete the agent-crash retry budget;
// once exhausted, the issue escalates with a "repeatedly timed out" reason
// rather than a misleading "agent failed". Zero disables timeout resume —
// a single mid-flight timeout escalates immediately. See issue #298.
const DefaultMaxTimeouts = 3

// DefaultMaxCIFixes caps how many times the loop runner may resume the same
// acpx session to fix a CI failure on the PR before escalating to
// NeedSupervisor. Only consulted when CIGateLabel is set. Zero disables CI-fix
// retry entirely (a single failure goes straight to NeedSupervisor).
const DefaultMaxCIFixes = 3

// DefaultCIPendingTimeout bounds how long the CI gate may keep an issue in
// CIGateLabel while CI on the PR keeps reporting pending (workflow
// misconfigured, runner stuck, required check never queued). When exceeded,
// pollCIGateOne escalates the issue to NeedSupervisor instead of waiting
// indefinitely. Only consulted when CIGateLabel is set. Zero disables the
// watchdog (today's "wait forever" behaviour).
const DefaultCIPendingTimeout = 30 * time.Minute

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

// DefaultMaxConflictFixes caps how many times the loop runner may resume
// the same acpx session to merge the base branch into the PR branch and
// resolve conflicts before escalating to NeedSupervisor. Only consulted
// when AutoMergeLabel is set. Zero disables conflict-fix retry entirely
// (a single observed conflict goes straight to NeedSupervisor).
const DefaultMaxConflictFixes = 3

// DefaultMergeFixConcurrency caps how many post-PR healing relaunches
// (conflict-fix and CI-fix resumes that move an OutputLabel/CIGateLabel
// issue back to InProcessLabel) may run concurrently. Counted independently
// from Concurrency so a single coding slot cannot starve behind-base PRs
// out of their turn to be healed. Default 1 prevents a thundering herd of
// rebase agents all touching the same base branch at once.
const DefaultMergeFixConcurrency = 1

// DefaultMaxUnknownMergeabilityPolls bounds how many consecutive
// MergeableUnknown observations pollAutoMerge will tolerate before treating
// the PR as if it were in conflict and resuming the agent to merge base
// into the PR branch. GitHub computes mergeability asynchronously and may
// stay UNKNOWN for a fast-moving base — without this nudge the PR would
// wait forever for a recompute. Zero disables the nudge (the legacy
// "wait forever on UNKNOWN" behaviour).
const DefaultMaxUnknownMergeabilityPolls = 5

// DefaultMergeMethod is the forge merge method used when the AutoMergeLabel
// marker is present on a PR that is ready to merge. Squash flattens the
// "merge base in" commits that conflict resolution may have introduced.
const DefaultMergeMethod = "squash"

// DefaultAutoMergeLabel is the non-namespaced marker agentloop watches on PRs
// to opt them into the auto-merge flow. It lives outside the LabelNamespace
// so it survives the issue's loop/* state-machine transitions (set once,
// applies all the way through to merge).
const DefaultAutoMergeLabel = "automerge"

// DefaultWaitingForReviewLabel is the marker agentloop sets on a code-flow
// PR that is CI-green, mergeable and current with base but has NOT opted in
// to auto-merge — i.e. the maintainer's review is the only thing standing
// between the PR and merge.
const DefaultWaitingForReviewLabel = "waiting-for-review"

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

	// QuestionsLabel is the alternate output label agentloop moves an
	// issue to when a successful run left open questions in its managed
	// body section. Empty (the default) keeps today's behaviour: a
	// successful run always transitions to OutputLabel. When set, the
	// loop inspects the just-published body — if it still contains a
	// `## Questions` list with at least one numbered item, the issue
	// moves to QuestionsLabel instead of OutputLabel, so dashboards can
	// tell "ready to code" (OutputLabel) apart from "waiting for the
	// reviewer's answers" (QuestionsLabel). Comments arriving while the
	// issue sits in QuestionsLabel re-trigger the agent through the same
	// PR-feedback path used for OutputLabel. Only meaningful for prompts
	// with UpdateIssueBody set (the built-in plan prompt).
	QuestionsLabel string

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

	// MaxInfraRetries caps how many times the loop runner may re-dispatch a
	// worker after an infrastructure-side failure (Pod never reached the
	// agent: ImagePullBackOff, FailedMount, Job DeadlineExceeded before the
	// container started, Evicted, Unschedulable). Defaults to
	// DefaultMaxInfraRetries. Separate from MaxRestarts so a flaking cluster
	// does not consume the agent retry budget. Zero disables infra retry —
	// a single infra failure escalates to NeedSupervisor immediately.
	MaxInfraRetries int

	// MaxTimeouts caps how many times the loop runner may resume the same
	// acpx session after a mid-flight Job timeout (the worker container ran
	// but was killed by activeDeadlineSeconds). Defaults to
	// DefaultMaxTimeouts. Separate from MaxRestarts so a long task does not
	// burn the agent-crash retry budget; once exhausted the issue escalates
	// with a "repeatedly timed out" reason instead of a generic "agent
	// failed". Zero disables resume-on-timeout — a single mid-flight
	// timeout escalates immediately. See issue #298.
	MaxTimeouts int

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

	// CIPendingTimeout bounds how long the CI gate may keep an issue parked
	// in CIGateLabel while CI on the PR keeps reporting pending. When the
	// continuous pending streak exceeds this duration, pollCIGateOne
	// escalates the issue to NeedSupervisor so a misconfigured workflow or
	// a never-queued required check stops silently stalling the loop. Only
	// consulted when CIGateLabel is set. Defaults to
	// DefaultCIPendingTimeout. Zero disables the watchdog — the loop then
	// waits indefinitely for CI to report.
	CIPendingTimeout time.Duration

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

	// AutoMergeLabel is the non-namespaced PR label that opts the PR in to
	// the auto-merge flow (see internal/loop pollAutoMerge). Empty (the
	// default) disables the auto-merge step entirely. Lives outside the
	// LabelNamespace so it survives the issue's loop/* state-machine
	// transitions.
	AutoMergeLabel string

	// WaitingForReviewLabel is the non-namespaced label agentloop sets on
	// a code-flow PR that is CI-green, mergeable and current with base
	// but is NOT opted in to auto-merge. Only consulted when
	// AutoMergeLabel is set. Empty disables setting the label without
	// disabling the rest of the auto-merge / self-healing behaviour.
	WaitingForReviewLabel string

	// MergeMethod is the forge merge method used when MergePR fires
	// ("squash", "merge" or "rebase"). Defaults to DefaultMergeMethod.
	MergeMethod string

	// MaxConflictFixes caps how many times the loop runner may resume the
	// same acpx session to merge the base branch into the PR branch and
	// resolve conflicts before escalating to NeedSupervisor. Only
	// consulted when AutoMergeLabel is set. Defaults to
	// DefaultMaxConflictFixes. Zero disables conflict-fix retry entirely.
	//
	// The budget is counted per conflict streak, not over the lifetime of
	// the PR: as soon as the loop observes the PR as MergeableYes the
	// counter is cleared, so a later base-branch advance that creates a
	// fresh conflict gets its own MaxConflictFixes attempts instead of
	// inheriting the count of the previous conflict (issue #524).
	MaxConflictFixes int

	// MergeFixConcurrency caps how many post-PR healing relaunches
	// (conflict-fix and CI-fix resumes that move an OutputLabel/
	// CIGateLabel issue back to InProcessLabel) may run concurrently.
	// Counted independently from Concurrency so a single coding slot
	// cannot starve behind-base PRs out of their turn to be healed.
	// Defaults to DefaultMergeFixConcurrency. Must be >= 1.
	MergeFixConcurrency int

	// MaxUnknownMergeabilityPolls bounds how many consecutive
	// MergeableUnknown observations pollAutoMerge will tolerate before
	// treating the PR as if it were in conflict and resuming the agent to
	// merge base into the PR branch. GitHub computes mergeability
	// asynchronously and may stay UNKNOWN for a fast-moving base —
	// without this nudge the PR would wait forever for a recompute.
	// Defaults to DefaultMaxUnknownMergeabilityPolls. Only consulted
	// when AutoMergeLabel is set. Zero disables the nudge (the legacy
	// "wait forever on UNKNOWN" behaviour).
	MaxUnknownMergeabilityPolls int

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
	Default                     string            `yaml:"default"`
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
		Name:                        name,
		Path:                        pathLabel,
		InputLabel:                  fm.InputLabel,
		InProcessLabel:              fm.InProcessLabel,
		OutputLabel:                 fm.OutputLabel,
		QuestionsLabel:              fm.QuestionsLabel,
		OpenOnly:                    true,
		Concurrency:                 DefaultConcurrency,
		Timeout:                     DefaultTimeout,
		MaxRestarts:                 DefaultMaxRestarts,
		MaxInfraRetries:             DefaultMaxInfraRetries,
		MaxTimeouts:                 DefaultMaxTimeouts,
		CIGateLabel:                 fm.CIGateLabel,
		MaxCIFixes:                  DefaultMaxCIFixes,
		CIPendingTimeout:            DefaultCIPendingTimeout,
		MaxIssueUpdates:             DefaultMaxIssueUpdates,
		MaxPRFeedback:               DefaultMaxPRFeedback,
		CIPassLabel:                 fm.CIPassLabel,
		AutoMergeLabel:              fm.AutoMergeLabel,
		WaitingForReviewLabel:       fm.WaitingForReviewLabel,
		MergeMethod:                 DefaultMergeMethod,
		MaxConflictFixes:            DefaultMaxConflictFixes,
		MergeFixConcurrency:         DefaultMergeFixConcurrency,
		MaxUnknownMergeabilityPolls: DefaultMaxUnknownMergeabilityPolls,
		Routes:                      fm.Routes,
		Body:                        strings.TrimSpace(string(body)),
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
			return nil, fmt.Errorf("parse %s ciPendingTimeout: %w", pathLabel, err)
		}
		if d > 0 && p.CIGateLabel == "" {
			return nil, fmt.Errorf("invalid %s: ciPendingTimeout %s requires ciGateLabel to be set", pathLabel, d)
		}
		p.CIPendingTimeout = d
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

	// A prompt that opts in to auto-merge but did not name its
	// waiting-for-review label gets the built-in name, so every CI-green
	// PR that is NOT opted in to auto-merge is still surfaced for review
	// instead of sitting silently at OutputLabel. Gated on AutoMergeLabel
	// so prompts with neither label (e.g. the built-in plan prompt) stay
	// untouched and the "waitingForReviewLabel requires autoMergeLabel"
	// validation below still trips for misconfigurations.
	if p.WaitingForReviewLabel == "" && p.AutoMergeLabel != "" {
		p.WaitingForReviewLabel = DefaultWaitingForReviewLabel
	}

	if err := p.validate(); err != nil {
		return nil, fmt.Errorf("invalid %s: %w", pathLabel, err)
	}
	return p, nil
}

// Validate reports whether p is a well-formed Prompt. Exposed so alternate
// loaders (e.g. the internal/configdb SQLite store) can reuse the same rules
// LoadPrompt applies.
func (p *Prompt) Validate() error { return p.validate() }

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
	if p.MaxInfraRetries < 0 {
		return fmt.Errorf("maxInfraRetries must be >= 0, got %d", p.MaxInfraRetries)
	}
	if p.MaxTimeouts < 0 {
		return fmt.Errorf("maxTimeouts must be >= 0, got %d", p.MaxTimeouts)
	}
	if p.MaxCIFixes < 0 {
		return fmt.Errorf("maxCIFixes must be >= 0, got %d", p.MaxCIFixes)
	}
	if p.CIPendingTimeout < 0 {
		return fmt.Errorf("ciPendingTimeout must be >= 0, got %s", p.CIPendingTimeout)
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
	if p.QuestionsLabel != "" {
		if !strings.HasPrefix(p.QuestionsLabel, LabelNamespace) {
			return fmt.Errorf("questionsLabel %q must be in the %q namespace", p.QuestionsLabel, LabelNamespace)
		}
		for _, l := range []struct{ kind, val string }{
			{"inputLabel", p.InputLabel},
			{"inProcessLabel", p.InProcessLabel},
			{"outputLabel", p.OutputLabel},
			{"ciGateLabel", p.CIGateLabel},
		} {
			if l.val != "" && p.QuestionsLabel == l.val {
				return fmt.Errorf("questionsLabel %q must differ from %s", p.QuestionsLabel, l.kind)
			}
		}
	}
	if p.AutoMergeLabel != "" && strings.HasPrefix(p.AutoMergeLabel, LabelNamespace) {
		return fmt.Errorf("autoMergeLabel %q must NOT be in the %q namespace (it lives on the PR and must survive loop/* transitions)", p.AutoMergeLabel, LabelNamespace)
	}
	if p.WaitingForReviewLabel != "" && strings.HasPrefix(p.WaitingForReviewLabel, LabelNamespace) {
		return fmt.Errorf("waitingForReviewLabel %q must NOT be in the %q namespace", p.WaitingForReviewLabel, LabelNamespace)
	}
	if p.WaitingForReviewLabel != "" && p.AutoMergeLabel == "" {
		return fmt.Errorf("waitingForReviewLabel %q requires autoMergeLabel to be set", p.WaitingForReviewLabel)
	}
	switch p.MergeMethod {
	case "squash", "merge", "rebase":
	default:
		return fmt.Errorf("mergeMethod %q must be one of squash, merge, rebase", p.MergeMethod)
	}
	if p.MaxConflictFixes < 0 {
		return fmt.Errorf("maxConflictFixes must be >= 0, got %d", p.MaxConflictFixes)
	}
	if p.MergeFixConcurrency < 1 {
		return fmt.Errorf("mergeFixConcurrency must be >= 1, got %d", p.MergeFixConcurrency)
	}
	if p.MaxUnknownMergeabilityPolls < 0 {
		return fmt.Errorf("maxUnknownMergeabilityPolls must be >= 0, got %d", p.MaxUnknownMergeabilityPolls)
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

// marshalFrontMatter is the "for output" mirror of frontMatter: every field
// uses omitempty so a prompt that only sets its three required labels renders
// a two-line front-matter block. Kept separate from frontMatter so the load
// path's strict pointer-based decode stays untouched.
type marshalFrontMatter struct {
	InputLabel                  string            `yaml:"inputLabel,omitempty"`
	InProcessLabel              string            `yaml:"inProcessLabel,omitempty"`
	OutputLabel                 string            `yaml:"outputLabel,omitempty"`
	QuestionsLabel              string            `yaml:"questionsLabel,omitempty"`
	OpenOnly                    *bool             `yaml:"openOnly,omitempty"`
	Concurrency                 int               `yaml:"concurrency,omitempty"`
	Timeout                     string            `yaml:"timeout,omitempty"`
	MaxRestarts                 *int              `yaml:"maxRestarts,omitempty"`
	MaxInfraRetries             *int              `yaml:"maxInfraRetries,omitempty"`
	MaxTimeouts                 *int              `yaml:"maxTimeouts,omitempty"`
	CIGateLabel                 string            `yaml:"ciGateLabel,omitempty"`
	MaxCIFixes                  *int              `yaml:"maxCIFixes,omitempty"`
	CIPendingTimeout            string            `yaml:"ciPendingTimeout,omitempty"`
	MaxIssueUpdates             *int              `yaml:"maxIssueUpdates,omitempty"`
	MaxPRFeedback               *int              `yaml:"maxPRFeedback,omitempty"`
	CIPassLabel                 string            `yaml:"ciPassLabel,omitempty"`
	AutoMergeLabel              string            `yaml:"autoMergeLabel,omitempty"`
	WaitingForReviewLabel       string            `yaml:"waitingForReviewLabel,omitempty"`
	MergeMethod                 string            `yaml:"mergeMethod,omitempty"`
	MaxConflictFixes            *int              `yaml:"maxConflictFixes,omitempty"`
	MergeFixConcurrency         *int              `yaml:"mergeFixConcurrency,omitempty"`
	MaxUnknownMergeabilityPolls *int              `yaml:"maxUnknownMergeabilityPolls,omitempty"`
	Routes                      map[string]string `yaml:"routes,omitempty"`
	UpdateIssueBody             *bool             `yaml:"updateIssueBody,omitempty"`
}

// Marshal renders p as a prompt file (YAML front-matter + markdown body)
// ready to write to disk. Fields set to their package-level default are
// omitted so the exported prompt stays close in shape to what an operator
// wrote by hand. Used by `agentloop config export` (issue #687).
func (p *Prompt) Marshal() ([]byte, error) {
	fm := marshalFrontMatter{
		InputLabel:            p.InputLabel,
		InProcessLabel:        p.InProcessLabel,
		OutputLabel:           p.OutputLabel,
		QuestionsLabel:        p.QuestionsLabel,
		CIGateLabel:           p.CIGateLabel,
		CIPassLabel:           p.CIPassLabel,
		AutoMergeLabel:        p.AutoMergeLabel,
		WaitingForReviewLabel: p.WaitingForReviewLabel,
		Routes:                p.Routes,
	}
	if !p.OpenOnly {
		b := false
		fm.OpenOnly = &b
	}
	if p.Concurrency != 0 && p.Concurrency != DefaultConcurrency {
		fm.Concurrency = p.Concurrency
	}
	if p.Timeout != 0 && p.Timeout != DefaultTimeout {
		fm.Timeout = p.Timeout.String()
	}
	if p.MaxRestarts != DefaultMaxRestarts {
		v := p.MaxRestarts
		fm.MaxRestarts = &v
	}
	if p.MaxInfraRetries != DefaultMaxInfraRetries {
		v := p.MaxInfraRetries
		fm.MaxInfraRetries = &v
	}
	if p.MaxTimeouts != DefaultMaxTimeouts {
		v := p.MaxTimeouts
		fm.MaxTimeouts = &v
	}
	if p.MaxCIFixes != DefaultMaxCIFixes {
		v := p.MaxCIFixes
		fm.MaxCIFixes = &v
	}
	if p.CIPendingTimeout != 0 && p.CIPendingTimeout != DefaultCIPendingTimeout {
		fm.CIPendingTimeout = p.CIPendingTimeout.String()
	}
	if p.MaxIssueUpdates != DefaultMaxIssueUpdates {
		v := p.MaxIssueUpdates
		fm.MaxIssueUpdates = &v
	}
	if p.MaxPRFeedback != DefaultMaxPRFeedback {
		v := p.MaxPRFeedback
		fm.MaxPRFeedback = &v
	}
	if p.MergeMethod != "" && p.MergeMethod != DefaultMergeMethod {
		fm.MergeMethod = p.MergeMethod
	}
	if p.MaxConflictFixes != DefaultMaxConflictFixes {
		v := p.MaxConflictFixes
		fm.MaxConflictFixes = &v
	}
	if p.MergeFixConcurrency != DefaultMergeFixConcurrency {
		v := p.MergeFixConcurrency
		fm.MergeFixConcurrency = &v
	}
	if p.MaxUnknownMergeabilityPolls != DefaultMaxUnknownMergeabilityPolls {
		v := p.MaxUnknownMergeabilityPolls
		fm.MaxUnknownMergeabilityPolls = &v
	}
	if p.UpdateIssueBody {
		b := true
		fm.UpdateIssueBody = &b
	}
	// waitingForReviewLabel defaults to DefaultWaitingForReviewLabel when
	// autoMergeLabel is set — suppress it in that case so the exported
	// document does not re-declare the loader default.
	if p.WaitingForReviewLabel == DefaultWaitingForReviewLabel && p.AutoMergeLabel != "" {
		fm.WaitingForReviewLabel = ""
	}
	front, err := yaml.Marshal(fm)
	if err != nil {
		return nil, fmt.Errorf("marshal prompt front-matter: %w", err)
	}
	body := strings.TrimSpace(p.Body)
	out := []byte("---\n")
	out = append(out, front...)
	out = append(out, []byte("---\n\n")...)
	out = append(out, []byte(body)...)
	out = append(out, '\n')
	return out, nil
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
