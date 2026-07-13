package tracker

import (
	"context"
	"fmt"
	"net/http"

	gogithub "github.com/google/go-github/v82/github"
)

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
		})
	}
	return out, nil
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
		return fmt.Errorf("rerun failed jobs on run %d: %w", runID, err)
	}
	return nil
}

// isGitHub reports whether this Client is bound to github.com only. GitHub
// Enterprise hosts are NOT covered: the check is a literal domain match
// because the forge backend type is not consulted here.
func (c *Client) isGitHub() bool {
	return c.domain == "github.com"
}
