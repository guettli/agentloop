package webui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/guettli/agentloop/internal/configdb"
	"github.com/guettli/agentloop/internal/k8s"
	"github.com/guettli/agentloop/internal/webui/apiv1"
)

// WorkspaceManager creates, lists and deletes a loop's IDE workspaces
// (#1516 B1) and finds a workspace's sshd (B2). The daemon wires the
// agent-sandbox implementation when --workspace-templates is on; nil disables
// the workspace endpoints (503).
type WorkspaceManager interface {
	List(ctx context.Context, loop string) ([]k8s.Workspace, error)
	// Create claims a workspace whose sshd accepts sshKeys
	// (authorized_keys lines).
	Create(ctx context.Context, loop string, req k8s.WorkspaceRequest) (*k8s.Workspace, error)
	Delete(ctx context.Context, loop, name string) error
	// SSHTarget returns the workspace and its sshd's address; errors are
	// k8s.ErrWorkspaceNotFound, k8s.ErrWorkspaceNotReady,
	// k8s.ErrWorkspaceSuspended or a backend error.
	SSHTarget(ctx context.Context, loop, name string) (*k8s.Workspace, string, error)
	// Suspend pauses a workspace (#1551); k8s.ErrWorkspaceNotPersistent for
	// one whose state is on emptyDir.
	Suspend(ctx context.Context, loop, name string) error
	// Resume starts a paused workspace again with refreshed credentials.
	Resume(ctx context.Context, loop, name string, refresh k8s.WorkspaceRefresh) error
	// ListAll lists the workspaces of every loop, without Pod lookups (the
	// idle timer).
	ListAll(ctx context.Context) ([]k8s.Workspace, error)
	// MarkActive records a workspace's last activity on its claim.
	MarkActive(ctx context.Context, name string, t time.Time) error
}

// workspaceBackendError answers a failed agent-sandbox call; the details
// (API paths, namespace, server messages) go to the daemon log only.
const workspaceBackendError = "the cluster's agent-sandbox API failed; see the daemon log"

// ListRepoWorkspaces lists the repo's loop's workspaces.
func (h *apiHandler) ListRepoWorkspaces(w http.ResponseWriter, r *http.Request, name apiv1.RepoName) {
	if !h.workspaceRepo(w, r, name) {
		return
	}
	list, err := h.s.cfg.Workspaces.List(r.Context(), name)
	if err != nil {
		slog.ErrorContext(r.Context(), "list workspaces", "component", "webui", "repo", name, "err", err)
		writeJSONError(w, http.StatusBadGateway, workspaceBackendError)
		return
	}
	out := make([]apiv1.Workspace, 0, len(list))
	for _, ws := range list {
		out = append(out, toAPIWorkspace(ws))
	}
	writeJSON(w, http.StatusOK, out)
}

// CreateRepoWorkspace claims a new workspace for the caller.
func (h *apiHandler) CreateRepoWorkspace(w http.ResponseWriter, r *http.Request, name apiv1.RepoName) {
	if !h.workspaceRepo(w, r, name) {
		return
	}
	var body apiv1.WorkspaceCreate
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return
	}
	branch := ""
	if body.Branch != nil {
		branch = *body.Branch
	}
	user, _ := h.s.authenticatedUser(r)
	stored, err := h.s.cfg.Store.ListSSHKeys(user)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "read SSH keys: "+err.Error())
		return
	}
	keys := make([]string, 0, len(stored))
	for _, k := range stored {
		keys = append(keys, k.AuthorizedKey)
	}
	req := k8s.WorkspaceRequest{Branch: branch, Owner: user, SSHKeys: keys}
	if u, tok := h.s.workspaceGitURL(name), h.s.mintWorkspaceGitToken(name, h.s.now()); u != "" && tok != "" {
		req.GitURL, req.GitToken = u, tok
	}
	ws, err := h.s.cfg.Workspaces.Create(r.Context(), name, req)
	if errors.Is(err, k8s.ErrInvalidBranch) {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if errors.Is(err, k8s.ErrWorkspacesNotReady) {
		writeJSONError(w, http.StatusConflict, "the loop's workspace pool is not set up yet; try again after the loop's next tick")
		return
	}
	if err != nil {
		slog.ErrorContext(r.Context(), "create workspace", "component", "webui", "repo", name, "err", err)
		writeJSONError(w, http.StatusBadGateway, workspaceBackendError)
		return
	}
	slog.InfoContext(r.Context(), "workspace created", "component", "webui", "repo", name, "workspace", ws.Name, "branch", branch, "owner", user)
	writeJSON(w, http.StatusCreated, toAPIWorkspace(*ws))
}

// DeleteRepoWorkspace deletes one of the repo's workspaces.
func (h *apiHandler) DeleteRepoWorkspace(w http.ResponseWriter, r *http.Request, name apiv1.RepoName, workspace string) {
	if !h.workspaceRepo(w, r, name) {
		return
	}
	err := h.s.cfg.Workspaces.Delete(r.Context(), name, workspace)
	if errors.Is(err, k8s.ErrWorkspaceNotFound) {
		writeJSONError(w, http.StatusNotFound, "workspace "+workspace+" not found")
		return
	}
	if err != nil {
		slog.ErrorContext(r.Context(), "delete workspace", "component", "webui", "repo", name, "workspace", workspace, "err", err)
		writeJSONError(w, http.StatusBadGateway, workspaceBackendError)
		return
	}
	user, _ := h.s.authenticatedUser(r)
	slog.InfoContext(r.Context(), "workspace deleted", "component", "webui", "repo", name, "workspace", workspace, "by", user)
	w.WriteHeader(http.StatusNoContent)
}

// workspaceRepo answers 503 when workspaces are off and 404 for an unknown
// repo, and reports whether the handler may go on.
func (h *apiHandler) workspaceRepo(w http.ResponseWriter, r *http.Request, name string) bool {
	if h.s.cfg.Workspaces == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "IDE workspaces are not enabled on this daemon (--workspace-templates)")
		return false
	}
	if h.s.cfg.ConfigDB == nil {
		writeConfigDBUnavailable(w)
		return false
	}
	_, err := h.s.cfg.ConfigDB.LoadOne(r.Context(), name)
	if errors.Is(err, configdb.ErrNotFound) {
		writeJSONError(w, http.StatusNotFound, err.Error())
		return false
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return false
	}
	return true
}

func toAPIWorkspace(ws k8s.Workspace) apiv1.Workspace {
	return apiv1.Workspace{
		Name:      ws.Name,
		Branch:    ws.Branch,
		Owner:     ws.Owner,
		CreatedAt: ws.Created,
		Ready:     ws.Ready,
		Reason:    ws.Reason,
		Message:   ws.Message,
		Sandbox:   ws.Sandbox,
		SshKeys:   &ws.SSHKeys,
		SshUser:   strPtrOrNil(ws.SSHUser),
		Suspended: &ws.Suspended,
	}
}

// SuspendRepoWorkspace pauses one of the repo's workspaces (#1551).
func (h *apiHandler) SuspendRepoWorkspace(w http.ResponseWriter, r *http.Request, name apiv1.RepoName, workspace string) {
	if !h.workspaceRepo(w, r, name) {
		return
	}
	err := h.s.cfg.Workspaces.Suspend(r.Context(), name, workspace)
	if !h.workspaceStateError(w, r, name, workspace, "suspend", err) {
		return
	}
	user, _ := h.s.authenticatedUser(r)
	slog.InfoContext(r.Context(), "workspace suspended", "component", "webui", "repo", name, "workspace", workspace, "by", user)
	w.WriteHeader(http.StatusNoContent)
}

// ResumeRepoWorkspace starts one of the repo's paused workspaces (#1551).
func (h *apiHandler) ResumeRepoWorkspace(w http.ResponseWriter, r *http.Request, name apiv1.RepoName, workspace string) {
	if !h.workspaceRepo(w, r, name) {
		return
	}
	// SSHTarget reads just this claim, and returns it (with its owner) also
	// while it is paused or not ready.
	ws, _, err := h.s.cfg.Workspaces.SSHTarget(r.Context(), name, workspace)
	if ws == nil {
		if err == nil {
			err = k8s.ErrWorkspaceNotFound
		}
		h.workspaceStateError(w, r, name, workspace, "resume", err)
		return
	}
	refresh, err := h.workspaceRefresh(name, ws.Owner)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	err = h.s.cfg.Workspaces.Resume(r.Context(), name, workspace, refresh)
	if !h.workspaceStateError(w, r, name, workspace, "resume", err) {
		return
	}
	user, _ := h.s.authenticatedUser(r)
	slog.InfoContext(r.Context(), "workspace resumed", "component", "webui", "repo", name, "workspace", workspace, "by", user)
	w.WriteHeader(http.StatusNoContent)
}

// workspaceRefresh is what a resumed workspace of owner gets afresh: the
// owner's current SSH keys (a removed key stops working) and a new clone
// token.
func (h *apiHandler) workspaceRefresh(repo, owner string) (k8s.WorkspaceRefresh, error) {
	stored, err := h.s.cfg.Store.ListSSHKeys(owner)
	if err != nil {
		return k8s.WorkspaceRefresh{}, fmt.Errorf("read SSH keys: %w", err)
	}
	keys := make([]string, 0, len(stored))
	for _, k := range stored {
		keys = append(keys, k.AuthorizedKey)
	}
	return k8s.WorkspaceRefresh{SSHKeys: keys, GitToken: h.s.mintWorkspaceGitToken(repo, h.s.now())}, nil
}

// workspaceStateError answers a failed suspend/resume and reports whether
// the handler may go on (err == nil).
func (h *apiHandler) workspaceStateError(w http.ResponseWriter, r *http.Request, repo, workspace, op string, err error) bool {
	switch {
	case err == nil:
		return true
	case errors.Is(err, k8s.ErrWorkspaceNotFound):
		writeJSONError(w, http.StatusNotFound, "workspace "+workspace+" not found")
	case errors.Is(err, k8s.ErrWorkspaceNotPersistent):
		writeJSONError(w, http.StatusConflict, "workspace "+workspace+" keeps its state on emptyDir (created before suspend existed); suspending it would lose unpushed work")
	case errors.Is(err, k8s.ErrWorkspaceNotReady):
		writeJSONError(w, http.StatusConflict, "workspace "+workspace+" has no Sandbox yet")
	default:
		slog.ErrorContext(r.Context(), op+" workspace", "component", "webui", "repo", repo, "workspace", workspace, "err", err)
		writeJSONError(w, http.StatusBadGateway, workspaceBackendError)
	}
	return false
}
