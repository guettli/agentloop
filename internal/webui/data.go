// Package webui serves the AgentLoop Web UI.
//
// The UI is read-only with respect to agentloop state: it reads the v2 config
// DB (issue #661) for the repo set and repo-data/ (runtime meta directories)
// for tick state, but never moves labels or touches the issue tracker.
// Login uses WebAuthn (passkeys); a freshly registered passkey must be
// approved via the agentloop CLI before it can log in.
package webui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/guettli/agentloop/internal/agent"
	"github.com/guettli/agentloop/internal/clone"
	"github.com/guettli/agentloop/internal/config"
	"github.com/guettli/agentloop/internal/configdb"
	"github.com/guettli/agentloop/internal/lock"
	"github.com/guettli/agentloop/internal/loop"
	"github.com/guettli/agentloop/internal/meta"
)

// MetaSuffix mirrors internal/loop's NNNN.meta naming.
const MetaSuffix = ".meta"

// DefaultRunPageSize is how many runs the issue detail page renders on first
// paint. Issues that have been retried many times produce a long scroll
// otherwise (see #141), so older runs are kept one click away.
const DefaultRunPageSize = 5

// MaxRunPageSize bounds how many runs a single /runs partial request may
// return, so a hand-crafted URL cannot make the server read an unbounded
// number of run directories.
const MaxRunPageSize = 50

// DefaultIssuePageSize is how many issues the loop view loads on first paint.
// Loops with hundreds of issues otherwise blow out the first request and the
// initial render — older entries are reachable via "load more". See #508.
const DefaultIssuePageSize = 50

// MaxIssuePageSize bounds how many issues a single /issues request may return,
// so a hand-crafted URL cannot make the server materialise an unbounded number
// of NNNN.meta directories.
const MaxIssuePageSize = 200

// MaxRecentIssues caps the cross-loop "last issues" strip surfaced on the
// dashboard (issue #755). The SPA shows 7 rows collapsed and the rest behind
// a "…" expand — capping at 30 keeps the dashboard payload bounded while
// leaving room to see meaningful history without paging into per-loop views.
const MaxRecentIssues = 30

// DefaultRecentIssues is how many rows the dashboard shows collapsed. Also
// used as the server-side default when a caller omits the limit parameter.
const DefaultRecentIssues = 7

// runFailureTailBytes caps how many trailing bytes of stderr the per-run
// endpoint inlines into the response. A failed run posts its stderr to the
// UI so operators can diagnose an infra failure without a raw-file download
// (issue #602); the cap keeps a runaway log from ballooning the API body.
const runFailureTailBytes = 16 * 1024

// DefaultTokenStatsDays is the default look-back window for the per-loop token
// overview (issue #525). The timeline is zero-filled to this many UTC days so
// the chart always renders a full strip even on quiet loops.
const DefaultTokenStatsDays = 30

// MaxTokenStatsDays caps the per-loop token overview look-back so a
// hand-crafted URL cannot make the server bucket an unbounded number of days.
const MaxTokenStatsDays = 365

// MaxTopTokenIssues caps the "which issue used the most tokens" table on the
// per-loop token overview. Twenty rows fits one screen without scrolling and
// matches the issue-listing precedent.
const MaxTopTokenIssues = 20

// MaxTopCostRuns caps the "most expensive runs" leaderboard on the cross-loop
// per-run cost dashboard (issue #633). Fifty rows lets an operator scroll a
// week of noisy activity without paging.
const MaxTopCostRuns = 50

// MaxTopCostIssues caps the "top spender issues" table on the cross-loop
// per-run cost dashboard (issue #942). One row per (loop, issue); twenty rows
// fits one screen and matches the by-loop / by-phase leaderboard density.
const MaxTopCostIssues = 20

// RunCostInputPerMillionUSD is the assumed input-token price used to derive the
// estimated dollar cost surfaced on the per-run cost dashboard (issue #633).
// The default matches Anthropic's public Claude Sonnet 4 pricing so the number
// is a reasonable upper bound for typical agentloop runs; callers who mix
// models can post-scale in the UI. Kept as a var so an operator override could
// be wired in without a code change if it becomes worth doing.
var RunCostInputPerMillionUSD = 3.0

// RunCostOutputPerMillionUSD is the assumed output-token price. See
// [RunCostInputPerMillionUSD] for the same caveats around model mix.
var RunCostOutputPerMillionUSD = 15.0

// estimateRunCostUSD returns the assumed dollar cost of a run given its input /
// output token counts. The pricing model is intentionally simple: two flat
// per-million rates, no per-model breakdown. Runs whose token counts are zero
// yield 0 so an in-flight or infra-failed run does not perturb totals.
func estimateRunCostUSD(inputTokens, outputTokens int64) float64 {
	return float64(inputTokens)*RunCostInputPerMillionUSD/1_000_000 +
		float64(outputTokens)*RunCostOutputPerMillionUSD/1_000_000
}

// LoopView is one loops/REPO-NAME directory as the UI sees it.
type LoopView struct {
	Name    string
	RepoURL string
	Prompts []string

	// WebhookConfigured is true when the daemon's live webhook status
	// reports the loop's forge webhook is wired (auto-install succeeded).
	// False means forge webhooks cannot wake the tick engine for this
	// loop, so pickup latency degrades to the full `--interval`
	// safety-net tick — the SPA surfaces this as a banner on the per-loop
	// page and as a badge on the dashboard so an operator can spot a loop
	// running "blind" at a glance (issue #713).
	//
	// Sourced from Data.WebhookStatus. When the callback is not wired
	// (e.g. `agentloop serve` or a unit test), this defaults to true so
	// the SPA does not warn on a signal it cannot see.
	WebhookConfigured bool

	// WebhookReason carries the short human-readable reason
	// WebhookConfigured is false, e.g. "auto-install failed: …" or
	// "AGENTLOOP_WEBHOOK_SECRET unset on the daemon". Empty when
	// WebhookConfigured is true.
	WebhookReason string
}

// IssueView is the on-disk state of one issue's NNNN.meta directory, enriched
// with the issue's current forge-mirrored labels, title and body when a mirror
// is available (see Data.IssueMirror).
type IssueView struct {
	Number int
	Prompt string

	// Title is the issue's title as mirrored from the forge, or empty when no
	// mirror is available. The loop view surfaces it so each row is
	// identifiable without an extra click into the issue.
	Title string

	// Labels is the issue's current label set as mirrored from the forge, or
	// nil when no mirror is wired (e.g. `agentloop serve`, or a fresh pod
	// before the first ColdSync). The SPA uses it to show state-appropriate
	// action buttons instead of offering every transition.
	Labels []string

	// Body is the issue's current body markdown (the plan lives here), or empty
	// when no mirror is available. Sourced from the same mirror as Labels.
	// Only populated on the detail read: see readIssue's withBody.
	Body string

	// BodyPreview is the mirror's stored one-line reduction of Body, which is
	// what a loop-view row renders. Always populated when a mirror is wired,
	// including on the list read where Body is not (issue #1452).
	BodyPreview string

	// MirrorFetchedAt is when the forge mirror last refreshed this issue. Not
	// on the wire -- it exists so the SSE poller can fold it into its change
	// digest, which otherwise lost the ability to notice a body edit once the
	// body left the list read (issue #1452).
	MirrorFetchedAt string

	// Closed is true when the forge mirror reports the issue as closed. Left
	// false when no mirror is wired or the issue is not mirrored yet, so a
	// missing signal defaults to "open" (the previous behaviour). Sourced from
	// the same mirror as Labels — see Data.IssueMirror.
	Closed bool

	HasLock         bool
	LockLive        bool
	LockPID         int
	LockMatch       string
	LatestRun       string
	LatestRunStart  time.Time
	HasLatestRun    bool
	Result          *agent.Result
	RateLimitCount  int
	RateLimitMax    int
	RateLimitWindow time.Duration

	// IssueURL is the forge HTML URL for this issue (always set), built from
	// the loop's repoURL. The UI renders it so a reviewer can jump from the
	// row directly to the source-of-truth issue page on the forge.
	IssueURL string

	// PlanPRNumber / PlanPRURL are the plan PR (if one has been opened for
	// this issue). Read from per-issue meta written by the plan flow.
	PlanPRNumber int
	PlanPRURL    string

	// PlanPRState is the plan PR's current lifecycle state as mirrored from
	// the forge — "open", "closed" or "merged" — or empty when the mirror
	// has not seen it yet (no PR opened, mirror not wired, or PR not yet
	// synced). Sourced via Data.PRState. Surfaced next to the plan-PR link
	// in the SPA so a reviewer can tell at a glance whether the PR is still
	// open, has been merged or was closed unmerged (issue #926).
	PlanPRState string

	// CodePRNumber / CodePRURL are the code PR (if one has been discovered
	// for this issue). Read from per-issue meta written by the loop when it
	// resolves the PR via Tracker.FindPRByBranchPrefix.
	CodePRNumber int
	CodePRURL    string

	// CodePRState is the code PR's current lifecycle state as mirrored from
	// the forge — "open", "closed" or "merged" — or empty when the mirror
	// has not seen it yet. See PlanPRState. Sourced via Data.PRState.
	CodePRState string

	// CodePRCIStatus is the most recent CI verdict recorded for the code PR
	// by the CI-gate / auto-merge polls: "success", "failure", "pending" —
	// or empty when no verdict has been observed yet (no code PR, or the
	// polls have not run since the PR was opened). Surfaced next to the
	// code-PR link in the SPA so a reviewer can see at a glance whether CI
	// is running, green or failed (issue #920).
	CodePRCIStatus string

	// OpenQuestions is true when the plan managed block still carries an
	// actionable `## Questions` list AND the issue's current loop/* label is
	// still one of the plan prompt's own stage labels — i.e. the answer form is
	// genuinely actionable. It stays false once the issue has moved on to
	// coding, so the SPA does not show a "Answer questions" card (and the forge
	// deep-link's target card does not exist) for a code-done issue whose body
	// still lists the historical plan questions (issue #1001).
	OpenQuestions bool

	// PlanDefect names what is wrong with the plan managed block of a prompt
	// whose plan has already been published (its OutputLabel or QuestionsLabel
	// is on the issue), or is empty when the block is fine — which is also what
	// an issue outside the plan stage, or one with no mirrored body, reports.
	// Display only: the SPA renders a "Plan malformed" chip carrying this text
	// so a block stored broken by a run that predates the finishOne guard is
	// visible without reading the issue body (issue #1413). It writes no labels
	// and triggers no re-run — re-running the plan prompt stays a deliberate
	// human act.
	PlanDefect string

	// HasPlanDiff is true when the per-issue meta store carries a non-empty
	// previous plan body (planPrevBodyKey). The plan flow only records that key
	// when a plan is revised and the text actually changed, so a non-empty
	// value is exactly the "there is something to diff" signal. The SPA uses it
	// to hide the "Plan diff" link when the issue has no earlier revision to
	// compare against (issue #1042).
	HasPlanDiff bool

	// HasSession is true when the per-issue meta store still carries the acpx
	// session key. The loop runner deletes it only on terminal cleanup, so a
	// successful run with a lingering session is the signal that the issue is
	// being held in a CI-gate or awaiting another async transition.
	HasSession bool

	// Stub is true when this entry was first written by the webhook layer
	// (#552) and no tick has yet adopted the issue (no agent.lock, no runs,
	// no prompt key). The SPA renders these rows as "pending" so a freshly-
	// opened ticket is visible even while the forge API is rate-limited.
	Stub bool

	// BlockedReason is the short kind of the per-issue block currently
	// preventing progress (e.g. "rate-limited"), or empty when the loop is
	// not holding the issue back. BlockedDetail carries a human-readable
	// elaboration the SPA shows in the row's tooltip / countdown text.
	// BlockedUntil is the wall-clock time the block is expected to lift
	// (zero when unknown). Sourced from blocked.json written by the loop.
	BlockedReason string
	BlockedDetail string
	BlockedUntil  time.Time

	// SupervisorReason is the human-facing escalation reason surfaced when the
	// issue carries the NeedSupervisor label: the text of the most recent
	// agentloop escalation comment (posted by failWithLabels) with the restart
	// footer and AgentLoop UI links stripped. Empty when the issue is not
	// escalated, no comment mirror is wired, or no escalation comment is
	// mirrored yet. Computed only on the issue-detail read path so the loop-list
	// view does not pay for the comment lookup (issue #1317).
	SupervisorReason string
}

// CommentView is one forge-mirrored issue comment as the read path sees it.
// It carries just the fields the escalation-reason lookup needs; the full
// comment thread is not otherwise surfaced in the UI (issue #1317).
type CommentView struct {
	Author    string
	Body      string
	CreatedAt time.Time
}

// IssueDetail extends IssueView with a windowed list of runs (for the
// per-issue page). Runs is bounded by DefaultRunPageSize so the first paint
// stays fast even for issues with dozens of retries; TotalRuns carries the
// unbounded count so the SPA can decide whether to offer a "load older runs"
// affordance and page through the rest via IssueRuns. Timeline carries the
// per-issue history of label and run events, classified by what the issue
// was waiting on at each step (issue #502); it is empty when the daemon has
// not yet written the on-disk cache for this issue.
type IssueDetail struct {
	IssueView
	Runs      []RunView
	TotalRuns int
	Timeline  []TimelineSegment
}

// IssueMirrorRow is what Data.IssueMirror returns: the forge-mirrored view of
// one issue. Body is populated only when the caller passes withBody, because
// reading it is the expensive part -- the event poller reads one of these per
// issue per sweep, and selecting the body there made the mirror's columnText
// the daemon's largest single allocator (issue #1452). BodyPreview is the
// stored one-line reduction and is always present, so a row can render without
// the markdown.
type IssueMirrorRow struct {
	Labels      []string
	Title       string
	State       string
	BodyPreview string
	Body        string

	// FetchedAt is when the mirror last refreshed this row, as an RFC3339
	// string. Carried purely so the SSE change digest can still notice a
	// forge-side body edit: the digest hashes the wire view, which no longer
	// contains the body, and an edit below the first line changes neither the
	// preview nor any label. Every body write bumps fetched_at, so folding this
	// into the digest restores that signal without putting the body back on the
	// wire (see Poller.issueFingerprint).
	FetchedAt string

	OK bool
}

// RunView is one run-XXXX/ directory.
type RunView struct {
	Name     string
	ID       string // dot-free variant of Name the SPA uses as a DOM key
	Start    time.Time
	Result   *agent.Result
	LoopName string
	IssueNum int
	// Account is the free-text operator label copied from the run's
	// acpx-config (see agent.Config.Account). Empty when the run dir has no
	// acpx-config (older runs predating the dispatcher writing it) or when
	// the operator left the field blank. Surfaced so the curious user can
	// verify which login the agent ran under (issue #543).
	Account string
	// Expanded is true on the run the SPA should render pre-opened. The server
	// only sets this on the latest run of the initial page; lazily-loaded older
	// batches all stay collapsed.
	Expanded bool
}

// RunDetail is one run-XXXX/ directory with its parsed transcript and the
// presence of the auxiliary files the UI can link to as raw downloads.
type RunDetail struct {
	LoopName   string
	IssueNum   int
	Name       string
	Start      time.Time
	Result     *agent.Result
	Transcript agent.Transcript
	// Agent is the acpx agent (tool) the run used, copied from the run's
	// acpx-config (agent.Config.Agent), e.g. "claude", "codex", "gemini".
	// Empty when the run dir has no acpx-config (older runs predating the
	// dispatcher staging it). The effective model the agent actually bound
	// to rides on Result.Model.
	Agent string
	// Vendor is the display name of the company or provider behind the run
	// (e.g. "Anthropic" for native claude, "OpenRouter" for OpenRouter gateways,
	// or custom provider names), derived from the run's acpx-config via vendorForConfig.
	// Empty when Agent is empty.
	Vendor string
	// RequestedModel is the model the loop asked acpx for via the config's
	// model field, prompt args, or global args (`--model`). It may differ from the
	// effective Result.Model acpx reported: acpx can fall back to a different model
	// and a resumed session keeps its first binding. Empty when no model was configured
	// or the run has no acpx-config.
	RequestedModel string
	// Account is the free-text operator label copied from the run's
	// acpx-config (see agent.Config.Account). Empty when the run dir has no
	// acpx-config or the operator left the field blank. Surfaced so the
	// curious user can verify which login the agent ran under (issue #543).
	Account   string
	HasOutput bool
	HasPrompt bool
	HasStderr bool
	// HasPodLog is true when the run directory carries a worker-pod.log
	// sidecar — the worker container's stdout+stderr, captured by
	// Dispatcher.Diagnostics whenever the run produced no usable output
	// (issue #671).
	HasPodLog bool
	// HasPodEvents is true when the run directory carries a
	// worker-pod-events.txt sidecar — the formatted Pod-and-Job Events
	// (FailedScheduling, FailedMount, BackOff, ...) recovered alongside
	// the container log.
	HasPodEvents bool
	// StartFailure is the persisted classification for runs that never
	// produced a usable result (Pod-level failure, mid-flight timeout,
	// leader-side setup abort). Nil when start-failure.json is absent —
	// i.e. the run either succeeded, or failed inside the agent proper.
	// See internal/loop/summary.go writeStartFailure (issue #602).
	StartFailure *StartFailureView
	// StderrTail is the last runFailureTailBytes of runDir/stderr, so the
	// per-run page can render captured worker stderr inline without a
	// separate download step. Empty when the file is absent or empty.
	StderrTail string
	// StderrTruncated is true when the on-disk stderr is longer than
	// runFailureTailBytes and StderrTail therefore represents only the
	// trailing chunk. Callers surface a "truncated" note in the UI.
	StderrTruncated bool
	// PodLogTail is the last runFailureTailBytes of runDir/worker-pod.log,
	// so the per-run page can render the captured worker container log
	// inline without a separate download step (issue #671).
	PodLogTail string
	// PodLogTruncated is true when the on-disk pod log is longer than
	// runFailureTailBytes and PodLogTail carries only the trailing chunk.
	PodLogTruncated bool
	// PodEventsTail is the last runFailureTailBytes of
	// runDir/worker-pod-events.txt, rendered verbatim in the UI. Events are
	// short so truncation is unlikely, but the same cap applies for safety.
	PodEventsTail string
	// PodEventsTruncated mirrors PodLogTruncated for the events sidecar.
	PodEventsTruncated bool
}

// StartFailureView mirrors internal/loop.startFailure, decoded for the API
// boundary. Nil-valued when the run did not fail before producing output.
type StartFailureView struct {
	EndTime      time.Time
	Reason       string
	Message      string
	AgentStarted bool
	Timeout      bool
	Kind         string
}

// GlobalLockView is the state of the global agentloop.lock file.
type GlobalLockView struct {
	Held  bool
	Live  bool
	PID   int
	Match string
}

// CooldownView is the parsed contents of a loop's cooldown.json. The file is
// absent when the loop is not paused; in that case Held is false and the other
// fields are zero. When Held is true Until carries the wall-clock time at
// which the loop is allowed to resume — operators read this off the cluster-
// status command to know whether a quiet loop is paused on an Anthropic-quota
// cooldown or simply has nothing to do.
type CooldownView struct {
	Held  bool      `json:"held"`
	Until time.Time `json:"until,omitempty"`
	// Reason is the loop's persisted cooldown reason — "auth" when the loop is
	// parked waiting for a Claude re-authentication, empty for a rate-limit
	// (or legacy) cooldown. Surfaced so the Claude auth status can tell the UI
	// that runs are really failing to authenticate, which the credentials file
	// alone cannot (issue #794).
	Reason string `json:"reason,omitempty"`

	// Scope classifies a rate-limit cooldown's Anthropic quota — "weekly" for
	// the multi-day weekly cap, empty for the hourly / extra-usage limit — so
	// the banner heading can distinguish a week-long park from a short hourly
	// one (issue #1145).
	Scope string `json:"scope,omitempty"`

	// Message is the original Anthropic quota error text (account suffix
	// stripped) the cooldown was written from, shown verbatim in the banner
	// (issue #1145). Empty on auth / legacy cooldowns.
	Message string `json:"message,omitempty"`

	// Creds fingerprints the Claude OAuth token that was on disk when an auth
	// hold was armed. AuthHeldLoops compares it against the current credentials
	// so a hold that a reconnect already resolved is not reported as still held
	// (issue #1163) — the same release rule the loop runner applies. Empty on
	// rate-limit cooldowns and legacy auth files.
	Creds string `json:"creds,omitempty"`
	// Detail is the sanitized failure the run reported when the auth hold was
	// armed, so the reconnect banner can quote what actually happened rather
	// than assert an unverified "expired / revoked / 401" (issue #1163).
	Detail string `json:"detail,omitempty"`
}

// CooldownReasonAuth mirrors the loop package's cooldownReasonAuth. The webui
// reads cooldown.json directly rather than importing the loop runner, so the
// value is duplicated here; keep the two in step.
const CooldownReasonAuth = "auth"

// IssuePhase is the bucket an issue falls into for the dashboard summary
// strip. Each issue is classified into exactly one phase per tick.
type IssuePhase int

const (
	// PhaseIdle covers issues with no runs, or whose last activity is older
	// than the 24h reporting window with no current lock or session — they do
	// not contribute to any visible counter on the summary strip.
	PhaseIdle IssuePhase = iota
	// PhaseRunning is set when a live agent owns the issue lock.
	PhaseRunning
	// PhaseStale is set when the lock file is present but its owner process
	// is gone (the daemon will reconcile this on its next tick).
	PhaseStale
	// PhaseAwaitingCI is set when the latest run succeeded and the prompt
	// declares a CIGateLabel and the acpx session is still present — i.e. the
	// loop is waiting for the open PR's CI to land.
	PhaseAwaitingCI
	// PhaseFailed24h is set when the issue's latest run ended in a failure
	// (error message, classified error or a truncated/crashed stream) within
	// the last 24 hours.
	PhaseFailed24h
	// PhaseDone is set when the issue's latest run succeeded and no
	// CI-gate hold is in effect.
	PhaseDone
)

// summaryWindow is the lookback used for "failed in the last 24h". Kept as a
// constant rather than a parameter because the dashboard strip is the only
// caller and the issue description (#137) names the window explicitly.
const summaryWindow = 24 * time.Hour

// stalenessWindow is the "no activity for a long time" threshold for the
// per-loop status badge (#145): a loop with its latest run older than this
// (or with no runs at all) shows up as grey.
const stalenessWindow = 7 * 24 * time.Hour

// SummaryView is the per-loop (and aggregated) bucket counts shown in the
// dashboard summary strip. Each issue contributes to Total plus exactly one of
// the four visible counters (Running, AwaitingCI, Failed24h, Done) — or to
// none of them if it is idle.
type SummaryView struct {
	Total      int
	Running    int
	StaleLocks int
	AwaitingCI int
	Failed24h  int
	Done       int

	// LatestRunStart is the most recent run start across all issues in the
	// loop (or the zero value when no runs exist). Powers the "stale" branch
	// of Badge — a loop with no recent activity stands out in grey so the
	// dashboard makes it easy to spot loops the scheduler has stopped feeding.
	LatestRunStart time.Time
}

// TokenStatsView is the per-loop "Token Spent" overview (issue #525): which
// issues used the most tokens, and how token spend distributes across the look-
// back window. Counts are aggregated from each run's run-stats.json so the
// numbers are a sum over completed runs only — an in-flight run that has not
// yet written its stats file contributes nothing.
type TokenStatsView struct {
	// DaysWindow is the look-back the timeline was zero-filled over, so the
	// SPA can render axis labels without re-deriving the range.
	DaysWindow int

	// TotalInput and TotalOutput sum every run within DaysWindow.
	TotalInput  int64
	TotalOutput int64

	// TotalCachedRead / TotalCachedWrite sum the prompt-cache token counts
	// acpx started reporting on the terminal prompt result in 0.12 (issue
	// #809). Cache-read tokens in particular are the number that explains
	// why a long session was cheap — a session that walked the codebase
	// through the cache can burn tens of millions of them for less than a
	// million billed input tokens. Aggregating them per loop lets the SPA
	// tell operators "your input volume looks flat, but the cache is doing
	// N× the work of the raw input" at a glance. Zero on runs that predate
	// acpx 0.12 (a missing field on run-stats.json decodes as zero).
	TotalCachedRead  int64
	TotalCachedWrite int64

	// TotalRuns is the count of runs that contributed token data within the
	// window (i.e. runs whose stats file recorded a non-zero token count).
	TotalRuns int

	// TopIssues lists the heaviest issues by Input+Output, capped at
	// MaxTopTokenIssues so the table fits one screen.
	TopIssues []TokenIssueRow

	// Timeline holds one bucket per UTC day in [now-DaysWindow, now], sorted
	// oldest-first so the chart can iterate directly.
	Timeline []TokenDayBucket
}

// TokenIssueRow is one row of the "which issue used the most tokens" table.
// Title is populated from the forge mirror when one is wired and the issue is
// mirrored; otherwise it is empty (the SPA falls back to "#N").
type TokenIssueRow struct {
	Number           int
	Title            string
	InputTokens      int64
	OutputTokens     int64
	CachedReadTokens int64
	RunCount         int
}

// TokenDayBucket carries the per-day input/output token total for one UTC day.
// Date is the bucket key formatted as YYYY-MM-DD so the SPA can render axis
// labels without re-parsing a timestamp.
type TokenDayBucket struct {
	Date             string
	InputTokens      int64
	OutputTokens     int64
	CachedReadTokens int64
}

// RunCostStatsView is the cross-loop per-run cost / token / duration dashboard
// (issue #633). It answers: which runs, loops and phases were expensive over
// the look-back window, and how spend distributes across the window. Rows are
// aggregated from each run's on-disk `run-stats.json`; runs with no recorded
// EndTime or zero tokens are skipped so in-flight or infra-failed runs do not
// pollute the numbers.
//
// The dollar figures are estimates derived from [estimateRunCostUSD] — a flat
// per-million input/output rate rather than a per-model breakdown — and are
// labelled as such wherever they appear in the UI.
type RunCostStatsView struct {
	// DaysWindow is the look-back the timeline was zero-filled over.
	DaysWindow int

	// TotalInput / TotalOutput / TotalCostUSD / TotalDurationSeconds sum every
	// run within DaysWindow.
	TotalInput           int64
	TotalOutput          int64
	TotalCostUSD         float64
	TotalDurationSeconds int64

	// TotalRuns is the count of runs that contributed to the totals.
	TotalRuns int

	// FailedCostUSD is the subtotal of TotalCostUSD contributed by runs whose
	// run-stats.json recorded Success=false — money spent on a run that never
	// produced a usable answer. Anthropic's rate-limit failures after real
	// work has already been paid for are the motivating case (issue #942); a
	// large share of TotalCostUSD landing here is the signal to look at the
	// retry-storm bug rather than the model bill. FailedRuns is the run count
	// that produced FailedCostUSD.
	FailedCostUSD float64
	FailedRuns    int

	// TopRuns is the outlier leaderboard: the most expensive individual runs,
	// capped at [MaxTopCostRuns] and sorted by estimated cost desc. Answers
	// "which runs are worth investigating for runaway context or retry loops."
	TopRuns []RunCostRow

	// ByLoop groups totals by loop name. The SPA uses this to answer "which
	// repo is expensive?" — the loop name maps onto a single repo URL via the
	// loop config.
	ByLoop []RunCostGroup

	// ByPhase groups totals by prompt / phase (plan / code / merge / ...).
	// Answers "which stage of the pipeline burns the most tokens".
	ByPhase []RunCostGroup

	// ByIssue is the "top spender issues" table (issue #942): totals grouped
	// by (loop, issue number), capped at [MaxTopCostIssues] and sorted by
	// CostUSD desc. Answers "which single issue is burning money" — the
	// motivating example from the reporting window that opened #942 was one
	// issue with three runs and $41 of spend.
	ByIssue []RunCostIssueGroup

	// Timeline holds one bucket per UTC day in [now-DaysWindow, now], sorted
	// oldest-first so the chart can iterate directly.
	Timeline []RunCostDayBucket
}

// RunCostRow is one row of the "most expensive runs" leaderboard. Loop, issue
// number and phase are the addressable coordinates the operator jumps back to;
// StartTime lets the SPA show "3 days ago" without a second lookup.
type RunCostRow struct {
	LoopName        string
	IssueNumber     int
	IssueTitle      string
	Phase           string
	RunName         string
	StartTime       time.Time
	DurationSeconds int64
	InputTokens     int64
	OutputTokens    int64
	CostUSD         float64
}

// RunCostGroup is one row of the by-loop / by-phase grouped totals. Key is the
// loop name (for by-loop) or the phase name (for by-phase). Empty phase names
// group under "" so runs where the prompt key was never written (older runs
// predating the runner recording it, or infra-failed launches) are still
// visible rather than silently dropped.
type RunCostGroup struct {
	Key                  string
	Runs                 int
	InputTokens          int64
	OutputTokens         int64
	CostUSD              float64
	TotalDurationSeconds int64
}

// RunCostIssueGroup is one row of the "top spender issues" table (issue #942).
// LoopName and IssueNumber form the addressable coordinates the SPA jumps to;
// IssueTitle is optional (empty when no forge mirror is wired or the issue is
// not yet mirrored). Runs / CostUSD / tokens / duration mirror RunCostGroup.
type RunCostIssueGroup struct {
	LoopName             string
	IssueNumber          int
	IssueTitle           string
	Runs                 int
	InputTokens          int64
	OutputTokens         int64
	CostUSD              float64
	TotalDurationSeconds int64
}

// RunCostDayBucket is one UTC day's worth of run cost / tokens / duration.
type RunCostDayBucket struct {
	Date                 string
	Runs                 int
	InputTokens          int64
	OutputTokens         int64
	CostUSD              float64
	TotalDurationSeconds int64
}

// Health classifies the summary into a traffic-light state used to colour the
// strip. Red wins over amber, amber wins over green so a single failure is
// never hidden by a wall of successes. An empty summary (no issues) is green.
func (s SummaryView) Health() string {
	if s.Failed24h > 0 || s.StaleLocks > 0 {
		return "red"
	}
	if s.Running > 0 || s.AwaitingCI > 0 {
		return "amber"
	}
	return "green"
}

// LoopBadge is the single-status badge shown next to a loop on the dashboard
// (#145). It collapses the per-loop SummaryView into one of four colours so
// the user can scan the dashboard and click only into loops that need
// attention, instead of clicking into every loop to find out.
type LoopBadge struct {
	// Kind is one of "failing", "active", "idle", "stale". The template maps
	// it to a CSS class (loop-badge-<kind>) and a human label.
	Kind string

	// Count is the headline number that drove the colour: failing issues for
	// red, live agents for blue, healthy issues for green. Zero for stale.
	Count int
}

// Badge picks the dominant per-loop status from the summary, with precedence
// failing > active > idle > stale so the dashboard never hides a fresh
// failure behind a running agent or a long history of success. "stale" means
// no run in the last 7 days (or no runs at all) — those loops likely need a
// human nudge.
func (s SummaryView) Badge(now time.Time) LoopBadge {
	if s.Failed24h > 0 || s.StaleLocks > 0 {
		return LoopBadge{Kind: "failing", Count: s.Failed24h + s.StaleLocks}
	}
	if s.Running > 0 {
		return LoopBadge{Kind: "active", Count: s.Running}
	}
	if !s.LatestRunStart.IsZero() && now.Sub(s.LatestRunStart) <= stalenessWindow {
		return LoopBadge{Kind: "idle", Count: s.AwaitingCI + s.Done}
	}
	return LoopBadge{Kind: "stale", Count: 0}
}

// Summaries walks every loop's issues directory once and returns the per-loop
// summary keyed by loop name plus the aggregated total. A loop that fails to
// load is skipped silently so one bad config never blanks the dashboard — the
// loops list, rendered alongside, already flags the broken loop.
func (d *Data) Summaries(now time.Time) (map[string]SummaryView, SummaryView, error) {
	// Wall-clock instrumentation for issue #908 — the dashboard walks every
	// loop's issues directory on every request and every SSE tick, so this
	// number is what the operator watches when deciding whether the strip
	// needs a real cache. Logged at Debug so the routine ticker cadence does
	// not flood the daemon's stdout.
	start := time.Now()
	defer func() {
		slog.Debug("webui: Summaries built",
			"component", "webui",
			"duration_ms", time.Since(start).Milliseconds())
	}()
	loops, err := d.Loops()
	if err != nil {
		return nil, SummaryView{}, err
	}
	perLoop := make(map[string]SummaryView, len(loops))
	var total SummaryView
	for _, lv := range loops {
		l, err := d.FindRepo(lv.Name)
		if err != nil {
			// A broken loop is shown in the loops list; the strip just
			// reports zero for it so the dashboard stays readable.
			perLoop[lv.Name] = SummaryView{}
			continue
		}
		issues, err := d.Issues(lv.Name, now)
		if err != nil {
			return nil, SummaryView{}, err
		}
		s := summarize(issues, ciGateByPrompt(l.Prompts), now)
		s.Total = len(issues)
		perLoop[lv.Name] = s
		total.Total += s.Total
		total.Running += s.Running
		total.StaleLocks += s.StaleLocks
		total.AwaitingCI += s.AwaitingCI
		total.Failed24h += s.Failed24h
		total.Done += s.Done
		if s.LatestRunStart.After(total.LatestRunStart) {
			total.LatestRunStart = s.LatestRunStart
		}
	}
	return perLoop, total, nil
}

// summarize aggregates a slice of IssueView into one SummaryView. Total is not
// set here so callers can pre-populate it (the caller already knows len(issues)
// and the per-loop path treats issues that are skipped for classification as
// still part of the total).
func summarize(issues []IssueView, ciGates map[string]string, now time.Time) SummaryView {
	var s SummaryView
	for _, iv := range issues {
		switch classify(iv, ciGates[iv.Prompt], now) {
		case PhaseRunning:
			s.Running++
		case PhaseStale:
			s.StaleLocks++
		case PhaseAwaitingCI:
			s.AwaitingCI++
		case PhaseFailed24h:
			s.Failed24h++
		case PhaseDone:
			s.Done++
		}
		if iv.HasLatestRun && iv.LatestRunStart.After(s.LatestRunStart) {
			s.LatestRunStart = iv.LatestRunStart
		}
	}
	return s
}

// classify buckets one issue into a single IssuePhase. ciGateLabel is the
// CIGateLabel declared by the prompt that last ran this issue, or "" when the
// prompt is unknown or the prompt does not gate on CI. The order of checks
// mirrors the loop runner's own precedence: a live lock dominates everything,
// a stale lock is the next most urgent signal, and only then are terminal run
// outcomes considered.
func classify(iv IssueView, ciGateLabel string, now time.Time) IssuePhase {
	if iv.HasLock && iv.LockLive {
		return PhaseRunning
	}
	if iv.HasLock && !iv.LockLive {
		return PhaseStale
	}
	if iv.Result == nil {
		return PhaseIdle
	}
	if iv.Result.Success {
		// A successful run that still has a session and whose prompt holds
		// the output in a CI gate is waiting for CI — the loop runner only
		// clears the session key on terminal cleanup.
		if ciGateLabel != "" && iv.HasSession {
			return PhaseAwaitingCI
		}
		return PhaseDone
	}
	// Failures only count toward the 24h window: an old failure that has
	// since been reclassified to NeedSupervisor is not actionable here and
	// would otherwise drown out fresh signal.
	if iv.HasLatestRun && now.Sub(iv.LatestRunStart) <= summaryWindow {
		return PhaseFailed24h
	}
	return PhaseIdle
}

// ciGateByPrompt indexes a loop's prompts by name → CIGateLabel. Prompts that
// do not declare a gate map to "" so the classifier can do a plain map lookup.
func ciGateByPrompt(prompts []*config.Prompt) map[string]string {
	m := make(map[string]string, len(prompts))
	for _, p := range prompts {
		m[p.Name] = p.CIGateLabel
	}
	return m
}

// agentLabelsFor returns the union of every prompt's InputLabel and
// InProcessLabel — the labels whose presence on an issue means the loop
// owes the next move. Consumed by ClassifyWait to keep a stale successful
// Result on disk from mis-classifying a re-triggered stage as "waiting for
// human" (issue #910). Empty label strings are skipped so an unconfigured
// prompt does not spuriously match every label.
func agentLabelsFor(prompts []*config.Prompt) map[string]bool {
	// Delegate to config.LabelSets so "agent-owned" has exactly one definition,
	// shared with internal/loop's timeline classifier (config.LabelSets.
	// IsAgentOwned). Keeping the two in lock-step is what stops the loop-view
	// column and the issue-body chip from disagreeing (#1180).
	return config.NewLabelSets(prompts).AgentOwnedSet()
}

// Data is the read-only view of a running agentloop installation.
//
// All methods recompute from disk on each call so callers always see the
// latest tick; each call is only a handful of stat reads.
type Data struct {
	// ConfigStore is the v2 config store the read paths look repos up in
	// (issue #687). Non-nil in every real deployment — the file loader is
	// gone. Tests may leave it nil; the affected methods return an explicit
	// error rather than panic.
	ConfigStore *configdb.Store

	DataDir string

	// results memoizes parsed run Results by output-file identity. Zero value
	// is a usable empty cache, so every existing Data construction (including
	// the ones in tests) keeps working untouched. See resultcache.go.
	results resultCache

	// transcripts memoizes parsed run Transcripts by output-file identity, so
	// the per-run detail page does not re-parse the multi-MB output.json on
	// every request. Zero value is a usable empty cache. See transcriptcache.go.
	transcripts transcriptCache

	// GlobalLockFile is the path to the global lock file, relative to nothing
	// (callers pass the full path so this package does not need to repeat
	// main's globalLockFile constant).
	GlobalLockFile string

	// IssueMirror, when set, returns the forge-mirrored labels, preview, title
	// and state ("open"/"closed") for an issue so IssueView can carry the
	// issue's current state. nil leaves IssueView.Labels/Body/Title empty and
	// IssueView.Closed false. The daemon backs this with its live per-loop
	// forge mirror; the read-only `serve` command leaves it nil. ok is false
	// when the loop has no mirror yet or the issue is not mirrored.
	IssueMirror func(loop string, number int, withBody bool) IssueMirrorRow

	// IssueMirrorAll, when set, returns the mirrored rows for the given issue
	// numbers of a loop in one query, keyed by issue number. The read path
	// prefetches with this instead of calling IssueMirror once per issue: a
	// sweep of production's 1,671 issues was 1,671 point queries, four times
	// per five-second tick. Nil-tolerant -- callers fall back to the per-issue
	// path, which is what `agentloop serve` and the tests that only set
	// IssueMirror rely on.
	//
	// Takes the numbers rather than returning the whole loop so the batch
	// stays bounded by what the caller walks. The mirror's issues table is
	// never pruned, so an unbounded read would grow without limit relative to
	// the filesystem and eventually allocate more than the point path it
	// replaced.
	//
	// Rows never carry bodies. A caller that needs one must use IssueMirror.
	IssueMirrorAll func(loop string, numbers []int) map[int]IssueMirrorRow

	// IssueComments, when set, returns the forge-mirrored comment thread for an
	// issue (oldest first) so the issue-detail read path can surface the
	// NeedSupervisor escalation reason (issue #1317). nil leaves
	// IssueView.SupervisorReason empty. The daemon backs this with the loop's
	// live forge mirror; the read-only `serve` command leaves it nil. ok is
	// false when the loop has no mirror yet or the issue is not mirrored. It
	// never issues a forge GET — the mirror is the read source of truth.
	IssueComments func(loop string, number int) (comments []CommentView, ok bool)

	// WebhookStatus, when set, returns whether the loop's forge webhook is
	// wired (auto-install succeeded) and — when it is not — a short
	// human-readable reason. The daemon backs this with
	// mirrorRegistry.webhookStatusFor; the read-only `serve` command
	// leaves it nil, in which case LoopView.WebhookConfigured defaults to
	// true so the SPA does not warn on a signal it cannot see. Issue #713.
	WebhookStatus func(loop string) (ok bool, reason string)

	// PRLookup, when set, returns the mirrored PR row for an issue's PR
	// (base/head branches, head SHA) so PRDiff can pick the right refs from
	// the shared clone-cache without contacting the forge. The daemon backs
	// this with mirrorRegistry.prForIssue. nil leaves PRDiff returning
	// ErrNoPRLookup so a read-only `serve` command surfaces a clear error
	// instead of silently 404ing. Issue #679.
	PRLookup func(loop string, number int) (PRInfo, bool)

	// PRState, when set, returns the mirrored PR's current lifecycle state
	// ("open" / "closed" / "merged") for the given PR number so IssueView
	// can carry Plan/CodePRState. The daemon backs this with the per-loop
	// forge mirror; the read-only `serve` command leaves it nil, in which
	// case the fields stay empty and the SPA renders the PR link without a
	// state badge. ok is false when the loop has no mirror or the PR is not
	// yet synced. An issue may have both a plan PR and a code PR, so this
	// is keyed by PR number (not issue number, as PRLookup is). Issue #926.
	PRState func(loop string, prNumber int) (state string, ok bool)

	// HelperCmd is the credential.helper string used when the daemon needs
	// to fetch PR branches from the forge (issue #679). Empty means public
	// or already-authenticated fetches.
	HelperCmd string

	// prFetchInFlight coalesces the background clone-cache refreshes that
	// PRDiff kicks off when it serves a diff from already-present local refs
	// (issue #1015). Keyed by clone-cache dir, it stops a burst of diff views
	// for the same loop from spawning a pile of concurrent `git fetch`
	// processes. Zero value is a usable empty set.
	prFetchInFlight sync.Map
}

// ErrNoPRLookup is returned by [Data.PRDiff] when Data has no PRLookup
// callback wired — the read-only `serve` command cannot resolve PR
// branches without the mirror, but a plain 404 there would look like the
// issue itself is missing. The API handler surfaces it as a 501.
var ErrNoPRLookup = errors.New("webui: PR mirror lookup not wired")

// ErrPRRefsGone is returned by [Data.PRDiff] when neither the head branch
// (via origin/<branch>) nor the last-known head SHA can be resolved in the
// clone-cache — typically after the PR is merged and the forge auto-deletes
// the head branch. The API handler surfaces it as a 410 Gone so the UI can
// render a friendly "open the PR on the forge" empty state instead of a
// raw git error. Issue #876.
var ErrPRRefsGone = errors.New("webui: PR head ref no longer resolvable")

// NewData constructs a Data with the conventional global-lock path.
func NewData(store *configdb.Store, dataDir string) *Data {
	return &Data{
		ConfigStore:    store,
		DataDir:        dataDir,
		GlobalLockFile: filepath.Join(dataDir, "agentloop.lock"),
	}
}

// EnsureIssueStub records that the webhook layer saw the issue exist, so a
// freshly-opened ticket shows up in the repo view immediately — even when the
// forge API is rate-limited and the regular ListIssuesByLabel discovery path
// cannot run this tick (#552). Writes repo-data/<repo>/issues/NNNN.meta/stub.json
// if not already present and is a no-op once any tick has adopted the issue
// (the meta dir already has an agent.lock, runs or prompt key). Stubs are
// only ever written for issues whose label set overlaps one of the loop's
// prompt InputLabels, so the meta directory does not accumulate entries for
// unrelated activity in the repo.
func (d *Data) EnsureIssueStub(loopName string, number int, title string, labels []string, now time.Time) error {
	if number <= 0 {
		return nil
	}
	l, err := d.FindRepo(loopName)
	if err != nil {
		return err
	}
	if !labelMatchesInputLabel(labels, l.Prompts) {
		return nil
	}
	metaDir := filepath.Join(d.DataDir, loopName, "issues", strconv.Itoa(number)+MetaSuffix)
	return meta.New(metaDir).EnsureStub(meta.Stub{
		Number:    number,
		Title:     title,
		Labels:    labels,
		Source:    "webhook",
		CreatedAt: now.UTC(),
	})
}

// labelMatchesInputLabel reports whether any of issueLabels is the configured
// InputLabel of any prompt in the loop. Loops generally have a small (<10)
// prompt count and issues a small label set, so a nested loop is fine.
func labelMatchesInputLabel(issueLabels []string, prompts []*config.Prompt) bool {
	for _, lbl := range issueLabels {
		for _, p := range prompts {
			if p.InputLabel != "" && lbl == p.InputLabel {
				return true
			}
		}
	}
	return false
}

// Loops lists every repo held by the config store, sorted by name.
func (d *Data) Loops() ([]LoopView, error) {
	if d.ConfigStore == nil {
		return nil, fmt.Errorf("webui: config store not wired")
	}
	repos, err := d.ConfigStore.LoadAll(context.Background())
	if err != nil {
		return nil, err
	}
	out := make([]LoopView, 0, len(repos))
	for _, repo := range repos {
		names := make([]string, 0, len(repo.Prompts))
		for _, p := range repo.Prompts {
			names = append(names, p.Name)
		}
		// Webhook wiring — pulled from the live registry via
		// Data.WebhookStatus. Not keyed off repo.Config.WebhookSecret
		// because that field is a per-loop override; the daemon falls back
		// to AGENTLOOP_WEBHOOK_SECRET so an empty override is normal for a
		// healthy loop (issue #713).
		ok, reason := true, ""
		if d.WebhookStatus != nil {
			ok, reason = d.WebhookStatus(repo.Name)
		}
		out = append(out, LoopView{
			Name:              repo.Name,
			RepoURL:           repo.Config.RepoURL,
			Prompts:           names,
			WebhookConfigured: ok,
			WebhookReason:     reason,
		})
	}
	return out, nil
}

// Cooldown reads the per-loop cooldown.json file. A missing file (the common
// case) returns CooldownView{Held: false}. A parse error returns it as the
// caller error so a malformed file is not silently swallowed.
func (d *Data) Cooldown(loopName string) (CooldownView, error) {
	path := filepath.Join(d.DataDir, loopName, "cooldown.json")
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return CooldownView{}, nil
	}
	if err != nil {
		return CooldownView{}, err
	}
	var cd struct {
		Until   time.Time `json:"until"`
		Reason  string    `json:"reason"`
		Scope   string    `json:"scope"`
		Message string    `json:"message"`
		Creds   string    `json:"creds"`
		Detail  string    `json:"detail"`
	}
	if err := json.Unmarshal(data, &cd); err != nil {
		return CooldownView{}, err
	}
	if cd.Until.IsZero() {
		return CooldownView{}, nil
	}
	return CooldownView{Held: true, Until: cd.Until.UTC(), Reason: cd.Reason, Scope: cd.Scope, Message: cd.Message, Creds: cd.Creds, Detail: cd.Detail}, nil
}

// AuthHeldLoop names a loop parked in an unreleased auth-hold cooldown, with the
// sanitized failure its runs reported when the hold was armed (Detail, possibly
// empty for a legacy file).
type AuthHeldLoop struct {
	Name   string
	Detail string
}

// AuthHeldLoops returns the loops currently parked in an auth-hold cooldown
// that has not yet lapsed AND that an operator reconnect has not already
// resolved — the loops whose agent runs are genuinely failing to authenticate
// right now. A loop whose cooldown file is missing or malformed is simply not
// held; a broken file must not hide the banner for the others.
//
// home is the $HOME whose .claude/.credentials.json holds the current token.
// A hold is dropped once that token differs from the one recorded on the
// cooldown — the same release rule getCooldown / effectiveCooldown apply in the
// loop package (agent.AuthHoldReleased). Without it the banner kept telling the
// operator to reconnect until the parked loop happened to tick and delete the
// file, which for an idle loop could be minutes — exactly when the operator is
// watching the UI to confirm their reconnect worked (issue #1163).
func (d *Data) AuthHeldLoops(now time.Time, home string) []AuthHeldLoop {
	loops, err := d.Loops()
	if err != nil {
		return nil
	}
	var held []AuthHeldLoop
	for _, l := range loops {
		cd, err := d.Cooldown(l.Name)
		if err != nil {
			continue
		}
		if !cd.Held || cd.Reason != CooldownReasonAuth || !now.Before(cd.Until) {
			continue
		}
		if agent.AuthHoldReleased(home, now, cd.Creds) {
			continue
		}
		held = append(held, AuthHeldLoop{Name: l.Name, Detail: cd.Detail})
	}
	return held
}

// QuotaHeldLoop names a loop parked in an Anthropic-quota rate-limit
// cooldown and the moment the loop is scheduled to resume.
type QuotaHeldLoop struct {
	Name  string    `json:"name"`
	Until time.Time `json:"until"`
	// Scope classifies the quota that parked the loop — "weekly" for the
	// multi-day cap, empty for the hourly / extra-usage limit (issue #1145).
	Scope string `json:"scope,omitempty"`
	// Message is the original Anthropic quota error text (account suffix
	// stripped) shown verbatim in the banner (issue #1145).
	Message string `json:"message,omitempty"`
}

// QuotaHeldLoops returns the loops currently parked in a rate-limit (non-auth)
// cooldown that has not yet lapsed — the loops whose agent runs are paused
// because the Anthropic API returned a "hit the limit" quota error (see the
// setCooldown / rateLimitWait path in internal/loop). Symmetric with
// AuthHeldLoops: a loop whose cooldown file is missing or malformed is simply
// not held, and a broken file must not hide the banner for the others.
//
// Sorted by (Until asc, Name asc) so callers can render the soonest resume
// first and get a stable order across polls.
func (d *Data) QuotaHeldLoops(now time.Time) []QuotaHeldLoop {
	loops, err := d.Loops()
	if err != nil {
		return nil
	}
	var held []QuotaHeldLoop
	for _, l := range loops {
		cd, err := d.Cooldown(l.Name)
		if err != nil {
			continue
		}
		// Only a quota cooldown has no reason; auth and model-proxy holds
		// (#1591) are not quota and must not read as one.
		if !cd.Held || cd.Reason != "" || !now.Before(cd.Until) {
			continue
		}
		held = append(held, QuotaHeldLoop{Name: l.Name, Until: cd.Until, Scope: cd.Scope, Message: cd.Message})
	}
	sort.SliceStable(held, func(i, j int) bool {
		if !held[i].Until.Equal(held[j].Until) {
			return held[i].Until.Before(held[j].Until)
		}
		return held[i].Name < held[j].Name
	})
	return held
}

// GlobalLock reads the global lock file.
func (d *Data) GlobalLock() (GlobalLockView, error) {
	info, ok, err := lock.Read(d.GlobalLockFile)
	if err != nil {
		return GlobalLockView{}, err
	}
	if !ok {
		return GlobalLockView{Held: false}, nil
	}
	return GlobalLockView{
		Held:  true,
		Live:  lock.Live(info),
		PID:   info.PID,
		Match: info.Match,
	}, nil
}

// FindRepo returns the loaded repo config with this name, or fs.ErrNotExist if
// it does not exist in the config store.
func (d *Data) FindRepo(name string) (*config.Repo, error) {
	if d.ConfigStore == nil {
		return nil, fmt.Errorf("webui: config store not wired")
	}
	repo, err := d.ConfigStore.LoadOne(context.Background(), name)
	if errors.Is(err, configdb.ErrNotFound) {
		return nil, fs.ErrNotExist
	}
	return repo, err
}

// Issues lists every NNNN.meta directory for the given loop, sorted with the
// most recent activity at the top. Primary key: LatestRunStart desc (issues
// with no run sink to the bottom); tiebreaker: issue number desc. The loop
// view loads only a window at a time via IssuesWindow — this method stays for
// callers (mainly tests and Summaries) that need the full slice.
func (d *Data) Issues(loopName string, now time.Time) ([]IssueView, error) {
	out, _, _, err := d.issues(loopName, now)
	return out, err
}

// runStatsOnDisk decodes only the fields of the per-run stats file (written by
// internal/loop) that the token-overview cares about. Kept private so the
// read-only viewer does not import the loop package; the on-disk format is the
// stable contract.
//
// The cache-read / cache-write / total fields were added with acpx 0.12
// (issue #809). Older sidecars have them absent, which decodes as zero —
// aggregations must therefore continue to work off InputTokens+OutputTokens
// so a history that predates the widening still contributes.
//
// CostUSD is the actual per-run dollar figure recorded by the agent (acpx
// exposes the terminal usage-update's `cost.amount`; see
// internal/agent/result.go). A run predating that field decodes as zero, in
// which case the cost aggregator falls back to [estimateRunCostUSD] so the
// history remains readable. Success is the same "did the run terminate
// cleanly" bit the timeline reads; it lets the cost aggregation surface how
// much money was spent on runs that failed after real work was already done
// (see issue #942).
type runStatsOnDisk struct {
	EndTime           time.Time `json:"endTime"`
	InputTokens       int       `json:"inputTokens"`
	OutputTokens      int       `json:"outputTokens"`
	CachedReadTokens  int       `json:"cachedReadTokens"`
	CachedWriteTokens int       `json:"cachedWriteTokens"`
	TotalTokens       int       `json:"totalTokens"`
	CostUSD           float64   `json:"costUSD"`
	Success           bool      `json:"success"`
}

// TokenStats aggregates per-issue and per-day token spend for one loop over
// the last `days` UTC days (clamped to [1, MaxTokenStatsDays]; non-positive
// values fall back to DefaultTokenStatsDays). Runs are bucketed by the EndTime
// recorded in their `run-stats.json`; a missing file (in-flight run) or zero
// EndTime is silently skipped. Issues with zero tokens never appear in
// TopIssues so the table stays signal-dense.
func (d *Data) TokenStats(loopName string, days int, now time.Time) (TokenStatsView, error) {
	if days <= 0 {
		days = DefaultTokenStatsDays
	}
	if days > MaxTokenStatsDays {
		days = MaxTokenStatsDays
	}
	if _, err := d.FindRepo(loopName); err != nil {
		return TokenStatsView{}, err
	}

	// Bucket boundaries: today's UTC midnight is the most recent bucket; we
	// zero-fill `days` buckets ending there so the chart axis is dense even on
	// a quiet loop.
	endDay := now.UTC().Truncate(24 * time.Hour)
	startDay := endDay.AddDate(0, 0, -(days - 1))
	buckets := make([]TokenDayBucket, days)
	for i := range buckets {
		buckets[i].Date = startDay.AddDate(0, 0, i).Format("2006-01-02")
	}
	startUTC := startDay
	endUTC := endDay.Add(24 * time.Hour)

	issuesDir := filepath.Join(d.DataDir, loopName, "issues")
	entries, err := os.ReadDir(issuesDir)
	if errors.Is(err, fs.ErrNotExist) {
		return TokenStatsView{DaysWindow: days, Timeline: buckets}, nil
	}
	if err != nil {
		return TokenStatsView{}, err
	}

	type issueAccum struct {
		number             int
		in, out, cacheRead int64
		runCount           int
	}
	perIssue := make(map[int]*issueAccum, len(entries))
	var totalIn, totalOut, totalCacheRead, totalCacheWrite int64
	var totalRuns int

	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		n, ok := metaDirNumber(e.Name())
		if !ok {
			continue
		}
		metaDir := filepath.Join(issuesDir, e.Name())
		runEntries, err := os.ReadDir(metaDir)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return TokenStatsView{}, err
		}
		for _, re := range runEntries {
			if !re.IsDir() || !strings.HasPrefix(re.Name(), "run-") {
				continue
			}
			statsPath := filepath.Join(metaDir, re.Name(), "run-stats.json")
			data, err := os.ReadFile(statsPath)
			if err != nil {
				continue // missing or unreadable stats file: skip
			}
			var st runStatsOnDisk
			if json.Unmarshal(data, &st) != nil {
				continue
			}
			if st.InputTokens == 0 && st.OutputTokens == 0 {
				continue
			}
			if st.EndTime.IsZero() {
				continue
			}
			endUTCRun := st.EndTime.UTC()
			if endUTCRun.Before(startUTC) || !endUTCRun.Before(endUTC) {
				continue
			}
			acc, ok := perIssue[n]
			if !ok {
				acc = &issueAccum{number: n}
				perIssue[n] = acc
			}
			acc.in += int64(st.InputTokens)
			acc.out += int64(st.OutputTokens)
			acc.cacheRead += int64(st.CachedReadTokens)
			acc.runCount++
			totalIn += int64(st.InputTokens)
			totalOut += int64(st.OutputTokens)
			totalCacheRead += int64(st.CachedReadTokens)
			totalCacheWrite += int64(st.CachedWriteTokens)
			totalRuns++
			dayIdx := int(endUTCRun.Truncate(24*time.Hour).Sub(startDay) / (24 * time.Hour))
			if dayIdx >= 0 && dayIdx < days {
				buckets[dayIdx].InputTokens += int64(st.InputTokens)
				buckets[dayIdx].OutputTokens += int64(st.OutputTokens)
				buckets[dayIdx].CachedReadTokens += int64(st.CachedReadTokens)
			}
		}
	}

	rows := make([]TokenIssueRow, 0, len(perIssue))
	for _, acc := range perIssue {
		rows = append(rows, TokenIssueRow{
			Number:           acc.number,
			InputTokens:      acc.in,
			OutputTokens:     acc.out,
			CachedReadTokens: acc.cacheRead,
			RunCount:         acc.runCount,
		})
	}
	// Heaviest first; tiebreak on issue number desc so the table is
	// deterministic when two issues tie (the newer number wins).
	sort.Slice(rows, func(i, j int) bool {
		ti := rows[i].InputTokens + rows[i].OutputTokens
		tj := rows[j].InputTokens + rows[j].OutputTokens
		if ti != tj {
			return ti > tj
		}
		return rows[i].Number > rows[j].Number
	})
	if len(rows) > MaxTopTokenIssues {
		rows = rows[:MaxTopTokenIssues]
	}
	if d.IssueMirror != nil {
		for i := range rows {
			if row := d.IssueMirror(loopName, rows[i].Number, false); row.OK {
				rows[i].Title = row.Title
			}
		}
	}

	return TokenStatsView{
		DaysWindow:       days,
		TotalInput:       totalIn,
		TotalOutput:      totalOut,
		TotalCachedRead:  totalCacheRead,
		TotalCachedWrite: totalCacheWrite,
		TotalRuns:        totalRuns,
		TopIssues:        rows,
		Timeline:         buckets,
	}, nil
}

// RunCostStats aggregates per-run cost, tokens and duration across every loop
// over the last `days` UTC days (clamped to [1, MaxTokenStatsDays]; non-
// positive values fall back to DefaultTokenStatsDays). Runs are bucketed by
// the EndTime recorded in each `run-stats.json`; a missing file (in-flight
// run) or zero EndTime is silently skipped. Duration is derived from the
// run-XXXX directory name (which encodes the start timestamp) and the stats
// EndTime; runs whose derived duration is non-positive contribute zero
// duration so a clock skew never renders as a negative bar.
//
// The result is the source data for the cross-loop per-run cost / token /
// duration dashboard (issue #633). Loops that fail to load are skipped
// silently so one bad config never blanks the whole page.
func (d *Data) RunCostStats(days int, now time.Time) (RunCostStatsView, error) {
	if days <= 0 {
		days = DefaultTokenStatsDays
	}
	if days > MaxTokenStatsDays {
		days = MaxTokenStatsDays
	}

	endDay := now.UTC().Truncate(24 * time.Hour)
	startDay := endDay.AddDate(0, 0, -(days - 1))
	buckets := make([]RunCostDayBucket, days)
	for i := range buckets {
		buckets[i].Date = startDay.AddDate(0, 0, i).Format("2006-01-02")
	}
	startUTC := startDay
	endUTC := endDay.Add(24 * time.Hour)

	loops, err := d.Loops()
	if err != nil {
		return RunCostStatsView{}, err
	}

	byLoop := make(map[string]*RunCostGroup, len(loops))
	byPhase := make(map[string]*RunCostGroup)
	// byIssue is keyed on "<loop>\t<number>" so two issues that share a
	// number across loops still group separately. Tab is safe: loop names
	// come from repo directory names (no tabs) and issue numbers are ints.
	byIssue := make(map[string]*RunCostIssueGroup)
	var rows []RunCostRow
	var view RunCostStatsView
	view.DaysWindow = days

	for _, lv := range loops {
		issuesDir := filepath.Join(d.DataDir, lv.Name, "issues")
		entries, err := os.ReadDir(issuesDir)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return RunCostStatsView{}, err
		}
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			n, ok := metaDirNumber(e.Name())
			if !ok {
				continue
			}
			metaDir := filepath.Join(issuesDir, e.Name())
			phase, _, _ := meta.New(metaDir).Get("prompt")
			phase = strings.TrimSpace(phase)
			runEntries, err := os.ReadDir(metaDir)
			if err != nil {
				if errors.Is(err, fs.ErrNotExist) {
					continue
				}
				return RunCostStatsView{}, err
			}
			var issueTitle string
			var issueTitleLooked bool
			for _, re := range runEntries {
				if !re.IsDir() || !strings.HasPrefix(re.Name(), "run-") {
					continue
				}
				statsPath := filepath.Join(metaDir, re.Name(), "run-stats.json")
				data, err := os.ReadFile(statsPath)
				if err != nil {
					continue
				}
				var st runStatsOnDisk
				if json.Unmarshal(data, &st) != nil {
					continue
				}
				if st.InputTokens == 0 && st.OutputTokens == 0 {
					continue
				}
				if st.EndTime.IsZero() {
					continue
				}
				endT := st.EndTime.UTC()
				if endT.Before(startUTC) || !endT.Before(endUTC) {
					continue
				}
				startT, _ := runStartFromName(re.Name())
				var durSec int64
				if !startT.IsZero() && endT.After(startT) {
					durSec = int64(endT.Sub(startT).Seconds())
				}
				input := int64(st.InputTokens)
				output := int64(st.OutputTokens)
				// Prefer the actual per-run dollar figure recorded by the
				// agent (see runStatsOnDisk.CostUSD). Older sidecars predate
				// that field and decode as zero, in which case we fall back
				// to the flat per-million estimate so historical runs still
				// contribute a number.
				cost := st.CostUSD
				if cost <= 0 {
					cost = estimateRunCostUSD(input, output)
				}

				view.TotalInput += input
				view.TotalOutput += output
				view.TotalCostUSD += cost
				view.TotalDurationSeconds += durSec
				view.TotalRuns++
				if !st.Success {
					view.FailedCostUSD += cost
					view.FailedRuns++
				}

				dayIdx := int(endT.Truncate(24*time.Hour).Sub(startDay) / (24 * time.Hour))
				if dayIdx >= 0 && dayIdx < days {
					b := &buckets[dayIdx]
					b.Runs++
					b.InputTokens += input
					b.OutputTokens += output
					b.CostUSD += cost
					b.TotalDurationSeconds += durSec
				}

				lg, ok := byLoop[lv.Name]
				if !ok {
					lg = &RunCostGroup{Key: lv.Name}
					byLoop[lv.Name] = lg
				}
				lg.Runs++
				lg.InputTokens += input
				lg.OutputTokens += output
				lg.CostUSD += cost
				lg.TotalDurationSeconds += durSec

				pg, ok := byPhase[phase]
				if !ok {
					pg = &RunCostGroup{Key: phase}
					byPhase[phase] = pg
				}
				pg.Runs++
				pg.InputTokens += input
				pg.OutputTokens += output
				pg.CostUSD += cost
				pg.TotalDurationSeconds += durSec

				if !issueTitleLooked {
					issueTitleLooked = true
					if d.IssueMirror != nil {
						if row := d.IssueMirror(lv.Name, n, false); row.OK {
							issueTitle = row.Title
						}
					}
				}
				ikey := lv.Name + "\t" + strconv.Itoa(n)
				ig, ok := byIssue[ikey]
				if !ok {
					ig = &RunCostIssueGroup{
						LoopName:    lv.Name,
						IssueNumber: n,
						IssueTitle:  issueTitle,
					}
					byIssue[ikey] = ig
				}
				ig.Runs++
				ig.InputTokens += input
				ig.OutputTokens += output
				ig.CostUSD += cost
				ig.TotalDurationSeconds += durSec
				rows = append(rows, RunCostRow{
					LoopName:        lv.Name,
					IssueNumber:     n,
					IssueTitle:      issueTitle,
					Phase:           phase,
					RunName:         re.Name(),
					StartTime:       startT,
					DurationSeconds: durSec,
					InputTokens:     input,
					OutputTokens:    output,
					CostUSD:         cost,
				})
			}
		}
	}

	sort.Slice(rows, func(i, j int) bool {
		if rows[i].CostUSD != rows[j].CostUSD {
			return rows[i].CostUSD > rows[j].CostUSD
		}
		return rows[i].StartTime.After(rows[j].StartTime)
	})
	if len(rows) > MaxTopCostRuns {
		rows = rows[:MaxTopCostRuns]
	}
	view.TopRuns = rows

	view.ByLoop = groupRunCosts(byLoop)
	view.ByPhase = groupRunCosts(byPhase)
	view.ByIssue = topIssueGroups(byIssue)
	view.Timeline = buckets
	return view, nil
}

// topIssueGroups flattens the per-issue accumulator into a slice sorted by
// CostUSD desc (with (loop, number) as the deterministic tiebreaker) and
// caps it at MaxTopCostIssues so the SPA table stays scannable.
func topIssueGroups(m map[string]*RunCostIssueGroup) []RunCostIssueGroup {
	out := make([]RunCostIssueGroup, 0, len(m))
	for _, g := range m {
		out = append(out, *g)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CostUSD != out[j].CostUSD {
			return out[i].CostUSD > out[j].CostUSD
		}
		if out[i].LoopName != out[j].LoopName {
			return out[i].LoopName < out[j].LoopName
		}
		return out[i].IssueNumber > out[j].IssueNumber
	})
	if len(out) > MaxTopCostIssues {
		out = out[:MaxTopCostIssues]
	}
	return out
}

// groupRunCosts flattens a group-by map into a slice sorted by CostUSD desc
// (with the key as the tiebreaker so the output is deterministic). Groups
// keyed on the empty string are kept at the bottom so a missing phase does
// not shadow a real one when totals happen to tie.
func groupRunCosts(m map[string]*RunCostGroup) []RunCostGroup {
	out := make([]RunCostGroup, 0, len(m))
	for _, g := range m {
		out = append(out, *g)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CostUSD != out[j].CostUSD {
			return out[i].CostUSD > out[j].CostUSD
		}
		if (out[i].Key == "") != (out[j].Key == "") {
			return out[j].Key == ""
		}
		return out[i].Key < out[j].Key
	})
	return out
}

// IssuesWindow returns the issues at [offset, offset+limit) of the
// newest-activity-first ordering, plus the unbounded total so the SPA knows
// whether more remain. limit is clamped to MaxIssuePageSize so a hand-crafted
// URL cannot force an unbounded read.
//
// When filter has any predicate set the result set is narrowed first (issue
// #541): total then reports the count of *matching* issues, not the unbounded
// loop size, so the SPA's "X of Y" and "Load more" maths stay correct under a
// filter. The zero IssueFilter matches everything and preserves the legacy
// behaviour.
func (d *Data) IssuesWindow(loopName string, offset, limit int, now time.Time, filter IssueFilter) ([]IssueView, int, error) {
	views, total, _, err := d.issuesWindowTimed(loopName, offset, limit, now, filter)
	return views, total, err
}

// windowTimings captures IssuesWindow's per-phase wall-clock so the loop-page
// handler can surface it (Server-Timing header + slog) and the operator can
// see which phase — the per-issue reads, the in-memory filter — dominates
// rather than guessing. See issue #967.
type windowTimings struct {
	Issues issuesTimings // the underlying issues() read (dir + readIssue×N + sort)
	Filter time.Duration // applyFilter over the full set
	Total  time.Duration // whole IssuesWindow call
}

// issuesWindowTimed is IssuesWindow with the per-phase timings exposed. The
// public IssuesWindow wraps it (dropping the timings) so its many existing
// callers keep the smaller signature; only ListLoopIssues needs the numbers.
func (d *Data) issuesWindowTimed(loopName string, offset, limit int, now time.Time, filter IssueFilter) ([]IssueView, int, windowTimings, error) {
	start := time.Now()
	var t windowTimings
	all, _, it, err := d.issues(loopName, now)
	t.Issues = it
	if err != nil {
		return nil, 0, t, err
	}
	if offset < 0 {
		offset = 0
	}
	if limit <= 0 {
		limit = DefaultIssuePageSize
	}
	if limit > MaxIssuePageSize {
		limit = MaxIssuePageSize
	}
	filterStart := time.Now()
	matched := applyFilter(all, filter, d.ciGatesFor(loopName), d.agentLabelsForLoop(loopName), now)
	t.Filter = time.Since(filterStart)
	total := len(matched)
	t.Total = time.Since(start)
	if offset >= total {
		return nil, total, t, nil
	}
	end := offset + limit
	if end > total {
		end = total
	}
	return matched[offset:end], total, t, nil
}

// ciGatesFor returns the CIGateLabel-by-prompt map for one loop. Returns nil
// when the loop fails to load (its issues already came back from issues(),
// so the failure here only affects wait classification — a nil map means
// every prompt looks gate-less, which is the safest fallback for filtering).
func (d *Data) ciGatesFor(loopName string) map[string]string {
	l, err := d.FindRepo(loopName)
	if err != nil {
		return nil
	}
	return ciGateByPrompt(l.Prompts)
}

// agentLabelsForLoop returns the InputLabel ∪ InProcessLabel set for one
// loop. Returns nil when the loop fails to load — safe fallback because the
// classifier treats an unknown label as "not agent-owned", which preserves
// the pre-#910 behaviour.
func (d *Data) agentLabelsForLoop(loopName string) map[string]bool {
	l, err := d.FindRepo(loopName)
	if err != nil {
		return nil
	}
	return agentLabelsFor(l.Prompts)
}

// applyFilter returns a new slice containing the issues that pass every
// predicate in filter, preserving the loop-view ordering. Even the zero
// filter still drops closed issues (issue #895) — the loop-view is the
// "who's waiting" list — so there is no allocation-free fast path.
func applyFilter(all []IssueView, filter IssueFilter, ciGates map[string]string, agentLabels map[string]bool, now time.Time) []IssueView {
	out := make([]IssueView, 0, len(all))
	for _, iv := range all {
		if filter.matches(iv, ciGates[iv.Prompt], agentLabels, now) {
			out = append(out, iv)
		}
	}
	return out
}

// issuesTimings captures the per-phase wall-clock of one issues() read so the
// caller — and the /loops/:name page's Server-Timing header — can attribute
// the loop page's latency to a phase instead of guessing which of the many
// per-issue meta reads dominates. See issue #967 ("measure, don't guess").
type issuesTimings struct {
	ReadDir       time.Duration // os.ReadDir of the loop's issues directory
	ReadIssues    time.Duration // sum of every readIssue call
	ReadIssuesMax time.Duration // slowest single readIssue
	Sort          time.Duration // final loop-view sort
	Total         time.Duration // whole issues() call
	Entries       int           // directory entries scanned
	Loaded        int           // issues actually materialised
	SlowestIssue  int           // issue number behind ReadIssuesMax
}

// issues is the shared read path. It materialises every IssueView for the
// loop and applies the loop-view sort. The two callers differ only in whether
// they take the full slice or a window of it.
//
// Every call emits a single "webui: issues() built" debug line with the
// per-phase timings (issue #967). It is logged here — the one place every
// loop-issue read funnels through — rather than per readIssue so the routine
// SSE-tick cadence does not flood stdout, mirroring Summaries/RecentIssues.
func (d *Data) issues(loopName string, now time.Time) ([]IssueView, int, issuesTimings, error) {
	start := time.Now()
	var t issuesTimings
	l, err := d.FindRepo(loopName)
	if err != nil {
		return nil, 0, t, err
	}
	issuesDir := filepath.Join(d.DataDir, loopName, "issues")
	readDirStart := time.Now()
	entries, err := os.ReadDir(issuesDir)
	t.ReadDir = time.Since(readDirStart)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, 0, t, nil
	}
	if err != nil {
		return nil, 0, t, err
	}
	t.Entries = len(entries)
	// One query for the whole loop instead of one per issue (see
	// Data.IssueMirrorAll). nil when no mirror is wired, in which case
	// readIssue falls back to its per-issue lookup.
	//
	// The numbers come from the directory listing above, so the batch reads
	// exactly what the per-issue path would have and cannot drift as the
	// never-pruned mirror outgrows the filesystem.
	var mirrored map[int]IssueMirrorRow
	if d.IssueMirrorAll != nil {
		numbers := make([]int, 0, len(entries))
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			if n, ok := metaDirNumber(e.Name()); ok {
				numbers = append(numbers, n)
			}
		}
		mirrored = d.IssueMirrorAll(loopName, numbers)
	}
	out := make([]IssueView, 0, len(entries))
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		n, ok := metaDirNumber(e.Name())
		if !ok {
			continue
		}
		riStart := time.Now()
		var pre *IssueMirrorRow
		if mirrored != nil {
			if row, ok := mirrored[n]; ok {
				pre = &row
			} else {
				// Mirrored set but this issue absent: an explicit miss, not a
				// reason to fall back to a point query that would also miss.
				pre = &IssueMirrorRow{}
			}
		}
		v, err := d.readIssue(loopName, n, l, now, false, pre)
		elapsed := time.Since(riStart)
		if err != nil {
			return nil, 0, t, err
		}
		t.ReadIssues += elapsed
		if elapsed > t.ReadIssuesMax {
			t.ReadIssuesMax = elapsed
			t.SlowestIssue = n
		}
		out = append(out, v)
	}
	t.Loaded = len(out)
	sortStart := time.Now()
	sort.SliceStable(out, func(i, j int) bool {
		// Primary: LatestRunStart desc, with no-run issues sinking to the
		// bottom. Tiebreaker: issue number desc, so the newest issue still
		// floats to the top when neither side has a run.
		a, b := out[i], out[j]
		if a.HasLatestRun != b.HasLatestRun {
			return a.HasLatestRun
		}
		if a.HasLatestRun && !a.LatestRunStart.Equal(b.LatestRunStart) {
			return a.LatestRunStart.After(b.LatestRunStart)
		}
		return a.Number > b.Number
	})
	t.Sort = time.Since(sortStart)
	t.Total = time.Since(start)
	slog.Debug("webui: issues() built",
		"component", "webui",
		"loop", loopName,
		"entries_scanned", t.Entries,
		"issues_loaded", t.Loaded,
		"read_dir_ms", t.ReadDir.Milliseconds(),
		"read_issues_ms", t.ReadIssues.Milliseconds(),
		"read_issues_max_ms", t.ReadIssuesMax.Milliseconds(),
		"slowest_issue", t.SlowestIssue,
		"sort_ms", t.Sort.Milliseconds(),
		"duration_ms", t.Total.Milliseconds())
	return out, len(out), t, nil
}

// RecentIssueRow is one entry of the cross-loop "last issues" strip surfaced
// on the dashboard (issue #755). It carries the small subset of IssueView the
// strip renders (identity, status badge inputs, sort key) so the dashboard
// payload stays bounded even on a deployment with many loops.
type RecentIssueRow struct {
	Loop           string
	Number         int
	Title          string
	Prompt         string
	IssueURL       string
	LatestRunStart time.Time
	WaitState      WaitState
	Stub           bool

	// PlanPRNumber / PlanPRURL / PlanPRState and their code-PR counterparts
	// mirror the same fields on IssueView so the "Last issues" strip on the
	// dashboard can show a PR column (with the same open/merged/closed
	// state badges) without a per-row detail fetch. Empty state means the
	// forge mirror has not synced the PR yet (or the daemon has no mirror
	// wired). See issue #926.
	PlanPRNumber int
	PlanPRURL    string
	PlanPRState  string
	CodePRNumber int
	CodePRURL    string
	CodePRState  string

	BlockedReason string
	BlockedDetail string
	BlockedUntil  time.Time
}

// RecentIssues returns the most recently active issues across every loop,
// sorted by LatestRunStart desc with the issue number as the tiebreaker (same
// ordering the loop view uses within one loop). Issues without a recorded
// run are excluded — the strip is meant to show "what has moved lately", and
// a never-run stub would otherwise pin to the top forever.
//
// limit is clamped to (0, MaxRecentIssues]; a non-positive value falls back
// to DefaultRecentIssues. A loop whose issues cannot be read is skipped
// silently so one broken loop does not blank the whole strip — the operator
// still sees the other loops' activity.
func (d *Data) RecentIssues(now time.Time, limit int) ([]RecentIssueRow, error) {
	// See Summaries for why this is instrumented (issue #908). RecentIssues
	// re-walks the same issues directories, so its wall-clock cost is a
	// second, independent knob to watch.
	start := time.Now()
	defer func() {
		slog.Debug("webui: RecentIssues built",
			"component", "webui",
			"duration_ms", time.Since(start).Milliseconds())
	}()
	if limit <= 0 {
		limit = DefaultRecentIssues
	}
	if limit > MaxRecentIssues {
		limit = MaxRecentIssues
	}
	loops, err := d.Loops()
	if err != nil {
		return nil, err
	}
	// Pre-size for a small number of rows per loop; the actual per-loop
	// count varies wildly so this is just a hint, not a bound.
	out := make([]RecentIssueRow, 0, len(loops)*4)
	for _, lv := range loops {
		issues, _, _, err := d.issues(lv.Name, now)
		if err != nil {
			continue
		}
		ciGates := d.ciGatesFor(lv.Name)
		agentLabels := d.agentLabelsForLoop(lv.Name)
		for _, iv := range issues {
			if !iv.HasLatestRun {
				continue
			}
			out = append(out, RecentIssueRow{
				Loop:           lv.Name,
				Number:         iv.Number,
				Title:          iv.Title,
				Prompt:         iv.Prompt,
				IssueURL:       iv.IssueURL,
				LatestRunStart: iv.LatestRunStart,
				WaitState:      ClassifyWait(iv, ciGates[iv.Prompt], agentLabels),
				Stub:           iv.Stub,
				PlanPRNumber:   iv.PlanPRNumber,
				PlanPRURL:      iv.PlanPRURL,
				PlanPRState:    iv.PlanPRState,
				CodePRNumber:   iv.CodePRNumber,
				CodePRURL:      iv.CodePRURL,
				CodePRState:    iv.CodePRState,
				BlockedReason:  iv.BlockedReason,
				BlockedDetail:  iv.BlockedDetail,
				BlockedUntil:   iv.BlockedUntil,
			})
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if !a.LatestRunStart.Equal(b.LatestRunStart) {
			return a.LatestRunStart.After(b.LatestRunStart)
		}
		return a.Number > b.Number
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// WaitingRow is one entry of the cross-loop "Waiting for you" view (issue
// #1037). It carries the same small subset of IssueView as RecentIssueRow so
// the sections render with the identical status/PR badges, minus the fields
// that view does not use.
type WaitingRow struct {
	Loop           string
	Number         int
	Title          string
	Prompt         string
	IssueURL       string
	WaitState      WaitState
	LatestRunStart time.Time
	HasLatestRun   bool

	PlanPRNumber int
	PlanPRURL    string
	PlanPRState  string
	CodePRNumber int
	CodePRURL    string
	CodePRState  string
}

// WaitingForYouView is the cross-loop "Waiting for you" payload (issue #1037):
// the issues whose next move is a human's, split into the three ordered
// sections the dashboard renders top-to-bottom, plus per-loop counts and a
// grand total so the breadcrumb badges read off the same snapshot.
type WaitingForYouView struct {
	// NeedSupervisor holds issues carrying the NeedSupervisor escalation label
	// (WaitStateSupervisor). Shown first — a stuck loop needs attention before
	// routine review work.
	NeedSupervisor []WaitingRow
	// PRsReady holds issues whose agent finished (WaitStateHuman) and left an
	// open code PR for a human to merge. Oldest-activity first. Rows whose code
	// PR is not CI-green — a recorded "failure" or "pending" verdict — are
	// excluded: the human cannot merge them yet, so they are waiting on CI, not
	// on a human (issue #1064). NeedSupervisor issues are never in this bucket,
	// so the "except NeedSupervisor" carve-out is satisfied automatically.
	PRsReady []WaitingRow
	// WaitingHuman holds the remaining WaitStateHuman issues (plan-questions,
	// plan-done, code-done without an open code PR, …). Newest-activity first,
	// unlike the two sections above (issue #1124): these are fresh questions and
	// finished plans a human reviews, so the freshest belongs on top — matching
	// the "Newest at top" convention the loop-view issue list and issue timeline
	// already use.
	WaitingHuman []WaitingRow

	// Counts is the per-loop total across all three sections, so the repo
	// breadcrumb badge can render its number without re-walking. Total is the
	// same sum across every loop, for the Dashboard breadcrumb badge.
	Counts map[string]int
	Total  int
}

// WaitingForYou walks every loop and buckets the issues a human still owes a
// move on into the three "Waiting for you" sections (issue #1037). It reuses
// ClassifyWait so the sections stay in lockstep with the loop-view chips: an
// issue is a supervisor escalation, a merge-ready PR, or a plain human wait —
// never two at once. NeedSupervisor and PRsReady order oldest agent activity
// first (the mirror carries no issue creation timestamp, so LatestRunStart is
// the closest stable "has waited longest" signal); WaitingHuman orders newest
// first instead (issue #1124), matching the repo-wide "Newest at top"
// convention. In both directions rows with no recorded run sink to the bottom.
// A merge-ready PRsReady row whose code PR is not CI-green is excluded — it is
// waiting on CI, not on a human (issue #1064); NeedSupervisor issues are never
// in that bucket, so the escalation carve-out holds automatically.
// A loop whose issues cannot be read is skipped silently so one broken loop
// does not blank the whole view.
func (d *Data) WaitingForYou(now time.Time) (WaitingForYouView, error) {
	// Instrumented like Summaries / RecentIssues (issue #908): this walk rides
	// on the same 5s dashboard tick, so its wall-clock cost is a knob to watch.
	start := time.Now()
	defer func() {
		slog.Debug("webui: WaitingForYou built",
			"component", "webui",
			"duration_ms", time.Since(start).Milliseconds())
	}()
	loops, err := d.Loops()
	if err != nil {
		return WaitingForYouView{}, err
	}
	view := WaitingForYouView{Counts: make(map[string]int, len(loops))}
	for _, lv := range loops {
		issues, _, _, err := d.issues(lv.Name, now)
		if err != nil {
			continue
		}
		ciGates := d.ciGatesFor(lv.Name)
		agentLabels := d.agentLabelsForLoop(lv.Name)
		for _, iv := range issues {
			wait := ClassifyWait(iv, ciGates[iv.Prompt], agentLabels)
			row := WaitingRow{
				Loop:           lv.Name,
				Number:         iv.Number,
				Title:          iv.Title,
				Prompt:         iv.Prompt,
				IssueURL:       iv.IssueURL,
				WaitState:      wait,
				LatestRunStart: iv.LatestRunStart,
				HasLatestRun:   iv.HasLatestRun,
				PlanPRNumber:   iv.PlanPRNumber,
				PlanPRURL:      iv.PlanPRURL,
				PlanPRState:    iv.PlanPRState,
				CodePRNumber:   iv.CodePRNumber,
				CodePRURL:      iv.CodePRURL,
				CodePRState:    iv.CodePRState,
			}
			switch {
			case wait == WaitStateSupervisor:
				view.NeedSupervisor = append(view.NeedSupervisor, row)
			case wait == WaitStateHuman && iv.CodePRNumber > 0 && iv.CodePRState == "open":
				if !codePRCIGreen(iv) {
					continue // waiting on CI, not on a human (issue #1064)
				}
				view.PRsReady = append(view.PRsReady, row)
			case wait == WaitStateHuman:
				view.WaitingHuman = append(view.WaitingHuman, row)
			default:
				continue
			}
			view.Counts[lv.Name]++
			view.Total++
		}
	}
	sortWaitingOldestFirst(view.NeedSupervisor)
	sortWaitingOldestFirst(view.PRsReady)
	sortWaitingNewestFirst(view.WaitingHuman)
	return view, nil
}

// codePRCIGreen reports whether an issue's open code PR is safe to surface in
// the "Waiting for you" PRsReady section (issue #1064). A recorded "failure" or
// "pending" verdict means the human cannot merge yet — the issue is waiting on
// CI, not on a human — so it is excluded. "success" and an empty (unrecorded)
// status are treated as green: prompts without a CI gate never record a verdict,
// so an empty status must not hide an otherwise merge-ready PR.
func codePRCIGreen(iv IssueView) bool {
	switch iv.CodePRCIStatus {
	case "failure", "pending":
		return false
	default:
		return true
	}
}

// sortWaitingOldestFirst orders a "Waiting for you" section oldest agent
// activity first: rows with a recorded run come first sorted by LatestRunStart
// ascending, then the run-less rows by issue number ascending. Stable so equal
// keys keep the loop-walk order.
func sortWaitingOldestFirst(rows []WaitingRow) {
	sort.SliceStable(rows, func(i, j int) bool {
		a, b := rows[i], rows[j]
		if a.HasLatestRun != b.HasLatestRun {
			return a.HasLatestRun
		}
		if a.HasLatestRun && !a.LatestRunStart.Equal(b.LatestRunStart) {
			return a.LatestRunStart.Before(b.LatestRunStart)
		}
		return a.Number < b.Number
	})
}

// sortWaitingNewestFirst orders a "Waiting for you" section newest agent
// activity first — the mirror image of sortWaitingOldestFirst, used for the
// WaitingHuman section (issue #1124): rows with a recorded run come first
// sorted by LatestRunStart descending, then the run-less rows by issue number
// descending. Rows with no run still sink to the bottom. Stable so equal keys
// keep the loop-walk order.
func sortWaitingNewestFirst(rows []WaitingRow) {
	sort.SliceStable(rows, func(i, j int) bool {
		a, b := rows[i], rows[j]
		if a.HasLatestRun != b.HasLatestRun {
			return a.HasLatestRun
		}
		if a.HasLatestRun && !a.LatestRunStart.Equal(b.LatestRunStart) {
			return a.LatestRunStart.After(b.LatestRunStart)
		}
		return a.Number > b.Number
	})
}

// Issue returns the detailed view of one issue. Only the first
// DefaultRunPageSize most recent runs are materialised — the rest are
// reachable via IssueRuns through the "show older runs" affordance — so the
// page paints quickly even when an issue has been retried many times.
func (d *Data) Issue(loopName string, number int, now time.Time) (*IssueDetail, error) {
	l, err := d.FindRepo(loopName)
	if err != nil {
		return nil, err
	}
	metaDir := filepath.Join(d.DataDir, loopName, "issues", strconv.Itoa(number)+MetaSuffix)
	if _, err := os.Stat(metaDir); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fs.ErrNotExist
		}
		return nil, err
	}
	base, err := d.readIssue(loopName, number, l, now, true, nil)
	if err != nil {
		return nil, err
	}
	// Surface why the issue was escalated (issue #1317). Gated on the label so
	// the loop-list read path (which also calls readIssue) never pays for the
	// comment lookup — only the single issue-detail page does.
	if d.IssueComments != nil && slices.Contains(base.Labels, loop.SupervisorLabel) {
		base.SupervisorReason = d.supervisorReason(loopName, number)
	}
	runs, total, err := d.runsWindow(loopName, number, metaDir, 0, DefaultRunPageSize)
	if err != nil {
		return nil, err
	}
	if len(runs) > 0 {
		runs[0].Expanded = true
	}
	timeline, err := readTimelineCache(metaDir)
	if err != nil {
		return nil, err
	}
	return &IssueDetail{IssueView: base, Runs: runs, TotalRuns: total, Timeline: timeline}, nil
}

// supervisorReason returns the human-facing escalation reason for an issue: the
// text of the most recent agentloop NeedSupervisor comment (the one
// failWithLabels posts) with the restart footer and AgentLoop UI links
// stripped, or empty when no such comment is mirrored. Comments arrive
// oldest-first, so it scans newest-first and returns the first escalation
// comment it finds — matching the "most recent reason wins" the SPA renders.
// Only meaningful while the issue carries SupervisorLabel; the caller gates on
// that so the loop-list read path never pays for the comment lookup (#1317).
func (d *Data) supervisorReason(loopName string, number int) string {
	comments, ok := d.IssueComments(loopName, number)
	if !ok {
		return ""
	}
	for i := len(comments) - 1; i >= 0; i-- {
		if reason, ok := loop.EscalationReason(comments[i].Body); ok {
			return reason
		}
	}
	return ""
}

// PlanDiffView is the before/after snapshot of an issue's plan-block. Current
// is the plan text currently sitting in the issue body's managed section;
// Prev is the immediately-prior revision, or empty when no earlier revision
// has been recorded (first-ever plan, or the meta store was cleared). See
// planPrevBodyKey / publishPlanPR for the write side (issue #593).
type PlanDiffView struct {
	Prev    string
	Current string
}

// PlanDiff returns the current plan-block and the immediately-prior revision
// so the Web UI can render a before/after view. The current plan is extracted
// from the issue body's `<!-- agentloop:<prompt> -->` managed section; the
// previous plan is read from planPrevBodyKey. Returns fs.ErrNotExist when the
// meta dir is absent (unknown issue) or when the issue body carries no plan
// block yet — a plan-diff page for such an issue would have nothing to
// render, so the API surfaces a plain 404.
func (d *Data) PlanDiff(loopName string, number int) (PlanDiffView, error) {
	if _, err := d.FindRepo(loopName); err != nil {
		return PlanDiffView{}, err
	}
	metaDir := filepath.Join(d.DataDir, loopName, "issues", strconv.Itoa(number)+MetaSuffix)
	if _, err := os.Stat(metaDir); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return PlanDiffView{}, fs.ErrNotExist
		}
		return PlanDiffView{}, err
	}
	store := meta.New(metaDir)
	prompt, _, err := store.Get("prompt")
	if err != nil {
		return PlanDiffView{}, err
	}
	prompt = strings.TrimSpace(prompt)
	body := ""
	if d.IssueMirror != nil {
		if row := d.IssueMirror(loopName, number, true); row.OK {
			body = row.Body
		}
	}
	// The plan section is keyed on the prompt name that produced it. We do
	// not know which prompt owns the block up front — some loops have more
	// than one — so if the prompt meta key is set we look for that section
	// first, otherwise (and as a fallback) we probe the well-known "plan"
	// name that ships in the default loop config.
	current := ""
	if prompt != "" {
		current = loop.ExtractManagedSection(body, loop.PlanSectionMarker(prompt))
	}
	if current == "" {
		current = loop.ExtractManagedSection(body, loop.PlanSectionMarker("plan"))
	}
	if current == "" {
		return PlanDiffView{}, fs.ErrNotExist
	}
	prev, _, err := store.Get(loop.PlanPrevBodyKey)
	if err != nil {
		return PlanDiffView{}, err
	}
	return PlanDiffView{Prev: prev, Current: current}, nil
}

// PRInfo is the subset of a mirrored PR row the Web UI needs to fetch and
// diff a PR (issue #679). BaseBranch/HeadBranch are the refs on origin
// (unqualified names, e.g. "main"); HeadSHA is optional and used only to
// verify the fetched head matches the mirror's expectation.
type PRInfo struct {
	Number     int
	BaseBranch string
	HeadBranch string
	HeadSHA    string
	HTMLURL    string
	// Author is the login that opened the PR ("" when the mirror does not
	// know it yet). The takeover and merge actions refuse a PR whose known
	// author is not allowlisted (guettli/agentloop#1596).
	Author string
}

// PRDiffFile is one file in a [PRDiffView]. OldText / NewText are the raw
// file contents on each side of the diff (empty for A/D). Truncated is set
// when the file is larger than [clone.MaxDiffFileBytes]; in that case both
// text fields are empty and the client renders a stub. Binary files behave
// the same way — content is not returned.
type PRDiffFile struct {
	Path      string
	OldPath   string
	Status    string
	Additions int
	Deletions int
	Binary    bool
	Truncated bool
	OldText   string
	NewText   string
}

// PRDiffView is the payload for the Web UI's PR-diff page (issue #679). It
// is a three-dot diff (merge-base(base, head) → head), so the diff shows
// what the PR added on top of the base — matching GitHub's default.
type PRDiffView struct {
	Number       int
	BaseBranch   string
	HeadBranch   string
	BaseSHA      string
	HeadSHA      string
	MergeBaseSHA string
	HTMLURL      string
	Files        []PRDiffFile
}

// PRDiffFetchTimeout bounds the `git fetch` that [Data.PRDiff] runs against
// the forge (issue #1015). It caps both the inline fetch taken when a PR's
// refs are not yet in the clone-cache and the background refresh kicked off
// when they are, so a slow, rate-limited or hung forge cannot stall the HTTP
// handler serving the diff.
const PRDiffFetchTimeout = 5 * time.Second

// PRDiff computes the three-dot diff between a PR's base and head branches
// using the shared clone-cache. The PR is located from per-issue meta
// (code-pr-number, falling back to plan-pr-number) and its branch names are
// resolved via [Data.PRLookup]. Returns [fs.ErrNotExist] when the issue has
// no recorded PR, [ErrNoPRLookup] when PRLookup is unwired.
//
// The diff is served local-first: when both refs are already present in the
// clone-cache (the common case — the daemon's mirror keeps them fresh) the
// diff is built straight from local objects with no inline network call, and
// a bounded background fetch refreshes the cache for the next load. Only when
// a required ref is missing locally does PRDiff fetch inline, and that fetch
// is capped at [PRDiffFetchTimeout] so a slow forge cannot stall the response
// — on timeout it falls through to whatever refs exist locally. The view thus
// stays useful even offline.
func (d *Data) PRDiff(loopName string, number int) (PRDiffView, error) {
	if _, err := d.FindRepo(loopName); err != nil {
		return PRDiffView{}, err
	}
	metaDir := filepath.Join(d.DataDir, loopName, "issues", strconv.Itoa(number)+MetaSuffix)
	if _, err := os.Stat(metaDir); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return PRDiffView{}, fs.ErrNotExist
		}
		return PRDiffView{}, err
	}
	store := meta.New(metaDir)
	prNum, _ := readPRMeta(store, "code-pr-number", "code-pr-url")
	if prNum == 0 {
		prNum, _ = readPRMeta(store, "plan-pr-number", "plan-pr-url")
	}
	if prNum == 0 {
		return PRDiffView{}, fs.ErrNotExist
	}
	if d.PRLookup == nil {
		return PRDiffView{}, ErrNoPRLookup
	}
	info, ok := d.PRLookup(loopName, prNum)
	if !ok || info.BaseBranch == "" || info.HeadBranch == "" {
		return PRDiffView{}, fs.ErrNotExist
	}
	view, err := d.computePRDiff(loopName, info)
	if err != nil {
		return PRDiffView{}, err
	}
	return view, nil
}

// computePRDiff runs the fetch + diff sequence for info against the shared
// clone-cache. Split out so tests can drive it with a hand-crafted PRInfo
// without going through the per-issue meta lookup.
func (d *Data) computePRDiff(loopName string, info PRInfo) (PRDiffView, error) {
	// Local resolve/diff steps touch only the object DB and are fast, so they
	// run on a background context that a slow network fetch can never truncate.
	ctx := context.Background()
	cacheDir := filepath.Join(d.DataDir, loopName, "clone-cache")
	if _, err := os.Stat(cacheDir); err != nil {
		return PRDiffView{}, fmt.Errorf("webui: PRDiff: clone cache %s: %w", cacheDir, err)
	}

	// Local-first: resolve both refs from the clone-cache without touching the
	// network. When both are already present the diff is served straight from
	// local objects and the cache is refreshed in the background so the next
	// load is fresh (issue #1015) — the HTTP handler never blocks on git fetch.
	baseSHA, baseErr := clone.ResolveRef(ctx, cacheDir, "origin/"+info.BaseBranch)
	headSHA, headErr := clone.ResolveRef(ctx, cacheDir, "origin/"+info.HeadBranch)
	if baseErr == nil && headErr == nil {
		d.backgroundFetchRefs(cacheDir, info.BaseBranch, info.HeadBranch)
	} else {
		// A required ref is missing locally (first-ever view of this PR, or a
		// branch pushed since the mirror last synced). Fetch inline, but bound
		// the network call so a slow or rate-limited forge cannot stall the
		// response indefinitely; on timeout we fall through to whatever refs
		// already exist locally. Best-effort — the operator sees stale (or no)
		// results if this fails but the page still renders.
		fetchCtx, cancel := context.WithTimeout(ctx, PRDiffFetchTimeout)
		_ = clone.FetchRefs(fetchCtx, cacheDir, d.HelperCmd, info.BaseBranch, info.HeadBranch)
		cancel()
		if baseErr != nil {
			baseSHA, baseErr = clone.ResolveRef(ctx, cacheDir, "origin/"+info.BaseBranch)
		}
		if headErr != nil {
			headSHA, headErr = clone.ResolveRef(ctx, cacheDir, "origin/"+info.HeadBranch)
		}
	}

	if baseErr != nil {
		return PRDiffView{}, fmt.Errorf("webui: PRDiff: resolve base %s: %w", info.BaseBranch, baseErr)
	}
	if headErr != nil {
		// The head branch is gone (typical after merge + auto-delete on
		// GitHub). Fall back to the mirror's last-known HeadSHA: the commit
		// object is usually still present in the local pack even after the
		// ref is pruned, so the diff can still render against that SHA.
		if info.HeadSHA == "" {
			return PRDiffView{}, ErrPRRefsGone
		}
		var err error
		headSHA, err = clone.ResolveRef(ctx, cacheDir, info.HeadSHA)
		if err != nil {
			return PRDiffView{}, ErrPRRefsGone
		}
	}
	mb, err := clone.MergeBase(ctx, cacheDir, baseSHA, headSHA)
	if err != nil {
		// Fall back to two-dot when the branches have no shared ancestor
		// (rare — forced push of an unrelated history). GitHub shows a
		// warning in that case; we just diff base..head directly.
		mb = baseSHA
	}
	files, err := clone.DiffFiles(ctx, cacheDir, mb, headSHA)
	if err != nil {
		return PRDiffView{}, err
	}
	view := PRDiffView{
		Number:       info.Number,
		BaseBranch:   info.BaseBranch,
		HeadBranch:   info.HeadBranch,
		BaseSHA:      baseSHA,
		HeadSHA:      headSHA,
		MergeBaseSHA: mb,
		HTMLURL:      info.HTMLURL,
		Files:        make([]PRDiffFile, 0, len(files)),
	}
	for _, fc := range files {
		f := PRDiffFile{
			Path:      fc.Path,
			OldPath:   fc.OldPath,
			Status:    fc.Status,
			Additions: fc.Additions,
			Deletions: fc.Deletions,
			Binary:    fc.Binary,
		}
		if !fc.Binary {
			// Old side: path from OldPath when the entry is a rename, else
			// Path. Skipped for adds (no base-side blob).
			if fc.Status != "A" {
				oldPath := fc.Path
				if fc.OldPath != "" {
					oldPath = fc.OldPath
				}
				data, tooLarge, err := clone.FileContentAt(ctx, cacheDir, mb, oldPath)
				if err != nil {
					return PRDiffView{}, err
				}
				if tooLarge {
					f.Truncated = true
				} else {
					f.OldText = string(data)
				}
			}
			if fc.Status != "D" {
				data, tooLarge, err := clone.FileContentAt(ctx, cacheDir, headSHA, fc.Path)
				if err != nil {
					return PRDiffView{}, err
				}
				if tooLarge {
					f.Truncated = true
				} else {
					f.NewText = string(data)
				}
			}
		}
		view.Files = append(view.Files, f)
	}
	return view, nil
}

// backgroundFetchRefs refreshes a PR's refs in the clone-cache off the request
// path (issue #1015). It returns immediately: the fetch runs in a detached
// goroutine on its own [PRDiffFetchTimeout]-bounded context, so a slow forge
// only makes the *next* diff view stale, never the current response. Fetches
// are coalesced per clone-cache dir via prFetchInFlight so overlapping diff
// views do not pile up concurrent `git fetch` processes. Failures are logged
// at debug and otherwise ignored — the diff already rendered from local refs.
func (d *Data) backgroundFetchRefs(cacheDir string, refs ...string) {
	if _, inFlight := d.prFetchInFlight.LoadOrStore(cacheDir, struct{}{}); inFlight {
		return // a refresh for this cache is already running
	}
	go func() {
		defer d.prFetchInFlight.Delete(cacheDir)
		ctx, cancel := context.WithTimeout(context.Background(), PRDiffFetchTimeout)
		defer cancel()
		if err := clone.FetchRefs(ctx, cacheDir, d.HelperCmd, refs...); err != nil {
			slog.Debug("webui: PRDiff background ref refresh failed",
				"cacheDir", cacheDir, "err", err)
		}
	}()
}

// IssueRuns returns the slice of runs starting at offset (newest-first),
// bounded by limit. The total count is returned alongside so callers know
// whether more runs remain after this batch. limit is clamped to
// MaxRunPageSize so a hand-crafted URL cannot force an unbounded read.
func (d *Data) IssueRuns(loopName string, number, offset, limit int) ([]RunView, int, error) {
	if _, err := d.FindRepo(loopName); err != nil {
		return nil, 0, err
	}
	metaDir := filepath.Join(d.DataDir, loopName, "issues", strconv.Itoa(number)+MetaSuffix)
	if _, err := os.Stat(metaDir); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, 0, fs.ErrNotExist
		}
		return nil, 0, err
	}
	if offset < 0 {
		offset = 0
	}
	if limit <= 0 {
		limit = DefaultRunPageSize
	}
	if limit > MaxRunPageSize {
		limit = MaxRunPageSize
	}
	return d.runsWindow(loopName, number, metaDir, offset, limit)
}

// runsWindow lists every run directory under metaDir, sorts the start times
// newest-first, then materialises only the runs at [offset, offset+limit).
// The total count is the unbounded length of the underlying list. Listing run
// dir names is one ReadDir; the per-run agent.ReadResult is only paid for the
// runs that will actually render.
func (d *Data) runsWindow(loopName string, issueNum int, metaDir string, offset, limit int) ([]RunView, int, error) {
	store := meta.New(metaDir)
	starts, err := store.RunStarts()
	if err != nil {
		return nil, 0, err
	}
	sort.Slice(starts, func(i, j int) bool { return starts[i].After(starts[j]) })
	total := len(starts)
	if offset >= total {
		return nil, total, nil
	}
	end := offset + limit
	if end > total {
		end = total
	}
	runs := make([]RunView, 0, end-offset)
	for _, t := range starts[offset:end] {
		runDir := filepath.Join(metaDir, runDirName(t))
		var res *agent.Result
		if r, err := d.readResult(runDir); err == nil {
			res = &r
		}
		name := filepath.Base(runDir)
		runs = append(runs, RunView{
			Name:     name,
			ID:       runDirID(name),
			Start:    t,
			Result:   res,
			LoopName: loopName,
			IssueNum: issueNum,
			Account:  readRunAccount(runDir),
		})
	}
	return runs, total, nil
}

// readRunConfig returns the acpx-config the dispatcher staged in the run
// directory, or (nil, false) when the file is missing/malformed. The
// dispatcher writes the loop's acpx-config (which carries the agent name,
// account label and prompt args) next to the rendered prompt for every
// dispatched run, so newly-launched runs always have it; older runs predating
// that staging step do not.
func readRunConfig(runDir string) (*agent.Config, bool) {
	cfg, err := agent.LoadConfig(filepath.Join(runDir, agent.AcpxConfigFile))
	if err != nil {
		return nil, false
	}
	return cfg, true
}

// readRunAccount returns the operator-supplied account label stored in the
// run directory's acpx-config, or "" when the file is missing/malformed.
// See readRunConfig.
func readRunAccount(runDir string) string {
	cfg, ok := readRunConfig(runDir)
	if !ok {
		return ""
	}
	return cfg.Account
}

// vendorForAgent maps a known acpx agent name to the display name of the
// vendor behind it, falling back to the agent name itself (title-cased) for
// tools not in the table so the field is still meaningful for any acpx tool,
// not just the ones listed. Returns "" for an empty agent name. Extending the
// table with a new tool is a one-line change.
func vendorForAgent(agentName string) string {
	switch agentName {
	case "":
		return ""
	case "claude":
		return "Anthropic"
	case "codex":
		return "OpenAI"
	case "gemini":
		return "Google"
	default:
		r, size := utf8.DecodeRuneInString(agentName)
		return string(unicode.ToUpper(r)) + agentName[size:]
	}
}

// vendorForConfig maps the resolved acpx-config to a display vendor name.
// For OpenRouter providers, it returns "OpenRouter" so the user/operator can
// immediately see OpenRouter was used rather than direct Anthropic/OpenAI.
func vendorForConfig(cfg *agent.Config) string {
	if cfg == nil {
		return ""
	}
	if cfg.IsOpenRouter() || strings.EqualFold(cfg.Provider, "openrouter") {
		return "OpenRouter"
	}
	if cfg.Provider != "" {
		r, size := utf8.DecodeRuneInString(cfg.Provider)
		return string(unicode.ToUpper(r)) + cfg.Provider[size:]
	}
	return vendorForAgent(cfg.Agent)
}

// requestedModelFromConfig extracts the model the loop asked acpx for from the
// resolved acpx-config, checking Config.Model, GlobalArgs, and PromptArgs.
func requestedModelFromConfig(cfg *agent.Config) string {
	if cfg == nil {
		return ""
	}
	if cfg.Model != "" {
		return cfg.Model
	}
	if m := requestedModelFromArgs(cfg.PromptArgs); m != "" {
		return m
	}
	if m := requestedModelFromArgs(cfg.GlobalArgs); m != "" {
		return m
	}
	return ""
}

// requestedModelFromArgs extracts the model the loop asked acpx for from a
// config's prompt args, handling both the `--model X` and `--model=X` forms.
// Returns "" when no --model flag is present. This is the *requested* model,
// which acpx may not honour (it can fall back to a different one, and a
// resumed session keeps whichever model it first bound to) — the effective
// model is read separately from the ACP stream (agent.Result.Model).
func requestedModelFromArgs(args []string) string {
	for i, a := range args {
		if a == "--model" {
			if i+1 < len(args) {
				return args[i+1]
			}
			return ""
		}
		if strings.HasPrefix(a, "--model=") {
			return strings.TrimPrefix(a, "--model=")
		}
	}
	return ""
}

// runDirID returns a dot-free id derived from a run directory name. The raw
// name carries a dot (the fractional-seconds separator) that some DOM
// selectors and SPA-side keys handle poorly, so we strip it before handing
// the id to the SPA as a stable DOM key.
func runDirID(name string) string {
	return strings.ReplaceAll(name, ".", "")
}

// readIssue builds one IssueView. withBody controls whether the issue's
// markdown is fetched from the mirror and the two fields derived from it
// (OpenQuestions, PlanDefect) are computed. The loop view passes false: it
// renders neither -- both appear only on the issue detail page -- and paying
// for them once per issue per 5s sweep was ~31 GB of the daemon's ~60 GB of
// readIssue allocation (issue #1452).
// mirrored is the prefetched mirror row for this issue, or nil to look it up.
// The loop view passes one in from a single batch query; the detail view, which
// reads exactly one issue (and needs the body), passes nil.
func (d *Data) readIssue(loopName string, n int, repo *config.Repo, now time.Time, withBody bool, mirrored *IssueMirrorRow) (IssueView, error) {
	cfg := repo.Config
	metaDir := filepath.Join(d.DataDir, loopName, "issues", strconv.Itoa(n)+MetaSuffix)
	v := IssueView{
		Number:          n,
		RateLimitMax:    cfg.RateLimitMax,
		RateLimitWindow: cfg.RateLimitWindow,
		IssueURL:        issueURL(cfg.RepoURL, n),
	}
	if info, ok, err := lock.Read(filepath.Join(metaDir, "agent.lock")); err != nil {
		return v, err
	} else if ok {
		v.HasLock = true
		// Running, not Live: a Kubernetes lock has no PID to probe (#1537).
		v.LockLive = lock.Running(info)
		v.LockPID = info.PID
		v.LockMatch = info.Match
	}
	store := meta.New(metaDir)
	if prompt, ok, err := store.Get("prompt"); err == nil && ok {
		v.Prompt = strings.TrimSpace(prompt)
	}
	if _, ok, err := store.Get("session"); err == nil && ok {
		v.HasSession = true
	}
	if runDir, ok, err := store.LatestRunDir(); err == nil && ok {
		v.LatestRun = filepath.Base(runDir)
		if t, ok, err := store.LatestRunStart(); err == nil && ok {
			v.HasLatestRun = true
			v.LatestRunStart = t
		}
		if r, err := d.readResult(runDir); err == nil {
			v.Result = &r
		}
	}
	if count, err := store.StartsWithin(cfg.RateLimitWindow, now); err == nil {
		v.RateLimitCount = count
	}
	// Per-issue meta keys recorded by internal/loop when it opens/discovers
	// the plan PR and the code PR. Hard-coded here (rather than imported)
	// so this read-only filesystem viewer stays decoupled from the loop
	// package; see internal/loop/locks.go for the authoritative names.
	v.PlanPRNumber, v.PlanPRURL = readPRMeta(store, "plan-pr-number", "plan-pr-url")
	v.CodePRNumber, v.CodePRURL = readPRMeta(store, "code-pr-number", "code-pr-url")
	if s, ok, err := store.Get("code-pr-ci-status"); err == nil && ok {
		v.CodePRCIStatus = strings.TrimSpace(s)
	}
	// Record whether an earlier plan revision exists so the SPA can hide the
	// "Plan diff" link when there is nothing to diff. The plan flow writes this
	// key only when a plan actually changed, so a non-empty value means the
	// plan-diff page has a before/after to show (issue #1042).
	if prev, ok, err := store.Get(loop.PlanPrevBodyKey); err == nil && ok {
		v.HasPlanDiff = strings.TrimSpace(prev) != ""
	}
	if d.PRState != nil {
		if v.PlanPRNumber > 0 {
			if state, ok := d.PRState(loopName, v.PlanPRNumber); ok {
				v.PlanPRState = state
			}
		}
		if v.CodePRNumber > 0 {
			if state, ok := d.PRState(loopName, v.CodePRNumber); ok {
				v.CodePRState = state
			}
		}
	}
	// Read the per-issue "why is nothing happening" record written by the
	// loop. Surfaced in the UI as a status badge so a rate-limited issue is
	// distinguishable from idle. A read error is treated as "no block"; the
	// rest of the view is still useful.
	if b, ok, err := store.ReadBlocked(); err == nil && ok {
		v.BlockedReason = b.Reason
		v.BlockedDetail = b.Detail
		v.BlockedUntil = b.Until
	}
	// Recognise stub-only rows (created from a webhook before any tick
	// adopted the issue). The title from the stub fills in when the forge
	// mirror has not seen the issue yet.
	if !v.HasLock && !v.HasLatestRun && v.Prompt == "" {
		if st, ok, err := store.ReadStub(); err == nil && ok {
			v.Stub = true
			if v.Title == "" {
				v.Title = st.Title
			}
			if len(v.Labels) == 0 {
				v.Labels = st.Labels
			}
		}
	}
	// Enrich with the issue's current label set, body and title from the forge
	// mirror when one is wired. Failures (no mirror, issue not yet mirrored)
	// leave the fields empty rather than failing the read — the rest of the
	// view comes from local meta and stays useful.
	row := IssueMirrorRow{}
	switch {
	case mirrored != nil && !withBody:
		row = *mirrored
	case mirrored != nil && withBody && d.IssueMirror == nil:
		// Nothing better available; the body stays empty as it would have
		// without a mirror at all.
		row = *mirrored
	case mirrored != nil:
		// A batch row NEVER carries a body (ListIssueSummaries selects
		// body_preview), so serving one here would silently render an empty
		// body and empty OpenQuestions/PlanDefect with no error. No live
		// caller does this today -- the list path passes withBody=false and
		// the detail path passes no batch -- but the combination is reachable
		// from the signature, so fall through to the point read rather than
		// trusting the next caller to know.
		row = d.IssueMirror(loopName, n, withBody)
	case d.IssueMirror != nil:
		row = d.IssueMirror(loopName, n, withBody)
	}
	{
		if row.OK {
			// Cloned: the batch map hands the same slice to every view of this
			// issue in a sweep, where the point path returned a fresh one. All
			// current readers only iterate, but a shared mutable slice across
			// views is a trap not worth leaving.
			v.Labels = slices.Clone(row.Labels)
			v.Body = row.Body
			v.BodyPreview = row.BodyPreview
			v.MirrorFetchedAt = row.FetchedAt
			v.Title = row.Title
			v.Closed = row.State == "closed"
		}
	}
	if withBody {
		// Both are derived from the markdown and both are rendered only by the
		// issue detail page, so the loop view leaves them zero rather than
		// parsing every body on every sweep.
		v.OpenQuestions = openPlanQuestions(repo, v.Labels, v.Body)
		v.PlanDefect = planBlockDefect(repo, v.Labels, v.Body)
	}
	return v, nil
}

// planBlockDefect reports what is wrong with the plan block of an
// UpdateIssueBody prompt that has already published one (its OutputLabel or
// QuestionsLabel is among the issue's labels), or "" when every such block is
// fine. The rules come from loop.PlanTextDefect — the same ones finishOne now
// enforces before publishing — so the warning chip and the guard can never
// drift apart (issue #1413).
//
// This is what points at a block stored broken BEFORE that guard existed. It is
// display-only: no label is written and no run is triggered, so it cannot become
// a second source of the #1411 mass-escalation failure mode.
//
// Same cheap string work as openPlanQuestions, on data already in hand. An empty
// body means no forge mirror is wired (e.g. `agentloop serve`), not a missing
// plan, so it reports nothing rather than crying wolf on every issue.
func planBlockDefect(repo *config.Repo, labels []string, body string) string {
	if body == "" {
		return ""
	}
	current := map[string]bool{}
	for _, l := range labels {
		current[l] = true
	}
	for _, p := range repo.Prompts {
		if !p.UpdateIssueBody {
			continue
		}
		if !planPublished(p, current) {
			continue
		}
		section := loop.ExtractManagedSection(body, loop.PlanSectionMarker(p.Name))
		if section == "" {
			return "no plan block was stored"
		}
		if why := loop.PlanTextDefect(section); why != "" {
			return why
		}
	}
	return ""
}

// planPublished reports whether the issue's labels say p has already published
// its plan: it sits at the prompt's OutputLabel ("ready to code") or its
// QuestionsLabel ("plan published, answers pending"). The earlier stage labels
// are excluded on purpose — an issue at `loop/plan` has no plan block yet and
// that is not a defect.
func planPublished(p *config.Prompt, current map[string]bool) bool {
	for _, l := range []string{p.OutputLabel, p.QuestionsLabel} {
		if l != "" && current[l] {
			return true
		}
	}
	return false
}

// openPlanQuestions reports whether the issue should surface an actionable
// "Answer questions" card: an UpdateIssueBody prompt's plan block still carries
// a `## Questions` list AND the issue's current loop/* label is one of that
// prompt's own stage labels. Once the issue leaves the plan stage (e.g. a human
// moves it to `loop/code`), the stale questions are no longer actionable and
// this returns false — so a code-done issue does not offer a dead answer form
// even though its body still lists the historical questions (issue #1001).
func openPlanQuestions(repo *config.Repo, labels []string, body string) bool {
	if body == "" {
		return false
	}
	current := map[string]bool{}
	for _, l := range labels {
		current[l] = true
	}
	for _, p := range repo.Prompts {
		if !p.UpdateIssueBody {
			continue
		}
		if !planStageActive(p, current) {
			continue
		}
		section := loop.ExtractManagedSection(body, loop.PlanSectionMarker(p.Name))
		if loop.HasOpenQuestions(section) {
			return true
		}
	}
	return false
}

// planStageActive reports whether any of the issue's current loop/* labels is
// one of p's own stage labels (input, in-process, output, questions) — the
// window in which p's plan questions are still answerable. Mirrors
// promptStageActive in internal/loop; kept here so this read-only viewer stays
// decoupled from the loop package's unexported helpers.
func planStageActive(p *config.Prompt, current map[string]bool) bool {
	for _, l := range []string{p.InputLabel, p.InProcessLabel, p.OutputLabel, p.QuestionsLabel} {
		if l != "" && current[l] {
			return true
		}
	}
	return false
}

// issueURL builds the forge HTML URL for an issue from a repo URL.
//
// GitHub is the only forge wired into internal/tracker today, so a path
// join is sufficient: repoURL is the HTML root (e.g.
// https://github.com/<owner>/<repo>) and the issue lives at
// repoURL/issues/<n>. A future forge would revisit this.
func issueURL(repoURL string, n int) string {
	if repoURL == "" {
		return ""
	}
	return fmt.Sprintf("%s/issues/%d", strings.TrimRight(repoURL, "/"), n)
}

// readPRMeta returns the PR number and URL stored under the given meta
// keys, or (0, "") when no PR has been recorded yet for this issue.
func readPRMeta(store *meta.Store, numberKey, urlKey string) (int, string) {
	numStr, ok, err := store.Get(numberKey)
	if err != nil || !ok || strings.TrimSpace(numStr) == "" {
		return 0, ""
	}
	num, err := strconv.Atoi(strings.TrimSpace(numStr))
	if err != nil {
		return 0, ""
	}
	url, _, _ := store.Get(urlKey)
	return num, strings.TrimSpace(url)
}

// Run returns the parsed view of one run-XXXX directory for the per-run page.
// runName is the on-disk basename (e.g. "run-20260607T180755.163788196Z");
// validated against runNameRE so a crafted name cannot escape the meta dir.
func (d *Data) Run(loopName string, number int, runName string) (*RunDetail, error) {
	if !validRunName(runName) {
		return nil, fs.ErrNotExist
	}
	if _, err := d.FindRepo(loopName); err != nil {
		return nil, err
	}
	metaDir := filepath.Join(d.DataDir, loopName, "issues", strconv.Itoa(number)+MetaSuffix)
	if _, err := os.Stat(metaDir); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fs.ErrNotExist
		}
		return nil, err
	}
	runDir := filepath.Join(metaDir, runName)
	if _, err := os.Stat(runDir); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fs.ErrNotExist
		}
		return nil, err
	}
	rd := &RunDetail{LoopName: loopName, IssueNum: number, Name: runName}
	if t, ok := runStartFromName(runName); ok {
		rd.Start = t
	}
	if r, err := d.readResult(runDir); err == nil {
		rd.Result = &r
	}
	if cfg, ok := readRunConfig(runDir); ok {
		rd.Agent = cfg.Agent
		rd.Vendor = vendorForConfig(cfg)
		rd.RequestedModel = requestedModelFromConfig(cfg)
		rd.Account = cfg.Account
	}
	tr, err := d.readTranscript(runDir)
	if err != nil {
		return nil, err
	}
	rd.Transcript = tr
	rd.HasOutput = fileExists(filepath.Join(runDir, agent.OutputFile))
	rd.HasPrompt = fileExists(filepath.Join(runDir, agent.PromptFile))
	rd.HasStderr = fileExists(filepath.Join(runDir, agent.StderrFile))
	rd.HasPodLog = fileExists(filepath.Join(runDir, loop.WorkerPodLogFile))
	rd.HasPodEvents = fileExists(filepath.Join(runDir, loop.WorkerPodEventsFile))
	if sf, ok := readStartFailure(runDir); ok {
		rd.StartFailure = sf
	}
	if tail, truncated, ok := readTail(filepath.Join(runDir, agent.StderrFile), runFailureTailBytes); ok {
		rd.StderrTail = tail
		rd.StderrTruncated = truncated
	}
	if tail, truncated, ok := readTail(filepath.Join(runDir, loop.WorkerPodLogFile), runFailureTailBytes); ok {
		rd.PodLogTail = tail
		rd.PodLogTruncated = truncated
	}
	if tail, truncated, ok := readTail(filepath.Join(runDir, loop.WorkerPodEventsFile), runFailureTailBytes); ok {
		rd.PodEventsTail = tail
		rd.PodEventsTruncated = truncated
	}
	return rd, nil
}

// readStartFailure loads runDir/start-failure.json into a StartFailureView.
// The second return value is false when the file is absent or unreadable so
// callers can leave the field nil.
func readStartFailure(runDir string) (*StartFailureView, bool) {
	data, err := os.ReadFile(filepath.Join(runDir, loop.StartFailureFile))
	if err != nil {
		return nil, false
	}
	var sf struct {
		EndTime      time.Time `json:"endTime"`
		Reason       string    `json:"reason"`
		Message      string    `json:"message"`
		AgentStarted bool      `json:"agentStarted"`
		Timeout      bool      `json:"timeout"`
		Kind         string    `json:"kind,omitempty"`
	}
	if err := json.Unmarshal(data, &sf); err != nil {
		return nil, false
	}
	return &StartFailureView{
		EndTime:      sf.EndTime,
		Reason:       sf.Reason,
		Message:      sf.Message,
		AgentStarted: sf.AgentStarted,
		Timeout:      sf.Timeout,
		Kind:         sf.Kind,
	}, true
}

// readTail returns the last max bytes of path, whether it was truncated (i.e.
// the file was longer than max) and whether the read succeeded at all. When
// the file is missing or empty the third return is false so callers do not
// stamp an empty tail into the response.
func readTail(path string, max int) (string, bool, bool) {
	data, err := os.ReadFile(path)
	if err != nil || len(data) == 0 {
		return "", false, false
	}
	truncated := false
	if len(data) > max {
		data = data[len(data)-max:]
		truncated = true
	}
	return string(data), truncated, true
}

// rawFileAllowList is the explicit set of files the raw endpoint will serve.
// Derived from loop.Sidecars so adding a new per-run file happens in one
// place; anything not in the registry is a 404 by default.
var rawFileAllowList = func() map[string]bool {
	m := make(map[string]bool, len(loop.Sidecars))
	for _, s := range loop.Sidecars {
		m[s.Name] = true
	}
	return m
}()

// RunFile reads one whitelisted file from a run directory. file is matched
// against rawFileAllowList exactly (no glob), and runName must pass
// validRunName so a crafted path cannot escape the meta dir.
func (d *Data) RunFile(loopName string, number int, runName string, file string) ([]byte, error) {
	if !validRunName(runName) || !rawFileAllowList[file] {
		return nil, fs.ErrNotExist
	}
	if _, err := d.FindRepo(loopName); err != nil {
		return nil, err
	}
	path := filepath.Join(d.DataDir, loopName, "issues", strconv.Itoa(number)+MetaSuffix, runName, file)
	return os.ReadFile(path)
}

// runNameRE matches "run-" + the timestamp layout used by meta.Store.CreateRun.
// Anchored at both ends so no traversal sequences (".." or "/") can slip in.
var runNameRE = regexp.MustCompile(`^run-[0-9]{8}T[0-9]{6}\.[0-9]{9}Z$`)

func validRunName(name string) bool { return runNameRE.MatchString(name) }

// runStartFromName reverses runDirName so the per-run page can render the run's
// start time without a second on-disk lookup.
func runStartFromName(name string) (time.Time, bool) {
	ts := strings.TrimSuffix(strings.TrimPrefix(name, "run-"), "Z")
	t, err := time.ParseInLocation("20060102T150405.000000000", ts, time.UTC)
	if err != nil {
		return time.Time{}, false
	}
	return t, true
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// metaDirNumber extracts NNNN from a "NNNN.meta" directory name.
func metaDirNumber(name string) (int, bool) {
	if !strings.HasSuffix(name, MetaSuffix) {
		return 0, false
	}
	n, err := strconv.Atoi(strings.TrimSuffix(name, MetaSuffix))
	if err != nil {
		return 0, false
	}
	return n, true
}

// runDirName reconstructs the run-XXXX directory name from its start time. It
// must match meta.Store.CreateRun: "run-" + UTC.Format(layout) + "Z".
func runDirName(t time.Time) string {
	return fmt.Sprintf("run-%sZ", t.UTC().Format("20060102T150405.000000000"))
}
