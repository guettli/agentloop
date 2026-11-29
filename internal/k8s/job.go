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

// CreateJob POSTs a new Job. The body must already have all the operator-
// supplied fields filled in (use loadJobTemplate to build it from a ConfigMap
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
	PodIP                 string            `json:"podIP,omitempty"`
	Reason                string            `json:"reason,omitempty"`
	Message               string            `json:"message,omitempty"`
	Conditions            []PodCondition    `json:"conditions,omitempty"`
	InitContainerStatuses []ContainerStatus `json:"initContainerStatuses,omitempty"`
	ContainerStatuses     []ContainerStatus `json:"containerStatuses,omitempty"`
}

// PodCondition is one entry from PodStatus.Conditions. The one we care about
// is PodScheduled (status=False, reason=Unschedulable), which signals a Pod
// that never reached the agent.
type PodCondition struct {
	Type    string `json:"type"`
	Status  string `json:"status"`
	Reason  string `json:"reason,omitempty"`
	Message string `json:"message,omitempty"`
	// LastTransitionTime is when the condition last flipped, RFC3339. Live
	// uses it to tell "the scheduler has not got to this Pod yet" from "this
	// Pod has been unplaceable for minutes" (issue #1086).
	LastTransitionTime string `json:"lastTransitionTime,omitempty"`
}

// ContainerStatus is the (small) subset of v1.ContainerStatus we read: the
// state discriminator tells us whether the container ever reached Running or
// Terminated (the agent ran) or is stuck in Waiting (infra failure).
type ContainerStatus struct {
	Name  string         `json:"name,omitempty"`
	State ContainerState `json:"state,omitempty"`
	// LastState is the previous run's state; a crash-looping container's
	// termination message is there.
	LastState ContainerState `json:"lastState,omitempty"`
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

// GetPodLog fetches the tail of the container log for pod/container in
// namespace. When container is empty the API server picks the pod's only
// container (and 400s if there are several); the dispatcher always passes the
// worker container's name to keep this deterministic.
//
// We deliberately capture the TAIL, not the head: a worker's failure is always
// at the end of its log (the crash line, the "exec: not found", the panic). The
// obvious knob, limitBytes, truncates from the HEAD — so on a devcontainer
// worker the multi-thousand-line envbuilder build fills the byte budget and the
// real error at the end is evicted (issue: the failure was invisible in the UI
// even though a worker-pod.log was captured). tailLines anchors to the end
// instead; tailBytes then bounds memory by keeping only the last N bytes of
// whatever those lines contain.
//
//   - tailLines, when > 0, becomes tailLines on the query so the API server
//     streams only the last N lines rather than the whole (possibly multi-MB)
//     log.
//   - tailBytes, when > 0, trims the returned body client-side to its last N
//     bytes, guaranteeing the final lines survive regardless of line length.
//
// The endpoint returns text/plain, not JSON. Non-2xx responses are surfaced as
// *APIError so callers can distinguish 400 ("container is waiting to start")
// and 404 ("Pod / container gone") without reparsing the body.
func (c *Client) GetPodLog(ctx context.Context, namespace, podName, container string, tailLines, tailBytes int64) ([]byte, error) {
	if namespace == "" {
		namespace = c.Namespace
	}
	q := url.Values{}
	if container != "" {
		q.Set("container", container)
	}
	if tailLines > 0 {
		q.Set("tailLines", fmt.Sprintf("%d", tailLines))
	}
	path := fmt.Sprintf("/api/v1/namespaces/%s/pods/%s/log", namespace, podName)
	if len(q) > 0 {
		path += "?" + q.Encode()
	}
	body, err := c.getRaw(ctx, path)
	if err != nil {
		return nil, err
	}
	return lastBytes(body, tailBytes), nil
}

// lastBytes returns the final max bytes of b (the whole slice when max <= 0 or
// b is already within budget). Trimming keeps the tail because that is where a
// crashing worker's error lives; the caller marks the result truncated.
func lastBytes(b []byte, max int64) []byte {
	if max <= 0 || int64(len(b)) <= max {
		return b
	}
	return b[int64(len(b))-max:]
}

// Event is the (small) subset of v1.Event the loop reads to surface Pod/Job
// failure diagnostics. Reason names the kubelet/scheduler condition (Failed,
// FailedScheduling, BackOff, ...); Message is the free-text explanation.
type Event struct {
	Type           string `json:"type,omitempty"`
	Reason         string `json:"reason,omitempty"`
	Message        string `json:"message,omitempty"`
	LastTimestamp  string `json:"lastTimestamp,omitempty"`
	FirstTimestamp string `json:"firstTimestamp,omitempty"`
	Count          int32  `json:"count,omitempty"`
}

// eventList is the small subset of v1.EventList we decode.
type eventList struct {
	Items []Event `json:"items"`
}

// ListEventsFor returns the Events involving involvedName of kind involvedKind
// (Pod or Job) in namespace. The dispatcher uses it to surface FailedScheduling,
// FailedMount and ImagePullBackOff details that never made it into the Pod
// status — Events are the only place a Pod-level "why is this stuck" reason
// can be recovered when the container never wrote a log line.
func (c *Client) ListEventsFor(ctx context.Context, namespace, involvedName, involvedKind string) ([]Event, error) {
	if namespace == "" {
		namespace = c.Namespace
	}
	selector := fmt.Sprintf("involvedObject.name=%s,involvedObject.kind=%s", involvedName, involvedKind)
	path := fmt.Sprintf("/api/v1/namespaces/%s/events?fieldSelector=%s",
		namespace, url.QueryEscape(selector))
	var out eventList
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
	// Truncate by keeping the leading bytes (name[:JobNameMaxLen]); the
	// trailing portion — usually the run ID that distinguishes one Job from
	// the next — is what falls off when the joined name overflows the
	// 63-byte limit.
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

// ErrTemplateMissing is returned by loadJobTemplate when the operator-supplied
// template ConfigMap key does not contain the required structure.
var ErrTemplateMissing = errors.New("k8s: job template missing required field")
