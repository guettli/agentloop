package webui

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/guettli/agentloop/internal/config"
	"github.com/guettli/agentloop/internal/lock"
	"github.com/guettli/agentloop/internal/meta"
	"github.com/guettli/agentloop/internal/webui/apiv1"
)

// GetIssueChat returns the full chat thread + messages for one issue,
// optionally tailing from a since=<seq> cursor. Read-only endpoint gated
// by forgeClientFor's allowlist so the private chat surface is only
// visible to users who can already act on the loop.
func (h *apiHandler) GetIssueChat(w http.ResponseWriter, r *http.Request, loopName apiv1.LoopName, number apiv1.IssueNumber, params apiv1.GetIssueChatParams) {
	fc, ok := h.forgeClientFor(w, r, loopName)
	if !ok {
		return
	}
	metaDir := issueMetaDir(h.s.cfg.Data.DataDir, loopName, int(number))
	if _, err := os.Stat(metaDir); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			writeJSONError(w, http.StatusNotFound,
				fmt.Sprintf("issue %d not found in loop %q", int(number), loopName))
			return
		}
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	th, msgs, err := loadChatFromMeta(metaDir)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	since := 0
	if params.Since != nil {
		since = int(*params.Since)
	}
	h.markIdentityUsed(fc.identity)
	writeJSON(w, http.StatusOK, chatView(loopName, int(number), th, msgs, since))
}

// PostIssueChatMessage appends one user message to the chat's append-only
// log and pings the daemon via notifyActivity so the next tick sees it.
// The actual "restore InputLabel of the parked prompt" work happens on
// the daemon side (internal/loop.resumeParkedChats).
func (h *apiHandler) PostIssueChatMessage(w http.ResponseWriter, r *http.Request, loopName apiv1.LoopName, number apiv1.IssueNumber) {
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
	metaDir := issueMetaDir(h.s.cfg.Data.DataDir, loopName, int(number))
	if _, err := os.Stat(metaDir); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			writeJSONError(w, http.StatusNotFound,
				fmt.Sprintf("issue %d not found in loop %q", int(number), loopName))
			return
		}
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	// Reject sends the daemon has nothing to do with: no parked prompt
	// waiting for a chat reply AND no live run to fold the message into
	// on its next tick. Otherwise the message would sit in messages.jsonl
	// and `resumeOneChat` would exit early on the missing promptKey,
	// looking like the chat is broken (issue #901).
	idle, err := chatIsIdle(metaDir, loopName, int(number), h.s.cfg.Data.IssueMirror)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if idle {
		writeJSONErrorCode(w, http.StatusConflict,
			"The agent has not asked a question here; use the Feedback box to post a public comment instead.",
			"chat-idle")
		return
	}
	msg, err := appendChatUserMessage(metaDir, fc.identity.Login, body.Text, h.s.now())
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	h.markIdentityUsed(fc.identity)
	h.notifyActivity(loopName, int(number))
	// Nudge every open UI tab immediately — the Poller notices on its
	// next tick too, but a direct publish makes the sender's own message
	// appear without a poll-interval wait.
	_ = h.s.broker.Publish(EventChat, apiv1.ChatChanged{Loop: loopName, Number: number})
	mv := apiv1.ChatMessageView{
		Seq:  int32(msg.Seq),
		Role: apiv1.ChatMessageViewRole(msg.Role),
		Time: msg.Time,
		Text: msg.Text,
	}
	if msg.Author != "" {
		a := msg.Author
		mv.Author = &a
	}
	writeJSON(w, http.StatusAccepted, mv)
}

// issueMetaDir returns the <dataDir>/<loop>/issues/<N>.meta path.
func issueMetaDir(dataDir, loopName string, number int) string {
	return filepath.Join(dataDir, loopName, "issues", strconv.Itoa(number)+MetaSuffix)
}

// chatIsIdle reports whether a chat send at (loopName, number) would fall on
// the floor — neither a parked prompt (promptKey set AND the issue currently
// carries a `loop/*-waiting` label) nor a live agent run to fold the message
// into on the next tick. Mirrors the guards in `resumeOneChat` in
// `internal/loop/chat_flow.go` so the UI never invites an action the daemon
// would silently drop (issue #901).
//
// A missing issueMirror (the daemon was started without one wired) is
// treated as "labels unknown"; the check then falls back to lock liveness.
func chatIsIdle(metaDir, loopName string, number int,
	issueMirror func(loop string, number int, withBody bool) IssueMirrorRow,
) (bool, error) {
	if _, live, err := chatLockLive(metaDir); err != nil {
		return false, err
	} else if live {
		return false, nil
	}
	prompt, ok, err := meta.New(metaDir).Get("prompt")
	if err != nil {
		return false, err
	}
	if !ok || strings.TrimSpace(prompt) == "" {
		return true, nil
	}
	if issueMirror == nil {
		return true, nil
	}
	row := issueMirror(loopName, number, false)
	if !row.OK {
		return true, nil
	}
	for _, l := range row.Labels {
		if strings.HasPrefix(l, config.LabelNamespace) && strings.HasSuffix(l, "-waiting") {
			return false, nil
		}
	}
	return true, nil
}

// chatLockLive returns the current lockfile state for the issue whose meta
// dir is metaDir. Present but not live locks are treated as absent.
func chatLockLive(metaDir string) (lock.Info, bool, error) {
	info, ok, err := lock.Read(filepath.Join(metaDir, "agent.lock"))
	if err != nil || !ok {
		return lock.Info{}, false, err
	}
	return info, lock.Running(info), nil
}
