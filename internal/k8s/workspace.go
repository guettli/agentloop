package k8s

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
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
	// the workspace (#1551).
	VolumeClaimTemplates []pvcTemplate `json:"volumeClaimTemplates,omitempty"`
}

type pvcTemplate struct {
	Metadata pvcTemplateMeta `json:"metadata"`
	Spec     map[string]any  `json:"spec"`
}

type pvcTemplateMeta struct {
	Name string `json:"name"`
}

// WorkspaceStorage is where workspaces keep their checkout (/data) and home
// across Pods (#1551). The zero value persists both on the cluster's default
// StorageClass with the default sizes.
type WorkspaceStorage struct {
	// Disabled keeps /data and home on emptyDir, as before #1551.
	Disabled bool
	// Class is the StorageClass of the PVCs; empty means the cluster default.
	Class string
	// DataSize and HomeSize are the PVC sizes; empty means 10Gi and 5Gi.
	DataSize string
	HomeSize string
}

// persistentWorkspaceVolumes are the template volumes a workspace keeps on a
// PVC, with their default sizes. bin and cache stay emptyDir.
var persistentWorkspaceVolumes = []struct{ name, defaultSize string }{
	{"data", "10Gi"},
	{"home", "5Gi"},
}

// apply turns the template's emptyDir volumes data and home into PVCs of
// the workspace's Sandbox: agent-sandbox adds a volume of the same name
// backed by the claim, so the mounts stay as they are. A volume the
// template does not have, or that is not an emptyDir, is left alone.
func (st WorkspaceStorage) apply(t *sandboxTemplate) {
	t.Spec.FailedPodPolicy = "Recreate"
	if st.Disabled {
		return
	}
	volumes, _ := t.Spec.PodTemplate.Spec["volumes"].([]any)
	for _, pv := range persistentWorkspaceVolumes {
		size := pv.defaultSize
		switch pv.name {
		case "data":
			if st.DataSize != "" {
				size = st.DataSize
			}
		case "home":
			if st.HomeSize != "" {
				size = st.HomeSize
			}
		}
		for i, raw := range volumes {
			v, _ := raw.(map[string]any)
			if v["name"] != pv.name {
				continue
			}
			if _, ok := v["emptyDir"]; !ok {
				break
			}
			volumes = append(volumes[:i], volumes[i+1:]...)
			spec := map[string]any{
				"accessModes": []any{"ReadWriteOnce"},
				"resources":   map[string]any{"requests": map[string]any{"storage": size}},
			}
			if st.Class != "" {
				spec["storageClassName"] = st.Class
			}
			t.Spec.VolumeClaimTemplates = append(t.Spec.VolumeClaimTemplates, pvcTemplate{Metadata: pvcTemplateMeta{Name: pv.name}, Spec: spec})
			break
		}
	}
	t.Spec.PodTemplate.Spec["volumes"] = volumes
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

	mu      sync.Mutex
	applied map[string][sha256.Size]byte
	uids    map[string]string // UID of each template written since start
	// pools maps each warm pool written since start to the template UID it
	// was written with, so a re-created template gets its pool back.
	pools map[string]string
}

// NewWorkspaceTemplates returns an empty WorkspaceTemplates whose templates
// keep workspace state as storage says.
func NewWorkspaceTemplates(storage WorkspaceStorage) *WorkspaceTemplates {
	return &WorkspaceTemplates{storage: storage, applied: map[string][sha256.Size]byte{}, uids: map[string]string{}, pools: map[string]string{}}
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
	// The pool is owned by its template, so korphan sees it as managed and
	// Kubernetes deletes it with the template. The template is always written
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
// agentloop owns the spec and its labels; everything else on the stored object
// — annotations, finalizers, ownerReferences, labels others added, status — is
// kept, so another controller adding a finalizer or annotation is not undone.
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
