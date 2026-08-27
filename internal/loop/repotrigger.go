package loop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/guettli/agentloop/internal/clone"
	"github.com/guettli/agentloop/internal/repotrigger"
)

// Repo-triggered jobs (issue #1209): a repo commits job configs under
// .agentloop/jobs/*.yaml; agentloop runs one as a Kubernetes Job only when the
// loop opted in AND the operator pinned the config's exact content hash. See
// internal/repotrigger for the security model. Retry/re-dispatch of failed
// jobs is issue #1212.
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

	// maxRepoJobAttempts caps how many times a single content version is
	// re-dispatched on failure before agentloop gives up and notifies.
	maxRepoJobAttempts = 5

	// Per-trigger lifecycle phases persisted in repo-triggers.json.
	phaseRunning   = "running"
	phaseSucceeded = "succeeded"
	phaseExhausted = "exhausted"

	// Coarse Kubernetes Job phases returned by the RepoJobPhase hook.
	jobPhaseRunning   = "running"
	jobPhaseSucceeded = "succeeded"
	jobPhaseFailed    = "failed"
	jobPhaseGone      = "gone"
)

// repoTriggerRecord is the durable per-trigger state (one entry per job name in
// repo-triggers.json). It carries enough to drive the retry loop across ticks.
type repoTriggerRecord struct {
	DedupKey     string    `json:"dedupKey"`     // trigger hash of the current content version
	Attempts     int       `json:"attempts"`     // dispatch attempts for this version (1-based)
	LastDispatch time.Time `json:"lastDispatch"` // when the latest attempt was dispatched
	JobName      string    `json:"jobName"`      // Kubernetes Job name of the latest attempt
	Phase        string    `json:"phase"`        // running | succeeded | exhausted
}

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

func (r *Runner) processRepoTrigger(ctx context.Context, sc repotrigger.Scanned, blobs []repotrigger.Blob, headSHA string, state map[string]repoTriggerRecord) error {
	job := sc.Job
	// Branch filter: empty branches means "the loop's head branch only", which
	// is what the clone cache tracks — so an empty list always matches here.
	if len(job.On.Branches) > 0 && !repotrigger.MatchAny(job.On.Branches, r.Repo.Config.HeadBranch) {
		return nil
	}
	matched := repotrigger.MatchBlobs(job.On.Paths, blobs)
	triggerHash := repotrigger.TriggerHash(matched, sc.Raw)
	approvalHash := repotrigger.ApprovalHash(sc.Raw)

	rec, ok := state[job.Name]
	// A new or changed content version supersedes any in-flight retry.
	if !ok || rec.DedupKey != triggerHash {
		return r.startRepoTrigger(ctx, sc, matched, headSHA, triggerHash, approvalHash, state)
	}
	// Same content version already in progress: reconcile by phase.
	switch rec.Phase {
	case phaseSucceeded, phaseExhausted:
		return nil // terminal
	case phaseRunning:
		return r.reconcileRepoTrigger(ctx, sc, triggerHash, approvalHash, rec, state)
	default:
		return nil
	}
}

// startRepoTrigger runs the pin gate and, if the config is pinned at its current
// content hash, dispatches attempt 1.
func (r *Runner) startRepoTrigger(ctx context.Context, sc repotrigger.Scanned, matched []repotrigger.Blob, headSHA, triggerHash, approvalHash string, state map[string]repoTriggerRecord) error {
	pinned := r.Repo.Config.ApprovedJobHashes[sc.Job.Name]
	if pinned == "" || pinned != approvalHash {
		return r.fileJobApproval(ctx, sc, approvalHash, "not pinned at its current content hash")
	}
	return r.dispatchAttempt(ctx, sc, matched, headSHA, triggerHash, approvalHash, 1, state)
}

// dispatchAttempt clamps and dispatches one attempt, records/updates state, and
// (attempt 1) files the job-request issue or (retry) comments on it.
func (r *Runner) dispatchAttempt(ctx context.Context, sc repotrigger.Scanned, matched []repotrigger.Blob, headSHA, triggerHash, approvalHash string, attempt int, state map[string]repoTriggerRecord) error {
	job := sc.Job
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
	jobName, err := r.DispatchRepoJob(ctx, job.Name, attempt, labels, clamped, 0, 0)
	if err != nil {
		return fmt.Errorf("dispatch job (attempt %d): %w", attempt, err)
	}

	if err := r.Tracker.EnsureLabel(ctx, RepoTriggerLabel, repoTriggerLabelDesc); err != nil {
		return fmt.Errorf("ensure %s label: %w", RepoTriggerLabel, err)
	}
	if attempt == 1 {
		// Create the durable RPC record unless one already exists for this
		// dedup key (crash between dispatch and state-write).
		exists, err := r.repoTriggerIssueExists(ctx, RepoTriggerLabel, triggerHash)
		if err != nil {
			return err
		}
		if !exists {
			body := jobRequestBody(sc, jobName, triggerHash, approvalHash, headSHA, matched)
			if _, err := r.Tracker.CreateIssue(ctx, fmt.Sprintf("Repo-triggered job: %s", job.Name), body, []string{RepoTriggerLabel}); err != nil {
				return fmt.Errorf("create job-request issue: %w", err)
			}
		}
	} else if n, ok, err := r.findJobRequestIssue(ctx, triggerHash); err != nil {
		return err
	} else if ok {
		_ = r.Tracker.CreateComment(ctx, n, fmt.Sprintf("🔁 Retry attempt %d dispatched (Job `%s`).", attempt, jobName))
	}

	state[job.Name] = repoTriggerRecord{
		DedupKey:     triggerHash,
		Attempts:     attempt,
		LastDispatch: r.now(),
		JobName:      jobName,
		Phase:        phaseRunning,
	}
	return nil
}

// reconcileRepoTrigger checks a running attempt's Job and drives success /
// retry / exhaustion.
func (r *Runner) reconcileRepoTrigger(ctx context.Context, sc repotrigger.Scanned, triggerHash, approvalHash string, rec repoTriggerRecord, state map[string]repoTriggerRecord) error {
	if r.RepoJobPhase == nil {
		return nil // no status hook wired: dispatched but not followed
	}
	phase, err := r.RepoJobPhase(ctx, rec.JobName)
	if err != nil {
		return fmt.Errorf("job phase: %w", err)
	}
	switch phase {
	case jobPhaseRunning:
		return nil
	case jobPhaseSucceeded:
		rec.Phase = phaseSucceeded
		state[sc.Job.Name] = rec
		return r.completeJobRequest(ctx, triggerHash, fmt.Sprintf("✅ Job `%s` succeeded.", rec.JobName), true)
	case jobPhaseFailed, jobPhaseGone:
		return r.handleRepoJobFailure(ctx, sc, triggerHash, approvalHash, rec, state)
	default:
		return nil
	}
}

// handleRepoJobFailure either re-dispatches after the coarse retry interval or,
// when retry is disabled or the attempt cap is hit, marks the run exhausted and
// notifies.
func (r *Runner) handleRepoJobFailure(ctx context.Context, sc repotrigger.Scanned, triggerHash, approvalHash string, rec repoTriggerRecord, state map[string]repoTriggerRecord) error {
	retry, err := sc.Job.RetryDuration()
	if err != nil {
		retry = 0 // already validated at scan; treat a parse slip as run-once
	}
	if retry <= 0 || rec.Attempts >= maxRepoJobAttempts {
		rec.Phase = phaseExhausted
		state[sc.Job.Name] = rec
		msg := fmt.Sprintf("❌ Job `%s` failed after %d attempt(s); giving up.", rec.JobName, rec.Attempts)
		if err := r.completeJobRequest(ctx, triggerHash, msg, false); err != nil {
			return err
		}
		return r.notifyRepoJobFailure(ctx, sc.Job.Name, rec.Attempts)
	}
	// Coarse re-dispatch interval: wait until the interval has elapsed since the
	// last attempt.
	if r.now().Sub(rec.LastDispatch) < retry {
		return nil
	}
	return r.dispatchAttempt(ctx, sc, nil, "", triggerHash, approvalHash, rec.Attempts+1, state)
}

// completeJobRequest comments on (and optionally closes) the job-request issue
// carrying dedupKey. A missing issue is not an error.
func (r *Runner) completeJobRequest(ctx context.Context, dedupKey, message string, closeIssue bool) error {
	n, ok, err := r.findJobRequestIssue(ctx, dedupKey)
	if err != nil {
		return err
	}
	if !ok {
		return nil
	}
	if err := r.Tracker.CreateComment(ctx, n, message); err != nil {
		return fmt.Errorf("comment job-request #%d: %w", n, err)
	}
	if closeIssue {
		if err := r.Tracker.CloseIssue(ctx, n); err != nil {
			return fmt.Errorf("close job-request #%d: %w", n, err)
		}
	}
	return nil
}

func (r *Runner) notifyRepoJobFailure(ctx context.Context, jobName string, attempts int) error {
	if r.Notifier == nil {
		return nil
	}
	title := fmt.Sprintf("agentloop: repo-triggered job %q failed", jobName)
	body := fmt.Sprintf("Loop %s: repo-triggered job %q failed after %d attempt(s) and will not retry.", r.Repo.Name, jobName, attempts)
	if err := r.Notifier.Notify(ctx, title, body); err != nil {
		return fmt.Errorf("notify repo-job failure: %w", err)
	}
	return nil
}

// findJobRequestIssue returns the number of the open job-request issue carrying
// dedupKey in its body, if any.
func (r *Runner) findJobRequestIssue(ctx context.Context, dedupKey string) (int, bool, error) {
	issues, err := r.Tracker.ListIssuesByLabel(ctx, RepoTriggerLabel, true)
	if err != nil {
		return 0, false, fmt.Errorf("list %s issues: %w", RepoTriggerLabel, err)
	}
	for _, is := range issues {
		if containsToken(is.Body, dedupKey) {
			return is.Number, true, nil
		}
	}
	return 0, false, nil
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

// --- durable per-trigger state (one JSON file at the loop root) ---

func (r *Runner) repoTriggerStatePath() string {
	return filepath.Join(filepath.Dir(r.IssuesDir), "repo-triggers.json")
}

// readRepoTriggerState returns {jobName: record}. A missing file is an empty
// map. It transparently migrates the pre-#1212 flat form ({jobName: dedupKey})
// by treating each old entry as an already-succeeded run.
func (r *Runner) readRepoTriggerState() (map[string]repoTriggerRecord, error) {
	b, err := os.ReadFile(r.repoTriggerStatePath())
	if err != nil {
		if os.IsNotExist(err) {
			return map[string]repoTriggerRecord{}, nil
		}
		return nil, fmt.Errorf("read repo-trigger state: %w", err)
	}
	m := map[string]repoTriggerRecord{}
	if err := json.Unmarshal(b, &m); err == nil {
		return m, nil
	}
	// Fall back to the old flat {jobName: dedupKey} form.
	flat := map[string]string{}
	if err := json.Unmarshal(b, &flat); err != nil {
		return nil, fmt.Errorf("parse repo-trigger state: %w", err)
	}
	for name, key := range flat {
		m[name] = repoTriggerRecord{DedupKey: key, Attempts: 1, Phase: phaseSucceeded}
	}
	return m, nil
}

func (r *Runner) writeRepoTriggerState(m map[string]repoTriggerRecord) error {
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
