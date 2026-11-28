// Package config holds the runtime data model the daemon reads from the
// SQLite configuration database. The v1 file loader (config.yaml + prompts/
// on disk) was removed in issue #839; the disk-loading helpers survive only
// as test-only fixtures under loader_test.go.
package config

import (
	"fmt"
	"strings"
	"time"

	"github.com/guettli/agentloop/internal/meta"
	"github.com/guettli/agentloop/internal/notify"
)

// DefaultHeadBranch is used when the repo row does not set headBranch.
const DefaultHeadBranch = "main"

// DefaultRateLimitWindow and DefaultRateLimitMax are the per-issue rate-limit
// defaults applied when the repo row does not set rateLimitWindow /
// rateLimitMax. They re-export the values defined by the meta package so the
// rate-limit machinery and the configuration agree on a single source of
// truth.
const (
	DefaultRateLimitWindow = meta.DefaultRateLimitWindow
	DefaultRateLimitMax    = meta.DefaultRateLimitMax
)

// DefaultIdleAlertWindow is used when the repo row does not set
// idleAlertWindow. See Config.IdleAlertWindow.
const DefaultIdleAlertWindow = 6 * time.Hour

// DefaultStuckAlertWindow is used when the repo row does not set
// stuckAlertWindow. See Config.StuckAlertWindow.
const DefaultStuckAlertWindow = 30 * time.Minute

// DefaultChatQuestionRoute is the loop-route token finishOne treats as "the
// agent has a question for the human — park the issue and let the human
// answer via the AgentLoop UI chat" (issue #851).
const DefaultChatQuestionRoute = "question"

// DefaultChatRetention is the sliding window after which a chat thread on a
// closed issue is swept from disk (issue #851). Zero disables the sweep.
const DefaultChatRetention = 720 * time.Hour

// Config is the per-repo configuration record — the shape the daemon reads
// out of the config DB and, in tests, the shape LoadRepo parses from a
// loops/REPO-NAME/config.yaml file.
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

	// PreflightCommands are per-repo capability probes the worker runs on a
	// freshly-cloned tree BEFORE dispatching the agent (see internal/loop and
	// runissue workerPreflight). Each must exit 0; a non-zero exit fails the
	// preflight loudly (capability_probe_preflight_failed) WITHOUT consuming the
	// code/CI-fix budget. The probes are the same for every issue, so a second
	// failure in a row parks the whole loop — one log line, one notification,
	// the agentloop_probe_hold gauge, nothing escalated — until a run passes the
	// probes again (issue #1481; see internal/loop/probehold.go). An
	// environment that cannot validate the project (a missing SDK, an unreachable build engine) surfaces
	// as an operator-actionable "fix the worker" signal at dispatch time rather
	// than as the agent guessing fixes it cannot check and exhausting its
	// retries one slow CI round-trip at a time. Each entry is run via `sh -c`,
	// so it may use a pipeline or arguments (e.g. "task analyze --help",
	// "dart --version"). Empty (the default) runs only the built-in basic-tool
	// checks, so existing repos are unaffected. A failing probe's combined
	// output tail is quoted into the (operator- and forge-visible) escalation,
	// so a probe should not print secrets — prefer a "--version"/"--help" that
	// proves reachability without dumping the environment.
	PreflightCommands []string

	// RateLimitWindow and RateLimitMax bound the per-issue agent start rate
	// (see meta.RateLimitOK). Default to DefaultRateLimitWindow and
	// DefaultRateLimitMax, matching README's "do not start an agent more often
	// than 10 times per hour".
	RateLimitWindow time.Duration
	RateLimitMax    int

	// MaxIssueCostUSD caps the cumulative estimated agent spend on a single
	// issue across all of its runs (plan + code, every retry and resume). Once
	// an issue's running total reaches this many dollars the loop stops
	// starting or resuming agents on it and escalates to a human via
	// NeedSupervisor instead of quietly burning more budget (issue #976). The
	// per-run cost is acpx's reported CostUSD when present, otherwise a
	// flat-rate token estimate (see agent.EstimateCostUSD). Clearing the
	// NeedSupervisor label resets the accumulator and re-authorises a fresh
	// budget. Zero (the default) disables the cap entirely, so existing loops
	// keep today's behaviour until an operator opts in.
	MaxIssueCostUSD float64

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

	// Chat configures the private "answer an agent's question from your phone"
	// surface (issue #851). The zero value keeps existing loops on today's
	// behaviour; setting Enabled=true wires the label-park + resume flow.
	Chat ChatConfig
	// RepoTriggeredJobs opts this loop into running Kubernetes Jobs declared in
	// the watched repo under .agentloop/jobs/*.yaml (issue #1209). Off by
	// default: a job config appearing in the repo does nothing unless the
	// operator enables it here. Even when enabled, a config runs only at a
	// content hash pinned in ApprovedJobHashes, and only under the restricted
	// policy clamp in internal/repotrigger. On an enabled loop, push access to
	// a matched branch plus an operator pin equals job-execution rights.
	RepoTriggeredJobs bool

	// ApprovedJobHashes pins repo-committed job configs by content hash:
	// job name -> approval hash (see repotrigger.ApprovalHash). A repo job
	// runs only at a hash listed here, so a contributor — or an agentloop
	// agent that authors commits — committing a new or edited config cannot
	// run it until the operator pins that exact version. Empty means nothing
	// is approved.
	ApprovedJobHashes map[string]string
	// RepoJobServiceAccount overrides the restricted ServiceAccount that
	// repo-triggered Jobs run under (issue #1213). Empty uses the built-in
	// default (repotrigger.DefaultServiceAccount). The clamp forces this SA
	// onto every dispatched pod and rejects a config that tries to set its own.
	RepoJobServiceAccount string

	// RepoJobAllowedRegistries, when non-empty, restricts repo-triggered Job
	// container images to those with one of these prefixes (issue #1213). A
	// config whose image is not from an allowed registry is rejected by the
	// policy clamp. Empty disables the registry check.
	RepoJobAllowedRegistries []string

	// RepoRoutingEnabled opts this loop into the repo-routing lane (issue
	// #1047): when an allowlisted author files an issue that reads as
	// belonging in a *different* repository configured in this AgentLoop
	// instance, the loop asks the author to confirm and then moves the issue
	// there. Off by default. Even when on, the lane only ever considers the
	// OTHER repos the operator has configured (threaded in as
	// Runner.RepoRoutingTargets) — never an arbitrary repo the forge token
	// happens to see — and only acts after an explicit "yes" reply. Moving an
	// issue is GitHub-only (the transferIssue mutation); on other forges the
	// lane comments that a manual move is needed.
	RepoRoutingEnabled bool

	// SREAlertsEnabled opts this loop into the SRE alert receiver (issue
	// #1166): POST /alerts/<loop> then accepts Prometheus Alertmanager webhook
	// deliveries, the traditional summarizer turns each firing alert into an
	// issue labelled loop/sre (deduplicated on alertname+severity), and the sre
	// agent root-causes it and either opens a PR or posts a conclusion. Off by
	// default; the endpoint returns 503 until an operator enables it here. The
	// delivery is authenticated with the same WebhookSecret the forge webhook
	// uses (falling back to the daemon-wide default), so no separate secret is
	// needed.
	SREAlertsEnabled bool
}

// ChatConfig configures the AgentLoop UI's private per-issue chat thread.
// The mechanism is a thin veneer over the existing label state machine: an
// agent that emits the QuestionRoute route parks its issue on a "waiting"
// label, a chat message from the human restores the input label, and the
// same acpx session is resumed with the human's message folded into the
// next prompt. Issue #851.
type ChatConfig struct {
	// Enabled turns the feature on. When false, finishOne does not treat the
	// question route specially, resumeParkedChats is a no-op, and the REST
	// endpoints return 404.
	Enabled bool
	// QuestionRoute is the loop-route token that means "I have a question".
	// A prompt declares its question-parking transition by wiring this
	// token to a waiting label in Prompt.Routes; that label must not be
	// the InputLabel of any prompt so start() never picks the parked issue
	// up. Defaults to DefaultChatQuestionRoute.
	QuestionRoute string
	// Retention is how long chat threads on closed issues are kept before
	// the periodic sweeper removes them. Defaults to DefaultChatRetention.
	// Zero disables the sweep.
	Retention time.Duration
}

// AllowsLogin reports whether login is on the allowlist (Usernames ∪
// BotUsernames): an issue or PR author the loop may act for. Forge logins are
// case-insensitive, so the match is too, and an empty login (the forge did not
// say who) is never allowed. The loop and the Web UI share this one check so
// they cannot drift apart (guettli/agentloop#1596).
func (c *Config) AllowsLogin(login string) bool {
	if login == "" {
		return false
	}
	for _, list := range [][]string{c.Usernames, c.BotUsernames} {
		for _, u := range list {
			if strings.EqualFold(login, u) {
				return true
			}
		}
	}
	return false
}

func (c *Config) applyDefaults() {
	if c.HeadBranch == "" {
		c.HeadBranch = DefaultHeadBranch
	}
	if c.Chat.QuestionRoute == "" {
		c.Chat.QuestionRoute = DefaultChatQuestionRoute
	}
	if c.Chat.Retention == 0 {
		c.Chat.Retention = DefaultChatRetention
	}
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
	if c.MaxIssueCostUSD < 0 {
		return fmt.Errorf("maxIssueCostUSD must be >= 0, got %g", c.MaxIssueCostUSD)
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
	if c.Chat.Retention < 0 {
		return fmt.Errorf("chat.retention must be >= 0, got %s", c.Chat.Retention)
	}
	return nil
}
