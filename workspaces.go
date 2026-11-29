package main

import (
	"context"
	"time"

	"github.com/guettli/agentloop/internal/k8s"
)

// k8sWorkspaces is the web UI's WorkspaceManager on the agent-sandbox API in
// the daemon's namespace (#1516 B1).
type k8sWorkspaces struct{ client *k8s.Client }

func (k k8sWorkspaces) List(ctx context.Context, loop string) ([]k8s.Workspace, error) {
	return k8s.ListWorkspaces(ctx, k.client, k.client.Namespace, loop)
}

func (k k8sWorkspaces) Create(ctx context.Context, loop string, req k8s.WorkspaceRequest) (*k8s.Workspace, error) {
	return k8s.CreateWorkspace(ctx, k.client, k.client.Namespace, loop, req)
}

func (k k8sWorkspaces) SSHTarget(ctx context.Context, loop, name string) (*k8s.Workspace, string, error) {
	return k8s.WorkspaceSSHTarget(ctx, k.client, k.client.Namespace, loop, name)
}

func (k k8sWorkspaces) Suspend(ctx context.Context, loop, name string) error {
	return k8s.SuspendWorkspace(ctx, k.client, k.client.Namespace, loop, name)
}

func (k k8sWorkspaces) Resume(ctx context.Context, loop, name string, refresh k8s.WorkspaceRefresh) error {
	return k8s.ResumeWorkspace(ctx, k.client, k.client.Namespace, loop, name, refresh)
}

func (k k8sWorkspaces) ListAll(ctx context.Context) ([]k8s.Workspace, error) {
	return k8s.ListAllWorkspaces(ctx, k.client, k.client.Namespace)
}

func (k k8sWorkspaces) MarkActive(ctx context.Context, name string, t time.Time) error {
	return k8s.MarkWorkspaceActive(ctx, k.client, k.client.Namespace, name, t)
}

func (k k8sWorkspaces) Delete(ctx context.Context, loop, name string) error {
	return k8s.DeleteWorkspace(ctx, k.client, k.client.Namespace, loop, name)
}
