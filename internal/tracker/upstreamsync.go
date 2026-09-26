package tracker

import (
	"context"
	"fmt"
	"net/http"

	gogithub "github.com/google/go-github/v82/github"
)

// upstreamSyncBranch is the fixed head branch agentloop uses for the fork-sync
// PR. A fixed name makes the operation naturally idempotent: a second run finds
// the still-open PR (or resets the stale branch of a closed one) instead of
// piling up new branches.
const upstreamSyncBranch = "agentloop/sync-upstream"

// SyncUpstreamResult reports what SyncUpstream did.
type SyncUpstreamResult struct {
	// PRNumber is the sync PR — freshly opened, or the one already open from an
	// earlier run. Zero when nothing was opened (not a fork, already in sync, or
	// a conflict).
	PRNumber int
	// Created is true only when this call opened a new PR (false when it reused an
	// already-open one), so the caller logs/counts it once.
	Created bool
	// Conflict is true when merging the upstream branch hit a merge conflict, so
	// agentloop cannot do it mechanically and the caller must escalate to a human
	// or agent.
	Conflict bool
	// Branch is the fork's default branch (the PR base), for the caller's logs.
	Branch string
}

// SyncUpstream mechanically syncs a GitHub fork with its upstream by merging the
// parent's default branch into a dedicated branch and opening a PR against the
// fork's default branch — entirely through the GitHub API. A fork shares the
// parent's git objects, so the parent's head SHA is mergeable in the fork
// without a local clone.
//
// It is idempotent: if a sync PR is already open it is returned as-is; otherwise
// the sync branch is (re)created at the fork's current default head and the
// upstream head is merged into it. prLabels are applied to a newly opened PR
// (e.g. the repo's automerge label plus the upstream-sync marker).
//
// Returns Conflict=true (no PR) when the merge conflicts — the one case that
// genuinely needs a human/agent — so the caller can fall back to filing an
// issue. A non-GitHub backend, a non-fork, or an already-in-sync repo returns a
// zero result and no error.
func (c *Client) SyncUpstream(ctx context.Context, prLabels []string) (SyncUpstreamResult, error) {
	if !c.isGitHub() {
		return SyncUpstreamResult{}, nil
	}
	repo, _, err := c.gh.Repositories.Get(ctx, c.owner, c.repo)
	if err != nil {
		return SyncUpstreamResult{}, fmt.Errorf("get repo %s/%s: %w", c.owner, c.repo, err)
	}
	parent := repo.GetParent()
	if !repo.GetFork() || parent == nil {
		return SyncUpstreamResult{}, nil
	}
	base := repo.GetDefaultBranch()               // fork default (PR base)
	upstreamOwner := parent.GetOwner().GetLogin() // upstream owner
	upstreamBranch := parent.GetDefaultBranch()   // upstream default
	res := SyncUpstreamResult{Branch: base}

	// Already in flight? Reuse the open PR rather than opening another.
	open, _, err := c.gh.PullRequests.List(ctx, c.owner, c.repo, &gogithub.PullRequestListOptions{
		State: "open",
		Head:  c.owner + ":" + upstreamSyncBranch,
	})
	if err != nil {
		return res, fmt.Errorf("list open sync PRs: %w", err)
	}
	if len(open) > 0 {
		res.PRNumber = open[0].GetNumber()
		// Re-apply labels idempotently: if the labelling right after an earlier
		// Create failed transiently, this heals it — otherwise the reuse path
		// would return the PR forever without its markers.
		if err := c.ensurePRLabels(ctx, res.PRNumber, prLabels); err != nil {
			return res, err
		}
		return res, nil
	}

	// Resolve the fork's current default head and the upstream head.
	baseRef, _, err := c.gh.Repositories.GetBranch(ctx, c.owner, c.repo, base, 0)
	if err != nil {
		return res, fmt.Errorf("get fork branch %q: %w", base, err)
	}
	baseSHA := baseRef.GetCommit().GetSHA()
	upRef, _, err := c.gh.Repositories.GetBranch(ctx, upstreamOwner, parent.GetName(), upstreamBranch, 0)
	if err != nil {
		return res, fmt.Errorf("get upstream branch %s/%s:%s: %w", upstreamOwner, parent.GetName(), upstreamBranch, err)
	}
	upstreamSHA := upRef.GetCommit().GetSHA()

	// (Re)point the sync branch at the fork's current default head, so a stale
	// branch left by an earlier closed PR does not carry old commits into the
	// merge. Force-update if it exists, else create — safe because we only get
	// here when no sync PR is open (checked above), so nothing references it.
	if err := c.resetBranch(ctx, upstreamSyncBranch, baseSHA); err != nil {
		return res, err
	}

	// Merge the upstream head into the sync branch. A fork can merge the parent's
	// SHA because they share an object store.
	_, mergeResp, err := c.gh.Repositories.Merge(ctx, c.owner, c.repo, &gogithub.RepositoryMergeRequest{
		Base:          gogithub.Ptr(upstreamSyncBranch),
		Head:          gogithub.Ptr(upstreamSHA),
		CommitMessage: gogithub.Ptr(fmt.Sprintf("Merge upstream %s/%s:%s into %s", upstreamOwner, parent.GetName(), upstreamBranch, base)),
	})
	if err != nil {
		switch statusOf(mergeResp) {
		case http.StatusConflict: // 409: merge conflict — needs a human/agent.
			_ = c.deleteBranch(ctx, upstreamSyncBranch)
			res.Conflict = true
			return res, nil
		default:
			return res, fmt.Errorf("merge upstream into %q: %w", upstreamSyncBranch, err)
		}
	}
	if statusOf(mergeResp) == http.StatusNoContent {
		// 204: nothing to merge (already up to date) — clean up and no-op.
		_ = c.deleteBranch(ctx, upstreamSyncBranch)
		return res, nil
	}

	pr, _, err := c.gh.PullRequests.Create(ctx, c.owner, c.repo, &gogithub.NewPullRequest{
		Title: gogithub.Ptr("Sync upstream into " + base),
		Head:  gogithub.Ptr(upstreamSyncBranch),
		Base:  gogithub.Ptr(base),
		Body: gogithub.Ptr(fmt.Sprintf(
			"Merges `%s/%s:%s` into `%s`, opened by agentloop.\n\nThis is a mechanical fork sync — review the diff, then merge once CI is green "+
				"(via the repo's auto-merge automation or manually). agentloop does not land this PR itself.",
			upstreamOwner, parent.GetName(), upstreamBranch, base)),
	})
	if err != nil {
		return res, fmt.Errorf("create sync PR: %w", err)
	}
	res.PRNumber = pr.GetNumber()
	res.Created = true
	if err := c.ensurePRLabels(ctx, pr.GetNumber(), prLabels); err != nil {
		return res, err
	}
	return res, nil
}

// ensurePRLabels adds labels to a PR (issues and PRs share the labels endpoint).
// AddLabelsToIssue is additive and idempotent server-side, so it is safe to call
// on every reuse to heal a PR that was created but not labelled.
func (c *Client) ensurePRLabels(ctx context.Context, number int, labels []string) error {
	if len(labels) == 0 {
		return nil
	}
	if _, _, err := c.gh.Issues.AddLabelsToIssue(ctx, c.owner, c.repo, number, labels); err != nil {
		return fmt.Errorf("label sync PR #%d: %w", number, err)
	}
	return nil
}

// resetBranch points refs/heads/name at sha, creating the branch if absent or
// force-updating it if present.
func (c *Client) resetBranch(ctx context.Context, name, sha string) error {
	ref := "refs/heads/" + name
	_, getResp, err := c.gh.Git.GetRef(ctx, c.owner, c.repo, ref)
	switch {
	case err == nil:
		if _, _, err := c.gh.Git.UpdateRef(ctx, c.owner, c.repo, ref, gogithub.UpdateRef{
			SHA:   sha,
			Force: gogithub.Ptr(true),
		}); err != nil {
			return fmt.Errorf("reset branch %q to %s: %w", name, sha, err)
		}
		return nil
	case statusOf(getResp) == http.StatusNotFound:
		if _, _, err := c.gh.Git.CreateRef(ctx, c.owner, c.repo, gogithub.CreateRef{
			Ref: ref,
			SHA: sha,
		}); err != nil {
			return fmt.Errorf("create branch %q at %s: %w", name, sha, err)
		}
		return nil
	default:
		return fmt.Errorf("get branch ref %q: %w", name, err)
	}
}

func (c *Client) deleteBranch(ctx context.Context, name string) error {
	_, err := c.gh.Git.DeleteRef(ctx, c.owner, c.repo, "refs/heads/"+name)
	return err
}

// statusOf returns the HTTP status code carried by a go-github response, or by
// the ErrorResponse inside err when the *Response is nil, or 0.
func statusOf(resp *gogithub.Response) int {
	if resp != nil && resp.Response != nil {
		return resp.StatusCode
	}
	return 0
}
