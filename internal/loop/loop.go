// Package loop runs one loops/REPO-NAME directory: it drives the issue label
// state machine (see README "Label state machine") using the tracker,
// per-issue meta stores, locks, clones and the acpx agent runner.
package loop

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	forges "github.com/git-pkgs/forge"

	"github.com/guettli/agentloop/internal/agent"
	"github.com/guettli/agentloop/internal/alert"
	"github.com/guettli/agentloop/internal/clone"
	"github.com/guettli/agentloop/internal/config"
	"github.com/guettli/agentloop/internal/gitcred"
	"github.com/guettli/agentloop/internal/lock"
	"github.com/guettli/agentloop/internal/meta"
	"github.com/guettli/agentloop/internal/metrics"
	"github.com/guettli/agentloop/internal/notify"
	"github.com/guettli/agentloop/internal/ratelimits"
	"github.com/guettli/agentloop/internal/repotrigger"
	"github.com/guettli/agentloop/internal/tracing"
	"github.com/guettli/agentloop/internal/tracker"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

// SupervisorLabel is added to an issue that needs human attention. It is always
// treated as a global exclusion label.
const SupervisorLabel = config.SupervisorLabel

// RouteClose is the reserved route target that makes finishOne close the issue
// (after posting the agent's final message as a comment) instead of relabeling
// it. See config.RouteClose and the built-in triage prompt.
const RouteClose = config.RouteClose

// promptHasCloseRoute reports whether any of the prompt's routes target
// RouteClose — i.e. this is a triage-style prompt that can close issues. Such
// a prompt must record a reason for every decision, so finishOne rejects a run
// that produced no final message (see the empty-text guard).
func promptHasCloseRoute(p *config.Prompt) bool {
	for _, target := range p.Routes {
		if target == RouteClose {
			return true
		}
	}
	return false
}

// PlanPRLabel marked the do-not-merge plan PRs the loop used to open
// before #432 moved the plan into the issue body itself. The loop no
// longer opens such PRs, but the label and the constant are retained so
// the code-PR reaper still skips any pre-#432 plan PR a human hasn't
// closed yet.
const PlanPRLabel = "do-not-merge"

const (
	lockFile          = "agent.lock"
	metaSuffix        = ".meta"
	defaultCrashWatch = 5 * time.Second
	defaultCrashPoll  = 100 * time.Millisecond

	// cleanupKeepRuns is how many of the most recent run directories to keep
	// after a terminal transition, regardless of age (post-mortem history).
	cleanupKeepRuns = 5
	// cleanupRunMargin is added to the configured rate-limit window when
	// pruning run dirs so the rate-limiter, which counts starts within that
	// window, keeps seeing every relevant run after a prune.
	cleanupRunMargin = 10 * time.Minute

	// stderrTailMax bounds how many bytes of the agent's stderr tail are
	// attached to a failure comment. Sized to leave headroom under the
	// tracker's per-comment length limit (GitHub: 65 KB) even after the
	// surrounding note text and code-fence markup.
	stderrTailMax = 16 * 1024
)

// Runner processes one loop.
type Runner struct {
	Repo    *config.Repo
	Acpx    *agent.Config
	Tracker tracker.Tracker

	// Notifier fans a supervisor escalation out to every configured channel
	// (see internal/notify). nil disables notifications — equivalent to an
	// empty SupervisorNotifyURLs list, used by tests that don't care.
	Notifier notify.Notifier

	// IssuesDir is loops/REPO-NAME/issues.
	IssuesDir string

	// Now is the clock; defaults to time.Now.
	Now func() time.Time

	// Bin overrides the acpx binary (tests). Empty means "acpx".
	Bin string

	// HelperCmd is the git credential.helper used for the LEADER's own transient
	// git ops (clone/fetch via clone.CredArgs). It is typically
	// "!'<abs agentloop path>' git-credential" pointing at the leader's own
	// binary. Empty disables credential handling entirely (tests use file://
	// origins that need no credentials).
	HelperCmd string

	// WorkerHelperCmd is the git credential.helper INSTALLED into each clone
	// (see internal/gitcred) for the WORKER to invoke on push. It points at the
	// --worker-binary path so the helper binary resolves inside a devcontainer
	// worker, whose image lacks the leader's binary path. Empty falls back to
	// HelperCmd — correct for non-devcontainer mode, where the worker runs the
	// same image as the leader so the paths coincide.
	WorkerHelperCmd string

	// CrashWatch is how long startOne watches a freshly started agent for an
	// early crash; defaults to 5s. CrashPoll is the poll interval.
	CrashWatch time.Duration
	CrashPoll  time.Duration

	// SyncBranch refreshes the local branch in a clone with upstream changes
	// before a resumed acpx session is dispatched (process-crash restart and
	// CI-fix relaunch). nil means clone.SyncBranch — tests inject a no-op.
	SyncBranch func(ctx context.Context, dir string) error

	// HasUnmergedPaths reports whether dir's working tree currently contains
	// conflict markers. The CI-fix relaunch consults it to classify a
	// SyncBranch failure as a real conflict-with-base (route to the
	// conflict-fix relaunch) versus a transient network error (retry next
	// tick). nil means clone.HasUnmergedPaths — tests inject canned results.
	HasUnmergedPaths func(dir string) (bool, error)

	// AbortMerge cleans up a half-finished merge left behind by a failing
	// SyncBranch, so the resumed agent starts from a clean tree. nil means
	// clone.AbortMerge — tests inject a no-op.
	AbortMerge func(ctx context.Context, dir string) error

	// HasCommit reports whether dir's object database contains sha. The
	// mirror-lag check (issue #449) calls it after fetch to confirm the
	// forge-reported HEAD is actually present. nil means clone.HasCommit —
	// tests inject a stub that returns true so synthetic SHA fixtures keep
	// passing without staging a full git commit just to satisfy the verify.
	HasCommit func(ctx context.Context, dir, sha string) (bool, error)

	// repoTriggerScan lists (path, blobSHA) at the clone-cache head plus the
	// head SHA, for the repo-triggered-jobs scan (issue #1209). nil means the
	// real clone-backed implementation (defaultRepoTriggerScan); tests inject
	// canned trees so the tick stays hermetic.
	RepoTriggerScan func(ctx context.Context, dir, headBranch string) ([]repotrigger.Blob, string, error)

	// DevcontainerInGit reports whether the repo's git head carries
	// .devcontainer/devcontainer.json, for the devcontainer-activation warning
	// (issue #1078). nil means the real clone-cache-backed implementation
	// (devcontainerInGit); tests inject a canned answer so the tick stays
	// hermetic.
	DevcontainerInGit func(ctx context.Context) (bool, error)

	// DevcontainerRef returns the base branch's devcontainer ref, for
	// prebuilt devcontainer images (#1516 A3). nil means the real
	// clone-cache-backed implementation (devcontainerRef); tests inject a
	// canned ref.
	DevcontainerRef func(ctx context.Context) (agent.DevcontainerRef, error)

	// DispatchRepoJob creates a policy-clamped, TTL-less Job for a
	// repo-triggered job config. attempt distinguishes retry re-dispatches
	// (issue #1212). The scheduler wires it to the k8s JobDispatcher; nil
	// disables the feature (the local dispatcher cannot run cluster Jobs).
	// Tests capture the requests.
	DispatchRepoJob func(ctx context.Context, name string, attempt int, labels map[string]string, podSpec map[string]any, backoffLimit int32, deadlineSecs int64) (string, error)

	// RepoJobPhase reports the coarse state of a dispatched repo-triggered Job
	// ("running"/"succeeded"/"failed"/"gone") so the retry loop can reconcile
	// it (issue #1212). nil skips reconciliation (jobs are dispatched but not
	// followed). Set by the scheduler alongside DispatchRepoJob.
	RepoJobPhase func(ctx context.Context, jobName string) (string, error)

	// Dispatcher launches the per-issue agent and reports whether previously
	// launched instances are still alive. It is a hard requirement: agentloop
	// only ships the Kubernetes JobDispatcher, and callers must wire one in
	// (production code does this in cmd/scheduler.go's dispatcherFactory; tests
	// inject a stub). A nil Dispatcher causes startOne and live to panic so the
	// misconfiguration surfaces immediately instead of as a confusing
	// nil-method-set deref later in the loop.
	Dispatcher agent.Dispatcher

	// ModelProxy is true when every worker sends its model requests through
	// the daemon's model proxy (--model-proxy-worker-url, #1585). An auth or
	// credit failure then parks the loop in a model-proxy hold instead of the
	// Claude auth hold, even without the proxy's marker (#1591).
	ModelProxy bool

	// Metrics receives the per-tick counters at the end of each Run. nil
	// disables recording — the cron entrypoint and most tests leave it unset.
	// The daemon shares one Registry across every loop so /metrics serves a
	// single coherent snapshot.
	Metrics *metrics.Registry

	// PriorityIssues is the per-tick wake-hint set: issue numbers the daemon was
	// just asked to act on (a UI comment/transition, or a webhook). They are
	// prioritised like Urgent-labelled issues for this tick — sorted to the
	// front of each prompt's input queue and allowed to bypass the Concurrency
	// cap — so a just-touched issue does not wait behind the rest of the queue
	// (issue #448). nil/empty means no hints (the periodic safety-net tick).
	// A fresh Runner is built per tick, so this naturally resets each round.
	PriorityIssues map[int]bool

	// PriorityPRs is the per-tick "this PR is the one that just changed" hint
	// set the daemon fills from a verified webhook (issue #556). When non-empty
	// the per-prompt pollPRFeedback / pollCIGates / pollAutoMerge passes
	// short-circuit to just the listed PRs instead of iterating every issue
	// carrying the prompt's OutputLabel / CIGateLabel — turning a single
	// PR-comment delivery into a single PR-feedback fetch, not a full scan.
	// nil/empty leaves the broad scan behaviour (the periodic safety-net tick).
	// A fresh Runner is built per tick, so this naturally resets each round.
	PriorityPRs map[int]bool

	// RepoTriggerOnly narrows this tick to the repo-triggered-job scan and
	// skips everything else — the prompts, the polls, the reconciles, the
	// body sweeps. Set by a push-webhook wake (issue #1224), which is the only
	// wake carrying no issue, PR or CI meaning: a push cannot have changed an
	// issue's loop/* state, so a full pass would spend forge quota to discover
	// nothing. The daemon clears it if any other wake for the same loop lands
	// before the tick drains, so a push arriving alongside an issue event
	// still runs the whole tick. Periodic safety-net ticks leave it false.
	// A fresh Runner is built per tick, so this naturally resets each round.
	RepoTriggerOnly bool

	// ChatFinalizeOnly narrows this tick to the repo-chat sweep (scanRepoChats)
	// and skips everything else — the forge preflight, the label sweep, the
	// prompts, the polls, the body sweeps. Set by a worker-completion wake
	// (issue #1295): when a chat run's worker finishes, appending its reply to
	// the thread is a tiny local write that needs none of the rest of the
	// reconcile, so paying for a full pass just to surface one reply is pure
	// cost. The daemon clears it if any other wake for the same loop lands
	// before the tick drains, so a finalize event arriving alongside a webhook
	// still runs the whole tick. Periodic safety-net ticks leave it false.
	// A fresh Runner is built per tick, so this naturally resets each round.
	ChatFinalizeOnly bool

	// OpenedIssues is the per-tick "freshly opened" hint set: issue numbers
	// the webhook layer reported as issues/opened since the previous tick.
	// syncWaitStateForOpenIssues visits these issues first when it sweeps the
	// top-of-body "Current state:" line (#591), so a freshly-opened issue gets
	// its "received, queued" acknowledgement as early in the tick as the old
	// agentloop:seen fast-path used to provide it. nil/empty just leaves the
	// sweep in plain numeric order — every open issue is still visited. A
	// fresh Runner is built per tick, so this naturally resets each round.
	OpenedIssues map[int]bool

	// WebhookOK is true when the loop's forge webhook is wired (auto-install
	// succeeded). When false, every input issue start() touches is annotated
	// with a visible managed block warning that it was found by periodic
	// search rather than a real-time event — see annotateWebhookMissing.
	// WebhookReason is a short human-readable hint shown inside that block
	// (e.g. "AGENTLOOP_WEBHOOK_SECRET unset on the daemon" or
	// "auto-install failed: HTTP 403 …"). Issue #540.
	WebhookOK     bool
	WebhookReason string

	// stats accumulates the counters emitted as a one-line structured summary
	// at the end of each Run. It is reset on every Run call.
	stats *tickStats
	// tickStart is when the current tick began; the parked-queue sweep skips
	// queues parked after it (see applyParkedQueueOne).
	tickStart time.Time

	// cloneCacheReady (and cloneCacheErr) memoise the per-tick refresh of the
	// shared clone cache so the forge is contacted at most once even when
	// several per-issue clones are seeded from it. A fresh Runner is built per
	// tick (see main.go / scheduler.go), so the memoisation naturally resets
	// at tick boundaries.
	cloneCacheReady bool
	cloneCacheErr   error

	// prefetchedPRStatus is the per-prompt prefetch of BatchPRStatus filled
	// in by pollCIGates / pollAutoMerge at the start of each scan. The
	// per-issue handlers (pollCIGateOne, pollAutoMergeOne,
	// handleCIGateMergeability) look up by PR number to avoid the per-PR
	// GetPR + GetCIStatus REST round-trip the broad scan would otherwise
	// fan out into (issue #557). A missing entry (PR opened mid-tick, batch
	// error, non-GitHub forge) makes each handler fall back to the per-PR
	// path so the broad-scan tick still makes forward progress. nil means
	// "no prefetch for this scan" — every handler then hits the per-PR
	// primitives directly, preserving today's behaviour. A fresh Runner is
	// built per tick, so the slot naturally resets at tick boundaries.
	prefetchedPRStatus map[int]*tracker.PRStatus

	// OnForgeRateLimit is invoked whenever the poll loops observe a forge
	// rate-limit response. nil disables the hook — production code leaves
	// it unset; tests inject one to assert the rate-limit branch fired.
	OnForgeRateLimit func(promptName string, issue int, op string, resetAt time.Time)

	// RateLimits, when non-nil, receives one entry per observed forge
	// rate-limit hit so the Web UI can render a global banner and a
	// per-loop detail without going through the forge (issue #511). The
	// daemon shares one tracker across every loop so the banner sees a
	// single coherent snapshot; tests usually leave it unset.
	RateLimits RateLimitReporter

	// ForgeAuth, when non-nil, receives this loop's forge-token health on
	// every write-access preflight so the Web UI can render a "token
	// unauthorized / expires soon" banner without going through the forge
	// (issue #973). The daemon shares one tracker across every loop; tests
	// usually leave it unset.
	ForgeAuth ForgeAuthReporter

	// RepoRoutingTargets is the set of OTHER repositories configured in this
	// AgentLoop instance, threaded in by the scheduler (issue #1047). The
	// repo-routing lane offers to move an issue that was filed in the wrong
	// repo to the matching one; candidate destinations come SOLELY from this
	// list, which is what enforces "only configured repos, never an arbitrary
	// repo the forge token can see". nil/empty disables the lane, as does
	// Config.RepoRoutingEnabled being false. A fresh Runner is built per tick,
	// so this is repopulated each round.
	RepoRoutingTargets []RepoRoutingTarget
}

// RepoRoutingTarget identifies one candidate destination repository for the
// repo-routing lane: its loop Name (shown to the human in the confirmation
// prompt) and RepoURL (parsed to host/owner/repo when a move is executed). It
// is one of the OTHER repos configured in this AgentLoop instance.
type RepoRoutingTarget struct {
	Name    string
	RepoURL string
}

// ForgeAuthReporter is the subset of *forgetoken.Tracker the loop runner uses
// to publish its forge-token health. It is an interface so the loop package
// does not import forgetoken when the daemon does not wire it (tests, plain
// `agentloop serve`). Both methods report whether the call crossed a
// reachable⇄unauthorized boundary so the runner logs/notifies once per outage.
type ForgeAuthReporter interface {
	NoteFailure(loop, repo string, expiry, now time.Time) bool
	NoteOK(loop, repo string, expiry, now time.Time) bool
}

// RateLimitReporter is the subset of *ratelimits.Tracker the loop runner
// uses to publish observed forge throttles. It is kept as an interface so
// the loop package does not have to import ratelimits at all when the
// daemon does not wire it (tests, `agentloop serve`).
type RateLimitReporter interface {
	Note(state ratelimits.State)
}

// toRateLimitsKind maps the tracker package's RateLimitKind into the
// ratelimits package's Kind alias. The two enums are kept identical in
// values so the conversion is a string copy; the wrapper exists so the
// loop package isolates ratelimits from tracker.
func toRateLimitsKind(k tracker.RateLimitKind) ratelimits.Kind {
	switch k {
	case tracker.RateLimitPrimary:
		return ratelimits.KindPrimary
	case tracker.RateLimitSecondary:
		return ratelimits.KindSecondary
	default:
		return ratelimits.KindUnknown
	}
}

// dispatcher returns r.Dispatcher. It panics if no dispatcher was wired so
// that a misconfigured caller fails immediately instead of through a confusing
// nil-method deref further down.
func (r *Runner) dispatcher() agent.Dispatcher {
	if r.Dispatcher == nil {
		panic("loop.Runner: Dispatcher is required (wire a k8s.JobDispatcher; agentloop has no local fallback)")
	}
	return r.Dispatcher
}

// watchdogGrace is the dispatcher's startup and wind-down allowance: how long
// past a prompt's Timeout a still-live run may legitimately be before the
// watchdog may call it hung. See agent.Dispatcher.WatchdogGrace and issue #1327.
func (r *Runner) watchdogGrace() time.Duration {
	return r.dispatcher().WatchdogGrace()
}

// workerHelper is the credential.helper to install into a clone for the worker
// to run. It prefers WorkerHelperCmd (the --worker-binary path, which resolves
// inside a devcontainer worker) and falls back to HelperCmd when unset, so
// non-devcontainer deployments and tests keep their existing behaviour.
func (r *Runner) workerHelper() string {
	if r.WorkerHelperCmd != "" {
		return r.WorkerHelperCmd
	}
	return r.HelperCmd
}

// dispatch starts an agent run via the configured dispatcher.
func (r *Runner) dispatch(ctx context.Context, issue agent.Issue, spec agent.StartSpec) (lock.Info, error) {
	// Forward the repo's per-run preflight probes to every worker launch,
	// uniformly across all lanes, from this single chokepoint (issue: agents
	// running blind when their validation toolchain is missing). Set here rather
	// than at each StartSpec literal so a new dispatch path cannot silently drop
	// the gate.
	if spec.PreflightCommands == nil {
		spec.PreflightCommands = r.Repo.Config.PreflightCommands
	}
	// Backstop for a lane that does not check the developer hold itself
	// (#1516 B3); the lanes return early so they leave no half-started run.
	// The gate orders this against a takeover in the web UI: either the
	// hold is written first and this refuses, or the dispatch is recorded
	// first and the takeover refuses.
	g := issueGate(r.Repo.Name, issue.Number)
	g.mu.Lock()
	defer g.mu.Unlock()
	if r.devHeld(issue.Number) {
		return lock.Info{}, fmt.Errorf("issue %d: %w", issue.Number, ErrDevHeld)
	}
	info, err := r.dispatcher().Start(ctx, issue, spec)
	if err == nil {
		g.lastDispatch = time.Now()
	}
	return info, err
}

// acpxFor resolves the acpx-config to run for a specific issue. When the
// repo's acpx-config declares AI tools (see agent.ToolConfig) and the issue
// carries a tool's label, the returned config is the base config with that
// tool's overrides applied; otherwise it is the base config. The result never
// carries the tool list, so the worker Pod only ever sees a plain resolved
// config. A nil r.Acpx passes through unchanged (defensive; a live loop always
// has one).
func (r *Runner) acpxFor(ctx context.Context, p *config.Prompt, issue forges.Issue) *agent.Config {
	if r.Acpx == nil {
		return nil
	}
	labels := labelNames(issue)
	// A prompt-level tool wins over the issue's tool label for this prompt's
	// runs. The label routes a whole issue to one agent, which cannot express
	// "code on Claude, review on Gemini" — one issue carries the same labels
	// through every phase — and a review that silently ran on the model that
	// wrote the code would defeat the point of having it (issue #1373).
	if p != nil && p.Tool != "" {
		out, err := r.Acpx.ResolveTool(p.Tool)
		if err == nil {
			slog.InfoContext(ctx, "prompt routed to AI tool by prompt config",
				"component", "loop", "issue", issue.Number, "prompt", p.Name, "tool", p.Tool,
				"agent", out.Agent)
			return out
		}
		// Config validation rejects an unknown tool at load time, so this is
		// a config that changed underneath a running loop. Fall back to the
		// label/base resolution rather than failing the run, but say so
		// loudly: the phase is now running on an agent nobody selected.
		slog.ErrorContext(ctx, "prompt tool could not be resolved; falling back to the base acpx-config",
			"component", "loop", "issue", issue.Number, "prompt", p.Name, "tool", p.Tool, "err", err)
	}
	if tool := r.Acpx.ResolvedTool(labels); tool != "" {
		slog.InfoContext(ctx, "issue routed to AI tool by label",
			"component", "loop", "issue", issue.Number, "tool", tool)
	}
	return r.Acpx.Resolve(labels)
}

// promptTimeoutSecs returns the prompt's per-run timeout budget in whole
// seconds, for use as StartSpec.TimeoutSecs. Zero means "no per-prompt
// override" — the dispatcher then falls back to the loop-wide acpx-config
// default.
func promptTimeoutSecs(p *config.Prompt) int {
	if p == nil || p.Timeout <= 0 {
		return 0
	}
	return int(p.Timeout / time.Second)
}

// live reports whether the lock owner identified by info is still alive,
// going through the configured dispatcher so K8s mode can poll a Job's status
// instead of /proc.
func (r *Runner) live(info lock.Info) bool {
	return r.dispatcher().Live(info)
}

// isHeldLive is the dispatcher-aware liveness check: read the lockfile and ask
// the dispatcher (rather than lock.Live directly, so tests can fake liveness)
// whether its owner is alive. Returns the Info, a liveness bool, and any I/O
// error.
func (r *Runner) isHeldLive(path string) (lock.Info, bool, error) {
	info, ok, err := lock.Read(path)
	if err != nil || !ok {
		return lock.Info{}, false, err
	}
	return info, r.live(info), nil
}

// syncBranch resolves the configured SyncBranch hook, defaulting to the real
// clone.SyncBranch when none is set so production code does not have to wire
// it explicitly.
func (r *Runner) syncBranch(ctx context.Context, dir string) error {
	if r.SyncBranch != nil {
		return r.SyncBranch(ctx, dir)
	}
	return clone.SyncBranch(ctx, dir)
}

// hasUnmergedPaths resolves the configured HasUnmergedPaths hook, defaulting
// to clone.HasUnmergedPaths when none is set.
func (r *Runner) hasUnmergedPaths(dir string) (bool, error) {
	if r.HasUnmergedPaths != nil {
		return r.HasUnmergedPaths(dir)
	}
	return clone.HasUnmergedPaths(dir)
}

// hasCommit resolves the configured HasCommit hook, defaulting to
// clone.HasCommit when none is set.
func (r *Runner) hasCommit(ctx context.Context, dir, sha string) (bool, error) {
	if r.HasCommit != nil {
		return r.HasCommit(ctx, dir, sha)
	}
	return clone.HasCommit(ctx, dir, sha)
}

// abortMerge resolves the configured AbortMerge hook, defaulting to
// clone.AbortMerge when none is set.
func (r *Runner) abortMerge(ctx context.Context, dir string) error {
	if r.AbortMerge != nil {
		return r.AbortMerge(ctx, dir)
	}
	return clone.AbortMerge(ctx, dir)
}

// Run executes the loop once: ensure labels exist, then for each prompt finish
// completed agents and start new ones.
//
// Errors are collected rather than fatal: one failing prompt (or one failing
// issue within a prompt) must not prevent the others from being processed,
// otherwise a single unresolvable error would block the whole loop forever. All
// collected errors are joined and returned, so the caller still learns that
// something failed (and the overall command exits non-zero).
func (r *Runner) Run(ctx context.Context) (runErr error) {
	// The tick is the unit of work, so it is the root span: every forge call,
	// every dispatched agent Job and every log line below this point hangs
	// under it. The named return means the deferred End sees the tick's real
	// outcome, the same way the metrics defer below does.
	ctx, span := tracing.Tracer().Start(ctx, "tick",
		trace.WithAttributes(attribute.String("agentloop.loop", r.Repo.Name)))
	defer func() {
		if runErr != nil {
			span.SetStatus(codes.Error, runErr.Error())
			span.RecordError(runErr)
		}
		span.End()
	}()

	r.stats = newTickStats()
	// Pre-seed every prompt's InputLabel so the summary line has a stable
	// shape: it always lists every configured prompt, even when start() never
	// reached the input fetch (early error, or zero matching issues).
	for _, p := range r.Repo.Prompts {
		r.stats.inputs[p.InputLabel] = 0
	}
	defer r.stats.log(r.Repo.Name)
	// Record per-tick metrics. The named return runErr is bound after the
	// errors.Join below, so the deferred call sees the tick's final outcome.
	tickStart := r.now()
	r.tickStart = tickStart
	defer func() {
		if r.Metrics == nil {
			return
		}
		end := r.now()
		r.Metrics.RecordTick(r.Repo.Name, r.stats.snapshot(), end.Sub(tickStart), end, runErr)
	}()
	// Whether the review lane is parked is an end-of-tick LEVEL, not a delta: a
	// parked lane advances no issue and — by design since issue #1411 —
	// escalates none either, so without this gauge the condition moves no
	// counter an operator could alert on. Registered after the metrics defer so
	// LIFO runs it first and the snapshot sees the final value.
	defer func() {
		if _, active, err := r.activeReviewerHold(); err == nil && active {
			r.stats.reviewerHoldActive = 1
		}
		if _, active, err := r.activeProbeHold(); err == nil && active {
			r.stats.probeHoldActive = 1
		}
	}()
	// Worker-completion wake (issue #1295): append a finished chat run's reply
	// and nothing else. Placed before the forge preflight because the repo-chat
	// lane has no forge issue and finalize touches only local files (read the
	// run's output, append one line to the private thread) — it needs neither
	// write access nor labels, so a full pass would be pure cost for a one-line
	// append. Idempotent, so a redundant finalize wake (or the safety-net tick)
	// is a harmless no-op. The dispatch half of scanRepoChats still runs here,
	// but it only acts on a chat with a pending human message and is a no-op
	// otherwise, so a pure finalize wake does just the append.
	if r.ChatFinalizeOnly {
		r.stats.chatFinalizeOnly = true
		if err := r.scanRepoChats(ctx); err != nil {
			return fmt.Errorf("scan repo chats: %w", err)
		}
		return nil
	}
	// Preflight: a loop whose forge identity lacks push access to its repo
	// cannot make progress, and every write deeper down comes back as a
	// misleading 404 "not found" from GitHub (issue #468). Detect the missing
	// permission once per backstop window and skip the rest of the tick with
	// one clear, actionable line — instead of every ensureLabels write
	// failing forever with a cryptic per-tick error.
	if err := r.Tracker.CheckRepoWriteAccess(ctx); err != nil {
		if limited, reset, kind := tracker.IsRateLimitDetail(err); limited {
			r.noteForgeRateLimit("preflight", 0, "check repo write access", reset, kind)
			return nil
		}
		// A 401 means the shared forge token is invalid, revoked or expired —
		// a class of its own, not a generic tick error. Surface it to the Web
		// UI banner + the operator and skip the tick, instead of re-failing the
		// whole tick with a cryptic "get repo: HTTP 401" every --interval and
		// pinning the log (issue #973).
		if authFailed, expiry := tracker.IsAuthFailure(err); authFailed {
			r.noteForgeAuthFailure(ctx, "check repo write access", expiry)
			return nil
		}
		if errors.Is(err, tracker.ErrNoWriteAccess) {
			slog.ErrorContext(ctx, "no write access to repo", "component", "loop", "loop", r.Repo.Name, "err", err)
			return nil
		}
		return fmt.Errorf("check repo write access: %w", err)
	}
	// The preflight succeeded: the forge token is reachable. Record its health
	// (and expiry, when the forge surfaced one) so a prior "unauthorized"
	// banner clears and an approaching expiry can warn ahead of time.
	r.noteForgeAuthOK(ctx)
	// Push-webhook wake (issue #1224): run the repo-triggered-job scan and
	// nothing else. Placed after the preflight because the scan does write to
	// the forge (it files job-request and approval issues), so it wants the
	// same write-access / rate-limit / auth handling every other lane gets —
	// and before ensureLabels because the scan creates the two labels it needs
	// itself, so the full label sweep would be pure cost.
	//
	// Skipping the rest is the point. A push cannot have changed an issue's
	// loop/* state, so the prompts, polls and body sweeps would spend forge
	// quota to discover nothing — and pushes are frequent. The safety-net tick
	// still runs everything on its own cadence.
	if r.RepoTriggerOnly {
		r.stats.repoTriggerOnly = true
		if err := r.scanRepoTriggeredJobs(ctx); err != nil {
			return fmt.Errorf("scan repo-triggered jobs: %w", err)
		}
		return nil
	}
	// A failure to ensure labels is still fatal for this loop: the label state
	// machine cannot run without them.
	if err := r.ensureLabels(ctx); err != nil {
		if limited, reset, kind := tracker.IsRateLimitDetail(err); limited {
			r.noteForgeRateLimit("preflight", 0, "ensure labels", reset, kind)
			return nil
		}
		return fmt.Errorf("ensure labels: %w", err)
	}
	var errs []error
	// Re-attach to worker Jobs the previous leader (or this Pod before a
	// crash) started but whose per-issue lockfile is missing or stale. Runs
	// before resolveMultiLoop / reconcile / finish so the rest of the tick
	// sees an accurate picture of which agents are still alive. A failure
	// here is non-fatal: a transient API hiccup must not block scheduling
	// (issue #222).
	if err := r.adoptWorkers(ctx); err != nil {
		errs = append(errs, fmt.Errorf("adopt workers: %w", err))
	}
	// Point devcontainer workers at the prebuilt image of the base branch's
	// .devcontainer before anything below starts a run (#1516 A3).
	r.prepareDevcontainer(ctx)
	// Enforce loop/* label uniqueness before any prompt-level work. An issue
	// carrying more than one loop/* label is usually ambiguous (trackers have
	// no mutually-exclusive label groups), so quarantine it to NeedSupervisor.
	// Stale OutputLabels are auto-cleaned (see resolveMultiLoop). Running this
	// first means a quarantined or auto-cleaned issue has its loop/* labels
	// already settled by the time finish/start query the tracker, so it cannot
	// be acted on inconsistently in the same tick.
	if err := r.resolveMultiLoop(ctx); err != nil {
		errs = append(errs, fmt.Errorf("resolve multi-loop: %w", err))
	}
	// Flag orphan agents (a live lock whose issue no longer carries the matching
	// InProcessLabel) before finish/start, so the per-prompt concurrency count
	// derived from InProcessLabel is trustworthy in this same tick.
	if err := r.reconcile(ctx); err != nil {
		errs = append(errs, fmt.Errorf("reconcile: %w", err))
	}
	// Bound how long a single agent run may stay alive: a live lock whose run
	// started more than its prompt's Timeout ago is treated as hung — kill the
	// agent and route the issue to NeedSupervisor. Runs after reconcile (which
	// has already cleared tampered state) and before finish/start so the freed
	// concurrency slot is usable in this same tick.
	if err := r.watchdog(ctx); err != nil {
		errs = append(errs, fmt.Errorf("watchdog: %w", err))
	}
	// Detect manual restarts: an issue that fail() left in InProcessLabel +
	// NeedSupervisor, and whose NeedSupervisor a human then cleared, is
	// expected to start fresh. Without this pass the issue still carries the
	// InProcessLabel, so finish() picks it up on no lock, finds the previous
	// failed run and re-fails immediately — looking, to the user, like
	// "restart cap was hit again" (issue #515). The pass restores the prompt's
	// InputLabel so the next start() dispatches a fresh agent.
	if err := r.adoptManualRestart(ctx); err != nil {
		errs = append(errs, fmt.Errorf("adopt manual restart: %w", err))
	}
	// Chat-park resume: an issue parked on a chat waiting label (or idle
	// on a done label) whose thread has a pending human reply is nudged
	// back to the parked prompt's InputLabel BEFORE the per-prompt loop
	// so start() re-dispatches against the recorded acpx session in this
	// same tick. Disabled when Chat.Enabled is false (issue #851).
	if err := r.resumeParkedChats(ctx); err != nil {
		errs = append(errs, fmt.Errorf("resume parked chats: %w", err))
	}
	for _, p := range r.Repo.Prompts {
		if err := r.finish(ctx, p); err != nil {
			errs = append(errs, fmt.Errorf("prompt %s finish: %w", p.Name, err))
		}
		if err := r.start(ctx, p); err != nil {
			errs = append(errs, fmt.Errorf("prompt %s start: %w", p.Name, err))
		}
		if p.CIGateLabel != "" {
			if err := r.pollCIGates(ctx, p); err != nil {
				errs = append(errs, fmt.Errorf("prompt %s poll-ci: %w", p.Name, err))
			}
		}
		if p.MaxPRFeedback > 0 {
			if err := r.pollPRFeedback(ctx, p); err != nil {
				errs = append(errs, fmt.Errorf("prompt %s poll-pr-feedback: %w", p.Name, err))
			}
		}
		if p.AutoMergeLabel != "" {
			if err := r.pollAutoMerge(ctx, p); err != nil {
				errs = append(errs, fmt.Errorf("prompt %s poll-auto-merge: %w", p.Name, err))
			}
		}
	}
	// Apply any "answer & advance" handoff still parked on an issue that has
	// nothing running and nothing left to run (issue #1492). Deliberately after
	// every prompt lane: a lane that resumed the session this tick has already
	// moved the issue to its InProcessLabel, and that run's finishOne owns the
	// handoff, so only genuinely idle parked queues are applied here.
	if err := r.applyParkedQueues(ctx); err != nil {
		errs = append(errs, fmt.Errorf("apply parked queues: %w", err))
	}
	// Notify supervisors after every prompt has been processed so this tick's
	// own escalations (fail, watchdog, multi-loop quarantine) are caught in the
	// same query as manually-applied labels.
	if err := r.notifySupervisor(ctx); err != nil {
		errs = append(errs, fmt.Errorf("notify supervisor: %w", err))
	}
	// Warn the operator, once, when the repo ships .devcontainer/devcontainer.json
	// in git but the devcontainer worker-mode toggle is still off, so a waiting
	// opt-in is surfaced rather than the devcontainer being silently ignored
	// (issue #1078).
	if err := r.reconcileDevcontainerActivation(ctx); err != nil {
		errs = append(errs, fmt.Errorf("reconcile devcontainer activation: %w", err))
	}
	// File issues for any workflow whose most recent run failed. Runs after
	// prompt processing (and supervisor notification) so a newly opened
	// CI-failure issue's loop/code label does not race with start() in the
	// same tick — the code agent picks it up on the next tick instead, which
	// keeps the start-of-tick concurrency snapshot accurate.
	if err := r.checkCIWorkflows(ctx); err != nil {
		errs = append(errs, fmt.Errorf("check ci workflows: %w", err))
	}
	// Open a plan-first "sync upstream" issue when the fork has fallen behind its
	// upstream, at most once a week (guettli/agentloop#1370).
	if err := r.checkUpstreamSync(ctx); err != nil {
		errs = append(errs, fmt.Errorf("check upstream sync: %w", err))
	}
	// Repo-triggered jobs: scan the checkout for .agentloop/jobs/*.yaml and,
	// for any pinned-and-changed config, dispatch a clamped Job and file its
	// job-request issue (issue #1209). Runs after CI-failure filing for the
	// same start-of-tick concurrency-snapshot reason. A no-op unless the loop
	// opted in (Config.RepoTriggeredJobs).
	if err := r.scanRepoTriggeredJobs(ctx); err != nil {
		errs = append(errs, fmt.Errorf("scan repo-triggered jobs: %w", err))
	}
	// Close orphan code PRs whose owning issue is closed or has been
	// deleted (issue #311). Runs after the prompts so a code PR opened in
	// this same tick still sees its issue in an active state. The code-PR
	// sweep skips PlanPRLabel-carrying PRs (the do-not-merge marker that
	// pre-#432 plan PRs may still wear) so any legacy plan PR a human
	// hasn't closed yet is left alone.
	if err := r.reconcileCodePRs(ctx); err != nil {
		errs = append(errs, fmt.Errorf("reconcile code PRs: %w", err))
	}
	// Warn if a user sets loop/* labels on a pull request (#1129).
	if err := r.reconcilePRLoopWarnings(ctx); err != nil {
		errs = append(errs, fmt.Errorf("reconcile PR loop warnings: %w", err))
	}
	// Sync the agentloop:reverse-deps block on every open issue so an issue
	// that is depended on by another open issue carries a visible back-link
	// (issue #333). Runs once per tick after the prompts have processed, so
	// any waiting/start body edits made earlier in the tick are already
	// reflected in the issue list this scan reads.
	if err := r.reconcileReverseDeps(ctx); err != nil {
		errs = append(errs, fmt.Errorf("reconcile reverse-deps: %w", err))
	}
	// Refresh the top-of-body "Current state:" line on every open issue
	// (#591). Runs after every prompt's finish/start/poll so this tick's own
	// label transitions are already reflected, and after reconcileReverseDeps
	// so the body edits it makes are not clobbered. syncTimelineSection skips
	// the forge write when the body is byte-identical, so steady-state ticks
	// are no-ops; the first tick after rollout migrates each issue once.
	if err := r.syncWaitStateForOpenIssues(ctx); err != nil {
		errs = append(errs, fmt.Errorf("sync wait-state: %w", err))
	}
	// Answer-lane: detect @<botUsername> mentions on open issues and PRs
	// and either dispatch an agent to answer (allowlisted asker) or post a
	// refusal (non-allowlisted asker). Runs alongside the existing prompts
	// and is disabled when Config.BotUsername is empty (issue #597).
	if err := r.scanMentions(ctx); err != nil {
		errs = append(errs, fmt.Errorf("scan mentions: %w", err))
	}
	// Repo-chat lane: a repo-scoped chat (issue #1023) has no forge issue and
	// no label lane, so it rides neither the prompts nor the answer lane.
	// scanRepoChats finalizes any completed run (appending the reply to the
	// private thread) and dispatches a fresh read-only run for a chat with a
	// pending human message (issue #1040). Disabled when Chat.Enabled is false.
	if err := r.scanRepoChats(ctx); err != nil {
		errs = append(errs, fmt.Errorf("scan repo chats: %w", err))
	}
	// Repo-routing lane: when an issue reads as belonging in a different repo
	// configured in this AgentLoop instance, offer to move it there after the
	// author confirms. A no-op unless Config.RepoRoutingEnabled is set and
	// there is at least one same-host sibling repo to move to (issue #1047).
	if err := r.scanRepoRouting(ctx); err != nil {
		errs = append(errs, fmt.Errorf("scan repo-routing: %w", err))
	}
	// Supervisor-feedback lane: an escalated (NeedSupervisor) issue is excluded
	// from every prompt lane and the @-mention lane skips it too, so a plain
	// comment left by a human would otherwise fall through silently. Post a
	// one-time explanatory reply on the first new allowlisted comment after the
	// escalation so the commenter learns the issue is paused and how to resume
	// it (issue #1052).
	if err := r.pollSupervisorFeedback(ctx); err != nil {
		errs = append(errs, fmt.Errorf("poll supervisor feedback: %w", err))
	}
	// Pushme: warn the operator when no agent has been launched for a
	// configurable window. Runs last so r.stats.started already reflects
	// every start in this tick.
	if err := r.checkIdle(ctx); err != nil {
		errs = append(errs, fmt.Errorf("check idle: %w", err))
	}
	// Stuck-loop alert: inputs were visible but no agent started and no
	// other counter explained the zero for at least StuckAlertWindow.
	// Targets the credential-outage shape (issue #390); complementary to
	// the absolute-silence pushme alert above.
	if err := r.checkStuck(ctx); err != nil {
		errs = append(errs, fmt.Errorf("check stuck: %w", err))
	}
	return errors.Join(errs...)
}

func (r *Runner) ensureLabels(ctx context.Context) error {
	return EnsureLabels(ctx, r.Tracker, r.Repo)
}

// EnsureLabels creates (or updates the description of) every loop/* label the
// tick engine needs for repo: the global NeedSupervisor label, every prompt's
// input / in-process / output / CI-gate / auto-merge / waiting-for-review
// labels, and — when a code prompt is configured — the CI-failure marker
// label. It is idempotent: repeated calls with the same labels are no-ops.
// The daemon reuses it for the inline "add repo" onboarding sequence so the
// operator sees the same label set the next tick would create.
func EnsureLabels(ctx context.Context, tr tracker.Tracker, repo *config.Repo) error {
	if err := tr.EnsureLabel(ctx, SupervisorLabel, supervisorDescription()); err != nil {
		return err
	}
	// Labels some prompt owns outright (as its input / in-process / output /
	// gate / merge label). A route target that is already one of these must
	// NOT be re-ensured with the route's description: the owner's description
	// is the accurate one, and writing both every backstop window would make
	// the label's description on the forge alternate between the two. The
	// review prompt routes to the coding prompt's input and output labels, so
	// this is the normal case, not a corner one (issue #1373).
	owned := ownedPromptLabels(repo)
	for _, p := range repo.Prompts {
		builtin := repo.Builtin[p.Name]
		labels := []struct{ name, desc string }{
			{p.InputLabel, inputLabelDescription(p, builtin)},
			{p.InProcessLabel, inProcessLabelDescription(p)},
			{p.OutputLabel, outputLabelDescription(p)},
		}
		if p.CIGateLabel != "" {
			labels = append(labels, struct{ name, desc string }{p.CIGateLabel, ciGateLabelDescription(p)})
		}
		if p.AutoMergeLabel != "" {
			labels = append(labels, struct{ name, desc string }{
				p.AutoMergeLabel, autoMergeLabelDescription(p),
			})
			if p.WaitingForReviewLabel != "" {
				labels = append(labels, struct{ name, desc string }{
					p.WaitingForReviewLabel, waitingForReviewLabelDescription(p),
				})
			}
		}
		for _, l := range labels {
			if err := tr.EnsureLabel(ctx, l.name, l.desc); err != nil {
				return err
			}
		}
		// Ensure every route target the prompt declares exists on the forge.
		// finishOne's SetLabels would otherwise fail with "label does not
		// exist" when the target is nobody's InputLabel — the chat-park
		// waiting label (issue #851) is the motivating case. SupervisorLabel
		// is already ensured above; labels also declared as an input/
		// in-process/output/gate/merge label are visited a second time, but
		// EnsureLabel is idempotent so the extra call is a no-op.
		for token, target := range p.Routes {
			// SupervisorLabel is ensured above; RouteClose is a reserved
			// target that names no label (finishOne closes the issue
			// instead of relabeling), so there is nothing to EnsureLabel.
			if target == "" || target == SupervisorLabel || target == config.RouteClose {
				continue
			}
			if owned[target] {
				continue // ensured above by the prompt that owns it
			}
			if err := tr.EnsureLabel(ctx, target, routeLabelDescription(p, token, target)); err != nil {
				return err
			}
		}
	}
	// Marker label for the per-tick CI workflow check (see checkCIWorkflows).
	// Registered only when there is a code prompt to consume the issues
	// agentloop would open; otherwise the label and the check are pointless.
	if ciInputLabelFor(repo) != "" {
		if err := tr.EnsureLabel(ctx, config.CIFailureLabel, ciFailureLabelDescription()); err != nil {
			return err
		}
	}
	// Marker label for alert-driven issues (see internal/alert, issue #1166).
	// Registered only when there is an sre prompt to consume the issues the SRE
	// receiver opens, and only when the loop opts into the receiver.
	if repo.Config != nil && repo.Config.SREAlertsEnabled && sreInputLabelFor(repo) != "" {
		if err := tr.EnsureLabel(ctx, config.SREAlertLabel, alert.MarkerLabelDescription()); err != nil {
			return err
		}
	}
	// Parked-awaiting-confirmation marker for the repo-routing lane. Registered
	// only when the lane is opted in so a loop that never routes does not grow
	// a stray label (issue #1047).
	if repo.Config != nil && repo.Config.RepoRoutingEnabled {
		if err := tr.EnsureLabel(ctx, RepoMoveProposedLabel, repoMoveProposedLabelDesc); err != nil {
			return err
		}
	}
	return nil
}

// supervisorDescription returns the description used for the global
// NeedSupervisor label.
// ownedPromptLabels is the set of labels some prompt in repo declares as one
// of its own state labels, as opposed to merely routing to. EnsureLabels uses
// it to ensure each label with exactly one description.
func ownedPromptLabels(repo *config.Repo) map[string]bool {
	owned := map[string]bool{}
	for _, p := range repo.Prompts {
		for _, l := range []string{
			p.InputLabel, p.InProcessLabel, p.OutputLabel,
			p.CIGateLabel, p.AutoMergeLabel, p.WaitingForReviewLabel,
		} {
			if l != "" {
				owned[l] = true
			}
		}
	}
	return owned
}

func supervisorDescription() string {
	return "Issue escalated to a human supervisor; agentloop will skip it until cleared."
}

// inputLabelDescription returns a short blurb explaining what adding the
// prompt's input label does. Built-in prompts mention that their body lives in
// the binary so a human reader knows where the instructions come from.
func inputLabelDescription(p *config.Prompt, builtin bool) string {
	if builtin {
		return fmt.Sprintf("Add to run the built-in %q prompt; override at prompts/%s.md.", p.Name, p.Name)
	}
	return fmt.Sprintf("Add to run the %q prompt; edit prompts/%s.md to change the instructions.", p.Name, p.Name)
}

// inProcessLabelDescription describes the in-process holding state for one prompt.
func inProcessLabelDescription(p *config.Prompt) string {
	return fmt.Sprintf("Agent for the %q prompt is currently running on this issue.", p.Name)
}

// outputLabelDescription describes the success terminal state, listing any
// configured next-prompt routes so a reader sees the handoff at a glance.
func outputLabelDescription(p *config.Prompt) string {
	base := fmt.Sprintf("Prompt %q finished successfully.", p.Name)
	if next := nextPromptLabel(p); next != "" {
		return base + " Next step: " + next + "."
	}
	return base
}

// ciGateLabelDescription describes the CI-hold state on a CI-gated prompt.
func ciGateLabelDescription(p *config.Prompt) string {
	return fmt.Sprintf("Prompt %q finished; waiting for the PR's CI to pass before advancing.", p.Name)
}

// autoMergeLabelDescription describes the opt-in marker a maintainer adds to a
// code-flow PR (or its issue) to let agentloop merge it automatically once the
// PR is CI-green and mergeable. agentloop never sets this label itself; it
// ensures the label exists so a maintainer can add it.
func autoMergeLabelDescription(p *config.Prompt) string {
	return fmt.Sprintf(
		"Add to a %q PR (or its issue) to let agentloop merge it automatically once CI is green and the PR is mergeable.",
		p.Name)
}

// waitingForReviewLabelDescription describes the marker agentloop attaches to
// a code-flow PR that is CI-green, mergeable and current with base but has
// NOT opted in to auto-merge — i.e. the maintainer's review is the only thing
// blocking merge.
func waitingForReviewLabelDescription(p *config.Prompt) string {
	return fmt.Sprintf(
		"PR is CI-green, mergeable and current with base. Add %q to let agentloop merge it; otherwise review and merge by hand.",
		p.AutoMergeLabel)
}

// ciFailureLabelDescription describes the marker label agentloop attaches to
// issues it opens to report a failing CI workflow (see checkCIWorkflows).
func ciFailureLabelDescription() string {
	return "Issue opened by agentloop to track a failing CI workflow; used for deduplication."
}

// routeLabelDescription describes a per-prompt route target label. Covers
// both the "handoff to another prompt" case (target is that prompt's
// InputLabel) and the chat-park waiting label (see finishOne's chat-park
// path, issue #851). The token gives an operator a hint about which
// agent-emitted marker moves the issue here.
func routeLabelDescription(p *config.Prompt, token, target string) string {
	return fmt.Sprintf("Prompt %q finished with route %q; issue advanced to %s.", p.Name, token, target)
}

// ciInputLabel returns the InputLabel of the code prompt — the one
// checkCIWorkflows attaches to newly opened CI-failure issues so the code
// agent picks them up. Returns "" when no such prompt is configured (which
// disables the per-tick CI workflow check).
//
// We prefer a prompt named "code" (matching the built-in defaults) and fall
// back to the conventional "loop/code" InputLabel for setups that renamed
// the prompt but kept the canonical label.
func (r *Runner) ciInputLabel() string {
	return ciInputLabelFor(r.Repo)
}

// codePrompt returns the code prompt — the one whose InputLabel ciInputLabel
// resolves to — or nil when no such prompt is configured. Used by
// closeRecoveredCIIssue to consult the code prompt's InProcessLabel before
// closing a tracking issue that may be held mid-run (issue #988).
func (r *Runner) codePrompt() *config.Prompt {
	label := r.ciInputLabel()
	if label == "" {
		return nil
	}
	for _, p := range r.Repo.Prompts {
		if p.InputLabel == label {
			return p
		}
	}
	return nil
}

// ciInputLabelFor is the Runner-free variant of ciInputLabel used by the
// package-level EnsureLabels helper.
func ciInputLabelFor(repo *config.Repo) string {
	for _, p := range repo.Prompts {
		if p.Name == "code" {
			return p.InputLabel
		}
	}
	for _, p := range repo.Prompts {
		if p.InputLabel == "loop/code" {
			return p.InputLabel
		}
	}
	return ""
}

// upstreamSyncInterval bounds how often a fork sync issue is opened: at most one
// a week, even if the fork keeps falling further behind (guettli/agentloop#1370).
const upstreamSyncInterval = 7 * 24 * time.Hour

// planInputLabel returns the InputLabel of the plan prompt (loop/plan) when one
// is configured, else "". checkUpstreamSync uses it both to gate itself (no plan
// prompt means nothing would consume the sync issue) and as the issue's queue
// label so the planner picks it up.
func (r *Runner) planInputLabel() string {
	for _, p := range r.Repo.Prompts {
		if p.Name == "plan" {
			return p.InputLabel
		}
	}
	for _, p := range r.Repo.Prompts {
		if p.InputLabel == config.LabelNamespace+"plan" {
			return p.InputLabel
		}
	}
	return ""
}

// checkUpstreamSync keeps a GitHub fork current with its upstream. When the fork
// has fallen behind, agentloop does the merge itself — create a sync branch,
// merge the upstream default branch into it, and open a CI-gated PR (labelled
// upstream-sync plus the repo's automerge marker) — via the GitHub API, no
// clone. Only a genuine merge CONFLICT, which needs a human or agent to resolve,
// falls back to filing a tracking issue (guettli/agentloop#1390: the generic
// code agent cannot perform the merge from prose, so relying on it left the sync
// stuck).
//
// The PR is landed by the repo's own merge automation (GitHub-native auto-merge
// keyed on the label, or a maintainer) — agentloop's issue-driven automerge
// (pollAutoMerge) tracks PRs via their backing OutputLabel issue and so does not
// land this bare sync PR.
//
// The clean path dedups on a fixed sync branch inside SyncUpstream (a second run
// reuses the open PR). The cheap issue gate below still runs first so a prior
// unresolved CONFLICT issue (open, or within the weekly cooldown) short-circuits
// the compare + merge work. It reads CreatedAt from the live forge
// (ListIssuesByLabelLive) because the mirror row does not store it.
func (r *Runner) checkUpstreamSync(ctx context.Context) error {
	existing, err := r.Tracker.ListIssuesByLabelLive(ctx, config.UpstreamSyncLabel, false)
	if err != nil {
		return fmt.Errorf("list %q: %w", config.UpstreamSyncLabel, err)
	}
	now := time.Now()
	for _, iss := range existing {
		if iss.State == "open" {
			return nil // a sync (PR or unresolved conflict issue) is already in flight
		}
		if now.Sub(iss.CreatedAt) < upstreamSyncInterval {
			return nil // one was opened within the cooldown
		}
	}
	behindBy, isFork, branch, err := r.Tracker.BehindUpstream(ctx)
	if err != nil {
		return fmt.Errorf("behind upstream: %w", err)
	}
	if !isFork || behindBy <= 0 {
		return nil
	}
	if err := r.Tracker.EnsureLabel(ctx, config.UpstreamSyncLabel, upstreamSyncLabelDescription()); err != nil {
		return fmt.Errorf("ensure %q: %w", config.UpstreamSyncLabel, err)
	}
	prLabels := []string{config.UpstreamSyncLabel}
	if aml := r.autoMergeLabel(); aml != "" {
		prLabels = append([]string{aml}, prLabels...)
	}
	res, err := r.Tracker.SyncUpstream(ctx, prLabels)
	if err != nil {
		return fmt.Errorf("sync upstream: %w", err)
	}
	if res.Conflict {
		return r.fileUpstreamSyncConflictIssue(ctx, branch, behindBy)
	}
	if res.Created {
		slog.InfoContext(ctx, "upstream-sync: opened sync PR",
			"component", "loop", "loop", r.Repo.Name, "pr", res.PRNumber, "behind_by", behindBy, "branch", branch)
		r.stats.upstreamSyncPRsOpened++
	}
	return nil
}

// fileUpstreamSyncConflictIssue is the fallback when the mechanical merge hits a
// conflict agentloop cannot resolve. It files a plan-first issue (when a plan
// prompt is configured) so an agent/human does the merge; otherwise it files a
// plain tracking issue so the conflict is at least visible. The upstream-sync
// label must already be ensured by the caller.
func (r *Runner) fileUpstreamSyncConflictIssue(ctx context.Context, branch string, behindBy int) error {
	labels := []string{config.UpstreamSyncLabel}
	if pl := r.planInputLabel(); pl != "" {
		labels = append([]string{pl}, labels...)
	}
	if _, err := r.Tracker.CreateIssue(ctx,
		upstreamSyncIssueTitle(branch),
		upstreamSyncIssueBody(branch, behindBy),
		labels); err != nil {
		return fmt.Errorf("create upstream-sync conflict issue: %w", err)
	}
	slog.InfoContext(ctx, "upstream-sync: merge conflict, filed issue for manual resolution",
		"component", "loop", "loop", r.Repo.Name, "behind_by", behindBy, "branch", branch)
	r.stats.upstreamSyncIssuesCreated++
	return nil
}

// autoMergeLabel returns the conventional automerge marker to put on the sync PR
// (the repo's configured label, else the default). It signals intent for the
// repo's merge automation; agentloop's own issue-driven automerge does not act
// on this bare PR (see checkUpstreamSync).
func (r *Runner) autoMergeLabel() string {
	for _, p := range r.Repo.Prompts {
		if p.AutoMergeLabel != "" {
			return p.AutoMergeLabel
		}
	}
	return config.DefaultAutoMergeLabel
}

func upstreamSyncLabelDescription() string {
	return "Issue opened by agentloop to sync a fork with its upstream; used for deduplication."
}

// upstreamSyncIssueTitle is deterministic (branch only — no count or timestamp)
// so it is a stable dedup key across ticks.
func upstreamSyncIssueTitle(branch string) string {
	return "Sync upstream into " + branch
}

func upstreamSyncIssueBody(branch string, behindBy int) string {
	return fmt.Sprintf(
		"agentloop tried to sync this fork's `%s` (**%d commit(s) behind** upstream) "+
			"automatically, but the merge **conflicts** and cannot be done mechanically.\n\n"+
			"Merge the upstream default branch into `%s`, resolve the conflicts, and open a PR.\n"+
			"The plan prompt runs first to lay out the merge; the code prompt then performs it.\n",
		branch, behindBy, branch)
}

// SREInputLabelFor returns the InputLabel of the sre prompt — the one the alert
// receiver attaches to newly opened alert issues so the sre agent picks them
// up. Returns "" when no such prompt is configured (which the daemon's OnAlert
// callback treats as "the loop cannot consume alert issues"). Prefers a prompt
// named "sre" and falls back to the conventional "loop/sre" InputLabel.
func SREInputLabelFor(repo *config.Repo) string { return sreInputLabelFor(repo) }

func sreInputLabelFor(repo *config.Repo) string {
	for _, p := range repo.Prompts {
		if p.Name == "sre" {
			return p.InputLabel
		}
	}
	for _, p := range repo.Prompts {
		if p.InputLabel == "loop/sre" {
			return p.InputLabel
		}
	}
	return ""
}

// nextPromptLabel returns the first route target that names another prompt's
// InputLabel (i.e. the declared handoff target). Routes to NeedSupervisor are
// skipped — those are escalation paths, not the "next step" a reader cares
// about. Returns "" when no handoff route is declared.
func nextPromptLabel(p *config.Prompt) string {
	keys := make([]string, 0, len(p.Routes))
	for k := range p.Routes {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		target := p.Routes[k]
		if target == SupervisorLabel {
			continue
		}
		return target
	}
	return ""
}

// resolveMultiLoop walks every issue carrying more than one loop/* label and
// either auto-cleans it or quarantines it. An OutputLabel is a terminal marker
// for a past prompt run, not a state intent: when the only ambiguity is
// leftover OutputLabel(s) (the common case of a human adding the next prompt's
// InputLabel without first removing the previous prompt's OutputLabel), we
// drop them silently and keep the live label. Anything else (two InputLabels,
// InputLabel + InProcessLabel, etc.) is genuinely ambiguous and quarantined to
// NeedSupervisor.
//
// It only sees labels this loop manages (the union of every prompt's
// input/in-process/output labels), which is the same scope finish/start
// operate on.
func (r *Runner) resolveMultiLoop(ctx context.Context) error {
	managed := r.managedLabels()
	outputs := r.outputLabelSet()
	seen := map[int]bool{}
	var errs []error
	for _, l := range managed {
		issues, err := r.Tracker.ListIssuesByLabel(ctx, l, false)
		if err != nil {
			if limited, reset, kind := tracker.IsRateLimitDetail(err); limited {
				r.noteForgeRateLimit("multi-loop", 0, fmt.Sprintf("list %q", l), reset, kind)
				// Re-scanning labels under rate-limit is pointless; abort
				// the whole scan and let the next tick try again.
				return nil
			}
			errs = append(errs, fmt.Errorf("list %q: %w", l, err))
			continue
		}
		for _, issue := range issues {
			if seen[issue.Number] {
				continue
			}
			seen[issue.Number] = true
			// An already-escalated issue keeps its loop/* labels (fail()
			// preserves them), so without this guard a multi-loop
			// quarantine would re-fire on every tick and stack duplicate
			// comments. The supervisor owns the resolution.
			if hasLabel(issue, SupervisorLabel) {
				continue
			}
			if len(loopLabels(issue)) <= 1 {
				continue
			}
			if err := r.resolveMultiLoopOne(ctx, issue, outputs); err != nil {
				if limited, reset, kind := tracker.IsRateLimitDetail(err); limited {
					r.noteForgeRateLimit("multi-loop", issue.Number, "resolve multi-loop", reset, kind)
					return nil
				}
				errs = append(errs, fmt.Errorf("issue %d: %w", issue.Number, err))
			}
		}
	}
	return errors.Join(errs...)
}

// resolveMultiLoopOne decides what to do with a single multi-labelled issue.
// If after dropping OutputLabels at most one loop/* label remains the conflict
// is normally auto-resolved (the OutputLabels were stale leftovers). When the
// forge exposes a label timeline (Tracker.ListIssueLabelEvents) we additionally
// confirm the live label is newer than the OutputLabel before dropping it:
// otherwise the OutputLabel is the freshly-set marker and the issue is
// quarantined to NeedSupervisor instead, so a fresh OutputLabel is never
// clobbered by a stale InputLabel sitting alongside it. Forges that do not
// expose timing (ErrLabelTimingUnsupported) fall back to the established
// drop-stale-OutputLabels behaviour.
func (r *Runner) resolveMultiLoopOne(ctx context.Context, issue forges.Issue, outputs map[string]bool) error {
	// The queue shape is tested on the FULL loop/* set, before the stale-output
	// split below, because one half of it (a prompt's QuestionsLabel) is itself
	// in outputs: on a loop/plan-questions + loop/code issue the split would
	// read the answers lane as a stale leftover and discard it (issue #1492).
	if up, queued, ok := r.matchQueueShape(loopLabels(issue)); ok {
		return r.queueNextTransition(ctx, issue, up, queued)
	}
	var keep, stale []string
	for _, l := range loopLabels(issue) {
		if outputs[l] {
			stale = append(stale, l)
			continue
		}
		keep = append(keep, l)
	}
	if up, queued, ok := r.matchQueueShape(keep); ok {
		// "Answer & advance" (issue #775): the surviving pair is one prompt's
		// InProcessLabel plus another prompt's InputLabel — the user added the
		// next stage's label while the current run was still going. Treat it as
		// a queued handoff instead of a conflict: let the run finish, then move
		// straight to the queued label (see finishOne / applyQueuedTransition).
		return r.queueNextTransition(ctx, issue, up, queued)
	}
	if len(keep) > 1 {
		r.stats.quarantined++
		return r.quarantineOne(ctx, issue)
	}
	stale, err := r.filterFreshlySetOutputs(ctx, issue, keep, stale)
	if err != nil {
		return err
	}
	if stale == nil {
		// All putative stale labels are actually fresh markers (newer than
		// the live label): quarantine instead of clobbering them.
		r.stats.quarantined++
		return r.quarantineOne(ctx, issue)
	}
	r.stats.autoCleaned++
	return r.dropStaleOutputs(ctx, issue, stale)
}

// filterFreshlySetOutputs consults the label timeline and decides which
// putative-stale OutputLabels are actually safe to drop. Returns:
//   - the original stale slice when no timeline data is needed (no stale
//     labels, or no single live label to compare against) or the forge does
//     not expose per-label timestamps (ErrLabelTimingUnsupported);
//   - the original stale slice when the timeline confirms every stale label
//     was applied strictly before the surviving live label — the normal
//     "stale OutputLabel" case;
//   - nil when the timeline shows at least one OutputLabel was applied
//     at-or-after the live label — the "freshly-set OutputLabel" case that
//     must NOT be clobbered (caller quarantines instead);
//   - the underlying error for any other timeline failure, so the tick
//     surfaces the problem and retries on the next iteration rather than
//     silently dropping a fresh marker.
func (r *Runner) filterFreshlySetOutputs(ctx context.Context, issue forges.Issue, keep, stale []string) ([]string, error) {
	if len(stale) == 0 || len(keep) != 1 {
		return stale, nil
	}
	events, err := r.Tracker.ListIssueLabelEvents(ctx, issue.Number)
	if err != nil {
		if errors.Is(err, tracker.ErrLabelTimingUnsupported) {
			return stale, nil
		}
		return nil, fmt.Errorf("list label events for issue %d: %w", issue.Number, err)
	}
	keepAt, ok := latestLabeledAt(events, keep[0])
	if !ok {
		// No labeled event recorded for the live label — without an anchor
		// we cannot prove anything, so fall back to the pre-timing behaviour.
		return stale, nil
	}
	for _, s := range stale {
		staleAt, ok := latestLabeledAt(events, s)
		if !ok {
			continue
		}
		if !staleAt.Before(keepAt) {
			return nil, nil
		}
	}
	return stale, nil
}

// latestLabeledAt returns the timestamp of the most recent "labeled" event for
// name. Returns (_, false) when no such event exists in events. "unlabeled"
// events are ignored: the issue presently carries the label, so what matters
// is when it was most recently re-applied.
func latestLabeledAt(events []tracker.LabelEvent, name string) (time.Time, bool) {
	var (
		latest time.Time
		ok     bool
	)
	for _, e := range events {
		if e.Action != tracker.LabelActionLabeled || e.Name != name {
			continue
		}
		if !ok || e.CreatedAt.After(latest) {
			latest = e.CreatedAt
			ok = true
		}
	}
	return latest, ok
}

// dropStaleOutputs rewrites the issue's labels to remove the named stale
// OutputLabels, preserving every other label (loop/* or not). A short comment
// explains the auto-clean so the human sees why their label disappeared.
func (r *Runner) dropStaleOutputs(ctx context.Context, issue forges.Issue, stale []string) error {
	drop := map[string]bool{}
	for _, l := range stale {
		drop[l] = true
	}
	var next []string
	for _, l := range labelNames(issue) {
		if drop[l] {
			continue
		}
		next = append(next, l)
	}
	if err := r.Tracker.SetLabels(ctx, issue.Number, next); err != nil {
		return err
	}
	note := fmt.Sprintf(
		"agentloop: removed stale label(s) %s — an OutputLabel marks a previous prompt's terminal state, not the issue's current state.",
		strings.Join(stale, ", "))
	return r.Tracker.CreateComment(ctx, issue.Number, note)
}

// quarantineOne moves a single multi-labelled issue to NeedSupervisor, mirroring
// fail but with a duplicate-label explanation.
func (r *Runner) quarantineOne(ctx context.Context, issue forges.Issue) error {
	note := fmt.Sprintf(
		"agentloop: issue carries multiple loop/* labels (%s). "+
			"Resolve by leaving exactly one (or none) before removing %s.",
		strings.Join(loopLabels(issue), ", "), SupervisorLabel)
	return r.fail(ctx, issue, note)
}

// matchQueueShape recognises the "answer & advance" label pair (issue #775):
// one loop/* label marks a prompt that is still mid-conversation and the other
// is the InputLabel of a DIFFERENT prompt — the user's signal to hand off to the
// next stage once that prompt is done. Returns the upstream prompt and the
// queued InputLabel.
//
// "Mid-conversation" is either the prompt's InProcessLabel (a run is going) or
// its QuestionsLabel (the plan is waiting for answers, and a comment answering
// them re-triggers the plan agent). The QuestionsLabel half is issue #1492: the
// documented flow is "post your answers, add loop/code", and on a
// loop/plan-questions issue the label often lands before the answer comment has
// flipped the issue to loop/plan-in-process. Without it that pair read as
// "stale OutputLabel + live InputLabel" and the answers lane was discarded.
//
// Any other pair — two InputLabels (the user has not started anything), two
// in-process labels, a re-queued own InputLabel, or an OutputLabel alongside
// the in-process label — is not a queue and the caller handles it as before.
func (r *Runner) matchQueueShape(keep []string) (*config.Prompt, string, bool) {
	if len(keep) != 2 {
		return nil, "", false
	}
	for i := range 2 {
		up := r.promptByInProcessLabel(keep[i])
		if up == nil {
			up = r.promptByQuestionsLabel(keep[i])
		}
		if up == nil {
			continue
		}
		other := keep[1-i]
		next := r.promptByInputLabel(other)
		if next == nil || next.Name == up.Name {
			continue
		}
		return up, other, true
	}
	return nil, "", false
}

// promptByQuestionsLabel returns the prompt whose QuestionsLabel is label, or
// nil when none matches. An unset QuestionsLabel never matches.
func (r *Runner) promptByQuestionsLabel(label string) *config.Prompt {
	if label == "" {
		return nil
	}
	for _, p := range r.Repo.Prompts {
		if p.QuestionsLabel == label {
			return p
		}
	}
	return nil
}

// promptByInProcessLabel returns the prompt whose InProcessLabel is label, or
// nil when none matches.
func (r *Runner) promptByInProcessLabel(label string) *config.Prompt {
	for _, p := range r.Repo.Prompts {
		if p.InProcessLabel == label {
			return p
		}
	}
	return nil
}

// promptByInputLabel returns the prompt whose InputLabel is label, or nil when
// none matches.
func (r *Runner) promptByInputLabel(label string) *config.Prompt {
	for _, p := range r.Repo.Prompts {
		if p.InputLabel == label {
			return p
		}
	}
	return nil
}

// queueNextTransition parks an "answer & advance" handoff (issue #775): it
// persists the queued InputLabel in per-issue meta (first wins, see
// parkQueuedLabel), rewrites the issue's labels to drop the queued label
// (leaving only the upstream label so the run is the unambiguous active state),
// and posts a short note explaining the deferred transition. finishOne — or the
// parked-queue sweep, for an upstream that is not running — applies the queued
// label later.
//
// The label set is rebuilt from a live read, not from the listed snapshot: the
// write is a full replace, and a label added since the listing must survive.
func (r *Runner) queueNextTransition(ctx context.Context, issue forges.Issue, upstream *config.Prompt, queued string) error {
	fresh, err := r.freshIssue(ctx, issue)
	if err != nil {
		return err
	}
	note, err := r.parkQueuedLabel(upstream, issue.Number, queued)
	if err != nil {
		return err
	}
	var next []string
	for _, l := range labelNames(fresh) {
		if l == queued {
			continue
		}
		next = append(next, l)
	}
	if err := r.Tracker.SetLabels(ctx, issue.Number, next); err != nil {
		return err
	}
	if note == "" {
		return nil
	}
	return r.Tracker.CreateComment(ctx, issue.Number, note)
}

// applyQueuedTransition consumes a queued "answer & advance" label (issue #775)
// for issue n. When queuedNextLabelKey names the InputLabel of a
// currently-configured prompt, it posts a note recording the honoured handoff
// and returns that label so finishOne transitions there instead of the upstream
// OutputLabel. Returns "" when no valid queue is pending — the key is unset,
// unreadable, or names a prompt that no longer exists (the config changed
// between queuing and finish). The key is always cleared when set, so a stale or
// invalid queue never fires on a later run.
func (r *Runner) applyQueuedTransition(ctx context.Context, upstream *config.Prompt, issue forges.Issue) string {
	n := issue.Number
	st := r.store(n)
	label, ok, err := st.Get(queuedNextLabelKey)
	if err != nil {
		slog.ErrorContext(ctx, "read queued transition failed", "component", "loop", "issue", n, "err", err)
		return ""
	}
	if !ok {
		return ""
	}
	label = strings.TrimSpace(label)
	// Clear regardless of validity so a stale/invalid queue never fires again.
	if err := clearQueue(st); err != nil {
		slog.ErrorContext(ctx, "clear queued transition failed", "component", "loop", "issue", n, "err", err)
	}
	if label == "" || r.promptByInputLabel(label) == nil {
		return ""
	}
	note := fmt.Sprintf(
		"agentloop: applying the queued transition to %s now that the %q run has finished.",
		label, upstream.Name)
	if err := r.Tracker.CreateComment(ctx, n, note); err != nil {
		// The label move below is what matters; a dropped note is not worth
		// aborting the finished run for.
		slog.ErrorContext(ctx, "post queued transition note failed", "component", "loop", "issue", n, "err", err)
	}
	return label
}

// rescueLateInputLabel closes the last window in the "answer & advance" flow
// (issue #1492): the next stage's InputLabel landed on the issue DURING the run,
// after this tick's resolveMultiLoop had already walked it, so nothing parked it
// in meta. The default terminal write would erase it and the issue would look
// finished with nobody to tell.
//
// There is no run left to wait for at this point, so the label is used as the
// finish target directly instead of being parked. Returns the rescued label, or
// "" when the fresh label set carries no other prompt's InputLabel.
func (r *Runner) rescueLateInputLabel(ctx context.Context, p *config.Prompt, fresh forges.Issue) string {
	for _, l := range loopLabels(fresh) {
		next := r.promptByInputLabel(l)
		if next == nil || next.Name == p.Name {
			continue
		}
		if r.stats != nil {
			r.stats.labelRescued++
		}
		note := fmt.Sprintf(
			"agentloop: applying the queued transition to %s now that the %q run has finished (the label arrived while the run was going).",
			l, p.Name)
		if err := r.Tracker.CreateComment(ctx, fresh.Number, note); err != nil {
			// The label move is what matters; a dropped note is not worth
			// aborting the finished run for.
			slog.ErrorContext(ctx, "post rescued transition note failed", "component", "loop", "issue", fresh.Number, "err", err)
		}
		return l
	}
	return ""
}

// checkCIWorkflows polls the latest run of every configured CI workflow and
// decides, per failing run, whether to trigger a "re-run failed jobs" or open
// a tracking issue.
//
// A large share of CI failures on this project turn out to be transient (a
// dropped proxy.golang.org stream, a runner evicted mid-job, a registry blip);
// filing an issue for each one burns a full agent run to discover the fix was
// "click rerun" (issue #830). So on the first-attempt failure we re-run the
// failed jobs and wait: on the next tick, if the re-run passed the failure is
// counted as a recovered flake and no issue is filed; if the re-run failed
// again the issue is filed as before, with a note that it was reproduced.
//
// One re-run only — not a retry loop. RunAttempt >= 2 with a failure
// conclusion is treated as "already re-run, still broken → file". Successful
// runs at RunAttempt >= 2 are logged and counted so a job that keeps needing
// a re-run stays visible in the per-tick stats even though each instance was
// silently swallowed here.
//
// The title is deterministic per workflow ("CI workflow failed: <name>"), and
// every existing open issue carrying CIFailureLabel is consulted before
// creating a new one, so a single failing workflow does not pile up
// duplicates tick after tick.
//
// The check is a no-op when the loop has no prompt to consume the issues
// (see ciInputLabel) or when the tracker reports no workflow runs (non-GitHub
// forge, or a repository without GitHub Actions configured).
func (r *Runner) checkCIWorkflows(ctx context.Context) error {
	codeLabel := r.ciInputLabel()
	if codeLabel == "" {
		return nil
	}
	runs, err := r.Tracker.ListWorkflowRuns(ctx)
	if err != nil {
		return fmt.Errorf("list workflow runs: %w", err)
	}
	if len(runs) == 0 {
		return nil
	}
	existing, err := r.Tracker.ListIssuesByLabel(ctx, config.CIFailureLabel, true)
	if err != nil {
		return fmt.Errorf("list %q: %w", config.CIFailureLabel, err)
	}
	openByTitle := map[string]forges.Issue{}
	for _, iss := range existing {
		openByTitle[iss.Title] = iss
	}
	var errs []error
	for _, run := range runs {
		// The workflow's most-recent run is green again. Close any open
		// tracking issue we filed for its earlier failure: the failure it
		// describes no longer exists, so leaving it open burns an agent run
		// on nothing and misleads the no-PR watchdog (issue #988). This is
		// the mirror of the create path below and runs for both first-attempt
		// and re-run successes.
		if run.Conclusion == "success" {
			if err := r.closeRecoveredCIIssue(ctx, run, openByTitle); err != nil {
				errs = append(errs, err)
			}
		}
		// A successful re-run (attempt >= 2) means the previous failure
		// on this run was a flake the operator would otherwise never
		// have seen: log and count so a workflow that keeps needing a
		// re-run stays visible even without an issue being filed.
		if run.Conclusion == "success" && run.RunAttempt >= 2 {
			slog.Info("ci workflow flake recovered on re-run",
				"component", "loop",
				"workflow", run.WorkflowName,
				"run_id", run.RunID,
				"run_attempt", run.RunAttempt,
				"run_url", run.HTMLURL)
			r.stats.ciWorkflowFlakesRecovered++
			continue
		}
		if run.Conclusion != "failure" {
			continue
		}
		// First-attempt failure: this may just be a flake. Re-run the
		// failed jobs (a POST /rerun-failed-jobs; jobs that already
		// succeeded are not restarted) and wait for the next tick to
		// see whether the failure reproduces. No issue this tick.
		if run.RunAttempt < 2 {
			if err := r.Tracker.RerunFailedJobs(ctx, run.RunID); err != nil {
				// The forge refused the rerun. Fall through and file
				// as we would have before, so a genuine breakage still
				// reaches a human. A 403 is the actions:write gap
				// (issue #1239): log it distinctly so the recurrence
				// reads as a permission problem, not "#830 isn't
				// working". Every other refusal (e.g. the rerun window
				// expired) keeps the generic warning.
				if tracker.IsRerunForbidden(err) {
					slog.Warn("cannot rerun failed jobs: token lacks actions:write",
						"component", "loop",
						"loop", r.Repo.Name,
						"workflow", run.WorkflowName,
						"run_id", run.RunID,
						"err", err.Error())
				} else {
					slog.Warn("ci workflow rerun failed to trigger",
						"component", "loop",
						"workflow", run.WorkflowName,
						"run_id", run.RunID,
						"err", err.Error())
				}
			} else {
				slog.Info("ci workflow failure: triggered re-run",
					"component", "loop",
					"workflow", run.WorkflowName,
					"run_id", run.RunID,
					"run_url", run.HTMLURL)
				r.stats.ciWorkflowRerunsTriggered++
				continue
			}
		}
		title := ciFailureIssueTitle(run.WorkflowName)
		if _, ok := openByTitle[title]; ok {
			continue
		}
		// RunAttempt >= 2 with a failure conclusion means the re-run
		// reproduced the failure, so record that in the issue body:
		// materially more useful to the reader than "the most recent
		// run failed".
		reproduced := run.RunAttempt >= 2
		// When the run was triggered by a pull_request event, resolve the
		// linked issue by parsing the PR body's "Closes #N" reference so
		// the tracking issue can point straight at both. A failure to
		// read the PR body is non-fatal: the tracking issue is still
		// filed, just without the PR/issue links (issue #869).
		issueNumber := 0
		if run.PRNumber > 0 {
			if prBody, err := r.Tracker.GetPRBody(ctx, run.PRNumber); err == nil {
				issueNumber = parseClosesIssueNumber(prBody)
			} else {
				slog.Warn("ci failure: could not read PR body to resolve linked issue",
					"component", "loop",
					"workflow", run.WorkflowName,
					"pr", run.PRNumber,
					"err", err.Error())
			}
		}
		body := ciFailureIssueBody(run.WorkflowName, run.HTMLURL, reproduced, run.PRNumber, issueNumber)
		if _, err := r.Tracker.CreateIssue(ctx, title, body, []string{codeLabel, config.CIFailureLabel}); err != nil {
			errs = append(errs, fmt.Errorf("create issue for workflow %q: %w", run.WorkflowName, err))
			continue
		}
		// Mark the title as taken so a second failing workflow with the
		// same name in this same tick (unlikely, but possible if two runs
		// share a name) does not get a second issue.
		openByTitle[title] = forges.Issue{Title: title}
		r.stats.ciWorkflowIssuesCreated++
	}
	return errors.Join(errs...)
}

// closeRecoveredCIIssue closes the open ci-failure tracking issue for run's
// workflow once that workflow's most-recent run is green again, with a comment
// naming the run that recovered. It is the mirror of the create path in
// checkCIWorkflows and reuses the same deterministic title key, so a stale
// issue does not outlive the failure it tracks (issue #988).
//
// A no-op when no open issue matches. An issue currently held mid-run by the
// code prompt (carrying its InProcessLabel) is left alone: closing it would
// yank the branch out from under a running agent, and the run will settle the
// issue's fate on its own. The closed title is removed from openByTitle so the
// same tick cannot act on it twice.
//
// Two further guards keep a fix from being thrown away by the very run that
// proves it works (issue #1490). The green run must be CI on the default branch
// (greenRunCountsAsRecovery) — a fix branch's own pull_request run says nothing
// about the default branch — and no loop-opened fix PR for the issue may still
// be open (openLoopFixPRFor). Not closing is cheap: the fix PR's "Closes #N"
// closes the issue on merge, and the code prompt's no-change route (#995)
// already covers a failure that genuinely healed itself.
func (r *Runner) closeRecoveredCIIssue(ctx context.Context, run tracker.WorkflowRun, openByTitle map[string]forges.Issue) error {
	title := ciFailureIssueTitle(run.WorkflowName)
	iss, ok := openByTitle[title]
	if !ok {
		return nil
	}
	if p := r.codePrompt(); p != nil && hasLabel(iss, p.InProcessLabel) {
		slog.Info("ci workflow recovered but tracking issue is mid-run; leaving open",
			"component", "loop",
			"workflow", run.WorkflowName,
			"issue", iss.Number,
			"run_id", run.RunID)
		return nil
	}
	if !r.greenRunCountsAsRecovery(run) {
		slog.Info("ci workflow green on a non-default branch; not closing tracking issue",
			"component", "loop",
			"workflow", run.WorkflowName,
			"issue", iss.Number,
			"run_id", run.RunID,
			"head_branch", run.HeadBranch,
			"event", run.Event)
		return nil
	}
	// Cheapest-first: the branch/event gate above costs no forge call, so the
	// common bad case never reaches this lookup.
	pr, found, err := r.openLoopFixPRFor(ctx, iss.Number)
	if err != nil {
		// A transient forge error must not be the thing that reaps a correct
		// fix: skip the close this tick and retry on the next one.
		slog.Warn("could not check for an open fix PR; leaving recovered ci issue open",
			"component", "loop",
			"workflow", run.WorkflowName,
			"issue", iss.Number,
			"run_id", run.RunID,
			"err", err.Error())
		return nil
	}
	if found {
		slog.Info("ci workflow recovered but a fix PR is still open; leaving tracking issue open",
			"component", "loop",
			"workflow", run.WorkflowName,
			"issue", iss.Number,
			"pr", pr.Number,
			"run_id", run.RunID)
		return nil
	}
	// Record the auto-close *before* performing it, so reconcileCodePRs sees
	// the marker on whichever tick first observes the closed issue and spares
	// a fix PR that raced past the guards above (see maybeReapCodePR).
	if err := r.store(iss.Number).Set(ciRecoveredClosedKey, run.HTMLURL); err != nil {
		slog.Error("could not record the ci-recovery auto-close marker",
			"component", "loop",
			"issue", iss.Number,
			"err", err.Error())
	}
	comment := fmt.Sprintf(
		"agentloop: closing — CI workflow **%s** is green again as of %s. "+
			"The failure this issue tracked no longer reproduces.",
		run.WorkflowName, run.HTMLURL)
	if err := r.Tracker.CreateComment(ctx, iss.Number, comment); err != nil {
		return fmt.Errorf("comment on recovered ci issue #%d: %w", iss.Number, err)
	}
	if err := r.Tracker.CloseIssue(ctx, iss.Number); err != nil {
		return fmt.Errorf("close recovered ci issue #%d: %w", iss.Number, err)
	}
	delete(openByTitle, title)
	r.stats.ciWorkflowIssuesClosed++
	slog.Info("ci workflow recovered: closed tracking issue",
		"component", "loop",
		"workflow", run.WorkflowName,
		"issue", iss.Number,
		"run_id", run.RunID,
		"run_url", run.HTMLURL)
	return nil
}

// greenRunCountsAsRecovery reports whether run is evidence that the
// repository's own CI recovered, as opposed to a green run on a fix branch.
//
// Issue #1490: ListWorkflowRuns reduces the Actions listing to "most recent run
// per workflow" across *all* branches, so the fix PR's own pull_request run is
// what the loop sees once it goes green. Treating that as recovery closed the
// very ci-failure issue the PR fixes — and orphan cleanup then closed the PR.
//
// Only a run triggered by the repository itself counts: push, schedule,
// workflow_dispatch (a human re-running CI on the default branch is a real
// green signal) and merge_group. pull_request / pull_request_target never do.
// An empty Event or HeadBranch is "unknown", which is conservatively not a
// recovery — non-GitHub forges report no runs at all, so in practice this only
// affects test stubs and pre-upgrade cached payloads, which clear on restart.
func (r *Runner) greenRunCountsAsRecovery(run tracker.WorkflowRun) bool {
	switch run.Event {
	case "push", "schedule", "workflow_dispatch", "merge_group":
	default:
		return false
	}
	return r.runOnDefaultBranch(run)
}

// runOnDefaultBranch reports whether run executed on the loop's default
// branch. A merge-queue run executes on GitHub's temporary
// "gh-readonly-queue/<base>/pr-<n>-<sha>" branch, which is CI on the default
// branch's merge result and so counts as the default branch — without that
// case the merge_group allowance in greenRunCountsAsRecovery would be dead
// code, since such a run's head_branch is never literally "main".
func (r *Runner) runOnDefaultBranch(run tracker.WorkflowRun) bool {
	base := r.Repo.Config.HeadBranch
	if base == "" {
		base = config.DefaultHeadBranch
	}
	if run.HeadBranch == base {
		return true
	}
	return run.Event == "merge_group" &&
		strings.HasPrefix(run.HeadBranch, "gh-readonly-queue/"+base+"/")
}

// openLoopFixPRFor returns the open, loop-opened code PR for issueNum, if any.
// It is the "is a fix still in flight?" guard on the ci-failure auto-close
// (issue #1490) and deliberately reuses reconcileCodePRs' notion of ownership —
// the "issue-<N>-*" branch shape plus the agentloop:issue-link managed block
// (codePROpenedByLoop) — so the two sides agree on what "the loop's fix PR" is.
//
// ListOpenPRs is per-tick cached by tracker.CachedClient, so the extra call is
// free on a tick that already listed PRs. An error is returned rather than
// swallowed: the caller must not close the issue on a lookup it could not make.
func (r *Runner) openLoopFixPRFor(ctx context.Context, issueNum int) (tracker.PR, bool, error) {
	prs, err := r.allowedOpenPRs(ctx)
	if err != nil {
		return tracker.PR{}, false, fmt.Errorf("list open PRs: %w", err)
	}
	for _, pr := range prs {
		if slices.Contains(pr.Labels, PlanPRLabel) {
			continue
		}
		if n, ok := issueFromCodeBranch(pr.Head); !ok || n != issueNum {
			continue
		}
		opened, err := r.codePROpenedByLoop(ctx, pr)
		if err != nil {
			return tracker.PR{}, false, err
		}
		if opened {
			return pr, true, nil
		}
	}
	return tracker.PR{}, false, nil
}

// ciFailureIssueTitle is the deterministic title used for an issue tracking
// a failing workflow. The exact match against existing open issues' titles
// is how checkCIWorkflows avoids creating duplicates.
func ciFailureIssueTitle(workflowName string) string {
	return "CI workflow failed: " + workflowName
}

// ciFailureIssueBody is the body checkCIWorkflows writes into the issue it
// opens. The run URL is included so the code agent can navigate straight to
// the failing run. When reproduced is true the run failed again on a re-run
// of the failed jobs: this is worth calling out so the reader knows the
// failure is not a one-off flake before spending an agent run on it.
//
// prNumber is the PR whose CI failed, and issueNumber is the issue that PR
// closes (parsed from the PR body's "Closes #N" reference). Either may be 0,
// in which case the corresponding line is omitted — a failure on a push to
// the default branch has no PR, and a PR without a "Closes #N" reference
// has no linked issue. GitHub auto-renders `#N` as a link to the same
// repository's PR/issue, so we do not construct full URLs here (issue #869).
func ciFailureIssueBody(workflowName, runURL string, reproduced bool, prNumber, issueNumber int) string {
	lead := fmt.Sprintf("The most recent run of CI workflow **%s** failed.", workflowName)
	if reproduced {
		lead = fmt.Sprintf("CI workflow **%s** failed, and the failure reproduced on a re-run of the failed jobs.", workflowName)
	}
	var parts []string
	parts = append(parts, lead)
	if runURL != "" {
		parts = append(parts, "Run: "+runURL)
	}
	if prNumber > 0 {
		parts = append(parts, fmt.Sprintf("PR: #%d", prNumber))
	}
	if issueNumber > 0 {
		parts = append(parts, fmt.Sprintf("Issue: #%d", issueNumber))
	}
	parts = append(parts, "Please investigate and fix.")
	return strings.Join(parts, "\n\n")
}

// closesRefRE matches the "closes/fixes/resolves #N" linkage GitHub honours
// to auto-close an issue when its PR merges. The match is case-insensitive
// and anchored to a word boundary so a phrase like "unclosed" in prose does
// not match. checkCIWorkflows uses it to find the issue a failing PR is
// meant to close so the tracking issue can point at both.
var closesRefRE = regexp.MustCompile(`(?i)\b(?:closes?|closed|fix(?:es|ed)?|resolves?|resolved)\b[\s:]+#(\d+)`)

// parseClosesIssueNumber returns the first issue number referenced by a
// "Closes/Fixes/Resolves #N" phrase in body, or 0 when the body carries no
// such reference. The scan stops at the first match: a PR body typically
// only closes one issue, and the agentloop:issue-link block always renders
// exactly one "Closes #N" line at the top of the body.
func parseClosesIssueNumber(body string) int {
	m := closesRefRE.FindStringSubmatch(body)
	if len(m) < 2 {
		return 0
	}
	n, err := strconv.Atoi(m[1])
	if err != nil {
		return 0
	}
	return n
}

// outputLabelSet is the set of every prompt's OutputLabel, used to recognise
// terminal markers when resolving multi-loop-labelled issues. QuestionsLabel
// (when set) is included too: both labels are terminal states for the plan
// prompt — one means "ready to code", the other "waiting for reviewer
// answers" — so multi-loop-label cleanup should treat either as the
// prompt's terminal marker (issue #899).
func (r *Runner) outputLabelSet() map[string]bool {
	set := map[string]bool{}
	for _, p := range r.Repo.Prompts {
		set[p.OutputLabel] = true
		if p.QuestionsLabel != "" {
			set[p.QuestionsLabel] = true
		}
	}
	return set
}

// managedLabels is the sorted, deduped union of every prompt's input,
// in-process, output, CI-gate and questions labels.
func (r *Runner) managedLabels() []string {
	set := map[string]bool{}
	for _, p := range r.Repo.Prompts {
		for _, l := range []string{p.InputLabel, p.InProcessLabel, p.OutputLabel} {
			set[l] = true
		}
		if p.CIGateLabel != "" {
			set[p.CIGateLabel] = true
		}
		if p.QuestionsLabel != "" {
			set[p.QuestionsLabel] = true
		}
	}
	out := make([]string, 0, len(set))
	for l := range set {
		out = append(out, l)
	}
	sort.Strings(out)
	return out
}

// reconcile flags orphan agents: a per-issue lock whose owner process is alive
// but whose issue no longer carries the matching InProcessLabel (the label was
// removed or swapped externally). Such an agent runs untracked, leaks its lock
// and is uncounted by concurrency, so the README treats it as tampered state
// and moves the issue to NeedSupervisor (best-effort killing the agent).
func (r *Runner) reconcile(ctx context.Context) error {
	locks, err := r.listLiveLocks()
	if err != nil {
		return err
	}
	byName := map[string]*config.Prompt{}
	for _, p := range r.Repo.Prompts {
		byName[p.Name] = p
	}
	var errs []error
	for _, lk := range locks {
		if err := r.reconcileOne(ctx, lk, byName); err != nil {
			if limited, reset, kind := tracker.IsRateLimitDetail(err); limited {
				r.noteForgeRateLimit("reconcile", lk.number, "reconcile live lock", reset, kind)
				return nil
			}
			errs = append(errs, fmt.Errorf("issue %d: %w", lk.number, err))
		}
	}
	if err := r.sweepDeadLocks(ctx); err != nil {
		if limited, reset, kind := tracker.IsRateLimitDetail(err); limited {
			r.noteForgeRateLimit("reconcile", 0, "sweep dead locks", reset, kind)
			return errors.Join(errs...)
		}
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// deadLockGrace is how long a lock whose worker is gone may stay before
// sweepDeadLocks looks at it: finish normally handles it within a tick.
const deadLockGrace = 10 * time.Minute

// sweepDeadLocks removes agent locks that nothing else will ever remove
// (#1537): the worker is gone (Job finished or deleted), and finish will not
// visit the issue because it is closed, deleted, or no longer carries this
// loop's in-process label. Such a lock would otherwise show the issue as
// running forever in the Web UI and make chat accept messages no run picks
// up. Locks on issues finish still visits (in-process, NeedSupervisor,
// developer hold) are left to it.
func (r *Runner) sweepDeadLocks(ctx context.Context) error {
	entries, err := os.ReadDir(r.IssuesDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, e := range entries {
		n, ok := metaDirNumber(e.Name())
		if !e.IsDir() || !ok {
			continue
		}
		lockPath := r.lockPath(n)
		fi, err := os.Stat(lockPath)
		if err != nil || r.now().Sub(fi.ModTime()) < deadLockGrace {
			continue
		}
		info, live, err := r.isHeldLive(lockPath)
		if err != nil {
			return err
		}
		if live || r.devHeld(n) {
			continue
		}
		prompt, _, _ := r.store(n).Get(promptKey)
		lk := liveLock{number: n, info: info, prompt: prompt}
		issue, err := r.Tracker.GetIssue(ctx, n)
		switch {
		case errors.Is(err, forges.ErrNotFound):
		case err != nil:
			return fmt.Errorf("issue %d: %w", n, err)
		case issue.State == "closed":
		case hasLabel(issue, SupervisorLabel) || r.lockMatchesLabels(lk, issue):
			continue // finish handles it (or will, once the supervisor is done)
		}
		slog.Info("agentloop: removing a dead agent lock nothing else would remove", "issue", n, "match", info.Match)
		r.dropOrphan(lk)
	}
	return nil
}

func (r *Runner) reconcileOne(ctx context.Context, lk liveLock, byName map[string]*config.Prompt) error {
	issue, err := r.Tracker.GetIssue(ctx, lk.number)
	if errors.Is(err, forges.ErrNotFound) {
		// The issue was deleted out from under a running agent: clean up the
		// orphan, but there is no issue left to label or comment on.
		r.dropOrphan(lk)
		r.stats.orphans++
		return nil
	}
	if err != nil {
		return err
	}
	if issue.State == "closed" || hasLabel(issue, SupervisorLabel) {
		r.killOrphan(lk.info)
		if runDir, ok, _ := r.store(lk.number).LatestRunDir(); ok {
			writeRunStats(runDir, agent.Result{}, false, false, false, r.now())
		}
		_ = lock.Release(r.lockPath(lk.number))
		r.cleanup(lk.number)
		r.refreshAndSummarize(ctx, lk.number)
		return nil
	}
	if r.lockMatchesLabels(lk, issue) {
		return nil // healthy: the expected InProcessLabel is still present
	}
	// Orphan: kill the agent best-effort, then route the issue to NeedSupervisor
	// (fail releases the lock, posts the note and clears the prompt meta).
	r.killOrphan(lk.info)
	r.stats.orphans++
	note := "agentloop: orphan agent detected — the in-process label was removed " +
		"externally while the agent was still running, so its state was tampered with."
	return r.fail(ctx, issue, note)
}

// lockMatchesLabels reports whether issue still carries the InProcessLabel that
// the lock's prompt expects. For a lock written before the prompt name was
// persisted (pre-upgrade) or whose prompt is no longer configured, it falls
// back to "carries any of this loop's InProcessLabels", so in-flight agents
// started before an upgrade are not spuriously flagged.
func (r *Runner) lockMatchesLabels(lk liveLock, issue forges.Issue) bool {
	if p, ok := r.promptByName(lk.prompt); ok {
		return hasLabel(issue, p.InProcessLabel)
	}
	for _, p := range r.Repo.Prompts {
		if hasLabel(issue, p.InProcessLabel) {
			return true
		}
	}
	return false
}

func (r *Runner) promptByName(name string) (*config.Prompt, bool) {
	if name == "" {
		return nil, false
	}
	for _, p := range r.Repo.Prompts {
		if p.Name == name {
			return p, true
		}
	}
	return nil, false
}

// killOrphan sends SIGTERM to a still-live orphan agent. Failures are logged,
// not fatal: the reconcile must proceed to flag the issue regardless. PID 0
// (no process to signal — e.g. a Job-dispatched run whose lock has no PID
// recorded) is left to the dispatcher's own teardown.
func (r *Runner) killOrphan(info lock.Info) {
	if !r.live(info) {
		return
	}
	if info.PID > 0 {
		if err := syscall.Kill(info.PID, syscall.SIGTERM); err != nil {
			slog.Error("SIGTERM to orphan agent failed", "component", "loop", "pid", info.PID, "err", err)
		}
	}
}

// dropOrphan cleans up after an orphan whose issue no longer exists: kill the
// agent, release the lock and clear the prompt meta. There is no issue to label.
func (r *Runner) dropOrphan(lk liveLock) {
	r.killOrphan(lk.info)
	_ = lock.Release(r.lockPath(lk.number))
	_ = r.store(lk.number).Delete(promptKey)
	_ = r.store(lk.number).Delete(sessionKey)
	_ = r.store(lk.number).Delete(restartsKey)
	_ = r.store(lk.number).Delete(ciFixAttemptsKey)
	_ = r.store(lk.number).Delete(issueUpdateAttemptsKey)
	r.clearRunStatus(lk.number)
	_ = deleteSnapshot(r.metaDir(lk.number))
}

// watchdog flags hung-but-alive agents: a live per-issue lock whose run started
// more than the prompt's Timeout ago is treated as failed. reconcile only
// catches tampered state (InProcessLabel removed) and finish only catches
// exited agents (stale lock), so without this an agent that holds the lock and
// label but never exits would wedge its prompt's concurrency slot forever.
func (r *Runner) watchdog(ctx context.Context) error {
	locks, err := r.listLiveLocks()
	if err != nil {
		return err
	}
	now := r.now()
	var errs []error
	for _, lk := range locks {
		if err := r.watchdogOne(ctx, lk, now); err != nil {
			if limited, reset, kind := tracker.IsRateLimitDetail(err); limited {
				r.noteForgeRateLimit("watchdog", lk.number, "watchdog check", reset, kind)
				return nil
			}
			errs = append(errs, fmt.Errorf("issue %d: %w", lk.number, err))
		}
	}
	return errors.Join(errs...)
}

func (r *Runner) watchdogOne(ctx context.Context, lk liveLock, now time.Time) error {
	p, ok := r.promptByName(lk.prompt)
	if !ok {
		// No prompt recorded (pre-upgrade lock) or the prompt has been removed
		// from the config: we have no Timeout to enforce, so leave it to
		// reconcile's fallback rather than guessing.
		return nil
	}
	started, ok, err := r.store(lk.number).LatestRunStart()
	if err != nil {
		return err
	}
	if !ok {
		return nil // a live lock with no run dir is itself anomalous; reconcile owns it
	}
	elapsed := now.Sub(started)
	// The threshold is the prompt's budget plus the dispatcher's startup and
	// wind-down allowance, NOT the bare budget: this clock starts when the run
	// directory is created, while the agent's own budget only starts once the
	// agent process runs, and the worker deliberately winds down
	// config.DefaultWindDown before that budget to snapshot its environment for
	// a resume (issue #1200). Charging the leader's clock for startup made the
	// watchdog beat the worker's own graceful timeout every time — on a
	// devcontainer repo by minutes — so a healthy run was escalated to
	// NeedSupervisor seconds before finishOne would have routed its wind-down
	// through handleTimeout and resumed it, and MaxTimeouts never fired once
	// (issue #1327). With the allowance the watchdog is what it is documented to
	// be: a backstop for a worker that is genuinely wedged.
	hung := p.Timeout + r.watchdogGrace()
	// Fast-fail a worker Pod wedged BEFORE the agent ever started — a missing
	// pull secret (CreateContainerConfigError), a bad image (ImagePullBackOff /
	// InvalidImageName), a failed init container. Such a Pod never trips
	// Kubernetes' DeadlineExceeded on its own, so without this it sits in
	// Init/Pending until the Job's activeDeadlineSeconds (≈ the full runtime
	// budget) elapses while the issue shows "agent running" the whole time with
	// no cause surfaced (issue #746 follow-up). After a short grace (so a slow
	// image pull / init-container build is not mistaken for a stuck one), route a
	// confirmed infra start-failure through the same handler an exited worker
	// takes — the "worker Pod failed to start (<reason>)" message and the
	// infra-retry budget — instead of waiting out the deadline.
	if p.PendingInfraTimeout > 0 && elapsed > p.PendingInfraTimeout && elapsed <= hung {
		if handled, err := r.watchdogInfraFastFail(ctx, p, lk); handled || err != nil {
			return err
		}
	}
	if elapsed <= hung {
		return nil // within budget
	}
	var stuckNote string
	// A worker that already wound down at its deadline (issue #1200) — the
	// errorKind:"timeout" marker is on its output stream — but whose process
	// then failed to exit is not hung: it ran out of budget, said so, and is
	// (most likely) still uploading its resume snapshot. Treating it as hung
	// escalated an ordinary long task on its FIRST timeout and never spent the
	// MaxTimeouts resumes that exist for exactly this case (issue #1440).
	//
	// Stop the worker, but do NOT finish it here: finishing resumes the session
	// at once, and the old worker could still be writing the snapshot the new
	// one restores. finish() picks the issue up once the worker is gone and
	// woundDownSettle has passed, and routes the marker through handleTimeout
	// (resume, or "repeatedly timed out" once the budget is spent).
	runDir, hasRun, rdErr := r.store(lk.number).LatestRunDir()
	if rdErr != nil {
		slog.ErrorContext(ctx, "watchdog: read latest run dir failed", "component", "loop", "issue", lk.number, "err", rdErr)
	}
	// killed is the run's own stream, read once: the wind-down check below
	// and the hung path's run-stats both use it (issue #1439).
	var killed agent.Result
	if hasRun {
		res, rerr := agent.ReadResult(runDir)
		switch {
		case rerr == nil:
			killed = res
		case !errors.Is(rerr, fs.ErrNotExist):
			slog.ErrorContext(ctx, "watchdog: read the run's output failed; its usage is not recorded",
				"component", "loop", "issue", lk.number, "err", rerr)
		}
		if rerr == nil && !res.Success && res.ErrorKind == agent.TimeoutErrorKind {
			stuck, err := r.stopWoundDownWorker(ctx, lk, elapsed)
			if !stuck {
				return err
			}
			// Still live 2×woundDownSettle after the stop: the stop is not
			// working, so fall through to the hang escalation below rather
			// than hold the slot forever with nobody told.
			stuckNote = fmt.Sprintf("\n\nThe worker had wound down at its deadline but could not be stopped within %s.", 2*woundDownSettle)
		}
	}
	issue, err := r.Tracker.GetIssue(ctx, lk.number)
	if errors.Is(err, forges.ErrNotFound) {
		// The issue was deleted while the agent was running; clean up the lock
		// best-effort, there is nothing left to label or comment on.
		r.dropOrphan(lk)
		return nil
	}
	if err != nil {
		return err
	}
	r.killOrphan(lk.info)
	r.stats.hung++
	note := fmt.Sprintf(
		"agentloop: agent was still running %s after its run started — past its %s runtime budget "+
			"plus %s of dispatcher startup grace — so it was treated as hung and stopped rather than "+
			"exiting on its own.",
		elapsed.Truncate(time.Second), p.Timeout, r.watchdogGrace()) + stuckNote
	if runDir, ok, _ := r.store(lk.number).LatestRunDir(); ok {
		note += stderrTail(runDir)
		note += assistantMessagesNote(runDir)
		// A watchdog kill is a runtime-budget timeout, not a generic crash:
		// record errorKind:"timeout" so retro tooling buckets it with the
		// handleTimeout paths instead of the catch-all "other" (issues #974,
		// #1197).
		//
		// The stats come from the run's own stream, not an empty Result: the
		// agent usually worked right up to the kill, and the usage it reported
		// (context position, any cost, any token breakdown) is what tells
		// "ran out of budget" apart from "never reached the model" — a 0/0 row
		// made a 35-minute run look like a session that never started (issue
		// #1439). No recordRunCost here: the escalation below resets the
		// per-issue cost total anyway; a resumed timeout is costed by finishOne.
		writeRunStats(runDir, killed, false, false, true, r.now())
	}
	return r.fail(ctx, issue, note)
}

// woundDownSettle is how long finish() waits after the watchdog stopped a
// wound-down worker before it resumes the session: longer than the worker
// Pod's terminationGracePeriodSeconds (k8s workerTerminationGraceSecs, 120s,
// set on gRPC-RunStore workers; others get the shorter Kubernetes default),
// during which a deleted Pod may still finish uploading its snapshot.
const woundDownSettle = 150 * time.Second

// stopWoundDownWorker stops a worker that wrote the wind-down marker but did
// not exit, and records when, so finish() resumes it only after
// woundDownSettle (see watchdogOne). A later tick that still sees the worker
// live stops it again without moving the timestamp. stuck is true once the
// worker is still live 2×woundDownSettle after the first stop: the stop does
// not work (a failing Job delete, a process ignoring SIGTERM), and the caller
// escalates it as hung instead.
func (r *Runner) stopWoundDownWorker(ctx context.Context, lk liveLock, elapsed time.Duration) (stuck bool, err error) {
	st := r.store(lk.number)
	v, ok, err := st.Get(woundDownStoppedAtKey)
	if err != nil {
		return false, err
	}
	if ok {
		at, perr := time.Parse(time.RFC3339, strings.TrimSpace(v))
		if perr != nil {
			return false, fmt.Errorf("parse %s %q: %w", woundDownStoppedAtKey, v, perr)
		}
		if r.now().Sub(at) > 2*woundDownSettle {
			return true, nil
		}
	} else {
		if err := st.Set(woundDownStoppedAtKey, r.now().UTC().Format(time.RFC3339)); err != nil {
			return false, err
		}
		r.stats.woundDownNotExited++
		slog.WarnContext(ctx, "worker wound down but did not exit; stopping it, it resumes as a timeout, not a hang",
			"component", "loop", "issue", lk.number, "elapsed", elapsed.Truncate(time.Second))
	}
	r.killOrphan(lk.info)
	if err := r.dispatcher().Cleanup(ctx, lk.info); err != nil {
		return false, fmt.Errorf("stop wound-down worker: %w", err)
	}
	return false, nil
}

// woundDownSettling reports whether issue n's wound-down worker was stopped
// less than woundDownSettle ago, so finish() must wait. Once settled the key is
// cleared and finishing proceeds.
func (r *Runner) woundDownSettling(n int) (bool, error) {
	st := r.store(n)
	v, ok, err := st.Get(woundDownStoppedAtKey)
	if err != nil || !ok {
		return false, err
	}
	at, err := time.Parse(time.RFC3339, strings.TrimSpace(v))
	if err != nil {
		return false, fmt.Errorf("parse %s %q: %w", woundDownStoppedAtKey, v, err)
	}
	if r.now().Sub(at) < woundDownSettle {
		return true, nil
	}
	return false, st.Delete(woundDownStoppedAtKey)
}

// watchdogInfraFastFail checks whether a still-live worker is a Pod wedged
// before the agent ever started (a fatal Waiting/terminated container state:
// CreateContainerConfigError, ImagePullBackOff, InvalidImageName, a failed init
// container, an unschedulable Pod). When it is, the run is failed now — routed
// through the same finishOneAndCleanup path an exited worker takes, so it gets
// the "worker Pod failed to start (<reason>)" message, the infra-retry budget
// (handleInfraFailure), and the stuck Job deleted — instead of sitting until the
// Job's activeDeadlineSeconds elapses (issue #746 follow-up).
//
// It returns handled=true when it acted (or tried to) on this run, so the caller
// skips the runtime-budget path. classifyRunFailure only reads the cluster (Pod
// container states via the dispatcher), so the common "not stuck" case costs no
// forge API call; the issue is fetched only once a genuine infra start-failure
// is confirmed. A transient cluster-API error is swallowed (handled=false): the
// run is left to the runtime-budget path and re-checked next tick rather than
// failing the whole watchdog sweep.
func (r *Runner) watchdogInfraFastFail(ctx context.Context, p *config.Prompt, lk liveLock) (bool, error) {
	_, kind, info, err := r.classifyRunFailure(ctx, forges.Issue{Number: lk.number})
	if err != nil {
		slog.WarnContext(ctx, "watchdog infra pre-check failed; leaving to the runtime-budget path",
			"component", "loop", "issue", lk.number, "err", err)
		return false, nil
	}
	if kind != "infra" {
		// Agent started, a mid-flight timeout, or no classifier signal — not a
		// wedged-before-start Pod. Leave it to the runtime-budget path.
		return false, nil
	}
	issue, err := r.Tracker.GetIssue(ctx, lk.number)
	if errors.Is(err, forges.ErrNotFound) {
		// Issue deleted while the Pod was wedged: clean up the lock best-effort.
		r.dropOrphan(lk)
		return true, nil
	}
	if err != nil {
		return true, err
	}
	slog.InfoContext(ctx, "worker Pod wedged before the agent started; failing fast instead of waiting for the runtime budget",
		"component", "loop", "issue", lk.number)
	return true, r.finishOneAndCleanup(ctx, p, issue, info)
}

// finish handles issues in the prompt's InProcessLabel whose agent has exited
// (per-issue lock stale). A crashed or otherwise-departed agent leaves a stale
// lock behind, and this step picks up that issue to record the outcome and
// release the label.
func (r *Runner) finish(ctx context.Context, p *config.Prompt) error {
	issues, err := r.Tracker.ListIssuesByLabel(ctx, p.InProcessLabel, false)
	if err != nil {
		if limited, reset, kind := tracker.IsRateLimitDetail(err); limited {
			r.noteForgeRateLimit(p.Name, 0, "list inprocess issues", reset, kind)
			return nil
		}
		return err
	}
	// Process every issue; collect per-issue errors so one stuck issue does not
	// block the rest.
	var errs []error
	for _, issue := range issues {
		// fail() preserves the InProcessLabel alongside SupervisorLabel so
		// the supervisor sees which step broke. Skip such already-escalated
		// issues here so the next tick does not re-run finishOne (and post
		// a second failure comment) on the same dead run.
		if hasLabel(issue, SupervisorLabel) {
			continue
		}
		// A developer has the issue (#1516 B3): a run refused by the
		// dispatch backstop has no output to finish yet.
		if r.devHeld(issue.Number) {
			continue
		}
		info, live, err := r.isHeldLive(r.lockPath(issue.Number))
		if err != nil {
			errs = append(errs, fmt.Errorf("issue %d: %w", issue.Number, err))
			continue
		}
		if live {
			continue // agent still running
		}
		// A wound-down worker the watchdog stopped may still be uploading its
		// snapshot; resume only once that window has passed (issue #1440).
		if settling, err := r.woundDownSettling(issue.Number); err != nil {
			errs = append(errs, fmt.Errorf("issue %d: %w", issue.Number, err))
			continue
		} else if settling {
			continue
		}
		// info was captured before finishOne ran so it still points at the
		// dead worker even when finishOne resumed the session (handleTimeout)
		// with a fresh dispatch under a new Job name — Cleanup deletes the
		// dead one, not the resumed one.
		if err := r.finishOneAndCleanup(ctx, p, issue, info); err != nil {
			if limited, reset, kind := tracker.IsRateLimitDetail(err); limited {
				r.noteForgeRateLimit(p.Name, issue.Number, "finish issue", reset, kind)
				return nil
			}
			errs = append(errs, fmt.Errorf("issue %d: %w", issue.Number, err))
		}
	}
	return errors.Join(errs...)
}

func (r *Runner) finishOne(ctx context.Context, p *config.Prompt, issue forges.Issue) error {
	// Make this run's terminal decision observable in traces (issue #1179): a
	// per-run child span carries which branch finishOne took (run.branch), how
	// the failure was classified (run.errorKind), whether the auth-hold armed or
	// was suppressed (auth.*), and a Claude credential-health snapshot (claude.*)
	// — so a failed run is diagnosable from one otelhouse query instead of a
	// code read. All attributes are gathered in the deferred closure below so
	// they land exactly once regardless of which return path fires; the branch
	// values are the fuller real taxonomy, not just the five headline outcomes.
	ctx, span := tracing.Tracer().Start(ctx, "run.finish",
		trace.WithAttributes(
			attribute.String("agentloop.loop", r.Repo.Name),
			attribute.Int("agentloop.issue", issue.Number)))
	var (
		runBranch, runErrorKind    string
		authIsError, authHoldArmed bool
		authHoldSkipReason         string
	)
	defer func() {
		if runBranch != "" {
			span.SetAttributes(attribute.String("run.branch", runBranch))
		}
		if runErrorKind != "" {
			span.SetAttributes(attribute.String("run.errorKind", runErrorKind))
		}
		if authIsError {
			span.SetAttributes(
				attribute.Bool("auth.isAuthError", true),
				attribute.Bool("auth.hold.armed", authHoldArmed))
			if authHoldSkipReason != "" {
				span.SetAttributes(attribute.String("auth.hold.skipReason", authHoldSkipReason))
			}
		}
		// Snapshot credential health on EVERY run finish, not just auth
		// failures, so the "expiresAt:0 yet not-expired" class of bug (the
		// 2026-08-25 incident) is visible on any run's span.
		cred := agent.ClaudeCredentialHealth(os.Getenv("HOME"), r.now())
		// claude.expired alone is a poor alert signal since #1417: an expired
		// accessToken is the NORMAL state every ~8h and Claude Code renews it on
		// the next run. claude.refreshable is the one that separates "renews
		// itself" from "needs a human", so key alerts on
		// expired && !refreshable, not on expired.
		//
		// claude.credentialMode rides along on EVERY run, success and failure
		// alike, because there is now more than one way the fleet can be
		// authenticated (issue #1352): the subscription OAuth session, an
		// agentloop-managed long-lived setup-token, or an operator-supplied
		// environment credential. Without it, a failing run's logs cannot say
		// which credential it even used — and two credential paths are only
		// tolerable while that question is answerable after the fact.
		span.SetAttributes(
			attribute.Bool("claude.connected", cred.Connected),
			attribute.Bool("claude.expired", cred.Expired),
			attribute.Int64("claude.expiresAtRaw", cred.ExpiresAtRaw),
			attribute.Bool("claude.refreshTokenPresent", cred.RefreshTokenPresent),
			attribute.Int64("claude.refreshTokenExpiresAtRaw", cred.RefreshTokenExpiresAtRaw),
			attribute.Bool("claude.refreshable", cred.Refreshable),
			attribute.String("claude.credentialMode", cred.Mode),
			attribute.Bool("run.modelProxy", r.ModelProxy))
		slog.InfoContext(ctx, "run outcome",
			"component", "loop", "issue", issue.Number, "branch", runBranch,
			"errorKind", runErrorKind, "authIsError", authIsError,
			"authHoldArmed", authHoldArmed, "authHoldSkipReason", authHoldSkipReason,
			"claudeConnected", cred.Connected, "claudeExpired", cred.Expired,
			"claudeExpiresAtRaw", cred.ExpiresAtRaw,
			"claudeRefreshTokenPresent", cred.RefreshTokenPresent,
			"claudeRefreshTokenExpiresAtRaw", cred.RefreshTokenExpiresAtRaw,
			"claudeRefreshable", cred.Refreshable,
			"claudeCredentialMode", cred.Mode,
			// With every worker on the model proxy (#1585), the claude.*
			// fields describe a credential no run uses.
			"modelProxy", r.ModelProxy)
		// A non-empty errorKind means this run finished as a failure: runErrorKind
		// is assigned only on the failure branches above, each of which returns
		// before the success path, so on success it keeps its "" zero value and is
		// not counted here. Count failures by kind so an alert can fire on a class
		// of runs failing the same way — e.g. a worker-side preflight that dies
		// every run yet moves no other alertable series (finished_fail lacks the
		// kind, dispatch_failures fires only pre-Pod, need_supervisor carries no
		// error_kind). r.Metrics may be nil (see the field doc); guard like the
		// other call sites even though IncRunFailure also tolerates a nil receiver.
		if runErrorKind != "" && r.Metrics != nil {
			r.Metrics.IncRunFailure(r.Repo.Name, runErrorKind)
		}
		span.End()
	}()

	runDir, ok, err := r.store(issue.Number).LatestRunDir()
	if err != nil {
		return err
	}
	if !ok {
		r.stats.finishedFail++
		runBranch = "no-result"
		return r.fail(ctx, issue, "agentloop: issue was in progress but no agent run was found.")
	}
	res, err := agent.ReadResult(runDir)
	if err != nil {
		// No output.json at all: the worker died before writing any result.
		// Classify the failure: if the worker Pod never reached the agent
		// (Job DeadlineExceeded before start, ImagePullBackOff, FailedMount,
		// Evicted, Unschedulable) the loop runner re-dispatches with backoff
		// against its own infra-retry budget instead of consuming the agent
		// restart budget and escalating to NeedSupervisor (issue #216).
		// A mid-flight Job timeout (DeadlineExceeded with the container
		// observed Running/Terminated) resumes the same acpx session against
		// its own MaxTimeouts budget (issue #298). Otherwise — agent ran and
		// died, or classifier had no signal — fall through to the existing
		// transient-retry path.
		sf, kind, info, classifyErr := r.classifyRunFailure(ctx, issue)
		if classifyErr != nil {
			writeRunStats(runDir, agent.Result{}, false, false, false, r.now())
			writeStartFailure(runDir, agent.StartFailure{
				Reason:  "classifier-error",
				Message: fmt.Sprintf("could not read the agent output (%v) and classifying the Pod failed: %v", err, classifyErr),
			}, "unknown", r.now())
			slog.ErrorContext(ctx, "classify run failure failed", "component", "loop", "issue", issue.Number, "err", classifyErr)
		} else {
			switch kind {
			case "infra":
				runBranch, runErrorKind = "infra", "infra"
				return r.handleInfraFailure(ctx, p, issue, sf, info, runDir)
			case "timeout":
				runBranch, runErrorKind = "timeout", "timeout"
				return r.handleTimeout(ctx, p, issue, sf, info, runDir, agent.Result{})
			case "oom":
				runBranch, runErrorKind = "oom", "oom"
				return r.handleOOM(ctx, p, issue, sf, info, runDir)
			default:
				writeRunStats(runDir, agent.Result{}, false, false, false, r.now())
				// The worker produced no usable output — record a sentinel so
				// the per-run Web UI still shows a human-readable reason
				// instead of an empty "Transcript is empty." page (#602).
				reason := sf.Reason
				msg := sf.Message
				if reason == "" {
					// No classifier signal. If startOne already recorded a
					// pre-Pod dispatch failure (issue #1331), keep its real
					// cause (missing RBAC, a retired -secrets Secret, …) rather
					// than clobbering the sidecar with the generic "no parseable
					// result" — that cause is what the supervisor needs.
					if prev, ok := readStartFailure(runDir); ok && prev.Reason == "DispatchFailed" {
						reason, msg = prev.Reason, prev.Message
					} else {
						reason = "no-result"
					}
				}
				if msg == "" {
					msg = fmt.Sprintf("the agent run did not produce a parseable result: %v", err)
				}
				writeStartFailure(runDir, agent.StartFailure{
					Reason:  reason,
					Message: msg,
				}, "unknown", r.now())
				if reason == "MissingDevcontainerConfig" {
					runBranch, runErrorKind = "no-result", "other"
					note := fmt.Sprintf("agentloop: %s\n\nTo fix: add a `.devcontainer/devcontainer.json` or `Dockerfile` to the repository, or disable devcontainer mode in repo settings.", msg)
					return r.fail(ctx, issue, note)
				}
			}
		}
		runBranch, runErrorKind = "no-result", "other"
		var base string
		switch {
		case sf.Message != "":
			base = fmt.Sprintf("agentloop: %s", sf.Message) + stderrTail(runDir)
		default:
			// Prefer a pre-Pod dispatch cause recorded by startOne (#1331) over
			// the generic read error, so the escalation names the real reason
			// (e.g. a retired -secrets Secret) instead of "could not read the
			// agent output", which sent operators to a Pod log that never existed.
			if prev, ok := readStartFailure(runDir); ok && prev.Reason == "DispatchFailed" && prev.Message != "" {
				base = fmt.Sprintf("agentloop: %s", prev.Message) + stderrTail(runDir)
			} else {
				base = fmt.Sprintf("agentloop: could not read the agent output: %v", err) + stderrTail(runDir)
			}
		}
		return r.retryOrFail(ctx, p, issue, base)
	}
	// Fold this run's estimated dollar cost into the per-issue cumulative total
	// the cost cap enforces against (issue #976). Done once here, the single
	// point every readable agent result flows through, so the timeout / oom /
	// route / escalation branches below all contribute exactly once — and so
	// the resume gates (maybeRestart, relaunch*, handleTimeout) see this run's
	// cost included when they decide whether the next run may start.
	r.recordRunCost(issue.Number, res)
	// Self-initiated wind-down signature (issue #1200): a PV-free worker that
	// reached its own soft deadline stamps errorKind:"timeout" on the output
	// stream, then exits cleanly after snapshotting the environment — so the
	// Job never trips Kubernetes' DeadlineExceeded and Classify would not call
	// it a timeout. Recognise the marker here and route it through the same
	// MaxTimeouts resume budget; the snapshotted session and working tree are
	// restored on the next run. classifyRunFailure still supplies the lock info
	// (and any dispatcher-side detail); the reason/message fall back to the
	// wind-down marker when the dispatcher has no timeout signal of its own.
	if !res.Success && res.ErrorKind == agent.TimeoutErrorKind {
		sf, _, info, classifyErr := r.classifyRunFailure(ctx, issue)
		if classifyErr != nil {
			slog.ErrorContext(ctx, "classify wind-down run failed", "component", "loop", "issue", issue.Number, "err", classifyErr)
		}
		sf.Timeout = true
		if sf.Reason == "" {
			sf.Reason = "wind-down"
		}
		if sf.Message == "" {
			sf.Message = res.ErrorMessage
		}
		runBranch, runErrorKind = "timeout", "timeout"
		return r.handleTimeout(ctx, p, issue, sf, info, runDir, res)
	}
	// Mid-flight Job timeout signature: the stream produced JSON (so the
	// agent did substantive work) but no terminal result, and the dispatcher
	// reports a Job DeadlineExceeded with the container observed
	// Running/Terminated. Route through handleTimeout so the same acpx
	// session can be resumed against its own MaxTimeouts budget (issue #298)
	// instead of consuming the agent restart budget. Done before
	// writeRunStats so the per-run stats reflect the timeout outcome — and so
	// handleTimeout carries any tokens the killed run accumulated (a usage_update
	// that reported an input/output breakdown before SIGTERM) into the sidecar
	// instead of the generic path recording them under errorKind:"other"
	// (issue #974). A crashed run the dispatcher does not call a timeout falls
	// through unchanged.
	if !res.Success && res.Crashed {
		if sf, kind, info, classifyErr := r.classifyRunFailure(ctx, issue); classifyErr != nil {
			slog.ErrorContext(ctx, "classify run failure failed", "component", "loop", "issue", issue.Number, "err", classifyErr)
		} else if kind == "timeout" {
			runBranch, runErrorKind = "timeout", "timeout"
			return r.handleTimeout(ctx, p, issue, sf, info, runDir, res)
		} else if kind == "oom" {
			runBranch, runErrorKind = "oom", "oom"
			return r.handleOOM(ctx, p, issue, sf, info, runDir)
		}
	}
	// No-output signature: output.json exists but contains nothing usable
	// (0-byte file, or garbled JSON) — the agent never wrote anything to
	// the stream. Classify the failure so an infra/timeout signal routes to
	// the dedicated handler; otherwise persist a "no-output" sentinel to
	// start-failure.json so the escalation and the per-run Web UI carry a
	// human-readable cause instead of just the generic "no result was
	// produced" fallback (issue #652).
	if resIsEmpty(res) {
		if sf, kind, info, classifyErr := r.classifyRunFailure(ctx, issue); classifyErr != nil {
			slog.ErrorContext(ctx, "classify run failure failed", "component", "loop", "issue", issue.Number, "err", classifyErr)
		} else {
			switch kind {
			case "infra":
				runBranch, runErrorKind = "infra", "infra"
				return r.handleInfraFailure(ctx, p, issue, sf, info, runDir)
			case "timeout":
				runBranch, runErrorKind = "timeout", "timeout"
				return r.handleTimeout(ctx, p, issue, sf, info, runDir, res)
			case "oom":
				runBranch, runErrorKind = "oom", "oom"
				return r.handleOOM(ctx, p, issue, sf, info, runDir)
			default:
				writeStartFailure(runDir, agent.StartFailure{
					Reason:  "no-output",
					Message: "the agent produced no output (empty stream, 0 tokens); it most likely failed to start. See the worker log and events on this run's page for details.",
				}, "no-output", r.now())
			}
		}
	}
	// A review run that reached its agent proves the reviewer works, so it
	// un-parks the lane and strips the marker from every issue queued behind it
	// (issue #1411). Checked before the outcome switch so a review that started
	// and then legitimately asked for changes — or failed for a reason of its own
	// — still releases. A release failure is logged, not returned: it must not
	// flip a finished run's outcome, and the backstop re-probes anyway.
	if p.ReviewsPR && r.reviewerRecovered(ctx, p, issue, res, runDir) {
		if relErr := r.releaseReviewerHold(ctx); relErr != nil {
			slog.ErrorContext(ctx, "releasing the reviewer hold failed", "component", "review",
				"loop", r.Repo.Name, "issue", issue.Number, "err", relErr)
		}
	}
	// Likewise a run that got past the capability probes ends the probe streak
	// and releases a parked loop (issue #1481). Logged, not returned, for the
	// same reason; the backstop re-probes anyway.
	if probesPassed(res) {
		if relErr := r.releaseProbeHold(ctx, issue.Number); relErr != nil {
			slog.ErrorContext(ctx, "releasing the probe hold failed", "component", "loop",
				"loop", r.Repo.Name, "issue", issue.Number, "err", relErr)
		}
	}
	if !res.Success {
		// A failing capability probe fails every issue of the loop the same way,
		// so from the second failure in a row it parks the loop instead of
		// spending each issue's infra budget and escalating it (issue #1481).
		// Routed first: the message quotes the probe's own output, which can
		// read like an auth or quota error ("401 Unauthorized" from a registry
		// login) and must not arm the Claude auth hold or a quota cooldown.
		if preAgentFailureReason(res) == reasonCapabilityProbe {
			runBranch, runErrorKind = "probe", capabilityProbeErrorKind
			writeRunStats(runDir, res, res.Success, false, false, r.now())
			held, err := r.handleProbeFailure(ctx, p, issue, res, runDir)
			if err != nil || held {
				return err
			}
			sf := agent.StartFailure{Reason: reasonCapabilityProbe, Message: failNote(res) + stderrTail(runDir)}
			return r.handleInfraFailure(ctx, p, issue, sf, lock.Info{}, runDir)
		}
		// A reviewing agent that could not start at all is a fleet-level fault,
		// not this issue's failure: every other issue reaching review will fail
		// the same way. Park the review lane and raise one escalation naming the
		// cause instead of stamping NeedSupervisor on each issue in turn
		// (issue #1411). Checked before the auth branch on purpose — a non-claude
		// reviewer's 401 must not arm the fleet-wide *Claude* auth hold, which
		// reasons entirely about $HOME/.claude/.credentials.json and would park
		// all dispatch on a credential that is fine.
		if p.ReviewsPR && r.reviewerStartFailure(ctx, p, issue, res, runDir) {
			runBranch, runErrorKind = "reviewer-start", computeErrorKind(res, false)
			writeRunStats(runDir, res, res.Success, false, false, r.now())
			cause := failNote(res) + stderrTail(runDir)
			retried, err := r.retryReviewerStart(ctx, p, issue, cause)
			if err != nil {
				return err
			}
			if retried {
				return nil
			}
			return r.armReviewerHold(ctx, p, issue, cause)
		}
		// The model provider refused the daemon's key or reports no credit
		// (#1591). Checked before the Claude auth branch: the Claude credential
		// file is not involved, so the Claude hold would ask for the wrong fix
		// and never release. With every worker on the proxy the loop parks;
		// a loop that only opted in through an -env Secret fails this issue
		// with the classified kind instead, without touching the Claude hold.
		proxyKind, proxyDetail, proxyFailed := r.modelProxyFailure(res, runDir)
		if proxyFailed && r.ModelProxy {
			runBranch, runErrorKind = "model-"+proxyKind, modelProxyErrorKind(proxyKind)
			writeRunStats(runDir, res, res.Success, false, false, r.now())
			return r.handleModelProxyHold(ctx, p, issue, proxyKind, proxyDetail)
		}
		// On a proxy fleet no run uses the Claude subscription, so its hold is
		// never the answer, not even for the proxy's own token refusal.
		if errMsg, ok := authFailure(res, runDir); ok && !proxyFailed && !r.ModelProxy && r.runsOnClaude(ctx, p, issue) {
			runBranch, runErrorKind, authIsError = "auth", computeErrorKind(res, false), true
			writeRunStats(runDir, res, res.Success, false, false, r.now())
			// If .credentials.json was replaced AFTER this run was dispatched with
			// a token that is actually usable, the operator already reconnected
			// mid-flight. Skip arming the fleet-wide auth hold and redispatch
			// against the fresh token (issue #1162).
			//
			// The mtime alone is not proof of a reconnect: the worker rewrites
			// .credentials.json at run end (saveCredential in runissue.go), so the
			// mtime moves after start on *every* run — including one whose token is
			// expired and unrefreshable. Relying on mtime alone meant an expired
			// fleet credential never armed the hold and the fleet kept burning runs
			// that all failed auth (issue #1281). So also require the on-disk
			// credential to be currently valid (present + unexpired); an expired
			// credential means the file merely moved while the fleet is still dead,
			// and the hold must arm.
			if start, haveStart, sErr := r.store(issue.Number).LatestRunStart(); sErr != nil {
				return sErr
			} else if haveStart {
				if mod, haveMod := agent.CredentialsModTime(os.Getenv("HOME")); haveMod && mod.After(start) && agent.AuthCredentialsValid(os.Getenv("HOME"), r.now()) {
					authHoldSkipReason = "credentials-modified-after-start"
					_ = lock.Release(r.lockPath(issue.Number))
					if err := r.moveLoopLabel(ctx, p, issue, p.InputLabel); err != nil {
						return err
					}
					r.cleanupKeepingQueue(issue.Number)
					r.refreshAndSummarize(ctx, issue.Number)
					return nil
				}
			}
			authHoldArmed = true
			return r.handleAuthHold(ctx, p, issue, errMsg)
		}
		if verdict, ok := rateLimitFailure(res, runDir, r.now()); ok {
			runBranch, runErrorKind = "rate-limit", computeErrorKind(res, false)
			if verdict.FromStderr {
				// The result reports no kind of its own (that is what made the
				// stderr scan necessary), so computeErrorKind would record
				// "other" against a branch of "rate-limit". Record the kind the
				// loop actually classified, so run-stats.json, the run span and
				// the retro agree with each other.
				runErrorKind = "rate_limit"
			}
			// A pure rate-limit hit with zero cost did no billable work, so
			// its per-run directory (acpx-config, prompt.md, output.json,
			// run-stats.json) is pure clutter — it just gets pruned later and
			// forces retro tooling to filter it out (#940). Drop the whole
			// dir instead of writing run-stats.json; the cooldown file and
			// the waitstate chip still record the pause. A run that consumed
			// tokens before erroring keeps its dir so the cost is auditable —
			// and the sidecar is flagged RateLimited so the per-issue
			// timeline can render "agent run rate-limited" instead of the
			// generic "agent run failed" (issue #938).
			// A stderr-classified hit keeps its dir regardless. cooldown.json
			// carries the matched line, but it is per-loop and the next park
			// overwrites it, so the run dir holds the only durable per-run copy
			// — and the only one with the surrounding stderr context, which is
			// what a reader needs when the result itself is the opaque wrapper.
			if isPureRateLimit(res) && !verdict.FromStderr {
				_ = os.RemoveAll(runDir)
			} else {
				writeRunStats(runDir, res, res.Success, true, false, r.now())
			}
			if err := r.setRateLimitCooldown(verdict.Until, verdict.Scope, verdict.Message); err != nil {
				return err
			}
			_ = lock.Release(r.lockPath(issue.Number))
			if err := r.moveLoopLabel(ctx, p, issue, p.InputLabel); err != nil {
				return err
			}
			r.cleanupKeepingQueue(issue.Number)
			// The pause is surfaced by the agentloop:waitstate chip at the
			// top of the issue body (rendered in syncTimelineSection). The
			// old finishOne comment repeated itself every tick because
			// rateLimitWait's 30-minute cap kept advancing "until" (parsed
			// resets are trusted verbatim since #935, but the fallback path
			// still slides), so its per-until idempotency key kept missing
			// (#916). refreshAndSummarize below rewrites the chip against
			// the fresh cooldown record.
			r.stats.rateLimited++
			r.refreshAndSummarize(ctx, issue.Number)
			return nil
		}
		// An empty result (no usable stream) is a distinct outcome from a run
		// that failed with a substantive error, so tag the branch accordingly
		// (issue #1179) even though both share the writeRunStats/retry tail.
		if resIsEmpty(res) {
			runBranch = "empty"
		} else {
			runBranch = "result-failure"
		}
		runErrorKind = computeErrorKind(res, false)
		writeRunStats(runDir, res, res.Success, false, false, r.now())
		// A run that failed before the agent was prompted is an infrastructure
		// failure, not an agent crash, so it is routed to the infra handler
		// instead of the restart budget (issue #1366):
		//
		//   - worker_preflight_failed: the worker exited before the agent
		//     started (e.g. restoreCredential/restoreEnv failed with a
		//     transient gRPC error).
		//   - the pre-prompt staging failures — acpx session setup, the repo's
		//     workspace setup script, acpx's queue-dir preflight. The Pod ran,
		//     but nothing was ever prompted. maybeRestart resumes a *persisted
		//     acpx session* and after one of these no session exists, so the
		//     restart budget's same-signature branch escalates to NeedSupervisor
		//     on the second occurrence — which is how a slow-but-healthy
		//     `sessions ensure` parked seven sharedinbox issues that a human
		//     then had to clear by hand. The review lane already routes exactly
		//     this class to MaxInfraRetries (see reviewStartRetriesKey); this is
		//     the same decision for the other lanes, which had no reason to
		//     differ.
		if reason := preAgentFailureReason(res); reason != "" {
			if sf, kind, info, classifyErr := r.classifyRunFailure(ctx, issue); classifyErr != nil {
				slog.ErrorContext(ctx, "classify pre-agent failure failed",
					"component", "loop", "issue", issue.Number, "reason", reason, "err", classifyErr)
				writeStartFailure(runDir, agent.StartFailure{
					Reason:  reason + "-classifier-error",
					Message: fmt.Sprintf("%s failure could not be classified: %v", reason, classifyErr),
				}, "unknown", r.now())
			} else {
				switch kind {
				case "infra":
					runBranch, runErrorKind = "infra", "infra"
					return r.handleInfraFailure(ctx, p, issue, sf, info, runDir)
				case "timeout":
					runBranch, runErrorKind = "timeout", "timeout"
					return r.handleTimeout(ctx, p, issue, sf, info, runDir, res)
				case "oom":
					runBranch, runErrorKind = "oom", "oom"
					return r.handleOOM(ctx, p, issue, sf, info, runDir)
				default:
					// The dispatcher has no signal for a failure of this class
					// (the worker Pod did run, it just failed before the agent
					// was prompted). Treat it as an infra failure to use the
					// MaxInfraRetries budget.
					sf := agent.StartFailure{
						Reason:  reason,
						Message: failNote(res) + stderrTail(runDir),
					}
					writeStartFailure(runDir, sf, "infra", r.now())
					return r.handleInfraFailure(ctx, p, issue, sf, info, runDir)
				}
			}
		}
		// Retry transient failures against the same acpx session before
		// escalating: a crashed/truncated stream, a result-less stream (no
		// output produced — ErrorMessage is empty), a transient API error
		// (stream idle timeout, dropped connection, overload, 5xx), or an
		// acpx queue-owner that failed to start. A clean failure with a
		// substantive error message is NOT transient — relaunching would just
		// hit the same error — so it escalates immediately.
		if res.ErrorMessage == "" || agent.TransientError(res.ErrorMessage) {
			return r.retryOrFail(ctx, p, issue, failNote(res)+stderrTail(runDir))
		}
		r.stats.finishedFail++
		return r.fail(ctx, issue, failNote(res)+stderrTail(runDir)+runningCommandNote(runDir)+assistantMessagesNote(runDir))
	}
	runBranch = "success"
	writeRunStats(runDir, res, res.Success, false, false, r.now())

	if res.Route == "" && p.ReviewsPR {
		// A review whose verdict marker is on its own line but not last
		// (findings written below it, issue #1572) is still a decision; only
		// a declared route counts, so an echoed example cannot route.
		if rt, rest := agent.OwnLineRoute(res.Text); rt != "" {
			if _, declared := p.Routes[rt]; declared {
				res.Route, res.Text = rt, rest
			}
		}
	}
	res.Route = normalizeRoute(p, res.Route)
	target, err := routeTarget(p, res.Route)
	if err != nil {
		r.stats.finishedFail++
		return r.fail(ctx, issue, fmt.Sprintf("agentloop: %v", err)+r.openCodePRNote(ctx, p, issue.Number))
	}

	// A triage-style prompt (one that can close issues) must record a reason
	// for every decision: the comment postResult posts is the only trace a
	// closed or relabeled issue keeps. An empty final message would apply the
	// route silently — worst of all, close an issue with no explanation — so
	// treat it as a failure and escalate instead of acting on it.
	if res.Text == "" && promptHasCloseRoute(p) {
		r.stats.finishedFail++
		return r.fail(ctx, issue, "agentloop: triage run produced no final message; every triage decision must state its reason. Not applied.")
	}

	// A review's whole deliverable is its verdict and the reasoning behind it.
	// An empty final message posts nothing anywhere, so an "approve" route
	// would advance the PR to the merge step with no review on record at all —
	// strictly worse than the silent close the triage guard above prevents.
	if res.Text == "" && p.ReviewsPR {
		r.stats.finishedFail++
		return r.fail(ctx, issue,
			"agentloop: the review run produced no final message, so there is no verdict and no reasoning to act on. "+
				"Not applied — a change must not reach the merge step on an empty review.")
	}

	// A report prompt's whole deliverable is the report it files as a new
	// issue (see fileReport). An empty final message means there is nothing to
	// file, so escalate rather than open a blank report issue.
	if res.Text == "" && p.ReportIssue {
		r.stats.finishedFail++
		return r.fail(ctx, issue, "agentloop: report run produced no report; every report must state what it found. Not filed.")
	}

	// The guards above say an empty final message must not be acted on; neither
	// must leaked tool-call framing. When the model emits its own tool-call
	// markup as prose it becomes res.Text, the run looks successful, and the
	// loop used to publish that markup into the issue's plan block and advance
	// to loop/plan-done — a failed plan recorded as a successful one, with
	// nothing surfacing anywhere (issue #1413). Escalate immediately rather than
	// relaunching: removing NeedSupervisor re-runs the prompt, so the retry
	// still exists, it is just a deliberate human act instead of a second
	// automatic roll of the dice.
	if why := storedOutputDefect(p, res.Text); why != "" {
		r.stats.finishedFail++
		// Only the trace/log branch label is corrected here; runErrorKind stays
		// empty so this rejection is counted the same way the three sibling
		// empty-text guards above are, and does not move the run-failure-by-kind
		// metric on its own.
		runBranch = "output-rejected"
		slog.ErrorContext(ctx, "agent output rejected", "component", "loop",
			"prompt", p.Name, "issue", issue.Number, "reason", why)
		return r.fail(ctx, issue, outputRejectedNote(p, why, res.Text))
	}

	// Chat-park route: the agent emitted the configured question-route
	// token to ask the human something (issue #851). Fold the question
	// into the private chat thread, post a one-line ping so a mobile
	// notification lands, and swap the label to the parking target —
	// start() never re-picks the parked label because it is nobody's
	// InputLabel. cleanup() is deliberately NOT called so promptKey +
	// sessionKey survive for resumeParkedChats to restore the InputLabel
	// and resume the same acpx session on the next tick.
	if r.chatEnabled() && res.Route != "" && res.Route == r.Repo.Config.Chat.QuestionRoute {
		return r.parkForChat(ctx, p, issue, target, res.Text)
	}

	// CI gate: a CIGateLabel-configured prompt that succeeded without
	// emitting an explicit route is held pending CI on the PR instead of
	// transitioning to OutputLabel. An explicit route (e.g. the merge
	// prompt emitting "merged" after performing the final PR merge) is a
	// deliberate handoff and bypasses the gate — even when the route
	// target happens to be OutputLabel itself.
	if p.CIGateLabel != "" && res.Route == "" {
		return r.holdForCI(ctx, p, issue, res)
	}

	// Issue-update gate: before moving to OutputLabel, check whether the
	// user updated the issue while the agent was working. If yes, resume
	// the same acpx session with the diff so the agent can adapt before
	// the run is marked done (issue #83). Routed handoffs are deliberate
	// "I'm done, hand off to the next prompt" signals and bypass the check.
	if target == p.OutputLabel && p.MaxIssueUpdates > 0 {
		redone, err := r.maybeRedoForUpdate(ctx, p, issue)
		if err != nil {
			return err
		}
		if redone {
			return nil
		}
	}

	_ = lock.Release(r.lockPath(issue.Number))
	switch {
	case p.ReportIssue:
		// File the run's report as a fresh, chained issue instead of
		// commenting on the triggering issue. The trigger itself still
		// transitions to OutputLabel below so it can be re-armed to run
		// the check again. res.Text is non-empty (guarded above). The
		// provenance footer is loaded from the run's acpx config the same
		// way postResult does, so the report names the agent/account that
		// produced it.
		spec := reportSpecFor(p)
		footer := runFooter(reportAcpxConfig(runDir, r.Acpx))
		if err := r.fileReport(ctx, spec, issue.Number, res.Text, footer, filepath.Base(runDir)); err != nil {
			r.stats.finishedFail++
			return r.fail(ctx, issue, fmt.Sprintf("agentloop: could not file the %s report: %v", spec.logNoun, err))
		}
	case res.Text != "":
		override, err := r.postResult(ctx, p, issue, res.Text)
		if err != nil {
			return err
		}
		// A plan run whose freshly-published body still carries open
		// questions overrides today's OutputLabel choice with the
		// prompt's QuestionsLabel — makes "waiting for the reviewer to
		// answer" externally distinguishable from "ready to code"
		// (issue #899). Only applied on a successful default transition
		// so an explicit route (chat-park, escalation, handoff) still
		// wins.
		if override != "" && target == p.OutputLabel {
			target = override
		}
	}
	// Close route: the agent decided the issue is done / obsolete / a
	// duplicate. postResult posted the reason as a comment above, so the
	// closed issue records why. Strip the loop/* label (a closed issue that
	// still shows loop/triage-in-process would be misleading and could be
	// re-picked if reopened) and close. Reopening leaves it with no input
	// label, so it stays put until a human re-adds one — no re-triage loop.
	if target == RouteClose {
		fresh, err := r.freshIssue(ctx, issue)
		if err != nil {
			return err
		}
		if err := r.writeLoopLabel(ctx, p, fresh, "", noteClobbered); err != nil {
			return err
		}
		if err := r.Tracker.CloseIssue(ctx, issue.Number); err != nil {
			return err
		}
		r.cleanup(issue.Number)
		r.stats.finishedOK++
		r.refreshAndSummarize(ctx, issue.Number)
		return nil
	}

	// A ReviewsPR prompt's verdict carries bookkeeping the label move alone
	// does not: a hand-back books a cycle and stashes the findings for the
	// coding prompt (or escalates when the two agents have used up their
	// rounds), an approval clears the round. Runs after postResult so the
	// review is on the PR either way.
	if p.ReviewsPR {
		escalated, err := r.applyReviewRoute(ctx, p, issue, res.Route, target, res.Text)
		if err != nil {
			return err
		}
		if escalated {
			r.stats.finishedFail++
			return nil
		}
	}

	// The live label set, read once here. Everything below — the queued-handoff
	// decision, the escalation shape and the final write — is computed from it
	// rather than from the snapshot this tick listed, so a label added while the
	// agent was running is seen instead of being erased (issue #1492).
	fresh, err := r.freshIssue(ctx, issue)
	if err != nil {
		return err
	}

	// Queued "answer & advance" handoff (issue #775): the user added the next
	// stage's InputLabel while this run was in-process, so resolveMultiLoop
	// parked the intent instead of quarantining. Now that the run finished
	// cleanly and would otherwise land on this prompt's default success terminus
	// (OutputLabel, or QuestionsLabel for a plan still holding questions), hand
	// off directly to the queued label instead. An explicit agent route (close,
	// NeedSupervisor, chat-park) set a different target above and is left
	// untouched. applyQueuedTransition revalidates the queued label against the
	// live config and clears the meta key either way.
	//
	// The target must be settled BEFORE the baseline / handoff bookkeeping below,
	// which baselines against whichever prompt owns the state the issue lands in.
	if target == p.OutputLabel || (p.QuestionsLabel != "" && target == p.QuestionsLabel) {
		if queued := r.applyQueuedTransition(ctx, p, issue); queued != "" {
			target = queued
		} else if rescued := r.rescueLateInputLabel(ctx, p, fresh); rescued != "" {
			target = rescued
		}
	}

	// next is set only for the escalation shape, which writes a label set
	// writeLoopLabel cannot express (an *-in-process label reverted to its
	// InputLabel alongside NeedSupervisor). Every other target goes through the
	// safe move below.
	var next []string
	if target == SupervisorLabel {
		// Routing to NeedSupervisor uses the same shape as a failure:
		// revert any *-in-process label to its matching InputLabel so a
		// supervisor clearing NeedSupervisor auto-resumes the issue on
		// the next tick (issue #662). Non-in-process loop/* labels
		// (InputLabel, CIGateLabel, OutputLabel) are preserved
		// verbatim by escalationLabels — from the fresh read, so an
		// escalation does not eat a just-added label either.
		next = r.escalationLabels(fresh)
		// The agent's result text was just posted by postResult above;
		// follow it with the standard "how to restart" footer and bump
		// the session generation so a human clearing NeedSupervisor
		// gets a genuinely fresh acpx session rather than resuming the
		// (presumably broken) one that produced this route (issue #515).
		if err := r.Tracker.CreateComment(ctx, issue.Number, withRestartFooter("agentloop: routed to NeedSupervisor by the agent.")); err != nil {
			return err
		}
		if err := r.bumpSessionGen(issue.Number); err != nil {
			slog.ErrorContext(ctx, "bump session generation failed", "component", "loop", "issue", issue.Number, "err", err)
		}
	}
	// Baseline issue-comment feedback BEFORE the OutputLabel transition so
	// pollPRFeedback's very next tick does not re-feed pre-existing comments
	// (e.g. the original issue description follow-ups, or comments the
	// agent's just-completed run already incorporated via maybeRedoForUpdate)
	// as if they were new maintainer feedback. Also fires for QuestionsLabel
	// so a plan that lands in the waiting-for-answers state does not re-feed
	// stale comments on the next tick (issue #899).
	if target == p.OutputLabel || (p.QuestionsLabel != "" && target == p.QuestionsLabel) {
		r.baselineIssueFeedback(ctx, p, issue.Number)
	} else if owner := r.promptByOutputLabel(target); owner != nil && owner != p {
		// A cross-prompt handoff to another prompt's terminal state (an
		// approved review advancing the issue to the coding prompt's
		// OutputLabel). The polls that own that state are the other prompt's,
		// so baseline against it — and against the PR too, or the review this
		// run just posted there would come back on the next tick as "new
		// maintainer feedback" and relaunch the coding agent.
		r.handoffToPromptTerminal(ctx, owner, issue)
	}
	if next != nil {
		if err := r.Tracker.SetLabels(ctx, issue.Number, next); err != nil {
			return err
		}
	} else if err := r.writeLoopLabel(ctx, p, fresh, target, noteClobbered); err != nil {
		return err
	}
	r.cleanup(issue.Number)
	r.stats.finishedOK++
	r.refreshAndSummarize(ctx, issue.Number)
	return nil
}

// authHoldBackstop is the backstop duration used when parking a loop after
// a Claude auth failure. It is not the primary release signal: the eligibility
// check auto-clears the auth cooldown as soon as $HOME/.claude/.credentials.json
// reports a valid token (typically within seconds of an operator finishing the
// Web UI reconnect flow). The backstop only bounds the pause when nobody
// reconnects — the loop then re-tries, fails the same way, and re-arms the
// cooldown, so parked issues never advance without a healthy credential.
const authHoldBackstop = 30 * time.Minute

// handleAuthHold parks the loop on a Claude re-auth failure (issue #733): the
// subscription token has expired or been revoked, so every in-flight run is
// failing with a 401 at the API boundary. This is a fleet-wide, operator-fixable
// condition — treating it as a per-issue failure would burn each issue's
// restart budget and escalate multiple issues to NeedSupervisor, then require
// an operator to clear each label by hand after reconnecting.
//
// The park mirrors the Anthropic quota (rate-limit) path with two important
// differences: the cooldown is tagged with reason="auth" so the eligibility
// check auto-releases it once the credentials file reports a valid token, and
// exactly one supervisor notification is sent per auth-hold event (the
// per-issue Notifier fanout is deliberately skipped for the parked issues so
// N-in-flight-issues no longer means N notifications).
func (r *Runner) handleAuthHold(ctx context.Context, p *config.Prompt, issue forges.Issue, authMsg string) error {
	until := r.now().Add(authHoldBackstop)
	cd, err := r.readCooldown()
	if err != nil {
		return err
	}
	// Is this the same auth event we are already parked on, or a new one? The
	// credentials fingerprint answers that and the until-timestamp does not:
	// the backstop deliberately elapses and re-arms so a transient failure is
	// eventually retried, so "the hold expired and we failed again" must not
	// read as a fresh event (issue #799). Only replaced credentials start a
	// new event — for notification and for the park comment below.
	episode := r.authEpisode()
	newHold := cd.Reason != cooldownReasonAuth || authEpisodeOf(cd) != episode
	// The account-stripped failure message: quoted in the park comment below and
	// persisted on the cooldown so the Web UI banner can report the real cause
	// instead of guessing "expired / revoked / 401" (issue #1163).
	errMsg := rateLimitAccountRE.ReplaceAllString(authMsg, "")
	// The mode is captured at ARM time and persisted on the cooldown rather
	// than re-derived when the skip reason is rendered: the mode at arm time is
	// the one the operator has to act on, and it stays the honest answer even
	// if someone switched modes since (issue #1352).
	credMode := agent.ClaudeCredentialHealth(os.Getenv("HOME"), r.now()).Mode
	if err := r.setAuthCooldown(until, authHoldDetail(errMsg), credMode); err != nil {
		return err
	}
	if newHold {
		// One loud, fleet-level line the moment the hold arms — the single
		// signal an operator (or agent) tailing logs needs, instead of having
		// to infer a fleet outage from a flood of per-issue cooldown skips.
		// Independent of the Notifier below so it fires even when none is wired.
		// Carry the credential's refresh half, not just the cause string. The
		// 2026-09-28 hold logged cause="the token has no valid expiry
		// (expiresAt<=0)" and nothing else, so afterwards nobody could tell
		// whether a live refreshToken remained — i.e. whether a human was
		// genuinely required or the fleet could have healed itself. These fields
		// make the next occurrence answerable from the log alone (issue #1423).
		//
		// The remediation is mode-aware. A fleet running on a long-lived
		// setup-token cannot be fixed by `claude auth login` — that rewrites
		// .credentials.json, which the token outranks, so the operator would
		// follow the instruction, see nothing change, and still be parked. Copy
		// that names a flow the fleet is not using is the same defect #1424
		// fixed; the mode makes it avoidable.
		cred := agent.ClaudeCredentialHealth(os.Getenv("HOME"), r.now())
		slog.ErrorContext(ctx, "FLEET AUTH HOLD ARMED — pausing all dispatch until the Claude subscription is reconnected",
			"component", "loop", "loop", r.Repo.Name, "cause", errMsg,
			"claudeConnected", cred.Connected, "claudeExpired", cred.Expired,
			"claudeExpiresAtRaw", cred.ExpiresAtRaw,
			"claudeRefreshTokenPresent", cred.RefreshTokenPresent,
			"claudeRefreshTokenExpiresAtRaw", cred.RefreshTokenExpiresAtRaw,
			"claudeRefreshable", cred.Refreshable,
			"claudeCredentialMode", cred.Mode,
			"remediation", authHoldRemediation(cred.Mode))
	}
	_ = lock.Release(r.lockPath(issue.Number))
	if err := r.moveLoopLabel(ctx, p, issue, p.InputLabel); err != nil {
		return err
	}
	r.cleanupKeepingQueue(issue.Number)
	uiLink := fmt.Sprintf("%s/issues/%s/%d", uiLinkBaseURL, r.Repo.Name, issue.Number)
	// One park comment per issue per auth event: the fingerprint of the failing
	// credentials is the idempotency key, so re-entering the hold after the
	// backstop elapses stays silent and only a genuinely different credential
	// failing again earns a new comment (issue #799). The note therefore
	// mentions no retry deadline — it would be stale minutes after posting.
	st := r.store(issue.Number)
	have, _, err := st.Get(authNotifiedCredsKey)
	if err != nil {
		return err
	}
	if strings.TrimSpace(have) != episode {
		note := fmt.Sprintf(
			"agentloop: Claude subscription needs re-authentication (%s); pausing this loop until the operator reconnects "+
				"via the AgentLoop UI. See [AgentLoop UI](%s) for details.",
			errMsg, uiLink)
		if err := r.Tracker.CreateComment(ctx, issue.Number, note); err != nil {
			return err
		}
		if err := st.Set(authNotifiedCredsKey, episode); err != nil {
			return err
		}
	}
	if newHold && r.Notifier != nil {
		title := fmt.Sprintf("[%s] Claude re-auth needed", r.Repo.Name)
		body := fmt.Sprintf(
			"Claude subscription authentication is failing on repo %s. Every in-flight run is being parked until an operator reconnects via the AgentLoop UI.\n\n%s",
			r.Repo.Name, uiLink)
		if err := r.Notifier.Notify(ctx, title, body); err != nil {
			slog.ErrorContext(ctx, "auth-hold notify failed", "component", "loop", "err", err)
		}
	}
	r.stats.authHold++
	r.refreshAndSummarize(ctx, issue.Number)
	return nil
}

// holdForCI moves a successful agent run into the prompt's CIGateLabel and
// keeps just enough per-issue state (sessionKey + clone dir) for a later
// CI-fix relaunch. The lock is released and the agent's final comment posted
// the same way as the normal success path, but cleanup is deferred: the run
// is only "finished" once pollCIGateOne sees CI pass (then full cleanup
// happens) or fail past MaxCIFixes (then fail() handles cleanup).
func (r *Runner) holdForCI(ctx context.Context, p *config.Prompt, issue forges.Issue, res agent.Result) error {
	_ = lock.Release(r.lockPath(issue.Number))
	if res.Text != "" {
		if _, err := r.postResult(ctx, p, issue, res.Text); err != nil {
			return err
		}
	}
	// The CI gate is the other terminus of the finish boundary, so it gets the
	// same treatment as finishOne's: a label a human added while the run was
	// going is queued (applied once the gate clears) instead of being erased by
	// this full-label-set write (issue #1492).
	if err := r.moveLoopLabel(ctx, p, issue, p.CIGateLabel); err != nil {
		return err
	}
	// Partial cleanup: drop the per-attempt prompt + process-crash counter
	// (the next attempt is a CI fix, not a crash restart) and prune old run
	// dirs to bound disk. Keep sessionKey and the clone so relaunchForCIFix
	// can resume against the same acpx session in the same workspace.
	st := r.store(issue.Number)
	_ = st.Delete(promptKey)
	_ = st.Delete(restartsKey)
	// Clear the same-crash-signature accounting alongside restartsKey: the
	// next attempt is a CI fix, not a crash retry, so a pre-CI crash trace
	// must not deplete the same-signature streak for a future crash on a
	// fresh run.
	_ = st.Delete(crashSignatureKey)
	_ = st.Delete(sameCrashStreakKey)
	// Release the merge-fix lane: the resumed healing run has finished and
	// the issue is no longer occupying the InProcessLabel slot for it.
	_ = st.Delete(mergeFixActiveKey)
	// A fresh entry into the CI gate begins a new "no PR yet" streak, so drop
	// any stale no-PR watchdog timer and the supervisor-parked retry marker
	// left by an earlier gate sojourn — otherwise a marker set while the issue
	// was parked under SupervisorLabel in a previous episode could mis-fire an
	// immediate re-queue against this run (issue #1233). The retry BUDGET
	// (noCodePRRetriesKey) is deliberately preserved so re-queues stay bounded.
	_ = st.Delete(noCodePRSinceKey)
	_ = st.Delete(noCodePRSupervisorParkedKey)
	if err := st.PruneRuns(r.Repo.Config.RateLimitWindow+cleanupRunMargin, cleanupKeepRuns, r.now()); err != nil {
		slog.ErrorContext(ctx, "prune runs failed", "component", "loop", "issue", issue.Number, "err", err)
	}
	r.stats.ciHeld++
	r.refreshAndSummarize(ctx, issue.Number)
	return nil
}

// maybeRestart relaunches a crashed acpx process against the same session.
// It returns (true, nil) when a relaunch happened (the issue stays in
// InProcessLabel) and (false, nil) when restart is not applicable — the
// caller then escalates via fail. Conditions for a restart:
//   - the per-issue meta carries a session name (a legacy lock from before
//     this feature has none, so there is no acpx-side session to resume);
//   - the per-issue restart counter is below p.MaxRestarts;
//   - the per-issue rate-limit window still has budget;
//   - the current crash's signature does not match the previous one for the
//     maxSameCrashStreak'th time in a row (issue #515) — a deterministic
//     crash that keeps recurring would just burn the full restart budget,
//     so escalate early with a clear "same error N times" note instead.
//
// cause is the failure note built by the caller (transient API error, missing
// output, stop reason, plus a stderr tail when present). It is surfaced in
// the restart comment under a "Reason:" heading so the operator can see why
// the run did not complete instead of just "previous agent run did not
// complete" (issue #460).
func (r *Runner) maybeRestart(ctx context.Context, p *config.Prompt, issue forges.Issue, cause string) (bool, error) {
	n := issue.Number
	st := r.store(n)

	session, hasSession, err := st.Get(sessionKey)
	if err != nil {
		return false, err
	}
	if !hasSession {
		return false, nil // legacy run (no session persisted): cannot resume
	}
	if p.MaxRestarts <= 0 {
		return false, nil
	}
	count, err := readRestartCount(st)
	if err != nil {
		return false, err
	}
	if count >= p.MaxRestarts {
		return false, nil
	}
	ok, err := st.RateLimitOK(r.Repo.Config.RateLimitWindow, r.Repo.Config.RateLimitMax, r.now())
	if err != nil {
		return false, err
	}
	if !ok {
		return false, nil
	}
	// Per-issue cost cap: a resume reads an ever-larger cached context, so the
	// marginal cost of another retry grows while the odds of success do not —
	// stop and escalate once the cumulative spend has reached the cap rather
	// than burning the whole MaxRestarts budget on a stuck issue (issue #976).
	if reached, spent, err := r.costCapReached(n); err != nil {
		return false, err
	} else if reached {
		r.stats.costCapped++
		return true, r.fail(ctx, issue, r.costCapNote(spent))
	}

	// Same-signature streak check: if this crash matches the previous one,
	// further restarts are very unlikely to succeed (the agent will hit the
	// same deterministic error). Escalate with a tailored note instead of
	// silently consuming the MaxRestarts budget on an unrecoverable error
	// (issue #515). The signature is the hash of the normalised cause —
	// stderr tail dominates it so the same panic / TLS handshake error /
	// missing file lookup produces the same signature across attempts.
	sig := crashSignature(cause)
	prevSig, _, err := st.Get(crashSignatureKey)
	if err != nil {
		return false, err
	}
	streak, err := readCounter(st, sameCrashStreakKey)
	if err != nil {
		return false, err
	}
	if sig != "" && sig == prevSig {
		streak++
	} else {
		streak = 1
	}
	if sig != "" && streak >= maxSameCrashStreak {
		note := fmt.Sprintf(
			"agentloop: the agent crashed %d times in a row with the same error; "+
				"further automatic restarts would just hit the same failure, so escalating. "+
				"Investigate the cause below before clearing this label.",
			streak)
		if c := strings.TrimSpace(cause); c != "" {
			note = note + "\n\nReason:\n" + c
		}
		if runDir, ok, _ := st.LatestRunDir(); ok {
			note += runningCommandNote(runDir)
		}
		return true, r.fail(ctx, issue, note)
	}
	if err := st.Set(crashSignatureKey, sig); err != nil {
		return false, err
	}
	if err := st.Set(sameCrashStreakKey, strconv.Itoa(streak)); err != nil {
		return false, err
	}

	// Refresh the local branch before resuming so the agent picks up commits
	// that landed on the base branch while it was paused. A sync failure
	// (typically a merge conflict on the agent's branch) needs a human, so
	// escalate instead of resuming on a stale or conflicted tree.
	if err := r.syncBranch(ctx, r.cloneDir(n)); err != nil {
		return true, r.fail(ctx, issue, fmt.Sprintf(
			"agentloop: cannot resume acpx session — syncing the local branch failed: %v", err))
	}

	prevRun := latestRunName(st)
	runDir, err := st.CreateRun(r.now())
	if err != nil {
		return false, err
	}
	currRun := filepath.Base(runDir)
	resumeBody := "Your previous run did not complete (it was interrupted or hit a transient error). " +
		"Continue from where you left off — any prior context is still loaded in this session."
	promptPath, err := writeRunPrompt(runDir, resumeBody, issue, r.Repo.Config.AllowedAuthors())
	if err != nil {
		return false, err
	}

	info, err := r.dispatch(ctx, issueToAgent(issue), agent.StartSpec{
		Bin:         r.Bin,
		Config:      r.acpxFor(ctx, p, issue),
		CloneDir:    r.cloneDir(n),
		Session:     session,
		PromptPath:  promptPath,
		OutputPath:  filepath.Join(runDir, agent.OutputFile),
		StderrPath:  filepath.Join(runDir, agent.StderrFile),
		TimeoutSecs: promptTimeoutSecs(p),
	})
	if err != nil {
		return false, err
	}
	if err := lock.Write(r.lockPath(n), info); err != nil {
		return false, err
	}
	next := count + 1
	if err := st.Set(restartsKey, strconv.Itoa(next)); err != nil {
		return false, err
	}
	note := fmt.Sprintf(
		"agentloop: previous agent run did not complete; resuming acpx session (restart %d/%d).",
		next, p.MaxRestarts)
	if c := strings.TrimSpace(cause); c != "" {
		note = note + "\n\nReason:\n" + c
	}
	note = r.appendRunLinks(note, prevRun, currRun, n)
	if err := r.postRunStatus(n, runStatusSigRestart, note); err != nil {
		return false, err
	}
	r.refreshAndSummarize(ctx, n)
	return true, r.watchStartup(ctx, p, issue, info)
}

// maybeRedoForUpdate compares the issue's current state against the
// snapshot captured at agent start. If the issue changed (title, body, or
// an allowlisted user's comment was added/edited/removed), it resumes the
// acpx session with a follow-up prompt that contains the diff. Returns
// (true, nil) when a resume was dispatched (the issue stays in
// InProcessLabel) and (false, nil) when no resume is applicable — no
// change observed, no snapshot persisted (legacy run), no session
// recorded, budget exhausted or the per-issue rate-limit is. The caller
// then falls through to the normal OutputLabel transition.
func (r *Runner) maybeRedoForUpdate(ctx context.Context, p *config.Prompt, issue forges.Issue) (bool, error) {
	n := issue.Number
	st := r.store(n)

	prev, ok, err := readSnapshot(r.metaDir(n))
	if err != nil {
		slog.ErrorContext(ctx, "read snapshot failed", "component", "loop", "issue", n, "err", err)
		return false, nil
	}
	if !ok {
		return false, nil // legacy run: no snapshot to diff against
	}

	curr, err := captureSnapshot(ctx, r.Tracker, issue, r.Repo.Config.AllowedAuthors())
	if err != nil {
		return false, fmt.Errorf("capture snapshot for diff: %w", err)
	}

	diff := diffSnapshot(prev, curr)
	if diff == "" {
		return false, nil // no observable change
	}

	session, hasSession, err := st.Get(sessionKey)
	if err != nil {
		return false, err
	}
	if !hasSession {
		return false, nil // no acpx session to resume against
	}
	count, err := readIssueUpdateCount(st)
	if err != nil {
		return false, err
	}
	if count >= p.MaxIssueUpdates {
		return false, nil // budget exhausted: fall through to OutputLabel
	}
	// Read the pre-resume process-crash counter so the resume comment can
	// mention that the budget is being refreshed by this feedback (issue
	// #479). The reset itself happens after the dispatch succeeds.
	priorRestarts, err := readRestartCount(st)
	if err != nil {
		return false, err
	}
	ok, err = st.RateLimitOK(r.Repo.Config.RateLimitWindow, r.Repo.Config.RateLimitMax, r.now())
	if err != nil {
		return false, err
	}
	if !ok {
		return false, nil
	}

	// Refresh the local branch before resuming so the agent picks up
	// commits that landed on the base branch while it was working. A
	// sync failure (typically a merge conflict on the agent's branch)
	// needs a human, so escalate instead of resuming on a stale tree.
	if err := r.syncBranch(ctx, r.cloneDir(n)); err != nil {
		return true, r.fail(ctx, issue, fmt.Sprintf(
			"agentloop: cannot resume acpx session to react to a user issue update — syncing the local branch failed: %v", err))
	}

	prevRun := latestRunName(st)
	runDir, err := st.CreateRun(r.now())
	if err != nil {
		return false, err
	}
	currRun := filepath.Base(runDir)
	body := "The issue was updated by an allowlisted user while you were working on it. " +
		"Before this run is marked done, review the diff below and decide whether your previous answer " +
		"(or the changes you have already made) needs to be adjusted. If yes, adapt and emit a new " +
		"final message; if not, re-emit your previous final answer as-is so the run can finish.\n\n" +
		"Diff between the issue state when you started and now:\n\n" + diff
	promptPath, err := writeRunPrompt(runDir, body, issue, r.Repo.Config.AllowedAuthors())
	if err != nil {
		return false, err
	}

	info, err := r.dispatch(ctx, issueToAgent(issue), agent.StartSpec{
		Bin:         r.Bin,
		Config:      r.acpxFor(ctx, p, issue),
		CloneDir:    r.cloneDir(n),
		Session:     session,
		PromptPath:  promptPath,
		OutputPath:  filepath.Join(runDir, agent.OutputFile),
		StderrPath:  filepath.Join(runDir, agent.StderrFile),
		TimeoutSecs: promptTimeoutSecs(p),
	})
	if err != nil {
		return false, err
	}
	if err := lock.Write(r.lockPath(n), info); err != nil {
		return false, err
	}
	next := count + 1
	if err := st.Set(issueUpdateAttemptsKey, strconv.Itoa(next)); err != nil {
		return false, err
	}
	// Reset the process-crash budget: the user's feedback supersedes the
	// previous run's context, so prior crashes (against an obsolete prompt)
	// must not deplete the restart budget of this fresh attempt (issue
	// #479). Clear the same-signature streak tracker alongside it for the
	// same reason — a recurring crash on the old prompt tells us nothing
	// about the new one.
	_ = st.Delete(restartsKey)
	_ = st.Delete(crashSignatureKey)
	_ = st.Delete(sameCrashStreakKey)
	// Re-baseline the snapshot so a second update during this resumed
	// run diffs against the post-update state, not the original.
	if err := writeSnapshot(r.metaDir(n), curr); err != nil {
		slog.ErrorContext(ctx, "rewrite snapshot failed", "component", "loop", "issue", n, "err", err)
	}
	r.stats.issueUpdated++
	note := fmt.Sprintf(
		"agentloop: the issue was updated while the agent was working; resuming acpx session to adapt (attempt %d/%d).",
		next, p.MaxIssueUpdates)
	if priorRestarts > 0 {
		note = note + fmt.Sprintf(
			" The process-crash restart budget has been reset (was %d/%d) because your feedback supersedes the previous run.",
			priorRestarts, p.MaxRestarts)
	}
	note = r.appendRunLinks(note, prevRun, currRun, n)
	if err := r.postRunStatus(n, runStatusSigIssueUpdate, note); err != nil {
		return false, err
	}
	r.refreshAndSummarize(ctx, n)
	return true, r.watchStartup(ctx, p, issue, info)
}

// readIssueUpdateCount returns the persisted issue-update attempts
// counter, defaulting to 0 when the key is missing or unparseable.
// Independent of restartsKey and ciFixAttemptsKey: the three budgets
// count different failure modes (process crash, CI failure, user
// update) and must not deplete each other.
func readIssueUpdateCount(st *meta.Store) (int, error) {
	return readCounter(st, issueUpdateAttemptsKey)
}

// readRestartCount returns the persisted restarts counter, defaulting to 0
// when the key is missing or unparseable.
func readRestartCount(st *meta.Store) (int, error) {
	return readCounter(st, restartsKey)
}

// readCIFixCount returns the persisted CI-fix attempt counter, defaulting to
// 0 when the key is missing or unparseable. Independent of restartsKey: the
// two budgets count different failure modes (process crash vs CI failure)
// and must not deplete each other.
func readCIFixCount(st *meta.Store) (int, error) {
	return readCounter(st, ciFixAttemptsKey)
}

func readCounter(st *meta.Store, key string) (int, error) {
	v, ok, err := st.Get(key)
	if err != nil {
		return 0, err
	}
	if !ok || v == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil {
		return 0, nil // treat a corrupt counter as zero; cleanup will rewrite it
	}
	return n, nil
}

// readCostSpent returns the per-issue cumulative estimated spend (USD) recorded
// in costSpentKey, defaulting to 0 when the key is missing or unparseable — a
// corrupt value must not wedge an issue, and the next recordRunCost rewrites it.
func readCostSpent(st *meta.Store) (float64, error) {
	v, ok, err := st.Get(costSpentKey)
	if err != nil {
		return 0, err
	}
	if !ok || v == "" {
		return 0, nil
	}
	f, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
	if err != nil {
		return 0, nil
	}
	return f, nil
}

// recordRunCost folds one finished run's estimated dollar cost into the
// per-issue cumulative total the cost cap enforces against (costSpentKey,
// issue #976). Called once per finished run from finishOne — the single point
// every readable agent result flows through — so success, failure, timeout and
// route paths all contribute exactly once. A zero-cost run (infra failure,
// pure rate-limit, a result with no tokens) is a no-op. Errors are logged, not
// returned: a bookkeeping-write failure must not flip the run's outcome, and
// under-counting cost only ever delays the cap, never fabricates an escalation.
func (r *Runner) recordRunCost(n int, res agent.Result) {
	c := agent.EstimateCostUSD(res)
	if c <= 0 {
		return
	}
	st := r.store(n)
	prev, err := readCostSpent(st)
	if err != nil {
		slog.Error("read cost-spent failed", "component", "loop", "issue", n, "err", err)
		return
	}
	if err := st.Set(costSpentKey, strconv.FormatFloat(prev+c, 'f', -1, 64)); err != nil {
		slog.Error("record run cost failed", "component", "loop", "issue", n, "err", err)
	}
}

// costCapReached reports whether the issue's cumulative estimated spend has
// reached the configured MaxIssueCostUSD cap. It always returns the running
// total (spent) so callers can quote it in the escalation note. The bool is
// false whenever the cap is disabled (MaxIssueCostUSD <= 0), so callers can
// gate on it unconditionally.
func (r *Runner) costCapReached(n int) (reached bool, spent float64, err error) {
	spent, err = readCostSpent(r.store(n))
	if err != nil {
		return false, 0, err
	}
	limit := r.Repo.Config.MaxIssueCostUSD
	if limit <= 0 {
		return false, spent, nil
	}
	return spent >= limit, spent, nil
}

// costCapNote is the escalation comment posted when an issue hits its per-issue
// cost cap. It quotes the running total and the cap so the human deciding
// whether to continue can see how much has already been spent.
func (r *Runner) costCapNote(spent float64) string {
	return fmt.Sprintf(
		"agentloop: this issue has spent an estimated $%.2f across its runs, reaching the "+
			"per-issue budget cap of $%.2f (`maxIssueCostUSD`). Automatic runs are paused so a "+
			"human can decide whether the remaining work is worth the spend — a stuck issue can "+
			"otherwise keep retrying at growing marginal cost. Investigate before clearing this "+
			"label; clearing `NeedSupervisor` resets the per-issue budget and dispatches a fresh run.",
		spent, r.Repo.Config.MaxIssueCostUSD)
}

// retryOrFail relaunches a transient run failure against the same acpx session
// (a crashed/truncated stream, a result-less stream, a missing output.json, or
// a transient API error such as a stream idle timeout) and escalates to
// NeedSupervisor only when a retry cannot happen. base describes the failure
// itself; retryDeclinedNote appends the reason the retry was declined.
//
// Retry is declined — and the issue escalated — when the loop is in Anthropic
// cooldown (in that case it just waits for the next tick), no acpx session was
// recorded (a legacy run), the restart budget is exhausted, restart is disabled
// for the prompt, or the per-issue start rate-limit window is full.
func (r *Runner) retryOrFail(ctx context.Context, p *config.Prompt, issue forges.Issue, base string) error {
	until, err := r.getCooldown()
	if err != nil {
		return err
	}
	if r.now().Before(until) {
		r.refreshAndSummarize(ctx, issue.Number)
		return nil // wait, in cooldown
	}
	if held, err := r.probeGate(); err != nil {
		return err
	} else if held {
		r.refreshAndSummarize(ctx, issue.Number)
		return nil // wait, parked on a failing capability probe (issue #1481)
	}
	restarted, err := r.maybeRestart(ctx, p, issue, base)
	if err != nil {
		return err
	}
	if restarted {
		return nil
	}
	r.stats.finishedFail++
	// Append runningCommandNote to the escalation only — it must NOT feed
	// into the crash signature (base) because runningCommandNote carries
	// per-run state (the run id in the daemon-log hint, e.g.) that would
	// prevent same-signature streak detection. See issue #652.
	note := r.retryDeclinedNote(issue.Number, p, base)
	if runDir, ok, _ := r.store(issue.Number).LatestRunDir(); ok {
		note += runningCommandNote(runDir)
		note += assistantMessagesNote(runDir)
	}
	// fail() appends the "View detailed output in AgentLoop UI" deep-link
	// itself — the per-run Web UI page is where the newly-captured worker
	// Pod log and Events live (issues #671, #703).
	return r.fail(ctx, issue, note)
}

// classifyRunFailure asks the dispatcher how the failed run on issue.Number
// died. It returns the raw signal: kind="infra" for a worker that never
// reached the agent (issue #216), kind="timeout" for a worker that ran but
// was killed mid-flight by the Job's activeDeadlineSeconds (issue #298), and
// kind="" when the dispatcher has no signal — the caller then treats the
// failure as agent-side. A classifier error is returned so the caller can
// log it and fall through to the existing agent-retry path.
//
// The lock.Info that the classifier consulted is returned alongside so the
// caller can hand it to Dispatcher.Diagnostics before the lock is released
// (issue #671). A zero-value Info is returned when the lockfile is missing —
// the caller must treat it as "diagnostics unavailable".
func (r *Runner) classifyRunFailure(ctx context.Context, issue forges.Issue) (agent.StartFailure, string, lock.Info, error) {
	info, ok, err := lock.Read(r.lockPath(issue.Number))
	if err != nil || !ok {
		return agent.StartFailure{}, "", lock.Info{}, err
	}
	sf, ok, err := r.dispatcher().Classify(ctx, info)
	if err != nil {
		return agent.StartFailure{}, "", info, err
	}
	if !ok {
		return sf, "", info, nil
	}
	switch {
	case sf.Timeout:
		return sf, "timeout", info, nil
	case sf.Reason == reasonOOMKilled:
		// An OOM kill surfaces as an AgentStarted=true terminated container
		// (exit 137), so it must be recognised before the !AgentStarted infra
		// branch and never fall through to the agent-restart budget: the same
		// inputs will just OOM again at the same memory limit (issue #1175).
		return sf, "oom", info, nil
	case !sf.AgentStarted:
		return sf, "infra", info, nil
	default:
		return agent.StartFailure{}, "", info, nil
	}
}

// handleInfraFailure routes one infrastructure-side run failure: bump the
// per-issue infra counter, schedule an exponential backoff, and either move
// the issue back to InputLabel for re-dispatch on a later tick, or — when the
// infra-retry budget is exhausted — escalate to NeedSupervisor with a clear
// "infra failure" diagnostic note (issue #216). The agent-restart counter is
// NOT touched; an infra failure must not deplete the agent's retry budget.
func (r *Runner) handleInfraFailure(ctx context.Context, p *config.Prompt, issue forges.Issue, sf agent.StartFailure, info lock.Info, runDir string) error {
	n := issue.Number
	st := r.store(n)
	// An unschedulable Pod is the cluster saying "full", not the issue being
	// broken: every node is busy running other agents. Spending an infra retry
	// on it — and, five rounds later, escalating to NeedSupervisor — quarantines
	// work that has nothing wrong with it, so capacity gets its own lane that
	// consumes no budget and never escalates (issue #1086).
	if sf.Reason == reasonUnschedulable {
		return r.handleCapacityWait(ctx, p, issue, sf, runDir)
	}
	count, _ := readCounter(st, infraRetriesKey)

	// Release the lock unconditionally: the worker Pod is gone (or never ran),
	// so the held lock would otherwise wedge eligibility on this issue.
	_ = lock.Release(r.lockPath(n))

	if p.MaxInfraRetries <= 0 || count >= p.MaxInfraRetries {
		writeRunStats(runDir, agent.Result{}, false, false, false, r.now())
		writeStartFailure(runDir, sf, "infra", r.now())
		r.stats.infraEscalated++
		note := fmt.Sprintf(
			"agentloop: %s (%s): %s\n\n"+
				"This is an infrastructure failure (the agent never ran). The infra retry "+
				"budget is exhausted (%d/%d) so the issue is being escalated.",
			infraNoteSubject(sf), sf.Reason, sf.Message, count, p.MaxInfraRetries)
		// fail() appends the per-run Web UI deep-link itself (issue #703).
		return r.fail(ctx, issue, note)
	}

	next := count + 1
	writeRunStats(runDir, agent.Result{}, false, false, false, r.now())
	writeStartFailure(runDir, sf, "infra", r.now())
	delay := infraBackoff(next)
	resumeAt := r.now().Add(delay)
	if err := st.Set(infraRetriesKey, strconv.Itoa(next)); err != nil {
		return err
	}
	if err := st.Set(infraNextAttemptKey, resumeAt.UTC().Format(time.RFC3339)); err != nil {
		return err
	}
	// The agent never ran, so any session/prompt bookkeeping from this attempt
	// is now stale — clear it so the next tick re-dispatches fresh. The
	// per-issue clone is left in place: ensureClone is idempotent and we'd
	// re-create it on the next start anyway. The agent restart counter is NOT
	// reset — its budget belongs to agent-side failures only.
	_ = st.Delete(promptKey)
	_ = st.Delete(sessionKey)

	if err := r.moveLoopLabel(ctx, p, issue, p.InputLabel); err != nil {
		return err
	}
	note := fmt.Sprintf(
		"agentloop: %s (%s): %s\n\n"+
			"This is an infrastructure failure (the agent never ran). "+
			"Retrying after %s (attempt %d/%d).",
		infraNoteSubject(sf), sf.Reason, sf.Message, delay, next, p.MaxInfraRetries)
	note = r.appendRunLinks(note, "", filepath.Base(runDir), n)
	if err := r.postRunStatus(n, runStatusSigInfra, note); err != nil {
		return err
	}
	r.stats.infraRetried++
	r.refreshAndSummarize(ctx, n)
	return nil
}

// handleOOM routes one out-of-memory run failure (the worker container was
// OOM-killed by the kernel — exit 137, reason OOMKilled): bump the per-issue
// OOM counter, schedule a backoff, and either move the issue back to InputLabel
// for one bounded re-dispatch or — when the OOM-retry budget is exhausted —
// escalate to NeedSupervisor with a clear "raise the worker memory limit or
// reduce the task" note. The agent-restart counter is NOT touched: an OOM is
// not an agent crash, and the same inputs will just OOM again at the same
// memory limit, so looping on the restart budget only burns scheduling slots
// (issue #1175). Modelled on handleInfraFailure.
func (r *Runner) handleOOM(ctx context.Context, p *config.Prompt, issue forges.Issue, sf agent.StartFailure, info lock.Info, runDir string) error {
	n := issue.Number
	st := r.store(n)
	count, _ := readCounter(st, oomRetriesKey)

	// Release the lock unconditionally: the worker Pod is gone, so the held
	// lock would otherwise wedge eligibility on this issue.
	_ = lock.Release(r.lockPath(n))

	// The worker logs its peak RSS to worker-pod.log on exit (issue #1175), so
	// the escalation points a human straight at the number that explains the
	// kill rather than leaving them to guess from cAdvisor's undersampled peaks.
	const oomPeakHint = "The worker logged its peak RSS to worker-pod.log on this run's page."

	if p.MaxOOMRetries <= 0 || count >= p.MaxOOMRetries {
		writeRunStats(runDir, agent.Result{}, false, false, false, r.now())
		writeStartFailure(runDir, sf, "oom", r.now())
		r.stats.oomEscalated++
		note := fmt.Sprintf(
			"agentloop: the worker was killed by the kernel out-of-memory killer "+
				"(exit 137, %s). The OOM-retry budget is exhausted (%d/%d), so the "+
				"issue is being escalated.\n\n"+
				"The same inputs will OOM again at this memory limit — raise the "+
				"worker memory limit or reduce the task before clearing the "+
				"supervisor label. %s",
			sf.Reason, count, p.MaxOOMRetries, oomPeakHint)
		// fail() appends the per-run Web UI deep-link itself (issue #703).
		return r.fail(ctx, issue, note)
	}

	next := count + 1
	writeRunStats(runDir, agent.Result{}, false, false, false, r.now())
	writeStartFailure(runDir, sf, "oom", r.now())
	delay := infraBackoff(next)
	resumeAt := r.now().Add(delay)
	if err := st.Set(oomRetriesKey, strconv.Itoa(next)); err != nil {
		return err
	}
	// Reuse the infra next-attempt gate (start() already honours it) so the
	// re-dispatch waits out the backoff instead of firing again next tick.
	if err := st.Set(infraNextAttemptKey, resumeAt.UTC().Format(time.RFC3339)); err != nil {
		return err
	}
	// Re-dispatch fresh: an OOM likely grew out of the accumulated session, so
	// clear the session/prompt bookkeeping and let the next tick start clean
	// rather than resuming the same context that blew the limit. The agent
	// restart counter is NOT reset — its budget belongs to agent crashes only.
	_ = st.Delete(promptKey)
	_ = st.Delete(sessionKey)

	if err := r.moveLoopLabel(ctx, p, issue, p.InputLabel); err != nil {
		return err
	}
	note := fmt.Sprintf(
		"agentloop: the worker was killed by the kernel out-of-memory killer "+
			"(exit 137, %s). Retrying once at the same memory limit after %s "+
			"(attempt %d/%d) in case it was a transient spike; if it OOMs again "+
			"the issue will escalate to raise the limit or reduce the task. %s",
		sf.Reason, delay, next, p.MaxOOMRetries, oomPeakHint)
	note = r.appendRunLinks(note, "", filepath.Base(runDir), n)
	if err := r.postRunStatus(n, runStatusSigOOM, note); err != nil {
		return err
	}
	r.stats.oomRetried++
	r.refreshAndSummarize(ctx, n)
	return nil
}

// handleTimeout routes one mid-flight Job timeout (the worker container ran
// but was killed by activeDeadlineSeconds): bump the per-issue timeout
// counter and either resume the same acpx session with a follow-up "your run
// was cut short" prompt, or — when MaxTimeouts is exhausted — escalate to
// NeedSupervisor with a clear "repeatedly timed out" diagnostic note. The
// agent restart counter is NOT touched; a mid-flight timeout is not an agent
// crash and must not deplete that budget (issue #298).
//
// runDir names the directory that holds the killed run's output.json /
// stderr so the resume comment can quote a stderr tail to the operator. res
// carries any partial tokens the killed run accumulated before SIGTERM so
// the per-run stats row reflects what the agent did manage to do (issue
// #496); pass agent.Result{} when no stream output was produced.
func (r *Runner) handleTimeout(ctx context.Context, p *config.Prompt, issue forges.Issue, sf agent.StartFailure, deadInfo lock.Info, runDir string, res agent.Result) error {
	n := issue.Number
	st := r.store(n)
	count, _ := readCounter(st, timeoutsKey)

	// Persist the mid-flight timeout diagnosis to the run dir so the per-run
	// Web UI page can render a "Failure reason" card without a Kubernetes
	// round-trip (issue #602). All paths below finish the timed-out run; the
	// resume-successful path additionally creates a fresh run under newRunDir.
	writeStartFailure(runDir, sf, "timeout", r.now())

	// Per-issue cost cap: escalate instead of resuming once the cumulative
	// spend (this run's cost was folded in by finishOne before it routed here)
	// has reached the cap (issue #976). Finish the timed-out run's stats first
	// so the per-run sidecar still records the timeout outcome.
	if reached, spent, err := r.costCapReached(n); err != nil {
		return err
	} else if reached {
		writeRunStats(runDir, res, false, false, true, r.now())
		r.stats.costCapped++
		return r.fail(ctx, issue, r.costCapNote(spent))
	}

	// Budget exhausted (or disabled): escalate with the timeout reason
	// rather than a misleading "agent failed".
	if p.MaxTimeouts <= 0 || count >= p.MaxTimeouts {
		writeRunStats(runDir, res, false, false, true, r.now())
		r.stats.timedOut++
		note := fmt.Sprintf(
			"agentloop: worker exceeded the Job's runtime budget (%s) and was terminated mid-run (%s). "+
				"The agent has repeatedly timed out (%d/%d); escalating.",
			p.Timeout, sf.Reason, count, p.MaxTimeouts)
		note += runningCommandNote(runDir)
		note += stderrTail(runDir)
		note += assistantMessagesNote(runDir)
		// fail() appends the per-run Web UI deep-link itself (issue #703).
		return r.fail(ctx, issue, note)
	}

	// Resume the same acpx session. The worker Pod and lock are gone (the
	// Job was deleted by activeDeadlineSeconds); maybeRestart's checks
	// (session recorded, per-issue rate-limit budget) gate the resume.
	session, hasSession, err := st.Get(sessionKey)
	if err != nil {
		return err
	}
	if !hasSession {
		// Legacy run (or the session bookkeeping was cleared by a prior
		// path): there is no acpx session to resume, so escalate.
		writeRunStats(runDir, res, false, false, true, r.now())
		r.stats.timedOut++
		return r.fail(ctx, issue, fmt.Sprintf(
			"agentloop: worker exceeded the Job's runtime budget (%s) and was terminated mid-run (%s); "+
				"no acpx session is recorded to resume, so escalating.",
			p.Timeout, sf.Reason))
	}
	ok, err := st.RateLimitOK(r.Repo.Config.RateLimitWindow, r.Repo.Config.RateLimitMax, r.now())
	if err != nil {
		return err
	}
	if !ok {
		writeRunStats(runDir, res, false, false, true, r.now())
		r.stats.timedOut++
		return r.fail(ctx, issue, fmt.Sprintf(
			"agentloop: worker exceeded the Job's runtime budget (%s) and was terminated mid-run (%s); "+
				"per-issue start rate-limit exhausted, so escalating.",
			p.Timeout, sf.Reason))
	}

	// Release the stale lock from the killed worker before dispatching the
	// new one — without this Live() would still see the dead Job for a tick.
	_ = lock.Release(r.lockPath(n))

	// Refresh the local branch before resuming so the agent picks up commits
	// that landed on the base branch while it was running. A sync failure
	// (typically a merge conflict on the agent's branch) needs a human, so
	// escalate instead of resuming on a stale or conflicted tree.
	if err := r.syncBranch(ctx, r.cloneDir(n)); err != nil {
		writeRunStats(runDir, res, false, false, true, r.now())
		r.stats.timedOut++
		return r.fail(ctx, issue, fmt.Sprintf(
			"agentloop: cannot resume acpx session after a mid-flight timeout — syncing the local branch failed: %v", err))
	}

	next := count + 1
	writeRunStats(runDir, res, false, false, true, r.now())

	newRunDir, err := st.CreateRun(r.now())
	if err != nil {
		return err
	}
	resumeBody := fmt.Sprintf(
		"Your previous run was cut short by the worker timeout (%s) before it finished. "+
			"Your prior context is still loaded in this session — continue from where you "+
			"left off and finish the task.", p.Timeout)
	promptPath, err := writeRunPrompt(newRunDir, resumeBody, issue, r.Repo.Config.AllowedAuthors())
	if err != nil {
		return err
	}

	info, err := r.dispatch(ctx, issueToAgent(issue), agent.StartSpec{
		Bin:         r.Bin,
		Config:      r.acpxFor(ctx, p, issue),
		CloneDir:    r.cloneDir(n),
		Session:     session,
		PromptPath:  promptPath,
		OutputPath:  filepath.Join(newRunDir, agent.OutputFile),
		StderrPath:  filepath.Join(newRunDir, agent.StderrFile),
		TimeoutSecs: promptTimeoutSecs(p),
	})
	if err != nil {
		return err
	}
	if err := lock.Write(r.lockPath(n), info); err != nil {
		return err
	}
	if err := st.Set(timeoutsKey, strconv.Itoa(next)); err != nil {
		return err
	}
	r.stats.timedOut++
	note := fmt.Sprintf(
		"agentloop: worker exceeded the Job's runtime budget (%s) and was terminated mid-run (%s); "+
			"resuming the same acpx session (timeout %d/%d).",
		p.Timeout, sf.Reason, next, p.MaxTimeouts)
	// The timed-out run is runDir (the parameter); newRunDir is the fresh run.
	note = r.appendRunLinks(note, filepath.Base(runDir), filepath.Base(newRunDir), n)
	if err := r.postRunStatus(n, runStatusSigTimeout, note); err != nil {
		return err
	}
	r.refreshAndSummarize(ctx, n)
	return r.watchStartup(ctx, p, issue, info)
}

// reasonUnschedulable is the StartFailure.Reason the k8s dispatcher reports for
// a Pod the scheduler could not place (PodScheduled=False). It mirrors the
// upstream condition reason verbatim.
const reasonUnschedulable = "Unschedulable"

// reasonOOMKilled is the StartFailure.Reason the k8s dispatcher reports for a
// worker container the kernel OOM-killed (Terminated.Reason, exit 137). It
// mirrors the upstream container-status reason verbatim (issue #1175).
const reasonOOMKilled = "OOMKilled"

// capacityBackoff is how long an issue waits before the loop runner tries to
// dispatch it again after finding the cluster full. Long enough that a queued
// issue is not re-dispatching every tick, short enough that a slot freed by a
// finishing agent is picked up promptly.
const capacityBackoff = 5 * time.Minute

// handleCapacityWait routes a run whose worker Pod could not be scheduled:
// release the lock, put the issue back in the input queue behind a short
// backoff, and leave every retry budget untouched. This is deliberately NOT a
// failure path — there is no counter to exhaust and no escalation, because the
// issue is only waiting for another agent to finish (issue #1086).
//
// The run directory still gets its stats + start-failure sidecars so the
// per-run Web UI page explains why the run produced nothing, and the issue
// gets exactly one comment per waiting spell (see capacityWaitNotedKey).
func (r *Runner) handleCapacityWait(ctx context.Context, p *config.Prompt, issue forges.Issue, sf agent.StartFailure, runDir string) error {
	n := issue.Number
	st := r.store(n)

	// Release the lock: the Pod never ran, so a held lock would only wedge
	// eligibility on an issue we are about to re-queue.
	_ = lock.Release(r.lockPath(n))

	writeRunStats(runDir, agent.Result{}, false, false, false, r.now())
	writeStartFailure(runDir, sf, "capacity", r.now())

	resumeAt := r.now().Add(capacityBackoff)
	if err := st.Set(infraNextAttemptKey, resumeAt.UTC().Format(time.RFC3339)); err != nil {
		return err
	}
	// The agent never ran, so this attempt's session/prompt bookkeeping is
	// stale — clear it so the next dispatch starts fresh.
	_ = st.Delete(promptKey)
	_ = st.Delete(sessionKey)

	if err := r.moveLoopLabel(ctx, p, issue, p.InputLabel); err != nil {
		return err
	}
	r.stats.capacityWaited++
	slog.InfoContext(ctx, "worker queued for cluster capacity", "component", "loop",
		"loop", r.Repo.Name, "issue", n, "reason", sf.Reason, "retry_after", capacityBackoff)

	if _, noted, _ := st.Get(capacityWaitNotedKey); !noted {
		note := fmt.Sprintf(
			"agentloop: the cluster had no room to schedule this issue's worker Pod (%s): %s\n\n"+
				"This is capacity backpressure, not a failure: the issue goes back to `%s` and is "+
				"re-dispatched once another agent finishes. No retry budget is consumed and it will "+
				"not be escalated to %s. Retrying in %s.",
			sf.Reason, sf.Message, p.InputLabel, SupervisorLabel, capacityBackoff)
		note = r.appendRunLinks(note, "", filepath.Base(runDir), n)
		if err := r.postRunStatus(n, runStatusSigCapacity, note); err != nil {
			return err
		}
		if err := st.Set(capacityWaitNotedKey, r.now().UTC().Format(time.RFC3339)); err != nil {
			return err
		}
	}
	r.refreshAndSummarize(ctx, n)
	return nil
}

// infraBackoff returns the delay before the n-th infra retry attempt:
// exponential with a 30s base, capped at 30 minutes. The cap keeps a
// chronically flaky cluster from sitting on an issue indefinitely while
// still spacing retries far enough apart that a transient ImagePullBackOff
// has time to resolve.
func infraBackoff(attempt int) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	base := 30 * time.Second
	maxDelay := 30 * time.Minute
	// attempt-1 because the first retry should wait the base interval.
	shift := uint(attempt - 1)
	if shift > 30 { // guard against overflow on absurd attempt counts
		return maxDelay
	}
	d := base << shift
	if d <= 0 || d > maxDelay {
		return maxDelay
	}
	return d
}

// retryDeclinedNote appends to base the reason maybeRestart declined to relaunch
// the run. It examines the same per-issue state maybeRestart consulted, so the
// note names the actual reason (legacy run with no session, restart disabled,
// restart cap reached, or the per-issue start rate-limit is exhausted). When
// none of those gates fired, base is returned unchanged.
func (r *Runner) retryDeclinedNote(n int, p *config.Prompt, base string) string {
	st := r.store(n)
	if _, ok, _ := st.Get(sessionKey); !ok {
		return base + "\n\nThis legacy run has no acpx session to resume, so it was not retried automatically."
	}
	if p.MaxRestarts <= 0 {
		return base + "\n\nAutomatic restart is disabled for this prompt (maxRestarts = 0)."
	}
	count, _ := readRestartCount(st)
	if count >= p.MaxRestarts {
		return base + fmt.Sprintf("\n\nAutomatic restart cap reached (%d/%d).", count, p.MaxRestarts)
	}
	if ok, _ := st.RateLimitOK(r.Repo.Config.RateLimitWindow, r.Repo.Config.RateLimitMax, r.now()); !ok {
		return base + "\n\nThe per-issue start rate-limit is exhausted, so it was not retried."
	}
	return base
}

// routeTarget picks the next label after a successful run. Empty route ->
// OutputLabel. A non-empty route must match a key in p.Routes; an unknown route
// is a configuration mismatch (the agent emitted a token the prompt does not
// declare) and is surfaced as an error so the caller routes to NeedSupervisor.
// The error names the declared routes, so the fix is a lookup, not a guess.
// Callers pass the route through normalizeRoute first.
func routeTarget(p *config.Prompt, route string) (string, error) {
	if route == "" {
		return p.OutputLabel, nil
	}
	if target, ok := p.Routes[route]; ok {
		return target, nil
	}
	if len(p.Routes) == 0 {
		return "", fmt.Errorf("agent emitted unknown loop-route %q (prompt %s declares no routes; omit the marker for the default)", route, p.Name)
	}
	declared := make([]string, 0, len(p.Routes))
	for k := range p.Routes {
		declared = append(declared, k)
	}
	sort.Strings(declared)
	return "", fmt.Errorf("agent emitted unknown loop-route %q (prompt %s declares: %s)", route, p.Name, strings.Join(declared, ", "))
}

// normalizeRoute turns the spelled-out forms of "no route" into the empty
// route: `none` is how a model most naturally writes the default, and
// escalating a finished run over it cost a human round-trip each time (issue
// #1483). It runs before every check on the route — routeTarget, the CI gate,
// the review verdict check all test for "" — so `none` behaves exactly like an
// absent marker everywhere. The match is exact, and a route the prompt declares
// under one of these names is left alone.
func normalizeRoute(p *config.Prompt, route string) string {
	if _, declared := p.Routes[route]; declared {
		return route
	}
	if noRouteTokens[route] {
		return ""
	}
	return route
}

// noRouteTokens are the route tokens that spell out "no route". The marker
// regexp only admits [A-Za-z0-9_-], so these are all a model can write.
var noRouteTokens = map[string]bool{"none": true, "null": true, "nothing": true, "-": true}

// openCodePRNote tells the supervisor that a coding run escalated over its
// route token has an open PR on the issue's branch, which most likely holds
// the run's work, so re-running is probably not needed (issue #1483). Only
// prompts that open PRs (a CI gate) get the note: for a review or plan prompt
// the PR on the branch is another stage's. It returns "" when there is no
// open PR; a failed lookup is logged and also returns "", since the
// escalation itself must not depend on it.
func (r *Runner) openCodePRNote(ctx context.Context, p *config.Prompt, n int) string {
	if p.CIGateLabel == "" || p.ReviewsPR {
		return ""
	}
	pr, err := r.Tracker.FindPRByBranchPrefix(ctx, fmt.Sprintf("issue-%d-", n), r.acceptPR)
	if err != nil {
		slog.ErrorContext(ctx, "look up the run's PR for an escalation note failed", "component", "loop", "issue", n, "err", err)
		return ""
	}
	if pr == nil {
		return ""
	}
	return fmt.Sprintf("\n\nPR #%d (%s) is open on this issue's branch and most likely holds this run's work. "+
		"Review it before re-running; fix the route in the prompt, then clear NeedSupervisor.", pr.Number, pr.HTMLURL)
}

// fail moves an issue to NeedSupervisor: release the lock, post note and set
// the escalated label set (see escalationLabels). A *-in-process label the
// issue was carrying is reverted to its matching InputLabel so that when a
// supervisor clears NeedSupervisor the issue is already on an actionable
// trigger and gets picked up on the next tick with no manual relabel
// (issue #662). Every other loop/* label (InputLabel, CIGateLabel,
// OutputLabel) is preserved verbatim — those are already actionable for
// their respective polls, and NeedSupervisor gates any further work while
// escalated.
//
// The note is the supervisor-facing failure reason; fail appends a fixed
// "How to restart" footer so the user sees the supported action (remove the
// NeedSupervisor label) on every escalation, regardless of the underlying
// cause (issue #515).
//
// fail also bumps the issue's session generation so the resumed run gets a
// fresh acpx session (the previous session may have been the reason for the
// escalation and would otherwise be resumed forever). cleanup then clears every
// per-run meta key so start() dispatches a genuinely fresh run. See
// bumpSessionGen in locks.go — including why acpx's "agent needs reconnect"
// banner is NOT an example of a broken session (issue #801).
func (r *Runner) fail(ctx context.Context, issue forges.Issue, note string) error {
	return r.failWithLabels(ctx, issue, note, r.escalationLabels)
}

// failWithLabels is fail with the escalated label set computed by the caller,
// so a caller can revert an extra label beyond the standard *-in-process ->
// InputLabel reversion (the no-PR watchdog reverts CIGateLabel -> InputLabel so
// clearing NeedSupervisor re-dispatches the code phase — issue #1231).
// Everything else — the restart footer, session-generation bump and cleanup —
// is identical to fail.
//
// labelsFor is applied to a live read of the issue, not to the listed snapshot,
// so an escalation does not erase a label added while the run was going
// (issue #1492). A parked "answer & advance" handoff does not survive an
// escalation (cleanup clears it), so the note names it instead of dropping it
// silently.
func (r *Runner) failWithLabels(ctx context.Context, issue forges.Issue, note string, labelsFor func(forges.Issue) []string) error {
	fresh, err := r.freshIssue(ctx, issue)
	if err != nil {
		return err
	}
	_ = lock.Release(r.lockPath(issue.Number))
	labels := labelsFor(fresh)
	queued, ok, err := r.store(issue.Number).Get(queuedNextLabelKey)
	if err != nil {
		slog.ErrorContext(ctx, "read queued transition before escalation failed", "component", "loop", "issue", issue.Number, "err", err)
	}
	if err == nil && ok && strings.TrimSpace(queued) != "" {
		note = strings.TrimSpace(note + fmt.Sprintf(
			"\n\nThe queued transition to %s was dropped by this escalation. Re-add %s once the issue is unblocked.",
			strings.TrimSpace(queued), strings.TrimSpace(queued)))
	}
	if note != "" {
		// Every escalation comment gets a link into the AgentLoop Web UI so the
		// operator can jump to the page with the detailed run output (worker-pod
		// log, transcript, stderr) instead of having to hunt for it from a bare
		// error string (issue #703). withEscalationUILink is idempotent, so
		// callers that already appended a per-run link via appendRunLinks are
		// left unchanged.
		linked := r.withEscalationUILink(note, issue.Number)
		if err := r.Tracker.CreateComment(ctx, issue.Number, withRestartFooter(linked)); err != nil {
			return err
		}
	}
	if err := r.Tracker.SetLabels(ctx, issue.Number, labels); err != nil {
		return err
	}
	if err := r.bumpSessionGen(issue.Number); err != nil {
		slog.ErrorContext(ctx, "bump session generation failed", "component", "loop", "issue", issue.Number, "err", err)
	}
	// Reset the per-issue cost accumulator at escalation so clearing
	// NeedSupervisor re-authorises a fresh budget (issue #976). Unlike the
	// per-run counters cleanup() clears on every terminal transition, the cost
	// total is meant to span the whole issue lifetime, so it is reset only here
	// — when the issue is handed to a human — and never on a success transition.
	_ = r.store(issue.Number).Delete(costSpentKey)
	// Same reasoning for the review round: a human clearing NeedSupervisor
	// must get a fresh cycle budget, not an issue that re-escalates on its
	// first review (the #1231 trap).
	clearReviewState(r.store(issue.Number))
	r.cleanup(issue.Number)
	r.refreshAndSummarize(ctx, issue.Number)
	return nil
}

// bumpSessionGen increments the issue's session generation counter so the
// next call to sessionName resolves to a brand-new acpx session name.
// Called at escalation time (fail, route-to-Supervisor) so a resume after a
// human clears NeedSupervisor does not re-attach to the possibly
// unrecoverable previous session (see sessionGenKey docs, issue #36).
func (r *Runner) bumpSessionGen(n int) error {
	st := r.store(n)
	gen, err := readCounter(st, sessionGenKey)
	if err != nil {
		return err
	}
	return st.Set(sessionGenKey, strconv.Itoa(gen+1))
}

// restartFooter is the fixed instruction line appended to every escalation
// comment so a user reading the issue knows the supported way to retry. The
// wording is stable so the same line appears on every failure mode (crash,
// hung, timeout, infra exhaustion, multi-loop quarantine, …).
const restartFooter = "_To retry: remove the `NeedSupervisor` label. " +
	"agentloop will reset its per-issue budgets and dispatch a fresh agent on the next tick._"

// withRestartFooter appends restartFooter to note. The marker line is
// idempotent: if note already ends with the footer (because a caller built
// the note from another wrapped note), no second copy is added.
func withRestartFooter(note string) string {
	trimmed := strings.TrimRight(note, "\n")
	if strings.Contains(trimmed, restartFooter) {
		return note
	}
	return trimmed + "\n\n" + restartFooter
}

// cleanup bounds disk usage after a terminal transition (success or failure):
// remove the per-issue clone and prune old run directories. Errors are logged,
// not returned — a cleanup failure must not flip a finished run's outcome. The
// per-issue lock has already been released and the agent has exited by the time
// cleanup runs, and the global lock guarantees no concurrent tick is cloning.
// cleanupKeepingQueue is cleanup for an exit that requeues the issue to its
// InputLabel (rate-limit, auth, infra/OOM/capacity backoff): the same prompt
// runs again, and that run's finish still owes a parked "answer & advance"
// handoff, so the queue and its timestamp survive the per-run cleanup.
func (r *Runner) cleanupKeepingQueue(n int) {
	st := r.store(n)
	queued, hasQueue, qErr := st.Get(queuedNextLabelKey)
	at, hasAt, aErr := st.Get(queuedNextLabelAtKey)
	r.cleanup(n)
	if qErr != nil || aErr != nil {
		slog.Error("read queued transition before cleanup failed; the queue is dropped",
			"component", "loop", "issue", n, "err", errors.Join(qErr, aErr))
		return
	}
	if !hasQueue {
		return
	}
	if !hasAt {
		at = ""
	}
	if err := restoreQueue(st, queued, at); err != nil {
		slog.Error("keep queued transition across cleanup failed; the queue is dropped",
			"component", "loop", "issue", n, "err", err)
	}
}

func (r *Runner) cleanup(n int) {
	// The lock is released; clear the per-run keys so a future run of this
	// issue starts from a clean meta state (no leftover session/restart count
	// from a previous prompt's run).
	_ = r.store(n).Delete(promptKey)
	_ = r.store(n).Delete(sessionKey)
	_ = r.store(n).Delete(restartsKey)
	_ = r.store(n).Delete(infraRetriesKey)
	_ = r.store(n).Delete(reviewStartRetriesKey)
	_ = r.store(n).Delete(infraNextAttemptKey)
	_ = r.store(n).Delete(capacityWaitNotedKey)
	_ = r.store(n).Delete(timeoutsKey)
	_ = r.store(n).Delete(oomRetriesKey)
	_ = r.store(n).Delete(ciFixAttemptsKey)
	_ = r.store(n).Delete(ciPendingSinceKey)
	_ = r.store(n).Delete(noCodePRSinceKey)
	_ = r.store(n).Delete(noCodePRRetriesKey)
	_ = r.store(n).Delete(noCodePRSupervisorParkedKey)
	_ = r.store(n).Delete(issueUpdateAttemptsKey)
	_ = r.store(n).Delete(mergeFixActiveKey)
	_ = r.store(n).Delete(unknownMergeabilityCountKey)
	_ = r.store(n).Delete(mergeBlockedSHAKey)
	_ = r.store(n).Delete(mergeHeadMovedKey)
	// A queued "answer & advance" handoff (issue #775) is consumed by
	// finishOne's success path before cleanup runs; clearing it here covers the
	// escalation/park paths (fail, watchdog, rate-limit revert) so a stale queue
	// never fires after a human clears NeedSupervisor or the run restarts.
	_ = clearQueue(r.store(n))
	_ = r.store(n).Delete(woundDownStoppedAtKey)
	_ = r.store(n).Delete(crashSignatureKey)
	_ = r.store(n).Delete(sameCrashStreakKey)
	_ = r.store(n).Delete(repoCheckReportKey)
	_ = r.store(n).Delete(repoCheckLinkedKey)
	_ = r.store(n).Delete(retroReportKey)
	_ = r.store(n).Delete(retroLinkedKey)
	// Clear the coalesced run-status ledger (#1177) so a healthy issue's body
	// drops the run-status block on the next wait-state sweep instead of
	// carrying a stale "resuming (attempt N/M)" note after the run finished.
	r.clearRunStatus(n)
	_ = deleteSnapshot(r.metaDir(n))
	if err := clone.Remove(r.cloneDir(n)); err != nil {
		slog.Error("remove clone failed", "component", "loop", "issue", n, "err", err)
	}
	if err := r.store(n).PruneRuns(r.Repo.Config.RateLimitWindow+cleanupRunMargin, cleanupKeepRuns, r.now()); err != nil {
		slog.Error("prune runs failed", "component", "loop", "issue", n, "err", err)
	}
}

// batchPrefetchPRStatus collects every issue's recorded code-PR number from
// per-issue meta (codePRNumberKey) and asks the tracker to fetch the per-PR
// status (CI verdict + mergeability + labels + …) for the whole set in a
// single forge call (issue #557). The returned map is keyed on PR number so
// the per-issue handlers — pollCIGateOne / pollAutoMergeOne /
// handleCIGateMergeability — can look up by the PR number returned from
// FindPRByBranchPrefix.
//
// An empty input, no recorded PR numbers, a batch error, or a non-GitHub
// forge backend all degrade to nil so the per-issue handlers fall through
// to the existing per-PR primitives — i.e. on the degraded path this is a
// no-op and behaviour matches today's scan exactly. The forge call is
// best-effort: a rate-limited or transient failure is logged via the
// existing rate-limit hook but does not abort the scan.
func (r *Runner) batchPrefetchPRStatus(ctx context.Context, p *config.Prompt, issues []forges.Issue) map[int]*tracker.PRStatus {
	if len(issues) == 0 {
		return nil
	}
	nums := make([]int, 0, len(issues))
	seen := make(map[int]bool, len(issues))
	for _, issue := range issues {
		v, ok, err := r.store(issue.Number).Get(codePRNumberKey)
		if err != nil || !ok {
			continue
		}
		n, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil || n <= 0 || seen[n] {
			continue
		}
		seen[n] = true
		nums = append(nums, n)
	}
	if len(nums) == 0 {
		return nil
	}
	out, err := r.Tracker.BatchPRStatus(ctx, nums)
	if err != nil {
		if limited, reset, kind := tracker.IsRateLimitDetail(err); limited {
			r.noteForgeRateLimit(p.Name, 0, "batch PR status", reset, kind)
			return nil
		}
		slog.ErrorContext(ctx, "batch PR status failed", "component", "loop", "loop", r.Repo.Name, "prompt", p.Name, "err", err)
		return nil
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// getPRDetailPrefetched returns the PRDetail for prNumber, consulting the
// per-tick BatchPRStatus prefetch first so a broad CI-gate or auto-merge
// scan does not re-issue a per-PR GetPR call when the batch has already
// captured the same data (issue #557). A missing entry (PR opened mid-tick,
// non-GitHub forge, batch error, no prefetch active) falls through to the
// live GetPR so the per-issue handlers keep working unchanged.
func (r *Runner) getPRDetailPrefetched(ctx context.Context, prNumber int) (*tracker.PRDetail, error) {
	if st, ok := r.prefetchedPRStatus[prNumber]; ok && st != nil {
		return &tracker.PRDetail{
			Number:           st.Number,
			State:            st.State,
			Mergeability:     st.Mergeability,
			MergeStateStatus: st.MergeStateStatus,
			Merged:           st.Merged,
			Head:             st.Head,
			Base:             st.Base,
			HTMLURL:          st.HTMLURL,
			Labels:           append([]string(nil), st.Labels...),
			UpdatedAt:        st.UpdatedAt,
		}, nil
	}
	return r.Tracker.GetPR(ctx, prNumber)
}

// getCIStatusPrefetched returns the combined CI verdict for the PR, using
// the per-tick prefetch when present so a broad scan does not re-issue the
// GetCIStatus REST pair (workflow runs + commit statuses) on top of the
// already-fetched GraphQL rollup (issue #557). A missing entry falls
// through to the live GetCIStatus so the per-issue handlers keep working
// unchanged.
func (r *Runner) getCIStatusPrefetched(ctx context.Context, prNumber int, branch, sha string) (string, error) {
	if st, ok := r.prefetchedPRStatus[prNumber]; ok && st != nil && st.CIStatus != "" {
		return st.CIStatus, nil
	}
	return r.Tracker.GetCIStatus(ctx, branch, sha)
}

// filterByPRHints narrows the per-prompt poll's issue list to the issues
// whose recorded code PR appears in r.PriorityPRs (issue #556). Returns the
// input slice unchanged when no PR hints are set — that is the periodic
// safety-net tick, which scans everything.
//
// The recorded mapping comes from per-issue meta (codePRNumberKey, written
// by recordCodePR each time a poll resolves an open PR for the issue); a
// missing or unparseable record drops the issue from a hinted tick because
// without a known PR number there is no way to tell whether it is the one
// the webhook is about. The next safety-net tick still picks it up.
func (r *Runner) filterByPRHints(issues []forges.Issue) []forges.Issue {
	if len(r.PriorityPRs) == 0 {
		return issues
	}
	out := make([]forges.Issue, 0, len(r.PriorityPRs))
	for _, issue := range issues {
		v, ok, err := r.store(issue.Number).Get(codePRNumberKey)
		if err != nil || !ok {
			continue
		}
		n, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil || n <= 0 {
			continue
		}
		if r.PriorityPRs[n] {
			out = append(out, issue)
		}
	}
	return out
}

// pollCIGates walks every issue in the prompt's CIGateLabel and routes it
// based on the latest CI conclusion on the open PR.
func (r *Runner) pollCIGates(ctx context.Context, p *config.Prompt) error {
	issues, err := r.Tracker.ListIssuesByLabel(ctx, p.CIGateLabel, false)
	if err != nil {
		if limited, reset, kind := tracker.IsRateLimitDetail(err); limited {
			r.noteForgeRateLimit(p.Name, 0, "list issues", reset, kind)
			return nil
		}
		return err
	}
	issues = r.filterByPRHints(issues)
	// Prefetch (CI verdict + mergeability + labels + head/base/sha + …) for
	// every PR these issues currently point at in one GraphQL call instead
	// of fanning out into a GetPR + GetCIStatus REST pair per issue (issue
	// #557). The per-issue handlers consult the stash; a missing entry
	// (PR opened mid-tick, non-GitHub forge, batch error) falls back to the
	// per-PR primitives so the scan stays correct.
	r.prefetchedPRStatus = r.batchPrefetchPRStatus(ctx, p, issues)
	defer func() { r.prefetchedPRStatus = nil }()
	var errs []error
	for _, issue := range issues {
		// fail() preserves the CIGateLabel alongside SupervisorLabel.
		// Skip already-escalated issues so the gate is not polled (and
		// re-escalated) again after the supervisor has been notified.
		if hasLabel(issue, SupervisorLabel) {
			// Remember that this gate issue is parked under SupervisorLabel so
			// that when an operator later clears the label the no-PR watchdog
			// can treat it as an explicit "retry now" and re-queue immediately
			// instead of waiting out a fresh ciPendingTimeout (issue #1233).
			// Scope the marker to the shape that can actually consume it: the
			// watchdog enabled (matching handleNoCodePRTick's early return) and
			// no code PR recorded yet — so a PR-exists escalation neither
			// carries a stale marker nor pays a per-tick meta write.
			if err := r.markSupervisorParkedIfNoPR(p, issue); err != nil {
				errs = append(errs, fmt.Errorf("issue %d: mark supervisor-parked: %w", issue.Number, err))
			}
			continue
		}
		if err := r.pollCIGateOne(ctx, p, issue); err != nil {
			if limited, reset, kind := tracker.IsRateLimitDetail(err); limited {
				r.noteForgeRateLimit(p.Name, issue.Number, "CI-gate poll", reset, kind)
				// Surface the wait inside the agentloop summary block so the
				// issue owner can tell that progress is paused on a quota
				// wait rather than a silent failure (issue #486).
				r.refreshAndSummarize(ctx, issue.Number)
				// Forge rate-limit is process-global; skip the remaining
				// issues this tick rather than re-hitting it on each one.
				break
			}
			errs = append(errs, fmt.Errorf("issue %d: %w", issue.Number, err))
		}
	}
	return errors.Join(errs...)
}

// pollCIGateOne resolves one CI-pending issue:
//   - no PR yet -> wait until next tick (the agent may still be opening it);
//   - PR is mergeably-no with base -> resume the agent to merge base in and
//     resolve, bounded by MaxConflictFixes (so a base-branch advance during
//     CI does not strand the PR — issue #294);
//   - PR mergeability is UNKNOWN -> wait, with an eventual nudge after
//     MaxUnknownMergeabilityPolls to break a wedged forge-side recompute;
//   - CI pending -> wait, or escalate to NeedSupervisor when the continuous
//     pending streak has exceeded p.CIPendingTimeout (watchdog);
//   - CI success -> advance to OutputLabel and full cleanup;
//   - CI failure -> resume the same acpx session with a CI-fix prompt
//     (relaunchForCIFix), or escalate to NeedSupervisor when the budget is
//     exhausted.
func (r *Runner) pollCIGateOne(ctx context.Context, p *config.Prompt, issue forges.Issue) error {
	// A developer has taken the issue over (#1516 B3): leave it alone until
	// they hand it back.
	if r.devHeld(issue.Number) {
		return nil
	}
	prefix := fmt.Sprintf("issue-%d-", issue.Number)
	pr, err := r.Tracker.FindPRByBranchPrefix(ctx, prefix, r.acceptPR)
	if err != nil {
		return err
	}
	if pr == nil {
		// FindPRByBranchPrefix only returns open PRs. No open PR usually
		// means the agent has not opened one yet — but if a code PR was
		// already recorded for this issue and has since been closed without
		// merging, the gate would otherwise wait forever for a PR that will
		// never reappear (issue #458). Detect that and escalate instead.
		return r.handleMissingCodePR(ctx, p, issue)
	}
	st := r.store(issue.Number)
	if err := recordCodePR(st, pr.Number, pr.HTMLURL); err != nil {
		return err
	}
	// A PR now exists for this issue, so the "gate set, no PR yet" watchdog
	// timer (if a previous tick set one — see handleNoCodePRTick) must be
	// cleared: the PR-timeout deadline is no longer meaningful once the
	// agent has opened one (issue #923).
	_ = st.Delete(noCodePRSinceKey)
	// A PR now exists, so the "code finished without opening a PR" retry budget
	// no longer applies — reset it so a later genuine no-PR streak gets its own
	// full allowance (issue #1231).
	_ = st.Delete(noCodePRRetriesKey)
	// A PR exists, so any pending "operator cleared NeedSupervisor, retry now"
	// signal is moot — this issue is not in the no-PR shape (issue #1233).
	_ = st.Delete(noCodePRSupervisorParkedKey)
	if err := r.syncCodePRIssueLink(ctx, issue, pr.Number); err != nil {
		return err
	}
	// Inspect mergeability before CI status: a PR that conflicts with base
	// while CI is still pending would otherwise sit until the
	// CIPendingTimeout watchdog escalates it. Healing the conflict here
	// unsticks the PR without human intervention (issue #294).
	handled, err := r.handleCIGateMergeability(ctx, p, issue, pr)
	if err != nil {
		return err
	}
	if handled {
		return nil
	}
	status, err := r.getCIStatusPrefetched(ctx, pr.Number, pr.Head, pr.HeadSHA)
	if err != nil {
		return err
	}
	if err := recordCodePRCIStatus(st, status); err != nil {
		return err
	}
	switch status {
	case tracker.CIStatusPending:
		return r.handleCIPendingTick(ctx, p, issue, pr)
	case tracker.CIStatusSuccess:
		_ = st.Delete(ciPendingSinceKey)
		r.stats.ciPassed++
		return r.handleCIPass(ctx, p, issue)
	case tracker.CIStatusFailure:
		_ = st.Delete(ciPendingSinceKey)
		r.stats.ciFailed++
		until, err := r.getCooldown()
		if err != nil {
			return err
		}
		if r.now().Before(until) {
			return nil // wait, in cooldown
		}
		return r.relaunchForCIFix(ctx, p, issue, pr)
	default:
		return fmt.Errorf("unknown CI status %q for PR #%d", status, pr.Number)
	}
}

// handleMissingCodePR handles the CI-gate case where FindPRByBranchPrefix
// returns no open PR for the issue's branch prefix. The common case is benign
// (the agent has not opened the PR yet, so wait for the next tick), but a code
// PR that was recorded earlier and is now closed-without-merge means the gate
// has nothing left to wait for — without this check the issue stays parked in
// CIGateLabel forever (issue #458). Resolution by recorded-PR state:
//
//   - no PR recorded yet -> wait, bounded by the no-PR watchdog (issue #923);
//   - GetPR errors / PR unresolvable -> wait (transient forge hiccup, retry);
//   - PR merged -> route through the normal CI-pass cleanup;
//   - PR closed (not merged) -> escalate to NeedSupervisor;
//   - PR still open (e.g. a branch-prefix mismatch) -> wait.
func (r *Runner) handleMissingCodePR(ctx context.Context, p *config.Prompt, issue forges.Issue) error {
	st := r.store(issue.Number)
	v, ok, err := st.Get(codePRNumberKey)
	if err != nil {
		return err
	}
	if !ok || strings.TrimSpace(v) == "" {
		// No PR ever recorded for this issue. The agent may still be
		// opening one, but a code prompt that finished without pushing
		// a branch (issue #923) would otherwise strand the issue in
		// CIGateLabel forever. Bound the wait with the no-PR watchdog.
		return r.handleNoCodePRTick(ctx, p, issue)
	}
	num, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil || num <= 0 {
		return nil // unparseable record; treat as "not opened yet"
	}
	detail, err := r.Tracker.GetPR(ctx, num)
	if err != nil {
		// Forge hiccup (or the PR was deleted): do not escalate on a
		// transient error — retry next tick.
		return nil
	}
	if r.forgetStrangerCodePR(issue.Number, detail) {
		// A record from before the author check named a stranger's PR; it
		// was never this issue's PR, so this is the "no PR yet" shape.
		return r.handleNoCodePRTick(ctx, p, issue)
	}
	if detail.Merged || detail.State == "merged" {
		// The PR was merged out from under the gate (e.g. a human merged it
		// directly). Advance through the normal CI-pass path rather than
		// stranding the issue.
		_ = st.Delete(ciPendingSinceKey)
		_ = st.Delete(noCodePRSinceKey)
		r.stats.ciPassed++
		// Skip any CIPassLabel follow-up: the PR is already merged, so a
		// review step (or any other post-CI action on the PR) has nothing
		// left to act on and would hand an agent a merged PR to review.
		return r.handleCIPassMerged(ctx, p, issue)
	}
	if detail.State == "closed" {
		_ = st.Delete(noCodePRSinceKey)
		r.stats.codePRClosed++
		return r.fail(ctx, issue, fmt.Sprintf(
			"agentloop: PR #%d for this issue was closed without merging, so the CI gate has nothing left to wait for. Escalating.",
			num))
	}
	// PR record exists and the PR is still open (e.g. a branch-prefix
	// mismatch) — this is not the "agent never opened a PR" shape, so drop
	// the no-PR watchdog timer if one was left behind by an earlier tick.
	_ = st.Delete(noCodePRSinceKey)
	return nil // still open (branch-prefix mismatch?) — retry next tick
}

// handleNoCodePRTick advances the no-PR watchdog for one issue parked in
// CIGateLabel that has no PR yet and none previously recorded. It records
// (on the first observation) when the "gate set, no PR" streak began, then —
// once that streak exceeds p.CIPendingTimeout — RE-QUEUES the code phase by
// moving the issue back to p.InputLabel for a fresh code run, bounded by
// p.MaxCIFixes re-queues; only once that budget is exhausted does it escalate
// to NeedSupervisor. A zero p.CIPendingTimeout disables the watchdog and
// preserves the old "wait forever" behaviour — matching handleCIPendingTick's
// semantics for the same knob (issue #923).
//
// The typical trigger is a code prompt that reported success but never pushed
// the branch / opened the PR; without this watchdog the issue sits in
// CIGateLabel indefinitely because pollCIGateOne only records the PR number
// after FindPRByBranchPrefix resolves one — a chicken-and-egg loop that never
// advances on its own. Escalating immediately (as this used to) stranded the
// issue: escalationLabels preserves CIGateLabel, so clearing NeedSupervisor
// left the issue in the gate, re-armed the watchdog from zero and re-escalated
// one CIPendingTimeout later — an infinite loop that the "remove NeedSupervisor
// to retry" footer promised would re-dispatch but never did (issue #1231). The
// re-queue turns "the agent forgot to push" into an automatic retry, and the
// eventual escalation reverts CIGateLabel -> InputLabel so clearing the label
// finally re-runs the code phase.
// markSupervisorParkedIfNoPR records the supervisor-parked retry marker for a
// gate issue skipped under SupervisorLabel, but only when it is in the shape
// that handleNoCodePRTick can consume it: the no-PR watchdog is enabled and no
// code PR has been recorded. Marking a PR-exists or watchdog-disabled issue
// would leave a marker that never fires and only accumulates (issue #1233).
func (r *Runner) markSupervisorParkedIfNoPR(p *config.Prompt, issue forges.Issue) error {
	if p.CIPendingTimeout <= 0 {
		return nil
	}
	st := r.store(issue.Number)
	v, ok, err := st.Get(codePRNumberKey)
	if err != nil {
		return err
	}
	if ok && strings.TrimSpace(v) != "" {
		return nil // a PR was recorded; not the no-PR shape that consumes this
	}
	return st.Set(noCodePRSupervisorParkedKey, "1")
}

func (r *Runner) handleNoCodePRTick(ctx context.Context, p *config.Prompt, issue forges.Issue) error {
	// A PR the agent opened on a branch without the issue-<N>- prefix is
	// invisible to every lookup, and neither waiting nor re-running the code
	// phase fixes that: escalate at once, naming the PR (issue #1499).
	pr, err := r.misnamedCodePR(ctx, issue.Number)
	if err != nil {
		return err
	}
	if pr != nil {
		_ = r.store(issue.Number).Delete(noCodePRSinceKey)
		prefix := fmt.Sprintf("issue-%d-", issue.Number)
		return r.fail(ctx, issue, fmt.Sprintf(
			"agentloop: PR #%d looks like the code PR for this issue, but its head branch %q does not "+
				"start with %q, the prefix agentloop finds code PRs by, so the CI gate cannot track it. "+
				"Push the same commit to a branch named %s<slug> and open a new PR from it (renaming the "+
				"branch on GitHub closes the PR), then close PR #%d and remove NeedSupervisor.",
			pr.Number, pr.Head, prefix, prefix, pr.Number))
	}
	if p.CIPendingTimeout <= 0 {
		return nil
	}
	st := r.store(issue.Number)
	// An operator clearing NeedSupervisor from a no-PR gate issue is an
	// explicit "retry now": pollCIGates set noCodePRSupervisorParkedKey while
	// the issue was parked under SupervisorLabel, so its presence here (the
	// label is now gone, or we would not have reached the gate poll) means the
	// escalation was just cleared. Act on the timeout this tick instead of
	// re-arming and waiting a fresh ciPendingTimeout before the first re-queue
	// (issue #1233).
	_, supervisorCleared, err := st.Get(noCodePRSupervisorParkedKey)
	if err != nil {
		return err
	}
	since, ok, err := readNoCodePRSince(st)
	if err != nil {
		return err
	}
	if !ok {
		if !supervisorCleared {
			return st.Set(noCodePRSinceKey, r.now().UTC().Format(time.RFC3339))
		}
		// No timer yet, but the operator asked to retry now — treat the streak
		// as starting this instant so the re-queue comment reports 0s rather
		// than a spurious duration.
		since = r.now()
	}
	elapsed := r.now().Sub(since)
	if !supervisorCleared && elapsed < p.CIPendingTimeout {
		return nil
	}
	retries, err := readCounter(st, noCodePRRetriesKey)
	if err != nil {
		return err
	}
	if retries < p.MaxCIFixes {
		return r.requeueNoCodePR(ctx, p, issue, elapsed, retries)
	}
	r.stats.noCodePRTimedOut++
	// Revert CIGateLabel -> InputLabel on escalation so that once a supervisor
	// clears NeedSupervisor the issue sits on the actionable code trigger and
	// start() re-dispatches, instead of re-entering the gate and re-arming this
	// watchdog forever (issue #1231).
	labels := func(fresh forges.Issue) []string {
		return r.escalationLabelsWithRevert(fresh, map[string]string{p.CIGateLabel: p.InputLabel})
	}
	return r.failWithLabels(ctx, issue, fmt.Sprintf(
		"agentloop: the code prompt finished but no PR was opened for this issue within %s "+
			"(noCodePRTimeout %s, reusing ciPendingTimeout), and re-running the code phase %d time(s) "+
			"still produced no PR. Possible causes: there was nothing to fix (e.g. a ci-failure whose "+
			"CI is green again), the branch was committed locally but never pushed, or PR creation "+
			"failed. Escalating so a human can inspect the run log.",
		elapsed.Truncate(time.Second), p.CIPendingTimeout, retries), labels)
}

// misnamedCodePR returns the first open PR whose head branch names issue n as
// a "/", "-" or "_" delimited segment (e.g. "fix/1492-slug") but lacks the
// "issue-<n>-" prefix FindPRByBranchPrefix keys on, or nil when there is none.
// The delimiters keep version-like names ("go-1.2", "v2") from matching small
// issue numbers; heads in notCodePRBranchPrefixes are never an agent's code PR.
// Only called once the prefix lookup has come back empty (issue #1499).
func (r *Runner) misnamedCodePR(ctx context.Context, n int) (*tracker.PR, error) {
	prs, err := r.allowedOpenPRs(ctx)
	if err != nil {
		return nil, fmt.Errorf("list open PRs for issue #%d: %w", n, err)
	}
	names := regexp.MustCompile(`(^|[/_-])` + strconv.Itoa(n) + `([/_-]|$)`)
	for i := range prs {
		if slices.ContainsFunc(notCodePRBranchPrefixes, func(p string) bool { return strings.HasPrefix(prs[i].Head, p) }) {
			continue
		}
		if names.MatchString(prs[i].Head) {
			return &prs[i], nil
		}
	}
	return nil, nil
}

// notCodePRBranchPrefixes are head-branch prefixes misnamedCodePR ignores: an
// "issue-" branch belongs to another issue, dependency bots put version
// numbers in theirs ("renovate/node-20"), and GitHub's revert button names
// the reverted PR's branch ("revert-1497-fix/1492-...").
var notCodePRBranchPrefixes = []string{"issue-", "renovate/", "dependabot/", "revert-"}

// requeueNoCodePR moves a CI-gate issue whose code run finished without opening
// a PR back to p.InputLabel for a fresh code run, incrementing the no-PR retry
// counter (bounded by the caller against p.MaxCIFixes). It clears the watchdog
// timers and any stale code-PR record, bumps the session generation and drops
// the stored session name so the retry starts a brand-new acpx session (the
// previous run demonstrably failed to push, so resuming it risks repeating the
// same wedge), then posts an informational comment (no NeedSupervisor, no
// restart footer). Issue #1231.
func (r *Runner) requeueNoCodePR(ctx context.Context, p *config.Prompt, issue forges.Issue, elapsed time.Duration, retries int) error {
	n := issue.Number
	st := r.store(n)
	// A CI-gate issue has no live lock (holdForCI released it), but release
	// defensively so start() can acquire it for the re-dispatched run.
	_ = lock.Release(r.lockPath(n))
	if err := st.Set(noCodePRRetriesKey, strconv.Itoa(retries+1)); err != nil {
		return err
	}
	_ = st.Delete(noCodePRSinceKey)
	// Consume any "operator cleared NeedSupervisor, retry now" signal — this
	// re-queue is that retry (issue #1233).
	_ = st.Delete(noCodePRSupervisorParkedKey)
	_ = st.Delete(ciPendingSinceKey)
	// Defensive: none of these should be set in the "no PR ever recorded"
	// shape, but clear any stale code-PR record so the fresh run is not
	// mistaken for a run that already opened a PR.
	_ = st.Delete(codePRNumberKey)
	_ = st.Delete(codePRURLKey)
	_ = st.Delete(codePRCIStatusKey)
	// Fresh acpx session for the retry (see doc comment / bumpSessionGen).
	if err := r.bumpSessionGen(n); err != nil {
		return err
	}
	_ = st.Delete(sessionKey)
	if err := r.Tracker.CreateComment(ctx, n, fmt.Sprintf(
		"agentloop: the code prompt finished but no PR was opened for this issue within %s "+
			"(noCodePRTimeout %s, reusing ciPendingTimeout). Re-running the code phase (attempt %d of %d) "+
			"with a fresh session — the previous run may have committed locally without pushing, or PR "+
			"creation may have failed.",
		elapsed.Truncate(time.Second), p.CIPendingTimeout, retries+1, p.MaxCIFixes)); err != nil {
		return err
	}
	if err := r.moveLoopLabel(ctx, p, issue, p.InputLabel); err != nil {
		return err
	}
	r.stats.noCodePRRequeued++
	r.refreshAndSummarize(ctx, n)
	return nil
}

// readNoCodePRSince parses the persisted "gate set without a PR" streak
// start timestamp. Returns (zero, false, nil) when the key is missing;
// treats an unparseable value as "missing" so a corrupt write does not
// lock the issue out of the watchdog (the next tick rewrites it). Mirrors
// readCIPendingSince.
func readNoCodePRSince(st *meta.Store) (time.Time, bool, error) {
	v, ok, err := st.Get(noCodePRSinceKey)
	if err != nil {
		return time.Time{}, false, err
	}
	if !ok || v == "" {
		return time.Time{}, false, nil
	}
	t, err := time.Parse(time.RFC3339, strings.TrimSpace(v))
	if err != nil {
		return time.Time{}, false, nil
	}
	return t, true, nil
}

// handleCIGateMergeability resolves the PR's mergeability against base and,
// when the PR is definitively in conflict, routes it to the conflict-fix
// relaunch instead of leaving it in CI-pending (where the watchdog would
// eventually escalate it). Returns handled=true when the tick is done — the
// caller must NOT fall through to the CI-status switch.
//
//   - MergeableNo -> conflict-fix relaunch (counted against MaxConflictFixes),
//     ciPendingSinceKey cleared so a healed PR's next CI run starts with a
//     fresh deadline.
//   - MergeableUnknown -> wait (counted against MaxUnknownMergeabilityPolls);
//     once the cap is reached the loop falls through to the MergeableNo
//     branch to break a wedged forge-side recompute, mirroring the
//     pollAutoMerge UNKNOWN nudge.
//   - MergeableYes / unrecognised -> not handled; counter cleared.
//
// The GetPR call is the only added forge round trip per CI-gate issue per
// tick, which matches what pollAutoMerge already does for OutputLabel PRs.
func (r *Runner) handleCIGateMergeability(ctx context.Context, p *config.Prompt, issue forges.Issue, pr *tracker.PR) (bool, error) {
	detail, err := r.getPRDetailPrefetched(ctx, pr.Number)
	if err != nil {
		// A forge hiccup on GetPR must not block the rest of the tick —
		// fall through to the CI-status path and try again next tick.
		return false, nil
	}
	st := r.store(issue.Number)
	switch detail.Mergeability {
	case tracker.MergeableUnknown:
		count, err := readCounter(st, unknownMergeabilityCountKey)
		if err != nil {
			return false, err
		}
		count++
		if err := st.Set(unknownMergeabilityCountKey, strconv.Itoa(count)); err != nil {
			return false, err
		}
		if p.MaxUnknownMergeabilityPolls <= 0 || count < p.MaxUnknownMergeabilityPolls {
			return true, nil
		}
		// Fall through: treat persistent UNKNOWN as MergeableNo to break
		// the stall — the agent's merge-base-in push doubles as the
		// forge-side recompute nudge that would otherwise never fire.
		fallthrough
	case tracker.MergeableNo:
		_ = st.Delete(unknownMergeabilityCountKey)
		_ = st.Delete(ciPendingSinceKey)
		until, err := r.getCooldown()
		if err != nil {
			return false, err
		}
		if r.now().Before(until) {
			return true, nil // wait, in cooldown
		}
		return true, r.relaunchForConflictFix(ctx, p, issue, pr, detail.Base)
	case tracker.MergeableYes:
		_ = st.Delete(unknownMergeabilityCountKey)
		// The PR has reached a mergeable state, so any previous conflict has
		// been resolved successfully. Clear the conflict-fix budget so a
		// future base-branch advance that creates a fresh conflict gets its
		// own MaxConflictFixes attempts instead of inheriting the lifetime
		// count from the previous conflict (issue #524).
		_ = st.Delete(conflictFixAttemptsKey)
		return false, nil
	default:
		// Unrecognised / empty mergeability: do nothing, fall through.
		return false, nil
	}
}

// relaunchForConflictFix routes a CI-gate PR with a base-branch conflict
// (real or stuck-UNKNOWN) to the shared session-relaunch helper with the
// conflict-fix spec. base is the PR's base branch as the forge reports it
// (used only for the prompt body), defaulting to "the base branch" when the
// detail call did not populate it.
func (r *Runner) relaunchForConflictFix(ctx context.Context, p *config.Prompt, issue forges.Issue, pr *tracker.PR, base string) error {
	if base == "" {
		base = "the base branch"
	}
	return r.relaunchSession(ctx, p, issue, pr, sessionRelaunchSpec{
		counterKey:  conflictFixAttemptsKey,
		budget:      p.MaxConflictFixes,
		budgetLabel: "conflict-fix",
		body:        conflictFixBody(pr, base),
		noteTemplate: fmt.Sprintf("agentloop: PR #%d has a merge conflict (or stuck UNKNOWN mergeability); resuming acpx session to resolve",
			pr.Number),
		statBumpRelaunched: func() { r.stats.mergeConflictFixes++ },
	})
}

// handleCIPendingTick advances the CI-pending watchdog for one issue parked
// in CIGateLabel: it records (on the first pending observation) when the
// current pending streak began, then escalates to NeedSupervisor once that
// streak exceeds p.CIPendingTimeout. A zero p.CIPendingTimeout disables the
// watchdog entirely and preserves the "wait forever" behaviour from before
// this gate existed.
func (r *Runner) handleCIPendingTick(ctx context.Context, p *config.Prompt, issue forges.Issue, pr *tracker.PR) error {
	if p.CIPendingTimeout <= 0 {
		return nil
	}
	st := r.store(issue.Number)
	since, ok, err := readCIPendingSince(st)
	if err != nil {
		return err
	}
	if !ok {
		return st.Set(ciPendingSinceKey, r.now().UTC().Format(time.RFC3339))
	}
	elapsed := r.now().Sub(since)
	if elapsed < p.CIPendingTimeout {
		return nil
	}
	// Issue #1574: the short deadline is for CI that never got going (no check
	// queued, runner stuck, workflow misconfigured). A workflow run that is
	// actively executing is healthy and bounded by its own timeout-minutes, so
	// it only escalates once ciRunningTimeout has passed as well.
	if running := r.ciRunning(ctx, pr); running {
		limit := max(p.CIPendingTimeout, ciRunningTimeout)
		if elapsed < limit {
			return nil
		}
		r.stats.ciPendingTimedOut++
		return r.fail(ctx, issue, fmt.Sprintf(
			"agentloop: CI on PR #%d has been running for %s (limit for running CI: %s). "+
				"A workflow may be hung. Escalating.",
			pr.Number, elapsed.Truncate(time.Second), limit))
	}
	r.stats.ciPendingTimedOut++
	return r.fail(ctx, issue, fmt.Sprintf(
		"agentloop: CI on PR #%d has stayed pending for %s (ciPendingTimeout %s). "+
			"The workflow may be misconfigured, the runner stuck, or no required check has been queued. Escalating.",
		pr.Number, elapsed.Truncate(time.Second), p.CIPendingTimeout))
}

// ciRunningTimeout bounds a CI-pending streak while at least one workflow run
// is actively executing (issue #1574). 6h mirrors GitHub-hosted runners' job
// limit; self-hosted runners and GitLab have no such limit, so this is a
// policy choice that makes a hung workflow escalate in the end. The streak is
// measured from when CI first reported pending (queued time included). When a
// prompt's CIPendingTimeout is longer, that longer value applies instead.
// Pending without a running workflow keeps the prompt's CIPendingTimeout.
const ciRunningTimeout = 6 * time.Hour

// ciRunning reports whether the PR's CI has a workflow run executing right
// now. It returns false when the tracker cannot tell (no CIRunningReporter)
// or the lookup fails, which keeps the old escalation behaviour.
func (r *Runner) ciRunning(ctx context.Context, pr *tracker.PR) bool {
	rr, ok := r.Tracker.(tracker.CIRunningReporter)
	if !ok || pr == nil {
		return false
	}
	running, err := rr.IsCIRunning(ctx, pr.Head, pr.HeadSHA)
	if err != nil {
		slog.WarnContext(ctx, "CI running check failed; treating CI as not running",
			"component", "loop", "pr", pr.Number, "err", err)
		return false
	}
	return running
}

// readCIPendingSince parses the persisted CI-pending streak start timestamp.
// Returns (zero, false, nil) when the key is missing; treats an unparseable
// value as "missing" so a corrupt write does not lock the issue out of the
// watchdog (the next tick rewrites it).
func readCIPendingSince(st *meta.Store) (time.Time, bool, error) {
	v, ok, err := st.Get(ciPendingSinceKey)
	if err != nil {
		return time.Time{}, false, err
	}
	if !ok || v == "" {
		return time.Time{}, false, nil
	}
	t, err := time.Parse(time.RFC3339, strings.TrimSpace(v))
	if err != nil {
		return time.Time{}, false, nil
	}
	return t, true, nil
}

// handleCIPass routes a CI-passing issue out of the CI gate.
//
// When CIPassLabel is unset (the default), the issue advances to OutputLabel
// and the per-issue clone + session are torn down — today's behaviour.
//
// When CIPassLabel is set (e.g. the merge prompt re-triggering itself), the
// issue moves to that label and the per-issue clone + session are preserved
// so the next tick can resume the agent under the same session for a
// follow-up action (such as performing the final PR merge after CI passed).
func (r *Runner) handleCIPass(ctx context.Context, p *config.Prompt, issue forges.Issue) error {
	return r.ciPassTo(ctx, p, issue, p.CIPassLabel)
}

// handleCIPassMerged is handleCIPass for a PR that is already merged. It
// ignores CIPassLabel: the follow-up that label exists to trigger acts on the
// open PR (the built-in use is the review step), and there is nothing left to
// act on once it has landed — routing there would park the issue waiting for
// an agent to review a merged PR.
func (r *Runner) handleCIPassMerged(ctx context.Context, p *config.Prompt, issue forges.Issue) error {
	if p.CIPassLabel != "" {
		slog.InfoContext(ctx, "PR already merged; skipping the CI-pass follow-up label",
			"component", "loop", "issue", issue.Number, "ciPassLabel", p.CIPassLabel)
	}
	return r.ciPassTo(ctx, p, issue, "")
}

// ciPassTo performs the CI-pass transition to next (a follow-up InputLabel) or,
// when next is empty, to the prompt's OutputLabel with the usual teardown.
func (r *Runner) ciPassTo(ctx context.Context, p *config.Prompt, issue forges.Issue, next string) error {
	if next != "" {
		// Mid-flow follow-up: the session is preserved and the agent runs again,
		// so a label that arrived during the CI wait can still be parked as a
		// handoff for that run to apply (issue #1492).
		return r.moveLoopLabel(ctx, p, issue, next)
	}
	// Clearing the CI gate is a finish boundary, so it gets finishOne's
	// treatment (issue #1492): settle the target against a live read first — a
	// handoff holdForCI parked is applied here, and an InputLabel that arrived
	// during the CI wait is honoured rather than erased by the full-label-set
	// write below.
	fresh, err := r.freshIssue(ctx, issue)
	if err != nil {
		return err
	}
	target := p.OutputLabel
	if queued := r.applyQueuedTransition(ctx, p, issue); queued != "" {
		target = queued
	} else if rescued := r.rescueLateInputLabel(ctx, p, fresh); rescued != "" {
		target = rescued
	}
	// Baseline issue-comment feedback before the OutputLabel transition;
	// matches the same step in finishOne so pollPRFeedback's next tick on this
	// issue only forwards comments posted *after* CI passed, not the
	// pre-existing thread the agent already worked from.
	if target == p.OutputLabel {
		r.baselineIssueFeedback(ctx, p, issue.Number)
	} else if owner := r.promptByOutputLabel(target); owner != nil && owner != p {
		r.handoffToPromptTerminal(ctx, owner, issue)
	}
	if err := r.writeLoopLabel(ctx, p, fresh, target, noteClobbered); err != nil {
		return err
	}
	r.cleanup(issue.Number)
	return nil
}

// relaunchForCIFix resumes the acpx session with a CI-fix prompt, moving the
// issue back to InProcessLabel for the loop's normal lifecycle to pick up.
// Modelled on maybeRestart, but counts against ciFixAttemptsKey instead of
// restartsKey: CI fixes and process-crash restarts are independent failure
// modes with their own budgets. The session name is deterministic (see
// sessionName), so the relaunch works even when the stored sessionKey is
// absent — e.g. when the issue reached CIGateLabel via adoption / a manual
// relabel / a legacy run that predates the bookkeeping rather than through
// holdForCI. Matches the patterns in pollPRFeedbackOne and relaunchSession.
func (r *Runner) relaunchForCIFix(ctx context.Context, p *config.Prompt, issue forges.Issue, pr *tracker.PR) error {
	n := issue.Number
	st := r.store(n)

	session := r.sessionName(n, healScope(p))
	count, err := readCIFixCount(st)
	if err != nil {
		return err
	}
	if p.MaxCIFixes <= 0 || count >= p.MaxCIFixes {
		return r.fail(ctx, issue, fmt.Sprintf(
			"agentloop: CI failed on PR #%d; CI-fix budget exhausted (%d/%d).",
			pr.Number, count, p.MaxCIFixes))
	}
	// Per-issue cost cap: stop resuming CI-fix runs once the issue's cumulative
	// spend has reached the cap and hand it to a human (issue #976).
	if reached, spent, err := r.costCapReached(n); err != nil {
		return err
	} else if reached {
		r.stats.costCapped++
		return r.fail(ctx, issue, r.costCapNote(spent))
	}
	// Gate against the merge-fix lane (issue #274): a CI-fix relaunch is a
	// post-PR healing run and shares MergeFixConcurrency with conflict-fix
	// relaunches in pollAutoMerge. Hold the relaunch when the lane is full
	// so the next tick can retry once a slot frees.
	if !r.isMergeFixActive(n) {
		active, err := r.countMergeFixActive(ctx, p)
		if err != nil {
			return err
		}
		if active >= p.MergeFixConcurrency {
			return nil
		}
	}
	ok, err := st.RateLimitOK(r.Repo.Config.RateLimitWindow, r.Repo.Config.RateLimitMax, r.now())
	if err != nil {
		return err
	}
	if !ok {
		return r.fail(ctx, issue, fmt.Sprintf(
			"agentloop: CI failed on PR #%d; per-issue start rate-limit exhausted.", pr.Number))
	}
	// Skip the clone work while a probe hold's backstop runs. The re-probe is
	// claimed further down, after the conflict hand-off: relaunchSession does
	// its own probeGate, and claiming here first would burn the slot (#1481).
	if running, err := r.probeBackstopRunning(); err != nil {
		return err
	} else if running {
		return nil
	}

	// Refresh the PR branch before resuming so the CI-fix agent sees any
	// commits that landed on the base branch while CI was running. A real
	// merge conflict here used to escalate to NeedSupervisor; instead route
	// it to the conflict-fix relaunch so the agent can resolve it itself
	// (issue #294). A non-conflict error (network/fetch/etc.) leaves the
	// CI-fix attempt unburned so the next tick can retry.
	if err := r.ensureCloneAtSHA(ctx, n, pr.HeadSHA); err != nil {
		if isMirrorLag(err) {
			return nil
		}
		return err
	}
	if r.HelperCmd != "" {
		if err := gitcred.Install(ctx, r.cloneDir(n), r.workerHelper()); err != nil {
			return err
		}
	}
	if err := clone.ActivatePreCommit(ctx, r.cloneDir(n)); err != nil {
		return err
	}
	if err := r.syncBranch(ctx, r.cloneDir(n)); err != nil {
		unmerged, _ := r.hasUnmergedPaths(r.cloneDir(n))
		if unmerged {
			// Clean up the half-merge so the resumed conflict-fix agent
			// starts from a known state, and leave no dangling tree if the
			// relaunch can't proceed.
			_ = r.abortMerge(ctx, r.cloneDir(n))
			// Hand off to the conflict-fix relaunch. detail.Base is not
			// available here (relaunchForCIFix has no PRDetail), so let
			// relaunchForConflictFix fall back to the generic phrasing.
			return r.relaunchForConflictFix(ctx, p, issue, pr, "")
		}
		// Transient — leave attempts/counters alone and retry next tick.
		return nil
	}
	if held, err := r.probeGate(); err != nil {
		return err
	} else if held {
		return nil // parked on a failing capability probe (issue #1481)
	}

	prevRun := latestRunName(st)
	runDir, err := st.CreateRun(r.now())
	if err != nil {
		return err
	}
	currRun := filepath.Base(runDir)
	promptPath, err := writeRunPrompt(runDir, ciFixBody(pr), issue, r.Repo.Config.AllowedAuthors())
	if err != nil {
		return err
	}

	info, err := r.dispatch(ctx, issueToAgent(issue), agent.StartSpec{
		Bin:         r.Bin,
		Config:      r.acpxFor(ctx, p, issue),
		CloneDir:    r.cloneDir(n),
		Session:     session,
		PromptPath:  promptPath,
		OutputPath:  filepath.Join(runDir, agent.OutputFile),
		StderrPath:  filepath.Join(runDir, agent.StderrFile),
		TimeoutSecs: promptTimeoutSecs(p),
	})
	if err != nil {
		return err
	}
	if err := lock.Write(r.lockPath(n), info); err != nil {
		return err
	}
	// Re-record promptKey (cleared by holdForCI) and sessionKey (may have
	// been absent if this CI-gate issue did not reach the gate via holdForCI)
	// so reconcile, maybeRestart and finishOne can resolve the new lock back
	// to the correct prompt and resume the same acpx session on a crash.
	if err := st.Set(promptKey, p.Name); err != nil {
		return err
	}
	if err := st.Set(sessionKey, session); err != nil {
		return err
	}
	next := count + 1
	if err := st.Set(ciFixAttemptsKey, strconv.Itoa(next)); err != nil {
		return err
	}
	// Mark the relaunch as occupying the merge-fix lane (issue #274)
	// BEFORE the label move so start() sees the marker as soon as the
	// issue lands back in InProcessLabel and does not double-count it
	// against the coding Concurrency budget.
	if err := st.Set(mergeFixActiveKey, "1"); err != nil {
		return err
	}
	// Move the issue back to InProcessLabel so the normal finish path picks
	// up the resumed run on the next tick (via moveLoopLabel, so a label added
	// mid-tick is queued instead of erased — issue #1492).
	if err := r.moveLoopLabel(ctx, p, issue, p.InProcessLabel); err != nil {
		return err
	}
	note := fmt.Sprintf(
		"agentloop: CI failed on PR #%d; resuming acpx session to fix (attempt %d/%d).",
		pr.Number, next, p.MaxCIFixes)
	note = r.appendRunLinks(note, prevRun, currRun, n)
	if err := r.postRunStatus(n, runStatusSigCIFix, note); err != nil {
		return err
	}
	r.stats.ciRelaunched++
	r.refreshAndSummarize(ctx, n)
	return r.watchStartup(ctx, p, issue, info)
}

// pollPRFeedback checks every issue in the prompt's OutputLabel — and, when
// set, its QuestionsLabel — for new PR review comments posted by an
// allowlisted user since the last forwarded comment. When new comments are
// found it resumes the acpx session so the agent can address the feedback
// and push a fix (or, for a plan-with-questions issue, revise the plan;
// see issue #899).
func (r *Runner) pollPRFeedback(ctx context.Context, p *config.Prompt) error {
	labels := []string{p.OutputLabel}
	if p.QuestionsLabel != "" {
		labels = append(labels, p.QuestionsLabel)
	}
	seen := map[int]bool{}
	var errs []error
	for _, lbl := range labels {
		issues, err := r.Tracker.ListIssuesByLabel(ctx, lbl, false)
		if err != nil {
			return err
		}
		issues = r.filterByPRHints(issues)
		for _, issue := range issues {
			// An issue only ever carries one loop/* label at a time so the
			// dedupe is defensive — a hand-labelled corner case would
			// otherwise re-poll the same issue twice per tick and forward
			// the same feedback twice.
			if seen[issue.Number] {
				continue
			}
			seen[issue.Number] = true
			if err := r.pollPRFeedbackOne(ctx, p, issue); err != nil {
				errs = append(errs, fmt.Errorf("issue %d: %w", issue.Number, err))
			}
		}
	}
	return errors.Join(errs...)
}

// pollPRFeedbackOne checks one OutputLabel issue for new feedback. It looks
// at two surfaces in parallel — comments on the open PR (plan PRs by recorded
// number, code PRs by branch prefix) and comments on the issue itself — so a
// maintainer who prefers replying on the issue (the original /313 trap) is
// not silently ignored. Comments newer than the per-source last-forwarded ID
// and posted by an allowlisted author are forwarded as a single resume of
// the acpx session.
func (r *Runner) pollPRFeedbackOne(ctx context.Context, p *config.Prompt, issue forges.Issue) error {
	n := issue.Number

	// A closed issue keeps its OutputLabel as a historical marker, so
	// ListIssuesByLabel still returns it. Resuming a closed issue on a new
	// comment is never desired (issue #436): if the user wants more work, they
	// reopen the issue and the next poll picks it up naturally.
	if issue.State == "closed" {
		return nil
	}
	// A developer has the issue (#1516 B3): their PR comments wait for the
	// handback, which forwards them together with the handback note.
	if r.devHeld(n) {
		return nil
	}
	handback, handbackRaw, err := readDevHandbackRaw(r.store(n))
	if err != nil {
		return err
	}
	if p.UpdateIssueBody {
		handback = nil // a takeover is of a code PR, never of a plan
	}

	// A queued "answer & advance" handoff (issue #775) means the user has
	// already committed to advancing to the next stage. Resuming the session
	// while the upstream run is still going would spawn another re-run behind
	// the queued transition, so wait for that run to finish and hand off.
	//
	// Only an in-flight run suppresses the resume, not the parked queue alone
	// (issue #1492): a queue parked on a QuestionsLabel / OutputLabel issue with
	// nothing running is exactly the case that must still fold the answers in
	// with one re-run, after which applyQueuedTransition does the handoff. A
	// queue with no run and nothing to forward is applied by applyParkedQueues
	// later in the tick, so it cannot sit parked forever either.
	queued, hasQueue, err := r.store(n).Get(queuedNextLabelKey)
	if err != nil {
		return err
	}
	if hasQueue && strings.TrimSpace(queued) != "" {
		_, locked, err := lock.Read(r.lockPath(n))
		if err != nil {
			return fmt.Errorf("read lock: %w", err)
		}
		if locked {
			return nil
		}
	}

	// Locate the PR this prompt opened for the issue. The plan prompt no
	// longer opens a PR — its result is written into the issue body — so
	// for UpdateIssueBody prompts we skip the PR lookup entirely and only
	// poll the issue's own comment surface. For other prompts, the agent
	// names its branch "issue-N-<slug>" so the prefix lookup wins.
	var pr *tracker.PR
	if !p.UpdateIssueBody {
		prefix := fmt.Sprintf("issue-%d-", n)
		found, err := r.Tracker.FindPRByBranchPrefix(ctx, prefix, r.acceptPR)
		if err != nil {
			return err
		}
		pr = found
		if pr != nil {
			if err := recordCodePR(r.store(n), pr.Number, pr.HTMLURL); err != nil {
				return err
			}
			if err := r.syncCodePRIssueLink(ctx, issue, pr.Number); err != nil {
				return err
			}
		}
		if pr == nil {
			if handback != nil {
				// The PR was merged or closed while the developer had the
				// issue: there is no session work left to hand back to.
				r.dropDevHandback(ctx, n, handbackRaw, "the issue's PR is no longer open")
			}
			return nil // no PR yet
		}
	}

	// List PR comments and identify new ones from allowlisted authors. The
	// plan prompt has no PR — its feedback comes from issue comments only.
	var prComments []forges.Comment
	if pr != nil {
		var err error
		prComments, err = r.Tracker.ListPRComments(ctx, pr.Number)
		if err != nil {
			return err
		}
	}
	// List issue comments — the second feedback surface (and the only one
	// for plan prompts). A failure here must not block PR-comment forwarding:
	// surface the error to the caller via errs only after we have processed
	// whatever we could read.
	issueComments, err := r.Tracker.ListIssueComments(ctx, n)
	if err != nil {
		return err
	}

	st := r.store(n)
	prLastID, err := readPRFeedbackLastID(st)
	if err != nil {
		return err
	}
	issueLastID, err := readIssueFeedbackLastID(st)
	if err != nil {
		return err
	}

	prNewComments, prMaxID := filterNewFeedbackComments(prComments, prLastID, r.loginAllowed)
	issueNewComments, issueMaxID := filterNewFeedbackComments(issueComments, issueLastID, r.loginAllowed)
	// Check the per-issue PR-feedback budget. Both this and the cost cap below
	// gate the resume whatever the feedback is, so they run before the review
	// listing: an issue that can no longer be resumed must not keep polling
	// its PR's reviews every tick.
	count, err := readPRFeedbackCount(st)
	if err != nil {
		return err
	}
	// A handback is a deliberate request to continue, so the feedback budget
	// does not hold it back; the cost cap below still does.
	if count >= p.MaxPRFeedback && handback == nil {
		return r.baselinePRReviewsIfUnset(ctx, st, pr) // budget exhausted; human must intervene
	}
	// Per-issue cost cap: stop resuming to forward PR feedback once the issue's
	// cumulative spend has reached the cap. Like the budget-exhausted case above
	// this is a silent stop rather than a NeedSupervisor escalation — the PR is
	// open and a human is already reviewing it, so there is nothing to hand off
	// (issue #976).
	if reached, _, err := r.costCapReached(n); err != nil {
		return err
	} else if reached {
		return r.baselinePRReviewsIfUnset(ctx, st, pr)
	}
	// Submitted reviews and inline review comments are neither PR nor issue
	// comments on the forge, so a "Request changes" review never reached the
	// agent through the two lists above (issue #1432).
	var reviews prReviewFeedback
	if pr != nil {
		reviews, err = r.pollPRReviews(ctx, st, pr.Number)
		if err != nil {
			return err
		}
	}
	if len(prNewComments) == 0 && len(issueNewComments) == 0 && len(reviews.fresh) == 0 && handback == nil {
		return nil
	}

	// Check the per-issue start rate-limit.
	ok, err := st.RateLimitOK(r.Repo.Config.RateLimitWindow, r.Repo.Config.RateLimitMax, r.now())
	if err != nil {
		return err
	}
	if !ok {
		return nil
	}
	// A loop parked on a failing capability probe would only fail this relaunch
	// on the same probe. Wait without advancing the feedback cursors, so the
	// comments are forwarded once the loop resumes (issue #1481).
	if held, err := r.probeGate(); err != nil {
		return err
	} else if held {
		return nil
	}

	// Ensure the clone exists (it was removed by cleanup on the OutputLabel
	// transition) so the agent has a workspace to push fixes from. When the
	// agent is responding to PR feedback the PR's resolved head SHA must
	// already be in the clone after fetch — otherwise the mirror is lagging
	// and the fix would be authored on a stale tree (issue #449).
	var expectedSHA string
	if pr != nil {
		expectedSHA = pr.HeadSHA
	}
	if err := r.ensureCloneAtSHA(ctx, n, expectedSHA); err != nil {
		if isMirrorLag(err) {
			return nil
		}
		return err
	}
	if r.HelperCmd != "" {
		if err := gitcred.Install(ctx, r.cloneDir(n), r.workerHelper()); err != nil {
			return err
		}
	}
	if err := clone.ActivatePreCommit(ctx, r.cloneDir(n)); err != nil {
		return err
	}

	// Move to InProcessLabel before starting the agent (README order). Via
	// moveLoopLabel: this is the exact write that erased a just-added
	// loop/code + automerge on issue #1490 (issue #1492).
	if err := r.moveLoopLabel(ctx, p, issue, p.InProcessLabel); err != nil {
		return err
	}

	prevRun := latestRunName(st)
	runDir, err := st.CreateRun(r.now())
	if err != nil {
		return err
	}
	currRun := filepath.Base(runDir)

	body := buildPRFeedbackBody(p, pr, prNewComments, issueNewComments, reviews.fresh)
	if handback != nil {
		// The forge's head, not the mirror's the web UI saw at handback.
		handback.ToSHA = pr.HeadSHA
		if len(prNewComments)+len(issueNewComments)+len(reviews.fresh) == 0 {
			body = devHandbackSection(handback)
		} else {
			body = devHandbackSection(handback) + "\n" + body
		}
	}
	promptPath, err := writeRunPrompt(runDir, body, issue, r.Repo.Config.AllowedAuthors())
	if err != nil {
		return err
	}

	// The session name is deterministic, so we can resume it even after
	// cleanup cleared the stored sessionKey. PR-review feedback is a
	// conversational follow-up on the coding work, so it resumes the same
	// coding-scoped session (p.Name) rather than starting fresh.
	session := r.sessionName(n, p.Name)
	if handback != nil {
		// The branch carries the developer's commits; an older agent code
		// delta in the session snapshot must not be replayed over them.
		// Only the conversation is resumed.
		if err := r.stripSessionSnapshotCode(n, session); err != nil {
			return err
		}
	}
	info, err := r.dispatch(ctx, issueToAgent(issue), agent.StartSpec{
		Bin:         r.Bin,
		Config:      r.acpxFor(ctx, p, issue),
		CloneDir:    r.cloneDir(n),
		Session:     session,
		PromptPath:  promptPath,
		OutputPath:  filepath.Join(runDir, agent.OutputFile),
		StderrPath:  filepath.Join(runDir, agent.StderrFile),
		TimeoutSecs: promptTimeoutSecs(p),
	})
	if errors.Is(err, ErrDevHeld) {
		// Taken over between this lane's hold check and the dispatch: put
		// the issue back where the developer found it.
		return r.moveLoopLabel(ctx, p, issue, p.OutputLabel)
	}
	if err != nil {
		return err
	}
	if err := lock.Write(r.lockPath(n), info); err != nil {
		return err
	}
	// Re-record promptKey and sessionKey so reconcile and finishOne can
	// resolve this lock back to the correct prompt.
	if err := st.Set(promptKey, p.Name); err != nil {
		return err
	}
	if err := st.Set(sessionKey, session); err != nil {
		return err
	}

	// Update tracking: record the max comment ID seen per source so the same
	// comments are not forwarded again on the next tick. A single feedback
	// round counts once against the budget regardless of whether the new
	// comments arrived on the issue, the PR, or both — the agent processes
	// them in one resumed run.
	if err := st.Set(prFeedbackLastIDKey, strconv.FormatInt(prMaxID, 10)); err != nil {
		return err
	}
	if err := st.Set(issueFeedbackLastIDKey, strconv.FormatInt(issueMaxID, 10)); err != nil {
		return err
	}
	if reviews.seen != nil {
		if err := writePRReviewSeen(st, *reviews.seen); err != nil {
			return err
		}
	}
	next := count + 1
	if err := st.Set(prFeedbackAttemptsKey, strconv.Itoa(next)); err != nil {
		return err
	}
	if handback != nil {
		if err := consumeDevHandback(st, handbackRaw); err != nil {
			return err
		}
		slog.InfoContext(ctx, "developer handback delivered to the agent",
			"component", "loop", "loop", r.Repo.Name, "issue", n, "prompt", p.Name, "session", session, "by", handback.By)
	}

	// For plan prompts only: persist the exact feedback comments forwarded
	// to the agent + the plan-block text currently in the issue body, so
	// publishPlanPR can post a follow-up comment quoting that feedback
	// (more comments may arrive in the meantime, and the agent did not see
	// those) and link to a before/after view in the AgentLoop Web UI once
	// the revised plan is written. Best-effort: a forge / disk hiccup here
	// must not block the resume itself, so failures are logged and the
	// resume proceeds without the follow-up. Issue #516.
	if p.UpdateIssueBody {
		forwarded := append(append([]forges.Comment(nil), prNewComments...), issueNewComments...)
		if encoded, err := encodePendingFeedback(forwarded); err != nil {
			slog.ErrorContext(ctx, "encode pending plan feedback failed", "component", "loop", "issue", n, "err", err)
		} else if encoded != "" {
			if err := st.Set(pendingPlanFeedbackKey, encoded); err != nil {
				slog.ErrorContext(ctx, "persist meta key failed", "component", "loop", "issue", n, "key", pendingPlanFeedbackKey, "err", err)
			}
		}
		prevPlan := extractManagedSection(issue.Body, planSectionMarker(p.Name))
		if err := st.Set(pendingPlanPrevKey, prevPlan); err != nil {
			slog.ErrorContext(ctx, "persist meta key failed", "component", "loop", "issue", n, "key", pendingPlanPrevKey, "err", err)
		}
	}

	note := fmt.Sprintf(
		"agentloop: new feedback on #%d; resuming acpx session to address it (attempt %d/%d).",
		n, next, p.MaxPRFeedback)
	note = r.appendRunLinks(note, prevRun, currRun, n)
	if err := r.postRunStatus(n, runStatusSigPRFeedback, note); err != nil {
		return err
	}
	r.stats.prFeedbackRelaunched++
	r.refreshAndSummarize(ctx, n)
	return r.watchStartup(ctx, p, issue, info)
}

// filterNewFeedbackComments selects comments newer than lastID and authored
// by an allowlisted user, while computing the max ID seen across all input
// comments. agentloop's own bot notes (prefixed by agentloopCommentPrefix)
// are dropped so a resume comment cannot self-trigger a fresh forwarding
// round. Used by pollPRFeedbackOne for both PR and issue comment sources.
func filterNewFeedbackComments(comments []forges.Comment, lastID int64, allowed func(string) bool) ([]forges.Comment, int64) {
	var out []forges.Comment
	maxID := lastID
	for _, c := range comments {
		if c.ID > maxID {
			maxID = c.ID
		}
		if c.ID > lastID && allowed(c.Author.Login) &&
			!strings.HasPrefix(strings.TrimSpace(c.Body), agentloopCommentPrefix) {
			out = append(out, c)
		}
	}
	return out, maxID
}

// buildPRFeedbackBody formats the new feedback comments into a prompt body
// for the resumed acpx session. The wording differs between code prompts (the
// agent is expected to push changes) and plan prompts (the agent re-emits
// the plan text and the loop overwrites the issue body's managed block).
// Comments are labelled with their source surface ("on the pull request" /
// "on the issue") so the agent can tell where the maintainer left each note.
// pr may be nil — plan prompts no longer have a PR, so only issue comments
// are forwarded.
func buildPRFeedbackBody(p *config.Prompt, pr *tracker.PR, prComments, issueComments []forges.Comment, reviews []tracker.ReviewFeedback) string {
	var sb strings.Builder
	prSourceLabel := "the pull request"
	if p.UpdateIssueBody {
		sb.WriteString(
			"Your issue received the following new comment(s) from the project " +
				"maintainer. Revise the plan to incorporate the feedback, then emit " +
				"only the revised plan as your final message — agentloop will update " +
				"the managed block in the issue description for you. " +
				"Do not push any commits yourself.\n\n")
	} else {
		fmt.Fprintf(&sb,
			"Your pull request (%s) — or the issue it tracks — received the following new "+
				"comment(s) from the project maintainer. Please address each comment, push the "+
				"necessary changes to the same branch (%s), and emit a brief summary of what "+
				"you changed.\n\n",
			pr.HTMLURL, pr.Head)
	}
	i := 0
	total := len(prComments) + len(issueComments) + len(reviews)
	for _, c := range prComments {
		i++
		fmt.Fprintf(&sb, "### Comment %d by @%s (on %s)\n\n%s\n", i, c.Author.Login, prSourceLabel, c.Body)
		if i < total {
			sb.WriteString("\n")
		}
	}
	for _, c := range issueComments {
		i++
		fmt.Fprintf(&sb, "### Comment %d by @%s (on the issue)\n\n%s\n", i, c.Author.Login, c.Body)
		if i < total {
			sb.WriteString("\n")
		}
	}
	writeReviewFeedbackBody(&sb, reviews, i, total)
	return sb.String()
}

// readPRFeedbackLastID returns the persisted max PR comment ID that was
// forwarded to the agent. Defaults to 0 (no comments forwarded yet).
func readPRFeedbackLastID(st *meta.Store) (int64, error) {
	v, ok, err := st.Get(prFeedbackLastIDKey)
	if err != nil {
		return 0, err
	}
	if !ok || v == "" {
		return 0, nil
	}
	id, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
	if err != nil {
		return 0, nil // treat corrupt value as zero
	}
	return id, nil
}

// readPRFeedbackCount returns the persisted PR-feedback attempt counter.
// Defaults to 0.
func readPRFeedbackCount(st *meta.Store) (int, error) {
	return readCounter(st, prFeedbackAttemptsKey)
}

// readIssueFeedbackLastID returns the persisted max issue comment ID that
// was forwarded (or baselined) for the issue. Defaults to 0.
func readIssueFeedbackLastID(st *meta.Store) (int64, error) {
	v, ok, err := st.Get(issueFeedbackLastIDKey)
	if err != nil {
		return 0, err
	}
	if !ok || v == "" {
		return 0, nil
	}
	id, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
	if err != nil {
		return 0, nil // treat corrupt value as zero
	}
	return id, nil
}

// baselineIssueFeedback persists the current max issue-comment ID into
// issueFeedbackLastIDKey so pre-existing comments are not re-fed to the agent
// as "new feedback" on the first pollPRFeedback tick after an OutputLabel
// transition. Best-effort: a forge hiccup on ListIssueComments must not block
// the OutputLabel transition itself — the lazy fallback in pollPRFeedbackOne
// handles a missing baseline by setting it on first poll without forwarding.
//
// Called from every code path that lands an issue in p.OutputLabel (finishOne
// and handleCIPass) when feedback polling is enabled for the prompt.
func (r *Runner) baselineIssueFeedback(ctx context.Context, p *config.Prompt, n int) {
	if p.MaxPRFeedback <= 0 {
		return
	}
	comments, err := r.Tracker.ListIssueComments(ctx, n)
	if err != nil {
		slog.ErrorContext(ctx, "baseline issue feedback: list comments failed", "component", "loop", "issue", n, "err", err)
		return
	}
	var maxID int64
	for _, c := range comments {
		if c.ID > maxID {
			maxID = c.ID
		}
	}
	if err := r.store(n).Set(issueFeedbackLastIDKey, strconv.FormatInt(maxID, 10)); err != nil {
		slog.ErrorContext(ctx, "baseline issue feedback: persist failed", "component", "loop", "issue", n, "err", err)
	}
}

// postResult delivers a successful agent's final message back to the issue.
// The default is a new comment (today's behaviour). When the prompt has
// UpdateIssueBody set (the built-in plan prompt), the result is upserted
// into a managed block inside the issue description — a re-run of the
// prompt overwrites the same block, so the issue body always shows the
// most recent plan and feedback is collected from issue comments.
//
// Returns the label the caller should transition the issue to. For a
// comment-style postResult this is always "" (caller falls back to the
// route target it already computed). For a plan-style postResult this is
// either p.OutputLabel or p.QuestionsLabel depending on whether the
// just-published body still carries an open "## Questions" list — the
// seam that lets "ready to code" and "waiting for answers" be
// externally distinguishable (issue #899). Returns "" from the plan
// path only when the plan text was empty and no body update happened.
//
// A short footer identifying the acpx agent type (and operator-supplied
// account label when set) is appended to comment results so users running
// multiple agent logins can tell at a glance which one produced the output.
func (r *Runner) postResult(ctx context.Context, p *config.Prompt, issue forges.Issue, text string) (string, error) {
	body := text
	acpxCfg := r.Acpx
	if runDir, ok, err := r.store(issue.Number).LatestRunDir(); err == nil && ok {
		if cfg, err := agent.LoadConfig(filepath.Join(runDir, agent.AcpxConfigFile)); err == nil {
			acpxCfg = cfg
		}
	}
	if footer := runFooter(acpxCfg); footer != "" {
		body = text + "\n\n" + footer
	}
	// A ReviewsPR prompt's subject is the pull request, so its verdict belongs
	// on the PR where a reviewer would look for it — not on the issue. The
	// write still goes through the tracker (and so through the redaction
	// boundary); on GitHub a PR-number comment is an issue comment, which is
	// the same call codepr.go already makes.
	if p.ReviewsPR {
		num, err := r.recordedCodePR(issue.Number)
		if err != nil {
			return "", err
		}
		if num > 0 {
			return "", r.Tracker.CreatePRComment(ctx, num, reviewCommentBody(p, body))
		}
		// startOne refuses to dispatch a ReviewsPR run without a PR, so this
		// is a PR that vanished mid-run (closed, branch deleted). Fall back to
		// the issue rather than dropping the review on the floor.
		slog.WarnContext(ctx, "review result has no PR to post on; commenting on the issue instead",
			"component", "review", "issue", issue.Number)
		return "", r.Tracker.CreateComment(ctx, issue.Number, body)
	}
	if !p.UpdateIssueBody {
		return "", r.Tracker.CreateComment(ctx, issue.Number, body)
	}
	return r.publishPlanPR(ctx, p, issue, text)
}

// runFooter renders the one-line "agent: X · account: Y" footer appended to
// every successful agent output (see postResult). Returns "" when no agent
// config is wired (test fakes) or no agent name is set, so callers can append
// it unconditionally without producing stray blank lines.
func runFooter(cfg *agent.Config) string {
	if cfg == nil || cfg.Agent == "" {
		return ""
	}
	parts := []string{"agent: " + cfg.Agent}
	if cfg.Account != "" {
		parts = append(parts, "account: "+cfg.Account)
	}
	return "<sub>agentloop · " + strings.Join(parts, " · ") + "</sub>"
}

// planSectionMarker is the HTML-comment tag agentloop uses to delimit a
// prompt-owned section in an issue body. The name is the prompt's Name so
// two prompts on the same loop never overwrite each other's section.
func planSectionMarker(name string) string {
	return "agentloop:" + name
}

// PlanSectionMarker is the exported form of planSectionMarker so callers
// outside internal/loop (the Web UI plan-diff endpoint) can locate a
// prompt's managed block without duplicating the naming convention.
func PlanSectionMarker(name string) string { return planSectionMarker(name) }

// ExtractManagedSection is the exported form of extractManagedSection so
// callers outside internal/loop (the Web UI plan-diff endpoint) can read
// a managed block out of an issue body without duplicating the parser.
func ExtractManagedSection(body, marker string) string {
	return extractManagedSection(body, marker)
}

// PlanPrevBodyKey is the exported name of the per-issue meta key holding
// the plan-block text from the revision immediately before the current
// one. The Web UI's plan-diff handler reads it to render a before/after
// view. See planPrevBodyKey for the write side.
const PlanPrevBodyKey = planPrevBodyKey

// failNoteEmpty is the generic fallback failNote returns when the run
// produced no result at all (no error, no stop reason, no text). It is a
// named constant so crashSignature can recognise it as a content-free
// cause and refuse to accumulate a same-crash streak on it (issue #652):
// this failure is often transient (dispatch race, worker eviction, auth
// blip) and the fast-escalation path should only fire when there is an
// actual captured cause to hash.
const failNoteEmpty = "agentloop: the agent run did not complete (no result was produced)."

// resIsEmpty reports whether a Result carries nothing usable: the stream
// produced no JSON at all, no tokens, no stop reason and no error. This is
// the "worker died before starting the agent" signature — distinct from a
// mid-flight crash (Crashed=true; some JSON was written but no terminal
// result) and from a clean failure (ErrorMessage set). Callers use it to
// persist a "no-output" start-failure sidecar for issue #652.
func resIsEmpty(res agent.Result) bool {
	return !res.Success &&
		!res.Crashed &&
		res.StopReason == "" &&
		res.ErrorMessage == "" &&
		res.Text == "" &&
		res.InputTokens == 0 &&
		res.OutputTokens == 0
}

func failNote(res agent.Result) string {
	if res.ErrorMessage != "" {
		return fmt.Sprintf("agentloop: the agent run failed: %s", res.ErrorMessage)
	}
	// Hollow terminal result: a clean stopReason but no assistant message and
	// 0 output tokens (issue #590). Spell this out instead of the generic
	// "ended without success (stopReason: end_turn)" line, which reads as if
	// the run succeeded — the empty end_turn is exactly what confused the
	// supervisor on #587.
	if res.StopReason != "" && res.Text == "" && res.OutputTokens == 0 {
		return fmt.Sprintf("agentloop: the agent run produced no output — it reported stopReason %q but emitted no message and consumed 0 output tokens, so it is treated as a failed run.", res.StopReason)
	}
	if res.StopReason != "" {
		return fmt.Sprintf("agentloop: the agent run ended without success (stopReason: %s).\n\n%s", res.StopReason, res.Text)
	}
	return failNoteEmpty
}

// crashSignature returns a stable short hash of cause, used by maybeRestart
// to detect a "same crash N times in a row" loop and escalate early instead
// of burning the full MaxRestarts budget on an unrecoverable error
// (issue #515). Whitespace is collapsed and the string lower-cased so two
// crashes whose stderr only differs in trailing newlines or letter case
// still hash to the same signature. Returns "" for an empty cause so the
// caller treats it as "no signature available" and falls back to the normal
// MaxRestarts budget.
//
// A cause that reduces to just the generic failNoteEmpty sentinel is also
// treated as content-free (issue #652): the agent produced nothing usable
// and no stderr tail was captured, so the "same error N times" claim would
// hash noise, not evidence. Genuine transcript signal (a specific error
// message, stop reason, or non-empty stderr tail) still hashes normally.
func crashSignature(cause string) string {
	normalized := strings.ToLower(strings.Join(strings.Fields(cause), " "))
	if normalized == "" {
		return ""
	}
	if normalized == strings.ToLower(strings.Join(strings.Fields(failNoteEmpty), " ")) {
		return ""
	}
	sum := sha256.Sum256([]byte(normalized))
	return hex.EncodeToString(sum[:8])
}

// runningCommandNote names the in-flight command at the moment the run was
// stopped (mid-flight timeout or crash) — the single most useful fact for
// triage. Returns "" when no run dir is supplied so callers can append the
// result unconditionally. See issues #559 and #652.
//
// Three transcript end-states are distinguished:
//   - EndToolRunning: fence and quote the in-flight command.
//   - EndGeneratingMsg: say the agent was generating a response (the classic
//     mid-flight-response case: the tool call already completed, the agent
//     was thinking).
//   - EndEmpty: say the agent produced no output at all (empty stream, 0
//     tokens) — this is the "worker died before starting the agent"
//     signature, and used to be misreported as "generating a response".
//     When a start-failure.json sidecar is present, its reason/message is
//     quoted so the escalation carries a real cause instead of the generic
//     "no result was produced" fallback; otherwise the note points at the
//     run id so an operator can grep the daemon log.
//
// The command body is fenced and capped (runningCommandMaxLines /
// runningCommandMaxChars) so a giant heredoc cannot push the comment past
// the tracker's per-comment length limit.
func runningCommandNote(runDir string) string {
	if runDir == "" {
		return ""
	}
	state, entry := agent.LastRunEndState(runDir)
	switch state {
	case agent.EndToolRunning:
		cmd := agent.ToolCommand(entry)
		if cmd == "" {
			// A tool call without a resolvable command body — fall back to
			// the generic "generating a response" note rather than fence an
			// empty block.
			return "\n\nNo command was running when the run was stopped (the agent was generating a response)."
		}
		cmd = truncateRunningCommand(cmd)
		// Pick a fence longer than any backtick run in the body so a command
		// that happens to contain "```" cannot terminate the code block early.
		fence := "```"
		for strings.Contains(cmd, fence) {
			fence += "`"
		}
		header := "Last command still running when the run was stopped"
		if entry.Tool != "" {
			header += " (" + entry.Tool + ")"
		}
		return fmt.Sprintf("\n\n%s:\n%s\n%s\n%s", header, fence, cmd, fence)
	case agent.EndEmpty:
		note := "\n\nThe agent produced no output at all (empty stream, 0 tokens) — it most likely failed to start; see the per-run page below for the worker Pod log and Events."
		if tail := startFailureTail(runDir); tail != "" {
			note += tail
			return note
		}
		if name := filepath.Base(runDir); name != "" && name != "." && name != "/" {
			note += fmt.Sprintf(" No lower-layer cause was captured for this run; look for run id %q in the daemon log.", name)
		}
		return note
	default: // EndGeneratingMsg
		return "\n\nNo command was running when the run was stopped (the agent was generating a response)."
	}
}

// assistantTailMaxMessages bounds how many trailing assistant messages
// assistantMessagesNote lifts into a failure comment. Three is enough to show
// the agent's last narration (e.g. "running the test sweep" → "everything
// green" → "let me verify the opt-in") without flooding the comment — the
// exact shape the run that motivated this left on the PVC (issue #1197).
const assistantTailMaxMessages = 3

// assistantTailMaxCharsPerMessage caps each surfaced message so one very long
// assistant turn cannot push the comment past the tracker's per-comment length
// limit. The head carries the point of a narration message ("Everything green.
// Let me run …"), so truncation keeps the start and marks the cut.
const assistantTailMaxCharsPerMessage = 1200

// assistantMessagesNote reads the trailing assistant messages from runDir's
// output.json and renders them as a collapsible block suitable for appending
// to a failure/timeout escalation, so a supervisor can see what the agent was
// doing when the run was killed without grepping output.json on the PVC. A run
// killed at the Job deadline stops mid-work and writes no final summary, so
// these last narration messages are the only record of how far it got — and
// they are already on disk, merely never surfaced (issue #1197).
//
// Returns "" when the transcript carries no assistant message (empty stream,
// or the agent never narrated) so callers can append it unconditionally. Like
// runningCommandNote it carries per-run content, so it must be appended to the
// escalation note only — never folded into the crash signature that same-run
// streak detection keys on (see retryOrFail, issue #652).
func assistantMessagesNote(runDir string) string {
	if runDir == "" {
		return ""
	}
	msgs := agent.LastAssistantMessages(runDir, assistantTailMaxMessages)
	if len(msgs) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n\n<details><summary>last agent messages before the run was stopped</summary>\n\n")
	for i, m := range msgs {
		if i > 0 {
			// A blank line between blockquotes renders them as separate quotes.
			b.WriteString("\n")
		}
		b.WriteString(quoteMarkdown(truncateAssistantMessage(m)))
		b.WriteString("\n")
	}
	b.WriteString("\n</details>")
	return b.String()
}

// truncateAssistantMessage caps a single assistant message so a long turn does
// not blow the comment length limit. It keeps the head (where a narration
// message states its point) and appends a marker so the supervisor knows there
// was more.
func truncateAssistantMessage(s string) string {
	s = strings.TrimSpace(s)
	if len(s) <= assistantTailMaxCharsPerMessage {
		return s
	}
	cut := s[:assistantTailMaxCharsPerMessage]
	// Back off to the last valid UTF-8 boundary so truncation never splits a
	// multi-byte rune into a replacement character.
	for len(cut) > 0 && !utf8.ValidString(cut) {
		cut = cut[:len(cut)-1]
	}
	return strings.TrimRight(cut, " \t\r\n") + " … (truncated)"
}

// quoteMarkdown prefixes every line of s with "> " so it renders as a Markdown
// blockquote — matching how the run that motivated this quoted the recovered
// messages in the issue (issue #1197).
func quoteMarkdown(s string) string {
	lines := strings.Split(s, "\n")
	for i, ln := range lines {
		lines[i] = "> " + ln
	}
	return strings.Join(lines, "\n")
}

// startFailureTail reads runDir/start-failure.json and renders its Reason
// and Message as a fenced tail suitable for appending to an escalation
// comment. Returns "" when the sidecar is absent, unreadable or empty.
// See writeStartFailure (summary.go) for the write side.
func startFailureTail(runDir string) string {
	data, err := os.ReadFile(filepath.Join(runDir, StartFailureFile))
	if err != nil {
		return ""
	}
	var sf startFailure
	if err := json.Unmarshal(data, &sf); err != nil {
		return ""
	}
	body := strings.TrimSpace(sf.Message)
	if sf.Reason != "" {
		if body == "" {
			body = sf.Reason
		} else {
			body = sf.Reason + ": " + body
		}
	}
	if body == "" {
		return ""
	}
	fence := "```"
	for strings.Contains(body, fence) {
		fence += "`"
	}
	return fmt.Sprintf("\n\nDispatch/worker cause:\n%s\n%s\n%s", fence, body, fence)
}

const (
	runningCommandMaxLines = 40
	runningCommandMaxChars = 4 * 1024
)

// truncateRunningCommand caps a command body to keep the escalation comment
// inside the tracker's per-comment length limit. Truncation appends a
// "... (truncated)" marker so the supervisor knows there was more.
func truncateRunningCommand(s string) string {
	truncated := false
	if lines := strings.Split(s, "\n"); len(lines) > runningCommandMaxLines {
		s = strings.Join(lines[:runningCommandMaxLines], "\n")
		truncated = true
	}
	if len(s) > runningCommandMaxChars {
		s = s[:runningCommandMaxChars]
		truncated = true
	}
	if truncated {
		s = strings.TrimRight(s, "\n") + "\n... (truncated)"
	}
	return s
}

// stderrTailMaxLines caps how many tail lines are rendered. HTML per-line
// wrapping (<code>...</code><br>\n) amplifies output size, so bound the line
// count to keep the failure comment well under the tracker's per-comment
// length limit even when stderr consists of many very short lines.
const stderrTailMaxLines = 500

// stderrTail reads runDir/StderrFile and returns its tail formatted as an
// HTML block that browsers wrap on long lines, suitable for appending to a
// failure note so a supervisor can diagnose the crash from the issue alone
// instead of SSHing to read run files. Avoids a fenced code block (rendered as
// <pre>) because GitHub does not wrap those and long stderr lines force
// horizontal scroll — see issue #788.
// Returns "" when the file is absent, unreadable or empty so callers can append
// the result unconditionally.
func stderrTail(runDir string) string {
	s, truncated := stderrTailText(runDir)
	if s == "" {
		return ""
	}
	lines := strings.Split(s, "\n")
	if len(lines) > stderrTailMaxLines {
		lines = lines[len(lines)-stderrTailMaxLines:]
		truncated = true
	}
	header := "agent stderr tail"
	if truncated {
		header = fmt.Sprintf("agent stderr tail (last %d bytes)", stderrTailMax)
	}
	var b strings.Builder
	b.WriteString("\n\n<details><summary>")
	b.WriteString(header)
	b.WriteString("</summary>\n\n")
	for i, line := range lines {
		if i > 0 {
			b.WriteString("<br>\n")
		}
		b.WriteString("<code>")
		b.WriteString(html.EscapeString(line))
		b.WriteString("</code>")
	}
	b.WriteString("\n\n</details>")
	return b.String()
}

// stderrTailText reads runDir/StderrFile and returns its trailing
// stderrTailMax bytes as plain text, plus whether the file was truncated to
// get there. Returns "" when the file is absent, unreadable or empty.
//
// acpx's cosmetic session banner (see acpxSessionBannerRE) is stripped before
// the tail is returned: it prints on every prompt, successful or not, and
// misled two operators into a wrong failure class (issue #815). The stderr
// tail must show diagnostic output, not chatter that appears on healthy runs.
func stderrTailText(runDir string) (string, bool) {
	data, err := os.ReadFile(filepath.Join(runDir, agent.StderrFile))
	if err != nil {
		return "", false
	}
	truncated := false
	if len(data) > stderrTailMax {
		data = data[len(data)-stderrTailMax:]
		truncated = true
		// Drop the (likely partial) first line so the tail starts on a
		// record boundary.
		if i := bytes.IndexByte(data, '\n'); i >= 0 {
			data = data[i+1:]
		}
	}
	return strings.TrimRight(stripAcpxSessionBanner(string(data)), "\n"), truncated
}

// acpxSessionBannerRE matches the cosmetic session banner acpx prints to
// stderr before every prompt, whose trailing "·"-separated field is the
// SessionConnectionStatus — "connected" or, for a cold-start session with no
// live queue owner, "agent starting". acpx renamed that cold-start status from
// the misleading "agent needs reconnect" in v0.13.0 (openclaw/acpx#444); we pin
// 0.13.0, so the legacy wording is no longer emitted and is deliberately no
// longer matched here (issue #984). It is a *status* line, printed on 100% of
// runs including the ones that succeed, and it has caused two production
// misdiagnoses (issues #801 and #815). It is never diagnostic and must never
// appear as a failure reason in an escalation comment.
var acpxSessionBannerRE = regexp.MustCompile(
	`(?m)^\s*\[acpx\][^\n]*·\s*(agent starting|connected)\s*$\n?`)

// stripAcpxSessionBanner removes every acpx session-banner line from s so the
// stderr tail we quote to a supervisor cannot present a healthy-run banner as
// evidence of a failure. Other stderr content is preserved verbatim.
func stripAcpxSessionBanner(s string) string {
	return acpxSessionBannerRE.ReplaceAllString(s, "")
}

// authFailure reports whether a failed run hit a Claude re-auth condition, and
// returns the message to quote in the park comment.
//
// The stderr tail is tested as well as the result, because an agent that dies
// before writing output.json can leave a real auth error ("Failed to
// authenticate", a 401 body) on stderr and nowhere else.
//
// This must stay strict about what counts as auth (issue #801). It used to err
// deliberately *towards* auth, on the reasoning that an auth cooldown
// self-clears while a wrong NeedSupervisor needs a human. That reasoning was
// inverted by the facts: acpx prints "agent needs reconnect" on stderr before
// every single run (it is a session banner, not an error — see
// agent.authErrorRE), so "err towards auth" turned every acpx startup hiccup
// into a fleet-wide park on healthy credentials, and the auth cooldown did not
// self-clear because each re-auth simply re-armed it. A false auth hold is the
// expensive mistake here, not a false escalation.
//
// The startup wrapper that #787 saw ("Session queue owner failed to start") is
// matched by agent.TransientError, so those runs retry against the same session
// instead of escalating — which is what #787 actually wanted, without the auth
// misclassification. See agent.transientErrorRE for the honest rationale now
// that the 2026-07-12/13 outage is understood: the deterministic permission
// class it produced then is fixed at the mount (#814) and caught before acpx
// runs by the worker preflight (#816).
func authFailure(res agent.Result, runDir string) (string, bool) {
	if agent.IsAuthError(res) {
		return res.ErrorMessage, true
	}
	stderr, _ := stderrTailText(runDir)
	if line := agent.AuthErrorLine(stderr); line != "" {
		if res.ErrorMessage == "" {
			return line, true
		}
		return fmt.Sprintf("%s: %s", res.ErrorMessage, line), true
	}
	return "", false
}

// start launches agents for the prompt's InputLabel issues, respecting the
// per-prompt concurrency limit (counted from the InProcessLabel).
func (r *Runner) start(ctx context.Context, p *config.Prompt) error {
	// A parked review lane leaves its issues queued at the input label before any
	// forge call that could dispatch one, so issues 2..N never retry and never
	// escalate — they are visibly waiting behind one named fault (issue #1411).
	if parked, err := r.reviewLaneParked(ctx, p); err != nil {
		return err
	} else if parked {
		return nil
	}
	inProcess, err := r.Tracker.ListIssuesByLabel(ctx, p.InProcessLabel, false)
	if err != nil {
		if limited, reset, kind := tracker.IsRateLimitDetail(err); limited {
			r.noteForgeRateLimit(p.Name, 0, "list inprocess issues", reset, kind)
			r.markIssuesBlocked("rate-limited", fmt.Sprintf("forge rate-limited while listing %s", p.InProcessLabel), reset)
			return nil
		}
		return err
	}
	// Count coding-lane occupants only — issues whose in-process run is a
	// post-PR healing relaunch (mergeFixActiveKey set, see relaunchSession
	// and relaunchForCIFix) belong to the merge-fix lane and must not
	// consume the fresh-coding Concurrency budget. Without this split,
	// behind-base PRs queued up for conflict resolution would freeze the
	// loop's ability to start any new coding work at all (issue #274).
	active := 0
	for _, issue := range inProcess {
		if issue.State == "closed" || hasAny(issue, r.excluded()) {
			continue
		}
		if r.isMergeFixActive(issue.Number) {
			continue
		}
		active++
	}
	inputs, err := r.Tracker.ListIssuesByLabel(ctx, p.InputLabel, p.OpenOnly)
	if err != nil {
		if limited, reset, kind := tracker.IsRateLimitDetail(err); limited {
			r.noteForgeRateLimit(p.Name, 0, "list input issues", reset, kind)
			r.markIssuesBlocked("rate-limited", fmt.Sprintf("forge rate-limited while listing %s", p.InputLabel), reset)
			return nil
		}
		return err
	}
	r.stats.inputs[p.InputLabel] += len(inputs)
	sortByPriority(inputs, r.PriorityIssues)
	// Process every eligible issue; collect per-issue errors so one issue that
	// fails to start does not block the rest. A start that failed after the
	// issue was moved to InProcessLabel (or whose label state is uncertain)
	// still holds a concurrency slot; one that failed before dispatch
	// (errNotDispatched) holds none (issue #1576).
	//
	// Urgent-labelled issues — and per-tick wake-hinted issues (issue #448) —
	// bypass the per-prompt Concurrency cap (issue #330): they start immediately
	// even when active >= p.Concurrency. sortByPriority puts every prioritised
	// issue first, so once we see a non-prioritised issue at the cap we know no
	// later issue can be prioritised either and we can stop scanning.
	var errs []error
	for _, issue := range inputs {
		if active >= p.Concurrency && !prioritised(issue, r.PriorityIssues) {
			break
		}
		// Warn the issue owner when the loop has no working forge webhook:
		// every event reaches agentloop via the periodic safety-net tick only,
		// so reaction latency is minutes-to-hours rather than seconds. The
		// block self-heals (strips) once a webhook becomes wired. Issue #540.
		// Refresh issue.Body so subsequent body-writing annotations
		// (e.g. annotateAuthorSkip) build on top of the warning.
		if newBody, err := r.annotateWebhookMissing(ctx, issue); err != nil {
			errs = append(errs, fmt.Errorf("issue %d: annotate webhook-missing: %w", issue.Number, err))
		} else {
			issue.Body = newBody
		}
		ok, reason, loopLevel, err := r.eligible(issue)
		if err != nil {
			errs = append(errs, fmt.Errorf("issue %d: %w", issue.Number, err))
			continue
		}
		if !ok {
			// An input-labelled issue we declined to start. Without this the
			// tick summary shows input.<label>=N started=0 with every other
			// counter zero, which is indistinguishable from a hung loop: the
			// operator cannot tell that work is being deliberately skipped (and
			// why). Count it and log the reason so a stuck input issue is
			// diagnosable (e.g. an author outside the usernames allowlist).
			r.stats.skipped++
			// A loop-global cooldown (Claude auth hold / Anthropic quota) skips
			// every input issue for the same reason; log it once per tick so the
			// cause is visible, not buried under one identical line per issue.
			// Per-issue skips (author allowlist, excluded label, infra backoff)
			// still log individually.
			if loopLevel {
				if !r.stats.cooldownSkipLogged {
					r.stats.cooldownSkipLogged = true
					slog.WarnContext(ctx, "loop skipping all input issues", "component", "loop", "loop", r.Repo.Name, "reason", reason)
				}
			} else if err := r.logIssueSkipped(ctx, p, issue.Number, reason); err != nil {
				errs = append(errs, fmt.Errorf("issue %d: log skip: %w", issue.Number, err))
			}
			// The author-allowlist skip is permanent (it never clears on its
			// own, unlike cooldown / rate-limit / infra-backoff), so the issue
			// silently never progresses. Annotate the issue body with a visible
			// block — like the runs-summary block a processed issue gets — so
			// whoever filed or watches it sees why nothing happened.
			if !r.authorAllowed(issue) {
				if err := r.annotateAuthorSkip(ctx, issue); err != nil {
					errs = append(errs, fmt.Errorf("issue %d: annotate author skip: %w", issue.Number, err))
				}
			}
			// The cooldown pause is surfaced by the agentloop:waitstate chip
			// at the top of every affected issue's body (#916); the old
			// per-issue comment repeated itself every tick because the
			// idempotency key (the cooldown's until-timestamp) advanced as
			// rateLimitWait's 30-minute cap kept sliding forward (the parsed
			// path no longer caps since #935, but the fallback still does).
			// The chip is updated by refreshAndSummarize on the same issue's
			// next timeline sync, so no additional write is needed here.
			continue
		}
		if err := r.clearIssueSkipped(ctx, issue.Number); err != nil {
			errs = append(errs, fmt.Errorf("issue %d: clear skip log state: %w", issue.Number, err))
		}
		// Per-issue cost cap: once cumulative spend reaches MaxIssueCostUSD,
		// stop starting fresh runs and hand the issue to a human rather than
		// burning more budget (issue #976). Checked after eligible() confirmed
		// the issue is otherwise startable, so an issue already parked (excluded
		// label, cooldown, live lock, rate limit) is never escalated for cost.
		// The escalation is one-shot: fail() moves the issue to NeedSupervisor,
		// so the next tick short-circuits at eligible()'s exclusion check.
		if reached, spent, err := r.costCapReached(issue.Number); err != nil {
			errs = append(errs, fmt.Errorf("issue %d: cost cap: %w", issue.Number, err))
			continue
		} else if reached {
			r.stats.costCapped++
			slog.WarnContext(ctx, "issue cost cap reached", "component", "loop", "loop", r.Repo.Name, "issue", issue.Number, "spentUSD", spent, "capUSD", r.Repo.Config.MaxIssueCostUSD)
			if err := r.fail(ctx, issue, r.costCapNote(spent)); err != nil {
				errs = append(errs, fmt.Errorf("issue %d: escalate cost cap: %w", issue.Number, err))
			}
			continue
		}
		state, err := r.dependencyState(ctx, issue)
		if err != nil {
			errs = append(errs, fmt.Errorf("issue %d: dependencies: %w", issue.Number, err))
			continue
		}
		// Sync the agentloop:waiting section before deciding what to do with
		// the issue: writes the block when there are unmet deps, strips it
		// the tick the last dep closes. Failure to update the body is per-issue
		// noise — collect it but do not let it gate startOne.
		if err := r.syncWaitingSection(ctx, issue, state.Unmet); err != nil {
			errs = append(errs, fmt.Errorf("issue %d: waiting section: %w", issue.Number, err))
		}
		if len(state.Unmet) > 0 {
			r.stats.waiting++
			continue
		}
		// A non-nil StackParent means a single direct dependency has an open
		// PR; start this issue stacked on it (issue #293). startOne records
		// the parent in meta and appends the stack advisory to the agent's
		// prompt so the agent bases its branch on the parent's branch and
		// opens its PR against the parent's branch instead of the configured
		// base.
		// The last check before dispatch, so an elapsed probe hold's single
		// re-probe is claimed only by an issue that really starts (#1481).
		if held, err := r.probeGate(); err != nil {
			errs = append(errs, fmt.Errorf("issue %d: probe hold: %w", issue.Number, err))
			continue
		} else if held {
			continue
		}
		if err := r.startOne(ctx, p, issue, state.StackParent); err != nil {
			if limited, reset, kind := tracker.IsRateLimitDetail(err); limited {
				r.noteForgeRateLimit(p.Name, issue.Number, "start issue", reset, kind)
				return nil
			}
			errs = append(errs, fmt.Errorf("issue %d: %w", issue.Number, err))
			// A start that failed before the issue left the input label did
			// not dispatch anything, so it holds no slot. Counting it used to
			// let one broken issue fill Concurrency=1 on every tick and starve
			// all issues queued behind it (issue #1576).
			if errors.Is(err, errNotDispatched) {
				continue
			}
		}
		active++
	}
	return errors.Join(errs...)
}

// errNotDispatched marks a startOne failure that happened before the issue was
// moved to its in-process label: no agent runs and no concurrency slot is held.
var errNotDispatched = errors.New("not dispatched")

// notDispatched wraps err so start() can tell it apart from a failure after
// dispatch began.
func notDispatched(err error) error {
	return fmt.Errorf("%w (%w)", err, errNotDispatched)
}

// eligible reports whether an input issue may be started this tick. When it
// returns false without an error, the second return value is a short
// human-readable reason (logged by start() so a skipped issue is observable);
// it is empty when ok is true.
// eligible reports whether an input issue may be started this tick. The reason
// is logged by start() when ok is false. loopLevel marks a skip whose cause is
// the whole loop (a fleet cooldown — auth hold / Anthropic quota), not this one
// issue: start() logs those once per tick instead of once per skipped issue, so
// the cause is not buried under identical per-issue lines.
func (r *Runner) eligible(issue forges.Issue) (bool, string, bool, error) {
	if !r.authorAllowed(issue) {
		return false, fmt.Sprintf("author %q is not in the configured usernames or botUsernames allowlist", issue.Author.Login), false, nil
	}
	if hasAny(issue, r.excluded()) {
		return false, "carries an excluded label", false, nil
	}
	if r.devHeld(issue.Number) {
		return false, "a developer has taken this issue over", false, nil
	}
	// A handback goes to the coding session first (pollPRFeedbackOne), before
	// a next prompt whose input label is the code prompt's output label.
	if r.handbackPendingOn(issue) {
		return false, "a developer's handback waits for the coding session", false, nil
	}
	cd, err := r.getCooldownFile()
	if err != nil {
		return false, "", false, err
	}
	if r.now().Before(cd.Until) {
		return false, cooldownSkipReason(cd), true, nil
	}
	// Honour the per-issue infra-retry backoff window: an issue that just hit
	// an infrastructure failure must wait until infraNextAttemptKey before
	// start() re-dispatches it (issue #216).
	if next, ok, err := r.infraNextAttempt(issue.Number); err != nil {
		return false, "", false, err
	} else if ok && r.now().Before(next) {
		return false, fmt.Sprintf("infra-retry backoff until %s", next.Format(time.RFC3339)), false, nil
	}
	_, live, err := r.isHeldLive(r.lockPath(issue.Number))
	if err != nil {
		return false, "", false, err
	}
	if live {
		return false, "an agent is already active for this issue", false, nil
	}
	ok, err := r.store(issue.Number).RateLimitOK(r.Repo.Config.RateLimitWindow, r.Repo.Config.RateLimitMax, r.now())
	if err != nil {
		return false, "", false, err
	}
	if !ok {
		return false, "per-issue rate limit reached", false, nil
	}
	return true, "", false, nil
}

// authorSkipMarker delimits the managed block agentloop appends to an issue it
// declined to start because the author is not in the configured usernames
// allowlist. The marker makes the block idempotent: a later tick replaces it in
// place instead of appending a duplicate.
const authorSkipMarker = "agentloop-skipped"

// annotateAuthorSkip appends (or refreshes) a visible block at the bottom of
// the issue body explaining that agentloop will not act on it because its
// author is not allowlisted. The issue already carries a managed input label
// (start() only reaches here for InputLabel issues), so the annotation is
// bounded to issues that explicitly requested processing — it is not written to
// arbitrary unrelated issues. The write is idempotent: if the rendered body
// matches what is already there, no forge call is made.
func (r *Runner) annotateAuthorSkip(ctx context.Context, issue forges.Issue) error {
	content := fmt.Sprintf(
		"⚠️ **agentloop skipped this issue.**\n\n"+
			"Its author `%s` is not in this loop's configured `usernames` allowlist, so "+
			"agentloop will not start an agent on it even though it carries a managed input "+
			"label. Add `%s` to the loop's `usernames` (or to `botUsernames` if it is a "+
			"trusted CI/automation account such as `forgejo-actions` or `github-actions[bot]`) "+
			"to let it run, or have an allowlisted user re-file the issue.",
		issue.Author.Login, issue.Author.Login)
	newBody := appendManagedSection(issue.Body, authorSkipMarker, content)
	if newBody == issue.Body {
		return nil
	}
	return r.Tracker.UpdateIssueBody(ctx, issue.Number, newBody)
}

// webhookMissingMarker delimits the managed block agentloop appends to an
// input issue when the loop has no working forge webhook. The marker makes the
// block idempotent: a later tick replaces it in place instead of appending a
// duplicate, and the heal path strips it when the webhook is later wired.
const webhookMissingMarker = "agentloop-webhook-missing"

// annotateWebhookMissing appends, refreshes or (when WebhookOK is true) strips
// the managed warning block on issue. The block tells the issue's owner that
// agentloop only reacts to changes on the periodic safety-net tick because no
// webhook is wired — so they understand why latency may be minutes-to-hours
// rather than seconds. It returns the issue body that is now on the forge, so
// the caller can refresh its local copy before subsequent annotations (e.g.
// annotateAuthorSkip) build on top. The write is idempotent: if the rendered
// body matches what is already there, no forge call is made. Issue #540.
func (r *Runner) annotateWebhookMissing(ctx context.Context, issue forges.Issue) (string, error) {
	var newBody string
	if r.WebhookOK {
		newBody = stripManagedSection(issue.Body, webhookMissingMarker)
	} else {
		reason := r.WebhookReason
		if reason == "" {
			reason = "no webhook configured"
		}
		content := fmt.Sprintf(
			"⚠️ **agentloop is running without a webhook for this loop.**\n\n"+
				"This issue was found by the periodic poll, not by a real-time forge event. "+
				"New issues, comments, label changes and PR/CI events are only discovered on "+
				"the periodic safety-net tick (plus an hourly mirror resync), so expect "+
				"minutes-to-hours of delay before agentloop reacts.\n\n"+
				"Reason: %s\n\n"+
				"Fix: set `AGENTLOOP_WEBHOOK_SECRET` on the daemon (or `webhookSecret` / "+
				"`webhookSecretEnv` in the loop config) and ensure the forge admin token has "+
				"webhook scope. Run `agentloop webhook info <loop>` for the URL/secret to "+
				"paste into the forge UI on providers without auto-install.",
			reason)
		newBody = appendManagedSection(issue.Body, webhookMissingMarker, content)
	}
	if newBody == issue.Body {
		return issue.Body, nil
	}
	if err := r.Tracker.UpdateIssueBody(ctx, issue.Number, newBody); err != nil {
		return issue.Body, err
	}
	return newBody, nil
}

// infraNextAttempt returns the persisted "earliest next retry" timestamp for
// the issue, if one is recorded. ok=false when no backoff is in effect (the
// key is absent or unparseable). A corrupt timestamp is treated as "no
// backoff" so a bad meta file cannot wedge an issue forever.
func (r *Runner) infraNextAttempt(n int) (time.Time, bool, error) {
	v, ok, err := r.store(n).Get(infraNextAttemptKey)
	if err != nil || !ok || v == "" {
		return time.Time{}, false, err
	}
	t, err := time.Parse(time.RFC3339, strings.TrimSpace(v))
	if err != nil {
		return time.Time{}, false, nil
	}
	return t, true, nil
}

// classifyDispatchFailure maps a pre-Pod dispatch error to a coarse,
// low-cardinality metric reason (see Registry.IncDispatchFailure). It matches
// on the error text rather than a typed error so internal/loop stays decoupled
// from internal/k8s — the dispatcher is reached only through the
// agent.Dispatcher interface, and other backends produce different concrete
// errors. Unknown shapes fall through to "other" rather than growing the label
// set.
func classifyDispatchFailure(err error) string {
	if err == nil {
		return "none"
	}
	s := err.Error()
	switch {
	case strings.Contains(s, "legacy agentloop-*-secrets"):
		return "legacy_secret"
	case strings.Contains(s, "Forbidden") || strings.Contains(s, "403"):
		return "rbac_forbidden"
	case strings.Contains(s, "job template") || strings.Contains(s, "pod-spec.json") || strings.Contains(s, "no PodSpec"):
		return "template"
	default:
		return "other"
	}
}

func (r *Runner) startOne(ctx context.Context, p *config.Prompt, issue forges.Issue, stackParent *StackParent) error {
	n := issue.Number

	if err := r.ensureClone(ctx, n); err != nil {
		if isMirrorLag(err) {
			// Logged once in ensureCloneCache; treat the rest of the tick
			// as "wait for the mirror to catch up" rather than failing the
			// run (a later tick or webhook redelivery retries).
			return nil
		}
		return notDispatched(err)
	}
	// Make the clone push-capable: install a credential helper that resolves the
	// forge token at push time (see internal/gitcred). Skipped when HelperCmd is
	// empty (tests use file:// origins).
	if r.HelperCmd != "" {
		if err := gitcred.Install(ctx, r.cloneDir(n), r.workerHelper()); err != nil {
			return notDispatched(err)
		}
	}
	// Activate pre-commit hooks if the clone ships a prek.toml or .pre-commit-config.yaml,
	// so commits the agent makes run the same checks a developer would locally.
	if err := clone.ActivatePreCommit(ctx, r.cloneDir(n)); err != nil {
		return notDispatched(err)
	}
	// Move input -> in-process before starting the agent (README order). Via
	// moveLoopLabel so a label a human added since this tick listed the issue
	// is queued rather than erased by the full-label-set write (issue #1492).
	if err := r.moveLoopLabel(ctx, p, issue, p.InProcessLabel); err != nil {
		return err
	}

	st := r.store(n)
	runDir, err := st.CreateRun(r.now())
	if err != nil {
		return err
	}
	// Drop any stale "rate-limited" / "forge-error" badge: we are starting a
	// run on this issue so the UI's per-issue block reason no longer applies.
	// A no-op when no block was recorded (#552).
	_ = st.ClearBlocked()
	// Snapshot the issue's current state so finishOne can detect updates
	// the user posts while the agent is working (issue #83). Failure is
	// non-fatal: a missing snapshot just skips the diff check on finish.
	if snap, err := captureSnapshot(ctx, r.Tracker, issue, r.Repo.Config.AllowedAuthors()); err == nil {
		if err := writeSnapshot(r.metaDir(n), snap); err != nil {
			slog.ErrorContext(ctx, "write snapshot failed", "component", "loop", "issue", n, "err", err)
		}
	} else {
		slog.ErrorContext(ctx, "capture snapshot failed", "component", "loop", "issue", n, "err", err)
	}
	promptText := agent.RenderPrompt(p.Body, issueToAgent(issue))
	// When this issue is starting stacked on an open parent PR (issue #293),
	// append the stack advisory so the agent knows to base its branch on the
	// parent's head and to open its PR against the parent's branch. The
	// parent is also persisted in meta so pollAutoMergeOne can recognise the
	// PR as stacked even after the body advisory is dropped from the rendered
	// prompt.
	// Never on a review run: the advisory tells the agent to branch off the
	// parent's head and open a PR, which is the opposite of what a reviewer
	// should do.
	if stackParent != nil && !p.ReviewsPR {
		promptText += stackAdvisory(stackParent)
		if err := st.Set(stackParentKey, strconv.Itoa(stackParent.IssueNumber)); err != nil {
			return err
		}
	}
	// A ReviewsPR prompt reviews the issue's code PR, not the issue: tell it
	// which PR and branch, because the clone it starts in was just reset to
	// the base branch. No PR means there is nothing to review — escalate
	// rather than let the agent report that the base branch looks fine.
	if p.ReviewsPR {
		section, pr, err := r.reviewPromptContext(ctx, n)
		if err != nil && r.reviewPRAlreadyMerged(ctx, n) {
			// The PR landed while the issue waited its turn. There is nothing
			// left to review and nothing left to block, so skip the review
			// rather than escalating work that has already merged.
			if owner := r.reviewHandoffPrompt(p); owner != nil {
				slog.InfoContext(ctx, "PR already merged; skipping the review",
					"component", "review", "issue", n, "target", owner.OutputLabel)
				return r.moveLoopLabel(ctx, p, issue, owner.OutputLabel)
			}
		}
		if err != nil {
			return r.fail(ctx, issue, fmt.Sprintf(
				"agentloop: the %s prompt reviews a pull request, but none could be resolved for this issue: %v",
				p.Name, err))
		}
		promptText += section
		// Remember exactly what the reviewer is handed: an approval is bound
		// to this PR and head, not to whatever the branch holds later (#1596).
		if err := st.Set(reviewTargetKey, reviewTarget(pr)); err != nil {
			return err
		}
		slog.InfoContext(ctx, "dispatching PR review", "component", "review",
			"issue", n, "pr", pr.Number, "prompt", p.Name, "tool", p.Tool)
	}
	// A coding run that a review sent back gets the reviewer's findings folded
	// into its prompt. Cleared only after the dispatch succeeds (below), so a
	// crash in between re-delivers them instead of losing them.
	reviewFindingsPending := false
	if !p.ReviewsPR {
		section, err := r.pendingReviewFindings(p, n)
		if err != nil {
			return err
		}
		if section != "" {
			promptText += section
			reviewFindingsPending = true
		}
	}
	// Chat context: if the human posted any messages beyond deliveredSeq
	// (usually because they replied to a parked question), fold them into
	// the prompt so the resumed agent responds in this run. The delivered
	// mark is advanced AFTER the dispatch + lock write succeed below — a
	// crash between prompt-write and dispatch re-includes the same
	// messages on the next tick rather than dropping them (issue #851).
	chatPendingSeq := 0
	if r.chatEnabled() {
		section, seq, err := r.buildChatSection(n)
		if err != nil {
			return err
		}
		if section != "" {
			promptText += section
			chatPendingSeq = seq
		}
	}
	// Last, so it is the final word after every appended section.
	promptText += agent.TrustNote(r.Repo.Config.AllowedAuthors())
	promptPath, err := agent.WritePrompt(runDir, promptText)
	if err != nil {
		return err
	}
	// acpx runs with its cwd set to the clone (CloneDir), so a relative prompt
	// path would resolve against the clone and not be found. Pass an absolute
	// path. The lock Match below must use the same string that appears in the
	// agent's argv (/proc/pid/cmdline), so make it absolute here, once, for both.
	promptPath, err = filepath.Abs(promptPath)
	if err != nil {
		return err
	}

	session := r.sessionName(n, p.Name)
	info, err := r.dispatch(ctx, issueToAgent(issue), agent.StartSpec{
		Bin:         r.Bin,
		Config:      r.acpxFor(ctx, p, issue),
		CloneDir:    r.cloneDir(n),
		Session:     session,
		PromptPath:  promptPath,
		OutputPath:  filepath.Join(runDir, agent.OutputFile),
		StderrPath:  filepath.Join(runDir, agent.StderrFile),
		TimeoutSecs: promptTimeoutSecs(p),
	})
	if err != nil {
		// Dispatch failed before a worker Pod exists (missing RBAC, a retired
		// -secrets Secret, a bad template, …). This path escalates no run and
		// increments no tick counter, so record it explicitly (issue #1331):
		// a dispatch-failure metric so a wedged loop is alertable (gitops#353),
		// and a start-failure.json sidecar so the run dir / per-run page carry
		// the real cause rather than a later, generic "no output" note.
		if r.Metrics != nil {
			r.Metrics.IncDispatchFailure(r.Repo.Name, classifyDispatchFailure(err))
		}
		writeStartFailure(runDir, agent.StartFailure{
			Reason:  "DispatchFailed",
			Message: fmt.Sprintf("worker dispatch failed before the Pod was created: %v", err),
		}, "unknown", r.now())
		return err
	}
	if r.Metrics != nil {
		r.Metrics.RecordDispatchSuccess(r.Repo.Name)
	}
	r.stats.started++

	// The local dispatcher fills the lock with PID + the unique prompt path
	// (which appears in the agent's argv); the Kubernetes dispatcher fills it
	// with the worker Job name. Either way, info uniquely identifies this run
	// so a recycled identifier cannot later look "still alive".
	if err := lock.Write(r.lockPath(n), info); err != nil {
		return err
	}
	// Record which prompt owns this lock so reconcile can resolve a live lock
	// back to its InProcessLabel without a tracker query. Record the session
	// name so finishOne can relaunch a crashed run against the same session.
	if err := st.Set(promptKey, p.Name); err != nil {
		return err
	}
	if err := st.Set(sessionKey, session); err != nil {
		return err
	}
	// Chat delivered mark: only advanced after the dispatch + lock write
	// + session-key set have all succeeded, so a crash upstream re-includes
	// the same messages in the next prompt. A duplicated user message is
	// harmless; a dropped one is not (issue #851).
	if chatPendingSeq > 0 {
		if err := r.chatStoreFor(n).AdvanceDelivered(chatPendingSeq); err != nil {
			slog.ErrorContext(ctx, "advance chat delivered failed",
				"component", "loop", "issue", n, "err", err)
		}
	}
	if reviewFindingsPending {
		r.consumeReviewFindings(ctx, n)
	}
	r.refreshAndSummarize(ctx, n)

	return r.watchStartup(ctx, p, issue, info)
}

// sessionName is the stable acpx session name for an issue's phase. It is
// unique per repo+issue+scope and stable across restarts (so a relaunch
// resumes the same conversation rather than starting fresh).
//
// scope is the phase identity — the prompt name for a normal phase run
// (plan, code, …), or a healing-run scope (see healScope). Because each phase
// gets its own session, the coding agent no longer resumes the planning
// transcript and a CI-fix relaunch no longer resumes the full coding
// transcript: after planning the source of truth is the plan in the issue
// body, and the PR is enough to fix CI, so dropping that history reins in the
// ever-growing cached-read cost (issue #1074). Within-phase resumes (crash
// restart, timeout, PR-feedback) pass the same scope, so they still resume the
// same conversation.
//
// The name carries the issue's session generation (sessionGenKey) as a "-gN"
// suffix when N > 0. Bumping the generation deliberately changes the name so
// the next start()/resume creates a brand-new acpx session instead of resuming
// the previous one — the escape hatch for an unrecoverable session (e.g. acpx
// "agent needs reconnect", issue #36). Generation 0 keeps the historical
// -gN-less name so existing per-phase sessions resume unchanged.
func (r *Runner) sessionName(n int, scope string) string {
	base := fmt.Sprintf("agentloop-%s-issue-%d", r.Repo.Name, n)
	if scope != "" {
		base += "-" + scope
	}
	gen, err := readCounter(r.store(n), sessionGenKey)
	if err != nil {
		// A meta read failure is unexpected; fall back to the base name so the
		// issue still gets a usable (if possibly stale) session rather than no
		// session at all. The error is logged so the anomaly is observable.
		slog.Error("read session generation failed", "component", "loop", "issue", n, "err", err)
		gen = 0
	}
	if gen <= 0 {
		return base
	}
	return fmt.Sprintf("%s-g%d", base, gen)
}

// healScope is the session scope for post-PR healing runs (CI-fix and
// conflict-fix relaunches). It differs from the phase's coding scope
// (p.Name) so a healing run starts a fresh acpx session instead of resuming
// the full coding conversation: the open PR — its diff, branch and CI logs —
// is enough to fix CI or resolve a conflict, and dropping the coding history
// keeps cached reads down (issue #1074). All healing runs on one PR share
// this scope, so successive CI-fix / conflict-fix attempts still resume each
// other's session.
func healScope(p *config.Prompt) string {
	return p.Name + "-cifix"
}

// watchStartup watches a freshly started agent for CrashWatch. If the agent
// exits within that window (early crash or a fast run), its completion is
// handled immediately via finishOne; otherwise it is left running for a later
// tick. The "seen alive" guard tolerates the brief window before the process
// becomes observable in /proc.
func (r *Runner) watchStartup(ctx context.Context, p *config.Prompt, issue forges.Issue, info lock.Info) error {
	deadline := time.Now().Add(r.crashWatch())
	seenLive := false
	for time.Now().Before(deadline) {
		if r.live(info) {
			seenLive = true
		} else if seenLive {
			return r.finishOneAndCleanup(ctx, p, issue, info) // exited within the window
		}
		time.Sleep(r.crashPoll())
	}
	if !seenLive && !r.live(info) {
		return r.finishOneAndCleanup(ctx, p, issue, info) // never came up
	}
	return nil
}

// finishOneAndCleanup wraps finishOne with a best-effort dispatcher.Cleanup so
// the dead worker Job is deleted right after the run's outcome is processed
// (issue #430). Used by both finish() (the normal "tick noticed a terminal
// run" path) and watchStartup (the "agent exited inside the crash-watch
// window" path), so both paths consistently delete the Job instead of leaving
// it for ttlSecondsAfterFinished to GC.
//
// Before finishOne runs, the worker's Pod log and Events are captured into the
// current run directory unconditionally — success paths get the same sidecars
// the failure paths already carried, so the Web UI's logs view always has
// something to render (issue #777). The capture happens before Cleanup for the
// same reason writeWorkerDiagnostics existed on the failure paths: once the
// Job is deleted, the pod-log endpoint stops returning anything (issue #671).
func (r *Runner) finishOneAndCleanup(ctx context.Context, p *config.Prompt, issue forges.Issue, info lock.Info) error {
	if runDir, ok, rerr := r.store(issue.Number).LatestRunDir(); rerr == nil && ok {
		writeWorkerDiagnostics(ctx, runDir, r.dispatcher(), info)
	}
	err := r.finishOne(ctx, p, issue)
	if info.Match != "" {
		if cerr := r.dispatcher().Cleanup(ctx, info); cerr != nil {
			slog.ErrorContext(ctx, "cleanup worker failed", "component", "loop", "issue", issue.Number, "worker", info.Match, "err", cerr)
		}
	}
	return err
}

// --- helpers ---

// issueToAgent projects a forge issue into the agent.Issue shape that
// RenderPrompt and dispatch expect (the loop dispatches against the same
// four fields at every site).
//
// The agentloop:timeline block is stripped from the body: it is bot-rendered
// metadata (a growing table of label/run events) that has no bearing on the
// task the agent is asked to solve, and it grows a row on every tick — so
// leaving it in prompt.md burns tokens on every retry for content the agent
// never uses (issue #939). Other agentloop-managed blocks (plan, waitstate,
// ui-link, ...) stay untouched: the plan block carries real content and the
// others stay small.
func issueToAgent(issue forges.Issue) agent.Issue {
	return agent.Issue{
		Number: issue.Number,
		Title:  issue.Title,
		URL:    issue.HTMLURL,
		Body:   stripManagedSection(issue.Body, timelineMarker),
	}
}

// refreshAndSummarize re-reads issue n and refreshes the managed blocks on
// its body: the collapsed agentloop:timeline block and the AgentLoop UI link.
// A GetIssue failure is swallowed: the caller has already committed the state
// transition, and the on-issue refresh is best-effort bookkeeping.
//
// This is a per-transition refresh; the final "wait-state block at the very
// top" placement (#591) is owned by the per-tick syncWaitStateForOpenIssues
// sweep, which force-tops the agentloop:waitstate block above the UI-link
// block this call writes. The transient mid-tick ordering here does not
// matter — the sweep runs once near the end of every tick and settles it.
//
// Since #900 the sweep is also the authoritative writer of the UI-link
// block; this per-transition refresh is an accelerator that lands the block
// on the same tick as the state change instead of waiting for the next sweep.
func (r *Runner) refreshAndSummarize(ctx context.Context, n int) {
	refreshed, err := r.Tracker.GetIssue(ctx, n)
	if err != nil {
		return
	}
	_ = r.syncTimelineSection(ctx, &refreshed)
	_ = r.syncIssueUILink(ctx, refreshed)
}

// writeRunPrompt renders body + issue into a prompt, writes it under runDir
// and returns its absolute path. acpx runs with cwd set to the clone, so the
// prompt path must be absolute — both for argv (the lock Match below uses the
// same string) and so it resolves outside the clone.
//
// allowed is the loop's allowlist (Config.AllowedAuthors); it is named in the
// prompt's trust note (agent.TrustNote).
func writeRunPrompt(runDir, body string, issue forges.Issue, allowed []string) (string, error) {
	promptText := agent.RenderPrompt(body, issueToAgent(issue)) + agent.TrustNote(allowed)
	promptPath, err := agent.WritePrompt(runDir, promptText)
	if err != nil {
		return "", err
	}
	return filepath.Abs(promptPath)
}

// ciFixBody is the CI-fix instruction shared by the CI-gate relaunch
// (relaunchForCIFix in loop.go) and the auto-merge CI-fix relaunch
// (pollAutoMergeOne in automerge.go). Hoisted to one place so the two paths
// cannot drift out of sync.
func ciFixBody(pr *tracker.PR) string {
	return fmt.Sprintf(
		"CI failed on the pull request you opened (%s, branch %s). "+
			"Inspect the failing checks, fix the code on the same branch and push. "+
			"Use the GitHub CLI (e.g. `gh run view <run-id> --log-failed`) to read the failure log.",
		pr.HTMLURL, pr.Head)
}

// conflictFixBody is the merge-conflict-fix instruction shared by the
// conflict-fix relaunch (relaunchForConflictFix in loop.go) and the
// auto-merge conflict-fix relaunch (pollAutoMergeOne in automerge.go).
// Hoisted to one place so the two paths cannot drift out of sync.
func conflictFixBody(pr *tracker.PR, base string) string {
	return fmt.Sprintf(
		"Your pull request (%s, branch %s) is no longer mergeable into %s — it has a merge "+
			"conflict with the base branch, or the forge has been unable to compute mergeability "+
			"after repeated polls. Merge the base branch INTO your PR branch (do not rebase), "+
			"resolve any conflicts, commit the merge and push to the same branch with a plain "+
			"`git push` (no force). The push also forces the forge to recompute mergeability. "+
			"Exit when the push has landed.",
		pr.HTMLURL, pr.Head, base)
}

// rateLimitAccountRE matches the " (account: <email>)" suffix that
// ParseResult appends to a rate_limit ErrorMessage (see
// internal/agent/result.go). The account email identifies the operator's
// Claude account and must not appear in public issue comments — finishOne
// strips it before posting the cooldown notification and links to the
// AgentLoop UI for the operator-visible details instead. See issue #574.
var rateLimitAccountRE = regexp.MustCompile(`\s*\(account: [^)]+\)`)

// rateLimitMessage returns the Anthropic quota error text with the private
// "(account: <email>)" suffix stripped, ready to persist in cooldown.json and
// surface verbatim in the Web UI banner (issue #1145). The account email is an
// operator secret (see rateLimitAccountRE) and must not travel with the
// message.
func rateLimitMessage(res agent.Result) string {
	return strings.TrimSpace(rateLimitAccountRE.ReplaceAllString(res.ErrorMessage, ""))
}

// rateLimitMaxWait guards against a malformed or poisoned reset time in a
// parsed Anthropic quota error: the parser rolls forward by 24h when the
// named clock time is at or before now (see agent.RateLimitReset), so a
// slightly-in-the-past reset would otherwise pause the loop for nearly a
// day. Six hours is longer than any real reset window we have observed
// (typical resets are minutes to a few hours out) and still short enough
// that a malformed value cannot silently strand the fleet.
const rateLimitMaxWait = 6 * time.Hour

// weeklyRateLimitMaxWait is the guard-rail for a parsed weekly-limit reset
// (issue #1145). Anthropic's weekly cap resets on a named calendar date that
// is legitimately days out, so the 6h hourly cap would clamp it and burn a
// worker slot retrying against a still-closed window for days. A weekly window
// is at most seven days; eight days bounds a malformed date without truncating
// a genuine week-out reset.
const weeklyRateLimitMaxWait = 8 * 24 * time.Hour

// rateLimitWait classifies a failed agent result as an Anthropic quota error
// and returns when the quota is expected to reset. It accepts both signals
// acpx may surface: an explicit error.data.errorKind == "rate_limit", or a
// message text containing the "resets <H>(:MM)? (am|pm) (UTC)" tail. Older
// acpx builds (and bare-Claude-API code paths) only set the message text,
// so detecting on text alone is required — otherwise the run would fall
// through to fail() and the issue would be escalated to NeedSupervisor for
// a transient quota event. See issue #126.
//
// When the message parses to a concrete reset time, trust it (guarded by
// rateLimitMaxWait against a malformed value). Capping every parsed reset
// at 30 minutes — the pre-#935 behaviour — burned an entire worker slot on
// a retry storm against the same closed window until wall-clock finally
// passed the true reset: 36 of 81 runs in the 2026-07-15..19 window were
// wasted retries against Anthropic quotas whose real reset was hours away.
// See issue #935.
// The returned scope classifies the quota (agent.RateLimitScopeWeekly for the
// multi-day weekly cap, empty for the hourly / extra-usage limit) so the
// cooldown record — and the banner it feeds — can name which limit was hit
// (issue #1145). A weekly reset uses a wider guard-rail (weeklyRateLimitMaxWait)
// since its named date is legitimately days out.
func rateLimitWait(res agent.Result, now time.Time) (time.Time, string, bool) {
	scope := agent.RateLimitScope(res.ErrorMessage)
	if t, ok := agent.RateLimitReset(res.ErrorMessage, now); ok {
		maxWait := rateLimitMaxWait
		if scope == agent.RateLimitScopeWeekly {
			maxWait = weeklyRateLimitMaxWait
		}
		if maxUntil := now.Add(maxWait); t.After(maxUntil) {
			t = maxUntil
		}
		return t, scope, true
	}
	if res.ErrorKind == "rate_limit" {
		// Explicit classification but no parseable reset time: fall back to
		// a conservative 30-minute wait so the loop still pauses instead of
		// escalating.
		return now.Add(30 * time.Minute), scope, true
	}
	return time.Time{}, "", false
}

// rateLimitVerdict is the outcome of classifying a failed run as an Anthropic
// quota event: when the quota is expected to reset, which quota it was, and the
// message to record on the cooldown (and render in the banner).
type rateLimitVerdict struct {
	Until   time.Time
	Scope   string
	Message string

	// FromStderr reports that the quota error was found on the run's stderr
	// tail rather than in the parsed result. The run dir then holds the only
	// copy of that evidence, so finishOne must not prune it.
	FromStderr bool
}

// rateLimitFailure classifies a failed run as an Anthropic quota event, testing
// the parsed result first and — only for a result whose cause can only be on
// stderr (agent.CauseOnlyOnStderr) — the run's stderr tail second.
//
// The stderr fallback mirrors authFailure, for the same reason: acpx reports a
// session that failed to *start* as the generic "Session queue owner failed to
// start" wrapper, and the quota error itself reaches only the agent's stderr.
// rateLimitWait sees just the wrapper, so before this the run fell through to
// the transient branch — which matches that wrapper (see agent.transientErrorRE)
// and retries against a wall that will not move until the quota resets, burning
// the issue's whole restart budget and then escalating to NeedSupervisor for a
// condition that clears itself (issue #792).
//
// Order of classification in finishOne, which this must not disturb: authFailure
// first, then this, then the transient retry. Auth wins the tie deliberately —
// a dead fleet credential blocks every loop and is the diagnosis an operator can
// act on, whereas a quota park would hide it behind a timer. Do NOT restate this
// as "prefer whichever classification self-clears": #801 recorded that reasoning
// as inverted by the facts, and the code does not implement it.
func rateLimitFailure(res agent.Result, runDir string, now time.Time) (rateLimitVerdict, bool) {
	if until, scope, ok := rateLimitWait(res, now); ok {
		return rateLimitVerdict{Until: until, Scope: scope, Message: rateLimitMessage(res)}, true
	}
	if !agent.CauseOnlyOnStderr(res) {
		return rateLimitVerdict{}, false
	}
	stderr, _ := stderrTailText(runDir)
	line := agent.RateLimitLine(stderr, now)
	if line == "" {
		return rateLimitVerdict{}, false
	}
	// Re-run the same classifier over the one stderr line that matched, so the
	// reset time and the max-wait guard-rail are derived by the same code as a
	// result-carried quota error. The scope is read off that line alone rather
	// than the whole tail: scoping wide is what lengthens the park (weekly
	// allows an 8-day wait vs. the hourly 6h), so a stray "weekly limit" string
	// elsewhere in 16 KiB of stderr must not be able to extend it. Every quota
	// message Anthropic emits carries the wording and the reset on one line.
	quoted := agent.Result{ErrorMessage: line}
	until, scope, ok := rateLimitWait(quoted, now)
	if !ok {
		return rateLimitVerdict{}, false
	}
	return rateLimitVerdict{Until: until, Scope: scope, Message: rateLimitMessage(quoted), FromStderr: true}, true
}

// isPureRateLimit reports whether a rate-limit-classified result carries no
// billable work — no input/output tokens consumed and no reported cost. Its
// per-run directory is then pure clutter (an ACP handshake plus one error
// message that is already recorded in cooldown.json), so finishOne drops the
// dir instead of writing run-stats.json against it. A run that spent tokens
// before erroring keeps its dir so the cost is auditable. See issue #940.
func isPureRateLimit(res agent.Result) bool {
	return res.InputTokens == 0 && res.OutputTokens == 0 && res.CostUSD == 0
}

// cooldownReasonAuth marks a cooldown created because the Claude subscription
// token failed to authenticate (issue #733). The eligibility check auto-clears
// this reason once the credentials on disk have actually changed — i.e. an
// operator re-authenticated — so a Web UI reconnect resumes parked loops
// without waiting for the timed backstop to elapse.
const cooldownReasonAuth = "auth"

// cooldownFile is the on-disk shape of the loop's cooldown record.
// Reason is optional: legacy files that only carry Until are rate-limit
// cooldowns and stay effective until Until elapses.
type cooldownFile struct {
	Until  time.Time `json:"until"`
	Reason string    `json:"reason,omitempty"`

	// Creds fingerprints the Claude OAuth token that was on disk when an
	// auth hold was recorded (see setAuthCooldown). The hold releases when
	// the fingerprint changes, which is the only reliable evidence that
	// someone re-authenticated. Empty on rate-limit cooldowns and on legacy
	// auth files written before issue #794.
	Creds string `json:"creds,omitempty"`

	// Scope classifies a rate-limit cooldown's Anthropic quota:
	// agent.RateLimitScopeWeekly for the multi-day weekly cap, empty for the
	// hourly / extra-usage limit (and for auth / legacy cooldowns). Surfaced
	// through the agent-quota API so the banner heading can distinguish a
	// week-long park from a short hourly one (issue #1145).
	Scope string `json:"scope,omitempty"`

	// Message is the original Anthropic quota error text (account suffix
	// stripped), e.g. "You've hit your weekly limit · resets Aug 24, 3pm
	// (Europe/Berlin)". Shown verbatim in the banner so an operator sees
	// exactly what Claude reported rather than only our derived countdown
	// (issue #1145). Empty on auth / legacy cooldowns.
	Message string `json:"message,omitempty"`

	// Detail is the sanitized error the failing run reported when the auth
	// hold was armed (see setAuthCooldown). The Web UI surfaces it verbatim
	// so the banner describes what actually happened — the classifier does
	// not distinguish an expired token from a revoked one or a 401 from any
	// other authentication_failed, so the copy must not either (issue #1163).
	// Empty on rate-limit cooldowns and on legacy auth files.
	Detail string `json:"detail,omitempty"`

	// Mode records which Claude credential the fleet was authenticated with
	// when an auth hold was armed: agent.ClaudeCredentialModeOAuth,
	// …SetupToken or …OperatorEnv (issue #1352). It is persisted rather than
	// re-derived at render time so cooldownSkipReason can name the remediation
	// that actually applies — and so the reason stays truthful if the mode has
	// changed since the hold armed. Empty on rate-limit cooldowns and on auth
	// files written before the field existed, which read as OAuth mode (the
	// only mode that existed then). A model-proxy hold records
	// agent.ClaudeCredentialModeModelProxy.
	Mode string `json:"mode,omitempty"`

	// Kind tells the two model-proxy holds apart: modelProxyKindAuth (the
	// provider refused the key) or modelProxyKindCredit (no credit) (#1591).
	// Empty on every other cooldown.
	Kind string `json:"kind,omitempty"`
}

func (r *Runner) cooldownPath() string {
	return filepath.Join(filepath.Dir(r.IssuesDir), "cooldown.json")
}

func (r *Runner) readCooldown() (cooldownFile, error) {
	data, err := os.ReadFile(r.cooldownPath())
	if errors.Is(err, os.ErrNotExist) {
		return cooldownFile{}, nil
	}
	if err != nil {
		return cooldownFile{}, err
	}
	var cd cooldownFile
	if err := json.Unmarshal(data, &cd); err != nil {
		return cooldownFile{}, err
	}
	return cd, nil
}

// getCooldown returns the effective cooldown expiry, auto-clearing an
// auth-reason cooldown once an operator has re-authenticated. A zero value
// means the loop is free to dispatch.
//
// Releasing on "the credentials file reports an unexpired token" (the issue
// #733 rule) was wrong, and is what made #794 pathological: a revoked token
// keeps its future expiresAt on disk, so the hold was cleared on the very next
// tick, the loop redispatched, acpx failed with "agent needs reconnect" again,
// and handleAuthHold posted another park comment — roughly one every 19s, for
// as long as the token stayed bad.
//
// The hold now releases only when the token on disk has actually CHANGED since
// the failure (and is unexpired). A reconnect writes a new token, so that is
// exactly the operator action we want to resume on; a revoked-but-unexpired
// token keeps the same fingerprint and the loop stays parked, which is what
// makes the Web UI banner meaningful rather than a value that flickers off a
// tick after it appears.
//
// Note (#801): this rule is only safe because an auth hold now requires a
// genuine 401. While acpx's "agent needs reconnect" banner still counted as an
// auth error, this same rule made re-authentication actively counterproductive
// — the new token changed the fingerprint, released the hold, the loop
// redispatched into the same non-auth failure and re-parked. Anything that
// widens what may arm an auth hold has to be weighed against that.
//
// Legacy auth cooldowns written before #794 carry no fingerprint; treat them
// under the old rule so an in-flight hold from a previous binary still
// releases on reconnect instead of pinning the loop until the backstop.
func (r *Runner) getCooldown() (time.Time, error) {
	cd, err := r.getCooldownFile()
	if err != nil {
		return time.Time{}, err
	}
	return cd.Until, nil
}

// getCooldownFile returns the active cooldown, auto-releasing a resolved auth
// hold (credentials replaced + unexpired) exactly as getCooldown does. Callers
// that only need the deadline use getCooldown; eligible reads the whole record
// so it can name the cause (auth vs quota) in the skip reason.
func (r *Runner) getCooldownFile() (cooldownFile, error) {
	cd, err := r.readCooldown()
	if err != nil {
		return cooldownFile{}, err
	}
	if (cd.Reason == cooldownReasonAuth && r.authHoldReleased(cd)) || modelProxyHoldReleased(cd) {
		if err := r.clearCooldown(); err != nil {
			return cooldownFile{}, err
		}
		cd = cooldownFile{}
	}
	// A parked capability probe pauses dispatch like a cooldown (issue #1481).
	// The later deadline wins, so a long quota cooldown is never shortened.
	probe, err := r.probeHoldCooldown()
	if err != nil {
		return cooldownFile{}, err
	}
	if probe.Until.After(cd.Until) {
		return probe, nil
	}
	return cd, nil
}

// cooldownSkipReason renders the eligibility skip reason for a loop parked in
// cooldown, naming the CAUSE and its remediation so the skip log points at the
// fix instead of only a timestamp. The auth case is the one that silently
// wedges a whole fleet (an expired/signed-out Claude token), so it spells out
// the reconnect path — the exact signal that was buried in cooldown spam.
func cooldownSkipReason(cd cooldownFile) string {
	until := cd.Until.Format(time.RFC3339)
	switch {
	case cd.Reason == cooldownReasonProbeDown:
		return fmt.Sprintf("loop parked by a failing capability probe — %s. Fix the environment the probe "+
			"checks; the loop auto-resumes once a run passes the probes (re-probe at %s)", cd.Detail, until)
	case cd.Reason == cooldownReasonAuth:
		detail := cd.Detail
		if detail == "" {
			detail = "the Claude subscription is signed out or its token expired"
		}
		return fmt.Sprintf("loop parked by a Claude auth hold — %s. %s; the loop "+
			"auto-resumes once the credential is valid again (backstop %s)",
			detail, cooldownAuthRemediation(cd.Mode), until)
	case cd.Reason == cooldownReasonModelProxy:
		return fmt.Sprintf("loop parked by a model-proxy hold — %s: %s. %s (backstop %s)",
			modelProxyHoldTitle(cd.Kind), cd.Detail, modelProxyRemediation(cd.Kind), until)
	case cd.Message != "" || cd.Scope != "":
		// A quota cooldown, reached only when Reason != auth. Message can be
		// empty when the hit was classified by errorKind alone (rateLimitWait
		// fallback) yet still carry a Scope, so key on either and append Claude's
		// text only when present rather than a dangling ": ".
		scope := cd.Scope
		if scope == "" {
			scope = "hourly/extra-usage"
		}
		reason := fmt.Sprintf("loop in Anthropic-quota cooldown (%s) until %s", scope, until)
		if cd.Message != "" {
			reason += ": " + cd.Message
		}
		return reason
	default:
		return fmt.Sprintf("loop is in cooldown until %s", until)
	}
}

// authHoldRemediation is the operator action that clears a fleet auth hold in
// credential mode mode, for the one loud log line the hold arms with.
//
// Mode-awareness is not cosmetic. In setup-token mode `claude auth login`
// rewrites .credentials.json, which a live CLAUDE_CODE_OAUTH_TOKEN outranks
// (Claude Code's documented precedence), so an operator who followed the OAuth
// copy would complete the whole reconnect flow and remain parked — with no hint
// why. An unknown/empty mode reads as OAuth: that is what every cooldown
// written before issue #1352 means.
func authHoldRemediation(mode string) string {
	if mode == agent.ClaudeCredentialModeSetupToken {
		return `Rotate the long-lived Claude setup-token: run "claude setup-token" on a machine with a browser, ` +
			`then paste the new token into "Reconnect Claude" in the AgentLoop UI`
	}
	return `Reconnect Claude in the AgentLoop UI, or run "claude auth login --claudeai" in the worker HOME`
}

// cooldownAuthRemediation is authHoldRemediation phrased for the per-loop
// eligibility skip reason the Web UI renders. Same switch, same reason it has
// to be a switch; the wording differs only because this one appears mid
// sentence.
func cooldownAuthRemediation(mode string) string {
	if mode == agent.ClaudeCredentialModeSetupToken {
		return "Rotate the long-lived setup-token: run `claude setup-token`, then paste the new token " +
			"into Reconnect Claude in the AgentLoop UI"
	}
	return "Reconnect via the AgentLoop UI (Reconnect Claude) or `claude auth login --claudeai` in the worker HOME"
}

// authHoldReleased reports whether the auth hold recorded in cd is over: the
// credentials must be unexpired AND different from the ones that failed. The
// rule lives in agent.AuthHoldReleased so the Web UI banner reader applies
// exactly the same test (issue #1163).
func (r *Runner) authHoldReleased(cd cooldownFile) bool {
	return agent.AuthHoldReleased(os.Getenv("HOME"), r.now(), cd.Creds)
}

// authEpisode identifies the current auth event by the credentials on disk:
// two auth failures belong to the same event exactly when they are failing
// against the same token. Used as the idempotency key for the park comment and
// the supervisor notification (issue #799), which is why an unreadable
// credentials file collapses to a single "unknown" episode rather than a fresh
// one each time — repeating the notification is the failure mode being fixed.
func (r *Runner) authEpisode() string {
	return authEpisodeOf(cooldownFile{Creds: agent.CredentialsFingerprint(os.Getenv("HOME"))})
}

// authEpisodeOf reports the auth episode a recorded cooldown belongs to. A
// legacy auth hold written before #794 carries no fingerprint and reads as
// "unknown", so it matches the unknown-credentials episode instead of forcing
// a comment on the next park.
func authEpisodeOf(cd cooldownFile) string {
	if cd.Creds == "" {
		return "unknown"
	}
	return cd.Creds
}

// setRateLimitCooldown records an Anthropic-quota cooldown, carrying the quota
// scope and the original error text so the Web UI banner can name which limit
// was hit and echo Claude's own message (issue #1145).
func (r *Runner) setRateLimitCooldown(until time.Time, scope, message string) error {
	return r.writeCooldown(cooldownFile{Until: until, Scope: scope, Message: message})
}

// setAuthCooldown records a fleet-wide auth-hold cooldown (issue #733),
// fingerprinting the credentials that just failed so the hold survives until
// they are replaced (issue #794). detail is the sanitized failure the run
// reported, carried through so the Web UI banner can quote it (issue #1163).
// The backstop until value bounds the wait if nobody ever reconnects.
//
// Note on soundness (issue #1162): finishOne guards entry to handleAuthHold by
// asserting credentials mtime <= run start time. Because any mid-flight
// reconnect bypasses the hold, the credentials on disk here are provably
// unchanged since the run began, ensuring the recorded fingerprint accurately
// reflects the credential that actually failed.
// mode is the credential mode observed when the hold armed, carried so the
// skip reason can name the remediation that applies (issue #1352).
func (r *Runner) setAuthCooldown(until time.Time, detail, mode string) error {
	return r.writeCooldown(cooldownFile{
		Until:  until,
		Reason: cooldownReasonAuth,
		Creds:  agent.CredentialsFingerprint(os.Getenv("HOME")),
		Detail: detail,
		Mode:   mode,
	})
}

// authHoldDetailMax caps the persisted failure message so a runaway stderr tail
// cannot bloat cooldown.json or the banner. One line, generously sized.
const authHoldDetailMax = 300

// authHoldDetail normalizes a failure message for storage on the cooldown and
// display in the Web UI banner: collapsed to a single line and truncated. It is
// already account-stripped by the caller; acpx session banners are stripped so
// a cosmetic "agent starting" line never masquerades as the failure.
func authHoldDetail(msg string) string {
	msg = strings.TrimSpace(stripAcpxSessionBanner(msg))
	msg = strings.Join(strings.Fields(msg), " ")
	if r := []rune(msg); len(r) > authHoldDetailMax {
		msg = strings.TrimSpace(string(r[:authHoldDetailMax])) + "…"
	}
	return msg
}

func (r *Runner) writeCooldown(cd cooldownFile) error {
	data, err := json.Marshal(cd)
	if err != nil {
		return err
	}
	return os.WriteFile(r.cooldownPath(), data, 0o644)
}

func (r *Runner) clearCooldown() error {
	err := os.Remove(r.cooldownPath())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// effectiveCooldown returns the currently active loop-wide cooldown as a
// waitStateCooldown snapshot for the wait-state chip renderer (#916). A zero
// value means "no active cooldown" and covers three cases:
//
//   - no cooldown file on disk;
//   - a cooldown whose until-timestamp is in the past;
//   - an auth-reason cooldown that authHoldReleased already reports as
//     resolved (an operator reconnect that has not yet triggered
//     getCooldown's on-disk clear).
//
// Read errors are logged and collapse to the zero value so a corrupt cooldown
// file can never blank the wait-state block on every open issue in the loop.
func (r *Runner) effectiveCooldown(ctx context.Context) waitStateCooldown {
	cd, err := r.readCooldown()
	if err != nil {
		slog.WarnContext(ctx, "read cooldown for wait-state chip", "component", "loop", "loop", r.Repo.Name, "err", err)
		cd = cooldownFile{}
	}
	if (cd.Reason == cooldownReasonAuth && r.authHoldReleased(cd)) || modelProxyHoldReleased(cd) {
		cd = cooldownFile{}
	}
	if cd.Until.IsZero() || !r.now().Before(cd.Until) {
		cd = cooldownFile{}
	}
	// The chip follows the armed hold, not its backstop: a loop waiting for its
	// re-probe is still parked.
	if h, armed, err := r.activeProbeHold(); err != nil {
		slog.WarnContext(ctx, "read probe hold for wait-state chip", "component", "loop", "loop", r.Repo.Name, "err", err)
	} else if armed && cd.Until.IsZero() {
		cd = cooldownFile{Until: h.Until, Reason: cooldownReasonProbeDown, Detail: h.Detail}
	}
	if cd.Until.IsZero() {
		return waitStateCooldown{}
	}
	return waitStateCooldown{Until: cd.Until, Reason: cd.Reason, Kind: cd.Kind}
}

func (r *Runner) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// noteForgeRateLimit records a forge rate-limit hit. The poll loops degrade
// the affected call to "wait next tick" instead of failing the whole tick, so
// this is the only place the event is observable to operators. A single
// structured log line per prompt is enough — the reset time is advisory.
//
// When r.RateLimits is wired, the hit is also published to the daemon-wide
// in-memory tracker so the Web UI banner + per-loop detail render without
// requiring any forge write (issue #511).
//
// The OnForgeRateLimit hook is used by tests to assert the rate-limit branch
// fired without touching log output.
func (r *Runner) noteForgeRateLimit(promptName string, issue int, op string, resetAt time.Time, kind tracker.RateLimitKind) {
	if r.stats != nil {
		r.stats.forgeRateLimited++
	}
	if r.OnForgeRateLimit != nil {
		r.OnForgeRateLimit(promptName, issue, op, resetAt)
	}
	if r.RateLimits != nil {
		r.RateLimits.Note(ratelimits.State{
			Loop:         r.Repo.Name,
			Repo:         r.Repo.Config.RepoURL,
			Kind:         toRateLimitsKind(kind),
			LimitedUntil: resetAt,
			ObservedAt:   r.now(),
		})
	}
	var when string
	if resetAt.IsZero() {
		when = "unknown"
	} else if d := time.Until(resetAt); d > 0 {
		when = fmt.Sprintf("in %s", d.Round(time.Second))
	} else {
		when = "now"
	}
	if issue != 0 {
		slog.Warn("forge rate-limited; waiting until next tick",
			"component", "loop", "prompt", promptName, "issue", issue, "op", op, "reset", when)
	} else {
		slog.Warn("forge rate-limited; waiting until next tick",
			"component", "loop", "prompt", promptName, "op", op, "reset", when)
	}
}

// noteForgeAuthFailure records a forge-token 401 for this loop: it bumps the
// metric (every tick, so the outage window is provable after the fact) and
// publishes the unauthorized state to the Web UI banner. The log line and the
// supervisor notification fire only on the reachable→unauthorized transition
// so an ongoing outage yields one clear line per episode, not one per tick
// (issue #973).
func (r *Runner) noteForgeAuthFailure(ctx context.Context, op string, expiry time.Time) {
	if r.Metrics != nil {
		r.Metrics.IncForgeAuthFailure(r.Repo.Name, "401")
	}
	first := false
	if r.ForgeAuth != nil {
		first = r.ForgeAuth.NoteFailure(r.Repo.Name, r.Repo.Config.RepoURL, expiry, r.now())
	}
	if !first {
		return
	}
	slog.ErrorContext(ctx, "forge token unauthorized; skipping tick until it is rotated",
		"component", "loop", "loop", r.Repo.Name, "op", op)
	if r.Notifier != nil {
		title := fmt.Sprintf("[%s] forge token unauthorized", r.Repo.Name)
		body := fmt.Sprintf(
			"agentloop: the forge token for repo %s is being rejected with HTTP 401 — it is invalid, revoked or expired. "+
				"Every loop using this token is stalled until it is rotated. See the AgentLoop UI for details.",
			r.Repo.Name)
		if err := r.Notifier.Notify(ctx, title, body); err != nil {
			slog.ErrorContext(ctx, "forge-auth notify failed", "component", "loop", "loop", r.Repo.Name, "err", err)
		}
	}
}

// noteForgeAuthOK records that the forge token is reachable, clearing any prior
// unauthorized banner and refreshing the token expiry (when the forge reported
// one) so the SPA can warn ahead of an approaching expiry (issue #973). The
// recovery is logged once, on the unauthorized→reachable transition.
func (r *Runner) noteForgeAuthOK(ctx context.Context) {
	if r.ForgeAuth == nil {
		return
	}
	var expiry time.Time
	if fe, ok := r.Tracker.(interface {
		ForgeTokenExpiry() (time.Time, bool)
	}); ok {
		if exp, has := fe.ForgeTokenExpiry(); has {
			expiry = exp
		}
	}
	if recovered := r.ForgeAuth.NoteOK(r.Repo.Name, r.Repo.Config.RepoURL, expiry, r.now()); recovered {
		slog.InfoContext(ctx, "forge token access restored", "component", "loop", "loop", r.Repo.Name)
	}
}

// markIssuesBlocked records a per-issue "why is nothing happening" reason on
// every existing NNNN.meta directory in the loop's issues dir (#552). Called
// when a tick-wide failure (notably a forge rate-limit on the input-label
// ListIssuesByLabel call) prevents the loop from making progress on any
// issue. The Web UI surfaces this as a per-row status badge so the operator
// can tell a stuck loop apart from an idle one — the per-loop rate-limit
// banner already explains the cause, but the badge anchors the explanation
// to each individual row (including issues that were only stubbed by the
// webhook layer and never adopted by a tick).
//
// until is the wall-clock time at which the block is expected to lift, or
// the zero value when unknown. Errors are logged and otherwise ignored:
// failure to record the block reason must not gate the loop's recovery.
func (r *Runner) markIssuesBlocked(reason, detail string, until time.Time) {
	entries, err := os.ReadDir(r.IssuesDir)
	if errors.Is(err, fs.ErrNotExist) {
		return
	}
	if err != nil {
		slog.Error("mark issues blocked: read issues dir failed", "component", "loop", "loop", r.Repo.Name, "dir", r.IssuesDir, "err", err)
		return
	}
	b := meta.Blocked{Reason: reason, Detail: detail, Until: until, ObservedAt: r.now()}
	for _, e := range entries {
		if !e.IsDir() || !strings.HasSuffix(e.Name(), metaSuffix) {
			continue
		}
		st := meta.New(filepath.Join(r.IssuesDir, e.Name()))
		if err := st.WriteBlocked(b); err != nil {
			slog.Error("write blocked.json failed", "component", "loop", "loop", r.Repo.Name, "dir", e.Name(), "err", err)
		}
	}
}

func (r *Runner) crashWatch() time.Duration {
	if r.CrashWatch > 0 {
		return r.CrashWatch
	}
	return defaultCrashWatch
}

func (r *Runner) crashPoll() time.Duration {
	if r.CrashPoll > 0 {
		return r.CrashPoll
	}
	return defaultCrashPoll
}

func (r *Runner) cloneDir(n int) string {
	return filepath.Join(r.IssuesDir, strconv.Itoa(n))
}

func (r *Runner) metaDir(n int) string {
	return filepath.Join(r.IssuesDir, strconv.Itoa(n)+metaSuffix)
}

// cloneCacheDir is the shared local clone of headBranch used as a seed for
// per-issue clones, sibling of IssuesDir (so it survives clone cleanup and is
// not mistaken for an issue directory).
func (r *Runner) cloneCacheDir() string {
	return filepath.Join(filepath.Dir(r.IssuesDir), "clone-cache")
}

// ensureClone makes the per-issue clone for issue n exist on headBranch. New
// clones are seeded from the shared local cache via "git clone --local"
// instead of re-pulling the full history from the forge for every issue
// (issue #94). The cache itself is refreshed once per tick.
func (r *Runner) ensureClone(ctx context.Context, n int) error {
	if err := r.ensureCloneCache(ctx); err != nil {
		return err
	}
	return clone.SeedFromCache(ctx, r.Repo.Config.RepoURL, r.Repo.Config.HeadBranch, r.cloneCacheDir(), r.cloneDir(n), r.HelperCmd)
}

// ensureCloneAtSHA is ensureClone plus a post-seed mirror-lag check: after the
// per-issue clone is materialised, expectedSHA must be present in its object
// database. Callers in the PR-feedback / auto-merge paths already know the
// PR's resolved head SHA (issue #449); the cache-level check in
// ensureCloneCache only covers headBranch. An empty expectedSHA falls back to
// the cache-level guarantee.
func (r *Runner) ensureCloneAtSHA(ctx context.Context, n int, expectedSHA string) error {
	if err := r.ensureClone(ctx, n); err != nil {
		return err
	}
	return r.verifyCloneAtSHA(ctx, r.Repo.Config.RepoURL, r.Repo.Config.HeadBranch, r.cloneDir(n), expectedSHA)
}

// ensureCloneCache refreshes (or creates) the per-loop shared clone of
// headBranch. The result is memoised across the tick so the forge is
// contacted at most once per tick regardless of how many per-issue clones
// are seeded from it.
//
// After a successful Ensure, the tracker's BranchHeadSHA is consulted and the
// cache is required to contain that commit; otherwise an errMirrorLag is
// memoised so every per-issue ensureClone in this tick fails consistently and
// the agent is not dispatched on a stale checkout (issue #449). A
// BranchHeadSHA error is treated as "unknown" and skips the check, matching
// the existing trackers that may transiently rate-limit; the cache itself is
// still refreshed so the next tick has the freshest checkout we could obtain.
func (r *Runner) ensureCloneCache(ctx context.Context) error {
	if r.cloneCacheReady {
		return r.cloneCacheErr
	}
	r.cloneCacheReady = true
	if err := clone.Ensure(ctx, r.Repo.Config.RepoURL, r.Repo.Config.HeadBranch, r.cloneCacheDir(), r.HelperCmd); err != nil {
		r.cloneCacheErr = err
		return err
	}
	sha, err := r.Tracker.BranchHeadSHA(ctx, r.Repo.Config.HeadBranch)
	if err != nil {
		slog.WarnContext(ctx, "BranchHeadSHA failed; skipping mirror-lag check this tick",
			"component", "loop", "loop", r.Repo.Name, "branch", r.Repo.Config.HeadBranch, "err", err)
		return nil
	}
	if err := r.verifyCloneAtSHA(ctx, r.Repo.Config.RepoURL, r.Repo.Config.HeadBranch, r.cloneCacheDir(), sha); err != nil {
		if isMirrorLag(err) {
			slog.ErrorContext(ctx, "clone cache verification failed: mirror lag", "component", "loop", "loop", r.Repo.Name, "err", err)
		}
		r.cloneCacheErr = err
		return err
	}
	return nil
}

func (r *Runner) store(n int) *meta.Store {
	return meta.New(r.metaDir(n))
}

// chatStoreFor returns the per-issue chat thread store (issue #851). The
// underlying directory is created lazily on first write.
func (r *Runner) chatStoreFor(n int) *chatStore {
	return newChatStore(r.metaDir(n))
}

// latestRunName returns the bare directory name of the most recent run under
// st, or "" when there is none yet. The resume paths capture it BEFORE
// CreateRun so the resume comment can link to the run that produced the state
// being resumed alongside the fresh run it just created (issue #587).
func latestRunName(st *meta.Store) string {
	if dir, ok, _ := st.LatestRunDir(); ok {
		return filepath.Base(dir)
	}
	return ""
}

// isMergeFixActive reports whether issue n carries the mergeFixActiveKey
// marker. start() uses this to exclude post-PR healing relaunches from the
// coding Concurrency count so the two lanes are accounted independently
// (issue #274). A missing or unreadable marker means "not a merge-fix",
// which is the safe default (coding lane).
func (r *Runner) isMergeFixActive(n int) bool {
	v, ok, err := r.store(n).Get(mergeFixActiveKey)
	if err != nil {
		return false
	}
	return ok && v != ""
}

// countMergeFixActive returns how many InProcessLabel issues currently
// occupy the merge-fix lane for prompt p. Called by relaunchSession /
// relaunchForCIFix before they move another OutputLabel/CIGateLabel issue
// back to InProcessLabel: a relaunch is held off when the count has hit
// p.MergeFixConcurrency so a thundering herd of rebase agents cannot all
// touch the same base branch at once.
func (r *Runner) countMergeFixActive(ctx context.Context, p *config.Prompt) (int, error) {
	issues, err := r.Tracker.ListIssuesByLabel(ctx, p.InProcessLabel, false)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, issue := range issues {
		if issue.State == "closed" || hasAny(issue, r.excluded()) {
			continue
		}
		if r.isMergeFixActive(issue.Number) {
			n++
		}
	}
	return n, nil
}

func (r *Runner) lockPath(n int) string {
	return filepath.Join(r.metaDir(n), lockFile)
}

// loginAllowed reports whether login is on the loop's allowlist (Usernames ∪
// BotUsernames), case-insensitively — see config.Config.AllowsLogin, which the
// Web UI uses too.
func (r *Runner) loginAllowed(login string) bool {
	return r.Repo.Config.AllowsLogin(login)
}

func (r *Runner) authorAllowed(issue forges.Issue) bool {
	return r.loginAllowed(issue.Author.Login)
}

func (r *Runner) excluded() []string {
	return append([]string{SupervisorLabel}, r.Repo.Config.ExclusionLabels...)
}
