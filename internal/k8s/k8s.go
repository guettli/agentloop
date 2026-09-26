// Package k8s provides the minimum Kubernetes API surface agentloop needs to
// run highly available inside a cluster: in-pod detection, a Lease-based
// leader election (so multiple replicas can run and only one ticks), and a
// batch/v1.Job dispatcher (so each per-issue agent runs in its own worker pod
// instead of inside the leader's process tree).
//
// The in-cluster leader talks to the API server directly over HTTPS — the
// service-account token, a Lease and a Job are simple, stable JSON shapes and
// hand-rolling them keeps the leader image small and the dependency tree
// shallow. The out-of-cluster operator CLI is different: it must load
// arbitrary user kubeconfigs, including EKS/GKE/AKS configs that authenticate
// via an exec credential plugin or OIDC. Reimplementing that auth surface is
// error-prone, so for kubeconfig parsing only we use k8s.io/client-go's
// tools/clientcmd + rest (see NewClientFromKubeconfig) — the resulting
// rest.Transport handles exec-plugin/OIDC credential refresh transparently.
// The heavier client-go tiers (typed clientset, remotecommand, SPDY) are
// deliberately still avoided: our REST calls do not need them.
//
// Detection (InCluster) keys off KUBERNETES_SERVICE_HOST: the kubelet always
// injects it into every Pod's environment. agentloop is Kubernetes-only, so
// the long-running entrypoints (`daemon`, `scheduler`) call RequireInCluster
// to fail fast outside a Pod.
package k8s

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

// serviceAccountPath is the directory the kubelet mounts the in-pod service
// account token and CA certificate into. The paths inside it are documented in
// the Kubernetes API access reference and are stable across cluster vendors.
const serviceAccountPath = "/var/run/secrets/kubernetes.io/serviceaccount"

// httpTimeout bounds individual REST calls. The leader-election loop runs many
// short requests in tight succession, so a long timeout would mask a wedged API
// server for too long.
const httpTimeout = 10 * time.Second

// InCluster reports whether this process is running inside a Kubernetes Pod.
// It checks KUBERNETES_SERVICE_HOST, which the kubelet always populates and
// which is therefore the canonical "are we in a cluster" signal.
func InCluster() bool {
	return os.Getenv("KUBERNETES_SERVICE_HOST") != ""
}

// RequireInCluster returns nil if this process is running inside a Kubernetes
// Pod and a descriptive error otherwise. agentloop is Kubernetes-only, so the
// long-running entrypoints call this up-front to surface a clear "wrong
// environment" message instead of failing later inside the API client.
func RequireInCluster() error {
	if InCluster() {
		return nil
	}
	return errors.New("agentloop must run inside a Kubernetes Pod (KUBERNETES_SERVICE_HOST is unset)")
}

// Client is a tiny REST client for the Kubernetes API server. It is safe for
// concurrent use.
type Client struct {
	// BaseURL is the API server, e.g. "https://kubernetes.default.svc:443".
	BaseURL string
	// Token is the bearer token sent on every request.
	Token string
	// Namespace is the namespace the in-cluster service account is bound to,
	// used as the default for namespaced requests when the caller passes "".
	Namespace string
	// HTTPClient is the underlying HTTP client; tests may replace it.
	HTTPClient *http.Client
}

// NewInClusterClient returns a Client configured from the in-pod service
// account: the token and CA at serviceAccountPath, and the API server address
// from the KUBERNETES_SERVICE_HOST / KUBERNETES_SERVICE_PORT env vars.
func NewInClusterClient() (*Client, error) {
	if !InCluster() {
		return nil, errors.New("k8s: not running in a cluster (KUBERNETES_SERVICE_HOST unset)")
	}
	host := os.Getenv("KUBERNETES_SERVICE_HOST")
	port := os.Getenv("KUBERNETES_SERVICE_PORT")
	if port == "" {
		port = "443"
	}
	token, err := os.ReadFile(serviceAccountPath + "/token")
	if err != nil {
		return nil, fmt.Errorf("k8s: read service account token: %w", err)
	}
	ns, err := os.ReadFile(serviceAccountPath + "/namespace")
	if err != nil {
		return nil, fmt.Errorf("k8s: read service account namespace: %w", err)
	}
	caPEM, err := os.ReadFile(serviceAccountPath + "/ca.crt")
	if err != nil {
		return nil, fmt.Errorf("k8s: read service account CA: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		return nil, errors.New("k8s: service account CA contains no PEM-encoded certificate")
	}
	return &Client{
		BaseURL:   fmt.Sprintf("https://%s:%s", joinHostPort(host), port),
		Token:     strings.TrimSpace(string(token)),
		Namespace: strings.TrimSpace(string(ns)),
		HTTPClient: &http.Client{
			Timeout: httpTimeout,
			Transport: &http.Transport{
				TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
			},
		},
	}, nil
}

// joinHostPort wraps an IPv6 literal in brackets so it composes into a URL.
// Plain hostnames and IPv4 addresses pass through unchanged.
func joinHostPort(host string) string {
	if strings.Contains(host, ":") && !strings.HasPrefix(host, "[") {
		return "[" + host + "]"
	}
	return host
}

// APIError is the structured error returned by the API server. We surface
// Code so callers can branch on 404 / 409 without re-parsing the body.
type APIError struct {
	Code    int    `json:"code"`
	Status  string `json:"status"`
	Message string `json:"message"`
	Reason  string `json:"reason"`
}

func (e *APIError) Error() string {
	return fmt.Sprintf("k8s api %d %s: %s", e.Code, e.Reason, e.Message)
}

// IsNotFound reports whether err is a 404 from the API server.
func IsNotFound(err error) bool {
	var ae *APIError
	if errors.As(err, &ae) {
		return ae.Code == http.StatusNotFound
	}
	return false
}

// IsConflict reports whether err is a 409 — the optimistic-concurrency signal
// the API server returns when a resourceVersion check failed, which the leader
// election loop interprets as "someone else updated the Lease first".
func IsConflict(err error) bool {
	var ae *APIError
	if errors.As(err, &ae) {
		return ae.Code == http.StatusConflict
	}
	return false
}

// Get is a thin wrapper around the package-private do that issues a GET to
// the given absolute REST path and decodes the response into out. Exposed so
// callers in main can probe ConfigMaps without re-implementing the auth and
// TLS plumbing.
func (c *Client) Get(ctx context.Context, path string, out any) error {
	return c.do(ctx, http.MethodGet, path, nil, out)
}

// SecretExists reports whether a Secret named name exists in namespace. It is a
// metadata-only probe: the request asks the API server for a
// PartialObjectMetadata response, so the Secret's data never leaves the API
// server and no secret value reaches the leader. A 404 is reported as "absent"
// (exists=false, err=nil); any other non-2xx surfaces as an error.
//
// The dispatcher uses this to reject a run that still carries a retired
// agentloop-*-secrets Secret (issue #1185) without ever reading secret values.
func (c *Client) SecretExists(ctx context.Context, namespace, name string) (bool, error) {
	if namespace == "" {
		namespace = c.Namespace
	}
	path := fmt.Sprintf("/api/v1/namespaces/%s/secrets/%s", namespace, name)
	// Ask for object metadata only — Kubernetes strips .data from a
	// PartialObjectMetadata response, so the Secret's values never travel here.
	const accept = "application/json;as=PartialObjectMetadata;g=meta.k8s.io;v=v1"
	if err := c.getWithAccept(ctx, path, accept); err != nil {
		if IsNotFound(err) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// selfSubjectAccessReview is the minimal authorization.k8s.io/v1 shape: the
// same object is sent (spec) and echoed back with .status populated.
type selfSubjectAccessReview struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Spec       struct {
		ResourceAttributes resourceAttributes `json:"resourceAttributes"`
	} `json:"spec"`
	Status struct {
		Allowed bool   `json:"allowed"`
		Reason  string `json:"reason,omitempty"`
	} `json:"status"`
}

type resourceAttributes struct {
	Namespace   string `json:"namespace,omitempty"`
	Verb        string `json:"verb"`
	Group       string `json:"group,omitempty"`
	Resource    string `json:"resource"`
	Subresource string `json:"subresource,omitempty"`
}

// CanI asks the API server, via a SelfSubjectAccessReview, whether the identity
// this Client authenticates as may perform verb on group/resource[/subresource]
// in namespace (group "" is the core API group). It is how a startup preflight
// turns a silently-missing permission — which otherwise 403s once per dispatch,
// forever — into one loud line at boot. The bool is meaningful only when err is
// nil.
func (c *Client) CanI(ctx context.Context, namespace, verb, group, resource, subresource string) (bool, error) {
	var review selfSubjectAccessReview
	review.APIVersion = "authorization.k8s.io/v1"
	review.Kind = "SelfSubjectAccessReview"
	review.Spec.ResourceAttributes = resourceAttributes{
		Namespace:   namespace,
		Verb:        verb,
		Group:       group,
		Resource:    resource,
		Subresource: subresource,
	}
	const path = "/apis/authorization.k8s.io/v1/selfsubjectaccessreviews"
	if err := c.do(ctx, http.MethodPost, path, &review, &review); err != nil {
		return false, err
	}
	return review.Status.Allowed, nil
}

// DispatchPermission is one (verb, group, resource[/subresource]) the worker
// dispatcher requires in its namespace.
type DispatchPermission struct {
	Verb, Group, Resource, Subresource string
}

// String renders a permission as "verb resource[/subresource]" (group elided
// when core), for a compact log line.
func (p DispatchPermission) String() string {
	res := p.Resource
	if p.Subresource != "" {
		res += "/" + p.Subresource
	}
	if p.Group != "" {
		res += "." + p.Group
	}
	return p.Verb + " " + res
}

// RequiredDispatchPermissions is the RBAC the JobDispatcher exercises to start a
// worker: create/list/delete worker Jobs, read their Pods + logs, read the job
// template ConfigMap, and the metadata-only Secret existence probe
// (checkNoLegacySecrets). Missing any of these fails a dispatch before a Pod is
// created; the 2026-09 fleet outage was exactly the "get secrets" row.
func RequiredDispatchPermissions() []DispatchPermission {
	return []DispatchPermission{
		{"create", "batch", "jobs", ""}, // Start: create the worker Job
		{"get", "batch", "jobs", ""},    // Classify / deadlineAfterStart: GetJob
		{"list", "batch", "jobs", ""},   // Adopt: list worker Jobs
		{"delete", "batch", "jobs", ""}, // Cleanup: delete a finished Job
		{"watch", "batch", "jobs", ""},  // liveness watch
		{"get", "", "pods", ""},         // ResolveOwnImage: get daemon's own Pod
		{"list", "", "pods", ""},        // ListPodsForJob (label selector)
		{"get", "", "pods", "log"},      // Diagnostics: worker Pod log
		{"get", "", "configmaps", ""},   // job-template ConfigMap probe
		{"get", "", "secrets", ""},      // checkNoLegacySecrets existence probe
	}
	// Deliberately NOT included: events (list) is best-effort diagnostics
	// (collectEvents) and is not granted by the daemon Role, so requiring it
	// would warn on every start for a non-dispatch-gating capability.
}

// PreflightDispatchRBAC returns the subset of RequiredDispatchPermissions the
// Client is NOT allowed in namespace. An empty slice with a nil error means all
// required permissions are granted. A review that could not be evaluated is
// folded into the returned error but does not stop the remaining checks, so one
// pass reports the full picture.
func PreflightDispatchRBAC(ctx context.Context, c *Client, namespace string) ([]DispatchPermission, error) {
	var denied []DispatchPermission
	var errs []error
	for _, p := range RequiredDispatchPermissions() {
		allowed, err := c.CanI(ctx, namespace, p.Verb, p.Group, p.Resource, p.Subresource)
		if err != nil {
			errs = append(errs, fmt.Errorf("review %q: %w", p, err))
			continue
		}
		if !allowed {
			denied = append(denied, p)
		}
	}
	return denied, errors.Join(errs...)
}

// getWithAccept issues a GET with a caller-supplied Accept header, discarding
// the response body — callers that only need existence (SecretExists) do not
// decode it. It mirrors do's auth handling (Bearer only when the in-cluster
// token is set, so a kubeconfig-loaded Client's transport is not double-authed)
// and surfaces non-2xx as *APIError so IsNotFound works.
func (c *Client) getWithAccept(ctx context.Context, path, accept string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.BaseURL+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", accept)
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode >= 400 {
		apiErr := &APIError{Code: resp.StatusCode, Status: resp.Status}
		_ = json.Unmarshal(body, apiErr) // best-effort
		if apiErr.Code == 0 {
			apiErr.Code = resp.StatusCode
		}
		return apiErr
	}
	return nil
}

// getRaw issues a GET and returns the raw response body without JSON decoding.
// The Kubernetes pod-log endpoint returns text/plain, not JSON, so decoding
// through do() would fail. Non-2xx responses are still surfaced as *APIError so
// callers can distinguish 400 ("container is waiting to start") from 404
// ("pod is gone") without reparsing the status code.
func (c *Client) getRaw(ctx context.Context, path string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.BaseURL+path, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "text/plain, */*")
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 {
		apiErr := &APIError{Code: resp.StatusCode, Status: resp.Status}
		_ = json.Unmarshal(body, apiErr) // best-effort; body may be text
		if apiErr.Code == 0 {
			apiErr.Code = resp.StatusCode
		}
		if apiErr.Message == "" {
			apiErr.Message = strings.TrimSpace(string(body))
		}
		return nil, apiErr
	}
	return body, nil
}

// do issues a single REST call. body and out may be nil. Non-2xx responses are
// decoded into an APIError so callers can switch on the HTTP code.
func (c *Client) do(ctx context.Context, method, path string, body, out any) error {
	var reqBody io.Reader
	if body != nil {
		buf, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("k8s: marshal request body: %w", err)
		}
		reqBody = bytes.NewReader(buf)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, reqBody)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	// Token is empty on a kubeconfig-loaded Client (the rest.Transport handles
	// auth on the way out, including exec-plugin/OIDC refresh). Adding a Bearer
	// header here on top of the transport's would race the two auth mechanisms
	// against each other, so skip it when the in-cluster bearer token is unset.
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	if reqBody != nil {
		// Distinguish strategic-merge patches (used by Lease renewal) from
		// regular JSON bodies: a "PATCH" with content-type application/json is
		// rejected by the API server.
		if method == http.MethodPatch {
			req.Header.Set("Content-Type", "application/merge-patch+json")
		} else {
			req.Header.Set("Content-Type", "application/json")
		}
	}
	resp, err := c.HTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode >= 400 {
		apiErr := &APIError{Code: resp.StatusCode, Status: resp.Status}
		_ = json.Unmarshal(respBody, apiErr) // best-effort; fall back to defaults
		if apiErr.Code == 0 {
			apiErr.Code = resp.StatusCode
		}
		return apiErr
	}
	if out != nil && len(respBody) > 0 {
		if err := json.Unmarshal(respBody, out); err != nil {
			return fmt.Errorf("k8s: decode %s %s: %w", method, path, err)
		}
	}
	return nil
}
