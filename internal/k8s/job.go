package k8s

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

// JobNameMaxLen is the upstream limit for resource names. Job names crammed
// from <repo>-<issue>-<runID> can exceed this on long repo names, so we
// truncate at construction time.
const JobNameMaxLen = 63

// Job is the trimmed batch/v1 Job representation we need: enough to create,
// observe and clean up. Fields not listed here are preserved by the API server
// when we patch (we never strategically-merge a Job after creation).
type Job struct {
	APIVersion string     `json:"apiVersion,omitempty"`
	Kind       string     `json:"kind,omitempty"`
	Metadata   ObjectMeta `json:"metadata"`
	Spec       JobSpec    `json:"spec"`
	Status     JobStatus  `json:"status,omitempty"`
}

// JobSpec is the (small) subset of batch/v1 JobSpec agentloop sets. The pod
// template is supplied verbatim from the operator-edited ConfigMap so we don't
// have to model SecurityContext, NodeSelector, ImagePullSecrets, etc.
type JobSpec struct {
	BackoffLimit            *int32          `json:"backoffLimit,omitempty"`
	ActiveDeadlineSeconds   *int64          `json:"activeDeadlineSeconds,omitempty"`
	TTLSecondsAfterFinished *int32          `json:"ttlSecondsAfterFinished,omitempty"`
	Template                PodTemplateSpec `json:"template"`
}

// PodTemplateSpec is the metadata + spec wrapper Kubernetes uses inside Job /
// Deployment specs. We pass through whatever PodSpec the operator supplied.
type PodTemplateSpec struct {
	Metadata ObjectMeta `json:"metadata"`
	Spec     PodSpec    `json:"spec"`
}

// JobList is the (small) subset of v1.JobList we decode. The leader's adopt
// pass uses ListJobs to enumerate worker Jobs by label so it can resume
// waiting on still-live workers after a leader rollover.
type JobList struct {
	Items []Job `json:"items"`
}

// PodSpec is intentionally typed as json.RawMessage so the operator can
// configure arbitrary PodSpec fields (volumes, SecurityContext, image,
// resources, ...) via ConfigMap without us having to mirror the full upstream
// type. The downside is we cannot manipulate it programmatically; the upside
// is we never need to change agentloop when Kubernetes adds a new PodSpec
// field.
type PodSpec = map[string]any

// JobStatus is the (small) subset of batch/v1 JobStatus we read after creating
// a Job: enough to know whether it's still running, succeeded or failed.
type JobStatus struct {
	Active     int32          `json:"active,omitempty"`
	Succeeded  int32          `json:"succeeded,omitempty"`
	Failed     int32          `json:"failed,omitempty"`
	Conditions []JobCondition `json:"conditions,omitempty"`
}

// JobCondition is one entry from JobStatus.Conditions. The two upstream Types
// we care about are "Complete" (Succeeded) and "Failed" — either signals the
// Job is done. Reason and Message are populated on Failed conditions
// (e.g. reason="DeadlineExceeded") and let the dispatcher classify an infra
// failure (Pod never ran) vs an agent failure (Pod ran and exited non-zero).
type JobCondition struct {
	Type    string `json:"type"`
	Status  string `json:"status"`
	Reason  string `json:"reason,omitempty"`
	Message string `json:"message,omitempty"`
}

// Done reports whether the Job has finished (succeeded or failed). A Job that
// is still progressing returns false here even if some Pods crashed and are
// being retried — Kubernetes itself owns that retry.
func (s JobStatus) Done() bool {
	for _, c := range s.Conditions {
		if c.Status != "True" {
			continue
		}
		if c.Type == "Complete" || c.Type == "Failed" {
			return true
		}
	}
	return false
}

// Complete reports whether the Job has at least one explicit Complete=True
// condition. A Job that exceeded ActiveDeadlineSeconds or backoffLimit will
// have a Failed condition instead and return false here.
func (s JobStatus) Complete() bool {
	for _, c := range s.Conditions {
		if c.Type == "Complete" && c.Status == "True" {
			return true
		}
	}
	return false
}

// CreateJob POSTs a new Job. The body must already have all the operator-
// supplied fields filled in (use FillJobTemplate to build it from a ConfigMap
// template).
func (c *Client) CreateJob(ctx context.Context, namespace string, job *Job) error {
	if namespace == "" {
		namespace = c.Namespace
	}
	job.APIVersion = "batch/v1"
	job.Kind = "Job"
	job.Metadata.Namespace = namespace
	path := fmt.Sprintf("/apis/batch/v1/namespaces/%s/jobs", namespace)
	return c.do(ctx, http.MethodPost, path, job, job)
}

// GetJob returns the Job at namespace/name.
func (c *Client) GetJob(ctx context.Context, namespace, name string) (*Job, error) {
	if namespace == "" {
		namespace = c.Namespace
	}
	var out Job
	path := fmt.Sprintf("/apis/batch/v1/namespaces/%s/jobs/%s", namespace, name)
	if err := c.do(ctx, http.MethodGet, path, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ListJobs returns every Job in namespace matching labelSelector (an
// API-server-side selector expression such as "agentloop.io/loop=acme").
// An empty selector lists every Job in the namespace. The leader's adopt
// pass calls this once per loop on every tick so a fresh leader Pod can
// rebuild its in-memory state from the live worker Jobs the previous leader
// left behind.
func (c *Client) ListJobs(ctx context.Context, namespace, labelSelector string) ([]Job, error) {
	if namespace == "" {
		namespace = c.Namespace
	}
	path := fmt.Sprintf("/apis/batch/v1/namespaces/%s/jobs", namespace)
	if labelSelector != "" {
		path += "?labelSelector=" + url.QueryEscape(labelSelector)
	}
	var out JobList
	if err := c.do(ctx, http.MethodGet, path, nil, &out); err != nil {
		return nil, err
	}
	return out.Items, nil
}

// DeleteJob removes a Job and its Pods (propagationPolicy=Background). A
// missing Job is not an error so callers can call DeleteJob unconditionally
// after they detect a finished run.
func (c *Client) DeleteJob(ctx context.Context, namespace, name string) error {
	if namespace == "" {
		namespace = c.Namespace
	}
	path := fmt.Sprintf("/apis/batch/v1/namespaces/%s/jobs/%s?propagationPolicy=Background", namespace, name)
	if err := c.do(ctx, http.MethodDelete, path, nil, nil); err != nil {
		if IsNotFound(err) {
			return nil
		}
		return err
	}
	return nil
}

// Pod is the (small) subset of v1.Pod the dispatcher reads to classify a
// finished Job's worker as an infra failure or an agent failure. We only
// need the status — name and reason at the Pod level plus the per-container
// state — so we don't model the full PodSpec here.
type Pod struct {
	Metadata ObjectMeta `json:"metadata"`
	Status   PodStatus  `json:"status,omitempty"`
}

// PodStatus is the (small) subset of v1.PodStatus we read.
type PodStatus struct {
	Phase                 string            `json:"phase,omitempty"`
	Reason                string            `json:"reason,omitempty"`
	Message               string            `json:"message,omitempty"`
	Conditions            []PodCondition    `json:"conditions,omitempty"`
	ContainerStatuses     []ContainerStatus `json:"containerStatuses,omitempty"`
	InitContainerStatuses []ContainerStatus `json:"initContainerStatuses,omitempty"`
}

// PodCondition is one entry from PodStatus.Conditions. The two we care about
// are PodScheduled (status=False, reason=Unschedulable) and Initialized
// (status=False), both signals of a Pod that never reached the agent.
type PodCondition struct {
	Type    string `json:"type"`
	Status  string `json:"status"`
	Reason  string `json:"reason,omitempty"`
	Message string `json:"message,omitempty"`
}

// ContainerStatus is the (small) subset of v1.ContainerStatus we read: the
// state discriminator tells us whether the container ever reached Running or
// Terminated (the agent ran) or is stuck in Waiting (infra failure).
type ContainerStatus struct {
	Name  string         `json:"name,omitempty"`
	State ContainerState `json:"state,omitempty"`
	Ready bool           `json:"ready,omitempty"`
}

// ContainerState mirrors the upstream discriminated union: at most one of
// Waiting/Running/Terminated is set.
type ContainerState struct {
	Waiting    *ContainerStateWaiting    `json:"waiting,omitempty"`
	Running    *ContainerStateRunning    `json:"running,omitempty"`
	Terminated *ContainerStateTerminated `json:"terminated,omitempty"`
}

// ContainerStateWaiting carries the reason a container is stuck before its
// first run — e.g. ImagePullBackOff, ErrImagePull, CreateContainerConfigError.
type ContainerStateWaiting struct {
	Reason  string `json:"reason,omitempty"`
	Message string `json:"message,omitempty"`
}

// ContainerStateRunning is present once the container's main process has
// started. The dispatcher treats this as "the agent ran".
type ContainerStateRunning struct {
	StartedAt string `json:"startedAt,omitempty"`
}

// ContainerStateTerminated is present once the container's main process has
// exited. The dispatcher treats this as "the agent ran" regardless of the
// exit code.
type ContainerStateTerminated struct {
	ExitCode int    `json:"exitCode"`
	Reason   string `json:"reason,omitempty"`
	Message  string `json:"message,omitempty"`
}

// podList is the (small) subset of v1.PodList we decode.
type podList struct {
	Items []Pod `json:"items"`
}

// ListPodsForJob returns the Pods labelled with job-name=<jobName> in the
// namespace. The leader uses this to inspect a finished worker Pod's
// container state and classify the failure mode (infra vs agent).
func (c *Client) ListPodsForJob(ctx context.Context, namespace, jobName string) ([]Pod, error) {
	if namespace == "" {
		namespace = c.Namespace
	}
	path := fmt.Sprintf("/api/v1/namespaces/%s/pods?labelSelector=job-name=%s",
		namespace, jobName)
	var out podList
	if err := c.do(ctx, http.MethodGet, path, nil, &out); err != nil {
		return nil, err
	}
	return out.Items, nil
}

// SafeJobName builds a Kubernetes-conformant name from a prefix and one or
// more parts joined by "-", lowercasing and trimming to JobNameMaxLen. The
// returned name is guaranteed to start with a lowercase letter (we prepend
// the prefix), match DNS-1123, and fit the 63-byte resource-name limit.
func SafeJobName(prefix string, parts ...string) string {
	name := strings.ToLower(prefix)
	for _, p := range parts {
		clean := dns1123(p)
		if clean == "" {
			continue
		}
		name += "-" + clean
	}
	// Truncate but keep the trailing portion of the last part — it usually
	// carries the run ID, which is what distinguishes one Job from the next.
	if len(name) > JobNameMaxLen {
		name = name[:JobNameMaxLen]
		name = strings.TrimRight(name, "-")
	}
	return name
}

// dns1123 lowercases s and replaces any character outside [a-z0-9-] with "-".
// Adjacent dashes are collapsed and leading/trailing dashes are stripped so
// the result is a valid DNS-1123 label.
func dns1123(s string) string {
	var b strings.Builder
	prevDash := true
	for _, r := range strings.ToLower(s) {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			b.WriteRune(r)
			prevDash = false
		default:
			if !prevDash {
				b.WriteByte('-')
				prevDash = true
			}
		}
	}
	return strings.Trim(b.String(), "-")
}

// ErrTemplateMissing is returned by FillJobTemplate when the operator-supplied
// template ConfigMap key does not contain the required structure.
var ErrTemplateMissing = errors.New("k8s: job template missing required field")
