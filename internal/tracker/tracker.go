// Package tracker wraps github.com/git-pkgs/forge with the issue-tracker,
// pull-request, CI-status and label-event-timeline operations agentloop needs
// to drive its loop.
//
// It binds a single repository (owner/repo) detected from the repo URL and
// routes every call to the matching forge backend
// (GitHub/GitLab/Gitea/Forgejo).
package tracker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	forges "github.com/git-pkgs/forge"
	gtforge "github.com/git-pkgs/forge/gitea"
	ghforge "github.com/git-pkgs/forge/github"
	glforge "github.com/git-pkgs/forge/gitlab"
	gogithub "github.com/google/go-github/v82/github"

	"github.com/guettli/agentloop/internal/auth"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"

	"github.com/guettli/agentloop/internal/forgeapi"
	"github.com/guettli/agentloop/internal/redact"
)

// labelColor is used when agentloop creates a missing label.
const labelColor = "ededed"

// MaxLabelDescriptionLen is the cap agentloop applies before sending a label
// description to the forge. GitHub rejects descriptions longer than 100
// characters, so we use that as the universal lower bound; GitLab/Gitea/Forgejo
// accept much more but are happy with the same shorter text.
const MaxLabelDescriptionLen = 100

// CI status values returned by Tracker.GetCIStatus, mirroring the canonical
// commit-status states across forge backends.
const (
	CIStatusSuccess = "success"
	CIStatusFailure = "failure"
	CIStatusPending = "pending"
)

// Mergeability is the tri-state result of asking the forge whether a PR can be
// merged into its base. GitHub computes mergeability asynchronously after a PR
// is opened or updated and reports `mergeable: null` until the background
// calculation finishes — that null result is MergeableUnknown, distinct from a
// definite MergeableNo. Callers must treat Unknown as "wait and re-poll", not
// as a conflict, so the loop does not resume an agent session to fix a
// non-existent merge conflict.
type Mergeability string

const (
	// MergeableUnknown means the forge has not yet computed mergeability (e.g.
	// GitHub returned `mergeable: null`). Callers should re-poll on a later
	// tick instead of acting on this state.
	MergeableUnknown Mergeability = "unknown"
	// MergeableYes means the PR can be merged into its base without conflicts.
	MergeableYes Mergeability = "yes"
	// MergeableNo means the PR is definitely in conflict with its base.
	MergeableNo Mergeability = "no"
)

// MergeStateBehind is the mergeStateStatus GitHub reports when a PR's head
// branch is out of date with its base (mergeable, but behind). Under a strict
// required-status-checks ruleset the forge refuses to merge a BEHIND PR until
// its branch is updated — the required check must pass on the *merged* state —
// even with CI green on the current head. The auto-merge flow updates the
// branch instead of retrying the doomed merge (issue #970). It is the
// normalised (upper-case) form of both the GraphQL mergeStateStatus enum and
// the REST mergeable_state field.
const MergeStateBehind = "BEHIND"

// PR is the small slice of a pull request agentloop's CI gate cares about: the
// PR's number, head and base branches, head commit SHA (already resolved). The
// SHA is what callers feed into GetCIStatus. Base lets the auto-merge flow
// recognise a stacked PR (one whose base is another open PR's head branch)
// without a second GetPR round-trip.
//
// Labels carries the PR's current label set. It is populated by ListOpenPRs
// and ListPRsByLabel so a caller iterating over an open-PR sweep can filter
// on labels (e.g. skip plan PRs while reaping orphan code PRs) without a
// per-PR GetPR round-trip. FindPRByBranchPrefix leaves it empty — that caller
// already has the issue-side label state.
//
// Author is the login that opened the PR. The loop only maps a PR to an issue
// when its author is allowlisted (guettli/agentloop#1596), so every source that
// can carry it does; "" means the source did not say.
type PR struct {
	Number  int
	Head    string
	Base    string
	HeadSHA string
	HTMLURL string
	Author  string
	Labels  []string
}

// PRAcceptFunc decides whether a PR found by its head branch may be treated as
// the issue's PR. The branch name alone is not proof: anyone can open a fork PR
// from a branch named "issue-42-x", so the loop passes a predicate that checks
// the author against its allowlist (guettli/agentloop#1596). The branch-prefix
// lookups skip a rejected PR and keep scanning, so a stranger's PR cannot hide
// the real one. A nil PRAcceptFunc accepts every PR.
type PRAcceptFunc func(PR) bool

// accepts reports whether pr passes f; a nil f accepts everything.
func (f PRAcceptFunc) accepts(pr PR) bool {
	return f == nil || f(pr)
}

// PRDetail carries the per-PR fields the auto-merge flow consults: state,
// merge readiness and the PR's current label set. It is returned by
// Tracker.GetPR and is intentionally a small wrapper around forges.PullRequest
// so the loop logic is not coupled to the forge library's full type.
//
// Mergeability is a tri-state (Unknown / Yes / No) so callers can distinguish
// "the forge has not yet computed this" from "the PR is in conflict". The
// forge library's PullRequest.Mergeable is a plain bool that collapses
// GitHub's nullable mergeable field to false, which is why GetPR populates
// this field via a forge-specific path.
type PRDetail struct {
	Number       int
	State        string // "open", "closed", or "merged"
	Mergeability Mergeability
	// MergeStateStatus is the forge's merge-state classification alongside
	// Mergeability, normalised to upper case (e.g. "BEHIND", "CLEAN",
	// "BLOCKED", "DIRTY"). It is populated on GitHub and left empty on other
	// forges. The auto-merge flow reads MergeStateBehind so it can update the
	// PR branch instead of retrying a merge a strict ruleset will reject
	// (issue #970). Empty means "the forge did not report one".
	MergeStateStatus string
	Merged           bool
	Head             string
	Base             string
	HTMLURL          string
	// Author is the login that opened the PR ("" when the forge did not say).
	Author string
	Labels []string
	// UpdatedAt is the forge's last-updated timestamp. The forge mirror needs
	// it as the monotonic key for UpsertPR: without a real timestamp every PR
	// reconcile is rejected by the updated_at guard and mergeability never
	// refreshes from "unknown".
	UpdatedAt time.Time
}

// PRStatus is the per-PR view BatchPRStatus returns: everything the auto-merge
// and CI-gate flows would otherwise stitch together from per-PR GetPR and
// GetCIStatus calls. CIStatus is the combined verdict (CIStatusSuccess /
// CIStatusFailure / CIStatusPending); the remaining fields mirror PRDetail.
type PRStatus struct {
	Number           int
	State            string
	Mergeability     Mergeability
	MergeStateStatus string
	Merged           bool
	Head             string
	Base             string
	HeadSHA          string
	HTMLURL          string
	Labels           []string
	UpdatedAt        time.Time
	CIStatus         string
}

// Tracker is the issue-tracker surface used by agentloop. It is an interface so
// the loop logic can be tested with a fake.
type Tracker interface {
	// ListIssuesByLabel returns issues carrying label. When openOnly is true
	// only open issues are returned.
	ListIssuesByLabel(ctx context.Context, label string, openOnly bool) ([]forges.Issue, error)

	// ListIssues returns every issue in the repository, unfiltered by label.
	// When openOnly is true only open issues are returned. The reverse-deps
	// reconcile flow uses it to walk every issue once per tick: both to build
	// the cross-issue "depends on" map and to upsert the reverse-deps block
	// on each issue's body (issue #333). The list is repository-wide because
	// a depender can reference any issue, not just ones managed by the loop.
	ListIssues(ctx context.Context, openOnly bool) ([]forges.Issue, error)

	// GetIssue returns a single issue by number. It returns forges.ErrNotFound
	// when the issue does not exist (e.g. it was deleted).
	GetIssue(ctx context.Context, number int) (forges.Issue, error)

	// EnsureLabel creates label if it does not already exist, and updates its
	// description when an existing label's description has drifted.
	EnsureLabel(ctx context.Context, name, description string) error

	// CheckRepoWriteAccess probes whether the authenticated identity can write
	// to the bound repository. It returns nil when push access is present (or
	// the check is not implemented for the bound forge type). It returns an
	// ErrNoWriteAccess-wrapped error when the identity can only read, so the
	// loop can fail one tick fast with an actionable message instead of every
	// write deeper down failing with a misleading "not found" (issue #468).
	CheckRepoWriteAccess(ctx context.Context) error

	// SetLabels replaces the issue's full label set with labels.
	SetLabels(ctx context.Context, number int, labels []string) error

	// CreateComment posts a comment on the issue.
	CreateComment(ctx context.Context, number int, body string) error

	// UpdateIssueBody replaces the issue's body. Used by the plan flow to
	// rewrite a delimited section in-place instead of piling up comments.
	UpdateIssueBody(ctx context.Context, number int, body string) error

	// ListIssueComments returns every comment on the issue in
	// chronological order. The loop uses it to detect user updates
	// posted while the agent was working (see internal/loop/snapshot.go).
	ListIssueComments(ctx context.Context, number int) ([]forges.Comment, error)

	// FindPRByBranchPrefix returns the first open PR whose head branch
	// starts with prefix and that accept admits, with HeadSHA resolved. It
	// returns (nil, nil) when no such PR exists yet (the agent may still be
	// opening it). The prefix match accommodates the agent's
	// "issue-<N>-<slug>" naming convention, where only the issue-N- part is
	// known to the caller. A PR accept rejects is skipped, not a stop: the
	// scan continues to the next match (see PRAcceptFunc).
	FindPRByBranchPrefix(ctx context.Context, prefix string, accept PRAcceptFunc) (*PR, error)

	// FindMergedPRByBranchPrefix returns the most recent merged PR whose
	// head branch started with prefix. HeadSHA is left empty — the head
	// branch is often gone after merge (delete-branch-on-merge is common)
	// and callers of this method (pollAutoMerge safety net, issue #893) do
	// not need it. Returns (nil, nil) when no merged PR matches. Used as a
	// safety net when an issue is still open but its code PR merged
	// out-of-band and the forge's "Closes #N" auto-close did not fire
	// (cross-repo linkage, Forgejo/Gitea, edited PR body, ...). PRs accept
	// rejects are skipped, as in FindPRByBranchPrefix.
	FindMergedPRByBranchPrefix(ctx context.Context, prefix string, accept PRAcceptFunc) (*PR, error)

	// GetCIStatus returns the combined CI conclusion for the head commit sha
	// on branch: CIStatusSuccess, CIStatusFailure or CIStatusPending. It folds
	// together GitHub Actions (and equivalent) workflow runs — which the legacy
	// commit-status API does NOT include — and any legacy commit statuses. An
	// empty signal set (no CI configured, or nothing posted yet) is reported as
	// pending so the gate keeps waiting rather than passing prematurely. The
	// branch is needed because workflow runs are queried per branch; pass "" to
	// consult commit statuses only.
	GetCIStatus(ctx context.Context, branch, sha string) (string, error)

	// CreatePR opens a pull request from opts.Head into opts.Base with the
	// given title, body and labels and returns its number and HTML URL.
	// The plan flow uses it to publish the plan as a do-not-merge PR.
	CreatePR(ctx context.Context, opts CreatePROpts) (number int, htmlURL string, err error)

	// UpdatePRBody replaces an existing PR's body. The plan flow uses it
	// on a re-run to refresh the description without opening a duplicate PR.
	UpdatePRBody(ctx context.Context, number int, body string) error

	// GetPRBody returns the current body of the pull request identified by
	// number. The issue-link reconciler uses it to compare the desired
	// managed-section content against what is on the forge so the body is
	// rewritten only when it has drifted (issue #321).
	GetPRBody(ctx context.Context, number int) (string, error)

	// UpdatePRBase rewrites the PR's base branch. The stacked-PR flow calls
	// it after a parent PR merges so the child is retargeted from the
	// parent's (now-deleted) head branch back to the configured base
	// branch (issue #293). The forge library accepts an UpdatePROpts.Base
	// pointer; all four backends (GitHub/GitLab/Gitea/Forgejo) honour it
	// for an open PR.
	UpdatePRBase(ctx context.Context, number int, base string) error

	// ListPRComments returns every general (non-review-thread) comment on
	// the pull request identified by prNumber, in chronological order.
	ListPRComments(ctx context.Context, prNumber int) ([]forges.Comment, error)

	// CreatePRComment posts a general comment on the pull request identified
	// by prNumber. On GitHub this is the same REST call CreateComment makes
	// (a PR is an issue), but it is a distinct method because the caches keyed
	// on it are not: CreateComment invalidates the mirror's ISSUE comment
	// bucket, so using it with a PR number both leaves the PR's own mirrored
	// comments stale and re-parents them into the issue bucket on the next
	// reconcile — after which ListPRComments returns nothing. Any code that
	// comments on a PR must use this (issue #1373).
	CreatePRComment(ctx context.Context, prNumber int, body string) error

	// ListWorkflowRuns returns the most recent run for each workflow
	// configured on the repository. Returns an empty slice (no error) on
	// non-GitHub forges or when the repository has no workflows.
	ListWorkflowRuns(ctx context.Context) ([]WorkflowRun, error)

	// BehindUpstream reports how many commits the repository's default branch is
	// behind its fork parent's default branch. isFork is false (and behindBy 0)
	// when the repo is not a fork or the forge is not GitHub, in which case the
	// caller does nothing. Used by checkUpstreamSync (guettli/agentloop#1370).
	BehindUpstream(ctx context.Context) (behindBy int, isFork bool, branch string, err error)

	// ListIssuesByLabelLive is ListIssuesByLabel that always reads from the live
	// forge rather than the mirror, so the returned issues carry CreatedAt/State.
	// checkUpstreamSync needs CreatedAt for its weekly gate, which the mirror row
	// does not store.
	ListIssuesByLabelLive(ctx context.Context, label string, openOnly bool) ([]forges.Issue, error)

	// GetIssueLive is GetIssue that always reads from the live forge rather than
	// the mirror. The label state machine uses it before every loop/* move: a
	// move rewrites the issue's FULL label set, so a label a human added after
	// the tick listed the issue would be erased by a write computed from that
	// stale snapshot (issue #1492). One live GET per transition buys a label set
	// that is current even on repos with no webhook delivery.
	GetIssueLive(ctx context.Context, number int) (forges.Issue, error)

	// SyncUpstream mechanically syncs a GitHub fork with its upstream by merging
	// the parent's default branch into a dedicated branch and opening a PR (with
	// prLabels) against the fork's default branch, all via the GitHub API — no
	// clone. It is idempotent (reuses an already-open sync PR) and returns
	// Conflict=true with no PR when the merge conflicts, so checkUpstreamSync can
	// fall back to a human/agent. A non-GitHub or non-fork repo is a no-op
	// (guettli/agentloop#1390).
	SyncUpstream(ctx context.Context, prLabels []string) (SyncUpstreamResult, error)

	// RerunFailedJobs re-runs the failed jobs of the given workflow run
	// (the API equivalent of `gh run rerun <id> --failed`, so jobs that
	// already succeeded are not restarted). Returns nil on non-GitHub
	// forges. checkCIWorkflows uses it to see whether a failure is a
	// flake before filing a tracking issue.
	RerunFailedJobs(ctx context.Context, runID int64) error

	// CreateIssue opens a new issue with the given title, body and labels.
	// Returns the created issue (with its assigned Number and HTMLURL).
	CreateIssue(ctx context.Context, title, body string, labels []string) (forges.Issue, error)

	// GetPR returns the auto-merge view of one pull request by number. It
	// exposes State, Mergeability (tri-state: unknown/yes/no), Merged and
	// the PR's label set so the loop can decide whether to merge,
	// conflict-fix, set waiting-for-review or wait for mergeability to be
	// computed.
	GetPR(ctx context.Context, number int) (*PRDetail, error)

	// MergePR merges the named pull request using method ("squash",
	// "merge" or "rebase"). Implementations forward to the forge's native
	// merge so branch-protection rules, required checks and squash-commit
	// conventions are honoured.
	//
	// A non-empty sha pins the merge to that head commit: the forge refuses
	// it if the PR head has moved on, and MergePR returns ErrMergeHeadMoved.
	// The auto-merge flow pins to the commit that was reviewed and CI-checked,
	// so a commit pushed after the decision is never merged unseen
	// (guettli/agentloop#1596). An empty sha merges whatever the head is.
	MergePR(ctx context.Context, number int, method, sha string) error

	// UpdatePRBranch updates the PR's head branch with the latest base
	// branch (the forge-side "Update branch" button). The auto-merge flow
	// calls it when a PR is BEHIND its base so a strict required-status-checks
	// ruleset re-runs the check on the merged state instead of rejecting the
	// merge forever (issue #970). Returns ErrUpdateBranchUnsupported on
	// backends without an equivalent endpoint so the caller falls back to
	// resuming the agent to merge the base in.
	UpdatePRBranch(ctx context.Context, number int) error

	// CloseIssue closes the issue. The auto-merge flow calls it to terminate
	// an issue once its PR has merged, so closing is owned by agentloop rather
	// than relying on a "Closes #N" linkage in the PR body (which the agent may
	// omit, and which Forgejo/Gitea do not reliably honour).
	CloseIssue(ctx context.Context, number int) error

	// ReopenIssue reopens a closed issue. The Web UI action panel offers it
	// as the single meaningful action on a closed issue (issue #960); the
	// loop skips closed issues so this is the only path to bring one back
	// into a prompt's input set from the UI.
	ReopenIssue(ctx context.Context, number int) error

	// ClosePR closes the pull request without merging. The plan flow
	// uses it to retire a stale do-not-merge plan PR once its issue has
	// closed or moved past planning.
	ClosePR(ctx context.Context, number int) error

	// ListPRsByLabel returns every open PR carrying the named label. The
	// plan flow uses it to find do-not-merge plan PRs without depending
	// on per-issue meta lookups, so PRs whose meta has been cleaned up
	// (or that predate meta-tracking) remain reapable.
	ListPRsByLabel(ctx context.Context, label string) ([]PR, error)

	// ListOpenPRs returns every open PR with its label set populated. The
	// code-PR reaper uses it to walk every open PR on a tick, filter on
	// the head branch and the label set, and act on orphans whose owning
	// issue has closed (see internal/loop.reconcileCodePRs). HeadSHA is
	// left empty — the reaper does not need it.
	ListOpenPRs(ctx context.Context) ([]PR, error)

	// DeleteBranch deletes the named branch from the bound repository.
	// The code-PR reaper calls it after closing an orphan PR so the
	// abandoned head branch does not accumulate. Implementations return
	// forges.ErrNotFound when the branch is already gone (e.g. the PR
	// came from a fork or the merge-time delete-branch flag already
	// removed it); callers treat that as success.
	DeleteBranch(ctx context.Context, name string) error

	// SetPRLabels replaces the PR's full label set with labels. PRs and
	// issues share the same numbering on GitHub/Forgejo, so the
	// underlying call is the issue-label API against the PR number. Pass
	// a non-nil empty slice to clear every label.
	SetPRLabels(ctx context.Context, number int, labels []string) error

	// ListIssueLabelEvents returns the chronological list of
	// labeled/unlabeled events recorded by the forge for the issue.
	// resolveMultiLoop consults this timeline to decide whether an
	// OutputLabel on a multi-labelled issue is truly stale (the live
	// label was set after it) or a freshly-applied marker that must be
	// preserved. Backends that do not expose per-label timestamps return
	// ErrLabelTimingUnsupported and a nil slice; callers must treat that
	// as "ordering data unavailable" and fall back to a safe default.
	ListIssueLabelEvents(ctx context.Context, number int) ([]LabelEvent, error)

	// BranchHeadSHA returns the forge's current head commit SHA for branch.
	// The mirror-lag check (issue #449) calls it before dispatching an agent
	// so the per-tick clone refresh can be verified to actually contain the
	// forge-reported HEAD: a stale mirror behind `repoURL` is rejected
	// instead of silently feeding the agent an out-of-date checkout.
	BranchHeadSHA(ctx context.Context, branch string) (string, error)

	// BatchPRStatus returns the per-PR view (CI verdict + mergeability +
	// state + labels + head/base/sha + updated_at) for every number in nums
	// in a small constant number of forge calls. On GitHub this collapses
	// what would be O(N) GetPR + GetCIStatus REST round-trips into one
	// GraphQL query using aliased pullRequest(number:) selections (issue
	// #557). Numbers that the forge does not know are simply absent from
	// the returned map — that is not an error so the loop's missing-PR
	// path keeps owning the "PR opened mid-tick" case. Other forges fall
	// back to issuing the existing per-PR primitives so behaviour is
	// identical there; the saving is GitHub-only until each backend grows
	// its own batching story.
	BatchPRStatus(ctx context.Context, nums []int) (map[int]*PRStatus, error)

	// AuthenticatedLogin returns the forge login the bound PAT
	// authenticates as. The daemon caches it once per loop and compares
	// it against sender.login on incoming issues webhooks to drop the
	// reconcile-refetch of a change the loop itself just made (issue
	// #630). Returns ("", nil) on backends that do not (yet) surface an
	// identity endpoint; the caller then falls through to the normal
	// reconcile — no silent skip.
	AuthenticatedLogin(ctx context.Context) (string, error)

	// TransferIssue moves the issue identified by number out of the bound
	// repository into targetOwner/targetRepo on the SAME forge host, and
	// returns the transferred issue's new URL. It is implemented via GitHub's
	// GraphQL transferIssue mutation, which preserves the issue's number-less
	// identity, comments and history. The forge token must have write access
	// to both repositories. Returns ErrTransferUnsupported on non-GitHub
	// forges (GitLab/Gitea/Forgejo expose no equivalent), so the caller can
	// fall back to asking a human to move the issue by hand. The repo-routing
	// lane (issue #1047) is the sole caller.
	TransferIssue(ctx context.Context, number int, targetOwner, targetRepo string) (string, error)
}

// CreatePROpts is the slice of forge.CreatePROpts the plan flow needs.
type CreatePROpts struct {
	Head   string
	Base   string
	Title  string
	Body   string
	Labels []string
}

// builders is the canonical forge backend wiring (matches forge's own).
//
// RegisterDomain calls each builder with baseURL = "https://" + domain. For
// public github.com that base must NOT be used: go-github treats any non-empty
// base as a GitHub Enterprise host and rewrites requests to
// "https://github.com/api/v3/...", which is not the public API
// ("https://api.github.com/..."). The wrong endpoint makes every call look like
// a 404 (GetLabel) or 422 (CreateLabel, mapped to "label already exists"). So we
// special-case the public host to ghforge.New (default api.github.com base) and
// only use NewWithBase for real Enterprise hosts. GitLab/Gitea already take a
// baseURL and handle their public hosts correctly.
var builders = forges.ForgeBuilders{
	GitHub: func(baseURL, token string, hc *http.Client) forges.Forge {
		if baseURL == "https://github.com" {
			return ghforge.New(token, hc)
		}
		return ghforge.NewWithBase(baseURL, token, hc)
	},
	GitLab: glforge.New,
	Gitea:  gtforge.New,
}

// Client is a Tracker bound to one repository.
type Client struct {
	forge  forges.Forge
	owner  string
	repo   string
	domain string
	token  string
	// forgeType is the detected forge type, cached so GetPR can decide whether
	// to drop below the forge abstraction to read a nullable mergeable
	// field. forges.Unknown is treated as "do not try the GitHub-specific
	// path"; the bool-collapse fallback still works for the merge decision.
	forgeType forges.ForgeType
	// apiBase, when non-empty, overrides the computed base URL for the
	// GitHub raw API call in githubMergeability. Used by tests to point
	// the call at an httptest server.
	apiBase string
	// gh is the go-github client used by ListWorkflowRuns. It is built once
	// at construction time and reused for every call: a fresh client per
	// poll was allocating an http.Client + TLS dial backlog on each tick.
	gh *gogithub.Client
	// httpClient is the instrumented client for the package's direct REST
	// calls (githubBranchSHA, giteaBranchSHA, githubMergeability, the
	// access.go probes, the label_events.go pager). It funnels through
	// forgeapi.Transport so every call lands in the metrics registry
	// (issue #512). nil falls back to http.DefaultClient via http().
	httpClient *http.Client

	// tokenExpMu guards the last-seen forge-token expiry, refreshed as a side
	// effect of every authenticated REST call from noteTokenExpiryHeader and
	// read back by ForgeTokenExpiry so the loop can surface an "expires in N
	// days" heads-up without an extra endpoint (issue #973).
	tokenExpMu sync.Mutex
	tokenExp   time.Time
	tokenExpOK bool

	// authRejected is set by the transport whenever any request through this
	// Client is answered 401, and cleared by TakeAuthRejected. nil for Clients
	// built by-field in tests.
	authRejected *atomic.Bool
}

// TakeAuthRejected reports whether any request through this Client was
// answered 401 since the previous call, and clears the flag. CachedClient uses
// it to bypass its cached write-access verdict: that preflight is the only
// place a 401 is classified as a forge-auth outage, and a verdict cached for
// hours would otherwise hide a token that died mid-window behind generic
// "loop tick failed" lines (2026-10-31: 4.5h of 401s before the first alert).
func (c *Client) TakeAuthRejected() bool {
	return c.authRejected != nil && c.authRejected.Swap(false)
}

// Option configures a Client built by New / NewWithToken. Options are
// additive: each one tweaks the Client without breaking existing callers.
type Option func(*clientOptions)

type clientOptions struct {
	loop       string
	observer   forgeapi.Observer
	credential string
}

// WithCredential names the token this Client authenticates with ("GITHUB_TOKEN",
// "personal github.com token of guettli"). It is stamped on every forge-request
// log line as `credential`, so a 401 says which token was rejected instead of
// reading like the daemon's shared token failed. (A dashboard comment on
// guettli/sharedinbox#1201 failed because the user's own PAT was revoked, and
// the log line under component=tracker couldn't tell the two apart.) New
// defaults it to the env var or config the token came from; a caller's own
// WithCredential overrides that.
func WithCredential(name string) Option {
	return func(o *clientOptions) { o.credential = name }
}

// WithLoopName labels every forge call this Client issues with loop, so the
// /metrics counters split by loop. It sets forgeapi.Transport.DefaultLoop,
// which is the sole source of the loop label.
func WithLoopName(loop string) Option {
	return func(o *clientOptions) { o.loop = loop }
}

// WithObserver routes the Client's forge-API counters, histograms and
// rate-limit gauges through obs. A nil observer (the default) disables the
// instrumentation.
func WithObserver(obs forgeapi.Observer) Option {
	return func(o *clientOptions) { o.observer = obs }
}

var _ Tracker = (*Client)(nil)

// ErrRepoHostMismatch is returned by New when the configured repoURL points
// at a domain that does not actually host the named owner/repo — typically
// because the operator pointed `repoURL` at a mirror on one forge while the
// issues/PRs live on a different forge (issue #449). Callers (scheduler /
// mirrors registry) skip the tick and log a clear diagnostic so the daemon
// stays up while the operator fixes the configuration.
var ErrRepoHostMismatch = errors.New("repoURL is not a live repository on its own host")

// New detects the forge for repoURL, resolves an API token the way the forge
// CLI does (see internal/auth), and returns a Client bound to the repository.
// After binding, it probes the forge for the named repository: if the host
// does not actually host `owner/repo`, New returns ErrRepoHostMismatch so the
// daemon refuses to dispatch agents against a mirror (issue #449). Errors
// other than NotFound are returned as-is and treated as transient, matching
// the existing scheduler behaviour for forge outages.
func New(ctx context.Context, repoURL string, opts ...Option) (*Client, error) {
	domain, _, _, err := forges.ParseRepoURL(repoURL)
	if err != nil {
		return nil, err
	}
	token := auth.TokenForDomain(domain)
	if token == "" {
		return nil, fmt.Errorf("no forge token for %s: set GITHUB_TOKEN/GITLAB_TOKEN/... or FORGE_TOKEN, or add it to forge's config", domain)
	}
	opts = append([]Option{WithCredential(auth.TokenSourceForDomain(domain))}, opts...)
	return newWithToken(ctx, repoURL, token, opts)
}

// NewWithToken binds a Client to repoURL using the supplied token instead of
// resolving one from the environment / forge config. The interactive Web UI
// uses it to act as a specific end user: every mutation made through the
// returned client is attributed to whoever the PAT belongs to, not the daemon's
// bot identity (issue #448).
func NewWithToken(ctx context.Context, repoURL, token string, opts ...Option) (*Client, error) {
	if strings.TrimSpace(token) == "" {
		return nil, fmt.Errorf("token is required")
	}
	return newWithToken(ctx, repoURL, token, opts)
}

// ListReposForOwner returns the repositories owned by owner on the forge at
// domain, most-recently-updated first, authenticating with token. Unlike
// New / NewWithToken it binds to no specific repository, so the Web UI can
// offer a "browse my repos" picker before any repo URL is known (issue #1095).
// The token is required; owner is typically the login the token resolved to.
func ListReposForOwner(ctx context.Context, domain, token, owner string, opts ...Option) ([]forges.Repository, error) {
	if strings.TrimSpace(token) == "" {
		return nil, fmt.Errorf("token is required")
	}
	co := clientOptions{}
	for _, opt := range opts {
		opt(&co)
	}
	hc := instrumentedHTTPClient(co.observer, co.loop, "", co.credential, nil)
	forgeClient := forges.NewClient(forges.WithHTTPClient(hc))
	if err := forgeClient.RegisterDomain(ctx, domain, token, builders); err != nil {
		return nil, err
	}
	forge, err := forgeClient.ForgeFor(domain)
	if err != nil {
		return nil, err
	}
	// Sort=updated matches the forge picker's "most recently touched first"
	// expectation; Limit caps the response so an account with thousands of
	// repos does not blow up the modal.
	return forge.Repos().List(ctx, owner, forges.ListRepoOpts{Sort: "updated", Limit: 500})
}

// newWithToken is the shared constructor body for New and NewWithToken.
func newWithToken(ctx context.Context, repoURL, token string, opts []Option) (*Client, error) {
	domain, owner, repo, err := forges.ParseRepoURL(repoURL)
	if err != nil {
		return nil, err
	}
	co := clientOptions{}
	for _, opt := range opts {
		opt(&co)
	}
	rejected := new(atomic.Bool)
	hc := instrumentedHTTPClient(co.observer, co.loop, owner+"/"+repo, co.credential, rejected)
	forgeClient := forges.NewClient(forges.WithHTTPClient(hc))
	if err := forgeClient.RegisterDomain(ctx, domain, token, builders); err != nil {
		return nil, err
	}
	forge, err := forgeClient.ForgeFor(domain)
	if err != nil {
		return nil, err
	}
	// Detect the forge type so GetPR knows whether to read GitHub's
	// nullable mergeable field directly. Errors here are non-fatal: if
	// detection fails GetPR falls back to the forge bool, which loses the
	// unknown/no distinction but preserves the legacy behaviour.
	forgeType, _ := forges.DetectForgeType(ctx, domain)
	c := &Client{
		forge:        forge,
		owner:        owner,
		repo:         repo,
		domain:       domain,
		token:        token,
		forgeType:    forgeType,
		httpClient:   hc,
		authRejected: rejected,
	}
	c.gh = newGitHubClient(token, hc)
	if err := probeRepoHost(ctx, forge, domain, owner, repo); err != nil {
		return nil, err
	}
	return c, nil
}

// instrumentedHTTPClient returns an http.Client whose transport reports every
// request to obs (issue #512). The returned client is shared by the forge
// library, the go-github client and the direct REST helpers so every forge
// call funnels through one observation point. When obs is nil the returned
// client uses an unwrapped transport — production callers always pass a
// registry; tests that don't care leave it nil. A non-nil rejected is set on
// every 401 response (see Client.TakeAuthRejected).
func instrumentedHTTPClient(obs forgeapi.Observer, loop, repo, credential string, rejected *atomic.Bool) *http.Client {
	inner := http.DefaultTransport
	if obs != nil {
		inner = &forgeapi.Transport{
			Next:        http.DefaultTransport,
			Observer:    obs,
			DefaultLoop: loop,
			DefaultRepo: repo,
		}
	}

	// otelhttp goes on the outside, so its span brackets the whole call —
	// including the metrics recording forgeapi.Transport does — and every forge
	// request a tick makes hangs under that tick's root span. With no tracer
	// provider installed this is a no-op wrapper, so tests and CLI runs pay
	// nothing for it.
	//
	// Span names come from NormalizeRoute, not the raw path: the raw path
	// carries issue and PR numbers, and one span name per issue would blow up
	// cardinality the same way it would for a metric label. forgeapi already
	// solved this for /metrics; reusing it keeps the two views comparable.
	return &http.Client{
		Transport: otelhttp.NewTransport(errorLogTransport{next: inner, credential: credential, rejected: rejected},
			otelhttp.WithSpanNameFormatter(func(_ string, r *http.Request) string {
				return r.Method + " " + forgeapi.NormalizeRoute(r.URL.Path)
			}),
		),
	}
}

// errorLogTransport emits a trace-correlated log for every forge HTTP call that
// fails, so the log line lands on the same trace AND span as the error span the
// CI viewer and otelhousereport show. It is wrapped by otelhttp (not the other
// way round), so by the time RoundTrip runs, otelhttp has already started the
// client span and cloned the request with it into req.Context(); logging with
// that context makes otelslog stamp the span's trace_id/span_id onto the record.
// A join on (TraceId, SpanId) then lights up `otelhousereport --logs` against
// the exact error span — which was previously dark because the error was only
// logged higher up, under the tick/run span, never the leaf HTTP span.
//
// What it logs is tuned to be signal, not noise: transport errors and 5xx at
// ERROR; other 4xx (422/409/400/429/…) at WARN. Deliberately skipped are
// context cancellation/deadline (the caller unwinding, not a forge failure) and
// 403/404 (expected control flow all over this codebase — Actions-disabled
// polls, cache-miss label ensures, access probes). otelhttp still marks those
// spans Error, so the trace is complete; this only governs which failures also
// get a correlated log line.
//
// Each line carries `credential` (see WithCredential) when the Client knows
// which token it holds.
type errorLogTransport struct {
	next       http.RoundTripper
	credential string
	// rejected, when non-nil, is set on every 401 response.
	rejected *atomic.Bool
}

func (t errorLogTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	next := t.next
	if next == nil {
		next = http.DefaultTransport
	}
	resp, err := next.RoundTrip(req)

	route := forgeapi.NormalizeRoute(req.URL.Path)
	if err != nil {
		// A cancelled/expired context is the caller stopping, not a forge
		// failure: a daemon rollout cancels in-flight requests by design
		// (AGENTS.md — drain in-flight workers on shutdown) and a tick can hit
		// its deadline. ERROR is the severity most likely to page, so leave
		// these to whatever is unwinding the call.
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return resp, err
		}
		slog.ErrorContext(req.Context(), "forge request failed",
			append(t.logAttrs(req, route), "err", err)...)
		return resp, err
	}
	if resp == nil || resp.StatusCode < 400 {
		return resp, err
	}
	if resp.StatusCode == http.StatusUnauthorized && t.rejected != nil {
		t.rejected.Store(true)
	}
	// 403/404 are expected control flow throughout this codebase — an
	// Actions-disabled repo 404s on every CI poll, a label ensure 404s on a
	// cache miss, write/access probes 403/404 by design — so correlating them
	// would be per-tick noise, not signal. otelhttp still marks the span Error
	// either way; a caller that cares about a specific one logs it at the call
	// site. Every other 4xx (422/409/400/429/…) is unexpected enough to want on
	// the trace.
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusForbidden {
		return resp, err
	}

	attrs := append(t.logAttrs(req, route), "status", resp.StatusCode)
	if resp.StatusCode >= 500 {
		slog.ErrorContext(req.Context(), "forge request server error", attrs...)
		return resp, err
	}
	slog.WarnContext(req.Context(), "forge request client error", attrs...)
	return resp, err
}

func (t errorLogTransport) logAttrs(req *http.Request, route string) []any {
	attrs := []any{"component", "tracker", "method", req.Method, "route", route}
	if t.credential != "" {
		attrs = append(attrs, "credential", t.credential)
	}
	return attrs
}

// newGitHubClient returns a go-github client authenticated with token. It is
// used for endpoints not exposed by the forge abstraction (currently: GitHub
// Actions workflow runs). One instance is built per Client and reused for the
// Client's lifetime. The hc parameter is the instrumented http.Client; passing
// nil falls back to the go-github default.
func newGitHubClient(token string, hc *http.Client) *gogithub.Client {
	gc := gogithub.NewClient(hc)
	if token != "" {
		gc = gc.WithAuthToken(token)
	}
	return gc
}

// probeRepoHost asks the bound forge whether the named repository exists. A
// NotFound is escalated to ErrRepoHostMismatch (issue #449); any other error
// is treated as transient (forge outage, rate limit, network blip) and
// swallowed so the probe does not gate startup more strictly than the
// existing tracker calls do.
func probeRepoHost(ctx context.Context, forge forges.Forge, domain, owner, repo string) error {
	if _, err := forge.Repos().Get(ctx, owner, repo); err != nil {
		if errors.Is(err, forges.ErrNotFound) {
			return fmt.Errorf("%w: %s does not host %s/%s — code and issues must share one forge",
				ErrRepoHostMismatch, domain, owner, repo)
		}
	}
	return nil
}

// Repo returns the bound owner and repository name.
func (c *Client) Repo() (owner, repo string) { return c.owner, c.repo }

// http returns c.httpClient, falling back to http.DefaultClient when callers
// constructed Client by-field (tests in this package) and did not run through
// newWithToken. Production paths always go through newWithToken and therefore
// see the instrumented client.
func (c *Client) http() *http.Client {
	if c.httpClient != nil {
		return c.httpClient
	}
	return http.DefaultClient
}

// githubAPIBase returns the GitHub REST API base URL for this client: an
// explicit apiBase override (set by tests pointing at an httptest server)
// wins, then api.github.com for the public host, then /api/v3 on the bound
// domain for GitHub Enterprise.
func (c *Client) githubAPIBase() string {
	if c.apiBase != "" {
		return c.apiBase
	}
	if c.domain == "github.com" {
		return "https://api.github.com"
	}
	return "https://" + c.domain + "/api/v3"
}

func (c *Client) ListIssuesByLabel(ctx context.Context, label string, openOnly bool) ([]forges.Issue, error) {
	state := "all"
	if openOnly {
		state = "open"
	}
	return c.forge.Issues().List(ctx, c.owner, c.repo, forges.ListIssueOpts{
		State:  state,
		Labels: []string{label},
	})
}

// ListIssuesByLabelLive is the live implementation of ListIssuesByLabel. On the
// direct Client the plain method already reads live, so this just forwards; the
// distinct name matters for CachedClient, which serves ListIssuesByLabel from the
// mirror (no CreatedAt) but must hit the forge for this one.
func (c *Client) ListIssuesByLabelLive(ctx context.Context, label string, openOnly bool) ([]forges.Issue, error) {
	return c.ListIssuesByLabel(ctx, label, openOnly)
}

func (c *Client) ListIssues(ctx context.Context, openOnly bool) ([]forges.Issue, error) {
	state := "all"
	if openOnly {
		state = "open"
	}
	return c.forge.Issues().List(ctx, c.owner, c.repo, forges.ListIssueOpts{
		State: state,
	})
}

func (c *Client) GetIssue(ctx context.Context, number int) (forges.Issue, error) {
	issue, err := c.forge.Issues().Get(ctx, c.owner, c.repo, number)
	if err != nil {
		return forges.Issue{}, err
	}
	return *issue, nil
}

// GetIssueLive is the live implementation of GetIssue. On the direct Client the
// plain method already hits the forge, so this just forwards; the distinct name
// matters for CachedClient, which serves GetIssue from the mirror.
func (c *Client) GetIssueLive(ctx context.Context, number int) (forges.Issue, error) {
	return c.GetIssue(ctx, number)
}

func (c *Client) EnsureLabel(ctx context.Context, name, description string) error {
	description = TruncateLabelDescription(description)
	existing, err := c.forge.Labels().Get(ctx, c.owner, c.repo, name)
	if err == nil {
		if existing.Description == description {
			return nil
		}
		desc := description
		if _, err := c.forge.Labels().Update(ctx, c.owner, c.repo, name, forges.UpdateLabelOpts{
			Description: &desc,
		}); err != nil {
			return wrapWriteNotFound(err, fmt.Sprintf("update label %q description", name))
		}
		return nil
	}
	if !errors.Is(err, forges.ErrNotFound) {
		return fmt.Errorf("get label %q: %w", name, err)
	}
	if _, err := c.forge.Labels().Create(ctx, c.owner, c.repo, forges.CreateLabelOpts{
		Name:        name,
		Color:       labelColor,
		Description: description,
	}); err != nil {
		return wrapWriteNotFound(err, fmt.Sprintf("create label %q", name))
	}
	return nil
}

// TruncateLabelDescription shortens s to fit within MaxLabelDescriptionLen,
// appending an ellipsis when truncation actually happens so a reader sees the
// text was cut.
func TruncateLabelDescription(s string) string {
	if len(s) <= MaxLabelDescriptionLen {
		return s
	}
	const ellipsis = "…"
	return s[:MaxLabelDescriptionLen-len(ellipsis)] + ellipsis
}

func (c *Client) SetLabels(ctx context.Context, number int, labels []string) error {
	// forge replaces the whole label set when Labels is non-nil. Pass a
	// non-nil (possibly empty) slice so an empty set clears labels rather than
	// being treated as "no change".
	if labels == nil {
		labels = []string{}
	}
	_, err := c.forge.Issues().Update(ctx, c.owner, c.repo, number, forges.UpdateIssueOpts{
		Labels: labels,
	})
	return wrapWriteNotFound(err, fmt.Sprintf("set labels on issue #%d", number))
}

func (c *Client) CreateComment(ctx context.Context, number int, body string) error {
	// Redaction is the last line of defense — do not bypass (issue #581).
	body = redact.Content(body)
	_, err := c.forge.Issues().CreateComment(ctx, c.owner, c.repo, number, body)
	return wrapWriteNotFound(err, fmt.Sprintf("create comment on issue #%d", number))
}

// CreatePRComment posts a general comment on a pull request. The forge call is
// the same one CreateComment makes — on GitHub a PR is an issue — so the
// redaction boundary is shared; the two differ only in which mirror bucket the
// caching wrapper invalidates.
func (c *Client) CreatePRComment(ctx context.Context, prNumber int, body string) error {
	return c.CreateComment(ctx, prNumber, body)
}

func (c *Client) UpdateIssueBody(ctx context.Context, number int, body string) error {
	// Redaction is the last line of defense — do not bypass (issue #581).
	body = redact.Content(body)
	_, err := c.forge.Issues().Update(ctx, c.owner, c.repo, number, forges.UpdateIssueOpts{
		Body: &body,
	})
	return err
}

func (c *Client) ListIssueComments(ctx context.Context, number int) ([]forges.Comment, error) {
	return c.forge.Issues().ListComments(ctx, c.owner, c.repo, number)
}

// FindPRByBranchPrefix walks open PRs and returns the first one whose head
// branch starts with prefix. HeadSHA is resolved via Branches().List because
// the forge's PullRequest abstraction does not carry the head SHA.
func (c *Client) FindPRByBranchPrefix(ctx context.Context, prefix string, accept PRAcceptFunc) (*PR, error) {
	prs, err := c.forge.PullRequests().List(ctx, c.owner, c.repo, forges.ListPROpts{
		State: "open",
	})
	if err != nil {
		return nil, fmt.Errorf("list PRs: %w", err)
	}
	for _, pr := range prs {
		if !strings.HasPrefix(pr.Head, prefix) {
			continue
		}
		out := PR{
			Number:  pr.Number,
			Head:    pr.Head,
			Base:    pr.Base,
			HTMLURL: pr.HTMLURL,
			Author:  pr.Author.Login,
		}
		// Filter before resolving the SHA: a rejected PR must not cost a
		// branch lookup.
		if !accept.accepts(out) {
			continue
		}
		sha, err := c.branchSHA(ctx, pr.Head)
		if err != nil {
			return nil, err
		}
		out.HeadSHA = sha
		return &out, nil
	}
	return nil, nil
}

// FindMergedPRByBranchPrefix walks merged PRs (most-recently-updated first)
// and returns the first one whose head branch starts with prefix. The head
// branch is often gone after merge, so HeadSHA is left empty and no branch
// lookup is issued — the safety-net caller (pollAutoMerge, issue #893) only
// needs the PR number and HTML URL to close the stranded issue and leave a
// linking comment.
func (c *Client) FindMergedPRByBranchPrefix(ctx context.Context, prefix string, accept PRAcceptFunc) (*PR, error) {
	prs, err := c.forge.PullRequests().List(ctx, c.owner, c.repo, forges.ListPROpts{
		State: "merged",
		Sort:  "updated",
		Order: "desc",
	})
	if err != nil {
		return nil, fmt.Errorf("list merged PRs: %w", err)
	}
	for _, pr := range prs {
		if !strings.HasPrefix(pr.Head, prefix) {
			continue
		}
		out := PR{
			Number:  pr.Number,
			Head:    pr.Head,
			Base:    pr.Base,
			HTMLURL: pr.HTMLURL,
			Author:  pr.Author.Login,
		}
		if !accept.accepts(out) {
			continue
		}
		return &out, nil
	}
	return nil, nil
}

// BranchHeadSHA returns the forge's current head commit SHA for branch. It
// wraps the existing branchSHA path so the mirror-lag check (issue #449) gets
// the same single-request behaviour as the open-PR resolver.
func (c *Client) BranchHeadSHA(ctx context.Context, branch string) (string, error) {
	return c.branchSHA(ctx, branch)
}

// branchSHA looks up the tip SHA of a single branch. forges.BranchService has
// no Get-by-name primitive, so we drop below the abstraction and call the
// forge's single-branch endpoint directly: paging the full branch list to
// resolve one PR's head was the call that drained GitHub's per-hour API quota
// under load and surfaced as a rate-limit failure on each tick (issue #296).
// On unknown forge types we fall back to listing as a last resort so behaviour
// is preserved for backends we have not special-cased.
func (c *Client) branchSHA(ctx context.Context, name string) (string, error) {
	switch c.forgeType {
	case forges.GitHub:
		return c.githubBranchSHA(ctx, name)
	case forges.Gitea, forges.Forgejo:
		return c.giteaBranchSHA(ctx, name)
	}
	branches, err := c.forge.Branches().List(ctx, c.owner, c.repo, forges.ListBranchOpts{})
	if err != nil {
		return "", fmt.Errorf("list branches: %w", err)
	}
	for _, b := range branches {
		if b.Name == name {
			return b.SHA, nil
		}
	}
	return "", fmt.Errorf("branch %q not found", name)
}

// githubBranchSHA fetches a single branch via the GitHub REST API. One request
// regardless of how many branches the repo has — previously we paged the whole
// branch list to find one head.
func (c *Client) githubBranchSHA(ctx context.Context, name string) (string, error) {
	u := fmt.Sprintf("%s/repos/%s/%s/branches/%s",
		c.githubAPIBase(), url.PathEscape(c.owner), url.PathEscape(c.repo), url.PathEscape(name))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return "", fmt.Errorf("build branch request: %w", err)
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.http().Do(req)
	if err != nil {
		return "", fmt.Errorf("get branch %q: %w", name, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotFound {
		return "", fmt.Errorf("branch %q not found", name)
	}
	if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests {
		// Surface rate-limit signals from the response headers so IsRateLimit
		// can degrade callers to "wait next tick" rather than fail the tick.
		return "", newHTTPRateLimitError(resp, name)
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("get branch %q: HTTP %d", name, resp.StatusCode)
	}
	var v struct {
		Commit struct {
			SHA string `json:"sha"`
		} `json:"commit"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&v); err != nil {
		return "", fmt.Errorf("decode branch %q: %w", name, err)
	}
	if v.Commit.SHA == "" {
		return "", fmt.Errorf("branch %q: empty commit SHA in response", name)
	}
	return v.Commit.SHA, nil
}

// giteaBranchSHA fetches a single branch via the Gitea/Forgejo REST API.
// Codeberg is Forgejo and shares the same endpoint shape.
func (c *Client) giteaBranchSHA(ctx context.Context, name string) (string, error) {
	u := fmt.Sprintf("%s/repos/%s/%s/branches/%s",
		c.giteaAPIBase(), url.PathEscape(c.owner), url.PathEscape(c.repo), url.PathEscape(name))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return "", fmt.Errorf("build branch request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	if c.token != "" {
		req.Header.Set("Authorization", "token "+c.token)
	}
	resp, err := c.http().Do(req)
	if err != nil {
		return "", fmt.Errorf("get branch %q: %w", name, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotFound {
		return "", fmt.Errorf("branch %q not found", name)
	}
	if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests {
		return "", newHTTPRateLimitError(resp, name)
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("get branch %q: HTTP %d", name, resp.StatusCode)
	}
	var v struct {
		Commit struct {
			ID string `json:"id"`
		} `json:"commit"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&v); err != nil {
		return "", fmt.Errorf("decode branch %q: %w", name, err)
	}
	if v.Commit.ID == "" {
		return "", fmt.Errorf("branch %q: empty commit SHA in response", name)
	}
	return v.Commit.ID, nil
}

func (c *Client) CreatePR(ctx context.Context, opts CreatePROpts) (int, string, error) {
	// Redaction is the last line of defense — do not bypass (issue #581).
	opts.Body = redact.Content(opts.Body)
	pr, err := c.forge.PullRequests().Create(ctx, c.owner, c.repo, forges.CreatePROpts{
		Title:  opts.Title,
		Body:   opts.Body,
		Head:   opts.Head,
		Base:   opts.Base,
		Labels: opts.Labels,
	})
	if err != nil {
		return 0, "", err
	}
	return pr.Number, pr.HTMLURL, nil
}

func (c *Client) UpdatePRBody(ctx context.Context, number int, body string) error {
	// Redaction is the last line of defense — do not bypass (issue #581).
	body = redact.Content(body)
	_, err := c.forge.PullRequests().Update(ctx, c.owner, c.repo, number, forges.UpdatePROpts{
		Body: &body,
	})
	return err
}

func (c *Client) GetPRBody(ctx context.Context, number int) (string, error) {
	pr, err := c.forge.PullRequests().Get(ctx, c.owner, c.repo, number)
	if err != nil {
		return "", err
	}
	return pr.Body, nil
}

func (c *Client) UpdatePRBase(ctx context.Context, number int, base string) error {
	_, err := c.forge.PullRequests().Update(ctx, c.owner, c.repo, number, forges.UpdatePROpts{
		Base: &base,
	})
	return err
}

func (c *Client) ListPRComments(ctx context.Context, prNumber int) ([]forges.Comment, error) {
	return c.forge.PullRequests().ListComments(ctx, c.owner, c.repo, prNumber)
}

// GetCIStatus folds together two independent CI signal sources on the PR's head
// commit and reduces them to one conclusion:
//
//   - Workflow runs (GitHub Actions and equivalent). These are the modern CI
//     mechanism and do NOT appear in the legacy commit-status API, so a gate
//     that only read commit statuses would wait forever on an Actions-only
//     repo. Queried per branch; only runs whose head SHA matches are counted
//     (older commits on the same branch are ignored), and only the latest run
//     per workflow (re-runs supersede earlier attempts).
//   - Legacy commit statuses (external CI, status-API integrations). Kept so
//     repos that still post statuses continue to gate correctly. Only the
//     latest entry per context is counted.
//
// The reduction is: any failure wins, then any pending, otherwise success. No
// signals at all is reported as pending so the gate keeps waiting.
func (c *Client) GetCIStatus(ctx context.Context, branch, sha string) (string, error) {
	var verdicts []string

	if branch != "" {
		runs, err := c.forge.CI().ListRuns(ctx, c.owner, c.repo, forges.ListCIRunOpts{Branch: branch})
		if err != nil && !errors.Is(err, forges.ErrNotFound) {
			return "", fmt.Errorf("list workflow runs: %w", err)
		}
		for _, run := range latestRunsForSHA(runs, sha) {
			verdicts = append(verdicts, workflowRunVerdict(run.Status, run.Conclusion))
		}
	}

	statuses, err := c.forge.CommitStatuses().List(ctx, c.owner, c.repo, sha)
	if err != nil {
		return "", fmt.Errorf("list commit statuses: %w", err)
	}
	// Multiple contexts (e.g. "ci/build", "ci/test") may post separately: keep
	// only the latest entry per context so an earlier "pending" no longer
	// overrides the final "success".
	latest := map[string]forges.CommitStatus{}
	for _, s := range statuses {
		prev, ok := latest[s.Context]
		if !ok || s.CreatedAt.After(prev.CreatedAt) {
			latest[s.Context] = s
		}
	}
	for _, s := range latest {
		verdicts = append(verdicts, commitStatusVerdict(s.State))
	}

	return combineCIVerdicts(verdicts), nil
}

// CIRunningReporter is an optional Tracker capability (issue #1574): it tells
// a CI that is pending because a workflow run is actively executing apart from
// one that is pending because nothing has started (no check queued, runner
// stuck, workflow misconfigured). The CI-pending watchdog only applies its
// short deadline to the latter. Trackers that do not implement it keep the
// old behaviour, where every pending verdict counts toward the short deadline.
type CIRunningReporter interface {
	// IsCIRunning reports whether at least one of the latest workflow runs
	// for head commit sha on branch is actively executing.
	IsCIRunning(ctx context.Context, branch, sha string) (bool, error)
}

// IsCIRunning implements CIRunningReporter. It looks only at the latest run per
// workflow for sha, the same selection GetCIStatus uses. Legacy commit
// statuses cannot tell queued from running, so they never count as running.
func (c *Client) IsCIRunning(ctx context.Context, branch, sha string) (bool, error) {
	if branch == "" || sha == "" {
		return false, nil
	}
	runs, err := c.forge.CI().ListRuns(ctx, c.owner, c.repo, forges.ListCIRunOpts{Branch: branch})
	if err != nil {
		if errors.Is(err, forges.ErrNotFound) {
			return false, nil
		}
		return false, fmt.Errorf("list workflow runs: %w", err)
	}
	for _, run := range latestRunsForSHA(runs, sha) {
		if workflowRunIsRunning(run.Status) {
			return true, nil
		}
	}
	return false, nil
}

// latestRunsForSHA selects, from runs listed newest-first, the latest attempt
// per workflow (keyed by Title) for head commit sha. A re-run supersedes the
// earlier attempts, and runs of other commits on the branch are ignored.
// GetCIStatus and IsCIRunning share it so their run selection cannot drift.
func latestRunsForSHA(runs []forges.CIRun, sha string) []forges.CIRun {
	seen := map[string]bool{}
	var out []forges.CIRun
	for _, run := range runs {
		if run.SHA != sha || seen[run.Title] {
			continue
		}
		seen[run.Title] = true
		out = append(out, run)
	}
	return out
}

// workflowRunIsRunning reports whether a run status means "executing now":
// in_progress (GitHub, Gitea) or running (GitLab); both spellings are accepted
// for every forge.
// Queued, waiting, pending and requested runs have not started, so they are
// what the short CI-pending deadline exists to catch.
func workflowRunIsRunning(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "in_progress", "running":
		return true
	default:
		return false
	}
}

// workflowRunVerdict maps one workflow/pipeline run to a CI status. A run that
// has not completed is pending; a completed run is success only when it
// concluded success/skipped/neutral, otherwise (failure, cancelled, timed_out,
// action_required, startup_failure, stale, …) failure.
func workflowRunVerdict(status, conclusion string) string {
	if status != "completed" {
		return CIStatusPending
	}
	switch conclusion {
	case "success", "skipped", "neutral":
		return CIStatusSuccess
	case "":
		return CIStatusPending
	default:
		return CIStatusFailure
	}
}

// commitStatusVerdict maps one legacy commit-status state to a CI status.
func commitStatusVerdict(state string) string {
	switch state {
	case "failure", "error":
		return CIStatusFailure
	case "success":
		return CIStatusSuccess
	default: // pending, running, queued, "", …
		return CIStatusPending
	}
}

// combineCIVerdicts reduces per-check verdicts to one: any failure wins, then
// any pending, otherwise success. No verdicts at all (no CI configured, or
// nothing posted yet) is reported as pending so the gate keeps waiting rather
// than advancing prematurely.
func combineCIVerdicts(verdicts []string) string {
	if len(verdicts) == 0 {
		return CIStatusPending
	}
	anyPending := false
	for _, v := range verdicts {
		switch v {
		case CIStatusFailure:
			return CIStatusFailure
		case CIStatusPending:
			anyPending = true
		}
	}
	if anyPending {
		return CIStatusPending
	}
	return CIStatusSuccess
}

func (c *Client) GetPR(ctx context.Context, number int) (*PRDetail, error) {
	pr, err := c.forge.PullRequests().Get(ctx, c.owner, c.repo, number)
	if err != nil {
		return nil, err
	}
	labels := make([]string, 0, len(pr.Labels))
	for _, l := range pr.Labels {
		labels = append(labels, l.Name)
	}
	mergeability, mergeState := c.resolveMergeInfo(ctx, pr, number)
	return &PRDetail{
		Number:           pr.Number,
		State:            pr.State,
		Mergeability:     mergeability,
		MergeStateStatus: mergeState,
		Merged:           pr.Merged,
		Head:             pr.Head,
		Base:             pr.Base,
		HTMLURL:          pr.HTMLURL,
		Author:           pr.Author.Login,
		Labels:           labels,
		UpdatedAt:        pr.UpdatedAt,
	}, nil
}

// resolveMergeInfo returns the tri-state mergeability plus the normalised
// merge-state classification for pr. For GitHub forges the forge library's
// PullRequest.Mergeable bool collapses GitHub's nullable mergeable field to
// false, which makes "not yet computed" look identical to "definitely in
// conflict"; it also drops mergeable_state, so BEHIND (mergeable but out of
// date) is indistinguishable from a clean MERGEABLE (issue #970). GitHub's
// REST API for a single PR reports both fields, so we issue a small direct API
// call to read them without collapsing. For other forges we map the forge
// bool — GitLab/Gitea/Forgejo do not report mergeability as null in the same
// async way, so the bool is authoritative there — and leave the merge state
// empty (they do not surface an equivalent classification).
func (c *Client) resolveMergeInfo(ctx context.Context, pr *forges.PullRequest, number int) (Mergeability, string) {
	if c.forgeType == forges.GitHub {
		if m, state, ok := c.githubMergeInfo(ctx, number); ok {
			return m, state
		}
	}
	if pr.Mergeable {
		return MergeableYes, ""
	}
	return MergeableNo, ""
}

// githubMergeInfo fetches the nullable mergeable field and the mergeable_state
// classification for one PR via the GitHub REST API. It returns the
// tri-state mergeability, the upper-cased merge state (e.g. "BEHIND",
// "CLEAN") and ok=true on success; (_, _, false) on any failure (network
// error, non-2xx, decode error) so callers can fall back to the forge bool.
// The endpoint is /repos/{owner}/{repo}/pulls/{n} on api.github.com for
// github.com or /api/v3 on GitHub Enterprise.
func (c *Client) githubMergeInfo(ctx context.Context, number int) (Mergeability, string, bool) {
	u := fmt.Sprintf("%s/repos/%s/%s/pulls/%d",
		c.githubAPIBase(), url.PathEscape(c.owner), url.PathEscape(c.repo), number)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return "", "", false
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.http().Do(req)
	if err != nil {
		return "", "", false
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", "", false
	}
	var v struct {
		Mergeable      *bool  `json:"mergeable"`
		MergeableState string `json:"mergeable_state"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&v); err != nil {
		return "", "", false
	}
	state := strings.ToUpper(strings.TrimSpace(v.MergeableState))
	if v.Mergeable == nil {
		return MergeableUnknown, state, true
	}
	if *v.Mergeable {
		return MergeableYes, state, true
	}
	return MergeableNo, state, true
}

func (c *Client) MergePR(ctx context.Context, number int, method, sha string) error {
	if sha != "" {
		switch c.forgeType {
		case forges.GitHub, forges.Gitea, forges.Forgejo:
			return c.mergePRAtSHA(ctx, number, method, sha)
		}
		// Other forges have no pinned merge we drive; fall back to the
		// unpinned merge (agentloop supports GitHub, Gitea and Forgejo).
	}
	return c.forge.PullRequests().Merge(ctx, c.owner, c.repo, number, forges.MergePROpts{
		Method: method,
	})
}

func (c *Client) CloseIssue(ctx context.Context, number int) error {
	return c.forge.Issues().Close(ctx, c.owner, c.repo, number)
}

func (c *Client) ReopenIssue(ctx context.Context, number int) error {
	return c.forge.Issues().Reopen(ctx, c.owner, c.repo, number)
}

func (c *Client) ClosePR(ctx context.Context, number int) error {
	return c.forge.PullRequests().Close(ctx, c.owner, c.repo, number)
}

// ListPRsByLabel returns every open PR carrying label. HeadSHA is left empty
// because the plan-PR reconcile only needs the number and head branch to
// decide whether to close.
func (c *Client) ListPRsByLabel(ctx context.Context, label string) ([]PR, error) {
	prs, err := c.forge.PullRequests().List(ctx, c.owner, c.repo, forges.ListPROpts{
		State:  "open",
		Labels: []string{label},
	})
	if err != nil {
		return nil, fmt.Errorf("list PRs by label %q: %w", label, err)
	}
	out := make([]PR, 0, len(prs))
	for _, pr := range prs {
		out = append(out, PR{
			Number:  pr.Number,
			Head:    pr.Head,
			Base:    pr.Base,
			HTMLURL: pr.HTMLURL,
			Author:  pr.Author.Login,
			Labels:  labelNames(pr.Labels),
		})
	}
	return out, nil
}

// ListOpenPRs returns every open PR with its label set populated. HeadSHA is
// left empty: the code-PR reaper that drives this call decides whether to
// close based on the head branch and the owning issue's state, not on CI.
func (c *Client) ListOpenPRs(ctx context.Context) ([]PR, error) {
	prs, err := c.forge.PullRequests().List(ctx, c.owner, c.repo, forges.ListPROpts{
		State: "open",
	})
	if err != nil {
		return nil, fmt.Errorf("list open PRs: %w", err)
	}
	out := make([]PR, 0, len(prs))
	for _, pr := range prs {
		out = append(out, PR{
			Number:  pr.Number,
			Head:    pr.Head,
			Base:    pr.Base,
			HTMLURL: pr.HTMLURL,
			Author:  pr.Author.Login,
			Labels:  labelNames(pr.Labels),
		})
	}
	return out, nil
}

// DeleteBranch removes the named branch from the bound repository. Returns
// forges.ErrNotFound when the branch is already gone (e.g. the PR came from
// a fork, or the merge-time delete-branch option already removed it). Callers
// treat that case as success. GitHub's git-refs API answers a delete of an
// already-removed ref with a 422 "Reference does not exist" rather than a 404;
// that case is folded into forges.ErrNotFound too so the delete is idempotent
// (#1236).
func (c *Client) DeleteBranch(ctx context.Context, name string) error {
	err := c.forge.Branches().Delete(ctx, c.owner, c.repo, name)
	if isRefAlreadyGone(err) {
		return forges.ErrNotFound
	}
	return err
}

// SetPRLabels replaces the PR's label set. Pull requests are issues on
// GitHub/Forgejo, so the existing UpdateIssue path applies. Passing a non-nil
// (possibly empty) slice clears or replaces the labels; nil would be treated
// as "no change", so an empty input is normalised to a non-nil empty slice.
func (c *Client) SetPRLabels(ctx context.Context, number int, labels []string) error {
	if labels == nil {
		labels = []string{}
	}
	_, err := c.forge.PullRequests().Update(ctx, c.owner, c.repo, number, forges.UpdatePROpts{
		Labels: labels,
	})
	return err
}

func (c *Client) CreateIssue(ctx context.Context, title, body string, labels []string) (forges.Issue, error) {
	// Redaction is the last line of defense — do not bypass (issue #581).
	body = redact.Content(body)
	issue, err := c.forge.Issues().Create(ctx, c.owner, c.repo, forges.CreateIssueOpts{
		Title:  title,
		Body:   body,
		Labels: labels,
	})
	if err != nil {
		return forges.Issue{}, err
	}
	return *issue, nil
}
