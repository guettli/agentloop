package webui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"strings"

	forges "github.com/git-pkgs/forge"

	"github.com/guettli/agentloop/internal/config"
	"github.com/guettli/agentloop/internal/loop"
	"github.com/guettli/agentloop/internal/tracker"
	"github.com/guettli/agentloop/internal/webui/apiv1"
	"github.com/guettli/agentloop/internal/webui/store"
)

// codeForgeNotConnected is the machine-readable Error.code returned when a
// caller has not connected a forge identity. The SPA branches on it to open the
// connect-token panel rather than parsing the human message.
const codeForgeNotConnected = "forge-not-connected"

// codeIssueClosed is the machine-readable Error.code returned when a mutating
// action is rejected because the mirror reports the issue as closed on the
// forge. The SPA reloads the issue and swaps the Actions card for the Reopen
// button — a closed issue only exposes Reopen (issue #960).
const codeIssueClosed = "issue-closed"

// ForgeActor is the slice of tracker.Tracker the action endpoints need to drive
// a forge as a specific user. tracker.Client satisfies it; tests pass a fake so
// no network is touched.
type ForgeActor interface {
	GetIssue(ctx context.Context, number int) (forges.Issue, error)
	SetLabels(ctx context.Context, number int, labels []string) error
	CreateComment(ctx context.Context, number int, body string) error
	CreateIssue(ctx context.Context, title, body string, labels []string) (forges.Issue, error)
	MergePR(ctx context.Context, number int, method, sha string) error
	CloseIssue(ctx context.Context, number int) error
	ClosePR(ctx context.Context, number int) error
	ReopenIssue(ctx context.Context, number int) error
}

// ForgeClientFactory builds a ForgeActor bound to repoURL, authenticating with
// the caller's decrypted PAT. credential names that PAT for the forge-request
// logs (tracker.WithCredential).
type ForgeClientFactory func(ctx context.Context, repoURL, token, credential string) (ForgeActor, error)

// defaultForgeClientFactory wraps tracker.NewWithToken so production code talks
// to a real forge. Installed by New when Config.NewForgeClient is nil.
func defaultForgeClientFactory(ctx context.Context, repoURL, token, credential string) (ForgeActor, error) {
	return tracker.NewWithToken(ctx, repoURL, token, tracker.WithCredential(credential))
}

// forgeContext bundles everything an action handler needs after authentication,
// identity lookup and authorization have all passed: a forge client acting as
// the user, the repo's parsed config, and the user's identity record.
type forgeContext struct {
	client   ForgeActor
	repo     *config.Repo
	identity *store.ForgeIdentity
}

// forgeClientFor resolves the request to a forgeContext or writes the
// appropriate error response and returns ok=false. It enforces the full action
// trust boundary in one place:
//   - the loop must exist (404),
//   - the caller must have a connected forge identity (409 forge-not-connected),
//   - the identity's resolved forge login must appear in the loop's configured
//     usernames (403),
//   - the stored PAT must decrypt (500 — a key rotation surfaces here).
func (h *apiHandler) forgeClientFor(w http.ResponseWriter, r *http.Request, loopName string) (*forgeContext, bool) {
	username, ok := h.authenticatedUser(r)
	if !ok {
		writeJSONError(w, http.StatusUnauthorized, "unauthorized")
		return nil, false
	}
	repo, err := h.s.cfg.Data.FindRepo(loopName)
	if errors.Is(err, fs.ErrNotExist) {
		writeJSONError(w, http.StatusNotFound, fmt.Sprintf("loop %q not found", loopName))
		return nil, false
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return nil, false
	}
	fi, ok, err := h.s.cfg.Store.GetForgeIdentity(username)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return nil, false
	}
	if !ok {
		writeJSONErrorCode(w, http.StatusConflict, "connect a forge account before acting on issues", codeForgeNotConnected)
		return nil, false
	}
	if !authorizedLogin(repo.Config, fi.Login) {
		writeJSONError(w, http.StatusForbidden,
			fmt.Sprintf("forge user %q is not in loop %q's usernames allowlist", fi.Login, loopName))
		return nil, false
	}
	if len(h.s.cfg.TokenEncKey) == 0 {
		writeJSONError(w, http.StatusInternalServerError, "server has no token encryption key configured")
		return nil, false
	}
	token, err := store.DecryptToken(h.s.cfg.TokenEncKey, fi.TokenEnc)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "stored forge token could not be decrypted; reconnect your forge account")
		return nil, false
	}
	client, err := h.s.cfg.NewForgeClient(r.Context(), repo.Config.RepoURL, token, personalCredential(fi))
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, "could not reach the forge as "+personalCredential(fi)+": "+err.Error())
		return nil, false
	}
	client = &rejectionRecordingActor{ForgeActor: client, s: h.s, identity: fi}
	return &forgeContext{client: client, repo: repo, identity: fi}, true
}

// personalCredential names fi's PAT in forge-request logs and in action
// errors, so neither reads like the daemon's shared token failed.
func personalCredential(fi *store.ForgeIdentity) string {
	return fmt.Sprintf("personal %s token of %s", fi.Domain, fi.Login)
}

// forgeError is the message for a failed forge call made with the caller's
// PAT. A bare "post comment on forge: 401 Bad credentials" sat under a banner
// about the shared token's expiry and sent the debugging the wrong way
// (a dashboard comment on guettli/sharedinbox#1201 failed because the user's
// own PAT was revoked), so it names the token and, on a 401, what to do.
func (fc *forgeContext) forgeError(action string, err error) string {
	msg := fmt.Sprintf("%s on forge as %s: %v", action, personalCredential(fc.identity), err)
	if isForgeAuthRejected(err) {
		msg += " (your token was rejected; reconnect it)"
	}
	return msg
}

// authorizedLogin reports whether login is allowed to drive actions on the
// loop. It checks the human usernames allowlist — the same trust boundary the
// loop applies to actionable feedback authors.
// strangerPR returns why PR prNum must not be acted on as the issue's code PR,
// or "" when it may: its mirrored author is known and not on the loop's
// allowlist (guettli/agentloop#1596). The recorded code-PR number may predate
// the author check, so the Web UI re-checks rather than trusting it. An
// unknown author (no mirror, or a row not yet backfilled) is let through: the
// loop no longer records a stranger's PR, and the human pressing the button
// sees the PR it links to.
func strangerPR(lookup func(string, int) (PRInfo, bool), cfg *config.Config, loopName string, prNum int) string {
	if lookup == nil {
		return ""
	}
	pr, ok := lookup(loopName, prNum)
	if !ok || pr.Author == "" || cfg.AllowsLogin(pr.Author) {
		return ""
	}
	return fmt.Sprintf("PR #%d was opened by %s, who is not on this loop's allowlist, so it is not this issue's code PR", prNum, pr.Author)
}

func authorizedLogin(cfg *config.Config, login string) bool {
	for _, u := range cfg.Usernames {
		if strings.EqualFold(u, login) {
			return true
		}
	}
	return false
}

// TransitionIssue replaces the issue's loop/* label so it enters the named
// prompt's input state — the button form of a manual relabel.
func (h *apiHandler) TransitionIssue(w http.ResponseWriter, r *http.Request, loopName apiv1.LoopName, number apiv1.IssueNumber) {
	var body apiv1.IssueTransitionRequest
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return
	}
	to := strings.TrimSpace(body.To)
	if to == "" {
		writeJSONError(w, http.StatusBadRequest, "to is required")
		return
	}
	fc, ok := h.forgeClientFor(w, r, loopName)
	if !ok {
		return
	}
	if !h.checkIssueOpen(w, loopName, int(number)) {
		return
	}
	target := inputLabelForPrompt(fc.repo, to)
	if target == "" {
		writeJSONError(w, http.StatusBadRequest,
			fmt.Sprintf("%q does not name a prompt on loop %q", to, loopName))
		return
	}
	issue, ok := h.getIssueOrError(w, r, fc, int(number), loopName)
	if !ok {
		return
	}
	newLabels := withLoopLabel(issue, target)
	if err := fc.client.SetLabels(r.Context(), int(number), newLabels); err != nil {
		writeJSONError(w, http.StatusBadGateway, fc.forgeError("set labels", err))
		return
	}
	h.applyMirrorLabels(loopName, int(number), newLabels)
	h.markIdentityUsed(fc.identity)
	h.notifyActivity(loopName, int(number))
	w.WriteHeader(http.StatusNoContent)
}

// MarkIssueUrgent adds the Urgent label so the issue jumps the queue.
func (h *apiHandler) MarkIssueUrgent(w http.ResponseWriter, r *http.Request, loopName apiv1.LoopName, number apiv1.IssueNumber) {
	h.toggleUrgent(w, r, loopName, number, true)
}

// ClearIssueUrgent removes the Urgent label.
func (h *apiHandler) ClearIssueUrgent(w http.ResponseWriter, r *http.Request, loopName apiv1.LoopName, number apiv1.IssueNumber) {
	h.toggleUrgent(w, r, loopName, number, false)
}

// ClearIssueSupervisor removes the NeedSupervisor label so the loop can resume.
func (h *apiHandler) ClearIssueSupervisor(w http.ResponseWriter, r *http.Request, loopName apiv1.LoopName, number apiv1.IssueNumber) {
	fc, ok := h.forgeClientFor(w, r, loopName)
	if !ok {
		return
	}
	if !h.checkIssueOpen(w, loopName, int(number)) {
		return
	}
	issue, ok := h.getIssueOrError(w, r, fc, int(number), loopName)
	if !ok {
		return
	}
	labels := removeLabel(labelNames(issue), loop.SupervisorLabel)
	if err := fc.client.SetLabels(r.Context(), int(number), labels); err != nil {
		writeJSONError(w, http.StatusBadGateway, fc.forgeError("set labels", err))
		return
	}
	h.applyMirrorLabels(loopName, int(number), labels)
	h.markIdentityUsed(fc.identity)
	h.notifyActivity(loopName, int(number))
	w.WriteHeader(http.StatusNoContent)
}

func (h *apiHandler) toggleUrgent(w http.ResponseWriter, r *http.Request, loopName apiv1.LoopName, number apiv1.IssueNumber, urgent bool) {
	fc, ok := h.forgeClientFor(w, r, loopName)
	if !ok {
		return
	}
	if !h.checkIssueOpen(w, loopName, int(number)) {
		return
	}
	issue, ok := h.getIssueOrError(w, r, fc, int(number), loopName)
	if !ok {
		return
	}
	labels := labelNames(issue)
	if urgent {
		labels = addLabel(labels, loop.UrgentLabel)
	} else {
		labels = removeLabel(labels, loop.UrgentLabel)
	}
	if err := fc.client.SetLabels(r.Context(), int(number), labels); err != nil {
		writeJSONError(w, http.StatusBadGateway, fc.forgeError("set labels", err))
		return
	}
	h.applyMirrorLabels(loopName, int(number), labels)
	h.markIdentityUsed(fc.identity)
	h.notifyActivity(loopName, int(number))
	w.WriteHeader(http.StatusNoContent)
}

// MarkIssueAutomerge opts the issue in to auto-merge by adding the owning
// prompt's AutoMergeLabel — the marker the auto-merge scan looks for once CI
// is green and the PR is mergeable. Guides an operator through the standard
// "code is done, please merge" hand-off without hunting for the label name.
func (h *apiHandler) MarkIssueAutomerge(w http.ResponseWriter, r *http.Request, loopName apiv1.LoopName, number apiv1.IssueNumber) {
	h.toggleAutomerge(w, r, loopName, number, true)
}

// ClearIssueAutomerge undoes the opt-in by removing the same label. Symmetric
// with the mark endpoint so an operator who changed their mind can back out
// without opening the forge UI.
func (h *apiHandler) ClearIssueAutomerge(w http.ResponseWriter, r *http.Request, loopName apiv1.LoopName, number apiv1.IssueNumber) {
	h.toggleAutomerge(w, r, loopName, number, false)
}

func (h *apiHandler) toggleAutomerge(w http.ResponseWriter, r *http.Request, loopName apiv1.LoopName, number apiv1.IssueNumber, on bool) {
	fc, ok := h.forgeClientFor(w, r, loopName)
	if !ok {
		return
	}
	if !h.checkIssueOpen(w, loopName, int(number)) {
		return
	}
	issue, ok := h.getIssueOrError(w, r, fc, int(number), loopName)
	if !ok {
		return
	}
	label := autoMergeLabelForIssue(fc.repo, issue)
	if label == "" {
		writeJSONError(w, http.StatusBadRequest,
			fmt.Sprintf("no autoMergeLabel configured for the prompt owning issue %d in loop %q", number, loopName))
		return
	}
	labels := labelNames(issue)
	if on {
		labels = addLabel(labels, label)
	} else {
		labels = removeLabel(labels, label)
	}
	if err := fc.client.SetLabels(r.Context(), int(number), labels); err != nil {
		writeJSONError(w, http.StatusBadGateway, fc.forgeError("set labels", err))
		return
	}
	h.applyMirrorLabels(loopName, int(number), labels)
	h.markIdentityUsed(fc.identity)
	h.notifyActivity(loopName, int(number))
	w.WriteHeader(http.StatusNoContent)
}

// planInputLabel is the loop/* label a freshly-created issue starts with so the
// loop picks it up and runs the planning step — the same InputLabel the default
// plan prompt selects on. Human-filed issues normally enter here too.
const planInputLabel = "loop/plan"

// CreateLoopIssue opens a new issue on the loop's forge repository as the
// caller's forge user and labels it loop/plan so the loop runs the planning
// step. This is the direct issue-creation path behind the Web UI's "New issue"
// buttons — it never routes through the repo chat (issue #1061).
func (h *apiHandler) CreateLoopIssue(w http.ResponseWriter, r *http.Request, loopName apiv1.LoopName) {
	var body apiv1.CreateIssueRequest
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return
	}
	title := strings.TrimSpace(body.Title)
	if title == "" {
		writeJSONError(w, http.StatusBadRequest, "issue title is required")
		return
	}
	issueBody := ""
	if body.Body != nil {
		issueBody = *body.Body
	}
	fc, ok := h.forgeClientFor(w, r, loopName)
	if !ok {
		return
	}
	issue, err := fc.client.CreateIssue(r.Context(), title, issueBody, []string{planInputLabel})
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, fc.forgeError("create issue", err))
		return
	}
	h.markIdentityUsed(fc.identity)
	h.notifyActivity(loopName, issue.Number)
	writeJSON(w, http.StatusCreated, apiv1.CreatedIssueView{
		Number: int32(issue.Number),
		Url:    issue.HTMLURL,
	})
}

// CommentOnIssue posts a comment as the caller's forge user and broadcasts a
// feedback-received SSE event so open tabs show the agent was nudged.
func (h *apiHandler) CommentOnIssue(w http.ResponseWriter, r *http.Request, loopName apiv1.LoopName, number apiv1.IssueNumber) {
	var body apiv1.IssueCommentRequest
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return
	}
	if strings.TrimSpace(body.Body) == "" {
		writeJSONError(w, http.StatusBadRequest, "comment body is required")
		return
	}
	fc, ok := h.forgeClientFor(w, r, loopName)
	if !ok {
		return
	}
	if err := fc.client.CreateComment(r.Context(), int(number), body.Body); err != nil {
		writeJSONError(w, http.StatusBadGateway, fc.forgeError("post comment", err))
		return
	}
	h.markIdentityUsed(fc.identity)
	h.notifyActivity(loopName, int(number))
	_ = h.s.broker.Publish(EventFeedback, apiv1.FeedbackReceived{Loop: loopName, Number: number})
	w.WriteHeader(http.StatusAccepted)
}

// MergeIssuePR presses Merge on the issue's code PR via the forge, so a
// reviewer can complete the merge from the Web UI when the issue is not
// opted in to auto-merge (issue #921). The code PR number is read from the
// per-issue meta (populated by the loop when it discovers the PR). The
// merge method is taken from the prompt that runs this loop's coding step —
// resolved by matching the issue's `loop/*` label to a prompt's InputLabel
// / InProcessLabel / OutputLabel — so branch-protection rules and required
// checks are honoured the same way as automerge.
func (h *apiHandler) MergeIssuePR(w http.ResponseWriter, r *http.Request, loopName apiv1.LoopName, number apiv1.IssueNumber) {
	fc, ok := h.forgeClientFor(w, r, loopName)
	if !ok {
		return
	}
	if !h.checkIssueOpen(w, loopName, int(number)) {
		return
	}
	view, err := h.s.cfg.Data.Issue(loopName, int(number), h.s.now())
	if errors.Is(err, fs.ErrNotExist) {
		writeJSONError(w, http.StatusNotFound, fmt.Sprintf("issue %d not found in loop %q", number, loopName))
		return
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if view.CodePRNumber <= 0 {
		writeJSONError(w, http.StatusBadRequest,
			fmt.Sprintf("issue %d has no known code PR to merge", number))
		return
	}
	if why := strangerPR(h.s.cfg.Data.PRLookup, fc.repo.Config, loopName, view.CodePRNumber); why != "" {
		writeJSONErrorCode(w, http.StatusConflict, why, "pr-author-not-allowed")
		return
	}
	method := mergeMethodFor(fc.repo, view.Labels)
	// Unpinned (sha ""): a human pressing Merge merges what the forge shows.
	if err := fc.client.MergePR(r.Context(), view.CodePRNumber, method, ""); err != nil {
		writeJSONError(w, http.StatusBadGateway, fc.forgeError("merge PR", err))
		return
	}
	// The PR has merged, so the issue is done. Close it ourselves and write the
	// closed state through to the mirror — symmetric with ReopenIssue's "open"
	// write-through — so the SPA's post-action reload immediately swaps the
	// merge/auto-merge card for the Reopen button rather than waiting a loop
	// tick (issue #1021). agentloop owns this terminal transition rather than
	// relying on the forge's "Closes #N" auto-close, which Forgejo/Gitea do not
	// fire reliably (mirrors the loop's closeMergedIssue).
	//
	// Both steps are best-effort: the merge already landed on the forge, so a
	// failure here must not surface as a request error. The loop's idempotent
	// closeMergedIssue reconciles a stranded issue on its next tick, and the
	// mirror is only written through once the forge close has succeeded so it
	// never reports a closed state the forge would flip back on resync.
	note := fmt.Sprintf("agentloop: closing this issue — its pull request (PR #%d) has been merged.", view.CodePRNumber)
	if err := fc.client.CreateComment(r.Context(), int(number), note); err != nil {
		slog.WarnContext(r.Context(), "merge succeeded but close comment failed",
			"component", "webui", "loop", loopName, "issue", int(number), "err", err)
	}
	if err := fc.client.CloseIssue(r.Context(), int(number)); err != nil {
		slog.WarnContext(r.Context(), "merge succeeded but close issue failed",
			"component", "webui", "loop", loopName, "issue", int(number), "err", err)
	} else {
		h.applyMirrorIssueState(loopName, int(number), "closed")
	}
	h.markIdentityUsed(fc.identity)
	h.notifyActivity(loopName, int(number))
	w.WriteHeader(http.StatusNoContent)
}

// AbandonIssue strips any loop/* label so the loop stops working the issue.
func (h *apiHandler) AbandonIssue(w http.ResponseWriter, r *http.Request, loopName apiv1.LoopName, number apiv1.IssueNumber) {
	fc, ok := h.forgeClientFor(w, r, loopName)
	if !ok {
		return
	}
	if !h.checkIssueOpen(w, loopName, int(number)) {
		return
	}
	issue, ok := h.getIssueOrError(w, r, fc, int(number), loopName)
	if !ok {
		return
	}
	newLabels := withLoopLabel(issue, "")
	if err := fc.client.SetLabels(r.Context(), int(number), newLabels); err != nil {
		writeJSONError(w, http.StatusBadGateway, fc.forgeError("set labels", err))
		return
	}
	h.applyMirrorLabels(loopName, int(number), newLabels)
	h.markIdentityUsed(fc.identity)
	h.notifyActivity(loopName, int(number))
	w.WriteHeader(http.StatusNoContent)
}

// ReopenIssue reopens a closed issue on the forge so the loop can act on it
// again. The Web UI hides Move-to-state / Mark urgent / Abandon on a closed
// issue and offers Reopen instead — the loop skips closed issues, so those
// actions are no-ops until the issue reopens (issue #960).
func (h *apiHandler) ReopenIssue(w http.ResponseWriter, r *http.Request, loopName apiv1.LoopName, number apiv1.IssueNumber) {
	fc, ok := h.forgeClientFor(w, r, loopName)
	if !ok {
		return
	}
	if err := fc.client.ReopenIssue(r.Context(), int(number)); err != nil {
		writeJSONError(w, http.StatusBadGateway, fc.forgeError("reopen issue", err))
		return
	}
	h.applyMirrorIssueState(loopName, int(number), "open")
	h.markIdentityUsed(fc.identity)
	h.notifyActivity(loopName, int(number))
	w.WriteHeader(http.StatusNoContent)
}

// CloseIssue closes an issue on the forge and, if the loop has discovered a
// plan and/or code PR for it, closes those pull requests too — driven by the
// red "Close" button on the Web UI issue view. The PR numbers come from the
// per-issue view (populated by the loop when it opens/discovers a PR). Closing
// the PRs is best-effort: a PR that is already closed or that the forge rejects
// is logged but does not fail the request, so the issue still closes. On a
// successful close the "closed" state is written through to the mirror so the
// SPA's post-action reload swaps the Actions card for the Reopen button without
// waiting a loop tick — symmetric with the merge path (issue #960 / #1021).
func (h *apiHandler) CloseIssue(w http.ResponseWriter, r *http.Request, loopName apiv1.LoopName, number apiv1.IssueNumber) {
	fc, ok := h.forgeClientFor(w, r, loopName)
	if !ok {
		return
	}
	// Best-effort: close any plan/code PR the loop has recorded before closing
	// the issue itself. A missing view (fresh pod, `agentloop serve`) just means
	// no PRs to close — the issue close below is unaffected.
	if view, err := h.s.cfg.Data.Issue(loopName, int(number), h.s.now()); err == nil {
		for _, pr := range []int{view.PlanPRNumber, view.CodePRNumber} {
			if pr <= 0 {
				continue
			}
			if err := fc.client.ClosePR(r.Context(), pr); err != nil {
				slog.WarnContext(r.Context(), "close issue: closing PR failed",
					"component", "webui", "loop", loopName, "issue", int(number), "pr", pr, "err", err)
			}
		}
	}
	if err := fc.client.CloseIssue(r.Context(), int(number)); err != nil {
		writeJSONError(w, http.StatusBadGateway, fc.forgeError("close issue", err))
		return
	}
	h.applyMirrorIssueState(loopName, int(number), "closed")
	h.markIdentityUsed(fc.identity)
	h.notifyActivity(loopName, int(number))
	w.WriteHeader(http.StatusNoContent)
}

// checkIssueOpen rejects a mutating action when the forge mirror reports the
// issue as closed, so a stale tab does not fire an action against a closed
// issue that the loop would then ignore. Writes a 409 issue-closed and returns
// false; the caller must return without acting. Reads Data.IssueMirror rather
// than the forge to keep the extra round-trip off the happy path — the mirror
// is up-to-date within one poll window, and the SPA already re-hides the
// buttons on reload. When no mirror is wired (fresh pod, `agentloop serve`)
// the check is skipped so the pre-#960 behaviour is preserved.
func (h *apiHandler) checkIssueOpen(w http.ResponseWriter, loopName string, number int) bool {
	mirror := h.s.cfg.Data.IssueMirror
	if mirror == nil {
		return true
	}
	row := mirror(loopName, number, false)
	if !row.OK {
		return true
	}
	if row.State == "closed" {
		writeJSONErrorCode(w, http.StatusConflict,
			fmt.Sprintf("issue %d in loop %q is closed on the forge; reopen it first", number, loopName),
			codeIssueClosed)
		return false
	}
	return true
}

// applyMirrorIssueState write-throughs an issue-state change (open/closed)
// to the forge mirror so the acting client's next reload observes it without
// waiting for the periodic resync. Symmetric with applyMirrorLabels for the
// state field. No-op when no callback is wired.
func (h *apiHandler) applyMirrorIssueState(loop string, number int, state string) {
	if h.s.cfg.MirrorApplyIssueState != nil {
		h.s.cfg.MirrorApplyIssueState(loop, number, state)
	}
}

// getIssueOrError fetches the issue from the forge, mapping a not-found to 404.
func (h *apiHandler) getIssueOrError(w http.ResponseWriter, r *http.Request, fc *forgeContext, number int, loopName string) (forges.Issue, bool) {
	issue, err := fc.client.GetIssue(r.Context(), number)
	if errors.Is(err, forges.ErrNotFound) {
		writeJSONError(w, http.StatusNotFound, fmt.Sprintf("issue %d not found in loop %q", number, loopName))
		return forges.Issue{}, false
	}
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, fc.forgeError("read issue", err))
		return forges.Issue{}, false
	}
	return issue, true
}

// markIdentityUsed bumps LastUsedAt on the identity, best effort — a write
// failure here must not fail an action that already succeeded on the forge.
func (h *apiHandler) markIdentityUsed(fi *store.ForgeIdentity) {
	now := h.s.now()
	_, _ = h.s.cfg.Store.UpdateForgeIdentity(fi.Username, fi.TokenEnc, func(stored *store.ForgeIdentity) {
		stored.LastUsedAt = now
	})
}

// notifyActivity records a per-issue wake hint so the daemon prioritises this
// issue on the next tick (issue #448). No-op when the daemon did not wire a
// callback (e.g. `agentloop serve`).
func (h *apiHandler) notifyActivity(loop string, number int) {
	if h.s.cfg.OnIssueActivity != nil {
		h.s.cfg.OnIssueActivity(loop, number)
	}
}

// applyMirrorLabels write-throughs a just-issued label change to the forge
// mirror so the acting client's immediate reload observes the new state,
// rather than reading pre-change labels until the periodic resync catches up
// (issue #897). The per-user PAT forge client bypasses tracker.CachedClient's
// own write-through, so this is where the mirror learns about the change.
// No-op when no callback is wired (e.g. `agentloop serve`).
func (h *apiHandler) applyMirrorLabels(loop string, number int, labels []string) {
	if h.s.cfg.MirrorApplyLabels != nil {
		h.s.cfg.MirrorApplyLabels(loop, number, labels)
	}
}

// mergeMethodFor picks the forge merge method a manual merge should use for
// the given issue. Prompts carry the merge method they use for automerge; we
// reuse the prompt that owns the issue's current `loop/*` state so a manual
// merge from the UI honours the same branch-protection / squash-commit
// convention as automerge. Falls back to config.DefaultMergeMethod when the
// issue carries no loop label the repo recognises.
func mergeMethodFor(r *config.Repo, labels []string) string {
	labelSet := make(map[string]bool, len(labels))
	for _, l := range labels {
		labelSet[l] = true
	}
	for _, p := range r.Prompts {
		if labelSet[p.InputLabel] || labelSet[p.InProcessLabel] || labelSet[p.OutputLabel] {
			if p.MergeMethod != "" {
				return p.MergeMethod
			}
			return config.DefaultMergeMethod
		}
	}
	return config.DefaultMergeMethod
}

// inputLabelForPrompt returns the InputLabel of the prompt named name on the
// repo, or "" when no such prompt exists. A "loop/"-prefixed input label is
// also accepted directly so a caller can pass either the prompt name ("code")
// or the label itself ("loop/code").
func inputLabelForPrompt(r *config.Repo, name string) string {
	for _, p := range r.Prompts {
		if p.Name == name || p.InputLabel == name {
			return p.InputLabel
		}
	}
	return ""
}

// autoMergeLabelForIssue resolves the auto-merge marker for the prompt that
// currently owns the issue: it walks the repo's prompts looking for one whose
// state labels match the issue's loop/* label. Returns "" when no owning
// prompt has an autoMergeLabel configured — the caller surfaces that as a 400
// rather than silently no-oping.
func autoMergeLabelForIssue(r *config.Repo, issue forges.Issue) string {
	current := currentLoopLabel(issue)
	for _, p := range r.Prompts {
		if !promptOwnsLabel(p, current) {
			continue
		}
		return p.AutoMergeLabel
	}
	return ""
}

// currentLoopLabel returns the single loop/* label the issue carries, or ""
// when none is set. Mirrors the frontend's derivation so the two agree on
// which prompt "owns" the issue right now.
func currentLoopLabel(issue forges.Issue) string {
	for _, l := range issue.Labels {
		if isLoopLabel(l.Name) {
			return l.Name
		}
	}
	return ""
}

// promptOwnsLabel reports whether label is one of the state labels the prompt
// manages. Anything empty on the prompt side is treated as "not this prompt".
func promptOwnsLabel(p *config.Prompt, label string) bool {
	if label == "" {
		return false
	}
	switch label {
	case p.InputLabel, p.InProcessLabel, p.OutputLabel, p.QuestionsLabel, p.CIGateLabel:
		return true
	}
	return false
}

// --- label-set helpers (operate on forge label names) -----------------------
//
// These mirror internal/loop/labels.go but live here so the read-only webui
// package does not reach into the loop runner's unexported helpers. The
// loop/ namespace constant is the authoritative one from internal/config.

func labelNames(issue forges.Issue) []string {
	out := make([]string, 0, len(issue.Labels))
	for _, l := range issue.Labels {
		out = append(out, l.Name)
	}
	return out
}

func isLoopLabel(name string) bool {
	return strings.HasPrefix(name, config.LabelNamespace)
}

// withLoopLabel returns the label set so the issue carries exactly the single
// loop/ label target (or none when target is ""), preserving every non-loop
// label. This is the "move" the state machine performs.
func withLoopLabel(issue forges.Issue, target string) []string {
	var out []string
	for _, l := range issue.Labels {
		if isLoopLabel(l.Name) {
			continue
		}
		out = append(out, l.Name)
	}
	if target != "" {
		out = append(out, target)
	}
	return out
}

func addLabel(labels []string, name string) []string {
	for _, l := range labels {
		if l == name {
			return labels
		}
	}
	return append(labels, name)
}

func removeLabel(labels []string, name string) []string {
	out := labels[:0:0]
	for _, l := range labels {
		if l != name {
			out = append(out, l)
		}
	}
	return out
}
