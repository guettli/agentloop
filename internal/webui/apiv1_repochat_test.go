package webui

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/guettli/agentloop/internal/webui/apiv1"
)

// createOneRepoChat POSTs a chat and returns the minted id, failing the test
// on any non-201 response.
func createOneRepoChat(t *testing.T, s *Server, loop, body string) string {
	t.Helper()
	w := authedAPI(t, s, http.MethodPost, "/api/v1/loops/"+loop+"/chats", body)
	if w.Code != http.StatusCreated {
		t.Fatalf("create chat status %d — body=%s", w.Code, w.Body.String())
	}
	var view apiv1.RepoChatView
	if err := json.Unmarshal(w.Body.Bytes(), &view); err != nil {
		t.Fatalf("decode create response: %v", err)
	}
	if view.ChatId == "" {
		t.Fatalf("create response has empty chatId: %s", w.Body.String())
	}
	return view.ChatId
}

func TestRepoChatRoundTrip(t *testing.T) {
	s, _, _ := newActionTestServer(t)
	connectForge(t, s, "alice", "alice")

	// No chats yet: list is 200 with an empty array.
	w := authedAPI(t, s, http.MethodGet, "/api/v1/loops/demo/chats", "")
	if w.Code != http.StatusOK {
		t.Fatalf("empty list status %d — body=%s", w.Code, w.Body.String())
	}
	var empty apiv1.RepoChatList
	if err := json.Unmarshal(w.Body.Bytes(), &empty); err != nil {
		t.Fatalf("decode empty list: %v", err)
	}
	if len(empty.Chats) != 0 {
		t.Fatalf("empty list = %d chats, want 0", len(empty.Chats))
	}

	id := createOneRepoChat(t, s, "demo", "")

	// List now reports the one chat. New chats start untitled (issue #1038):
	// the agent titles them after answering the first message.
	w2 := authedAPI(t, s, http.MethodGet, "/api/v1/loops/demo/chats", "")
	var list apiv1.RepoChatList
	_ = json.Unmarshal(w2.Body.Bytes(), &list)
	if len(list.Chats) != 1 || list.Chats[0].ChatId != id {
		t.Fatalf("list = %+v, want single chat %q", list.Chats, id)
	}
	if list.Chats[0].Title != "" || list.Chats[0].MessageCount != 0 {
		t.Fatalf("summary = %+v, want empty title count=0", list.Chats[0])
	}

	// POST a message: 202 + the persisted envelope.
	w3 := authedAPI(t, s, http.MethodPost, "/api/v1/loops/demo/chats/"+id+"/messages", `{"text":"Rename the poller."}`)
	if w3.Code != http.StatusAccepted {
		t.Fatalf("post message status %d — body=%s", w3.Code, w3.Body.String())
	}
	var msg apiv1.ChatMessageView
	_ = json.Unmarshal(w3.Body.Bytes(), &msg)
	if msg.Seq != 1 || msg.Role != "user" || msg.Text != "Rename the poller." {
		t.Fatalf("posted message = %+v, want seq=1 role=user", msg)
	}
	if msg.Author == nil || *msg.Author != "alice" {
		t.Fatalf("author = %v, want alice", msg.Author)
	}

	// GET returns the thread with the message.
	w4 := authedAPI(t, s, http.MethodGet, "/api/v1/loops/demo/chats/"+id, "")
	if w4.Code != http.StatusOK {
		t.Fatalf("get chat status %d — body=%s", w4.Code, w4.Body.String())
	}
	var got apiv1.RepoChatView
	_ = json.Unmarshal(w4.Body.Bytes(), &got)
	if len(got.Messages) != 1 || got.Messages[0].Seq != 1 {
		t.Fatalf("get messages = %+v, want single seq=1", got.Messages)
	}

	// ?since=1 tails only messages beyond the first (none yet).
	w5 := authedAPI(t, s, http.MethodGet, "/api/v1/loops/demo/chats/"+id+"?since=1", "")
	var tail apiv1.RepoChatView
	_ = json.Unmarshal(w5.Body.Bytes(), &tail)
	if len(tail.Messages) != 0 {
		t.Fatalf("since=1 messages = %+v, want 0", tail.Messages)
	}
}

// TestRepoChatPostWakesLoop proves a posted chat message wakes the loop
// (OnWebhook) so scanRepoChats dispatches the run promptly instead of on the
// next periodic tick (issue #1287).
func TestRepoChatPostWakesLoop(t *testing.T) {
	s, _, _ := newActionTestServer(t)
	connectForge(t, s, "alice", "alice")
	var woke []string
	s.cfg.OnWebhook = func(loop string) { woke = append(woke, loop) }

	id := createOneRepoChat(t, s, "demo", "")
	w := authedAPI(t, s, http.MethodPost, "/api/v1/loops/demo/chats/"+id+"/messages", `{"text":"hi"}`)
	if w.Code != http.StatusAccepted {
		t.Fatalf("post message status %d — body=%s", w.Code, w.Body.String())
	}
	if len(woke) != 1 || woke[0] != "demo" {
		t.Fatalf("OnWebhook wakes = %v, want exactly [demo]", woke)
	}
}

func TestRepoChatCreateWithoutBody(t *testing.T) {
	s, _, _ := newActionTestServer(t)
	connectForge(t, s, "alice", "alice")
	// An empty body is valid — a create takes no parameters.
	id := createOneRepoChat(t, s, "demo", "")
	if id == "" {
		t.Fatal("expected a chat id from a body-less create")
	}
}

// TestRepoChatCreateNeverTakesTitle asserts the title is never set from the
// creating request (issue #1038): even a title in the body is ignored, and the
// new chat is returned untitled.
func TestRepoChatCreateNeverTakesTitle(t *testing.T) {
	s, _, _ := newActionTestServer(t)
	connectForge(t, s, "alice", "alice")

	w := authedAPI(t, s, http.MethodPost, "/api/v1/loops/demo/chats", `{"title":"Refactor ideas"}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("create chat status %d — body=%s", w.Code, w.Body.String())
	}
	var view apiv1.RepoChatView
	if err := json.Unmarshal(w.Body.Bytes(), &view); err != nil {
		t.Fatalf("decode create response: %v", err)
	}
	if view.Title != "" {
		t.Fatalf("title = %q, want empty — a title must never be set at creation", view.Title)
	}
}

func TestRepoChatPostRejectsEmptyText(t *testing.T) {
	s, _, _ := newActionTestServer(t)
	connectForge(t, s, "alice", "alice")
	id := createOneRepoChat(t, s, "demo", "")

	w := authedAPI(t, s, http.MethodPost, "/api/v1/loops/demo/chats/"+id+"/messages", `{"text":"   "}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status %d, want 400 — body=%s", w.Code, w.Body.String())
	}
}

func TestRepoChatMissingChatReturnsNotFound(t *testing.T) {
	s, _, _ := newActionTestServer(t)
	connectForge(t, s, "alice", "alice")

	w := authedAPI(t, s, http.MethodGet, "/api/v1/loops/demo/chats/deadbeef00ff", "")
	if w.Code != http.StatusNotFound {
		t.Fatalf("GET status %d, want 404 — body=%s", w.Code, w.Body.String())
	}
	w2 := authedAPI(t, s, http.MethodPost, "/api/v1/loops/demo/chats/deadbeef00ff/messages", `{"text":"hi"}`)
	if w2.Code != http.StatusNotFound {
		t.Fatalf("POST status %d, want 404 — body=%s", w2.Code, w2.Body.String())
	}
}

func TestRepoChatForbiddenForNonAllowlistedUser(t *testing.T) {
	s, _, _ := newActionTestServer(t)
	// alice's forge login resolves to mallory, who is NOT in usernames.
	connectForge(t, s, "alice", "mallory")

	for _, tc := range []struct {
		method, target, body string
	}{
		{http.MethodGet, "/api/v1/loops/demo/chats", ""},
		{http.MethodPost, "/api/v1/loops/demo/chats", `{}`},
		{http.MethodGet, "/api/v1/loops/demo/chats/deadbeef00ff", ""},
		{http.MethodPost, "/api/v1/loops/demo/chats/deadbeef00ff/messages", `{"text":"hi"}`},
	} {
		w := authedAPI(t, s, tc.method, tc.target, tc.body)
		if w.Code != http.StatusForbidden {
			t.Fatalf("%s %s status %d, want 403 — body=%s", tc.method, tc.target, w.Code, w.Body.String())
		}
	}
}

// disableRepoChat flips the loop's Chat.Enabled off in the config store so a
// subsequent request exercises the disabled-repo gate. FindRepo re-reads the
// store on every call, so the toggle takes effect immediately.
func disableRepoChat(t *testing.T, s *Server, loop string) {
	t.Helper()
	repo, err := s.cfg.Data.FindRepo(loop)
	if err != nil {
		t.Fatalf("FindRepo(%q): %v", loop, err)
	}
	repo.Config.Chat.Enabled = false
	if err := s.cfg.Data.ConfigStore.UpsertRepo(context.Background(), repo); err != nil {
		t.Fatalf("UpsertRepo(%q): %v", loop, err)
	}
}

// TestRepoChatDisabledReturnsNotFound proves the repo-chat HTTP surface is
// gated on the same Chat.Enabled flag the answering lane (scanRepoChats) uses:
// with chat disabled, list/create/get/post all 404 instead of silently
// accepting messages the agent will never answer (issue #1283).
func TestRepoChatDisabledReturnsNotFound(t *testing.T) {
	s, _, _ := newActionTestServer(t)
	connectForge(t, s, "alice", "alice")

	// Create a chat while chat is still enabled, then disable it: even an
	// existing chat's read/post endpoints must close once the repo is
	// chat-disabled.
	id := createOneRepoChat(t, s, "demo", "")
	disableRepoChat(t, s, "demo")

	for _, tc := range []struct {
		name, method, target, body string
	}{
		{"list", http.MethodGet, "/api/v1/loops/demo/chats", ""},
		{"create", http.MethodPost, "/api/v1/loops/demo/chats", ""},
		{"get", http.MethodGet, "/api/v1/loops/demo/chats/" + id, ""},
		{"post", http.MethodPost, "/api/v1/loops/demo/chats/" + id + "/messages", `{"text":"hi"}`},
	} {
		w := authedAPI(t, s, tc.method, tc.target, tc.body)
		if w.Code != http.StatusNotFound {
			t.Fatalf("%s %s status %d, want 404 — body=%s", tc.name, tc.target, w.Code, w.Body.String())
		}
	}
}
