package k8s

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
)

// RunStoreAudience is the audience of the projected ServiceAccount token a
// worker Pod presents to the leader's RunStore (issue #1540 step 1). A token
// for this audience is useless against the Kubernetes API, and the API
// server's own tokens are useless against the RunStore.
const RunStoreAudience = "agentloop-runstore"

// Worker Pod labels the RunStore reads to map a token to its run. A worker
// cannot change them: it has no ServiceAccount token for the API (#1541).
const (
	workerNameLabel  = "app.kubernetes.io/name"
	workerNameValue  = "agentloop-worker"
	managedByLabel   = "app.kubernetes.io/managed-by"
	managedByValue   = "agentloop"
	workerLoopLabel  = "agentloop.io/loop"
	workerIssueLabel = "agentloop.io/issue"
	podNameExtra     = "authentication.kubernetes.io/pod-name"
	podUIDExtra      = "authentication.kubernetes.io/pod-uid"
)

// tokenReview is the minimal authentication.k8s.io/v1 TokenReview shape.
type tokenReview struct {
	APIVersion string            `json:"apiVersion"`
	Kind       string            `json:"kind"`
	Spec       tokenReviewSpec   `json:"spec"`
	Status     tokenReviewStatus `json:"status,omitempty"`
}

type tokenReviewSpec struct {
	Token     string   `json:"token"`
	Audiences []string `json:"audiences,omitempty"`
}

type tokenReviewStatus struct {
	Authenticated bool     `json:"authenticated"`
	Audiences     []string `json:"audiences,omitempty"`
	Error         string   `json:"error,omitempty"`
	User          struct {
		Username string              `json:"username"`
		Extra    map[string][]string `json:"extra,omitempty"`
	} `json:"user"`
}

// WorkerRun is the run a worker Pod's RunStore token belongs to.
type WorkerRun struct {
	Pod   string
	Loop  string
	Issue int
}

// ReviewWorkerToken verifies a worker's RunStore token with a TokenReview and
// returns the run its Pod was dispatched for. It requires a token
//
//   - for RunStoreAudience,
//   - of a ServiceAccount in the client's namespace,
//   - bound to a Pod that still exists with the same UID and has not finished
//     (a terminating Pod may still save its state),
//   - and that Pod being an agentloop worker with loop and issue labels.
//
// Workers on Liqo virtual nodes get the same Pod-bound token: Liqo requests it
// from this cluster's API server for the local Pod (verified on p16, #1540).
//
// The daemon needs "create tokenreviews" (the system:auth-delegator
// ClusterRole) and "get pods" in its namespace.
func (c *Client) ReviewWorkerToken(ctx context.Context, token string) (WorkerRun, error) {
	review := tokenReview{
		APIVersion: "authentication.k8s.io/v1",
		Kind:       "TokenReview",
		Spec:       tokenReviewSpec{Token: token, Audiences: []string{RunStoreAudience}},
	}
	if err := c.do(ctx, http.MethodPost, "/apis/authentication.k8s.io/v1/tokenreviews", &review, &review); err != nil {
		return WorkerRun{}, fmt.Errorf("k8s: token review: %w", err)
	}
	st := review.Status
	if !st.Authenticated {
		return WorkerRun{}, fmt.Errorf("k8s: token not authenticated: %s", st.Error)
	}
	if !slices.Contains(st.Audiences, RunStoreAudience) {
		return WorkerRun{}, fmt.Errorf("k8s: token audiences %v do not include %q", st.Audiences, RunStoreAudience)
	}
	ns, ok := serviceAccountNamespace(st.User.Username)
	if !ok || ns != c.Namespace {
		return WorkerRun{}, fmt.Errorf("k8s: token user %q is not a ServiceAccount of namespace %q", st.User.Username, c.Namespace)
	}
	podName := singleExtra(st.User.Extra, podNameExtra)
	podUID := singleExtra(st.User.Extra, podUIDExtra)
	if podName == "" || podUID == "" {
		return WorkerRun{}, errors.New("k8s: token is not bound to a Pod")
	}
	var pod Pod
	if err := c.Get(ctx, fmt.Sprintf("/api/v1/namespaces/%s/pods/%s", c.Namespace, podName), &pod); err != nil {
		return WorkerRun{}, fmt.Errorf("k8s: get Pod %s of token: %w", podName, err)
	}
	if pod.Metadata.UID != podUID {
		return WorkerRun{}, fmt.Errorf("k8s: Pod %s has UID %s, token is bound to %s", podName, pod.Metadata.UID, podUID)
	}
	// A finished Pod still exists until its Job is garbage-collected, and its
	// token stays valid until then. Nothing legitimate calls the RunStore after
	// the agent exits, and a leaked token must not rewrite the run's output or
	// snapshot once the leader has read it.
	//
	// A terminating Pod (DeletionTimestamp set, still running) is accepted on
	// purpose: after SIGTERM the worker still saves its session snapshot,
	// output and refreshed credential within the termination grace period
	// (#1200, workerTerminationGraceSecs). Refusing those saves would lose the
	// session and could lose a rotated refresh token (#1419).
	if pod.Status.Phase == "Succeeded" || pod.Status.Phase == "Failed" {
		return WorkerRun{}, fmt.Errorf("k8s: Pod %s has finished (phase %q)", podName, pod.Status.Phase)
	}
	return workerRunFromLabels(podName, pod.Metadata.Labels)
}

// workerRunFromLabels reads a worker Pod's run from its labels.
func workerRunFromLabels(podName string, labels map[string]string) (WorkerRun, error) {
	if labels[workerNameLabel] != workerNameValue || labels[managedByLabel] != managedByValue {
		return WorkerRun{}, fmt.Errorf("k8s: Pod %s is not an agentloop worker", podName)
	}
	loop := labels[workerLoopLabel]
	if loop == "" {
		return WorkerRun{}, fmt.Errorf("k8s: Pod %s has no %s label", podName, workerLoopLabel)
	}
	issue, err := strconv.Atoi(labels[workerIssueLabel])
	if err != nil || issue <= 0 {
		return WorkerRun{}, fmt.Errorf("k8s: Pod %s has no valid %s label: %q", podName, workerIssueLabel, labels[workerIssueLabel])
	}
	return WorkerRun{Pod: podName, Loop: loop, Issue: issue}, nil
}

// serviceAccountNamespace parses "system:serviceaccount:<ns>:<name>".
func serviceAccountNamespace(username string) (string, bool) {
	rest, ok := strings.CutPrefix(username, "system:serviceaccount:")
	if !ok {
		return "", false
	}
	ns, name, ok := strings.Cut(rest, ":")
	if !ok || ns == "" || name == "" {
		return "", false
	}
	return ns, true
}

// singleExtra returns the one value of a TokenReview extra key, or "".
func singleExtra(extra map[string][]string, key string) string {
	v := extra[key]
	if len(v) != 1 {
		return ""
	}
	return v[0]
}
