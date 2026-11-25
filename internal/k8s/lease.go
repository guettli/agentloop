package k8s

import (
	"context"
	"fmt"
	"net/http"
	"time"
)

// Lease mirrors coordination.k8s.io/v1 Lease. We only define the fields we
// read; missing fields are preserved by the API server on write.
type Lease struct {
	Metadata ObjectMeta `json:"metadata"`
	Spec     LeaseSpec  `json:"spec"`
}

// ObjectMeta is the trimmed Kubernetes ObjectMeta.
//
// Labels is decoded from list responses so the JobDispatcher's Adopt loop can
// route a worker Job back to its issue via the agentloop.io/issue label. It is
// omitempty so writes that never carry labels stay compact.
type ObjectMeta struct {
	Name            string            `json:"name,omitempty"`
	Namespace       string            `json:"namespace,omitempty"`
	UID             string            `json:"uid,omitempty"`
	ResourceVersion string            `json:"resourceVersion,omitempty"`
	Labels          map[string]string `json:"labels,omitempty"`
	Annotations     map[string]string `json:"annotations,omitempty"`
	OwnerReferences []OwnerReference  `json:"ownerReferences,omitempty"`
	// DeletionTimestamp is set on an object being deleted (a Pod still
	// terminating).
	DeletionTimestamp *time.Time `json:"deletionTimestamp,omitempty"`
}

// OwnerReference follows the upstream metav1.OwnerReference.
type OwnerReference struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Name       string `json:"name"`
	UID        string `json:"uid"`
}

// LeaseSpec follows the upstream v1.LeaseSpec. The daemon reads a Lease only to
// report which Pod currently holds leadership (see internal/webui summary and
// podproxy); it no longer campaigns for one.
type LeaseSpec struct {
	HolderIdentity       string `json:"holderIdentity,omitempty"`
	LeaseDurationSeconds *int32 `json:"leaseDurationSeconds,omitempty"`
	AcquireTime          string `json:"acquireTime,omitempty"`
	RenewTime            string `json:"renewTime,omitempty"`
	LeaseTransitions     int32  `json:"leaseTransitions,omitempty"`
}

// GetLease returns the Lease at namespace/name.
func (c *Client) GetLease(ctx context.Context, namespace, name string) (*Lease, error) {
	if namespace == "" {
		namespace = c.Namespace
	}
	var out Lease
	path := fmt.Sprintf("/apis/coordination.k8s.io/v1/namespaces/%s/leases/%s", namespace, name)
	if err := c.do(ctx, http.MethodGet, path, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}
