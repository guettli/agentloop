package webui

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/guettli/agentloop/internal/k8s"
	"github.com/guettli/agentloop/internal/webui/apiv1"
	"github.com/guettli/agentloop/internal/webui/store"
)

// SSH access to IDE workspaces (#1516 B2): users store public keys, a new
// workspace's sshd authorizes its owner's keys, and `agentloop ssh-proxy`
// reaches the sshd through a WebSocket on ConnectRepoWorkspaceSSH.

// ListSSHKeys returns the caller's keys.
func (h *apiHandler) ListSSHKeys(w http.ResponseWriter, r *http.Request) {
	user, _ := h.s.authenticatedUser(r)
	keys, err := h.s.cfg.Store.ListSSHKeys(user)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	out := make([]apiv1.SSHKey, 0, len(keys))
	for _, k := range keys {
		out = append(out, toAPISSHKey(k))
	}
	writeJSON(w, http.StatusOK, out)
}

// AddSSHKey stores a key for the caller.
func (h *apiHandler) AddSSHKey(w http.ResponseWriter, r *http.Request) {
	var body apiv1.SSHKeyCreate
	if err := json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return
	}
	key, err := store.ParseSSHKey(body.Key, h.s.now())
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	user, _ := h.s.authenticatedUser(r)
	err = h.s.cfg.Store.AddSSHKey(user, *key)
	if errors.Is(err, store.ErrSSHKeyExists) || errors.Is(err, store.ErrTooManySSHKeys) {
		writeJSONError(w, http.StatusConflict, err.Error())
		return
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	slog.InfoContext(r.Context(), "ssh key added", "component", "webui", "user", user, "fingerprint", key.Fingerprint)
	writeJSON(w, http.StatusCreated, toAPISSHKey(*key))
}

// DeleteSSHKey removes one of the caller's keys.
func (h *apiHandler) DeleteSSHKey(w http.ResponseWriter, r *http.Request, id string) {
	user, _ := h.s.authenticatedUser(r)
	ok, err := h.s.cfg.Store.DeleteSSHKey(user, id)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if !ok {
		writeJSONError(w, http.StatusNotFound, "SSH key "+id+" not found")
		return
	}
	slog.InfoContext(r.Context(), "ssh key deleted", "component", "webui", "user", user, "id", id)
	w.WriteHeader(http.StatusNoContent)
}

func toAPISSHKey(k store.SSHKey) apiv1.SSHKey {
	return apiv1.SSHKey{
		Id:            k.ID,
		Fingerprint:   k.Fingerprint,
		AuthorizedKey: k.AuthorizedKey,
		Comment:       strPtrOrNil(k.Comment),
		AddedAt:       k.AddedAt,
	}
}

// sshTunnelPath matches ConnectRepoWorkspaceSSH's path, the only place an
// ssh-only token authenticates (store.SSHOnly).
var sshTunnelPath = regexp.MustCompile(`^/api/v1/repos/[^/]+/workspaces/[^/]+/ssh$`)

// ConnectRepoWorkspaceSSH relays a WebSocket to the workspace's sshd. Only
// the workspace owner's API token may open it: a cookie would let any web
// page the user visits open the tunnel (cross-site WebSocket hijacking),
// and the sshd only knows the owner's keys anyway.
func (h *apiHandler) ConnectRepoWorkspaceSSH(w http.ResponseWriter, r *http.Request, name apiv1.RepoName, workspace string) {
	p, ok := h.s.authenticatedPrincipal(r)
	if !ok || p.viaCookie {
		writeJSONError(w, http.StatusForbidden, "the SSH tunnel needs an API token with the ssh scope (agentloop ssh-proxy); a browser session cannot open it")
		return
	}
	if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		writeJSONError(w, http.StatusBadRequest, "not a WebSocket upgrade; use agentloop ssh-proxy")
		return
	}
	if !h.workspaceRepo(w, r, name) {
		return
	}
	// Counted from here, before the lookup: the idle timer cannot pause the
	// workspace between this request finding it running and the tunnel
	// opening (#1551). A refused attempt counts as activity too.
	endTunnel := h.s.tunnelBegin(name, workspace)
	ownerTunnel := false
	defer func() { endTunnel(ownerTunnel) }()
	ws, addr, err := h.s.cfg.Workspaces.SSHTarget(r.Context(), name, workspace)
	// The owner's attempt at an existing workspace is activity, also while
	// it is starting; anything refused before is not.
	ownerTunnel = ws != nil && ws.Owner == p.username && !errors.Is(err, k8s.ErrWorkspaceNotFound)
	switch {
	case errors.Is(err, k8s.ErrWorkspaceNotFound):
		writeJSONError(w, http.StatusNotFound, "workspace "+workspace+" not found")
		return
	case ws != nil && ws.Owner != p.username:
		// Checked before readiness, so others learn nothing about its state.
		writeJSONError(w, http.StatusForbidden, "only the workspace's owner can connect to it")
		return
	case errors.Is(err, k8s.ErrWorkspaceSuspended):
		// Connecting wakes a paused workspace (#1551): only its owner gets
		// here. ssh-proxy retries until the new Pod is up.
		refresh, rerr := h.workspaceRefresh(name, ws.Owner)
		if rerr == nil {
			rerr = h.s.cfg.Workspaces.Resume(r.Context(), name, workspace, refresh)
		}
		if rerr != nil {
			slog.ErrorContext(r.Context(), "resume workspace on connect", "component", "webui", "repo", name, "workspace", workspace, "err", rerr)
			writeJSONError(w, http.StatusBadGateway, workspaceBackendError)
			return
		}
		// ssh-proxy retries every few seconds until the claim catches up.
		slog.DebugContext(r.Context(), "workspace resumed on connect", "component", "webui", "repo", name, "workspace", workspace, "user", p.username)
		writeJSONErrorCode(w, http.StatusConflict, "workspace "+workspace+" was paused and is starting", "workspace-starting")
		return
	case errors.Is(err, k8s.ErrWorkspaceNotReady) && ws != nil && strings.Contains(ws.Reason, ": "):
		// A stuck container ("clone-repo: CrashLoopBackOff"): waiting will
		// not help, so no workspace-starting code for ssh-proxy to retry on.
		writeJSONErrorCode(w, http.StatusConflict, "workspace "+workspace+" cannot start: "+ws.Reason, "workspace-failed")
		return
	case errors.Is(err, k8s.ErrWorkspaceNotReady):
		writeJSONErrorCode(w, http.StatusConflict, "workspace "+workspace+" is not ready yet", "workspace-starting")
		return
	case err != nil:
		slog.ErrorContext(r.Context(), "ssh target", "component", "webui", "repo", name, "workspace", workspace, "err", err)
		writeJSONError(w, http.StatusBadGateway, workspaceBackendError)
		return
	}
	backend, err := k8s.DialSSH(r.Context(), addr)
	if err != nil {
		slog.ErrorContext(r.Context(), "ssh dial", "component", "webui", "repo", name, "workspace", workspace, "addr", addr, "err", err)
		writeJSONError(w, http.StatusBadGateway, "cannot reach the workspace's sshd; see the daemon log")
		return
	}
	defer func() { _ = backend.Close() }()
	// No OriginPatterns: Accept refuses a cross-origin browser request, and
	// ssh-proxy sends no Origin.
	c, err := websocket.Accept(w, r, nil)
	if err != nil {
		// Accept has answered the request.
		return
	}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	client := websocket.NetConn(ctx, c, websocket.MessageBinary)
	defer func() { _ = client.Close() }()
	// A client that is gone without closing (a laptop gone to sleep) would
	// keep the tunnel, and the workspace's idle timer, open forever: ping it
	// and end the tunnel when it stops answering (#1551). The relay's reads
	// process the pongs.
	go func() {
		t := time.NewTicker(tunnelPingInterval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				pctx, pcancel := context.WithTimeout(ctx, tunnelPingTimeout)
				err := c.Ping(pctx)
				pcancel()
				if err != nil && ctx.Err() == nil {
					slog.InfoContext(ctx, "ssh tunnel: client stopped answering pings", "component", "webui", "repo", name, "workspace", workspace)
					_ = client.Close()
					return
				}
			}
		}
	}()

	start := time.Now()
	slog.InfoContext(ctx, "ssh tunnel open", "component", "webui", "repo", name, "workspace", workspace, "user", p.username)
	up, down := relay(client, backend)
	slog.InfoContext(ctx, "ssh tunnel closed", "component", "webui", "repo", name, "workspace", workspace, "user", p.username,
		"bytes_up", up, "bytes_down", down, "duration", time.Since(start).Round(time.Second))
}

// tunnelPingInterval and tunnelPingTimeout bound how long a dead client
// keeps a tunnel open; variables for tests.
var (
	tunnelPingInterval = 30 * time.Second
	tunnelPingTimeout  = 30 * time.Second
)

// relay copies between a and b until one side ends, then closes both so the
// other copy ends too. It returns the bytes copied a→b and b→a.
func relay(a, b net.Conn) (aToB, bToA int64) {
	var wg sync.WaitGroup
	var once sync.Once
	closeBoth := func() {
		once.Do(func() {
			_ = a.Close()
			_ = b.Close()
		})
	}
	wg.Add(2)
	go func() {
		defer wg.Done()
		aToB, _ = io.Copy(b, a)
		closeBoth()
	}()
	go func() {
		defer wg.Done()
		bToA, _ = io.Copy(a, b)
		closeBoth()
	}()
	wg.Wait()
	return aToB, bToA
}
