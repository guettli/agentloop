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
	_ = h.s.broker.Publish(EventChat, apiv1.ChatChanged{Loop: loopName, Number: int32(number)})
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
