package webui

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"

	forges "github.com/git-pkgs/forge"

	"github.com/guettli/agentloop/internal/webui/apiv1"
)

func TestTransitionHappyPath(t *testing.T) {
	s, ff, _ := newActionTestServer(t)
	connectForge(t, s, "alice", "alice")
	ff.issue = issueWithLabels(7, "loop/plan-done", "keep-me")

	w := authedAPI(t, s, http.MethodPost, "/api/v1/loops/demo/issues/7/transition", `{"to":"code"}`)
	if w.Code != http.StatusNoContent {
		t.Fatalf("status %d, want 204 — body=%s", w.Code, w.Body.String())
	}
	if len(ff.setLabels) != 1 {
		t.Fatalf("SetLabels called %d times, want 1", len(ff.setLabels))
	}
	got := ff.setLabels[0]
	if !sameSet(got, []string{"keep-me", "loop/code"}) {
		t.Errorf("labels = %v, want [keep-me loop/code]", got)
	}
	// The per-user PAT, not the bot token, was used to build the client.
	if ff.gotToken != "agl_user_pat" {
		t.Errorf("forge client built with token %q, want agl_user_pat", ff.gotToken)
	}
}

func TestTransitionInvalidTarget(t *testing.T) {
	s, ff, _ := newActionTestServer(t)
	connectForge(t, s, "alice", "alice")
	ff.issue = issueWithLabels(7, "loop/plan-done")
	w := authedAPI(t, s, http.MethodPost, "/api/v1/loops/demo/issues/7/transition", `{"to":"nope"}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status %d, want 400 — body=%s", w.Code, w.Body.String())
	}
	if len(ff.setLabels) != 0 {
		t.Errorf("SetLabels should not be called on invalid target")
	}
}

func TestTransitionNoForgeConnected(t *testing.T) {
	s, _, _ := newActionTestServer(t)
	// No connectForge — alice has no identity.
	w := authedAPI(t, s, http.MethodPost, "/api/v1/loops/demo/issues/7/transition", `{"to":"code"}`)
	if w.Code != http.StatusConflict {
		t.Fatalf("status %d, want 409 — body=%s", w.Code, w.Body.String())
	}
	var e apiv1.Error
	decode(t, w, &e)
	if e.Code == nil || *e.Code != "forge-not-connected" {
		t.Errorf("code = %v, want forge-not-connected", e.Code)
	}
}

func TestActionForbiddenWhenLoginNotAllowed(t *testing.T) {
	s, ff, _ := newActionTestServer(t)
	// alice's forge login resolves to "mallory", who is NOT in usernames.
	connectForge(t, s, "alice", "mallory")
	ff.issue = issueWithLabels(7, "loop/plan-done")
	w := authedAPI(t, s, http.MethodPost, "/api/v1/loops/demo/issues/7/transition", `{"to":"code"}`)
	if w.Code != http.StatusForbidden {
		t.Fatalf("status %d, want 403 — body=%s", w.Code, w.Body.String())
	}
	if len(ff.setLabels) != 0 {
		t.Errorf("SetLabels must not run for an unauthorized login")
	}
}

func TestActionUnknownLoop(t *testing.T) {
	s, _, _ := newActionTestServer(t)
	connectForge(t, s, "alice", "alice")
	w := authedAPI(t, s, http.MethodPost, "/api/v1/loops/ghost/issues/7/transition", `{"to":"code"}`)
	if w.Code != http.StatusNotFound {
		t.Fatalf("status %d, want 404 — body=%s", w.Code, w.Body.String())
	}
}

func TestMarkAndClearUrgent(t *testing.T) {
	s, ff, _ := newActionTestServer(t)
	connectForge(t, s, "alice", "alice")
	ff.issue = issueWithLabels(7, "loop/code")

	w := authedAPI(t, s, http.MethodPost, "/api/v1/loops/demo/issues/7/urgent", "")
	if w.Code != http.StatusNoContent {
		t.Fatalf("mark urgent status %d — body=%s", w.Code, w.Body.String())
	}
	if !sameSet(ff.setLabels[0], []string{"loop/code", "Urgent"}) {
		t.Errorf("mark labels = %v", ff.setLabels[0])
	}

	// Now clear from an issue that carries Urgent.
	ff.issue = issueWithLabels(7, "loop/code", "Urgent")
	w2 := authedAPI(t, s, http.MethodDelete, "/api/v1/loops/demo/issues/7/urgent", "")
	if w2.Code != http.StatusNoContent {
		t.Fatalf("clear urgent status %d — body=%s", w2.Code, w2.Body.String())
	}
	if !sameSet(ff.setLabels[1], []string{"loop/code"}) {
		t.Errorf("clear labels = %v, want [loop/code]", ff.setLabels[1])
	}
}

func TestClearSupervisor(t *testing.T) {
	s, ff, _ := newActionTestServer(t)
	connectForge(t, s, "alice", "alice")
	ff.issue = issueWithLabels(7, "loop/code", "NeedSupervisor")

	w := authedAPI(t, s, http.MethodDelete, "/api/v1/loops/demo/issues/7/supervisor", "")
	if w.Code != http.StatusNoContent {
		t.Fatalf("clear supervisor status %d — body=%s", w.Code, w.Body.String())
	}
	if !sameSet(ff.setLabels[0], []string{"loop/code"}) {
		t.Errorf("clear labels = %v, want [loop/code]", ff.setLabels[0])
	}
}

func TestMarkAndClearAutomerge(t *testing.T) {
	s, ff, _ := newActionTestServer(t)
	connectForge(t, s, "alice", "alice")
	ff.issue = issueWithLabels(7, "loop/code-done", "keep-me")

	w := authedAPI(t, s, http.MethodPost, "/api/v1/loops/demo/issues/7/automerge", "")
	if w.Code != http.StatusNoContent {
		t.Fatalf("mark automerge status %d — body=%s", w.Code, w.Body.String())
	}
	if !sameSet(ff.setLabels[0], []string{"loop/code-done", "keep-me", "automerge"}) {
		t.Errorf("mark labels = %v", ff.setLabels[0])
	}

	// Clearing removes the label without touching the loop/* state.
	ff.issue = issueWithLabels(7, "loop/code-done", "keep-me", "automerge")
	w2 := authedAPI(t, s, http.MethodDelete, "/api/v1/loops/demo/issues/7/automerge", "")
	if w2.Code != http.StatusNoContent {
		t.Fatalf("clear automerge status %d — body=%s", w2.Code, w2.Body.String())
	}
	if !sameSet(ff.setLabels[1], []string{"loop/code-done", "keep-me"}) {
		t.Errorf("clear labels = %v", ff.setLabels[1])
	}
}

// TestAutomergeIdempotent — marking an issue that already carries the label is
// a no-op success (the SetLabels call still fires with the same set; asserting
// the resulting label set matters, not the count).
func TestAutomergeIdempotent(t *testing.T) {
	s, ff, _ := newActionTestServer(t)
	connectForge(t, s, "alice", "alice")
	ff.issue = issueWithLabels(7, "loop/code-done", "automerge")

	w := authedAPI(t, s, http.MethodPost, "/api/v1/loops/demo/issues/7/automerge", "")
	if w.Code != http.StatusNoContent {
		t.Fatalf("status %d, want 204 — body=%s", w.Code, w.Body.String())
	}
	if !sameSet(ff.setLabels[0], []string{"loop/code-done", "automerge"}) {
		t.Errorf("labels = %v", ff.setLabels[0])
	}
}

// TestAutomergeRejectedForPromptWithoutLabel — the plan prompt has no
// autoMergeLabel, so opting the issue in makes no sense; the endpoint should
// reject with 400 rather than silently doing nothing (or worse, adding the
// default label to an issue owned by a prompt that opts out).
func TestAutomergeRejectedForPromptWithoutLabel(t *testing.T) {
	s, ff, _ := newActionTestServer(t)
	connectForge(t, s, "alice", "alice")
	ff.issue = issueWithLabels(7, "loop/plan-done")

	w := authedAPI(t, s, http.MethodPost, "/api/v1/loops/demo/issues/7/automerge", "")
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status %d, want 400 — body=%s", w.Code, w.Body.String())
	}
	if len(ff.setLabels) != 0 {
		t.Errorf("SetLabels should not run when no prompt configures autoMergeLabel")
	}
}

// TestAutomergeNoForgeConnected — same trust boundary as every other action.
func TestAutomergeNoForgeConnected(t *testing.T) {
	s, _, _ := newActionTestServer(t)
	// No connectForge — alice has no identity.
	w := authedAPI(t, s, http.MethodPost, "/api/v1/loops/demo/issues/7/automerge", "")
	if w.Code != http.StatusConflict {
		t.Fatalf("status %d, want 409 — body=%s", w.Code, w.Body.String())
	}
	var e apiv1.Error
	decode(t, w, &e)
	if e.Code == nil || *e.Code != "forge-not-connected" {
		t.Errorf("code = %v, want forge-not-connected", e.Code)
	}
}

// TestAutomergeForbiddenWhenLoginNotAllowed — the same allowlist check the
// other action handlers enforce.
func TestAutomergeForbiddenWhenLoginNotAllowed(t *testing.T) {
	s, ff, _ := newActionTestServer(t)
	connectForge(t, s, "alice", "mallory")
	ff.issue = issueWithLabels(7, "loop/code-done")

	w := authedAPI(t, s, http.MethodPost, "/api/v1/loops/demo/issues/7/automerge", "")
	if w.Code != http.StatusForbidden {
		t.Fatalf("status %d, want 403 — body=%s", w.Code, w.Body.String())
	}
	if len(ff.setLabels) != 0 {
		t.Errorf("SetLabels must not run for an unauthorized login")
	}
}

func TestCommentPostsAndBroadcasts(t *testing.T) {
	s, ff, _ := newActionTestServer(t)
	connectForge(t, s, "alice", "alice")

	// Subscribe to the SSE broker so we can assert the feedback event.
	sub := s.broker.Subscribe()
	defer s.broker.Unsubscribe(sub)

	w := authedAPI(t, s, http.MethodPost, "/api/v1/loops/demo/issues/7/comments",
		`{"body":"please also handle the empty case"}`)
	if w.Code != http.StatusAccepted {
		t.Fatalf("status %d, want 202 — body=%s", w.Code, w.Body.String())
	}
	if len(ff.comments) != 1 || ff.comments[0] != "please also handle the empty case" {
		t.Fatalf("comments = %v", ff.comments)
	}
	select {
	case ev := <-sub.C:
		if ev.Name != EventFeedback {
			t.Errorf("event = %q, want feedback-received", ev.Name)
		}
	default:
		t.Error("no feedback-received event broadcast")
	}
}

func TestCommentEmptyBodyRejected(t *testing.T) {
	s, ff, _ := newActionTestServer(t)
	connectForge(t, s, "alice", "alice")
	w := authedAPI(t, s, http.MethodPost, "/api/v1/loops/demo/issues/7/comments", `{"body":"   "}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status %d, want 400 — body=%s", w.Code, w.Body.String())
	}
	if len(ff.comments) != 0 {
		t.Error("comment should not be posted for empty body")
	}
}

func TestCreateLoopIssueHappyPath(t *testing.T) {
	s, ff, _ := newActionTestServer(t)
	connectForge(t, s, "alice", "alice")
	ff.issue = forges.Issue{Number: 42, HTMLURL: "https://forge.example/demo/issues/42"}

	w := authedAPI(t, s, http.MethodPost, "/api/v1/loops/demo/issues",
		`{"title":"add a knob","body":"please add a knob"}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("status %d, want 201 — body=%s", w.Code, w.Body.String())
	}
	if len(ff.creates) != 1 {
		t.Fatalf("CreateIssue called %d times, want 1", len(ff.creates))
	}
	got := ff.creates[0]
	if got.title != "add a knob" || got.body != "please add a knob" {
		t.Errorf("create = %+v, want title/body from request", got)
	}
	if !sameSet(got.labels, []string{"loop/plan"}) {
		t.Errorf("labels = %v, want [loop/plan]", got.labels)
	}
	var view apiv1.CreatedIssueView
	decode(t, w, &view)
	if view.Number != 42 || view.Url != "https://forge.example/demo/issues/42" {
		t.Errorf("view = %+v, want number 42 + forge URL", view)
	}
	// The per-user PAT, not the bot token, built the client.
	if ff.gotToken != "agl_user_pat" {
		t.Errorf("forge client built with token %q, want agl_user_pat", ff.gotToken)
	}
}

func TestCreateLoopIssueEmptyTitleRejected(t *testing.T) {
	s, ff, _ := newActionTestServer(t)
	connectForge(t, s, "alice", "alice")

	w := authedAPI(t, s, http.MethodPost, "/api/v1/loops/demo/issues", `{"title":"   "}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status %d, want 400 — body=%s", w.Code, w.Body.String())
	}
	if len(ff.creates) != 0 {
		t.Error("issue should not be created for empty title")
	}
}

func TestCreateLoopIssueNoForgeConnected(t *testing.T) {
	s, _, _ := newActionTestServer(t)
	// No connectForge — alice has no identity.
	w := authedAPI(t, s, http.MethodPost, "/api/v1/loops/demo/issues", `{"title":"x"}`)
	if w.Code != http.StatusConflict {
		t.Fatalf("status %d, want 409 — body=%s", w.Code, w.Body.String())
	}
	var e apiv1.Error
	decode(t, w, &e)
	if e.Code == nil || *e.Code != "forge-not-connected" {
		t.Errorf("code = %v, want forge-not-connected", e.Code)
	}
}

func TestAbandonStripsLoopLabels(t *testing.T) {
	s, ff, _ := newActionTestServer(t)
	connectForge(t, s, "alice", "alice")
	ff.issue = issueWithLabels(7, "loop/code", "bug", "Urgent")

	w := authedAPI(t, s, http.MethodPost, "/api/v1/loops/demo/issues/7/abandon", "")
	if w.Code != http.StatusNoContent {
		t.Fatalf("status %d, want 204 — body=%s", w.Code, w.Body.String())
	}
	if !sameSet(ff.setLabels[0], []string{"bug", "Urgent"}) {
		t.Errorf("labels = %v, want [bug Urgent] (loop/* stripped)", ff.setLabels[0])
	}
}

// TestMergeIssuePRHappyPath pins the button flow from the SPA: with a code PR
// discovered on disk, a POST to .../merge-pr forwards to Tracker.MergePR with
// the prompt's configured merge method — matching automerge (issue #921).
func TestMergeIssuePRHappyPath(t *testing.T) {
	s, ff, _ := newActionTestServer(t)
	connectForge(t, s, "alice", "alice")
	seedCodePR(t, s, "demo", 7, 42)
	installIssueStateMirror(s)
	ff.issue = issueWithLabels(7, "loop/code-done")

	w := authedAPI(t, s, http.MethodPost, "/api/v1/loops/demo/issues/7/merge-pr", "")
	if w.Code != http.StatusNoContent {
		t.Fatalf("status %d, want 204 — body=%s", w.Code, w.Body.String())
	}
	if len(ff.merges) != 1 {
		t.Fatalf("MergePR called %d times, want 1", len(ff.merges))
	}
	if ff.merges[0].number != 42 {
		t.Errorf("MergePR number = %d, want 42", ff.merges[0].number)
	}
	// The fixture's code prompt does not override mergeMethod, so the
	// prompt's default (squash) is what the manual merge picks up.
	if ff.merges[0].method != "squash" {
		t.Errorf("MergePR method = %q, want squash", ff.merges[0].method)
	}
	// After the merge the handler closes the issue and writes the "closed"
	// state through to the mirror so the SPA's reload shows Reopen (issue
	// #1021).
	if len(ff.closes) != 1 || ff.closes[0] != 7 {
		t.Errorf("CloseIssue calls = %v, want [7]", ff.closes)
	}
	if len(ff.comments) != 1 {
		t.Fatalf("close comment count = %d, want 1", len(ff.comments))
	}
	if !strings.Contains(ff.comments[0], "PR #42") {
		t.Errorf("close comment = %q, want mention of PR #42", ff.comments[0])
	}
	if got, want := issueStateFor(s), "closed"; got != want {
		t.Errorf("mirror issue state = %q, want %q", got, want)
	}
}

// TestMergeIssuePRRefusesStrangerPR — a recorded code PR (possibly from
// before the author check, #1596) whose mirrored author is not allowlisted is
// not merged from the button.
func TestMergeIssuePRRefusesStrangerPR(t *testing.T) {
	s, ff, _ := newActionTestServer(t)
	connectForge(t, s, "alice", "alice")
	seedCodePR(t, s, "demo", 7, 42)
	ff.issue = issueWithLabels(7, "loop/code-done")
	s.cfg.Data.PRLookup = func(string, int) (PRInfo, bool) {
		return PRInfo{Number: 42, HeadBranch: "issue-7-evil", Author: "mallory"}, true
	}

	w := authedAPI(t, s, http.MethodPost, "/api/v1/loops/demo/issues/7/merge-pr", "")
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "allowlist") {
		t.Fatalf("status %d, want 409 naming the allowlist — body=%s", w.Code, w.Body.String())
	}
	if len(ff.merges) != 0 {
		t.Fatalf("a stranger's PR was merged: %+v", ff.merges)
	}
	// An allowlisted author, matched case-insensitively, merges as before.
	s.cfg.Data.PRLookup = func(string, int) (PRInfo, bool) {
		return PRInfo{Number: 42, HeadBranch: "issue-7-x", Author: "ALICE"}, true
	}
	if w := authedAPI(t, s, http.MethodPost, "/api/v1/loops/demo/issues/7/merge-pr", ""); w.Code != http.StatusNoContent {
		t.Fatalf("allowlisted author: status %d — body=%s", w.Code, w.Body.String())
	}
}

// TestMergeIssuePRCloseError — the merge landed but the follow-up CloseIssue
// fails. The request still returns 204 (the merge is done and irreversible),
// and the mirror is left untouched so it never reports a closed state the
// forge would flip back on resync; the loop's closeMergedIssue reconciles the
// issue on its next tick (issue #1021).
func TestMergeIssuePRCloseError(t *testing.T) {
	s, ff, _ := newActionTestServer(t)
	connectForge(t, s, "alice", "alice")
	seedCodePR(t, s, "demo", 7, 42)
	installIssueStateMirror(s)
	ff.issue = issueWithLabels(7, "loop/code-done")
	ff.closeErr = context.DeadlineExceeded

	w := authedAPI(t, s, http.MethodPost, "/api/v1/loops/demo/issues/7/merge-pr", "")
	if w.Code != http.StatusNoContent {
		t.Fatalf("status %d, want 204 — body=%s", w.Code, w.Body.String())
	}
	if len(ff.merges) != 1 {
		t.Errorf("MergePR called %d times, want 1", len(ff.merges))
	}
	if got := issueStateFor(s); got != "" {
		t.Errorf("mirror issue state = %q, want unset when close fails", got)
	}
}

// TestMergeIssuePRNoCodePR — the meta dir exists but no code PR was
// discovered by the loop, so the endpoint has nothing to merge.
func TestMergeIssuePRNoCodePR(t *testing.T) {
	s, ff, _ := newActionTestServer(t)
	connectForge(t, s, "alice", "alice")
	metaDir := filepath.Join(s.cfg.Data.DataDir, "demo", "issues", "7"+MetaSuffix)
	if err := os.MkdirAll(metaDir, 0o755); err != nil {
		t.Fatal(err)
	}

	w := authedAPI(t, s, http.MethodPost, "/api/v1/loops/demo/issues/7/merge-pr", "")
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status %d, want 400 — body=%s", w.Code, w.Body.String())
	}
	if len(ff.merges) != 0 {
		t.Errorf("MergePR should not be called when no code PR is known")
	}
}

// TestMergeIssuePRUnknownIssue — no on-disk meta at all: 404, not 400.
func TestMergeIssuePRUnknownIssue(t *testing.T) {
	s, ff, _ := newActionTestServer(t)
	connectForge(t, s, "alice", "alice")

	w := authedAPI(t, s, http.MethodPost, "/api/v1/loops/demo/issues/7/merge-pr", "")
	if w.Code != http.StatusNotFound {
		t.Fatalf("status %d, want 404 — body=%s", w.Code, w.Body.String())
	}
	if len(ff.merges) != 0 {
		t.Errorf("MergePR should not be called for an unknown issue")
	}
}

// TestMergeIssuePRForgeError — the forge rejects the merge (e.g. CI not yet
// green, branch protection), which surfaces as 502 like every other action.
func TestMergeIssuePRForgeError(t *testing.T) {
	s, ff, _ := newActionTestServer(t)
	connectForge(t, s, "alice", "alice")
	seedCodePR(t, s, "demo", 7, 42)
	ff.issue = issueWithLabels(7, "loop/code-done")
	ff.mergeErr = context.DeadlineExceeded

	w := authedAPI(t, s, http.MethodPost, "/api/v1/loops/demo/issues/7/merge-pr", "")
	if w.Code != http.StatusBadGateway {
		t.Fatalf("status %d, want 502 — body=%s", w.Code, w.Body.String())
	}
}

// TestMergeIssuePRNoForgeConnected — same trust boundary as every other
// action: 409 if the caller has not connected a forge identity.
func TestMergeIssuePRNoForgeConnected(t *testing.T) {
	s, _, _ := newActionTestServer(t)
	seedCodePR(t, s, "demo", 7, 42)

	w := authedAPI(t, s, http.MethodPost, "/api/v1/loops/demo/issues/7/merge-pr", "")
	if w.Code != http.StatusConflict {
		t.Fatalf("status %d, want 409 — body=%s", w.Code, w.Body.String())
	}
}

func TestActionsQueueWakeHint(t *testing.T) {
	s, ff, _ := newActionTestServer(t)
	connectForge(t, s, "alice", "alice")
	ff.issue = issueWithLabels(7, "loop/plan-done")
	act := activityFor(s)

	// A successful transition records a per-issue wake hint (loop, issue).
	w := authedAPI(t, s, http.MethodPost, "/api/v1/loops/demo/issues/7/transition", `{"to":"code"}`)
	if w.Code != http.StatusNoContent {
		t.Fatalf("transition status %d — body=%s", w.Code, w.Body.String())
	}
	if act.len() != 1 {
		t.Fatalf("activity hits = %d, want 1", act.len())
	}

	// A comment also records one.
	w2 := authedAPI(t, s, http.MethodPost, "/api/v1/loops/demo/issues/7/comments", `{"body":"hi"}`)
	if w2.Code != http.StatusAccepted {
		t.Fatalf("comment status %d", w2.Code)
	}
	if act.len() != 2 {
		t.Fatalf("activity hits = %d, want 2", act.len())
	}
}

func TestFailedActionDoesNotQueueWakeHint(t *testing.T) {
	s, _, _ := newActionTestServer(t)
	// No forge connected → 409 before any mutation; no hint should be recorded.
	w := authedAPI(t, s, http.MethodPost, "/api/v1/loops/demo/issues/7/comments", `{"body":"hi"}`)
	if w.Code != http.StatusConflict {
		t.Fatalf("status %d, want 409", w.Code)
	}
	if act := activityFor(s); act.len() != 0 {
		t.Fatalf("activity hits = %d, want 0 (action failed)", act.len())
	}
}

func TestActionForgeClientErrorMapsTo502(t *testing.T) {
	s, ff, _ := newActionTestServer(t)
	connectForge(t, s, "alice", "alice")
	ff.issue = issueWithLabels(7, "loop/plan-done")
	ff.setErr = context.DeadlineExceeded
	w := authedAPI(t, s, http.MethodPost, "/api/v1/loops/demo/issues/7/transition", `{"to":"code"}`)
	if w.Code != http.StatusBadGateway {
		t.Fatalf("status %d, want 502 — body=%s", w.Code, w.Body.String())
	}
}

// TestActionsWriteThroughMirror pins the fix for issue #897: a Web UI action
// that mutates the issue's label set must call MirrorApplyLabels with the
// freshly-written labels so the SPA's post-action reload observes the new
// state instead of the pre-change snapshot cached in the forgemirror. The
// acting client's per-user PAT tracker.Client bypasses CachedClient's own
// write-through, so this callback is the only path that updates the mirror
// synchronously.
func TestActionsWriteThroughMirror(t *testing.T) {
	s, ff, _ := newActionTestServer(t)
	connectForge(t, s, "alice", "alice")
	ml := mirrorFor(s)

	// Transition: applies the new loop/ label alongside any kept labels.
	ff.issue = issueWithLabels(7, "loop/plan-done", "keep-me")
	w := authedAPI(t, s, http.MethodPost, "/api/v1/loops/demo/issues/7/transition", `{"to":"code"}`)
	if w.Code != http.StatusNoContent {
		t.Fatalf("transition status %d — body=%s", w.Code, w.Body.String())
	}
	hit, ok := ml.last()
	if !ok {
		t.Fatalf("transition did not write labels through to mirror")
	}
	if hit.loop != "demo" || hit.number != 7 {
		t.Errorf("transition mirror hit = (%q,%d), want (demo,7)", hit.loop, hit.number)
	}
	if !sameSet(hit.labels, []string{"keep-me", "loop/code"}) {
		t.Errorf("transition mirror labels = %v, want [keep-me loop/code]", hit.labels)
	}

	// Mark urgent: the mirror sees the label set including Urgent.
	ff.issue = issueWithLabels(7, "loop/code")
	w2 := authedAPI(t, s, http.MethodPost, "/api/v1/loops/demo/issues/7/urgent", "")
	if w2.Code != http.StatusNoContent {
		t.Fatalf("urgent status %d — body=%s", w2.Code, w2.Body.String())
	}
	hit, ok = ml.last()
	if !ok || !sameSet(hit.labels, []string{"loop/code", "Urgent"}) {
		t.Errorf("urgent mirror labels = %v, want [loop/code Urgent]", hit.labels)
	}

	// Clear urgent: mirror sees the reduced label set.
	ff.issue = issueWithLabels(7, "loop/code", "Urgent")
	w3 := authedAPI(t, s, http.MethodDelete, "/api/v1/loops/demo/issues/7/urgent", "")
	if w3.Code != http.StatusNoContent {
		t.Fatalf("clear urgent status %d — body=%s", w3.Code, w3.Body.String())
	}
	hit, ok = ml.last()
	if !ok || !sameSet(hit.labels, []string{"loop/code"}) {
		t.Errorf("clear urgent mirror labels = %v, want [loop/code]", hit.labels)
	}

	// Mark automerge: the mirror sees the label set including automerge.
	ff.issue = issueWithLabels(7, "loop/code-done")
	w4 := authedAPI(t, s, http.MethodPost, "/api/v1/loops/demo/issues/7/automerge", "")
	if w4.Code != http.StatusNoContent {
		t.Fatalf("automerge status %d — body=%s", w4.Code, w4.Body.String())
	}
	hit, ok = ml.last()
	if !ok || !sameSet(hit.labels, []string{"loop/code-done", "automerge"}) {
		t.Errorf("automerge mirror labels = %v, want [loop/code-done automerge]", hit.labels)
	}

	// Clear automerge: mirror sees the reduced label set.
	ff.issue = issueWithLabels(7, "loop/code-done", "automerge")
	w5 := authedAPI(t, s, http.MethodDelete, "/api/v1/loops/demo/issues/7/automerge", "")
	if w5.Code != http.StatusNoContent {
		t.Fatalf("clear automerge status %d — body=%s", w5.Code, w5.Body.String())
	}
	hit, ok = ml.last()
	if !ok || !sameSet(hit.labels, []string{"loop/code-done"}) {
		t.Errorf("clear automerge mirror labels = %v, want [loop/code-done]", hit.labels)
	}

	// Abandon: mirror sees the label set with every loop/* stripped.
	ff.issue = issueWithLabels(7, "loop/code", "bug")
	w6 := authedAPI(t, s, http.MethodPost, "/api/v1/loops/demo/issues/7/abandon", "")
	if w6.Code != http.StatusNoContent {
		t.Fatalf("abandon status %d — body=%s", w6.Code, w6.Body.String())
	}
	hit, ok = ml.last()
	if !ok || !sameSet(hit.labels, []string{"bug"}) {
		t.Errorf("abandon mirror labels = %v, want [bug] (loop/* stripped)", hit.labels)
	}

	if got := ml.len(); got != 6 {
		t.Errorf("mirror apply hits = %d, want 6 (one per label-mutating action)", got)
	}
}

// TestFailedActionDoesNotWriteMirror ensures a forge-side SetLabels failure
// keeps the mirror untouched — otherwise a bogus write-through would leave the
// mirror ahead of the forge on the retry path.
func TestFailedActionDoesNotWriteMirror(t *testing.T) {
	s, ff, _ := newActionTestServer(t)
	connectForge(t, s, "alice", "alice")
	ff.issue = issueWithLabels(7, "loop/plan-done")
	ff.setErr = context.DeadlineExceeded

	w := authedAPI(t, s, http.MethodPost, "/api/v1/loops/demo/issues/7/transition", `{"to":"code"}`)
	if w.Code != http.StatusBadGateway {
		t.Fatalf("status %d, want 502", w.Code)
	}
	if got := mirrorFor(s).len(); got != 0 {
		t.Errorf("mirror apply hits = %d, want 0 when SetLabels failed", got)
	}
}

// TestReopenIssueHappyPath pins the button flow from the SPA: with the mirror
// reporting the issue as closed, a POST to .../reopen forwards to
// Tracker.ReopenIssue and writes the "open" state through to the mirror so
// the SPA's post-action reload observes it (issue #960).
func TestReopenIssueHappyPath(t *testing.T) {
	s, ff, _ := newActionTestServer(t)
	connectForge(t, s, "alice", "alice")
	installClosedMirror(s, 7)
	installIssueStateMirror(s)

	w := authedAPI(t, s, http.MethodPost, "/api/v1/loops/demo/issues/7/reopen", "")
	if w.Code != http.StatusNoContent {
		t.Fatalf("status %d, want 204 — body=%s", w.Code, w.Body.String())
	}
	if len(ff.reopens) != 1 || ff.reopens[0] != 7 {
		t.Fatalf("ReopenIssue calls = %v, want [7]", ff.reopens)
	}
	if got, want := issueStateFor(s), "open"; got != want {
		t.Errorf("mirror issue state = %q, want %q", got, want)
	}
}

// TestReopenIssueNoForgeConnected — same trust boundary as every other action.
func TestReopenIssueNoForgeConnected(t *testing.T) {
	s, _, _ := newActionTestServer(t)
	w := authedAPI(t, s, http.MethodPost, "/api/v1/loops/demo/issues/7/reopen", "")
	if w.Code != http.StatusConflict {
		t.Fatalf("status %d, want 409 — body=%s", w.Code, w.Body.String())
	}
	var e apiv1.Error
	decode(t, w, &e)
	if e.Code == nil || *e.Code != "forge-not-connected" {
		t.Errorf("code = %v, want forge-not-connected", e.Code)
	}
}

// TestReopenIssueForgeError — the forge rejects the reopen, which surfaces as
// 502 like every other action, with no write-through to the mirror.
func TestReopenIssueForgeError(t *testing.T) {
	s, ff, _ := newActionTestServer(t)
	connectForge(t, s, "alice", "alice")
	installClosedMirror(s, 7)
	installIssueStateMirror(s)
	ff.reopenErr = context.DeadlineExceeded

	w := authedAPI(t, s, http.MethodPost, "/api/v1/loops/demo/issues/7/reopen", "")
	if w.Code != http.StatusBadGateway {
		t.Fatalf("status %d, want 502 — body=%s", w.Code, w.Body.String())
	}
	if got := issueStateFor(s); got != "" {
		t.Errorf("mirror issue state = %q, want unset on failure", got)
	}
}

// TestClosedIssueRejectsMutatingActions pins the guard for issue #960: when
// the mirror reports the issue as closed, every mutating action (transition,
// urgent toggle, automerge toggle, abandon, merge-pr) returns 409 with code
// `issue-closed` and does not reach the forge — the SPA hides them and offers
// Reopen instead.
func TestClosedIssueRejectsMutatingActions(t *testing.T) {
	seedCodePR := func(t *testing.T, s *Server) {
		t.Helper()
		metaDir := filepath.Join(s.cfg.Data.DataDir, "demo", "issues", "7"+MetaSuffix)
		if err := os.MkdirAll(metaDir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cases := []struct {
		name, method, path, body string
	}{
		{"transition", http.MethodPost, "/api/v1/loops/demo/issues/7/transition", `{"to":"code"}`},
		{"markUrgent", http.MethodPost, "/api/v1/loops/demo/issues/7/urgent", ""},
		{"clearUrgent", http.MethodDelete, "/api/v1/loops/demo/issues/7/urgent", ""},
		{"markAutomerge", http.MethodPost, "/api/v1/loops/demo/issues/7/automerge", ""},
		{"clearAutomerge", http.MethodDelete, "/api/v1/loops/demo/issues/7/automerge", ""},
		{"abandon", http.MethodPost, "/api/v1/loops/demo/issues/7/abandon", ""},
		{"mergePR", http.MethodPost, "/api/v1/loops/demo/issues/7/merge-pr", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s, ff, _ := newActionTestServer(t)
			connectForge(t, s, "alice", "alice")
			installClosedMirror(s, 7)
			ff.issue = issueWithLabels(7, "loop/plan-done")
			// merge-pr also needs an on-disk meta dir so its own 404
			// path does not fire before the guard.
			seedCodePR(t, s)

			w := authedAPI(t, s, c.method, c.path, c.body)
			if w.Code != http.StatusConflict {
				t.Fatalf("status %d, want 409 — body=%s", w.Code, w.Body.String())
			}
			var e apiv1.Error
			decode(t, w, &e)
			if e.Code == nil || *e.Code != "issue-closed" {
				t.Errorf("code = %v, want issue-closed", e.Code)
			}
			if len(ff.setLabels) != 0 {
				t.Errorf("SetLabels called %d times on a closed issue, want 0", len(ff.setLabels))
			}
			if len(ff.merges) != 0 {
				t.Errorf("MergePR called %d times on a closed issue, want 0", len(ff.merges))
			}
		})
	}
}

// TestCloseIssueHappyPath pins the red "Close" button flow (issue #1050): with
// a plan and code PR discovered on disk, a POST to .../close closes both PRs
// and the issue, then writes the "closed" state through to the mirror so the
// SPA's reload swaps the Actions card for Reopen.
func TestCloseIssueHappyPath(t *testing.T) {
	s, ff, _ := newActionTestServer(t)
	connectForge(t, s, "alice", "alice")
	seedCodePR(t, s, "demo", 7, 42)
	seedPlanPR(t, s, "demo", 7, 41)
	installIssueStateMirror(s)

	w := authedAPI(t, s, http.MethodPost, "/api/v1/loops/demo/issues/7/close", "")
	if w.Code != http.StatusNoContent {
		t.Fatalf("status %d, want 204 — body=%s", w.Code, w.Body.String())
	}
	if len(ff.closes) != 1 || ff.closes[0] != 7 {
		t.Errorf("CloseIssue calls = %v, want [7]", ff.closes)
	}
	closed := append([]int(nil), ff.closePRs...)
	sort.Ints(closed)
	if len(closed) != 2 || closed[0] != 41 || closed[1] != 42 {
		t.Errorf("ClosePR calls = %v, want plan #41 and code #42", ff.closePRs)
	}
	if got, want := issueStateFor(s), "closed"; got != want {
		t.Errorf("mirror issue state = %q, want %q", got, want)
	}
}

// TestCloseIssueNoPRs — no on-disk meta at all: the issue still closes and the
// mirror is written, with no PRs to close.
func TestCloseIssueNoPRs(t *testing.T) {
	s, ff, _ := newActionTestServer(t)
	connectForge(t, s, "alice", "alice")
	installIssueStateMirror(s)

	w := authedAPI(t, s, http.MethodPost, "/api/v1/loops/demo/issues/7/close", "")
	if w.Code != http.StatusNoContent {
		t.Fatalf("status %d, want 204 — body=%s", w.Code, w.Body.String())
	}
	if len(ff.closes) != 1 || ff.closes[0] != 7 {
		t.Errorf("CloseIssue calls = %v, want [7]", ff.closes)
	}
	if len(ff.closePRs) != 0 {
		t.Errorf("ClosePR calls = %v, want none", ff.closePRs)
	}
	if got, want := issueStateFor(s), "closed"; got != want {
		t.Errorf("mirror issue state = %q, want %q", got, want)
	}
}

// TestCloseIssueClosePRErrorStillCloses — a PR that cannot be closed is logged
// but does not fail the request: the issue still closes with 204 and the
// mirror flips to closed.
func TestCloseIssueClosePRErrorStillCloses(t *testing.T) {
	s, ff, _ := newActionTestServer(t)
	connectForge(t, s, "alice", "alice")
	seedCodePR(t, s, "demo", 7, 42)
	installIssueStateMirror(s)
	ff.closePRErr = context.DeadlineExceeded

	w := authedAPI(t, s, http.MethodPost, "/api/v1/loops/demo/issues/7/close", "")
	if w.Code != http.StatusNoContent {
		t.Fatalf("status %d, want 204 — body=%s", w.Code, w.Body.String())
	}
	if len(ff.closes) != 1 || ff.closes[0] != 7 {
		t.Errorf("CloseIssue calls = %v, want [7]", ff.closes)
	}
	if got, want := issueStateFor(s), "closed"; got != want {
		t.Errorf("mirror issue state = %q, want %q", got, want)
	}
}

// TestCloseIssueForgeError — the forge rejects the issue close, which surfaces
// as 502 with no write-through to the mirror.
func TestCloseIssueForgeError(t *testing.T) {
	s, ff, _ := newActionTestServer(t)
	connectForge(t, s, "alice", "alice")
	installIssueStateMirror(s)
	ff.closeErr = context.DeadlineExceeded

	w := authedAPI(t, s, http.MethodPost, "/api/v1/loops/demo/issues/7/close", "")
	if w.Code != http.StatusBadGateway {
		t.Fatalf("status %d, want 502 — body=%s", w.Code, w.Body.String())
	}
	if got := issueStateFor(s); got != "" {
		t.Errorf("mirror issue state = %q, want unset on failure", got)
	}
}

// TestCloseIssueNoForgeConnected — same trust boundary as every other action.
func TestCloseIssueNoForgeConnected(t *testing.T) {
	s, _, _ := newActionTestServer(t)
	w := authedAPI(t, s, http.MethodPost, "/api/v1/loops/demo/issues/7/close", "")
	if w.Code != http.StatusConflict {
		t.Fatalf("status %d, want 409 — body=%s", w.Code, w.Body.String())
	}
	var e apiv1.Error
	decode(t, w, &e)
	if e.Code == nil || *e.Code != "forge-not-connected" {
		t.Errorf("code = %v, want forge-not-connected", e.Code)
	}
}

// installClosedMirror wires an IssueMirror that reports every issue as
// closed. Used by the closed-issue guard tests to flip the guard on without
// needing to spin up a real forgemirror.
func installClosedMirror(s *Server, _ int) {
	s.cfg.Data.IssueMirror = func(string, int, bool) IssueMirrorRow {
		return IssueMirrorRow{State: "closed", OK: true}
	}
}

// installIssueStateMirror wires MirrorApplyIssueState to a shared per-server
// slot so a test can assert that a Reopen wrote the "open" state through to
// the mirror. Symmetric with mirrorApplyLog for MirrorApplyLabels.
func installIssueStateMirror(s *Server) {
	issueStateMu.Lock()
	defer issueStateMu.Unlock()
	issueStateByServer[s] = ""
	s.cfg.MirrorApplyIssueState = func(_ string, _ int, state string) {
		issueStateMu.Lock()
		defer issueStateMu.Unlock()
		issueStateByServer[s] = state
	}
}

func issueStateFor(s *Server) string {
	issueStateMu.Lock()
	defer issueStateMu.Unlock()
	return issueStateByServer[s]
}

var (
	issueStateMu       sync.Mutex
	issueStateByServer = map[*Server]string{}
)

// sameSet reports whether a and b contain the same elements regardless of order.
func sameSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	m := map[string]int{}
	for _, x := range a {
		m[x]++
	}
	for _, x := range b {
		m[x]--
	}
	for _, v := range m {
		if v != 0 {
			return false
		}
	}
	return true
}
