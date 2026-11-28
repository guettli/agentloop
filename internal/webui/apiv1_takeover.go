package webui

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/guettli/agentloop/internal/config"
	"github.com/guettli/agentloop/internal/k8s"
	"github.com/guettli/agentloop/internal/lock"
	"github.com/guettli/agentloop/internal/loop"
	"github.com/guettli/agentloop/internal/meta"
	"github.com/guettli/agentloop/internal/webui/apiv1"
)

// Developer takeover of an issue (#1516 B3): the web UI side. The loop side,
// what a hold blocks and how a handback reaches the agent, is in
// internal/loop/devhold.go.

// maxHandbackMessage bounds the handback message that goes into the prompt.
const maxHandbackMessage = 20000

// takeoverMeta returns the issue's meta store, answering 404 when the loop
// has never seen the issue.
func (h *apiHandler) takeoverMeta(w http.ResponseWriter, loopName string, number int) (*meta.Store, bool) {
	dir := issueMetaDir(h.s.cfg.Data.DataDir, loopName, number)
	if _, err := os.Stat(dir); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			writeJSONError(w, http.StatusNotFound, fmt.Sprintf("issue %d not found in loop %q", number, loopName))
			return nil, false
		}
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return nil, false
	}
	return meta.New(dir), true
}

// GetIssueTakeover reports whether a developer has the issue.
func (h *apiHandler) GetIssueTakeover(w http.ResponseWriter, r *http.Request, loopName apiv1.LoopName, number apiv1.IssueNumber) {
	st, ok := h.takeoverMeta(w, loopName, int(number))
	if !ok {
		return
	}
	hold, err := loop.ReadDevHold(st)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	handback, err := loop.ReadDevHandback(st)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	var out apiv1.IssueTakeoverState
	if hold != nil {
		v := toAPIDevHold(*hold)
		out.Hold = &v
	}
	if handback != nil {
		v := toAPIDevHandback(*handback)
		out.Handback = &v
	}
	writeJSON(w, http.StatusOK, out)
}

// TakeOverIssue pauses the agent on the issue and creates a workspace on its
// PR branch for the caller.
func (h *apiHandler) TakeOverIssue(w http.ResponseWriter, r *http.Request, loopName apiv1.LoopName, number apiv1.IssueNumber) {
	n := int(number)
	if !h.workspaceRepo(w, r, loopName) {
		return
	}
	repo, err := h.s.cfg.ConfigDB.LoadOne(r.Context(), loopName)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	st, ok := h.takeoverMeta(w, loopName, n)
	if !ok {
		return
	}
	h.s.takeoverMu.Lock()
	defer h.s.takeoverMu.Unlock()

	if hold, err := loop.ReadDevHold(st); err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	} else if hold != nil {
		writeJSONErrorCode(w, http.StatusConflict, fmt.Sprintf("%s has already taken this issue over", hold.Owner), "taken-over")
		return
	}
	metaDir := issueMetaDir(h.s.cfg.Data.DataDir, loopName, n)
	if refused := h.takeoverRefusal(loopName, n, metaDir, repo.Prompts); refused != "" {
		writeJSONErrorCode(w, http.StatusConflict, refused, "not-takeoverable")
		return
	}
	prNum, _ := readPRMeta(st, "code-pr-number", "code-pr-url")
	pr, refused := h.takeoverPR(loopName, repo.Config, n, prNum)
	if refused != "" {
		writeJSONErrorCode(w, http.StatusConflict, refused, "no-open-pr")
		return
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

	// The hold goes in first, so the loop stops touching the issue while the
	// workspace is created. Under the issue gate no dispatch can start while
	// the run check and the hold write happen, and one that just started
	// (its lock file not written yet) shows up as a recent dispatch.
	hold := loop.DevHold{Owner: user, Branch: pr.HeadBranch, HeadSHA: pr.HeadSHA, Since: h.s.now()}
	err = loop.WithIssueGate(loopName, n, func(lastDispatch time.Time) error {
		if running, err := agentRunPresent(metaDir); err != nil {
			return err
		} else if running || time.Since(lastDispatch) < recentDispatch {
			return errAgentRunning
		}
		return loop.WriteDevHold(st, hold)
	})
	if errors.Is(err, errAgentRunning) {
		writeJSONErrorCode(w, http.StatusConflict, "an agent run is active on this issue; try again when it has finished", "not-takeoverable")
		return
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	release := func() {
		if err := st.Delete(loop.DevHoldKey); err != nil {
			slog.ErrorContext(r.Context(), "release developer hold", "component", "webui", "loop", loopName, "issue", n, "err", err)
		}
	}
	req := k8s.WorkspaceRequest{Branch: pr.HeadBranch, Owner: user, SSHKeys: keys}
	if u, tok := h.s.workspaceGitURL(loopName), h.s.mintWorkspaceGitToken(loopName, h.s.now()); u != "" && tok != "" {
		req.GitURL, req.GitToken = u, tok
	}
	ws, err := h.s.cfg.Workspaces.Create(r.Context(), loopName, req)
	if err != nil {
		release()
		switch {
		case errors.Is(err, k8s.ErrInvalidBranch):
			writeJSONErrorCode(w, http.StatusConflict, err.Error(), "not-takeoverable")
		case errors.Is(err, k8s.ErrWorkspacesNotReady):
			writeJSONErrorCode(w, http.StatusConflict, "the loop's workspace pool is not set up yet; try again after the loop's next tick", "not-takeoverable")
		default:
			slog.ErrorContext(r.Context(), "create takeover workspace", "component", "webui", "loop", loopName, "issue", n, "err", err)
			writeJSONError(w, http.StatusBadGateway, workspaceBackendError)
		}
		return
	}
	hold.Workspace = ws.Name
	if err := loop.WriteDevHold(st, hold); err != nil {
		// The hold without the workspace name still holds; only the handback
		// cannot offer to delete the workspace.
		slog.ErrorContext(r.Context(), "record takeover workspace", "component", "webui", "loop", loopName, "issue", n, "err", err)
	}
	slog.InfoContext(r.Context(), "issue taken over by a developer", "component", "webui",
		"loop", loopName, "issue", n, "by", user, "branch", pr.HeadBranch, "workspace", ws.Name)
	h.notifyActivity(loopName, n)
	writeJSON(w, http.StatusCreated, apiv1.IssueTakeover{Hold: toAPIDevHold(hold), Workspace: toAPIWorkspace(*ws)})
}

// takeoverRefusal says why the issue cannot be taken over now, or "". Only an
// issue whose agent finished cleanly qualifies: such a run saved its session
// without a code delta, so the resumed run cannot replay stale agent edits
// over the developer's commits (internal/loop/devhold.go).
func (h *apiHandler) takeoverRefusal(loopName string, n int, metaDir string, prompts []*config.Prompt) string {
	if running, err := agentRunPresent(metaDir); err != nil {
		return "cannot read the issue's agent lock: " + err.Error()
	} else if running {
		return "an agent run is active on this issue; try again when it has finished"
	}
	if h.s.cfg.Data.IssueMirror == nil {
		return "the issue's labels are unknown (no forge mirror)"
	}
	row := h.s.cfg.Data.IssueMirror(loopName, n, false)
	if !row.OK {
		return "the issue's labels are unknown (not mirrored yet)"
	}
	if row.State == "closed" {
		return "the issue is closed"
	}
	if slices.Contains(row.Labels, loop.SupervisorLabel) {
		return "the issue is escalated (" + loop.SupervisorLabel + ")"
	}
	// The handback reaches the agent through the PR-feedback poll of the
	// prompt whose output label the issue carries, so that is the one state
	// a takeover starts from: the agent finished, its PR is open.
	for _, p := range prompts {
		if p.OutputLabel != "" && slices.Contains(row.Labels, p.OutputLabel) && !p.UpdateIssueBody && p.MaxPRFeedback > 0 {
			return ""
		}
	}
	return "the agent is not done with this issue: a takeover starts from a code prompt's output label (agent finished, PR open, PR feedback enabled)"
}

// recentDispatch is how long after a dispatch a takeover still assumes the
// run is starting, before its lock file shows it.
const recentDispatch = time.Minute

var errAgentRunning = errors.New("agent run active")

// agentRunPresent reports whether the issue's agent lock says a run is in
// flight. In Kubernetes mode the lock names the worker Job and carries no
// PID, so it cannot be probed: present means running (the loop removes it
// when the run is finished). Only a local-mode lock with a dead PID is stale.
func agentRunPresent(metaDir string) (bool, error) {
	info, ok, err := lock.Read(filepath.Join(metaDir, "agent.lock"))
	if err != nil || !ok {
		return false, err
	}
	return lock.Running(info), nil
}

// takeoverPR returns the issue's open code PR, or why there is none.
func (h *apiHandler) takeoverPR(loopName string, cfg *config.Config, n, prNum int) (PRInfo, string) {
	if prNum <= 0 {
		return PRInfo{}, "the issue has no code PR yet"
	}
	if h.s.cfg.Data.PRLookup == nil || h.s.cfg.Data.PRState == nil {
		return PRInfo{}, "the PR's state is unknown (no forge mirror)"
	}
	if state, ok := h.s.cfg.Data.PRState(loopName, prNum); !ok || state != "open" {
		return PRInfo{}, fmt.Sprintf("the issue's code PR #%d is not open", prNum)
	}
	pr, ok := h.s.cfg.Data.PRLookup(loopName, prNum)
	if !ok || pr.HeadBranch == "" {
		return PRInfo{}, fmt.Sprintf("the issue's code PR #%d is not mirrored yet", prNum)
	}
	if !strings.HasPrefix(pr.HeadBranch, fmt.Sprintf("issue-%d-", n)) {
		return PRInfo{}, fmt.Sprintf("PR #%d's branch %q is not this issue's agent branch", prNum, pr.HeadBranch)
	}
	if why := strangerPR(h.s.cfg.Data.PRLookup, cfg, loopName, prNum); why != "" {
		return PRInfo{}, why
	}
	return pr, ""
}

// HandBackIssue ends the takeover; the loop resumes the agent's session.
func (h *apiHandler) HandBackIssue(w http.ResponseWriter, r *http.Request, loopName apiv1.LoopName, number apiv1.IssueNumber) {
	n := int(number)
	var body apiv1.IssueHandbackRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4*maxHandbackMessage)).Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return
	}
	msg := ""
	if body.Message != nil {
		msg = strings.TrimSpace(*body.Message)
	}
	if len(msg) > maxHandbackMessage {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("message is longer than %d bytes", maxHandbackMessage))
		return
	}
	st, ok := h.takeoverMeta(w, loopName, n)
	if !ok {
		return
	}
	h.s.takeoverMu.Lock()
	defer h.s.takeoverMu.Unlock()

	hold, err := loop.ReadDevHold(st)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if hold == nil {
		writeJSONErrorCode(w, http.StatusConflict, "no developer has taken this issue over", "not-taken-over")
		return
	}
	user, _ := h.s.authenticatedUser(r)
	hb := loop.DevHandback{By: user, At: h.s.now(), Since: hold.Since, Branch: hold.Branch, FromSHA: hold.HeadSHA, Message: msg}
	// An earlier handback the agent has not received yet (taken over again
	// before the loop delivered it): the agent gets both as one.
	if prev, err := loop.ReadDevHandback(st); err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	} else if prev != nil {
		hb.Since, hb.FromSHA = prev.Since, prev.FromSHA
		if prev.Message != "" {
			hb.Message = strings.TrimSpace(prev.Message + "\n\n" + msg)
		}
	}
	// Handback before releasing the hold: a crash in between leaves the issue
	// held with the handback recorded, and a second handback merges.
	if err := loop.WriteDevHandback(st, hb); err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err := st.Delete(loop.DevHoldKey); err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	slog.InfoContext(r.Context(), "issue handed back to the agent", "component", "webui",
		"loop", loopName, "issue", n, "by", user, "takenOverBy", hold.Owner, "workspace", hold.Workspace)
	// Only the takeover's owner may delete its workspace; anyone with act may
	// hand the issue back (e.g. when the owner is away).
	if body.DeleteWorkspace != nil && *body.DeleteWorkspace && hold.Workspace != "" && h.s.cfg.Workspaces != nil && user == hold.Owner {
		if err := h.s.cfg.Workspaces.Delete(r.Context(), loopName, hold.Workspace); err != nil && !errors.Is(err, k8s.ErrWorkspaceNotFound) {
			slog.ErrorContext(r.Context(), "delete takeover workspace", "component", "webui", "loop", loopName, "issue", n, "workspace", hold.Workspace, "err", err)
		}
	}
	h.notifyActivity(loopName, n)
	writeJSON(w, http.StatusAccepted, toAPIDevHandback(hb))
}

func toAPIDevHold(h loop.DevHold) apiv1.DevHold {
	return apiv1.DevHold{Owner: h.Owner, Workspace: strPtrOrNil(h.Workspace), Branch: h.Branch, HeadSha: strPtrOrNil(h.HeadSHA), Since: h.Since}
}

func toAPIDevHandback(h loop.DevHandback) apiv1.DevHandback {
	return apiv1.DevHandback{By: h.By, At: h.At, Since: h.Since, Branch: h.Branch,
		FromSha: strPtrOrNil(h.FromSHA), ToSha: strPtrOrNil(h.ToSHA), Message: strPtrOrNil(h.Message)}
}
