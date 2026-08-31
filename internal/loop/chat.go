package loop

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

// chatDirName is the subdirectory under <N>.meta/ that holds one issue's
// private chat thread (issue #851). The transcript is append-only; the
// two-file layout (thread + messages.jsonl) trades a tiny amount of
// coordination for cheap tail reads and cheap "did anything change"
// byte-compares.
const chatDirName = "chat"

// chatThreadFile records the small bit of thread state that changes
// out-of-band with the append-only message log: creation time,
// most-recent activity time, and the delivered-to-agent high-water mark.
const chatThreadFile = "thread.json"

// chatMessagesFile is the append-only JSONL log. One JSON object per line
// (chatMessage). Lines are ordered by seq, monotonically increasing from 1.
const chatMessagesFile = "messages.jsonl"

// chatMessageRole enumerates who authored a chat message.
type chatMessageRole string

const (
	chatRoleUser   chatMessageRole = "user"
	chatRoleAgent  chatMessageRole = "agent"
	chatRoleSystem chatMessageRole = "system"
)

// chatMessage is one line in messages.jsonl. Author is the forge login for
// user messages, the agent name (or empty) for agent messages, and empty
// for system messages.
type chatMessage struct {
	Seq    int             `json:"seq"`
	Role   chatMessageRole `json:"role"`
	Author string          `json:"author,omitempty"`
	Time   time.Time       `json:"time"`
	Text   string          `json:"text"`
}

// chatThread is the on-disk shape of thread.json.
type chatThread struct {
	CreatedAt    time.Time `json:"createdAt"`
	LastActiveAt time.Time `json:"lastActiveAt"`
	DeliveredSeq int       `json:"deliveredSeq"`
}

// chatStore is the on-disk chat thread for one issue. The underlying files
// are created lazily on first write.
type chatStore struct {
	dir string
}

// newChatStore returns a chatStore rooted at <metaDir>/chat.
func newChatStore(metaDir string) *chatStore {
	return &chatStore{dir: filepath.Join(metaDir, chatDirName)}
}

// newChatStoreAt returns a chatStore whose thread.json + messages.jsonl live
// directly under dir, with no chat/ subdir. The repo-scoped chat (issue #1040)
// uses this so it reads/writes the very files the webui side already persists
// under <dataDir>/<loop>/chats/<chatId>/ (see internal/webui/repochat.go).
func newChatStoreAt(dir string) *chatStore {
	return &chatStore{dir: dir}
}

// Load returns the thread state and all messages. A store with no on-disk
// state returns a zero thread and an empty slice — the "no chat activity
// yet" shape.
func (s *chatStore) Load() (chatThread, []chatMessage, error) {
	th, err := s.loadThread()
	if err != nil {
		return chatThread{}, nil, err
	}
	msgs, err := s.loadMessages()
	if err != nil {
		return chatThread{}, nil, err
	}
	return th, msgs, nil
}

// MaxSeq returns the seq of the tip message, or 0 when the log is empty.
// Cheaper than Load when the caller only needs to compare against
// DeliveredSeq.
func (s *chatStore) MaxSeq() (int, error) {
	msgs, err := s.loadMessages()
	if err != nil {
		return 0, err
	}
	if len(msgs) == 0 {
		return 0, nil
	}
	return msgs[len(msgs)-1].Seq, nil
}

// Append writes one message to the log and refreshes the thread's
// LastActiveAt. seq is assigned as tip+1 so a manually-truncated log stays
// monotonic.
func (s *chatStore) Append(role chatMessageRole, author, text string, now time.Time) (chatMessage, error) {
	if text == "" {
		return chatMessage{}, fmt.Errorf("chat message text must not be empty")
	}
	if role == "" {
		return chatMessage{}, fmt.Errorf("chat message role must not be empty")
	}
	if err := os.MkdirAll(s.dir, 0o755); err != nil {
		return chatMessage{}, err
	}
	th, err := s.loadThread()
	if err != nil {
		return chatMessage{}, err
	}
	if th.CreatedAt.IsZero() {
		th.CreatedAt = now
	}
	th.LastActiveAt = now
	tip, err := s.MaxSeq()
	if err != nil {
		return chatMessage{}, err
	}
	msg := chatMessage{
		Seq:    tip + 1,
		Role:   role,
		Author: author,
		Time:   now.UTC(),
		Text:   text,
	}
	line, err := json.Marshal(msg)
	if err != nil {
		return chatMessage{}, err
	}
	f, err := os.OpenFile(s.messagesPath(), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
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
	if err := s.saveThread(th); err != nil {
		return chatMessage{}, err
	}
	return msg, nil
}

// AdvanceDelivered moves the "delivered to agent" high-water mark forward.
// Callers write this AFTER a resumed dispatch + lock write succeed so a
// crash between prompt-write and dispatch re-includes any undelivered
// messages instead of dropping them (issue #851).
func (s *chatStore) AdvanceDelivered(seq int) error {
	th, err := s.loadThread()
	if err != nil {
		return err
	}
	if seq <= th.DeliveredSeq {
		return nil
	}
	th.DeliveredSeq = seq
	if err := os.MkdirAll(s.dir, 0o755); err != nil {
		return err
	}
	return s.saveThread(th)
}

func (s *chatStore) threadPath() string   { return filepath.Join(s.dir, chatThreadFile) }
func (s *chatStore) messagesPath() string { return filepath.Join(s.dir, chatMessagesFile) }

func (s *chatStore) loadThread() (chatThread, error) {
	b, err := os.ReadFile(s.threadPath())
	if errors.Is(err, fs.ErrNotExist) {
		return chatThread{}, nil
	}
	if err != nil {
		return chatThread{}, err
	}
	var th chatThread
	if err := json.Unmarshal(b, &th); err != nil {
		return chatThread{}, fmt.Errorf("parse %s: %w", s.threadPath(), err)
	}
	return th, nil
}

func (s *chatStore) saveThread(th chatThread) error {
	b, err := json.Marshal(th)
	if err != nil {
		return err
	}
	tmp := s.threadPath() + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, s.threadPath())
}

func (s *chatStore) loadMessages() ([]chatMessage, error) {
	f, err := os.Open(s.messagesPath())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	var out []chatMessage
	sc := bufio.NewScanner(f)
	// Chat messages carry prompts, which can be large; the default 64KiB
	// scanner buffer is too small.
	buf := make([]byte, 0, 64*1024)
	sc.Buffer(buf, 1024*1024)
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 {
			continue
		}
		var m chatMessage
		if err := json.Unmarshal(line, &m); err != nil {
			return nil, fmt.Errorf("parse %s: %w", s.messagesPath(), err)
		}
		out = append(out, m)
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return out, nil
}
