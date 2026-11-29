package k8s

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"sync"
)

// SandboxTemplate API (kubernetes-sigs/agent-sandbox extensions).
const (
	sandboxTemplateAPIVersion = "extensions.agents.x-k8s.io/v1beta1"
	sandboxTemplateKind       = "SandboxTemplate"
	sandboxTemplatesPath      = "/apis/extensions.agents.x-k8s.io/v1beta1/namespaces/%s/sandboxtemplates"
)

// WorkspaceTemplateName is the SandboxTemplate a loop's IDE workspaces are
// claimed from. One per loop; the same name every time.
func WorkspaceTemplateName(loopName string) string {
	return SafeJobName("agentloop-workspace", loopName)
}

// sandboxTemplate is the subset of the SandboxTemplate object agentloop
// writes. PodSpec stays a map, as everywhere in this package, so the
// operator's template passes through without being re-modelled.
type sandboxTemplate struct {
	APIVersion string              `json:"apiVersion"`
	Kind       string              `json:"kind"`
	Metadata   ObjectMeta          `json:"metadata"`
	Spec       sandboxTemplateSpec `json:"spec"`
}

type sandboxTemplateSpec struct {
	PodTemplate             sandboxPodTemplate `json:"podTemplate"`
	NetworkPolicyManagement string             `json:"networkPolicyManagement"`
	// EnvVarsInjectionPolicy "Overrides" lets a SandboxClaim set env vars,
	// also in init containers with envFrom (which "Allowed" rejects): the
	// workspace's branch reaches clone-repo that way. Only agentloop creates
	// claims for these templates.
	EnvVarsInjectionPolicy string `json:"envVarsInjectionPolicy"`
	// FailedPodPolicy "Recreate" replaces a failed or evicted workspace Pod;
	// its checkout and home survive on the PVCs (#1551).
	FailedPodPolicy string `json:"failedPodPolicy,omitempty"`
	// VolumeClaimTemplates give each workspace Sandbox its own PVCs, owned by
	// the Sandbox: they survive a new Pod (suspend, eviction) and go with
	// the workspace (#1551). The template's volumeClaimTemplatesPolicy stays
	// at its default Disallowed: it only governs templates a SandboxClaim
	// adds, not the template's own (verified on agent-sandbox v1.0.8).
	VolumeClaimTemplates []pvcTemplate `json:"volumeClaimTemplates,omitempty"`
}

type pvcTemplate struct {
	Metadata pvcTemplateMeta `json:"metadata"`
	Spec     map[string]any  `json:"spec"`
}

type pvcTemplateMeta struct {
	Name string `json:"name"`
}

// WorkspaceStorage is where workspaces keep their /data volume across Pods
// (#1551): the checkout and, as the worker template sets HOME=/data/home,
// the home with the sshd host key, shell history and ~/.ssh. The zero value
// persists it on the cluster's default StorageClass with the default size.
type WorkspaceStorage struct {
	// Disabled keeps /data on emptyDir, as before #1551.
	Disabled bool
	// Class is the StorageClass of the PVC; empty means the cluster default.
	Class string
	// DataSize is the PVC size; empty means defaultWorkspaceDataSize.
	DataSize string
}

const defaultWorkspaceDataSize = "10Gi"

// quantityRe accepts Kubernetes resource quantities such as 10Gi, 500M or
// 1e9, so a typo fails at start rather than on every template write.
var quantityRe = regexp.MustCompile(`^[0-9]+(\.[0-9]+)?([eE][0-9]+|Ki|Mi|Gi|Ti|Pi|Ei|k|M|G|T|P|E)?$`)

// Validate reports a malformed size.
func (st WorkspaceStorage) Validate() error {
	if st.DataSize != "" && !quantityRe.MatchString(st.DataSize) {
		return fmt.Errorf("--workspace-data-size %q is not a Kubernetes quantity (e.g. 10Gi)", st.DataSize)
	}
	return nil
}

// apply sets failedPodPolicy Recreate and turns the template's emptyDir
// volume data into a PVC of the workspace's Sandbox: agent-sandbox adds a
// volume of the same name backed by the claim, so every mount (clone-repo's
// included) stays as it is. A template without an emptyDir named data is
// left alone. bin, cache and home stay emptyDir.
func (st WorkspaceStorage) apply(t *sandboxTemplate) {
	t.Spec.FailedPodPolicy = "Recreate"
	if st.Disabled {
		return
	}
	size := st.DataSize
	if size == "" {
		size = defaultWorkspaceDataSize
	}
	volumes, _ := t.Spec.PodTemplate.Spec["volumes"].([]any)
	for i, raw := range volumes {
		v, _ := raw.(map[string]any)
		if v["name"] != "data" {
			continue
		}
		if _, ok := v["emptyDir"]; !ok {
			return
		}
		kept := append(append([]any{}, volumes[:i]...), volumes[i+1:]...)
		t.Spec.PodTemplate.Spec["volumes"] = kept
		spec := map[string]any{
			"accessModes": []any{"ReadWriteOnce"},
			"resources":   map[string]any{"requests": map[string]any{"storage": size}},
		}
		if st.Class != "" {
			spec["storageClassName"] = st.Class
		}
		t.Spec.VolumeClaimTemplates = append(t.Spec.VolumeClaimTemplates, pvcTemplate{Metadata: pvcTemplateMeta{Name: "data"}, Spec: spec})
		return
	}
}

type sandboxPodTemplate struct {
	Metadata sandboxPodMetadata `json:"metadata"`
	Spec     PodSpec            `json:"spec"`
}

type sandboxPodMetadata struct {
	Labels map[string]string `json:"labels"`
}

// workspaceLabels mark agentloop's workspace templates and their Pods, the
// counterpart of the agentloop-worker labels on worker Jobs.
func workspaceLabels(loopName string) map[string]string {
	return map[string]string{
		"app.kubernetes.io/name":       "agentloop-workspace",
		"app.kubernetes.io/managed-by": "agentloop",
		"agentloop.io/loop":            loopName,
	}
}

// buildWorkspaceTemplate returns the loop's SandboxTemplate: the workspace
// PodSpec built from the dispatcher's podEnv, i.e. from the same template,
// images, Secrets and devcontainer setting as its worker Jobs — including the
// prebuilt devcontainer image, once there is one.
//
// networkPolicyManagement is Unmanaged on purpose. A Managed policy would be
// created on the cluster the Sandbox object lives in, while Liqo runs the Pod
// on a virtual node's cluster, where that policy is not enforced; network
// policy for workspaces comes with the SSH gateway (#1516, phase B).
func (d *JobDispatcher) buildWorkspaceTemplate(ctx context.Context) (*sandboxTemplate, error) {
	env := d.podEnv()
	if env.PrebuiltImage == "" && env.Devcontainer {
		// The template is written before the tick's UseDevcontainer; take the
		// image the loop's workers last ran (#1516 A3).
		env.PrebuiltImage = d.Prebuilds.Latest(d.LoopName)
	}
	podSpec, err := buildWorkspacePodSpec(ctx, env)
	if err != nil {
		return nil, err
	}
	labels := workspaceLabels(d.LoopName)
	return &sandboxTemplate{
		APIVersion: sandboxTemplateAPIVersion,
		Kind:       sandboxTemplateKind,
		Metadata:   ObjectMeta{Name: WorkspaceTemplateName(d.LoopName), Namespace: d.Namespace, Labels: labels},
		Spec: sandboxTemplateSpec{
			PodTemplate:             sandboxPodTemplate{Metadata: sandboxPodMetadata{Labels: labels}, Spec: podSpec},
			NetworkPolicyManagement: "Unmanaged",
			EnvVarsInjectionPolicy:  "Overrides",
		},
	}, nil
}

// WorkspaceTemplates keeps every loop's SandboxTemplate in step with its
// worker environment. Dispatchers are rebuilt every tick, so it outlives them
// and remembers what it last wrote: an unchanged template costs no API call.
// The memory is only an optimisation; after a restart each template is
// written once more.
type WorkspaceTemplates struct {
	storage WorkspaceStorage
	// owner is the daemon's Deployment. It owns every template, so the
	// templates (and through them the pools) are garbage-collected with
	// agentloop, and konmon sees them as managed (#1553).
	owner OwnerReference

	mu      sync.Mutex
	applied map[string][sha256.Size]byte
	uids    map[string]string // UID of each template written since start
	// pools maps each warm pool written since start to the template UID it
	// was written with, so a re-created template gets its pool back.
	pools map[string]string
}

// NewWorkspaceTemplates returns an empty WorkspaceTemplates whose templates
// keep workspace state as storage says and are owned by owner, the daemon's
// Deployment (see ResolveWorkspaceOwner).
func NewWorkspaceTemplates(storage WorkspaceStorage, owner OwnerReference) *WorkspaceTemplates {
	return &WorkspaceTemplates{storage: storage, owner: owner, applied: map[string][sha256.Size]byte{}, uids: map[string]string{}, pools: map[string]string{}}
}

// ResolveWorkspaceOwner returns an owner reference to the Deployment name in
// namespace, the daemon's own. The templates live in the same namespace, as
// an owner reference requires: one to an object in another namespace would
// make the garbage collector delete the template.
// Not a controller reference: the Deployment controller does not manage
// templates. blockOwnerDeletion stays unset, so it needs no extra RBAC.
func ResolveWorkspaceOwner(ctx context.Context, client *Client, namespace, name string) (OwnerReference, error) {
	if name == "" {
		return OwnerReference{}, fmt.Errorf("k8s: workspace templates need the name of the daemon's Deployment as their owner")
	}
	var d struct{ Metadata ObjectMeta }
	path := fmt.Sprintf("/apis/apps/v1/namespaces/%s/deployments/%s", namespace, name)
	if err := client.Get(ctx, path, &d); err != nil {
		return OwnerReference{}, fmt.Errorf("k8s: get Deployment %s/%s, the owner of the workspace templates (needs get on deployments): %w", namespace, name, err)
	}
	if d.Metadata.UID == "" {
		return OwnerReference{}, fmt.Errorf("k8s: Deployment %s/%s: response has no metadata.uid", namespace, name)
	}
	return OwnerReference{APIVersion: "apps/v1", Kind: "Deployment", Name: name, UID: d.Metadata.UID}, nil
}

// Ensure creates or updates d's loop's SandboxTemplate so it matches the
// workspace PodSpec built from d, and the SandboxWarmPool its workspaces are
// claimed from. It needs the dispatcher fully configured
// (GRPC included).
func (w *WorkspaceTemplates) Ensure(ctx context.Context, d *JobDispatcher) error {
	want, err := d.buildWorkspaceTemplate(ctx)
	if err != nil {
		return fmt.Errorf("k8s: build workspace template for loop %s: %w", d.LoopName, err)
	}
	w.storage.apply(want)
	want.Metadata.OwnerReferences = []OwnerReference{w.owner}
	body, err := json.Marshal(want)
	if err != nil {
		return fmt.Errorf("k8s: encode workspace template for loop %s: %w", d.LoopName, err)
	}
	sum := sha256.Sum256(body)
	key := want.Metadata.Namespace + "/" + want.Metadata.Name

	w.mu.Lock()
	unchanged := w.applied[key] == sum
	w.mu.Unlock()

	if !unchanged {
		uid, err := applySandboxTemplate(ctx, d.Client, want)
		if err != nil {
			return err
		}
		w.mu.Lock()
		w.applied[key] = sum
		w.uids[key] = uid
		w.mu.Unlock()
	}
	// The pool workspaces are claimed from (#1516 B1), written once per
	// daemon start and remembered on its own: its spec does not depend on the
	// template's, and a pool that cannot be written (RBAC not yet granted)
	// must not make every tick rewrite the template too.
	//
	// The pool is owned by its template, and the template by the daemon's
	// Deployment, so konmon sees both as managed and Kubernetes deletes them
	// with agentloop. The template is always written
	// before the pool after a start, so its UID is known here. When the
	// template was re-created (new UID), garbage collection took the old
	// pool, so the pool is written again.
	//
	// Known gap (older than the owner reference): a template deleted while
	// its spec is unchanged is not noticed until its spec changes or the
	// daemon restarts; until then neither it nor its pool exists.
	w.mu.Lock()
	uid := w.uids[key]
	poolUID := w.pools[key]
	w.mu.Unlock()
	if uid == "" {
		return fmt.Errorf("k8s: SandboxTemplate %s: UID unknown, cannot own the warm pool", key)
	}
	if poolUID == uid {
		return nil
	}
	if err := applyWarmPool(ctx, d.Client, buildWorkspacePool(d.Namespace, d.LoopName, uid)); err != nil {
		return err
	}
	w.mu.Lock()
	w.pools[key] = uid
	w.mu.Unlock()
	return nil
}

// applySandboxTemplate creates want, or updates the existing object to it, and
// returns the stored object's UID.
// agentloop owns the spec, its labels and its owner reference; everything else
// on the stored object — annotations, finalizers, other owners, labels others
// added, status — is kept, so another controller adding a finalizer or
// annotation is not undone.
// The PUT carries the stored resourceVersion, so a concurrent writer makes it
// fail (and the next tick retry) rather than be overwritten silently.
func applySandboxTemplate(ctx context.Context, client *Client, want *sandboxTemplate) (string, error) {
	collection := fmt.Sprintf(sandboxTemplatesPath, want.Metadata.Namespace)
	path := collection + "/" + want.Metadata.Name

	var existing map[string]any
	err := client.do(ctx, http.MethodGet, path, nil, &existing)
	if IsNotFound(err) {
		var created struct{ Metadata ObjectMeta }
		if err := client.do(ctx, http.MethodPost, collection, want, &created); err != nil {
			return "", fmt.Errorf("k8s: create SandboxTemplate %s: %w", path, err)
		}
		if created.Metadata.UID == "" {
			return "", fmt.Errorf("k8s: create SandboxTemplate %s: response has no metadata.uid", path)
		}
		return created.Metadata.UID, nil
	}
	if err != nil {
		return "", fmt.Errorf("k8s: get SandboxTemplate %s: %w", path, err)
	}
	meta, _ := existing["metadata"].(map[string]any)
	if meta == nil {
		return "", fmt.Errorf("k8s: get SandboxTemplate %s: response has no metadata", path)
	}

	labels, _ := meta["labels"].(map[string]any)
	if labels == nil {
		labels = map[string]any{}
	}
	for k, v := range want.Metadata.Labels {
		labels[k] = v
	}
	meta["labels"] = labels
	meta["ownerReferences"] = mergeOwnerReferences(meta, want.Metadata.OwnerReferences)
	existing["spec"] = want.Spec
	var updated struct{ Metadata ObjectMeta }
	if err := client.do(ctx, http.MethodPut, path, existing, &updated); err != nil {
		return "", fmt.Errorf("k8s: update SandboxTemplate %s: %w", path, err)
	}
	if updated.Metadata.UID == "" {
		return "", fmt.Errorf("k8s: update SandboxTemplate %s: response has no metadata.uid", path)
	}
	return updated.Metadata.UID, nil
}
