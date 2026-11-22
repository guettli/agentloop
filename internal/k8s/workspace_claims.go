package k8s

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// IDE workspaces (saas plan #1516, step B1): a workspace is an agent-sandbox
// SandboxClaim against the loop's SandboxWarmPool, which points at the loop's
// SandboxTemplate (WorkspaceTemplates keeps both). The pool has no replicas:
// the controller creates each workspace's Sandbox from the template when it is
// claimed ("cold path") and deletes it with the claim, its owner. The claim
// sets the branch for the template's clone-repo init container and the
// owner's SSH keys for the worker container's sshd (B2, workspace_ssh.go).

const (
	sandboxWarmPoolAPIVersion = "extensions.agents.x-k8s.io/v1beta1"
	sandboxWarmPoolKind       = "SandboxWarmPool"
	sandboxWarmPoolsPath      = "/apis/extensions.agents.x-k8s.io/v1beta1/namespaces/%s/sandboxwarmpools"
	sandboxClaimAPIVersion    = "extensions.agents.x-k8s.io/v1beta1"
	sandboxClaimKind          = "SandboxClaim"
	sandboxClaimsPath         = "/apis/extensions.agents.x-k8s.io/v1beta1/namespaces/%s/sandboxclaims"

	// workspaceOwnerAnnotation and workspaceBranchAnnotation record who
	// created a workspace and which branch it checked out.
	workspaceOwnerAnnotation = "agentloop.io/workspace-owner"
	// workspaceLastActiveAnnotation is when the workspace's last SSH tunnel
	// closed (RFC 3339), for the idle timer (#1551).
	workspaceLastActiveAnnotation = "agentloop.io/last-active"
	workspaceBranchAnnotation     = "agentloop.io/workspace-branch"
	// workspaceSSHKeysAnnotation records how many of the owner's SSH keys the
	// workspace was given.
	workspaceSSHKeysAnnotation = "agentloop.io/workspace-ssh-keys"
	// workspaceClaimLabel marks claims agentloop created; listing and deleting
	// select on it, so other claims in the namespace are never touched.
	workspaceClaimLabel = "agentloop.io/workspace"
)

// WorkspacePoolName is the SandboxWarmPool a loop's workspaces are claimed
// from; it has the template's name.
func WorkspacePoolName(loopName string) string { return WorkspaceTemplateName(loopName) }

type sandboxWarmPool struct {
	APIVersion string              `json:"apiVersion"`
	Kind       string              `json:"kind"`
	Metadata   ObjectMeta          `json:"metadata"`
	Spec       sandboxWarmPoolSpec `json:"spec"`
}

type sandboxWarmPoolSpec struct {
	Replicas           int32   `json:"replicas"`
	SandboxTemplateRef nameRef `json:"sandboxTemplateRef"`
}

type nameRef struct {
	Name string `json:"name"`
}

// buildWorkspacePool returns the loop's pool, owned by the loop's
// SandboxTemplate (templateUID). Not a controller reference: agentloop, not
// the template, writes the pool.
func buildWorkspacePool(namespace, loopName, templateUID string) *sandboxWarmPool {
	return &sandboxWarmPool{
		APIVersion: sandboxWarmPoolAPIVersion,
		Kind:       sandboxWarmPoolKind,
		Metadata: ObjectMeta{
			Name: WorkspacePoolName(loopName), Namespace: namespace, Labels: workspaceLabels(loopName),
			OwnerReferences: []OwnerReference{{
				APIVersion: sandboxTemplateAPIVersion, Kind: sandboxTemplateKind,
				Name: WorkspaceTemplateName(loopName), UID: templateUID,
			}},
		},
		Spec: sandboxWarmPoolSpec{
			Replicas:           0,
			SandboxTemplateRef: nameRef{Name: WorkspaceTemplateName(loopName)},
		},
	}
}

// applyWarmPool creates want, or updates the existing pool's spec, our labels
// and our owner reference, keeping everything else on it (as
// applySandboxTemplate does). A reference to an earlier template of the same
// name is replaced; references to other owners are kept.
func applyWarmPool(ctx context.Context, client *Client, want *sandboxWarmPool) error {
	collection := fmt.Sprintf(sandboxWarmPoolsPath, want.Metadata.Namespace)
	path := collection + "/" + want.Metadata.Name
	var existing map[string]any
	err := client.do(ctx, http.MethodGet, path, nil, &existing)
	if IsNotFound(err) {
		if err := client.do(ctx, http.MethodPost, collection, want, nil); err != nil {
			return fmt.Errorf("k8s: create SandboxWarmPool %s: %w", path, err)
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("k8s: get SandboxWarmPool %s: %w", path, err)
	}
	meta, _ := existing["metadata"].(map[string]any)
	if meta == nil {
		return fmt.Errorf("k8s: get SandboxWarmPool %s: response has no metadata", path)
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
	if err := client.do(ctx, http.MethodPut, path, existing, nil); err != nil {
		return fmt.Errorf("k8s: update SandboxWarmPool %s: %w", path, err)
	}
	return nil
}

// mergeOwnerReferences returns the stored object's owner references with ours
// in place of any reference to the same owner (an earlier UID, another
// version of its group); references to other owners are kept.
func mergeOwnerReferences(meta map[string]any, ours []OwnerReference) []any {
	refs, _ := meta["ownerReferences"].([]any)
	kept := make([]any, 0, len(refs)+len(ours))
	for _, raw := range refs {
		ref, _ := raw.(map[string]any)
		if ownsSameAs(ref, ours) {
			continue
		}
		kept = append(kept, raw)
	}
	for _, ref := range ours {
		kept = append(kept, ref)
	}
	return kept
}

// ownsSameAs reports whether a stored owner reference names the same owner
// (API group, kind and name) as one of ours, possibly with an older UID or
// another version of the group.
func ownsSameAs(ref map[string]any, ours []OwnerReference) bool {
	apiVersion, _ := ref["apiVersion"].(string)
	for _, o := range ours {
		if apiGroup(apiVersion) == apiGroup(o.APIVersion) && ref["kind"] == o.Kind && ref["name"] == o.Name {
			return true
		}
	}
	return false
}

// apiGroup returns the group of an apiVersion ("" for the core "v1").
func apiGroup(apiVersion string) string {
	group, _, found := strings.Cut(apiVersion, "/")
	if !found {
		return ""
	}
	return group
}

// Workspace is one IDE workspace of a loop.
type Workspace struct {
	Name    string
	Loop    string
	Branch  string // "" = the loop's base branch
	Owner   string
	Created time.Time
	// Ready is the claim's Ready condition; Reason and Message explain it.
	Ready   bool
	Reason  string
	Message string
	// Sandbox is the Sandbox (and Pod) name once the controller made it.
	Sandbox string
	// SSHKeys is how many of the owner's SSH keys the workspace accepts.
	SSHKeys int
	// SSHUser is the login name of the workspace's sshd, read from its
	// banner; "" while not ready or for an image without it.
	SSHUser string
	// Suspended: the workspace's Sandbox is paused (no Pod); its PVC keeps
	// the state until it is resumed (#1551).
	Suspended bool
	// LastActive is when its last SSH tunnel closed; zero if none has.
	LastActive time.Time
}

// ErrWorkspaceNotFound is returned for a workspace that does not exist in
// the loop, including claims agentloop did not create.
var ErrWorkspaceNotFound = errors.New("workspace not found")

// ErrWorkspacesNotReady is returned by CreateWorkspace while the loop has no
// SandboxWarmPool yet (the daemon writes it on the loop's next tick); a
// claim against it would wait forever.
var ErrWorkspacesNotReady = errors.New("the loop's workspace pool does not exist yet")

// ErrInvalidBranch is returned for a branch name CreateWorkspace refuses.
var ErrInvalidBranch = errors.New("invalid branch name")

// branchRE is a conservative subset of git's ref name rules: no leading "-"
// (an option to git), no "..", no spaces or shell/glob characters.
var branchRE = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._/-]{0,199}$`)

// ValidBranch reports whether CreateWorkspace accepts branch ("" = default).
func ValidBranch(branch string) bool {
	if branch == "" {
		return true
	}
	return branchRE.MatchString(branch) && !strings.Contains(branch, "..") &&
		!strings.HasSuffix(branch, "/") && !strings.HasSuffix(branch, ".lock") && !strings.Contains(branch, "//")
}

type sandboxClaim struct {
	APIVersion string           `json:"apiVersion"`
	Kind       string           `json:"kind"`
	Metadata   claimMeta        `json:"metadata"`
	Spec       sandboxClaimSpec `json:"spec"`
	Status     struct {
		Conditions []struct {
			Type    string `json:"type"`
			Status  string `json:"status"`
			Reason  string `json:"reason"`
			Message string `json:"message"`
		} `json:"conditions"`
		Sandbox struct {
			Name string `json:"name"`
		} `json:"sandbox"`
	} `json:"status,omitempty"`
}

type claimMeta struct {
	Name              string            `json:"name"`
	UID               string            `json:"uid,omitempty"`
	Namespace         string            `json:"namespace,omitempty"`
	Labels            map[string]string `json:"labels,omitempty"`
	Annotations       map[string]string `json:"annotations,omitempty"`
	CreationTimestamp *time.Time        `json:"creationTimestamp,omitempty"`
}

type sandboxClaimSpec struct {
	WarmPoolRef nameRef    `json:"warmPoolRef"`
	Env         []claimEnv `json:"env,omitempty"`
}

type claimEnv struct {
	ContainerName string `json:"containerName,omitempty"`
	Name          string `json:"name"`
	Value         string `json:"value"`
}

func workspaceClaimLabels(loopName string) map[string]string {
	labels := workspaceLabels(loopName)
	labels[workspaceClaimLabel] = "true"
	return labels
}

func workspaceSelector(loopName string) string {
	labels := workspaceClaimLabels(loopName)
	keys := make([]string, 0, len(labels))
	for k := range labels {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+"="+labels[k])
	}
	return strings.Join(parts, ",")
}

func (c sandboxClaim) workspace() Workspace {
	w := Workspace{
		Name:    c.Metadata.Name,
		Loop:    c.Metadata.Labels["agentloop.io/loop"],
		Branch:  c.Metadata.Annotations[workspaceBranchAnnotation],
		Owner:   c.Metadata.Annotations[workspaceOwnerAnnotation],
		Sandbox: c.Status.Sandbox.Name,
		Reason:  "Pending",
	}
	w.SSHKeys, _ = strconv.Atoi(c.Metadata.Annotations[workspaceSSHKeysAnnotation])
	if t, err := time.Parse(time.RFC3339, c.Metadata.Annotations[workspaceLastActiveAnnotation]); err == nil {
		w.LastActive = t
	}
	if c.Metadata.CreationTimestamp != nil {
		w.Created = *c.Metadata.CreationTimestamp
	}
	for _, cond := range c.Status.Conditions {
		if cond.Type == "Ready" {
			w.Ready = cond.Status == "True"
			w.Reason = cond.Reason
			w.Message = cond.Message
		}
	}
	// agent-sandbox reports a paused Sandbox on the claim as Ready=False
	// with this reason (verified on v1.0.8).
	w.Suspended = !w.Ready && w.Reason == sandboxSuspendedReason
	return w
}

// WorkspaceRequest is what a new workspace is created with.
type WorkspaceRequest struct {
	// Branch is the branch to check out; "" is the loop's base branch.
	Branch string
	// Owner is the user the workspace belongs to.
	Owner string
	// SSHKeys are the authorized_keys lines the workspace's sshd accepts.
	SSHKeys []string
	// GitURL and GitToken, when set, make clone-repo clone through the
	// daemon's read-only git proxy (#1516 B3) instead of from the forge
	// directly, so private repos clone without a forge credential in the
	// Pod. GitToken is a short-lived token for this one repo.
	GitURL   string
	GitToken string
}

// WorkspaceGitURLEnv and WorkspaceGitTokenEnv are the clone-repo env vars a
// claim sets to clone through the daemon's git proxy.
const (
	WorkspaceGitURLEnv   = "AGENTLOOP_WORKSPACE_GIT_URL"
	WorkspaceGitTokenEnv = "AGENTLOOP_WORKSPACE_GIT_TOKEN"
)

// CreateWorkspace claims a new workspace of loopName for req.Owner. A branch
// needs the template's clone-repo init container (devcontainer mode with
// RunStore clone); other workspaces have no checkout to put it in. The git
// proxy credentials go to clone-repo only, and only when there is one.
func CreateWorkspace(ctx context.Context, client *Client, namespace, loopName string, req WorkspaceRequest) (*Workspace, error) {
	branch, owner, sshKeys := req.Branch, req.Owner, req.SSHKeys
	if !ValidBranch(branch) {
		return nil, fmt.Errorf("%w: %q", ErrInvalidBranch, branch)
	}
	poolPath := fmt.Sprintf(sandboxWarmPoolsPath, namespace) + "/" + WorkspacePoolName(loopName)
	if err := client.do(ctx, http.MethodGet, poolPath, nil, nil); IsNotFound(err) {
		return nil, fmt.Errorf("%w: %s", ErrWorkspacesNotReady, loopName)
	} else if err != nil {
		return nil, fmt.Errorf("k8s: get SandboxWarmPool %s: %w", poolPath, err)
	}
	var env []claimEnv
	if branch != "" || req.GitURL != "" {
		hasClone, err := templateHasInit(ctx, client, namespace, WorkspaceTemplateName(loopName), "clone-repo")
		if err != nil {
			return nil, err
		}
		if !hasClone && branch != "" {
			return nil, fmt.Errorf("%w: loop %s's workspaces have no checkout to switch to %q (only devcontainer loops clone)", ErrInvalidBranch, loopName, branch)
		}
		if hasClone && branch != "" {
			env = append(env, claimEnv{ContainerName: "clone-repo", Name: WorkspaceBranchEnv, Value: branch})
		}
		if hasClone && req.GitURL != "" {
			env = append(env,
				claimEnv{ContainerName: "clone-repo", Name: WorkspaceGitURLEnv, Value: req.GitURL},
				claimEnv{ContainerName: "clone-repo", Name: WorkspaceGitTokenEnv, Value: req.GitToken})
		}
	}
	for _, k := range sshKeys {
		if strings.ContainsAny(k, "\r\n") {
			return nil, fmt.Errorf("k8s: SSH key with a line break")
		}
	}
	if len(sshKeys) > 0 {
		// No container name: agent-sandbox gives it to the template's first
		// container, the workspace's (podspec puts the sidecar after it).
		env = append(env, claimEnv{Name: WorkspaceAuthorizedKeysEnv, Value: strings.Join(sshKeys, "\n")})
	}
	suffix := make([]byte, 3)
	if _, err := rand.Read(suffix); err != nil {
		return nil, err
	}
	name := SafeJobName("ws", loopName)
	if len(name) > JobNameMaxLen-7 {
		name = strings.TrimRight(name[:JobNameMaxLen-7], "-")
	}
	name += "-" + hex.EncodeToString(suffix)
	claim := sandboxClaim{
		APIVersion: sandboxClaimAPIVersion,
		Kind:       sandboxClaimKind,
		Metadata: claimMeta{
			Name:      name,
			Namespace: namespace,
			Labels:    workspaceClaimLabels(loopName),
			Annotations: map[string]string{
				workspaceOwnerAnnotation:   owner,
				workspaceBranchAnnotation:  branch,
				workspaceSSHKeysAnnotation: strconv.Itoa(len(sshKeys)),
			},
		},
		Spec: sandboxClaimSpec{WarmPoolRef: nameRef{Name: WorkspacePoolName(loopName)}, Env: env},
	}
	var created sandboxClaim
	if err := client.do(ctx, http.MethodPost, fmt.Sprintf(sandboxClaimsPath, namespace), claim, &created); err != nil {
		return nil, fmt.Errorf("k8s: create SandboxClaim %s: %w", name, err)
	}
	w := created.workspace()
	return &w, nil
}

// templateHasInit reports whether the SandboxTemplate has an init container
// named name.
func templateHasInit(ctx context.Context, client *Client, namespace, template, name string) (bool, error) {
	var t struct {
		Spec struct {
			PodTemplate struct {
				Spec struct {
					InitContainers []struct {
						Name string `json:"name"`
					} `json:"initContainers"`
				} `json:"spec"`
			} `json:"podTemplate"`
		} `json:"spec"`
	}
	if err := client.do(ctx, http.MethodGet, fmt.Sprintf(sandboxTemplatesPath, namespace)+"/"+template, nil, &t); err != nil {
		return false, fmt.Errorf("k8s: get SandboxTemplate %s: %w", template, err)
	}
	for _, c := range t.Spec.PodTemplate.Spec.InitContainers {
		if c.Name == name {
			return true, nil
		}
	}
	return false, nil
}

// ListWorkspaces returns loopName's workspaces, newest first.
func ListWorkspaces(ctx context.Context, client *Client, namespace, loopName string) ([]Workspace, error) {
	var list struct {
		Items []sandboxClaim `json:"items"`
	}
	path := fmt.Sprintf(sandboxClaimsPath, namespace) + "?labelSelector=" + url.QueryEscape(workspaceSelector(loopName))
	if err := client.do(ctx, http.MethodGet, path, nil, &list); err != nil {
		return nil, fmt.Errorf("k8s: list SandboxClaims: %w", err)
	}
	out := make([]Workspace, len(list.Items))
	var wg sync.WaitGroup
	for i, c := range list.Items {
		out[i] = c.workspace()
		w := &out[i]
		switch {
		case !w.Ready && w.Sandbox != "":
			explainWorkspacePod(ctx, client, namespace, w)
		case w.Ready && w.Sandbox != "":
			// Probing dials each Pod; do them side by side.
			wg.Add(1)
			go func() {
				defer wg.Done()
				fillSSHUser(ctx, client, namespace, w)
			}()
		}
	}
	wg.Wait()
	sort.Slice(out, func(i, j int) bool {
		if !out[i].Created.Equal(out[j].Created) {
			return out[i].Created.After(out[j].Created)
		}
		return out[i].Name < out[j].Name
	})
	return out, nil
}

// DeleteWorkspace deletes workspace name of loopName: its claim, and with it
// (as owner) the Sandbox and Pod. A claim that is not an agentloop workspace
// of that loop is ErrWorkspaceNotFound.
func DeleteWorkspace(ctx context.Context, client *Client, namespace, loopName, name string) error {
	path := fmt.Sprintf(sandboxClaimsPath, namespace) + "/" + url.PathEscape(name)
	var c sandboxClaim
	err := client.do(ctx, http.MethodGet, path, nil, &c)
	if IsNotFound(err) {
		return ErrWorkspaceNotFound
	}
	if err != nil {
		return fmt.Errorf("k8s: get SandboxClaim %s: %w", name, err)
	}
	for k, v := range workspaceClaimLabels(loopName) {
		if c.Metadata.Labels[k] != v {
			return ErrWorkspaceNotFound
		}
	}
	// The UID precondition makes the delete hit exactly the claim checked
	// above, not one recreated under the same name in between.
	opts := map[string]any{
		"apiVersion":        "v1",
		"kind":              "DeleteOptions",
		"propagationPolicy": "Background",
		"preconditions":     map[string]any{"uid": c.Metadata.UID},
	}
	err = client.do(ctx, http.MethodDelete, path, opts, nil)
	if IsConflict(err) {
		return ErrWorkspaceNotFound
	}
	if IsNotFound(err) {
		return ErrWorkspaceNotFound
	}
	if err != nil {
		return fmt.Errorf("k8s: delete SandboxClaim %s: %w", name, err)
	}
	return nil
}

// explainWorkspacePod replaces a not-ready workspace's generic reason
// ("DependenciesNotReady: Pod exists with phase: Pending") with what is
// wrong with its Pod, when a container is stuck: clone-repo failing on a
// branch that does not exist, an image that cannot be pulled. Best effort; a
// Pod that cannot be read leaves the claim's reason.
func explainWorkspacePod(ctx context.Context, client *Client, namespace string, w *Workspace) {
	var pod Pod
	if err := client.do(ctx, http.MethodGet, fmt.Sprintf("/api/v1/namespaces/%s/pods/%s", namespace, url.PathEscape(w.Sandbox)), nil, &pod); err != nil {
		return
	}
	statuses := append(append([]ContainerStatus(nil), pod.Status.InitContainerStatuses...), pod.Status.ContainerStatuses...)
	for _, cs := range statuses {
		var reason, message string
		switch {
		case cs.State.Waiting != nil && cs.State.Waiting.Reason != "" &&
			cs.State.Waiting.Reason != "PodInitializing" && cs.State.Waiting.Reason != "ContainerCreating":
			reason, message = cs.State.Waiting.Reason, cs.State.Waiting.Message
			if t := cs.LastState.Terminated; t != nil && t.Message != "" {
				message = t.Message
			}
		case cs.State.Terminated != nil && cs.State.Terminated.ExitCode != 0:
			reason, message = "Failed", cs.State.Terminated.Message
		default:
			continue
		}
		w.Reason = cs.Name + ": " + reason
		message = strings.TrimSpace(message)
		if len(message) > 500 {
			message = message[len(message)-500:]
		}
		w.Message = message
		return
	}
}
