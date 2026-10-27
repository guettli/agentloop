package tracker

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	gogithub "github.com/google/go-github/v82/github"
)

// ErrRerunForbidden is the sentinel a 403 from the rerun-failed-jobs endpoint
// wraps. GitHub's POST /actions/runs/{id}/rerun-failed-jobs requires the token
// to carry the actions:write permission on the repository; when it does not,
// the auto-rerun path (#830) that would swallow a CI flake before it reaches a
// human returns 403. Classifying it distinctly (via errors.Is or the
// IsRerunForbidden helper) lets the caller log the missing scope by name
// instead of a bare "rerun failed to trigger", so the next occurrence is
// self-explanatory (issue #1239). A non-403 refusal — e.g. a 422 because the
// rerun window has expired — keeps the generic wrap and reads as before.
var ErrRerunForbidden = errors.New("cannot rerun failed jobs: token lacks actions:write")

// WorkflowRun is the small slice of a GitHub Actions workflow run agentloop's
// CI-check cares about: which workflow it belongs to and how the run
// concluded.
type WorkflowRun struct {
	// WorkflowName is the human-readable workflow name (the "name:" in the
	// workflow YAML).
	WorkflowName string

	// RunID is the GitHub Actions run identifier.
	RunID int64

	// Conclusion is the run's terminal outcome: "success", "failure",
	// "cancelled", "skipped", "timed_out", "action_required",
	// "neutral", or "" for an in-progress run.
	Conclusion string

	// HTMLURL points at the run in the web UI.
	HTMLURL string

	// RunAttempt is 1 for the first attempt and 2+ after the run has been
	// re-run (by us or a human). checkCIWorkflows uses it to distinguish
	// a fresh failure (rerun-and-wait) from one that reproduced on a
	// re-run (file the issue).
	RunAttempt int

	// PRNumber is the number of the first pull request associated with the
	// run, or 0 when the run was not triggered by a pull_request event (a
	// push to the default branch, a scheduled run, ...). GitHub only
	// populates workflow_run.pull_requests for PRs from the same repository,
	// so a run on a fork's branch also reports 0. checkCIWorkflows uses it
	// to link the tracking issue to the PR whose CI broke (issue #869).
	PRNumber int

	// HeadBranch is the branch the run executed on ("main", a fix branch,
	// or GitHub's temporary "gh-readonly-queue/..." merge-queue branch).
	HeadBranch string

	// Event is the triggering event ("push", "pull_request", "schedule",
	// "workflow_dispatch", "merge_group", ...). Together with HeadBranch it
	// tells "CI on the default branch recovered" apart from "a fix branch's
	// own PR run is green", which must not close the tracking issue the fix
	// is for (issue #1490).
	Event string
}

// listGitHubWorkflowRuns fetches recent workflow runs from the GitHub Actions
// API and reduces them to one entry per workflow (the most-recent run for
// each). It returns (nil, nil) for non-GitHub backends.
//
// The API returns runs newest-first; we walk the first page and keep the
// first occurrence of each workflow_id. One page (100 runs) is more than
// enough to cover every workflow on a typical repository.
func (c *Client) ListWorkflowRuns(ctx context.Context) ([]WorkflowRun, error) {
	if !c.isGitHub() {
		return nil, nil
	}
	runs, resp, err := c.gh.Actions.ListRepositoryWorkflowRuns(ctx, c.owner, c.repo, &gogithub.ListWorkflowRunsOptions{
		ListOptions: gogithub.ListOptions{PerPage: 100},
	})
	if err != nil {
		// A repository with Actions disabled returns 404; treat that as
		// "no workflows" rather than an error so the loop keeps running.
		if resp != nil && resp.StatusCode == http.StatusNotFound {
			return nil, nil
		}
		return nil, fmt.Errorf("list workflow runs: %w", err)
	}
	if runs == nil {
		return nil, nil
	}
	seen := map[int64]bool{}
	var out []WorkflowRun
	for _, r := range runs.WorkflowRuns {
		id := r.GetWorkflowID()
		if seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, WorkflowRun{
			WorkflowName: r.GetName(),
			RunID:        r.GetID(),
			Conclusion:   r.GetConclusion(),
			HTMLURL:      r.GetHTMLURL(),
			RunAttempt:   r.GetRunAttempt(),
			PRNumber:     firstPRNumber(r.PullRequests),
			HeadBranch:   r.GetHeadBranch(),
			Event:        r.GetEvent(),
		})
	}
	return out, nil
}

// firstPRNumber returns the number of the first PR entry with a non-zero
// number, or 0 when the slice is empty or contains only entries with a
// missing number. The GitHub API omits pull_requests on runs that were
// not triggered by a pull_request event, so 0 is the common case.
func firstPRNumber(prs []*gogithub.PullRequest) int {
	for _, p := range prs {
		if p == nil {
			continue
		}
		if n := p.GetNumber(); n > 0 {
			return n
		}
	}
	return 0
}

// RerunFailedJobs re-runs the failed jobs (and their dependents) of the given
// workflow run. It is the API equivalent of `gh run rerun <id> --failed`, so
// jobs that already succeeded are not restarted. Returns nil for non-GitHub
// backends.
func (c *Client) RerunFailedJobs(ctx context.Context, runID int64) error {
	if !c.isGitHub() {
		return nil
	}
	if _, err := c.gh.Actions.RerunFailedJobsByID(ctx, c.owner, c.repo, runID); err != nil {
		// A 403 means the token lacks actions:write on this repo, so the
		// auto-rerun (#830) silently fails and the flake escalates to a
		// human anyway. Wrap it in a distinct sentinel so the caller can
		// name the missing scope; keep the generic wrap for every other
		// refusal (e.g. a 422 "rerun window expired").
		var ghErr *gogithub.ErrorResponse
		if errors.As(err, &ghErr) && ghErr.Response != nil && ghErr.Response.StatusCode == http.StatusForbidden {
			return fmt.Errorf("%w on %s/%s run %d: %w", ErrRerunForbidden, c.owner, c.repo, runID, err)
		}
		return fmt.Errorf("rerun failed jobs on run %d: %w", runID, err)
	}
	return nil
}

// BehindUpstream reports how many commits this repository's default branch is
// behind its fork parent's default branch, using the GitHub compare API. It
// returns isFork=false (behindBy 0) for a non-GitHub backend, a repo that is not
// a fork, or one whose parent the API does not report. branch is the repo's own
// default branch, which the caller uses in the sync issue's stable title.
func (c *Client) BehindUpstream(ctx context.Context) (behindBy int, isFork bool, branch string, err error) {
	if !c.isGitHub() {
		return 0, false, "", nil
	}
	repo, _, err := c.gh.Repositories.Get(ctx, c.owner, c.repo)
	if err != nil {
		return 0, false, "", fmt.Errorf("get repo %s/%s: %w", c.owner, c.repo, err)
	}
	parent := repo.GetParent()
	if !repo.GetFork() || parent == nil {
		return 0, false, repo.GetDefaultBranch(), nil
	}
	forkBranch := repo.GetDefaultBranch()
	// compare base...head on the fork repo: base is the upstream owner's default
	// branch, head is the fork's default branch, so GitHub's behind_by is the
	// number of commits the fork's head trails the upstream base by.
	base := parent.GetOwner().GetLogin() + ":" + parent.GetDefaultBranch()
	cmp, _, err := c.gh.Repositories.CompareCommits(ctx, c.owner, c.repo, base, forkBranch, nil)
	if err != nil {
		return 0, true, forkBranch, fmt.Errorf("compare %s...%s on %s/%s: %w", base, forkBranch, c.owner, c.repo, err)
	}
	return cmp.GetBehindBy(), true, forkBranch, nil
}

// IsRerunForbidden reports whether err is a 403 from the rerun-failed-jobs
// endpoint (the token lacks actions:write). It lets the loop classify the
// failure without importing go-github's error types, mirroring IsAuthFailure.
func IsRerunForbidden(err error) bool {
	return errors.Is(err, ErrRerunForbidden)
}

// isGitHub reports whether this Client is bound to github.com only. GitHub
// Enterprise hosts are NOT covered: the check is a literal domain match
// because the forge backend type is not consulted here.
func (c *Client) isGitHub() bool {
	return c.domain == "github.com"
}
