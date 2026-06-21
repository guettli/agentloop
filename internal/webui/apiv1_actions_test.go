package webui

import (
	"context"
	"net/http"
	"testing"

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
