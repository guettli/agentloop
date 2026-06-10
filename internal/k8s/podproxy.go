package k8s

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
)

// ErrNoLeader is returned by FindLeaderPod when no candidate Pod could be
// resolved — neither the coordination Lease nor the app=agentloop fallback
// selector turned up a Pod the operator's `cluster-status` CLI could query.
var ErrNoLeader = errors.New("k8s: could not resolve the agentloop leader Pod")

// LeaderRef points at one specific Pod and is what FindLeaderPod returns. The
// fields are kept independent of the Lease shape so a future fallback (e.g.
// /api/v1/services Endpoints lookup) can populate the struct the same way.
type LeaderRef struct {
	// Namespace is the namespace the Pod lives in.
	Namespace string
	// Pod is the Pod name. The cluster-status command builds the pod-proxy
	// URL from it.
	Pod string
	// Source names which lookup populated this ref ("lease" or "selector"),
	// for the CLI's "via Lease / via label selector" status line.
	Source string
}

// FindLeaderPod resolves the agentloop leader's Pod in namespace. The primary
// signal is the coordination Lease at leaseName: the Lease's
// spec.holderIdentity is the leader Pod's name (the recommended manifest
// wires this via the Downward API → POD_NAME → identity). When the Lease is
// absent or holds nothing live, the function falls back to selector — the
// single-replica daemon deployment doesn't run leader election and has no
// Lease, so the app=agentloop selector still resolves it.
//
// The selector default ("app=agentloop") matches the recommended manifest in
// contrib/k8s/agentloop.yaml. Callers can override for non-standard
// deployments.
func (c *Client) FindLeaderPod(ctx context.Context, namespace, leaseName, selector string) (LeaderRef, error) {
	if namespace == "" {
		namespace = c.Namespace
	}
	if selector == "" {
		selector = "app=agentloop"
	}

	// Try the Lease first: it is the only signal that is correct when more
	// than one Pod matches the selector (HA mode with leader + standby).
	if leaseName != "" {
		lease, err := c.GetLease(ctx, namespace, leaseName)
		if err != nil && !IsNotFound(err) {
			return LeaderRef{}, fmt.Errorf("k8s: read lease %s/%s: %w", namespace, leaseName, err)
		}
		if lease != nil && lease.Spec.HolderIdentity != "" {
			return LeaderRef{
				Namespace: namespace,
				Pod:       lease.Spec.HolderIdentity,
				Source:    "lease",
			}, nil
		}
	}

	pods, err := c.ListPodsBySelector(ctx, namespace, selector)
	if err != nil {
		return LeaderRef{}, fmt.Errorf("k8s: list pods %q: %w", selector, err)
	}
	running := make([]Pod, 0, len(pods))
	for _, p := range pods {
		if strings.EqualFold(p.Status.Phase, "Running") {
			running = append(running, p)
		}
	}
	// Prefer Running Pods; deterministic by name so two calls return the
	// same target even when several replicas match the selector.
	if len(running) > 0 {
		sort.Slice(running, func(i, j int) bool { return running[i].Metadata.Name < running[j].Metadata.Name })
		return LeaderRef{Namespace: namespace, Pod: running[0].Metadata.Name, Source: "selector"}, nil
	}
	if len(pods) > 0 {
		sort.Slice(pods, func(i, j int) bool { return pods[i].Metadata.Name < pods[j].Metadata.Name })
		return LeaderRef{Namespace: namespace, Pod: pods[0].Metadata.Name, Source: "selector"}, nil
	}
	return LeaderRef{}, fmt.Errorf("%w (lease %q empty, selector %q matched no pods in namespace %q)",
		ErrNoLeader, leaseName, selector, namespace)
}

// ListPodsBySelector returns every Pod in namespace matching labelSelector.
// It is the read-side counterpart to ListPodsForJob and exists so the
// out-of-cluster operator CLI can fall back to label selection when no
// coordination Lease is present (single-replica daemon mode).
func (c *Client) ListPodsBySelector(ctx context.Context, namespace, labelSelector string) ([]Pod, error) {
	if namespace == "" {
		namespace = c.Namespace
	}
	path := fmt.Sprintf("/api/v1/namespaces/%s/pods", namespace)
	if labelSelector != "" {
		path += "?labelSelector=" + url.QueryEscape(labelSelector)
	}
	var out podList
	if err := c.do(ctx, http.MethodGet, path, nil, &out); err != nil {
		return nil, err
	}
	return out.Items, nil
}

// PodProxyGet issues an HTTPS GET to ref.Pod's :port via the API server's
// pod-proxy subresource, decoding the JSON response into out. The proxy is
// the cheap part of #268's "no SPDY / no client-go remotecommand" design:
// the request looks like any other Kubernetes REST call to our hand-rolled
// do() and reuses the same transport, so no extra dependency is needed.
//
// path is the in-Pod URL path (e.g. "/api/v1/summary"); a leading "/" is
// optional. Setting out to nil is allowed — the response body is then
// discarded.
func (c *Client) PodProxyGet(ctx context.Context, ref LeaderRef, port int, path string, out any) error {
	if ref.Pod == "" {
		return errors.New("k8s: PodProxyGet: leader pod is empty")
	}
	ns := ref.Namespace
	if ns == "" {
		ns = c.Namespace
	}
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	proxy := fmt.Sprintf("/api/v1/namespaces/%s/pods/%s:%d/proxy%s",
		ns, ref.Pod, port, path)
	return c.do(ctx, http.MethodGet, proxy, nil, out)
}
