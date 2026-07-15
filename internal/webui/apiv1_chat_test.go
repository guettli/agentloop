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

func TestChatEndpointsRoundTrip(t *testing.T) {
	s, _, _ := newActionTestServer(t)
	connectForge(t, s, "alice", "alice")
	seedIssueMeta(t, s, "demo", 42)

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
	seedIssueMeta(t, s, "demo", 42)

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
