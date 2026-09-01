package webui

// Repo-scoped chat (issue #1023): a private conversation attached to the
// repository rather than to a forge issue. Starting one never opens an issue
// on the forge. The on-disk shape reuses the per-issue chat's thread.json +
// messages.jsonl (see chat.go); a small info.json carries the chat id + title
// so the list view has something to render before the first message lands.

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/guettli/agentloop/internal/webui/apiv1"
)

// repoChatsDirName is the per-loop directory that holds every repo-scoped
// chat. It lives beside the issues/ tree, not inside it, because a repo chat
// has no issue number to key a meta dir off of.
const repoChatsDirName = "chats"

// repoChatInfoFile stores the chat's stable metadata (id + title). The thread
// timestamps live in thread.json and the messages in messages.jsonl, exactly
// like the per-issue chat.
const repoChatInfoFile = "info.json"

// repoChatInfo is the small metadata record persisted alongside a repo chat's
// thread + messages.
type repoChatInfo struct {
	ID        string    `json:"id"`
	Title     string    `json:"title"`
	CreatedAt time.Time `json:"createdAt"`
}

// repoChatsDir is <dataDir>/<loop>/chats.
func repoChatsDir(dataDir, loopName string) string {
	return filepath.Join(dataDir, loopName, repoChatsDirName)
}

// repoChatDir is <dataDir>/<loop>/chats/<chatId>.
func repoChatDir(dataDir, loopName, chatID string) string {
	return filepath.Join(repoChatsDir(dataDir, loopName), chatID)
}

// newRepoChatID mints a short, URL-safe, lower-case-hex identifier for a new
// repo chat. 12 hex chars (48 bits) is ample for a per-repo, human-scale list
// and matches the ChatID path-parameter pattern in the OpenAPI spec.
func newRepoChatID() (string, error) {
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// createRepoChat allocates a fresh chat directory (id + info.json + seeded
// thread.json) and returns its metadata. The chat starts untitled; the agent
// sets a title after answering the first message (issue #1038), and a title is
// never accepted from the creating request.
func createRepoChat(dataDir, loopName string, now time.Time) (repoChatInfo, error) {
	for range 5 {
		id, err := newRepoChatID()
		if err != nil {
			return repoChatInfo{}, err
		}
		dir := repoChatDir(dataDir, loopName, id)
		if _, err := os.Stat(dir); err == nil {
			continue // astronomically unlikely collision — try another id
		}
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return repoChatInfo{}, err
		}
		info := repoChatInfo{ID: id, CreatedAt: now.UTC()}
		if err := writeRepoChatInfo(dir, info); err != nil {
			return repoChatInfo{}, err
		}
		// Seed the thread so list/GET report a consistent createdAt even
		// before the first message is posted.
		if err := writeChatThread(dir, chatThread{CreatedAt: now.UTC(), LastActiveAt: now.UTC()}); err != nil {
			return repoChatInfo{}, err
		}
		return info, nil
	}
	return repoChatInfo{}, fmt.Errorf("could not allocate a unique chat id")
}

func writeRepoChatInfo(dir string, info repoChatInfo) error {
	b, err := json.Marshal(info)
	if err != nil {
		return err
	}
	return writeFileAtomic(filepath.Join(dir, repoChatInfoFile), b)
}

func readRepoChatInfo(dir string) (repoChatInfo, error) {
	b, err := os.ReadFile(filepath.Join(dir, repoChatInfoFile))
	if err != nil {
		return repoChatInfo{}, err
	}
	var info repoChatInfo
	if err := json.Unmarshal(b, &info); err != nil {
		return repoChatInfo{}, fmt.Errorf("parse repo chat info: %w", err)
	}
	return info, nil
}

func writeChatThread(dir string, th chatThread) error {
	b, err := json.Marshal(th)
	if err != nil {
		return err
	}
	return writeFileAtomic(filepath.Join(dir, chatThreadFile), b)
}

func writeFileAtomic(path string, b []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// toChatMessageView maps the on-disk chatMessage to its wire shape. Shared by
// the repo-chat GET and POST handlers.
func toChatMessageView(m chatMessage) apiv1.ChatMessageView {
	mv := apiv1.ChatMessageView{
		Seq:  int32(m.Seq),
		Role: apiv1.ChatMessageViewRole(m.Role),
		Time: m.Time,
		Text: m.Text,
	}
	if m.Author != "" {
		a := m.Author
		mv.Author = &a
	}
	return mv
}

// loadRepoChatView materialises one chat as its wire shape, optionally tailing
// from a since=<seq> cursor.
func loadRepoChatView(dataDir, loopName, chatID string, since int) (apiv1.RepoChatView, error) {
	dir := repoChatDir(dataDir, loopName, chatID)
	info, err := readRepoChatInfo(dir)
	if err != nil {
		return apiv1.RepoChatView{}, err
	}
	th, err := readChatThread(dir)
	if err != nil {
		return apiv1.RepoChatView{}, err
	}
	msgs, err := readChatMessages(dir)
	if err != nil {
		return apiv1.RepoChatView{}, err
	}
	out := apiv1.RepoChatView{
		Loop:   loopName,
		ChatId: chatID,
		Title:  info.Title,
		Thread: apiv1.ChatThreadView{
			CreatedAt:    th.CreatedAt,
			LastActiveAt: th.LastActiveAt,
			DeliveredSeq: int32(th.DeliveredSeq),
		},
		Messages: make([]apiv1.ChatMessageView, 0, len(msgs)),
	}
	for _, m := range msgs {
		if since > 0 && m.Seq <= since {
			continue
		}
		out.Messages = append(out.Messages, toChatMessageView(m))
	}
	return out, nil
}

// listRepoChatSummaries scans <dataDir>/<loop>/chats for chat directories and
// returns their summaries, most-recently-active first. A missing chats dir is
// a normal "no chats yet" and returns an empty slice.
func listRepoChatSummaries(dataDir, loopName string) ([]apiv1.RepoChatSummary, error) {
	root := repoChatsDir(dataDir, loopName)
	entries, err := os.ReadDir(root)
	if errors.Is(err, fs.ErrNotExist) {
		return []apiv1.RepoChatSummary{}, nil
	}
	if err != nil {
		return nil, err
	}
	out := make([]apiv1.RepoChatSummary, 0, len(entries))
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		dir := filepath.Join(root, e.Name())
		info, err := readRepoChatInfo(dir)
		if errors.Is(err, fs.ErrNotExist) {
			continue // a directory without info.json is not a chat
		}
		if err != nil {
			return nil, err
		}
		th, err := readChatThread(dir)
		if err != nil {
			return nil, err
		}
		msgs, err := readChatMessages(dir)
		if err != nil {
			return nil, err
		}
		out = append(out, apiv1.RepoChatSummary{
			ChatId:       info.ID,
			Title:        info.Title,
			CreatedAt:    info.CreatedAt,
			LastActiveAt: th.LastActiveAt,
			MessageCount: int32(len(msgs)),
		})
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].LastActiveAt.After(out[j].LastActiveAt)
	})
	return out, nil
}

// ListRepoChats returns every repo-scoped chat for the loop. Gated by
// forgeClientFor's allowlist, the same trust boundary the per-issue chat and
// the issue actions use.
func (h *apiHandler) ListRepoChats(w http.ResponseWriter, r *http.Request, loopName apiv1.LoopName) {
	fc, ok := h.forgeClientFor(w, r, loopName)
	if !ok {
		return
	}
	if !h.repoChatEnabled(w, loopName) {
		return
	}
	chats, err := listRepoChatSummaries(h.s.cfg.Data.DataDir, loopName)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	h.markIdentityUsed(fc.identity)
	writeJSON(w, http.StatusOK, apiv1.RepoChatList{Loop: loopName, Chats: chats})
}

// CreateRepoChat starts a new repo-scoped chat and returns it. No forge issue
// is created — this is the "chat in that repo, without an issue" entry point.
// The chat starts untitled: a title is never taken from the request; the agent
// sets one after answering the first message (issue #1038).
func (h *apiHandler) CreateRepoChat(w http.ResponseWriter, r *http.Request, loopName apiv1.LoopName) {
	fc, ok := h.forgeClientFor(w, r, loopName)
	if !ok {
		return
	}
	if !h.repoChatEnabled(w, loopName) {
		return
	}
	info, err := createRepoChat(h.s.cfg.Data.DataDir, loopName, h.s.now())
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	view, err := loadRepoChatView(h.s.cfg.Data.DataDir, loopName, info.ID, 0)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	h.markIdentityUsed(fc.identity)
	writeJSON(w, http.StatusCreated, view)
}

// GetRepoChat returns one repo-scoped chat thread + messages, optionally
// tailing from a since=<seq> cursor.
func (h *apiHandler) GetRepoChat(w http.ResponseWriter, r *http.Request, loopName apiv1.LoopName, chatID apiv1.ChatID, params apiv1.GetRepoChatParams) {
	fc, ok := h.forgeClientFor(w, r, loopName)
	if !ok {
		return
	}
	if !h.repoChatEnabled(w, loopName) {
		return
	}
	if !h.repoChatExists(w, loopName, chatID) {
		return
	}
	since := 0
	if params.Since != nil {
		since = int(*params.Since)
	}
	view, err := loadRepoChatView(h.s.cfg.Data.DataDir, loopName, chatID, since)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	// Attach the live run status so an open thread shows what the agent is
	// doing while it works, refreshed on this same poll (issue #1288).
	view.Run = h.s.cfg.Data.repoChatRunView(loopName, chatID)
	h.markIdentityUsed(fc.identity)
	writeJSON(w, http.StatusOK, view)
}

// PostRepoChatMessage appends one user message to a repo chat's append-only
// log. Unlike the per-issue chat there is no parked-prompt precondition, so a
// message is always accepted once the chat exists.
func (h *apiHandler) PostRepoChatMessage(w http.ResponseWriter, r *http.Request, loopName apiv1.LoopName, chatID apiv1.ChatID) {
	var body apiv1.ChatMessageRequest
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return
	}
	if strings.TrimSpace(body.Text) == "" {
		writeJSONError(w, http.StatusBadRequest, "chat message text is required")
		return
	}
	fc, ok := h.forgeClientFor(w, r, loopName)
	if !ok {
		return
	}
	if !h.repoChatEnabled(w, loopName) {
		return
	}
	if !h.repoChatExists(w, loopName, chatID) {
		return
	}
	dir := repoChatDir(h.s.cfg.Data.DataDir, loopName, chatID)
	msg, err := appendUserMessageToDir(dir, fc.identity.Login, body.Text, h.s.now())
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	h.markIdentityUsed(fc.identity)
	// Wake the loop so scanRepoChats dispatches this message's agent run
	// promptly instead of waiting for the next periodic safety-net tick
	// (issue #1287). Loop-only, exactly like a verified forge webhook — the
	// standalone `serve` posture leaves OnWebhook nil and falls back to the tick.
	if h.s.cfg.OnWebhook != nil {
		h.s.cfg.OnWebhook(loopName)
	}
	writeJSON(w, http.StatusAccepted, toChatMessageView(msg))
}

// repoChatEnabled reports whether repo chat is turned on for the loop, writing
// a 404 (or 500) and returning false when it is not. The loop lane that
// answers chats (scanRepoChats) no-ops unless Chat.Enabled, so without this
// gate a user could open a chat and post messages against a chat-disabled repo
// and never get a reply — the message just accumulates unanswered (issue
// #1283). Gating the HTTP surface on the same flag the lane uses keeps the two
// in lockstep, matching the "the REST endpoints return 404" contract in
// config.ChatConfig.
func (h *apiHandler) repoChatEnabled(w http.ResponseWriter, loopName string) bool {
	repo, err := h.s.cfg.Data.FindRepo(loopName)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			writeJSONError(w, http.StatusNotFound,
				fmt.Sprintf("loop %q not found", loopName))
		} else {
			writeJSONError(w, http.StatusInternalServerError, err.Error())
		}
		return false
	}
	if repo.Config == nil || !repo.Config.Chat.Enabled {
		writeJSONError(w, http.StatusNotFound,
			fmt.Sprintf("repo chat is disabled for loop %q", loopName))
		return false
	}
	return true
}

// repoChatExists writes a 404 (or 500) and returns false when the chat dir is
// missing; returns true when it is present.
func (h *apiHandler) repoChatExists(w http.ResponseWriter, loopName, chatID string) bool {
	dir := repoChatDir(h.s.cfg.Data.DataDir, loopName, chatID)
	if _, err := os.Stat(dir); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			writeJSONError(w, http.StatusNotFound,
				fmt.Sprintf("chat %q not found in loop %q", chatID, loopName))
			return false
		}
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return false
	}
	return true
}
