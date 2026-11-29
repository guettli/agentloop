package k8s

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"
)

// Suspending and resuming IDE workspaces (#1551 stage B): the workspace's
// Sandbox goes to operatingMode Suspended (agent-sandbox deletes the Pod and
// keeps its PVCs) and back to Running (a new Pod on the same node).

const (
	sandboxesPath = "/apis/agents.x-k8s.io/v1beta1/namespaces/%s/sandboxes"
	// sandboxSuspendedReason is the claim's Ready reason while its Sandbox
	// is suspended.
	sandboxSuspendedReason = "SandboxSuspended"
)

// ErrWorkspaceSuspended is returned by WorkspaceSSHTarget for a paused
// workspace.
var ErrWorkspaceSuspended = errors.New("workspace is suspended")

// ErrWorkspaceNotPersistent refuses to suspend a workspace whose state is not
// on a PVC (created before #1551, or --workspace-ephemeral): its Pod's
// emptyDir, unpushed work included, would be lost.
var ErrWorkspaceNotPersistent = errors.New("workspace keeps its state on emptyDir; suspending it would lose it")

// WorkspaceRefresh is what a resumed workspace gets afresh: the env of its
// Pod is frozen at creation otherwise, so an expired clone token or a key
// the owner removed would come back with the new Pod.
type WorkspaceRefresh struct {
	// SSHKeys are the owner's current authorized_keys lines.
	SSHKeys []string
	// GitToken replaces the clone token, when the workspace has one. The
	// checkout normally survives on the PVC; this matters only when it does
	// not (the clone never completed).
	GitToken string
}

// workspaceSandbox returns the claim (checked to be loopName's workspace)
// and its Sandbox as a raw object.
func workspaceSandbox(ctx context.Context, client *Client, namespace, loopName, name string) (*sandboxClaim, map[string]any, error) {
	var c sandboxClaim
	err := client.do(ctx, http.MethodGet, fmt.Sprintf(sandboxClaimsPath, namespace)+"/"+url.PathEscape(name), nil, &c)
	if IsNotFound(err) {
		return nil, nil, ErrWorkspaceNotFound
	}
	if err != nil {
		return nil, nil, fmt.Errorf("k8s: get SandboxClaim %s: %w", name, err)
	}
	for k, v := range workspaceClaimLabels(loopName) {
		if c.Metadata.Labels[k] != v {
			return nil, nil, ErrWorkspaceNotFound
		}
	}
	if c.Status.Sandbox.Name == "" {
		return &c, nil, ErrWorkspaceNotReady
	}
	var sb map[string]any
	err = client.do(ctx, http.MethodGet, fmt.Sprintf(sandboxesPath, namespace)+"/"+url.PathEscape(c.Status.Sandbox.Name), nil, &sb)
	if IsNotFound(err) {
		return &c, nil, ErrWorkspaceNotReady
	}
	if err != nil {
		return &c, nil, fmt.Errorf("k8s: get Sandbox %s: %w", c.Status.Sandbox.Name, err)
	}
	return &c, sb, nil
}

// SuspendWorkspace pauses workspace name of loopName. Only a workspace whose
// Sandbox has volumeClaimTemplates (its /data on a PVC) is suspended.
func SuspendWorkspace(ctx context.Context, client *Client, namespace, loopName, name string) error {
	c, sb, err := workspaceSandbox(ctx, client, namespace, loopName, name)
	if err != nil {
		return err
	}
	spec, _ := sb["spec"].(map[string]any)
	if vcts, _ := spec["volumeClaimTemplates"].([]any); len(vcts) == 0 {
		return ErrWorkspaceNotPersistent
	}
	if spec["operatingMode"] == "Suspended" {
		return nil
	}
	patch := map[string]any{"spec": map[string]any{"operatingMode": "Suspended"}}
	if err := client.do(ctx, http.MethodPatch, fmt.Sprintf(sandboxesPath, namespace)+"/"+url.PathEscape(c.Status.Sandbox.Name), patch, nil); err != nil {
		return fmt.Errorf("k8s: suspend Sandbox %s: %w", c.Status.Sandbox.Name, err)
	}
	return nil
}

// ResumeWorkspace sets workspace name of loopName running again, with
// refreshed credentials in its Pod template. A running workspace is left as
// it is. Two resumes at once (two connects) are fine: the loser's patch
// conflicts, and its second look finds the Sandbox running.
func ResumeWorkspace(ctx context.Context, client *Client, namespace, loopName, name string, refresh WorkspaceRefresh) error {
	err := resumeWorkspaceOnce(ctx, client, namespace, loopName, name, refresh)
	if IsConflict(err) {
		err = resumeWorkspaceOnce(ctx, client, namespace, loopName, name, refresh)
	}
	return err
}

func resumeWorkspaceOnce(ctx context.Context, client *Client, namespace, loopName, name string, refresh WorkspaceRefresh) error {
	c, sb, err := workspaceSandbox(ctx, client, namespace, loopName, name)
	if err != nil {
		return err
	}
	spec, _ := sb["spec"].(map[string]any)
	if spec["operatingMode"] != "Suspended" {
		return nil
	}
	meta, _ := sb["metadata"].(map[string]any)
	podTemplate, _ := spec["podTemplate"].(map[string]any)
	podSpec, _ := podTemplate["spec"].(map[string]any)
	patchSpec := map[string]any{"operatingMode": "Running"}
	if podSpec != nil {
		values := map[string]string{WorkspaceAuthorizedKeysEnv: joinKeys(refresh.SSHKeys)}
		if refresh.GitToken != "" {
			values[WorkspaceGitTokenEnv] = refresh.GitToken
		}
		pt := map[string]any{}
		for _, key := range []string{"initContainers", "containers"} {
			if list, ok := podSpec[key].([]any); ok && setEnvValues(list, values) {
				pt[key] = list
			}
		}
		if len(pt) > 0 {
			patchSpec["podTemplate"] = map[string]any{"spec": pt}
		}
	}
	// The resourceVersion makes the merge patch fail instead of overwriting
	// a change made since the GET (the lists replace the Sandbox's whole).
	patch := map[string]any{"metadata": map[string]any{"resourceVersion": meta["resourceVersion"]}, "spec": patchSpec}
	if err := client.do(ctx, http.MethodPatch, fmt.Sprintf(sandboxesPath, namespace)+"/"+url.PathEscape(c.Status.Sandbox.Name), patch, nil); err != nil {
		if IsConflict(err) {
			return err
		}
		return fmt.Errorf("k8s: resume Sandbox %s: %w", c.Status.Sandbox.Name, err)
	}
	return nil
}

func joinKeys(keys []string) string {
	out := ""
	for i, k := range keys {
		if i > 0 {
			out += "\n"
		}
		out += k
	}
	return out
}

// setEnvValues sets the value of every env var in containers whose name is
// in values (only those already there; nothing is added) and reports whether
// it changed any.
func setEnvValues(containers []any, values map[string]string) bool {
	changed := false
	for _, raw := range containers {
		c, _ := raw.(map[string]any)
		env, _ := c["env"].([]any)
		for _, re := range env {
			e, _ := re.(map[string]any)
			name, _ := e["name"].(string)
			v, ok := values[name]
			if !ok || e["value"] == v {
				continue
			}
			if _, from := e["valueFrom"]; from {
				continue
			}
			e["value"] = v
			changed = true
		}
	}
	return changed
}

// ListAllWorkspaces returns every agentloop workspace in namespace, of all
// loops, as cheaply as one list call: no Pod lookups (the idle timer runs it
// every minute).
func ListAllWorkspaces(ctx context.Context, client *Client, namespace string) ([]Workspace, error) {
	var list struct {
		Items []sandboxClaim `json:"items"`
	}
	sel := workspaceClaimLabel + "=true,app.kubernetes.io/managed-by=agentloop"
	path := fmt.Sprintf(sandboxClaimsPath, namespace) + "?labelSelector=" + url.QueryEscape(sel)
	if err := client.do(ctx, http.MethodGet, path, nil, &list); err != nil {
		return nil, fmt.Errorf("k8s: list SandboxClaims: %w", err)
	}
	out := make([]Workspace, len(list.Items))
	for i, c := range list.Items {
		out[i] = c.workspace()
	}
	return out, nil
}

// MarkWorkspaceActive records t as the workspace's last activity on its
// claim, so the idle timer survives a daemon restart.
func MarkWorkspaceActive(ctx context.Context, client *Client, namespace, name string, t time.Time) error {
	patch := map[string]any{"metadata": map[string]any{"annotations": map[string]any{
		workspaceLastActiveAnnotation: t.UTC().Format(time.RFC3339),
	}}}
	if err := client.do(ctx, http.MethodPatch, fmt.Sprintf(sandboxClaimsPath, namespace)+"/"+url.PathEscape(name), patch, nil); err != nil {
		return fmt.Errorf("k8s: mark SandboxClaim %s active: %w", name, err)
	}
	return nil
}
