package webui

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/guettli/agentloop/internal/lock"
	"github.com/guettli/agentloop/internal/meta"
	"github.com/guettli/agentloop/internal/webui/apiv1"
)

// seedIssueMeta creates the on-disk meta dir for issue number in loopName
// so the chat handlers pass their "does the issue exist?" precondition.
// Real production writes this dir the moment the runner or webhook mirror
// first observes the issue; the tests need to plant it themselves.
func seedIssueMeta(t *testing.T, s *Server, loopName string, number int) string {
	t.Helper()
	dir := filepath.Join(s.cfg.Data.DataDir, loopName, "issues", strconv.Itoa(number)+MetaSuffix)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

// seedParkedChat marks the issue as "agent parked a question here" so a chat
// POST is allowed to proceed. Sets the `prompt` meta key (which the chat
// resume path reads to know which prompt lane to restart) and wires an
// IssueMirror that reports a `loop/<prompt>-waiting` label on the issue —
// exactly the pair of preconditions chatIsIdle checks (issue #901).
func seedParkedChat(t *testing.T, s *Server, loopName, prompt string, number int) {
	t.Helper()
	metaDir := seedIssueMeta(t, s, loopName, number)
	if err := meta.New(metaDir).Set("prompt", prompt); err != nil {
		t.Fatalf("set prompt meta: %v", err)
	}
	waiting := "loop/" + prompt + "-waiting"
	s.cfg.Data.IssueMirror = func(l string, n int, _ bool) IssueMirrorRow {
		if l == loopName && n == number {
			return IssueMirrorRow{Labels: []string{waiting}, State: "open", OK: true}
		}
		return IssueMirrorRow{}
	}
}

func TestChatEndpointsRoundTrip(t *testing.T) {
	s, _, _ := newActionTestServer(t)
	connectForge(t, s, "alice", "alice")
	seedParkedChat(t, s, "demo", "plan", 42)

	// Empty thread: GET returns 200 with an empty messages list.
	w := authedAPI(t, s, http.MethodGet, "/api/v1/loops/demo/issues/42/chat", "")
	if w.Code != http.StatusOK {
		t.Fatalf("empty GET status %d — body=%s", w.Code, w.Body.String())
	}
	var got apiv1.ChatView
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode empty thread: %v", err)
	}
	if len(got.Messages) != 0 {
		t.Fatalf("empty-thread messages = %d, want 0", len(got.Messages))
	}

	// POST a user message. Response is 202 + the persisted message envelope.
	w2 := authedAPI(t, s, http.MethodPost, "/api/v1/loops/demo/issues/42/chat/messages", `{"text":"Please use postgres."}`)
	if w2.Code != http.StatusAccepted {
		t.Fatalf("POST status %d — body=%s", w2.Code, w2.Body.String())
	}
	var msg apiv1.ChatMessageView
	if err := json.Unmarshal(w2.Body.Bytes(), &msg); err != nil {
		t.Fatalf("decode POST response: %v", err)
	}
	if msg.Seq != 1 || msg.Role != "user" || msg.Text != "Please use postgres." {
		t.Fatalf("posted message = %+v, want seq=1 role=user text=Please use postgres.", msg)
	}
	if msg.Author == nil || *msg.Author != "alice" {
		t.Fatalf("author = %v, want alice", msg.Author)
	}

	// GET tails from since=0 and includes the new message.
	w3 := authedAPI(t, s, http.MethodGet, "/api/v1/loops/demo/issues/42/chat?since=0", "")
	if w3.Code != http.StatusOK {
		t.Fatalf("GET after POST status %d — body=%s", w3.Code, w3.Body.String())
	}
	var got2 apiv1.ChatView
	_ = json.Unmarshal(w3.Body.Bytes(), &got2)
	if len(got2.Messages) != 1 || got2.Messages[0].Seq != 1 {
		t.Fatalf("GET after POST messages = %+v, want single seq=1", got2.Messages)
	}

	// ?since=1 tails only messages beyond the first (i.e. none yet).
	w4 := authedAPI(t, s, http.MethodGet, "/api/v1/loops/demo/issues/42/chat?since=1", "")
	if w4.Code != http.StatusOK {
		t.Fatalf("GET since=1 status %d", w4.Code)
	}
	var got3 apiv1.ChatView
	_ = json.Unmarshal(w4.Body.Bytes(), &got3)
	if len(got3.Messages) != 0 {
		t.Fatalf("GET since=1 messages = %+v, want 0 (tip consumed)", got3.Messages)
	}
}

func TestChatPostRejectsEmptyText(t *testing.T) {
	s, _, _ := newActionTestServer(t)
	connectForge(t, s, "alice", "alice")
	seedIssueMeta(t, s, "demo", 42)

	w := authedAPI(t, s, http.MethodPost, "/api/v1/loops/demo/issues/42/chat/messages", `{"text":"   "}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status %d, want 400 — body=%s", w.Code, w.Body.String())
	}
}

func TestChatForbiddenForNonAllowlistedUser(t *testing.T) {
	s, _, _ := newActionTestServer(t)
	// alice's forge login resolves to mallory, who is NOT in usernames.
	connectForge(t, s, "alice", "mallory")
	seedIssueMeta(t, s, "demo", 42)

	w := authedAPI(t, s, http.MethodGet, "/api/v1/loops/demo/issues/42/chat", "")
	if w.Code != http.StatusForbidden {
		t.Fatalf("GET status %d, want 403 — body=%s", w.Code, w.Body.String())
	}
	w2 := authedAPI(t, s, http.MethodPost, "/api/v1/loops/demo/issues/42/chat/messages", `{"text":"hi"}`)
	if w2.Code != http.StatusForbidden {
		t.Fatalf("POST status %d, want 403 — body=%s", w2.Code, w2.Body.String())
	}
}

func TestChatMissingIssueReturnsNotFound(t *testing.T) {
	s, _, _ := newActionTestServer(t)
	connectForge(t, s, "alice", "alice")
	// Note: no seedIssueMeta for issue 42.

	w := authedAPI(t, s, http.MethodGet, "/api/v1/loops/demo/issues/42/chat", "")
	if w.Code != http.StatusNotFound {
		t.Fatalf("GET status %d, want 404 — body=%s", w.Code, w.Body.String())
	}
}

func TestChatPostNudgesActivityAndPublishesSSE(t *testing.T) {
	s, _, _ := newActionTestServer(t)
	connectForge(t, s, "alice", "alice")
	seedParkedChat(t, s, "demo", "plan", 42)

	sub := s.broker.Subscribe()
	defer s.broker.Unsubscribe(sub)

	w := authedAPI(t, s, http.MethodPost, "/api/v1/loops/demo/issues/42/chat/messages", `{"text":"hi"}`)
	if w.Code != http.StatusAccepted {
		t.Fatalf("status %d, want 202 — body=%s", w.Code, w.Body.String())
	}

	if act := activityFor(s); act.len() != 1 {
		t.Fatalf("activity hits = %d, want 1", act.len())
	}

	select {
	case ev := <-sub.C:
		if ev.Name != EventChat {
			t.Fatalf("event name = %q, want chat", ev.Name)
		}
		var payload apiv1.ChatChanged
		if err := json.Unmarshal(ev.Data, &payload); err != nil {
			t.Fatalf("decode payload: %v", err)
		}
		if payload.Loop != "demo" || payload.Number != 42 {
			t.Fatalf("payload = %+v, want {demo, 42}", payload)
		}
	default:
		t.Fatalf("no SSE event was published")
	}
}

// TestChatPostRejectsIdleIssue proves POST fails with 409 chat-idle when no
// prompt has been parked and no run is live. Otherwise the message would
// silently sit in messages.jsonl with nothing to consume it — the user-facing
// failure mode from issue #901.
func TestChatPostRejectsIdleIssue(t *testing.T) {
	s, _, _ := newActionTestServer(t)
	connectForge(t, s, "alice", "alice")
	seedIssueMeta(t, s, "demo", 42) // no prompt key, no lock, no mirror

	w := authedAPI(t, s, http.MethodPost, "/api/v1/loops/demo/issues/42/chat/messages", `{"text":"hi"}`)
	if w.Code != http.StatusConflict {
		t.Fatalf("status %d, want 409 — body=%s", w.Code, w.Body.String())
	}
	var e apiv1.Error
	if err := json.Unmarshal(w.Body.Bytes(), &e); err != nil {
		t.Fatalf("decode error body: %v", err)
	}
	if e.Code == nil || *e.Code != "chat-idle" {
		t.Fatalf("error code = %v, want chat-idle", e.Code)
	}
}

// TestChatPostRejectsPromptKeyWithoutWaitingLabel proves the guard also
// rejects the "promptKey survived a previous park but the issue has since
// moved on" case — resumeOneChat would exit early on the missing waiting
// label (internal/loop/chat_flow.go), so accepting the send would silently
// drop it just like the fully-idle case.
func TestChatPostRejectsPromptKeyWithoutWaitingLabel(t *testing.T) {
	s, _, _ := newActionTestServer(t)
	connectForge(t, s, "alice", "alice")
	metaDir := seedIssueMeta(t, s, "demo", 42)
	if err := meta.New(metaDir).Set("prompt", "plan"); err != nil {
		t.Fatal(err)
	}
	// The issue has moved off the parked label (e.g. an operator transitioned
	// it manually) — mirror reports the done label, not the waiting label.
	s.cfg.Data.IssueMirror = func(string, int, bool) IssueMirrorRow {
		return IssueMirrorRow{Labels: []string{"loop/plan-done"}, State: "open", OK: true}
	}

	w := authedAPI(t, s, http.MethodPost, "/api/v1/loops/demo/issues/42/chat/messages", `{"text":"hi"}`)
	if w.Code != http.StatusConflict {
		t.Fatalf("status %d, want 409 — body=%s", w.Code, w.Body.String())
	}
	var e apiv1.Error
	_ = json.Unmarshal(w.Body.Bytes(), &e)
	if e.Code == nil || *e.Code != "chat-idle" {
		t.Fatalf("error code = %v, want chat-idle", e.Code)
	}
}

// TestChatPostAcceptsLiveRunEvenWithoutParkedLabel proves a chat POST is
// accepted when an agent run is currently live, even if the parked label is
// not (yet) set — the message will be folded into the next `buildChatSection`
// on the daemon side, matching the mid-run branch in `resumeOneChat`.
func TestChatPostAcceptsLiveRunEvenWithoutParkedLabel(t *testing.T) {
	s, _, _ := newActionTestServer(t)
	connectForge(t, s, "alice", "alice")
	metaDir := seedIssueMeta(t, s, "demo", 42)
	info := liveLockInfo(t)
	if err := lock.Write(filepath.Join(metaDir, "agent.lock"), *info); err != nil {
		t.Fatalf("write agent.lock: %v", err)
	}

	w := authedAPI(t, s, http.MethodPost, "/api/v1/loops/demo/issues/42/chat/messages", `{"text":"hi"}`)
	if w.Code != http.StatusAccepted {
		t.Fatalf("status %d, want 202 — body=%s", w.Code, w.Body.String())
	}
}

// TestChatFingerprintChangesOnAppend proves the fingerprint the poller
// uses in tickChats reacts to a new message.
func TestChatFingerprintChangesOnAppend(t *testing.T) {
	dir := t.TempDir()
	fp1, err := readChatFingerprint(dir)
	if err != nil {
		t.Fatalf("readChatFingerprint(empty): %v", err)
	}
	if _, err := appendChatUserMessage(dir, "alice", "hi", time.Now()); err != nil {
		t.Fatalf("appendChatUserMessage: %v", err)
	}
	fp2, err := readChatFingerprint(dir)
	if err != nil {
		t.Fatalf("readChatFingerprint(after append): %v", err)
	}
	if strings.EqualFold(string(fp1), string(fp2)) {
		t.Fatalf("fingerprint did not change after append: %q vs %q", fp1, fp2)
	}
}
