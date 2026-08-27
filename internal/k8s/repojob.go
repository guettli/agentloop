package k8s

import (
	"context"
	"fmt"
)

// RepoJobPhase is the terminal-or-not state of a repo-triggered Job (issue
// #1212), coarse enough for the loop's retry decision.
type RepoJobPhase string

const (
	RepoJobRunning   RepoJobPhase = "running"
	RepoJobSucceeded RepoJobPhase = "succeeded"
	RepoJobFailed    RepoJobPhase = "failed"
	RepoJobGone      RepoJobPhase = "gone" // Job not found (deleted)
)

// DispatchRepoJob creates a Kubernetes Job for a repo-triggered job config
// (issue #1209). Unlike Start (the per-issue agent worker), it dispatches the
// caller-supplied, already policy-clamped pod spec verbatim, pins the namespace
// to the dispatcher's own, and deliberately sets NO TTLSecondsAfterFinished (a
// TTL would delete the finished Job and cause a re-run loop).
//
// attempt distinguishes retry re-dispatches (issue #1212): it is folded into
// the Job name so each attempt gets its own Job identity and a stale failed Job
// never blocks the next try. It is idempotent per attempt: a name collision is
// treated as success. Returns the created Job's name.
func (d *JobDispatcher) DispatchRepoJob(ctx context.Context, name string, attempt int, labels map[string]string, podSpec PodSpec, backoffLimit int32, deadlineSecs int64) (string, error) {
	jobName := SafeJobName("agentloop", d.LoopName, "repojob", name, fmt.Sprintf("a%d", attempt))
	bo := backoffLimit
	job := &Job{
		Metadata: ObjectMeta{Name: jobName, Namespace: d.Namespace, Labels: labels},
		Spec: JobSpec{
			BackoffLimit: &bo,
			Template: PodTemplateSpec{
				Metadata: ObjectMeta{Name: jobName, Labels: labels},
				Spec:     podSpec,
			},
		},
	}
	if deadlineSecs > 0 {
		job.Spec.ActiveDeadlineSeconds = &deadlineSecs
	}
	if err := d.Client.CreateJob(ctx, d.Namespace, job); err != nil {
		if IsConflict(err) {
			return jobName, nil // already dispatched this attempt
		}
		return "", err
	}
	return jobName, nil
}

// RepoJobPhase reports the coarse state of a previously dispatched
// repo-triggered Job by name. A missing Job is RepoJobGone rather than an error
// so the caller can treat it as a terminal failure.
func (d *JobDispatcher) RepoJobPhase(ctx context.Context, jobName string) (RepoJobPhase, error) {
	job, err := d.Client.GetJob(ctx, d.Namespace, jobName)
	if err != nil {
		if IsNotFound(err) {
			return RepoJobGone, nil
		}
		return "", err
	}
	switch {
	case job.Status.Succeeded > 0:
		return RepoJobSucceeded, nil
	case job.Status.Failed > 0:
		return RepoJobFailed, nil
	default:
		return RepoJobRunning, nil
	}
}
