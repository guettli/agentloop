package webui

// Read-side helpers for the AgentLoop UI's private per-issue chat. Issue #851.
//
// The write path lives in internal/loop (chat.go, chat_flow.go); this file
// duplicates the on-disk shape to keep the two packages decoupled (webui
// cannot import internal/loop, which imports the daemon that hosts webui).

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/guettli/agentloop/internal/webui/apiv1"
)

// chatDirName mirrors internal/loop.chatDirName.
const chatDirName = "chat"

// chatThreadFile mirrors internal/loop.chatThreadFile.
const chatThreadFile = "thread.json"

// chatMessagesFile mirrors internal/loop.chatMessagesFile.
const chatMessagesFile = "messages.jsonl"

// chatMessage mirrors internal/loop.chatMessage for read purposes.
type chatMessage struct {
	Seq    int       `json:"seq"`
	Role   string    `json:"role"`
	Author string    `json:"author,omitempty"`
	Time   time.Time `json:"time"`
	Text   string    `json:"text"`
}

// chatThread mirrors internal/loop.chatThread.
type chatThread struct {
	CreatedAt    time.Time `json:"createdAt"`
	LastActiveAt time.Time `json:"lastActiveAt"`
	DeliveredSeq int       `json:"deliveredSeq"`
}

// loadChatFromMeta materialises the chat thread for the issue whose meta
// dir is metaDir. A missing chat directory returns a zero thread and no
// messages; io errors bubble.
func loadChatFromMeta(metaDir string) (chatThread, []chatMessage, error) {
	dir := filepath.Join(metaDir, chatDirName)
	th, err := readChatThread(dir)
	if err != nil {
		return chatThread{}, nil, err
	}
	msgs, err := readChatMessages(dir)
	if err != nil {
		return chatThread{}, nil, err
	}
	return th, msgs, nil
}

func readChatThread(dir string) (chatThread, error) {
	b, err := os.ReadFile(filepath.Join(dir, chatThreadFile))
	if errors.Is(err, fs.ErrNotExist) {
		return chatThread{}, nil
	}
	if err != nil {
		return chatThread{}, err
	}
	var th chatThread
	if err := json.Unmarshal(b, &th); err != nil {
		return chatThread{}, fmt.Errorf("parse chat thread: %w", err)
	}
	return th, nil
}

func readChatMessages(dir string) ([]chatMessage, error) {
	f, err := os.Open(filepath.Join(dir, chatMessagesFile))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	var out []chatMessage
	sc := bufio.NewScanner(f)
	buf := make([]byte, 0, 64*1024)
	sc.Buffer(buf, 1024*1024)
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 {
			continue
		}
		var m chatMessage
		if err := json.Unmarshal(line, &m); err != nil {
			return nil, fmt.Errorf("parse chat message: %w", err)
		}
		out = append(out, m)
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// readChatFingerprint returns a stable byte-string that changes whenever
// the thread state changes. The Poller byte-compares this on every tick
// to decide whether to emit a "chat" SSE event.
func readChatFingerprint(metaDir string) ([]byte, error) {
	dir := filepath.Join(metaDir, chatDirName)
	th, err := readChatThread(dir)
	if err != nil {
		return nil, err
	}
	msgs, err := readChatMessages(dir)
	if err != nil {
		return nil, err
	}
	tip := 0
	if n := len(msgs); n > 0 {
		tip = msgs[n-1].Seq
	}
	return fmt.Appendf(nil, "n=%d tip=%d del=%d act=%d",
		len(msgs), tip, th.DeliveredSeq, th.LastActiveAt.UnixNano()), nil
}

// chatView renders the loaded chat state as the apiv1.ChatView shape.
func chatView(loopName string, number int, th chatThread, msgs []chatMessage, since int) apiv1.ChatView {
	out := apiv1.ChatView{
		Loop:   loopName,
		Number: int32(number),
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
		out.Messages = append(out.Messages, mv)
	}
	return out
}

// chatMetaEntry names one issue whose meta dir carries a chat/
// subdirectory. The Poller uses this to bound its per-tick fingerprint
// scan to issues that could actually have chat state.
type chatMetaEntry struct {
	number  int
	metaDir string
}

// chatMetaEntries scans issuesDir for NNNN.meta subdirectories that carry
// a chat/ subdirectory.
func (d *Data) chatMetaEntries(issuesDir string) ([]chatMetaEntry, error) {
	entries, err := os.ReadDir(issuesDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []chatMetaEntry
	for _, e := range entries {
		if !e.IsDir() || !strings.HasSuffix(e.Name(), MetaSuffix) {
			continue
		}
		n, err := strconv.Atoi(strings.TrimSuffix(e.Name(), MetaSuffix))
		if err != nil {
			continue
		}
		metaDir := filepath.Join(issuesDir, e.Name())
		if _, err := os.Stat(filepath.Join(metaDir, chatDirName)); err != nil {
			continue
		}
		out = append(out, chatMetaEntry{number: n, metaDir: metaDir})
	}
	return out, nil
}

// appendChatUserMessage writes one user message to the per-issue chat log.
// Mirrors internal/loop.chatStore.Append for the user path. Duplicated here so
// the webui package does not need to import internal/loop.
func appendChatUserMessage(metaDir, author, text string, now time.Time) (chatMessage, error) {
	return appendUserMessageToDir(filepath.Join(metaDir, chatDirName), author, text, now)
}

// appendUserMessageToDir appends one user message to the thread stored
// directly under dir (thread.json + messages.jsonl). The per-issue chat wraps
// this with the `chat/` subdir; the repo-scoped chat (issue #1023) points it
// straight at the chat directory.
func appendUserMessageToDir(dir, author, text string, now time.Time) (chatMessage, error) {
	if strings.TrimSpace(text) == "" {
		return chatMessage{}, fmt.Errorf("chat message text must not be empty")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return chatMessage{}, err
	}
	th, err := readChatThread(dir)
	if err != nil {
		return chatMessage{}, err
	}
	if th.CreatedAt.IsZero() {
		th.CreatedAt = now
	}
	th.LastActiveAt = now
	msgs, err := readChatMessages(dir)
	if err != nil {
		return chatMessage{}, err
	}
	tip := 0
	if n := len(msgs); n > 0 {
		tip = msgs[n-1].Seq
	}
	msg := chatMessage{
		Seq:    tip + 1,
		Role:   "user",
		Author: author,
		Time:   now.UTC(),
		Text:   text,
	}
	line, err := json.Marshal(msg)
	if err != nil {
		return chatMessage{}, err
	}
	f, err := os.OpenFile(filepath.Join(dir, chatMessagesFile), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return chatMessage{}, err
	}
	if _, err := f.Write(append(line, '\n')); err != nil {
		_ = f.Close()
		return chatMessage{}, err
	}
	if err := f.Close(); err != nil {
		return chatMessage{}, err
	}
	tb, err := json.Marshal(th)
	if err != nil {
		return chatMessage{}, err
	}
	tmp := filepath.Join(dir, chatThreadFile) + ".tmp"
	if err := os.WriteFile(tmp, tb, 0o644); err != nil {
		return chatMessage{}, err
	}
	if err := os.Rename(tmp, filepath.Join(dir, chatThreadFile)); err != nil {
		return chatMessage{}, err
	}
	return msg, nil
}
