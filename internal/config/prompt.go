package config

import (
	"bytes"
	"fmt"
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

	// RouteClose is a reserved route target (not a label): a prompt whose
	// Routes map a token to RouteClose has agentloop CLOSE the issue on that
	// route instead of relabeling it. The agent's final message is posted as
	// a comment first (see loop.finishOne), so the closed issue always
	// records why. Used by the built-in triage prompt for its
	// verified-done / duplicate decisions. Like SupervisorLabel it is a
	// valid route target that names no real label, so EnsureLabel is skipped
	// for it and the route-target validator accepts it.
	RouteClose = "close"

	// CIFailureLabel marks issues that agentloop opened to report a failing
	// CI workflow (see internal/loop checkCIWorkflows). It deliberately
	// lives outside LabelNamespace so the loop/* state-machine
	// transitions (which replace the issue's loop/* label) preserve it —
	// otherwise the marker would be wiped as soon as the code prompt
	// picked the issue up, and a duplicate issue would be opened on the
	// next failing tick.
	CIFailureLabel = "ci-failure"

	// UpstreamSyncLabel marks issues agentloop opened to sync a fork with its
	// upstream (see internal/loop checkUpstreamSync, guettli/agentloop#1370).
	// Like CIFailureLabel it lives outside LabelNamespace so the loop/* state
	// machine preserves it as the sync issue travels through loop/plan ->
	// loop/code; as a plain label it stays the dedup key that keeps one open sync
	// issue at a time rather than opening a fresh one every tick.
	UpstreamSyncLabel = "upstream-sync"

	// SREAlertLabel marks issues agentloop opened from an Alertmanager alert
	// (see internal/alert and the sre built-in prompt, issue #1166). Like
	// CIFailureLabel it lives outside LabelNamespace so the loop/* state-machine
	// transitions preserve it — it is the dedup key that keeps a flapping alert
	// on one issue rather than opening a new one each time it re-fires.
	SREAlertLabel = "sre-alert"
)

// DefaultConcurrency is the per-prompt concurrency when not set.
const DefaultConcurrency = 1

// DefaultTimeout is the per-prompt max-runtime budget when not set. It is the
// budget the worker counts down from its own start, winding down DefaultWindDown
// before it. A run still alive this long PLUS the dispatcher's startup grace
// (agent.Dispatcher.WatchdogGrace) is treated as hung and moved to
// NeedSupervisor by the watchdog (see internal/loop, issue #1327).
const DefaultTimeout = 30 * time.Minute

// DefaultWindDown is how long before the run deadline the worker begins a
// graceful wind-down: it cancels the acpx session and snapshots the environment
// (session + working-tree delta) to the RunStore so a killed run resumes instead
// of restarting (issue #1200). It must comfortably exceed acpx's own SIGTERM
// grace (shutdownGrace, 25s) plus the snapshot pack+upload, and the worker Pod's
// terminationGracePeriodSeconds must exceed it in turn so Kubernetes does not
// SIGKILL mid-upload.
const DefaultWindDown = 90 * time.Second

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

// DefaultMaxOOMRetries caps how many times the loop runner may re-dispatch a
// worker after an out-of-memory kill (the worker container exited 137 with
// reason OOMKilled). Independent from DefaultMaxRestarts so an OOM cannot burn
// the agent-crash retry budget. Kept low (1) because the same inputs will OOM
// again at the same memory limit — one retry guards against a genuinely
// transient spike, after which the issue escalates with a "raise the worker
// memory limit or reduce the task" note rather than looping at the same size.
// Zero disables OOM retry — a single OOM escalates immediately. See issue #1175.
const DefaultMaxOOMRetries = 1

// DefaultMaxReviewCycles caps how many times a ReviewsPR prompt may hand an
// issue back to the coding prompt (its "changes requested" verdict) before the
// issue is escalated to NeedSupervisor. Each cycle costs a full coding run, a
// CI round-trip and another review, so a reviewer and a coder that disagree
// must not trade the issue back and forth indefinitely. Zero means a
// changes-requested verdict escalates immediately instead of ever handing back.
// See issue #1373.
const DefaultMaxReviewCycles = 2

// DefaultMaxCIFixes caps how many times the loop runner may resume the same
// acpx session to fix a CI failure on the PR before escalating to
// NeedSupervisor. Only consulted when CIGateLabel is set. Zero disables CI-fix
// retry entirely (a single failure goes straight to NeedSupervisor).
const DefaultMaxCIFixes = 3

// DefaultCIPendingTimeout bounds how long the CI gate may keep an issue in
// CIGateLabel while CI on the PR keeps reporting pending (workflow
// misconfigured, runner stuck, required check never queued). When exceeded,
// pollCIGateOne escalates the issue to NeedSupervisor instead of waiting
// indefinitely. Since #1574 it only covers CI that has not got going: while a
// workflow run is actively executing, the gate waits up to 6h (see
// ciRunningTimeout in internal/loop). Only consulted when CIGateLabel is set.
// Zero disables the watchdog (today's "wait forever" behaviour).
const DefaultCIPendingTimeout = 30 * time.Minute

// DefaultPendingInfraTimeout bounds how long the watchdog waits before a worker
// Pod that is wedged BEFORE the agent ever started — a missing pull secret
// (CreateContainerConfigError), a bad image (ImagePullBackOff / InvalidImageName),
// a failed init container — is failed fast instead of being left to run out the
// Job's activeDeadlineSeconds (~the full runtime budget). Such a Pod never trips
// Kubernetes' DeadlineExceeded on its own, so without this the issue shows "agent
// running" for the whole budget with no cause surfaced (issue #746 follow-up).
//
// The grace exists so a slow-but-legitimate startup (image pull, init-container
// devcontainer build) is not mistaken for a stuck one: only a Pod still reporting
// a fatal Waiting/terminated reason after this long is failed. Once failed it
// routes through the normal infra-retry budget (MaxInfraRetries), so a genuinely
// transient pull hiccup is simply re-dispatched. Zero disables the fast path —
// the loop then waits for the runtime budget as before.
const DefaultPendingInfraTimeout = 3 * time.Minute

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

	// Timeout bounds how long a single agent run may stay alive, measured from
	// the agent's own start inside the worker. The watchdog additionally allows
	// the dispatcher's startup grace before calling a run hung and moving the
	// issue to NeedSupervisor (see internal/loop watchdog and
	// agent.Dispatcher.WatchdogGrace). Defaults to DefaultTimeout.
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

	// MaxOOMRetries caps how many times the loop runner may re-dispatch a
	// worker after an out-of-memory kill (the worker container exited 137 with
	// reason OOMKilled). Defaults to DefaultMaxOOMRetries. Separate from
	// MaxRestarts so an OOM does not burn the agent-crash retry budget; once
	// exhausted the issue escalates with a "raise the worker memory limit or
	// reduce the task" reason rather than looping at the same memory size. Zero
	// disables OOM retry — a single OOM escalates immediately. See issue #1175.
	MaxOOMRetries int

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

	// PendingInfraTimeout bounds how long the watchdog waits before failing a
	// worker Pod that is wedged before the agent started (missing pull secret,
	// bad image, failed init container) instead of leaving it to run out the
	// runtime budget. Defaults to DefaultPendingInfraTimeout. Zero disables the
	// fast path — the loop then waits for the full hung threshold as before
	// (issue #746 follow-up). The fast-fail window is
	// (PendingInfraTimeout, Timeout + WatchdogGrace], so it is meaningful for
	// any value below that upper bound; set at or above it, the window is empty
	// and the feature silently never fires.
	PendingInfraTimeout time.Duration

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

	// ParkingLabels is the allowlist of plain (non-loop/*) labels this prompt
	// may route an issue to as a free-form parking target — one that takes the
	// issue out of the loop/* state machine and is ensured on first run (e.g.
	// `later` for a backlog decision). A route to a plain label not in this
	// list is rejected at validation time, so a typo in the destructive
	// `close` route (`closed`, `Close`, `cls`) cannot silently create a junk
	// label and park the issue instead of closing it. Reserved sentinels
	// (NeedSupervisor / close) and loop/* targets never need declaring here.
	ParkingLabels []string

	// UpdateIssueBody, when true, makes the prompt's final message rewrite
	// a delimited section in the issue body instead of being posted as a
	// new comment. The section is wrapped in
	// "<!-- agentloop:<Name> -->" / "<!-- /agentloop:<Name> -->" markers
	// so re-runs replace the previous plan instead of stacking comments.
	// Designed for the built-in plan prompt: see internal/loop/loop.go.
	UpdateIssueBody bool

	// ReportIssue, when true, makes a successful run file its final
	// message as a NEW issue rather than commenting on or updating the
	// triggering issue. The loop opens a fresh report issue each run,
	// labelled with the report marker label plus loop/plan (so the
	// planner picks up any gaps), and chains it to the previous report:
	// the new issue links back to its predecessor and a comment on the
	// predecessor points forward to it. The triggering issue itself
	// transitions to OutputLabel as usual and can be re-armed to run the
	// check again. Designed for the built-in repo-check prompt: see
	// internal/loop/repocheck.go.
	ReportIssue bool

	// ReviewsPR marks a prompt whose subject is the code PR of the issue
	// rather than the issue itself. It changes two things (issue #1373):
	//
	//   - the run's prompt gets an "## agentloop: pull request under
	//     review" section naming the PR and its branch, because the
	//     per-issue clone is reset to the repo's base branch on every
	//     start (see clone.refresh) — without it the agent would review
	//     the wrong tree; and
	//   - the run's final message is posted as a comment on that PR
	//     instead of on the issue, which is where a review belongs.
	//
	// A ReviewsPR prompt that finds no PR for its issue fails loudly
	// rather than reviewing the base branch.
	ReviewsPR bool

	// MaxReviewCycles caps how many times this prompt may hand an issue back
	// to another prompt with review findings before the issue is escalated
	// to NeedSupervisor. Defaults to DefaultMaxReviewCycles. Only consulted
	// when ReviewsPR is set. Zero escalates on the first changes-requested
	// verdict instead of handing back at all.
	MaxReviewCycles int

	// Tool names an entry in the loop's acpx-config `tools:` list (see
	// agent.ToolConfig) whose overrides are applied to every run of THIS
	// prompt, regardless of the labels on the issue. Empty (the default)
	// keeps today's behaviour: the run uses the base acpx-config, or the
	// tool the issue's own label selects.
	//
	// It is the per-phase counterpart of the per-issue tool label: a tool
	// label routes a whole issue to another agent, which cannot express
	// "code on Claude, review on Gemini" because one issue carries the same
	// labels through every phase. When both apply, Tool wins for this
	// prompt's runs — the phase-level choice is the more specific one, and
	// a review that silently ran on the writer's own model would defeat the
	// point of having it (issue #1373).
	//
	// Validated at config-load time against the repo's acpx-config
	// (see Repo.validate): naming a tool that does not exist is an error,
	// not a silent fallback to the base agent.
	Tool string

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
	MaxOOMRetries               *int              `yaml:"maxOOMRetries"`
	CIGateLabel                 string            `yaml:"ciGateLabel"`
	MaxCIFixes                  *int              `yaml:"maxCIFixes"`
	CIPendingTimeout            *string           `yaml:"ciPendingTimeout"`
	PendingInfraTimeout         *string           `yaml:"pendingInfraTimeout"`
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
	ParkingLabels               []string          `yaml:"parkingLabels"`
	UpdateIssueBody             *bool             `yaml:"updateIssueBody"`
	ReportIssue                 *bool             `yaml:"reportIssue"`
	ReviewsPR                   *bool             `yaml:"reviewsPR"`
	MaxReviewCycles             *int              `yaml:"maxReviewCycles"`
	Tool                        string            `yaml:"tool"`
	Default                     string            `yaml:"default"`
}

// parsePrompt is the shared front-matter + body parser used by LoadPrompt (a
// test-only file loader under loader_test.go) and LoadDefaultPrompt (embedded
// defaults, part of runtime code). name becomes Prompt.Name; pathLabel is the
// source label used in error messages and stored as Prompt.Path.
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
		MaxOOMRetries:               DefaultMaxOOMRetries,
		CIGateLabel:                 fm.CIGateLabel,
		MaxCIFixes:                  DefaultMaxCIFixes,
		CIPendingTimeout:            DefaultCIPendingTimeout,
		PendingInfraTimeout:         DefaultPendingInfraTimeout,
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
		ParkingLabels:               fm.ParkingLabels,
		Tool:                        fm.Tool,
		ReviewsPR:                   fm.ReviewsPR != nil && *fm.ReviewsPR,
		MaxReviewCycles:             DefaultMaxReviewCycles,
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
	if fm.ReportIssue != nil {
		p.ReportIssue = *fm.ReportIssue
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
	if fm.MaxOOMRetries != nil {
		p.MaxOOMRetries = *fm.MaxOOMRetries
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
	if fm.PendingInfraTimeout != nil {
		d, err := time.ParseDuration(*fm.PendingInfraTimeout)
		if err != nil {
			return nil, fmt.Errorf("parse %s pendingInfraTimeout: %w", pathLabel, err)
		}
		if d < 0 {
			return nil, fmt.Errorf("invalid %s: pendingInfraTimeout %s must not be negative", pathLabel, d)
		}
		p.PendingInfraTimeout = d
	}
	if fm.MaxIssueUpdates != nil {
		p.MaxIssueUpdates = *fm.MaxIssueUpdates
	}
	if fm.MaxPRFeedback != nil {
		p.MaxPRFeedback = *fm.MaxPRFeedback
	}
	if fm.MaxReviewCycles != nil {
		p.MaxReviewCycles = *fm.MaxReviewCycles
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
	if p.MaxOOMRetries < 0 {
		return fmt.Errorf("maxOOMRetries must be >= 0, got %d", p.MaxOOMRetries)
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
	if p.MaxReviewCycles < 0 {
		return fmt.Errorf("maxReviewCycles must be >= 0, got %d", p.MaxReviewCycles)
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
	parking := map[string]bool{}
	for _, l := range p.ParkingLabels {
		if l == "" {
			return fmt.Errorf("parkingLabels: empty label is not allowed")
		}
		if strings.HasPrefix(l, LabelNamespace) {
			return fmt.Errorf("parkingLabels %q must NOT be in the %q namespace (a parking target takes the issue OUT of the loop state machine)", l, LabelNamespace)
		}
		parking[l] = true
	}
	for token, target := range p.Routes {
		if token == "" {
			return fmt.Errorf("routes: empty token is not allowed")
		}
		if target == "" {
			return fmt.Errorf("routes[%q]: target label must not be empty", token)
		}
		// SupervisorLabel and RouteClose are reserved sentinels, not labels
		// (finishOne escalates / closes the issue). A loop/*-namespaced target
		// is a state transition, validated for existence at repo scope.
		if target == SupervisorLabel || target == RouteClose || strings.HasPrefix(target, LabelNamespace) {
			continue
		}
		// Any other plain label is a free-form parking target: it takes the
		// issue out of the loop and is ensured on first run. It MUST be
		// declared in parkingLabels so a typo in the destructive `close` route
		// (`closed`, `Close`, `cls`) is rejected here instead of silently
		// creating a junk label and parking the issue instead of closing it.
		if !parking[target] {
			return fmt.Errorf("routes[%q] target %q is not a reserved sentinel (%q or %q), a %q label, or a declared parkingLabels entry", token, target, SupervisorLabel, RouteClose, LabelNamespace)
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
