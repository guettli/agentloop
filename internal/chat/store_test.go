package chat

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fixedTime is the deterministic base time used by every test so test
// assertions can quote exact timestamps.
var fixedTime = time.Date(2026, 6, 27, 12, 0, 0, 0, time.UTC)

func newStore(t *testing.T) *Store {
	t.Helper()
	return New(t.TempDir())
}

func mustCreate(t *testing.T, s *Store, owner, loop, title string) *Chat {
	t.Helper()
	c, err := s.Create(owner, loop, 0, title, fixedTime)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	return c
}

func TestNewChatIDMatchesPattern(t *testing.T) {
	for i := 0; i < 32; i++ {
		id, err := NewChatID()
		if err != nil {
			t.Fatalf("NewChatID: %v", err)
		}
		if err := ValidateID(id); err != nil {
			t.Fatalf("generated id %q is invalid: %v", id, err)
		}
	}
}

func TestValidateIDRejectsBadInputs(t *testing.T) {
	bad := []string{"", ".", "..", "has/slash", "has\\backslash", "has space", strings.Repeat("a", 65)}
	for _, id := range bad {
		if err := ValidateID(id); err == nil {
			t.Errorf("ValidateID(%q) = nil, want error", id)
		}
	}
}

func TestCreateRequiresOwnerAndLoop(t *testing.T) {
	s := newStore(t)
	if _, err := s.Create("", "loop", 0, "title", fixedTime); err == nil {
		t.Error("Create with empty owner: want error, got nil")
	}
	if _, err := s.Create("alice", "", 0, "title", fixedTime); err == nil {
		t.Error("Create with empty loop: want error, got nil")
	}
	if _, err := s.Create("alice", "loop", -1, "title", fixedTime); err == nil {
		t.Error("Create with negative issue number: want error, got nil")
	}
}

func TestCreateThenGetRoundTrip(t *testing.T) {
	s := newStore(t)
	c := mustCreate(t, s, "alice", "agentloop", "first thread")
	if c.ID == "" || c.SessionName == "" {
		t.Fatalf("Create returned zero ID/SessionName: %+v", c)
	}
	if !strings.HasSuffix(c.SessionName, c.ID) {
		t.Errorf("SessionName %q should embed ID %q", c.SessionName, c.ID)
	}
	if !c.CreatedAt.Equal(fixedTime) || !c.LastActiveAt.Equal(fixedTime) {
		t.Errorf("timestamps not stamped: %+v", c)
	}
	if c.IssueNumber != 0 {
		t.Errorf("IssueNumber = %d, want 0 for unattached chat", c.IssueNumber)
	}

	got, ok, err := s.Get(c.ID)
	if err != nil || !ok {
		t.Fatalf("Get(%q) = (%+v, %v, %v)", c.ID, got, ok, err)
	}
	if got.OwnerUsername != "alice" || got.LoopName != "agentloop" || got.Title != "first thread" {
		t.Errorf("Get fields mismatch: %+v", got)
	}
}

func TestCreateAttachedToIssueRoundTrip(t *testing.T) {
	s := newStore(t)
	c, err := s.Create("alice", "agentloop", 745, "about #745", fixedTime)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if c.IssueNumber != 745 {
		t.Errorf("Create returned IssueNumber = %d, want 745", c.IssueNumber)
	}
	got, ok, err := s.Get(c.ID)
	if err != nil || !ok {
		t.Fatalf("Get(%q) = (%+v, %v, %v)", c.ID, got, ok, err)
	}
	if got.IssueNumber != 745 {
		t.Errorf("persisted IssueNumber = %d, want 745", got.IssueNumber)
	}
}

func TestGetMissingChat(t *testing.T) {
	s := newStore(t)
	_, ok, err := s.Get("does-not-exist")
	if err != nil {
		t.Fatalf("Get missing chat: unexpected err %v", err)
	}
	if ok {
		t.Error("Get missing chat: want ok=false")
	}
}

func TestListSortsByLastActiveDesc(t *testing.T) {
	s := newStore(t)
	older, err := s.Create("alice", "agentloop", 0, "older", fixedTime)
	if err != nil {
		t.Fatal(err)
	}
	newer, err := s.Create("alice", "agentloop", 0, "newer", fixedTime.Add(5*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("List: got %d entries, want 2", len(got))
	}
	if got[0].ID != newer.ID || got[1].ID != older.ID {
		t.Errorf("List order: got [%s, %s], want [%s, %s]",
			got[0].ID, got[1].ID, newer.ID, older.ID)
	}
}

func TestListEmptyDirIsNotAnError(t *testing.T) {
	// New chats live in a directory that does not exist yet — List must
	// treat that as "no chats" rather than surface ENOENT.
	s := New(filepath.Join(t.TempDir(), "absent"))
	got, err := s.List()
	if err != nil {
		t.Fatalf("List on missing dir: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("List on missing dir: got %d entries, want 0", len(got))
	}
}

func TestListSkipsCorruptMeta(t *testing.T) {
	s := newStore(t)
	good := mustCreate(t, s, "alice", "agentloop", "good")

	// Hand-craft a chat dir with a syntactically valid ID but corrupt meta.
	badID := "broken-chat-1"
	if err := os.MkdirAll(filepath.Join(s.Dir(), badID), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.Dir(), badID, metaFile), []byte("not json"), 0o644); err != nil {
		t.Fatal(err)
	}

	got, err := s.List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(got) != 1 || got[0].ID != good.ID {
		t.Errorf("List: got %d entries, want only the good chat", len(got))
	}
}

func TestDeleteRemovesChat(t *testing.T) {
	s := newStore(t)
	c := mustCreate(t, s, "alice", "agentloop", "")
	if err := s.Delete(c.ID); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := os.Stat(filepath.Join(s.Dir(), c.ID)); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("chat dir not removed: %v", err)
	}
}

func TestDeleteMissingIsNoOp(t *testing.T) {
	s := newStore(t)
	if err := s.Delete("missing-chat-id"); err != nil {
		t.Errorf("Delete on missing chat: %v", err)
	}
}

func TestTouchUpdatesLastActive(t *testing.T) {
	s := newStore(t)
	c := mustCreate(t, s, "alice", "agentloop", "")
	later := fixedTime.Add(7 * time.Minute)
	if err := s.Touch(c.ID, later); err != nil {
		t.Fatalf("Touch: %v", err)
	}
	got, _, err := s.Get(c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !got.LastActiveAt.Equal(later) {
		t.Errorf("LastActiveAt = %v, want %v", got.LastActiveAt, later)
	}
	// Title and other fields must survive Touch.
	if got.OwnerUsername != "alice" {
		t.Errorf("OwnerUsername clobbered by Touch: %+v", got)
	}
}

func TestTouchMissingChat(t *testing.T) {
	s := newStore(t)
	if err := s.Touch("missing-chat-id", fixedTime); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Touch on missing chat: got %v, want fs.ErrNotExist", err)
	}
}

func TestSetTitle(t *testing.T) {
	s := newStore(t)
	c := mustCreate(t, s, "alice", "agentloop", "old title")
	if err := s.SetTitle(c.ID, "new title"); err != nil {
		t.Fatalf("SetTitle: %v", err)
	}
	got, _, err := s.Get(c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Title != "new title" {
		t.Errorf("Title = %q, want %q", got.Title, "new title")
	}
}

func TestAppendMessageAssignsSeq(t *testing.T) {
	s := newStore(t)
	c := mustCreate(t, s, "alice", "agentloop", "")
	first, err := s.AppendMessage(c.ID, Message{
		Time: fixedTime, Role: RoleUser, Kind: KindUserMessage, Body: "hi",
	})
	if err != nil {
		t.Fatalf("AppendMessage 1: %v", err)
	}
	if first.Seq != 1 {
		t.Errorf("first Seq = %d, want 1", first.Seq)
	}
	second, err := s.AppendMessage(c.ID, Message{
		Time: fixedTime, Role: RoleAgent, Kind: KindAgentMessage, Body: "hello",
		// Caller-supplied Seq must be ignored.
		Seq: 99,
	})
	if err != nil {
		t.Fatalf("AppendMessage 2: %v", err)
	}
	if second.Seq != 2 {
		t.Errorf("second Seq = %d, want 2", second.Seq)
	}
}

func TestAppendMessageMissingChat(t *testing.T) {
	s := newStore(t)
	_, err := s.AppendMessage("missing-chat-id", Message{Body: "x"})
	if !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("AppendMessage on missing chat: got %v, want fs.ErrNotExist", err)
	}
}

func TestMessagesRoundTripsPreservingOrder(t *testing.T) {
	s := newStore(t)
	c := mustCreate(t, s, "alice", "agentloop", "")
	bodies := []string{"first", "second", "third"}
	for _, b := range bodies {
		if _, err := s.AppendMessage(c.ID, Message{Time: fixedTime, Role: RoleUser, Kind: KindUserMessage, Body: b}); err != nil {
			t.Fatal(err)
		}
	}
	msgs, more, err := s.Messages(c.ID, 0, 0)
	if err != nil {
		t.Fatalf("Messages: %v", err)
	}
	if more {
		t.Error("Messages: hasMore=true, want false")
	}
	if len(msgs) != len(bodies) {
		t.Fatalf("got %d messages, want %d", len(msgs), len(bodies))
	}
	for i, m := range msgs {
		if m.Body != bodies[i] {
			t.Errorf("msg[%d].Body = %q, want %q", i, m.Body, bodies[i])
		}
		if m.Seq != int64(i+1) {
			t.Errorf("msg[%d].Seq = %d, want %d", i, m.Seq, i+1)
		}
	}
}

func TestMessagesSinceFiltersOlderEntries(t *testing.T) {
	s := newStore(t)
	c := mustCreate(t, s, "alice", "agentloop", "")
	for i := 0; i < 5; i++ {
		if _, err := s.AppendMessage(c.ID, Message{Time: fixedTime, Role: RoleUser, Kind: KindUserMessage, Body: "x"}); err != nil {
			t.Fatal(err)
		}
	}
	msgs, more, err := s.Messages(c.ID, 3, 0)
	if err != nil {
		t.Fatalf("Messages: %v", err)
	}
	if more {
		t.Error("hasMore = true, want false")
	}
	if len(msgs) != 2 {
		t.Fatalf("got %d messages, want 2 (seq 4 and 5)", len(msgs))
	}
	if msgs[0].Seq != 4 || msgs[1].Seq != 5 {
		t.Errorf("seqs = [%d, %d], want [4, 5]", msgs[0].Seq, msgs[1].Seq)
	}
}

func TestMessagesLimitSetsHasMore(t *testing.T) {
	s := newStore(t)
	c := mustCreate(t, s, "alice", "agentloop", "")
	for i := 0; i < 5; i++ {
		if _, err := s.AppendMessage(c.ID, Message{Time: fixedTime, Role: RoleUser, Kind: KindUserMessage, Body: "x"}); err != nil {
			t.Fatal(err)
		}
	}
	msgs, more, err := s.Messages(c.ID, 0, 2)
	if err != nil {
		t.Fatalf("Messages: %v", err)
	}
	if len(msgs) != 2 {
		t.Errorf("len(msgs) = %d, want 2", len(msgs))
	}
	if !more {
		t.Error("hasMore = false, want true")
	}
}

func TestMessagesSkipsCorruptLines(t *testing.T) {
	s := newStore(t)
	c := mustCreate(t, s, "alice", "agentloop", "")
	if _, err := s.AppendMessage(c.ID, Message{Time: fixedTime, Role: RoleUser, Kind: KindUserMessage, Body: "ok"}); err != nil {
		t.Fatal(err)
	}
	// Simulate a torn write: append junk plus a valid line.
	path := filepath.Join(s.Dir(), c.ID, transcriptFile)
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write([]byte("{not valid json\n")); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	if _, err := s.AppendMessage(c.ID, Message{Time: fixedTime, Role: RoleAgent, Kind: KindAgentMessage, Body: "after-torn"}); err != nil {
		t.Fatal(err)
	}

	msgs, _, err := s.Messages(c.ID, 0, 0)
	if err != nil {
		t.Fatalf("Messages: %v", err)
	}
	if len(msgs) != 2 || msgs[0].Body != "ok" || msgs[1].Body != "after-torn" {
		t.Errorf("Messages skipped/included wrong rows: %+v", msgs)
	}
	// Seq must still advance past the corrupt line.
	if msgs[1].Seq != 2 {
		t.Errorf("second Seq = %d, want 2 (corrupt line ignored when computing next)", msgs[1].Seq)
	}
}

func TestMessagesMissingTranscriptIsEmpty(t *testing.T) {
	s := newStore(t)
	c := mustCreate(t, s, "alice", "agentloop", "")
	msgs, more, err := s.Messages(c.ID, 0, 0)
	if err != nil {
		t.Fatalf("Messages: %v", err)
	}
	if len(msgs) != 0 || more {
		t.Errorf("got (%d msgs, more=%v), want (0, false)", len(msgs), more)
	}
}

func TestMessagesMissingChat(t *testing.T) {
	s := newStore(t)
	_, _, err := s.Messages("missing-chat-id", 0, 0)
	if !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Messages on missing chat: got %v, want fs.ErrNotExist", err)
	}
}

func TestAppendsAreSerializedAcrossGoroutines(t *testing.T) {
	// Many concurrent AppendMessage calls on the same chat must yield a
	// well-formed transcript with strictly increasing Seq values and no lost
	// rows. The store's per-instance mutex is what guarantees this.
	s := newStore(t)
	c := mustCreate(t, s, "alice", "agentloop", "")
	const goroutines = 8
	const perGoroutine = 25
	var wg sync.WaitGroup
	wg.Add(goroutines)
	for g := 0; g < goroutines; g++ {
		go func() {
			defer wg.Done()
			for i := 0; i < perGoroutine; i++ {
				if _, err := s.AppendMessage(c.ID, Message{
					Time: fixedTime, Role: RoleUser, Kind: KindUserMessage, Body: "x",
				}); err != nil {
					t.Errorf("AppendMessage: %v", err)
					return
				}
			}
		}()
	}
	wg.Wait()
	msgs, _, err := s.Messages(c.ID, 0, 0)
	if err != nil {
		t.Fatalf("Messages: %v", err)
	}
	want := goroutines * perGoroutine
	if len(msgs) != want {
		t.Fatalf("got %d messages, want %d", len(msgs), want)
	}
	for i, m := range msgs {
		if m.Seq != int64(i+1) {
			t.Errorf("msg[%d].Seq = %d, want %d", i, m.Seq, i+1)
			break
		}
	}
}

func TestAppendInboxAssignsSeqAndDoesNotTouchTranscript(t *testing.T) {
	s := newStore(t)
	c := mustCreate(t, s, "alice", "agentloop", "")
	first, err := s.AppendInbox(c.ID, "hi", fixedTime)
	if err != nil {
		t.Fatalf("AppendInbox 1: %v", err)
	}
	if first.Seq != 1 || first.Role != RoleUser || first.Kind != KindUserMessage || first.Body != "hi" {
		t.Errorf("first inbox msg = %+v", first)
	}
	second, err := s.AppendInbox(c.ID, "there", fixedTime.Add(time.Second))
	if err != nil {
		t.Fatalf("AppendInbox 2: %v", err)
	}
	if second.Seq != 2 {
		t.Errorf("second inbox Seq = %d, want 2", second.Seq)
	}

	// AppendInbox must not touch the transcript — the worker writes it back
	// on its own once the turn has been processed.
	msgs, _, err := s.Messages(c.ID, 0, 0)
	if err != nil {
		t.Fatalf("Messages: %v", err)
	}
	if len(msgs) != 0 {
		t.Errorf("transcript = %d entries, want 0 after AppendInbox", len(msgs))
	}
}

func TestAppendInboxMissingChat(t *testing.T) {
	s := newStore(t)
	if _, err := s.AppendInbox("missing-chat-id", "x", fixedTime); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("AppendInbox on missing chat: got %v, want fs.ErrNotExist", err)
	}
}

func TestInboxSinceFiltersOlderEntries(t *testing.T) {
	s := newStore(t)
	c := mustCreate(t, s, "alice", "agentloop", "")
	for i := 0; i < 3; i++ {
		if _, err := s.AppendInbox(c.ID, "x", fixedTime); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.Inbox(c.ID, 1)
	if err != nil {
		t.Fatalf("Inbox: %v", err)
	}
	if len(got) != 2 || got[0].Seq != 2 || got[1].Seq != 3 {
		t.Errorf("Inbox seqs = %+v, want [2 3]", seqs(got))
	}
}

func TestInboxMissingFileIsEmpty(t *testing.T) {
	s := newStore(t)
	c := mustCreate(t, s, "alice", "agentloop", "")
	got, err := s.Inbox(c.ID, 0)
	if err != nil {
		t.Fatalf("Inbox: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("Inbox on fresh chat: got %d entries, want 0", len(got))
	}
}

func TestInboxMissingChat(t *testing.T) {
	s := newStore(t)
	if _, err := s.Inbox("missing-chat-id", 0); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Inbox on missing chat: got %v, want fs.ErrNotExist", err)
	}
}

func TestTailInboxDeliversNewMessagesUntilContextCanceled(t *testing.T) {
	s := newStore(t)
	s.SetInboxPollInterval(5 * time.Millisecond)
	c := mustCreate(t, s, "alice", "agentloop", "")
	// One message already present before Tail starts — it must be delivered.
	if _, err := s.AppendInbox(c.ID, "before-tail", fixedTime); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch, err := s.TailInbox(ctx, c.ID, 0)
	if err != nil {
		t.Fatalf("TailInbox: %v", err)
	}

	select {
	case m := <-ch:
		if m.Body != "before-tail" || m.Seq != 1 {
			t.Errorf("first delivered = %+v", m)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timeout waiting for first message")
	}

	// New messages appended after Tail starts must also arrive.
	if _, err := s.AppendInbox(c.ID, "after-tail", fixedTime); err != nil {
		t.Fatal(err)
	}
	select {
	case m := <-ch:
		if m.Body != "after-tail" || m.Seq != 2 {
			t.Errorf("second delivered = %+v", m)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timeout waiting for second message")
	}

	// Canceling ctx must close the channel.
	cancel()
	select {
	case _, ok := <-ch:
		if ok {
			t.Error("channel produced a value after cancel")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timeout waiting for channel close after cancel")
	}
}

func TestTailInboxSinceSkipsAlreadySeen(t *testing.T) {
	s := newStore(t)
	s.SetInboxPollInterval(5 * time.Millisecond)
	c := mustCreate(t, s, "alice", "agentloop", "")
	for i := 0; i < 3; i++ {
		if _, err := s.AppendInbox(c.ID, "seen", fixedTime); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch, err := s.TailInbox(ctx, c.ID, 2) // skip seq 1 and 2
	if err != nil {
		t.Fatalf("TailInbox: %v", err)
	}
	select {
	case m := <-ch:
		if m.Seq != 3 {
			t.Errorf("first delivered Seq = %d, want 3", m.Seq)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timeout waiting for seq 3")
	}
}

func TestTailInboxMissingChat(t *testing.T) {
	s := newStore(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if _, err := s.TailInbox(ctx, "missing-chat-id", 0); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("TailInbox on missing chat: got %v, want fs.ErrNotExist", err)
	}
}

func seqs(ms []Message) []int64 {
	out := make([]int64, len(ms))
	for i, m := range ms {
		out[i] = m.Seq
	}
	return out
}
