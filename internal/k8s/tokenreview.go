package k8s

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/guettli/agentloop/internal/agent"
	"github.com/guettli/agentloop/internal/runstore"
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
	// The run and acpx session the Pod was dispatched for. Annotations, not
	// labels: a session name can exceed a label value's 63 characters.
	workerRunAnnotation     = "agentloop.io/run-ts"
	workerSessionAnnotation = "agentloop.io/session"
	// The forge repo the Pod was dispatched for. GetForgeToken mints only
	// when it still matches the loop's configured repo (#1623), so editing
	// or re-creating a loop never hands a running Pod another repo's token.
	workerRepoAnnotation = "agentloop.io/repo-url"
	podNameExtra         = "authentication.kubernetes.io/pod-name"
	podUIDExtra          = "authentication.kubernetes.io/pod-uid"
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
	// RunTS and Session are empty for a Pod dispatched before the leader
	// recorded them (see runstore.PodCaller).
	RunTS   string
	Session string
	// RepoURL is the repo the Pod was dispatched for; empty for a Pod from
	// an older leader.
	RepoURL string
}

// ReviewWorkerToken verifies a worker's RunStore token with a TokenReview and
// returns the run its Pod was dispatched for. It requires a token
//
//   - for RunStoreAudience,
//   - of a ServiceAccount in the client's namespace,
//   - bound to a Pod that still exists with the same UID and has not finished
//     (a terminating Pod may still save its state),
//   - and that Pod being an agentloop worker with loop and issue labels and
//     run and session annotations.
//
// Workers on Liqo virtual nodes get the same Pod-bound token: Liqo requests it
// from this cluster's API server for the local Pod (verified on p16, #1540).
//
// Every refusal wraps runstore.ErrTokenRejected. An error that does not is an
// apiserver failure with no verdict, which callers answer with "retry".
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
		return WorkerRun{}, noVerdict(ctx, fmt.Errorf("k8s: token review: %w", err))
	}
	st := review.Status
	if !st.Authenticated {
		return WorkerRun{}, runstore.Rejected("k8s: token not authenticated: %s", st.Error)
	}
	if !slices.Contains(st.Audiences, RunStoreAudience) {
		return WorkerRun{}, runstore.Rejected("k8s: token audiences %v do not include %q", st.Audiences, RunStoreAudience)
	}
	ns, ok := serviceAccountNamespace(st.User.Username)
	if !ok || ns != c.Namespace {
		return WorkerRun{}, runstore.Rejected("k8s: token user %q is not a ServiceAccount of namespace %q", st.User.Username, c.Namespace)
	}
	podName := singleExtra(st.User.Extra, podNameExtra)
	podUID := singleExtra(st.User.Extra, podUIDExtra)
	if podName == "" || podUID == "" {
		return WorkerRun{}, runstore.Rejected("k8s: token is not bound to a Pod")
	}
	var pod Pod
	if err := c.Get(ctx, fmt.Sprintf("/api/v1/namespaces/%s/pods/%s", c.Namespace, podName), &pod); err != nil {
		if IsNotFound(err) {
			// The Pod is gone, so its token is dead: a verdict.
			return WorkerRun{}, runstore.Rejected("k8s: get Pod %s of token: %w", podName, err)
		}
		// Anything else (5xx, 429, transport) is no verdict; the caller retries.
		return WorkerRun{}, noVerdict(ctx, fmt.Errorf("k8s: get Pod %s of token: %w", podName, err))
	}
	if pod.Metadata.UID != podUID {
		return WorkerRun{}, runstore.Rejected("k8s: Pod %s has UID %s, token is bound to %s", podName, pod.Metadata.UID, podUID)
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
		return WorkerRun{}, runstore.Rejected("k8s: Pod %s has finished (phase %q)", podName, pod.Status.Phase)
	}
	return workerRunFromMeta(podName, pod.Metadata)
}

// noVerdict passes on an apiserver error that leaves a worker token
// unchecked; callers answer it with "retry" (#1591). A 401 or 403 means the
// daemon's own credential or RBAC is refused, which retrying does not fix, so
// it is logged at ERROR.
func noVerdict(ctx context.Context, err error) error {
	var ae *APIError
	if errors.As(err, &ae) && (ae.Code == http.StatusUnauthorized || ae.Code == http.StatusForbidden) {
		slog.ErrorContext(ctx, "daemon cannot check worker tokens: the apiserver refuses the daemon itself; "+
			"check its system:auth-delegator binding and its get pods permission",
			"component", "k8s", "code", ae.Code, "err", err)
	}
	return err
}

// workerRunFromMeta reads a worker Pod's run from its labels and annotations.
func workerRunFromMeta(podName string, meta ObjectMeta) (WorkerRun, error) {
	labels := meta.Labels
	if labels[workerNameLabel] != workerNameValue || labels[managedByLabel] != managedByValue {
		return WorkerRun{}, runstore.Rejected("k8s: Pod %s is not an agentloop worker", podName)
	}
	loop := labels[workerLoopLabel]
	if loop == "" {
		return WorkerRun{}, runstore.Rejected("k8s: Pod %s has no %s label", podName, workerLoopLabel)
	}
	issue, err := strconv.Atoi(labels[workerIssueLabel])
	if err != nil || issue <= 0 {
		return WorkerRun{}, runstore.Rejected("k8s: Pod %s has no valid %s label: %q", podName, workerIssueLabel, labels[workerIssueLabel])
	}
	run := WorkerRun{Pod: podName, Loop: loop, Issue: issue,
		RunTS: meta.Annotations[workerRunAnnotation], Session: meta.Annotations[workerSessionAnnotation],
		RepoURL: meta.Annotations[workerRepoAnnotation]}
	if run.RunTS == "" && run.Session == "" {
		slog.Warn("worker Pod has no run binding; limiting it to its loop and issue only (dispatched by an older leader)",
			"component", "k8s", "pod", podName)
		return run, nil
	}
	if run.RunTS == "" || run.Session == "" {
		return WorkerRun{}, runstore.Rejected("k8s: Pod %s needs both %s and %s annotations, has run %q session %q",
			podName, workerRunAnnotation, workerSessionAnnotation, run.RunTS, run.Session)
	}
	return run, nil
}

// workerRunAnnotations binds a gRPC worker Pod to its run and session, which
// ReviewWorkerToken reads back so the RunStore can refuse other runs of the
// same issue.
func workerRunAnnotations(spec agent.StartSpec) (map[string]string, error) {
	ref, err := runstore.ParseRunDir(filepath.Dir(spec.PromptPath))
	if err != nil {
		return nil, fmt.Errorf("k8s: run binding: %w", err)
	}
	if spec.Session == "" {
		return nil, errors.New("k8s: run binding: the run has no session")
	}
	// Fail at dispatch, not on the worker's first RPC, if either key is one
	// the RunStore would refuse (an empty or non-plain RunTS).
	for _, ts := range []string{ref.RunTS, runstore.SessionSnapshotRunTS(spec.Session)} {
		if err := (runstore.RunRef{Loop: ref.Loop, Issue: ref.Issue, RunTS: ts}).Validate(); err != nil {
			return nil, fmt.Errorf("k8s: run binding: %w", err)
		}
	}
	return map[string]string{workerRunAnnotation: ref.RunTS, workerSessionAnnotation: spec.Session}, nil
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
