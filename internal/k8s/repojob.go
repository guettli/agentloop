package k8s

import "context"

// DispatchRepoJob creates a Kubernetes Job for a repo-triggered job config
// (issue #1209). Unlike Start (the per-issue agent worker), it:
//
//   - dispatches the caller-supplied, already policy-clamped pod spec verbatim
//     (the clamp — restricted ServiceAccount, no secret mounts — is applied by
//     internal/repotrigger before this call);
//   - pins the namespace to the dispatcher's own (d.Namespace);
//   - deliberately sets NO TTLSecondsAfterFinished: a TTL would delete the
//     finished Job, agentloop would see it missing and recreate it — an
//     unwanted re-run loop. The finished Job sits inert until pruned on change.
//
// It is idempotent: a name collision (the Job already exists from a previous
// tick that dispatched but failed to record state) is treated as success.
// It returns the created Job's name.
func (d *JobDispatcher) DispatchRepoJob(ctx context.Context, name string, labels map[string]string, podSpec PodSpec, backoffLimit int32, deadlineSecs int64) (string, error) {
	jobName := SafeJobName("agentloop", d.LoopName, "repojob", name)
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
			return jobName, nil // already dispatched this tick's request
		}
		return "", err
	}
	return jobName, nil
}
