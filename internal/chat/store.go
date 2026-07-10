// Package chat persists Web UI chat sessions on disk.
//
// A chat is a live conversation between one Web UI user and the agent backed
// by a persistent acpx session. The OS process that talks to acpx is fungible
// — it is launched on demand and torn down after an idle window — so the
// durable state lives here, under <dir>/<chat-id>/:
//
//	meta.json        — typed metadata (owner, loop, title, timestamps,
//	                   acpx session name)
//	transcript.jsonl — append-only NDJSON log of every message in & out,
//	                   so the SPA can replay history when reconnecting
//	                   even after the runner process exited
//
// One directory per chat keeps writes scoped: a transcript append never races
// with another chat's meta write. Concurrent access within one chat is
// serialised by the per-store mutex (the Web UI is a single binary, so
// per-file locking would only add noise — same trade-off as
// internal/webui/store).
//
// The runner (added in a later commit) drives this Store from the chat-server
// goroutine. Tests cover the storage primitives in isolation so a regression
// here is caught before the acpx wiring is exercised.
//
// A chat may optionally be attached to a forge issue via Chat.IssueNumber.
// Zero means "not attached" — the SPA still renders the chat, it just does
// not link back to an issue. The worker also polls an inbox.jsonl sibling
// of transcript.jsonl for freshly arrived user turns; AppendInbox and
// TailInbox are the two ends of that pipe.
package chat

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"sync"
	"time"
)

// idPattern restricts chat IDs to a filesystem-safe alphabet so <id>/ is a
// valid directory name everywhere. NewChatID produces strings that match.
var idPattern = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)

const (
	metaFile       = "meta.json"
	transcriptFile = "transcript.jsonl"
	inboxFile      = "inbox.jsonl"
)

// defaultInboxPollInterval is how often TailInbox re-reads the inbox file
// looking for new entries. The worker pod polls a PVC-backed file, so this
// trades a small amount of syscall traffic for a snappy user-perceived
// latency between "user hit send" and "agent started thinking".
const defaultInboxPollInterval = 250 * time.Millisecond

// Role names used on Message.Role. They are stable wire constants — the SSE
// layer and the SPA classify bubbles by them — so they live next to the type
// rather than as private strings inside the runner.
const (
	RoleUser   = "user"
	RoleAgent  = "agent"
	RoleSystem = "system"
)

// Kind names used on Message.Kind. They mirror the acpx ACP entry kinds
// (see internal/agent/transcript.go) so the runner can forward parsed acpx
// updates straight into the transcript without translation.
const (
	KindUserMessage  = "user_message"
	KindAgentMessage = "agent_message"
	KindAgentThought = "agent_thought"
	KindToolCall     = "tool_call"
	KindError        = "error"
	KindResult       = "result"
)

// Chat is the typed metadata persisted as meta.json. It is the chat's
// identity card; the conversation itself lives in transcript.jsonl.
type Chat struct {
	// ID is the unique chat identifier — also the directory name. Stable
	// for the lifetime of the chat. See NewChatID.
	ID string `json:"id"`

	// OwnerUsername is the Web UI user that created the chat. Chats are
	// owner-private; the HTTP layer enforces it on every request.
	OwnerUsername string `json:"ownerUsername"`

	// LoopName is the loop the chat is scoped to. The runner uses it to pick
	// up the acpx-config (which agent, which flags, which account) when it
	// launches a subprocess.
	LoopName string `json:"loopName"`

	// IssueNumber is the forge issue this chat is attached to, or 0 when
	// the chat is unattached. Unattached chats are a future affordance —
	// there is no UI for them yet — but the field is stored so an attached
	// chat can be listed under an issue without a second lookup.
	IssueNumber int `json:"issueNumber"`

	// Title is a free-text label the owner can edit. Empty is allowed; the
	// SPA shows a placeholder ("Untitled chat") in that case.
	Title string `json:"title"`

	// SessionName is the acpx session name passed via `-s <name>`. Stable
	// per chat so a relaunch resumes the same conversation. Derived from
	// the chat ID at Create time so a meta.json hand-edit cannot point two
	// chats at the same acpx session.
	SessionName string `json:"sessionName"`

	// CreatedAt is when Create wrote meta.json.
	CreatedAt time.Time `json:"createdAt"`

	// LastActiveAt is the wall-clock time of the most recent activity in
	// this chat — bumped on Touch (user message in or agent message out).
	// Drives List ordering and the retention sweeper added in a later
	// phase.
	LastActiveAt time.Time `json:"lastActiveAt"`
}

// Message is one line of transcript.jsonl. Lines are JSON objects, one per
// message, terminated by '\n'. The on-disk format is append-only so a crash
// mid-write leaves the partial line behind — Messages skips lines that fail
// to parse, so a torn tail does not break replay.
type Message struct {
	// Seq is the 1-based ordinal of this message within the chat. Assigned
	// by AppendMessage; callers must not set it.
	Seq int64 `json:"seq"`

	// Time is when the message was appended.
	Time time.Time `json:"time"`

	// Role is who the message is from. See the Role* constants.
	Role string `json:"role"`

	// Kind is the message subtype. See the Kind* constants.
	Kind string `json:"kind"`

	// Body is the rendered text. For tool_call / result entries the runner
	// may stash structured detail in Extra; Body always contains a
	// human-readable summary so the SPA can render even unknown kinds.
	Body string `json:"body"`

	// Tool, ToolID, Status carry the tool-call shape from acpx
	// (see internal/agent/transcript.Entry). Empty for non-tool kinds.
	Tool   string `json:"tool,omitempty"`
	ToolID string `json:"toolId,omitempty"`
	Status string `json:"status,omitempty"`
}

// Store is the chats root directory.
type Store struct {
	dir               string
	mu                sync.Mutex
	inboxPollInterval time.Duration
}

// New returns a Store rooted at dir. The directory and per-chat subdirs are
// created lazily on the first write.
func New(dir string) *Store {
	return &Store{dir: dir, inboxPollInterval: defaultInboxPollInterval}
}

// SetInboxPollInterval overrides how often TailInbox polls the on-disk
// inbox file for new messages. Zero or negative values are ignored.
// Intended for tests that want faster turnaround than the default.
func (s *Store) SetInboxPollInterval(d time.Duration) {
	if d <= 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.inboxPollInterval = d
}

// Dir returns the directory the store writes to.
func (s *Store) Dir() string { return s.dir }

// ValidateID returns nil iff id is a syntactically valid chat ID.
func ValidateID(id string) error {
	if !idPattern.MatchString(id) {
		return fmt.Errorf("chat id %q must match %s", id, idPattern)
	}
	return nil
}

// NewChatID returns a fresh random chat ID. 16 bytes of crypto/rand encoded
// as RawURLBase64 yields a 22-char ID that fits idPattern.
func NewChatID() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func (s *Store) chatDir(id string) string   { return filepath.Join(s.dir, id) }
func (s *Store) metaPath(id string) string  { return filepath.Join(s.chatDir(id), metaFile) }
func (s *Store) tscPath(id string) string   { return filepath.Join(s.chatDir(id), transcriptFile) }
func (s *Store) inboxPath(id string) string { return filepath.Join(s.chatDir(id), inboxFile) }

// Create writes a fresh chat directory and returns the typed Chat.
//
// ownerUsername, loopName must be non-empty. issueNumber may be 0 to signal
// "unattached"; any positive value scopes the chat to that forge issue.
// title may be empty. now is the CreatedAt / LastActiveAt timestamp —
// injected so tests can use deterministic times. The session name is
// derived from the generated chat ID so two chats never collide on the
// same acpx session.
func (s *Store) Create(ownerUsername, loopName string, issueNumber int, title string, now time.Time) (*Chat, error) {
	if ownerUsername == "" {
		return nil, fmt.Errorf("ownerUsername must not be empty")
	}
	if loopName == "" {
		return nil, fmt.Errorf("loopName must not be empty")
	}
	if issueNumber < 0 {
		return nil, fmt.Errorf("issueNumber must be >= 0, got %d", issueNumber)
	}
	id, err := NewChatID()
	if err != nil {
		return nil, err
	}
	c := &Chat{
		ID:            id,
		OwnerUsername: ownerUsername,
		LoopName:      loopName,
		IssueNumber:   issueNumber,
		Title:         title,
		SessionName:   "agentloop-chat-" + id,
		CreatedAt:     now,
		LastActiveAt:  now,
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := os.MkdirAll(s.chatDir(id), 0o755); err != nil {
		return nil, err
	}
	if err := writeJSON(s.metaPath(id), c); err != nil {
		return nil, err
	}
	return c, nil
}

// Get returns the chat with this ID, or (nil, false) if no such chat exists.
func (s *Store) Get(id string) (*Chat, bool, error) {
	if err := ValidateID(id); err != nil {
		return nil, false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var c Chat
	ok, err := readJSON(s.metaPath(id), &c)
	if err != nil || !ok {
		return nil, ok, err
	}
	return &c, true, nil
}

// List returns every chat, sorted by LastActiveAt descending (newest first).
// Chats whose meta.json fails to parse are skipped — a corrupt chat must not
// hide the rest of the list from the operator.
func (s *Store) List() ([]*Chat, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entries, err := os.ReadDir(s.dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []*Chat
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		if err := ValidateID(e.Name()); err != nil {
			continue
		}
		var c Chat
		ok, err := readJSON(filepath.Join(s.dir, e.Name(), metaFile), &c)
		if err != nil || !ok {
			continue
		}
		out = append(out, &c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].LastActiveAt.After(out[j].LastActiveAt) })
	return out, nil
}

// Delete removes the chat directory entirely. Missing chats are not an error
// — deleting an already-deleted chat is the same operation.
func (s *Store) Delete(id string) error {
	if err := ValidateID(id); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	err := os.RemoveAll(s.chatDir(id))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

// Touch bumps LastActiveAt to now and rewrites meta.json. Returns
// fs.ErrNotExist if the chat does not exist. Title and other metadata are
// preserved.
func (s *Store) Touch(id string, now time.Time) error {
	if err := ValidateID(id); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var c Chat
	ok, err := readJSON(s.metaPath(id), &c)
	if err != nil {
		return err
	}
	if !ok {
		return fs.ErrNotExist
	}
	c.LastActiveAt = now
	return writeJSON(s.metaPath(id), &c)
}

// SetTitle updates the chat's title and rewrites meta.json. Returns
// fs.ErrNotExist if the chat does not exist.
func (s *Store) SetTitle(id, title string) error {
	if err := ValidateID(id); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var c Chat
	ok, err := readJSON(s.metaPath(id), &c)
	if err != nil {
		return err
	}
	if !ok {
		return fs.ErrNotExist
	}
	c.Title = title
	return writeJSON(s.metaPath(id), &c)
}

// AppendMessage atomically appends msg to the chat's transcript. The Seq
// field is assigned by AppendMessage (any caller-supplied value is
// overwritten); the returned Message is the persisted form.
//
// Returns fs.ErrNotExist if the chat does not exist.
func (s *Store) AppendMessage(id string, msg Message) (Message, error) {
	if err := ValidateID(id); err != nil {
		return Message{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ensureChatLocked(id); err != nil {
		return Message{}, err
	}
	return appendLineLocked(s.tscPath(id), msg)
}

// AppendInbox appends a user turn to the chat's inbox for the worker to
// pick up. The inbox is a sibling of transcript.jsonl and uses the same
// on-disk NDJSON shape as messages; Role and Kind are always the user
// variants, so callers only supply the body.
//
// The transcript is NOT written here — the worker echoes the message back
// into the transcript once it has actually processed the turn, so replay
// order matches processing order.
//
// Returns fs.ErrNotExist if the chat does not exist.
func (s *Store) AppendInbox(id, body string, now time.Time) (Message, error) {
	if err := ValidateID(id); err != nil {
		return Message{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ensureChatLocked(id); err != nil {
		return Message{}, err
	}
	return appendLineLocked(s.inboxPath(id), Message{
		Time: now,
		Role: RoleUser,
		Kind: KindUserMessage,
		Body: body,
	})
}

// Inbox returns inbox entries with Seq > since. Malformed lines are skipped
// so a torn tail does not break the worker's poll loop. Returns
// (nil, nil) if the chat has no inbox yet, and fs.ErrNotExist if the chat
// does not exist at all.
func (s *Store) Inbox(id string, since int64) ([]Message, error) {
	if err := ValidateID(id); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ensureChatLocked(id); err != nil {
		return nil, err
	}
	return readEntriesSince(s.inboxPath(id), since)
}

// TailInbox streams inbox entries with Seq > since to the returned channel
// until ctx is canceled. The channel is closed when the goroutine exits.
// New entries appear at the polling cadence configured on the Store.
//
// The chat must exist at the time TailInbox is called — it returns
// fs.ErrNotExist otherwise. Once the goroutine is running the inbox file
// may be missing (it is created lazily on the first AppendInbox); the
// poller waits for it to appear.
func (s *Store) TailInbox(ctx context.Context, id string, since int64) (<-chan Message, error) {
	if err := ValidateID(id); err != nil {
		return nil, err
	}
	s.mu.Lock()
	if err := s.ensureChatLocked(id); err != nil {
		s.mu.Unlock()
		return nil, err
	}
	interval := s.inboxPollInterval
	s.mu.Unlock()

	out := make(chan Message)
	go func() {
		defer close(out)
		cursor := since
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			s.mu.Lock()
			msgs, err := readEntriesSince(s.inboxPath(id), cursor)
			s.mu.Unlock()
			if err == nil {
				for _, m := range msgs {
					select {
					case out <- m:
						cursor = m.Seq
					case <-ctx.Done():
						return
					}
				}
			}
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	}()
	return out, nil
}

// ensureChatLocked returns fs.ErrNotExist if the chat directory (identified
// by its meta.json) does not exist. Caller must hold s.mu.
func (s *Store) ensureChatLocked(id string) error {
	if _, err := os.Stat(s.metaPath(id)); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return fs.ErrNotExist
		}
		return err
	}
	return nil
}

// appendLineLocked writes msg to path with a fresh, monotonic Seq. Caller
// must hold s.mu — the seq read and the append together are the critical
// section.
func appendLineLocked(path string, msg Message) (Message, error) {
	next, err := nextSeqLocked(path)
	if err != nil {
		return Message{}, err
	}
	msg.Seq = next
	line, err := json.Marshal(&msg)
	if err != nil {
		return Message{}, err
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return Message{}, err
	}
	defer func() { _ = f.Close() }()
	if _, err := f.Write(append(line, '\n')); err != nil {
		return Message{}, err
	}
	return msg, nil
}

// readEntriesSince returns every NDJSON Message in path with Seq > since,
// skipping malformed lines. A missing file is not an error — it means no
// entries yet.
func readEntriesSince(path string, since int64) ([]Message, error) {
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	var out []Message
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 32*1024*1024)
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 {
			continue
		}
		var m Message
		if err := json.Unmarshal(line, &m); err != nil {
			continue
		}
		if m.Seq <= since {
			continue
		}
		out = append(out, m)
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// Messages returns transcript entries with Seq > since, capped at limit
// (limit <= 0 means no cap). The bool reports whether more entries exist
// beyond the returned slice — the SPA uses it to render a "load older"
// affordance.
//
// Malformed lines are skipped so a torn tail (e.g. from a crash mid-write)
// does not break replay.
//
// Returns (nil, false, nil) if the chat has no transcript yet. Returns
// fs.ErrNotExist if the chat does not exist at all.
func (s *Store) Messages(id string, since int64, limit int) ([]Message, bool, error) {
	if err := ValidateID(id); err != nil {
		return nil, false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := os.Stat(s.metaPath(id)); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, false, fs.ErrNotExist
		}
		return nil, false, err
	}
	f, err := os.Open(s.tscPath(id))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = f.Close() }()
	out := []Message{}
	hasMore := false
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 32*1024*1024)
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 {
			continue
		}
		var m Message
		if err := json.Unmarshal(line, &m); err != nil {
			continue
		}
		if m.Seq <= since {
			continue
		}
		if limit > 0 && len(out) == limit {
			hasMore = true
			break
		}
		out = append(out, m)
	}
	if err := sc.Err(); err != nil {
		return nil, false, err
	}
	return out, hasMore, nil
}

// nextSeqLocked returns the Seq to assign to the next appended message: one
// more than the highest Seq currently in the transcript, or 1 if the
// transcript is empty / missing. Caller must hold s.mu.
func nextSeqLocked(path string) (int64, error) {
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return 1, nil
	}
	if err != nil {
		return 0, err
	}
	defer func() { _ = f.Close() }()
	var max int64
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 32*1024*1024)
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 {
			continue
		}
		var m Message
		if err := json.Unmarshal(line, &m); err != nil {
			continue
		}
		if m.Seq > max {
			max = m.Seq
		}
	}
	if err := sc.Err(); err != nil {
		return 0, err
	}
	return max + 1, nil
}

func readJSON(path string, v any) (bool, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err := json.Unmarshal(b, v); err != nil {
		return false, fmt.Errorf("parse %s: %w", path, err)
	}
	return true, nil
}

func writeJSON(path string, v any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
