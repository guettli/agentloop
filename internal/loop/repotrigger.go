package loop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/guettli/agentloop/internal/clone"
	"github.com/guettli/agentloop/internal/repotrigger"
)

// Repo-triggered jobs (issue #1209): a repo commits job configs under
// .agentloop/jobs/*.yaml; agentloop runs one as a Kubernetes Job only when the
// loop opted in AND the operator pinned the config's exact content hash. See
// internal/repotrigger for the security model.
const (
	// RepoTriggerLabel marks a job-request issue — the durable RPC record of a
	// dispatched repo-triggered job. It lives in the agentloop.io/ namespace so
	// the loop/* state machine never strips it.
	RepoTriggerLabel     = "agentloop.io/repo-trigger"
	repoTriggerLabelDesc = "Records a repo-triggered job run (issue #1209)."

	// RepoTriggerApprovalLabel marks an issue asking the operator to pin a
	// repo-committed job config before it can run.
	RepoTriggerApprovalLabel     = "agentloop.io/repo-trigger-approval"
	repoTriggerApprovalLabelDesc = "A repo-committed job config awaiting an operator pin (issue #1209)."

	// Managed body-section markers for the two issue kinds.
	jobRequestMarker  = "agentloop:job-request"
	jobApprovalMarker = "agentloop:job-approval"

	// contentHashLabelKey is a Kubernetes label on the dispatched Job, for
	// human visibility only (correctness rides on the DB pin + dedup state).
	contentHashLabelKey = "agentloop.io/content-hash"
)

// scanRepoTriggeredJobs is the per-tick entry point. It is a no-op unless the
// loop opted in and a cluster dispatcher is wired.
func (r *Runner) scanRepoTriggeredJobs(ctx context.Context) error {
	if !r.Repo.Config.RepoTriggeredJobs {
		return nil
	}
	if r.DispatchRepoJob == nil {
		slog.DebugContext(ctx, "repo-triggered jobs enabled but no cluster dispatcher; skipping",
			"component", "loop", "loop", r.Repo.Name)
		return nil
	}
	if err := r.ensureCloneCache(ctx); err != nil {
		return err
	}
	dir := r.cloneCacheDir()

	scan := r.RepoTriggerScan
	if scan == nil {
		scan = defaultRepoTriggerScan
	}
	blobs, headSHA, err := scan(ctx, dir, r.Repo.Config.HeadBranch)
	if err != nil {
		return fmt.Errorf("list tree: %w", err)
	}

	configs, scanErr := repotrigger.Scan(dir)
	if scanErr != nil {
		// One malformed config never blocks the valid ones; surface it and go on.
		slog.WarnContext(ctx, "invalid repo-triggered job config(s)",
			"component", "loop", "loop", r.Repo.Name, "err", scanErr)
	}
	if len(configs) == 0 {
		return nil
	}

	state, err := r.readRepoTriggerState()
	if err != nil {
		return err
	}

	var errs []error
	for _, sc := range configs {
		if err := r.processRepoTrigger(ctx, sc, blobs, headSHA, state); err != nil {
			errs = append(errs, fmt.Errorf("job %q: %w", sc.Job.Name, err))
		}
	}
	if err := r.writeRepoTriggerState(state); err != nil {
		errs = append(errs, fmt.Errorf("persist state: %w", err))
	}
	return errors.Join(errs...)
}

func (r *Runner) processRepoTrigger(ctx context.Context, sc repotrigger.Scanned, blobs []repotrigger.Blob, headSHA string, state map[string]string) error {
	job := sc.Job
	// Branch filter: empty branches means "the loop's head branch only", which
	// is what the clone cache tracks — so an empty list always matches here.
	if len(job.On.Branches) > 0 && !repotrigger.MatchAny(job.On.Branches, r.Repo.Config.HeadBranch) {
		return nil
	}
	matched := repotrigger.MatchBlobs(job.On.Paths, blobs)
	triggerHash := repotrigger.TriggerHash(matched, sc.Raw)
	approvalHash := repotrigger.ApprovalHash(sc.Raw)

	st := repotrigger.State{
		LastDedupKey: state[job.Name],
		ApprovedHash: r.Repo.Config.ApprovedJobHashes[job.Name],
	}
	switch repotrigger.Decide(triggerHash, approvalHash, st) {
	case repotrigger.Skip:
		return nil
	case repotrigger.PendingApproval:
		return r.fileJobApproval(ctx, sc, approvalHash, "not pinned at its current content hash")
	case repotrigger.Dispatch:
		return r.dispatchRepoTrigger(ctx, sc, matched, headSHA, triggerHash, approvalHash, state)
	}
	return nil
}

func (r *Runner) dispatchRepoTrigger(ctx context.Context, sc repotrigger.Scanned, matched []repotrigger.Blob, headSHA, triggerHash, approvalHash string, state map[string]string) error {
	job := sc.Job
	// Safety net across a crash between dispatch and state-write: if an open
	// job-request issue already records this dedup key, we handled it — just
	// record state and stop.
	exists, err := r.repoTriggerIssueExists(ctx, RepoTriggerLabel, triggerHash)
	if err != nil {
		return err
	}
	if exists {
		state[job.Name] = triggerHash
		return nil
	}

	clamped, err := repotrigger.Clamp(job.Job, r.repoTriggerPolicy())
	if err != nil {
		// Pinned but unsafe: ask for a fixed-and-re-pinned config; do NOT run or
		// record state, so editing the config (new hash) re-evaluates cleanly.
		return r.fileJobApproval(ctx, sc, approvalHash, "rejected by policy clamp — "+err.Error())
	}

	labels := map[string]string{
		"app.kubernetes.io/managed-by": "agentloop",
		"agentloop.io/loop":            r.Repo.Name,
		RepoTriggerLabel:               job.Name,
		contentHashLabelKey:            approvalHash,
	}
	jobName, err := r.DispatchRepoJob(ctx, job.Name, labels, clamped, 0, 0)
	if err != nil {
		return fmt.Errorf("dispatch job: %w", err)
	}

	if err := r.Tracker.EnsureLabel(ctx, RepoTriggerLabel, repoTriggerLabelDesc); err != nil {
		return fmt.Errorf("ensure %s label: %w", RepoTriggerLabel, err)
	}
	body := jobRequestBody(sc, jobName, triggerHash, approvalHash, headSHA, matched)
	if _, err := r.Tracker.CreateIssue(ctx, fmt.Sprintf("Repo-triggered job: %s", job.Name), body, []string{RepoTriggerLabel}); err != nil {
		return fmt.Errorf("create job-request issue: %w", err)
	}
	state[job.Name] = triggerHash
	return nil
}

// fileJobApproval files (once per content hash) an issue asking the operator to
// pin a repo-committed job config. Deduping on the approval hash keeps a tick
// from spamming a new issue every time.
func (r *Runner) fileJobApproval(ctx context.Context, sc repotrigger.Scanned, approvalHash, reason string) error {
	exists, err := r.repoTriggerIssueExists(ctx, RepoTriggerApprovalLabel, approvalHash)
	if err != nil {
		return err
	}
	if exists {
		return nil
	}
	if err := r.Tracker.EnsureLabel(ctx, RepoTriggerApprovalLabel, repoTriggerApprovalLabelDesc); err != nil {
		return fmt.Errorf("ensure %s label: %w", RepoTriggerApprovalLabel, err)
	}
	body := jobApprovalBody(sc, approvalHash, reason)
	if _, err := r.Tracker.CreateIssue(ctx, fmt.Sprintf("Approve repo-triggered job: %s", sc.Job.Name), body, []string{RepoTriggerApprovalLabel}); err != nil {
		return fmt.Errorf("create approval issue: %w", err)
	}
	return nil
}

// repoTriggerIssueExists reports whether an OPEN issue carrying label also
// contains token in its body (the dedup key or approval hash).
func (r *Runner) repoTriggerIssueExists(ctx context.Context, label, token string) (bool, error) {
	issues, err := r.Tracker.ListIssuesByLabel(ctx, label, true)
	if err != nil {
		return false, fmt.Errorf("list %s issues: %w", label, err)
	}
	for _, is := range issues {
		if containsToken(is.Body, token) {
			return true, nil
		}
	}
	return false, nil
}

func (r *Runner) repoTriggerPolicy() repotrigger.Policy {
	// ServiceAccount and the allowed-registry list are operator-configurable
	// (issue #1213); an empty SA falls back to the restricted built-in default,
	// and an empty registry list disables the registry check.
	sa := r.Repo.Config.RepoJobServiceAccount
	if sa == "" {
		sa = repotrigger.DefaultServiceAccount
	}
	return repotrigger.Policy{
		ServiceAccount:    sa,
		AllowedRegistries: r.Repo.Config.RepoJobAllowedRegistries,
	}
}

// --- durable per-trigger dedup state (one JSON file at the loop root) ---

func (r *Runner) repoTriggerStatePath() string {
	return filepath.Join(filepath.Dir(r.IssuesDir), "repo-triggers.json")
}

// readRepoTriggerState returns {jobName: lastDispatchedDedupKey}. A missing
// file is an empty map, not an error.
func (r *Runner) readRepoTriggerState() (map[string]string, error) {
	b, err := os.ReadFile(r.repoTriggerStatePath())
	if err != nil {
		if os.IsNotExist(err) {
			return map[string]string{}, nil
		}
		return nil, fmt.Errorf("read repo-trigger state: %w", err)
	}
	m := map[string]string{}
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("parse repo-trigger state: %w", err)
	}
	return m, nil
}

func (r *Runner) writeRepoTriggerState(m map[string]string) error {
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal repo-trigger state: %w", err)
	}
	path := r.repoTriggerStatePath()
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return fmt.Errorf("write repo-trigger state: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("rename repo-trigger state: %w", err)
	}
	return nil
}

// defaultRepoTriggerScan resolves the clone cache's head and lists its blobs.
func defaultRepoTriggerScan(ctx context.Context, dir, headBranch string) ([]repotrigger.Blob, string, error) {
	sha, err := clone.ResolveRef(ctx, dir, "origin/"+headBranch)
	if err != nil {
		return nil, "", err
	}
	entries, err := clone.ListTree(ctx, dir, sha)
	if err != nil {
		return nil, "", err
	}
	blobs := make([]repotrigger.Blob, 0, len(entries))
	for _, e := range entries {
		blobs = append(blobs, repotrigger.Blob{Path: e.Path, SHA: e.BlobSHA})
	}
	return blobs, sha, nil
}
